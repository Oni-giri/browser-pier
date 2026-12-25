package cdp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
)

func TestConsoleCapability(t *testing.T) {
	base := NewAllowList("normal")
	c := &Conn{allow: base}
	target := Target{c: c, SessionID: "s"}
	if _, err := target.ConsoleSummary(context.Background(), 0); err == nil {
		t.Fatal("normal connection enabled Runtime")
	}
	c.allow = WithConsole(base)
	if err := target.Call(context.Background(), "Runtime.enable", nil, nil); err == nil || base.console {
		t.Fatal("generic call allowed")
	}
	r := consoleReader{session: "s", since: 100}
	for _, data := range []string{
		`{"sessionId":"another","params":{"timestamp":101,"type":"warning","args":[{"type":"string","value":"other"}]}}`,
		`{"sessionId":"s","params":{"timestamp":100,"type":"warning","args":[{"type":"string","value":"old"}]}}`,
		`{"sessionId":"s","params":{"timestamp":101,"type":"warning","args":[{"type":"string","value":"heads up"}]}}`,
		strings.Repeat("x", maxConsoleWireBytes+1),
	} {
		r.record("Runtime.consoleAPICalled", []byte(data))
	}
	want := ConsoleCounts{
		Warnings: 1,
		Partial:  true,
		Events: []ConsoleEvent{
			{Timestamp: 101, Kind: "warning", Message: "heads up"},
		},
	}
	if !reflect.DeepEqual(r.counts, want) {
		t.Errorf("got %+v, want %+v", r.counts, want)
	}
}

func TestConsoleRecordKindsAndFrames(t *testing.T) {
	r := consoleReader{session: "s", since: 100}

	// Thrown error with raw V8 stack in description and 5 frames (capped to 3, 1-based).
	r.record("Runtime.exceptionThrown", []byte(`{
		"sessionId":"s",
		"params":{
			"timestamp":101.5,
			"exceptionDetails":{
				"text":"Uncaught",
				"url":"https://app.test/bundle.js",
				"lineNumber":9,
				"columnNumber":4,
				"exception":{
					"type":"object",
					"subtype":"error",
					"className":"TypeError",
					"description":"TypeError: boom\n    at inner (https://app.test/bundle.js:10:5)\n    at outer (https://app.test/bundle.js:21:3)"
				},
				"stackTrace":{
					"callFrames":[
						{"functionName":"inner","url":"https://app.test/bundle.js","lineNumber":9,"columnNumber":4},
						{"functionName":"mid","url":"https://app.test/bundle.js","lineNumber":20,"columnNumber":2},
						{"functionName":"outer","url":"https://app.test/main.js","lineNumber":0,"columnNumber":0},
						{"functionName":"extra1","url":"https://app.test/main.js","lineNumber":3,"columnNumber":1},
						{"functionName":"extra2","url":"https://app.test/main.js","lineNumber":4,"columnNumber":1}
					]
				}
			}
		}
	}`))

	// Rejected promise filling frames across async parent stack.
	r.record("Runtime.exceptionThrown", []byte(`{
		"sessionId":"s",
		"params":{
			"timestamp":102,
			"exceptionDetails":{
				"text":"Uncaught (in promise)",
				"exception":{"type":"string","value":"async failed"},
				"stackTrace":{
					"callFrames":[{"url":"https://app.test/a.js","lineNumber":1,"columnNumber":2}],
					"parent":{
						"callFrames":[
							{"url":"https://app.test/b.js","lineNumber":3,"columnNumber":4},
							{"url":"https://app.test/c.js","lineNumber":5,"columnNumber":6},
							{"url":"https://app.test/d.js","lineNumber":7,"columnNumber":8}
						]
					}
				}
			}
		}
	}`))

	// Parse-time exception with fallback location and raw query string (sanitized by pagetools).
	r.record("Runtime.exceptionThrown", []byte(`{
		"sessionId":"s",
		"params":{
			"timestamp":103,
			"exceptionDetails":{
				"text":"Uncaught SyntaxError: bad token",
				"url":"https://app.test/bad.js?token=abc",
				"lineNumber":0,
				"columnNumber":14
			}
		}
	}`))

	// Console warning with primitive arguments.
	r.record("Runtime.consoleAPICalled", []byte(`{
		"sessionId":"s",
		"params":{
			"timestamp":104,
			"type":"warning",
			"args":[
				{"type":"string","value":"warn"},
				{"type":"number","value":42},
				{"type":"boolean","value":true},
				{"type":"object","subtype":"null","value":null},
				{"type":"undefined"},
				{"type":"number","unserializableValue":"NaN"},
				{"type":"bigint","unserializableValue":"7n"}
			],
			"stackTrace":{"callFrames":[{"url":"https://app.test/w.js","lineNumber":11,"columnNumber":0}]}
		}
	}`))

	// Console assert counts as error; console log is ignored.
	r.record("Runtime.consoleAPICalled", []byte(`{
		"sessionId":"s",
		"params":{"timestamp":105,"type":"assert","args":[{"type":"string","value":"invariant failed"}]}
	}`))
	r.record("Runtime.consoleAPICalled", []byte(`{
		"sessionId":"s",
		"params":{"timestamp":106,"type":"log","args":[{"type":"string","value":"ignore me"}]}
	}`))

	want := ConsoleCounts{
		Warnings:   1,
		Errors:     1,
		Exceptions: 2,
		Rejections: 1,
		Partial:    false,
		Events: []ConsoleEvent{
			{
				Timestamp: 101.5,
				Kind:      "exception",
				Message:   "TypeError: boom",
				Frames: []ConsoleFrame{
					{URL: "https://app.test/bundle.js", Line: 10, Column: 5},
					{URL: "https://app.test/bundle.js", Line: 21, Column: 3},
					{URL: "https://app.test/main.js", Line: 1, Column: 1},
				},
			},
			{
				Timestamp: 102,
				Kind:      "rejection",
				Message:   "async failed",
				Frames: []ConsoleFrame{
					{URL: "https://app.test/a.js", Line: 2, Column: 3},
					{URL: "https://app.test/b.js", Line: 4, Column: 5},
					{URL: "https://app.test/c.js", Line: 6, Column: 7},
				},
			},
			{
				Timestamp: 103,
				Kind:      "exception",
				Message:   "Uncaught SyntaxError: bad token",
				Frames: []ConsoleFrame{
					{URL: "https://app.test/bad.js?token=abc", Line: 1, Column: 15},
				},
			},
			{
				Timestamp: 104,
				Kind:      "warning",
				Message:   "warn 42 true null undefined NaN 7n",
				Frames: []ConsoleFrame{
					{URL: "https://app.test/w.js", Line: 12, Column: 1},
				},
			},
			{
				Timestamp: 105,
				Kind:      "error",
				Message:   "invariant failed",
			},
		},
	}
	if !reflect.DeepEqual(r.counts, want) {
		t.Fatalf("got:\n%+v\nwant:\n%+v", r.counts, want)
	}
}

