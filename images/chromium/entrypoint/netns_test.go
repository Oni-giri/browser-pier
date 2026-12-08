package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// runInsideTestArg runs the helper's last part, runInside, in a child of
// the test binary, without the namespace a test can't make.
const runInsideTestArg = "netns-run-inside-test"

// TestMain lets the test binary stand in for the entrypoint where a test
// runs it as the helper (/proc/self/exe is the test binary).
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case netnsExecArg, sandboxNestedArg:
			main()
		case runInsideTestArg:
			os.Exit(runInsideForTest(os.Args[2:]))
		}
	}
	os.Exit(m.Run())
}

func runInsideForTest(args []string) int {
	f := os.NewFile(netnsCtlFd, "netns-ctl")
	c, err := net.FileConn(f)
	_ = f.Close()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	lnFile, err := ln.(*net.TCPListener).File()
	_ = ln.Close()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Fprintln(os.Stderr, runInside(c.(*net.UnixConn), lnFile, args))
	return 1
}

func TestNetnsAttr(t *testing.T) {
	a := netnsAttr(1000, 1001)
	if a.Cloneflags != syscall.CLONE_NEWUSER|syscall.CLONE_NEWNET {
		t.Errorf("Cloneflags = %#x, want only CLONE_NEWUSER|CLONE_NEWNET", a.Cloneflags)
	}
	// Identity maps, never root: Chromium refuses to sandbox itself as root.
	if len(a.UidMappings) != 1 || a.UidMappings[0] != (syscall.SysProcIDMap{ContainerID: 1000, HostID: 1000, Size: 1}) {
		t.Errorf("UidMappings = %+v", a.UidMappings)
	}
	if len(a.GidMappings) != 1 || a.GidMappings[0] != (syscall.SysProcIDMap{ContainerID: 1001, HostID: 1001, Size: 1}) {
		t.Errorf("GidMappings = %+v", a.GidMappings)
	}
	if a.GidMappingsEnableSetgroups {
		t.Error("setgroups must stay denied")
	}
	if len(a.AmbientCaps) != 2 || a.AmbientCaps[0] != capNetAdmin || a.AmbientCaps[1] != capSetpcap {
		t.Errorf("AmbientCaps = %v, want CAP_NET_ADMIN and CAP_SETPCAP only", a.AmbientCaps)
	}
}

