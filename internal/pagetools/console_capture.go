package pagetools

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Oni-giri/browser-pier/internal/cdp"
	"github.com/Oni-giri/browser-pier/internal/debugsanitize"
	"github.com/Oni-giri/browser-pier/internal/fence"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

const (
	defaultConsoleCaptureLimit   = 50
	maxConsoleCaptureLimit       = 100
	maxConsoleFilterLevels       = 16
	maxConsoleFilterTextRunes    = 200
	maxCaptureConsoleFrames      = 10
	maxCaptureConsoleArgRunes    = 240
	maxCaptureConsoleMsgRunes    = 400
	maxCaptureConsoleMsgBytes    = 1024
	maxCaptureConsoleKeyRunes    = 64
	maxCaptureConsoleValRunes    = 120
	maxCaptureConsoleFuncRunes   = 64
	maxCaptureConsolePreviewDep  = 3
	maxCaptureConsoleOutputBytes = 8000
	consoleTimestampFormat       = "2006-01-02T15:04:05.000Z"
)

// ConsoleIn is the input for browser_console / POST /api/sessions/{id}/console.
type ConsoleIn struct {
	// Levels filters by level: log, info, debug, warn (or warning), error
	// (includes assert), assert, exception, rejection. Empty returns all.
	Levels []string `json:"levels,omitempty"`
	// Text is a case-insensitive substring filter applied against sanitized
	// console text only (never raw secrets).
	Text string `json:"text,omitempty"`
	// Context filters by execution context: all (default), page, worker, or
	// service_worker.
	Context string `json:"context,omitempty"`
	// After is a generation-scoped event ID cursor (valid with a debug
	// recording).
	After string `json:"after,omitempty"`
	// Limit caps how many console entries are returned (default 50 during
	// capture, 20 in fallback; max 100).
	Limit *int `json:"limit,omitempty"`
}

func (in ConsoleIn) isEmpty() bool {
	return len(in.Levels) == 0 && in.Text == "" && (in.Context == "" || in.Context == "all") && in.After == "" && in.Limit == nil
}

func (in ConsoleIn) validate() error {
	if len(in.Levels) > maxConsoleFilterLevels {
		return &Error{Status: http.StatusBadRequest, Msg: fmt.Sprintf("levels: at most %d entries", maxConsoleFilterLevels)}
	}
	for _, raw := range in.Levels {
		if _, ok := normalizeConsoleLevelFilter(raw); !ok {
			return &Error{Status: http.StatusBadRequest, Msg: "levels: want log, info, debug, warn, warning, error, assert, exception or rejection"}
		}
	}
	if in.Text != "" {
		if !utf8.ValidString(in.Text) {
			return &Error{Status: http.StatusBadRequest, Msg: "text: must be valid UTF-8"}
		}
		for _, r := range in.Text {
			if r < 0x20 || r == 0x7f {
				return &Error{Status: http.StatusBadRequest, Msg: "text: control characters are not allowed"}
			}
		}
		trimmed := strings.TrimSpace(in.Text)
		if trimmed == "" || utf8.RuneCountInString(trimmed) > maxConsoleFilterTextRunes {
			return &Error{Status: http.StatusBadRequest, Msg: fmt.Sprintf("text: want 1 to %d characters", maxConsoleFilterTextRunes)}
		}
	}
	switch strings.ToLower(strings.TrimSpace(in.Context)) {
	case "", "all", "page", "worker", "service_worker":
	default:
		return &Error{Status: http.StatusBadRequest, Msg: "context: want all, page, worker or service_worker"}
	}
	if in.After != "" {
		if _, _, _, ok := parseDebugEventID(in.After); !ok {
			return &Error{Status: http.StatusBadRequest, Msg: "after: invalid debug event id"}
		}
	}
	if in.Limit != nil && (*in.Limit < 1 || *in.Limit > maxConsoleCaptureLimit) {
		return &Error{Status: http.StatusBadRequest, Msg: fmt.Sprintf("limit: want 1 to %d", maxConsoleCaptureLimit)}
	}
	return nil
}

func normalizeConsoleLevelFilter(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "log":
		return "log", true
	case "info":
		return "info", true
	case "debug":
		return "debug", true
	case "warn", "warning":
		return "warning", true
	case "error":
		return "error", true
	case "assert":
		return "assert", true
	case "exception":
		return "exception", true
	case "rejection":
		return "rejection", true
	default:
		return "", false
	}
}

func buildLevelFilterSet(levels []string) map[string]bool {
	if len(levels) == 0 {
		return nil
	}
	set := make(map[string]bool, len(levels))
	for _, raw := range levels {
		if canon, ok := normalizeConsoleLevelFilter(raw); ok {
			set[canon] = true
		}
	}
	return set
}

func matchesLevelFilter(subKind string, set map[string]bool) bool {
	if len(set) == 0 {
		return true
	}
	if set[subKind] {
		return true
	}
	if subKind == "assert" && set["error"] {
		return true
	}
	return false
}

func normalizeContextFilter(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "page", "worker", "service_worker":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "all"
	}
}

func normalizeRecordContext(ctx string) string {
	switch ctx {
	case "worker", "service_worker":
		return ctx
	default:
		return "page"
	}
}

