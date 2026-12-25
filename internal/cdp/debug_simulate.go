package cdp

import (
	"context"
	"encoding/json"
	"errors"
)

// ErrSimulationClosed indicates the debug stream is already stopped, detached,
// or closed and cannot accept new simulation overrides.
var ErrSimulationClosed = errors.New("debug stream closed")

var (
	clearDeviceMetricsParams = []byte(`{}`)
	resetNetworkCondsParams  = []byte(`{"offline":false,"latency":0,"downloadThroughput":-1,"uploadThroughput":-1}`)
)

// DebugSimulationState is the current effective viewport, network, cache, and
// service-worker override state on one active DebugStream target.
type DebugSimulationState struct {
	ViewportWidth       int
	ViewportHeight      int
	Offline             bool
	LatencyMS           int
	DownloadKbps        int
	UploadKbps          int
	CacheDisabled       bool
	BypassServiceWorker bool
	Unconfirmed         bool // at least one change or rollback lacks confirmation
}

// HasViewport reports whether a CSS viewport dimension override is active.
func (st DebugSimulationState) HasViewport() bool {
	return st.ViewportWidth > 0 && st.ViewportHeight > 0
}

// HasNetwork reports whether any network condition override (offline, latency,
// or download/upload throttling) is active.
func (st DebugSimulationState) HasNetwork() bool {
	return st.Offline || st.LatencyMS > 0 || st.DownloadKbps > 0 || st.UploadKbps > 0
}

// SameViewport reports whether two states have identical viewport settings.
func (st DebugSimulationState) SameViewport(other DebugSimulationState) bool {
	return st.ViewportWidth == other.ViewportWidth && st.ViewportHeight == other.ViewportHeight
}

// SameNetwork reports whether two states have identical network condition settings.
func (st DebugSimulationState) SameNetwork(other DebugSimulationState) bool {
	return st.Offline == other.Offline &&
		st.LatencyMS == other.LatencyMS &&
		st.DownloadKbps == other.DownloadKbps &&
		st.UploadKbps == other.UploadKbps
}

// DebugSimulationUpdate describes one set or reset request on a DebugStream.
// Callers validate bounds before calling ApplySimulation.
type DebugSimulationUpdate struct {
	Reset               bool
	ViewportWidth       *int
	ViewportHeight      *int
	ResetViewport       bool
	Offline             *bool
	LatencyMS           *int
	DownloadKbps        *int
	UploadKbps          *int
	ResetNetwork        bool
	DisableCache        *bool
	BypassServiceWorker *bool
}

func (s *DebugStream) initSimulation(opts DebugStreamOptions) {
	s.simCtx, s.simCancel = context.WithCancel(context.Background())
	s.startCacheDisabled = opts.DisableCache
	s.startBypassSW = opts.BypassServiceWorker
	s.sim = DebugSimulationState{
		CacheDisabled:       opts.DisableCache,
		BypassServiceWorker: opts.BypassServiceWorker,
	}
	s.cacheTouched = opts.DisableCache
	s.swBypassTouched = opts.BypassServiceWorker
}

func (s *DebugStream) cancelSimulationLocked() {
	if s.simCancel != nil {
		s.simCancel()
	}
}

func (s *DebugStream) markSimulationClosed() {
	s.simMu.Lock()
	s.simClosed = true
	s.simMu.Unlock()
}

