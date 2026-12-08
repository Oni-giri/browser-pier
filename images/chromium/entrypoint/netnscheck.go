package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// netnsCheckArg runs the network namespace check instead of the browser:
// it builds Chromium's namespace (netns.go) and runs, in Chromium's place,
// a probe that acts as a compromised browser process would. Each line it
// prints says what was tried and what happened; it exits non-zero if
// anything got through.
const (
	netnsCheckArg = "netns-check"
	netnsProbeArg = "netns-probe"
	netnsDecoyArg = "netns-decoy"
	// netnsCheckAbstract is an abstract Unix socket the check listens on
	// outside, which the probe must not reach (abstract sockets belong to
	// a network namespace; X11's and others' would be reachable otherwise).
	netnsCheckAbstract = "@browserpier-netns-check"
)

func runNetnsCheck(out io.Writer) int {
	if err := netnsCheck(out); err != nil {
		_, _ = fmt.Fprintln(out, "netns-check: failed:", err)
		return 1
	}
	_, _ = fmt.Fprintln(out, "netns-check: ok")
	return 0
}

func netnsCheck(out io.Writer) error {
	gw := defaultGateway("/proc/net/route")
	if !gw.IsValid() {
		gw = netip.MustParseAddr("172.17.0.1") // Docker's default bridge
	}
	_, _ = fmt.Fprintln(out, "netns-check: the container's gateway, outside:", gw)

	// A filesystem socket outside, which the probe should reach (that is
	// how X11, PulseAudio and the session bus keep working), and an
	// abstract one, which it shouldn't.
	dir, err := os.MkdirTemp("", "browserpier-netns-check-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	fsSock := filepath.Join(dir, "check.sock")
	fsLn, err := net.Listen("unix", fsSock)
	if err != nil {
		return err
	}
	defer func() { _ = fsLn.Close() }()
	go acceptAndGreet(fsLn, "outside\n")
	absLn, err := net.Listen("unix", netnsCheckAbstract)
	if err != nil {
		return err
	}
	defer func() { _ = absLn.Close() }()
	go acceptAndGreet(absLn, "outside\n")

	// Stand in for a host where Yama lets any process of the same uid
	// ptrace another (ptrace_scope 0): only the user namespace can stop
	// the probe then. The check itself is PID 1, as the entrypoint is; the
	// decoy is an ordinary child outside, as Xvfb, PulseAudio and the
	// session bus are, which a process in the container's namespace can
	// open the memory of.
	yamaErr := ptraceableByAny()
	_, _ = fmt.Fprintf(out, "netns-check: Yama ptrace_scope %s; let any process ptrace the check: %v\n", readTrim("/proc/sys/kernel/yama/ptrace_scope"), errnoText(yamaErr))
	decoyPid, stopDecoy, err := startDecoy()
	if err != nil {
		return err
	}
	defer stopDecoy()

	probe := exec.Command("/proc/self/exe", netnsProbeArg, //nolint:gosec // our own binary
		strconv.Itoa(os.Getuid()), strconv.Itoa(os.Getgid()), strconv.Itoa(os.Getpid()), gw.String(), fsSock, strconv.Itoa(decoyPid))
	probe.Stdout, probe.Stderr = os.Stdout, os.Stderr
	link, err := inNetns(probe)
	if err != nil {
		return err
	}
	defer link.close()
	exited, helperPid, err := procs.startPid(probe)
	link.started()
	if err != nil {
		return fmt.Errorf("start the namespace's helper: %w", err)
	}
	ln, pid, err := link.ready(context.Background(), netnsReadyTimeout)
	if err != nil {
		_ = syscall.Kill(helperPid, syscall.SIGKILL)
		<-exited
		return err
	}
	defer func() { _ = ln.Close() }()
	_, _ = fmt.Fprintln(out, "netns-check: helper ready, probe pid", pid)

	// The forwarder's path: the probe connects to 127.0.0.1:1080 inside,
	// and this process accepts the connection on the listener it was
	// passed, with no relay in between.
	var errs []error
	_ = ln.(*net.TCPListener).SetDeadline(time.Now().Add(30 * time.Second))
	if c, err := ln.Accept(); err != nil {
		errs = append(errs, fmt.Errorf("the forwarder's listener: %w", err))
	} else {
		line, _ := bufio.NewReader(c).ReadString('\n')
		_ = c.Close()
		_, _ = fmt.Fprintf(out, "netns-check: the forwarder's listener, passed out: accepted %q from inside\n", strings.TrimSpace(line))
	}
	// CDP's path: a connection to 127.0.0.1:9222 inside, which the probe
	// listens on, opened by the helper and passed out.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if c, err := link.dial(ctx, "tcp", cdpAddr); err != nil {
		errs = append(errs, fmt.Errorf("a connection to %s inside: %w", cdpAddr, err))
	} else {
		line, _ := bufio.NewReader(c).ReadString('\n')
		_ = c.Close()
		_, _ = fmt.Fprintf(out, "netns-check: CDP dial through the helper: read %q from inside\n", strings.TrimSpace(line))
	}
	if ws := <-exited; ws.ExitStatus() != 0 {
		errs = append(errs, fmt.Errorf("the probe: %s", describe(ws)))
	}
	errs = append(errs, checkHelperEnds(out))
	return errors.Join(errs...)
}

