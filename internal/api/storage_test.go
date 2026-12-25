package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"

	"github.com/Oni-giri/browser-pier/internal/sessions/sessionstest"
)

func TestStorageRoutesContract(t *testing.T) {
	f := newFixture(t)
	visual := f.start(f.all, "google", "visual")
	apiSess := f.start(f.all, "github", "api")

	visPath := "/api/sessions/" + visual.ID + "/storage"
	apiPath := "/api/sessions/" + apiSess.ID + "/storage"

	// Unauthenticated requests are refused with 401.
	if code := f.call("", http.MethodPost, visPath, `{}`, nil); code != http.StatusUnauthorized {
		t.Errorf("POST storage without token: %d", code)
	}
	if code := f.call("", http.MethodGet, visPath, "", nil); code != http.StatusUnauthorized {
		t.Errorf("GET storage without token: %d", code)
	}

	// Visual mode refuses both POST and GET with 409.
	var e map[string]string
	if code := f.call(f.all, http.MethodPost, visPath, `{}`, &e); code != http.StatusConflict || !strings.Contains(e["error"], "Visual mode") {
		t.Errorf("POST storage in Visual mode: %d %v", code, e)
	}
	if code := f.call(f.all, http.MethodGet, visPath, "", &e); code != http.StatusConflict || !strings.Contains(e["error"], "Visual mode") {
		t.Errorf("GET storage in Visual mode: %d %v", code, e)
	}

	// Scoped token cannot see github's session (404).
	if code := f.call(f.scoped, http.MethodPost, apiPath, `{}`, &e); code != http.StatusNotFound {
		t.Errorf("POST storage on out-of-scope session: %d %v", code, e)
	}
	if code := f.call(f.scoped, http.MethodGet, apiPath, "", &e); code != http.StatusNotFound {
		t.Errorf("GET storage on out-of-scope session: %d %v", code, e)
	}
	if code := f.call(f.all, http.MethodPost, "/api/sessions/nope/storage", `{}`, nil); code != http.StatusNotFound {
		t.Errorf("POST storage on missing session: %d", code)
	}

	// Invalid bodies — including arbitrary origin/url fields — return 400.
	for _, body := range []string{
		`{"origin":"https://alpha.test"}`,
		`{"url":"https://alpha.test/app"}`,
		`{"areas":["indexeddb"]}`,
		`{"areas":["cookies","cookies"]}`,
		`{"limit":0}`,
		`{"limit":101}`,
	} {
		if code := f.call(f.all, http.MethodPost, apiPath, body, &e); code != http.StatusBadRequest {
			t.Errorf("POST storage %s: %d %v", body, code, e)
		}
	}
	for _, query := range []string{
		"?origin=https://alpha.test",
		"?url=https://alpha.test/app",
		"?unknown=1",
		"?area=",
		"?areas=indexeddb",
		"?limit=abc",
		"?limit=0",
	} {
		if code := f.call(f.all, http.MethodGet, apiPath+query, "", &e); code != http.StatusBadRequest {
			t.Errorf("GET storage %s: %d %v", query, code, e)
		}
	}

	// Disabled DevTools API profile refuses with 403.
	if code := f.call(f.all, http.MethodPost, apiPath, `{}`, &e); code != http.StatusForbidden {
		t.Errorf("POST storage with DevTools disabled: %d %v", code, e)
	}
	if code := f.call(f.all, http.MethodGet, apiPath, "", &e); code != http.StatusForbidden {
		t.Errorf("GET storage with DevTools disabled: %d %v", code, e)
	}

	// DevTools enabled without approved origins (metadata-only) refuses with 403.
	p, err := f.profiles.Get(context.Background(), "github")
	if err != nil {
		t.Fatal(err)
	}
	p.DevTools = true
	if _, err := f.profiles.Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if code := f.call(f.all, http.MethodPost, apiPath, `{}`, &e); code != http.StatusForbidden {
		t.Errorf("POST storage metadata-only: %d %v", code, e)
	}

	// Idempotency-Key is refused on storage routes (built with API.agent).
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+apiPath, strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+f.all)
	req.Header.Set("Idempotency-Key", "k1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("POST storage with Idempotency-Key: %d, want 400", resp.StatusCode)
	}

	// Both routes are registered as scrubbed agentRoutes.
	routes := routeRecorder{}
	f.api.Register(routes)
	for _, pat := range []string{"POST /api/sessions/{id}/storage", "GET /api/sessions/{id}/storage"} {
		if _, ok := routes[pat].(agentRoute); !ok {
			t.Errorf("%s is not a scrubbed agentRoute", pat)
		}
	}
}

