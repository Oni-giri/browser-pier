package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"time"
)

const (
	// MaxNetworkEntries caps how many requests (including redirect hops)
	// one short-lived network observation keeps.
	MaxNetworkEntries = 50
	// maxNetworkEventBytes caps one decoded Network event so oversized
	// payloads are skipped instead of decoded.
	maxNetworkEventBytes = 128 << 10
	// networkDisableTimeout bounds the best-effort Network.disable call.
	networkDisableTimeout = 2 * time.Second
)

// networkEnableParams enables Network events without buffering response
// bodies or including POST payloads.
var networkEnableParams = []byte(`{"maxTotalBufferSize":0,"maxResourceBufferSize":0,"maxPostDataSize":0}`)

// WithNetwork authorizes only short-lived Network observation via
// Target.ObserveNetwork on a diagnostic connection. Generic Call still
// rejects every domain enable, even on this list.
func WithNetwork(base *AllowList) *AllowList {
	if base == nil {
		return nil
	}
	a := *base
	a.network = true
	return &a
}

func isNetworkEvent(method string) bool {
	switch method {
	case "Network.requestWillBeSent", "Network.responseReceived", "Network.loadingFinished", "Network.loadingFailed":
		return true
	}
	return false
}

// NetworkEntry is one observed HTTP request or redirect hop on a target.
// It carries only method, URL, status or failure, and relative timing:
// never headers, cookies or request/response bodies.
type NetworkEntry struct {
	Method        string
	URL           string
	Status        int
	Redirect      bool
	Pending       bool
	Failed        bool
	Canceled      bool
	ErrorText     string
	BlockedReason string
	CORSError     string
	Start         time.Duration
	Duration      time.Duration
}

// NetworkTrace is the bounded timeline collected by a NetworkObserver.
type NetworkTrace struct {
	Entries []NetworkEntry
	Dropped int
	Skipped int
	Partial bool
}

type networkState struct {
	entry     NetworkEntry
	startTS   float64
	wallStart time.Time
}

// NetworkObserver captures Network events on one target session for the
// duration of one action. Its mutable fields are guarded by c.mu.
type NetworkObserver struct {
	c          *Conn
	session    string
	maxEntries int
	now        func() time.Time

	startedAt  time.Time
	hasBase    bool
	baseTS     float64
	baseOffset time.Duration
	lastTS     float64
	lastEvent  time.Time

	entries []networkState
	active  map[string]int
	dropped int
	skipped int
	partial bool
	stopped bool
	trace   NetworkTrace
}

func newNetworkObserver(c *Conn, session string, maxEntries int, now func() time.Time) *NetworkObserver {
	if now == nil {
		now = time.Now
	}
	t := now()
	return &NetworkObserver{
		c:          c,
		session:    session,
		maxEntries: maxEntries,
		now:        now,
		startedAt:  t,
		lastEvent:  t,
		active:     map[string]int{},
	}
}

// ObserveNetwork enables the Network domain on t for one short-lived
// observation window on the same connection. Callers must call Stop or
// Cancel before returning so no listener survives.
func (t *Target) ObserveNetwork(ctx context.Context, maxEntries int) (*NetworkObserver, error) {
	if t == nil || t.c == nil {
		return nil, errors.New("network diagnostics unavailable")
	}
	if maxEntries <= 0 || maxEntries > MaxNetworkEntries {
		maxEntries = MaxNetworkEntries
	}
	c := t.c
	c.mu.Lock()
	if c.allow == nil || !c.allow.network || t.SessionID == "" || c.network != nil || c.err != nil {
		c.mu.Unlock()
		return nil, errors.New("network diagnostics unavailable")
	}
	obs := newNetworkObserver(c, t.SessionID, maxEntries, time.Now)
	c.network = obs
	c.mu.Unlock()

	if err := c.send(ctx, t.SessionID, "Network.enable", networkEnableParams, nil); err != nil {
		obs.Cancel()
		return nil, err
	}
	return obs, nil
}

