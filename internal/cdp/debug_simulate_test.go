package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
)

type simCallRecord struct {
	SessionID string
	Method    string
	Params    map[string]any
}

type simFakeServer struct {
	mu       sync.Mutex
	calls    []simCallRecord
	failNext map[string]int // method -> remaining failures to inject
	delay    map[string]time.Duration
}

func newSimFakeServer() *simFakeServer {
	return &simFakeServer{
		failNext: map[string]int{},
		delay:    map[string]time.Duration{},
	}
}

func (f *simFakeServer) failMethod(method string, times int) {
	f.mu.Lock()
	f.failNext[method] = times
	f.mu.Unlock()
}

func (f *simFakeServer) delayMethod(method string, d time.Duration) {
	f.mu.Lock()
	f.delay[method] = d
	f.mu.Unlock()
}

func (f *simFakeServer) snapshotCalls() []simCallRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *simFakeServer) serve(t *testing.T) string {
	t.Helper()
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
			var params map[string]any
			_ = json.Unmarshal(req.Params, &params)

			f.mu.Lock()
			f.calls = append(f.calls, simCallRecord{
				SessionID: req.SessionID,
				Method:    req.Method,
				Params:    params,
			})
			shouldFail := false
			if n := f.failNext[req.Method]; n > 0 {
				f.failNext[req.Method] = n - 1
				shouldFail = true
			}
			d := f.delay[req.Method]
			f.mu.Unlock()

			if d > 0 {
				select {
				case <-time.After(d):
				case <-r.Context().Done():
					return
				}
			}

			if shouldFail {
				_ = conn.Write(r.Context(), websocket.MessageText,
					fmt.Appendf(nil, `{"id":%d,"sessionId":%q,"error":{"code":-32000,"message":"injected failure"}}`, req.ID, req.SessionID))
				continue
			}

			switch req.Method {
			case "Target.attachToTarget":
				_ = conn.Write(r.Context(), websocket.MessageText, fmt.Appendf(nil, `{"id":%d,"result":{"sessionId":"S1"}}`, req.ID))
			default:
				_ = conn.Write(r.Context(), websocket.MessageText, fmt.Appendf(nil, `{"id":%d,"sessionId":%q,"result":{}}`, req.ID, req.SessionID))
			}
		}
	})
	return cdptest.Serve(t, mux)
}

func TestDebugSimulationAllowListBlocksGenericCalls(t *testing.T) {
	base := NewAllowList("normal", "Target.attachToTarget", "Target.detachFromTarget")
	dbgAllow := WithDebugSession(base)
	c := &Conn{allow: dbgAllow}
	tgt := &Target{c: c, SessionID: "S1"}

	for _, method := range []string{
		"Emulation.setDeviceMetricsOverride",
		"Emulation.clearDeviceMetricsOverride",
		"Emulation.setUserAgentOverride",
		"Emulation.setTouchEmulationEnabled",
		"Network.emulateNetworkConditions",
		"Network.setUserAgentOverride",
		"Network.setCacheDisabled",
		"Network.setBypassServiceWorker",
	} {
		err := tgt.Call(context.Background(), method, nil, nil)
		if !errors.Is(err, ErrNotAllowed) || !errors.Is(err, ErrNotSent) {
			t.Errorf("generic Call(%q) = %v, want ErrNotAllowed/ErrNotSent", method, err)
		}
	}
}