// Console executes browser_console / POST /api/sessions/{id}/console.
// When the caller has an active or retained browser_debug recording on this
// session, it reads bounded, sanitized capture-mode console diagnostics (all
// levels, timestamps, repeat counts, previews, deeper stacks, dedicated and
// same-origin service workers, and explicit coverage status). Otherwise it
// preserves the existing short-lived ConsoleSummary fallback.
func (t *Tools) Console(ctx context.Context, s sessions.Session, who Caller, in ConsoleIn) (string, error) {
	if err := in.validate(); err != nil {
		return "", err
	}
	if s.Mode != profiles.ModeAPI {
		return "", &Error{Status: http.StatusConflict, Msg: "DevTools require API mode. Visual mode cannot attach to the page."}
	}
	if _, ok := t.devToolsProfile(ctx, s.Profile); !ok {
		return "", &Error{Status: http.StatusForbidden, Msg: "DevTools are disabled for this profile."}
	}

	ds := t.debug
	key := debugKey{sessionID: s.ID, tokenID: who.TokenID}
	ds.mu.Lock()
	ds.pruneExpiredLocked(ds.now())
	_, hasRec := ds.records[key]
	ds.mu.Unlock()

	if !hasRec {
		if in.After != "" {
			if err := t.m.SessionCanDebug(s.ID); err != nil {
				return "", leaseError(err)
			}
			if err := t.m.CheckToken(ctx, who.TokenID); err != nil {
				return "", leaseError(err)
			}
			return "", &Error{Status: http.StatusConflict, Msg: "stale debug event id: the recording was cleared, expired, or restarted"}
		}
		return t.consoleFallback(ctx, s, who, in)
	}

	if err := t.m.SessionCanDebug(s.ID); err != nil {
		return "", leaseError(err)
	}
	if err := t.m.CheckToken(ctx, who.TokenID); err != nil {
		return "", leaseError(err)
	}

	// Capture the manager-backed scrubber before taking the store lock.
	// Handoff takes those locks in the same order.
	scrub := ds.scrubFunc(s.Profile)
	ds.mu.Lock()
	now := ds.now()
	ds.pruneExpiredLocked(now)
	rec, ok := ds.records[key]
	if !ok {
		ds.mu.Unlock()
		if in.After != "" {
			return "", &Error{Status: http.StatusConflict, Msg: "stale debug event id: the recording was cleared, expired, or restarted"}
		}
		return t.consoleFallback(ctx, s, who, in)
	}

	if rec.state == debugIntervened {
		if in.After != "" {
			ds.mu.Unlock()
			return "", &Error{Status: http.StatusConflict, Msg: "stale debug event id: the recording was cleared, expired, or restarted"}
		}
		text := ds.renderIntervenedConsoleLocked(rec)
		ds.mu.Unlock()
		return fence.Wrap("browser console", text), nil
	}

	var afterSeq uint64
	if in.After != "" {
		epoch, gen, seq, valid := parseDebugEventID(in.After)
		if !valid || epoch != rec.epoch || gen != rec.gen || seq > rec.lastSeq {
			ds.mu.Unlock()
			return "", &Error{Status: http.StatusConflict, Msg: "stale debug event id: the recording was cleared, expired, or restarted"}
		}
		afterSeq = seq
	}

	cov := rec.consoleCoverage
	if rec.stream != nil {
		cov = mergeConsoleCoverage(cov, rec.stream.ConsoleCoverage())
	}
	text := renderConsoleCaptureLocked(rec, cov, in, afterSeq, scrub)
	ds.mu.Unlock()
	return fence.Wrap("browser console", text), nil
}

func mergeConsoleCoverage(a, b cdp.ConsoleCoverage) cdp.ConsoleCoverage {
	return cdp.ConsoleCoverage{
		DedicatedWorkersAttached: b.DedicatedWorkersAttached,
		ServiceWorkersAttached:   b.ServiceWorkersAttached,
		DedicatedWorkersSeen:     max(a.DedicatedWorkersSeen, b.DedicatedWorkersSeen),
		ServiceWorkersSeen:       max(a.ServiceWorkersSeen, b.ServiceWorkersSeen),
		AutoAttachUnavailable:    a.AutoAttachUnavailable || b.AutoAttachUnavailable,
		WorkerCapReached:         a.WorkerCapReached || b.WorkerCapReached,
		WorkerAttachFailed:       max(a.WorkerAttachFailed, b.WorkerAttachFailed),
		ServiceWorkerSyncFailed:  max(a.ServiceWorkerSyncFailed, b.ServiceWorkerSyncFailed),
		OpaqueTopOrigin:          b.OpaqueTopOrigin,
		PreviewTruncated:         a.PreviewTruncated || b.PreviewTruncated,
		StackTruncated:           a.StackTruncated || b.StackTruncated,
		MalformedFrames:          max(a.MalformedFrames, b.MalformedFrames),
	}
}

func (ds *debugStore) renderIntervenedConsoleLocked(rec *debugRecording) string {
	var b strings.Builder
	fmt.Fprintf(&b, "source: debug recording %s (state: intervened, generation: %d, tab: %s)\n", rec.epoch, rec.gen, rec.tabID)
	if rec.stopReason != "" {
		fmt.Fprintf(&b, "stop_reason: %s\n", rec.stopReason)
	}
	b.WriteString("counts: log=0 info=0 debug=0 warning=0 error=0 exception=0 rejection=0 (total=0, matched=0)\n")
	b.WriteString("coverage: incomplete (human_takeover_purged)\n")
	b.WriteString("---\n")
	b.WriteString("Human control took over the browser. Previous console events were purged and capture stopped; start a new debug recording explicitly after control returns.")
	return b.String()
}

type consoleViewEntry struct {
	id               string
	seq              uint64
	lastSeq          uint64
	at               time.Time
	lastAt           time.Time
	offsetMS         int64
	lastOffsetMS     int64
	subKind          string
	context          string
	workerURL        string
	message          string
	frames           []cdp.ConsoleFrame
	framesTruncated  bool
	omittedFrames    int
	previewTruncated bool
	count            int
}

