package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
)

type recordingRequestObserver struct {
	mu      sync.Mutex
	reqs    []DebugRequestEvent
	bodies  []DebugBodyResult
	streams []DebugStreamEvent
}

func (o *recordingRequestObserver) OnDebugRequest(ev DebugRequestEvent) {
	o.mu.Lock()
	o.reqs = append(o.reqs, ev)
	o.mu.Unlock()
}

func (o *recordingRequestObserver) OnDebugBody(res DebugBodyResult) {
	o.mu.Lock()
	o.bodies = append(o.bodies, res)
	o.mu.Unlock()
}

func (o *recordingRequestObserver) OnStreamEvent(ev DebugStreamEvent) {
	o.mu.Lock()
	o.streams = append(o.streams, ev)
	o.mu.Unlock()
}

func (o *recordingRequestObserver) snapshot() ([]DebugRequestEvent, []DebugBodyResult, []DebugStreamEvent) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.reqs), slices.Clone(o.bodies), slices.Clone(o.streams)
}

type fakeDebugWire struct {
	mu           sync.Mutex
	wmu          sync.Mutex
	ws           *websocket.Conn
	calls        []string
	bodyHandlers map[string]func(ctx context.Context, reqID string) (any, *wireError)
	rawReply     func(method string, id int64, sessionID string) ([]byte, bool)
}

func newFakeDebugWire(t *testing.T) (*fakeDebugWire, *Conn, *Target) {
	t.Helper()
	fw := &fakeDebugWire{
		bodyHandlers: map[string]func(ctx context.Context, reqID string) (any, *wireError){},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /cdp/json/version", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"Browser":"Chrome/156","webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/fake"}`)
	})
	mux.HandleFunc("GET /cdp/devtools/browser/fake", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		conn.SetReadLimit(2 << 20)
		defer func() { _ = conn.CloseNow() }()
		fw.mu.Lock()
		fw.ws = conn
		fw.mu.Unlock()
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
			fw.mu.Lock()
			fw.calls = append(fw.calls, req.Method)
			rawFn := fw.rawReply
			h := fw.bodyHandlers[req.Method]
			fw.mu.Unlock()

			if rawFn != nil {
				if raw, ok := rawFn(req.Method, req.ID, req.SessionID); ok {
					fw.write(r.Context(), conn, raw)
					continue
				}
			}

			var res any = map[string]any{}
			var werr *wireError
			// A paused body reply must not stall unrelated commands on the multiplexed wire.
			go func() {
				switch req.Method {
				case "Target.attachToTarget":
					res = map[string]any{"sessionId": "S1"}
				default:
					if h != nil {
						var p struct {
							RequestID string `json:"requestId"`
						}
						_ = json.Unmarshal(req.Params, &p)
						res, werr = h(r.Context(), p.RequestID)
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
				b, _ := json.Marshal(out)
				fw.write(r.Context(), conn, b)
			}()
		}
	})
	sock := cdptest.Serve(t, mux)
	allow := WithDebugSession(NewAllowList("debug-req-test", "Target.getTargets", "Target.attachToTarget", "Target.detachFromTarget"))
	c, err := Dial(context.Background(), sock, allow, Options{MaxMessage: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = c.Close()
		c.WaitClosed()
	})
	tgt, err := c.Attach(context.Background(), "T1")
	if err != nil {
		t.Fatal(err)
	}
	return fw, c, tgt
}

func (fw *fakeDebugWire) write(ctx context.Context, conn *websocket.Conn, b []byte) {
	fw.wmu.Lock()
	defer fw.wmu.Unlock()
	_ = conn.Write(ctx, websocket.MessageText, b)
}

func (fw *fakeDebugWire) push(t *testing.T, raw string) {
	t.Helper()
	fw.mu.Lock()
	conn := fw.ws
	fw.mu.Unlock()
	if conn == nil {
		t.Fatal("websocket not connected")
	}
	fw.write(context.Background(), conn, []byte(raw))
}

func (fw *fakeDebugWire) recordedCalls() []string {
	fw.mu.Lock()
	defer fw.mu.Unlock()
	return slices.Clone(fw.calls)
}