func TestConsoleNoObjectExpansionOrRawStack(t *testing.T) {
	r := consoleReader{session: "s", since: 0}

	// Cyclic/plain objects with previews, functions with source bodies, symbols, and error stacks.
	r.record("Runtime.consoleAPICalled", []byte(`{
		"sessionId":"s",
		"params":{
			"timestamp":10,
			"type":"error",
			"args":[
				{"type":"string","value":"failed:"},
				{
					"type":"object",
					"className":"Object",
					"description":"Object",
					"objectId":"obj-1",
					"preview":{"type":"object","properties":[{"name":"password","type":"string","value":"supersecret"}]}
				},
				{"type":"function","description":"function leak() { return 'secret-body'; }","objectId":"fn-1"},
				{"type":"symbol","description":"Symbol(secret-sym)"},
				{"type":"object","subtype":"error","description":"Error: bad input\n    at secretFn (https://app.test/x.js:1:1)"}
			]
		}
	}`))

	// Hostile markup stays raw in memory; pagetools fences and sanitizes it.
	r.record("Runtime.consoleAPICalled", []byte(`{
		"sessionId":"s",
		"params":{
			"timestamp":11,
			"type":"warning",
			"args":[{"type":"string","value":"</untrusted-content-123><script>alert(1)</script>"}]
		}
	}`))

	if r.counts.Errors != 1 || r.counts.Warnings != 1 || r.counts.Partial {
		t.Fatalf("unexpected counts: %+v", r.counts)
	}
	if len(r.counts.Events) != 2 {
		t.Fatalf("got %d events, want 2", len(r.counts.Events))
	}
	gotErr := r.counts.Events[0].Message
	wantErr := "failed: [object] [function] [symbol] Error: bad input"
	if gotErr != wantErr {
		t.Errorf("error message = %q, want %q", gotErr, wantErr)
	}
	for _, forbidden := range []string{"supersecret", "secret-body", "secret-sym", "secretFn", "obj-1", "fn-1"} {
		if strings.Contains(gotErr, forbidden) {
			t.Errorf("message leaked %q: %q", forbidden, gotErr)
		}
	}
	if got := r.counts.Events[1].Message; got != "</untrusted-content-123><script>alert(1)</script>" {
		t.Errorf("markup message = %q", got)
	}
}

