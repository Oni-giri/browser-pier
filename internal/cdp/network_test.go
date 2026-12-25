package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
)

func TestNetworkCapability(t *testing.T) {
	base := NewAllowList("normal", "Target.attachToTarget")
	c := &Conn{allow: base}
	target := Target{c: c, SessionID: "s"}
	if _, err := target.ObserveNetwork(context.Background(), 0); err == nil {
		t.Fatal("normal connection enabled Network")
	}
	netAllow := WithNetwork(base)
	if base.network || !netAllow.network {
		t.Fatal("WithNetwork mutated base or failed to set network capability")
	}
	c.allow = netAllow
	for _, method := range []string{"Network.enable", "Network.disable", "Runtime.enable", "Page.enable"} {
		err := target.Call(context.Background(), method, nil, nil)
		if !errors.Is(err, ErrNotAllowed) || !errors.Is(err, ErrNotSent) {
			t.Errorf("generic Call(%q): got %v, want ErrNotAllowed/ErrNotSent", method, err)
		}
	}
}

func TestNetworkObserverRecordsScenarios(t *testing.T) {
	t0 := time.Unix(1700000000, 0)
	cur := t0
	clock := func() time.Time { return cur }

	obs := newNetworkObserver(nil, "S1", 10, clock)

	cur = t0.Add(10 * time.Millisecond)
	// Ignore another session's event.
	obs.record("Network.requestWillBeSent", []byte(`{"sessionId":"S2","params":{"requestId":"other","timestamp":100.0,"request":{"method":"GET","url":"https://other.example/x"}}}`))

	// 1. Successful GET request (with headers/cookies/postData that must be ignored).
	obs.record("Network.requestWillBeSent", []byte(`{"sessionId":"S1","params":{"requestId":"r1","timestamp":100.000,"request":{"method":"GET","url":"https://example.com/ok","headers":{"Cookie":"sid=secret","Authorization":"Bearer secret"},"postData":"ignored"}}}`))
	obs.record("Network.responseReceived", []byte(`{"sessionId":"S1","params":{"requestId":"r1","timestamp":100.025,"response":{"url":"https://example.com/ok","status":200,"headers":{"Set-Cookie":"a=b"}}}}`))
	obs.record("Network.loadingFinished", []byte(`{"sessionId":"S1","params":{"requestId":"r1","timestamp":100.040}}`))

	// 2. Failed POST (transport error), plus duplicate requestWillBeSent and stray loadingFinished.
	obs.record("Network.requestWillBeSent", []byte(`{"sessionId":"S1","params":{"requestId":"r2","timestamp":100.050,"request":{"method":"POST","url":"https://example.com/api/save"}}}`))
	obs.record("Network.requestWillBeSent", []byte(`{"sessionId":"S1","params":{"requestId":"r2","timestamp":100.051,"request":{"method":"POST","url":"https://example.com/api/save"}}}`))
	obs.record("Network.loadingFailed", []byte(`{"sessionId":"S1","params":{"requestId":"r2","timestamp":100.065,"errorText":"net::ERR_CONNECTION_REFUSED"}}`))
	obs.record("Network.loadingFinished", []byte(`{"sessionId":"S1","params":{"requestId":"r2","timestamp":100.070}}`))

	// 3. Redirect: POST -> 302 -> GET -> 200.
	obs.record("Network.requestWillBeSent", []byte(`{"sessionId":"S1","params":{"requestId":"r3","timestamp":100.100,"request":{"method":"POST","url":"https://example.com/login"}}}`))
	obs.record("Network.requestWillBeSent", []byte(`{"sessionId":"S1","params":{"requestId":"r3","timestamp":100.130,"request":{"method":"GET","url":"https://example.com/home"},"redirectResponse":{"url":"https://example.com/login","status":302}}}`))
	obs.record("Network.responseReceived", []byte(`{"sessionId":"S1","params":{"requestId":"r3","timestamp":100.155,"response":{"url":"https://example.com/home","status":200}}}`))
	obs.record("Network.loadingFinished", []byte(`{"sessionId":"S1","params":{"requestId":"r3","timestamp":100.160}}`))

	// 4. Blocked request (CSP) and CORS failure.
	obs.record("Network.requestWillBeSent", []byte(`{"sessionId":"S1","params":{"requestId":"r4","timestamp":100.200,"request":{"method":"GET","url":"https://blocked.example/s.js"}}}`))
	obs.record("Network.loadingFailed", []byte(`{"sessionId":"S1","params":{"requestId":"r4","timestamp":100.205,"errorText":"net::ERR_BLOCKED_BY_CSP","blockedReason":"csp"}}`))

	obs.record("Network.requestWillBeSent", []byte(`{"sessionId":"S1","params":{"requestId":"r5","timestamp":100.210,"request":{"method":"POST","url":"https://cors.example/api"}}}`))
	obs.record("Network.loadingFailed", []byte(`{"sessionId":"S1","params":{"requestId":"r5","timestamp":100.220,"errorText":"net::ERR_FAILED","corsErrorStatus":{"corsError":"MissingAllowOriginHeader"}}}`))

	// 5. Pending request (never finishes before detach).
	cur = t0.Add(250 * time.Millisecond)
	obs.record("Network.requestWillBeSent", []byte(`{"sessionId":"S1","params":{"requestId":"r6","timestamp":100.240,"request":{"method":"GET","url":"https://example.com/slow"}}}`))

	// Oversized event skipped.
	obs.record("Network.requestWillBeSent", []byte(strings.Repeat("x", maxNetworkEventBytes+1)))

	cur = t0.Add(550 * time.Millisecond)
	trace := obs.Cancel()

	if len(trace.Entries) != 7 {
		t.Fatalf("got %d entries, want 7: %+v", len(trace.Entries), trace.Entries)
	}
	if trace.Skipped != 1 || !trace.Partial || trace.Dropped != 0 {
		t.Errorf("meta: skipped=%d dropped=%d partial=%t", trace.Skipped, trace.Dropped, trace.Partial)
	}

	// Entry 0: successful GET.
	e0 := trace.Entries[0]
	if e0.Method != "GET" || e0.URL != "https://example.com/ok" || e0.Status != 200 || e0.Pending || e0.Start != 10*time.Millisecond || e0.Duration != 40*time.Millisecond {
		t.Errorf("e0: %+v", e0)
	}
	// Entry 1: failed POST exactly once.
	e1 := trace.Entries[1]
	if e1.Method != "POST" || e1.URL != "https://example.com/api/save" || e1.ErrorText != "net::ERR_CONNECTION_REFUSED" || e1.Pending || e1.Start != 60*time.Millisecond || e1.Duration != 15*time.Millisecond {
		t.Errorf("e1: %+v", e1)
	}
	// Entries 2 & 3: redirect chain.
	e2, e3 := trace.Entries[2], trace.Entries[3]
	if e2.Method != "POST" || e2.URL != "https://example.com/login" || e2.Status != 302 || !e2.Redirect || e2.Pending || e2.Duration != 30*time.Millisecond {
		t.Errorf("e2: %+v", e2)
	}
	if e3.Method != "GET" || e3.URL != "https://example.com/home" || e3.Status != 200 || e3.Redirect || e3.Pending || e3.Duration != 30*time.Millisecond {
		t.Errorf("e3: %+v", e3)
	}
	// Entry 4: blocked CSP.
	e4 := trace.Entries[4]
	if e4.BlockedReason != "csp" || e4.ErrorText != "net::ERR_BLOCKED_BY_CSP" || e4.Pending {
		t.Errorf("e4: %+v", e4)
	}
	// Entry 5: CORS error.
	e5 := trace.Entries[5]
	if e5.CORSError != "MissingAllowOriginHeader" || e5.Pending {
		t.Errorf("e5: %+v", e5)
	}
	// Entry 6: pending.
	e6 := trace.Entries[6]
	if e6.Method != "GET" || e6.URL != "https://example.com/slow" || !e6.Pending || e6.Duration < 300*time.Millisecond {
		t.Errorf("e6: %+v", e6)
	}
}

