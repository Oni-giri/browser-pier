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

type recordingObserver struct {
	mu     sync.Mutex
	events []DebugEvent
	drops  []DebugDropReason
	closed chan error
}

func newRecordingObserver() *recordingObserver {
	return &recordingObserver{closed: make(chan error, 1)}
}

func (o *recordingObserver) OnDebugEvent(ev DebugEvent) {
	o.mu.Lock()
	o.events = append(o.events, ev)
	o.mu.Unlock()
}

func (o *recordingObserver) OnDebugDrop(reason DebugDropReason) {
	o.mu.Lock()
	o.drops = append(o.drops, reason)
	o.mu.Unlock()
}

func (o *recordingObserver) OnDebugClose(err error) {
	select {
	case o.closed <- err:
	default:
	}
}

func (o *recordingObserver) snapshot() ([]DebugEvent, []DebugDropReason) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.events), slices.Clone(o.drops)
}

func TestDebugSessionCapabilityAndAllowList(t *testing.T) {
	base := NewAllowList("normal", "Target.attachToTarget", "Target.detachFromTarget")
	c := &Conn{allow: base}
	tgt := &Target{c: c, SessionID: "S1"}

	obs := newRecordingObserver()
	if _, err := tgt.StartDebugStream(context.Background(), DebugStreamOptions{Observer: obs}); err == nil {
		t.Fatal("normal allow-list started debug stream")
	}

	dbgAllow := WithDebugSession(base)
	if base.debugSession || !dbgAllow.debugSession {
		t.Fatal("WithDebugSession mutated base or failed to set capability")
	}
	c.allow = dbgAllow

	// Generic Call must still forbid every domain enable/disable and cache toggle.
	for _, method := range []string{
		"Runtime.enable", "Runtime.disable",
		"Network.enable", "Network.disable", "Network.setCacheDisabled",
		"Page.enable", "Page.disable",
		"Target.setAutoAttach", "Target.setDiscoverTargets",
	} {
		err := tgt.Call(context.Background(), method, nil, nil)
		if !errors.Is(err, ErrNotAllowed) || !errors.Is(err, ErrNotSent) {
			t.Errorf("generic Call(%q) = %v, want ErrNotAllowed/ErrNotSent", method, err)
		}
	}
}