func TestInNetnsRewritesCommand(t *testing.T) {
	cmd := exec.Command("/usr/lib/chromium/chromium", "--a", "--b")
	link, err := inNetns(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer link.close()
	if cmd.Path != "/proc/self/exe" {
		t.Errorf("Path = %q", cmd.Path)
	}
	want := []string{"browserpier-entrypoint", netnsExecArg, "/usr/lib/chromium/chromium", "--a", "--b"}
	if strings.Join(cmd.Args, " ") != strings.Join(want, " ") {
		t.Errorf("Args = %q, want %q", cmd.Args, want)
	}
	if len(cmd.ExtraFiles) != 1 || cmd.ExtraFiles[0] != link.child {
		t.Errorf("ExtraFiles = %v, want the helper's end as fd 3", cmd.ExtraFiles)
	}
}

// The helper's socket must be fd 3: a command with extra files of its
// own would move it.
func TestInNetnsRefusesExtraFiles(t *testing.T) {
	cmd := exec.Command("/bin/true")
	cmd.ExtraFiles = []*os.File{os.Stdin}
	if link, err := inNetns(cmd); err == nil {
		link.close()
		t.Fatal("accepted a command with extra files")
	}
}

// fakeHelper is the helper's end of a link, in this process.
func fakeHelper(t *testing.T) (*netnsLink, *net.UnixConn) {
	t.Helper()
	link, err := inNetns(exec.Command("/bin/true"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.FileConn(link.child)
	if err != nil {
		t.Fatal(err)
	}
	link.started()
	t.Cleanup(func() {
		_ = c.Close()
		link.close()
	})
	return link, c.(*net.UnixConn)
}

// The socket pair's protocol, both ends in this process: the helper's
// ready message with the forwarder's listener, then dials.
func TestNetnsLinkReadyAndDial(t *testing.T) {
	link, helper := fakeHelper(t)
	fwd, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f, err := fwd.(*net.TCPListener).File()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := helper.WriteMsgUnix([]byte("ready 4242"), syscall.UnixRights(int(f.Fd())), nil); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	ln, pid, err := link.ready(context.Background(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	if pid != 4242 {
		t.Errorf("pid = %d", pid)
	}
	// What connects to the helper's listener is accepted on the one passed.
	go func() {
		if c, err := net.Dial("tcp", fwd.Addr().String()); err == nil {
			_, _ = io.WriteString(c, "through\n")
			_ = c.Close()
		}
	}()
	_ = fwd.Close()
	in, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	if line, _ := bufio.NewReader(in).ReadString('\n'); line != "through\n" {
		t.Errorf("read %q through the passed listener", line)
	}
	_ = in.Close()

	cdp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cdp.Close() }()
	go acceptAndGreet(cdp, "cdp\n")
	go serveDials(helper, cdp.Addr().String())
	for range 3 {
		conn, err := link.dial(context.Background(), "tcp", cdpAddr)
		if err != nil {
			t.Fatal(err)
		}
		if line, _ := bufio.NewReader(conn).ReadString('\n'); line != "cdp\n" {
			t.Errorf("read %q through a passed connection", line)
		}
		_ = conn.Close()
	}
	if _, err := link.dial(context.Background(), "tcp", "10.0.0.1:80"); err == nil {
		t.Error("dialled an address other than CDP's")
	}
	_ = cdp.Close()
	if _, err := link.dial(context.Background(), "tcp", cdpAddr); err == nil || !strings.Contains(err.Error(), "inside the namespace") {
		t.Errorf("dial with nothing listening: %v", err)
	}
}

func TestNetnsLinkReadyRefusesOtherMessages(t *testing.T) {
	for _, msg := range []string{"ready", "ready x", "ready -1", "hello 12", "err no"} {
		link, helper := fakeHelper(t)
		r, w, _ := os.Pipe()
		_, _, _ = helper.WriteMsgUnix([]byte(msg), syscall.UnixRights(int(r.Fd())), nil)
		if _, _, err := link.ready(context.Background(), time.Second); err == nil {
			t.Errorf("%q: accepted", msg)
		}
		_ = r.Close()
		_ = w.Close()
	}
	// The helper exiting before it is ready.
	link, helper := fakeHelper(t)
	_ = helper.Close()
	if _, _, err := link.ready(context.Background(), time.Second); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Errorf("ready with the helper gone: %v", err)
	}
}

// A helper that couldn't set the namespace up says why, and ready says it.
func TestNetnsLinkReadyReportsTheHelpersError(t *testing.T) {
	link, helper := fakeHelper(t)
	_, _ = helper.Write([]byte("err create veth eth0/eth1: operation not supported"))
	_, _, err := link.ready(context.Background(), time.Second)
	if err == nil || err.Error() != "netns helper: create veth eth0/eth1: operation not supported" {
		t.Errorf("ready = %v", err)
	}
}

// A stop while ready waits ends the wait at once, with no deadline set,
// and leaves no deadline behind for the next exchange.
func TestNetnsLinkReadyEndsOnCancel(t *testing.T) {
	link, helper := fakeHelper(t)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	if _, _, err := link.ready(ctx, time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("ready = %v, want context.Canceled", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("ready took %s to see the cancellation", d)
	}
	r, w, _ := os.Pipe()
	defer func() { _ = r.Close(); _ = w.Close() }()
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		time.Sleep(100 * time.Millisecond)
		_, _, _ = helper.WriteMsgUnix([]byte("ready 7"), syscall.UnixRights(int(r.Fd())), nil)
	}()
	defer func() { <-sent }()
	// A pipe isn't a listener, so this ready fails, but on the message,
	// not on a deadline left over.
	if _, _, err := link.ready(context.Background(), time.Second); err == nil || !strings.Contains(err.Error(), "listener") {
		t.Errorf("ready after a cancelled one = %v", err)
	}
}

// greeter is a connected socket whose far end, kept here, says what it is.
func greeter(t *testing.T, name string) (passed *os.File, far *os.File) {
	t.Helper()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC|syscall.SOCK_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	passed, far = os.NewFile(uintptr(fds[0]), "passed"), os.NewFile(uintptr(fds[1]), "far")
	if _, err := far.WriteString(name + "\n"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = far.Close() })
	return passed, far
}

// closedEverywhere reports whether every copy of the socket whose far end
// is far has been closed: far then reads EOF, or ECONNRESET for the
// greeting left unread, rather than waiting.
func closedEverywhere(far *os.File) bool {
	_ = far.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err := io.ReadAll(far)
	return err == nil || errors.Is(err, syscall.ECONNRESET)
}

// A reply that comes after its dial was given up on, by timeout or by
// cancellation, isn't taken for the next dial's: the next dial gets its
// own connection, and the late one is closed.
func TestNetnsDialResyncsAfterGivingUp(t *testing.T) {
	for _, how := range []string{"timeout", "cancel"} {
		t.Run(how, func(t *testing.T) {
			link, helper := fakeHelper(t)
			requests := make(chan string, 4)
			go func() {
				buf := make([]byte, netnsMaxMsg)
				for {
					n, err := helper.Read(buf)
					if err != nil {
						close(requests)
						return
					}
					requests <- string(buf[:n])
				}
			}()
			var ctx context.Context
			var cancel context.CancelFunc
			if how == "timeout" {
				ctx, cancel = context.WithTimeout(context.Background(), 100*time.Millisecond)
			} else {
				ctx, cancel = context.WithCancel(context.Background())
				time.AfterFunc(100*time.Millisecond, cancel)
			}
			defer cancel()
			if _, err := link.dial(ctx, "tcp", cdpAddr); err == nil {
				t.Fatal("the first dial got a connection no one sent")
			}
			first := <-requests
			if id, timeout, ok := parseDialRequest(first); !ok || id != 1 || timeout > netnsMaxDial {
				t.Fatalf("first request %q", first)
			}
			if how == "timeout" {
				if _, timeout, _ := parseDialRequest(first); timeout > 100*time.Millisecond {
					t.Errorf("first request %q asks for longer than the caller's deadline", first)
				}
			}
			late, lateFar := greeter(t, "late")
			if _, _, err := helper.WriteMsgUnix([]byte("ok 1"), syscall.UnixRights(int(late.Fd())), nil); err != nil {
				t.Fatal(err)
			}
			_ = late.Close()

			done := make(chan net.Conn, 1)
			go func() {
				c, err := link.dial(context.Background(), "tcp", cdpAddr)
				if err != nil {
					t.Error(err)
				}
				done <- c
			}()
			second := <-requests
			if id, _, ok := parseDialRequest(second); !ok || id != 2 {
				t.Fatalf("second request %q", second)
			}
			own, _ := greeter(t, "own")
			if _, _, err := helper.WriteMsgUnix([]byte("ok 2"), syscall.UnixRights(int(own.Fd())), nil); err != nil {
				t.Fatal(err)
			}
			_ = own.Close()
			c := <-done
			if c == nil {
				return
			}
			defer func() { _ = c.Close() }()
			if line, _ := bufio.NewReader(c).ReadString('\n'); line != "own\n" {
				t.Errorf("the second dial got %q, want its own connection", line)
			}
			if !closedEverywhere(lateFar) {
				t.Error("the late connection was left open")
			}
		})
	}
}

// A reply to a dial not asked for yet is a broken helper, not a reply to
// skip; one without its connection, or "ok" with an error, likewise.
func TestNetnsDialRefusesBadReplies(t *testing.T) {
	for _, reply := range []string{"ok 2", "ok 1 extra", "err 1", "nope 1", "ok one"} {
		link, helper := fakeHelper(t)
		go func() {
			buf := make([]byte, netnsMaxMsg)
			if _, err := helper.Read(buf); err == nil {
				_, _ = helper.Write([]byte(reply))
			}
		}()
		if c, err := link.dial(context.Background(), "tcp", cdpAddr); err == nil {
			_ = c.Close()
			t.Errorf("%q: accepted", reply)
		}
	}
}

func TestParseDialMessages(t *testing.T) {
	if id, d, ok := parseDialRequest("dial 3 250"); !ok || id != 3 || d != 250*time.Millisecond {
		t.Errorf("dial 3 250 = %d %s %v", id, d, ok)
	}
	if _, d, ok := parseDialRequest("dial 3 999999"); !ok || d != netnsMaxDial {
		t.Errorf("a long timeout isn't capped: %s %v", d, ok)
	}
	for _, bad := range []string{"dial", "dial 0 5", "dial 1 0", "dial 1 -3", "dial x 5", "dial 1 5 6", "call 1 5"} {
		if _, _, ok := parseDialRequest(bad); ok {
			t.Errorf("%q accepted", bad)
		}
	}
	if r, ok := parseDialReply("ok 9"); !ok || r != (dialReply{id: 9, ok: true}) {
		t.Errorf("ok 9 = %+v %v", r, ok)
	}
	if r, ok := parseDialReply("err 9 dial tcp: connection refused"); !ok || r != (dialReply{id: 9, why: "dial tcp: connection refused"}) {
		t.Errorf("err 9 = %+v %v", r, ok)
	}
}

func fdFlags(t *testing.T, f *os.File) uintptr {
	t.Helper()
	flags, _, e := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_GETFD, 0)
	if e != 0 {
		t.Fatal(e)
	}
	return flags
}

// A descriptor received is close-on-exec from the start, so no command
// started meanwhile inherits it.
func TestRecvFileIsCloseOnExec(t *testing.T) {
	link, helper := fakeHelper(t)
	r, w, _ := os.Pipe()
	defer func() { _ = r.Close(); _ = w.Close() }()
	_, _, _ = helper.WriteMsgUnix([]byte("x"), syscall.UnixRights(int(r.Fd())), nil)
	msg, f, err := recvFile(link.conn)
	if err != nil || f == nil || msg != "x" {
		t.Fatalf("recvFile = %q %v %v", msg, f, err)
	}
	defer func() { _ = f.Close() }()
	if fdFlags(t, f)&syscall.FD_CLOEXEC == 0 {
		t.Error("received descriptor isn't close-on-exec")
	}
}

// A message with more than one descriptor, or longer than the buffer, is
// refused, with every descriptor it carried closed.
func TestRecvFileClosesWhatItRefuses(t *testing.T) {
	link, helper := fakeHelper(t)
	a, farA := greeter(t, "a")
	b, farB := greeter(t, "b")
	if _, _, err := helper.WriteMsgUnix([]byte("two"), syscall.UnixRights(int(a.Fd()), int(b.Fd())), nil); err != nil {
		t.Fatal(err)
	}
	_ = a.Close()
	_ = b.Close()
	if _, f, err := recvFile(link.conn); err == nil {
		closeFile(f)
		t.Fatal("accepted two descriptors")
	}
	if !closedEverywhere(farA) || !closedEverywhere(farB) {
		t.Error("a refused descriptor was left open")
	}

	c, farC := greeter(t, "c")
	if _, _, err := helper.WriteMsgUnix([]byte(strings.Repeat("x", netnsMaxMsg+1)), syscall.UnixRights(int(c.Fd())), nil); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if _, f, err := recvFile(link.conn); err == nil || !strings.Contains(err.Error(), "cut short") {
		closeFile(f)
		t.Fatalf("a message too long: %v", err)
	}
	if !closedEverywhere(farC) {
		t.Error("the descriptor of a message cut short was left open")
	}

	// A message with none is fine, without a file.
	_, _ = helper.Write([]byte("err why"))
	if msg, f, err := recvFile(link.conn); err != nil || f != nil || msg != "err why" {
		t.Errorf("recvFile = %q %v %v", msg, f, err)
	}
}

// helperForTest starts runInside in a child running args, without
// namespaces, and waits for it to be ready.
func helperForTest(t *testing.T, args ...string) (helper, pid int, exited <-chan syscall.WaitStatus, out *os.File) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	cmd := exec.Command("/bin/true", args...)
	cmd.Stdout, cmd.Stderr = w, w
	link, err := inNetns(cmd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(link.close)
	cmd.Args = append([]string{"test", runInsideTestArg}, args...)
	cmd.SysProcAttr = nil
	exited, helper, err = procs.startPid(cmd)
	_ = w.Close()
	link.started()
	if err != nil {
		t.Fatal(err)
	}
	ln, pid, err := link.ready(context.Background(), 10*time.Second)
	if err != nil {
		_ = syscall.Kill(helper, syscall.SIGKILL)
		<-exited
		t.Fatal(err)
	}
	_ = ln.Close()
	return helper, pid, exited, r
}

// The helper ends as its command did: the same exit status, or killed by
// the same signal, SIGABRT included, which Go's runtime would otherwise
// take for its own crash (a stack trace, exit status 2).
func TestHelperEndsAsItsCommand(t *testing.T) {
	for _, c := range []struct {
		script string
		want   string
	}{
		{"exit 7", "exit status 7"},
		{"exit 0", "exit status 0"},
		{"kill -ABRT $$", "killed by aborted"},
		{"kill -SEGV $$", "killed by segmentation fault"},
		{"kill -KILL $$", "killed by killed"},
	} {
		_, _, exited, out := helperForTest(t, "/bin/sh", "-c", c.script)
		ws := <-exited
		said, _ := io.ReadAll(out)
		if describe(ws) != c.want || len(said) != 0 {
			t.Errorf("%q: helper %s, wrote %q; want %s, nothing written", c.script, describe(ws), said, c.want)
		}
	}
}

// The helper passes SIGTERM on, and ends as its command did.
func TestHelperPassesSIGTERMOn(t *testing.T) {
	helper, _, exited, _ := helperForTest(t, "/bin/sleep", "600")
	_ = syscall.Kill(helper, syscall.SIGTERM)
	select {
	case ws := <-exited:
		if describe(ws) != "killed by terminated" {
			t.Errorf("helper %s, want killed by terminated", describe(ws))
		}
	case <-time.After(10 * time.Second):
		_ = syscall.Kill(helper, syscall.SIGKILL)
		t.Fatal("the helper didn't end on SIGTERM")
	}
}

// Killed, the helper takes its command with it.
func TestHelperKilledTakesItsCommand(t *testing.T) {
	helper, pid, exited, _ := helperForTest(t, "/bin/sleep", "600")
	_ = syscall.Kill(helper, syscall.SIGKILL)
	<-exited
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		st, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		// Gone, or a zombie its new parent hasn't reaped yet.
		if err != nil || strings.Contains(string(st), ") Z ") {
			return
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("the command outlived the helper")
		}
	}
}