func TestStorageRoutesEndToEndAndDebugBypass(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	var mu sync.Mutex
	curOrigin := "https://alpha.test"
	var swBypassStates []bool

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
				ID        int64           `json:"id"`
				SessionID string          `json:"sessionId"`
				Method    string          `json:"method"`
				Params    json.RawMessage `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			mu.Lock()
			origin := curOrigin
			mu.Unlock()
			var res any = map[string]any{}
			switch req.Method {
			case "Target.getTargets":
				res = map[string]any{"targetInfos": []map[string]any{
					{"targetId": "T1", "type": "page", "url": origin + "/app", "title": "App"},
				}}
			case "Target.attachToTarget":
				res = map[string]any{"sessionId": "S1"}
			case "Page.getFrameTree":
				res = map[string]any{"frameTree": map[string]any{
					"frame": map[string]any{
						"id":             "F1",
						"loaderId":       "L1",
						"url":            origin + "/app",
						"securityOrigin": origin,
					},
				}}
			case "Page.createIsolatedWorld":
				res = map[string]any{"executionContextId": 101}
			case "Runtime.evaluate":
				res = map[string]any{"result": map[string]any{"type": "object", "objectId": "obj-global"}}
			case "Runtime.callFunctionOn":
				var p struct {
					FunctionDeclaration string `json:"functionDeclaration"`
				}
				_ = json.Unmarshal(req.Params, &p)
				if strings.Contains(p.FunctionDeclaration, "visibilityState") {
					res = map[string]any{"result": map[string]any{"type": "string", "value": "visible"}}
				} else {
					res = map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{
						"origin":        origin,
						"selfOrigin":    origin,
						"href":          origin + "/app",
						"secureContext": true,
						"local": map[string]any{
							"available": true,
							"total":     2,
							"matched":   2,
							"entries": []map[string]any{
								{"key": "theme", "value": "dark"},
								{"key": "api_token", "value": "secret-token-value"},
							},
						},
						"session":     map[string]any{"available": true, "total": 0, "matched": 0, "entries": []any{}},
						"swSupported": true,
						"swChecked":   true,
						"swRegs": []map[string]any{
							{
								"scope":          origin + "/",
								"updateViaCache": "imports",
								"active":         map[string]any{"scriptURL": origin + "/sw.js", "state": "activated"},
							},
						},
					}}}
				}
			case "Network.getCookies":
				res = map[string]any{"cookies": []map[string]any{
					{
						"name":     "sid",
						"value":    "COOKIE-SECRET-NEVER-VISIBLE",
						"domain":   "alpha.test",
						"path":     "/",
						"httpOnly": true,
						"secure":   true,
						"session":  true,
						"sameSite": "Lax",
					},
				}}
			case "Network.setBypassServiceWorker":
				var p struct {
					Bypass bool `json:"bypass"`
				}
				if json.Unmarshal(req.Params, &p) == nil {
					mu.Lock()
					swBypassStates = append(swBypassStates, p.Bypass)
					mu.Unlock()
				}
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

	p, err := f.profiles.Get(ctx, "github")
	if err != nil {
		t.Fatal(err)
	}
	p.DevTools = true
	p.DevToolsOrigins = "https://alpha.test"
	if _, err := f.profiles.Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	sess := f.start(f.all, "github", "api")

	// POST /storage on approved origin returns fenced, sanitized output without cookie value.
	var out map[string]string
	if code := f.call(f.all, http.MethodPost, "/api/sessions/"+sess.ID+"/storage", `{"limit":10}`, &out); code != http.StatusOK {
		t.Fatalf("POST storage: %d %+v", code, out)
	}
	txt := out["text"]
	if !strings.HasPrefix(txt, "<untrusted-content-") || !strings.Contains(txt, "theme = dark") || !strings.Contains(txt, "api_token = [redacted]") || !strings.Contains(txt, "name=sid") || !strings.Contains(txt, "httpOnly=true") || !strings.Contains(txt, "scope=https://alpha.test/") {
		t.Fatalf("unexpected POST storage output:\n%s", txt)
	}
	if strings.Contains(txt, "COOKIE-SECRET-NEVER-VISIBLE") || strings.Contains(txt, "secret-token-value") {
		t.Fatalf("storage leaked secret:\n%s", txt)
	}

	// GET /storage with query params works.
	if code := f.call(f.all, http.MethodGet, "/api/sessions/"+sess.ID+"/storage?areas=cookies,service_workers&limit=5", "", &out); code != http.StatusOK || !strings.Contains(out["text"], "name=sid") || strings.Contains(out["text"], "### localStorage") {
		t.Fatalf("GET storage filtered: %d %+v", code, out)
	}

	// Blocked origin returns 403 and no values.
	mu.Lock()
	curOrigin = "https://beta.test"
	mu.Unlock()
	var errOut map[string]string
	if code := f.call(f.all, http.MethodGet, "/api/sessions/"+sess.ID+"/storage", "", &errOut); code != http.StatusForbidden {
		t.Fatalf("blocked origin GET storage: %d %+v, want 403", code, errOut)
	}

	// Reversible bypass_service_worker through POST /debug.
	if code := f.call(f.all, http.MethodPost, "/api/sessions/"+sess.ID+"/debug", `{"action":"start","bypass_service_worker":true}`, &out); code != http.StatusOK || !strings.Contains(out["text"], "service_worker_bypass: true") {
		t.Fatalf("POST debug start with bypass_service_worker: %d %+v", code, out)
	}
	if code := f.call(f.all, http.MethodPost, "/api/sessions/"+sess.ID+"/debug", `{"action":"stop"}`, &out); code != http.StatusOK || !strings.Contains(out["text"], "service_worker_bypass: true (restored: true)") {
		t.Fatalf("POST debug stop restoring bypass_service_worker: %d %+v", code, out)
	}
	mu.Lock()
	gotStates := slices.Clone(swBypassStates)
	mu.Unlock()
	if !slices.Equal(gotStates, []bool{true, false}) {
		t.Fatalf("bypass_service_worker wire states = %v, want [true false]", gotStates)
	}
}