func (e consoleViewEntry) sameContent(other consoleViewEntry) bool {
	return e.subKind == other.subKind &&
		e.context == other.context &&
		e.workerURL == other.workerURL &&
		e.message == other.message &&
		e.framesTruncated == other.framesTruncated &&
		e.omittedFrames == other.omittedFrames &&
		e.previewTruncated == other.previewTruncated &&
		slices.Equal(e.frames, other.frames)
}

func renderConsoleCaptureLocked(rec *debugRecording, cov cdp.ConsoleCoverage, in ConsoleIn, afterSeq uint64, scrub func(string) string) string {
	levelSet := buildLevelFilterSet(in.Levels)
	ctxFilter := normalizeContextFilter(in.Context)
	needle := strings.ToLower(strings.TrimSpace(in.Text))
	limit := defaultConsoleCaptureLimit
	if in.Limit != nil {
		limit = *in.Limit
	}

	var (
		cLog, cInfo, cDebug, cWarn, cErr, cExc, cRej int
		ctxPage, ctxWorker, ctxSW                    int
		totalOccurrences                             int
		matchedOccurrences                           int
		anyPreviewTrunc                              = cov.PreviewTruncated
		anyStackTrunc                                = cov.StackTruncated
		lastMatchedSeq                               uint64
		entries                                      []consoleViewEntry
	)

	for _, ev := range rec.events {
		if ev.Kind != "console" {
			continue
		}
		evLastSeq := ev.LastSeq
		if evLastSeq < ev.Seq {
			evLastSeq = ev.Seq
		}
		if afterSeq > 0 && ev.Seq <= afterSeq && evLastSeq <= afterSeq {
			continue
		}
		cnt := ev.Count
		if cnt <= 0 {
			cnt = 1
		}
		totalOccurrences += cnt
		switch ev.SubKind {
		case "log":
			cLog += cnt
		case "info":
			cInfo += cnt
		case "debug":
			cDebug += cnt
		case "warning":
			cWarn += cnt
		case "error", "assert":
			cErr += cnt
		case "exception":
			cExc += cnt
		case "rejection":
			cRej += cnt
		}
		evCtx := normalizeRecordContext(ev.Context)
		switch evCtx {
		case "worker":
			ctxWorker += cnt
		case "service_worker":
			ctxSW += cnt
		default:
			ctxPage += cnt
		}
		if ev.PreviewTruncated {
			anyPreviewTrunc = true
		}
		if ev.FramesTruncated || ev.OmittedFrames > 0 {
			anyStackTrunc = true
		}

		if ctxFilter != "all" && evCtx != ctxFilter {
			continue
		}
		if !matchesLevelFilter(ev.SubKind, levelSet) {
			continue
		}

		// Re-scrub with current session scrubber before applying text filter so
		// in.Text can never act as an oracle for newly registered secrets.
		msg := scrub(ev.Message)
		workerURL := scrub(ev.WorkerURL)
		frames := scrubFrames(ev.Frames, scrub)

		if needle != "" && !consoleEntryMatchesText(needle, msg, workerURL, frames) {
			continue
		}

		matchedOccurrences += cnt
		if evLastSeq > lastMatchedSeq {
			lastMatchedSeq = evLastSeq
		}

		entry := consoleViewEntry{
			id:               ev.ID,
			seq:              ev.Seq,
			lastSeq:          evLastSeq,
			at:               ev.At,
			lastAt:           ev.LastAt,
			offsetMS:         ev.OffsetMS,
			lastOffsetMS:     ev.LastOffsetMS,
			subKind:          ev.SubKind,
			context:          evCtx,
			workerURL:        workerURL,
			message:          msg,
			frames:           frames,
			framesTruncated:  ev.FramesTruncated,
			omittedFrames:    ev.OmittedFrames,
			previewTruncated: ev.PreviewTruncated,
			count:            cnt,
		}
		if len(entries) > 0 && entries[len(entries)-1].sameContent(entry) {
			prev := &entries[len(entries)-1]
			prev.count += entry.count
			if entry.lastSeq > prev.lastSeq {
				prev.lastSeq = entry.lastSeq
			}
			if !entry.lastAt.IsZero() {
				prev.lastAt = entry.lastAt
				prev.lastOffsetMS = entry.lastOffsetMS
			} else if !entry.at.IsZero() {
				prev.lastAt = entry.at
				prev.lastOffsetMS = entry.offsetMS
			} else {
				prev.lastOffsetMS = entry.offsetMS
			}
			continue
		}
		entries = append(entries, entry)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "source: debug recording %s (state: %s, generation: %d, tab: %s)\n", rec.epoch, rec.state, rec.gen, rec.tabID)
	if rec.stopReason != "" {
		fmt.Fprintf(&b, "stop_reason: %s\n", rec.stopReason)
	}
	fmt.Fprintf(&b, "counts: log=%d info=%d debug=%d warning=%d error=%d exception=%d rejection=%d (total=%d, matched=%d)\n",
		cLog, cInfo, cDebug, cWarn, cErr, cExc, cRej, totalOccurrences, matchedOccurrences)
	fmt.Fprintf(&b, "contexts: page=%d worker=%d service_worker=%d (attached: workers=%d, service_workers=%d)\n",
		ctxPage, ctxWorker, ctxSW, cov.DedicatedWorkersAttached, cov.ServiceWorkersAttached)
	fmt.Fprintf(&b, "dropped: %d (evicted=%d, oversize=%d, backpressure=%d, malformed=%d)\n",
		rec.drops.Total(), rec.drops.Evicted, rec.drops.Oversize, rec.drops.Backpressure, rec.drops.Malformed)

	b.WriteString("scope: excludes separate cross-site iframe targets and browser-generated logs such as CSP and resource errors.\n")
	var reasons []string
	if rec.drops.Total() > 0 {
		reasons = append(reasons, fmt.Sprintf("events_dropped=%d", rec.drops.Total()))
	}
	if cov.AutoAttachUnavailable {
		reasons = append(reasons, "dedicated_worker_auto_attach_unavailable")
	}
	if cov.WorkerCapReached {
		reasons = append(reasons, "worker_cap_reached")
	}
	if cov.WorkerAttachFailed > 0 {
		reasons = append(reasons, fmt.Sprintf("worker_attach_failed=%d", cov.WorkerAttachFailed))
	}
	if cov.ServiceWorkerSyncFailed > 0 {
		reasons = append(reasons, fmt.Sprintf("service_worker_sync_failed=%d", cov.ServiceWorkerSyncFailed))
	}
	if cov.OpaqueTopOrigin {
		reasons = append(reasons, "opaque_origin_no_service_workers")
	}
	if anyPreviewTrunc {
		reasons = append(reasons, "preview_truncated")
	}
	if anyStackTrunc {
		reasons = append(reasons, "stack_truncated")
	}
	if cov.MalformedFrames > 0 {
		reasons = append(reasons, fmt.Sprintf("malformed_frames=%d", cov.MalformedFrames))
	}
	switch rec.stopReason {
	case "disconnected":
		reasons = append(reasons, "recording_disconnected")
	case "credential_fill", "session_held":
		reasons = append(reasons, "recording_held")
	}
	if len(reasons) == 0 {
		b.WriteString("coverage: complete")
	} else {
		fmt.Fprintf(&b, "coverage: incomplete (%s)", strings.Join(reasons, ", "))
	}

	if lastMatchedSeq > 0 {
		fmt.Fprintf(&b, "\nlast_event_id: %s", formatDebugEventID(rec.epoch, rec.gen, lastMatchedSeq))
	} else if len(rec.events) > 0 {
		last := rec.events[len(rec.events)-1]
		lastSeq := max(last.Seq, last.LastSeq)
		fmt.Fprintf(&b, "\nlast_event_id: %s", formatDebugEventID(rec.epoch, rec.gen, lastSeq))
	}
	if afterSeq > 0 && rec.drops.Evicted > 0 && len(rec.events) > 0 && rec.events[0].Seq > afterSeq+1 {
		fmt.Fprintf(&b, "\ngap: %d events after %s were evicted before this read", rec.events[0].Seq-afterSeq-1, in.After)
	}

	if len(entries) == 0 {
		b.WriteString("\n---\n(no matching console events)")
		return b.String()
	}

	priorOmitted := 0
	if len(entries) > limit {
		priorOmitted = len(entries) - limit
		entries = entries[priorOmitted:]
	}
	lines := make([]string, len(entries))
	for i, e := range entries {
		lines[i] = formatConsoleViewEntry(e)
	}
	b.WriteByte('\n')
	appendBoundedSection(&b, "---\n", lines, priorOmitted, "console events", maxCaptureConsoleOutputBytes)
	return strings.TrimRight(b.String(), "\n")
}

