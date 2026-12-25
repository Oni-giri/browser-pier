package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Oni-giri/browser-pier/internal/sessions/sessionstest"
)

func TestDebugRequestRoutesContract(t *testing.T) {
	f := newFixture(t)
	visual := f.start(f.all, "google", "visual")
	apiSess := f.start(f.all, "github", "api")

	netPath := "/api/sessions/" + apiSess.ID + "/network"
	reqPath := "/api/sessions/" + apiSess.ID + "/request"
	getReqPath := "/api/sessions/" + apiSess.ID + "/requests/abcd-g1-r1"

	// 1. Unauthenticated requests are refused with 401.
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, netPath, `{}`},
		{http.MethodPost, reqPath, `{"request_id":"abcd-g1-r1"}`},
		{http.MethodGet, getReqPath, ""},
	} {
		if code := f.call("", tc.method, tc.path, tc.body, nil); code != http.StatusUnauthorized {
			t.Errorf("%s %s without token: %d, want 401", tc.method, tc.path, code)
		}
	}

	// 2. Visual mode refuses all three routes with 409.
	var e map[string]string
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/sessions/" + visual.ID + "/network", `{}`},
		{http.MethodPost, "/api/sessions/" + visual.ID + "/request", `{"request_id":"abcd-g1-r1"}`},
		{http.MethodGet, "/api/sessions/" + visual.ID + "/requests/abcd-g1-r1", ""},
	} {
		if code := f.call(f.all, tc.method, tc.path, tc.body, &e); code != http.StatusConflict || !strings.Contains(e["error"], "Visual mode") {
			t.Errorf("%s %s in Visual mode: %d %v", tc.method, tc.path, code, e)
		}
	}

	// 3. Scoped token cannot see github's session (404).
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, netPath, `{}`},
		{http.MethodPost, reqPath, `{"request_id":"abcd-g1-r1"}`},
		{http.MethodGet, getReqPath, ""},
	} {
		if code := f.call(f.scoped, tc.method, tc.path, tc.body, &e); code != http.StatusNotFound {
			t.Errorf("%s %s out-of-scope: %d %v", tc.method, tc.path, code, e)
		}
	}

	// 4. Invalid inputs return 400 before touching the browser.
	for _, body := range []string{`{"unknown":1}`, `{"method":"123"}`, `{"status":"999"}`, `{"resource_type":"bogus"}`, `{"limit":0}`} {
		if code := f.call(f.all, http.MethodPost, netPath, body, &e); code != http.StatusBadRequest {
			t.Errorf("POST network %s: %d %v", body, code, e)
		}
	}
	for _, body := range []string{`{}`, `{"request_id":"bad"}`, `{"request_id":"abcd-g1-e1"}`, `{"unknown":1}`} {
		if code := f.call(f.all, http.MethodPost, reqPath, body, &e); code != http.StatusBadRequest {
			t.Errorf("POST request %s: %d %v", body, code, e)
		}
	}
	if code := f.call(f.all, http.MethodGet, "/api/sessions/"+apiSess.ID+"/requests/bad-id", "", &e); code != http.StatusBadRequest {
		t.Errorf("GET request bad-id: %d %v", code, e)
	}
	if code := f.call(f.all, http.MethodGet, getReqPath+"?extra=1", "", &e); code != http.StatusBadRequest {
		t.Errorf("GET request unknown query: %d %v", code, e)
	}

	// 5. Disabled DevTools API profile refuses with 403.
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, netPath, `{}`},
		{http.MethodPost, reqPath, `{"request_id":"abcd-g1-r1"}`},
		{http.MethodGet, getReqPath, ""},
	} {
		if code := f.call(f.all, tc.method, tc.path, tc.body, &e); code != http.StatusForbidden {
			t.Errorf("%s %s DevTools disabled: %d %v", tc.method, tc.path, code, e)
		}
	}

	// 6. Idempotency-Key is refused on request inspection routes.
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+reqPath, strings.NewReader(`{"request_id":"abcd-g1-r1"}`))
	req.Header.Set("Authorization", "Bearer "+f.all)
	req.Header.Set("Idempotency-Key", "k-req-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("POST request with Idempotency-Key: %d, want 400", resp.StatusCode)
	}

	// 7. All routes are registered as scrubbed agentRoutes.
	routes := routeRecorder{}
	f.api.Register(routes)
	for _, pat := range []string{
		"POST /api/sessions/{id}/network",
		"POST /api/sessions/{id}/request",
		"GET /api/sessions/{id}/requests/{request_id}",
	} {
		if _, ok := routes[pat].(agentRoute); !ok {
			t.Errorf("%s is not a scrubbed agentRoute", pat)
		}
	}
}

