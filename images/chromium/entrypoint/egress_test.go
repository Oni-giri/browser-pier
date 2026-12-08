package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/domainset"
)

func TestEgressPolicy(t *testing.T) {
	const pub, loc, alw = refusalClass(""), classLocal, classAlways
	for _, c := range []struct {
		ip           string
		plain, local bool // allowed without and with the local-network opt-in
		class        refusalClass
	}{
		{"93.184.215.14", true, true, pub},
		{"2606:2800:21f:cb07:6820:80da:af6b:8b2c", true, true, pub},
		{"8.8.8.8", true, true, pub},
		// The Docker host and its containers, the LAN, Tailscale.
		{"172.17.0.1", false, true, loc},
		{"172.16.0.1", false, true, loc},
		{"172.31.255.254", false, true, loc},
		{"172.32.0.1", true, true, pub},
		{"10.0.0.1", false, true, loc},
		{"10.21.0.1", false, true, loc},
		{"192.168.1.1", false, true, loc},
		{"100.64.0.1", false, true, loc},
		{"100.101.102.103", false, true, loc},
		{"100.127.255.254", false, true, loc},
		{"100.128.0.1", true, true, pub},
		{"fd7a:115c:a1e0::1", false, true, loc},
		{"fc00::1", false, true, loc},
		// Never: loopback, metadata and other link-local, the rest.
		{"127.0.0.1", false, false, alw},
		{"127.8.9.10", false, false, alw},
		{"::1", false, false, alw},
		{"169.254.169.254", false, false, alw},
		{"169.254.1.1", false, false, alw},
		{"fd00:ec2::254", false, false, alw},
		{"100.100.100.200", false, false, alw},
		{"fe80::1", false, false, alw},
		{"fe80::1%eth0", false, false, alw},
		{"fec0::1", false, false, alw},
		{"0.0.0.0", false, false, alw},
		{"::", false, false, alw},
		{"192.0.0.8", false, false, alw},
		{"198.18.0.1", false, false, alw},
		{"224.0.0.1", false, false, alw},
		{"ff02::1", false, false, alw},
		{"240.0.0.1", false, false, alw},
		{"255.255.255.255", false, false, alw},
		{"100::1", false, false, alw},
		// The same addresses written another way.
		{"::ffff:127.0.0.1", false, false, alw},
		{"::ffff:169.254.169.254", false, false, alw},
		{"::ffff:192.168.1.1", false, true, loc},
		{"::ffff:100.100.100.200", false, false, alw},
		{"64:ff9b::a9fe:a9fe", false, false, alw}, // NAT64 for 169.254.169.254
		{"64:ff9b::7f00:1", false, false, alw},    // and for 127.0.0.1
		{"64:ff9b::c0a8:101", false, true, loc},   // and for 192.168.1.1
		{"64:ff9b::a00:1", false, true, loc},      // and for 10.0.0.1
		{"64:ff9b::808:808", true, true, pub},
		{"2002:a9fe:a9fe::1", false, false, alw}, // 6to4 for 169.254.169.254
		{"2002:c0a8:101::1", false, true, loc},   // and for 192.168.1.1
		{"2002:6440:1::1", false, true, loc},     // and for 100.64.0.1
		{"2002:808:808::1", true, true, pub},
		{"::127.0.0.1", false, false, alw},                          // IPv4-compatible
		{"2001:0:4136:e378:8000:63bf:3fff:fdd2", false, false, alw}, // Teredo
		{"64:ff9b:1::a9fe:a9fe", false, false, alw},                 // local-use NAT64
		{"64:ff9b:1::c0a8:101", false, false, alw},                  // even for a LAN address
		// The host's own public address, as the admin gave it.
		{"203.0.113.10", false, true, loc},
		{"::ffff:203.0.113.10", false, true, loc},
		{"64:ff9b::cb00:710a", false, true, loc},
		{"2002:cb00:710a::1", false, true, loc},
		{"203.0.113.11", true, true, pub},
	} {
		ip := netip.MustParseAddr(c.ip)
		host := []netip.Addr{netip.MustParseAddr("203.0.113.10")}
		for _, on := range []bool{false, true} {
			p := egressPolicy{localNetwork: on, host: host}
			want := c.plain
			if on {
				want = c.local
			}
			if got := p.allows(ip); got != want {
				t.Errorf("%s (local network %t): allowed %t, want %t", c.ip, on, got, want)
			}
			// classify is the verdict allows gives, with its class.
			if ok, class := p.classify(ip); ok != want || class != c.class {
				t.Errorf("%s (local network %t): classify = %t, %q; want %t, %q", c.ip, on, ok, class, want, c.class)
			}
			r := p.refuse("", ip)
			switch {
			case want && r != nil:
				t.Errorf("%s (local network %t): refused %v", c.ip, on, r)
			case !want && (r == nil || r.class != c.class || r.ip != embedded(ip) || r.name != ""):
				t.Errorf("%s (local network %t): refusal %+v, want class %q", c.ip, on, r, c.class)
			}
		}
		if (egressPolicy{blockAll: true, localNetwork: true}).allows(ip) {
			t.Errorf("%s with blockAll: allowed, want refused", c.ip)
		}
	}
}

