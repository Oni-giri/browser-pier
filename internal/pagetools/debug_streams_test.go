package pagetools

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestDebugStreamsPolicyLifecycleAndClear(t *testing.T) {
	f := newReqDebugFixture(t, true, []string{"https://trusted.example"})
	ctx := t.Context()
	if err := f.m.RegisterSecret(f.sess.ID, "vault-value"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.tools.Debug(ctx, f.sess, f.whoA, DebugIn{Action: "start"}); err != nil {
		t.Fatal(err)
	}
	push := func(method, id, fields string) {
		f.fb.push(t, fmt.Sprintf(`{"sessionId":"S1","method":"Network.%s","params":{"requestId":%q,"timestamp":1.5%s}}`, method, id, fields))
	}
	ws := func(id, raw string, status int) {
		push("webSocketCreated", id, fmt.Sprintf(`,"url":%q`, raw))
		push("webSocketHandshakeResponseReceived", id, fmt.Sprintf(`,"response":{"status":%d}`, status))
		push("webSocketFrameSent", id, `,"response":{"opcode":1,"payloadData":"{\"token\":\"secret-field\",\"result\":\"outgoing\"}"}`)
		push("webSocketFrameReceived", id, `,"response":{"opcode":1,"payloadData":"incoming vault-value"}`)
	}
	ws("a", "wss://trusted.example:443/a?secret=private-query", 101)
	push("webSocketFrameReceived", "a", `,"response":{"opcode":2,"payloadData":"U0VDUkVU"}`)
	push("webSocketFrameReceived", "a", `,"response":{"opcode":1,"payloadData":"{\"token\":\"bad-json\""}`)
	push("webSocketFrameReceived", "a", `,"response":{"opcode":1,"payloadData":"null\u0000binary-hidden"}`)
	push("webSocketFrameReceived", "a", `,"response":{"opcode":1,"payloadData":"`+strings.Repeat("x", 4097)+`"}`)
	push("webSocketFrameReceived", "a", `,"response":{"opcode":1}`)
	push("webSocketFrameReceived", "a", `,"response":{"opcode":1,"payloadData":"`+strings.Repeat("x", 65536)+`"}`)
	push("webSocketClosed", "a", "")
	push("webSocketFrameReceived", "a", `,"response":{"opcode":1,"payloadData":"after-close"}`)
	ws("h2", "wss://trusted.example/h2", 200)
	ws("b", "ws://trusted.example/b", 200)
	ws("c", "wss://trusted.example/c", 302)
	push("webSocketFrameError", "c", `,"errorMessage":"private-failure"`)
	ws("d", "wss://user@trusted.example/d", 101)
	sse := func(id, url string) {
		push("requestWillBeSent", id, `,"type":"EventSource","request":{"method":"GET","url":"`+url+`","headers":{"Last-Event-ID":"private-retry"}}`)
	}
	message := func(id string) {
		push("responseReceived", id, `,"type":"EventSource","response":{"status":200,"url":"https://trusted.example/events","mimeType":"text/event-stream"}`)
		push("eventSourceMessageReceived", id, `,"data":"one","eventName":"update","eventId":"private-id"`)
		push("eventSourceMessageReceived", id, `,"data":"{\"status\":\"two\",\"secret\":\"private-sse\"}","eventName":"change","eventId":"private-id"`)
		push("loadingFinished", id, "")
	}
	sse("s1", "https://trusted.example/events")
	message("s1")
	sse("s2", "https://other.example/intermediate")
	push("requestWillBeSent", "s2", `,"type":"EventSource","redirectResponse":{"url":"https://other.example/intermediate","status":302},"request":{"method":"GET","url":"https://trusted.example/events"}`)
	message("s2")
	push("requestWillBeSent", "s3", `,"type":"EventSource","redirectResponse":{"url":"https://other.example/missed","status":302},"request":{"method":"GET","url":"https://trusted.example/events"}`)
	message("s3")
	network := func(kind string) string {
		t.Helper()
		out, err := f.tools.Network(ctx, f.sess, f.whoA, NetworkIn{ResourceType: kind})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	detail := func(id string) string {
		t.Helper()
		out, err := f.tools.Request(ctx, f.sess, f.whoA, RequestIn{RequestID: id})
		if err != nil || !strings.HasPrefix(out, "<untrusted-content-") {
			t.Fatalf("request %s: %v", id, err)
		}
		for _, bad := range []string{"secret-field", "vault-value", "private-query", "binary-hidden", "U0VDUkVU", "bad-json", "after-close", "private-failure", "private-retry", "private-id", "private-sse"} {
			if strings.Contains(out, bad) {
				t.Fatalf("fixture marker %q or late frame in %s", bad, id)
			}
		}
		return out
	}
	waitUntil(t, "three terminated EventSource responses", func() bool { return strings.Count(network("sse"), "stream=closed sent=0 received=2") == 3 })
	list := network("websocket")
	ids := extractRequestIDs(list)
	if len(ids) != 5 || !strings.Contains(list, "oversized=1 malformed=1") || strings.Contains(list, "outgoing") || strings.Contains(list, "private-query") {
		t.Fatal(list)
	}
	allowed := detail(ids[0])
	for _, want := range []string{"wss://trusted.example/a", "stream=closed sent=1 received=5", "#1 +0ms open", "#2 +0ms sent", "outgoing", "#3 +0ms received", "incoming", "(binary)", "(failed)", "(oversized)", "#8 +0ms close"} {
		if !strings.Contains(allowed, want) {
			t.Fatalf("missing %s: %s", want, allowed)
		}
	}
	if out := detail(ids[1]); !strings.Contains(out, "incoming") || !strings.Contains(out, "outgoing") {
		t.Fatal(out)
	}
	for i, id := range ids[2:] {
		out := detail(id)
		if strings.Contains(out, "outgoing") || strings.Contains(out, "incoming") {
			t.Fatal(out)
		}
		if i == 1 && !strings.Contains(out, "ms error") {
			t.Fatal(out)
		}
	}
	ss := extractRequestIDs(network("eventsource"))
	if len(ss) != 4 {
		t.Fatal(ss)
	}
	if out := detail(ss[0]); !strings.Contains(out, "event=update one") || !strings.Contains(out, `"status":"two"`) || !strings.Contains(out, "ms close") {
		t.Fatal(out)
	}
	for _, id := range ss[2:] {
		if out := detail(id); !strings.Contains(out, "(disallowed)") || strings.Contains(out, "event=update") || strings.Contains(out, "two") {
			t.Fatal(out)
		}
	}
	if calls := f.fb.fetchedRespIDs(); len(calls) != 0 {
		t.Fatalf("raw EventSource body fetch: %v", calls)
	}
	p, err := f.m.Profiles().Get(ctx, f.sess.Profile)
	if err != nil {
		t.Fatal(err)
	}
	p.DevToolsOrigins = ""
	if _, err = f.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{ids[0], ss[0]} {
		if out := detail(id); !strings.Contains(out, "(disallowed)") || strings.Contains(out, "outgoing") || strings.Contains(out, "event=update") {
			t.Fatal(out)
		}
	}
	if _, err = f.tools.Debug(ctx, f.sess, f.whoA, DebugIn{Action: "clear"}); err != nil {
		t.Fatal(err)
	}
	push("webSocketFrameReceived", "b", `,"response":{"opcode":1,"payloadData":"late"}`)
	push("webSocketClosed", "b", "")
	ws("new", "wss://trusted.example/new", 101)
	waitUntil(t, "next generation", func() bool { return strings.Contains(network("websocket"), "-g2-") })
	if out := network("websocket"); len(extractRequestIDs(out)) != 1 {
		t.Fatal(out)
	}
	for _, id := range append(ids, ss...) {
		if _, err = f.tools.Request(ctx, f.sess, f.whoA, RequestIn{RequestID: id}); !isStatus(err, http.StatusConflict) {
			t.Fatalf("stale %s: %v", id, err)
		}
	}
}

func TestDebugStreamsFloodAndAccounting(t *testing.T) {
	for _, capName := range []string{"recording", "global"} {
		t.Run(capName, func(t *testing.T) {
			f := newReqDebugFixture(t, true, []string{"http://trusted.example"})
			cfg := DebugConfig{RateBurst: 60, RatePerSec: 1}
			const limit = 5000
			if capName == "recording" {
				cfg.MaxRequestBytes = limit
			} else {
				cfg.GlobalRequestBytes = limit
			}
			f.tools.SetDebugConfig(cfg)
			ctx := t.Context()
			if _, err := f.tools.Debug(ctx, f.sess, f.whoA, DebugIn{Action: "start"}); err != nil {
				t.Fatal(err)
			}
			f.fb.push(t, `{"sessionId":"S1","method":"Network.webSocketCreated","params":{"requestId":"x","url":"ws://trusted.example/ws"}}`)
			f.fb.push(t, `{"sessionId":"S1","method":"Network.webSocketHandshakeResponseReceived","params":{"requestId":"x","response":{"status":101}}}`)
			for i := range 100 {
				f.fb.push(t, fmt.Sprintf(`{"sessionId":"S1","method":"Network.webSocketFrameReceived","params":{"requestId":"x","response":{"opcode":1,"payloadData":"item-%d %s"}}}`, i, strings.Repeat("word ", 80)))
			}
			f.fb.push(t, `{"sessionId":"S1","method":"Network.webSocketClosed","params":{"requestId":"x"}}`)
			ds := f.tools.debug
			waitUntil(t, "flood drained", func() bool {
				ds.mu.Lock()
				defer ds.mu.Unlock()
				rec := ds.records[debugKey{sessionID: f.sess.ID, tokenID: f.whoA.TokenID}]
				if len(rec.requests) == 0 {
					return false
				}
				r := rec.requests[0]
				s := r.stream
				if s.state != "closed" {
					return false
				}
				if ds.totalReqBytes != requestRecordSize(r) || rec.reqBytes != ds.totalReqBytes || ds.totalReqBytes > limit || s.count > streamEventLimit || s.textBytes > streamTextBudget || s.lost+int64(s.count) != 102 || rec.drops.Backpressure != 40 {
					t.Fatalf("stream budget or losses: global=%d rec=%d computed=%d count=%d lost=%d drops=%+v", ds.totalReqBytes, rec.reqBytes, requestRecordSize(r), s.count, s.lost, rec.drops)
				}
				if s.entries[s.count-1].kind != "close" || !strings.Contains(s.entries[s.count-2].text, "item-59") {
					t.Fatal("missing newest retained frame or close")
				}
				return true
			})
			if _, err := f.tools.Debug(ctx, f.sess, f.whoA, DebugIn{Action: "clear"}); err != nil {
				t.Fatal(err)
			}
			ds.mu.Lock()
			defer ds.mu.Unlock()
			if ds.totalReqBytes != 0 {
				t.Fatal("stream bytes survived clear")
			}
		})
	}
}
