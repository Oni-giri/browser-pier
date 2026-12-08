package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// Chromium in its own network namespace (spike, BROWSERPIER_NETNS=true).
//
// The entrypoint starts Chromium through a helper, itself in a new user
// and network namespace (user_namespaces(7)) where the browser's uid maps
// to itself. The helper brings up loopback and a veth pair whose two ends
// both stay inside, with an address and no route out: Chromium sees a
// network that is up, so it reports itself online, and nothing in it
// leads anywhere. The helper then drops every capability and starts
// Chromium, whose own sandbox nests inside.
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
// The helper stays as Chromium's parent, passes SIGTERM and SIGINT on to
// it, and exits as Chromium did.

const (
	netnsExecArg = "netns-exec"
	// netnsVeth and netnsPeer are the veth pair's ends, both inside.
	netnsVeth, netnsPeer = "eth0", "eth1"
	// netnsCtlFd is the socket pair's end in the helper.
	netnsCtlFd = 3
)

// netnsAddr is the veth's address inside: a plausible LAN address, whose
// subnet is the only route there is.
var netnsAddr = netip.MustParsePrefix("192.168.1.100/24")

// Capability numbers (<linux/capability.h>) and prctl options
// (<linux/prctl.h>).
const (
	capSetpcap           = 8
	capNetAdmin          = 12
	prCapbsetDrop        = 24
	prCapAmbient         = 47
	prCapAmbientClearAll = 4
	linuxCapabilityV3    = 0x20080522
)

// cdpTransport is what talks to Chromium's CDP port: straight to the
// loopback address, or, with Chromium in its own namespace, over
// connections the helper opens there (netnsLink.dial).
var (
	cdpTransport = http.DefaultTransport.(*http.Transport).Clone()
	cdpClient    = &http.Client{Transport: cdpTransport}
)

// netnsLink is the entrypoint's end of the socket pair to the helper.
type netnsLink struct {
	conn  *net.UnixConn
	child *os.File // the helper's end, closed here once it has started
	mu    sync.Mutex
}

