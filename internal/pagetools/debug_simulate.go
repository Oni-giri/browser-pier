package pagetools

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Oni-giri/browser-pier/internal/cdp"
	"github.com/Oni-giri/browser-pier/internal/fence"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

const (
	// MinSimulateViewportWidth and MinSimulateViewportHeight are the smallest
	// CSS viewport dimensions accepted by browser_simulate.
	MinSimulateViewportWidth  = 200
	MinSimulateViewportHeight = 200
	// MaxSimulateViewportWidth and MaxSimulateViewportHeight cap CSS viewport
	// overrides to prevent excessive renderer memory allocations.
	MaxSimulateViewportWidth  = 3840
	MaxSimulateViewportHeight = 2160
	// MaxSimulateLatencyMS bounds added network latency (30 seconds).
	MaxSimulateLatencyMS = 30000
	// MaxSimulateThroughputKbps bounds download and upload throttling (1 Gbps).
	MaxSimulateThroughputKbps = 1000000

	simulateCallTimeout = 5 * time.Second
)

// ViewportIn specifies CSS viewport dimensions for browser_simulate without
// changing mobile/touch flags, device scale factor, or browser identity.
type ViewportIn struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// SimulateIn is the input for browser_simulate / POST /api/sessions/{id}/simulate.
// Identity-altering overrides (User-Agent, mobile, deviceScaleFactor, locale,
// timezone, geolocation) are intentionally absent.
type SimulateIn struct {
	// Reset restores viewport and network overrides to normal and restores
	// cache/service-worker controls to the recording's start baseline.
	Reset bool `json:"reset,omitempty"`
	// Viewport sets CSS viewport width and height on the recorded tab.
	Viewport *ViewportIn `json:"viewport,omitempty"`
	// ResetViewport clears only the viewport override back to the profile display.
	ResetViewport bool `json:"reset_viewport,omitempty"`
	// Offline toggles offline network emulation on the recorded tab.
	Offline *bool `json:"offline,omitempty"`
	// LatencyMS sets minimum added network latency in ms (0..30000).
	LatencyMS *int `json:"latency_ms,omitempty"`
	// DownloadKbps caps download throughput in kbps (0 = unlimited, 1..1000000).
	DownloadKbps *int `json:"download_kbps,omitempty"`
	// UploadKbps caps upload throughput in kbps (0 = unlimited, 1..1000000).
	UploadKbps *int `json:"upload_kbps,omitempty"`
	// ResetNetwork resets offline, latency_ms, download_kbps and upload_kbps.
	ResetNetwork bool `json:"reset_network,omitempty"`
	// DisableCache coordinates Network.setCacheDisabled on the active recording.
	DisableCache *bool `json:"disable_cache,omitempty"`
	// BypassServiceWorker coordinates Network.setBypassServiceWorker on the active recording.
	BypassServiceWorker *bool `json:"bypass_service_worker,omitempty"`
}

func (in SimulateIn) hasNonResetFields() bool {
	return in.Viewport != nil ||
		in.ResetViewport ||
		in.Offline != nil ||
		in.LatencyMS != nil ||
		in.DownloadKbps != nil ||
		in.UploadKbps != nil ||
		in.ResetNetwork ||
		in.DisableCache != nil ||
		in.BypassServiceWorker != nil
}

