package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
)

func TestRuntimeTimestampConversion(t *testing.T) {
	// Valid UTC millisecond timestamp with fractional sub-millisecond.
	ts, ok := runtimeTimestampToTime(1700000000123.5)
	if !ok {
		t.Fatal("expected valid timestamp")
	}
	if ts.UTC().Format("2006-01-02T15:04:05.000Z") != "2023-11-14T22:13:20.123Z" {
		t.Fatalf("unexpected UTC format: %s", ts.UTC().Format(time.RFC3339Nano))
	}
	if ts.Nanosecond() != 123500000 {
		t.Fatalf("nanoseconds = %d, want 123500000", ts.Nanosecond())
	}

	// Rounding carry across millisecond boundary (0.9999999ms -> +1ms).
	carry, ok := runtimeTimestampToTime(1700000000999.9999)
	if !ok || carry.UnixMilli() != 1700000001000 {
		t.Fatalf("carry conversion: ok=%t ms=%d", ok, carry.UnixMilli())
	}

	// Reject zero, negative, NaN, Inf, seconds-scale, and post-2100 overflow values.
	for _, bad := range []float64{
		0, -1, -1700000000000,
		math.NaN(), math.Inf(1), math.Inf(-1),
		1700000000, // seconds, not ms
		12345.6,    // synthetic small value
		5e12,       // past 2100
		1e20,       // would overflow int64 nanoseconds
	} {
		if _, ok := runtimeTimestampToTime(bad); ok {
			t.Errorf("runtimeTimestampToTime(%v) unexpectedly succeeded", bad)
		}
	}
}

func TestCapturePreviewDecodingCyclicAccessorsAndBounds(t *testing.T) {
	// Simulate V8 Runtime.consoleAPICalled args containing:
	// 1) Cyclic object with throwing/side-effect getter (reported as type:"accessor"),
	//    function (must hide body), symbol (must hide description), objectId (ignored),
	//    and nested preview exceeding maxCapturePreviewDepth.
	// 2) Map and Set previews.
	// 3) Oversized string scalar.
	raw := []byte(`[
		{
			"type": "object",
			"className": "Object",
			"objectId": "obj-never-use",
			"preview": {
				"type": "object",
				"description": "Object",
				"overflow": false,
				"properties": [
					{"name": "name", "type": "string", "value": "node"},
					{"name": "self", "type": "object", "value": "Object"},
					{"name": "boom", "type": "accessor", "value": "should-never-appear"},
					{"name": "fn", "type": "function", "value": "function secret(){return 1}"},
					{"name": "sym", "type": "symbol", "value": "Symbol(secret)"},
					{
						"name": "nested",
						"type": "object",
						"valuePreview": {
							"type": "object",
							"properties": [
								{
									"name": "d2",
									"type": "object",
									"valuePreview": {
										"type": "object",
										"properties": [
											{
												"name": "d3",
												"type": "object",
												"valuePreview": {
													"type": "object",
													"properties": [{"name": "tooDeep", "type": "string", "value": "hidden"}]
												}
											}
										]
									}
								}
							]
						}
					}
				]
			}
		},
		{
			"type": "object",
			"subtype": "map",
			"description": "Map(1)",
			"preview": {
				"type": "object",
				"subtype": "map",
				"entries": [
					{
						"key": {"type": "string", "description": "k1"},
						"value": {"type": "number", "description": "42"}
					}
				]
			}
		},
		{"type": "function", "description": "function leakBody(){ return 'secret'; }"},
		{"type": "symbol", "description": "Symbol(leakSym)"},
		{"type": "string", "value": "` + strings.Repeat("x", maxCaptureScalarBytes+50) + `"}
	]`)
	var rawArgs []captureRemoteObject
	if err := json.Unmarshal(raw, &rawArgs); err != nil {
		t.Fatal(err)
	}
	args, summary, truncated := decodeCaptureArgs(rawArgs)
	if !truncated {
		t.Fatal("expected truncated=true due to depth cap and oversized string")
	}
	if len(args) != 5 {
		t.Fatalf("got %d args, want 5", len(args))
	}
	// Verify accessor, function, symbol values are stripped on wire decode.
	props := args[0].Preview.Properties
	if props[2].Type != "accessor" || props[2].Value != "" {
		t.Errorf("accessor prop leaked value: %+v", props[2])
	}
	if props[3].Type != "function" || props[3].Value != "" {
		t.Errorf("function prop leaked value: %+v", props[3])
	}
	if props[4].Type != "symbol" || props[4].Value != "" {
		t.Errorf("symbol prop leaked value: %+v", props[4])
	}
	if args[2].Text != "[function]" || args[3].Text != "[symbol]" {
		t.Errorf("function/symbol top-level args leaked: %+v %+v", args[2], args[3])
	}
	if !args[4].Truncated || !strings.Contains(args[4].Text, "string truncated") {
		t.Errorf("oversized string not truncated: %+v", args[4])
	}
	for _, forbidden := range []string{"should-never-appear", "leakBody", "leakSym", "tooDeep", "obj-never-use"} {
		if strings.Contains(summary, forbidden) {
			t.Errorf("summary leaked %q: %s", forbidden, summary)
		}
	}
	if !strings.Contains(summary, "boom: [getter]") || !strings.Contains(summary, "self: Object") || !strings.Contains(summary, "Map{k1 => 42}") {
		t.Errorf("summary missing expected preview parts: %s", summary)
	}
}