func TestNetworkObserverEntryCap(t *testing.T) {
	obs := newNetworkObserver(nil, "S1", 2, time.Now)
	obs.record("Network.requestWillBeSent", []byte(`{"sessionId":"S1","params":{"requestId":"r1","timestamp":10.0,"request":{"method":"GET","url":"https://example.com/1"}}}`))
	obs.record("Network.requestWillBeSent", []byte(`{"sessionId":"S1","params":{"requestId":"r2","timestamp":10.1,"request":{"method":"POST","url":"https://example.com/2"}}}`))
	// Third request exceeds cap.
	obs.record("Network.requestWillBeSent", []byte(`{"sessionId":"S1","params":{"requestId":"r3","timestamp":10.2,"request":{"method":"GET","url":"https://example.com/3"}}}`))
	// Redirect on r2 finalizes r2 as 302 and drops the follow-up hop past cap.
	obs.record("Network.requestWillBeSent", []byte(`{"sessionId":"S1","params":{"requestId":"r2","timestamp":10.3,"request":{"method":"GET","url":"https://example.com/2b"},"redirectResponse":{"url":"https://example.com/2","status":302}}}`))
	// Later events for dropped follow-up hop must not overwrite finalized r2.
	obs.record("Network.responseReceived", []byte(`{"sessionId":"S1","params":{"requestId":"r2","timestamp":10.4,"response":{"status":200}}}`))
	// First tracked request still completes cleanly.
	obs.record("Network.responseReceived", []byte(`{"sessionId":"S1","params":{"requestId":"r1","timestamp":10.5,"response":{"status":204}}}`))
	obs.record("Network.loadingFinished", []byte(`{"sessionId":"S1","params":{"requestId":"r1","timestamp":10.6}}`))

	trace := obs.Cancel()
	if len(trace.Entries) != 2 || trace.Dropped != 2 || !trace.Partial {
		t.Fatalf("got len=%d dropped=%d partial=%t", len(trace.Entries), trace.Dropped, trace.Partial)
	}
	if trace.Entries[0].Status != 204 || trace.Entries[0].Pending {
		t.Errorf("r1: %+v", trace.Entries[0])
	}
	if trace.Entries[1].Status != 302 || !trace.Entries[1].Redirect || trace.Entries[1].Pending {
		t.Errorf("r2 was corrupted by dropped redirect hop: %+v", trace.Entries[1])
	}
}

