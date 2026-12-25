package pagetools

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

func TestConsoleInputValidationDisabledAndVisual(t *testing.T) {
	f := newDebugFixture(t, true)
	ctx := context.Background()

	zero, tooBig := 0, maxConsoleCaptureLimit+1
	tooManyLevels := make([]string, maxConsoleFilterLevels+1)
	for i := range tooManyLevels {
		tooManyLevels[i] = "log"
	}
	cases := []ConsoleIn{
		{Levels: []string{"bogus"}},
		{Levels: []string{""}},
		{Levels: tooManyLevels},
		{Text: "   "},
		{Text: "bad\ntext"},
		{Text: string([]byte{0xff, 0xfe})},
		{Text: strings.Repeat("a", maxConsoleFilterTextRunes+1)},
		{Context: "iframe"},
		{After: "not-a-valid-id"},
		{Limit: &zero},
		{Limit: &tooBig},
	}
	for i, tc := range cases {
		if _, err := f.tools.Console(ctx, f.session(), f.whoA, tc); !isStatus(err, http.StatusBadRequest) {
			t.Errorf("case %d (%+v): got %v, want 400", i, tc, err)
		}
	}
	_, dials, _, _ := f.wb.stats()
	if dials != 0 {
		t.Fatalf("invalid console inputs dialed browser %d times", dials)
	}

	// Disabled DevTools refuses with 403 and sends no commands.
	fDis := newDebugFixture(t, false)
	if _, err := fDis.tools.Console(ctx, fDis.session(), fDis.whoA, ConsoleIn{}); !isStatus(err, http.StatusForbidden) {
		t.Fatalf("disabled devtools console: got %v, want 403", err)
	}
	_, dials, _, methods := fDis.wb.stats()
	if dials != 0 || len(methods) != 0 {
		t.Fatalf("disabled profile touched browser: dials=%d methods=%v", dials, methods)
	}

	// Visual mode refuses with 409 even on DevTools-enabled profile.
	vis, _, err := f.m.Start(ctx, "shot", profiles.ModeVisual)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.tools.Console(ctx, vis, f.whoA, ConsoleIn{}); !isStatus(err, http.StatusConflict) {
		t.Fatalf("visual mode console: got %v, want 409", err)
	}
	_, dials, _, methods = f.wb.stats()
	if dials != 0 || len(methods) != 0 {
		t.Fatalf("visual session touched browser: dials=%d methods=%v", dials, methods)
	}
}

