package pagetools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Oni-giri/browser-pier/internal/cdp"
	"github.com/Oni-giri/browser-pier/internal/db"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
	"github.com/Oni-giri/browser-pier/internal/sessions/sessionstest"
)

type reqWireError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type reqFakeBrowser struct {
	mu          sync.Mutex
	wmu         sync.Mutex
	activeWS    *websocket.Conn
	bodyCalls   []string
	postCalls   []string
	respBodyFn  func(ctx context.Context, reqID string) (any, *reqWireError)
	postDataFn  func(ctx context.Context, reqID string) (any, *reqWireError)
	diagNetJSON string
	tabURL      string
}

func newReqFakeBrowser() *reqFakeBrowser {
	return &reqFakeBrowser{
		tabURL:      "https://trusted.example/app",
		diagNetJSON: `[{"url":"https://trusted.example/app.js","kind":"script","status":200,"duration":12,"bytes":4096}]`,
	}
}

func (b *reqFakeBrowser) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("POST /input/release", func(w http.ResponseWriter, r *http.Request) {
		sessionstest.AnswerLift(w, r)
	})
	mux.HandleFunc("DELETE /input/clipboard", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /cdp/json/version", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"Browser":"Chrome/156","webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/fake"}`)
	})
	mux.HandleFunc("GET /cdp/devtools/browser/fake", b.serveWS)
	return mux
}

func (b *reqFakeBrowser) serveWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(2 << 20)
	b.mu.Lock()
	b.activeWS = conn
	b.mu.Unlock()
	defer func() {
		_ = conn.CloseNow()
		b.mu.Lock()
		if b.activeWS == conn {
			b.activeWS = nil
		}
		b.mu.Unlock()
	}()

	write := func(raw []byte) {
		b.wmu.Lock()
		defer b.wmu.Unlock()
		_ = conn.Write(r.Context(), websocket.MessageText, raw)
	}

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
		b.mu.Lock()
		tabURL := b.tabURL
		diagJSON := b.diagNetJSON
		respFn := b.respBodyFn
		postFn := b.postDataFn
		b.mu.Unlock()

		var res any = map[string]any{}
		var werr *reqWireError
		switch req.Method {
		case "Target.getTargets":
			res = map[string]any{"targetInfos": []map[string]any{
				{"targetId": "T1", "type": "page", "url": tabURL, "title": "App"},
			}}
		case "Target.attachToTarget":
			res = map[string]any{"sessionId": "S1"}
		case "Page.getFrameTree":
			res = map[string]any{"frameTree": map[string]any{
				"frame": map[string]any{"id": "F1", "loaderId": "L1", "url": tabURL},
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
			if strings.Contains(p.FunctionDeclaration, "getEntriesByType") {
				res = map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{"origin": time.Now().UnixMilli(), "available": true, "resources": json.RawMessage(diagJSON)}}}
			} else {
				res = map[string]any{"result": map[string]any{"type": "string", "value": "visible"}}
			}
		case "Network.getResponseBody":
			var p struct {
				RequestID string `json:"requestId"`
			}
			_ = json.Unmarshal(req.Params, &p)
			b.mu.Lock()
			b.bodyCalls = append(b.bodyCalls, p.RequestID)
			b.mu.Unlock()
			if respFn != nil {
				res, werr = respFn(r.Context(), p.RequestID)
			} else {
				res = map[string]any{"body": "", "base64Encoded": false}
			}
		case "Network.getRequestPostData":
			var p struct {
				RequestID string `json:"requestId"`
			}
			_ = json.Unmarshal(req.Params, &p)
			b.mu.Lock()
			b.postCalls = append(b.postCalls, p.RequestID)
			b.mu.Unlock()
			if postFn != nil {
				res, werr = postFn(r.Context(), p.RequestID)
			} else {
				res = map[string]any{"postData": ""}
			}
		}

		out := map[string]any{"id": req.ID}
		if req.SessionID != "" {
			out["sessionId"] = req.SessionID
		}
		if werr != nil {
			out["error"] = werr
		} else {
			out["result"] = res
		}
		raw, _ := json.Marshal(out)
		write(raw)
	}
}

func (b *reqFakeBrowser) push(t *testing.T, raw string) {
	t.Helper()
	b.mu.Lock()
	conn := b.activeWS
	b.mu.Unlock()
	if conn == nil {
		t.Fatal("websocket not connected")
	}
	b.wmu.Lock()
	defer b.wmu.Unlock()
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(raw)); err != nil {
		t.Fatalf("push event: %v", err)
	}
}

func (b *reqFakeBrowser) fetchedRespIDs() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.bodyCalls)
}

type reqDebugFixture struct {
	t     *testing.T
	m     *sessions.Manager
	tools *Tools
	fb    *reqFakeBrowser
	clock *fakeDebugClock
	sess  sessions.Session
	whoA  Caller
	whoB  Caller
}