func TestDebugRequestWireOrderingExtraInfoAndRedirects(t *testing.T) {
	fw, c, tgt := newFakeDebugWire(t)
	obs := newRecordingObserver()
	reqObs := &recordingRequestObserver{}

	allowed := func(chain []string) bool {
		if len(chain) == 0 {
			return false
		}
		for _, u := range chain {
			if !strings.HasPrefix(u, "https://trusted.example/") {
				return false
			}
		}
		return true
	}

	fw.bodyHandlers["Network.getResponseBody"] = func(_ context.Context, reqID string) (any, *wireError) {
		return map[string]any{"body": `{"error":"field_invalid"}`, "base64Encoded": false}, nil
	}

	stream, err := tgt.StartDebugStream(context.Background(), DebugStreamOptions{
		CaptureBodies:   true,
		OriginAllowed:   allowed,
		Observer:        obs,
		RequestObserver: reqObs,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Stop(context.Background())

	// 1. requestWillBeSentExtraInfo arrives BEFORE requestWillBeSent;
	//    responseReceivedExtraInfo arrives BEFORE responseReceived.
	fw.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSentExtraInfo","params":{"requestId":"r1","headers":{"Authorization":"Bearer SECRET","X-Trace":"t1"}}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"r1","timestamp":1.0,"type":"Fetch","request":{"method":"POST","url":"https://trusted.example/api/save","headers":{"Content-Type":"application/json"},"postData":"{\"name\":\"a\"}"}}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.responseReceivedExtraInfo","params":{"requestId":"r1","statusCode":422,"headersText":"HTTP/1.1 422 Unprocessable Entity\r\nContent-Type: application/json\r\nX-Field: first\r\nX-Field: second\r\n\r\n"}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"r1","timestamp":1.05,"type":"Fetch","response":{"url":"https://trusted.example/api/save","status":422,"statusText":"Unprocessable Entity","mimeType":"application/json","headers":{"content-type":"application/json"}}}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"r1","timestamp":1.06,"encodedDataLength":25}}`)

	// 2. Cross-origin redirect: trusted -> denied (same CDP requestId "r2").
	//    Late responseReceivedExtraInfo for hop 1 arrives AFTER hop 2 started -> must fail closed across origin boundary.
	fw.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"r2","timestamp":2.0,"type":"Document","request":{"method":"GET","url":"https://trusted.example/start","headers":{"X-Hop":"1"}}}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"r2","timestamp":2.02,"type":"Document","redirectHasExtraInfo":true,"request":{"method":"GET","url":"https://denied.example/secret?token=NOPE","headers":{"X-Hop":"2"}},"redirectResponse":{"url":"https://trusted.example/start","status":302,"headers":{"location":"https://denied.example/secret?token=NOPE"}}}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.responseReceivedExtraInfo","params":{"requestId":"r2","statusCode":302,"headers":{"X-Late-Cross-Origin":"LEAK_CHECK"}}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSentExtraInfo","params":{"requestId":"r2","headers":{"Cookie":"denied_cookie=SECRET"}}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"r2","timestamp":2.05,"type":"Document","response":{"url":"https://denied.example/secret?token=NOPE","status":200,"mimeType":"application/json","headers":{"X-Denied-Resp":"DENIED_HDR"}}}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"r2","timestamp":2.06,"encodedDataLength":40}}`)

	// Sync barrier.
	if err := c.Call(context.Background(), "", "Target.getTargets", nil, nil); err != nil {
		t.Fatal(err)
	}
	// Wait for r1 body fetch to complete.
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, bodies, _ := reqObs.snapshot()
		if len(bodies) >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for r1 body fetch")
		}
		time.Sleep(10 * time.Millisecond)
	}

	reqs, bodies, _ := reqObs.snapshot()
	// Verify r1 merged orphan request ExtraInfo and preserved duplicate headers from headersText.
	var r1Done *DebugRequestEvent
	var r2Hop1, r2Hop2 *DebugRequestEvent
	for i := range reqs {
		ev := &reqs[i]
		if ev.CDPRequestID == "r1" && ev.Phase == DebugRequestCompleted {
			r1Done = ev
		}
		if ev.CDPRequestID == "r2" && ev.Phase == DebugRequestRedirect {
			r2Hop1 = ev
		}
		if ev.CDPRequestID == "r2" && ev.Phase == DebugRequestCompleted {
			r2Hop2 = ev
		}
		// Cross-origin late ExtraInfo must never have been emitted for r2.
		for _, h := range ev.ResponseHeaders {
			if h.Value == "LEAK_CHECK" || h.Value == "DENIED_HDR" {
				t.Errorf("leaked cross-origin/denied response header: %+v", h)
			}
		}
		for _, h := range ev.RequestHeaders {
			if strings.Contains(h.Value, "denied_cookie") {
				t.Errorf("leaked denied request header: %+v", h)
			}
		}
	}
	if r1Done == nil {
		t.Fatal("missing completed r1 event")
	}
	if headerValue(r1Done.RequestHeaders, "x-trace") != "t1" {
		t.Errorf("orphan request ExtraInfo not attached: %+v", r1Done.RequestHeaders)
	}
	fieldCount := 0
	for _, h := range r1Done.ResponseHeaders {
		if h.Name == "X-Field" {
			fieldCount++
		}
	}
	if fieldCount != 2 {
		t.Errorf("expected 2 duplicate X-Field headers, got %d: %+v", fieldCount, r1Done.ResponseHeaders)
	}
	if len(bodies) != 1 || string(bodies[0].Body) != `{"error":"field_invalid"}` {
		t.Fatalf("unexpected body results: %+v", bodies)
	}

	// Verify r2 hop 1 and hop 2 have distinct HopSeqs and hop 2 is strictly disallowed with zero headers and zero body fetch.
	if r2Hop1 == nil || r2Hop2 == nil {
		t.Fatalf("missing redirect hops: hop1=%v hop2=%v", r2Hop1, r2Hop2)
	}
	if r2Hop1.HopSeq == r2Hop2.HopSeq || r2Hop2.RedirectFromHopSeq != r2Hop1.HopSeq || r2Hop1.RedirectToHopSeq != r2Hop2.HopSeq {
		t.Errorf("redirect hop linkage broken: hop1=%+v hop2=%+v", r2Hop1, r2Hop2)
	}
	if !r2Hop1.OriginAllowed || r2Hop2.OriginAllowed {
		t.Errorf("origin gating wrong: hop1=%t hop2=%t", r2Hop1.OriginAllowed, r2Hop2.OriginAllowed)
	}
	if len(r2Hop2.RequestHeaders) != 0 || len(r2Hop2.ResponseHeaders) != 0 || r2Hop2.ResponseBodyUnavailable != BodyUnavailableDisallowed {
		t.Errorf("denied hop2 exposed sensitive fields: %+v", r2Hop2)
	}

	// Exactly one Network.getResponseBody call (for r1 only, NEVER for r2 denied host).
	bodyCalls := 0
	for _, m := range fw.recordedCalls() {
		if m == "Network.getResponseBody" {
			bodyCalls++
		}
	}
	if bodyCalls != 1 {
		t.Fatalf("Network.getResponseBody called %d times, want 1", bodyCalls)
	}
}

func TestDebugRequestDuplicateHeaderMapAndFoldedSafety(t *testing.T) {
	hdrs := parseHeaderMap(map[string]string{
		"X-Warn":   "first\nsecond",
		"X-Folded": "ok\nAuthorization: Bearer SECRET_FOLD",
		"X-CRLF":   "ok\r\nCookie: sid=SECRET_CRLF",
	}, true)
	warnVals := []string{}
	foldedCount := 0
	crlfCount := 0
	for _, h := range hdrs {
		switch h.Name {
		case "X-Warn":
			warnVals = append(warnVals, h.Value)
		case "X-Folded":
			foldedCount++
			if !strings.Contains(h.Value, "Authorization: Bearer") {
				t.Errorf("folded header was split unexpectedly: %q", h.Value)
			}
		case "X-CRLF":
			crlfCount++
		}
	}
	if !slices.Equal(warnVals, []string{"first", "second"}) {
		t.Errorf("duplicate newline header map = %v, want [first second]", warnVals)
	}
	if foldedCount != 1 || crlfCount != 1 {
		t.Errorf("folded/crlf counts = (%d, %d), want (1, 1)", foldedCount, crlfCount)
	}
}

func TestDebugRequestReusedCDPIDPreventsCrossOriginBodyLeak(t *testing.T) {
	for _, tc := range []struct{ name, headers string }{
		{"ordinary", ""},
		{"oversized", `,"headers":{"X-Pad":"` + strings.Repeat("x", 70000) + `"}`},
		{"malformed", `,"headers":{"X-Pad":false}`},
	} {
		t.Run(tc.name, func(t *testing.T) { checkDebugReusedRequest(t, tc.headers) })
	}
}

func checkDebugReusedRequest(t *testing.T, headers string) {
	t.Helper()
	fw, c, tgt := newFakeDebugWire(t)
	obs := newRecordingObserver()
	reqObs := &recordingRequestObserver{}

	inBodyFetch := make(chan struct{}, 1)
	releaseBody := make(chan struct{})
	fw.bodyHandlers["Network.getResponseBody"] = func(ctx context.Context, _ string) (any, *wireError) {
		select {
		case inBodyFetch <- struct{}{}:
		default:
		}
		select {
		case <-releaseBody:
			// Simulate Chromium returning the NEW reused request's body from a denied host!
			return map[string]any{"body": `{"secret":"CROSS_ORIGIN_REUSED_BODY"}`, "base64Encoded": false}, nil
		case <-ctx.Done():
			return nil, &wireError{Code: -1, Message: "canceled"}
		}
	}

	stream, err := tgt.StartDebugStream(context.Background(), DebugStreamOptions{
		CaptureBodies: true,
		OriginAllowed: func(chain []string) bool {
			return len(chain) > 0 && strings.HasPrefix(chain[0], "https://trusted.example/")
		},
		Observer:        obs,
		RequestObserver: reqObs,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Stop(context.Background())

	// Request 1 completes on trusted origin with CDP requestId "reused-1".
	fw.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"reused-1","timestamp":1.0,"type":"Fetch","request":{"method":"GET","url":"https://trusted.example/a"}}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"reused-1","timestamp":1.01,"type":"Fetch","response":{"url":"https://trusted.example/a","status":200,"mimeType":"application/json"}}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"reused-1","timestamp":1.02,"encodedDataLength":16}}`)

	select {
	case <-inBodyFetch:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for body fetch to start")
	}

	// While getResponseBody("reused-1") is in flight, CDP reuses "reused-1" for a denied origin!
	fw.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"reused-1","timestamp":2.0,"type":"Fetch","request":{"method":"GET","url":"https://denied.example/private"`+headers+`}}}`)
	if err := c.Call(context.Background(), "", "Target.getTargets", nil, nil); err != nil {
		t.Fatal(err)
	}
	close(releaseBody)

	deadline := time.Now().Add(3 * time.Second)
	for {
		_, bodies, _ := reqObs.snapshot()
		if len(bodies) >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for discarded body result")
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, bodies, _ := reqObs.snapshot()
	if len(bodies) != 1 || len(bodies[0].Body) != 0 || bodies[0].Unavailable != BodyUnavailableEvicted {
		t.Fatalf("reused requestId leaked body instead of evicting: %+v", bodies)
	}
}

func TestDebugRequestNeverFetchesBinaryOversizedAndBoundedWire(t *testing.T) {
	fw, c, tgt := newFakeDebugWire(t)
	obs := newRecordingObserver()
	reqObs := &recordingRequestObserver{}

	// Generic Call must still refuse Network.getResponseBody and Network.getRequestPostData.
	for _, method := range []string{"Network.getResponseBody", "Network.getRequestPostData"} {
		err := tgt.Call(context.Background(), method, map[string]any{"requestId": "r1"}, nil)
		if !errors.Is(err, ErrNotAllowed) || !errors.Is(err, ErrNotSent) {
			t.Fatalf("generic Call(%q) = %v, want ErrNotAllowed/ErrNotSent", method, err)
		}
	}

	// Simulate an oversized raw reply on Network.getResponseBody to verify sendBounded rejects before decoding.
	fw.rawReply = func(method string, id int64, sessionID string) ([]byte, bool) {
		if method == "Network.getResponseBody" {
			huge := fmt.Sprintf(`{"id":%d,"sessionId":%q,"result":{"body":"%s","base64Encoded":false}}`, id, sessionID, strings.Repeat("A", 8000))
			return []byte(huge), true
		}
		return nil, false
	}

	stream, err := tgt.StartDebugStream(context.Background(), DebugStreamOptions{
		CaptureBodies:    true,
		MaxBodyBytes:     1024,
		MaxBodyWireBytes: 2048,
		OriginAllowed: func(chain []string) bool {
			return len(chain) > 0 && strings.HasPrefix(chain[0], "https://trusted.example/")
		},
		Observer:        obs,
		RequestObserver: reqObs,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Stop(context.Background())

	// 1. Binary MIME type: never fetches body.
	fw.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"bin1","timestamp":1.0,"type":"Image","request":{"method":"GET","url":"https://trusted.example/a.png"}}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"bin1","timestamp":1.01,"type":"Image","response":{"url":"https://trusted.example/a.png","status":200,"mimeType":"image/png"}}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"bin1","timestamp":1.02,"encodedDataLength":128}}`)

	// 2. Oversized chunked data (no Content-Length, dataReceived exceeds MaxBodyBytes): never fetches body.
	fw.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"chunk1","timestamp":2.0,"type":"Fetch","request":{"method":"GET","url":"https://trusted.example/chunked"}}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"chunk1","timestamp":2.01,"type":"Fetch","response":{"url":"https://trusted.example/chunked","status":200,"mimeType":"text/plain"}}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.dataReceived","params":{"requestId":"chunk1","dataLength":700,"encodedDataLength":300}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.dataReceived","params":{"requestId":"chunk1","dataLength":700,"encodedDataLength":300}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"chunk1","timestamp":2.05,"encodedDataLength":600}}`)

	// 3. Small reported size, but wire reply from getResponseBody exceeds MaxBodyWireBytes: rejected before decoding.
	fw.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"wire1","timestamp":3.0,"type":"Fetch","request":{"method":"GET","url":"https://trusted.example/gzip-bomb"}}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"wire1","timestamp":3.01,"type":"Fetch","response":{"url":"https://trusted.example/gzip-bomb","status":200,"mimeType":"application/json"}}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"wire1","timestamp":3.02,"encodedDataLength":50}}`)

	if err := c.Call(context.Background(), "", "Target.getTargets", nil, nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, bodies, _ := reqObs.snapshot()
		if len(bodies) >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for bounded wire rejection")
		}
		time.Sleep(10 * time.Millisecond)
	}

	reqs, bodies, _ := reqObs.snapshot()
	var binDone, chunkDone *DebugRequestEvent
	for i := range reqs {
		if reqs[i].CDPRequestID == "bin1" && reqs[i].Phase == DebugRequestCompleted {
			binDone = &reqs[i]
		}
		if reqs[i].CDPRequestID == "chunk1" && reqs[i].Phase == DebugRequestCompleted {
			chunkDone = &reqs[i]
		}
	}
	if binDone == nil || binDone.ResponseBodyUnavailable != BodyUnavailableBinary {
		t.Errorf("binary request = %+v, want BodyUnavailableBinary", binDone)
	}
	if chunkDone == nil || chunkDone.ResponseBodyUnavailable != BodyUnavailableOversized {
		t.Errorf("chunked request = %+v, want BodyUnavailableOversized", chunkDone)
	}
	if len(bodies) != 1 || bodies[0].Unavailable != BodyUnavailableOversized || len(bodies[0].Body) != 0 {
		t.Errorf("oversized wire body = %+v, want BodyUnavailableOversized with empty body", bodies)
	}

	// Only wire1 should have invoked Network.getResponseBody (bin1 and chunk1 must not).
	bodyCalls := 0
	for _, m := range fw.recordedCalls() {
		if m == "Network.getResponseBody" {
			bodyCalls++
		}
	}
	if bodyCalls != 1 {
		t.Errorf("Network.getResponseBody called %d times, want 1", bodyCalls)
	}

	// Verify fastEventMethod parses header of a >64 KiB event without decoding params.
	largeEvt := []byte(`{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"huge":"` + strings.Repeat("x", 70<<10) + `"}}`)
	if method, ok := fastEventMethod(largeEvt); !ok || method != "Network.requestWillBeSent" {
		t.Fatalf("fastEventMethod = (%q, %t), want (Network.requestWillBeSent, true)", method, ok)
	}
}

