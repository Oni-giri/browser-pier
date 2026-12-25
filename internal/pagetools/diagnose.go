package pagetools

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/Oni-giri/browser-pier/internal/fence"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// DiagnoseIn selects a forward page of the caller's recording. Empty input
// also supports the original document snapshot when no recording exists.
type DiagnoseIn struct {
	Kinds        []string `json:"kinds,omitempty"`
	FailuresOnly bool     `json:"failures_only,omitempty"`
	After        string   `json:"after,omitempty"`
	Limit        *int     `json:"limit,omitempty"`
}

func (in DiagnoseIn) validate() error {
	if len(in.Kinds) > 8 {
		return &Error{Status: 400, Msg: "kinds: at most 8 entries"}
	}
	for _, k := range in.Kinds {
		switch k {
		case "mark", "action", "navigation", "dialog", "popup", "network", "console", "simulate":
		default:
			return &Error{Status: 400, Msg: "kinds: want mark, action, navigation, dialog, popup, network, console or simulate"}
		}
	}
	if in.Limit != nil && (*in.Limit < 1 || *in.Limit > 50) {
		return &Error{Status: 400, Msg: "limit: want 1 to 50 events"}
	}
	if in.After != "" {
		if _, _, _, ok := parseDebugEventID(in.After); !ok {
			return &Error{Status: 400, Msg: "after: want a debug event ID"}
		}
	}
	return nil
}

// Diagnose never attaches to a renderer to read a recording, even when a
// dialog blocks it. Take the live scrubber before ds.mu (Manager -> store).
func (t *Tools) Diagnose(ctx context.Context, s sessions.Session, who Caller, in DiagnoseIn) (string, error) {
	if err := in.validate(); err != nil {
		return "", err
	}
	if s.Mode != profiles.ModeAPI {
		return "", &Error{Status: http.StatusConflict, Msg: "DevTools require API mode. Visual mode cannot attach to the page."}
	}
	if !t.devToolsEnabled(ctx, s.Profile) {
		return "", &Error{Status: http.StatusForbidden, Msg: "DevTools are disabled for this profile."}
	}
	if err := t.m.SessionCanDebug(s.ID); err != nil {
		return "", leaseError(err)
	}
	if err := t.m.CheckToken(ctx, who.TokenID); err != nil {
		return "", leaseError(err)
	}

	ds := t.debug
	scrub := ds.scrubFunc(s.Profile)
	ds.mu.Lock()
	ds.pruneExpiredLocked(ds.now())
	rec := ds.records[debugKey{sessionID: s.ID, tokenID: who.TokenID}]
	if rec != nil && rec.profile != s.Profile {
		ds.mu.Unlock()
		return "", &Error{Status: 404, Msg: "no such session"}
	}
	epoch, gen, after, _ := parseDebugEventID(in.After)
	if in.After != "" && (rec == nil || rec.state == debugIntervened || rec.epoch != epoch || rec.gen != gen || after > rec.lastSeq) {
		ds.mu.Unlock()
		return "", &Error{Status: 409, Msg: "stale debug event id: the recording was cleared, expired, or restarted"}
	}
	if rec == nil {
		ds.mu.Unlock()
		if len(in.Kinds) != 0 || in.FailuresOnly || in.Limit != nil {
			return "", &Error{Status: 409, Msg: "timeline filters require an active or retained debug recording"}
		}
		return t.diagnosticSnapshot(ctx, s, who, "diagnose")
	}
	text := renderTimeline(rec, in, after, scrub)
	ds.mu.Unlock()
	return fence.Wrap("browser diagnose", text), nil
}

func timelineFailure(ev DebugRecord) string {
	switch ev.Kind {
	case "network":
		if ev.SubKind == "failed" {
			return "network failure"
		}
		if ev.Status >= 400 && ev.Status <= 599 {
			return fmt.Sprintf("HTTP %d", ev.Status)
		}
	case "console":
		switch ev.SubKind {
		case "error", "exception", "assert", "rejection":
			return "console " + ev.SubKind
		}
	case "action":
		if ev.SubKind == "end" && strings.HasPrefix(ev.Message, "failed at step ") {
			return "action failed"
		}
	case "simulate":
		if ev.SubKind == "failed" {
			return "simulation failed"
		}
	case "dialog":
		if ev.SubKind == "blocking" {
			return "blocking dialog"
		}
	}
	return ""
}

