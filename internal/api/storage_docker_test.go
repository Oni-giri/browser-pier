//go:build docker

package api

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/browsertest"
	"github.com/Oni-giri/browser-pier/internal/capture"
	"github.com/Oni-giri/browser-pier/internal/db"
	"github.com/Oni-giri/browser-pier/internal/docker"
	"github.com/Oni-giri/browser-pier/internal/domainset"
	"github.com/Oni-giri/browser-pier/internal/files"
	"github.com/Oni-giri/browser-pier/internal/handoff"
	"github.com/Oni-giri/browser-pier/internal/picker"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// generateTestTLS creates an ephemeral self-signed test CA and a server TLS
// certificate valid for dnsNames.
func generateTestTLS(t *testing.T, dnsNames ...string) (caPEM []byte, serverCert tls.Certificate) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(-time.Hour)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "BrowserPier Test CA"},
		NotBefore:             now,
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: dnsNames[0]},
		DNSNames:     dnsNames,
		NotBefore:    now,
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caTmpl, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	leafKeyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	leafKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: leafKeyDER})
	serverCert, err = tls.X509KeyPair(leafPEM, leafKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return caPEM, serverCert
}

// imageWithTestCA builds a temporary test-only image adding caPEM to Chromium's
// managed CACertificates policy and Debian's system CA bundle so real HTTPS
// origins with service workers work without widening the container create guard.
func imageWithTestCA(t *testing.T, baseImage string, caPEM []byte) string {
	t.Helper()
	dir := t.TempDir()
	block, _ := pem.Decode(caPEM)
	if block == nil {
		t.Fatal("missing test CA certificate")
	}
	policyJSON, err := json.Marshal(map[string]any{
		"CACertificates": []string{base64.StdEncoding.EncodeToString(block.Bytes)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "test-ca.json"), policyJSON, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "test-ca.crt"), caPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	dockerfile := fmt.Sprintf(`FROM %s
USER root
COPY test-ca.json /etc/chromium/policies/managed/test-ca.json
COPY test-ca.crt /usr/local/share/ca-certificates/test-ca.crt
RUN update-ca-certificates && chmod 0644 /etc/chromium/policies/managed/test-ca.json
USER pier
`, baseImage)
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		t.Fatal(err)
	}
	tag := fmt.Sprintf("localhost/bp-test-ca-%d-%d:test", time.Now().UnixNano(), testImageSeq.Add(1))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if out, err := exec.CommandContext(ctx, "docker", "rmi", "-f", tag).CombinedOutput(); err != nil {
			t.Logf("removing test CA image %s: %v\n%s", tag, err, out)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "docker", "build", "-t", tag, dir).CombinedOutput(); err != nil {
		t.Fatalf("building test CA image: %v\n%s", err, out)
	}
	return tag
}