func TestObserveNetworkWireAndNoSurvivingListener(t *testing.T) {
	var mu sync.Mutex
	var methods []string
	var enableParams json.RawMessage
	var activeWS *websocket.Conn
	var wmu sync.Mutex

	writeWS := func(ctx context.Context, conn *websocket.Conn, b []byte) {
		wmu.Lock()
		defer wmu.Unlock()
		_ = conn.Write(ctx, websocket.MessageText, b)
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
				ID        int64           `json:"id"`
				SessionID string          `json:"sessionId"`
				Method    string          `json:"method"`
				Params    json.RawMessage `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			mu.Lock()
			methods = append(methods, req.Method)
			if req.Method == "Network.enable" {
				enableParams = append([]byte(nil), req.Params...)
			}
			mu.Unlock()
			switch req.Method {
			case "Target.attachToTarget":
				writeWS(r.Context(), conn, fmt.Appendf(nil, `{"id":%d,"result":{"sessionId":"S1"}}`, req.ID))
			case "Network.enable":
				writeWS(r.Context(), conn, fmt.Appendf(nil, `{"id":%d,"sessionId":"S1","result":{}}`, req.ID))
				// Emit a successful request and a failed POST on the wire.
				writeWS(r.Context(), conn, []byte(`{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"1","timestamp":50.000,"request":{"method":"POST","url":"https://example.com/submit"}}}`))
				writeWS(r.Context(), conn, []byte(`{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"1","timestamp":50.020,"response":{"url":"https://example.com/submit","status":500}}}`))
				writeWS(r.Context(), conn, []byte(`{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"1","timestamp":50.025}}`))
			case "Network.disable":
				writeWS(r.Context(), conn, fmt.Appendf(nil, `{"id":%d,"sessionId":"S1","result":{}}`, req.ID))
			default:
				writeWS(r.Context(), conn, fmt.Appendf(nil, `{"id":%d,"sessionId":%q,"result":{}}`, req.ID, req.SessionID))
			}
		}
	})
	sock := cdptest.Serve(t, mux)

	allow := WithNetwork(NewAllowList("test", "Target.attachToTarget", "Target.getTargets"))
	c, err := Dial(context.Background(), sock, allow, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()

	tgt, err := c.Attach(context.Background(), "T1")
	if err != nil {
		t.Fatal(err)
	}
	obs, err := tgt.ObserveNetwork(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	// A second concurrent observer on the same connection is refused.
	if _, err := tgt.ObserveNetwork(context.Background(), 0); err == nil {
		t.Fatal("allowed second concurrent observer")
	}

	obs.WaitQuiet(context.Background(), 30*time.Millisecond, 500*time.Millisecond)
	trace := obs.Stop(context.Background())

	// No surviving listener on the connection.
	c.mu.Lock()
	surviving := c.network
	c.mu.Unlock()
	if surviving != nil {
		t.Fatal("network observer survived Stop")
	}

	// Events arriving after Stop must not modify the returned trace.
	mu.Lock()
	ws := activeWS
	mu.Unlock()
	if ws != nil {
		writeWS(context.Background(), ws, []byte(`{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"late","timestamp":60.0,"request":{"method":"GET","url":"https://example.com/late"}}}`))
	}
	if err := c.Call(context.Background(), "", "Target.getTargets", nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := obs.Stop(context.Background()); len(got.Entries) != 1 {
		t.Fatalf("late event reached stopped observer: %+v", got.Entries)
	}
	if len(trace.Entries) != 1 || trace.Entries[0].Method != "POST" || trace.Entries[0].Status != 500 || trace.Entries[0].Duration != 25*time.Millisecond {
		t.Fatalf("unexpected trace: %+v", trace)
	}

	mu.Lock()
	gotMethods := append([]string(nil), methods...)
	gotParams := string(enableParams)
	mu.Unlock()
	if !strings.Contains(gotParams, `"maxTotalBufferSize":0`) || !strings.Contains(gotParams, `"maxResourceBufferSize":0`) || !strings.Contains(gotParams, `"maxPostDataSize":0`) {
		t.Errorf("Network.enable params did not disable buffering: %s", gotParams)
	}
	hasEnable, disables := false, 0
	for _, m := range gotMethods {
		if m == "Network.enable" {
			hasEnable = true
		}
		if m == "Network.disable" {
			disables++
		}
	}
	if !hasEnable || disables != 1 {
		t.Errorf("expected Network.enable and Network.disable, got %v", gotMethods)
	}
}

func TestNetworkObserverBlankLoadingFailedAndConcurrentStopCancel(t *testing.T) {
	now := time.Unix(1000, 0)
	c := &Conn{}
	obs := newNetworkObserver(c, "s1", 10, func() time.Time { return now })
	c.network = obs

	c.mu.Lock()
	obs.record("Network.requestWillBeSent", []byte(`{"sessionId":"s1","params":{"requestId":"r1","timestamp":1.0,"request":{"method":"GET","url":"https://example.com/a"}}}`))
	obs.record("Network.responseReceived", []byte(`{"sessionId":"s1","params":{"requestId":"r1","timestamp":1.1,"response":{"status":200}}}`))
	obs.record("Network.loadingFailed", []byte(`{"sessionId":"s1","params":{"requestId":"r1","timestamp":1.2,"errorText":""}}`))
	c.mu.Unlock()

	var wg sync.WaitGroup
	results := make([]NetworkTrace, 8)
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				results[idx] = obs.Stop(context.Background())
			} else {
				results[idx] = obs.Cancel()
			}
		}(i)
	}
	wg.Wait()

	for i, tr := range results {
		if len(tr.Entries) != 1 {
			t.Fatalf("caller %d: got %d entries, want 1", i, len(tr.Entries))
		}
		e := tr.Entries[0]
		if e.Pending || !e.Failed || e.Status != 200 || e.ErrorText != "" {
			t.Fatalf("caller %d: unexpected entry %+v", i, e)
		}
	}
	if c.network != nil {
		t.Fatalf("observer still attached to Conn")
	}
}