func TestDebugRequestTeardownDuringBlockedBodyFetch(t *testing.T) {
	fw, _, tgt := newFakeDebugWire(t)
	obs := newRecordingObserver()
	reqObs := &recordingRequestObserver{}

	fetchStarted := make(chan struct{}, 1)
	fw.bodyHandlers["Network.getResponseBody"] = func(ctx context.Context, _ string) (any, *wireError) {
		select {
		case fetchStarted <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, &wireError{Code: -1, Message: "aborted"}
	}

	stream, err := tgt.StartDebugStream(context.Background(), DebugStreamOptions{
		CaptureBodies:   true,
		OriginAllowed:   func(chain []string) bool { return true },
		Observer:        obs,
		RequestObserver: reqObs,
	})
	if err != nil {
		t.Fatal(err)
	}

	fw.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"hang1","timestamp":1.0,"type":"Fetch","request":{"method":"GET","url":"https://trusted.example/slow"}}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"hang1","timestamp":1.01,"type":"Fetch","response":{"url":"https://trusted.example/slow","status":200,"mimeType":"application/json"}}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"hang1","timestamp":1.02,"encodedDataLength":10}}`)

	select {
	case <-fetchStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for blocked body fetch to start")
	}

	// Stop during blocked getResponseBody must cancel, join the worker, and return promptly.
	done := make(chan struct{})
	go func() {
		stream.Stop(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop hung during blocked body fetch")
	}

	// Zero late body callbacks may arrive after Stop returns.
	_, bodies, _ := reqObs.snapshot()
	if len(bodies) != 0 {
		t.Fatalf("unexpected late body callbacks after Stop: %+v", bodies)
	}
}

func TestDebugRequestBodyQueueOverflowAndStreamHooks(t *testing.T) {
	fw, c, tgt := newFakeDebugWire(t)
	obs := newRecordingObserver()
	reqObs := &recordingRequestObserver{}

	block := make(chan struct{})
	started := make(chan struct{}, 1)
	fw.bodyHandlers["Network.getResponseBody"] = func(ctx context.Context, _ string) (any, *wireError) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-block:
			return map[string]any{"body": `{"ok":true}`, "base64Encoded": false}, nil
		case <-ctx.Done():
			return nil, &wireError{Code: -1, Message: "canceled"}
		}
	}

	stream, err := tgt.StartDebugStream(context.Background(), DebugStreamOptions{
		CaptureBodies:      true,
		MaxPendingBodyJobs: 1,
		OriginAllowed:      func(chain []string) bool { return true },
		Observer:           obs,
		RequestObserver:    reqObs,
		StreamHook:         reqObs,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		close(block)
		stream.Stop(context.Background())
	}()

	// Trigger first request and wait for worker to block on it, then push 3 more to overflow queue=1.
	fw.push(t, `{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"q0","timestamp":1.0,"type":"Fetch","request":{"method":"GET","url":"https://trusted.example/0"}}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"q0","timestamp":1.01,"type":"Fetch","response":{"url":"https://trusted.example/0","status":200,"mimeType":"application/json"}}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"q0","timestamp":1.02,"encodedDataLength":10}}`)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not pick up q0")
	}
	for i := 1; i <= 3; i++ {
		fw.push(t, fmt.Sprintf(`{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"q%d","timestamp":%d.0,"type":"Fetch","request":{"method":"GET","url":"https://trusted.example/%d"}}}`, i, i+1, i))
		fw.push(t, fmt.Sprintf(`{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"q%d","timestamp":%d.01,"type":"Fetch","response":{"url":"https://trusted.example/%d","status":200,"mimeType":"application/json"}}}`, i, i+1, i))
		fw.push(t, fmt.Sprintf(`{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"q%d","timestamp":%d.02,"encodedDataLength":10}}`, i, i+1))
	}

	// Emit WebSocket and SSE events for StreamHook verification.
	fw.push(t, `{"sessionId":"S1","method":"Network.webSocketCreated","params":{"requestId":"ws1","url":"wss://trusted.example/socket"}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.webSocketFrameSent","params":{"requestId":"ws1","timestamp":5.0,"response":{"payloadData":"hello"}}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.webSocketClosed","params":{"requestId":"ws1","timestamp":5.5}}`)
	fw.push(t, `{"sessionId":"S1","method":"Network.eventSourceMessageReceived","params":{"requestId":"sse1","timestamp":6.0,"eventName":"update","eventId":"e1","data":"payload"}}`)

	if err := c.Call(context.Background(), "", "Target.getTargets", nil, nil); err != nil {
		t.Fatal(err)
	}

	_, drops := obs.snapshot()
	if !slices.Contains(drops, DebugDropBodyQueueFull) {
		t.Fatalf("expected DebugDropBodyQueueFull in drops, got %v", drops)
	}
	reqs, _, streams := reqObs.snapshot()
	evictedSeen := false
	for _, r := range reqs {
		if r.Phase == DebugRequestCompleted && r.ResponseBodyUnavailable == BodyUnavailableEvicted {
			evictedSeen = true
		}
	}
	if !evictedSeen {
		t.Fatalf("expected at least one BodyUnavailableEvicted request on queue overflow")
	}
	if len(streams) != 4 || streams[0].Kind != DebugStreamWebSocketCreated || streams[1].PayloadLen != 5 || streams[3].Kind != DebugStreamEventSourceMessage || streams[3].EventName != "" || streams[3].EventID != "" {
		t.Fatalf("unexpected stream hook events: %+v", streams)
	}
}

func TestDebugRequestTransientIndexesAndPendingRedirect(t *testing.T) {
	obs := newRecordingObserver()
	reqObs := &recordingRequestObserver{}
	s := &DebugStream{session: "S1", now: time.Now, obs: obs, reqObs: reqObs, pending: map[string]*debugPendingReq{}, maxPending: 4, maxWireBytes: DefaultDebugMaxWireBytes, bodyHops: map[debugBodyKey]uint64{}}
	send := func(method, id, fields string) {
		s.dispatch("Network."+method, []byte(fmt.Sprintf(`{"sessionId":"S1","params":{"requestId":%q%s}}`, id, fields)))
	}
	for i := range maxTrackedRequestIDs + 1 {
		id := fmt.Sprintf("id-%d", i)
		send("requestWillBeSentExtraInfo", id, `,"headers":{"X-Trace":"ok"}`)
		send("requestWillBeSent", id, `,"request":{"method":"GET","url":"https://example.test/first"}`)
		send("loadingFinished", id, "")
		send("responseReceivedExtraInfo", id, `,"statusCode":200`)
	}
	if len(s.startedIDs) != maxTrackedRequestIDs || !s.extraDisabled {
		t.Fatal("request ID tracking did not stop at the supplemental header limit")
	}
	if len(s.orphanOrder)+len(s.pendingOrder)+len(s.bodyHops) != 0 {
		t.Fatalf("completed IDs left in indexes: orphan=%d pending=%d guards=%d", len(s.orphanOrder), len(s.pendingOrder), len(s.bodyHops))
	}
	send("requestWillBeSent", "redirect", `,"request":{"method":"GET","url":"https://example.test/first"}`)
	for i := range 100 {
		send("requestWillBeSent", "redirect", fmt.Sprintf(`,"redirectResponse":{"status":302},"request":{"method":"GET","url":"https://example.test/%d"}`, i))
	}
	if chain := s.pending["redirect"].chainURLs; len(chain) > 64 || chain[0] != "" {
		t.Fatal("redirect overflow did not preserve denial")
	}
	if pending := s.Detach(); len(pending) != 1 || pending[0].URL != "https://example.test/99" {
		t.Fatalf("pending redirect emitted %d times", len(pending))
	}
}

func TestDebugRequestExtraInfoNeedsVerifiedHop(t *testing.T) {
	for _, scenario := range []string{"finished", "pending", "redirect", "dropped", "unknownID", "missingURL"} {
		t.Run(scenario, func(t *testing.T) {
			obs := &recordingRequestObserver{}
			s := &DebugStream{session: "S1", now: time.Now, obs: newRecordingObserver(), reqObs: obs, pending: map[string]*debugPendingReq{}, maxPending: 8, maxWireBytes: DefaultDebugMaxWireBytes, bodyHops: map[debugBodyKey]uint64{}, originAllowed: func(chain []string) bool {
				for _, u := range chain {
					if !strings.HasPrefix(u, "https://trusted.example/") {
						return false
					}
				}
				return true
			}}
			send := func(method, fields string) {
				s.dispatch("Network."+method, []byte(`{"sessionId":"S1","params":{"requestId":"id"`+fields+`}}`))
			}
			const trusted = `,"request":{"method":"GET","url":"https://trusted.example/a","headers":{"X-Base":"known"}}`
			const denied = `,"request":{"method":"GET","url":"https://denied.example/b"}`
			extra := func() {
				send("requestWillBeSentExtraInfo", `,"headers":{"X-Trace":"unverified"}`)
				send("responseReceivedExtraInfo", `,"statusCode":200,"headers":{"X-Trace":"unverified"}`)
			}
			switch scenario {
			case "finished", "pending":
				send("requestWillBeSent", denied)
				if scenario == "finished" {
					send("loadingFinished", "")
				}
				extra()
				send("requestWillBeSent", trusted)
				extra()
			case "redirect":
				send("requestWillBeSent", trusted)
				extra()
				send("requestWillBeSent", denied+`,"redirectResponse":{"status":302,"url":"https://trusted.example/a"}`)
			case "dropped", "unknownID", "missingURL":
				extra()
				send("requestWillBeSent", trusted)
				s.bodyHops[debugBodyKey{"id", true}] = 1
				s.bodyHops[debugBodyKey{"id", false}] = 1
				pad := strings.Repeat("z", 70000)
				switch scenario {
				case "missingURL":
					send("requestWillBeSent", `,"request":{"method":"GET"}`)
				case "dropped":
					send("requestWillBeSent", denied+`,"pad":"`+pad+`"`)
				default:
					s.dispatch("Network.requestWillBeSent", []byte(`{"sessionId":"S1","params":{"pad":"`+pad+`","requestId":"id"`+denied+`}}`))
				}
				if len(s.bodyHops) != 0 || s.PendingCount() != 0 || len(s.orphanReqExtra) > 0 {
					t.Fatal("dropped start retained an association")
				}
				extra()
				send("requestWillBeSent", trusted)
			}
			send("responseReceived", `,"response":{"status":200,"url":"https://trusted.example/a"}`)
			send("loadingFinished", "")
			reqs, _, _ := obs.snapshot()
			base := false
			for _, r := range reqs {
				if !r.OriginAllowed {
					continue
				}
				if headerValue(r.RequestHeaders, "x-base") == "known" {
					base = true
				}
				if headerValue(r.RequestHeaders, "x-trace") != "" || headerValue(r.ResponseHeaders, "x-trace") != "" {
					t.Fatalf("ambiguous headers reached trusted %s event", r.Phase)
				}
			}
			if !base {
				t.Fatal("lost verified base headers")
			}
		})
	}
}

func TestDebugStreamDiscardedSocketIdentity(t *testing.T) {
	for _, method := range []string{"Network.webSocketCreated", "Network.webSocketHandshakeResponseReceived"} {
		for _, invalid := range []string{"oversized", "malformed"} {
			t.Run(method+"/"+invalid, func(t *testing.T) {
				obs := &recordingRequestObserver{}
				s := &DebugStream{session: "S1", now: time.Now, obs: newRecordingObserver(), streamHook: obs, maxWireBytes: DefaultDebugMaxWireBytes, maxPending: 4, originAllowed: func([]string) bool { return true }}
				send := func(m, fields string) {
					s.dispatch(m, []byte(`{"sessionId":"S1","params":{"requestId":"socket"`+fields+`}}`))
				}
				send("Network.webSocketCreated", `,"url":"wss://trusted.example/live"`)
				if invalid == "oversized" {
					send(method, `,"url":"wss://denied.example","response":{"status":302,"headers":{"X-Pad":"`+strings.Repeat("x", 70000)+`"}}`)
				} else {
					send(method, `,"url":false,"response":{"status":"invalid"}`)
				}
				send("Network.webSocketHandshakeResponseReceived", `,"response":{"status":101}`)
				send("Network.webSocketFrameReceived", `,"response":{"opcode":1,"payloadData":"unverified"}`)
				_, _, events := obs.snapshot()
				if len(events) < 2 || events[len(events)-1].HopSeq != 0 || len(s.sockets) != 0 {
					t.Fatal("discarded socket identity still authorized a frame")
				}
			})
		}
	}
}

func TestDebugRequestOversizedReplyKeepsConnection(t *testing.T) {
	fw, c, _ := newFakeDebugWire(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, key := range []string{"result", "error"} {
		fw.mu.Lock()
		fw.rawReply = func(_ string, id int64, _ string) ([]byte, bool) {
			return fmt.Appendf(nil, `{"id":%d,"%s":{"message":"%s"}}`, id, key, strings.Repeat("x", 1<<20)), true
		}
		fw.mu.Unlock()
		if err := c.Call(ctx, "", "Target.getTargets", nil, nil); !errors.Is(err, ErrTooLarge) {
			t.Fatalf("oversized %s returned %v, want ErrTooLarge", key, err)
		}
	}
	fw.mu.Lock()
	fw.rawReply = nil
	fw.mu.Unlock()
	if err := c.Call(ctx, "", "Target.getTargets", nil, nil); err != nil {
		t.Fatalf("after oversized replies: %v", err)
	}
}
