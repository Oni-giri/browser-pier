package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// Chromium in its own network namespace.
//
// The entrypoint starts Chromium through a helper, itself in a new user
// and network namespace (user_namespaces(7)) where the browser's uid maps
// to itself. The helper brings up loopback and a veth pair whose two ends
// both stay inside, with an address and no route out: Chromium sees a
// network that is up, so it reports itself online, and nothing in it
// leads anywhere. The helper then drops every capability and starts
// Chromium, whose own sandbox nests inside. Where the host can't make the
// namespace, Chromium starts as before, on the container's network
// (startChromium).
//
// The user namespace is also what keeps a compromised Chromium from
// getting out through a process outside that has the network, though its
// uid is theirs: the kernel lets a process ptrace another, or open its
// memory or namespaces, only within its own user namespace, or with
// CAP_SYS_PTRACE over the other's, whatever Yama allows (netns-check
// tries).
//
// Two things cross the boundary, over a socket pair the helper inherits:
//   - the forwarder's listener: the helper listens on 127.0.0.1:1080
//     inside and passes the listening socket out (SCM_RIGHTS), so the
//     forwarder accepts Chromium's connections directly, with no relay;
//   - CDP: for each connection the entrypoint wants to Chromium's
//     127.0.0.1:9222, the helper dials it inside and passes the connected
//     socket out. None stays open longer than the entrypoint holds it.
//
// The socket pair's messages, one per packet:
//
//	helper → entrypoint   "ready <pid>" + the listener   Chromium has started
//	                      "err <why>"                    setting up failed, before Chromium started
//	entrypoint → helper   "dial <id> <ms>"               a connection to CDP, within ms
//	helper → entrypoint   "ok <id>" + the connection, or "err <id> <why>"
//
// The helper stays as Chromium's parent, passes SIGTERM and SIGINT on to
// it, and ends as Chromium did. Chromium dies with it (PR_SET_PDEATHSIG).

const (
	netnsExecArg = "netns-exec"
	// netnsVeth and netnsPeer are the veth pair's ends, both inside.
	netnsVeth, netnsPeer = "eth0", "eth1"
	// netnsCtlFd is the socket pair's end in the helper.
	netnsCtlFd = 3
	// netnsMaxDial is the longest a CDP connection is waited for.
	netnsMaxDial = 5 * time.Second
	// netnsMaxMsg is the longest message either end sends.
	netnsMaxMsg = 512
)

// netnsAddr is the veth's address inside: a plausible LAN address, whose
// subnet is the only route there is.
var netnsAddr = netip.MustParsePrefix("192.168.1.100/24")

// Capability numbers (<linux/capability.h>) and prctl options
// (<linux/prctl.h>).
const (
	capSetpcap           = 8
	capNetAdmin          = 12
	prSetDumpable        = 4
	sigUnblock           = 1 // SIG_UNBLOCK, for rt_sigprocmask(2)
	prCapbsetDrop        = 24
	prCapAmbient         = 47
	prCapAmbientClearAll = 4
	linuxCapabilityV3    = 0x20080522
)

// netnsLink is the entrypoint's end of the socket pair to the helper.
type netnsLink struct {
	conn  *net.UnixConn
	child *os.File // the helper's end, closed here once it has started
	mu    sync.Mutex
	seq   uint64 // the last dial's id, under mu
}

// inNetns rewrites cmd to run through the helper, in a new user and
// network namespace. Call started once cmd has started.
func inNetns(cmd *exec.Cmd) (*netnsLink, error) {
	if len(cmd.ExtraFiles) != 0 {
		return nil, errors.New("netns: the helper's socket must be the command's only extra file")
	}
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_SEQPACKET|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("netns socket pair: %w", err)
	}
	ours := os.NewFile(uintptr(fds[0]), "netns-ctl")
	conn, err := net.FileConn(ours)
	_ = ours.Close()
	if err != nil {
		_ = syscall.Close(fds[1])
		return nil, fmt.Errorf("netns socket pair: %w", err)
	}
	link := &netnsLink{conn: conn.(*net.UnixConn), child: os.NewFile(uintptr(fds[1]), "netns-ctl-child")}
	cmd.Args = append([]string{"browserpier-entrypoint", netnsExecArg}, cmd.Args...)
	cmd.Path = "/proc/self/exe"
	cmd.ExtraFiles = []*os.File{link.child} // fd 3, netnsCtlFd
	cmd.SysProcAttr = netnsAttr(os.Getuid(), os.Getgid())
	return link, nil
}