func scrubFrames(frames []cdp.ConsoleFrame, scrub func(string) string) []cdp.ConsoleFrame {
	if len(frames) == 0 {
		return nil
	}
	out := make([]cdp.ConsoleFrame, len(frames))
	for i, f := range frames {
		out[i] = cdp.ConsoleFrame{
			Function: scrub(f.Function),
			URL:      scrub(f.URL),
			Line:     f.Line,
			Column:   f.Column,
		}
	}
	return out
}

func consoleEntryMatchesText(needleLower, msg, workerURL string, frames []cdp.ConsoleFrame) bool {
	if strings.Contains(strings.ToLower(msg), needleLower) {
		return true
	}
	if workerURL != "" && strings.Contains(strings.ToLower(workerURL), needleLower) {
		return true
	}
	for _, f := range frames {
		if f.Function != "" && strings.Contains(strings.ToLower(f.Function), needleLower) {
			return true
		}
		if f.URL != "" && strings.Contains(strings.ToLower(f.URL), needleLower) {
			return true
		}
	}
	return false
}

func formatConsoleViewEntry(e consoleViewEntry) string {
	var b strings.Builder
	b.WriteString(e.id)
	if !e.at.IsZero() {
		b.WriteByte(' ')
		b.WriteString(e.at.UTC().Format(consoleTimestampFormat))
	}
	fmt.Fprintf(&b, " +%dms ", e.offsetMS)
	b.WriteByte('[')
	b.WriteString(e.context)
	if e.context != "page" && e.workerURL != "" {
		b.WriteByte(' ')
		b.WriteString(e.workerURL)
	}
	b.WriteString("] ")
	b.WriteString(e.subKind)
	b.WriteByte(' ')
	b.WriteString(e.message)
	if e.count > 1 {
		fmt.Fprintf(&b, " (x%d", e.count)
		if e.lastOffsetMS > e.offsetMS {
			fmt.Fprintf(&b, ", last +%dms", e.lastOffsetMS)
		} else if !e.lastAt.IsZero() && e.lastAt.After(e.at) {
			fmt.Fprintf(&b, ", last %s", e.lastAt.UTC().Format(consoleTimestampFormat))
		}
		b.WriteByte(')')
	}
	if e.previewTruncated {
		b.WriteString(" [preview truncated]")
	}
	for _, f := range e.frames {
		loc := formatCaptureFrame(f)
		if loc == "" {
			continue
		}
		b.WriteString("\n  at ")
		b.WriteString(loc)
	}
	if e.omittedFrames > 0 {
		fmt.Fprintf(&b, "\n  (+%d more frames)", e.omittedFrames)
	} else if e.framesTruncated {
		b.WriteString("\n  (stack truncated)")
	}
	return b.String()
}