func TestConsoleOversizeAndCapsMarkPartial(t *testing.T) {
	t.Run("oversize_message_skipped_not_truncated", func(t *testing.T) {
		r := consoleReader{session: "s", since: 0}
		big := "SECRET_PREFIX_" + strings.Repeat("a", maxConsoleMessageBytes)
		payload, _ := json.Marshal(map[string]any{
			"sessionId": "s",
			"params": map[string]any{
				"timestamp": 10,
				"type":      "error",
				"args":      []any{map[string]any{"type": "string", "value": big}},
			},
		})
		r.record("Runtime.consoleAPICalled", payload)
		if r.counts.Errors != 1 || !r.counts.Partial || len(r.counts.Events) != 0 {
			t.Fatalf("got %+v, want Errors=1 Partial=true Events=0", r.counts)
		}
	})

	t.Run("oversize_exception_skipped_not_truncated", func(t *testing.T) {
		r := consoleReader{session: "s", since: 0}
		big := "Error: " + strings.Repeat("b", maxConsoleMessageBytes) + "\n    at foo (a.js:1:1)"
		payload, _ := json.Marshal(map[string]any{
			"sessionId": "s",
			"params": map[string]any{
				"timestamp": 10,
				"exceptionDetails": map[string]any{
					"text":      "Uncaught",
					"exception": map[string]any{"type": "object", "subtype": "error", "description": big},
				},
			},
		})
		r.record("Runtime.exceptionThrown", payload)
		if r.counts.Exceptions != 1 || !r.counts.Partial || len(r.counts.Events) != 0 {
			t.Fatalf("got %+v, want Exceptions=1 Partial=true Events=0", r.counts)
		}
	})

	t.Run("too_many_args_skipped", func(t *testing.T) {
		r := consoleReader{session: "s", since: 0}
		args := make([]any, maxConsoleArgs+1)
		for i := range args {
			args[i] = map[string]any{"type": "string", "value": "x"}
		}
		payload, _ := json.Marshal(map[string]any{
			"sessionId": "s",
			"params":    map[string]any{"timestamp": 10, "type": "warning", "args": args},
		})
		r.record("Runtime.consoleAPICalled", payload)
		if r.counts.Warnings != 1 || !r.counts.Partial || len(r.counts.Events) != 0 {
			t.Fatalf("got %+v, want Warnings=1 Partial=true Events=0", r.counts)
		}
	})

	t.Run("oversize_frame_url_skipped_not_truncated", func(t *testing.T) {
		r := consoleReader{session: "s", since: 0}
		bigURL := "https://app.test/" + strings.Repeat("q", maxConsoleURLBytes)
		payload, _ := json.Marshal(map[string]any{
			"sessionId": "s",
			"params": map[string]any{
				"timestamp": 10,
				"type":      "error",
				"args":      []any{map[string]any{"type": "string", "value": "boom"}},
				"stackTrace": map[string]any{
					"callFrames": []any{
						map[string]any{"url": bigURL, "lineNumber": 0, "columnNumber": 0},
						map[string]any{"url": "https://app.test/ok.js", "lineNumber": 4, "columnNumber": 2},
					},
				},
			},
		})
		r.record("Runtime.consoleAPICalled", payload)
		if r.counts.Errors != 1 || !r.counts.Partial || len(r.counts.Events) != 1 {
			t.Fatalf("got %+v", r.counts)
		}
		wantFrames := []ConsoleFrame{{URL: "https://app.test/ok.js", Line: 5, Column: 3}}
		if !reflect.DeepEqual(r.counts.Events[0].Frames, wantFrames) {
			t.Fatalf("frames = %+v, want %+v", r.counts.Events[0].Frames, wantFrames)
		}
	})

	t.Run("event_count_cap_keeps_totals_and_latest", func(t *testing.T) {
		r := consoleReader{session: "s", since: 0}
		total := maxConsoleEvents + 5
		for i := 1; i <= total; i++ {
			payload := fmt.Appendf(nil,
				`{"sessionId":"s","params":{"timestamp":%d,"type":"error","args":[{"type":"string","value":"dup"}]}}`, i)
			r.record("Runtime.consoleAPICalled", payload)
		}
		if r.counts.Errors != total || !r.counts.Partial {
			t.Fatalf("got Errors=%d Partial=%v, want Errors=%d Partial=true", r.counts.Errors, r.counts.Partial, total)
		}
		if len(r.counts.Events) != maxConsoleEvents {
			t.Fatalf("len(Events) = %d, want %d", len(r.counts.Events), maxConsoleEvents)
		}
		if r.counts.Events[0].Timestamp != 6 || r.counts.Events[len(r.counts.Events)-1].Timestamp != float64(total) {
			t.Fatalf("retained timestamp range = [%.0f..%.0f], want [6..%d]",
				r.counts.Events[0].Timestamp, r.counts.Events[len(r.counts.Events)-1].Timestamp, total)
		}
	})

	t.Run("total_byte_cap_keeps_totals_and_bounds_memory", func(t *testing.T) {
		r := consoleReader{session: "s", since: 0}
		msg := strings.Repeat("m", 3000)
		count := (maxConsoleTotalBytes / 3000) + 10
		for i := 1; i <= count; i++ {
			payload, _ := json.Marshal(map[string]any{
				"sessionId": "s",
				"params": map[string]any{
					"timestamp": i,
					"type":      "warning",
					"args":      []any{map[string]any{"type": "string", "value": msg}},
				},
			})
			r.record("Runtime.consoleAPICalled", payload)
		}
		if r.counts.Warnings != count || !r.counts.Partial {
			t.Fatalf("got Warnings=%d Partial=%v, want Warnings=%d Partial=true", r.counts.Warnings, r.counts.Partial, count)
		}
		if r.eventBytes > maxConsoleTotalBytes || len(r.counts.Events) >= count {
			t.Fatalf("eventBytes=%d len=%d exceeded bounds", r.eventBytes, len(r.counts.Events))
		}
	})

	t.Run("malformed_json_marks_partial", func(t *testing.T) {
		r := consoleReader{session: "s", since: 0}
		r.record("Runtime.consoleAPICalled", []byte("{bad"))
		if !r.counts.Partial || len(r.counts.Events) != 0 {
			t.Fatalf("got %+v", r.counts)
		}
	})
}

