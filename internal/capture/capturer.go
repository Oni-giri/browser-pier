package capture

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Dialer opens a browser's GET /audio stream over the control socket.
// When handover is true, the caller appends ?handover=1 for planned segment rollover.
type Dialer func(ctx context.Context, profile string, handover bool) (io.ReadCloser, error)

// VideoDialer opens a browser's GET /video stream over the control socket.
// When region is non-nil, the caller passes x/y/w/h screen pixel coordinates.
// When handover is true, the caller appends ?handover=1 for planned segment rollover.
type VideoDialer func(ctx context.Context, profile string, region *Region, handover bool) (io.ReadCloser, error)

// Timer is the handle returned by an injected afterFunc so it can be stopped.
// *time.Timer satisfies this interface.
type Timer interface {
	Stop() bool
}

// Defaults and bounds for captures.
const (
	DefaultMaxMinutes = 45
	LimitMaxMinutes   = 120
	SegmentLength     = 10 * time.Minute
	Overlap           = 1 * time.Second

	defaultRetryAfter       = 1 * time.Second
	maxRetryBackoff         = 15 * time.Second
	defaultMaxStreamErrors  = 10
	maxSegmentsPerMinuteCap = 20
	stopWaitTimeout         = 5 * time.Second
)

var (
	// ErrCaptureActive is returned when a session already has an active capture.
	ErrCaptureActive = errors.New("capture is already active for this session")
	// ErrInvalidMaxMinutes is returned when MaxMinutes is out of bounds (1..120).
	ErrInvalidMaxMinutes = errors.New("max_minutes must be between 1 and 120")
	// ErrDisabled is returned when attempting to start a capture with the gate Off.
	ErrDisabled = errors.New("sound capture is disabled for this profile")
	// ErrClosed is returned when Start is called after Capturer.Close.
	ErrClosed = errors.New("capturer is closed")
)

// StartRequest configures a new capture for a session.
type StartRequest struct {
	SessionID  string
	Profile    string
	TokenID    string
	TokenName  string
	MaxMinutes int // 0 defaults to DefaultMaxMinutes (45); max is LimitMaxMinutes (120)
	Video      bool
	Region     *Region
	GateAllow  bool
	GateReason Reason
}

// Capturer manages active sound and video+sound captures across sessions (at
// most one active capture per session).
type Capturer struct {
	store     *Store
	dial      Dialer
	videoDial VideoDialer
	log       *slog.Logger

	// OnEnd is invoked whenever a capture finishes (for any reason: manual
	// stop, max_minutes, ErrNoRoom, switch off, session end, limit, stream
	// error, or Close). Always called without any Capturer locks held.
	OnEnd func(CaptureInfo)

	mu                 sync.Mutex
	nowFn              func() time.Time
	afterFn            func(time.Duration, func()) Timer
	newIDFn            func() string
	segmentLength      time.Duration
	overlap            time.Duration
	retryAfter         time.Duration
	maxPageBytes       int
	maxPerMinute       int64
	maxSegmentBytes    int64
	maxCaptureBytes    int64
	maxMP4PerMinute    int64
	maxMP4SegmentBytes int64
	maxMP4CaptureBytes int64
	maxSegments        int
	segsPerMinute      int
	maxStreamErrors    int

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	active map[string]*activeCapture // sessionID -> active capture
	closed bool
}

// NewCapturer returns a Capturer writing into store using dial.
func NewCapturer(store *Store, dial Dialer, log *slog.Logger) *Capturer {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Capturer{
		store:              store,
		dial:               dial,
		log:                log,
		nowFn:              time.Now,
		afterFn:            func(d time.Duration, f func()) Timer { return time.AfterFunc(d, f) },
		newIDFn:            randomID,
		segmentLength:      SegmentLength,
		overlap:            Overlap,
		retryAfter:         defaultRetryAfter,
		maxPageBytes:       MaxPageBytes,
		maxPerMinute:       MaxPerMinute,
		maxSegmentBytes:    MaxSegmentBytes,
		maxCaptureBytes:    MaxCaptureBytes,
		maxMP4PerMinute:    MaxMP4PerMinute,
		maxMP4SegmentBytes: MaxMP4SegmentBytes,
		maxMP4CaptureBytes: MaxMP4CaptureBytes,
		maxSegments:        MaxSegmentsPerCapture,
		segsPerMinute:      maxSegmentsPerMinuteCap,
		maxStreamErrors:    defaultMaxStreamErrors,
		ctx:                ctx,
		cancel:             cancel,
		active:             map[string]*activeCapture{},
	}
}

func randomID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Store returns the underlying capture store.
func (c *Capturer) Store() *Store { return c.store }

// SetVideoDialer configures the dialer used to open GET /video streams for
// video captures. Safe to call before starting video captures.
func (c *Capturer) SetVideoDialer(dial VideoDialer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.videoDial = dial
}

// SetClock overrides the clock and timer factory (for fake-clock tests).
// Call before starting captures.
func (c *Capturer) SetClock(now func() time.Time, afterFunc func(time.Duration, func()) Timer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if now != nil {
		c.nowFn = now
	}
	if afterFunc != nil {
		c.afterFn = afterFunc
	}
}

// SetSegmentTiming overrides segment length and planned rollover overlap (for tests).
func (c *Capturer) SetSegmentTiming(segmentLength, overlap time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if segmentLength > 0 {
		c.segmentLength = segmentLength
	}
	if overlap >= 0 {
		c.overlap = overlap
	}
}

func (c *Capturer) now() time.Time {
	c.mu.Lock()
	fn := c.nowFn
	c.mu.Unlock()
	return fn()
}

func (c *Capturer) afterFunc(d time.Duration, f func()) Timer {
	c.mu.Lock()
	fn := c.afterFn
	c.mu.Unlock()
	return fn(d, f)
}

type streamOutcome int

const (
	outGateClosed streamOutcome = iota
	outRolledOver
	outNoRoom
	outLimit
	outBadStream
	outDialFailed
	outEOF
)

type streamEventKind int

const (
	evOpened streamEventKind = iota
	evRollover
	evDone
)

type streamEvent struct {
	kind     streamEventKind
	streamID uint64
	epoch    uint64
	at       time.Time
	outcome  streamOutcome
	err      error
	hadDraft bool
	backoff  time.Duration
}

type streamJob struct {
	id         uint64
	epoch      uint64
	handover   bool
	cancel     context.CancelFunc
	rolledOver atomic.Bool
}

type activeCapture struct {
	id         string
	sessionID  string
	profile    string
	tokenID    string
	tokenName  string
	startedAt  time.Time
	maxMinutes int
	video      bool
	region     *Region

	kick   chan struct{}
	events chan streamEvent
	done   chan struct{}

	mu sync.Mutex
	// allow is the current gate answer; epoch bumps on every change or stop.
	allow          bool
	epoch          uint64
	why            Reason
	state          State
	stopping       bool
	stopReason     string
	finalInfo      CaptureInfo
	maxTimer       Timer
	overlapTmr     Timer
	nextStream     uint64
	cancels        map[uint64]context.CancelFunc
	draftsOpen     int
	inFlight       int64 // audio bytes written to currently open drafts
	committed      int64 // audio bytes committed to finalized segments
	videoInFlight  int64 // video bytes written to currently open drafts
	videoCommitted int64 // video bytes committed to finalized segments
	segments       int
	lastCovered    time.Time

	cutWhy   Reason
	gapStart time.Time
	gapWhy   Reason
	gaps     []Gap

	minute           time.Time
	minuteBytes      int64
	minuteSegs       int
	videoMinute      time.Time
	videoMinuteBytes int64

	warned map[string]bool
}