func formatCaptureFrame(f cdp.ConsoleFrame) string {
	var loc string
	switch {
	case f.URL != "" && f.Line > 0 && f.Column > 0:
		loc = fmt.Sprintf("%s:%d:%d", f.URL, f.Line, f.Column)
	case f.URL != "" && f.Line > 0:
		loc = fmt.Sprintf("%s:%d", f.URL, f.Line)
	case f.URL != "":
		loc = f.URL
	case f.Line > 0 && f.Column > 0:
		loc = fmt.Sprintf("<anonymous>:%d:%d", f.Line, f.Column)
	case f.Line > 0:
		loc = fmt.Sprintf("<anonymous>:%d", f.Line)
	default:
		return ""
	}
	if f.Function != "" {
		return fmt.Sprintf("%s (%s)", f.Function, loc)
	}
	return loc
}

// --- Fallback mode (when no debug recording exists) ---

func (t *Tools) consoleFallback(ctx context.Context, s sessions.Session, who Caller, in ConsoleIn) (string, error) {
	allow := cdp.WithConsole(toolsAllowList)
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	return runWith(ctx, t, s, who, allow, func(c *call) (string, error) {
		ctx := c.lease.Ctx
		changed := &Error{Status: http.StatusConflict, Msg: "Diagnostic unavailable. The active document or session may have changed."}
		if err := c.refresh(ctx); err != nil {
			return "", changed
		}
		since := s.CreatedAt
		if c.lease.DiagnosticsSince.After(since) {
			since = c.lease.DiagnosticsSince
		}
		var o observation
		if err := c.tgt.Eval(ctx, c.world, "({origin:performance.timeOrigin})", &o); err != nil || o.Origin <= 0 {
			return "", changed
		}
		counts, err := c.tgt.ConsoleSummary(ctx, max(o.Origin, float64(since.UnixMilli())))
		if err == nil {
			o.Console = &counts
		}
		vis, err := c.visibility(ctx, c.tgt, t.quick)
		if err != nil || vis != "visible" {
			return "", changed
		}
		f, err := c.topFrame(ctx, c.tgt)
		prof, ok := t.devToolsProfile(ctx, s.Profile)
		if err != nil || f.ID != c.frame || f.LoaderID == "" || f.LoaderID != c.loader || !ok || ctx.Err() != nil {
			return "", changed
		}
		body := "Partial snapshot. Shared profile activity can include other agents."
		if c.lease.Generation > 0 || !c.lease.DiagnosticsSince.IsZero() {
			body += " Human control or reconnection occurred. Older entries filtered. Delayed activity may still appear."
		}
		if in.isEmpty() {
			return fence.Wrap("browser console", body+"\n"+o.reportWithPolicy("console", prof.DevToolsOriginPolicy(), c.scrubProfile())), nil
		}
		return fence.Wrap("browser console", body+"\n"+o.reportConsoleFallbackFiltered(in, c.scrubProfile())), nil
	})
}

func (o observation) reportConsoleFallbackFiltered(in ConsoleIn, scrub func(string) string) string {
	if scrub == nil {
		scrub = func(s string) string { return s }
	}
	var b strings.Builder
	if o.Console == nil {
		b.WriteString("Console unavailable.\n")
		return b.String()
	}
	b.WriteString("Retained tab events only. Workers and older messages may be missing.\n")
	if o.Console.Partial {
		b.WriteString("Some events skipped.\n")
	}
	ctxFilter := normalizeContextFilter(in.Context)
	if ctxFilter == "worker" || ctxFilter == "service_worker" {
		b.WriteString("Fallback mode (no active debug recording): worker and service_worker logs are unavailable; start browser_debug first.\n")
		b.WriteString("coverage: incomplete (fallback_no_workers)\n")
		return b.String()
	}
	levelSet := buildLevelFilterSet(in.Levels)
	if levelSet["log"] || levelSet["info"] || levelSet["debug"] {
		b.WriteString("Fallback mode captures warnings, errors, exceptions and rejections only; start browser_debug for log, info and debug.\n")
	}
	for _, g := range []diagnosticGroup{
		{"exceptions", o.Console.Exceptions, 0},
		{"promise rejections", o.Console.Rejections, 0},
		{"errors", o.Console.Errors, 0},
		{"warnings", o.Console.Warnings, 0},
	} {
		fmt.Fprintf(&b, "%s: %d\n", g.label, g.count)
	}
	type indexedEvent struct {
		idx int
		ev  cdp.ConsoleEvent
	}
	items := make([]indexedEvent, 0, len(o.Console.Events))
	for i, ev := range o.Console.Events {
		if !matchesLevelFilter(ev.Kind, levelSet) {
			continue
		}
		items = append(items, indexedEvent{idx: i, ev: ev})
	}
	slices.SortStableFunc(items, func(a, b indexedEvent) int {
		if c := cmp.Compare(a.ev.Timestamp, b.ev.Timestamp); c != 0 {
			return c
		}
		return cmp.Compare(a.idx, b.idx)
	})
	needle := strings.ToLower(strings.TrimSpace(in.Text))
	lines := make([]string, 0, len(items))
	for _, it := range items {
		// Filter only against ALREADY-SANITIZED formatted text (never raw secrets).
		line := formatConsoleEvent(o.Origin, it.ev, scrub)
		if needle != "" && !strings.Contains(strings.ToLower(line), needle) {
			continue
		}
		lines = append(lines, line)
	}
	limit := maxConsoleEvents
	if in.Limit != nil {
		limit = *in.Limit
	}
	omitted := 0
	if len(lines) > limit {
		omitted = len(lines) - limit
		lines = lines[omitted:]
	}
	appendBoundedSection(&b, "Recent console events:\n", lines, omitted, "events", maxDiagnosticBytes)
	return b.String()
}