func newReqDebugFixture(t *testing.T, enableDevTools bool, trustedOrigins []string) *reqDebugFixture {
	t.Helper()
	dir, err := os.MkdirTemp("", "dbgreq")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	d, err := db.Open(context.Background(), filepath.Join(dir, "browserpier.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })

	fb := newReqFakeBrowser()
	rt := sessionstest.New(dir)
	rt.Control = fb.handler()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	m, err := sessions.NewManager(d, rt, sessions.Layout{DataDir: dir, HostDataDir: dir, UID: os.Getuid(), GID: os.Getgid()}, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)

	p := profiles.New("web")
	p.DefaultMode = profiles.ModeAPI
	p.DevTools = enableDevTools
	p.DevToolsOrigins = strings.Join(trustedOrigins, "\n")
	if _, err := m.Profiles().Create(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	vp := profiles.New("shot")
	vp.DefaultMode = profiles.ModeVisual
	vp.DevTools = true
	vp.DevToolsOrigins = strings.Join(trustedOrigins, "\n")
	if _, err := m.Profiles().Create(context.Background(), vp); err != nil {
		t.Fatal(err)
	}

	s, _, err := m.Start(context.Background(), "web", profiles.ModeAPI)
	if err != nil {
		t.Fatal(err)
	}
	tools := New(m, log)
	clock := newFakeDebugClock(time.Unix(1700000000, 0))
	tools.SetDebugClock(clock.Now, clock.AfterFunc)
	return &reqDebugFixture{
		t:     t,
		m:     m,
		tools: tools,
		fb:    fb,
		clock: clock,
		sess:  s,
		whoA:  Caller{TokenID: "tok-a", Agent: "agent-a"},
		whoB:  Caller{TokenID: "tok-b", Agent: "agent-b"},
	}
}

func extractRequestIDs(text string) []string {
	return regexp.MustCompile(`[a-z][a-z0-9]{3}-g\d+-r\d+`).FindAllString(text, -1)
}

type testStreamHook struct {
	mu     sync.Mutex
	events []cdp.DebugStreamEvent
}

func (h *testStreamHook) OnStreamEvent(_, _ string, ev cdp.DebugStreamEvent) {
	h.mu.Lock()
	h.events = append(h.events, ev)
	h.mu.Unlock()
}

func (h *testStreamHook) snapshot() []cdp.DebugStreamEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.events)
}

func TestDebugRequestsFixture422AndDisallowedOriginAndFilters(t *testing.T) {
	f := newReqDebugFixture(t, true, []string{"https://trusted.example"})
	ctx := context.Background()
	const vaultSecret = "VaultReqSecret99"
	if err := f.m.RegisterSecret(f.sess.ID, vaultSecret); err != nil {
		t.Fatal(err)
	}

	f.fb.respBodyFn = func(_ context.Context, reqID string) (any, *reqWireError) {
		switch reqID {
		case "r422":
			return map[string]any{
				"body":          `{"errors":{"name":"must not be blank"},"api_key":"RESP_API_KEY_123","echo":"` + vaultSecret + `"}`,
				"base64Encoded": false,
			}, nil
		case "r200-denied":
			return map[string]any{
				"body":          `{"secret":"OTHER_ORIGIN_BODY_SECRET"}`,
				"base64Encoded": false,
			}, nil
		default:
			return map[string]any{"body": `{"ok":true}`, "base64Encoded": false}, nil
		}
	}

	if _, err := f.tools.Debug(ctx, f.sess, f.whoA, DebugIn{Action: "start"}); err != nil {
		t.Fatal(err)
	}

	// 1. Trusted POST returning 422 field error with duplicate headers, timing, and sensitive data.
	f.fb.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"r422","timestamp":10.0,"type":"Fetch","request":{"method":"POST","url":"https://trusted.example/api/items?page=2&token=QUERY_SECRET&note=hello","headers":{"Content-Type":"application/json","Authorization":"Bearer HDR_SECRET","Cookie":"sid=COOKIE_SECRET","X-Trace":"tr-1"},"hasPostData":true,"postData":"{\"name\":\"Widget\",\"password\":\"PW_SECRET\",\"note\":\"`+vaultSecret+`\"}"}}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.responseReceivedExtraInfo","params":{"requestId":"r422","statusCode":422,"headersText":"HTTP/1.1 422 Unprocessable Entity\r\nContent-Type: application/json\r\nSet-Cookie: sess=RESP_COOKIE_SECRET; HttpOnly\r\nX-Field-Error: name is required\r\nX-Field-Error: slug already taken\r\n\r\n"}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"r422","timestamp":10.08,"type":"Fetch","response":{"url":"https://trusted.example/api/items?page=2&token=QUERY_SECRET&note=hello","status":422,"statusText":"Unprocessable Entity","protocol":"h2","mimeType":"application/json","headers":{"content-type":"application/json"},"timing":{"dnsStart":1,"dnsEnd":3,"connectStart":3,"connectEnd":10,"sslStart":6,"sslEnd":10,"sendStart":10,"sendEnd":11,"receiveHeadersStart":45,"receiveHeadersEnd":48}}}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"r422","timestamp":10.09,"encodedDataLength":120}}`)

	// 2. Disallowed origin returning 200 with secrets (must NEVER fetch body).
	f.fb.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"r200-denied","timestamp":11.0,"type":"Fetch","request":{"method":"GET","url":"https://other.example/private?secret=OTHER_Q_SECRET&v=demo","headers":{"Authorization":"Bearer OTHER_AUTH"}}}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"r200-denied","timestamp":11.03,"type":"Fetch","response":{"url":"https://other.example/private?secret=OTHER_Q_SECRET&v=demo","status":200,"statusText":"OK","mimeType":"application/json","headers":{"X-Secret-Resp":"OTHER_RESP_HDR"}}}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"r200-denied","timestamp":11.04,"encodedDataLength":48}}`)

	// 3. Trusted binary image (must NEVER fetch body).
	f.fb.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"rimg","timestamp":12.0,"type":"Image","request":{"method":"GET","url":"https://trusted.example/static/logo.png"}}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"rimg","timestamp":12.01,"type":"Image","response":{"url":"https://trusted.example/static/logo.png","status":200,"mimeType":"image/png"}}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"rimg","timestamp":12.02,"encodedDataLength":512}}`)

	// 4. Trusted disk-cache hit.
	f.fb.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"rcache","timestamp":13.0,"type":"Fetch","request":{"method":"GET","url":"https://trusted.example/api/items"}}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"rcache","timestamp":13.01,"type":"Fetch","response":{"url":"https://trusted.example/api/items","status":200,"mimeType":"application/json","fromDiskCache":true}}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"rcache","timestamp":13.01,"encodedDataLength":0}}`)

	// Wait until all 4 requests are recorded and r422's body fetch has settled.
	waitUntil(t, "4 recorded requests and r422 body", func() bool {
		out, err := f.tools.Network(ctx, f.sess, f.whoA, NetworkIn{})
		if err != nil || !strings.Contains(out, "requests: 4 matched of 4 recorded") {
			return false
		}
		ids := extractRequestIDs(out)
		if len(ids) < 1 {
			return false
		}
		det, err := f.tools.Request(ctx, f.sess, f.whoA, RequestIn{RequestID: ids[0]})
		return err == nil && strings.Contains(det, "must not be blank")
	})

	// Combined filters isolate the 422 POST.
	lim := 5
	filtered, err := f.tools.Network(ctx, f.sess, f.whoA, NetworkIn{
		URL:          "/api/items",
		Method:       "post",
		Status:       "422",
		ResourceType: "fetch",
		Limit:        &lim,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(filtered, "<untrusted-content-") || !strings.Contains(filtered, "requests: 1 matched of 4 recorded") {
		t.Fatalf("filtered network output unexpected:\n%s", filtered)
	}
	r422IDs := extractRequestIDs(filtered)
	if len(r422IDs) != 1 {
		t.Fatalf("expected 1 matched ID, got %v\n%s", r422IDs, filtered)
	}
	r422ID := r422IDs[0]

	// Status class, error, and cached filters.
	if out4xx, err := f.tools.Network(ctx, f.sess, f.whoA, NetworkIn{Status: "4xx"}); err != nil || !strings.Contains(out4xx, "requests: 1 matched of 4 recorded") {
		t.Fatalf("4xx filter = %v\n%s", err, out4xx)
	}
	if outCached, err := f.tools.Network(ctx, f.sess, f.whoA, NetworkIn{Status: "cached"}); err != nil || !strings.Contains(outCached, "requests: 1 matched of 4 recorded") || !strings.Contains(outCached, "(cache:disk)") {
		t.Fatalf("cached filter = %v\n%s", err, outCached)
	}

	// URL filter must NOT allow oracle probing of disallowed query params or vault secrets.
	for _, probe := range []string{"OTHER_Q_SECRET", vaultSecret, "QUERY_SECRET"} {
		out, err := f.tools.Network(ctx, f.sess, f.whoA, NetworkIn{URL: probe})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "requests: 0 matched of 4 recorded") {
			t.Fatalf("URL filter oracle leaked match for %q:\n%s", probe, out)
		}
	}

	// Drill down into 422 POST (regression: failed save diagnostics with field error, duplicate headers, timing, redaction).
	det422, err := f.tools.Request(ctx, f.sess, f.whoA, RequestIn{RequestID: r422ID})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"<untrusted-content-",
		"status: 422 Unprocessable Entity",
		"origin_policy: allowed",
		"evidence: api_error",
		"dns=2.0ms",
		"connect=3.0ms",
		"tls=4.0ms",
		"send=1.0ms",
		"ttfb=34.0ms",
		"download=",
		"page=2",
		"X-Trace: tr-1",
		"X-Field-Error: name is required",
		"X-Field-Error: slug already taken",
		`"name":"Widget"`,
		`"name":"must not be blank"`,
	} {
		if !strings.Contains(det422, want) {
			t.Errorf("422 drilldown missing %q:\n%s", want, det422)
		}
	}
	for _, leaked := range []string{vaultSecret, "QUERY_SECRET", "HDR_SECRET", "COOKIE_SECRET", "PW_SECRET", "RESP_COOKIE_SECRET", "RESP_API_KEY_123"} {
		if strings.Contains(det422, leaked) {
			t.Errorf("422 drilldown leaked %q:\n%s", leaked, det422)
		}
	}

	// Drill down into disallowed 200 origin: metadata only, zero secrets, never fetched body.
	otherList, err := f.tools.Network(ctx, f.sess, f.whoA, NetworkIn{URL: "other.example"})
	if err != nil {
		t.Fatal(err)
	}
	otherIDs := extractRequestIDs(otherList)
	if len(otherIDs) != 1 {
		t.Fatalf("expected 1 disallowed request ID, got %v\n%s", otherIDs, otherList)
	}
	detOther, err := f.tools.Request(ctx, f.sess, f.whoA, RequestIn{RequestID: otherIDs[0]})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"method: GET",
		"status: 200 OK",
		"url: https://other.example/private",
		"origin_policy: disallowed",
		"query: unavailable (disallowed:",
		"request_headers: unavailable (disallowed:",
		"response_headers: unavailable (disallowed:",
		"request_body: unavailable (disallowed:",
		"response_body: unavailable (disallowed:",
	} {
		if !strings.Contains(detOther, want) {
			t.Errorf("disallowed drilldown missing %q:\n%s", want, detOther)
		}
	}
	for _, leaked := range []string{vaultSecret, "OTHER_Q_SECRET", "OTHER_AUTH", "OTHER_RESP_HDR", "OTHER_ORIGIN_BODY_SECRET"} {
		if strings.Contains(detOther, leaked) {
			t.Errorf("disallowed drilldown leaked %q:\n%s", leaked, detOther)
		}
	}

	// Drill down into binary image and cache hit.
	imgList, err := f.tools.Network(ctx, f.sess, f.whoA, NetworkIn{ResourceType: "image"})
	if err != nil {
		t.Fatal(err)
	}
	detImg, err := f.tools.Request(ctx, f.sess, f.whoA, RequestIn{RequestID: extractRequestIDs(imgList)[0]})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(detImg, "response_body: unavailable (binary:") {
		t.Errorf("binary image drilldown missing binary reason:\n%s", detImg)
	}

	cacheList, err := f.tools.Network(ctx, f.sess, f.whoA, NetworkIn{Status: "cached"})
	if err != nil {
		t.Fatal(err)
	}
	detCache, err := f.tools.Request(ctx, f.sess, f.whoA, RequestIn{RequestID: extractRequestIDs(cacheList)[0]})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(detCache, "cache: disk") || !strings.Contains(detCache, "evidence: cache_hit") {
		t.Errorf("cache hit drilldown missing cache evidence:\n%s", detCache)
	}

	// Verify Network.getResponseBody was NEVER called for disallowed origin or binary image.
	fetched := f.fb.fetchedRespIDs()
	if slices.Contains(fetched, "r200-denied") {
		t.Errorf("Network.getResponseBody was called for disallowed origin: %v", fetched)
	}
	if slices.Contains(fetched, "rimg") {
		t.Errorf("Network.getResponseBody was called for binary image: %v", fetched)
	}

	// Live policy tightening immediately withholds previously captured details on read.
	prof, err := f.m.Profiles().Get(ctx, "web")
	if err != nil {
		t.Fatal(err)
	}
	prof.DevToolsOrigins = ""
	if _, err := f.m.Profiles().Update(ctx, prof); err != nil {
		t.Fatal(err)
	}
	detAfterRevoke, err := f.tools.Request(ctx, f.sess, f.whoA, RequestIn{RequestID: r422ID})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(detAfterRevoke, "origin_policy: disallowed") || strings.Contains(detAfterRevoke, "must not be blank") {
		t.Fatalf("live policy tightening did not withhold details:\n%s", detAfterRevoke)
	}
}

func TestDebugRequestsRedirectsPreflightCORSCSPFailuresAndPayloads(t *testing.T) {
	f := newReqDebugFixture(t, true, []string{"https://trusted.example"})
	ctx := context.Background()

	f.fb.respBodyFn = func(_ context.Context, reqID string) (any, *reqWireError) {
		switch reqID {
		case "rrawerr":
			return nil, &reqWireError{Code: -32000, Message: "raw internal chromium stack 0xDEADBEEF"}
		default:
			return map[string]any{"body": `{"saved":true}`, "base64Encoded": false}, nil
		}
	}

	if _, err := f.tools.Debug(ctx, f.sess, f.whoA, DebugIn{Action: "start"}); err != nil {
		t.Fatal(err)
	}

	// 1. Redirect from trusted origin to denied auth host (same CDP requestId "redir1").
	f.fb.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"redir1","timestamp":1.0,"type":"Document","request":{"method":"GET","url":"https://trusted.example/checkout"}}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"redir1","timestamp":1.02,"type":"Document","request":{"method":"GET","url":"https://idp.denied.example/login?code=OAUTH_CODE_SECRET"},"redirectResponse":{"url":"https://trusted.example/checkout","status":302,"statusText":"Found","headers":{"Location":"https://idp.denied.example/login?code=OAUTH_CODE_SECRET"}}}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"redir1","timestamp":1.05,"type":"Document","response":{"url":"https://idp.denied.example/login?code=OAUTH_CODE_SECRET","status":200,"mimeType":"application/json","headers":{"X-Idp":"SECRET_IDP"}}}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"redir1","timestamp":1.06,"encodedDataLength":32}}`)

	// 2. Preflight OPTIONS request.
	f.fb.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"pre1","timestamp":2.0,"type":"Preflight","request":{"method":"OPTIONS","url":"https://trusted.example/api/save","headers":{"Access-Control-Request-Method":"POST","Origin":"https://trusted.example"}}}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"pre1","timestamp":2.01,"type":"Preflight","response":{"url":"https://trusted.example/api/save","status":204}}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"pre1","timestamp":2.02,"encodedDataLength":0}}`)

	// 3. CORS failure.
	f.fb.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"cors1","timestamp":3.0,"type":"Fetch","request":{"method":"GET","url":"https://trusted.example/api/cors"}}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.loadingFailed","params":{"requestId":"cors1","timestamp":3.02,"type":"Fetch","errorText":"net::ERR_FAILED","corsErrorStatus":{"corsError":"MissingAllowOriginHeader"}}}`)

	// 4. CSP block.
	f.fb.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"csp1","timestamp":4.0,"type":"Fetch","request":{"method":"GET","url":"https://trusted.example/api/csp"}}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.loadingFailed","params":{"requestId":"csp1","timestamp":4.02,"type":"Fetch","errorText":"net::ERR_BLOCKED_BY_CSP","blockedReason":"csp"}}`)

	// 5. Transport failure.
	f.fb.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"netfail1","timestamp":5.0,"type":"Fetch","request":{"method":"POST","url":"https://trusted.example/api/down"}}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.loadingFailed","params":{"requestId":"netfail1","timestamp":5.05,"type":"Fetch","errorText":"net::ERR_CONNECTION_REFUSED"}}`)

	// 6. Pending in-flight request.
	f.fb.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"pend1","timestamp":6.0,"type":"Fetch","request":{"method":"GET","url":"https://trusted.example/api/slow"}}}`)

	// 7. Oversized chunked response (> 64 KiB via dataReceived, no Content-Length; never fetches body).
	f.fb.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"chunkbig","timestamp":7.0,"type":"Fetch","request":{"method":"GET","url":"https://trusted.example/api/chunked"}}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"chunkbig","timestamp":7.01,"type":"Fetch","response":{"url":"https://trusted.example/api/chunked","status":200,"mimeType":"text/plain"}}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.dataReceived","params":{"requestId":"chunkbig","dataLength":40000,"encodedDataLength":12000}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.dataReceived","params":{"requestId":"chunkbig","dataLength":40000,"encodedDataLength":12000}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"chunkbig","timestamp":7.05,"encodedDataLength":24000}}`)

	// 8. Raw CDP body fetch error (must NOT echo raw Chromium error string).
	f.fb.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"rrawerr","timestamp":8.0,"type":"Fetch","request":{"method":"GET","url":"https://trusted.example/api/rawerr"}}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"rrawerr","timestamp":8.01,"type":"Fetch","response":{"url":"https://trusted.example/api/rawerr","status":200,"mimeType":"application/json"}}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"rrawerr","timestamp":8.02,"encodedDataLength":12}}`)

	// 9. URL-encoded and multipart form request bodies.
	f.fb.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"form1","timestamp":9.0,"type":"Fetch","request":{"method":"POST","url":"https://trusted.example/api/form","headers":{"Content-Type":"application/x-www-form-urlencoded"},"hasPostData":true,"postData":"title=Hello&password=FORM_SECRET"}}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"form1","timestamp":9.01,"type":"Fetch","response":{"url":"https://trusted.example/api/form","status":200,"mimeType":"application/json"}}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"form1","timestamp":9.02,"encodedDataLength":14}}`)

	mpBody := "--b1\r\nContent-Disposition: form-data; name=\"title\"\r\n\r\nReport\r\n--b1\r\nContent-Disposition: form-data; name=\"api_token\"\r\n\r\nMP_SECRET\r\n--b1\r\nContent-Disposition: form-data; name=\"file\"; filename=\"doc.pdf\"\r\nContent-Type: application/pdf\r\n\r\nPDFBYTES\r\n--b1--\r\n"
	mpEvent, _ := json.Marshal(map[string]any{
		"sessionId": "S1",
		"method":    "Network.requestWillBeSent",
		"params": map[string]any{
			"requestId": "form2",
			"timestamp": 10.0,
			"type":      "Fetch",
			"request": map[string]any{
				"method":      "POST",
				"url":         "https://trusted.example/api/upload",
				"headers":     map[string]string{"Content-Type": "multipart/form-data; boundary=b1"},
				"hasPostData": true,
				"postData":    mpBody,
			},
		},
	})
	f.fb.push(t, string(mpEvent))
	f.fb.push(t, `{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"form2","timestamp":10.01,"type":"Fetch","response":{"url":"https://trusted.example/api/upload","status":200,"mimeType":"application/json"}}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"form2","timestamp":10.02,"encodedDataLength":14}}`)

	waitUntil(t, "11 recorded hops and rawerr settled", func() bool {
		out, err := f.tools.Network(ctx, f.sess, f.whoA, NetworkIn{})
		if err != nil || !strings.Contains(out, "requests: 11 matched of 11 recorded") {
			return false
		}
		rawList, err := f.tools.Network(ctx, f.sess, f.whoA, NetworkIn{URL: "/api/rawerr"})
		if err != nil {
			return false
		}
		ids := extractRequestIDs(rawList)
		if len(ids) != 1 {
			return false
		}
		det, err := f.tools.Request(ctx, f.sess, f.whoA, RequestIn{RequestID: ids[0]})
		return err == nil && strings.Contains(det, "response_body: unavailable (failed:")
	})

	getDetailByURL := func(sub string) string {
		t.Helper()
		list, err := f.tools.Network(ctx, f.sess, f.whoA, NetworkIn{URL: sub})
		if err != nil {
			t.Fatalf("Network(%q): %v", sub, err)
		}
		ids := extractRequestIDs(list)
		if len(ids) != 1 {
			t.Fatalf("Network(%q) expected 1 id, got %v\n%s", sub, ids, list)
		}
		det, err := f.tools.Request(ctx, f.sess, f.whoA, RequestIn{RequestID: ids[0]})
		if err != nil {
			t.Fatalf("Request(%q): %v", ids[0], err)
		}
		return det
	}

	// Verify redirect chain (Hop 1 -> Hop 2 denied).
	hop1 := getDetailByURL("/checkout")
	hop2 := getDetailByURL("idp.denied.example")
	for _, want := range []string{"state: redirect", "hop: 1", "redirect_to:", "evidence: redirect, cross_origin_redirect, auth_redirect"} {
		if !strings.Contains(hop1, want) {
			t.Errorf("redirect hop1 missing %q:\n%s", want, hop1)
		}
	}
	if strings.Contains(hop1, "OAUTH_CODE_SECRET") || strings.Contains(hop2, "OAUTH_CODE_SECRET") || strings.Contains(hop2, "SECRET_IDP") {
		t.Errorf("redirect leaked denied query/header:\nhop1=%s\nhop2=%s", hop1, hop2)
	}
	if !strings.Contains(hop2, "hop: 2 (redirected from") || !strings.Contains(hop2, "origin_policy: disallowed") {
		t.Errorf("redirect hop2 missing linkage or disallowed gate:\n%s", hop2)
	}

	// Verify preflight, CORS, CSP, transport failure, pending, oversized chunked, raw error, forms.
	if pre := getDetailByURL("/api/save"); !strings.Contains(pre, "resource_type: preflight") || !strings.Contains(pre, "evidence: preflight") {
		t.Errorf("preflight detail:\n%s", pre)
	}
	if cors := getDetailByURL("/api/cors"); !strings.Contains(cors, "evidence: cors_error") || !strings.Contains(cors, "MissingAllowOriginHeader") {
		t.Errorf("CORS detail:\n%s", cors)
	}
	if csp := getDetailByURL("/api/csp"); !strings.Contains(csp, "evidence: csp_blocked") {
		t.Errorf("CSP detail:\n%s", csp)
	}
	if tf := getDetailByURL("/api/down"); !strings.Contains(tf, "evidence: transport_failure") || !strings.Contains(tf, "response_body: unavailable (failed:") {
		t.Errorf("transport failure detail:\n%s", tf)
	}
	if pend := getDetailByURL("/api/slow"); !strings.Contains(pend, "state: pending") || !strings.Contains(pend, "response_body: unavailable (pending:") {
		t.Errorf("pending detail:\n%s", pend)
	}
	if chunk := getDetailByURL("/api/chunked"); !strings.Contains(chunk, "response_body: unavailable (oversized:") {
		t.Errorf("oversized chunked detail:\n%s", chunk)
	}
	if slices.Contains(f.fb.fetchedRespIDs(), "chunkbig") || slices.Contains(f.fb.fetchedRespIDs(), "redir1") {
		t.Errorf("fetched body for oversized/denied request: %v", f.fb.fetchedRespIDs())
	}
	if rawErr := getDetailByURL("/api/rawerr"); !strings.Contains(rawErr, "response_body: unavailable (failed:") || strings.Contains(rawErr, "0xDEADBEEF") {
		t.Errorf("raw error leaked or wrong reason:\n%s", rawErr)
	}
	if form1 := getDetailByURL("/api/form"); !strings.Contains(form1, "title=Hello") || strings.Contains(form1, "FORM_SECRET") {
		t.Errorf("urlencoded form detail:\n%s", form1)
	}
	if form2 := getDetailByURL("/api/upload"); !strings.Contains(form2, "title=Report") || strings.Contains(form2, "MP_SECRET") || strings.Contains(form2, "PDFBYTES") {
		t.Errorf("multipart form detail:\n%s", form2)
	}
}

