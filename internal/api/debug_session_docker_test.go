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
	"sync/atomic"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/browsertest"
	"github.com/Oni-giri/browser-pier/internal/handoff"
	"github.com/Oni-giri/browser-pier/internal/profiles"
)

// TestDebugSessionRealChromium exercises the bounded debugging session end to
// end against a real Chromium container: disabled and Visual refusals, start
// with reversible disable_cache, mark, delayed failure after act, navigation
// and popup boundaries, stop with retained history, human handoff purge with
// intervention marker and no auto-resume, and explicit restart.
func TestDebugSessionRealChromium(t *testing.T) {
	a := newRealAPI(t)

	var assetHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /page1", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><head><title>Debug Page 1</title></head><body>
<h1>Debug Page 1</h1>
<button id="failBtn" type="button">Trigger delayed failure</button>
<button id="popupBtn" type="button">Open popup</button>
<script>
document.getElementById('failBtn').addEventListener('click', () => {
  setTimeout(() => {
    fetch('/api/fail?token=secret_query_val', {method: 'POST'}).catch(() => {});
    console.error('delayed boom after click');
  }, 200);
});
document.getElementById('popupBtn').addEventListener('click', () => {
  window.open('/popup?code=secret_code', '_blank');
});
</script>
<script src="/asset.js"></script>
</body></html>`)
	})
	mux.HandleFunc("GET /page2", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><head><title>Debug Page 2</title></head><body>
<h1>Debug Page 2</h1>
<script>console.warn('arrived on page2');</script>
</body></html>`)
	})
	mux.HandleFunc("GET /popup", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><head><title>Popup</title></head><body><p>Popup body</p></body></html>`)
	})
	mux.HandleFunc("POST /api/fail", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upstream failure", http.StatusInternalServerError)
	})
	mux.HandleFunc("GET /asset.js", func(w http.ResponseWriter, _ *http.Request) {
		assetHits.Add(1)
		w.Header().Set("Content-Type", "application/javascript")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = io.WriteString(w, `window.__assetLoaded = true;`)
	})

	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	baseURL := "http://" + net.JoinHostPort(browsertest.SiteHost(t), strconv.Itoa(ln.Addr().(*net.TCPAddr).Port))

	name := fmt.Sprintf("dbg%d", time.Now().UnixNano()%1e9)
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "browserpier-"+name).Run() })

	if code := a.do(http.MethodPost, "/api/profiles", fmt.Sprintf(`{"name": %q, "default_mode": "api", "screen": {"width": 1280, "height": 800}}`, name), nil); code != http.StatusCreated {
		t.Fatalf("create profile: %d", code)
	}
	a.allowLocalNetwork(t, name)

	// 1. Disabled DevTools profile refuses debug calls with 403.
	var s sessionJSON
	if code := a.do(http.MethodPost, "/api/sessions", fmt.Sprintf(`{"profile": %q}`, name), &s); code != http.StatusCreated {
		t.Fatalf("start (devtools off): %d", code)
	}
	var errOut map[string]string
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/debug", `{"action":"start"}`, &errOut); code != http.StatusForbidden {
		t.Fatalf("disabled devtools start: %d %+v, want 403", code, errOut)
	}
	if code := a.do(http.MethodDelete, "/api/sessions/"+s.ID, "", nil); code != http.StatusOK {
		t.Fatalf("stop before enabling devtools: %d", code)
	}

	// Enable DevTools and link handoff policy while stopped, then start in API mode.
	p, err := a.m.Profiles().Get(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	p.DevTools = true
	p.HandoffPolicy = profiles.PolicyLink
	if _, err := a.m.Profiles().Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if code := a.do(http.MethodPost, "/api/sessions", fmt.Sprintf(`{"profile": %q}`, name), &s); code != http.StatusCreated {
		t.Fatalf("start (devtools on): %d", code)
	}

	// Open /page1 first to warm cache, then start recording with disable_cache: true.
	var navOut map[string]string
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/navigate", fmt.Sprintf(`{"url": %q}`, baseURL+"/page1"), &navOut); code != http.StatusOK {
		t.Fatalf("navigate page1: %d %+v", code, navOut)
	}
	hitsBefore := assetHits.Load()

	var dbgOut map[string]string
	debugPath := "/api/sessions/" + s.ID + "/debug"
	if code := a.do(http.MethodPost, debugPath, `{"action":"start","ttl_seconds":300,"disable_cache":true}`, &dbgOut); code != http.StatusOK || !strings.HasPrefix(dbgOut["text"], "<untrusted-content-") || !strings.Contains(dbgOut["text"], "state: active") {
		t.Fatalf("debug start: %d %+v", code, dbgOut)
	}

	// Mark before action.
	if code := a.do(http.MethodPost, debugPath, `{"action":"mark","label":"before action"}`, &dbgOut); code != http.StatusOK || !strings.Contains(dbgOut["text"], "mark before action") {
		t.Fatalf("debug mark: %d %+v", code, dbgOut)
	}
	markID := regexp.MustCompile(`([a-z][a-z0-9]{3}-g\d+-e\d+)`).FindString(dbgOut["text"])
	if markID == "" {
		t.Fatalf("missing generation-scoped mark ID:\n%s", dbgOut["text"])
	}

	// Reload /page1 while disable_cache is true: /asset.js must bypass cache and hit the server.
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/navigate", `{"action":"reload"}`, &navOut); code != http.StatusOK {
		t.Fatalf("reload page1: %d %+v", code, navOut)
	}
	if assetHits.Load() <= hitsBefore {
		t.Fatalf("disable_cache did not bypass cache on reload: hits before=%d after=%d", hitsBefore, assetHits.Load())
	}

	// Act: trigger delayed failure (200ms after click) and popup.
	var actOut map[string]string
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/act", `{"steps":[{"action":"click","target":"role=button[name=\"Trigger delayed failure\"]","pace":"instant"},{"action":"click","target":"role=button[name=\"Open popup\"]","pace":"instant"}]}`, &actOut); code != http.StatusOK {
		t.Fatalf("act: %d %+v", code, actOut)
	}

	// Wait for delayed POST /api/fail (500) and delayed console.error to arrive in debug history.
	deadline := time.Now().Add(10 * time.Second)
	var statusText string
	for {
		if code := a.do(http.MethodGet, debugPath+"?limit=100", "", &dbgOut); code != http.StatusOK {
			t.Fatalf("GET debug status: %d %+v", code, dbgOut)
		}
		statusText = dbgOut["text"]
		if strings.Contains(statusText, "status 500") && strings.Contains(statusText, "delayed boom after click") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("delayed failure never recorded:\n%s", statusText)
		}
		time.Sleep(150 * time.Millisecond)
	}

	// Switch back to t1 if popup took focus, then navigate to /page2.
	_ = a.do(http.MethodPost, "/api/sessions/"+s.ID+"/tabs", `{"action":"switch","id":"t1"}`, nil)
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/navigate", fmt.Sprintf(`{"url": %q}`, baseURL+"/page2"), &navOut); code != http.StatusOK {
		t.Fatalf("navigate page2: %d %+v", code, navOut)
	}

	deadline = time.Now().Add(10 * time.Second)
	for {
		if code := a.do(http.MethodGet, debugPath+"?limit=100", "", &dbgOut); code != http.StatusOK {
			t.Fatalf("GET debug status after nav: %d %+v", code, dbgOut)
		}
		statusText = dbgOut["text"]
		if strings.Contains(statusText, "arrived on page2") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("page2 warning never recorded:\n%s", statusText)
		}
		time.Sleep(150 * time.Millisecond)
	}

	// Verify monotonic ordering across mark -> action -> delayed failure -> navigation -> page2 console, and redaction.
	ordered := []string{
		"mark before action",
		"action:start",
		"delayed boom after click",
		"/page2",
		"arrived on page2",
	}
	pos := 0
	for _, want := range ordered {
		i := strings.Index(statusText[pos:], want)
		if i < 0 {
			t.Fatalf("missing or out-of-order %q in:\n%s", want, statusText)
		}
		pos += i + len(want)
	}
	if !strings.Contains(statusText, "popup:") {
		t.Errorf("expected explicit popup boundary in:\n%s", statusText)
	}
	for _, leaked := range []string{"secret_query_val", "secret_code"} {
		if strings.Contains(statusText, leaked) {
			t.Errorf("debug output leaked query param %q:\n%s", leaked, statusText)
		}
	}

	// Incremental cursor read with after=markID omits mark before action.
	if code := a.do(http.MethodGet, debugPath+"?after="+markID+"&limit=100", "", &dbgOut); code != http.StatusOK || strings.Contains(dbgOut["text"], "mark before action") || !strings.Contains(dbgOut["text"], "arrived on page2") {
		t.Fatalf("after cursor read: %d\n%s", code, dbgOut["text"])
	}

	// Stop recording: detaches, restores cache, retains readable history.
	if code := a.do(http.MethodPost, debugPath, `{"action":"stop"}`, &dbgOut); code != http.StatusOK || !strings.Contains(dbgOut["text"], "state: stopped") || !strings.Contains(dbgOut["text"], "cache_disabled: true (restored: true)") {
		t.Fatalf("debug stop: %d %+v", code, dbgOut)
	}
	if code := a.do(http.MethodGet, debugPath, "", &dbgOut); code != http.StatusOK || !strings.Contains(dbgOut["text"], "state: stopped") || !strings.Contains(dbgOut["text"], "cache_disabled: true (restored: true)") || !strings.Contains(dbgOut["text"], "arrived on page2") {
		t.Fatalf("retained history after stop: %d %+v", code, dbgOut)
	}

	// Verify browser cache was restored: load /page1 once with cache enabled,
	// navigate away and back, and confirm /asset.js is served from browser cache.
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/navigate", fmt.Sprintf(`{"url": %q}`, baseURL+"/page1"), &navOut); code != http.StatusOK {
		t.Fatalf("navigate page1 after stop: %d %+v", code, navOut)
	}
	hitsAfterStop := assetHits.Load()
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/navigate", fmt.Sprintf(`{"url": %q}`, baseURL+"/page2"), &navOut); code != http.StatusOK {
		t.Fatalf("navigate page2 after stop: %d %+v", code, navOut)
	}
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/navigate", fmt.Sprintf(`{"url": %q}`, baseURL+"/page1"), &navOut); code != http.StatusOK {
		t.Fatalf("second navigate page1 after stop: %d %+v", code, navOut)
	}
	if got := assetHits.Load(); got != hitsAfterStop {
		t.Fatalf("cache was not restored after stop: asset hits went from %d to %d", hitsAfterStop, got)
	}
	// Return to /page2 so its pre-handoff console warning is retained in V8's buffer.
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/navigate", fmt.Sprintf(`{"url": %q}`, baseURL+"/page2"), &navOut); code != http.StatusOK {
		t.Fatalf("navigate page2 before handoff: %d %+v", code, navOut)
	}

	// Handoff purge & no auto-resume: start a fresh recording, add mark, hand over, take control, return.
	if code := a.do(http.MethodPost, debugPath, `{"action":"start"}`, &dbgOut); code != http.StatusOK {
		t.Fatalf("restart before handoff: %d %+v", code, dbgOut)
	}
	if code := a.do(http.MethodPost, debugPath, `{"action":"mark","label":"secret before handoff"}`, &dbgOut); code != http.StatusOK {
		t.Fatalf("mark before handoff: %d %+v", code, dbgOut)
	}
	var ho struct {
		ID string `json:"id"`
	}
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/handoff", `{"reason":"manual_step","detail":"test handoff purge"}`, &ho); code != http.StatusCreated || ho.ID == "" {
		t.Fatalf("open handoff: %d %+v", code, ho)
	}
	// Refused while handoff is open.
	if code := a.do(http.MethodGet, debugPath, "", &errOut); code != http.StatusConflict {
		t.Fatalf("status during handoff: %d %+v, want 409", code, errOut)
	}
	const holder = "test person"
	h, err := a.ho.Get(context.Background(), ho.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.ho.Unlock(context.Background(), h, holder); err != nil {
		t.Fatal(err)
	}
	epoch, ok := a.m.HelpEpoch(s.ID)
	if !ok {
		t.Fatal("no open handoff")
	}
	if _, err := a.m.TakeControlTurnByLink(s.ID, holder, epoch); err != nil {
		t.Fatal(err)
	}
	// No page target may remain attached during human control.
	sock := a.m.Layout().ControlSocket(s.Profile)
	for _, target := range targets(t, sock) {
		if target.Type == "page" && target.Attached {
			t.Fatalf("page target remained attached during human control")
		}
	}
	if code := a.do(http.MethodGet, debugPath, "", &errOut); code != http.StatusConflict {
		t.Fatalf("status during human control: %d %+v, want 409", code, errOut)
	}
	if _, err := a.ho.Finish(context.Background(), h, handoff.Done, "returned"); err != nil {
		t.Fatal(err)
	}
	a.m.ReleaseControl(s.ID)

	// After handback: purged, intervention marker only, never auto-resumed.
	if code := a.do(http.MethodGet, debugPath, "", &dbgOut); code != http.StatusOK || !strings.Contains(dbgOut["text"], "state: intervened") || !strings.Contains(dbgOut["text"], "intervention:") || strings.Contains(dbgOut["text"], "secret before handoff") {
		t.Fatalf("after handback status: %d\n%s", code, dbgOut["text"])
	}
	if code := a.do(http.MethodPost, debugPath, `{"action":"mark","label":"should fail"}`, &errOut); code != http.StatusConflict {
		t.Fatalf("mark while intervened: %d %+v, want 409", code, errOut)
	}

	// Explicit restart works cleanly after intervention and does not replay pre-handoff console history.
	if code := a.do(http.MethodPost, debugPath, `{"action":"start"}`, &dbgOut); code != http.StatusOK || !strings.Contains(dbgOut["text"], "state: active") {
		t.Fatalf("explicit restart: %d %+v", code, dbgOut)
	}
	if code := a.do(http.MethodPost, debugPath, `{"action":"mark","label":"after explicit restart"}`, &dbgOut); code != http.StatusOK || !strings.Contains(dbgOut["text"], "after explicit restart") {
		t.Fatalf("mark after restart: %d %+v", code, dbgOut)
	}
	if code := a.do(http.MethodGet, debugPath, "", &dbgOut); code != http.StatusOK || !strings.Contains(dbgOut["text"], "after explicit restart") || strings.Contains(dbgOut["text"], "arrived on page2") {
		t.Fatalf("post-handoff recording replayed pre-handoff console or missed mark: %d\n%s", code, dbgOut["text"])
	}
	if code := a.do(http.MethodPost, debugPath, `{"action":"stop"}`, &dbgOut); code != http.StatusOK {
		t.Fatalf("final debug stop: %d %+v", code, dbgOut)
	}
	for _, target := range targets(t, sock) {
		if target.Type == "page" && target.Attached {
			t.Fatalf("page target remained attached after debug stop")
		}
	}
	if code := a.do(http.MethodDelete, "/api/sessions/"+s.ID, "", nil); code != http.StatusOK {
		t.Fatalf("stop API session: %d", code)
	}

	// Visual mode refuses browser_debug even on a DevTools-enabled profile.
	var vis sessionJSON
	if code := a.do(http.MethodPost, "/api/sessions", fmt.Sprintf(`{"profile": %q, "mode": "visual"}`, name), &vis); code != http.StatusCreated {
		t.Fatalf("start visual session: %d %+v", code, vis)
	}
	if code := a.do(http.MethodPost, "/api/sessions/"+vis.ID+"/debug", `{"action":"start"}`, &errOut); code != http.StatusConflict || !strings.Contains(errOut["error"], "Visual mode") {
		t.Fatalf("debug start in Visual mode: %d %+v", code, errOut)
	}
	if code := a.do(http.MethodDelete, "/api/sessions/"+vis.ID, "", nil); code != http.StatusOK {
		t.Fatalf("stop visual session: %d", code)
	}
}