func TestCaptureStackFramesIndicesAsyncAndMalformed(t *testing.T) {
	neg := -5
	overflow := math.MaxInt
	zero := 0
	nine := 9
	eleven := 11

	// Build 8 valid sync frames + malformed frames + async parent with 5 more frames (>10 total).
	parentRaw, _ := json.Marshal(captureStackTrace{
		CallFrames: []captureCallFrame{
			{FunctionName: "asyncStep1", URL: "https://app.example/async.js", LineNumber: &nine, ColumnNumber: &eleven},
			{FunctionName: "asyncStep2", URL: "https://app.example/async.js", LineNumber: &zero, ColumnNumber: &zero},
			{FunctionName: "asyncStep3", URL: "https://app.example/async.js", LineNumber: &zero, ColumnNumber: &zero},
			{FunctionName: "asyncStep4", URL: "https://app.example/async.js", LineNumber: &zero, ColumnNumber: &zero},
			{FunctionName: "asyncStep5", URL: "https://app.example/async.js", LineNumber: &zero, ColumnNumber: &zero},
		},
		Parent: json.RawMessage(`"invalid-stack"`),
	})
	stack := &captureStackTrace{
		CallFrames: []captureCallFrame{
			{FunctionName: "badCtrl", URL: "https://app.example/a\nb.js", LineNumber: &zero, ColumnNumber: &zero},
			{FunctionName: "badNeg", URL: "https://app.example/neg.js", LineNumber: &neg, ColumnNumber: &overflow},
			{FunctionName: "oversizeURL", URL: "https://app.example/" + strings.Repeat("a", maxConsoleURLBytes+10), LineNumber: &zero, ColumnNumber: &zero},
			{FunctionName: "f1", URL: "https://app.example/app.js", LineNumber: &zero, ColumnNumber: &zero},
			{FunctionName: "f2", URL: "https://app.example/app.js", LineNumber: &nine, ColumnNumber: &eleven},
			{FunctionName: "f3", URL: "https://app.example/app.js", LineNumber: &zero, ColumnNumber: &zero},
			{FunctionName: "f4", URL: "https://app.example/app.js", LineNumber: &zero, ColumnNumber: &zero},
			{FunctionName: "f5", URL: "https://app.example/app.js", LineNumber: &zero, ColumnNumber: &zero},
			{FunctionName: "f6", URL: "https://app.example/app.js", LineNumber: &zero, ColumnNumber: &zero},
			{FunctionName: "f7", URL: "https://app.example/app.js", LineNumber: &zero, ColumnNumber: &zero},
		},
		Parent: parentRaw,
	}

	frames, omitted, truncated, malformed := extractCaptureFrames(stack, "", nil, nil)
	if len(frames) != maxCaptureConsoleFrames {
		t.Fatalf("got %d frames, want %d: %+v", len(frames), maxCaptureConsoleFrames, frames)
	}
	if omitted != 3 {
		t.Fatalf("omitted = %d, want 3", omitted)
	}
	if !truncated {
		t.Fatal("expected truncated=true")
	}
	if malformed < 3 {
		t.Fatalf("malformed = %d, want >= 3 (ctrl URL, neg/overflow indices, invalid parent JSON)", malformed)
	}
	// Check 1-based conversion: line 0 col 0 -> 1:1; line 9 col 11 -> 10:12.
	// Note frames[0] is badNeg (valid URL, malformed neg/overflow indices zeroed out).
	if frames[0].URL != "https://app.example/neg.js" || frames[0].Line != 0 || frames[0].Column != 0 {
		t.Errorf("badNeg frame: %+v", frames[0])
	}
	if frames[1].Function != "f1" || frames[1].Line != 1 || frames[1].Column != 1 {
		t.Errorf("f1 frame (1-based): %+v", frames[1])
	}
	if frames[2].Function != "f2" || frames[2].Line != 10 || frames[2].Column != 12 {
		t.Errorf("f2 frame (1-based): %+v", frames[2])
	}
	if frames[8].Function != "asyncStep1" || frames[8].Line != 10 || frames[8].Column != 12 {
		t.Errorf("asyncStep1 frame: %+v", frames[8])
	}
}