// TestEgressRefusalClasses: both classes are refusals; a name is judged
// by all its addresses, and one always blocked makes it always.
func TestEgressRefusalClasses(t *testing.T) {
	addrs := func(ss ...string) []netip.Addr {
		var out []netip.Addr
		for _, s := range ss {
			out = append(out, netip.MustParseAddr(s))
		}
		return out
	}
	p := egressPolicy{}
	for _, c := range []struct {
		ips   []string
		class refusalClass
		ip    string
	}{
		{[]string{"192.168.1.1", "127.0.0.1"}, classAlways, "127.0.0.1"},
		{[]string{"127.0.0.1", "192.168.1.1"}, classAlways, "127.0.0.1"},
		{[]string{"192.168.1.1", "10.0.0.1"}, classLocal, "192.168.1.1"},
		{[]string{"93.184.215.14", "10.0.0.5"}, classLocal, "10.0.0.5"},
		{[]string{"93.184.215.14", "::ffff:10.0.0.5"}, classLocal, "10.0.0.5"},
		{[]string{"10.0.0.5", "64:ff9b::a9fe:a9fe"}, classAlways, "169.254.169.254"},
	} {
		r := p.refuse("multi.test", addrs(c.ips...)...)
		if r == nil || r.class != c.class || r.ip.String() != c.ip || r.name != "multi.test" {
			t.Errorf("%v: %+v, want %s to %s", c.ips, r, c.class, c.ip)
			continue
		}
		var err error = r
		if !errors.Is(err, errRefused) {
			t.Errorf("%v: %v isn't errRefused", c.ips, err)
		}
		want, other := errRefusedLocal, errRefusedAlways
		if c.class == classAlways {
			want, other = other, want
		}
		if !errors.Is(err, want) || errors.Is(err, other) {
			t.Errorf("%v: %v, want only %v", c.ips, err, want)
		}
	}
	if r := p.refuse("public.test", addrs("93.184.215.14", "8.8.8.8")...); r != nil {
		t.Errorf("public addresses refused: %v", r)
	}
	// With the opt-in, a LAN address next to a loopback one still goes.
	if r := (egressPolicy{localNetwork: true}).refuse("x.test", addrs("192.168.1.1", "127.0.0.1")...); r == nil || r.class != classAlways {
		t.Errorf("with the local network: %+v, want always", r)
	}
	if r := (egressPolicy{localNetwork: true}).refuse("x.test", addrs("192.168.1.1", "10.0.0.1")...); r != nil {
		t.Errorf("with the local network: refused %v", r)
	}
	// errRefused itself still covers both, for the forwarder's count.
	if !errors.Is(errRefusedLocal, errRefused) || !errors.Is(errRefusedAlways, errRefused) {
		t.Error("a class doesn't wrap errRefused")
	}
}

