//go:build docker

// The Activity panel's refused connections, against real browser
// containers; see internal/sessions/docker_test.go for the environment.
package ui

import (
	"context"
	"io"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/browsertest"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// TestActivityPanelRefusalsInABrowser: a page refused the local network
// shows on the profile page with the setting's hint, and an always-blocked
// address as the summary; the setting turned on says to restart; after
// the restart the page loads; behind a proxy the row says so instead.
func TestActivityPanelRefusalsInABrowser(t *testing.T) {
	r := newExportRig(t)
	ctx := context.Background()
	host := browsertest.SiteHost(t) // the Docker host, a local address to the container
	var served atomic.Int32
	site := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		served.Add(1)
		_, _ = io.WriteString(w, "<title>LAN page</title>on the LAN")
	}), ReadHeaderTimeout: 5 * time.Second}
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = site.Serve(ln) }()
	t.Cleanup(func() { _ = site.Close() })
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	lanURL := "http://" + net.JoinHostPort(host, port) + "/"

	side := func(profile string) string {
		t.Helper()
		resp, err := r.client.Get(r.srv.URL + "/profiles/" + profile + "/side")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	waitSide := func(profile, what string, parts ...string) string {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			s := side(profile)
			ok := true
			for _, p := range parts {
				ok = ok && strings.Contains(s, p)
			}
			if ok {
				return s
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: the Activity panel never showed %q:\n%s", what, parts, between(s, `id="log-title"`, `</section>`))
			}
			time.Sleep(300 * time.Millisecond)
		}
	}
	start := func(profile string) (sessions.Session, *browsertest.CDP) {
		t.Helper()
		sctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		defer cancel()
		s, _, err := r.m.Start(sctx, profile, "")
		if err != nil || s.State != sessions.Running {
			t.Fatalf("Start %s = %+v, %v", profile, s, err)
		}
		return s, browsertest.Page(t, browsertest.ControlClient(r.layout.ControlSocket(profile)))
	}
	stop := func(s sessions.Session, page *browsertest.CDP) {
		t.Helper()
		page.Close()
		sctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		if s, err := r.m.Stop(sctx, s.ID); err != nil || s.State != sessions.Stopped {
			t.Fatalf("Stop = %+v, %v", s, err)
		}
	}
	// open asks the page for u; a refused one ends on Chromium's error page.
	open := func(page *browsertest.CDP, u string) { page.Call("Page.navigate", map[string]any{"url": u}) }

	p := profiles.New("lan")
	p.Width, p.Height = 1280, 800
	if _, err := r.m.Profiles().Create(ctx, p); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "browserpier-lan").Run() })

	// Off: the LAN page is refused, and loopback is always blocked.
	s, page := start("lan")
	open(page, lanURL)
	// The row leads with the address; a host given by name is its second line.
	row := `<span class="mono">` + host + `</span> (local network), port ` + port
	if net.ParseIP(host) == nil {
		row = `<span class="refusal-name mono">` + host + `</span>`
	}
	// Each page refused before the next is asked, so the second can't
	// cancel the first before it reaches the forwarder.
	waitSide("lan", "refused without the local network", row, `(local network), port `+port,
		"(Edit settings → Let pages reach the local network; applies at the next start)")
	open(page, "http://127.0.0.1:8081/") // not port 9: Chromium refuses that one itself
	got := waitSide("lan", "loopback always blocked", row,
		`addresses that are always blocked (such as <span class="mono">127.0.0.1</span>)`)
	if served.Load() != 0 {
		t.Fatal("the LAN page was served without the local network")
	}
	if sum := between(got, `class="refusal-sum"`, `</div>`); strings.Contains(sum, "Local network access") || strings.Contains(sum, "Let pages reach") {
		t.Error("the always-blocked summary names the setting")
	}

	// The setting turned on while it runs: restart to apply it.
	p, _ = r.m.Profiles().Get(ctx, "lan")
	p.LocalNetwork = true
	if _, err := r.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	waitSide("lan", "the setting on before a restart", "Local network access is on for this profile; restart the browser to apply it.")
	stop(s, page)

	// Restarted: the page loads, and no local address is refused. (The
	// restored tabs ask for loopback again, always blocked.)
	s, page = start("lan")
	page.Navigate(lanURL)
	if served.Load() == 0 {
		t.Fatal("the LAN page wasn't served with the local network")
	}
	if got := side("lan"); strings.Contains(got, `<li class="refusal">`) || strings.Contains(got, "restart the browser") || !strings.Contains(got, `id="log-title">Activity</h2>`) {
		t.Errorf("after the restart: %s", between(got, `id="log-title"`, `</section>`))
	}
	stop(s, page)

	// Behind an upstream proxy, an address is still refused, and the row
	// says where it would go instead of naming the setting. The proxy
	// answers nothing: the refusal happens before it.
	proxy, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxy.Close() })
	go func() {
		for {
			c, err := proxy.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	_, pport, _ := net.SplitHostPort(proxy.Addr().String())
	p, _ = r.m.Profiles().Get(ctx, "lan")
	p.Proxy, p.LocalNetwork = "http://"+net.JoinHostPort(host, pport), false
	p.TimeZone, p.Locale = "Europe/Paris", "fr-FR"
	if _, err := r.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	s, page = start("lan")
	open(page, "http://192.168.255.254:8080/")
	got = waitSide("lan", "behind a proxy", `<span class="mono">192.168.255.254</span> (local network), port 8080`, "This profile uses a proxy")
	if strings.Contains(got, "Local network access") || strings.Contains(got, "Let pages reach") {
		t.Error("the proxy's refusal names the setting")
	}
	stop(s, page)
}