func TestDebugStreamWireLifecycleAndReversibleCache(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	var cacheStates []bool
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
			calls = append(calls, req.Method)
			if req.Method == "Network.setCacheDisabled" {
				var p struct {
					CacheDisabled bool `json:"cacheDisabled"`
				}
				if json.Unmarshal(req.Params, &p) == nil {
					cacheStates = append(cacheStates, p.CacheDisabled)
				}
			}
			mu.Unlock()

			switch req.Method {
			case "Target.attachToTarget":
				writeWS(r.Context(), conn, fmt.Appendf(nil, `{"id":%d,"result":{"sessionId":"S1"}}`, req.ID))
			case "Network.setCacheDisabled":
				writeWS(r.Context(), conn, fmt.Appendf(nil, `{"id":%d,"sessionId":"S1","result":{}}`, req.ID))
			default:
				writeWS(r.Context(), conn, fmt.Appendf(nil, `{"id":%d,"sessionId":%q,"result":{}}`, req.ID, req.SessionID))
			}
		}
	})
	sock := cdptest.Serve(t, mux)

	allow := WithDebugSession(NewAllowList("debug-test", "Target.getTargets", "Target.attachToTarget", "Target.detachFromTarget"))
	c, err := Dial(context.Background(), sock, allow, Options{MaxMessage: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = c.Close()
		c.WaitClosed()
	}()

	tgt, err := c.Attach(context.Background(), "T1")
	if err != nil {
		t.Fatal(err)
	}
	obs := newRecordingObserver()
	stream, err := tgt.StartDebugStream(context.Background(), DebugStreamOptions{
		DisableCache: true,
		TopFrameID:   "F1",
		MaxWireBytes: 4096,
		Observer:     obs,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Second stream on same connection refused.
	if _, err := tgt.StartDebugStream(context.Background(), DebugStreamOptions{Observer: obs}); err == nil {
		t.Fatal("allowed second concurrent debug stream on same conn")
	}

	mu.Lock()
	ws := activeWS
	mu.Unlock()

	// Send events from target S1, target S2 (must be ignored), subframe (ignored), oversize (dropped), malformed (dropped).
	wire := []string{
		`{"sessionId":"S2","method":"Runtime.consoleAPICalled","params":{"type":"error","args":[{"type":"string","value":"wrong target"}]}}`,
		`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"type":"error","args":[{"type":"string","value":"delayed failure"}]}}`,
		`{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"r1","timestamp":10.0,"request":{"method":"POST","url":"https://api.example/pay"}}}`,
		`{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"r1","timestamp":10.05,"response":{"url":"https://api.example/pay","status":500}}}`,
		`{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"r1","timestamp":10.08}}`,
		`{"sessionId":"S1","method":"Page.frameNavigated","params":{"frame":{"id":"Fsub","parentId":"F1","loaderId":"Lsub","url":"https://iframe.example/"}}}`,
		`{"sessionId":"S1","method":"Page.frameNavigated","params":{"frame":{"id":"F1","loaderId":"L2","url":"https://app.example/next"}}}`,
		`{"sessionId":"S1","method":"Page.windowOpen","params":{"url":"https://auth.example/popup","userGesture":true}}`,
		`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"type":"error","args":[{"type":"string","value":"` + strings.Repeat("a", 5000) + `"}]}}`,
	}
	for _, msg := range wire {
		writeWS(context.Background(), ws, []byte(msg))
	}
	// Sync barrier via an RPC on the same WebSocket.
	if err := c.Call(context.Background(), "", "Target.getTargets", nil, nil); err != nil {
		t.Fatal(err)
	}

	res := stream.Stop(context.Background())
	if !res.CacheRestored {
		t.Fatal("expected cache to be restored on Stop")
	}

	// Late event after Stop must not reach observer.
	writeWS(context.Background(), ws, []byte(`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"type":"error","args":[{"type":"string","value":"late after stop"}]}}`))
	if err := c.Call(context.Background(), "", "Target.getTargets", nil, nil); err != nil {
		t.Fatal(err)
	}

	events, drops := obs.snapshot()
	if len(events) != 4 {
		t.Fatalf("got %d events, want 4: %+v", len(events), events)
	}
	if events[0].Kind != DebugEventConsole || events[0].Message != "delayed failure" {
		t.Errorf("ev0: %+v", events[0])
	}
	if events[1].Kind != DebugEventNetwork || events[1].Method != "POST" || events[1].Status != 500 || events[1].Duration != 80*time.Millisecond {
		t.Errorf("ev1: %+v", events[1])
	}
	if events[2].Kind != DebugEventNavigation || events[2].SubKind != "document" || events[2].URL != "https://app.example/next" {
		t.Errorf("ev2: %+v", events[2])
	}
	if events[3].Kind != DebugEventPopup || events[3].URL != "https://auth.example/popup" || !events[3].UserGesture {
		t.Errorf("ev3: %+v", events[3])
	}
	if !slices.Equal(drops, []DebugDropReason{DebugDropOversize}) {
		t.Errorf("drops = %v, want [oversize]", drops)
	}

	mu.Lock()
	gotCache := slices.Clone(cacheStates)
	gotCalls := slices.Clone(calls)
	mu.Unlock()
	if !slices.Equal(gotCache, []bool{true, false}) {
		t.Fatalf("cache states = %v, want [true false]", gotCache)
	}
	for _, want := range []string{"Runtime.enable", "Network.enable", "Page.enable", "Network.setCacheDisabled", "Network.disable", "Page.disable", "Runtime.disable"} {
		if !slices.Contains(gotCalls, want) {
			t.Errorf("missing expected call %q in %v", want, gotCalls)
		}
	}
}

func TestDebugStreamRollbackOnStartFailureAndPendingCap(t *testing.T) {
	// 1. Verify pending request map is bounded and evicts cleanly.
	obs := newRecordingObserver()
	s := &DebugStream{
		session:      "S1",
		maxWireBytes: DefaultDebugMaxWireBytes,
		maxPending:   2,
		now:          time.Now,
		obs:          obs,
		pending:      map[string]*debugPendingReq{},
	}
	for i := range 5 {
		s.dispatch("Network.requestWillBeSent", fmt.Appendf(nil,
			`{"sessionId":"S1","params":{"requestId":"r%d","timestamp":%d.0,"request":{"method":"GET","url":"https://example.com/%d"}}}`, i, i+1, i))
	}
	if got := s.PendingCount(); got != 2 {
		t.Fatalf("pending count = %d, want 2", got)
	}
	_, drops := obs.snapshot()
	if len(drops) != 3 {
		t.Fatalf("expected 3 pending_overflow drops, got %v", drops)
	}

	// 2. Verify StartDebugStream rolls back enabled domains and cache toggle on failure.
	for _, tc := range []struct {
		name        string
		failMethod  string
		wantCalls   []string
		wantNoCalls []string
		wantCache   []bool
	}{
		{
			name:        "page_enable_fails",
			failMethod:  "Page.enable",
			wantCalls:   []string{"Runtime.enable", "Network.enable", "Page.enable", "Network.disable", "Runtime.disable"},
			wantNoCalls: []string{"Page.disable"},
		},
		{
			name:       "cache_disable_fails",
			failMethod: "Network.setCacheDisabled",
			wantCalls:  []string{"Runtime.enable", "Network.enable", "Page.enable", "Network.setCacheDisabled", "Page.disable", "Network.disable", "Runtime.disable"},
			wantCache:  []bool{true, false},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var calls []string
			var cacheStates []bool
			failedOnce := false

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
					calls = append(calls, req.Method)
					shouldFail := false
					if req.Method == "Network.setCacheDisabled" {
						var p struct {
							CacheDisabled bool `json:"cacheDisabled"`
						}
						if json.Unmarshal(req.Params, &p) == nil {
							cacheStates = append(cacheStates, p.CacheDisabled)
						}
					}
					if req.Method == tc.failMethod && !failedOnce {
						failedOnce = true
						shouldFail = true
					}
					mu.Unlock()

					if shouldFail {
						_ = conn.Write(r.Context(), websocket.MessageText, fmt.Appendf(nil, `{"id":%d,"sessionId":%q,"error":{"code":-32000,"message":"boom"}}`, req.ID, req.SessionID))
						continue
					}
					if req.Method == "Target.attachToTarget" {
						_ = conn.Write(r.Context(), websocket.MessageText, fmt.Appendf(nil, `{"id":%d,"result":{"sessionId":"S1"}}`, req.ID))
						continue
					}
					_ = conn.Write(r.Context(), websocket.MessageText, fmt.Appendf(nil, `{"id":%d,"sessionId":%q,"result":{}}`, req.ID, req.SessionID))
				}
			})
			sock := cdptest.Serve(t, mux)
			allow := WithDebugSession(NewAllowList("debug-test", "Target.attachToTarget"))
			c, err := Dial(context.Background(), sock, allow, Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = c.Close()
				c.WaitClosed()
			}()
			tgt, err := c.Attach(context.Background(), "T1")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tgt.StartDebugStream(context.Background(), DebugStreamOptions{
				DisableCache: true,
				Observer:     newRecordingObserver(),
			}); err == nil {
				t.Fatalf("expected StartDebugStream to fail on %s", tc.failMethod)
			}

			mu.Lock()
			gotCalls := slices.Clone(calls)
			gotCache := slices.Clone(cacheStates)
			mu.Unlock()
			for _, want := range tc.wantCalls {
				if !slices.Contains(gotCalls, want) {
					t.Errorf("missing expected call %q in %v", want, gotCalls)
				}
			}
			for _, forbid := range tc.wantNoCalls {
				if slices.Contains(gotCalls, forbid) {
					t.Errorf("unexpected rollback call %q in %v", forbid, gotCalls)
				}
			}
			if tc.wantCache != nil && !slices.Equal(gotCache, tc.wantCache) {
				t.Errorf("cache states = %v, want %v", gotCache, tc.wantCache)
			}
			// Connection must be free for a subsequent start after rollback.
			st, err := tgt.StartDebugStream(context.Background(), DebugStreamOptions{Observer: newRecordingObserver()})
			if err != nil {
				t.Fatalf("subsequent StartDebugStream after rollback failed: %v", err)
			}
			st.Stop(context.Background())
		})
	}
}

