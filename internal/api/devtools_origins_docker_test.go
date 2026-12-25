//go:build docker

package api

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/browsertest"
)

var diagFenceRE = regexp.MustCompile(`^<untrusted-content-([0-9a-f]{16}) source="([^"]+)">\n`)

func assertFencedDiagnostic(t *testing.T, out, wantSource string) {
	t.Helper()
	m := diagFenceRE.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("diagnostic output missing fence open tag:\n%s", out)
	}
	if m[2] != wantSource {
		t.Fatalf("fence source = %q, want %q", m[2], wantSource)
	}
	closeTag := "\n</untrusted-content-" + m[1] + ">"
	if !strings.HasSuffix(out, closeTag) {
		t.Fatalf("diagnostic output missing matching fence close tag %q:\n%s", closeTag, out)
	}
}

func startOriginFixtureServer(t *testing.T, mux *http.ServeMux) (origin, hostPort string) {
	t.Helper()
	ln, err := net.Listen("tcp", ":0") //nolint:gosec // real Chromium reaches the test server across the container bridge
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	hp := fmt.Sprintf("%s:%d", browsertest.SiteHost(t), ln.Addr().(*net.TCPAddr).Port)
	return "http://" + hp, hp
}

func TestDevToolsTrustedOriginsRealChromium(t *testing.T) {
	a := newRealAPI(t)
	ctx := context.Background()

	const (
		fpTokenSentinel   = "DOCKER_FP_TOK_901"
		fpEncodedSentinel = "DOCKER_FP_ENC_902"
		ssoCodeSentinel   = "DOCKER_SSO_CODE_903"
		ssoHintParam      = "untrusted_sso_hint_904"
		consoleSentinel   = "DOCKER_CONSOLE_PEM_905"
		regSecret         = "DOCKER_VAULT_SECRET_906"
	)

	// Server B: simulated third-party SSO identity provider on a distinct origin.
	ssoMux := http.NewServeMux()
	ssoMux.HandleFunc("GET /authorize", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprint(w, `{"error":"login_required"}`)
	})
	ssoOrigin, _ := startOriginFixtureServer(t, ssoMux)

	// Server A: first-party application with API endpoints and a redirect to SSO.
	fpMux := http.NewServeMux()
	fpMux.HandleFunc("GET /app", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprintf(w, `<!doctype html><link rel="icon" href="data:,"><title>loading</title><script>
		(async () => {
		  console.error("Order lookup failed");
		  console.error("-----BEGIN PRIVATE KEY-----\n%s");
		  await Promise.all([
		    fetch("/api/orders?view=open&token=%s&%%70%%61%%73%%73%%77%%6f%%72%%64=%s"),
		    fetch("/api/secret?q=%s"),
		    fetch(%q + "/authorize?sso_hint=%s&code=%s"),
		    fetch("/go-sso")
		  ]).catch(() => {});
		  document.title = "ready";
		})();
		</script>`, consoleSentinel, fpTokenSentinel, fpEncodedSentinel, regSecret, ssoOrigin, ssoHintParam, ssoCodeSentinel)
	})
	fpMux.HandleFunc("GET /api/orders", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = fmt.Fprint(w, `{"status":"failed"}`)
	})
	fpMux.HandleFunc("GET /api/secret", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	})
	fpMux.HandleFunc("GET /go-sso", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, ssoOrigin+"/authorize?sso_hint="+ssoHintParam+"&code="+ssoCodeSentinel, http.StatusFound)
	})
	fpOrigin, _ := startOriginFixtureServer(t, fpMux)

	name := fmt.Sprintf("dtorig%d", time.Now().UnixNano()%1e9)
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "browserpier-"+name).Run() })
	if code := a.do(http.MethodPost, "/api/profiles", fmt.Sprintf(`{"name": %q, "default_mode": "api"}`, name), nil); code != http.StatusCreated {
		t.Fatalf("create profile: %d", code)
	}
	a.allowLocalNetwork(t, name)

	updateDevTools := func(enabled, allOrigins bool, origins string) {
		t.Helper()
		p, err := a.m.Profiles().Get(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		p.DevTools = enabled
		p.DevToolsOrigins = origins
		p.DevToolsAllOrigins = allOrigins
		if _, err := a.m.Profiles().Update(ctx, p); err != nil {
			t.Fatal(err)
		}
	}

	startMode := func(mode string) sessionJSON {
		t.Helper()
		var s sessionJSON
		if code := a.do(http.MethodPost, "/api/sessions", fmt.Sprintf(`{"profile": %q, "mode": %q}`, name, mode), &s); code != http.StatusCreated {
			t.Fatalf("start %s (%s): %d", name, mode, code)
		}
		return s
	}

	stopSess := func(id string) {
		t.Helper()
		if code := a.do(http.MethodDelete, "/api/sessions/"+id, "", nil); code != http.StatusNoContent && code != http.StatusOK {
			t.Fatalf("stop %s: %d", id, code)
		}
	}

	loadApp := func(s sessionJSON) {
		t.Helper()
		if err := a.m.RegisterSecret(s.ID, regSecret); err != nil {
			t.Fatal(err)
		}
		a.mustTool(s.ID, "navigate", map[string]string{"url": fpOrigin + "/app"})
		page := browsertest.Page(t, browsertest.ControlClient(a.m.Layout().ControlSocket(s.Profile)))
		defer page.Close()
		deadline := time.Now().Add(10 * time.Second)
		for page.Eval("document.title") != "ready" {
			if time.Now().After(deadline) {
				t.Fatal("test page did not finish loading")
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	allSentinels := []string{fpTokenSentinel, fpEncodedSentinel, ssoCodeSentinel, consoleSentinel, regSecret}

	// Phase 1: Visual mode refuses DevTools even when origins and all-origins are set.
	updateDevTools(true, true, fpOrigin)
	vis := startMode("visual")
	if code, msg := a.tool(vis.ID, "network", nil); code != http.StatusConflict || !strings.Contains(msg, "Visual mode") {
		t.Fatalf("Visual network: %d %s", code, msg)
	}
	stopSess(vis.ID)

	// Phase 2: Default empty trusted origins grants metadata only.
	updateDevTools(true, false, "")
	s := startMode("api")
	loadApp(s)
	metaNet := a.mustTool(s.ID, "network", nil)
	metaDiag := a.mustTool(s.ID, "diagnose", nil)
	assertFencedDiagnostic(t, metaNet, "browser network")
	assertFencedDiagnostic(t, metaDiag, "browser diagnose")
	for _, forbidden := range append(append([]string{}, allSentinels...), "view=open", ssoHintParam) {
		if strings.Contains(metaNet+metaDiag, forbidden) {
			t.Errorf("metadata-only leaked %q:\nNET:\n%s\nDIAG:\n%s", forbidden, metaNet, metaDiag)
		}
	}
	if !strings.Contains(metaNet, "/api/orders") || !strings.Contains(metaDiag, "Order lookup failed") {
		t.Errorf("metadata-only missing expected paths/errors:\nNET:\n%s\nDIAG:\n%s", metaNet, metaDiag)
	}
	stopSess(s.ID)

	// Phase 3: Explicit trusted first-party origin exposes sanitized first-party
	// queries while keeping untrusted SSO traffic and redirects metadata-only.
	updateDevTools(true, false, fpOrigin)
	s = startMode("api")
	loadApp(s)
	fpNet := a.mustTool(s.ID, "network", nil)
	fpDiag := a.mustTool(s.ID, "diagnose", nil)
	assertFencedDiagnostic(t, fpNet, "browser network")
	assertFencedDiagnostic(t, fpDiag, "browser diagnose")
	for _, forbidden := range append(append([]string{}, allSentinels...), ssoHintParam) {
		if strings.Contains(fpNet+fpDiag, forbidden) {
			t.Errorf("first-party origin leaked %q:\nNET:\n%s\nDIAG:\n%s", forbidden, fpNet, fpDiag)
		}
	}
	if !strings.Contains(fpNet, "/api/orders?view=open&token=[redacted]&password=[redacted]") {
		t.Errorf("first-party network missing sanitized query:\n%s", fpNet)
	}
	if !strings.Contains(fpNet, ssoOrigin+"/authorize") {
		t.Errorf("first-party network missing SSO path metadata:\n%s", fpNet)
	}
	stopSess(s.ID)

	// Phase 4: Explicit all-origins allows sanitized queries across both HTTP(S)
	// origins while still redacting all credentials and registered secrets.
	updateDevTools(true, true, "")
	s = startMode("api")
	loadApp(s)
	allNet := a.mustTool(s.ID, "network", nil)
	assertFencedDiagnostic(t, allNet, "browser network")
	for _, forbidden := range allSentinels {
		if strings.Contains(allNet, forbidden) {
			t.Errorf("all-origins leaked %q:\n%s", forbidden, allNet)
		}
	}
	if !strings.Contains(allNet, "view=open") || !strings.Contains(allNet, "sso_hint="+ssoHintParam+"&code=[redacted]") {
		t.Errorf("all-origins missing sanitized queries:\n%s", allNet)
	}
	stopSess(s.ID)

	// Confirm no sentinel ever reached orchestrator logs.
	logs := a.logs.String()
	for _, forbidden := range allSentinels {
		if strings.Contains(logs, forbidden) {
			t.Errorf("orchestrator logs leaked %q", forbidden)
		}
	}
}