func (in SimulateIn) validate() error {
	if in.Reset {
		if in.hasNonResetFields() {
			return &Error{Status: http.StatusBadRequest, Msg: "reset cannot be combined with other simulation fields"}
		}
		return nil
	}
	if !in.hasNonResetFields() {
		return &Error{Status: http.StatusBadRequest, Msg: "simulate: specify reset or at least one setting (viewport, reset_viewport, offline, latency_ms, download_kbps, upload_kbps, reset_network, disable_cache, bypass_service_worker)"}
	}
	if in.Viewport != nil && in.ResetViewport {
		return &Error{Status: http.StatusBadRequest, Msg: "viewport and reset_viewport cannot be combined"}
	}
	if in.Viewport != nil {
		w, h := in.Viewport.Width, in.Viewport.Height
		if w < MinSimulateViewportWidth || w > MaxSimulateViewportWidth || h < MinSimulateViewportHeight || h > MaxSimulateViewportHeight {
			return &Error{
				Status: http.StatusBadRequest,
				Msg: fmt.Sprintf("viewport: width and height must be between %dx%d and %dx%d",
					MinSimulateViewportWidth, MinSimulateViewportHeight, MaxSimulateViewportWidth, MaxSimulateViewportHeight),
			}
		}
	}
	if in.ResetNetwork && (in.Offline != nil || in.LatencyMS != nil || in.DownloadKbps != nil || in.UploadKbps != nil) {
		return &Error{Status: http.StatusBadRequest, Msg: "reset_network cannot be combined with offline, latency_ms, download_kbps or upload_kbps"}
	}
	if in.LatencyMS != nil && (*in.LatencyMS < 0 || *in.LatencyMS > MaxSimulateLatencyMS) {
		return &Error{Status: http.StatusBadRequest, Msg: fmt.Sprintf("latency_ms: want 0 to %d", MaxSimulateLatencyMS)}
	}
	if in.DownloadKbps != nil && (*in.DownloadKbps < 0 || *in.DownloadKbps > MaxSimulateThroughputKbps) {
		return &Error{Status: http.StatusBadRequest, Msg: fmt.Sprintf("download_kbps: want 0 (unlimited) to %d", MaxSimulateThroughputKbps)}
	}
	if in.UploadKbps != nil && (*in.UploadKbps < 0 || *in.UploadKbps > MaxSimulateThroughputKbps) {
		return &Error{Status: http.StatusBadRequest, Msg: fmt.Sprintf("upload_kbps: want 0 (unlimited) to %d", MaxSimulateThroughputKbps)}
	}
	return nil
}