func newRealAPIWithImage(t *testing.T, image string) agent {
	t.Helper()
	ctx := context.Background()
	rt, err := docker.New(docker.Options{
		Image:      image,
		UsernsMode: os.Getenv("BROWSERPIER_USERNS_MODE"),
		User:       docker.User(os.Getuid(), os.Getgid()),
		Instance:   fmt.Sprintf("test%d", time.Now().UnixNano()),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		cs, err := rt.List(ctx)
		if err != nil {
			t.Logf("listing leftover browser containers: %v", err)
		}
		for _, c := range cs {
			if out, err := exec.CommandContext(ctx, "docker", "rm", "-f", c.ID).CombinedOutput(); err != nil {
				t.Logf("removing leftover container %s: %v\n%s", c.Name, err, out)
			}
		}
		_ = rt.Close()
	})
	dir, err := os.MkdirTemp("", "bp-storage")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := rt.UseDataDir(ctx, dir, dir); err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(ctx, filepath.Join(dir, "browserpier.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	logs := &logBuffer{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	m, err := sessions.NewManager(d, rt, sessions.Layout{DataDir: dir, HostDataDir: dir, UID: os.Getuid(), GID: os.Getgid()}, log)
	if err != nil {
		t.Fatal(err)
	}
	var list bytes.Buffer
	_, _ = domainset.Build(testBlocklist).WriteTo(&list)
	m.SetBlocklist(list.Bytes)
	capStore := capture.NewStore(filepath.Join(dir, "captures"), log)
	capturer := capture.NewCapturer(capStore, m.CaptureStream, log)
	capturer.SetVideoDialer(m.CaptureVideoStream)
	t.Cleanup(func() {
		capturer.Close()
		capStore.Close()
	})
	m.SetCapturer(capturer, capStore)
	t.Cleanup(func() {
		for _, s := range m.List() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			_, _ = m.Stop(ctx, s.ID)
			cancel()
		}
		m.Close()
	})
	tokens := auth.NewTokens(d)
	_, secret, err := tokens.Create(ctx, "e2e", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := auth.NewAdmin(ctx, d, "the-admin-password", log)
	if err != nil {
		t.Fatal(err)
	}
	web := auth.NewWeb(admin, tokens, log, auth.WebOptions{CookieSecure: "auto"})
	mux := http.NewServeMux()
	fs := files.New(m.Layout().FilesDir, 0, os.Getuid(), os.Getgid())
	a := New(m, web, fs, log, "")
	handoffs := handoff.New(d, m, log)
	t.Cleanup(handoffs.Close)
	a.SetHandoffs(handoffs)
	a.Register(mux)
	hw := handoff.NewWeb(handoffs, web, nil, m, log)
	hw.SetPicker(picker.New(m, fs, log))
	hw.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return agent{t: t, base: srv.URL, token: secret, m: m, ho: handoffs, web: web, db: d, logs: logs}
}

func startTLSServer(t *testing.T, cert tls.Certificate, handler http.Handler) int {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().(*net.TCPAddr).Port
}

// TestStorageAndServiceWorkerBypassRealChromium verifies trusted site storage
// inspection and reversible service worker bypass end to end in real Chromium:
// two HTTPS origins with the same key and distinct values, token-like entries,
// HttpOnly cookies, an active controlling service worker, blocked origin refusal,
// zero storage/cookie mutation, navigation races failing closed, and service
// worker bypass changing real responses and restoring on stop, takeover,
// handoff and TTL expiry.
func TestStorageAndServiceWorkerBypassRealChromium(t *testing.T) {
	baseImage := os.Getenv("BROWSERPIER_TEST_IMAGE")
	if baseImage == "" {
		t.Skip("BROWSERPIER_TEST_IMAGE not set; run `make test-docker`")
	}

	const (
		vaultSecret     = "VaultDockerSecret55"
		alphaCookieVal  = "ALPHA-HTTPONLY-SECRET-999"
		alphaVisibleVal = "ALPHA-VISIBLE-COOKIE-111"
		betaCookieVal   = "BETA-HTTPONLY-SECRET-777"
		alphaJWT        = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJhbHBoYSJ9.sigpart12345"
	)

	caPEM, serverCert := generateTestTLS(t, "alpha.test", "beta.test")
	testImage := imageWithTestCA(t, baseImage, caPEM)
	a := newRealAPIWithImage(t, testImage)

	// Two HTTPS origins served behind the test CONNECT proxy so alpha.test and
	// beta.test are distinct trusted Secure Contexts with isolated cookies,
	// web storage and service workers.
	muxA := http.NewServeMux()
	muxA.HandleFunc("GET /app", func(w http.ResponseWriter, _ *http.Request) {
		http.SetCookie(w, &http.Cookie{
			Name:     "sid",
			Value:    alphaCookieVal,
			Path:     "/",
			HttpOnly: true,
			Secure:   true,
			SameSite: http.SameSiteStrictMode,
		})
		http.SetCookie(w, &http.Cookie{
			Name:     "prefs_cookie",
			Value:    alphaVisibleVal,
			Path:     "/",
			Secure:   true,
			SameSite: http.SameSiteLaxMode,
		})
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, `<!doctype html><html><head><title>alpha-loading</title></head><body>
<h1>Alpha</h1>
<script>
localStorage.setItem('shared_pref', 'alpha-origin-value');
localStorage.setItem('auth_token', 'alpha-token-secret-123');
localStorage.setItem('cache_blob', %q);
localStorage.setItem('prefs', JSON.stringify({theme: 'dark', access_token: 'nested-alpha-secret'}));
localStorage.setItem('vault_note', 'prefix %s suffix');
sessionStorage.setItem('shared_pref', 'alpha-session-value');
(async () => {
  await navigator.serviceWorker.register('/sw.js', { scope: '/' });
  await navigator.serviceWorker.ready;
  document.title = 'alpha-ready';
})();
</script></body></html>`, alphaJWT, vaultSecret)
	})
	muxA.HandleFunc("GET /sw.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, `
self.addEventListener('install', () => self.skipWaiting());
self.addEventListener('activate', (e) => e.waitUntil(self.clients.claim()));
self.addEventListener('fetch', (e) => {
  const u = new URL(e.request.url);
  if (u.pathname === '/probe') {
    e.respondWith(new Response('from-sw', { headers: { 'Content-Type': 'text/plain' } }));
  }
});
`)
	})
	muxA.HandleFunc("GET /probe", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, "from-network")
	})

	muxB := http.NewServeMux()
	muxB.HandleFunc("GET /app", func(w http.ResponseWriter, _ *http.Request) {
		http.SetCookie(w, &http.Cookie{
			Name:     "beta_sid",
			Value:    betaCookieVal,
			Path:     "/",
			HttpOnly: true,
			Secure:   true,
			SameSite: http.SameSiteStrictMode,
		})
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><head><title>beta-loading</title></head><body>
<h1>Beta</h1>
<script>
localStorage.setItem('shared_pref', 'beta-origin-value');
sessionStorage.setItem('shared_pref', 'beta-session-value');
document.title = 'beta-ready';
</script></body></html>`)
	})

	portA := startTLSServer(t, serverCert, muxA)
	portB := startTLSServer(t, serverCert, muxB)
	originA := fmt.Sprintf("https://alpha.test:%d", portA)
	originB := fmt.Sprintf("https://beta.test:%d", portB)

	up := browsertest.NewConnectProxy(t, "pier", "s3cret:pw")
	up.Alias("alpha.test", "127.0.0.1")
	up.Alias("beta.test", "127.0.0.1")

	ctx := context.Background()
	name := fmt.Sprintf("stg%d", time.Now().UnixNano()%1e9)
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "browserpier-"+name).Run() })

	p := profiles.New(name)
	p.DefaultMode = profiles.ModeAPI
	p.HandoffPolicy = profiles.PolicyLink
	p.Width, p.Height = 1280, 800
	p.TimeZone = "UTC"
	p.Locale = "en-US"
	p.Proxy = "http://pier:" + url.QueryEscape("s3cret:pw") + "@" + net.JoinHostPort(browsertest.SiteHost(t), up.Port())
	if _, err := a.m.Profiles().Create(ctx, p); err != nil {
		t.Fatal(err)
	}

	// 1. Ordinary profile (DevTools disabled): /storage is refused (403) while
	// ordinary navigate still works.
	var s sessionJSON
	if code := a.do(http.MethodPost, "/api/sessions", fmt.Sprintf(`{"profile": %q}`, name), &s); code != http.StatusCreated {
		t.Fatalf("start ordinary profile: %d", code)
	}
	var errOut map[string]string
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/storage", `{}`, &errOut); code != http.StatusForbidden {
		t.Fatalf("disabled devtools storage: %d %+v, want 403", code, errOut)
	}
	var navOut map[string]string
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/navigate", fmt.Sprintf(`{"url": %q}`, originB+"/app"), &navOut); code != http.StatusOK {
		t.Fatalf("ordinary profile navigate: %d %+v", code, navOut)
	}
	if code := a.do(http.MethodDelete, "/api/sessions/"+s.ID, "", nil); code != http.StatusOK {
		t.Fatalf("stop ordinary profile: %d", code)
	}

	// 2. Enable DevTools with ONLY originA approved; verify metadata-only first.
	p, err := a.m.Profiles().Get(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	p.DevTools = true
	p.DevToolsOrigins = ""
	if _, err := a.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	if code := a.do(http.MethodPost, "/api/sessions", fmt.Sprintf(`{"profile": %q}`, name), &s); code != http.StatusCreated {
		t.Fatalf("start devtools session: %d", code)
	}
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/storage", `{}`, &errOut); code != http.StatusForbidden {
		t.Fatalf("metadata-only storage: %d %+v, want 403", code, errOut)
	}

	// Approve ONLY originA.
	p.DevToolsOrigins = originA
	if _, err := a.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := a.m.RegisterSecret(s.ID, vaultSecret); err != nil {
		t.Fatal(err)
	}

	page := browsertest.Page(t, browsertest.ControlClient(a.m.Layout().ControlSocket(name)))
	defer page.Close()

	// Populate blocked originB first and confirm blocked origin returns 403 with zero values.
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/navigate", fmt.Sprintf(`{"url": %q}`, originB+"/app"), &navOut); code != http.StatusOK {
		t.Fatalf("navigate originB: %d %+v", code, navOut)
	}
	deadline := time.Now().Add(15 * time.Second)
	for page.Eval("document.title") != "beta-ready" {
		if time.Now().After(deadline) {
			t.Fatalf("originB never ready: title=%v", page.Eval("document.title"))
		}
		time.Sleep(100 * time.Millisecond)
	}
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/storage", `{}`, &errOut); code != http.StatusForbidden {
		t.Fatalf("blocked originB storage: %d %+v, want 403", code, errOut)
	}
	if strings.Contains(errOut["error"], "beta-origin-value") || strings.Contains(errOut["error"], betaCookieVal) {
		t.Fatalf("blocked origin leaked value: %+v", errOut)
	}

	// Navigate to approved originA and wait for active controlling service worker.
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/navigate", fmt.Sprintf(`{"url": %q}`, originA+"/app"), &navOut); code != http.StatusOK {
		t.Fatalf("navigate originA: %d %+v", code, navOut)
	}
	deadline = time.Now().Add(20 * time.Second)
	for page.Eval("document.title === 'alpha-ready' && navigator.serviceWorker && navigator.serviceWorker.controller !== null") != true {
		if time.Now().After(deadline) {
			t.Fatalf("originA SW never activated: title=%v secure=%v ctrl=%v",
				page.Eval("document.title"), page.Eval("window.isSecureContext"), page.Eval("navigator.serviceWorker && navigator.serviceWorker.controller && navigator.serviceWorker.controller.scriptURL"))
		}
		time.Sleep(150 * time.Millisecond)
	}

	// Capture storage & document.cookie snapshot BEFORE inspection to verify zero mutation.
	stateExpr := `JSON.stringify({ls: Object.entries(localStorage).sort(), ss: Object.entries(sessionStorage).sort(), ck: document.cookie})`
	beforeState := page.Eval(stateExpr)

	var stgOut map[string]string
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/storage", `{}`, &stgOut); code != http.StatusOK {
		t.Fatalf("approved originA storage: %d %+v", code, stgOut)
	}
	txt := stgOut["text"]
	if !strings.HasPrefix(txt, "<untrusted-content-") {
		t.Fatalf("storage output not fenced:\n%s", txt)
	}
	for _, want := range []string{
		"origin: " + originA,
		"read_only: true",
		"shared_pref = alpha-origin-value",
		"shared_pref = alpha-session-value",
		"auth_token = [redacted]",
		"cache_blob = [redacted]",
		`prefs = {"theme":"dark","access_token":"[redacted]"}`,
		"vault_note = [redacted]",
		"name=sid",
		"httpOnly=true",
		"secure=true",
		"sameSite=Strict",
		"controller: " + originA + "/sw.js",
		"scope=" + originA + "/",
	} {
		if !strings.Contains(txt, want) {
			t.Errorf("originA storage missing %q:\n%s", want, txt)
		}
	}
	for _, leaked := range []string{
		alphaCookieVal, alphaVisibleVal, betaCookieVal,
		"beta-origin-value", "beta-session-value", "beta.test",
		"alpha-token-secret-123", "nested-alpha-secret", vaultSecret, "sigpart12345",
	} {
		if strings.Contains(txt, leaked) {
			t.Errorf("originA storage leaked %q:\n%s", leaked, txt)
		}
		if strings.Contains(a.logs.String(), leaked) {
			t.Errorf("logs leaked %q", leaked)
		}
	}

	// Verify zero mutation of storage or cookies.
	if afterState := page.Eval(stateExpr); afterState != beforeState {
		t.Fatalf("storage inspection mutated state:\nbefore: %v\nafter:  %v", beforeState, afterState)
	}

	// 3. Approve originB too and verify same key shows distinct value with strict origin isolation.
	p.DevToolsOrigins = originA + "\n" + originB
	if _, err := a.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/navigate", fmt.Sprintf(`{"url": %q}`, originB+"/app"), &navOut); code != http.StatusOK {
		t.Fatalf("navigate originB (approved): %d %+v", code, navOut)
	}
	if code := a.do(http.MethodGet, "/api/sessions/"+s.ID+"/storage", "", &stgOut); code != http.StatusOK {
		t.Fatalf("approved originB GET storage: %d %+v", code, stgOut)
	}
	betaTxt := stgOut["text"]
	if !strings.Contains(betaTxt, "origin: "+originB) || !strings.Contains(betaTxt, "shared_pref = beta-origin-value") || !strings.Contains(betaTxt, "shared_pref = beta-session-value") || !strings.Contains(betaTxt, "name=beta_sid") {
		t.Fatalf("originB storage unexpected:\n%s", betaTxt)
	}
	for _, leaked := range []string{"alpha-origin-value", "alpha-session-value", alphaCookieVal, betaCookieVal, "alpha.test"} {
		if strings.Contains(betaTxt, leaked) {
			t.Errorf("originB storage leaked %q:\n%s", leaked, betaTxt)
		}
	}

	// 4. Navigation race fails closed and never mixes origins.
	stopNav := make(chan struct{})
	var navWG sync.WaitGroup
	navWG.Add(1)
	go func() {
		defer navWG.Done()
		urls := []string{originA + "/app", originB + "/app"}
		for i := 0; ; i++ {
			select {
			case <-stopNav:
				return
			default:
				_, _ = page.Try("Page.navigate", map[string]any{"url": urls[i%2]})
				time.Sleep(40 * time.Millisecond)
			}
		}
	}()
	for range 8 {
		var resp map[string]string
		code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/storage", `{}`, &resp)
		switch code {
		case http.StatusConflict:
			if strings.Contains(resp["error"], "alpha-origin-value") || strings.Contains(resp["error"], "beta-origin-value") {
				t.Fatalf("409 navigation race leaked value: %+v", resp)
			}
		case http.StatusOK:
			body := resp["text"]
			if strings.Contains(body, "origin: "+originA) && strings.Contains(body, "beta-origin-value") {
				t.Fatalf("cross-origin mix (originA header with beta value):\n%s", body)
			}
			if strings.Contains(body, "origin: "+originB) && strings.Contains(body, "alpha-origin-value") {
				t.Fatalf("cross-origin mix (originB header with alpha value):\n%s", body)
			}
		default:
			t.Fatalf("unexpected status during navigation race: %d %+v", code, resp)
		}
	}
	close(stopNav)
	navWG.Wait()

	// 5. Service worker bypass changes /probe response and restores on stop,
	// takeover, handoff and expiry.
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/navigate", fmt.Sprintf(`{"url": %q}`, originA+"/app"), &navOut); code != http.StatusOK {
		t.Fatalf("navigate back to originA: %d %+v", code, navOut)
	}
	deadline = time.Now().Add(15 * time.Second)
	for page.Eval("document.title === 'alpha-ready' && navigator.serviceWorker && navigator.serviceWorker.controller !== null") != true {
		if time.Now().After(deadline) {
			t.Fatal("originA SW controller did not settle")
		}
		time.Sleep(100 * time.Millisecond)
	}
	// UTF-8 bytes, not JS string length, determine the per-area budget.
	page.Eval(`(() => {
        for(let i=0;i<20;i++) localStorage.setItem("utf"+String(i).padStart(2,"0"),"€".repeat(5000));
        return true;
    })()`)
	bytesOut := a.mustTool(s.ID, "storage", map[string]any{"areas": []string{"local_storage"}, "prefix": "utf"})
	if !strings.Contains(bytesOut, ", truncated") || !strings.Contains(bytesOut, "utf17 = [withheld: oversized]") || strings.Contains(bytesOut, "utf16 = [withheld: oversized]") {
		t.Fatal("incorrect UTF-8 storage budget")
	}
	probe := func() string {
		t.Helper()
		v := page.Eval(`fetch('/probe', {cache: 'no-store'}).then(r => r.text())`)
		s, _ := v.(string)
		return s
	}
	if got := probe(); got != "from-sw" {
		t.Fatalf("baseline /probe = %q, want from-sw", got)
	}

	debugPath := "/api/sessions/" + s.ID + "/debug"
	var dbgOut map[string]string

	// 5a. Stop restores SW bypass.
	if code := a.do(http.MethodPost, debugPath, `{"action":"start","bypass_service_worker":true}`, &dbgOut); code != http.StatusOK || !strings.Contains(dbgOut["text"], "service_worker_bypass: true") {
		t.Fatalf("debug start bypass: %d %+v", code, dbgOut)
	}
	if got := probe(); got != "from-network" {
		t.Fatalf("during bypass /probe = %q, want from-network", got)
	}
	if code := a.do(http.MethodPost, debugPath, `{"action":"stop"}`, &dbgOut); code != http.StatusOK || !strings.Contains(dbgOut["text"], "service_worker_bypass: true (restored: true)") {
		t.Fatalf("debug stop bypass: %d %+v", code, dbgOut)
	}
	if got := probe(); got != "from-sw" {
		t.Fatalf("after stop /probe = %q, want from-sw", got)
	}

	// 5b. Takeover restores SW bypass.
	if code := a.do(http.MethodPost, debugPath, `{"action":"start","bypass_service_worker":true}`, &dbgOut); code != http.StatusOK {
		t.Fatalf("debug start before takeover: %d %+v", code, dbgOut)
	}
	if got := probe(); got != "from-network" {
		t.Fatalf("before takeover /probe = %q, want from-network", got)
	}
	takeoverDeadline := time.Now().Add(12 * time.Second)
	for {
		err := a.m.TakeControl(s.ID, sessions.AdminHolder)
		if err == nil {
			break
		}
		if !errors.Is(err, sessions.ErrAgentDriving) || time.Now().After(takeoverDeadline) {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if got := probe(); got != "from-sw" {
		t.Fatalf("after takeover /probe = %q, want from-sw", got)
	}
	a.m.ReleaseControl(s.ID)

	// 5c. Handoff restores SW bypass.
	if code := a.do(http.MethodPost, debugPath, `{"action":"start","bypass_service_worker":true}`, &dbgOut); code != http.StatusOK {
		t.Fatalf("debug start before handoff: %d %+v", code, dbgOut)
	}
	if got := probe(); got != "from-network" {
		t.Fatalf("before handoff /probe = %q, want from-network", got)
	}
	var ho struct {
		ID string `json:"id"`
	}
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/handoff", `{"reason":"manual_step","detail":"sw bypass handoff"}`, &ho); code != http.StatusCreated {
		t.Fatalf("open handoff: %d %+v", code, ho)
	}
	if got := probe(); got != "from-sw" {
		t.Fatalf("after handoff open /probe = %q, want from-sw", got)
	}
	h, err := a.ho.Get(ctx, ho.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.ho.Finish(ctx, h, handoff.Done, "returned"); err != nil {
		t.Fatal(err)
	}

	// 5d. TTL expiry restores SW bypass.
	if code := a.do(http.MethodPost, debugPath, `{"action":"start","ttl_seconds":2,"bypass_service_worker":true}`, &dbgOut); code != http.StatusOK {
		t.Fatalf("debug start before expiry: %d %+v", code, dbgOut)
	}
	if got := probe(); got != "from-network" {
		t.Fatalf("before expiry /probe = %q, want from-network", got)
	}
	deadline = time.Now().Add(8 * time.Second)
	for {
		if code := a.do(http.MethodGet, debugPath, "", &dbgOut); code == http.StatusOK && strings.Contains(dbgOut["text"], "state: none") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("debug recording did not expire:\n%s", dbgOut["text"])
		}
		time.Sleep(200 * time.Millisecond)
	}
	if got := probe(); got != "from-sw" {
		t.Fatalf("after expiry /probe = %q, want from-sw", got)
	}

	if code := a.do(http.MethodDelete, "/api/sessions/"+s.ID, "", nil); code != http.StatusOK {
		t.Fatalf("stop API session: %d", code)
	}

	// 6. Visual mode refuses /storage even on the same DevTools-enabled profile.
	var vis sessionJSON
	if code := a.do(http.MethodPost, "/api/sessions", fmt.Sprintf(`{"profile": %q, "mode": "visual"}`, name), &vis); code != http.StatusCreated {
		t.Fatalf("start visual session: %d %+v", code, vis)
	}
	if code := a.do(http.MethodPost, "/api/sessions/"+vis.ID+"/storage", `{}`, &errOut); code != http.StatusConflict || !strings.Contains(errOut["error"], "Visual mode") {
		t.Fatalf("storage in Visual mode: %d %+v, want 409", code, errOut)
	}
	if code := a.do(http.MethodDelete, "/api/sessions/"+vis.ID, "", nil); code != http.StatusOK {
		t.Fatalf("stop visual session: %d", code)
	}
}