// TestForwarderRefusalClasses: dial tells the classes apart, localhost
// names are always, and the port comes along.
func TestForwarderRefusalClasses(t *testing.T) {
	f, err := newForwarder(nil, egressPolicy{host: []netip.Addr{netip.MustParseAddr("203.0.113.10")}}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	f.lookup = fakeDNS(map[string][]string{
		"lan.test":   {"192.168.1.1"},
		"mixed.test": {"192.168.1.1", "127.0.0.1"},
		"host.test":  {"203.0.113.10"},
	})
	for _, c := range []struct {
		addr     string
		class    refusalClass
		ip, name string
		port     int
	}{
		{"192.168.1.1:80", classLocal, "192.168.1.1", "", 80},
		{"[::ffff:10.0.0.1]:8443", classLocal, "10.0.0.1", "", 8443},
		{"lan.test:443", classLocal, "192.168.1.1", "lan.test", 443},
		{"host.test:22", classLocal, "203.0.113.10", "host.test", 22},
		{"mixed.test:443", classAlways, "127.0.0.1", "mixed.test", 443},
		{"127.0.0.1:9222", classAlways, "127.0.0.1", "", 9222},
		{"[fd00:ec2::254]:80", classAlways, "fd00:ec2::254", "", 80},
		{"app.localhost:80", classAlways, "invalid IP", "app.localhost", 80},
	} {
		_, err := f.dial(context.Background(), c.addr)
		var r *egressRefusal
		if !errors.As(err, &r) || !errors.Is(err, errRefused) {
			t.Errorf("%s: %v, want a refusal", c.addr, err)
			continue
		}
		if r.class != c.class || r.ip.String() != c.ip || r.name != c.name || r.port != c.port {
			t.Errorf("%s: %+v, want %s %s %q port %d", c.addr, r, c.class, c.ip, c.name, c.port)
		}
	}
}

func TestForwarderBlockAllRefusesEverything(t *testing.T) {
	lookedUp := false
	fwd, err := newForwarder(nil, egressPolicy{blockAll: true, localNetwork: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	fwd.lookup = func(context.Context, string) ([]netip.Addr, error) {
		lookedUp = true
		return []netip.Addr{netip.MustParseAddr("93.184.215.14")}, nil
	}
	for _, addr := range []string{"example.com:443", "93.184.215.14:443", "127.0.0.1:8080", "localhost:80"} {
		if _, err := fwd.dial(context.Background(), addr); !errors.Is(err, errRefused) {
			t.Errorf("dial(%s) = %v, want errRefused", addr, err)
		}
	}
	if lookedUp {
		t.Fatal("DNS lookup ran despite blockAll")
	}
}

// fakeDNS answers lookups from a table, as a resolver an attacker
// controls could.
func fakeDNS(table map[string][]string) func(context.Context, string) ([]netip.Addr, error) {
	return func(_ context.Context, host string) ([]netip.Addr, error) {
		ss, ok := table[host]
		if !ok {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
		var out []netip.Addr
		for _, s := range ss {
			out = append(out, netip.MustParseAddr(s))
		}
		return out, nil
	}
}

func TestForwarderRefusesTheLocalNetwork(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "hello") }))
	defer origin.Close()
	port, _ := strconv.Atoi(strings.Split(origin.Listener.Addr().String(), ":")[1])
	dns := fakeDNS(map[string][]string{
		"public.test":   {"93.184.215.14"},
		"lan.test":      {"192.168.1.1"},
		"metadata.test": {"169.254.169.254"},
		// One public address and one private: refused, or a second
		// connection attempt would land on the private one.
		"mixed.test": {"93.184.215.14", "10.0.0.5"},
	})

	f := startForwarder(t, "", egressPolicy{})
	f.lookup = dns
	for _, host := range []string{"127.0.0.1", "localhost", "app.localhost", "LOCALHOST.", "169.254.169.254", "lan.test", "metadata.test", "mixed.test", "172.17.0.1"} {
		if _, err := socksGet(t, fwdAddrs[f], host, port); err == nil {
			t.Errorf("%s: connected", host)
		}
	}
	if got := f.refused.Load(); got != 9 {
		t.Errorf("refused %d connections, want 9", got)
	}
	// A name that doesn't resolve fails, but isn't the policy's doing.
	if _, err := socksGet(t, fwdAddrs[f], "nowhere.test", port); err == nil || f.refused.Load() != 9 {
		t.Errorf("unknown name: %v, refused %d", err, f.refused.Load())
	}

	// With the opt-in the LAN is reachable; loopback and metadata still aren't.
	lan := startForwarder(t, "", egressPolicy{localNetwork: true})
	lan.lookup = dns
	for _, host := range []string{"127.0.0.1", "localhost", "metadata.test", "169.254.169.254"} {
		if _, err := socksGet(t, fwdAddrs[lan], host, port); err == nil {
			t.Errorf("with the local network, %s: connected", host)
		}
	}
	if got := lan.refused.Load(); got != 4 {
		t.Errorf("with the local network, refused %d, want 4", got)
	}
	// Let it get as far as dialing, then stop: nothing listens there.
	lan.dialer.ControlContext = func(context.Context, string, string, syscall.RawConn) error { return errors.New("stop here") }
	if _, err := lan.dial(context.Background(), net.JoinHostPort("lan.test", "1")); err == nil || errors.Is(err, errRefused) {
		t.Errorf("with the local network, lan.test refused: %v", err)
	}
}