// Simulate applies or resets viewport, offline, latency, throughput, cache, and
// service-worker overrides on an active debugging recording's selected tab.
func (t *Tools) Simulate(ctx context.Context, s sessions.Session, who Caller, in SimulateIn) (string, error) {
	if err := in.validate(); err != nil {
		return "", err
	}
	if s.Mode != profiles.ModeAPI {
		return "", &Error{Status: http.StatusConflict, Msg: "DevTools require API mode. Visual mode cannot attach to the page."}
	}
	if !t.devToolsEnabled(ctx, s.Profile) {
		return "", &Error{Status: http.StatusForbidden, Msg: "DevTools are disabled for this profile."}
	}
	if s.State == sessions.NeedsHelp {
		return "", &Error{Status: http.StatusConflict, Msg: sessions.ErrHandedOver.Error()}
	}
	if s.State != sessions.Running {
		return "", &Error{Status: http.StatusConflict, Msg: "the session is " + string(s.State) + ", not running"}
	}

	// ReadLease serializes with page calls, re-verifies token revocation, and
	// cancels immediately on human takeover, handoff, hold, or stop without
	// imposing the 5-second agentQuiet lockout.
	lease, err := t.m.ReadLease(ctx, s.ID, who.TokenID)
	if err != nil {
		return "", leaseError(err)
	}
	defer lease.Release()

	if !t.devToolsEnabled(lease.Ctx, s.Profile) {
		return "", &Error{Status: http.StatusForbidden, Msg: "DevTools are disabled for this profile."}
	}

	ds := t.debug
	key := debugKey{sessionID: s.ID, tokenID: who.TokenID}
	ds.mu.Lock()
	ds.pruneExpiredLocked(ds.now())
	rec, ok := ds.records[key]
	if !ok || rec.state != debugActive || rec.stream == nil {
		msg := inactiveDebugMsg(rec, ok)
		ds.mu.Unlock()
		return "", &Error{Status: http.StatusConflict, Msg: msg}
	}
	stream := rec.stream
	epoch := rec.epoch
	ds.mu.Unlock()

	upd := cdp.DebugSimulationUpdate{
		Reset:               in.Reset,
		ResetViewport:       in.ResetViewport,
		Offline:             in.Offline,
		LatencyMS:           in.LatencyMS,
		DownloadKbps:        in.DownloadKbps,
		UploadKbps:          in.UploadKbps,
		ResetNetwork:        in.ResetNetwork,
		DisableCache:        in.DisableCache,
		BypassServiceWorker: in.BypassServiceWorker,
	}
	if in.Viewport != nil {
		w, h := in.Viewport.Width, in.Viewport.Height
		upd.ViewportWidth = &w
		upd.ViewportHeight = &h
	}

	callCtx, cancel := context.WithTimeout(lease.Ctx, simulateCallTimeout)
	effective, applyErr := stream.ApplySimulation(callCtx, upd)
	cancel()

	// If the caller goes away after Chromium accepted the update, keep the
	// recording and timeline consistent with the browser anyway. The token
	// and session are checked again before returning any result.
	scrub := ds.scrubFunc(s.Profile)
	subKind := "apply"
	if in.Reset {
		subKind = "reset"
	}
	summary := formatSimulationSummary(effective)
	if applyErr != nil {
		subKind = "failed"
		summary = "last confirmed settings: " + summary
	}

	ds.mu.Lock()
	now := ds.now()
	ds.pruneExpiredLocked(now)
	rec, ok = ds.records[key]
	if !ok || rec.epoch != epoch || rec.state != debugActive {
		msg := inactiveDebugMsg(rec, ok)
		ds.mu.Unlock()
		if lease.Ctx.Err() != nil {
			return "", leaseError(context.Cause(lease.Ctx))
		}
		return "", &Error{Status: http.StatusConflict, Msg: msg}
	}
	syncRecordingSimLocked(rec, effective, in)
	ev, stored := ds.appendRecordLocked(rec, DebugRecord{
		Kind:    "simulate",
		SubKind: subKind,
		Message: summary,
	}, now)
	var hooks []DebugRecordHook
	if stored {
		hooks = ds.hooksSnapshotLocked()
	}
	body := renderSimulateBodyLocked(rec, ev, stored, scrub)
	ds.mu.Unlock()

	if stored {
		for _, h := range hooks {
			h.OnRecord(s.ID, s.Profile, ev)
		}
	}
	if lease.Ctx.Err() != nil {
		return "", leaseError(context.Cause(lease.Ctx))
	}
	if !t.devToolsEnabled(lease.Ctx, s.Profile) {
		return "", &Error{Status: http.StatusForbidden, Msg: "DevTools are disabled for this profile."}
	}
	if applyErr != nil {
		switch {
		case errors.Is(applyErr, cdp.ErrSimulationClosed):
			return "", &Error{Status: http.StatusConflict, Msg: "debug recording stopped during simulation"}
		case errors.Is(applyErr, cdp.ErrClosed):
			return "", &Error{Status: http.StatusBadGateway, Msg: "couldn't reach the browser"}
		case errors.Is(applyErr, context.DeadlineExceeded):
			return "", errUnresponsive
		default:
			return "", &Error{Status: http.StatusBadGateway, Msg: "couldn't apply simulation overrides"}
		}
	}
	if in.Reset {
		t.m.NoteFor(ctx, s.ID, who.Agent, "Reset simulation overrides")
	} else {
		t.m.NoteFor(ctx, s.ID, who.Agent, "Updated simulation overrides")
	}
	return fence.Wrap("browser simulate", body), nil
}