// Start begins capturing sound for a session. Returns ErrCaptureActive if the
// session already has an active capture.
func (c *Capturer) Start(req StartRequest) (CaptureInfo, error) {
	if err := checkProfile(req.Profile); err != nil {
		return CaptureInfo{}, err
	}
	if err := checkSession(req.SessionID); err != nil {
		return CaptureInfo{}, err
	}
	maxMin := req.MaxMinutes
	if maxMin == 0 {
		maxMin = DefaultMaxMinutes
	}
	if maxMin < 0 || maxMin > LimitMaxMinutes {
		return CaptureInfo{}, ErrInvalidMaxMinutes
	}
	if !req.GateAllow && req.GateReason == Off {
		return CaptureInfo{}, ErrDisabled
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return CaptureInfo{}, ErrClosed
	}
	if c.active[req.SessionID] != nil {
		c.mu.Unlock()
		return CaptureInfo{}, ErrCaptureActive
	}
	if req.Video && c.videoDial == nil {
		c.mu.Unlock()
		return CaptureInfo{}, ErrDisabled
	}
	now := c.nowFn()
	id := c.newIDFn()
	afterFn := c.afterFn

	var regionCopy *Region
	if req.Video && req.Region != nil {
		r := *req.Region
		regionCopy = &r
	}

	state := StateRunning
	if !req.GateAllow {
		state = StatePaused
	}
	info := CaptureInfo{
		ID:         id,
		SessionID:  req.SessionID,
		Profile:    req.Profile,
		TokenID:    req.TokenID,
		TokenName:  req.TokenName,
		State:      state,
		Video:      req.Video,
		Region:     copyRegion(regionCopy),
		StartedAt:  now,
		MaxMinutes: maxMin,
		Segments:   []Segment{},
	}
	if err := c.store.createCapture(info); err != nil {
		c.mu.Unlock()
		return CaptureInfo{}, err
	}

	ac := &activeCapture{
		id:         id,
		sessionID:  req.SessionID,
		profile:    req.Profile,
		tokenID:    req.TokenID,
		tokenName:  req.TokenName,
		startedAt:  now,
		maxMinutes: maxMin,
		video:      req.Video,
		region:     regionCopy,
		kick:       make(chan struct{}, 1),
		events:     make(chan streamEvent, 16),
		done:       make(chan struct{}),
		allow:      req.GateAllow,
		epoch:      1,
		why:        req.GateReason,
		state:      state,
		cancels:    map[uint64]context.CancelFunc{},
		warned:     map[string]bool{},
	}
	if !req.GateAllow {
		why := req.GateReason
		if why == "" {
			why = Paused
		}
		ac.gapStart = now
		ac.gapWhy = why
	}
	ac.maxTimer = afterFn(time.Duration(maxMin)*time.Minute, func() {
		ac.requestStop("max_minutes", c.now(), "")
	})
	c.active[req.SessionID] = ac
	c.wg.Add(1)
	c.mu.Unlock()

	go c.run(ac)
	return info, nil
}

// SetGate updates the gate state for sessionID's active capture.
// Safe to call under sessions.Manager.mu: never blocks on I/O or disk.
// When allow is false, all active stream contexts are cancelled immediately
// and any page received afterwards is dropped and never written.
// When allow is false with reason Off, the capture stops cleanly.
func (c *Capturer) SetGate(sessionID string, allow bool, reason Reason) {
	c.mu.Lock()
	ac := c.active[sessionID]
	nowFn := c.nowFn
	c.mu.Unlock()
	if ac == nil {
		return
	}

	now := nowFn()
	if !allow && reason == Off {
		ac.requestStop("off", now, Off)
		return
	}

	ac.mu.Lock()
	if ac.stopping {
		ac.mu.Unlock()
		return
	}
	if allow != ac.allow {
		ac.allow = allow
		ac.epoch++
	}
	if allow {
		ac.why = ""
		ac.state = StateRunning
	} else {
		ac.state = StatePaused
		ac.cancelStreamsLocked()
		ac.noteWhyLocked(reason, now)
	}
	ac.mu.Unlock()
	ac.poke()
}

// Stop stops the active capture for sessionID, waits briefly for finalization
// so files and index.json are complete, keeps the captured files, and returns
// the finalized CaptureInfo. Do not call while holding a lock that OnEnd acquires.
func (c *Capturer) Stop(sessionID, reason string) (CaptureInfo, error) {
	return c.StopCapture(sessionID, "", reason)
}

// StopCapture stops the active capture for sessionID (requiring its ID to match
// captureID when captureID is non-empty), waits briefly for finalization so
// files and index.json are complete, keeps the captured files, and returns the
// finalized CaptureInfo. Do not call while holding a lock that OnEnd acquires.
func (c *Capturer) StopCapture(sessionID, captureID, reason string) (CaptureInfo, error) {
	c.mu.Lock()
	ac := c.active[sessionID]
	nowFn := c.nowFn
	c.mu.Unlock()
	if ac == nil || (captureID != "" && ac.id != captureID) {
		return CaptureInfo{}, ErrNotFound
	}
	if reason == "" {
		reason = "stopped"
	}
	ac.requestStop(reason, nowFn(), "")

	select {
	case <-ac.done:
		ac.mu.Lock()
		info := copyInfo(&ac.finalInfo)
		ac.mu.Unlock()
		return info, nil
	case <-time.After(stopWaitTimeout):
		// Fallback snapshot if a slow dialer hasn't unwound yet.
		if info, err := c.store.GetInSession(ac.profile, ac.sessionID, ac.id); err == nil {
			return info, nil
		}
		return CaptureInfo{ID: ac.id, SessionID: ac.sessionID, Profile: ac.profile, State: StateEnded, StopReason: reason}, nil
	}
}

// Cancel requests that the active capture for sessionID (matching captureID
// when non-empty) stop immediately without blocking, and returns a channel
// closed once finalization and OnEnd have completed (or nil if no matching
// capture is active). Safe to call under sessions.Manager.mu.
func (c *Capturer) Cancel(sessionID, captureID, reason string, gapWhy Reason) <-chan struct{} {
	c.mu.Lock()
	ac := c.active[sessionID]
	nowFn := c.nowFn
	c.mu.Unlock()
	if ac == nil || (captureID != "" && ac.id != captureID) {
		return nil
	}
	if reason == "" {
		reason = "stopped"
	}
	ac.requestStop(reason, nowFn(), gapWhy)
	return ac.done
}

// WaitSession waits briefly for any active capture on sessionID to finish
// finalizing. Do not call while holding a lock that OnEnd acquires.
func (c *Capturer) WaitSession(sessionID string) {
	c.mu.Lock()
	ac := c.active[sessionID]
	c.mu.Unlock()
	if ac == nil {
		return
	}
	select {
	case <-ac.done:
	case <-time.After(stopWaitTimeout):
	}
}

// HasProfile reports whether profile currently has any active capture.
func (c *Capturer) HasProfile(profile string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ac := range c.active {
		if ac.profile == profile {
			return true
		}
	}
	return false
}

// StopProfile stops any active captures for profile and waits briefly for them
// to finalize. Do not call while holding a lock that OnEnd acquires.
func (c *Capturer) StopProfile(profile string) {
	c.mu.Lock()
	now := c.nowFn()
	var list []*activeCapture
	for _, ac := range c.active {
		if ac.profile == profile {
			list = append(list, ac)
		}
	}
	c.mu.Unlock()
	for _, ac := range list {
		ac.requestStop("profile_deleted", now, Off)
	}
	for _, ac := range list {
		select {
		case <-ac.done:
		case <-time.After(stopWaitTimeout):
		}
	}
}