func TestConsoleCaptureLevelsRepeatsFiltersPreviewsStacksUnicodeAndSecrets(t *testing.T) {
	f := newDebugFixture(t, true)
	ctx := context.Background()

	const vaultSecret = "SuperVaultSecret77"
	if err := f.m.RegisterSecret(f.sess.ID, vaultSecret); err != nil {
		t.Fatal(err)
	}

	hook := &testRecordHook{}
	unsub := f.tools.AddDebugHook(hook)
	defer unsub()

	if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "start"}); err != nil {
		t.Fatal(err)
	}
	baseMS := f.clock.Now().UnixMilli()

	// Pre-start replay timestamp (<= baseMS) must be dropped.
	f.wb.pushEvent(fmt.Sprintf(`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":%d,"type":"error","args":[{"type":"string","value":"pre-start history leak"}]}}`, baseMS-500))

	// All levels + repeated messages + cyclic/getter/secret preview + Unicode + deeper stack + rejection.
	f.clock.Advance(100 * time.Millisecond)
	f.wb.pushEvent(fmt.Sprintf(`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":%d,"type":"log","args":[{"type":"string","value":"boot step"}]}}`, baseMS+100))
	f.wb.pushEvent(fmt.Sprintf(`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":%d,"type":"log","args":[{"type":"string","value":"boot step"}]}}`, baseMS+120))
	f.wb.pushEvent(fmt.Sprintf(`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":%d,"type":"info","args":[{"type":"string","value":"ready 漢字 🚀 %s"}]}}`, baseMS+150, strings.Repeat("🚀", 260)))
	f.wb.pushEvent(fmt.Sprintf(`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":%d,"type":"debug","args":[{"type":"object","className":"Object","objectId":"obj-1","preview":{"type":"object","properties":[{"name":"self","type":"object","value":"Object"},{"name":"throwingGetter","type":"accessor","value":"never"},{"name":"password","type":"string","value":"hunter2"},{"name":"token","type":"string","value":"tok123"},{"name":"nested","type":"object","valuePreview":{"type":"object","properties":[{"name":"ok","type":"boolean","value":"true"},{"name":"secret","type":"string","value":"`+vaultSecret+`"}]}}]}}]}}`, baseMS+200))
	// Secret straddling clip boundary + split across two args + bearer token.
	straddle := strings.Repeat("m", maxCaptureConsoleArgRunes-5) + vaultSecret + "tail"
	f.wb.pushEvent(fmt.Sprintf(`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":%d,"type":"warning","args":[{"type":"string","value":%q}]}}`, baseMS+250, straddle))
	f.wb.pushEvent(fmt.Sprintf(`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":%d,"type":"warning","args":[{"type":"string","value":"Authorization:"},{"type":"string","value":"Bearer eyJhbGciOiJIUzI1NiJ9.aaa.bbb"}]}}`, baseMS+260))

	// Deeper stack (12 frames -> 10 kept, 2 omitted, 1-based line:col, plus one malformed negative frame).
	var framesJSON []string
	framesJSON = append(framesJSON, `{"functionName":"bad","url":"https://app.example/bad.js","lineNumber":-1,"columnNumber":0}`)
	for i := range 12 {
		framesJSON = append(framesJSON, fmt.Sprintf(`{"functionName":"fn%d","url":"https://app.example/app.js?token=leak","lineNumber":%d,"columnNumber":%d}`, i+1, i, i*2))
	}
	f.wb.pushEvent(fmt.Sprintf(`{"sessionId":"S1","method":"Runtime.exceptionThrown","params":{"timestamp":%d,"exceptionDetails":{"text":"Uncaught (in promise) Error","exception":{"type":"object","subtype":"error","description":"Error: async reject"},"stackTrace":{"callFrames":[%s]}}}}`, baseMS+300, strings.Join(framesJSON, ",")))

	// Unrelated target session must be ignored.
	f.wb.pushEvent(fmt.Sprintf(`{"sessionId":"S_UNRELATED","method":"Runtime.consoleAPICalled","params":{"timestamp":%d,"type":"error","args":[{"type":"string","value":"unrelated tab error"}]}}`, baseMS+310))

	// Dedicated worker auto-attached to S1 + worker error.
	f.wb.pushEvent(`{"sessionId":"S1","method":"Target.attachedToTarget","params":{"sessionId":"W1","targetInfo":{"targetId":"WT1","type":"worker","url":"https://app.example/worker.js?key=secret"}}}`)
	// Wait briefly for workerLoop to enable W1, then emit worker error.
	waitUntil(t, "worker W1 enabled", func() bool {
		_, _, _, methods := f.wb.stats()
		return len(methods) > 0 && strings.Count(strings.Join(methods, ","), "Runtime.enable") >= 2
	})
	f.wb.pushEvent(fmt.Sprintf(`{"sessionId":"W1","method":"Runtime.exceptionThrown","params":{"timestamp":%d,"exceptionDetails":{"text":"Uncaught","exception":{"type":"object","subtype":"error","description":"TypeError: worker exploded"}}}}`, baseMS+400))

	// Intervening mark + another identical boot step to test query-time coalescing across non-console events.
	lbl := "midpoint"
	if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "mark", Label: &lbl}); err != nil {
		t.Fatal(err)
	}
	f.wb.pushEvent(fmt.Sprintf(`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":%d,"type":"error","args":[{"type":"string","value":"repeat err"}]}}`, baseMS+500))
	f.wb.pushEvent(`{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"r1","timestamp":1.0,"request":{"method":"GET","url":"https://app.example/ping"}}}`)
	f.wb.pushEvent(`{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"r1","timestamp":1.01,"response":{"url":"https://app.example/ping","status":200}}}`)
	f.wb.pushEvent(`{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"r1","timestamp":1.02}}`)
	f.wb.pushEvent(fmt.Sprintf(`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":%d,"type":"error","args":[{"type":"string","value":"repeat err"}]}}`, baseMS+550))

	waitUntil(t, "all console + worker events ingested", func() bool {
		out, err := f.tools.Console(ctx, f.session(), f.whoA, ConsoleIn{})
		return err == nil && strings.Contains(out, "worker exploded") && strings.Contains(out, "repeat err (x2")
	})

	full, err := f.tools.Console(ctx, f.session(), f.whoA, ConsoleIn{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(full, "<untrusted-content-") {
		t.Fatalf("console output not fenced:\n%s", full)
	}
	if !utf8.ValidString(full) {
		t.Fatalf("console output contains invalid UTF-8")
	}

	for _, want := range []string{
		"source: debug recording ",
		"log=2 info=1 debug=1 warning=2 error=2 exception=1 rejection=1",
		"contexts: page=9 worker=1 service_worker=0",
		"coverage: incomplete (",
		"preview_truncated",
		"stack_truncated",
		"malformed_frames=",
		"[page] log boot step (x2, last +120ms)",
		"ready 漢字 🚀",
		"self: Object",
		"throwingGetter: [getter]",
		"password: [redacted]",
		"token: [redacted]",
		"nested: {ok: true, secret: [redacted]}",
		"[message withheld]",
		"[page] rejection Error: async reject",
		"fn1 (https://app.example/app.js:1:1)",
		"fn2 (https://app.example/app.js:2:3)",
		"(+3 more frames)",
		"[worker https://app.example/worker.js] exception TypeError: worker exploded",
		"[page] error repeat err (x2, last +550ms)",
	} {
		if !strings.Contains(full, want) {
			t.Errorf("full console output missing %q:\n%s", want, full)
		}
	}
	for _, forbidden := range []string{
		"pre-start history leak",
		"unrelated tab error",
		vaultSecret,
		vaultSecret[:8],
		"hunter2",
		"tok123",
		"eyJhbGci",
		"token=leak",
		"key=secret",
		"obj-1",
	} {
		if strings.Contains(full, forbidden) {
			t.Errorf("console output leaked %q:\n%s", forbidden, full)
		}
	}

	// Level filter: warn (alias for warning) + rejection only.
	filteredLvl, err := f.tools.Console(ctx, f.session(), f.whoA, ConsoleIn{Levels: []string{"warn", "rejection"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(filteredLvl, "rejection Error: async reject") || strings.Contains(filteredLvl, "boot step") || strings.Contains(filteredLvl, "worker exploded") {
		t.Fatalf("level filter failed:\n%s", filteredLvl)
	}

	// Context filter: worker only.
	filteredCtx, err := f.tools.Console(ctx, f.session(), f.whoA, ConsoleIn{Context: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(filteredCtx, "worker exploded") || strings.Contains(filteredCtx, "boot step") {
		t.Fatalf("context=worker filter failed:\n%s", filteredCtx)
	}

	// Text filter must match sanitized output, and MUST NOT act as an oracle for redacted/scrubbed secrets.
	matchText, err := f.tools.Console(ctx, f.session(), f.whoA, ConsoleIn{Text: "EXPLODED"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(matchText, "worker exploded") || strings.Contains(matchText, "boot step") {
		t.Fatalf("text filter did not match case-insensitively:\n%s", matchText)
	}
	for _, secretProbe := range []string{vaultSecret, "hunter2", "tok123", "eyJhbGci"} {
		probeOut, err := f.tools.Console(ctx, f.session(), f.whoA, ConsoleIn{Text: secretProbe})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(probeOut, "(no matching console events)") || !strings.Contains(probeOut, "matched=0") {
			t.Fatalf("text filter acted as oracle for secret %q:\n%s", secretProbe, probeOut)
		}
	}

	// Cursor `after` + coalesced repeat detection (LastSeq).
	lastIDRE := regexp.MustCompile(`last_event_id: ([a-z][a-z0-9]{3}-g\d+-e\d+)`)
	m := lastIDRE.FindStringSubmatch(full)
	if len(m) < 2 {
		t.Fatalf("missing last_event_id in:\n%s", full)
	}
	cursor := m[1]
	afterEmpty, err := f.tools.Console(ctx, f.session(), f.whoA, ConsoleIn{After: cursor})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(afterEmpty, "(no matching console events)") {
		t.Fatalf("expected no events after cursor %s:\n%s", cursor, afterEmpty)
	}
	// Emit a 3rd repeat of "repeat err" -> coalesces at ingestion, bumps LastSeq, visible via `after: cursor`.
	f.wb.pushEvent(fmt.Sprintf(`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":%d,"type":"error","args":[{"type":"string","value":"repeat err"}]}}`, baseMS+600))
	waitUntil(t, "coalesced repeat visible after cursor", func() bool {
		out, err := f.tools.Console(ctx, f.session(), f.whoA, ConsoleIn{After: cursor})
		return err == nil && strings.Contains(out, "repeat err (x2")
	})

	// Exact memory accounting invariant holds with coalesced records & new fields.
	f.tools.debug.mu.Lock()
	rec := f.tools.debug.records[debugKey{sessionID: f.sess.ID, tokenID: f.whoA.TokenID}]
	sum := 0
	for _, ev := range rec.events {
		sum += recordSize(ev)
	}
	if rec.bytes != sum || f.tools.debug.totalBytes != rec.bytes {
		t.Fatalf("byte accounting drift: rec.bytes=%d sum=%d totalBytes=%d", rec.bytes, sum, f.tools.debug.totalBytes)
	}
	f.tools.debug.mu.Unlock()

	// Cross-agent isolation: Agent B cannot read Agent A's capture recording via cursor.
	if _, err := f.tools.Console(ctx, f.session(), f.whoB, ConsoleIn{After: cursor}); !isStatus(err, http.StatusConflict) {
		t.Fatalf("agent B using agent A cursor: got %v, want 409", err)
	}

	// Stop preserves retained console history and coverage snapshot until TTL expiry.
	if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "stop"}); err != nil {
		t.Fatal(err)
	}
	afterStop, err := f.tools.Console(ctx, f.session(), f.whoA, ConsoleIn{Context: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(afterStop, "state: stopped") || !strings.Contains(afterStop, "worker exploded") {
		t.Fatalf("retained console after stop:\n%s", afterStop)
	}
}

func TestConsoleCaptureHandoffPurgeAndNoPostHandoffData(t *testing.T) {
	f := newDebugFixture(t, true)
	ctx := context.Background()

	if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "start"}); err != nil {
		t.Fatal(err)
	}
	baseMS := f.clock.Now().UnixMilli()
	f.wb.pushEvent(fmt.Sprintf(`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":%d,"type":"log","args":[{"type":"string","value":"before handoff secret-ish log"}]}}`, baseMS+100))
	waitUntil(t, "pre-handoff log captured", func() bool {
		out, err := f.tools.Console(ctx, f.session(), f.whoA, ConsoleIn{})
		return err == nil && strings.Contains(out, "before handoff")
	})

	full, _ := f.tools.Console(ctx, f.session(), f.whoA, ConsoleIn{})
	preID := regexp.MustCompile(`last_event_id: ([a-z][a-z0-9]{3}-g\d+-e\d+)`).FindStringSubmatch(full)[1]

	// Human opens handoff -> recording purged and CDP detached immediately.
	epoch, err := f.m.OpenHelp(f.sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "debug conn closed on handoff", func() bool {
		open, _, _, _ := f.wb.stats()
		return open == 0
	})
	// Console refused while human controls browser.
	if _, err := f.tools.Console(ctx, f.session(), f.whoA, ConsoleIn{}); !isStatus(err, http.StatusConflict) {
		t.Fatalf("console during handoff: got %v, want 409", err)
	}

	// End handoff: no auto-resume, zero pre/post-handoff data, zero new dials.
	_, dialsBefore, _, _ := f.wb.stats()
	done, err := f.m.EndHandoff(f.sess.ID, epoch)
	if err != nil {
		t.Fatal(err)
	}
	if done != nil {
		<-done
	}
	f.wb.pushEvent(fmt.Sprintf(`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"timestamp":%d,"type":"error","args":[{"type":"string","value":"post handoff leak"}]}}`, baseMS+900))

	out, err := f.tools.Console(ctx, f.session(), f.whoA, ConsoleIn{})
	if err != nil {
		t.Fatal(err)
	}
	_, dialsAfter, _, _ := f.wb.stats()
	if dialsAfter != dialsBefore {
		t.Fatalf("console dialed browser while intervened: before=%d after=%d", dialsBefore, dialsAfter)
	}
	if !strings.Contains(out, "state: intervened") || !strings.Contains(out, "human_takeover_purged") || strings.Contains(out, "before handoff") || strings.Contains(out, "post handoff leak") {
		t.Fatalf("intervened console leaked or wrong state:\n%s", out)
	}
	if _, err := f.tools.Console(ctx, f.session(), f.whoA, ConsoleIn{After: preID}); !isStatus(err, http.StatusConflict) {
		t.Fatalf("pre-handoff cursor after takeover: got %v, want 409", err)
	}

	// Verify TakeControl also purges cleanly.
	if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "start"}); err != nil {
		t.Fatal(err)
	}
	if err := f.m.TakeControl(f.sess.ID, sessions.AdminHolder); err != nil {
		t.Fatal(err)
	}
	f.m.ReleaseControl(f.sess.ID)
	out2, err := f.tools.Console(ctx, f.session(), f.whoA, ConsoleIn{})
	if err != nil || !strings.Contains(out2, "state: intervened") {
		t.Fatalf("after TakeControl: err=%v out=%s", err, out2)
	}
}

func TestConsoleFallbackPreservedWithoutRecording(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.fb.addTab("https://app.example/dashboard", loginPage(), true)

	p, err := f.m.Profiles().Get(ctx, "web")
	if err != nil {
		t.Fatal(err)
	}
	p.DevTools = true
	if _, err := f.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}

	origin := float64(time.Now().Add(time.Second).UnixMilli())
	f.fb.eval = func(_ *ftab, expr string) (any, error) {
		if expr == "({origin:performance.timeOrigin})" {
			return map[string]any{"origin": origin}, nil
		}
		return map[string]any{}, nil
	}
	f.fb.intercept = func(_ *ftab, m cdptest.Message) (any, bool, error) {
		if m.Method == "Runtime.enable" {
			return map[string]any{}, true, nil
		}
		return nil, false, nil
	}

	// Empty ConsoleIn uses legacy fallback format.
	out, err := f.tools.Console(ctx, f.session(), f.who, ConsoleIn{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "<untrusted-content-") || !strings.Contains(out, "Retained tab events only.") || !strings.Contains(out, "warnings: 0") {
		t.Fatalf("fallback output changed unexpectedly:\n%s", out)
	}

	// Context=worker in fallback mode explicitly reports incomplete coverage.
	workerOut, err := f.tools.Console(ctx, f.session(), f.who, ConsoleIn{Context: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(workerOut, "fallback_no_workers") {
		t.Fatalf("fallback worker filter did not report missing worker coverage:\n%s", workerOut)
	}

	// Passing `after` without any recording returns 409 stale.
	if _, err := f.tools.Console(ctx, f.session(), f.who, ConsoleIn{After: "abcd-g1-e1"}); !isStatus(err, http.StatusConflict) {
		t.Fatalf("after without recording: got %v, want 409", err)
	}

	// Verify Diagnostic(..., "console") delegates cleanly to Console.
	diagOut, err := f.tools.Diagnostic(ctx, f.session(), f.who, "console")
	if err != nil || !strings.Contains(diagOut, "Retained tab events only.") {
		t.Fatalf("Diagnostic(console): err=%v out=%s", err, diagOut)
	}
}

func TestConsolePreservesDiagnosticContext(t *testing.T) {
	for in, want := range map[string]string{
		"retry?": "retry?", "attempt # 2": "attempt # 2",
		"failed https://example.test/secret?token=hidden#detail status code: 404": "failed [URL withheld] status code: 404",
		"/path?secret": "[message withheld]", "url #private": "[message withheld]",
		"failed https://example.test/x password=secret": "[message withheld]",
	} {
		if got, _ := sanitizeConsoleText(in, func(s string) string { return s }, 400); got != want {
			t.Errorf("%q => %q, want %q", in, got, want)
		}
	}
}