// SimulateStatus returns the current effective simulation state for the calling
// token's debugging recording on session s without mutating anything.
func (t *Tools) SimulateStatus(ctx context.Context, s sessions.Session, who Caller) (string, error) {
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
	ds.mu.Lock()
	now := ds.now()
	ds.pruneExpiredLocked(now)
	key := debugKey{sessionID: s.ID, tokenID: who.TokenID}
	rec, ok := ds.records[key]
	if !ok {
		ds.mu.Unlock()
		return fence.Wrap("browser simulate", "state: none\nNo active or retained debug recording for this agent on this session."), nil
	}
	body := renderSimulateStatusLocked(rec)
	ds.mu.Unlock()
	return fence.Wrap("browser simulate", body), nil
}

func inactiveDebugMsg(rec *debugRecording, ok bool) string {
	if ok && rec != nil && rec.state == debugIntervened {
		return "debug recording stopped due to human takeover; start a new recording explicitly"
	}
	return "no active debug recording on this session; start one with browser_debug (action: start)"
}

func syncRecordingSimLocked(rec *debugRecording, effective cdp.DebugSimulationState, in SimulateIn) {
	rec.sim = effective
	rec.disableCache = effective.CacheDisabled
	rec.bypassSW = effective.BypassServiceWorker
	if effective.HasViewport() || (effective.Unconfirmed && in.Viewport != nil) {
		rec.viewportTouched = true
	}
	if effective.HasNetwork() || (effective.Unconfirmed && (in.Offline != nil || in.LatencyMS != nil || in.DownloadKbps != nil || in.UploadKbps != nil)) {
		rec.networkTouched = true
	}
	if effective.CacheDisabled || (in.DisableCache != nil && *in.DisableCache) {
		rec.cacheTouched = true
	}
	if effective.BypassServiceWorker || (in.BypassServiceWorker != nil && *in.BypassServiceWorker) {
		rec.swBypassTouched = true
	}
}

func formatKbps(kbps int) string {
	if kbps <= 0 {
		return "unlimited"
	}
	return fmt.Sprintf("%dkbps", kbps)
}

func formatSimulationSummary(st cdp.DebugSimulationState) string {
	vp := "original"
	if st.HasViewport() {
		vp = fmt.Sprintf("%dx%d", st.ViewportWidth, st.ViewportHeight)
	}
	return fmt.Sprintf("viewport=%s offline=%t latency=%dms download=%s upload=%s cache_disabled=%t sw_bypass=%t",
		vp, st.Offline, st.LatencyMS, formatKbps(st.DownloadKbps), formatKbps(st.UploadKbps), st.CacheDisabled, st.BypassServiceWorker)
}

func simulationCoordinationNote(st cdp.DebugSimulationState) string {
	if !st.HasNetwork() {
		return ""
	}
	switch {
	case !st.CacheDisabled && !st.BypassServiceWorker:
		return "note: HTTP cache is enabled and service workers are active; cached or service-worker responses may bypass network emulation (set disable_cache or bypass_service_worker to isolate network failures)."
	case !st.CacheDisabled:
		return "note: HTTP cache is enabled; cached responses may bypass network emulation (set disable_cache: true to isolate network failures)."
	case !st.BypassServiceWorker:
		return "note: service workers are active; service-worker responses may bypass network emulation (set bypass_service_worker: true to isolate network failures)."
	default:
		return ""
	}
}