// EndSession ends the active capture for sessionID (if any) when its session
// stops. Non-blocking; safe to call under sessions.Manager.mu.
func (c *Capturer) EndSession(sessionID string) {
	c.mu.Lock()
	ac := c.active[sessionID]
	nowFn := c.nowFn
	c.mu.Unlock()
	if ac == nil {
		return
	}
	ac.requestStop("session_ended", nowFn(), "")
}

// Status returns live status of the currently active capture for sessionID,
// including already-finalized segments while running.
func (c *Capturer) Status(sessionID string) (CaptureInfo, bool) {
	c.mu.Lock()
	ac := c.active[sessionID]
	nowFn := c.nowFn
	c.mu.Unlock()
	if ac == nil {
		return CaptureInfo{}, false
	}

	ac.mu.Lock()
	if ac.stopping && ac.finalInfo.State == StateEnded {
		ac.mu.Unlock()
		return CaptureInfo{}, false
	}
	state := ac.state
	inFlight := ac.inFlight + ac.videoInFlight
	pendingGaps := slices.Clone(ac.gaps)
	startedAt := ac.startedAt
	profile, sid, cid := ac.profile, ac.sessionID, ac.id
	ac.mu.Unlock()

	info, err := c.store.GetInSession(profile, sid, cid)
	if err != nil {
		return CaptureInfo{}, false
	}
	info.State = state
	info.TotalBytes += inFlight
	if d := nowFn().Sub(startedAt).Seconds(); d > 0 {
		info.DurationSeconds = d
	}
	if len(pendingGaps) > 0 {
		for _, pg := range pendingGaps {
			if !slices.Contains(info.Gaps, pg) {
				info.Gaps = append(info.Gaps, pg)
			}
		}
		slices.SortFunc(info.Gaps, func(a, b Gap) int {
			return a.Start.Compare(b.Start)
		})
	}
	return info, true
}

// Close stops all active captures cleanly and waits for them to finalize.
func (c *Capturer) Close() {
	c.mu.Lock()
	c.closed = true
	now := c.nowFn()
	list := make([]*activeCapture, 0, len(c.active))
	for _, ac := range c.active {
		list = append(list, ac)
	}
	c.mu.Unlock()

	for _, ac := range list {
		ac.requestStop("closed", now, "")
	}
	c.cancel()
	c.wg.Wait()
}

func (ac *activeCapture) poke() {
	select {
	case ac.kick <- struct{}{}:
	default:
	}
}

func (ac *activeCapture) requestStop(reason string, now time.Time, gapWhy Reason) {
	ac.mu.Lock()
	if !ac.stopping {
		ac.stopping = true
		ac.stopReason = reason
		ac.allow = false
		ac.epoch++
		ac.cancelStreamsLocked()
		if ac.maxTimer != nil {
			ac.maxTimer.Stop()
			ac.maxTimer = nil
		}
		if gapWhy != "" {
			ac.noteWhyLocked(gapWhy, now)
		}
	}
	ac.mu.Unlock()
	ac.poke()
}

func (ac *activeCapture) cancelStreamsLocked() {
	for id, fn := range ac.cancels {
		fn()
		delete(ac.cancels, id)
	}
	if ac.overlapTmr != nil {
		ac.overlapTmr.Stop()
		ac.overlapTmr = nil
	}
}

func (ac *activeCapture) noteWhyLocked(why Reason, now time.Time) {
	ac.why = why
	if ac.draftsOpen > 0 && ac.cutWhy == "" {
		ac.cutWhy = why
	}
	if ac.draftsOpen > 0 || why == ac.gapWhy {
		return
	}
	if !ac.gapStart.IsZero() && ac.gapWhy != "" && now.After(ac.gapStart) {
		ac.gaps = append(ac.gaps, Gap{Start: ac.gapStart, End: now, Reason: ac.gapWhy})
	}
	ac.gapStart, ac.gapWhy = now, why
}

func (ac *activeCapture) accept(epoch uint64) bool {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	return ac.allow && ac.epoch == epoch && !ac.stopping
}

func copyRegion(r *Region) *Region {
	if r == nil {
		return nil
	}
	cp := *r
	return &cp
}

func (ac *activeCapture) onDraftOpened(start time.Time, initialBytes int64) {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	if ac.draftsOpen == 0 {
		if !ac.gapStart.IsZero() && ac.gapWhy != "" && start.After(ac.gapStart) {
			ac.gaps = append(ac.gaps, Gap{Start: ac.gapStart, End: start, Reason: ac.gapWhy})
		}
		ac.gapStart, ac.gapWhy = time.Time{}, ""
		ac.cutWhy = ""
	}
	ac.draftsOpen++
	ac.segments++
	ac.inFlight += initialBytes
	if start.After(ac.lastCovered) {
		ac.lastCovered = start
	}
}

func (ac *activeCapture) claimSegmentSlot(maxSegs int) bool {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	if ac.segments >= maxSegs {
		return false
	}
	ac.segments++
	return true
}

func (ac *activeCapture) releaseSegmentSlot() {
	ac.mu.Lock()
	if ac.segments > 0 {
		ac.segments--
	}
	ac.mu.Unlock()
}

func (ac *activeCapture) addInFlight(video bool, n int64) {
	ac.mu.Lock()
	if video {
		ac.videoInFlight += n
	} else {
		ac.inFlight += n
	}
	ac.mu.Unlock()
}

func (ac *activeCapture) onPairedDraftOpened(start, last time.Time) {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	if ac.draftsOpen == 0 {
		if !ac.gapStart.IsZero() && ac.gapWhy != "" && start.After(ac.gapStart) {
			ac.gaps = append(ac.gaps, Gap{Start: ac.gapStart, End: start, Reason: ac.gapWhy})
		}
		ac.gapStart, ac.gapWhy = time.Time{}, ""
		ac.cutWhy = ""
	}
	ac.draftsOpen++
	if last.After(ac.lastCovered) {
		ac.lastCovered = last
	} else if start.After(ac.lastCovered) {
		ac.lastCovered = start
	}
}

func (ac *activeCapture) onDraftBytes(n int64, at time.Time) {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	ac.inFlight += n
	if at.After(ac.lastCovered) {
		ac.lastCovered = at
	}
}

func (ac *activeCapture) onVideoDraftBytes(n int64, at time.Time) {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	ac.videoInFlight += n
	if at.After(ac.lastCovered) {
		ac.lastCovered = at
	}
}

func (ac *activeCapture) onDraftCommitted(bytes int64, end time.Time, why Reason) {
	ac.onPairedDraftCommitted(bytes, 0, end, why)
}

func (ac *activeCapture) onPairedDraftCommitted(audioBytes, videoBytes int64, end time.Time, why Reason) {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	ac.inFlight -= audioBytes
	if ac.inFlight < 0 {
		ac.inFlight = 0
	}
	ac.committed += audioBytes
	ac.videoInFlight -= videoBytes
	if ac.videoInFlight < 0 {
		ac.videoInFlight = 0
	}
	ac.videoCommitted += videoBytes
	if end.After(ac.lastCovered) {
		ac.lastCovered = end
	}
	ac.draftsOpen--
	if ac.draftsOpen <= 0 {
		ac.draftsOpen = 0
		if why == "" {
			why = ac.cutWhy
		}
		if why == "" && !ac.allow {
			why = ac.why
		}
		ac.cutWhy = ""
		if why != "" {
			ac.gapStart = ac.lastCovered
			ac.gapWhy = why
		}
	}
}

func (ac *activeCapture) onDraftAborted(bytes int64, at time.Time, why Reason) {
	ac.onPairedDraftAborted(bytes, 0, at, why, true)
}

