package pagetools

import (
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/cdp"
)

func TestDebugRequestLateMetadataAndByteLimits(t *testing.T) {
	for _, limit := range []string{"recording", "global"} {
		t.Run(limit, func(t *testing.T) {
			ds := newDebugStore(nil, nil)
			key := debugKey{sessionID: "session", tokenID: "agent"}
			rec := &debugRecording{key: key, epoch: "abcd", gen: 1, state: debugActive, startedAt: time.Now(), expiresAt: time.Now().Add(time.Minute)}
			ds.records[key] = rec
			o := &debugStreamObserver{ds: ds, key: key, epoch: rec.epoch}
			event := cdp.DebugRequestEvent{Phase: cdp.DebugRequestStarted, HopSeq: 1, Method: "GET", URL: "https://example.test/first"}
			o.OnDebugRequest(event)
			if len(rec.requests) != 1 {
				t.Fatal("request did not start")
			}
			ds.clearRequestsLocked(rec)
			rec.gen++
			for _, phase := range []cdp.DebugRequestPhase{cdp.DebugRequestUpdated, cdp.DebugRequestCompleted, cdp.DebugRequestFailed, cdp.DebugRequestRedirect} {
				event.Phase = phase
				o.OnDebugRequest(event)
				if len(rec.requests) != 0 {
					t.Fatalf("late %s recreated cleared request", phase)
				}
			}
			event.HopSeq++
			event.Phase = cdp.DebugRequestStarted
			o.OnDebugRequest(event)
			if len(rec.requests) != 1 {
				t.Fatal("second request did not start")
			}
			if limit == "global" {
				ds.cfg.GlobalRequestBytes = ds.totalReqBytes
			} else {
				ds.cfg.MaxRequestBytes = rec.reqBytes
			}
			event.Phase = cdp.DebugRequestCompleted
			event.Status = 422
			event.MIMEType = "application/json"
			event.Protocol = "http/1.1"
			o.OnDebugRequest(event)
			if rec.reqBytes > ds.cfg.MaxRequestBytes || ds.totalReqBytes > ds.cfg.GlobalRequestBytes || rec.reqEvicted != 1 {
				t.Fatalf("metadata growth exceeded %s cap or missing eviction: bytes=%d global=%d evicted=%d", limit, rec.reqBytes, ds.totalReqBytes, rec.reqEvicted)
			}
		})
	}
}