// The real helper, in a real namespace where the host allows one: it
// starts its command, or says why it couldn't, never just closing.
func TestNetnsHelperStartsOrSaysWhy(t *testing.T) {
	cmd := exec.Command("/bin/true")
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	link, err := inNetns(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer link.close()
	exited, helper, err := procs.startPid(cmd)
	link.started()
	if err != nil {
		t.Skipf("no user namespace here: %v", err)
	}
	ln, _, err := link.ready(context.Background(), 10*time.Second)
	if err != nil {
		_ = syscall.Kill(helper, syscall.SIGKILL)
		<-exited
		if strings.HasSuffix(err.Error(), "closed") || errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("the helper didn't say why it failed: %v", err)
		}
		t.Logf("no network namespace for Chromium here, as the helper says: %v", err)
		return
	}
	_ = ln.Close()
	if ws := <-exited; ws.ExitStatus() != 0 {
		t.Errorf("helper %s, want its command's exit status 0", describe(ws))
	}
}

func TestCapsLeft(t *testing.T) {
	none := "Name:\tx\nCapInh:\t0000000000000000\nCapPrm:\t0000000000000000\nCapEff:\t0000000000000000\nCapBnd:\t0000000000000000\nCapAmb:\t0000000000000000\n"
	if got := capsLeft(none); got != "" {
		t.Errorf("capsLeft(none) = %q", got)
	}
	if got := capsLeft(strings.Replace(none, "CapBnd:\t0000000000000000", "CapBnd:\t0000000000040000", 1)); got != "CapBnd:\t0000000000040000" {
		t.Errorf("capsLeft(bounding left) = %q", got)
	}
	if got := capsLeft("CapEff:\t0000000000000000\n"); got == "" {
		t.Error("a status missing sets passed")
	}
}