// WaitQuiet waits until no tracked requests are pending and no Network
// event has arrived for quiet, or maxWait elapses, or ctx or the
// connection ends.
func (o *NetworkObserver) WaitQuiet(ctx context.Context, quiet, maxWait time.Duration) {
	if o == nil || quiet <= 0 || maxWait <= 0 {
		return
	}
	start := o.now()
	deadline := start.Add(maxWait)
	for {
		o.c.mu.Lock()
		stopped := o.stopped
		active := len(o.active)
		last := o.lastEvent
		o.c.mu.Unlock()
		if stopped {
			return
		}
		now := o.now()
		if !now.Before(deadline) {
			return
		}
		if active == 0 {
			since := last
			if since.Before(start) {
				since = start
			}
			if now.Sub(since) >= quiet {
				return
			}
		}
		wait := min(25*time.Millisecond, deadline.Sub(now))
		if active == 0 {
			since := last
			if since.Before(start) {
				since = start
			}
			if rem := quiet - now.Sub(since); rem > 0 && rem < wait {
				wait = rem
			}
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-o.c.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// Stop detaches the listener, sends a best-effort Network.disable once
// (when ctx and the connection are still live), and returns the bounded
// trace collected during the window. Safe to call repeatedly or
// concurrently with Cancel.
func (o *NetworkObserver) Stop(ctx context.Context) NetworkTrace {
	if o == nil {
		return NetworkTrace{}
	}
	trace, first := o.detach()
	if first && ctx != nil && ctx.Err() == nil && o.c != nil && o.c.done != nil {
		select {
		case <-o.c.Done():
		default:
			dctx, cancel := context.WithTimeout(ctx, networkDisableTimeout)
			_ = o.c.send(dctx, o.session, "Network.disable", []byte("{}"), nil)
			cancel()
		}
	}
	return trace
}

// Cancel detaches the listener immediately without waiting on the
// browser and returns whatever was collected so far. Safe to call
// repeatedly or concurrently with Stop.
func (o *NetworkObserver) Cancel() NetworkTrace {
	if o == nil {
		return NetworkTrace{}
	}
	trace, _ := o.detach()
	return trace
}

func (o *NetworkObserver) detach() (NetworkTrace, bool) {
	if o.c != nil {
		o.c.mu.Lock()
		defer o.c.mu.Unlock()
		if o.c.network == o {
			o.c.network = nil
		}
	}
	if o.stopped {
		return o.trace, false
	}
	o.stopped = true
	stopWall := o.now()
	out := make([]NetworkEntry, len(o.entries))
	for i := range o.entries {
		st := &o.entries[i]
		e := st.entry
		if e.Pending {
			d := max(0, stopWall.Sub(st.wallStart))
			if st.startTS > 0 && o.lastTS > st.startTS {
				d = max(d, secondsToDuration(o.lastTS-st.startTS))
			}
			e.Duration = d
		}
		out[i] = e
	}
	o.trace = NetworkTrace{
		Entries: out,
		Dropped: o.dropped,
		Skipped: o.skipped,
		Partial: o.partial,
	}
	o.entries = nil
	o.active = nil
	return o.trace, true
}

// record handles one Network event on o.c's reader goroutine. Caller
// holds o.c.mu. Decodes no headers, cookies, bodies or initiator stacks.
func (o *NetworkObserver) record(method string, data []byte) {
	if o.stopped {
		return
	}
	if len(data) > maxNetworkEventBytes {
		o.skipped++
		o.partial = true
		return
	}
	switch method {
	case "Network.requestWillBeSent":
		var e struct {
			SessionID string `json:"sessionId"`
			Params    struct {
				RequestID string  `json:"requestId"`
				Timestamp float64 `json:"timestamp"`
				Request   struct {
					URL    string `json:"url"`
					Method string `json:"method"`
				} `json:"request"`
				RedirectResponse *struct {
					URL    string `json:"url"`
					Status int    `json:"status"`
				} `json:"redirectResponse"`
			} `json:"params"`
		}
		if json.Unmarshal(data, &e) != nil {
			o.skipped++
			o.partial = true
			return
		}
		if e.SessionID != o.session || e.Params.RequestID == "" {
			return
		}
		now := o.noteEventLocked(e.Params.Timestamp)
		if e.Params.RedirectResponse != nil {
			if idx, ok := o.active[e.Params.RequestID]; ok {
				prev := &o.entries[idx]
				prev.entry.Status = e.Params.RedirectResponse.Status
				prev.entry.Redirect = true
				prev.entry.Pending = false
				prev.entry.Duration = o.elapsedLocked(prev, e.Params.Timestamp, now)
				if prev.entry.URL == "" {
					prev.entry.URL = e.Params.RedirectResponse.URL
				}
				delete(o.active, e.Params.RequestID)
			}
		} else if _, exists := o.active[e.Params.RequestID]; exists {
			return
		}
		if len(o.entries) >= o.maxEntries {
			o.dropped++
			o.partial = true
			return
		}
		idx := len(o.entries)
		o.entries = append(o.entries, networkState{
			entry: NetworkEntry{
				Method:  e.Params.Request.Method,
				URL:     e.Params.Request.URL,
				Pending: true,
				Start:   o.relStartLocked(e.Params.Timestamp, now),
			},
			startTS:   e.Params.Timestamp,
			wallStart: now,
		})
		o.active[e.Params.RequestID] = idx

	case "Network.responseReceived":
		var e struct {
			SessionID string `json:"sessionId"`
			Params    struct {
				RequestID string  `json:"requestId"`
				Timestamp float64 `json:"timestamp"`
				Response  struct {
					URL    string `json:"url"`
					Status int    `json:"status"`
				} `json:"response"`
			} `json:"params"`
		}
		if json.Unmarshal(data, &e) != nil {
			o.skipped++
			o.partial = true
			return
		}
		if e.SessionID != o.session || e.Params.RequestID == "" {
			return
		}
		o.noteEventLocked(e.Params.Timestamp)
		if idx, ok := o.active[e.Params.RequestID]; ok {
			o.entries[idx].entry.Status = e.Params.Response.Status
			if o.entries[idx].entry.URL == "" && e.Params.Response.URL != "" {
				o.entries[idx].entry.URL = e.Params.Response.URL
			}
		}

	case "Network.loadingFinished":
		var e struct {
			SessionID string `json:"sessionId"`
			Params    struct {
				RequestID string  `json:"requestId"`
				Timestamp float64 `json:"timestamp"`
			} `json:"params"`
		}
		if json.Unmarshal(data, &e) != nil {
			o.skipped++
			o.partial = true
			return
		}
		if e.SessionID != o.session || e.Params.RequestID == "" {
			return
		}
		now := o.noteEventLocked(e.Params.Timestamp)
		if idx, ok := o.active[e.Params.RequestID]; ok {
			st := &o.entries[idx]
			st.entry.Pending = false
			st.entry.Duration = o.elapsedLocked(st, e.Params.Timestamp, now)
			delete(o.active, e.Params.RequestID)
		}

	case "Network.loadingFailed":
		var e struct {
			SessionID string `json:"sessionId"`
			Params    struct {
				RequestID       string  `json:"requestId"`
				Timestamp       float64 `json:"timestamp"`
				ErrorText       string  `json:"errorText"`
				Canceled        bool    `json:"canceled"`
				BlockedReason   string  `json:"blockedReason"`
				CORSErrorStatus *struct {
					CORSError string `json:"corsError"`
				} `json:"corsErrorStatus"`
			} `json:"params"`
		}
		if json.Unmarshal(data, &e) != nil {
			o.skipped++
			o.partial = true
			return
		}
		if e.SessionID != o.session || e.Params.RequestID == "" {
			return
		}
		now := o.noteEventLocked(e.Params.Timestamp)
		if idx, ok := o.active[e.Params.RequestID]; ok {
			st := &o.entries[idx]
			st.entry.Pending = false
			st.entry.Failed = true
			st.entry.Duration = o.elapsedLocked(st, e.Params.Timestamp, now)
			st.entry.ErrorText = e.Params.ErrorText
			st.entry.Canceled = e.Params.Canceled
			st.entry.BlockedReason = e.Params.BlockedReason
			if e.Params.CORSErrorStatus != nil {
				st.entry.CORSError = e.Params.CORSErrorStatus.CORSError
			}
			delete(o.active, e.Params.RequestID)
		}
	}
}

func (o *NetworkObserver) noteEventLocked(ts float64) time.Time {
	now := o.now()
	o.lastEvent = now
	if ts > 0 && !math.IsNaN(ts) && !math.IsInf(ts, 0) {
		if !o.hasBase {
			o.hasBase = true
			o.baseTS = ts
			o.baseOffset = max(0, now.Sub(o.startedAt))
		}
		if ts > o.lastTS {
			o.lastTS = ts
		}
	}
	return now
}

func (o *NetworkObserver) relStartLocked(ts float64, now time.Time) time.Duration {
	if ts > 0 && !math.IsNaN(ts) && !math.IsInf(ts, 0) && o.hasBase {
		d := o.baseOffset + signedSecondsToDuration(ts-o.baseTS)
		if d < 0 {
			return 0
		}
		return d
	}
	return max(0, now.Sub(o.startedAt))
}

func (o *NetworkObserver) elapsedLocked(st *networkState, endTS float64, now time.Time) time.Duration {
	if st.startTS > 0 && endTS > 0 && !math.IsNaN(endTS) && !math.IsInf(endTS, 0) {
		if endTS <= st.startTS {
			return 0
		}
		return secondsToDuration(endTS - st.startTS)
	}
	return max(0, now.Sub(st.wallStart))
}

func secondsToDuration(sec float64) time.Duration {
	return max(0, signedSecondsToDuration(sec))
}

func signedSecondsToDuration(sec float64) time.Duration {
	if math.IsNaN(sec) || math.IsInf(sec, 0) {
		return 0
	}
	const limit = 86400
	if sec > limit {
		return limit * time.Second
	}
	if sec < -limit {
		return -limit * time.Second
	}
	return time.Duration(math.Round(sec * float64(time.Second)))
}