// --- Ingestion: sanitization, structured previews, stacks, and coalescing ---

func buildConsoleDebugRecord(ev cdp.DebugEvent, scrub func(string) string) DebugRecord {
	if scrub == nil {
		scrub = func(s string) string { return s }
	}
	msg, previewTrunc := formatCaptureConsoleMessage(ev, scrub)
	if msg == "" {
		msg = "(no message)"
	}

	var frames []cdp.ConsoleFrame
	if len(ev.Frames) > 0 {
		frames = make([]cdp.ConsoleFrame, 0, min(len(ev.Frames), maxCaptureConsoleFrames))
		for _, f := range ev.Frames {
			if len(frames) >= maxCaptureConsoleFrames {
				break
			}
			u := formatURL(f.URL, scrub)
			fn := sanitizeConsoleFuncName(f.Function, scrub)
			if u == "" && f.Line <= 0 && f.Column <= 0 {
				continue
			}
			frames = append(frames, cdp.ConsoleFrame{
				Function: fn,
				URL:      u,
				Line:     f.Line,
				Column:   f.Column,
			})
		}
	}

	workerURL := ""
	if ev.WorkerURL != "" {
		workerURL = formatURL(ev.WorkerURL, scrub)
	}

	return DebugRecord{
		Kind:             string(cdp.DebugEventConsole),
		SubKind:          ev.SubKind,
		Message:          msg,
		Frames:           frames,
		FramesTruncated:  ev.FramesTruncated,
		OmittedFrames:    ev.OmittedFrames,
		PreviewTruncated: ev.PreviewTruncated || previewTrunc,
		Context:          normalizeRecordContext(ev.Context),
		WorkerURL:        workerURL,
		Count:            1,
	}
}

func formatCaptureConsoleMessage(ev cdp.DebugEvent, scrub func(string) string) (string, bool) {
	trunc := ev.PreviewTruncated
	if len(ev.Args) == 0 {
		s, clipped := sanitizeConsoleText(ev.Message, scrub, maxCaptureConsoleMsgRunes)
		return enforceConsoleByteCap(s, scrub, trunc || clipped)
	}

	parts := make([]string, 0, len(ev.Args))
	plainParts := make([]string, 0, len(ev.Args))
	for _, arg := range ev.Args {
		if arg.Truncated {
			trunc = true
		}
		part, isPlain := formatCaptureArg(arg, scrub, &trunc)
		if part != "" {
			parts = append(parts, part)
			if isPlain {
				plainParts = append(plainParts, part)
			}
		}
	}
	if len(parts) == 0 {
		s, clipped := sanitizeConsoleText(ev.Message, scrub, maxCaptureConsoleMsgRunes)
		return enforceConsoleByteCap(s, scrub, trunc || clipped)
	}

	// Detect credentials split across consecutive plain scalar arguments
	// (e.g., console.log("Authorization:", "Bearer ...")).
	if len(plainParts) > 1 {
		plainJoined := strings.Join(plainParts, " ")
		if debugsanitize.IsSensitiveValue(plainJoined, nil) {
			return debugsanitize.MessageWithheld, trunc
		}
	}

	joined := strings.Join(parts, " ")
	// Cross-argument registered secret scrub before clipping.
	if scrubbed := scrub(joined); scrubbed != joined {
		joined = scrubbed
	}
	joined, clipped := clipConsoleRunes(joined, maxCaptureConsoleMsgRunes)
	return enforceConsoleByteCap(joined, scrub, trunc || clipped)
}

func enforceConsoleByteCap(s string, scrub func(string) string, trunc bool) (string, bool) {
	s, byteClipped := clipConsoleUTF8Bytes(s, maxCaptureConsoleMsgBytes)
	if byteClipped {
		trunc = true
	}
	if scrubbed := scrub(s); scrubbed != s {
		s = scrubbed
	}
	return s, trunc
}

func formatCaptureArg(arg cdp.ConsoleArg, scrub func(string) string, trunc *bool) (string, bool) {
	switch arg.Type {
	case "string":
		s, clipped := sanitizeConsoleText(arg.Text, scrub, maxCaptureConsoleArgRunes)
		if clipped {
			*trunc = true
		}
		return s, true
	case "number", "boolean", "undefined", "bigint":
		v := arg.Text
		if v == "" {
			return arg.Type, true
		}
		if scrub(v) != v {
			return debugsanitize.Redacted, true
		}
		v, clipped := clipConsoleRunes(v, 64)
		if clipped {
			*trunc = true
		}
		return v, true
	case "function":
		return "[function]", false
	case "symbol":
		return "[symbol]", false
	case "object":
		switch arg.Subtype {
		case "null":
			return "null", true
		case "error":
			head, clipped := sanitizeConsoleText(arg.Text, scrub, maxCaptureConsoleArgRunes)
			if clipped {
				*trunc = true
			}
			if arg.Preview != nil {
				p := formatSanitizedPreview(arg.Preview, scrub, trunc, 0)
				if p != "" && p != "{}" {
					return head + " " + p, false
				}
			}
			return head, true
		case "regexp", "date", "node":
			s, clipped := sanitizeConsoleText(arg.Text, scrub, 160)
			if clipped {
				*trunc = true
			}
			return s, false
		default:
			if arg.Preview != nil {
				return formatSanitizedPreview(arg.Preview, scrub, trunc, 0), false
			}
			return sanitizeConsoleLabel(arg.Text, scrub), false
		}
	default:
		return "[value]", false
	}
}