func TestCheckNoCapabilities(t *testing.T) {
	dir := t.TempDir()
	write := func(task, status string) {
		_ = os.MkdirAll(filepath.Join(dir, task), 0o755)
		_ = os.WriteFile(filepath.Join(dir, task, "status"), []byte(status), 0o600)
	}
	zero := "CapInh:\t0\nCapPrm:\t0\nCapEff:\t0\nCapBnd:\t0\nCapAmb:\t0\n"
	write("1", zero)
	write("2", zero)
	// A thread that has exited since the directory was read.
	_ = os.MkdirAll(filepath.Join(dir, "9"), 0o755)
	if err := checkNoCapabilities(dir); err != nil {
		t.Fatal(err)
	}
	write("3", strings.Replace(zero, "CapAmb:\t0", "CapAmb:\t1000", 1))
	if err := checkNoCapabilities(dir); err == nil || !strings.Contains(err.Error(), "thread 3") {
		t.Errorf("a thread with an ambient capability: %v", err)
	}
}

func TestDefaultGatewayAndRoutes(t *testing.T) {
	route := "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n" +
		"eth0\t00000000\t010011AC\t0003\t0\t0\t0\t00000000\t0\t0\t0\n" +
		"eth0\t000011AC\t00000000\t0001\t0\t0\t0\t0000FFFF\t0\t0\t0\n"
	path := filepath.Join(t.TempDir(), "route")
	_ = os.WriteFile(path, []byte(route), 0o600)
	if gw := defaultGateway(path); gw != netip.MustParseAddr("172.17.0.1") {
		t.Errorf("defaultGateway = %v", gw)
	}
	if !hasDefault(route) {
		t.Error("hasDefault = false")
	}
	if got := strings.Join(routeDests(route), " "); got != "0.0.0.0/0@eth0 172.17.0.0/16@eth0" {
		t.Errorf("routeDests = %q", got)
	}
	inside := "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n" +
		"eth0\t0001A8C0\t00000000\t0001\t0\t0\t0\t00FFFFFF\t0\t0\t0\n"
	if hasDefault(inside) {
		t.Error("hasDefault(inside) = true")
	}
}

func TestIfInet6Addrs(t *testing.T) {
	s := "00000000000000000000000000000001 01 80 10 80       lo\nfe80000000000000245845fffe006cbd 02 40 20 82   eth0\n"
	if got := strings.Join(ifInet6Addrs(s), ", "); got != "::1 lo, fe80::2458:45ff:fe00:6cbd eth0" {
		t.Errorf("ifInet6Addrs = %q", got)
	}
}

func TestHasIPv6Default(t *testing.T) {
	null := "00000000000000000000000000000000 00 00000000000000000000000000000000 00 00000000000000000000000000000000 ffffffff 00000001 00000000 00200200       lo\n"
	if hasIPv6Default(null) {
		t.Error("the kernel's reject route counted as a default route")
	}
	real := "00000000000000000000000000000000 00 00000000000000000000000000000000 00 fe800000000000000000000000000001 00000400 00000001 00000000 00450003     eth0\n"
	if !hasIPv6Default(null + real) {
		t.Error("a default route through a gateway didn't count")
	}
}
