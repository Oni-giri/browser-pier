package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/browsertest"
	"github.com/Oni-giri/browser-pier/internal/domainset"
)

// socksGet does what Chromium does: a SOCKS5 CONNECT to the forwarder by
// host name, then an HTTP request over it.
func socksGet(t *testing.T, fwdAddr, host string, port int) (string, error) {
	t.Helper()
	c, err := net.Dial("tcp", fwdAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_, _ = c.Write([]byte{0x05, 0x01, 0x00})
	if _, err := io.ReadFull(c, make([]byte, 2)); err != nil {
		return "", err
	}
	req := append([]byte{0x05, 0x01, 0x00, 0x03, byte(len(host))}, host...)
	req = binary.BigEndian.AppendUint16(req, uint16(port)) //nolint:gosec // test port
	_, _ = c.Write(req)
	reply := make([]byte, 10)
	if _, err := io.ReadFull(c, reply); err != nil {
		return "", err
	}
	if reply[1] != 0x00 {
		return "", io.ErrUnexpectedEOF
	}
	_, _ = io.WriteString(c, "GET / HTTP/1.1\r\nHost: "+host+"\r\nConnection: close\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return string(b), nil
}

func startForwarder(t *testing.T, upstream string, policy egressPolicy) *forwarder {
	t.Helper()
	var u *url.URL
	if upstream != "" {
		u, _ = url.Parse(upstream)
	}
	f, err := newForwarder(u, policy, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go f.serve(ln)
	fwdAddrs[f] = ln.Addr().String()
	return f
}

var fwdAddrs = map[*forwarder]string{}

func TestForwarderThroughUpstreams(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "hello") }))
	defer origin.Close()
	port, _ := strconv.Atoi(strings.Split(origin.Listener.Addr().String(), ":")[1])

	for name, mk := range map[string]func(*testing.T, string, string) *browsertest.Proxy{
		"http":   browsertest.NewConnectProxy,
		"socks5": browsertest.NewSOCKS5Proxy,
	} {
		t.Run(name, func(t *testing.T) {
			up := mk(t, "user", "p@ss:word")
			up.Alias("origin.test", "127.0.0.1")
			f := startForwarder(t, name+"://user:"+url.QueryEscape("p@ss:word")+"@"+up.Addr, egressPolicy{})
			body, err := socksGet(t, fwdAddrs[f], "origin.test", port)
			if err != nil || body != "hello" {
				t.Fatalf("through the forwarder: %q, %v", body, err)
			}
			// The upstream got the name, not an address: no local DNS.
			if got := up.Targets(); len(got) != 1 || got[0] != "origin.test:"+strconv.Itoa(port) {
				t.Fatalf("upstream saw %v", got)
			}
			deadline := time.Now().Add(5 * time.Second)
			for f.up.Load() == 0 || f.down.Load() == 0 {
				if time.Now().After(deadline) {
					t.Fatalf("traffic not counted: %d up, %d down", f.up.Load(), f.down.Load())
				}
				time.Sleep(10 * time.Millisecond)
			}

			bad := startForwarder(t, name+"://user:wrong@"+up.Addr, egressPolicy{})
			if _, err := socksGet(t, fwdAddrs[bad], "origin.test", port); err == nil {
				t.Fatal("wrong upstream credentials still got through")
			}
			if up.Denied() == 0 {
				t.Fatal("the upstream never saw the wrong credentials")
			}
		})
	}
}

// TestForwarderBlocksBeforeTheUpstream: with an upstream proxy, a blocked
// name never reaches it; others still go to it by name.
func TestForwarderBlocksBeforeTheUpstream(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "hello") }))
	defer origin.Close()
	port, _ := strconv.Atoi(strings.Split(origin.Listener.Addr().String(), ":")[1])
	up := browsertest.NewSOCKS5Proxy(t, "user", "pw")
	up.Alias("origin.test", "127.0.0.1")
	up.Alias("ads.origin.test", "127.0.0.1")
	f := startForwarder(t, "socks5://user:pw@"+up.Addr, egressPolicy{})
	f.block = newBlocker(domainset.Build([]string{"ads.origin.test"}))
	if _, err := socksGet(t, fwdAddrs[f], "ads.origin.test", port); err == nil {
		t.Fatal("a blocked name got through the upstream")
	}
	if body, err := socksGet(t, fwdAddrs[f], "origin.test", port); err != nil || body != "hello" {
		t.Fatalf("an unlisted name: %q, %v", body, err)
	}
	if got := up.Targets(); len(got) != 1 || got[0] != "origin.test:"+strconv.Itoa(port) {
		t.Fatalf("upstream saw %v; the blocked name must not reach it", got)
	}
	if f.block.blocked.Load() != 1 {
		t.Errorf("blocked %d, want 1", f.block.blocked.Load())
	}
}

func TestReadBlockFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blocklist.txt")
	if _, err := readBlockFile(path); err == nil {
		t.Error("read a missing file")
	}
	var buf strings.Builder
	_, _ = domainset.Build([]string{"ads.example.com"}).WriteTo(&buf)
	if err := os.WriteFile(path, []byte(buf.String()), 0o444); err != nil {
		t.Fatal(err)
	}
	s, err := readBlockFile(path)
	if err != nil || !s.Matches("x.ads.example.com") {
		t.Fatalf("read: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Error("the list file went: it is kept, unlike the proxy's")
	}
}

func TestReadProxyFileDeletesIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy.json")
	if u, err := readProxyFile(path); err != nil || u != nil {
		t.Fatalf("no file: %v, %v", u, err)
	}
	if err := os.WriteFile(path, []byte(`{"url": "socks5://u:secret@proxy.example:1080"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	u, err := readProxyFile(path)
	if err != nil || u.Host != "proxy.example:1080" {
		t.Fatalf("readProxyFile = %v, %v", u, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("the credentials file is still there")
	}
	for _, bad := range []string{"ftp://x:1", "http://noport"} {
		u, _ := url.Parse(bad)
		if _, err := newForwarder(u, egressPolicy{}, slog.New(slog.DiscardHandler)); err == nil {
			t.Errorf("newForwarder(%s) accepted", bad)
		}
	}
}

func TestChromiumAlwaysGoesThroughTheForwarder(t *testing.T) {
	args := strings.Join(chromiumArgs(config{Width: 1280, Height: 800, ProfileDir: "/p"}, false), " ")
	for _, want := range []string{
		"--proxy-server=socks5://127.0.0.1:1080",
		"--proxy-bypass-list=<-loopback>",
		"--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE 127.0.0.1",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("missing %s: %s", want, args)
		}
	}
}

// tickingClock is a clock that moves a second each time it is read.
func tickingClock() func() time.Time {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	return func() time.Time {
		at = at.Add(time.Second)
		return at
	}
}

func localRefusal(ip, name string, port int) *egressRefusal {
	return &egressRefusal{class: classLocal, ip: netip.MustParseAddr(ip), name: name, port: port}
}

// A refusalLog's zero value is ready to use.
func TestRefusalLogZeroValue(t *testing.T) {
	var l refusalLog
	l.add(localRefusal("192.168.1.20", "", 80))
	if len(l.local) != 1 || l.local[0].LastSeen.IsZero() {
		t.Errorf("%+v", l.local)
	}
}

func TestRefusalLogKeepsLocalAddresses(t *testing.T) {
	l := refusalLog{now: tickingClock()}
	l.add(localRefusal("192.168.1.20", "", 80))
	l.add(localRefusal("192.168.1.20", "printer.lan", 443))
	l.add(localRefusal("10.0.0.1", "", 22))
	l.add(localRefusal("192.168.1.20", "", 80))   // a port seen before moves to the front
	l.add(localRefusal("192.168.1.20", "", 8080)) //
	l.add(localRefusal("192.168.1.20", "", 9000)) // and a fourth pushes the oldest out
	got := l.snapshot()
	if len(got.Entries) != 2 || got.LocalEvicted != 0 || got.Always.Count != 0 {
		t.Fatalf("%+v", got)
	}
	e := got.Entries[0]
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	if e.IP != "192.168.1.20" || e.Count != 5 || e.Name != "printer.lan" ||
		!e.FirstSeen.Equal(start.Add(time.Second)) || !e.LastSeen.Equal(start.Add(6*time.Second)) ||
		!slices.Equal(e.Ports, []int{9000, 8080, 80}) {
		t.Errorf("most recent entry %+v", e)
	}
	if e := got.Entries[1]; e.IP != "10.0.0.1" || e.Count != 1 || e.Name != "" || !slices.Equal(e.Ports, []int{22}) || !e.FirstSeen.Equal(e.LastSeen) {
		t.Errorf("older entry %+v", e)
	}
	// The snapshot is a copy.
	got.Entries[0].Ports[0] = 1
	if l.snapshot().Entries[0].Ports[0] != 9000 {
		t.Error("the snapshot shares the log's ports")
	}

	// A name is the page's: cut to 60 bytes.
	l.add(localRefusal("10.0.0.2", strings.Repeat("a", 300)+".test", 80))
	if n := l.snapshot().Entries[0].Name; n != strings.Repeat("a", 60) {
		t.Errorf("name %q (%d bytes)", n, len(n))
	}
}

func TestRefusalLogIsBounded(t *testing.T) {
	l := refusalLog{now: tickingClock()}
	for i := range 300 {
		l.add(localRefusal(netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)}).String(), "", 443))
	}
	got := l.snapshot()
	if len(got.Entries) != maxRefusedAddrs || got.LocalEvicted != 300-maxRefusedAddrs {
		t.Fatalf("%d entries, %d evicted", len(got.Entries), got.LocalEvicted)
	}
	// The least recently refused go first.
	if got.Entries[0].IP != "10.0.1.43" || got.Entries[maxRefusedAddrs-1].IP != "10.0.0.236" {
		t.Errorf("kept %s … %s", got.Entries[0].IP, got.Entries[maxRefusedAddrs-1].IP)
	}
	// Refused again, an address is kept over one refused since.
	l.add(localRefusal("10.0.0.236", "", 443))
	l.add(localRefusal("10.9.9.9", "", 443))
	got = l.snapshot()
	if got.Entries[1].IP != "10.0.0.236" || got.LocalEvicted != 300-maxRefusedAddrs+1 || slices.ContainsFunc(got.Entries, func(e refusedAddr) bool { return e.IP == "10.0.0.237" }) {
		t.Errorf("after refusing 10.0.0.236 again: %v, %d evicted", got.Entries[:2], got.LocalEvicted)
	}

	// Always-blocked refusals are a count: they push nothing out.
	before := got.Entries
	for i := range 500 {
		l.add(&egressRefusal{class: classAlways, ip: netip.AddrFrom4([4]byte{127, 0, byte(i >> 8), byte(i)})})
	}
	l.add(&egressRefusal{class: classAlways, name: "app.localhost"})
	got = l.snapshot()
	if !slices.EqualFunc(got.Entries, before, func(a, b refusedAddr) bool { return a.IP == b.IP && a.Count == b.Count }) || got.LocalEvicted != 300-maxRefusedAddrs+1 {
		t.Errorf("always-blocked refusals changed the local entries: %d evicted", got.LocalEvicted)
	}
	if got.Always.Count != 501 || got.Always.Last != "app.localhost" {
		t.Errorf("always %+v", got.Always)
	}
}

// TestRefusalLogLine: the container's log says what was refused, never
// what would let it through (its last line can reach agents).
func TestRefusalLogLine(t *testing.T) {
	var buf bytes.Buffer
	f, err := newForwarder(nil, egressPolicy{}, slog.New(slog.NewJSONHandler(&buf, nil)))
	if err != nil {
		t.Fatal(err)
	}
	f.lookup = fakeDNS(map[string][]string{"printer.lan": {"192.168.1.20"}, "meta.test": {"169.254.169.254"}})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go f.serve(ln)
	for _, host := range []string{"printer.lan", "10.1.2.3", "meta.test", "localhost"} {
		if _, err := socksGet(t, ln.Addr().String(), host, 8443); err == nil {
			t.Fatalf("%s: connected", host)
		}
	}
	type line struct {
		Msg   string `json:"msg"`
		Class string `json:"class"`
		To    string `json:"to"`
		Name  string `json:"name"`
	}
	var got []line
	for _, s := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if strings.Contains(strings.ToLower(s), "local network access") || strings.Contains(s, "Edit") || strings.Contains(s, "8443") {
			t.Errorf("log line says too much: %s", s)
		}
		var l line
		if err := json.Unmarshal([]byte(s), &l); err != nil {
			t.Fatal(err)
		}
		got = append(got, l)
	}
	want := []line{
		{"refused a connection", "local", "192.168.1.20", "printer.lan"},
		{"refused a connection", "local", "10.1.2.3", ""},
		{"refused a connection", "always", "169.254.169.254", "meta.test"},
		{"refused a connection", "always", "", "localhost"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("log lines\n%+v\nwant\n%+v", got, want)
	}
	r := f.refusals.snapshot()
	if len(r.Entries) != 2 || r.Always.Count != 2 || r.Always.Last != "localhost" || f.refused.Load() != 4 {
		t.Errorf("refusals %+v, refused %d", r, f.refused.Load())
	}
	// Offline (blockAll) refuses everything, but isn't the ranges' doing.
	off, _ := newForwarder(nil, egressPolicy{blockAll: true}, slog.New(slog.DiscardHandler))
	if _, err := off.dial(context.Background(), "10.0.0.1:80"); !errors.Is(err, errRefused) || errors.As(err, new(*egressRefusal)) {
		t.Errorf("offline: %v", err)
	}
}