func formatSanitizedPreview(p *cdp.ConsolePreview, scrub func(string) string, trunc *bool, depth int) string {
	if p == nil {
		return ""
	}
	if p.Overflow || p.Truncated {
		*trunc = true
	}
	if depth > maxCaptureConsolePreviewDep {
		*trunc = true
		return "{…}"
	}
	switch p.Type {
	case "function":
		return "[function]"
	case "symbol":
		return "[symbol]"
	case "string":
		return sanitizePreviewStringValue(p.Description, scrub, trunc)
	case "number", "boolean", "undefined", "bigint":
		if p.Description == "" {
			return p.Type
		}
		if scrub(p.Description) != p.Description {
			return debugsanitize.Redacted
		}
		v, clipped := clipConsoleRunes(p.Description, 64)
		if clipped {
			*trunc = true
		}
		return v
	}
	if p.Subtype == "null" {
		return "null"
	}
	if len(p.Properties) == 0 && len(p.Entries) == 0 {
		if p.Truncated {
			return "{…}"
		}
		if p.Description != "" {
			return sanitizeConsoleLabel(p.Description, scrub)
		}
		return "[object]"
	}

	var b strings.Builder
	switch p.Subtype {
	case "array":
		b.WriteByte('[')
		for i, prop := range p.Properties {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(formatSanitizedPreviewPropVal(prop, scrub, trunc, depth+1))
		}
		if p.Overflow || p.Truncated {
			if len(p.Properties) > 0 {
				b.WriteString(", ")
			}
			b.WriteString("…")
		}
		b.WriteByte(']')
	case "map", "set":
		if p.Subtype == "map" {
			b.WriteString("Map{")
		} else {
			b.WriteString("Set{")
		}
		for i, e := range p.Entries {
			if i > 0 {
				b.WriteString(", ")
			}
			keySensitive := false
			if e.Key != nil {
				if e.Key.Type == "string" && debugsanitize.IsSensitiveKey(e.Key.Description) {
					keySensitive = true
				}
				b.WriteString(formatSanitizedPreview(e.Key, scrub, trunc, depth+1))
				b.WriteString(" => ")
			}
			if keySensitive {
				b.WriteString(debugsanitize.Redacted)
			} else if e.Value != nil {
				b.WriteString(formatSanitizedPreview(e.Value, scrub, trunc, depth+1))
			} else {
				b.WriteString("undefined")
			}
		}
		if p.Overflow || p.Truncated {
			if len(p.Entries) > 0 {
				b.WriteString(", ")
			}
			b.WriteString("…")
		}
		b.WriteByte('}')
	default:
		b.WriteByte('{')
		for i, prop := range p.Properties {
			if i > 0 {
				b.WriteString(", ")
			}
			cleanName := fence.Clean(prop.Name)
			if scrub(prop.Name) != prop.Name || scrub(cleanName) != cleanName {
				b.WriteString(debugsanitize.Redacted)
				b.WriteString(": ")
				b.WriteString(debugsanitize.Redacted)
				continue
			}
			safeName, clipped := clipConsoleRunes(strings.Join(strings.Fields(cleanName), " "), maxCaptureConsoleKeyRunes)
			if clipped {
				*trunc = true
			}
			if safeName == "" {
				safeName = "[key]"
			}
			b.WriteString(safeName)
			b.WriteString(": ")
			if debugsanitize.IsSensitiveKey(prop.Name) || debugsanitize.IsSensitiveKey(cleanName) {
				b.WriteString(debugsanitize.Redacted)
				continue
			}
			b.WriteString(formatSanitizedPreviewPropVal(prop, scrub, trunc, depth+1))
		}
		if p.Overflow || p.Truncated {
			if len(p.Properties) > 0 {
				b.WriteString(", ")
			}
			b.WriteString("…")
		}
		b.WriteByte('}')
	}
	return b.String()
}

func formatSanitizedPreviewPropVal(prop cdp.ConsolePreviewProperty, scrub func(string) string, trunc *bool, depth int) string {
	switch prop.Type {
	case "accessor":
		// Getter/setter never evaluated.
		return "[getter]"
	case "function":
		return "[function]"
	case "symbol":
		return "[symbol]"
	case "string":
		return sanitizePreviewStringValue(prop.Value, scrub, trunc)
	case "object":
		if prop.Subtype == "null" {
			return "null"
		}
		if prop.Preview != nil {
			return formatSanitizedPreview(prop.Preview, scrub, trunc, depth)
		}
		if prop.Value != "" {
			return sanitizeConsoleLabel(prop.Value, scrub)
		}
		return "[object]"
	case "number", "boolean", "undefined", "bigint":
		if prop.Value == "" {
			return prop.Type
		}
		if scrub(prop.Value) != prop.Value {
			return debugsanitize.Redacted
		}
		v, clipped := clipConsoleRunes(prop.Value, 64)
		if clipped {
			*trunc = true
		}
		return v
	default:
		return "[value]"
	}
}