// Use the recorder's sequence and local observation offset throughout.
// Runtime epoch milliseconds and Network monotonic seconds cannot be sorted
// together. A delayed or coalesced event must never move behind the cursor.
func renderTimeline(rec *debugRecording, in DiagnoseIn, after uint64, scrub func(string) string) string {
	if rec.state == debugIntervened {
		return "state: intervened\nHuman control purged the recording. Start a new recording explicitly."
	}
	limit := 20
	if in.Limit != nil {
		limit = *in.Limit
	}
	var b strings.Builder
	fmt.Fprintf(&b, "source: debug recording %s generation %d tab %s\nstate: %s", rec.epoch, rec.gen, rec.tabID, rec.state)
	if rec.stopReason != "" {
		fmt.Fprintf(&b, " (%s)", rec.stopReason)
	}
	fmt.Fprintf(&b, "\ndropped: %d (evicted=%d oversize=%d backpressure=%d malformed=%d) request_evictions=%d in_flight=%d\n",
		rec.drops.Total(), rec.drops.Evicted, rec.drops.Oversize, rec.drops.Backpressure, rec.drops.Malformed, rec.reqEvicted, rec.stream.PendingCount())
	cov := rec.consoleCoverage
	if rec.stream != nil {
		cov = mergeConsoleCoverage(cov, rec.stream.ConsoleCoverage())
	}
	if cov.Incomplete() || cov.OpaqueTopOrigin {
		b.WriteString("Console coverage incomplete. Check browser_console.\n")
	}
	if after != 0 && len(rec.events) > 0 && rec.events[0].Seq > after+1 {
		fmt.Fprintf(&b, "gap: %d event IDs unavailable after %s\n", rec.events[0].Seq-after-1, in.After)
	}
	b.WriteString("Timeline in observation order (+ms since start). Requests show outcomes. Chromium reports initiator types. Proximity does not imply cause.\n")
	var groups []diagnosticGroup
	count, next, more := 0, after, false
	for _, ev := range rec.events {
		last := max(ev.Seq, ev.LastSeq)
		if last <= after {
			continue
		}
		failure := timelineFailure(ev)
		if (len(in.Kinds) > 0 && !slices.Contains(in.Kinds, ev.Kind)) || (in.FailuresOnly && failure == "") {
			continue
		}
		if count == limit {
			more = true
			break
		}
		// A repeated console event can grow after a read. Report only
		// occurrences newer than the cursor and reference the latest one.
		ev.Count = max(1, ev.Count)
		if ev.Seq <= after {
			// Contiguous repeats are already counted in an int on the stored event.
			ev.Count = int(last - after) //nolint:gosec // bounded by ev.Count
		}
		ev.ID = formatDebugEventID(rec.epoch, rec.gen, last)
		line := timelineLine(rec, ev, scrub)
		// Reserve space for five compact groups, cursor and outer fence.
		if b.Len()+len(line)+1 > maxDiagnosticBytes-640 {
			more = true
			break
		}
		b.WriteString(line)
		b.WriteByte('\n')
		count++
		next = last
		if failure != "" {
			idx := slices.IndexFunc(groups, func(g diagnosticGroup) bool { return g.label == failure })
			if idx < 0 {
				idx = len(groups)
				groups = append(groups, diagnosticGroup{label: failure})
			}
			groups[idx].count += ev.Count
		}
	}
	if count == 0 {
		b.WriteString("(no matching events)\n")
	}
	slices.SortStableFunc(groups, func(a, b diagnosticGroup) int { return b.count - a.count })
	fmt.Fprintf(&b, "Failure groups on this page: %d\n", len(groups))
	for _, g := range groups[:min(5, len(groups))] {
		fmt.Fprintf(&b, "%s: %d\n", g.label, g.count)
	}
	if len(groups) > 5 {
		fmt.Fprintf(&b, "%d more groups omitted\n", len(groups)-5)
	}
	fmt.Fprintf(&b, "more: %t", more)
	if next > 0 {
		fmt.Fprintf(&b, "\nnext_after: %s", formatDebugEventID(rec.epoch, rec.gen, next))
	}
	return b.String()
}

func timelineLine(rec *debugRecording, ev DebugRecord, scrub func(string) string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s +%dms %s", ev.ID, ev.ObservedMS, ev.Kind)
	if ev.SubKind != "" {
		b.WriteString(":" + ev.SubKind)
	}
	if ev.FrameScope != "" {
		b.WriteString(" frame=" + ev.FrameScope)
	}
	short := func(s string) string {
		text, _ := clipConsoleUTF8Bytes(collapse(fence.Clean(scrub(s))), 140)
		return text
	}
	switch ev.Kind {
	case "network":
		id := "unavailable"
		if r := rec.reqByHop[ev.HopSeq]; r != nil {
			id = r.ID
		}
		fmt.Fprintf(&b, " request_id=%s %s", id, scrub(ev.Method))
		if ev.Status > 0 {
			fmt.Fprintf(&b, " status %d", ev.Status)
		}
		if ev.Error != "" {
			b.WriteString(" " + short(ev.Error))
		}
		fmt.Fprintf(&b, " %dms", ev.DurationMS)
		if ev.Initiator != "" {
			b.WriteString(" initiator=" + ev.Initiator)
		}
	case "console":
		b.WriteString(" [" + normalizeRecordContext(ev.Context) + "]")
		if ev.WorkerURL != "" {
			b.WriteString(" " + short(ev.WorkerURL))
		}
		b.WriteString(" " + short(ev.Message))
		if ev.Count > 1 {
			fmt.Fprintf(&b, " (x%d)", ev.Count)
		}
		if ev.LastSeq > ev.Seq {
			// browser_console identifies a coalesced row by its first occurrence.
			b.WriteString(" console_id=" + formatDebugEventID(rec.epoch, rec.gen, ev.Seq))
		}
		if len(ev.Frames) > 0 {
			frame := ev.Frames[0]
			frame.URL = short(frame.URL)
			frame.Function = short(frame.Function)
			b.WriteString(" stack=" + formatCaptureFrame(frame))
		}
	case "mark":
		b.WriteString(" " + short(debugText(ev.Label, scrub)))
	default:
		if ev.Message != "" {
			b.WriteString(" " + short(ev.Message))
		}
	}
	if ev.URL != "" {
		b.WriteString(" " + short(ev.URL))
	}
	return b.String()
}