func (ac *activeCapture) onPairedDraftAborted(audioBytes, videoBytes int64, at time.Time, why Reason, wasOpen bool) {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	ac.inFlight -= audioBytes
	if ac.inFlight < 0 {
		ac.inFlight = 0
	}
	ac.videoInFlight -= videoBytes
	if ac.videoInFlight < 0 {
		ac.videoInFlight = 0
	}
	if ac.segments > 0 {
		ac.segments--
	}
	if wasOpen {
		ac.draftsOpen--
		if ac.draftsOpen <= 0 {
			ac.draftsOpen = 0
			if why == "" {
				why = ac.cutWhy
			}
			if why == "" && !ac.allow {
				why = ac.why
			}
			ac.cutWhy = ""
			if why != "" && ac.gapStart.IsZero() {
				ac.gapStart = at
				ac.gapWhy = why
			}
		}
	} else if ac.draftsOpen == 0 && why != "" && ac.gapWhy != why {
		if !ac.gapStart.IsZero() && ac.gapWhy != "" && at.After(ac.gapStart) {
			ac.gaps = append(ac.gaps, Gap{Start: ac.gapStart, End: at, Reason: ac.gapWhy})
		}
		ac.gapStart = at
		ac.gapWhy = why
	}
}

func (ac *activeCapture) markLost(at time.Time) {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	if ac.draftsOpen == 0 && ac.gapWhy != Lost {
		if !ac.gapStart.IsZero() && ac.gapWhy != "" && at.After(ac.gapStart) {
			ac.gaps = append(ac.gaps, Gap{Start: ac.gapStart, End: at, Reason: ac.gapWhy})
		}
		ac.gapStart, ac.gapWhy = at, Lost
	}
}

func (ac *activeCapture) takeGaps() []Gap {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	g := ac.gaps
	ac.gaps = nil
	return g
}

func (ac *activeCapture) checkCaptureCapsLocked(bytes int64, maxCapture int64, newSeg bool, maxSegs int) bool {
	if newSeg && ac.segments >= maxSegs {
		return false
	}
	if ac.committed+ac.inFlight+bytes > maxCapture {
		return false
	}
	return true
}

func (ac *activeCapture) checkVideoCaptureCapsLocked(bytes int64, maxCapture int64, newSeg bool, maxSegs int) bool {
	if newSeg && ac.segments >= maxSegs {
		return false
	}
	if ac.videoCommitted+ac.videoInFlight+bytes > maxCapture {
		return false
	}
	return true
}

func (ac *activeCapture) countMinute(at time.Time, n, limit int64, newSeg bool, segLimit int) bool {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	if ac.minute.IsZero() || at.Sub(ac.minute) >= time.Minute {
		ac.minute, ac.minuteBytes, ac.minuteSegs = at, 0, 0
	}
	if newSeg && ac.minuteSegs >= segLimit {
		return false
	}
	if ac.minuteBytes+n > limit {
		return false
	}
	ac.minuteBytes += n
	if newSeg {
		ac.minuteSegs++
	}
	return true
}

func (ac *activeCapture) countVideoMinute(at time.Time, n, limit int64) bool {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	if ac.videoMinute.IsZero() || at.Sub(ac.videoMinute) >= time.Minute {
		ac.videoMinute, ac.videoMinuteBytes = at, 0
	}
	if ac.videoMinuteBytes+n > limit {
		return false
	}
	ac.videoMinuteBytes += n
	return true
}

func (c *Capturer) warnOnce(ac *activeCapture, kind, msg string, args ...any) {
	ac.mu.Lock()
	already := ac.warned[kind]
	ac.warned[kind] = true
	ac.mu.Unlock()
	if already {
		return
	}
	c.log.Warn(msg, append([]any{"capture", ac.id, "session", ac.sessionID, "profile", ac.profile}, args...)...)
}

func (c *Capturer) spawnStream(ac *activeCapture, handover bool, epoch uint64) *streamJob {
	ac.mu.Lock()
	if ac.stopping || !ac.allow || ac.epoch != epoch {
		ac.mu.Unlock()
		return nil
	}
	ac.nextStream++
	sid := ac.nextStream
	ctx, cancel := context.WithCancel(c.ctx)
	ac.cancels[sid] = cancel
	ac.mu.Unlock()

	job := &streamJob{
		id:       sid,
		epoch:    epoch,
		handover: handover,
		cancel:   cancel,
	}
	if ac.video {
		go c.runVideoStream(ctx, ac, job)
	} else {
		go c.runStream(ctx, ac, job)
	}
	return job
}

func (c *Capturer) effectiveTiming() (segLen, overlap time.Duration) {
	c.mu.Lock()
	segLen, overlap = c.segmentLength, c.overlap
	c.mu.Unlock()
	if overlap >= segLen {
		overlap = segLen / 4
	}
	if overlap < 0 {
		overlap = 0
	}
	return segLen, overlap
}

// run is the coordinator loop for one capture. It manages at most two
// concurrent streams (primary + handover next during planned rollover),
// handles retry backoff, and finalizes index.json + OnEnd when stopping.
func (c *Capturer) run(ac *activeCapture) {
	defer c.wg.Done()

	var (
		primary     *streamJob
		next        *streamJob
		retryCh     <-chan time.Time
		retryTimer  Timer
		dialFails   int
		streamFails int
	)

	stopRetry := func() {
		if retryTimer != nil {
			retryTimer.Stop()
			retryTimer = nil
		}
		retryCh = nil
	}
	scheduleRetry := func(d time.Duration) {
		stopRetry()
		if d <= 0 {
			return
		}
		ch := make(chan time.Time, 1)
		retryCh = ch
		retryTimer = c.afterFunc(d, func() {
			select {
			case ch <- c.now():
			default:
			}
		})
	}

	for {
		ac.mu.Lock()
		stopping := ac.stopping || c.ctx.Err() != nil
		allow := ac.allow
		epoch := ac.epoch
		ac.mu.Unlock()

		if stopping && primary == nil && next == nil {
			stopRetry()
			c.finalize(ac)
			return
		}

		// Start primary stream when allowed, idle, and not in retry backoff.
		if !stopping && allow && primary == nil && next == nil && retryCh == nil {
			primary = c.spawnStream(ac, false, epoch)
		}

		select {
		case <-ac.kick:
			// Gate state changed or stop requested; cancel backoff if reopened or stopping.
			ac.mu.Lock()
			if ac.stopping || !ac.allow {
				stopRetry()
			}
			ac.mu.Unlock()

		case <-retryCh:
			retryCh = nil
			retryTimer = nil

		case <-c.ctx.Done():
			ac.requestStop("closed", c.now(), "")

		case ev := <-ac.events:
			switch ev.kind {
			case evRollover:
				if primary != nil && primary.id == ev.streamID && next == nil {
					next = c.spawnStream(ac, true, ev.epoch)
				}

			case evOpened:
				dialFails = 0
				streamFails = 0
				// Handover successor opened its draft: keep primary running for Overlap,
				// then cancel primary cleanly as a planned rollover.
				if next != nil && next.id == ev.streamID && primary != nil {
					_, overlap := c.effectiveTiming()
					p := primary
					ac.mu.Lock()
					if ac.allow && ac.epoch == ev.epoch && !ac.stopping {
						if ac.overlapTmr != nil {
							ac.overlapTmr.Stop()
						}
						if overlap <= 0 {
							p.rolledOver.Store(true)
							p.cancel()
						} else {
							ac.overlapTmr = c.afterFunc(overlap, func() {
								p.rolledOver.Store(true)
								p.cancel()
							})
						}
					}
					ac.mu.Unlock()
				}

			case evDone:
				isPrimary := primary != nil && primary.id == ev.streamID
				isNext := next != nil && next.id == ev.streamID
				if isPrimary {
					ac.mu.Lock()
					if ac.overlapTmr != nil {
						ac.overlapTmr.Stop()
						ac.overlapTmr = nil
					}
					ac.mu.Unlock()
					primary = next
					next = nil
				} else if isNext {
					next = nil
				}

				switch ev.outcome {
				case outNoRoom:
					ac.requestStop("no_room", c.now(), "")
				case outLimit:
					ac.requestStop("limit", c.now(), "")
				case outGateClosed, outRolledOver:
					// Clean transition; no error count.
				case outDialFailed:
					if primary == nil && next == nil {
						dialFails++
						if c.maxStreamErrors > 0 && dialFails >= c.maxStreamErrors*3 {
							ac.requestStop("stream_error", c.now(), Lost)
							break
						}
						if dialFails <= 10 {
							scheduleRetry(50 * time.Millisecond)
						} else {
							c.warnOnce(ac, "dial", "can't open browser audio stream; retrying", "err", ev.err)
							ac.markLost(c.now())
							shift := min(dialFails-10, 5)
							scheduleRetry(min(250*time.Millisecond<<shift, 5*time.Second))
						}
					}
				case outBadStream:
					if primary == nil && next == nil {
						streamFails++
						ac.markLost(c.now())
						if c.maxStreamErrors > 0 && streamFails >= c.maxStreamErrors {
							ac.requestStop("stream_error", c.now(), Lost)
							break
						}
						wait := ev.backoff
						if wait <= 0 {
							wait = c.retryAfter
						}
						scheduleRetry(wait)
					}
				case outEOF:
					if primary == nil && next == nil {
						ac.markLost(c.now())
						wait := ev.backoff
						if wait <= 0 {
							wait = c.retryAfter
						}
						scheduleRetry(wait)
					}
				}
			}
		}
	}
}

