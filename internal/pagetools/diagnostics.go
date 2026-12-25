package pagetools

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/Oni-giri/browser-pier/internal/cdp"
	"github.com/Oni-giri/browser-pier/internal/fence"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

const (
	maxDiagnosticBytes  = 4000
	maxConsoleEvents    = 20
	maxConsoleFrames    = 3
	maxNetworkWaterfall = 20
	maxNetworkErrors    = 8
	maxNetworkSlow      = 6
	maxDiagnoseTimeline = 12
	maxDiagnoseConsole  = 6
	maxDiagURL          = 100
	maxTrustedDiagURL   = 180
	maxDiagMessage      = 160
	correlateWindowMS   = 2000.0
)

type DiagnosticTool struct{ Name, Description string }

func Diagnostics() []DiagnosticTool {
	return []DiagnosticTool{
		{"console", "Read captured console logs, info, debug, warnings, errors, exceptions, rejections and attributable dedicated/service worker failures with timestamps, repeat counts, bounded object previews, deeper generated stacks, filters and explicit coverage when a debug capture exists, or fall back to retained warnings, errors, exceptions and rejections otherwise. Sites may detect the read."},
		{"network", "List captured requests, WebSocket connections and SSE streams with IDs and optional url, method, status and resource_type filters when a debug capture exists, or fall back to completed document resource timings when no capture is active."},
		{"diagnose", "Read a filtered debug capture timeline with failure groups, request IDs and console stack locations. Without a capture, summarize the current document. Proximity does not imply cause. Sites may detect the read."},
		{"performance", "Read navigation and paint milestones, per-resource network phases (DNS, connect, TLS, TTFB, transfer, render-blocking), responsiveness metrics (LCP, CLS, INP, long tasks), and JS heap where measurable. Optional observe_ms (0-5000) adds a bounded live observation window; observers disconnect before returning."},
	}
}

// Read only numeric timings, fixed categories and bounded resource URLs from
// the isolated world; URLs are sanitized and scrubbed before rendering.
// Compare the start, not the completion, with the most recent hand-back.
const readTimings = `(since=>{
 const p=performance, origin=p.timeOrigin, n=p.getEntriesByType("navigation")[0],
 all=p.getEntriesByType("resource"), entries=all.slice(-250),
 kinds=["script","link","img","fetch","xmlhttprequest","css","iframe","video","audio"],
 paintNames=["first-paint","first-contentful-paint"];
 return {origin, available:true, limited:all.length>=250,
 nav:n && origin>since ? [n.responseStart,n.domContentLoadedEventEnd,n.loadEventEnd]:null,
 paints:(p.getEntriesByType("paint")||[]).filter(e=>paintNames.includes(e.name)&&e.startTime>0&&origin+e.startTime>since).map(e=>({name:e.name,start:e.startTime})),
 resources:entries.map((r,i)=>({id:i+1,start:r.startTime,status:r.responseStatus||0,
 duration:r.duration,kind:kinds.includes(r.initiatorType)?r.initiatorType:"other",
 url:typeof r.name==="string"&&r.name.length<=4096?r.name:"",
 cached:r.deliveryType==="cache"})).filter(r=>origin+r.start>since)}
})`

type paintTime struct {
	Name  string
	Start float64
}

type resourceTime struct {
	ID, Status            int
	Start                 float64
	FetchStart            float64 `json:"fetchStart,omitempty"`
	DomainLookupStart     float64 `json:"domainLookupStart,omitempty"`
	DomainLookupEnd       float64 `json:"domainLookupEnd,omitempty"`
	ConnectStart          float64 `json:"connectStart,omitempty"`
	ConnectEnd            float64 `json:"connectEnd,omitempty"`
	SecureConnectionStart float64 `json:"secureConnectionStart,omitempty"`
	RequestStart          float64 `json:"requestStart,omitempty"`
	ResponseStart         float64 `json:"responseStart,omitempty"`
	ResponseEnd           float64 `json:"responseEnd,omitempty"`
	Duration              float64
	TransferSize          int64  `json:"transferSize,omitempty"`
	EncodedBodySize       int64  `json:"encodedBodySize,omitempty"`
	DecodedBodySize       int64  `json:"decodedBodySize,omitempty"`
	DeliveryType          string `json:"deliveryType,omitempty"`
	Protocol              string `json:"protocol,omitempty"`
	RenderBlockingStatus  string `json:"renderBlockingStatus,omitempty"`
	Kind                  string
	URL                   string
	Cached                bool
	CrossOrigin           bool `json:"crossOrigin,omitempty"`
}