// ApplySimulation applies or resets viewport, network, cache, and service-worker
// overrides on this DebugStream's single attached target session without
// changing browser identity (mobile stays false, deviceScaleFactor stays 0,
// and user-agent/touch/screen properties are never overridden).
//
// Concurrent calls and teardown are serialized by s.simMu. On a non-reset
// partial CDP failure while the stream is still live, earlier applied steps are
// rolled back to the previous state before returning an error. On Reset, every
// active or dirty override is attempted independently so an error in one domain
// never prevents resetting the others.
func (s *DebugStream) ApplySimulation(ctx context.Context, upd DebugSimulationUpdate) (DebugSimulationState, error) {
	if s == nil || s.c == nil || s.session == "" {
		return DebugSimulationState{}, ErrSimulationClosed
	}
	s.simMu.Lock()
	defer s.simMu.Unlock()

	if s.simClosed || s.targetClosed.Load() {
		return s.sim, ErrSimulationClosed
	}
	if s.c.done != nil {
		select {
		case <-s.c.Done():
			return s.sim, ErrClosed
		default:
		}
	}
	if s.simCtx == nil || s.simCtx.Err() != nil {
		return s.sim, ErrSimulationClosed
	}
	if ctx.Err() != nil {
		return s.sim, ctx.Err()
	}

	callCtx, cancelCall := context.WithCancel(ctx)
	defer cancelCall()
	stopLink := context.AfterFunc(s.simCtx, cancelCall)
	defer stopLink()

	prev := s.sim
	next := prev
	if upd.Reset {
		next = DebugSimulationState{CacheDisabled: s.startCacheDisabled, BypassServiceWorker: s.startBypassSW}
	} else {
		if upd.ResetViewport {
			next.ViewportWidth, next.ViewportHeight = 0, 0
		} else if upd.ViewportWidth != nil && upd.ViewportHeight != nil {
			next.ViewportWidth, next.ViewportHeight = *upd.ViewportWidth, *upd.ViewportHeight
		}
		if upd.ResetNetwork {
			next.Offline, next.LatencyMS, next.DownloadKbps, next.UploadKbps = false, 0, 0, 0
		} else {
			if upd.Offline != nil {
				next.Offline = *upd.Offline
			}
			if upd.LatencyMS != nil {
				next.LatencyMS = *upd.LatencyMS
			}
			if upd.DownloadKbps != nil {
				next.DownloadKbps = *upd.DownloadKbps
			}
			if upd.UploadKbps != nil {
				next.UploadKbps = *upd.UploadKbps
			}
		}
		if upd.DisableCache != nil {
			next.CacheDisabled = *upd.DisableCache
		}
		if upd.BypassServiceWorker != nil {
			next.BypassServiceWorker = *upd.BypassServiceWorker
		}
	}

	steps := s.simulationStepsLocked(next)
	var errs []error
	for i, step := range steps {
		if !step.needed {
			continue
		}
		// A full reset is best-effort in each domain. Bound each call so a
		// missing response doesn't consume the entire five-second deadline.
		stepCtx, cancel := context.WithTimeout(callCtx, debugTeardownStepTimeout)
		err := step.apply(stepCtx, next)
		cancel()
		if err == nil {
			continue
		}
		errs = append(errs, err)
		if upd.Reset {
			continue
		}
		// The failed RPC may have reached Chromium. Undo it too. Caller
		// cancellation must not cancel rollback, but teardown takes over
		// immediately when the recording ends.
		for j := i; j >= 0 && s.simCtx.Err() == nil; j-- {
			if !steps[j].needed || (j == i && errors.Is(err, ErrNotSent)) {
				continue
			}
			rctx, cancelRollback := context.WithTimeout(s.simCtx, simulationCleanupTimeout)
			_ = steps[j].apply(rctx, prev)
			cancelRollback()
		}
		break
	}
	s.sim.Unconfirmed = s.viewportDirty || s.networkDirty || s.cacheDirty || s.swBypassDirty
	if s.simCtx.Err() != nil {
		return s.sim, ErrSimulationClosed
	}
	return s.sim, errors.Join(errs...)
}

// Reserve time for every restore RPC within the stream's bounded teardown.
const simulationCleanupTimeout = debugTeardownStepTimeout / 4

type simulationStep struct {
	needed   bool
	touched  *bool
	dirty    *bool
	restored *bool
	send     func(context.Context, DebugSimulationState) error
}

func (step simulationStep) apply(ctx context.Context, state DebugSimulationState) error {
	*step.touched = true
	err := step.send(ctx, state)
	if !errors.Is(err, ErrNotSent) {
		*step.dirty = err != nil
	}
	return err
}