func TestDebugSimulationIdentityPreservingParamsAndRestoreOnStop(t *testing.T) {
	fake := newSimFakeServer()
	sock := fake.serve(t)

	allow := WithDebugSession(NewAllowList("debug-sim", "Target.getTargets", "Target.attachToTarget", "Target.detachFromTarget"))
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
	stream, err := tgt.StartDebugStream(context.Background(), DebugStreamOptions{
		DisableCache: true,
		Observer:     newRecordingObserver(),
	})
	if err != nil {
		t.Fatal(err)
	}

	w, h := 375, 667
	offline := false
	lat := 250
	dl := 400
	ul := 0 // unlimited -> must send -1
	sw := true
	st, err := stream.ApplySimulation(context.Background(), DebugSimulationUpdate{
		ViewportWidth:       &w,
		ViewportHeight:      &h,
		Offline:             &offline,
		LatencyMS:           &lat,
		DownloadKbps:        &dl,
		UploadKbps:          &ul,
		BypassServiceWorker: &sw,
	})
	if err != nil {
		t.Fatalf("ApplySimulation: %v", err)
	}
	if st.ViewportWidth != 375 || st.ViewportHeight != 667 || st.LatencyMS != 250 || st.DownloadKbps != 400 || st.UploadKbps != 0 || !st.CacheDisabled || !st.BypassServiceWorker {
		t.Fatalf("unexpected effective state: %+v", st)
	}

	// Verify exact CDP wire parameters: selected target session S1 only,
	// mobile=false, deviceScaleFactor=0, no UA/screen spoofing, upload=-1.
	calls := fake.snapshotCalls()
	var sawViewport, sawNetwork bool
	for _, call := range calls {
		switch call.Method {
		case "Emulation.setUserAgentOverride", "Network.setUserAgentOverride", "Emulation.setTouchEmulationEnabled":
			t.Fatalf("unexpected identity-altering CDP method: %s", call.Method)
		case "Emulation.setDeviceMetricsOverride":
			sawViewport = true
			if call.SessionID != "S1" {
				t.Errorf("viewport session = %q, want S1", call.SessionID)
			}
			if call.Params["width"] != float64(375) || call.Params["height"] != float64(667) || call.Params["deviceScaleFactor"] != float64(0) || call.Params["mobile"] != false {
				t.Errorf("viewport params = %#v", call.Params)
			}
			if _, hasScreen := call.Params["screenWidth"]; hasScreen {
				t.Errorf("viewport params unexpectedly set screenWidth: %#v", call.Params)
			}
		case "Network.emulateNetworkConditions":
			sawNetwork = true
			if call.SessionID != "S1" {
				t.Errorf("network session = %q, want S1", call.SessionID)
			}
			if call.Params["offline"] != false || call.Params["latency"] != float64(250) || call.Params["downloadThroughput"] != float64(50000) || call.Params["uploadThroughput"] != float64(-1) {
				t.Errorf("network params = %#v", call.Params)
			}
		}
	}
	if !sawViewport || !sawNetwork {
		t.Fatalf("missing calls: sawViewport=%t sawNetwork=%t", sawViewport, sawNetwork)
	}

	// Stop must restore viewport, network, SW bypass, and cache on S1.
	res := stream.Stop(context.Background())
	if !res.ViewportRestored || !res.NetworkRestored || !res.CacheRestored || !res.ServiceWorkerBypassRestored {
		t.Fatalf("Stop did not restore all overrides: %+v", res)
	}

	// Further simulation calls after Stop fail cleanly without touching browser.
	if _, err := stream.ApplySimulation(context.Background(), DebugSimulationUpdate{Reset: true}); !errors.Is(err, ErrSimulationClosed) {
		t.Fatalf("ApplySimulation after Stop = %v, want ErrSimulationClosed", err)
	}
}

