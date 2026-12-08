package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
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

// The socket pair's protocol, both ends in this process: the helper's
// ready message with the forwarder's listener, then dials.
func TestNetnsLinkReadyAndDial(t *testing.T) {
	link, err := inNetns(exec.Command("/bin/true"))
	if err != nil {
		t.Fatal(err)
	}
	defer link.close()
	c, err := net.FileConn(link.child)
	if err != nil {
		t.Fatal(err)
	}
	helper := c.(*net.UnixConn)
	defer func() { _ = helper.Close() }()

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
	ln, pid, err := link.ready(time.Second)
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
	for _, msg := range []string{"ready", "ready x", "ready -1", "hello 12"} {
		link, err := inNetns(exec.Command("/bin/true"))
		if err != nil {
			t.Fatal(err)
		}
		c, _ := net.FileConn(link.child)
		helper := c.(*net.UnixConn)
		r, w, _ := os.Pipe()
		_, _, _ = helper.WriteMsgUnix([]byte(msg), syscall.UnixRights(int(r.Fd())), nil)
		if _, _, err := link.ready(time.Second); err == nil {
			t.Errorf("%q: accepted", msg)
		}
		_ = r.Close()
		_ = w.Close()
		_ = helper.Close()
		link.close()
	}
	// The helper exiting before it is ready.
	link, _ := inNetns(exec.Command("/bin/true"))
	link.started()
	if _, _, err := link.ready(time.Second); err == nil {
		t.Error("ready with the helper gone")
	}
	link.close()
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
	if err := checkNoCapabilities(dir); err != nil {
		t.Fatal(err)
	}
	write("3", strings.Replace(zero, "CapAmb:\t0", "CapAmb:\t1000", 1))
	if err := checkNoCapabilities(dir); err == nil || !strings.Contains(err.Error(), "thread 3") {
		t.Errorf("a thread with an ambient capability: %v", err)
	}
}

func TestRtattrPadding(t *testing.T) {
	a := rtattr(3, []byte("eth0\x00"))
	if len(a) != 12 || binary.NativeEndian.Uint16(a[0:]) != 9 || binary.NativeEndian.Uint16(a[2:]) != 3 || string(a[4:9]) != "eth0\x00" {
		t.Errorf("rtattr = %v", a)
	}
}

func TestNlMessage(t *testing.T) {
	m := nlMessage(syscall.RTM_NEWLINK, syscall.NLM_F_REQUEST, 7, ifinfomsg(5, syscall.IFF_UP, syscall.IFF_UP))
	msgs, err := syscall.ParseNetlinkMessage(m)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("ParseNetlinkMessage: %v %v", msgs, err)
	}
	h := msgs[0].Header
	if h.Type != syscall.RTM_NEWLINK || h.Seq != 7 || int(h.Len) != len(m) {
		t.Errorf("header = %+v", h)
	}
	d := msgs[0].Data
	if binary.NativeEndian.Uint32(d[4:]) != 5 || binary.NativeEndian.Uint32(d[8:]) != syscall.IFF_UP || binary.NativeEndian.Uint32(d[12:]) != syscall.IFF_UP {
		t.Errorf("ifinfomsg = %v", d)
	}
}

func TestNlAck(t *testing.T) {
	errMsg := func(seq uint32, code int32) []byte {
		body := make([]byte, 4+syscall.NLMSG_HDRLEN)
		binary.NativeEndian.PutUint32(body, uint32(code))
		return nlMessage(syscall.NLMSG_ERROR, 0, seq, body)
	}
	if done, err := nlAck(errMsg(3, 0), 3); !done || err != nil {
		t.Errorf("ack: %v %v", done, err)
	}
	if done, err := nlAck(errMsg(3, -int32(syscall.EEXIST)), 3); !done || !errors.Is(err, syscall.EEXIST) {
		t.Errorf("EEXIST: %v %v", done, err)
	}
	if done, _ := nlAck(errMsg(2, 0), 3); done {
		t.Error("took another request's ack")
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