// netnsAttr is the helper's namespaces: the uid and gid map to
// themselves (not to root, which Chromium refuses to run its sandbox as),
// and the helper keeps CAP_NET_ADMIN and CAP_SETPCAP in its namespace
// across exec, as ambient capabilities, only until it has set the
// network up and dropped them.
func netnsAttr(uid, gid int) *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: uid, HostID: uid, Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: gid, HostID: gid, Size: 1}},
		AmbientCaps: []uintptr{capNetAdmin, capSetpcap},
	}
}

func (l *netnsLink) started() { _ = l.child.Close() }

func (l *netnsLink) close() {
	_ = l.child.Close()
	_ = l.conn.Close()
}

// exchange runs f, which talks to the helper, alone on the link: for at
// most timeout, and cut short when ctx ends, deadline or not.
func (l *netnsLink) exchange(ctx context.Context, timeout time.Duration, f func() error) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	_ = l.conn.SetDeadline(time.Now().Add(timeout))
	// A deadline in the past wakes a read or write blocked now. The
	// deadline is cleared only once that can no longer happen, so it
	// can't land on the next exchange.
	fired := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = l.conn.SetDeadline(time.Unix(1, 0))
		close(fired)
	})
	defer func() {
		if !stop() {
			<-fired
		}
		_ = l.conn.SetDeadline(time.Time{})
	}()
	err := f()
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// ready waits for the helper to have started its command, and returns
// the forwarder's listener inside the namespace and the command's pid.
// The helper's own error says why it couldn't.
func (l *netnsLink) ready(ctx context.Context, timeout time.Duration) (ln net.Listener, pid int, err error) {
	err = l.exchange(ctx, timeout, func() error {
		msg, f, err := recvFile(l.conn)
		if err != nil {
			return err
		}
		if f == nil {
			if why, ok := strings.CutPrefix(msg, "err "); ok {
				return errors.New(why)
			}
			return fmt.Errorf("unexpected message %q", msg)
		}
		defer func() { _ = f.Close() }()
		pid, err = strconv.Atoi(strings.TrimPrefix(msg, "ready "))
		if !strings.HasPrefix(msg, "ready ") || err != nil || pid <= 0 {
			return fmt.Errorf("unexpected message %q", msg)
		}
		if ln, err = net.FileListener(f); err != nil {
			return fmt.Errorf("the forwarder's listener: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, 0, fmt.Errorf("netns helper: %w", err)
	}
	return ln, pid, nil
}

// dial opens a connection to Chromium's CDP port inside the namespace,
// the one address the helper dials. Each request carries an id its reply
// repeats, so a reply that comes after its dial was given up on is
// dropped, and its connection closed, by the next dial.
func (l *netnsLink) dial(ctx context.Context, _, addr string) (net.Conn, error) {
	if addr != cdpAddr {
		return nil, fmt.Errorf("netns: only %s is reachable inside, not %s", cdpAddr, addr)
	}
	timeout := netnsMaxDial
	if d, ok := ctx.Deadline(); ok {
		timeout = min(timeout, time.Until(d))
	}
	if timeout <= 0 {
		return nil, context.DeadlineExceeded
	}
	var conn net.Conn
	err := l.exchange(ctx, timeout, func() error {
		l.seq++
		id := l.seq
		if _, err := l.conn.Write(fmt.Appendf(nil, "dial %d %d", id, max(1, timeout.Milliseconds()))); err != nil {
			return fmt.Errorf("netns helper: %w", err)
		}
		for {
			msg, f, err := recvFile(l.conn)
			if err != nil {
				return fmt.Errorf("netns helper: %w", err)
			}
			r, ok := parseDialReply(msg)
			switch {
			case ok && r.id < id:
				// The reply to a dial given up on.
				closeFile(f)
				continue
			case ok && r.id == id && r.ok && f != nil:
				conn, err = net.FileConn(f)
				_ = f.Close()
				return err
			case ok && r.id == id && !r.ok && f == nil:
				return fmt.Errorf("dial %s inside the namespace: %s", addr, r.why)
			}
			closeFile(f)
			return fmt.Errorf("netns helper: unexpected reply %q to dial %d", msg, id)
		}
	})
	return conn, err
}

func closeFile(f *os.File) {
	if f != nil {
		_ = f.Close()
	}
}

// dialReply is the helper's reply to dial request id: ok, or not and why.
type dialReply struct {
	id  uint64
	ok  bool
	why string
}

func parseDialReply(msg string) (dialReply, bool) {
	verb, rest, _ := strings.Cut(msg, " ")
	idText, why, _ := strings.Cut(rest, " ")
	id, err := strconv.ParseUint(idText, 10, 64)
	if err != nil || id == 0 {
		return dialReply{}, false
	}
	switch verb {
	case "ok":
		return dialReply{id: id, ok: true}, why == ""
	case "err":
		return dialReply{id: id, why: why}, why != ""
	}
	return dialReply{}, false
}

// parseDialRequest reads "dial <id> <ms>": the request's id, and how
// long it may take, at most netnsMaxDial.
func parseDialRequest(msg string) (id uint64, timeout time.Duration, ok bool) {
	f := strings.Fields(msg)
	if len(f) != 3 || f[0] != "dial" {
		return 0, 0, false
	}
	id, err1 := strconv.ParseUint(f[1], 10, 64)
	ms, err2 := strconv.ParseInt(f[2], 10, 64)
	if err1 != nil || err2 != nil || id == 0 || ms <= 0 {
		return 0, 0, false
	}
	return id, min(time.Duration(ms)*time.Millisecond, netnsMaxDial), true
}

// recvFile reads one message, and the file descriptor it carries if it
// has one, close-on-exec from the start. A message cut short, or with
// more than one descriptor, is an error, with every descriptor closed.
func recvFile(c *net.UnixConn) (string, *os.File, error) {
	rc, err := c.SyscallConn()
	if err != nil {
		return "", nil, err
	}
	buf, oob := make([]byte, netnsMaxMsg), make([]byte, syscall.CmsgSpace(4))
	var n, oobn, flags int
	var rerr error
	err = rc.Read(func(fd uintptr) bool {
		for {
			n, oobn, flags, _, rerr = syscall.Recvmsg(int(fd), buf, oob, syscall.MSG_CMSG_CLOEXEC)
			if !errors.Is(rerr, syscall.EINTR) {
				return !errors.Is(rerr, syscall.EAGAIN)
			}
		}
	})
	if err == nil {
		err = rerr
	}
	if err != nil {
		return "", nil, err
	}
	fds, err := unixRights(oob[:oobn])
	switch {
	case err == nil && flags&(syscall.MSG_CTRUNC|syscall.MSG_TRUNC) != 0:
		err = errors.New("message cut short")
	case err == nil && len(fds) > 1:
		err = fmt.Errorf("%d file descriptors in one message", len(fds))
	case err == nil && n == 0 && len(fds) == 0:
		err = errors.New("closed")
	}
	if err != nil {
		for _, fd := range fds {
			_ = syscall.Close(fd)
		}
		return "", nil, err
	}
	if len(fds) == 0 {
		return string(buf[:n]), nil, nil
	}
	return string(buf[:n]), os.NewFile(uintptr(fds[0]), "netns-fd"), nil
}

// unixRights is every file descriptor in a message's control data. It
// returns those it found even with an error, for the caller to close.
func unixRights(oob []byte) ([]int, error) {
	cmsgs, err := syscall.ParseSocketControlMessage(oob)
	if err != nil {
		return nil, err
	}
	var fds []int
	for i := range cmsgs {
		if cmsgs[i].Header.Level != syscall.SOL_SOCKET || cmsgs[i].Header.Type != syscall.SCM_RIGHTS {
			err = errors.New("unexpected control message")
			continue
		}
		got, perr := syscall.ParseUnixRights(&cmsgs[i])
		if perr != nil {
			err = perr
		}
		fds = append(fds, got...)
	}
	if err == nil && len(cmsgs) > 1 {
		err = fmt.Errorf("%d control messages", len(cmsgs))
	}
	return fds, err
}

// runNetnsExec is the helper: args are the command to run inside. It
// returns only if it couldn't start the command, having told the
// entrypoint why.
func runNetnsExec(args []string) int {
	syscall.CloseOnExec(netnsCtlFd)
	f := os.NewFile(netnsCtlFd, "netns-ctl")
	c, err := net.FileConn(f)
	_ = f.Close()
	ctl, ok := c.(*net.UnixConn)
	if err != nil || !ok {
		fmt.Fprintf(os.Stderr, "netns-exec: fd %d isn't the entrypoint's socket: %v\n", netnsCtlFd, err)
		return 1
	}
	err = netnsExec(ctl, args)
	why := err.Error()
	if len(why) > netnsMaxMsg-len("err ") {
		why = strings.ToValidUTF8(why[:netnsMaxMsg-len("err ")], "")
	}
	_, _ = ctl.Write([]byte("err " + why))
	fmt.Fprintln(os.Stderr, "netns-exec:", err)
	return 1
}

// netnsExec sets the namespace up, starts the command in it, and ends as
// the command did. It returns only on failure.
func netnsExec(ctl *net.UnixConn, args []string) error {
	if len(args) == 0 {
		return errors.New("no command")
	}
	lnFile, err := netnsPrepare()
	if err != nil {
		return err
	}
	return runInside(ctl, lnFile, args)
}

// netnsPrepare sets the namespace's network up, opens the forwarder's
// listener in it, and leaves this process with no capability, not
// dumpable.
func netnsPrepare() (*os.File, error) {
	if err := netnsSetUp(); err != nil {
		return nil, err
	}
	// The forwarder's listener, which the entrypoint serves from outside.
	ln, err := net.Listen("tcp", forwarderAddr)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", forwarderAddr, err)
	}
	lnFile, err := ln.(*net.TCPListener).File()
	_ = ln.Close()
	if err != nil {
		return nil, err
	}
	if err = dropCapabilities(); err == nil {
		err = checkNoCapabilities("/proc/self/task")
	}
	if err != nil {
		_ = lnFile.Close()
		return nil, err
	}
	// Not dumpable, this process can't be ptraced by Chromium, which has
	// its uid, nor its socket to the entrypoint taken, wherever Yama would
	// allow it; it leaves no core file either. Chromium is dumpable again
	// once it has exec'd.
	if _, _, e := syscall.RawSyscall(syscall.SYS_PRCTL, prSetDumpable, 0, 0); e != 0 {
		_ = lnFile.Close()
		return nil, fmt.Errorf("make the helper not dumpable: %w", e)
	}
	return lnFile, nil
}

// runInside starts the command, tells the entrypoint, passing it the
// forwarder's listener, serves its dials, and ends as the command did.
// It returns only if the command didn't start.
func runInside(ctl *net.UnixConn, lnFile *os.File, args []string) error {
	defer func() { _ = lnFile.Close() }()
	cmd := exec.Command(args[0], args[1:]...) //nolint:gosec // the entrypoint's own command
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, os.Stdout, os.Stderr
	// Should this process die, killed once a stop has run out of time,
	// Chromium is killed with it rather than left running with the
	// profile open. The signal comes when the thread that started it
	// ends, so this goroutine stays on that thread until Chromium has
	// exited, and the process ends then.
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	runtime.LockOSThread()
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
	// Through the reaper, which this process has too: it waits on every
	// child, so cmd.Wait would race it.
	exited, pid, err := procs.startPid(cmd)
	if err != nil {
		return err
	}
	go func() {
		for s := range sigs {
			_ = syscall.Kill(pid, s.(syscall.Signal))
		}
	}()
	if _, _, err := ctl.WriteMsgUnix([]byte("ready "+strconv.Itoa(pid)), syscall.UnixRights(int(lnFile.Fd())), nil); err != nil {
		fmt.Fprintln(os.Stderr, "netns-exec: tell the entrypoint:", err)
		_ = syscall.Kill(pid, syscall.SIGKILL)
		<-exited
		os.Exit(1)
	}
	_ = lnFile.Close()
	go serveDials(ctl, cdpAddr)

	ws := <-exited
	signal.Stop(sigs)
	exitAs(ws)
	return nil
}

// exitAs ends this process as its command ended: with its exit status,
// or killed by the same signal, so the entrypoint reads Chromium's end in
// the helper's. Go's runtime handles SIGABRT, SIGSEGV and the like
// itself (a stack trace of its own, then exit status 2), and
// signal.Reset doesn't give those back, so the signal's default action is
// restored directly. Not dumpable, the process leaves no core file.
func exitAs(ws syscall.WaitStatus) {
	if !ws.Signaled() {
		os.Exit(ws.ExitStatus())
	}
	sig := ws.Signal()
	runtime.LockOSThread()
	// The kernel's struct sigaction, all zero: SIG_DFL, no flags, an
	// empty mask. It is the same 32 bytes on amd64 and arm64 (handler,
	// flags, restorer, mask).
	var act [4]uint64
	mask := uint64(1) << (uint(sig) - 1)
	_, _, _ = syscall.RawSyscall6(syscall.SYS_RT_SIGACTION, uintptr(sig), uintptr(unsafe.Pointer(&act)), 0, 8, 0, 0)  //nolint:gosec // rt_sigaction(2) takes the struct
	_, _, _ = syscall.RawSyscall6(syscall.SYS_RT_SIGPROCMASK, sigUnblock, uintptr(unsafe.Pointer(&mask)), 0, 8, 0, 0) //nolint:gosec // rt_sigprocmask(2) takes the set
	_ = syscall.Tgkill(os.Getpid(), syscall.Gettid(), sig)
	// A signal whose default action doesn't end the process can't have
	// ended Chromium, but should one get here:
	time.Sleep(time.Second)
	os.Exit(128 + int(sig))
}

// serveDials answers the entrypoint's requests for connections to
// target, Chromium's CDP port, one at a time, until it closes its end.
func serveDials(ctl *net.UnixConn, target string) {
	buf := make([]byte, netnsMaxMsg)
	reply := func(msg string, f *os.File) {
		var oob []byte
		if f != nil {
			oob = syscall.UnixRights(int(f.Fd()))
		}
		_, _, _ = ctl.WriteMsgUnix([]byte(msg), oob, nil)
	}
	for {
		n, err := ctl.Read(buf)
		if err != nil || n == 0 {
			return
		}
		id, timeout, ok := parseDialRequest(string(buf[:n]))
		if !ok {
			continue // nothing to answer to; the entrypoint's dial times out
		}
		conn, err := net.DialTimeout("tcp", target, timeout)
		if err != nil {
			reply(fmt.Sprintf("err %d %v", id, err), nil)
			continue
		}
		f, err := conn.(*net.TCPConn).File()
		_ = conn.Close()
		if err != nil {
			reply(fmt.Sprintf("err %d %v", id, err), nil)
			continue
		}
		reply(fmt.Sprintf("ok %d", id), f)
		_ = f.Close()
	}
}

// netnsSetUp brings the namespace's network up: loopback, and the veth
// pair with its address, both ends up so the link has carrier before
// Chromium starts and sees no change. A namespace where anything is up,
// loopback included, isn't the fresh one the entrypoint made.
func netnsSetUp() error {
	ifs, err := net.Interfaces()
	if err != nil {
		return err
	}
	var lo *net.Interface
	for i := range ifs {
		if ifs[i].Name == "lo" {
			lo = &ifs[i]
		}
		// Fallback tunnel devices (sit0, ip6tnl0…) appear in every new
		// namespace where their module is loaded, down.
		if ifs[i].Flags&net.FlagUp != 0 {
			return fmt.Errorf("not a fresh network namespace: %s is up", ifs[i].Name)
		}
	}
	if lo == nil {
		return errors.New("no loopback interface")
	}
	r, err := openRtnl()
	if err != nil {
		return err
	}
	defer r.close()
	if err := r.setUp(lo.Index); err != nil {
		return err
	}
	if err := r.addVeth(netnsVeth, netnsPeer); err != nil {
		return err
	}
	veth, err := net.InterfaceByName(netnsVeth)
	if err != nil {
		return err
	}
	peer, err := net.InterfaceByName(netnsPeer)
	if err != nil {
		return err
	}
	for _, i := range []int{veth.Index, peer.Index} {
		if err := r.noIPv6Addresses(i); err != nil {
			return err
		}
	}
	if err := r.addIPv4(veth.Index, netnsAddr); err != nil {
		return err
	}
	for _, i := range []int{peer.Index, veth.Index} {
		if err := r.setUp(i); err != nil {
			return err
		}
	}
	// Carrier comes once both ends are up.
	for range 50 {
		if veth, err = net.InterfaceByName(netnsVeth); err == nil && veth.Flags&net.FlagRunning != 0 {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("%s has no carrier", netnsVeth)
}

// dropCapabilities drops every capability, from every thread: the
// bounding set (CAP_SETPCAP last, since dropping takes it), the ambient
// set, then the permitted, effective and inheritable sets. Chromium's
// sandbox gets what it needs in the user namespaces it creates, where a
// process starts with a full set whatever its parent had.
//
// AllThreadsSyscall works only without cgo, as the image builds the
// entrypoint (CGO_ENABLED=0); with it, it returns ENOTSUP.
func dropCapabilities() error {
	prctl := func(op, arg uintptr) syscall.Errno {
		_, _, e := syscall.AllThreadsSyscall(syscall.SYS_PRCTL, op, arg, 0)
		return e
	}
	for c := uintptr(0); ; c++ {
		if c == capSetpcap {
			continue
		}
		if e := prctl(prCapbsetDrop, c); e == syscall.EINVAL {
			break
		} else if e != 0 {
			return fmt.Errorf("drop capability %d from the bounding set: %w", c, e)
		}
	}
	if e := prctl(prCapbsetDrop, capSetpcap); e != 0 {
		return fmt.Errorf("drop CAP_SETPCAP from the bounding set: %w", e)
	}
	if e := prctl(prCapAmbient, prCapAmbientClearAll); e != 0 {
		return fmt.Errorf("clear the ambient capabilities: %w", e)
	}
	hdr := struct {
		version uint32
		pid     int32
	}{version: linuxCapabilityV3}
	var data [2]struct{ effective, permitted, inheritable uint32 }
	if _, _, e := syscall.AllThreadsSyscall(syscall.SYS_CAPSET, uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&data[0])), 0); e != 0 { //nolint:gosec // capset(2) takes these two structs
		return fmt.Errorf("drop capabilities: %w", e)
	}
	return nil
}

// checkNoCapabilities makes sure no thread under taskDir has a
// capability left in any set. A thread that has gone since the list was
// read has none.
func checkNoCapabilities(taskDir string) error {
	tasks, err := os.ReadDir(taskDir)
	if err != nil {
		return err
	}
	for _, t := range tasks {
		b, err := os.ReadFile(filepath.Join(taskDir, t.Name(), "status")) //nolint:gosec // under /proc
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if left := capsLeft(string(b)); left != "" {
			return fmt.Errorf("thread %s still has %s", t.Name(), left)
		}
	}
	return nil
}

// capsLeft is the first capability set in a /proc status file that isn't
// empty, as its line, or "".
func capsLeft(status string) string {
	sets := 0
	for _, line := range strings.Split(status, "\n") {
		name, value, ok := strings.Cut(line, ":")
		if !ok || !strings.HasPrefix(name, "Cap") {
			continue
		}
		sets++
		if v, err := strconv.ParseUint(strings.TrimSpace(value), 16, 64); err != nil || v != 0 {
			return strings.TrimSpace(line)
		}
	}
	if sets != 5 {
		return "a status without its five capability sets"
	}
	return ""
}