func TestForwarderConnectsToTheAddressItChecked(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "hello") }))
	defer origin.Close()
	port, _ := strconv.Atoi(strings.Split(origin.Listener.Addr().String(), ":")[1])

	// The test origin is on loopback, which pages never reach; stand in a
	// public address for it, and see the forwarder dial what it checked.
	f := startForwarder(t, "", egressPolicy{})
	f.lookup = fakeDNS(map[string][]string{"public.test": {"93.184.215.14"}})
	var dialed []string
	f.dialer.ControlContext = func(_ context.Context, _, addr string, _ syscall.RawConn) error {
		dialed = append(dialed, addr)
		return errors.New("stop here")
	}
	_, _ = socksGet(t, fwdAddrs[f], "public.test", port)
	if len(dialed) != 1 || dialed[0] != net.JoinHostPort("93.184.215.14", strconv.Itoa(port)) {
		t.Fatalf("dialed %v", dialed)
	}
}

// TestForwarderBlocksListedHosts: names on the ad and tracker list, and
// their subdomains, are refused before they are looked up; their siblings
// and parents aren't; the allowlist wins; addresses are the policy's alone.
func TestForwarderBlocksListedHosts(t *testing.T) {
	f := startForwarder(t, "", egressPolicy{})
	f.block = newBlocker(domainset.Build([]string{"ads.example.com", "tracker.example.net", "challenges.cloudflare.com", "hcaptcha.com"}))
	var looked, dialed []string
	resolve := fakeDNS(map[string][]string{})
	f.lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
		looked = append(looked, host)
		if host == "lan.example.org" {
			return resolve(ctx, host)
		}
		return []netip.Addr{netip.MustParseAddr("93.184.215.14")}, nil
	}
	f.dialer.ControlContext = func(_ context.Context, _, addr string, _ syscall.RawConn) error {
		dialed = append(dialed, addr)
		return errors.New("stop here")
	}
	dial := func(host string) error {
		_, err := f.dial(context.Background(), net.JoinHostPort(host, "443"))
		return err
	}
	for _, host := range []string{"ads.example.com", "x.ads.example.com", "a.b.tracker.example.net", "ADS.Example.COM.", "tracker.example.net."} {
		if err := dial(host); !errors.Is(err, errBlocked) {
			t.Errorf("%s: %v, want blocked", host, err)
		}
	}
	if len(looked) != 0 || len(dialed) != 0 {
		t.Errorf("blocked names were looked up %v or dialled %v", looked, dialed)
	}
	// Siblings and parents, the allowlist, and addresses get through to the dial.
	for _, host := range []string{"notads.example.com", "example.com", "ads.example.com.evil.org", "challenges.cloudflare.com", "js.hcaptcha.com", "93.184.215.14"} {
		if err := dial(host); err == nil || errors.Is(err, errBlocked) || errors.Is(err, errRefused) {
			t.Errorf("%s: %v, want it dialled", host, err)
		}
	}
	if len(dialed) != 6 {
		t.Errorf("dialled %d, want 6: %v", len(dialed), dialed)
	}
	// A list never makes an address reachable the policy refuses.
	if err := dial("10.0.0.1"); !errors.Is(err, errRefused) {
		t.Errorf("10.0.0.1: %v, want refused", err)
	}
	if err := dial("localhost"); !errors.Is(err, errRefused) {
		t.Errorf("localhost: %v, want refused", err)
	}

	// Over SOCKS, a blocked name is refused and counted apart from the policy's refusals.
	if _, err := socksGet(t, fwdAddrs[f], "ads.example.com", 443); err == nil {
		t.Error("connected to a blocked name")
	}
	if f.block.blocked.Load() != 1 || f.refused.Load() != 0 {
		t.Errorf("blocked %d, refused %d; want 1 and 0", f.block.blocked.Load(), f.refused.Load())
	}

	// A host opened directly is let through, with its subdomains, not its parent.
	if err := f.block.exemptHost("Ads.Example.com"); err != nil {
		t.Fatal(err)
	}
	for host, blocked := range map[string]bool{"ads.example.com": false, "cdn.ads.example.com": false, "tracker.example.net": true} {
		if err := dial(host); errors.Is(err, errBlocked) != blocked {
			t.Errorf("after the exemption, %s: %v", host, err)
		}
	}
	// Off for the session: nothing is blocked.
	f.block.on.Store(false)
	if err := dial("tracker.example.net"); errors.Is(err, errBlocked) {
		t.Errorf("blocking off, still blocked: %v", err)
	}
}