func TestDebugRequestRoutesEndToEnd(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	var (
		mu       sync.Mutex
		wmu      sync.Mutex
		activeWS *websocket.Conn
	)
	pushEvent := func(raw string) {
		mu.Lock()
		conn := activeWS
		mu.Unlock()
		if conn == nil {
			t.Fatal("websocket not connected")
		}
		wmu.Lock()
		defer wmu.Unlock()
		if err := conn.Write(context.Background(), websocket.MessageText, []byte(raw)); err != nil {
			t.Fatalf("push event: %v", err)
		}
	}

	const vaultSecret = "VaultAPIReqSecret42"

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
		mu.Lock()
		activeWS = conn
		mu.Unlock()
		defer func() {
			_ = conn.CloseNow()
			mu.Lock()
			if activeWS == conn {
				activeWS = nil
			}
			mu.Unlock()
		}()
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
			var res any = map[string]any{}
			switch req.Method {
			case "Target.getTargets":
				res = map[string]any{"targetInfos": []map[string]any{
					{"targetId": "T1", "type": "page", "url": "https://trusted.example/app", "title": "App"},
				}}
			case "Target.attachToTarget":
				res = map[string]any{"sessionId": "S1"}
			case "Page.getFrameTree":
				res = map[string]any{"frameTree": map[string]any{
					"frame": map[string]any{"id": "F1", "loaderId": "L1", "url": "https://trusted.example/app"},
				}}
			case "Page.createIsolatedWorld":
				res = map[string]any{"executionContextId": 101}
			case "Runtime.evaluate":
				res = map[string]any{"result": map[string]any{"type": "object", "objectId": "obj-global"}}
			case "Runtime.callFunctionOn":
				res = map[string]any{"result": map[string]any{"type": "string", "value": "visible"}}
			case "Network.getResponseBody":
				res = map[string]any{
					"body":          `{"error":"email already exists","secret":"` + vaultSecret + `"}`,
					"base64Encoded": false,
				}
			}
			out := map[string]any{"id": req.ID, "result": res}
			if req.SessionID != "" {
				out["sessionId"] = req.SessionID
			}
			raw, _ := json.Marshal(out)
			wmu.Lock()
			_ = conn.Write(r.Context(), websocket.MessageText, raw)
			wmu.Unlock()
		}
	})
	f.rt.Control = mux

	// Enable DevTools and configure trusted origin on google profile.
	p, err := f.profiles.Get(ctx, "google")
	if err != nil {
		t.Fatal(err)
	}
	p.DevTools = true
	p.DevToolsOrigins = "https://trusted.example"
	if _, err := f.profiles.Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	_, otherTok, err := f.tokens.Create(ctx, "other-agent", false, []string{"google"})
	if err != nil {
		t.Fatal(err)
	}

	sess := f.start(f.all, "google", "api")
	if err := f.m.RegisterSecret(sess.ID, vaultSecret); err != nil {
		t.Fatal(err)
	}

	var out map[string]string
	debugPath := "/api/sessions/" + sess.ID + "/debug"
	netPath := "/api/sessions/" + sess.ID + "/network"
	reqPath := "/api/sessions/" + sess.ID + "/request"

	// Filtered network call before recording starts returns 409.
	if code := f.call(f.all, http.MethodPost, netPath, `{"status":"422"}`, &out); code != http.StatusConflict {
		t.Fatalf("filtered network without recording: %d %+v, want 409", code, out)
	}

	// Start debug recording.
	if code := f.call(f.all, http.MethodPost, debugPath, `{"action":"start"}`, &out); code != http.StatusOK {
		t.Fatalf("debug start: %d %+v", code, out)
	}

	// Push 422 POST on trusted origin + 200 GET on disallowed origin.
	pushEvent(`{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"api-422","timestamp":1.0,"type":"Fetch","request":{"method":"POST","url":"https://trusted.example/api/save?draft=1&token=QTOK","headers":{"Content-Type":"application/json","Authorization":"Bearer AUTHTOK"},"hasPostData":true,"postData":"{\"email\":\"bad\",\"password\":\"PW123\"}"}}}`)
	pushEvent(`{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"api-422","timestamp":1.05,"type":"Fetch","response":{"url":"https://trusted.example/api/save?draft=1&token=QTOK","status":422,"statusText":"Unprocessable Entity","mimeType":"application/json","headers":{"content-type":"application/json"}}}}`)
	pushEvent(`{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"api-422","timestamp":1.06,"encodedDataLength":50}}`)

	pushEvent(`{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"api-denied","timestamp":2.0,"type":"Fetch","request":{"method":"GET","url":"https://denied.example/data?key=DENIEDQ"}}}`)
	pushEvent(`{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"api-denied","timestamp":2.02,"type":"Fetch","response":{"url":"https://denied.example/data?key=DENIEDQ","status":200,"mimeType":"application/json"}}}`)
	pushEvent(`{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"api-denied","timestamp":2.03,"encodedDataLength":12}}`)

	// Wait for 422 body to settle and inspect via POST /network, POST /request, and GET /requests/{id}.
	idRe := regexp.MustCompile(`[a-z][a-z0-9]{3}-g\d+-r\d+`)
	deadline := time.Now().Add(3 * time.Second)
	var reqID string
	for {
		if code := f.call(f.all, http.MethodPost, netPath, `{"url":"/api/save","method":"POST","status":"422","resource_type":"fetch"}`, &out); code == http.StatusOK {
			if id := idRe.FindString(out["text"]); id != "" {
				var det map[string]string
				if dcode := f.call(f.all, http.MethodPost, reqPath, `{"request_id":"`+id+`"}`, &det); dcode == http.StatusOK && strings.Contains(det["text"], "email already exists") {
					reqID = id
					break
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for 422 request body via API; last network=%+v", out)
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Verify GET /api/sessions/{id}/requests/{request_id} returns identical fenced, redacted detail.
	if code := f.call(f.all, http.MethodGet, "/api/sessions/"+sess.ID+"/requests/"+reqID, "", &out); code != http.StatusOK || !strings.HasPrefix(out["text"], "<untrusted-content-") || !strings.Contains(out["text"], "email already exists") {
		t.Fatalf("GET request detail: %d %+v", code, out)
	}
	for _, leaked := range []string{vaultSecret, "QTOK", "AUTHTOK", "PW123"} {
		if strings.Contains(out["text"], leaked) {
			t.Errorf("GET request detail leaked %q:\n%s", leaked, out["text"])
		}
	}

	// Other agent token on same profile cannot inspect reqID (409).
	if code := f.call(otherTok, http.MethodGet, "/api/sessions/"+sess.ID+"/requests/"+reqID, "", &out); code != http.StatusConflict {
		t.Fatalf("other token GET request: %d %+v, want 409", code, out)
	}

	// Streams reuse the existing recording, filter and request routes.
	pushEvent(`{"sessionId":"S1","method":"Network.webSocketCreated","params":{"requestId":"ws","url":"wss://trusted.example/chat?app=not-visible"}}`)
	pushEvent(`{"sessionId":"S1","method":"Network.webSocketHandshakeResponseReceived","params":{"requestId":"ws","response":{"status":101}}}`)
	pushEvent(`{"sessionId":"S1","method":"Network.webSocketFrameSent","params":{"requestId":"ws","response":{"opcode":1,"payloadData":"hello ` + vaultSecret + `"}}}`)
	pushEvent(`{"sessionId":"S1","method":"Network.webSocketClosed","params":{"requestId":"ws"}}`)
	deadline = time.Now().Add(3 * time.Second)
	for {
		if code := f.call(f.all, http.MethodPost, netPath, `{"resource_type":"websocket","status":"101"}`, &out); code != http.StatusOK {
			t.Fatalf("socket list: %d", code)
		}
		if strings.Contains(out["text"], "stream=closed sent=1") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("missing socket close")
		}
		time.Sleep(10 * time.Millisecond)
	}
	streamID := idRe.FindString(out["text"])
	if streamID == "" || strings.Contains(out["text"], "not-visible") {
		t.Fatal("missing socket ID or leaked query")
	}
	if code := f.call(f.all, http.MethodPost, reqPath, `{"request_id":"`+streamID+`"}`, &out); code != http.StatusOK || !strings.HasPrefix(out["text"], "<untrusted-content-") || !strings.Contains(out["text"], "ms sent") || !strings.Contains(out["text"], "hello") || strings.Contains(out["text"], vaultSecret) || strings.Contains(out["text"], "not-visible") {
		t.Fatal("socket detail missing, unfenced or unredacted")
	}
	if code := f.call(otherTok, http.MethodGet, "/api/sessions/"+sess.ID+"/requests/"+streamID, "", &out); code != http.StatusConflict {
		t.Fatalf("cross-agent stream: %d", code)
	}

	// Clear invalidates reqID (409).
	if code := f.call(f.all, http.MethodPost, debugPath, `{"action":"clear"}`, &out); code != http.StatusOK {
		t.Fatalf("debug clear: %d %+v", code, out)
	}
	if code := f.call(f.all, http.MethodPost, reqPath, `{"request_id":"`+reqID+`"}`, &out); code != http.StatusConflict {
		t.Fatalf("POST request with stale pre-clear ID: %d %+v, want 409", code, out)
	}
}