type observation struct {
	Origin             float64
	DocOrigin          string `json:"docOrigin,omitempty"`
	Available, Limited bool
	Nav                []float64
	Paints             []paintTime
	Resources          []resourceTime
	Console            *cdp.ConsoleCounts
	Perf               *perfMetrics `json:"perf,omitempty"`
}

func (t *Tools) Diagnostic(ctx context.Context, s sessions.Session, who Caller, name string) (string, error) {
	if name == "diagnose" {
		return t.Diagnose(ctx, s, who, DiagnoseIn{})
	}
	if name == "console" {
		return t.Console(ctx, s, who, ConsoleIn{})
	}
	if name == "performance" {
		return t.Performance(ctx, s, who, PerformanceIn{})
	}
	return t.diagnosticSnapshot(ctx, s, who, name)
}

func (t *Tools) diagnosticSnapshot(ctx context.Context, s sessions.Session, who Caller, name string) (string, error) {
	if s.Mode != profiles.ModeAPI {
		return "", &Error{Status: 409, Msg: "DevTools require API mode. Visual mode cannot attach to the page."}
	}
	if _, ok := t.devToolsProfile(ctx, s.Profile); !ok {
		return "", &Error{Status: 403, Msg: "DevTools are disabled for this profile."}
	}
	allow := toolsAllowList
	console := name == "console" || name == "diagnose"
	if console {
		allow = cdp.WithConsole(allow)
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	return runWith(ctx, t, s, who, allow, func(c *call) (string, error) {
		ctx := c.lease.Ctx
		changed := &Error{Status: 409, Msg: "Diagnostic unavailable. The active document or session may have changed."}
		if err := c.refresh(ctx); err != nil {
			return "", changed
		}
		since := s.CreatedAt
		if c.lease.DiagnosticsSince.After(since) {
			since = c.lease.DiagnosticsSince
		}
		var o observation
		expr := fmt.Sprintf("%s(%d)", readTimings, since.UnixMilli())
		if name == "console" {
			expr = "({origin:performance.timeOrigin})"
		}
		if err := c.tgt.Eval(ctx, c.world, expr, &o); err != nil || o.Origin <= 0 {
			return "", changed
		}
		if console {
			counts, err := c.tgt.ConsoleSummary(ctx, max(o.Origin, float64(since.UnixMilli())))
			if err == nil {
				o.Console = &counts
			}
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
		return fence.Wrap("browser "+name, body+"\n"+o.reportWithPolicy(name, prof.DevToolsOriginPolicy(), c.scrubProfile())), nil
	})
}

type diagnosticGroup struct {
	label   string
	count   int
	longest float64
}

func (o observation) report(name string) string {
	return o.reportWith(name, nil)
}

func (o observation) reportWith(name string, scrub func(string) string) string {
	return o.reportWithPolicy(name, profiles.DevToolsOriginPolicy{}, scrub)
}

func (o observation) reportWithPolicy(name string, policy profiles.DevToolsOriginPolicy, scrub func(string) string) string {
	if scrub == nil {
		scrub = func(s string) string { return s }
	}
	var b strings.Builder
	var groups []diagnosticGroup
	if name == "console" || name == "diagnose" {
		if c := o.Console; c == nil {
			b.WriteString("Console unavailable.\n")
		} else {
			fmt.Fprintln(&b, "Retained tab events only. Workers and older messages may be missing.")
			if c.Partial {
				fmt.Fprintln(&b, "Some events skipped.")
			}
			for _, g := range []diagnosticGroup{{"exceptions", c.Exceptions, 0}, {"promise rejections", c.Rejections, 0}, {"errors", c.Errors, 0}, {"warnings", c.Warnings, 0}} {
				if name == "console" {
					fmt.Fprintf(&b, "%s: %d\n", g.label, g.count)
				} else if g.count > 0 {
					groups = append(groups, g)
				}
			}
		}
		if name == "console" {
			lines, omitted := o.consoleEvents(scrub)
			appendBoundedSection(&b, "Recent console events:\n", lines, omitted, "events", maxDiagnosticBytes)
			return b.String()
		}
	}
	if !o.Available {
		b.WriteString("Resource timing unavailable.\n")
	} else {
		fmt.Fprintf(&b, "%d completed resource timings. Pending, cleared or evicted entries may be missing. Hidden status is unknown.\n", len(o.Resources))
		if o.Limited {
			fmt.Fprintln(&b, "Buffer may be full. Only the last 250 entries considered.")
		}
		if name == "performance" {
			o.appendPerformance(&b, scrub)
			return b.String()
		}
		index := map[string]int{}
		unknown := 0
		for _, r := range o.Resources {
			status := fmt.Sprintf("HTTP %d", r.Status)
			if r.Status < 100 || r.Status > 599 {
				status = "unknown"
				unknown++
			}
			if name == "diagnose" && (status == "unknown" || r.Status < 400) {
				continue
			}
			label := status + " " + resourceKind(r.Kind)
			i, ok := index[label]
			if !ok {
				i = len(groups)
				index[label] = i
				groups = append(groups, diagnosticGroup{label: label})
			}
			groups[i].count++
			groups[i].longest = max(groups[i].longest, cleanMS(r.Duration))
		}
		if name == "diagnose" {
			fmt.Fprintf(&b, "Unknown status: %d. Evidence cannot identify which action caused an error. Check the test server logs before retrying.\n", unknown)
		}
	}
	slices.SortStableFunc(groups, func(a, b diagnosticGroup) int { return b.count - a.count })
	limit := 30
	if name == "diagnose" {
		limit = 5
		if len(groups) == 0 {
			b.WriteString("No issues observed in available evidence.\n")
		}
	}
	for _, g := range groups[:min(limit, len(groups))] {
		fmt.Fprintf(&b, "%s: %d", g.label, g.count)
		if name == "network" {
			fmt.Fprintf(&b, ", longest %.0f ms", g.longest)
		}
		b.WriteByte('\n')
	}
	if len(groups) > limit {
		fmt.Fprintf(&b, "%d more groups omitted.\n", len(groups)-limit)
	}
	if name == "network" && o.Available {
		lines, omitted := o.networkWaterfall(policy, scrub)
		appendBoundedSection(&b, "Request waterfall (start offset, duration, outcome; durations may overlap):\n", lines, omitted, "requests", maxDiagnosticBytes)
	}
	if name == "diagnose" {
		o.appendDiagnoseEvidence(&b, policy, scrub)
	}
	return b.String()
}

func (o observation) paintMilestones() []paintTime {
	var fp, fcp *paintTime
	for _, p := range o.Paints {
		if math.IsNaN(p.Start) || math.IsInf(p.Start, 0) || p.Start <= 0 {
			continue
		}
		switch p.Name {
		case "first-paint":
			if fp == nil {
				v := p
				fp = &v
			}
		case "first-contentful-paint":
			if fcp == nil {
				v := p
				fcp = &v
			}
		}
	}
	var out []paintTime
	if fp != nil {
		out = append(out, *fp)
	}
	if fcp != nil {
		out = append(out, *fcp)
	}
	return out
}

func (o observation) consoleEvents(scrub func(string) string) ([]string, int) {
	if o.Console == nil || len(o.Console.Events) == 0 {
		return nil, 0
	}
	type indexedEvent struct {
		idx int
		ev  cdp.ConsoleEvent
	}
	items := make([]indexedEvent, len(o.Console.Events))
	for i, ev := range o.Console.Events {
		items[i] = indexedEvent{idx: i, ev: ev}
	}
	slices.SortStableFunc(items, func(a, b indexedEvent) int {
		if c := cmp.Compare(a.ev.Timestamp, b.ev.Timestamp); c != 0 {
			return c
		}
		return cmp.Compare(a.idx, b.idx)
	})
	omitted := 0
	if len(items) > maxConsoleEvents {
		omitted = len(items) - maxConsoleEvents
		items = items[omitted:]
	}
	lines := make([]string, 0, len(items))
	for _, it := range items {
		lines = append(lines, formatConsoleEvent(o.Origin, it.ev, scrub))
	}
	return lines, omitted
}

type indexedResource struct {
	idx   int
	id    int
	start float64
	dur   float64
	end   float64
	r     resourceTime
}

func (o observation) networkWaterfall(policy profiles.DevToolsOriginPolicy, scrub func(string) string) ([]string, int) {
	if len(o.Resources) == 0 {
		return nil, 0
	}
	all := make([]indexedResource, len(o.Resources))
	for i, r := range o.Resources {
		id := r.ID
		if id <= 0 {
			id = i + 1
		}
		start, dur := cleanMS(r.Start), cleanMS(r.Duration)
		all[i] = indexedResource{idx: i, id: id, start: start, dur: dur, end: start + dur, r: r}
	}
	selected := all
	omitted := 0
	if len(all) > maxNetworkWaterfall {
		picked := make([]bool, len(all))
		chosen := 0
		order := make([]int, len(all))
		for i := range all {
			order[i] = i
		}
		// Prioritize HTTP error requests (most recent completion first).
		errs := slices.Clone(order)
		slices.SortStableFunc(errs, func(a, b int) int {
			if c := cmp.Compare(all[b].end, all[a].end); c != 0 {
				return c
			}
			if c := cmp.Compare(all[b].id, all[a].id); c != 0 {
				return c
			}
			return cmp.Compare(all[b].idx, all[a].idx)
		})
		for _, i := range errs {
			if chosen >= maxNetworkErrors {
				break
			}
			if all[i].r.Status >= 400 && all[i].r.Status <= 599 {
				picked[i] = true
				chosen++
			}
		}
		// Prioritize slowest resources next.
		slow := slices.Clone(order)
		slices.SortStableFunc(slow, func(a, b int) int {
			if c := cmp.Compare(all[b].dur, all[a].dur); c != 0 {
				return c
			}
			if c := cmp.Compare(all[a].id, all[b].id); c != 0 {
				return c
			}
			return cmp.Compare(all[a].idx, all[b].idx)
		})
		slowAdded := 0
		for _, i := range slow {
			if slowAdded >= maxNetworkSlow || chosen >= maxNetworkWaterfall {
				break
			}
			if !picked[i] {
				picked[i] = true
				chosen++
				slowAdded++
			}
		}
		// Fill remaining slots with most recent starts.
		recent := slices.Clone(order)
		slices.SortStableFunc(recent, func(a, b int) int {
			if c := cmp.Compare(all[b].start, all[a].start); c != 0 {
				return c
			}
			if c := cmp.Compare(all[b].id, all[a].id); c != 0 {
				return c
			}
			return cmp.Compare(all[b].idx, all[a].idx)
		})
		for _, i := range recent {
			if chosen >= maxNetworkWaterfall {
				break
			}
			if !picked[i] {
				picked[i] = true
				chosen++
			}
		}
		selected = make([]indexedResource, 0, chosen)
		for i, ok := range picked {
			if ok {
				selected = append(selected, all[i])
			}
		}
		omitted = len(all) - len(selected)
	}
	slices.SortStableFunc(selected, func(a, b indexedResource) int {
		if c := cmp.Compare(a.start, b.start); c != 0 {
			return c
		}
		if c := cmp.Compare(a.id, b.id); c != 0 {
			return c
		}
		return cmp.Compare(a.idx, b.idx)
	})
	lines := make([]string, 0, len(selected))
	for _, it := range selected {
		lines = append(lines, formatNetworkRow(it.r, policy, scrub))
	}
	return lines, omitted
}

func (o observation) appendDiagnoseEvidence(b *strings.Builder, policy profiles.DevToolsOriginPolicy, scrub func(string) string) {
	var failed []indexedResource
	if o.Available {
		for i, r := range o.Resources {
			if r.Status < 400 || r.Status > 599 {
				continue
			}
			id := r.ID
			if id <= 0 {
				id = i + 1
			}
			start, dur := cleanMS(r.Start), cleanMS(r.Duration)
			failed = append(failed, indexedResource{idx: i, id: id, start: start, dur: dur, end: start + dur, r: r})
		}
	}
	type timedConsole struct {
		idx  int
		at   float64
		ev   cdp.ConsoleEvent
		note string
	}
	var timed []timedConsole
	var untimed []cdp.ConsoleEvent
	if o.Console != nil {
		for i, ev := range o.Console.Events {
			validTS := !math.IsNaN(ev.Timestamp) && !math.IsInf(ev.Timestamp, 0)
			if o.Origin > 0 {
				if validTS && ev.Timestamp >= o.Origin {
					timed = append(timed, timedConsole{idx: i, at: cleanMS(ev.Timestamp - o.Origin), ev: ev})
				}
			} else {
				untimed = append(untimed, ev)
			}
		}
	}
	if len(failed) > 0 || len(timed) > 0 {
		slices.SortStableFunc(timed, func(a, b timedConsole) int {
			if c := cmp.Compare(a.at, b.at); c != 0 {
				return c
			}
			return cmp.Compare(a.idx, b.idx)
		})
		omittedConsole := 0
		if len(timed) > maxDiagnoseConsole {
			omittedConsole = len(timed) - maxDiagnoseConsole
			timed = timed[omittedConsole:]
		}
		pinned := make([]bool, len(failed))
		for i := range timed {
			best := -1
			bestDist := math.Inf(1)
			bestAfter := false
			for j, fr := range failed {
				dist := math.Abs(timed[i].at - fr.end)
				if dist > correlateWindowMS {
					continue
				}
				after := timed[i].at >= fr.end
				if best < 0 || dist < bestDist ||
					(dist == bestDist && after && !bestAfter) ||
					(dist == bestDist && after == bestAfter && fr.id < failed[best].id) {
					best = j
					bestDist = dist
					bestAfter = after
				}
			}
			if best >= 0 {
				pinned[best] = true
				fr := failed[best]
				delta := timed[i].at - fr.end
				rounded := math.Round(math.Abs(delta))
				switch {
				case rounded == 0:
					timed[i].note = fmt.Sprintf("near failed request #%d completion", fr.id)
				case delta > 0:
					timed[i].note = fmt.Sprintf("%.0f ms after failed request #%d", rounded, fr.id)
				default:
					timed[i].note = fmt.Sprintf("%.0f ms before failed request #%d completed", rounded, fr.id)
				}
			}
		}
		reqBudget := max(0, maxDiagnoseTimeline-len(timed))
		picked := make([]bool, len(failed))
		chosen := 0
		for i, p := range pinned {
			if p && chosen < reqBudget {
				picked[i] = true
				chosen++
			}
		}
		if chosen < reqBudget {
			order := make([]int, len(failed))
			for i := range failed {
				order[i] = i
			}
			slices.SortStableFunc(order, func(a, b int) int {
				if c := cmp.Compare(failed[b].end, failed[a].end); c != 0 {
					return c
				}
				if c := cmp.Compare(failed[b].id, failed[a].id); c != 0 {
					return c
				}
				return cmp.Compare(failed[b].idx, failed[a].idx)
			})
			for _, i := range order {
				if chosen >= reqBudget {
					break
				}
				if !picked[i] {
					picked[i] = true
					chosen++
				}
			}
		}
		type timelineEntry struct {
			at        float64
			kindOrder int
			id        int
			idx       int
			line      string
		}
		entries := make([]timelineEntry, 0, chosen+len(timed))
		for i, ok := range picked {
			if ok {
				fr := failed[i]
				entries = append(entries, timelineEntry{
					at:        fr.end,
					kindOrder: 0,
					id:        fr.id,
					idx:       fr.idx,
					line:      formatDiagnoseReq(fr, policy, scrub),
				})
			}
		}
		for _, ce := range timed {
			entries = append(entries, timelineEntry{
				at:        ce.at,
				kindOrder: 1,
				idx:       ce.idx,
				line:      formatDiagnoseConsole(ce.at, ce.ev, ce.note, scrub),
			})
		}
		slices.SortStableFunc(entries, func(a, b timelineEntry) int {
			if c := cmp.Compare(a.at, b.at); c != 0 {
				return c
			}
			if c := cmp.Compare(a.kindOrder, b.kindOrder); c != 0 {
				return c
			}
			if c := cmp.Compare(a.id, b.id); c != 0 {
				return c
			}
			return cmp.Compare(a.idx, b.idx)
		})
		lines := make([]string, len(entries))
		for i, e := range entries {
			lines[i] = e.line
		}
		omitted := omittedConsole + (len(failed) - chosen)
		appendBoundedSection(b, "Timeline on this document (ordered by time; proximity does not imply cause):\n", lines, omitted, "timeline entries", maxDiagnosticBytes)
	}
	if len(untimed) > 0 {
		omitted := 0
		if len(untimed) > maxDiagnoseConsole {
			omitted = len(untimed) - maxDiagnoseConsole
			untimed = untimed[omitted:]
		}
		lines := make([]string, len(untimed))
		for i, ev := range untimed {
			lines[i] = formatConsoleEvent(0, ev, scrub)
		}
		appendBoundedSection(b, "Recent console events:\n", lines, omitted, "events", maxDiagnosticBytes)
	}
}

func appendBoundedSection(b *strings.Builder, header string, lines []string, priorOmitted int, noun string, limit int) {
	omission := func(n int) string {
		if n <= 0 {
			return ""
		}
		return fmt.Sprintf("%d more %s omitted.\n", n, noun)
	}
	if len(lines) == 0 {
		if msg := omission(priorOmitted); msg != "" && b.Len()+len(msg) <= limit {
			b.WriteString(msg)
		}
		return
	}
	firstRem := priorOmitted + len(lines) - 1
	if b.Len()+len(header)+len(lines[0])+1+len(omission(firstRem)) > limit {
		if msg := omission(priorOmitted + len(lines)); msg != "" && b.Len()+len(msg) <= limit {
			b.WriteString(msg)
		}
		return
	}
	b.WriteString(header)
	for i, line := range lines {
		rem := priorOmitted + len(lines) - i - 1
		if b.Len()+len(line)+1+len(omission(rem)) > limit {
			b.WriteString(omission(priorOmitted + len(lines) - i))
			return
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	if msg := omission(priorOmitted); msg != "" {
		b.WriteString(msg)
	}
}

func cleanMS(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0
	}
	return v
}

func resourceKind(k string) string {
	if k == "" {
		return "other"
	}
	return k
}

func resourceOutcome(status int) string {
	if status >= 100 && status <= 599 {
		return fmt.Sprintf("status %d", status)
	}
	if status == 0 {
		return "status 0 (unknown)"
	}
	return "unknown"
}

func formatURL(raw string, scrub func(string) string) string {
	if raw == "" {
		return ""
	}
	return capText(collapse(debugURL(raw, scrub)), maxDiagURL)
}

func formatURLWithPolicy(raw string, policy profiles.DevToolsOriginPolicy, scrub func(string) string) string {
	if raw == "" {
		return ""
	}
	if !policy.AllowsURL(raw) {
		return formatURL(raw, scrub)
	}
	return capText(collapse(debugURLWithPolicy(raw, policy, scrub, maxTrustedDiagURL)), maxTrustedDiagURL)
}

func formatMsg(raw string, scrub func(string) string) string {
	s := collapse(debugText(raw, scrub))
	if s == "" {
		return "(no message)"
	}
	return capText(s, maxDiagMessage)
}

func formatKind(kind string, scrub func(string) string) string {
	switch kind {
	case "exception", "rejection", "error", "warning", "assert":
		return kind
	case "":
		return "event"
	default:
		s := capText(collapse(debugText(kind, scrub)), 32)
		if s == "" {
			return "event"
		}
		return s
	}
}

func formatFrames(frames []cdp.ConsoleFrame, scrub func(string) string) string {
	var parts []string
	for _, fr := range frames {
		if len(parts) >= maxConsoleFrames {
			break
		}
		u := formatURL(fr.URL, scrub)
		if u == "" {
			continue
		}
		if fr.Line > 0 {
			if fr.Column > 0 {
				u = fmt.Sprintf("%s:%d:%d", u, fr.Line, fr.Column)
			} else {
				u = fmt.Sprintf("%s:%d", u, fr.Line)
			}
		}
		parts = append(parts, u)
	}
	return strings.Join(parts, " <- ")
}

func formatConsoleEvent(origin float64, ev cdp.ConsoleEvent, scrub func(string) string) string {
	var b strings.Builder
	if origin > 0 && !math.IsNaN(ev.Timestamp) && !math.IsInf(ev.Timestamp, 0) && ev.Timestamp >= origin {
		fmt.Fprintf(&b, "+%.0f ms ", cleanMS(ev.Timestamp-origin))
	}
	b.WriteString(formatKind(ev.Kind, scrub))
	b.WriteByte(' ')
	b.WriteString(formatMsg(ev.Message, scrub))
	if loc := formatFrames(ev.Frames, scrub); loc != "" {
		b.WriteString(" @ ")
		b.WriteString(loc)
	}
	return b.String()
}

func formatNetworkRow(r resourceTime, policy profiles.DevToolsOriginPolicy, scrub func(string) string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "+%.0f ms %.0f ms %s %s", cleanMS(r.Start), cleanMS(r.Duration), resourceKind(r.Kind), resourceOutcome(r.Status))
	if r.Cached {
		b.WriteString(" (cache)")
	}
	if u := formatURLWithPolicy(r.URL, policy, scrub); u != "" {
		b.WriteByte(' ')
		b.WriteString(u)
	}
	return b.String()
}

func formatDiagnoseReq(fr indexedResource, policy profiles.DevToolsOriginPolicy, scrub func(string) string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "+%.0f ms request #%d %s %s (start +%.0f ms, %.0f ms", fr.end, fr.id, resourceKind(fr.r.Kind), resourceOutcome(fr.r.Status), fr.start, fr.dur)
	if fr.r.Cached {
		b.WriteString(", cache")
	}
	b.WriteByte(')')
	if u := formatURLWithPolicy(fr.r.URL, policy, scrub); u != "" {
		b.WriteByte(' ')
		b.WriteString(u)
	}
	return b.String()
}

func formatDiagnoseConsole(at float64, ev cdp.ConsoleEvent, note string, scrub func(string) string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "+%.0f ms console %s %s", at, formatKind(ev.Kind, scrub), formatMsg(ev.Message, scrub))
	if loc := formatFrames(ev.Frames, scrub); loc != "" {
		b.WriteString(" @ ")
		b.WriteString(loc)
	}
	if note != "" {
		b.WriteString(" (")
		b.WriteString(note)
		b.WriteByte(')')
	}
	return b.String()
}