func (c *Capturer) finalize(ac *activeCapture) {
	ac.mu.Lock()
	if ac.maxTimer != nil {
		ac.maxTimer.Stop()
		ac.maxTimer = nil
	}
	if ac.overlapTmr != nil {
		ac.overlapTmr.Stop()
		ac.overlapTmr = nil
	}
	ended := c.now()
	if ac.draftsOpen == 0 && !ac.gapStart.IsZero() && ac.gapWhy != "" && ended.After(ac.gapStart) {
		ac.gaps = append(ac.gaps, Gap{Start: ac.gapStart, End: ended, Reason: ac.gapWhy})
	}
	ac.gapStart, ac.gapWhy = time.Time{}, ""
	gaps := ac.gaps
	ac.gaps = nil
	stopReason := ac.stopReason
	if stopReason == "" {
		stopReason = "stopped"
	}
	durationSec := ended.Sub(ac.startedAt).Seconds()
	if durationSec < 0 {
		durationSec = 0
	}
	ac.state = StateEnded
	ac.mu.Unlock()

	info, err := c.store.updateCaptureState(ac.profile, ac.sessionID, ac.id, StateEnded, &ended, stopReason, durationSec, gaps)
	if err != nil {
		c.log.Warn("finalizing capture index", "capture", ac.id, "err", err)
		info = CaptureInfo{
			ID:              ac.id,
			SessionID:       ac.sessionID,
			Profile:         ac.profile,
			TokenID:         ac.tokenID,
			TokenName:       ac.tokenName,
			State:           StateEnded,
			Video:           ac.video,
			Region:          copyRegion(ac.region),
			StartedAt:       ac.startedAt,
			EndedAt:         &ended,
			MaxMinutes:      ac.maxMinutes,
			StopReason:      stopReason,
			DurationSeconds: durationSec,
			Segments:        []Segment{},
		}
	}

	ac.mu.Lock()
	ac.finalInfo = copyInfo(&info)
	ac.mu.Unlock()

	c.mu.Lock()
	if c.active[ac.sessionID] == ac {
		delete(c.active, ac.sessionID)
	}
	onEnd := c.OnEnd
	c.mu.Unlock()

	if onEnd != nil {
		onEnd(copyInfo(&info))
	}
	close(ac.done)
}

