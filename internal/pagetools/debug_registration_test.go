package pagetools

import (
	"net/http"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/cdp"
)

func TestDebugDetachedAfterSetupBeforeRegistration(t *testing.T) {
	f := newDebugFixture(t, true)
	ctx := t.Context()
	ds := f.tools.debug
	key := debugKey{sessionID: f.session().ID, tokenID: f.whoA.TokenID}
	rec := &debugRecording{key: key, epoch: newDebugEpoch(), expiresAt: f.clock.Now().Add(time.Minute)}
	conn, err := cdp.Dial(ctx, f.m.Layout().ControlSocket("web"), debugConnAllowList, cdp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { closeDebugConnection(rec.stream, rec.tgt, conn) }()
	rec.tgt, err = conn.Attach(ctx, "T1")
	if err != nil {
		t.Fatal(err)
	}
	rec.stream, err = rec.tgt.StartDebugStream(ctx, cdp.DebugStreamOptions{Observer: &debugStreamObserver{ds: ds, key: key, epoch: rec.epoch}})
	if err != nil {
		t.Fatal(err)
	}
	if !f.wb.pushEvent(`{"method":"Target.detachedFromTarget","params":{"sessionId":"S1"}}`) {
		t.Fatal("failed to detach")
	}
	// The CDP reader processes the close notification before this reply.
	if err := conn.Call(ctx, "", "Target.getTargets", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := ds.registerRecording(rec); !isStatus(err, http.StatusConflict) {
		t.Fatalf("registration after detach: %v", err)
	}
	ds.mu.Lock()
	records, active := len(ds.records), len(ds.sessionActive)
	ds.mu.Unlock()
	if records != 0 || active != 0 {
		t.Fatalf("after detach: %d records, %d active", records, active)
	}
	if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "start"}); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
}