// The same four operations are used to apply, undo and remove overrides.
// Commit only what Chromium acknowledged. Retry uncertain settings even if
// the last acknowledged value happens to match the desired one.
func (s *DebugStream) simulationStepsLocked(next DebugSimulationState) [4]simulationStep {
	return [4]simulationStep{
		{!next.SameViewport(s.sim) || s.viewportDirty, &s.viewportTouched, &s.viewportDirty, &s.viewportRestored, func(ctx context.Context, st DebugSimulationState) error {
			if err := s.sendViewportLocked(ctx, st.ViewportWidth, st.ViewportHeight); err != nil {
				return err
			}
			s.sim.ViewportWidth, s.sim.ViewportHeight = st.ViewportWidth, st.ViewportHeight
			return nil
		}},
		{!next.SameNetwork(s.sim) || s.networkDirty, &s.networkTouched, &s.networkDirty, &s.networkRestored, func(ctx context.Context, st DebugSimulationState) error {
			if err := s.sendNetworkCondsLocked(ctx, st); err != nil {
				return err
			}
			s.sim.Offline, s.sim.LatencyMS = st.Offline, st.LatencyMS
			s.sim.DownloadKbps, s.sim.UploadKbps = st.DownloadKbps, st.UploadKbps
			return nil
		}},
		{next.CacheDisabled != s.sim.CacheDisabled || s.cacheDirty, &s.cacheTouched, &s.cacheDirty, &s.cacheRestored, func(ctx context.Context, st DebugSimulationState) error {
			if err := s.sendCacheDisabledLocked(ctx, st.CacheDisabled); err != nil {
				return err
			}
			s.sim.CacheDisabled = st.CacheDisabled
			return nil
		}},
		{next.BypassServiceWorker != s.sim.BypassServiceWorker || s.swBypassDirty, &s.swBypassTouched, &s.swBypassDirty, &s.swBypassRestored, func(ctx context.Context, st DebugSimulationState) error {
			if err := s.sendBypassSWLocked(ctx, st.BypassServiceWorker); err != nil {
				return err
			}
			s.sim.BypassServiceWorker = st.BypassServiceWorker
			return nil
		}},
	}
}

func (s *DebugStream) sendViewportLocked(ctx context.Context, width, height int) error {
	if width <= 0 || height <= 0 {
		return s.c.send(ctx, s.session, "Emulation.clearDeviceMetricsOverride", clearDeviceMetricsParams, nil)
	}
	// Keep deviceScaleFactor=0 (no override) and mobile=false so browser
	// identity, DPR, touch capabilities, screen dimensions, and User-Agent
	// stay unchanged.
	raw, err := json.Marshal(struct {
		Width             int     `json:"width"`
		Height            int     `json:"height"`
		DeviceScaleFactor float64 `json:"deviceScaleFactor"`
		Mobile            bool    `json:"mobile"`
	}{
		Width:             width,
		Height:            height,
		DeviceScaleFactor: 0,
		Mobile:            false,
	})
	if err != nil {
		return err
	}
	return s.c.send(ctx, s.session, "Emulation.setDeviceMetricsOverride", raw, nil)
}

func (s *DebugStream) sendNetworkCondsLocked(ctx context.Context, st DebugSimulationState) error {
	if !st.HasNetwork() {
		return s.c.send(ctx, s.session, "Network.emulateNetworkConditions", resetNetworkCondsParams, nil)
	}
	raw, err := json.Marshal(struct {
		Offline            bool    `json:"offline"`
		Latency            float64 `json:"latency"`
		DownloadThroughput float64 `json:"downloadThroughput"`
		UploadThroughput   float64 `json:"uploadThroughput"`
	}{
		Offline:            st.Offline,
		Latency:            float64(st.LatencyMS),
		DownloadThroughput: kbpsToBytesPerSec(st.DownloadKbps),
		UploadThroughput:   kbpsToBytesPerSec(st.UploadKbps),
	})
	if err != nil {
		return err
	}
	return s.c.send(ctx, s.session, "Network.emulateNetworkConditions", raw, nil)
}

func (s *DebugStream) sendCacheDisabledLocked(ctx context.Context, disabled bool) error {
	if disabled {
		return s.c.send(ctx, s.session, "Network.setCacheDisabled", cacheDisableTrueParams, nil)
	}
	return s.c.send(ctx, s.session, "Network.setCacheDisabled", cacheDisableFalseParams, nil)
}

func (s *DebugStream) sendBypassSWLocked(ctx context.Context, bypass bool) error {
	if bypass {
		return s.c.send(ctx, s.session, "Network.setBypassServiceWorker", swBypassTrueParams, nil)
	}
	return s.c.send(ctx, s.session, "Network.setBypassServiceWorker", swBypassFalseParams, nil)
}

func kbpsToBytesPerSec(kbps int) float64 {
	if kbps <= 0 {
		return -1
	}
	return float64(kbps) * 1000.0 / 8.0
}

// restoreSimulationOnStop runs before worker cleanup so unresponsive workers
// cannot exhaust the timeout before we restore the page.
func (s *DebugStream) restoreSimulationOnStop(ctx context.Context) {
	s.simMu.Lock()
	defer s.simMu.Unlock()
	baseline := DebugSimulationState{}
	steps := s.simulationStepsLocked(baseline)
	for _, step := range steps {
		if !step.needed {
			*step.restored = *step.touched
			continue
		}
		stepCtx, cancel := context.WithTimeout(ctx, simulationCleanupTimeout)
		*step.restored = step.apply(stepCtx, baseline) == nil
		cancel()
	}
}