func TestBlockerControls(t *testing.T) {
	b := newBlocker(domainset.Build([]string{"ads.example.com", "tracker.example.org"}))
	mux := http.NewServeMux()
	b.register(mux)
	post := func(path, body string) int {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
		return rec.Code
	}
	if code := post("/proxy/exempt", `{"host": "1.2.3.4"}`); code != http.StatusBadRequest {
		t.Errorf("exempting an address: %d", code)
	}
	if code := post("/proxy/exempt", `{"host": "x.ads.example.com"}`); code != http.StatusNoContent || b.blocks("x.ads.example.com") || !b.blocks("ads.example.com") {
		t.Errorf("exempt: %d", code)
	}
	// A public suffix would let every site under it through; a single
	// label isn't a host name the list could hold.
	for _, host := range []string{"co.uk", "github.io", "com", "localhost"} {
		if code := post("/proxy/exempt", `{"host": "`+host+`"}`); code != http.StatusBadRequest {
			t.Errorf("exempting %s: %d", host, code)
		}
	}
	// Hosts the list doesn't block take no place: many of them, then
	// listed ones up to the cap still go in.
	for i := range 2 * maxExempt {
		if err := b.exemptHost("h" + strconv.Itoa(i) + ".example.net"); err != nil {
			t.Fatalf("an unlisted host: %v", err)
		}
	}
	if code := post("/proxy/exempt", `{"host": "challenges.cloudflare.com"}`); code != http.StatusNoContent {
		t.Errorf("an allowlisted host: %d", code)
	}
	b.mu.Lock()
	n := len(b.exempt)
	b.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d hosts exempted, want only the listed x.ads.example.com", n)
	}
	for i := range maxExempt - 1 {
		if err := b.exemptHost("h" + strconv.Itoa(i) + ".tracker.example.org"); err != nil {
			t.Fatalf("listed host %d: %v", i, err)
		}
	}
	if b.blocks("h3.tracker.example.org") || !b.blocks("tracker.example.org") {
		t.Error("the exemptions don't hold")
	}
	if code := post("/proxy/exempt", `{"host": "one-more.tracker.example.org"}`); code != http.StatusConflict || !b.blocks("one-more.tracker.example.org") {
		t.Errorf("past the cap: %d", code)
	}
	// Past the cap, an unlisted host still needs nothing.
	if code := post("/proxy/exempt", `{"host": "fine.example.net"}`); code != http.StatusNoContent {
		t.Errorf("an unlisted host past the cap: %d", code)
	}
	if code := post("/proxy/blocking/off", ""); code != http.StatusNoContent || b.blocks("ads.example.com") {
		t.Errorf("off: %d", code)
	}
	// Without a list, blocking is off, and a nil blocker blocks nothing.
	if newBlocker(nil).blocks("ads.example.com") || (*blocker)(nil).blocks("ads.example.com") {
		t.Error("blocked without a list")
	}
}