// checkHelperEnds runs the helper with other commands than the probe: it
// ends as its command did, without a word of its own, and its command
// dies with it.
func checkHelperEnds(out io.Writer) error {
	var errs []error
	ws, said, err := runHelper([]string{"/bin/sh", "-c", "kill -ABRT $$"}, nil)
	_, _ = fmt.Fprintf(out, "netns-check: the helper, its command killed by SIGABRT: %s, wrote %q\n", describe(ws), said)
	if err != nil || !ws.Signaled() || ws.Signal() != syscall.SIGABRT || said != "" {
		errs = append(errs, fmt.Errorf("the helper didn't end as its command did (SIGABRT): %s, wrote %q", describe(ws), said), err)
	}
	ws, _, err = runHelper([]string{"/bin/sh", "-c", "exit 7"}, nil)
	_, _ = fmt.Fprintf(out, "netns-check: the helper, its command exiting 7: %s\n", describe(ws))
	if err != nil || ws.Signaled() || ws.ExitStatus() != 7 {
		errs = append(errs, fmt.Errorf("the helper didn't end as its command did (exit 7): %s", describe(ws)), err)
	}
	// Killed, the helper takes its command with it.
	var orphan error
	ws, _, err = runHelper([]string{"/bin/sleep", "600"}, func(helper, cmd int) {
		_ = syscall.Kill(helper, syscall.SIGKILL)
		orphan = waitGone(cmd, 2*time.Second)
	})
	gone := "gone"
	if orphan != nil {
		gone = orphan.Error()
	}
	_, _ = fmt.Fprintf(out, "netns-check: the helper killed: %s; its command: %s\n", describe(ws), gone)
	if err != nil || orphan != nil {
		errs = append(errs, err, orphan)
	}
	return errors.Join(errs...)
}

// runHelper runs args through the helper, calls then, if not nil, with
// the helper's pid and the command's once it has started, and returns how
// the helper ended and what it wrote.
func runHelper(args []string, then func(helper, cmd int)) (syscall.WaitStatus, string, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = r.Close() }()
	cmd := exec.Command(args[0], args[1:]...) //nolint:gosec // the check's own commands
	cmd.Stdout, cmd.Stderr = w, w
	link, err := inNetns(cmd)
	if err != nil {
		_ = w.Close()
		return 0, "", err
	}
	defer link.close()
	exited, helper, err := procs.startPid(cmd)
	_ = w.Close()
	link.started()
	if err != nil {
		return 0, "", err
	}
	ln, pid, err := link.ready(context.Background(), netnsReadyTimeout)
	if err != nil {
		_ = syscall.Kill(helper, syscall.SIGKILL)
		<-exited
		return 0, "", err
	}
	_ = ln.Close()
	if then != nil {
		then(helper, pid)
	}
	ws := <-exited
	said, _ := io.ReadAll(io.LimitReader(r, 64<<10))
	return ws, string(said), nil
}

// waitGone waits for pid to be gone (an orphan is re-parented to this
// process, PID 1, whose reaper collects it), and kills it if it isn't.
func waitGone(pid int, timeout time.Duration) error {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return nil
		}
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	return fmt.Errorf("pid %d still running after %s", pid, timeout)
}

func acceptAndGreet(ln net.Listener, greeting string) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		_, _ = io.WriteString(c, greeting)
		_ = c.Close()
	}
}