func TestDebugStreamWorkerAttributionIsolationReplayCutoffAndCleanup(t *testing.T) {
	type recordedCall struct {
		SessionID string
		Method    string
		Params    string
	}
	var mu sync.Mutex
	var calls []recordedCall
	var wsConn *websocket.Conn
	var wmu sync.Mutex
	swTargets := []map[string]any{
		{"targetId": "T1", "type": "page", "url": "https://app.example/start"},
		{"targetId": "T_OTHER", "type": "page", "url": "https://other.example/"},
		{"targetId": "SW_SAME", "type": "service_worker", "url": "https://app.example/sw.js"},
		{"targetId": "SW_CROSS", "type": "service_worker", "url": "https://evil.example/sw.js"},
	}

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
		wsConn = conn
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
			calls = append(calls, recordedCall{SessionID: req.SessionID, Method: req.Method, Params: string(req.Params)})
			curTargets := slices.Clone(swTargets)
			mu.Unlock()

			switch req.Method {
			case "Target.getTargets":
				raw, _ := json.Marshal(map[string]any{
					"id":     req.ID,
					"result": map[string]any{"targetInfos": curTargets},
				})
				writeWS(r.Context(), conn, raw)

			case "Target.attachToTarget":
				var p struct {
					TargetID string `json:"targetId"`
				}
				_ = json.Unmarshal(req.Params, &p)
				sid := "S1"
				switch p.TargetID {
				case "SW_SAME":
					sid = "SW_S1"
				case "SW_NEXT":
					sid = "SW_S2"
				}
				writeWS(r.Context(), conn, fmt.Appendf(nil, `{"id":%d,"result":{"sessionId":%q}}`, req.ID, sid))

			case "Runtime.enable":
				// Simulate pre-start replay emitted DURING Runtime.enable for page,
				// pre-existing dedicated worker, and pre-existing service worker.
				// All of these MUST be dropped!
				switch req.SessionID {
				case "S1":
					writeWS(r.Context(), conn, []byte(`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":1700000000500,"type":"error","args":[{"type":"string","value":"page pre-start replay"}]}}`))
				case "W_PRE":
					writeWS(r.Context(), conn, []byte(`{"sessionId":"W_PRE","method":"Runtime.consoleAPICalled","params":{"timestamp":1700000000500,"type":"error","args":[{"type":"string","value":"pre-existing worker replay"}]}}`))
				case "SW_S1":
					writeWS(r.Context(), conn, []byte(`{"sessionId":"SW_S1","method":"Runtime.consoleAPICalled","params":{"timestamp":1700000000500,"type":"error","args":[{"type":"string","value":"pre-existing sw replay"}]}}`))
				case "W_NEW":
					// Newly spawned post-start worker emits immediate startup error
					// during Runtime.enable with timestamp > minTimestampMS: MUST be kept!
					writeWS(r.Context(), conn, []byte(`{"sessionId":"W_NEW","method":"Runtime.exceptionThrown","params":{"timestamp":1700000002000,"exceptionDetails":{"text":"Uncaught","exception":{"type":"object","subtype":"error","description":"ReferenceError: badWorkerInit"}}}}`))
				}
				writeWS(r.Context(), conn, fmt.Appendf(nil, `{"id":%d,"sessionId":%q,"result":{}}`, req.ID, req.SessionID))

			case "Target.setAutoAttach":
				var p struct {
					AutoAttach bool `json:"autoAttach"`
				}
				_ = json.Unmarshal(req.Params, &p)
				if p.AutoAttach && req.SessionID == "S1" {
					// Pre-existing dedicated worker + an unwanted iframe target.
					writeWS(r.Context(), conn, []byte(`{"sessionId":"S1","method":"Target.attachedToTarget","params":{"sessionId":"W_PRE","targetInfo":{"targetId":"WT_PRE","type":"worker","url":"https://app.example/pre-worker.js"}}}`))
					writeWS(r.Context(), conn, []byte(`{"sessionId":"S1","method":"Target.attachedToTarget","params":{"sessionId":"IFR_1","targetInfo":{"targetId":"IT_1","type":"iframe","url":"https://ads.example/frame.html"}}}`))
				}
				writeWS(r.Context(), conn, fmt.Appendf(nil, `{"id":%d,"sessionId":%q,"result":{}}`, req.ID, req.SessionID))

			default:
				writeWS(r.Context(), conn, fmt.Appendf(nil, `{"id":%d,"sessionId":%q,"result":{}}`, req.ID, req.SessionID))
			}
		}
	})
	sock := cdptest.Serve(t, mux)

	allow := WithDebugSession(NewAllowList("debug-worker-test", "Target.getTargets", "Target.attachToTarget", "Target.detachFromTarget"))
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

	baseTS := 1700000001000.0
	obs := newRecordingObserver()
	stream, err := tgt.StartDebugStream(context.Background(), DebugStreamOptions{
		TopFrameID:       "F1",
		TopFrameURL:      "https://app.example/start",
		MinTimestampMS:   baseTS,
		WorkerPollPeriod: 20 * time.Millisecond,
		Observer:         obs,
	})
	if err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	ws := wsConn
	mu.Unlock()

	// Verify initial worker coverage (1 dedicated + 1 same-origin SW, NOT cross-origin SW or iframe).
	cov := stream.ConsoleCoverage()
	if cov.DedicatedWorkersAttached != 1 || cov.ServiceWorkersAttached != 1 || cov.Incomplete() {
		t.Fatalf("unexpected initial coverage: %+v", cov)
	}

	// Emit:
	// 1) Page event with timestamp <= MinTimestampMS (must drop).
	// 2) Live page log, info, debug, warning, error, rejection.
	// 3) Live pre-existing worker error.
	// 4) Live same-origin SW error.
	// 5) Unrelated tab + unrelated worker sessions (must drop).
	// 6) Newly spawned dedicated worker W_NEW on S1 (triggers Runtime.enable + immediate error).
	// 7) Unrelated tab's child auto-attach event (sessionId:"S_OTHER", must ignore).
	for _, msg := range []string{
		`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":1700000001000,"type":"error","args":[{"type":"string","value":"at cutoff drop"}]}}`,
		`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":1700000001100,"type":"log","args":[{"type":"string","value":"hello log"}]}}`,
		`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":1700000001200,"type":"info","args":[{"type":"string","value":"hello info"}]}}`,
		`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":1700000001300,"type":"debug","args":[{"type":"string","value":"hello debug"}]}}`,
		`{"sessionId":"S1","method":"Runtime.exceptionThrown","params":{"timestamp":1700000001400,"exceptionDetails":{"text":"Uncaught (in promise) Error","exception":{"type":"object","subtype":"error","description":"Error: rejected promise"}}}}`,
		`{"sessionId":"W_PRE","method":"Runtime.consoleAPICalled","params":{"timestamp":1700000001500,"type":"error","args":[{"type":"string","value":"worker failure"}]}}`,
		`{"sessionId":"SW_S1","method":"Runtime.consoleAPICalled","params":{"timestamp":1700000001600,"type":"error","args":[{"type":"string","value":"sw failure"}]}}`,
		`{"sessionId":"S_OTHER","method":"Runtime.consoleAPICalled","params":{"timestamp":1700000001700,"type":"error","args":[{"type":"string","value":"other tab leak"}]}}`,
		`{"sessionId":"W_OTHER","method":"Runtime.consoleAPICalled","params":{"timestamp":1700000001800,"type":"error","args":[{"type":"string","value":"other worker leak"}]}}`,
		`{"sessionId":"S_OTHER","method":"Target.attachedToTarget","params":{"sessionId":"W_FOREIGN","targetInfo":{"targetId":"WF","type":"worker","url":"https://other.example/w.js"}}}`,
		`{"sessionId":"S1","method":"Target.attachedToTarget","params":{"sessionId":"W_NEW","targetInfo":{"targetId":"WT_NEW","type":"worker","url":"https://app.example/new-worker.js"}}}`,
	} {
		writeWS(context.Background(), ws, []byte(msg))
	}

	// Wait for W_NEW startup error and unwanted iframe detach.
	deadline := time.Now().Add(2 * time.Second)
	for {
		evs, _ := obs.snapshot()
		foundNew := false
		for _, ev := range evs {
			if ev.Context == "worker" && strings.Contains(ev.Message, "badWorkerInit") {
				foundNew = true
				break
			}
		}
		if foundNew {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for W_NEW error; got %+v", evs)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Navigate top frame cross-origin: old SW_SAME must detach, new SW_NEXT on new origin must attach.
	mu.Lock()
	swTargets = []map[string]any{
		{"targetId": "T1", "type": "page", "url": "https://next.example/page"},
		{"targetId": "SW_SAME", "type": "service_worker", "url": "https://app.example/sw.js"},
		{"targetId": "SW_NEXT", "type": "service_worker", "url": "https://next.example/sw2.js"},
	}
	mu.Unlock()
	writeWS(context.Background(), ws, []byte(`{"sessionId":"S1","method":"Page.frameNavigated","params":{"frame":{"id":"F1","loaderId":"L2","url":"https://next.example/page"}}}`))

	// Wait until SW_S1 is detached and SW_S2 is attached.
	deadline = time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		detachedOld, attachedNew := false, false
		for _, call := range calls {
			if call.Method == "Target.detachFromTarget" && strings.Contains(call.Params, `"SW_S1"`) {
				detachedOld = true
			}
			if call.Method == "Runtime.enable" && call.SessionID == "SW_S2" {
				attachedNew = true
			}
		}
		mu.Unlock()
		if detachedOld && attachedNew {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cross-origin nav did not swap service workers: detachedOld=%t attachedNew=%t", detachedOld, attachedNew)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Emit event from SW_S2 (must keep) and from detached SW_S1 (must drop).
	writeWS(context.Background(), ws, []byte(`{"sessionId":"SW_S1","method":"Runtime.consoleAPICalled","params":{"timestamp":1700000003000,"type":"error","args":[{"type":"string","value":"old origin sw leak"}]}}`))
	writeWS(context.Background(), ws, []byte(`{"sessionId":"SW_S2","method":"Runtime.consoleAPICalled","params":{"timestamp":1700000003100,"type":"error","args":[{"type":"string","value":"next origin sw error"}]}}`))
	if err := c.Call(context.Background(), "", "Target.getTargets", nil, nil); err != nil {
		t.Fatal(err)
	}

	_ = stream.Stop(context.Background())

	evs, _ := obs.snapshot()
	var seen []string
	for _, ev := range evs {
		if ev.Kind == DebugEventConsole {
			seen = append(seen, fmt.Sprintf("%s|%s|%s|%s", ev.Context, ev.WorkerURL, ev.SubKind, ev.Message))
		}
	}
	joined := strings.Join(seen, "\n")
	for _, want := range []string{
		"page||log|hello log",
		"page||info|hello info",
		"page||debug|hello debug",
		"page||rejection|Error: rejected promise",
		"worker|https://app.example/pre-worker.js|error|worker failure",
		"service_worker|https://app.example/sw.js|error|sw failure",
		"worker|https://app.example/new-worker.js|exception|ReferenceError: badWorkerInit",
		"service_worker|https://next.example/sw2.js|error|next origin sw error",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing expected event %q in:\n%s", want, joined)
		}
	}
	for _, forbidden := range []string{
		"page pre-start replay",
		"pre-existing worker replay",
		"pre-existing sw replay",
		"at cutoff drop",
		"other tab leak",
		"other worker leak",
		"old origin sw leak",
	} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("unexpectedly captured %q in:\n%s", forbidden, joined)
		}
	}

	// Verify security & lifecycle invariants on the CDP wire calls:
	// - Target.setAutoAttach is ONLY sent on page session "S1", NEVER browser-level "".
	// - Target.setAutoAttach enables with waitForDebuggerOnStart:false and disables on Stop.
	// - Unwanted iframe IFR_1 was detached.
	// - Cross-origin SW_CROSS was never attached.
	// - Zero Runtime.getProperties or Runtime.callFunctionOn calls were made.
	mu.Lock()
	gotCalls := slices.Clone(calls)
	mu.Unlock()
	var sawAutoAttachEnable, sawAutoAttachDisable, sawIframeDetach, sawSW2Detach bool
	for _, call := range gotCalls {
		if call.Method == "Runtime.getProperties" || call.Method == "Runtime.callFunctionOn" {
			t.Errorf("forbidden inspection/getter RPC sent: %+v", call)
		}
		if call.Method == "Target.setAutoAttach" {
			if call.SessionID != "S1" {
				t.Errorf("Target.setAutoAttach sent on non-target session %q (global auto-attach forbidden)", call.SessionID)
			}
			if strings.Contains(call.Params, `"autoAttach":true`) {
				sawAutoAttachEnable = true
				if !strings.Contains(call.Params, `"waitForDebuggerOnStart":false`) || !strings.Contains(call.Params, `"type":"worker"`) {
					t.Errorf("bad Target.setAutoAttach enable params: %s", call.Params)
				}
			}
			if strings.Contains(call.Params, `"autoAttach":false`) {
				sawAutoAttachDisable = true
			}
		}
		if call.Method == "Target.attachToTarget" && strings.Contains(call.Params, `"SW_CROSS"`) {
			t.Errorf("attached cross-origin service worker: %+v", call)
		}
		if call.Method == "Target.detachFromTarget" && strings.Contains(call.Params, `"IFR_1"`) {
			sawIframeDetach = true
		}
		if call.Method == "Target.detachFromTarget" && strings.Contains(call.Params, `"SW_S2"`) {
			sawSW2Detach = true
		}
	}
	if !sawAutoAttachEnable || !sawAutoAttachDisable || !sawIframeDetach || !sawSW2Detach {
		t.Fatalf("missing lifecycle calls: enable=%t disable=%t iframeDetach=%t sw2Detach=%t",
			sawAutoAttachEnable, sawAutoAttachDisable, sawIframeDetach, sawSW2Detach)
	}
}