func TestDebugStreamIgnoresPreStartConsoleReplayAndOldTimestamps(t *testing.T) {
	var mu sync.Mutex
	var wmu sync.Mutex
	var activeWS *websocket.Conn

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
				ID        int64  `json:"id"`
				SessionID string `json:"sessionId"`
				Method    string `json:"method"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			switch req.Method {
			case "Target.attachToTarget":
				writeWS(r.Context(), conn, fmt.Appendf(nil, `{"id":%d,"result":{"sessionId":"S1"}}`, req.ID))
			case "Runtime.enable":
				// Simulate Chromium replaying buffered console & exception history
				// (including an oversize frame) BEFORE returning Runtime.enable's reply.
				writeWS(r.Context(), conn, []byte(`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":9999.0,"type":"error","args":[{"type":"string","value":"pre-start replay"}]}}`))
				writeWS(r.Context(), conn, []byte(`{"sessionId":"S1","method":"Runtime.exceptionThrown","params":{"timestamp":9999.0,"exceptionDetails":{"text":"Uncaught pre-start exception"}}}`))
				writeWS(r.Context(), conn, []byte(`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":9999.0,"type":"error","args":[{"type":"string","value":"`+strings.Repeat("x", 5000)+`"}]}}`))
				writeWS(r.Context(), conn, fmt.Appendf(nil, `{"id":%d,"sessionId":%q,"result":{}}`, req.ID, req.SessionID))
			default:
				writeWS(r.Context(), conn, fmt.Appendf(nil, `{"id":%d,"sessionId":%q,"result":{}}`, req.ID, req.SessionID))
			}
		}
	})
	sock := cdptest.Serve(t, mux)

	allow := WithDebugSession(NewAllowList("debug-test", "Target.getTargets", "Target.attachToTarget"))
	c, err := Dial(context.Background(), sock, allow, Options{MaxMessage: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = c.Close()
		c.WaitClosed()
	}()
	tgt, err := c.Attach(context.Background(), "T1")
	if err != nil {
		t.Fatal(err)
	}
	obs := newRecordingObserver()
	stream, err := tgt.StartDebugStream(context.Background(), DebugStreamOptions{
		MaxWireBytes:   4096,
		MinTimestampMS: 2000.0,
		Observer:       obs,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Stop(context.Background())

	mu.Lock()
	ws := activeWS
	mu.Unlock()
	// Pre-cutoff timestamps must be filtered; at/after cutoff must pass.
	for _, msg := range []string{
		`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":1500.0,"type":"error","args":[{"type":"string","value":"stale takeover console"}]}}`,
		`{"sessionId":"S1","method":"Runtime.exceptionThrown","params":{"timestamp":1999.5,"exceptionDetails":{"text":"Uncaught stale exception"}}}`,
		`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":2001.0,"type":"error","args":[{"type":"string","value":"fresh console"}]}}`,
		`{"sessionId":"S1","method":"Runtime.exceptionThrown","params":{"timestamp":2500.0,"exceptionDetails":{"text":"Uncaught fresh exception"}}}`,
	} {
		writeWS(context.Background(), ws, []byte(msg))
	}
	if err := c.Call(context.Background(), "", "Target.getTargets", nil, nil); err != nil {
		t.Fatal(err)
	}

	events, drops := obs.snapshot()
	if len(drops) != 0 {
		t.Fatalf("unexpected drops from pre-start replay: %v", drops)
	}
	if len(events) != 2 {
		t.Fatalf("got %d events, want 2: %+v", len(events), events)
	}
	if events[0].Message != "fresh console" || events[1].Message != "Uncaught fresh exception" {
		t.Fatalf("unexpected events: %+v", events)
	}
}

func TestDebugStreamTargetDetachAndCrash(t *testing.T) {
	cases := []struct {
		name      string
		wrongMsg  string
		matchMsg  string
		wantInErr string
	}{
		{
			name:      "target_detached",
			wrongMsg:  `{"method":"Target.detachedFromTarget","params":{"sessionId":"OTHER"}}`,
			matchMsg:  `{"method":"Target.detachedFromTarget","params":{"sessionId":"S1"}}`,
			wantInErr: "Target.detachedFromTarget",
		},
		{
			name:      "inspector_detached",
			wrongMsg:  `{"sessionId":"OTHER","method":"Inspector.detached","params":{"reason":"target_closed"}}`,
			matchMsg:  `{"sessionId":"S1","method":"Inspector.detached","params":{"reason":"target_closed"}}`,
			wantInErr: "Inspector.detached",
		},
		{
			name:      "inspector_crashed",
			wrongMsg:  `{"sessionId":"OTHER","method":"Inspector.targetCrashed","params":{}}`,
			matchMsg:  `{"sessionId":"S1","method":"Inspector.targetCrashed","params":{}}`,
			wantInErr: "Inspector.targetCrashed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wsReady := make(chan *websocket.Conn, 1)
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
				wsReady <- conn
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
					if req.Method == "Target.attachToTarget" {
						writeWS(r.Context(), conn, fmt.Appendf(nil, `{"id":%d,"result":{"sessionId":"S1"}}`, req.ID))
					} else {
						writeWS(r.Context(), conn, fmt.Appendf(nil, `{"id":%d,"sessionId":%q,"result":{}}`, req.ID, req.SessionID))
					}
				}
			})
			sock := cdptest.Serve(t, mux)
			allow := WithDebugSession(NewAllowList("debug-test", "Target.getTargets", "Target.attachToTarget"))
			c, err := Dial(context.Background(), sock, allow, Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = c.Close()
				c.WaitClosed()
			}()
			tgt, err := c.Attach(context.Background(), "T1")
			if err != nil {
				t.Fatal(err)
			}
			obs := newRecordingObserver()
			stream, err := tgt.StartDebugStream(context.Background(), DebugStreamOptions{Observer: obs})
			if err != nil {
				t.Fatal(err)
			}

			ws := <-wsReady
			// Unrelated session detach/crash must not close this stream.
			writeWS(context.Background(), ws, []byte(tc.wrongMsg))
			writeWS(context.Background(), ws, []byte(`{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"r1","timestamp":1.0,"request":{"method":"GET","url":"https://example.com/live"}}}`))
			if err := c.Call(context.Background(), "", "Target.getTargets", nil, nil); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-obs.closed:
				t.Fatalf("unrelated target event closed stream: %v", err)
			default:
			}
			if got := stream.PendingCount(); got != 1 {
				t.Fatalf("pending count = %d, want 1", got)
			}

			if stream.Disconnected() {
				t.Fatal("unrelated target caused disconnect")
			}
			// Matching target detach/crash must detach and notify OnDebugClose.
			writeWS(context.Background(), ws, []byte(tc.matchMsg))
			select {
			case err := <-obs.closed:
				if !errors.Is(err, ErrClosed) || !strings.Contains(err.Error(), tc.wantInErr) {
					t.Fatalf("OnDebugClose err = %v, want ErrClosed containing %q", err, tc.wantInErr)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for OnDebugClose on target close")
			}
			if !stream.Disconnected() {
				t.Fatal("target loss was not visible to registration")
			}
			if got := stream.PendingCount(); got != 0 {
				t.Fatalf("pending count after target close = %d, want 0", got)
			}
			stream.Stop(context.Background())
		})
	}
}