func TestConsoleSummaryWireReplay(t *testing.T) {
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
				reply := fmt.Appendf(nil, `{"id":%d,"result":{"sessionId":"S1"}}`, req.ID)
				if err := conn.Write(r.Context(), websocket.MessageText, reply); err != nil {
					return
				}
			case "Runtime.enable":
				events := []string{
					`{"sessionId":"S2","method":"Runtime.consoleAPICalled","params":{"timestamp":101,"type":"error","args":[{"type":"string","value":"other tab"}]}}`,
					`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":100,"type":"error","args":[{"type":"string","value":"before handback"}]}}`,
					`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":101,"type":"error","args":[{"type":"string","value":"clicked failed"}],"stackTrace":{"callFrames":[{"url":"https://app.test/app.js","lineNumber":4,"columnNumber":9}]}}}`,
					`{"sessionId":"S1","method":"Runtime.exceptionThrown","params":{"timestamp":102,"exceptionDetails":{"text":"Uncaught (in promise)","exception":{"type":"object","subtype":"error","description":"Error: timeout\n    at fetch (https://app.test/api.js:8:2)"},"stackTrace":{"callFrames":[{"url":"https://app.test/api.js","lineNumber":7,"columnNumber":1}]}}}}`,
				}
				for _, ev := range events {
					if err := conn.Write(r.Context(), websocket.MessageText, []byte(ev)); err != nil {
						return
					}
				}
				reply := fmt.Appendf(nil, `{"id":%d,"sessionId":%q,"result":{}}`, req.ID, req.SessionID)
				if err := conn.Write(r.Context(), websocket.MessageText, reply); err != nil {
					return
				}
			}
		}
	})
	sock := cdptest.Serve(t, mux)

	allow := WithConsole(NewAllowList("diag", "Target.attachToTarget"))
	c, err := Dial(context.Background(), sock, allow, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	tgt, err := c.Attach(context.Background(), "T1")
	if err != nil {
		t.Fatal(err)
	}
	got, err := tgt.ConsoleSummary(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	want := ConsoleCounts{
		Errors:     1,
		Rejections: 1,
		Events: []ConsoleEvent{
			{
				Timestamp: 101,
				Kind:      "error",
				Message:   "clicked failed",
				Frames:    []ConsoleFrame{{URL: "https://app.test/app.js", Line: 5, Column: 10}},
			},
			{
				Timestamp: 102,
				Kind:      "rejection",
				Message:   "Error: timeout",
				Frames:    []ConsoleFrame{{URL: "https://app.test/api.js", Line: 8, Column: 2}},
			},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got:\n%+v\nwant:\n%+v", got, want)
	}
}