// inNetns rewrites cmd to run through the helper, in a new user and
// network namespace. Call started once cmd has started.
func inNetns(cmd *exec.Cmd) (*netnsLink, error) {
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

// ready waits for the helper to have started its command, and returns
// the forwarder's listener inside the namespace and the command's pid.
func (l *netnsLink) ready(timeout time.Duration) (net.Listener, int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	_ = l.conn.SetReadDeadline(time.Now().Add(timeout))
	defer func() { _ = l.conn.SetReadDeadline(time.Time{}) }()
	msg, f, err := recvFile(l.conn)
	if err != nil {
		return nil, 0, fmt.Errorf("netns helper: %w", err)
	}
	defer func() { _ = f.Close() }()
	pid, err := strconv.Atoi(strings.TrimPrefix(msg, "ready "))
	if !strings.HasPrefix(msg, "ready ") || err != nil || pid <= 0 {
		return nil, 0, fmt.Errorf("netns helper: unexpected message %q", msg)
	}
	ln, err := net.FileListener(f)
	if err != nil {
		return nil, 0, fmt.Errorf("netns helper: the forwarder's listener: %w", err)
	}
	return ln, pid, nil
}

// dial opens a connection to Chromium's CDP port inside the namespace,
// the one address the helper dials.
func (l *netnsLink) dial(ctx context.Context, _, addr string) (net.Conn, error) {
	if addr != cdpAddr {
		return nil, fmt.Errorf("netns: only %s is reachable inside, not %s", cdpAddr, addr)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = l.conn.SetDeadline(deadline)
	defer func() { _ = l.conn.SetDeadline(time.Time{}) }()
	if _, err := l.conn.Write([]byte("dial")); err != nil {
		return nil, fmt.Errorf("netns helper: %w", err)
	}
	msg, f, err := recvFile(l.conn)
	if err != nil {
		if msg != "" {
			return nil, fmt.Errorf("dial %s inside the namespace: %s", addr, msg)
		}
		return nil, fmt.Errorf("netns helper: %w", err)
	}
	defer func() { _ = f.Close() }()
	return net.FileConn(f)
}

// recvFile reads one message and the one file descriptor it carries.
// A message without one is returned with an error.
func recvFile(c *net.UnixConn) (string, *os.File, error) {
	buf, oob := make([]byte, 128), make([]byte, syscall.CmsgSpace(4))
	n, oobn, _, _, err := c.ReadMsgUnix(buf, oob)
	if err != nil {
		return "", nil, err
	}
	if n == 0 {
		return "", nil, errors.New("closed")
	}
	msg := string(buf[:n])
	cmsgs, err := syscall.ParseSocketControlMessage(oob[:oobn])
	if err != nil || len(cmsgs) != 1 {
		return msg, nil, errors.New("no file descriptor")
	}
	fds, err := syscall.ParseUnixRights(&cmsgs[0])
	if err != nil || len(fds) != 1 {
		for _, fd := range fds {
			_ = syscall.Close(fd)
		}
		return msg, nil, errors.New("no file descriptor")
	}
	return msg, os.NewFile(uintptr(fds[0]), "netns-fd"), nil
}

// runNetnsExec is the helper: args are the command to run inside.
func runNetnsExec(args []string) int {
	if err := netnsExec(args); err != nil {
		fmt.Fprintln(os.Stderr, "netns-exec:", err)
		return 1
	}
	return 0 // not reached: netnsExec exits as its command did
}

func netnsExec(args []string) error {
	if len(args) == 0 {
		return errors.New("no command")
	}
	syscall.CloseOnExec(netnsCtlFd)
	f := os.NewFile(netnsCtlFd, "netns-ctl")
	c, err := net.FileConn(f)
	_ = f.Close()
	if err != nil {
		return fmt.Errorf("fd %d isn't the entrypoint's socket: %w", netnsCtlFd, err)
	}
	ctl, ok := c.(*net.UnixConn)
	if !ok {
		return fmt.Errorf("fd %d isn't the entrypoint's socket", netnsCtlFd)
	}
	if err := netnsSetUp(); err != nil {
		return err
	}
	// The forwarder's listener, which the entrypoint serves from outside.
	ln, err := net.Listen("tcp", forwarderAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", forwarderAddr, err)
	}
	lnFile, err := ln.(*net.TCPListener).File()
	_ = ln.Close()
	if err != nil {
		return err
	}
	defer func() { _ = lnFile.Close() }()
	if err := dropCapabilities(); err != nil {
		return err
	}
	if err := checkNoCapabilities("/proc/self/task"); err != nil {
		return err
	}

	cmd := exec.Command(args[0], args[1:]...) //nolint:gosec // the entrypoint's own command
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, os.Stdout, os.Stderr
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
		_ = syscall.Kill(pid, syscall.SIGKILL)
		return fmt.Errorf("tell the entrypoint: %w", err)
	}
	_ = lnFile.Close()
	go serveDials(ctl, cdpAddr)

	ws := <-exited
	if ws.Signaled() {
		signal.Reset(ws.Signal())
		_ = syscall.Kill(os.Getpid(), ws.Signal())
		time.Sleep(time.Second)
		os.Exit(128 + int(ws.Signal()))
	}
	os.Exit(ws.ExitStatus())
	return nil
}

// serveDials answers the entrypoint's requests for connections to
// target, Chromium's CDP port, one at a time, until it closes its end.
func serveDials(ctl *net.UnixConn, target string) {
	buf := make([]byte, 16)
	for {
		n, err := ctl.Read(buf)
		if err != nil || n == 0 {
			return
		}
		if string(buf[:n]) != "dial" {
			_, _ = ctl.Write([]byte("unknown request"))
			continue
		}
		conn, err := net.DialTimeout("tcp", target, 2*time.Second)
		if err != nil {
			_, _ = ctl.Write([]byte(err.Error()))
			continue
		}
		f, err := conn.(*net.TCPConn).File()
		_ = conn.Close()
		if err != nil {
			_, _ = ctl.Write([]byte(err.Error()))
			continue
		}
		_, _, _ = ctl.WriteMsgUnix([]byte("ok"), syscall.UnixRights(int(f.Fd())), nil)
		_ = f.Close()
	}
}

// netnsSetUp brings the namespace's network up: loopback, and the veth
// pair with its address, both ends up so the link has carrier before
// Chromium starts and sees no change. A namespace that already has more
// than loopback isn't the fresh one the entrypoint made.
func netnsSetUp() error {
	ifs, err := net.Interfaces()
	if err != nil {
		return err
	}
	var lo *net.Interface
	for i := range ifs {
		switch {
		case ifs[i].Name == "lo":
			lo = &ifs[i]
		case ifs[i].Flags&net.FlagUp != 0:
			// Fallback tunnel devices (sit0, ip6tnl0…) appear in every new
			// namespace where their module is loaded, down; anything up
			// means this isn't a fresh namespace.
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
// capability left in any set.
func checkNoCapabilities(taskDir string) error {
	tasks, err := os.ReadDir(taskDir)
	if err != nil {
		return err
	}
	for _, t := range tasks {
		b, err := os.ReadFile(filepath.Join(taskDir, t.Name(), "status")) //nolint:gosec // under /proc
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