func TestDebugStreamDisconnectNotifiesObserverAndExitsReader(t *testing.T) {
	wsReady := make(chan *websocket.Conn, 1)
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
		wsReady <- conn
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
			if req.Method == "Target.attachToTarget" {
				_ = conn.Write(r.Context(), websocket.MessageText, fmt.Appendf(nil, `{"id":%d,"result":{"sessionId":"S1"}}`, req.ID))
			} else {
				_ = conn.Write(r.Context(), websocket.MessageText, fmt.Appendf(nil, `{"id":%d,"sessionId":%q,"result":{}}`, req.ID, req.SessionID))
			}
		}
	})
	sock := cdptest.Serve(t, mux)

	allow := WithDebugSession(NewAllowList("debug-test", "Target.attachToTarget"))
	c, err := Dial(context.Background(), sock, allow, Options{})
	if err != nil {
		t.Fatal(err)
	}
	tgt, err := c.Attach(context.Background(), "T1")
	if err != nil {
		t.Fatal(err)
	}
	obs := newRecordingObserver()
	stream, err := tgt.StartDebugStream(context.Background(), DebugStreamOptions{Observer: obs})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate abrupt browser disconnect.
	ws := <-wsReady
	_ = ws.CloseNow()

	select {
	case err := <-obs.closed:
		if err == nil {
			t.Fatal("expected non-nil disconnect error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnDebugClose")
	}
	if !stream.Disconnected() {
		t.Fatal("connection loss was not visible to registration")
	}
	// Reader goroutine must exit cleanly.
	done := make(chan struct{})
	go func() {
		c.WaitClosed()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("reader goroutine leaked after disconnect")
	}
}