func TestDebugRequestsTeardownEvictionRestartAndCompatibility(t *testing.T) {
	f := newReqDebugFixture(t, true, []string{"https://trusted.example"})
	ctx := context.Background()

	// 1. Non-recorded compatibility: empty NetworkIn preserves PerformanceResourceTiming snapshot;
	//    filtering without a recording returns 409.
	nonRec, err := f.tools.Network(ctx, f.sess, f.whoA, NetworkIn{})
	if err != nil {
		t.Fatalf("non-recorded Network: %v", err)
	}
	if !strings.HasPrefix(nonRec, "<untrusted-content-") || !strings.Contains(nonRec, "https://trusted.example/app.js") {
		t.Fatalf("non-recorded Network fallback broken:\n%s", nonRec)
	}
	if _, err := f.tools.Network(ctx, f.sess, f.whoA, NetworkIn{Method: "POST"}); !isStatus(err, http.StatusConflict) {
		t.Fatalf("filtered Network without recording = %v, want 409", err)
	}

	// 2. Invalid input validation (400).
	badLim := 0
	for _, in := range []NetworkIn{
		{URL: "bad\nurl"},
		{Method: "GET1"},
		{Status: "999"},
		{ResourceType: "bogus"},
		{Limit: &badLim},
	} {
		if _, err := f.tools.Network(ctx, f.sess, f.whoA, in); !isStatus(err, http.StatusBadRequest) {
			t.Errorf("Network(%+v) = %v, want 400", in, err)
		}
	}
	for _, id := range []string{"", "bad-id", "abcd-g0-r1", "abcd-g1-r0", "abcd-g1-e1"} {
		if _, err := f.tools.Request(ctx, f.sess, f.whoA, RequestIn{RequestID: id}); !isStatus(err, http.StatusBadRequest) {
			t.Errorf("Request(%q) = %v, want 400", id, err)
		}
	}

	// 3. Visual mode (409) and disabled profile (403).
	visSess, _, err := f.m.Start(ctx, "shot", profiles.ModeVisual)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.tools.Network(ctx, visSess, f.whoA, NetworkIn{}); !isStatus(err, http.StatusConflict) {
		t.Fatalf("Visual Network = %v, want 409", err)
	}
	if _, err := f.tools.Request(ctx, visSess, f.whoA, RequestIn{RequestID: "abcd-g1-r1"}); !isStatus(err, http.StatusConflict) {
		t.Fatalf("Visual Request = %v, want 409", err)
	}

	fDisabled := newReqDebugFixture(t, false, nil)
	if _, err := fDisabled.tools.Network(ctx, fDisabled.sess, fDisabled.whoA, NetworkIn{}); !isStatus(err, http.StatusForbidden) {
		t.Fatalf("Disabled Network = %v, want 403", err)
	}
	if _, err := fDisabled.tools.Request(ctx, fDisabled.sess, fDisabled.whoA, RequestIn{RequestID: "abcd-g1-r1"}); !isStatus(err, http.StatusForbidden) {
		t.Fatalf("Disabled Request = %v, want 403", err)
	}

	// 4. Eviction within same generation + teardown during blocked body fetch + WebSocket/SSE stream hook.
	f.tools.SetDebugConfig(DebugConfig{MaxRequests: 2})
	hook := &testStreamHook{}
	unsub := f.tools.AddDebugStreamHook(hook)
	const wsSecret = "WSSecret55"
	if err := f.m.RegisterSecret(f.sess.ID, wsSecret); err != nil {
		t.Fatal(err)
	}

	fetchBlocked := make(chan struct{}, 1)
	f.fb.respBodyFn = func(ctx context.Context, reqID string) (any, *reqWireError) {
		if reqID == "ev3" {
			select {
			case fetchBlocked <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return nil, &reqWireError{Code: -1, Message: "canceled"}
		}
		return map[string]any{"body": `{"n":1}`, "base64Encoded": false}, nil
	}

	if _, err := f.tools.Debug(ctx, f.sess, f.whoA, DebugIn{Action: "start"}); err != nil {
		t.Fatal(err)
	}
	f.fb.push(t, `{"sessionId":"S1","method":"Network.webSocketCreated","params":{"requestId":"ws1","url":"wss://trusted.example/ws?tok=`+wsSecret+`"}}`)
	f.fb.push(t, `{"sessionId":"S1","method":"Network.eventSourceMessageReceived","params":{"requestId":"sse1","timestamp":1.5,"eventName":"ping-`+wsSecret+`","eventId":"id1","data":"hello"}}`)

	for i := 1; i <= 3; i++ {
		f.fb.push(t, fmt.Sprintf(`{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"ev%d","timestamp":%d.0,"type":"Fetch","request":{"method":"GET","url":"https://trusted.example/ev/%d"}}}`, i, i, i))
		f.fb.push(t, fmt.Sprintf(`{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"ev%d","timestamp":%d.01,"type":"Fetch","response":{"url":"https://trusted.example/ev/%d","status":200,"mimeType":"application/json"}}}`, i, i, i))
		f.fb.push(t, fmt.Sprintf(`{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"ev%d","timestamp":%d.02,"encodedDataLength":10}}`, i, i))
	}

	select {
	case <-fetchBlocked:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ev3 body fetch to block")
	}

	// Stop while ev3 body fetch is blocked: must return promptly and finalize body as failed.
	if _, err := f.tools.Debug(ctx, f.sess, f.whoA, DebugIn{Action: "stop"}); err != nil {
		t.Fatal(err)
	}

	// Stream hook received scrubbed WebSocket + SSE events.
	waitUntil(t, "stream hook events", func() bool { return len(hook.snapshot()) >= 2 })
	evs := hook.snapshot()
	if strings.Contains(evs[0].URL, wsSecret) || strings.Contains(evs[1].EventName, wsSecret) {
		t.Fatalf("stream hook leaked vault secret: %+v", evs)
	}
	unsub()

	listAfterStop, err := f.tools.Network(ctx, f.sess, f.whoA, NetworkIn{})
	if err != nil {
		t.Fatal(err)
	}
	ids := extractRequestIDs(listAfterStop)
	if len(ids) != 2 {
		t.Fatalf("expected 2 retained requests after MaxRequests=2 eviction, got %v\n%s", ids, listAfterStop)
	}
	epoch := strings.Split(ids[0], "-")[0]
	evictedID := epoch + "-g1-r1"
	futureID := epoch + "-g1-r99"
	ev3ID := ids[len(ids)-1] // WebSocket creation also allocates a request ID.

	// Evicted record inside same generation returns fenced unavailable (evicted).
	evictedOut, err := f.tools.Request(ctx, f.sess, f.whoA, RequestIn{RequestID: evictedID})
	if err != nil || !strings.HasPrefix(evictedOut, "<untrusted-content-") || !strings.Contains(evictedOut, "reason: evicted") {
		t.Fatalf("evicted ID response = (%v)\n%s", err, evictedOut)
	}
	// Future seq returns 404.
	if _, err := f.tools.Request(ctx, f.sess, f.whoA, RequestIn{RequestID: futureID}); !isStatus(err, http.StatusNotFound) {
		t.Fatalf("future ID = %v, want 404", err)
	}
	// Interrupted body fetch on ev3 finalized as failed.
	ev3Out, err := f.tools.Request(ctx, f.sess, f.whoA, RequestIn{RequestID: ev3ID})
	if err != nil || !strings.Contains(ev3Out, "response_body: unavailable (failed:") {
		t.Fatalf("ev3 stopped body = (%v)\n%s", err, ev3Out)
	}

	// Cross-token caller cannot read whoA's request ID (409).
	if _, err := f.tools.Request(ctx, f.sess, f.whoB, RequestIn{RequestID: ev3ID}); !isStatus(err, http.StatusConflict) {
		t.Fatalf("cross-token Request = %v, want 409", err)
	}

	// Clear and restart invalidate old IDs (409).
	if _, err := f.tools.Debug(ctx, f.sess, f.whoA, DebugIn{Action: "start"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.tools.Request(ctx, f.sess, f.whoA, RequestIn{RequestID: ev3ID}); !isStatus(err, http.StatusConflict) {
		t.Fatalf("old ID after restart = %v, want 409", err)
	}

	// Simulated server restart (new Tools instance on same Manager): old ID returns 409 (no persisted raw evidence).
	restarted := New(f.m, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := restarted.Request(ctx, f.sess, f.whoA, RequestIn{RequestID: ev3ID}); !isStatus(err, http.StatusConflict) {
		t.Fatalf("old ID after orchestrator restart = %v, want 409", err)
	}
}

func TestRedirectExcludesRevalidation(t *testing.T) {
	for status, want := range map[int]bool{301: true, 302: true, 303: true, 304: false, 307: true, 308: true, 200: false} {
		r := debugRequestRecord{Status: status}
		if r.matches(networkFilter{statusMode: "redirect"}, profiles.DevToolsOriginPolicy{}, nil) != want || slices.Contains(requestEvidenceTags(&r), "redirect") != want {
			t.Errorf("wrong redirect classification for %d", status)
		}
	}
}