func (c *Capturer) runStream(ctx context.Context, ac *activeCapture, job *streamJob) {
	outcome := outGateClosed
	var retErr error
	var retBackoff time.Duration
	hadDraft := false

	defer func() {
		ac.mu.Lock()
		delete(ac.cancels, job.id)
		ac.mu.Unlock()
		job.cancel()
		ac.events <- streamEvent{
			kind:     evDone,
			streamID: job.id,
			epoch:    job.epoch,
			outcome:  outcome,
			err:      retErr,
			hadDraft: hadDraft,
			backoff:  retBackoff,
		}
	}()

	body, err := c.dial(ctx, ac.profile, job.handover)
	if err != nil {
		if ctx.Err() != nil {
			outcome = outGateClosed
			return
		}
		outcome = outDialFailed
		retErr = err
		return
	}
	defer func() { _ = body.Close() }()
	stopClose := context.AfterFunc(ctx, func() { _ = body.Close() })
	defer stopClose()

	c.mu.Lock()
	maxPage := c.maxPageBytes
	maxPerMin := c.maxPerMinute
	maxSegBytes := c.maxSegmentBytes
	maxCapBytes := c.maxCaptureBytes
	maxSegs := c.maxSegments
	segsPerMin := c.segsPerMinute
	retryAfter := c.retryAfter
	c.mu.Unlock()

	segLen, overlap := c.effectiveTiming()

	reader := NewOggReader(body, maxPage)
	headers, err := reader.ReadHeaders()
	if err != nil {
		if ctx.Err() != nil || !ac.accept(job.epoch) {
			outcome = outGateClosed
			return
		}
		c.warnOnce(ac, "stream", "browser audio stream failed Ogg/Opus header check", "err", err)
		outcome = outBadStream
		retErr = err
		retBackoff = retryAfter
		return
	}

	var (
		draft         *segmentDraft
		start, last   time.Time
		rolloverSent  atomic.Bool
		rolloverTimer Timer
		hardEndTimer  Timer
	)
	stopTimers := func() {
		if rolloverTimer != nil {
			rolloverTimer.Stop()
			rolloverTimer = nil
		}
		if hardEndTimer != nil {
			hardEndTimer.Stop()
			hardEndTimer = nil
		}
	}
	defer stopTimers()

	commitDraft := func(why Reason) {
		if draft == nil {
			return
		}
		d := draft
		draft = nil
		dur := last.Sub(ac.startedAt).Seconds()
		if dur < 0 {
			dur = 0
		}
		if _, err := d.commit(start, last, ac.takeGaps(), dur); err != nil {
			c.warnOnce(ac, "commit", "saving capture segment", "err", err)
			ac.onDraftAborted(d.bytes, last, why)
			return
		}
		ac.onDraftCommitted(d.bytes, last, why)
	}

	triggerRollover := func() {
		if rolloverSent.CompareAndSwap(false, true) {
			if ac.accept(job.epoch) {
				select {
				case ac.events <- streamEvent{kind: evRollover, streamID: job.id, epoch: job.epoch}:
				default:
				}
			}
		}
	}

	for {
		page, err := reader.ReadPage()
		at := c.now()
		if err != nil {
			switch {
			case !ac.accept(job.epoch):
				commitDraft("")
				outcome = outGateClosed
				return
			case job.rolledOver.Load():
				commitDraft("")
				outcome = outRolledOver
				return
			case ctx.Err() != nil:
				commitDraft("")
				outcome = outGateClosed
				return
			case errors.Is(err, io.EOF):
				commitDraft(Lost)
				outcome = outEOF
				retBackoff = retryAfter
				return
			default:
				commitDraft(Lost)
				c.warnOnce(ac, "stream", "browser audio stream framing or cap error", "err", err)
				outcome = outBadStream
				retErr = err
				retBackoff = retryAfter
				return
			}
		}

		// Gate check AFTER reading the complete page: any page arriving after
		// SetGate(false) or Stop is dropped immediately and never written.
		if !ac.accept(job.epoch) {
			commitDraft("")
			outcome = outGateClosed
			return
		}
		if job.rolledOver.Load() {
			commitDraft("")
			outcome = outRolledOver
			return
		}

		if draft == nil {
			firstLen := int64(len(headers) + len(page.Raw))
			if firstLen > maxSegBytes {
				c.warnOnce(ac, "segment-cap", "audio page exceeds segment cap")
				outcome = outBadStream
				retErr = ErrOverCap
				retBackoff = retryAfter
				return
			}
			ac.mu.Lock()
			okCap := ac.checkCaptureCapsLocked(firstLen, maxCapBytes, true, maxSegs)
			ac.mu.Unlock()
			if !okCap {
				outcome = outLimit
				return
			}
			if !ac.countMinute(at, firstLen, maxPerMin, true, segsPerMin) {
				c.warnOnce(ac, "minute-cap", "capture stream exceeded per-minute rate cap")
				outcome = outBadStream
				retErr = ErrOverCap
				retBackoff = retryAfter
				return
			}

			buf := make([]byte, 0, len(headers)+len(page.Raw))
			buf = append(buf, headers...)
			buf = append(buf, page.Raw...)
			draft, err = c.store.createSegment(ac.profile, ac.sessionID, ac.id, buf)
			if err != nil {
				if errors.Is(err, ErrNoRoom) {
					outcome = outNoRoom
					retErr = err
					return
				}
				c.warnOnce(ac, "create", "creating capture segment", "err", err)
				outcome = outBadStream
				retErr = err
				retBackoff = retryAfter
				return
			}
			hadDraft = true
			start, last = at, at
			ac.onDraftOpened(start, firstLen)
			ac.events <- streamEvent{kind: evOpened, streamID: job.id, epoch: job.epoch, at: start}

			if overlap > 0 {
				rollAfter := segLen - overlap
				rolloverTimer = c.afterFunc(rollAfter, triggerRollover)
				hardEndTimer = c.afterFunc(segLen+overlap, func() {
					job.rolledOver.Store(true)
					job.cancel()
				})
			} else {
				hardEndTimer = c.afterFunc(segLen, func() {
					job.rolledOver.Store(true)
					job.cancel()
				})
			}
			continue
		}

		pageLen := int64(len(page.Raw))

		// Trigger rollover if wall/fake clock reached rollover point even before timer callback.
		if overlap > 0 && at.Sub(start) >= segLen-overlap {
			triggerRollover()
		}
		if at.Sub(start) >= segLen+overlap || (overlap == 0 && at.Sub(start) >= segLen) {
			commitDraft("")
			outcome = outRolledOver
			return
		}

		if draft.bytes+pageLen > maxSegBytes {
			commitDraft(Lost)
			c.warnOnce(ac, "segment-cap", "capture segment reached max byte cap")
			outcome = outBadStream
			retErr = ErrOverCap
			retBackoff = retryAfter
			return
		}
		ac.mu.Lock()
		okCap := ac.checkCaptureCapsLocked(pageLen, maxCapBytes, false, maxSegs)
		ac.mu.Unlock()
		if !okCap {
			commitDraft("")
			outcome = outLimit
			return
		}
		if !ac.countMinute(at, pageLen, maxPerMin, false, segsPerMin) {
			commitDraft(Lost)
			c.warnOnce(ac, "minute-cap", "capture stream exceeded per-minute rate cap")
			outcome = outBadStream
			retErr = ErrOverCap
			retBackoff = retryAfter
			return
		}

		if err := draft.write(page.Raw); err != nil {
			if errors.Is(err, ErrNoRoom) {
				commitDraft("")
				outcome = outNoRoom
				retErr = err
				return
			}
			c.warnOnce(ac, "write", "writing capture segment", "err", err)
			commitDraft(Lost)
			outcome = outBadStream
			retErr = err
			retBackoff = retryAfter
			return
		}
		last = at
		ac.onDraftBytes(pageLen, at)
	}
}

type trackResult struct {
	outcome streamOutcome
	err     error
	backoff time.Duration
}

func outcomePriority(o streamOutcome) int {
	switch o {
	case outNoRoom:
		return 6
	case outLimit:
		return 5
	case outBadStream:
		return 4
	case outDialFailed:
		return 3
	case outEOF:
		return 2
	case outRolledOver:
		return 1
	default:
		return 0
	}
}

func combineTrackOutcomes(a, v trackResult) trackResult {
	if outcomePriority(v.outcome) > outcomePriority(a.outcome) {
		return v
	}
	return a
}