func TestDebugWorkerDetachDoesNotRenewDeadline(t *testing.T) {
	b := cdptest.New(func(cdptest.Message) (any, error) { return nil, cdptest.NoReply })
	c, err := Dial(t.Context(), cdptest.Serve(t, b.Handler(nil)), WithDebugSession(NewAllowList("debug-test", "Target.attachToTarget")), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close(); c.WaitClosed() }()
	s := &DebugStream{c: c}
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	s.detachOneWorker(ctx, &trackedWorker{sessionID: "S1", manualAttach: true})
	if got := b.Methods(); len(got) > 0 {
		t.Fatalf("sent worker cleanup after deadline: %v", got)
	}
}

func TestDebugWorkerDetachAfterStalledDisable(t *testing.T) {
	b := cdptest.New(func(m cdptest.Message) (any, error) {
		if m.Method == "Runtime.disable" {
			return nil, cdptest.NoReply
		}
		return struct{}{}, nil
	})
	c, err := Dial(t.Context(), cdptest.Serve(t, b.Handler(nil)), WithDebugSession(NewAllowList("debug-test", "Target.attachToTarget")), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close(); c.WaitClosed() }()
	s := &DebugStream{c: c}
	s.detachOneWorker(t.Context(), &trackedWorker{sessionID: "S1", manualAttach: true})
	if got := b.Methods(); !slices.Equal(got, []string{"Runtime.disable", "Target.detachFromTarget"}) {
		t.Fatalf("cleanup calls: %v", got)
	}
}