func TestDebugSimulationPartialCDPFailureRollbackAndResetDespiteErrors(t *testing.T) {
	fake := newSimFakeServer()
	sock := fake.serve(t)

	allow := WithDebugSession(NewAllowList("debug-sim-fail", "Target.attachToTarget", "Target.detachFromTarget"))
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
	stream, err := tgt.StartDebugStream(context.Background(), DebugStreamOptions{
		Observer: newRecordingObserver(),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Partial failure: viewport succeeds, network fails -> viewport rolled back immediately.
	fake.failMethod("Network.emulateNetworkConditions", 1)
	w, h := 360, 640
	off := true
	st, err := stream.ApplySimulation(context.Background(), DebugSimulationUpdate{
		ViewportWidth:  &w,
		ViewportHeight: &h,
		Offline:        &off,
	})
	if err == nil {
		t.Fatal("expected partial CDP failure error")
	}
	if st.HasViewport() || st.HasNetwork() {
		t.Fatalf("partial failure did not roll back state: %+v", st)
	}
	var clearCount int
	for _, call := range fake.snapshotCalls() {
		if call.Method == "Emulation.clearDeviceMetricsOverride" {
			clearCount++
		}
	}
	if clearCount != 1 {
		t.Fatalf("expected immediate viewport rollback clearDeviceMetricsOverride, got %d", clearCount)
	}

	// If both the command and its undo fail, an unrelated later update
	// must retry the uncertain domain before reporting success.
	fake.failMethod("Network.emulateNetworkConditions", 2)
	st, err = stream.ApplySimulation(t.Context(), DebugSimulationUpdate{Offline: &off})
	if err == nil || !st.Unconfirmed || st.HasNetwork() {
		t.Fatalf("missing unconfirmed state after failed rollback: %v %+v", err, st)
	}
	start := len(fake.snapshotCalls())
	st, err = stream.ApplySimulation(t.Context(), DebugSimulationUpdate{ResetViewport: true})
	after := fake.snapshotCalls()[start:]
	if err != nil || st.Unconfirmed || !slices.ContainsFunc(after, func(call simCallRecord) bool {
		return call.Method == "Network.emulateNetworkConditions" && call.SessionID == "S1" && call.Params["offline"] == false
	}) {
		t.Fatalf("network baseline not retried: %v %+v %v", err, st, after)
	}

	// 2. Apply both cleanly, then fail clearDeviceMetricsOverride during Reset:
	// network MUST still be reset despite viewport reset error, and Stop MUST retry viewport reset.
	if _, err := stream.ApplySimulation(context.Background(), DebugSimulationUpdate{
		ViewportWidth:  &w,
		ViewportHeight: &h,
		Offline:        &off,
	}); err != nil {
		t.Fatalf("clean apply failed: %v", err)
	}

	fake.failMethod("Emulation.clearDeviceMetricsOverride", 1)
	st, err = stream.ApplySimulation(context.Background(), DebugSimulationUpdate{Reset: true})
	if err == nil {
		t.Fatal("expected reset error when clearDeviceMetricsOverride failed")
	}
	if st.HasNetwork() {
		t.Fatalf("network was not reset despite viewport error: %+v", st)
	}
	if !st.HasViewport() || !st.Unconfirmed {
		t.Fatalf("viewport unexpectedly marked cleared after failure: %+v", st)
	}

	// Stop retries viewport reset and succeeds cleanly.
	res := stream.Stop(context.Background())
	if !res.ViewportRestored || !res.NetworkRestored {
		t.Fatalf("Stop did not restore after prior reset error: %+v", res)
	}
}

func TestDebugSimulationConcurrentApplyAndStopRestoresCleanly(t *testing.T) {
	fake := newSimFakeServer()
	fake.delayMethod("Emulation.setDeviceMetricsOverride", 40*time.Millisecond)
	sock := fake.serve(t)

	allow := WithDebugSession(NewAllowList("debug-sim-race", "Target.attachToTarget", "Target.detachFromTarget"))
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
	stream, err := tgt.StartDebugStream(context.Background(), DebugStreamOptions{
		Observer: newRecordingObserver(),
	})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		w, h := 375, 667
		off := true
		_, _ = stream.ApplySimulation(context.Background(), DebugSimulationUpdate{
			ViewportWidth:  &w,
			ViewportHeight: &h,
			Offline:        &off,
		})
	}()

	for deadline := time.Now().Add(time.Second); ; {
		if slices.ContainsFunc(fake.snapshotCalls(), func(call simCallRecord) bool {
			return call.Method == "Emulation.setDeviceMetricsOverride"
		}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("viewport override was never sent")
		}
		time.Sleep(time.Millisecond)
	}
	res := stream.Stop(context.Background())
	wg.Wait()

	// Whether ApplySimulation committed viewport or was cancelled mid-RPC,
	// Stop must have issued Emulation.clearDeviceMetricsOverride.
	var cleared bool
	for _, call := range fake.snapshotCalls() {
		if call.Method == "Emulation.clearDeviceMetricsOverride" {
			cleared = true
		}
	}
	if !cleared || !res.ViewportRestored {
		t.Fatalf("Stop did not restore viewport after concurrent ApplySimulation: cleared=%t res=%+v", cleared, res)
	}
}