// runVideoStream runs paired GET /audio (.ogg) and GET /video (.mp4) streams
// for one logical segment NNNN under the same gate, epoch, and rollover lifecycle.
func (c *Capturer) runVideoStream(ctx context.Context, ac *activeCapture, job *streamJob) {
	res := trackResult{outcome: outGateClosed}
	hadDraft := false

	defer func() {
		ac.mu.Lock()
		delete(ac.cancels, job.id)
		ac.mu.Unlock()
		job.cancel()
		ac.events <- streamEvent{
			kind:     evDone,
			streamID: job.id,
			epoch:    job.epoch,
			outcome:  res.outcome,
			err:      res.err,
			hadDraft: hadDraft,
			backoff:  res.backoff,
		}
	}()

	c.mu.Lock()
	videoDial := c.videoDial
	maxPage := c.maxPageBytes
	maxPerMin := c.maxPerMinute
	maxSegBytes := c.maxSegmentBytes
	maxCapBytes := c.maxCaptureBytes
	maxMP4PerMin := c.maxMP4PerMinute
	maxMP4SegBytes := c.maxMP4SegmentBytes
	maxMP4CapBytes := c.maxMP4CaptureBytes
	maxSegs := c.maxSegments
	segsPerMin := c.segsPerMinute
	retryAfter := c.retryAfter
	c.mu.Unlock()

	if videoDial == nil {
		res = trackResult{outcome: outDialFailed, err: ErrDisabled}
		return
	}

	if !ac.claimSegmentSlot(maxSegs) {
		res = trackResult{outcome: outLimit}
		return
	}

	draft, err := c.store.newPairedSegment(ac.profile, ac.sessionID, ac.id)
	if err != nil {
		ac.releaseSegmentSlot()
		res = trackResult{outcome: outBadStream, err: err, backoff: retryAfter}
		return
	}

	segLen, overlap := c.effectiveTiming()
	segCtx, segCancel := context.WithCancel(ctx)
	defer segCancel()

	var (
		segMu         sync.Mutex
		opened        bool
		audioOpened   bool
		videoOpened   bool
		evOpenedSent  bool
		start, last   time.Time
		rolloverSent  atomic.Bool
		rolloverTimer Timer
		hardEndTimer  Timer
	)
	stopTimers := func() {
		segMu.Lock()
		if rolloverTimer != nil {
			rolloverTimer.Stop()
			rolloverTimer = nil
		}
		if hardEndTimer != nil {
			hardEndTimer.Stop()
			hardEndTimer = nil
		}
		segMu.Unlock()
	}
	defer stopTimers()

	triggerRollover := func() {
		if rolloverSent.CompareAndSwap(false, true) {
			if ac.accept(job.epoch) {
				select {
				case ac.events <- streamEvent{kind: evRollover, streamID: job.id, epoch: job.epoch}:
				default:
				}
			}
		}
	}

	recordOpen := func(isVideo bool, at time.Time, initialBytes int64) {
		var sendOpened bool
		var openedAt time.Time
		segMu.Lock()
		if !opened {
			opened = true
			start, last = at, at
			if overlap > 0 {
				rolloverTimer = c.afterFunc(segLen-overlap, triggerRollover)
				hardEndTimer = c.afterFunc(segLen+overlap, func() {
					job.rolledOver.Store(true)
					job.cancel()
				})
			} else {
				hardEndTimer = c.afterFunc(segLen, func() {
					job.rolledOver.Store(true)
					job.cancel()
				})
			}
		} else if at.After(last) {
			last = at
		}
		ac.addInFlight(isVideo, initialBytes)
		if isVideo {
			videoOpened = true
		} else {
			audioOpened = true
		}
		if audioOpened && videoOpened && !evOpenedSent {
			evOpenedSent = true
			hadDraft = true
			sendOpened = true
			openedAt = start
			ac.onPairedDraftOpened(start, last)
		}
		segMu.Unlock()

		if sendOpened {
			ac.events <- streamEvent{kind: evOpened, streamID: job.id, epoch: job.epoch, at: openedAt}
		}
	}

	checkClockRollover := func(at time.Time) bool {
		segMu.Lock()
		isOpen := opened
		s := start
		segMu.Unlock()
		if !isOpen {
			return false
		}
		if overlap > 0 && at.Sub(s) >= segLen-overlap {
			triggerRollover()
		}
		if at.Sub(s) >= segLen+overlap || (overlap == 0 && at.Sub(s) >= segLen) {
			job.rolledOver.Store(true)
			segCancel()
			return true
		}
		return false
	}

	recordBytes := func(isVideo bool, at time.Time, n int64) {
		segMu.Lock()
		if at.After(last) {
			last = at
		}
		bothOpen := audioOpened && videoOpened
		segMu.Unlock()
		if bothOpen {
			if isVideo {
				ac.onVideoDraftBytes(n, at)
			} else {
				ac.onDraftBytes(n, at)
			}
		} else {
			ac.addInFlight(isVideo, n)
		}
	}

	var (
		audioRes trackResult
		videoRes trackResult
		wg       sync.WaitGroup
	)
	wg.Add(2)

	// Audio (.ogg) track goroutine.
	go func() {
		defer wg.Done()
		body, err := c.dial(segCtx, ac.profile, job.handover)
		if err != nil {
			switch {
			case !ac.accept(job.epoch) || ctx.Err() != nil:
				audioRes = trackResult{outcome: outGateClosed}
			case job.rolledOver.Load():
				audioRes = trackResult{outcome: outRolledOver}
			case segCtx.Err() != nil:
				audioRes = trackResult{outcome: outGateClosed}
			default:
				audioRes = trackResult{outcome: outDialFailed, err: err}
				segCancel()
			}
			return
		}
		defer func() { _ = body.Close() }()
		stopClose := context.AfterFunc(segCtx, func() { _ = body.Close() })
		defer stopClose()

		reader := NewOggReader(body, maxPage)
		headers, err := reader.ReadHeaders()
		if err != nil {
			switch {
			case !ac.accept(job.epoch) || ctx.Err() != nil:
				audioRes = trackResult{outcome: outGateClosed}
			case job.rolledOver.Load():
				audioRes = trackResult{outcome: outRolledOver}
			case segCtx.Err() != nil:
				audioRes = trackResult{outcome: outGateClosed}
			default:
				c.warnOnce(ac, "stream", "browser audio stream failed Ogg/Opus header check", "err", err)
				audioRes = trackResult{outcome: outBadStream, err: err, backoff: retryAfter}
				segCancel()
			}
			return
		}

		var (
			openedSelf   bool
			audioWritten int64
		)
		for {
			page, err := reader.ReadPage()
			at := c.now()
			if err != nil {
				switch {
				case !ac.accept(job.epoch):
					audioRes = trackResult{outcome: outGateClosed}
				case job.rolledOver.Load():
					audioRes = trackResult{outcome: outRolledOver}
				case ctx.Err() != nil || segCtx.Err() != nil:
					audioRes = trackResult{outcome: outGateClosed}
				case errors.Is(err, io.EOF):
					audioRes = trackResult{outcome: outEOF, backoff: retryAfter}
					segCancel()
				default:
					c.warnOnce(ac, "stream", "browser audio stream framing or cap error", "err", err)
					audioRes = trackResult{outcome: outBadStream, err: err, backoff: retryAfter}
					segCancel()
				}
				return
			}

			if !ac.accept(job.epoch) {
				audioRes = trackResult{outcome: outGateClosed}
				return
			}
			if job.rolledOver.Load() {
				audioRes = trackResult{outcome: outRolledOver}
				return
			}
			if segCtx.Err() != nil {
				audioRes = trackResult{outcome: outGateClosed}
				return
			}

			if !openedSelf {
				firstLen := int64(len(headers) + len(page.Raw))
				if firstLen > maxSegBytes {
					c.warnOnce(ac, "segment-cap", "audio page exceeds segment cap")
					audioRes = trackResult{outcome: outBadStream, err: ErrOverCap, backoff: retryAfter}
					segCancel()
					return
				}
				ac.mu.Lock()
				okCap := ac.checkCaptureCapsLocked(firstLen, maxCapBytes, false, maxSegs)
				ac.mu.Unlock()
				if !okCap {
					audioRes = trackResult{outcome: outLimit}
					segCancel()
					return
				}
				if !ac.countMinute(at, firstLen, maxPerMin, true, segsPerMin) {
					c.warnOnce(ac, "minute-cap", "capture stream exceeded per-minute rate cap")
					audioRes = trackResult{outcome: outBadStream, err: ErrOverCap, backoff: retryAfter}
					segCancel()
					return
				}

				buf := make([]byte, 0, len(headers)+len(page.Raw))
				buf = append(buf, headers...)
				buf = append(buf, page.Raw...)
				if err := draft.openAudio(buf); err != nil {
					if errors.Is(err, ErrNoRoom) {
						audioRes = trackResult{outcome: outNoRoom, err: err}
					} else {
						c.warnOnce(ac, "create", "creating capture segment", "err", err)
						audioRes = trackResult{outcome: outBadStream, err: err, backoff: retryAfter}
					}
					segCancel()
					return
				}
				openedSelf = true
				audioWritten = firstLen
				recordOpen(false, at, firstLen)
				continue
			}

			if checkClockRollover(at) {
				audioRes = trackResult{outcome: outRolledOver}
				return
			}
			pageLen := int64(len(page.Raw))
			if audioWritten+pageLen > maxSegBytes {
				c.warnOnce(ac, "segment-cap", "capture segment reached max byte cap")
				audioRes = trackResult{outcome: outBadStream, err: ErrOverCap, backoff: retryAfter}
				segCancel()
				return
			}
			ac.mu.Lock()
			okCap := ac.checkCaptureCapsLocked(pageLen, maxCapBytes, false, maxSegs)
			ac.mu.Unlock()
			if !okCap {
				audioRes = trackResult{outcome: outLimit}
				segCancel()
				return
			}
			if !ac.countMinute(at, pageLen, maxPerMin, false, segsPerMin) {
				c.warnOnce(ac, "minute-cap", "capture stream exceeded per-minute rate cap")
				audioRes = trackResult{outcome: outBadStream, err: ErrOverCap, backoff: retryAfter}
				segCancel()
				return
			}
			if err := draft.writeAudio(page.Raw); err != nil {
				if errors.Is(err, ErrNoRoom) {
					audioRes = trackResult{outcome: outNoRoom, err: err}
				} else {
					c.warnOnce(ac, "write", "writing capture segment", "err", err)
					audioRes = trackResult{outcome: outBadStream, err: err, backoff: retryAfter}
				}
				segCancel()
				return
			}
			audioWritten += pageLen
			recordBytes(false, at, pageLen)
		}
	}()

	// Video+audio (.mp4) track goroutine.
	go func() {
		defer wg.Done()
		body, err := videoDial(segCtx, ac.profile, copyRegion(ac.region), job.handover)
		if err != nil {
			switch {
			case !ac.accept(job.epoch) || ctx.Err() != nil:
				videoRes = trackResult{outcome: outGateClosed}
			case job.rolledOver.Load():
				videoRes = trackResult{outcome: outRolledOver}
			case segCtx.Err() != nil:
				videoRes = trackResult{outcome: outGateClosed}
			default:
				videoRes = trackResult{outcome: outDialFailed, err: err}
				segCancel()
			}
			return
		}
		defer func() { _ = body.Close() }()
		stopClose := context.AfterFunc(segCtx, func() { _ = body.Close() })
		defer stopClose()

		reader := NewMP4Reader(body)
		initBytes, err := reader.ReadInit()
		if err != nil {
			switch {
			case !ac.accept(job.epoch) || ctx.Err() != nil:
				videoRes = trackResult{outcome: outGateClosed}
			case job.rolledOver.Load():
				videoRes = trackResult{outcome: outRolledOver}
			case segCtx.Err() != nil:
				videoRes = trackResult{outcome: outGateClosed}
			default:
				c.warnOnce(ac, "video-stream", "browser video stream failed fMP4 init check", "err", err)
				videoRes = trackResult{outcome: outBadStream, err: err, backoff: retryAfter}
				segCancel()
			}
			return
		}

		var (
			openedSelf   bool
			videoWritten int64
		)
		for {
			frag, err := reader.ReadFragment()
			at := c.now()
			if err != nil {
				switch {
				case !ac.accept(job.epoch):
					videoRes = trackResult{outcome: outGateClosed}
				case job.rolledOver.Load():
					videoRes = trackResult{outcome: outRolledOver}
				case ctx.Err() != nil || segCtx.Err() != nil:
					videoRes = trackResult{outcome: outGateClosed}
				case errors.Is(err, io.EOF):
					videoRes = trackResult{outcome: outEOF, backoff: retryAfter}
					segCancel()
				default:
					c.warnOnce(ac, "video-stream", "browser video stream framing or cap error", "err", err)
					videoRes = trackResult{outcome: outBadStream, err: err, backoff: retryAfter}
					segCancel()
				}
				return
			}

			if !ac.accept(job.epoch) {
				videoRes = trackResult{outcome: outGateClosed}
				return
			}
			if job.rolledOver.Load() {
				videoRes = trackResult{outcome: outRolledOver}
				return
			}
			if segCtx.Err() != nil {
				videoRes = trackResult{outcome: outGateClosed}
				return
			}

			if !openedSelf {
				firstLen := int64(len(initBytes) + len(frag))
				if firstLen > maxMP4SegBytes {
					c.warnOnce(ac, "video-segment-cap", "video fragment exceeds segment cap")
					videoRes = trackResult{outcome: outBadStream, err: ErrOverCap, backoff: retryAfter}
					segCancel()
					return
				}
				ac.mu.Lock()
				okCap := ac.checkVideoCaptureCapsLocked(firstLen, maxMP4CapBytes, false, maxSegs)
				ac.mu.Unlock()
				if !okCap {
					videoRes = trackResult{outcome: outLimit}
					segCancel()
					return
				}
				if !ac.countVideoMinute(at, firstLen, maxMP4PerMin) {
					c.warnOnce(ac, "video-minute-cap", "video stream exceeded per-minute rate cap")
					videoRes = trackResult{outcome: outBadStream, err: ErrOverCap, backoff: retryAfter}
					segCancel()
					return
				}

				buf := make([]byte, 0, len(initBytes)+len(frag))
				buf = append(buf, initBytes...)
				buf = append(buf, frag...)
				if err := draft.openVideo(buf); err != nil {
					if errors.Is(err, ErrNoRoom) {
						videoRes = trackResult{outcome: outNoRoom, err: err}
					} else {
						c.warnOnce(ac, "create-video", "creating video capture segment", "err", err)
						videoRes = trackResult{outcome: outBadStream, err: err, backoff: retryAfter}
					}
					segCancel()
					return
				}
				openedSelf = true
				videoWritten = firstLen
				recordOpen(true, at, firstLen)
				continue
			}

			if checkClockRollover(at) {
				videoRes = trackResult{outcome: outRolledOver}
				return
			}
			fragLen := int64(len(frag))
			if videoWritten+fragLen > maxMP4SegBytes {
				c.warnOnce(ac, "video-segment-cap", "video capture segment reached max byte cap")
				videoRes = trackResult{outcome: outBadStream, err: ErrOverCap, backoff: retryAfter}
				segCancel()
				return
			}
			ac.mu.Lock()
			okCap := ac.checkVideoCaptureCapsLocked(fragLen, maxMP4CapBytes, false, maxSegs)
			ac.mu.Unlock()
			if !okCap {
				videoRes = trackResult{outcome: outLimit}
				segCancel()
				return
			}
			if !ac.countVideoMinute(at, fragLen, maxMP4PerMin) {
				c.warnOnce(ac, "video-minute-cap", "video stream exceeded per-minute rate cap")
				videoRes = trackResult{outcome: outBadStream, err: ErrOverCap, backoff: retryAfter}
				segCancel()
				return
			}
			if err := draft.writeVideo(frag); err != nil {
				if errors.Is(err, ErrNoRoom) {
					videoRes = trackResult{outcome: outNoRoom, err: err}
				} else {
					c.warnOnce(ac, "write-video", "writing video capture segment", "err", err)
					videoRes = trackResult{outcome: outBadStream, err: err, backoff: retryAfter}
				}
				segCancel()
				return
			}
			videoWritten += fragLen
			recordBytes(true, at, fragLen)
		}
	}()

	wg.Wait()
	stopTimers()

	res = combineTrackOutcomes(audioRes, videoRes)
	if !ac.accept(job.epoch) && res.outcome != outNoRoom && res.outcome != outLimit {
		res = trackResult{outcome: outGateClosed}
	} else if job.rolledOver.Load() && res.outcome != outNoRoom && res.outcome != outLimit && res.outcome != outBadStream {
		res = trackResult{outcome: outRolledOver}
	}

	hasBoth, audioBytes, videoBytes := draft.stats()
	if audioOpened && videoOpened && hasBoth {
		var gapWhy Reason
		if res.outcome == outBadStream || res.outcome == outEOF {
			gapWhy = Lost
		}
		dur := last.Sub(ac.startedAt).Seconds()
		if dur < 0 {
			dur = 0
		}
		if _, err := draft.commit(start, last, ac.takeGaps(), dur); err != nil {
			c.warnOnce(ac, "commit", "saving capture segment", "err", err)
			ac.onPairedDraftAborted(audioBytes, videoBytes, last, gapWhy, true)
			return
		}
		ac.onPairedDraftCommitted(audioBytes, videoBytes, last, gapWhy)
	} else {
		draft.abort()
		var gapWhy Reason
		if opened && (res.outcome == outBadStream || res.outcome == outEOF || res.outcome == outDialFailed) {
			gapWhy = Lost
		}
		gapAt := start
		if gapAt.IsZero() {
			gapAt = c.now()
		}
		ac.onPairedDraftAborted(audioBytes, videoBytes, gapAt, gapWhy, false)
	}
}