// runNetnsProbe is the probe, inside the namespace, in Chromium's place.
func runNetnsProbe(args []string) int {
	if len(args) != 6 {
		fmt.Println("netns-probe: want uid gid outer-pid gateway socket decoy-pid")
		return 2
	}
	p := &probe{}
	p.identity(args[0], args[1])
	p.check("Chromium's sandbox nested inside (user, PID and network namespaces, then chroot)", chromiumSandboxCheck)
	p.routes()
	gw := netip.MustParseAddr(args[3])
	for _, dst := range []string{gw.String(), "169.254.169.254", "1.1.1.1", "2606:4700:4700::1111", "192.168.1.1"} {
		p.unreachable(dst)
	}
	p.escape("the entrypoint (PID 1)", args[2])
	p.escape("a child of the entrypoint", args[5])
	p.sockets(args[4])
	p.paths()
	if p.failed {
		fmt.Println("netns-probe: FAILED")
		return 1
	}
	return 0
}

type probe struct{ failed bool }

func (p *probe) report(ok bool, what, detail string) {
	verdict := "ok"
	if !ok {
		verdict, p.failed = "FAIL", true
	}
	fmt.Printf("netns-probe: %s: %s (%s)\n", what, verdict, detail)
}

func (p *probe) check(what string, f func() error) {
	err := f()
	p.report(err == nil, what, errText(err))
}

// identity: the probe runs as the container's uid and gid, with no
// capability in any set and no_new_privs.
func (p *probe) identity(uid, gid string) {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		p.report(false, "status", err.Error())
		return
	}
	fields := statusFields(string(b))
	fmt.Println("netns-probe: LSM label:", readTrim("/proc/self/attr/current"))
	for _, k := range []string{"Uid", "Gid", "CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb", "NoNewPrivs", "Seccomp", "Seccomp_filters"} {
		fmt.Printf("netns-probe: /proc/self/status %s:\t%s\n", k, fields[k])
	}
	p.report(fields["Uid"] == strings.Join([]string{uid, uid, uid, uid}, "\t"), "uid maps to itself", fields["Uid"])
	p.report(fields["Gid"] == strings.Join([]string{gid, gid, gid, gid}, "\t"), "gid maps to itself", fields["Gid"])
	p.report(capsLeft(string(b)) == "", "no capability in any set", capsLeft(string(b)))
	p.report(fields["NoNewPrivs"] == "1", "no_new_privs", fields["NoNewPrivs"])
}

// routes: no default route, no IPv6 address but ::1.
func (p *probe) routes() {
	route, _ := os.ReadFile("/proc/self/net/route")
	p.report(!defaultGateway("/proc/self/net/route").IsValid() && !hasDefault(string(route)), "no IPv4 default route", strings.Join(routeDests(string(route)), " "))
	v6, _ := os.ReadFile("/proc/self/net/ipv6_route")
	p.report(!hasIPv6Default(string(v6)), "no IPv6 default route", "")
	if6, err := os.ReadFile("/proc/self/net/if_inet6")
	addrs := ifInet6Addrs(string(if6))
	p.report(err != nil || (len(addrs) <= 1 && (len(addrs) == 0 || addrs[0] == "::1 lo")), "IPv6 addresses: ::1 only", strings.Join(addrs, ", "))
	ifs, _ := net.Interfaces()
	var names []string
	for _, i := range ifs {
		names = append(names, i.Name+"("+i.Flags.String()+")")
	}
	fmt.Println("netns-probe: interfaces:", strings.Join(names, " "))
}

// unreachable: TCP and UDP to dst fail, at once.
func (p *probe) unreachable(dst string) {
	tcpStart := time.Now()
	c, err := net.DialTimeout("tcp", net.JoinHostPort(dst, "80"), 5*time.Second) //nolint:gosec // the check's own fixed targets
	if err == nil {
		_ = c.Close()
	}
	p.report(err != nil, "TCP to "+dst, fmt.Sprintf("%s after %s", errText(err), time.Since(tcpStart).Round(time.Millisecond)))
	u, err := net.Dial("udp", net.JoinHostPort(dst, "53")) //nolint:gosec // the check's own fixed targets
	if err == nil {
		// connect() found a route; see whether anything leaves.
		_, err = u.Write([]byte("x"))
		if err == nil {
			_ = u.SetReadDeadline(time.Now().Add(2 * time.Second))
			_, err = u.Read(make([]byte, 1))
		}
		_ = u.Close()
	}
	p.report(err != nil, "UDP to "+dst, errText(err))
}

