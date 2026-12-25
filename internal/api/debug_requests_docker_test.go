//go:build docker

package api

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/browsertest"
)

func startLocalFixtureServer(t *testing.T, handler http.Handler) string {
	t.Helper()
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	return "http://" + net.JoinHostPort(browsertest.SiteHost(t), strconv.Itoa(ln.Addr().(*net.TCPAddr).Port))
}

// TestDebugRequestsRealChromium verifies end-to-end request inspection against
// a real Chromium container: trusted POST 422 field error with duplicate
// headers and redaction, separate disallowed origin returning 200 with metadata
// only, cross-origin auth redirect to denied host, preflight/CORS failure, CSP
// block, oversized chunked stream, binary response, cache hit, disabled and
// Visual mode refusals, and stale ID rejection after restart.
func TestDebugRequestsRealChromium(t *testing.T) {
	a := newRealAPI(t)

	// 1. Disallowed origin server (NOT added to profile DevToolsOrigins).
	deniedMux := http.NewServeMux()
	deniedMux.HandleFunc("GET /public-ok", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Denied-Resp", "DENIED_HEADER_SECRET")
		_, _ = io.WriteString(w, `{"secret":"DENIED_BODY_SECRET","ok":true}`)
	})
	deniedMux.HandleFunc("GET /login", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Idp-Secret", "IDP_HEADER_SECRET")
		_, _ = io.WriteString(w, `{"token":"IDP_BODY_SECRET"}`)
	})
	deniedOrigin := startLocalFixtureServer(t, deniedMux)

	// 2. CORS-failing origin server (returns no Access-Control-Allow-Origin).
	corsMux := http.NewServeMux()
	corsMux.HandleFunc("/api/cors-fail", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	corsOrigin := startLocalFixtureServer(t, corsMux)

	// 3. Trusted origin server (configured in profile DevToolsOrigins).
	trustedMux := http.NewServeMux()
	trustedMux.HandleFunc("GET /app", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy",
			fmt.Sprintf("default-src 'self'; script-src 'unsafe-inline'; connect-src 'self' %s %s", deniedOrigin, corsOrigin))
		_, _ = fmt.Fprintf(w, `<!doctype html><html><head><title>Request Inspect</title></head><body>
<h1>Request Inspect</h1>
<button id="runBtn" type="button">Run requests</button>
<p id="status">idle</p>
<script>
document.getElementById('runBtn').addEventListener('click', async () => {
  const tasks = [
    fetch('/api/save?draft=true&token=QUERY_SECRET_422', {
      method: 'POST',
      headers: {'Content-Type': 'application/json', 'X-Trace': 'trace-422'},
      body: JSON.stringify({email: 'bad', password: 'PW_SECRET_422'})
    }).then(r => r.text()).catch(() => {}),
    fetch(%q + '/public-ok?secret=DENIED_Q_SECRET').then(r => r.text()).catch(() => {}),
    fetch('/redir-to-denied').then(r => r.text()).catch(() => {}),
    fetch(%q + '/api/cors-fail', {
      method: 'POST',
      headers: {'Content-Type': 'application/json', 'X-Custom': '1'},
      body: '{}'
    }).then(r => r.text()).catch(() => {}),
    new Promise(resolve => { const img = new Image(); img.onerror = resolve; img.src = 'https://csp-blocked.invalid/blocked'; }),
    fetch('/api/chunked-big').then(r => r.text()).catch(() => {}),
    fetch('/static/pixel.png').then(r => r.arrayBuffer()).catch(() => {}),
    fetch('/api/cached').then(r => r.text()).then(() => fetch('/api/cached').then(r => r.text())).catch(() => {}),
  ];
  await Promise.allSettled(tasks);
  document.getElementById('status').textContent = 'done';
});
</script>
</body></html>`, deniedOrigin, corsOrigin)
	})
	trustedMux.HandleFunc("POST /api/save", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Add("X-Field-Error", "email is invalid")
		w.Header().Add("X-Field-Error", "slug already taken")
		w.Header().Add("Set-Cookie", "sid=COOKIE_SECRET_422; Path=/")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = io.WriteString(w, `{"errors":{"email":"must be valid"},"api_key":"RESP_API_SECRET"}`)
	})
	trustedMux.HandleFunc("GET /redir-to-denied", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, deniedOrigin+"/login?code=OAUTH_CODE_99", http.StatusFound)
	})
	trustedMux.HandleFunc("GET /api/chunked-big", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		flusher, _ := w.(http.Flusher)
		chunk := strings.Repeat("chunk-data-line\n", 512) // 8 KiB
		for range 10 {                                    // 80 KiB > 64 KiB cap
			_, _ = io.WriteString(w, chunk)
			if flusher != nil {
				flusher.Flush()
			}
		}
	})
	trustedMux.HandleFunc("GET /static/pixel.png", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		// Minimal valid 1x1 PNG header + bytes.
		_, _ = w.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13, 'I', 'H', 'D', 'R'})
	})
	trustedMux.HandleFunc("GET /api/cached", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = io.WriteString(w, `{"cached":true}`)
	})
	trustedOrigin := startLocalFixtureServer(t, trustedMux)

	name := fmt.Sprintf("dbgreq%d", time.Now().UnixNano()%1e9)
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "browserpier-"+name).Run() })

	if code := a.do(http.MethodPost, "/api/profiles", fmt.Sprintf(`{"name": %q, "default_mode": "api", "screen": {"width": 1280, "height": 800}}`, name), nil); code != http.StatusCreated {
		t.Fatalf("create profile: %d", code)
	}
	a.allowLocalNetwork(t, name)

	// Disabled DevTools profile refuses network & request routes with 403.
	var s sessionJSON
	if code := a.do(http.MethodPost, "/api/sessions", fmt.Sprintf(`{"profile": %q}`, name), &s); code != http.StatusCreated {
		t.Fatalf("start disabled session: %d", code)
	}
	var errOut map[string]string
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/network", `{}`, &errOut); code != http.StatusForbidden {
		t.Fatalf("disabled network: %d %+v, want 403", code, errOut)
	}
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/request", `{"request_id":"abcd-g1-r1"}`, &errOut); code != http.StatusForbidden {
		t.Fatalf("disabled request: %d %+v, want 403", code, errOut)
	}
	if code := a.do(http.MethodDelete, "/api/sessions/"+s.ID, "", nil); code != http.StatusOK {
		t.Fatalf("stop disabled session: %d", code)
	}

	// Enable DevTools with ONLY trustedOrigin in DevToolsOrigins.
	p, err := a.m.Profiles().Get(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	p.DevTools = true
	p.DevToolsOrigins = trustedOrigin
	if _, err := a.m.Profiles().Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}

	if code := a.do(http.MethodPost, "/api/sessions", fmt.Sprintf(`{"profile": %q}`, name), &s); code != http.StatusCreated {
		t.Fatalf("start devtools session: %d", code)
	}

	// Navigate to /app before starting recording.
	var out map[string]string
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/navigate", fmt.Sprintf(`{"url": %q}`, trustedOrigin+"/app"), &out); code != http.StatusOK {
		t.Fatalf("navigate /app: %d %+v", code, out)
	}

	// Start bounded debug recording (cache enabled so /api/cached hits cache on 2nd fetch).
	debugPath := "/api/sessions/" + s.ID + "/debug"
	netPath := "/api/sessions/" + s.ID + "/network"
	reqPath := "/api/sessions/" + s.ID + "/request"
	if code := a.do(http.MethodPost, debugPath, `{"action":"start","ttl_seconds":300}`, &out); code != http.StatusOK {
		t.Fatalf("debug start: %d %+v", code, out)
	}

	// Click button to trigger all real browser requests.
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/act", `{"steps":[{"action":"click","target":"role=button[name=\"Run requests\"]","pace":"instant"}]}`, &out); code != http.StatusOK {
		t.Fatalf("act run requests: %d %+v", code, out)
	}

	idRe := regexp.MustCompile(`[a-z][a-z0-9]{3}-g\d+-r\d+`)
	waitDetail := func(filterJSON string, wantSub string) (string, string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		var lastNet, lastDet string
		for {
			if code := a.do(http.MethodPost, netPath, filterJSON, &out); code == http.StatusOK {
				lastNet = out["text"]
				if ids := idRe.FindAllString(lastNet, -1); len(ids) > 0 {
					id := ids[len(ids)-1]
					var det map[string]string
					if dcode := a.do(http.MethodPost, reqPath, fmt.Sprintf(`{"request_id":%q}`, id), &det); dcode == http.StatusOK {
						lastDet = det["text"]
						if wantSub == "" || strings.Contains(lastDet, wantSub) {
							return id, lastDet
						}
					}
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for filter=%s want=%q\nlastNet:\n%s\nlastDet:\n%s", filterJSON, wantSub, lastNet, lastDet)
			}
			time.Sleep(150 * time.Millisecond)
		}
	}

	// 1. Trusted POST 422 field error with combined filters, duplicate headers, timing, and redaction.
	id422, det422 := waitDetail(`{"url":"/api/save","method":"POST","status":"422","resource_type":"fetch"}`, "must be valid")
	for _, want := range []string{
		"<untrusted-content-",
		"status: 422",
		"origin_policy: allowed",
		"evidence: api_error",
		"draft=true",
		`"email":"bad"`,
		`"email":"must be valid"`,
		"timing:",
	} {
		if !strings.Contains(det422, want) {
			t.Errorf("422 drilldown missing %q:\n%s", want, det422)
		}
	}
	lower422 := strings.ToLower(det422)
	// Chromium can coalesce duplicate HTTP list fields when raw headers are unavailable.
	lower422 = strings.ReplaceAll(lower422, "x-field-error: email is invalid, slug already taken", "x-field-error: email is invalid\nx-field-error: slug already taken")
	for _, want := range []string{
		"x-trace: trace-422",
		"x-field-error: email is invalid",
		"x-field-error: slug already taken",
	} {
		if !strings.Contains(lower422, want) {
			t.Errorf("422 drilldown missing header %q:\n%s", want, det422)
		}
	}
	for _, leaked := range []string{"QUERY_SECRET_422", "PW_SECRET_422", "COOKIE_SECRET_422", "RESP_API_SECRET"} {
		if strings.Contains(det422, leaked) {
			t.Errorf("422 drilldown leaked %q:\n%s", leaked, det422)
		}
	}

	// GET /api/sessions/{id}/requests/{request_id} returns the same drilldown.
	if code := a.do(http.MethodGet, "/api/sessions/"+s.ID+"/requests/"+id422, "", &out); code != http.StatusOK || !strings.Contains(out["text"], "must be valid") {
		t.Fatalf("GET /requests/%s: %d %+v", id422, code, out)
	}

	// 2. Disallowed origin returning 200: metadata only, zero body/header/query leak.
	_, detDenied := waitDetail(`{"url":"/public-ok","status":"200"}`, "origin_policy: disallowed")
	for _, want := range []string{
		"status: 200",
		"origin_policy: disallowed",
		"response_body: unavailable (disallowed:",
	} {
		if !strings.Contains(detDenied, want) {
			t.Errorf("disallowed 200 drilldown missing %q:\n%s", want, detDenied)
		}
	}
	for _, leaked := range []string{"DENIED_Q_SECRET", "DENIED_HEADER_SECRET", "DENIED_BODY_SECRET"} {
		if strings.Contains(detDenied, leaked) {
			t.Errorf("disallowed 200 drilldown leaked %q:\n%s", leaked, detDenied)
		}
	}

	// 3. Redirect from trusted origin to denied auth host.
	_, detRedir1 := waitDetail(`{"url":"/redir-to-denied","status":"redirect"}`, "auth_redirect")
	if strings.Contains(detRedir1, "OAUTH_CODE_99") {
		t.Errorf("redirect hop 1 leaked denied query:\n%s", detRedir1)
	}
	_, detRedir2 := waitDetail(`{"url":"/login","status":"200"}`, "origin_policy: disallowed")
	for _, leaked := range []string{"OAUTH_CODE_99", "IDP_HEADER_SECRET", "IDP_BODY_SECRET"} {
		if strings.Contains(detRedir2, leaked) {
			t.Errorf("redirect hop 2 leaked %q:\n%s", leaked, detRedir2)
		}
	}

	// 4. Preflight + CORS failure, CSP block, oversized chunked, binary, cache hit.
	_, detCORS := waitDetail(`{"url":"/api/cors-fail","status":"failed"}`, "cors_error")
	if !strings.Contains(detCORS, "cors_error") {
		t.Errorf("CORS failure missing evidence:\n%s", detCORS)
	}
	_, detCSP := waitDetail(`{"url":"csp-blocked.invalid","status":"failed"}`, "csp_blocked")
	if !strings.Contains(detCSP, "csp_blocked") {
		t.Errorf("CSP block missing evidence:\n%s", detCSP)
	}
	_, detChunk := waitDetail(`{"url":"/api/chunked-big","status":"200"}`, "unavailable (oversized:")
	if !strings.Contains(detChunk, "unavailable (oversized:") {
		t.Errorf("chunked oversized missing reason:\n%s", detChunk)
	}
	_, detBin := waitDetail(`{"url":"/static/pixel.png","status":"200"}`, "unavailable (binary:")
	if !strings.Contains(detBin, "unavailable (binary:") {
		t.Errorf("binary image missing reason:\n%s", detBin)
	}
	_, detCache := waitDetail(`{"url":"/api/cached","status":"cached"}`, "cache_hit")
	if !strings.Contains(detCache, "cache_hit") {
		t.Errorf("cached request missing cache_hit:\n%s", detCache)
	}

	// 5. Stop + start invalidates old request ID (409).
	if code := a.do(http.MethodPost, debugPath, `{"action":"stop"}`, &out); code != http.StatusOK {
		t.Fatalf("debug stop: %d %+v", code, out)
	}
	if code := a.do(http.MethodPost, debugPath, `{"action":"start"}`, &out); code != http.StatusOK {
		t.Fatalf("debug restart: %d %+v", code, out)
	}
	if code := a.do(http.MethodPost, reqPath, fmt.Sprintf(`{"request_id":%q}`, id422), &errOut); code != http.StatusConflict {
		t.Fatalf("old request ID after restart: %d %+v, want 409", code, errOut)
	}
	if code := a.do(http.MethodPost, debugPath, `{"action":"stop"}`, &out); code != http.StatusOK {
		t.Fatalf("final debug stop: %d %+v", code, out)
	}
	if code := a.do(http.MethodDelete, "/api/sessions/"+s.ID, "", nil); code != http.StatusOK {
		t.Fatalf("stop API session: %d", code)
	}

	// 6. Visual mode refuses network and request inspection with 409.
	var vis sessionJSON
	if code := a.do(http.MethodPost, "/api/sessions", fmt.Sprintf(`{"profile": %q, "mode": "visual"}`, name), &vis); code != http.StatusCreated {
		t.Fatalf("start visual session: %d %+v", code, vis)
	}
	if code := a.do(http.MethodPost, "/api/sessions/"+vis.ID+"/network", `{}`, &errOut); code != http.StatusConflict || !strings.Contains(errOut["error"], "Visual mode") {
		t.Fatalf("Visual network: %d %+v", code, errOut)
	}
	if code := a.do(http.MethodPost, "/api/sessions/"+vis.ID+"/request", `{"request_id":"abcd-g1-r1"}`, &errOut); code != http.StatusConflict || !strings.Contains(errOut["error"], "Visual mode") {
		t.Fatalf("Visual request: %d %+v", code, errOut)
	}
	if code := a.do(http.MethodDelete, "/api/sessions/"+vis.ID, "", nil); code != http.StatusOK {
		t.Fatalf("stop visual session: %d", code)
	}
}
