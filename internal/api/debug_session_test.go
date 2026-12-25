package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"github.com/Oni-giri/browser-pier/internal/sessions/sessionstest"
)

func TestDebugRoutesContract(t *testing.T) {
	f := newFixture(t)
	visual := f.start(f.all, "google", "visual")
	apiSess := f.start(f.all, "github", "api")

	postPath := "/api/sessions/" + visual.ID + "/debug"
	getPath := "/api/sessions/" + visual.ID + "/debug"

	// Unauthenticated requests are refused with 401.
	if code := f.call("", http.MethodPost, postPath, `{"action":"status"}`, nil); code != http.StatusUnauthorized {
		t.Errorf("POST debug without token: %d", code)
	}
	if code := f.call("", http.MethodGet, getPath, "", nil); code != http.StatusUnauthorized {
		t.Errorf("GET debug without token: %d", code)
	}

	// Visual mode refuses both POST and GET with 409.
	var e map[string]string
	if code := f.call(f.all, http.MethodPost, postPath, `{"action":"status"}`, &e); code != http.StatusConflict || !strings.Contains(e["error"], "Visual mode") {
		t.Errorf("POST debug in Visual mode: %d %v", code, e)
	}
	if code := f.call(f.all, http.MethodGet, getPath, "", &e); code != http.StatusConflict || !strings.Contains(e["error"], "Visual mode") {
		t.Errorf("GET debug in Visual mode: %d %v", code, e)
	}

	// Scoped token cannot see github's session (404).
	if code := f.call(f.scoped, http.MethodPost, "/api/sessions/"+apiSess.ID+"/debug", `{"action":"status"}`, &e); code != http.StatusNotFound {
		t.Errorf("POST debug on out-of-scope session: %d %v", code, e)
	}
	if code := f.call(f.scoped, http.MethodGet, "/api/sessions/"+apiSess.ID+"/debug", "", &e); code != http.StatusNotFound {
		t.Errorf("GET debug on out-of-scope session: %d %v", code, e)
	}
	if code := f.call(f.all, http.MethodPost, "/api/sessions/nope/debug", `{"action":"status"}`, nil); code != http.StatusNotFound {
		t.Errorf("POST debug on missing session: %d", code)
	}

	// Invalid inputs return 400 before touching the browser.
	for _, body := range []string{`{"nonsense":1}`, `{}`, `{"action":"bogus"}`, `{"action":"start","ttl_seconds":9999}`} {
		if code := f.call(f.all, http.MethodPost, "/api/sessions/"+apiSess.ID+"/debug", body, &e); code != http.StatusBadRequest {
			t.Errorf("POST debug %s: %d %v", body, code, e)
		}
	}
	for _, query := range []string{"?unknown=1", "?limit=abc", "?limit=0", "?after=bad"} {
		if code := f.call(f.all, http.MethodGet, "/api/sessions/"+apiSess.ID+"/debug"+query, "", &e); code != http.StatusBadRequest {
			t.Errorf("GET debug %s: %d %v", query, code, e)
		}
	}

	// Disabled DevTools API profile refuses with 403.
	if code := f.call(f.all, http.MethodPost, "/api/sessions/"+apiSess.ID+"/debug", `{"action":"status"}`, &e); code != http.StatusForbidden {
		t.Errorf("POST debug with DevTools disabled: %d %v", code, e)
	}
	if code := f.call(f.all, http.MethodGet, "/api/sessions/"+apiSess.ID+"/debug", "", &e); code != http.StatusForbidden {
		t.Errorf("GET debug with DevTools disabled: %d %v", code, e)
	}

	// Idempotency-Key is refused on debug routes (built with API.agent).
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+"/api/sessions/"+apiSess.ID+"/debug", strings.NewReader(`{"action":"status"}`))
	req.Header.Set("Authorization", "Bearer "+f.all)
	req.Header.Set("Idempotency-Key", "k1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("POST debug with Idempotency-Key: %d, want 400", resp.StatusCode)
	}

	// Both routes are registered as scrubbed agentRoutes.
	routes := routeRecorder{}
	f.api.Register(routes)
	for _, pat := range []string{"POST /api/sessions/{id}/debug", "GET /api/sessions/{id}/debug"} {
		if _, ok := routes[pat].(agentRoute); !ok {
			t.Errorf("%s is not a scrubbed agentRoute", pat)
		}
	}
}