func writeSimulationFields(b *strings.Builder, rec *debugRecording) {
	st := rec.sim
	if rec.state != debugActive {
		if rec.cacheRestore {
			st.CacheDisabled = false
		}
		if rec.swBypassRestore {
			st.BypassServiceWorker = false
		}
		if rec.viewportRestore {
			st.ViewportWidth = 0
			st.ViewportHeight = 0
		}
		if rec.networkRestore {
			st.Offline = false
			st.LatencyMS = 0
			st.DownloadKbps = 0
			st.UploadKbps = 0
		}
	}
	fmt.Fprintf(b, "recording: %s\n", rec.epoch)
	fmt.Fprintf(b, "state: %s\n", rec.state)
	fmt.Fprintf(b, "generation: %d\n", rec.gen)
	fmt.Fprintf(b, "tab: %s\n", rec.tabID)
	writeSimulationWarning(b, rec)
	if st.HasViewport() {
		fmt.Fprintf(b, "viewport: %dx%d (override; identity unchanged)", st.ViewportWidth, st.ViewportHeight)
	} else {
		b.WriteString("viewport: original")
	}
	if rec.viewportTouched && rec.state != debugActive {
		fmt.Fprintf(b, " (restored: %t)", rec.viewportRestore)
	}
	b.WriteByte('\n')
	fmt.Fprintf(b, "offline: %t\n", st.Offline)
	fmt.Fprintf(b, "latency_ms: %d\n", st.LatencyMS)
	fmt.Fprintf(b, "download_kbps: %s\n", formatKbps(st.DownloadKbps))
	fmt.Fprintf(b, "upload_kbps: %s", formatKbps(st.UploadKbps))
	if rec.networkTouched && rec.state != debugActive {
		fmt.Fprintf(b, " (restored: %t)", rec.networkRestore)
	}
	b.WriteByte('\n')
	fmt.Fprintf(b, "cache_disabled: %t", st.CacheDisabled)
	if (rec.disableCache || rec.cacheTouched) && rec.state != debugActive {
		fmt.Fprintf(b, " (restored: %t)", rec.cacheRestore)
	}
	b.WriteByte('\n')
	fmt.Fprintf(b, "service_worker_bypass: %t", st.BypassServiceWorker)
	if (rec.bypassSW || rec.swBypassTouched) && rec.state != debugActive {
		fmt.Fprintf(b, " (restored: %t)", rec.swBypassRestore)
	}
	if rec.state == debugActive {
		if note := simulationCoordinationNote(st); note != "" {
			b.WriteByte('\n')
			b.WriteString(note)
		}
	}
}

func renderSimulateStatusLocked(rec *debugRecording) string {
	var b strings.Builder
	writeSimulationFields(&b, rec)
	return b.String()
}

func renderSimulateBodyLocked(rec *debugRecording, ev DebugRecord, stored bool, scrub func(string) string) string {
	var b strings.Builder
	writeSimulationFields(&b, rec)
	if stored {
		fmt.Fprintf(&b, "\nevent_id: %s\n---\n%s", ev.ID, formatDebugRecordLine(ev, scrub))
	} else {
		b.WriteString("\n---\n(simulation event dropped: recording byte limit reached)")
	}
	return b.String()
}

func writeSimulationWarning(b *strings.Builder, rec *debugRecording) {
	if rec.sim.Unconfirmed && rec.state == debugActive {
		b.WriteString("simulation: unconfirmed after a failed change. Showing last acknowledged settings. Retry reset or stop the recording.\n")
	}
}

func appendDebugSimulationHeader(b *strings.Builder, rec *debugRecording) {
	writeSimulationWarning(b, rec)
	if rec.viewportTouched || rec.sim.HasViewport() {
		if rec.sim.HasViewport() {
			fmt.Fprintf(b, "viewport_override: %dx%d", rec.sim.ViewportWidth, rec.sim.ViewportHeight)
		} else {
			b.WriteString("viewport_override: original")
		}
		if rec.state != debugActive {
			fmt.Fprintf(b, " (restored: %t)", rec.viewportRestore)
		}
		b.WriteByte('\n')
	}
	if rec.networkTouched || rec.sim.HasNetwork() {
		fmt.Fprintf(b, "network_override: offline=%t latency=%dms download=%s upload=%s",
			rec.sim.Offline, rec.sim.LatencyMS, formatKbps(rec.sim.DownloadKbps), formatKbps(rec.sim.UploadKbps))
		if rec.state != debugActive {
			fmt.Fprintf(b, " (restored: %t)", rec.networkRestore)
		}
		b.WriteByte('\n')
	}
}
