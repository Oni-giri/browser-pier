package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Oni-giri/browser-pier/internal/sessions/sessionstest"
)

func TestConsoleCaptureRoutesContract(t *testing.T) {
	f := newFixture(t)
	visual := f.start(f.all, "google", "visual")
	apiSess := f.start(f.all, "github", "api")

	visPath := "/api/sessions/" + visual.ID + "/console"
	apiPath := "/api/sessions/" + apiSess.ID + "/console"

	// Unauthenticated requests are refused with 401.
	if code := f.call("", http.MethodPost, visPath, `{}`, nil); code != http.StatusUnauthorized {
		t.Errorf("POST console without token: %d", code)
	}

	// Visual mode refuses with 409.
	var e map[string]string
	if code := f.call(f.all, http.MethodPost, visPath, `{}`, &e); code != http.StatusConflict || !strings.Contains(e["error"], "Visual mode") {
		t.Errorf("POST console in Visual mode: %d %v", code, e)
	}

	// Scoped token cannot see github's session (404).
	if code := f.call(f.scoped, http.MethodPost, apiPath, `{}`, &e); code != http.StatusNotFound {
		t.Errorf("POST console on out-of-scope session: %d %v", code, e)
	}
	if code := f.call(f.all, http.MethodPost, "/api/sessions/nope/console", `{}`, nil); code != http.StatusNotFound {
		t.Errorf("POST console on missing session: %d", code)
	}

	// Invalid inputs return 400 before touching DevTools or browser.
	for _, body := range []string{
		`{"nonsense":1}`,
		`{"levels":["bogus"]}`,
		`{"context":"iframe"}`,
		`{"text":"   "}`,
		`{"text":"bad\ntext"}`,
		`{"after":"not-an-id"}`,
		`{"limit":0}`,
		`{"limit":101}`,
	} {
		if code := f.call(f.all, http.MethodPost, apiPath, body, &e); code != http.StatusBadRequest {
			t.Errorf("POST console %s: %d %v", body, code, e)
		}
	}

	// Disabled DevTools API profile refuses with 403.
	if code := f.call(f.all, http.MethodPost, apiPath, `{"levels":["log"]}`, &e); code != http.StatusForbidden {
		t.Errorf("POST console with DevTools disabled: %d %v", code, e)
	}

	// Idempotency-Key is refused on console route (built with API.agent).
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+apiPath, strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+f.all)
	req.Header.Set("Idempotency-Key", "k1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("POST console with Idempotency-Key: %d, want 400", resp.StatusCode)
	}

	// Route is registered as a scrubbed agentRoute.
	routes := routeRecorder{}
	f.api.Register(routes)
	if _, ok := routes["POST /api/sessions/{id}/console"].(agentRoute); !ok {
		t.Errorf("POST /api/sessions/{id}/console is not a scrubbed agentRoute")
	}
}

func TestConsoleCaptureRouteEndToEnd(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	var mu, wmu sync.Mutex
	var activeWS *websocket.Conn
	writeWS := func(conn *websocket.Conn, raw []byte) {
		wmu.Lock()
		defer wmu.Unlock()
		_ = conn.Write(context.Background(), websocket.MessageText, raw)
	}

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
		mu.Lock()
		activeWS = conn
		mu.Unlock()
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
			writeWS(conn, raw)
		}
	})
	f.rt.Control = mux

	p, err := f.profiles.Get(ctx, "google")
	if err != nil {
		t.Fatal(err)
	}
	p.DevTools = true
	if _, err := f.profiles.Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	sess := f.start(f.all, "google", "api")
	const secret = "VaultConsoleAPISecret91"
	if err := f.m.RegisterSecret(sess.ID, secret); err != nil {
		t.Fatal(err)
	}

	debugPath := "/api/sessions/" + sess.ID + "/debug"
	consolePath := "/api/sessions/" + sess.ID + "/console"
	var out map[string]string

	if code := f.call(f.all, http.MethodPost, debugPath, `{"action":"start"}`, &out); code != http.StatusOK {
		t.Fatalf("debug start: %d %+v", code, out)
	}

	mu.Lock()
	ws := activeWS
	mu.Unlock()
	if ws == nil {
		t.Fatal("missing fake browser WS connection")
	}

	ts := time.Now().Add(5 * time.Second).UnixMilli()
	writeWS(ws, fmt.Appendf(nil, `{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":%d,"type":"log","args":[{"type":"string","value":"api capture log %s"}]}}`, ts, secret))
	writeWS(ws, fmt.Appendf(nil, `{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":%d,"type":"log","args":[{"type":"string","value":"api capture log %s"}]}}`, ts+50, secret))
	writeWS(ws, fmt.Appendf(nil, `{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":%d,"type":"debug","args":[{"type":"object","preview":{"type":"object","properties":[{"name":"ok","type":"boolean","value":"true"},{"name":"password","type":"string","value":"p@ss"},{"name":"badGetter","type":"accessor"}]}}]}}`, ts+100))

	deadline := time.Now().Add(2 * time.Second)
	for {
		if code := f.call(f.all, http.MethodPost, consolePath, `{}`, &out); code == http.StatusOK && strings.Contains(out["text"], "badGetter: [getter]") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for captured console events; last=%+v", out)
		}
		time.Sleep(10 * time.Millisecond)
	}

	if !strings.HasPrefix(out["text"], "<untrusted-content-") {
		t.Fatalf("console response not fenced:\n%s", out["text"])
	}
	for _, want := range []string{
		"source: debug recording ",
		"log=2",
		"debug=1",
		"api capture log <hidden> (x2",
		"ok: true",
		"password: [redacted]",
		"badGetter: [getter]",
	} {
		if !strings.Contains(out["text"], want) {
			t.Errorf("console response missing %q:\n%s", want, out["text"])
		}
	}
	for _, bad := range []string{secret, "p@ss"} {
		if strings.Contains(out["text"], bad) {
			t.Errorf("console response leaked %q:\n%s", bad, out["text"])
		}
	}

	// Filter by level & text via REST body.
	if code := f.call(f.all, http.MethodPost, consolePath, `{"levels":["debug"],"text":"badgetter","limit":5}`, &out); code != http.StatusOK {
		t.Fatalf("filtered console: %d %+v", code, out)
	}
	if !strings.Contains(out["text"], "badGetter: [getter]") || strings.Contains(out["text"], "api capture log") {
		t.Fatalf("filtered console wrong result:\n%s", out["text"])
	}

	if code := f.call(f.all, http.MethodPost, debugPath, `{"action":"stop"}`, &out); code != http.StatusOK {
		t.Fatalf("debug stop: %d %+v", code, out)
	}
}
