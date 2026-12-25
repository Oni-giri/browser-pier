package pagetools

import (
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Oni-giri/browser-pier/internal/cdp"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

func (f *debugFixture) timeline(in DiagnoseIn) string {
	f.t.Helper()
	out, err := f.tools.Diagnose(f.t.Context(), f.session(), f.whoA, in)
	if err != nil {
		f.t.Fatal(err)
	}
	if len(out) > maxDiagnosticBytes || !strings.HasPrefix(out, "<untrusted-content-") || !strings.Contains(out, `source="browser diagnose"`) || !utf8.ValidString(out) {
		f.t.Fatalf("invalid timeline envelope (%d bytes): %s", len(out), out)
	}
	return out
}

func (f *debugFixture) debugStep(action, label string) {
	f.t.Helper()
	in := DebugIn{Action: action}
	if label != "" {
		in.Label = &label
	}
	if _, err := f.tools.Debug(f.t.Context(), f.session(), f.whoA, in); err != nil {
		f.t.Fatal(err)
	}
}

func timelineCursor(t *testing.T, out string) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^next_after: ([a-z0-9]+-g\d+-e\d+)$`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no cursor: %s", out)
	}
	return m[1]
}

func TestDiagnoseTimelineObservationOrderAndReferences(t *testing.T) {
	f := newDebugFixture(t, true)
	f.debugStep("start", "")
	f.clock.Advance(10 * time.Millisecond)
	f.debugStep("mark", "Save")
	f.tools.noteDebugAction(f.sess.ID, f.whoA.TokenID, "T1", "start", "1 step (click)")
	// Runtime time is deliberately far in the future. Network uses monotonic
	// seconds. All events reach the store at the same local millisecond.
	for _, ev := range []string{
		`{"sessionId":"S1","method":"Page.navigatedWithinDocument","params":{"frameId":"F1","url":"https://app.example/edit?q=invisible"}}`,
		`{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"raw_id","frameId":"F2","timestamp":11,"initiator":{"type":"script","url":"invisible"},"request":{"method":"POST","url":"https://app.example/save?q=invisible","headers":{"x-trace":"invisible"},"postData":"invisible"}}}`,
		`{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"raw_id","response":{"status":422}}}`,
		`{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"raw_id","timestamp":11.125}}`,
		`{"sessionId":"S1","method":"Runtime.exceptionThrown","params":{"timestamp":1800000000000,"exceptionDetails":{"text":"Uncaught (in promise)","exception":{"type":"string","value":"save problem LatePrivate99"},"stackTrace":{"callFrames":[{"functionName":"submit","url":"https://app.example/site.js?q=invisible","lineNumber":3,"columnNumber":5}]}}}}`,
		`{"sessionId":"S1","method":"Page.windowOpen","params":{"url":"https://app.example/help#invisible"}}`,
		`{"sessionId":"OTHER","method":"Page.javascriptDialogOpening","params":{}}`,
		`{"sessionId":"S1","method":"Page.javascriptDialogOpening","params":{"frameId":"F1","message":"invisible","defaultPrompt":"invisible"}}`,
		`{"sessionId":"S1","method":"Page.javascriptDialogClosed","params":{"userInput":"invisible"}}`,
	} {
		if !f.wb.pushEvent(ev) {
			t.Fatal("failed to push event")
		}
	}
	waitUntil(t, "dialog closure", func() bool { return strings.Contains(f.timeline(DiagnoseIn{}), "dialog:closed") })
	if err := f.m.RegisterSecret(f.sess.ID, "LatePrivate99"); err != nil {
		t.Fatal(err)
	}
	out, err := f.tools.Diagnostic(t.Context(), f.session(), f.whoA, "diagnose")
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"mark Save", "action:start", "navigation:same_document frame=top", "network:completed frame=child request_id=", "console:rejection [page]", "popup:window_open", "dialog:blocking frame=top", "dialog:closed"} {
		if !strings.Contains(out, "-e"+string(rune('1'+i))+" +10ms "+want) {
			t.Fatalf("wrong sequence or clock for %q:\n%s", want, out)
		}
	}
	for _, want := range []string{"POST status 422 125ms initiator=script", "-g1-r1", "save problem <hidden>", "stack=submit (https://app.example/site.js:4:6)", "HTTP 422: 1", "console rejection: 1", "blocking dialog: 1", "Proximity does not imply cause"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	for _, bad := range []string{"invisible", "raw_id", "LatePrivate99", "caused by"} {
		if strings.Contains(out, bad) {
			t.Errorf("unexpected %q:\n%s", bad, out)
		}
	}
	f.debugStep("stop", "")
	filtered := f.timeline(DiagnoseIn{Kinds: []string{"console", "network"}, FailuresOnly: true})
	if !strings.Contains(filtered, "state: stopped") || strings.Contains(filtered, "dialog:") || strings.Contains(filtered, "mark Save") || !strings.Contains(filtered, "HTTP 422: 1") || !strings.Contains(filtered, "console:rejection") {
		t.Fatal(filtered)
	}
}

func TestDiagnoseTimelinePaginationLossAndIsolation(t *testing.T) {
	f := newDebugFixture(t, true)
	f.tools.SetDebugConfig(DebugConfig{MaxEvents: 3})
	f.debugStep("start", "")
	f.debugStep("mark", "first")
	f.debugStep("mark", "second")
	one := 1
	page := f.timeline(DiagnoseIn{Limit: &one})
	if !strings.Contains(page, "more: true") || !strings.Contains(page, "mark first") || strings.Contains(page, "mark second") {
		t.Fatal(page)
	}
	cursor := timelineCursor(t, page)
	f.debugStep("mark", "third")
	f.debugStep("mark", "fourth")
	f.debugStep("mark", "fifth")
	page = f.timeline(DiagnoseIn{After: cursor, Limit: &one})
	for _, want := range []string{"gap: 1 event IDs", "evicted=2", "mark third", "more: true"} {
		if !strings.Contains(page, want) {
			t.Fatalf("missing %q: %s", want, page)
		}
	}
	page = f.timeline(DiagnoseIn{After: timelineCursor(t, page)})
	if !strings.Contains(page, "mark fourth") || !strings.Contains(page, "mark fifth") || strings.Contains(page, "mark third") || !strings.Contains(page, "more: false") {
		t.Fatal(page)
	}
	assertStale := func(who Caller, id string) {
		t.Helper()
		if out, err := f.tools.Diagnose(t.Context(), f.session(), who, DiagnoseIn{After: id}); !isStatus(err, 409) || out != "" {
			t.Fatalf("cursor %s: %v %s", id, err, out)
		}
	}
	assertStale(f.whoB, cursor)
	f.debugStep("clear", "")
	assertStale(f.whoA, cursor)
	f.debugStep("mark", "prior activity")
	cursor = timelineCursor(t, f.timeline(DiagnoseIn{}))
	if err := f.m.TakeControl(f.sess.ID, sessions.AdminHolder); err != nil {
		t.Fatal(err)
	}
	if _, err := f.tools.Diagnose(t.Context(), f.session(), f.whoA, DiagnoseIn{}); !isStatus(err, 409) {
		t.Fatalf("under control: %v", err)
	}
	f.m.ReleaseControl(f.sess.ID)
	assertStale(f.whoA, cursor)
	page = f.timeline(DiagnoseIn{})
	if !strings.Contains(page, "state: intervened") || strings.Contains(page, "prior activity") {
		t.Fatal(page)
	}
}

func TestDiagnoseTimelineCoalescedWorkerAndByteBudget(t *testing.T) {
	f := newDebugFixture(t, true)
	f.debugStep("start", "")
	ds := f.tools.debug
	key := debugKey{sessionID: f.sess.ID, tokenID: f.whoA.TokenID}
	ds.mu.Lock()
	obs := debugStreamObserver{ds: ds, key: key, epoch: ds.records[key].epoch}
	ds.mu.Unlock()
	ev := cdp.DebugEvent{Kind: cdp.DebugEventConsole, Context: "worker", WorkerURL: "https://app.example/worker.js?private=1", SubKind: "error", Message: "repeated"}
	obs.OnDebugEvent(ev)
	cursor := timelineCursor(t, f.timeline(DiagnoseIn{}))
	f.clock.Advance(20 * time.Millisecond)
	obs.OnDebugEvent(ev)
	obs.OnDebugEvent(ev)
	obs.OnDebugEvent(cdp.DebugEvent{Kind: cdp.DebugEventConsole, SubKind: "info", Message: "unrelated"})
	page := f.timeline(DiagnoseIn{After: cursor})
	if !strings.Contains(page, "-e3 +20ms console:error [worker] https://app.example/worker.js repeated (x2)") || strings.Contains(page, "private") || !strings.Contains(page, "console error: 2") {
		t.Fatal(page)
	}
	console, err := f.tools.Console(t.Context(), f.session(), f.whoA, ConsoleIn{})
	if err != nil || !strings.Contains(page, "console_id="+cursor) || !strings.Contains(console, "\n"+cursor+" ") || !strings.Contains(console, "unrelated") {
		t.Fatalf("coalesced drilldown: %v\n%s\n%s", err, page, console)
	}
	cursor = timelineCursor(t, page)
	for i := 0; i < 45; i++ {
		f.debugStep("mark", strings.Repeat("桃", 100))
	}
	limit := 50
	got := 0
	for pages := 0; pages < 5; pages++ {
		page = f.timeline(DiagnoseIn{Limit: &limit, After: cursor})
		got += strings.Count(page, "ms mark ")
		cursor = timelineCursor(t, page)
		if strings.Contains(page, "more: false") {
			break
		}
	}
	if got != 45 {
		t.Fatalf("got %d of 45 events across byte-limited pages", got)
	}
}

func TestStoppedTimelinePreservesOpaqueOrigin(t *testing.T) {
	rec := &debugRecording{state: debugStopped, consoleCoverage: cdp.ConsoleCoverage{OpaqueTopOrigin: true}}
	if out := renderTimeline(rec, DiagnoseIn{}, 0, func(s string) string { return s }); !strings.Contains(out, "Console coverage incomplete") {
		t.Fatal(out)
	}
}