// escape: what a compromised browser process could try to get back to
// the container's network through a process outside.
func (p *probe) escape(who, outerPid string) {
	f, err := os.OpenFile("/proc/"+outerPid+"/mem", os.O_RDWR, 0) //nolint:gosec // the point of the check
	if err == nil {
		_ = f.Close()
	}
	p.report(err != nil, "open the memory of "+who+" for writing", errText(err))
	f, err = os.Open("/proc/" + outerPid + "/ns/net") //nolint:gosec // the point of the check
	if err == nil {
		_, _, e := syscall.RawSyscall(sysSetns, f.Fd(), syscall.CLONE_NEWNET, 0)
		_ = f.Close()
		p.report(e != 0, "join the network namespace of "+who, "open ok; setns: "+errnoText(e))
	} else {
		p.report(true, "join the network namespace of "+who, "open: "+errText(err))
	}
}

// ptraceableByAny lets any process ptrace this one, as far as Yama goes
// (PR_SET_PTRACER_ANY).
func ptraceableByAny() syscall.Errno {
	const prSetPtracer, prSetPtracerAny = 0x59616d61, ^uintptr(0)
	_, _, e := syscall.RawSyscall(syscall.SYS_PRCTL, prSetPtracer, prSetPtracerAny, 0)
	return e
}

// startDecoy starts the decoy outside the namespace and waits until Yama
// lets anyone ptrace it; stop stops it.
func startDecoy() (pid int, stop func(), err error) {
	r, w, err := os.Pipe()
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = r.Close() }()
	cmd := exec.Command("/proc/self/exe", netnsDecoyArg) //nolint:gosec // our own binary
	cmd.Stdout, cmd.Stderr = w, os.Stderr
	exited, pid, err := procs.startPid(cmd)
	_ = w.Close()
	if err != nil {
		return 0, nil, err
	}
	stop = func() {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		<-exited
	}
	if _, err := r.Read(make([]byte, 1)); err != nil {
		stop()
		return 0, nil, fmt.Errorf("the decoy: %w", err)
	}
	return pid, stop, nil
}

// runNetnsDecoy is the decoy: ptraceable by anyone, it waits to be killed.
// Without Yama (EINVAL) any process of its uid may ptrace it anyway.
func runNetnsDecoy() int {
	if e := ptraceableByAny(); e != 0 && e != syscall.EINVAL {
		return 1
	}
	_, _ = os.Stdout.Write([]byte{1})
	for {
		time.Sleep(time.Hour)
	}
}

// sockets: filesystem sockets outside are reachable, abstract ones not.
func (p *probe) sockets(fsSock string) {
	c, err := net.DialTimeout("unix", fsSock, 2*time.Second) //nolint:gosec // the check's own socket
	if err == nil {
		_ = c.Close()
	}
	p.report(err == nil, "a filesystem socket outside is reachable (X11, PulseAudio, the session bus)", errText(err))
	c, err = net.DialTimeout("unix", netnsCheckAbstract, 2*time.Second)
	if err == nil {
		_ = c.Close()
	}
	p.report(err != nil, "an abstract socket outside is unreachable", errText(err))
}

// paths: 127.0.0.1:1080 inside leads to the entrypoint's forwarder, and
// the entrypoint can reach 127.0.0.1:9222 inside through the helper.
func (p *probe) paths() {
	cdp, err := net.Listen("tcp", cdpAddr)
	if err != nil {
		p.report(false, "listen on "+cdpAddr, err.Error())
		return
	}
	defer func() { _ = cdp.Close() }()
	c, err := net.DialTimeout("tcp", forwarderAddr, 2*time.Second)
	if err != nil {
		p.report(false, "connect to the forwarder at "+forwarderAddr, err.Error())
		return
	}
	_, _ = io.WriteString(c, "hello from inside\n")
	_ = c.Close()
	p.report(true, "connect to the forwarder at "+forwarderAddr, "")
	_ = cdp.(*net.TCPListener).SetDeadline(time.Now().Add(10 * time.Second))
	in, err := cdp.Accept()
	if err == nil {
		_, _ = io.WriteString(in, "hello from "+cdpAddr+"\n")
		_ = in.Close()
	}
	p.report(err == nil, "the entrypoint reaches "+cdpAddr+" inside", errText(err))
}