func TestDebugRoutesEndToEndAndIsolation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	f.installDebugBrowser()

	// Enable DevTools on google and create a second token with access to google.
	p, err := f.profiles.Get(ctx, "google")
	if err != nil {
		t.Fatal(err)
	}
	p.DevTools = true
	if _, err := f.profiles.Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	_, otherTok, err := f.tokens.Create(ctx, "other-agent", false, []string{"google"})
	if err != nil {
		t.Fatal(err)
	}

	sess := f.start(f.all, "google", "api")
	const secret = "VaultAPISecret77"
	if err := f.m.RegisterSecret(sess.ID, secret); err != nil {
		t.Fatal(err)
	}

	var out map[string]string
	path := "/api/sessions/" + sess.ID + "/debug"

	if code := f.call(f.all, http.MethodPost, path, `{"action":"start","ttl_seconds":120,"disable_cache":true}`, &out); code != http.StatusOK || !strings.HasPrefix(out["text"], "<untrusted-content-") || !strings.Contains(out["text"], "state: active") {
		t.Fatalf("start: %d %+v", code, out)
	}
	if code := f.call(f.all, http.MethodPost, path, `{"action":"mark","label":"step one `+secret+`"}`, &out); code != http.StatusOK || strings.Contains(out["text"], secret) || !strings.Contains(out["text"], "mark step one") {
		t.Fatalf("mark: %d %+v", code, out)
	}
	firstID := regexp.MustCompile(`([a-z][a-z0-9]{3}-g\d+-e\d+)`).FindString(out["text"])
	if firstID == "" {
		t.Fatalf("missing event ID in mark response: %s", out["text"])
	}

	// GET status returns matching fenced history.
	if code := f.call(f.all, http.MethodGet, path, "", &out); code != http.StatusOK || !strings.HasPrefix(out["text"], "<untrusted-content-") || !strings.Contains(out["text"], "mark step one") {
		t.Fatalf("GET status: %d %+v", code, out)
	}

	// Other agent token on same profile cannot see or interfere with recording.
	if code := f.call(otherTok, http.MethodGet, path, "", &out); code != http.StatusOK || !strings.Contains(out["text"], "state: none") || strings.Contains(out["text"], "step one") {
		t.Fatalf("other token GET status leaked recording: %d %+v", code, out)
	}
	if code := f.call(otherTok, http.MethodPost, path, `{"action":"stop"}`, &out); code != http.StatusConflict {
		t.Fatalf("other token stop: %d %+v, want 409", code, out)
	}

	// Clear invalidates firstID; GET ?after=firstID returns 409.
	if code := f.call(f.all, http.MethodPost, path, `{"action":"clear"}`, &out); code != http.StatusOK || !strings.Contains(out["text"], "generation: 2") {
		t.Fatalf("clear: %d %+v", code, out)
	}
	if code := f.call(f.all, http.MethodGet, path+"?after="+firstID, "", &out); code != http.StatusConflict {
		t.Fatalf("GET status with stale pre-clear ID: %d %+v, want 409", code, out)
	}

	// Stop detaches and retains stopped state.
	if code := f.call(f.all, http.MethodPost, path, `{"action":"stop"}`, &out); code != http.StatusOK || !strings.Contains(out["text"], "state: stopped") {
		t.Fatalf("stop: %d %+v", code, out)
	}
}

func (f *fixture) installDebugBrowser() {
	// Serve a minimal CDP fake on the control socket for start/mark/clear/stop.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	mux.HandleFunc("POST /input/release", func(w http.ResponseWriter, r *http.Request) { sessionstest.AnswerLift(w, r) })
	mux.HandleFunc("DELETE /input/clipboard", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("GET /cdp/json/version", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"Browser":"Chrome/156","webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/fake"}`)
	})
	mux.HandleFunc("GET /cdp/devtools/browser/fake", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var req struct {
				ID        int64  `json:"id"`
				SessionID string `json:"sessionId"`
				Method    string `json:"method"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			var res any = map[string]any{}
			switch req.Method {
			case "Target.getTargets":
				res = map[string]any{"targetInfos": []map[string]any{
					{"targetId": "T1", "type": "page", "url": "https://app.example/home", "title": "Home"},
				}}
			case "Target.attachToTarget":
				res = map[string]any{"sessionId": "S1"}
			case "Page.getFrameTree":
				res = map[string]any{"frameTree": map[string]any{
					"frame": map[string]any{"id": "F1", "loaderId": "L1", "url": "https://app.example/home"},
				}}
			case "Page.createIsolatedWorld":
				res = map[string]any{"executionContextId": 101}
			case "Runtime.evaluate":
				res = map[string]any{"result": map[string]any{"type": "object", "objectId": "obj-global"}}
			case "Runtime.callFunctionOn":
				res = map[string]any{"result": map[string]any{"type": "string", "value": "visible"}}
			}
			out := map[string]any{"id": req.ID, "result": res}
			if req.SessionID != "" {
				out["sessionId"] = req.SessionID
			}
			raw, _ := json.Marshal(out)
			_ = conn.Write(r.Context(), websocket.MessageText, raw)
		}
	})
	f.rt.Control = mux
}