func sanitizePreviewStringValue(raw string, scrub func(string) string, trunc *bool) string {
	if !utf8.ValidString(raw) || strings.IndexByte(raw, 0) >= 0 {
		return debugsanitize.Redacted
	}
	// Scrub and check sensitivity BEFORE any clipping.
	if scrub(raw) != raw {
		return debugsanitize.Redacted
	}
	clean := fence.Clean(raw)
	if scrub(clean) != clean {
		return debugsanitize.Redacted
	}
	if debugsanitize.IsSensitiveValue(raw, scrub) || debugsanitize.IsSensitiveValue(clean, scrub) {
		return debugsanitize.Redacted
	}
	trimmed := strings.TrimSpace(clean)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return strconv.Quote(formatURL(trimmed, scrub))
	}
	san, err := debugsanitize.SanitizeText(clean, debugsanitize.Config{
		Scrub:          scrub,
		MaxInputBytes:  4096,
		MaxOutputBytes: 4096,
	})
	if err != nil || san == debugsanitize.MessageWithheld {
		return debugsanitize.Redacted
	}
	clipped, didClip := clipConsoleRunes(san, maxCaptureConsoleValRunes)
	if didClip {
		*trunc = true
	}
	return strconv.Quote(clipped)
}

func sanitizeConsoleText(raw string, scrub func(string) string, maxRunes int) (string, bool) {
	if raw == "" {
		return "", false
	}
	if !utf8.ValidString(raw) || strings.IndexByte(raw, 0) >= 0 {
		return debugsanitize.MessageWithheld, true
	}
	// Scrub registered vault secrets on the full unclipped text first, then
	// run debugsanitize.SanitizeText for credentials/URLs/emails/tokens.
	scrubbed := scrub(raw)
	clean := scrub(fence.Clean(scrubbed))
	// Preserve surrounding prose without exposing any part of an embedded URL.
	// Leave ambiguous fragments and queries to the conservative text sanitizer.
	if len(clean) <= 8192 && !strings.ContainsAny(clean, "\r\n") {
		words := strings.Fields(clean)
		for i, word := range words {
			lower := strings.ToLower(word)
			if strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://") {
				words[i] = debugsanitize.URLWithheld
			}
		}
		clean = strings.Join(words, " ")
	}
	san, err := debugsanitize.SanitizeText(clean, debugsanitize.Config{
		MaxInputBytes:  8192,
		MaxOutputBytes: 8192,
	})
	if err != nil || san == debugsanitize.MessageWithheld {
		return debugsanitize.MessageWithheld, false
	}
	collapsed := strings.Join(strings.Fields(san), " ")
	if scrub(collapsed) != collapsed {
		return debugsanitize.MessageWithheld, false
	}
	return clipConsoleRunes(collapsed, maxRunes)
}

func sanitizeConsoleLabel(raw string, scrub func(string) string) string {
	if raw == "" || !utf8.ValidString(raw) {
		return "[object]"
	}
	if scrub(raw) != raw {
		return debugsanitize.Redacted
	}
	clean := strings.Join(strings.Fields(fence.Clean(raw)), " ")
	if clean == "" || scrub(clean) != clean || debugsanitize.IsSensitiveValue(clean, scrub) {
		return "[object]"
	}
	out, _ := clipConsoleRunes(clean, 64)
	return out
}

func sanitizeConsoleFuncName(raw string, scrub func(string) string) string {
	if raw == "" || !utf8.ValidString(raw) {
		return ""
	}
	if scrub(raw) != raw {
		return "[redacted]"
	}
	clean := strings.Join(strings.Fields(fence.Clean(raw)), " ")
	if clean == "" || scrub(clean) != clean || debugsanitize.IsSensitiveValue(clean, scrub) {
		return "[redacted]"
	}
	out, _ := clipConsoleRunes(clean, maxCaptureConsoleFuncRunes)
	return out
}

func clipConsoleRunes(s string, maxRunes int) (string, bool) {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s, false
	}
	if maxRunes == 1 {
		return "…", true
	}
	n := 0
	for i := range s {
		if n == maxRunes-1 {
			return s[:i] + "…", true
		}
		n++
	}
	return s, false
}

func clipConsoleUTF8Bytes(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, false
	}
	const ellipsis = "…"
	if maxBytes <= len(ellipsis) {
		return ellipsis[:min(len(ellipsis), maxBytes)], true
	}
	budget := maxBytes - len(ellipsis)
	cut := 0
	for i := range s {
		if i > budget {
			break
		}
		cut = i
	}
	return s[:cut] + ellipsis, true
}

// tryCoalesceConsoleLocked folds a consecutive identical console record into
// the tail of rec.events without growing accounted memory. Returns the updated
// tail record and true when coalesced.
func (ds *debugStore) tryCoalesceConsoleLocked(rec *debugRecording, dr DebugRecord, evAt time.Time) (DebugRecord, bool) {
	if dr.Kind != "console" || len(rec.events) == 0 {
		return DebugRecord{}, false
	}
	last := &rec.events[len(rec.events)-1]
	if last.LastSeq != rec.lastSeq || last.Kind != "console" ||
		last.SubKind != dr.SubKind ||
		last.Context != dr.Context ||
		last.WorkerURL != dr.WorkerURL ||
		last.Message != dr.Message ||
		last.FramesTruncated != dr.FramesTruncated ||
		last.OmittedFrames != dr.OmittedFrames ||
		last.PreviewTruncated != dr.PreviewTruncated ||
		!slices.Equal(last.Frames, dr.Frames) {
		return DebugRecord{}, false
	}
	rec.lastSeq++
	if last.Count <= 0 {
		last.Count = 1
	}
	last.Count++
	last.LastSeq = rec.lastSeq
	last.LastAt = evAt.UTC()
	last.LastOffsetMS = max(0, evAt.Sub(rec.startedAt).Milliseconds())
	last.ObservedMS = max(0, ds.now().Sub(rec.startedAt).Milliseconds())
	return *last, true
}