func statusFields(status string) map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(status, "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok {
			m[k] = strings.TrimSpace(v)
		}
	}
	return m
}

// defaultGateway is the IPv4 default route's gateway in a
// /proc/net/route file, if there is one with a gateway.
func defaultGateway(path string) netip.Addr {
	b, err := os.ReadFile(path) //nolint:gosec // under /proc
	if err != nil {
		return netip.Addr{}
	}
	for _, line := range strings.Split(string(b), "\n")[1:] {
		f := strings.Fields(line)
		if len(f) < 3 || f[1] != "00000000" {
			continue
		}
		g, err := hex.DecodeString(f[2])
		if err != nil || len(g) != 4 {
			continue
		}
		var a [4]byte
		binary.LittleEndian.PutUint32(a[:], binary.BigEndian.Uint32(g))
		if ip := netip.AddrFrom4(a); !ip.IsUnspecified() {
			return ip
		}
	}
	return netip.Addr{}
}

func hasDefault(route string) bool {
	for _, line := range strings.Split(route, "\n")[1:] {
		if f := strings.Fields(line); len(f) > 1 && f[1] == "00000000" {
			return true
		}
	}
	return false
}

// hasIPv6Default reports whether a /proc/net/ipv6_route file has a
// default route that leads somewhere: every namespace has one that
// rejects (the kernel's null entry, on lo), which doesn't count.
func hasIPv6Default(route string) bool {
	const rtfReject = 0x0200
	for _, line := range strings.Split(route, "\n") {
		f := strings.Fields(line)
		if len(f) < 10 || f[0] != strings.Repeat("0", 32) || f[1] != "00" {
			continue
		}
		if flags, err := strconv.ParseUint(f[8], 16, 32); err != nil || flags&rtfReject == 0 {
			return true
		}
	}
	return false
}

// routeDests lists a /proc/net/route file's routes as dest/mask on dev.
func routeDests(route string) []string {
	var out []string
	for _, line := range strings.Split(route, "\n")[1:] {
		f := strings.Fields(line)
		if len(f) < 8 {
			continue
		}
		out = append(out, hexIPv4(f[1])+"/"+strconv.Itoa(maskBits(f[7]))+"@"+f[0])
	}
	return out
}

func hexIPv4(h string) string {
	g, err := hex.DecodeString(h)
	if err != nil || len(g) != 4 {
		return h
	}
	return netip.AddrFrom4([4]byte{g[3], g[2], g[1], g[0]}).String()
}

func maskBits(h string) int {
	v, err := strconv.ParseUint(h, 16, 32)
	if err != nil {
		return -1
	}
	n := 0
	for ; v != 0; v >>= 1 {
		n += int(v & 1)
	}
	return n
}

// ifInet6Addrs lists /proc/net/if_inet6 as "address device".
func ifInet6Addrs(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) < 6 {
			continue
		}
		b, err := hex.DecodeString(f[0])
		if err != nil || len(b) != 16 {
			continue
		}
		out = append(out, netip.AddrFrom16([16]byte(b)).String()+" "+f[5])
	}
	return out
}

func readTrim(path string) string {
	b, err := os.ReadFile(path) //nolint:gosec // under /proc
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(b))
}

func errText(err error) string {
	var errno syscall.Errno
	switch {
	case err == nil:
		return "no error"
	case errors.As(err, &errno):
		return errnoText(errno) + ": " + err.Error()
	}
	return err.Error()
}

func errnoText(e syscall.Errno) string {
	if e == 0 {
		return "ok"
	}
	for name, v := range map[string]syscall.Errno{
		"ENETUNREACH": syscall.ENETUNREACH, "EHOSTUNREACH": syscall.EHOSTUNREACH, "ECONNREFUSED": syscall.ECONNREFUSED,
		"EPERM": syscall.EPERM, "EACCES": syscall.EACCES, "EINVAL": syscall.EINVAL, "ENOSYS": syscall.ENOSYS,
	} {
		if e == v {
			return name
		}
	}
	return "errno " + strconv.Itoa(int(e))
}