func TestDebugStreamIncompleteCoverageExplicitlyReported(t *testing.T) {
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
				ID        int64  `json:"id"`
				SessionID string `json:"sessionId"`
				Method    string `json:"method"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			switch req.Method {
			case "Target.attachToTarget":
				_ = conn.Write(r.Context(), websocket.MessageText, fmt.Appendf(nil, `{"id":%d,"result":{"sessionId":"S1"}}`, req.ID))
			case "Target.setAutoAttach":
				// Simulate target where auto-attach returns a CDP protocol error.
				_ = conn.Write(r.Context(), websocket.MessageText, fmt.Appendf(nil, `{"id":%d,"sessionId":%q,"error":{"code":-32000,"message":"not supported"}}`, req.ID, req.SessionID))
			default:
				_ = conn.Write(r.Context(), websocket.MessageText, fmt.Appendf(nil, `{"id":%d,"sessionId":%q,"result":{}}`, req.ID, req.SessionID))
			}
		}
	})
	sock := cdptest.Serve(t, mux)

	allow := WithDebugSession(NewAllowList("debug-cov-test", "Target.getTargets", "Target.attachToTarget", "Target.detachFromTarget"))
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
		TopFrameID:  "F1",
		TopFrameURL: "about:blank", // opaque origin
		Observer:    obs,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Stop(context.Background())

	cov := stream.ConsoleCoverage()
	if !cov.AutoAttachUnavailable || !cov.OpaqueTopOrigin || !cov.Incomplete() {
		t.Fatalf("expected AutoAttachUnavailable + OpaqueTopOrigin, got %+v", cov)
	}

	// Verify generic Call still forbids Target.setAutoAttach even on WithDebugSession.
	if err := tgt.Call(context.Background(), "Target.setAutoAttach", nil, nil); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("generic Call(Target.setAutoAttach) = %v, want ErrNotAllowed", err)
	}
}

func TestConsoleRejectsWorkerOnOriginChange(t *testing.T) {
	s := &DebugStream{session: "page"}
	s.workers = newDebugWorkerTracker(s, "https://a.example/app", 0)
	defer s.workers.cancel()
	s.workers.bySession["SW"] = &trackedWorker{kind: "service_worker", origin: "https://a.example", url: "https://a.example/sw.js", runtimeReady: true}
	s.evMu.Lock()
	defer s.evMu.Unlock()
	s.onTopFrameNavigatedLocked("https://b.example/app")
	if _, u, ok := s.resolveConsoleSessionLocked("SW"); ok {
		t.Fatalf("still attributing %s after top origin changed to %s", u, s.workers.topOrigin)
	}
}
