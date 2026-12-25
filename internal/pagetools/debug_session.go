package pagetools

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Oni-giri/browser-pier/internal/cdp"
	"github.com/Oni-giri/browser-pier/internal/fence"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

const (
	// DefaultDebugTTL is the default lifetime of a bounded debugging session.
	DefaultDebugTTL = 5 * time.Minute
	// MaxDebugTTL is the hard upper bound on a debugging session's TTL.
	MaxDebugTTL = 15 * time.Minute
	// MinDebugTTL is the minimum accepted TTL when explicitly set.
	MinDebugTTL = 1 * time.Second

	// DefaultDebugMaxEvents caps retained events per recording.
	DefaultDebugMaxEvents = 500
	// DefaultDebugMaxBytes caps accounted memory per recording.
	DefaultDebugMaxBytes = 256 << 10 // 256 KiB
	// DefaultDebugGlobalBytes caps accounted memory across all recordings.
	DefaultDebugGlobalBytes = 4 << 20 // 4 MiB
	// DefaultDebugMaxRecordings caps retained recordings across the server.
	DefaultDebugMaxRecordings = 16
	// DefaultDebugRateBurst is the token-bucket burst for page-emitted events.
	DefaultDebugRateBurst = 200
	// DefaultDebugRatePerSec is the steady refill rate for page-emitted events.
	DefaultDebugRatePerSec = 100.0

	maxDebugLabelRunes      = 120
	maxDebugStatusBytes     = 8000
	defaultDebugStatusLimit = 50
	maxDebugStatusLimit     = 100
	debugEventOverheadBytes = 128
	debugConnMaxMessage     = 1 << 20 // 1 MiB retained prefix for oversized messages
	debugTeardownTimeout    = 2 * time.Second
)

// debugConnAllowList is the narrow read-only CDP allow-list used by a managed
// debugging session connection. It excludes all Input.*, DOM.*, DOMSnapshot.*,
// Page.navigate, and Target.createTarget/closeTarget commands, and generic
// Call still forbids every domain enable/disable and Network.setCacheDisabled.
var debugConnAllowList = cdp.WithDebugSession(cdp.NewAllowList("debug session",
	"Target.getTargets", "Target.attachToTarget", "Target.detachFromTarget",
	"Page.getFrameTree", "Page.getNavigationHistory", "Page.createIsolatedWorld",
	"Runtime.evaluate", "Runtime.callFunctionOn",
))

var (
	debugTabIDPattern = regexp.MustCompile(`^t[1-9][0-9]{0,6}$`)
	debugIDPattern    = regexp.MustCompile(`^([a-z][a-z0-9]{3})-g([1-9][0-9]{0,8})-e([1-9][0-9]{0,11})$`)
)

// DebugIn is the input for browser_debug / POST /api/sessions/{id}/debug.
type DebugIn struct {
	// Action is start, status, mark, clear or stop.
	Action string `json:"action"`
	// TTLSeconds sets the recording lifetime on start (default 300, max 900).
	TTLSeconds *int `json:"ttl_seconds,omitempty"`
	// DisableCache toggles reversible Network.setCacheDisabled on start.
	DisableCache *bool `json:"disable_cache,omitempty"`
	// BypassServiceWorker toggles reversible Network.setBypassServiceWorker on start.
	BypassServiceWorker *bool `json:"bypass_service_worker,omitempty"`
	// TabID selects a specific tab (like t1) on start; omitted uses active tab.
	TabID string `json:"tab_id,omitempty"`
	// Label names a mark boundary on mark (default "mark", max 120 chars).
	Label *string `json:"label,omitempty"`
	// After is a generation-scoped event ID cursor on status.
	After string `json:"after,omitempty"`
	// Limit caps how many events status returns (default 50, max 100).
	Limit *int `json:"limit,omitempty"`
}

func (in DebugIn) validate() error {
	switch in.Action {
	case "start", "status", "mark", "clear", "stop":
	default:
		return &Error{Status: http.StatusBadRequest, Msg: "action: want start, status, mark, clear or stop"}
	}
	if in.Action != "start" {
		if in.TTLSeconds != nil {
			return &Error{Status: http.StatusBadRequest, Msg: "ttl_seconds is only allowed with action start"}
		}
		if in.DisableCache != nil {
			return &Error{Status: http.StatusBadRequest, Msg: "disable_cache is only allowed with action start"}
		}
		if in.BypassServiceWorker != nil {
			return &Error{Status: http.StatusBadRequest, Msg: "bypass_service_worker is only allowed with action start"}
		}
		if in.TabID != "" {
			return &Error{Status: http.StatusBadRequest, Msg: "tab_id is only allowed with action start"}
		}
	}
	if in.Action != "mark" && in.Label != nil {
		return &Error{Status: http.StatusBadRequest, Msg: "label is only allowed with action mark"}
	}
	if in.Action != "status" {
		if in.After != "" {
			return &Error{Status: http.StatusBadRequest, Msg: "after is only allowed with action status"}
		}
		if in.Limit != nil {
			return &Error{Status: http.StatusBadRequest, Msg: "limit is only allowed with action status"}
		}
	}
	if in.TTLSeconds != nil {
		// Check the input before converting to nanoseconds, which can overflow.
		if *in.TTLSeconds < int(MinDebugTTL/time.Second) || *in.TTLSeconds > int(MaxDebugTTL/time.Second) {
			return &Error{Status: http.StatusBadRequest, Msg: fmt.Sprintf("ttl_seconds: want %d to %d", int(MinDebugTTL/time.Second), int(MaxDebugTTL/time.Second))}
		}
	}
	if in.TabID != "" && !debugTabIDPattern.MatchString(in.TabID) {
		return &Error{Status: http.StatusBadRequest, Msg: "tab_id: want a tab id such as t1 from tabs"}
	}
	if in.Label != nil {
		if err := validateDebugLabel(*in.Label); err != nil {
			return err
		}
	}
	if in.After != "" {
		if _, _, _, ok := parseDebugEventID(in.After); !ok {
			return &Error{Status: http.StatusBadRequest, Msg: "after: invalid debug event id"}
		}
	}
	if in.Limit != nil && (*in.Limit < 1 || *in.Limit > maxDebugStatusLimit) {
		return &Error{Status: http.StatusBadRequest, Msg: fmt.Sprintf("limit: want 1 to %d", maxDebugStatusLimit)}
	}
	return nil
}

func validateDebugLabel(s string) error {
	if !utf8.ValidString(s) {
		return &Error{Status: http.StatusBadRequest, Msg: "label: must be valid UTF-8"}
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || utf8.RuneCountInString(trimmed) > maxDebugLabelRunes {
		return &Error{Status: http.StatusBadRequest, Msg: fmt.Sprintf("label: want 1 to %d characters", maxDebugLabelRunes)}
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return &Error{Status: http.StatusBadRequest, Msg: "label: control characters are not allowed"}
		}
	}
	return nil
}

func parseDebugEventID(id string) (epoch string, gen uint64, seq uint64, ok bool) {
	m := debugIDPattern.FindStringSubmatch(id)
	if m == nil {
		return "", 0, 0, false
	}
	g, err1 := strconv.ParseUint(m[2], 10, 64)
	s, err2 := strconv.ParseUint(m[3], 10, 64)
	if err1 != nil || err2 != nil || g == 0 || s == 0 {
		return "", 0, 0, false
	}
	return m[1], g, s, true
}

func formatDebugEventID(epoch string, gen, seq uint64) string {
	return fmt.Sprintf("%s-g%d-e%d", epoch, gen, seq)
}

func newDebugEpoch() string {
	const letters = "abcdefghijklmnopqrstuvwxyz"
	const alnum = letters + "0123456789"
	pick := func(set string) byte {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(set))))
		return set[n.Int64()]
	}
	return string([]byte{pick(letters), pick(alnum), pick(alnum), pick(alnum)})
}

// DebugConfig configures bounds and rate limits for bounded debug recordings.
type DebugConfig struct {
	DefaultTTL         time.Duration
	MaxTTL             time.Duration
	MaxEvents          int
	MaxBytes           int
	GlobalBytes        int
	MaxRecordings      int
	MaxWireBytes       int
	MaxRequests        int
	MaxRequestBytes    int
	GlobalRequestBytes int
	MaxPendingBodyJobs int
	RateBurst          float64
	RatePerSec         float64
}

func defaultDebugConfig() DebugConfig {
	return DebugConfig{
		DefaultTTL:         DefaultDebugTTL,
		MaxTTL:             MaxDebugTTL,
		MaxEvents:          DefaultDebugMaxEvents,
		MaxBytes:           DefaultDebugMaxBytes,
		GlobalBytes:        DefaultDebugGlobalBytes,
		MaxRecordings:      DefaultDebugMaxRecordings,
		MaxWireBytes:       cdp.DefaultDebugMaxWireBytes,
		MaxRequests:        DefaultDebugMaxRequests,
		MaxRequestBytes:    DefaultDebugMaxRequestBytes,
		GlobalRequestBytes: DefaultDebugGlobalRequestBytes,
		MaxPendingBodyJobs: cdp.DefaultDebugMaxBodyJobs,
		RateBurst:          DefaultDebugRateBurst,
		RatePerSec:         DefaultDebugRatePerSec,
	}
}

// DebugTimer is a cancellable timer returned by a clock's AfterFunc.
type DebugTimer interface {
	Stop() bool
}

// DebugRecord is one scrubbed, bounded, generation-scoped event in a
// debugging session. Passed by value to reusable DebugRecordHook consumers.
type DebugRecord struct {
	ID               string
	Generation       uint64
	Seq              uint64
	LastSeq          uint64
	At               time.Time
	LastAt           time.Time
	OffsetMS         int64
	ObservedMS       int64 // latest local observation, independent of Runtime.Timestamp
	HopSeq           uint64
	FrameScope       string
	Initiator        string
	LastOffsetMS     int64
	Count            int
	Kind             string // mark, action, navigation, popup, dialog, console, network, intervention
	SubKind          string
	Context          string // page, worker, service_worker (console events)
	WorkerURL        string
	Method           string
	URL              string
	Status           int
	Cached           bool
	DurationMS       int64
	Message          string
	Error            string
	Label            string
	Frames           []cdp.ConsoleFrame
	FramesTruncated  bool
	OmittedFrames    int
	PreviewTruncated bool
}

// DebugRecordHook is a reusable observer hook for future in-process consumers
// of finalized, scrubbed debug records. Implementations must not block or call
// back into Tools.
type DebugRecordHook interface {
	OnRecord(sessionID, profile string, rec DebugRecord)
	OnReset(sessionID, profile, reason string)
}

// AddDebugHook registers a reusable observer hook on t and returns an
// unsubscribe function.
func (t *Tools) AddDebugHook(h DebugRecordHook) func() {
	if t == nil || t.debug == nil || h == nil {
		return func() {}
	}
	return t.debug.addHook(h)
}

// SetDebugConfig overrides debug session limits (primarily for tests).
func (t *Tools) SetDebugConfig(cfg DebugConfig) {
	if t == nil || t.debug == nil {
		return
	}
	t.debug.setConfig(cfg)
}

// SetDebugClock injects a clock and timer factory for deterministic tests.
func (t *Tools) SetDebugClock(now func() time.Time, afterFunc func(time.Duration, func()) DebugTimer) {
	if t == nil || t.debug == nil {
		return
	}
	t.debug.setClock(now, afterFunc)
}

type debugState string

const (
	debugActive     debugState = "active"
	debugStopped    debugState = "stopped"
	debugIntervened debugState = "intervened"
)

type debugKey struct {
	sessionID string
	tokenID   string
}

type debugDrops struct {
	Evicted      int
	Oversize     int
	Backpressure int
	Malformed    int
}

func (d debugDrops) Total() int {
	return d.Evicted + d.Oversize + d.Backpressure + d.Malformed
}

type debugRecording struct {
	key             debugKey
	profile         string
	epoch           string
	gen             uint64
	lastSeq         uint64
	targetID        string
	tabID           string
	state           debugState
	stopReason      string
	disableCache    bool
	cacheTouched    bool
	cacheRestore    bool
	bypassSW        bool
	swBypassTouched bool
	swBypassRestore bool
	sim             cdp.DebugSimulationState
	viewportTouched bool
	viewportRestore bool
	networkTouched  bool
	networkRestore  bool

	startedAt time.Time
	stoppedAt time.Time
	expiresAt time.Time
	timer     DebugTimer

	// Token bucket for page-emitted event backpressure (guarded by ds.mu).
	tokens     float64
	lastRefill time.Time

	events          []DebugRecord
	bytes           int
	drops           debugDrops
	consoleCoverage cdp.ConsoleCoverage

	// Bounded per-hop HTTP request details (accounted separately from events).
	policy     profiles.DevToolsOriginPolicy
	lastReqSeq uint64
	requests   []*debugRequestRecord
	reqByHop   map[uint64]*debugRequestRecord
	reqBytes   int
	reqEvicted int

	// Managed single CDP connection & stream while active.
	conn   *cdp.Conn
	tgt    *cdp.Target
	stream *cdp.DebugStream
	// teardownDone is created once teardown begins and closed once CDP
	// teardown, conn.Close and reader exit have completed.
	teardownDone chan struct{}
}

type debugStore struct {
	m   *sessions.Manager
	log *slog.Logger

	mu               sync.Mutex
	cfg              DebugConfig
	now              func() time.Time
	afterFunc        func(time.Duration, func()) DebugTimer
	records          map[debugKey]*debugRecording
	sessionActive    map[string]debugKey        // at most one active recording per session
	sessionTeardown  map[string]<-chan struct{} // latest in-flight CDP teardown per session
	totalBytes       int
	totalReqBytes    int
	hooks            map[uint64]DebugRecordHook
	nextHookID       uint64
	streamHooks      map[uint64]DebugStreamHook
	nextStreamHookID uint64
	closed           bool

	teardownWG sync.WaitGroup
}

func newDebugStore(m *sessions.Manager, log *slog.Logger) *debugStore {
	return &debugStore{
		m:   m,
		log: log,
		cfg: defaultDebugConfig(),
		now: time.Now,
		afterFunc: func(d time.Duration, f func()) DebugTimer {
			return time.AfterFunc(d, f)
		},
		records:         map[debugKey]*debugRecording{},
		sessionActive:   map[string]debugKey{},
		sessionTeardown: map[string]<-chan struct{}{},
		hooks:           map[uint64]DebugRecordHook{},
		streamHooks:     map[uint64]DebugStreamHook{},
	}
}

func (ds *debugStore) setConfig(cfg DebugConfig) {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	def := defaultDebugConfig()
	if cfg.DefaultTTL <= 0 {
		cfg.DefaultTTL = def.DefaultTTL
	}
	if cfg.MaxTTL <= 0 {
		cfg.MaxTTL = def.MaxTTL
	}
	if cfg.MaxEvents <= 0 {
		cfg.MaxEvents = def.MaxEvents
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = def.MaxBytes
	}
	if cfg.GlobalBytes <= 0 {
		cfg.GlobalBytes = def.GlobalBytes
	}
	if cfg.MaxRecordings <= 0 {
		cfg.MaxRecordings = def.MaxRecordings
	}
	if cfg.MaxWireBytes <= 0 {
		cfg.MaxWireBytes = def.MaxWireBytes
	}
	if cfg.MaxRequests <= 0 {
		cfg.MaxRequests = def.MaxRequests
	}
	if cfg.MaxRequestBytes <= 0 {
		cfg.MaxRequestBytes = def.MaxRequestBytes
	}
	if cfg.GlobalRequestBytes <= 0 {
		cfg.GlobalRequestBytes = def.GlobalRequestBytes
	}
	if cfg.MaxPendingBodyJobs <= 0 {
		cfg.MaxPendingBodyJobs = def.MaxPendingBodyJobs
	}
	if cfg.RateBurst <= 0 {
		cfg.RateBurst = def.RateBurst
	}
	if cfg.RatePerSec <= 0 {
		cfg.RatePerSec = def.RatePerSec
	}
	ds.cfg = cfg
}

func (ds *debugStore) setClock(now func() time.Time, afterFunc func(time.Duration, func()) DebugTimer) {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	if now != nil {
		ds.now = now
	}
	if afterFunc != nil {
		ds.afterFunc = afterFunc
	}
}

func (ds *debugStore) addHook(h DebugRecordHook) func() {
	ds.mu.Lock()
	ds.nextHookID++
	id := ds.nextHookID
	ds.hooks[id] = h
	ds.mu.Unlock()
	return func() {
		ds.mu.Lock()
		delete(ds.hooks, id)
		ds.mu.Unlock()
	}
}

func (ds *debugStore) hooksSnapshotLocked() []DebugRecordHook {
	if len(ds.hooks) == 0 {
		return nil
	}
	out := make([]DebugRecordHook, 0, len(ds.hooks))
	for _, h := range ds.hooks {
		out = append(out, h)
	}
	return out
}

func recordSize(r DebugRecord) int {
	n := debugEventOverheadBytes + len(r.ID) + len(r.Kind) + len(r.SubKind) +
		len(r.Context) + len(r.WorkerURL) + len(r.FrameScope) + len(r.Initiator) +
		len(r.Method) + len(r.URL) + len(r.Message) + len(r.Error) + len(r.Label)
	for _, f := range r.Frames {
		n += 32 + len(f.URL) + len(f.Function)
	}
	return n
}

func (ds *debugStore) scrubFunc(profile string) func(string) string {
	if ds.m == nil {
		return func(s string) string { return s }
	}
	sc := ds.m.Scrubber(func(p string) bool { return p == profile })
	if sc == nil {
		return func(s string) string { return s }
	}
	return sc.String
}

// Debug executes browser_debug (start, status, mark, clear, stop).
func (t *Tools) Debug(ctx context.Context, s sessions.Session, who Caller, in DebugIn) (string, error) {
	if err := in.validate(); err != nil {
		return "", err
	}
	if s.Mode != profiles.ModeAPI {
		return "", &Error{Status: http.StatusConflict, Msg: "DevTools require API mode. Visual mode cannot attach to the page."}
	}
	if !t.devToolsEnabled(ctx, s.Profile) {
		return "", &Error{Status: http.StatusForbidden, Msg: "DevTools are disabled for this profile."}
	}
	switch in.Action {
	case "start":
		return t.debugStart(ctx, s, who, in)
	case "status":
		return t.debugStatus(ctx, s, who, in)
	case "mark":
		return t.debugMark(ctx, s, who, in)
	case "clear":
		return t.debugClear(ctx, s, who)
	case "stop":
		return t.debugStop(ctx, s, who)
	default:
		return "", &Error{Status: http.StatusBadRequest, Msg: "action: want start, status, mark, clear or stop"}
	}
}

func (t *Tools) debugStart(ctx context.Context, s sessions.Session, who Caller, in DebugIn) (string, error) {
	if s.State == sessions.NeedsHelp {
		return "", &Error{Status: http.StatusConflict, Msg: sessions.ErrHandedOver.Error()}
	}
	if s.State != sessions.Running {
		return "", &Error{Status: http.StatusConflict, Msg: "the session is " + string(s.State) + ", not running"}
	}
	// ReadLease serializes with page calls, checks token revocation, and is
	// immediately cancelled by human takeover/handoff/stop without imposing a
	// 5-second agentQuiet lockout on a person taking control.
	lease, err := t.m.ReadLease(ctx, s.ID, who.TokenID)
	if err != nil {
		return "", leaseError(err)
	}
	defer lease.Release()

	prof, ok := t.devToolsProfile(lease.Ctx, s.Profile)
	if !ok {
		return "", &Error{Status: http.StatusForbidden, Msg: "DevTools are disabled for this profile."}
	}
	originPolicy := prof.DevToolsOriginPolicy()

	ds := t.debug
	ds.mu.Lock()
	ds.pruneExpiredLocked(ds.now())
	if ds.closed {
		ds.mu.Unlock()
		return "", &Error{Status: http.StatusServiceUnavailable, Msg: "BrowserPier is shutting down"}
	}
	if _, busy := ds.sessionActive[s.ID]; busy {
		ds.mu.Unlock()
		return "", &Error{Status: http.StatusConflict, Msg: "a debug recording is already active on this session"}
	}
	prevTeardown := ds.sessionTeardown[s.ID]
	cfg := ds.cfg
	nowFn := ds.now
	ds.mu.Unlock()

	if prevTeardown != nil {
		select {
		case <-prevTeardown:
		case <-lease.Ctx.Done():
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", leaseError(context.Cause(lease.Ctx))
		}
		ds.mu.Lock()
		ds.pruneExpiredLocked(ds.now())
		if ds.closed {
			ds.mu.Unlock()
			return "", &Error{Status: http.StatusServiceUnavailable, Msg: "BrowserPier is shutting down"}
		}
		if _, busy := ds.sessionActive[s.ID]; busy {
			ds.mu.Unlock()
			return "", &Error{Status: http.StatusConflict, Msg: "a debug recording is already active on this session"}
		}
		ds.mu.Unlock()
	}

	ttl := cfg.DefaultTTL
	if in.TTLSeconds != nil {
		ttl = time.Duration(*in.TTLSeconds) * time.Second
		if ttl > cfg.MaxTTL {
			return "", &Error{Status: http.StatusBadRequest, Msg: fmt.Sprintf("ttl_seconds: at most %d", int(cfg.MaxTTL/time.Second))}
		}
	}
	disableCache := in.DisableCache != nil && *in.DisableCache
	bypassSW := in.BypassServiceWorker != nil && *in.BypassServiceWorker

	// Single managed connection for the entire capture.
	conn, err := cdp.Dial(lease.Ctx, t.m.Layout().ControlSocket(s.Profile), debugConnAllowList, cdp.Options{MaxMessage: debugConnMaxMessage})
	if err != nil {
		c := &call{t: t, sess: s, who: who, ctx: ctx, lease: lease}
		return "", c.fail(err)
	}
	committed := false
	var tgt *cdp.Target
	var stream *cdp.DebugStream
	defer func() {
		if !committed {
			closeDebugConnection(stream, tgt, conn)
		}
	}()

	// Select target on the same managed connection.
	c := &call{t: t, sess: s, who: who, ctx: ctx, lease: lease, conn: conn}
	c.st = t.state(s.ID, lease.Generation)
	if in.TabID != "" {
		if _, err := c.listTabs(lease.Ctx); err != nil {
			return "", c.fail(err)
		}
		tb, err := c.tabByID(in.TabID)
		if err != nil {
			return "", err
		}
		attached, err := c.attach(lease.Ctx, tb.target)
		if err != nil {
			return "", c.fail(err)
		}
		tgt = attached
		c.tgt = attached
		c.tab = tb
	} else {
		if err := c.findActive(); err != nil {
			return "", c.fail(err)
		}
		tgt = c.tgt
	}

	top, err := c.topFrame(lease.Ctx, tgt)
	if err != nil {
		return "", c.fail(err)
	}

	tabID := ""
	if c.tab != nil {
		tabID = c.tab.id
	}
	key := debugKey{sessionID: s.ID, tokenID: who.TokenID}
	epoch := newDebugEpoch()
	startedAt := nowFn()
	rec := &debugRecording{
		key:             key,
		profile:         s.Profile,
		epoch:           epoch,
		gen:             1,
		targetID:        tgt.ID,
		tabID:           tabID,
		state:           debugActive,
		disableCache:    disableCache,
		cacheTouched:    disableCache,
		bypassSW:        bypassSW,
		swBypassTouched: bypassSW,
		sim: cdp.DebugSimulationState{
			CacheDisabled:       disableCache,
			BypassServiceWorker: bypassSW,
		},
		policy:     originPolicy,
		reqByHop:   map[uint64]*debugRequestRecord{},
		startedAt:  startedAt,
		expiresAt:  startedAt.Add(ttl),
		tokens:     cfg.RateBurst,
		lastRefill: startedAt,
		conn:       conn,
		tgt:        tgt,
	}

	minCutoff := startedAt
	if !lease.DiagnosticsSince.IsZero() && lease.DiagnosticsSince.After(minCutoff) && lease.DiagnosticsSince.Sub(minCutoff) < time.Hour {
		minCutoff = lease.DiagnosticsSince
	}
	minTS := float64(minCutoff.UnixMilli())
	obs := &debugStreamObserver{ds: ds, key: key, epoch: epoch}
	stream, err = tgt.StartDebugStream(lease.Ctx, cdp.DebugStreamOptions{
		DisableCache:        disableCache,
		BypassServiceWorker: bypassSW,
		TopFrameID:          top.ID,
		TopFrameURL:         top.URL,
		MinTimestampMS:      minTS,
		MaxWireBytes:        cfg.MaxWireBytes,
		CaptureBodies:       !originPolicy.MetadataOnly(),
		MaxPendingBodyJobs:  cfg.MaxPendingBodyJobs,
		OriginAllowed:       func(chain []string) bool { return originPolicy.AllowsRedirectChain(chain...) },
		Now:                 nowFn,
		Observer:            obs,
		RequestObserver:     obs,
		StreamHook:          obs,
	})
	if err != nil {
		return "", c.fail(err)
	}
	rec.stream = stream

	if lease.Ctx.Err() != nil {
		return "", c.fail(lease.Ctx.Err())
	}
	if !t.devToolsEnabled(lease.Ctx, s.Profile) {
		return "", &Error{Status: http.StatusForbidden, Msg: "DevTools are disabled for this profile."}
	}

	// Atomically verify under Manager.mu that no takeover/handoff/stop/hold or
	// token revocation raced with startup, then register under ds.mu (lock order: m.mu -> ds.mu).
	var commitErr error
	err = t.m.CommitDebugStart(s.ID, lease.Generation, func() error {
		if lease.Ctx.Err() != nil {
			if ctx.Err() != nil {
				commitErr = ctx.Err()
			} else {
				commitErr = leaseError(context.Cause(lease.Ctx))
			}
			return commitErr
		}
		commitErr = ds.registerRecording(rec)
		return commitErr
	})
	if err != nil {
		if commitErr != nil {
			return "", commitErr
		}
		return "", leaseError(err)
	}
	committed = true
	t.m.NoteFor(ctx, s.ID, who.Agent, "Started a debug recording")

	scrub := ds.scrubFunc(s.Profile)
	ds.mu.Lock()
	text := ds.renderLocked(rec, "", 0, ds.now(), scrub)
	ds.mu.Unlock()
	return fence.Wrap("browser debug", text), nil
}

// registerRecording publishes a fully initialized stream during CommitDebugStart.
func (ds *debugStore) registerRecording(rec *debugRecording) error {
	key, epoch := rec.key, rec.epoch
	ds.mu.Lock()
	defer ds.mu.Unlock()
	if ds.closed {
		return &Error{Status: http.StatusServiceUnavailable, Msg: "BrowserPier is shutting down"}
	}
	ds.pruneExpiredLocked(ds.now())
	if _, busy := ds.sessionActive[key.sessionID]; busy {
		return &Error{Status: http.StatusConflict, Msg: "a debug recording is already active on this session"}
	}
	if ds.sessionTeardown[key.sessionID] != nil {
		return &Error{Status: http.StatusConflict, Msg: "a previous debug recording is still detaching; try again"}
	}
	// Domain setup consumes part of the lifetime. Reject a late start before
	// replacing an earlier capture and let the deferred cleanup detach it.
	remaining := rec.expiresAt.Sub(ds.now())
	if remaining <= 0 {
		return &Error{Status: http.StatusConflict, Msg: "debug capture expired during setup"}
	}
	// A close notification before registration cannot find this epoch.
	// Check under the same lock as OnDebugClose so any later close sees
	// the registered recording. Preserve previous evidence on failure.
	if rec.stream.Disconnected() {
		return &Error{Status: http.StatusConflict, Msg: "debug target disconnected during setup"}
	}
	// Replace any previous stopped/intervened recording for the same (session, token).
	if old, ok := ds.records[key]; ok {
		ds.removeRecordLocked(key, old)
	}
	// Evict oldest inactive recording if global recording cap reached.
	for len(ds.records) >= ds.cfg.MaxRecordings {
		if !ds.evictOldestInactiveLocked(nil) {
			return &Error{Status: http.StatusConflict, Msg: "too many active debug recordings on this server; stop one first"}
		}
	}
	ds.records[key] = rec
	ds.sessionActive[key.sessionID] = key
	rec.timer = ds.afterFunc(remaining, func() { ds.expire(key, epoch) })
	return nil
}

func (t *Tools) debugStatus(ctx context.Context, s sessions.Session, who Caller, in DebugIn) (string, error) {
	if err := t.m.SessionCanDebug(s.ID); err != nil {
		return "", leaseError(err)
	}
	if err := t.m.CheckToken(ctx, who.TokenID); err != nil {
		return "", leaseError(err)
	}
	limit := defaultDebugStatusLimit
	if in.Limit != nil {
		limit = *in.Limit
	}
	ds := t.debug
	scrub := ds.scrubFunc(s.Profile)
	ds.mu.Lock()
	now := ds.now()
	ds.pruneExpiredLocked(now)
	key := debugKey{sessionID: s.ID, tokenID: who.TokenID}
	rec, ok := ds.records[key]
	if !ok {
		ds.mu.Unlock()
		if in.After != "" {
			return "", &Error{Status: http.StatusConflict, Msg: "stale debug event id: the recording was cleared, expired, or restarted"}
		}
		return fence.Wrap("browser debug", "state: none\nNo active or retained debug recording for this agent on this session."), nil
	}
	if in.After != "" {
		epoch, gen, seq, valid := parseDebugEventID(in.After)
		if !valid || epoch != rec.epoch || gen != rec.gen || seq > rec.lastSeq {
			ds.mu.Unlock()
			return "", &Error{Status: http.StatusConflict, Msg: "stale debug event id: the recording was cleared, expired, or restarted"}
		}
	}
	text := ds.renderLocked(rec, in.After, limit, now, scrub)
	ds.mu.Unlock()
	return fence.Wrap("browser debug", text), nil
}

func (t *Tools) debugMark(ctx context.Context, s sessions.Session, who Caller, in DebugIn) (string, error) {
	if err := t.m.SessionCanDebug(s.ID); err != nil {
		return "", leaseError(err)
	}
	if err := t.m.CheckToken(ctx, who.TokenID); err != nil {
		return "", leaseError(err)
	}
	rawLabel := "mark"
	if in.Label != nil {
		rawLabel = *in.Label
	}
	scrub := t.debug.scrubFunc(s.Profile)
	label := sanitizeDebugLabel(rawLabel, scrub)

	ds := t.debug
	ds.mu.Lock()
	now := ds.now()
	ds.pruneExpiredLocked(now)
	key := debugKey{sessionID: s.ID, tokenID: who.TokenID}
	rec, ok := ds.records[key]
	if !ok || rec.state != debugActive {
		msg := "no active debug recording on this session"
		if ok && rec.state == debugIntervened {
			msg = "debug recording stopped due to human takeover; start a new recording explicitly"
		}
		ds.mu.Unlock()
		return "", &Error{Status: http.StatusConflict, Msg: msg}
	}
	ev, stored := ds.appendRecordLocked(rec, DebugRecord{
		Kind:  "mark",
		Label: label,
	}, now)
	var hooks []DebugRecordHook
	var text string
	if stored {
		hooks = ds.hooksSnapshotLocked()
		text = ds.renderHeaderLocked(rec, now) + "\n---\n" + formatDebugRecordLine(ev, scrub)
	} else {
		text = ds.renderHeaderLocked(rec, now) + "\n---\n(mark dropped: recording byte limit reached)"
	}
	ds.mu.Unlock()

	if stored {
		for _, h := range hooks {
			h.OnRecord(s.ID, s.Profile, ev)
		}
	}
	return fence.Wrap("browser debug", text), nil
}

func (t *Tools) debugClear(ctx context.Context, s sessions.Session, who Caller) (string, error) {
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
	if !ok || rec.state != debugActive {
		msg := "no active debug recording on this session"
		if ok && rec.state == debugIntervened {
			msg = "debug recording stopped due to human takeover; start a new recording explicitly"
		}
		ds.mu.Unlock()
		return "", &Error{Status: http.StatusConflict, Msg: msg}
	}
	ds.totalBytes -= rec.bytes
	rec.events = nil
	rec.bytes = 0
	rec.drops = debugDrops{}
	rec.consoleCoverage = cdp.ConsoleCoverage{}
	ds.clearRequestsLocked(rec)
	rec.gen++
	hooks := ds.hooksSnapshotLocked()
	text := ds.renderHeaderLocked(rec, now) + "\nCleared prior events; previous event IDs are now invalid."
	ds.mu.Unlock()

	for _, h := range hooks {
		h.OnReset(s.ID, s.Profile, "cleared")
	}
	return fence.Wrap("browser debug", text), nil
}

func (t *Tools) debugStop(ctx context.Context, s sessions.Session, who Caller) (string, error) {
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
	if !ok || rec.state != debugActive {
		msg := "no active debug recording on this session"
		if ok && rec.state == debugIntervened {
			msg = "debug recording stopped due to human takeover; start a new recording explicitly"
		}
		ds.mu.Unlock()
		return "", &Error{Status: http.StatusConflict, Msg: msg}
	}
	rec.state = debugStopped
	rec.stopReason = "stopped"
	rec.stoppedAt = now
	if rec.stream != nil {
		rec.consoleCoverage = mergeConsoleCoverage(rec.consoleCoverage, rec.stream.ConsoleCoverage())
	}
	ds.finalizePendingBodiesOnStopLocked(rec)
	if cur, exists := ds.sessionActive[s.ID]; exists && cur == key {
		delete(ds.sessionActive, s.ID)
	}
	done := ds.startTeardownLocked(rec)
	ds.mu.Unlock()

	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	if err := t.m.SessionCanDebug(s.ID); err != nil {
		return "", leaseError(err)
	}
	t.m.NoteFor(ctx, s.ID, who.Agent, "Stopped a debug recording")

	scrub := ds.scrubFunc(s.Profile)
	ds.mu.Lock()
	now = ds.now()
	ds.pruneExpiredLocked(now)
	rec, ok = ds.records[key]
	if !ok {
		ds.mu.Unlock()
		return fence.Wrap("browser debug", "state: none\nDebug recording stopped and expired."), nil
	}
	text := ds.renderLocked(rec, "", defaultDebugStatusLimit, now, scrub)
	ds.mu.Unlock()
	return fence.Wrap("browser debug", text), nil
}

// Boundary hooks called from act, navigate, and listTabs. They are fast,
// in-memory lookups that send zero CDP commands and do nothing when no active
// recording owned by tokenID matches targetID.
func (t *Tools) noteDebugAction(sessionID, tokenID, targetID, phase, summary string) {
	if t == nil || t.debug == nil {
		return
	}
	t.debug.noteBoundary(sessionID, tokenID, targetID, "action", phase, "", summary)
}

func (t *Tools) noteDebugNavigate(sessionID, tokenID, targetID, phase, navAction, rawURL string) {
	if t == nil || t.debug == nil {
		return
	}
	sub := phase
	if navAction != "" {
		sub = phase + ":" + navAction
	}
	t.debug.noteBoundary(sessionID, tokenID, targetID, "navigation", sub, rawURL, "")
}

func (t *Tools) noteDebugPopup(sessionID, tokenID, openerTargetID, tabID, rawURL string) {
	if t == nil || t.debug == nil || openerTargetID == "" {
		return
	}
	t.debug.noteBoundary(sessionID, tokenID, openerTargetID, "popup", "tab_opened", rawURL, tabID)
}

func (ds *debugStore) noteBoundary(sessionID, tokenID, targetID, kind, subKind, rawURL, summary string) {
	ds.mu.Lock()
	key, ok := ds.sessionActive[sessionID]
	if !ok || key.tokenID != tokenID {
		ds.mu.Unlock()
		return
	}
	rec := ds.records[key]
	if rec == nil || rec.state != debugActive || rec.targetID != targetID {
		ds.mu.Unlock()
		return
	}
	now := ds.now()
	if !now.Before(rec.expiresAt) {
		// Retire the recording immediately without waiting for browser I/O.
		ds.pruneExpiredLocked(now)
		ds.mu.Unlock()
		return
	}
	profile := rec.profile
	ds.mu.Unlock()

	scrub := ds.scrubFunc(profile)
	safeURL := ""
	if rawURL != "" {
		safeURL = debugURL(rawURL, scrub)
	}
	safeSummary := ""
	if summary != "" {
		safeSummary = capText(collapse(scrub(fence.Clean(summary))), maxDebugLabelRunes)
	}

	ds.mu.Lock()
	// Scrubbing ran outside the lock. Never move a boundary to a new recording.
	if ds.records[key] != rec || rec.state != debugActive {
		ds.mu.Unlock()
		return
	}
	now = ds.now()
	if !now.Before(rec.expiresAt) {
		ds.pruneExpiredLocked(now)
		ds.mu.Unlock()
		return
	}
	ev, stored := ds.appendRecordLocked(rec, DebugRecord{
		Kind:    kind,
		SubKind: subKind,
		URL:     safeURL,
		Message: safeSummary,
	}, now)
	var hooks []DebugRecordHook
	if stored {
		hooks = ds.hooksSnapshotLocked()
	}
	ds.mu.Unlock()

	if stored {
		for _, h := range hooks {
			h.OnRecord(sessionID, profile, ev)
		}
	}
}

// debugStreamObserver bridges cdp.DebugStream events into debugStore.
type debugStreamObserver struct {
	ds    *debugStore
	key   debugKey
	epoch string
}

func (o *debugStreamObserver) OnDebugEvent(ev cdp.DebugEvent) {
	ds := o.ds
	ds.mu.Lock()
	rec, ok := ds.records[o.key]
	if !ok || rec.epoch != o.epoch || rec.state != debugActive {
		ds.mu.Unlock()
		return
	}
	wallNow := ds.now()
	evAt := ev.At
	if evAt.IsZero() {
		evAt = wallNow
	}
	if !wallNow.Before(rec.expiresAt) {
		profile := rec.profile
		if rec.stream != nil {
			rec.consoleCoverage = mergeConsoleCoverage(rec.consoleCoverage, rec.stream.ConsoleCoverage())
		}
		ds.startTeardownLocked(rec)
		ds.removeRecordLocked(o.key, rec)
		hooks := ds.hooksSnapshotLocked()
		ds.mu.Unlock()
		for _, h := range hooks {
			h.OnReset(o.key.sessionID, profile, "expired")
		}
		return
	}
	// Navigation and popup boundaries bypass page-event rate limiting so
	// structural boundaries are never dropped by noisy console/fetch floods.
	boundary := ev.Kind == cdp.DebugEventNavigation || ev.Kind == cdp.DebugEventPopup || ev.Kind == cdp.DebugEventDialog
	if !boundary && !ds.allowRateLocked(rec, wallNow) {
		rec.drops.Backpressure++
		ds.mu.Unlock()
		return
	}
	profile, gen := rec.profile, rec.gen
	ds.mu.Unlock()

	scrub := ds.scrubFunc(profile)
	dr := buildDebugRecord(ev, scrub)

	ds.mu.Lock()
	rec, ok = ds.records[o.key]
	if !ok || rec.epoch != o.epoch || rec.gen != gen || rec.state != debugActive {
		ds.mu.Unlock()
		return
	}
	var final DebugRecord
	var stored bool
	if coalescedRec, coalesced := ds.tryCoalesceConsoleLocked(rec, dr, evAt); coalesced {
		final, stored = coalescedRec, true
	} else {
		final, stored = ds.appendRecordLocked(rec, dr, evAt)
	}
	var hooks []DebugRecordHook
	if stored {
		hooks = ds.hooksSnapshotLocked()
	}
	ds.mu.Unlock()

	if stored {
		for _, h := range hooks {
			h.OnRecord(o.key.sessionID, profile, final)
		}
	}
}

func (o *debugStreamObserver) OnDebugDrop(reason cdp.DebugDropReason) {
	ds := o.ds
	ds.mu.Lock()
	defer ds.mu.Unlock()
	rec, ok := ds.records[o.key]
	if !ok || rec.epoch != o.epoch || rec.state != debugActive {
		return
	}
	switch reason {
	case cdp.DebugDropOversize:
		rec.drops.Oversize++
	case cdp.DebugDropMalformed:
		rec.drops.Malformed++
	case cdp.DebugDropPendingOverflow, cdp.DebugDropBodyQueueFull:
		rec.drops.Evicted++
	}
}

func (o *debugStreamObserver) OnDebugClose(err error) {
	ds := o.ds
	ds.mu.Lock()
	rec, ok := ds.records[o.key]
	if !ok || rec.epoch != o.epoch || rec.state != debugActive {
		ds.mu.Unlock()
		return
	}
	if errors.Is(err, cdp.ErrTooLarge) {
		rec.drops.Oversize++
	}
	now := ds.now()
	rec.state = debugStopped
	rec.stopReason = "disconnected"
	rec.stoppedAt = now
	if rec.stream != nil {
		rec.consoleCoverage = mergeConsoleCoverage(rec.consoleCoverage, rec.stream.ConsoleCoverage())
	}
	ds.finalizePendingBodiesOnStopLocked(rec)
	if cur, exists := ds.sessionActive[o.key.sessionID]; exists && cur == o.key {
		delete(ds.sessionActive, o.key.sessionID)
	}
	ds.startTeardownLocked(rec)
	profile := rec.profile
	hooks := ds.hooksSnapshotLocked()
	ds.mu.Unlock()

	for _, h := range hooks {
		h.OnReset(o.key.sessionID, profile, "disconnected")
	}
}

func (ds *debugStore) allowRateLocked(rec *debugRecording, now time.Time) bool {
	if now.After(rec.lastRefill) {
		elapsed := now.Sub(rec.lastRefill).Seconds()
		rec.tokens = min(ds.cfg.RateBurst, rec.tokens+elapsed*ds.cfg.RatePerSec)
		rec.lastRefill = now
	}
	if rec.tokens < 1.0 {
		return false
	}
	rec.tokens -= 1.0
	return true
}

func (ds *debugStore) appendRecordLocked(rec *debugRecording, dr DebugRecord, now time.Time) (DebugRecord, bool) {
	rec.lastSeq++
	dr.Seq = rec.lastSeq
	dr.LastSeq = rec.lastSeq
	dr.Generation = rec.gen
	dr.ID = formatDebugEventID(rec.epoch, rec.gen, dr.Seq)
	dr.At = now.UTC()
	dr.OffsetMS = max(0, now.Sub(rec.startedAt).Milliseconds())
	dr.ObservedMS = max(0, ds.now().Sub(rec.startedAt).Milliseconds())

	sz := recordSize(dr)
	if sz > ds.cfg.MaxBytes {
		rec.drops.Oversize++
		return DebugRecord{}, false
	}
	for len(rec.events) >= ds.cfg.MaxEvents || (len(rec.events) > 0 && rec.bytes+sz > ds.cfg.MaxBytes) {
		ds.evictOldestEventLocked(rec)
	}
	for ds.totalBytes+sz > ds.cfg.GlobalBytes {
		if ds.evictOldestInactiveLocked(rec) {
			continue
		}
		if len(rec.events) > 0 {
			ds.evictOldestEventLocked(rec)
			continue
		}
		rec.drops.Evicted++
		return DebugRecord{}, false
	}
	rec.events = append(rec.events, dr)
	rec.bytes += sz
	ds.totalBytes += sz
	return dr, true
}

func (ds *debugStore) evictOldestEventLocked(rec *debugRecording) {
	if len(rec.events) == 0 {
		return
	}
	sz := recordSize(rec.events[0])
	rec.bytes -= sz
	ds.totalBytes -= sz
	copy(rec.events, rec.events[1:])
	rec.events[len(rec.events)-1] = DebugRecord{}
	rec.events = rec.events[:len(rec.events)-1]
	rec.drops.Evicted++
}

func (ds *debugStore) evictOldestInactiveLocked(keep *debugRecording) bool {
	var oldestKey debugKey
	var oldest *debugRecording
	for k, r := range ds.records {
		if r == keep || r.state == debugActive {
			continue
		}
		if oldest == nil {
			oldestKey = k
			oldest = r
			continue
		}
		// Prefer evicting stopped recordings before intervened markers so
		// human-takeover notices survive global eviction longest.
		rIntervened := r.state == debugIntervened
		oIntervened := oldest.state == debugIntervened
		if rIntervened != oIntervened {
			if !rIntervened {
				oldestKey = k
				oldest = r
			}
			continue
		}
		if r.expiresAt.Before(oldest.expiresAt) {
			oldestKey = k
			oldest = r
		}
	}
	if oldest == nil {
		return false
	}
	profile := oldest.profile
	ds.removeRecordLocked(oldestKey, oldest)
	ds.notifyResetAsyncLocked(oldestKey.sessionID, profile, "evicted")
	return true
}

func (ds *debugStore) removeRecordLocked(key debugKey, rec *debugRecording) {
	if rec.timer != nil {
		rec.timer.Stop()
		rec.timer = nil
	}
	ds.totalBytes -= rec.bytes
	rec.events = nil
	rec.bytes = 0
	ds.clearRequestsLocked(rec)
	if cur, ok := ds.sessionActive[key.sessionID]; ok && cur == key {
		delete(ds.sessionActive, key.sessionID)
	}
	delete(ds.records, key)
}

func (ds *debugStore) pruneExpiredLocked(now time.Time) {
	for k, r := range ds.records {
		if !now.Before(r.expiresAt) {
			profile := r.profile
			ds.startTeardownLocked(r)
			ds.removeRecordLocked(k, r)
			ds.notifyResetAsyncLocked(k.sessionID, profile, "expired")
		}
	}
}

func (ds *debugStore) expire(key debugKey, epoch string) {
	ds.mu.Lock()
	rec, ok := ds.records[key]
	if !ok || rec.epoch != epoch {
		ds.mu.Unlock()
		return
	}
	now := ds.now()
	if now.Before(rec.expiresAt) {
		ds.mu.Unlock()
		return
	}
	profile := rec.profile
	done := ds.startTeardownLocked(rec)
	ds.removeRecordLocked(key, rec)
	hooks := ds.hooksSnapshotLocked()
	ds.mu.Unlock()

	if done != nil {
		<-done
	}
	for _, h := range hooks {
		h.OnReset(key.sessionID, profile, "expired")
	}
}

// Use a single deadline for restoring overrides, disabling domains and
// detaching the page. A stalled last command must not outlive takeover.
func closeDebugConnection(stream *cdp.DebugStream, tgt *cdp.Target, conn *cdp.Conn) cdp.DebugStopResult {
	ctx, cancel := context.WithTimeout(context.Background(), debugTeardownTimeout)
	defer cancel()
	res := stream.Stop(ctx)
	if conn != nil {
		if tgt != nil && ctx.Err() == nil {
			_ = conn.Call(ctx, "", "Target.detachFromTarget", map[string]any{"sessionId": tgt.SessionID}, nil)
		}
		_ = conn.Close()
		conn.WaitClosed()
	}
	return res
}

// startTeardownLocked detaches the CDP connection handles from rec and launches
// a single asynchronous teardown goroutine (tracked by teardownWG). If teardown
// is already running, it returns the existing completion channel.
// Must be called with ds.mu held; never blocks or performs I/O under ds.mu.
func (ds *debugStore) startTeardownLocked(rec *debugRecording) <-chan struct{} {
	if rec.stream == nil && rec.conn == nil {
		return rec.teardownDone
	}
	stream, tgt, conn := rec.stream, rec.tgt, rec.conn
	rec.stream, rec.tgt, rec.conn = nil, nil, nil
	done := make(chan struct{})
	rec.teardownDone = done
	key, epoch, profile := rec.key, rec.epoch, rec.profile
	ds.sessionTeardown[key.sessionID] = done
	ds.teardownWG.Add(1)
	go func() {
		defer ds.teardownWG.Done()
		defer func() {
			ds.mu.Lock()
			if ds.sessionTeardown[key.sessionID] == done {
				delete(ds.sessionTeardown, key.sessionID)
			}
			ds.mu.Unlock()
			close(done)
		}()
		res := closeDebugConnection(stream, tgt, conn)
		var pendingRecs []DebugRecord
		if len(res.Pending) > 0 {
			scrub := ds.scrubFunc(profile)
			pendingRecs = make([]DebugRecord, len(res.Pending))
			for i, ev := range res.Pending {
				pendingRecs[i] = buildDebugRecord(ev, scrub)
			}
		}
		if res.CacheRestored || res.ServiceWorkerBypassRestored || res.ViewportRestored || res.NetworkRestored || len(pendingRecs) > 0 {
			var emitted []DebugRecord
			var hooks []DebugRecordHook
			ds.mu.Lock()
			if cur, ok := ds.records[key]; ok && cur.epoch == epoch {
				if res.CacheRestored {
					cur.cacheRestore = true
				}
				if res.ServiceWorkerBypassRestored {
					cur.swBypassRestore = true
				}
				if res.ViewportRestored {
					cur.viewportRestore = true
				}
				if res.NetworkRestored {
					cur.networkRestore = true
				}
				if len(pendingRecs) > 0 && cur.state == debugStopped && cur.stopReason == "stopped" {
					for i, dr := range pendingRecs {
						at := res.Pending[i].At
						if at.IsZero() {
							at = ds.now()
						}
						if final, stored := ds.appendRecordLocked(cur, dr, at); stored {
							emitted = append(emitted, final)
						}
					}
					if len(emitted) > 0 {
						hooks = ds.hooksSnapshotLocked()
					}
				}
			}
			ds.mu.Unlock()
			for _, ev := range emitted {
				for _, h := range hooks {
					h.OnRecord(key.sessionID, profile, ev)
				}
			}
		}
	}()
	return done
}

// --- sessions.DebugHook implementation ---
// Every *Locked method is invoked with sessions.Manager.mu held. They acquire
// only ds.mu (strict lock order: Manager.mu -> ds.mu), never block, and never
// call back into sessions.Manager.

func (ds *debugStore) notifyResetAsyncLocked(sessionID, profile, reason string) {
	hooks := ds.hooksSnapshotLocked()
	if len(hooks) == 0 {
		return
	}
	ds.teardownWG.Add(1)
	go func() {
		defer ds.teardownWG.Done()
		for _, h := range hooks {
			h.OnReset(sessionID, profile, reason)
		}
	}()
}

func mergeDone(waits []<-chan struct{}) <-chan struct{} {
	switch len(waits) {
	case 0:
		return nil
	case 1:
		return waits[0]
	}
	merged := make(chan struct{})
	go func() {
		defer close(merged)
		for _, ch := range waits {
			<-ch
		}
	}()
	return merged
}

func appendUniqueDone(waits []<-chan struct{}, ch <-chan struct{}) []<-chan struct{} {
	if ch == nil || slices.Contains(waits, ch) {
		return waits
	}
	return append(waits, ch)
}

func (ds *debugStore) OnHumanTakeoverLocked(sessionID, reason string) <-chan struct{} {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	now := ds.now()
	var waits []<-chan struct{}
	waits = appendUniqueDone(waits, ds.sessionTeardown[sessionID])
	for k, rec := range ds.records {
		if k.sessionID != sessionID {
			continue
		}
		if !now.Before(rec.expiresAt) {
			waits = appendUniqueDone(waits, ds.startTeardownLocked(rec))
			ds.removeRecordLocked(k, rec)
			ds.notifyResetAsyncLocked(sessionID, rec.profile, "expired")
			continue
		}
		// Synchronously purge all retained events, bump generation to invalidate
		// all prior IDs, detach CDP, and leave only an intervention marker.
		ds.totalBytes -= rec.bytes
		rec.events = nil
		rec.bytes = 0
		rec.drops = debugDrops{}
		rec.consoleCoverage = cdp.ConsoleCoverage{}
		ds.clearRequestsLocked(rec)
		rec.gen++
		rec.state = debugIntervened
		rec.stopReason = reason
		rec.stoppedAt = now
		if cur, ok := ds.sessionActive[sessionID]; ok && cur == k {
			delete(ds.sessionActive, sessionID)
		}
		_, _ = ds.appendRecordLocked(rec, DebugRecord{
			Kind:    "intervention",
			SubKind: reason,
			Message: "Human control took over the browser. Previous debug events were purged and recording stopped; start a new recording explicitly after control returns.",
		}, now)
		waits = appendUniqueDone(waits, ds.startTeardownLocked(rec))
		ds.notifyResetAsyncLocked(sessionID, rec.profile, reason)
	}
	return mergeDone(waits)
}

func (ds *debugStore) OnSessionHoldLocked(sessionID string, fill bool) <-chan struct{} {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	var waits []<-chan struct{}
	waits = appendUniqueDone(waits, ds.sessionTeardown[sessionID])
	key, ok := ds.sessionActive[sessionID]
	if !ok {
		return mergeDone(waits)
	}
	rec := ds.records[key]
	if rec == nil {
		delete(ds.sessionActive, sessionID)
		return mergeDone(waits)
	}
	now := ds.now()
	rec.state = debugStopped
	rec.stoppedAt = now
	if rec.stream != nil {
		rec.consoleCoverage = mergeConsoleCoverage(rec.consoleCoverage, rec.stream.ConsoleCoverage())
	}
	ds.finalizePendingBodiesOnStopLocked(rec)
	if fill {
		rec.stopReason = "credential_fill"
	} else {
		rec.stopReason = "session_held"
	}
	delete(ds.sessionActive, sessionID)
	waits = appendUniqueDone(waits, ds.startTeardownLocked(rec))
	ds.notifyResetAsyncLocked(sessionID, rec.profile, rec.stopReason)
	return mergeDone(waits)
}

func (ds *debugStore) OnSessionEndLocked(sessionID string) <-chan struct{} {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	var waits []<-chan struct{}
	waits = appendUniqueDone(waits, ds.sessionTeardown[sessionID])
	for k, rec := range ds.records {
		if k.sessionID != sessionID {
			continue
		}
		waits = appendUniqueDone(waits, ds.startTeardownLocked(rec))
		ds.removeRecordLocked(k, rec)
		ds.notifyResetAsyncLocked(sessionID, rec.profile, "session_ended")
	}
	return mergeDone(waits)
}

func (ds *debugStore) OnTokenRevokedLocked(tokenID string) []<-chan struct{} {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	var waits []<-chan struct{}
	for k, rec := range ds.records {
		if k.tokenID != tokenID {
			continue
		}
		waits = appendUniqueDone(waits, ds.startTeardownLocked(rec))
		ds.removeRecordLocked(k, rec)
		ds.notifyResetAsyncLocked(k.sessionID, rec.profile, "revoked")
	}
	return waits
}

func (ds *debugStore) OnProfileDeletedLocked(profile string) {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	for k, rec := range ds.records {
		if rec.profile != profile {
			continue
		}
		ds.startTeardownLocked(rec)
		ds.removeRecordLocked(k, rec)
		ds.notifyResetAsyncLocked(k.sessionID, profile, "profile_deleted")
	}
}

func (ds *debugStore) DebugTokensLocked() []string {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	ds.pruneExpiredLocked(ds.now())
	seen := map[string]bool{}
	var out []string
	for k := range ds.records {
		if k.tokenID != "" && !seen[k.tokenID] {
			seen[k.tokenID] = true
			out = append(out, k.tokenID)
		}
	}
	return out
}

func (ds *debugStore) Close() {
	ds.mu.Lock()
	ds.closed = true
	for k, rec := range ds.records {
		ds.startTeardownLocked(rec)
		ds.removeRecordLocked(k, rec)
	}
	ds.mu.Unlock()
	ds.teardownWG.Wait()
}

// --- Sanitization & Formatting ---

func sanitizeDebugLabel(raw string, scrub func(string) string) string {
	clean := scrub(fence.Clean(raw))
	clean = strings.Join(strings.Fields(clean), " ")
	if clean == "" {
		return "mark"
	}
	return capText(clean, maxDebugLabelRunes)
}

func sanitizeHTTPMethod(raw string) string {
	if raw == "" || len(raw) > 16 {
		return "OTHER"
	}
	for i := range len(raw) {
		c := raw[i]
		if c < 'A' || c > 'Z' {
			return "OTHER"
		}
	}
	return raw
}

func buildDebugRecord(ev cdp.DebugEvent, scrub func(string) string) DebugRecord {
	dr := DebugRecord{
		Kind:       string(ev.Kind),
		HopSeq:     ev.HopSeq,
		FrameScope: ev.FrameScope,
		Initiator:  ev.Initiator,
		SubKind:    ev.SubKind,
		Status:     ev.Status,
		Cached:     ev.Cached,
		DurationMS: max(0, ev.Duration.Milliseconds()),
	}
	if ev.URL != "" {
		dr.URL = debugURL(ev.URL, scrub)
	}
	switch ev.Kind {
	case cdp.DebugEventConsole:
		return buildConsoleDebugRecord(ev, scrub)
	case cdp.DebugEventNetwork:
		dr.Method = sanitizeHTTPMethod(ev.Method)
		if ev.SubKind == "failed" {
			var parts []string
			if ev.Canceled {
				parts = append(parts, "canceled")
			}
			if ev.BlockedReason != "" {
				parts = append(parts, "blocked:"+capText(collapse(debugText(ev.BlockedReason, scrub)), 60))
			}
			if ev.CORSError != "" {
				parts = append(parts, "cors:"+capText(collapse(debugText(ev.CORSError, scrub)), 60))
			}
			if ev.ErrorText != "" {
				parts = append(parts, capText(collapse(debugText(ev.ErrorText, scrub)), 120))
			}
			if len(parts) == 0 {
				parts = append(parts, "failed")
			}
			dr.Error = strings.Join(parts, " ")
		}
	case cdp.DebugEventPopup:
		if ev.UserGesture {
			dr.Message = "user_gesture"
		}
	}
	return dr
}

func (ds *debugStore) renderHeaderLocked(rec *debugRecording, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "recording: %s\n", rec.epoch)
	fmt.Fprintf(&b, "state: %s\n", rec.state)
	fmt.Fprintf(&b, "generation: %d\n", rec.gen)
	fmt.Fprintf(&b, "tab: %s\n", rec.tabID)
	fmt.Fprintf(&b, "cache_disabled: %t", rec.disableCache)
	if (rec.disableCache || rec.cacheTouched) && rec.state != debugActive {
		fmt.Fprintf(&b, " (restored: %t)", rec.cacheRestore)
	}
	b.WriteByte('\n')
	fmt.Fprintf(&b, "service_worker_bypass: %t", rec.bypassSW)
	if (rec.bypassSW || rec.swBypassTouched) && rec.state != debugActive {
		fmt.Fprintf(&b, " (restored: %t)", rec.swBypassRestore)
	}
	b.WriteByte('\n')
	appendDebugSimulationHeader(&b, rec)
	rem := max(0, int(rec.expiresAt.Sub(now).Round(time.Second)/time.Second))
	fmt.Fprintf(&b, "expires_in: %ds\n", rem)
	if rec.stopReason != "" {
		fmt.Fprintf(&b, "stop_reason: %s\n", rec.stopReason)
	}
	fmt.Fprintf(&b, "events: %d (bytes %d/%d, max_events %d)\n", len(rec.events), rec.bytes, ds.cfg.MaxBytes, ds.cfg.MaxEvents)
	fmt.Fprintf(&b, "dropped: %d (evicted=%d, oversize=%d, backpressure=%d, malformed=%d)",
		rec.drops.Total(), rec.drops.Evicted, rec.drops.Oversize, rec.drops.Backpressure, rec.drops.Malformed)
	if rec.stream != nil {
		if inflight := rec.stream.PendingCount(); inflight > 0 {
			fmt.Fprintf(&b, "\nin_flight_requests: %d", inflight)
		}
	}
	if len(rec.events) > 0 {
		last := rec.events[len(rec.events)-1]
		lastSeq := max(last.Seq, last.LastSeq)
		fmt.Fprintf(&b, "\nlast_event_id: %s", formatDebugEventID(rec.epoch, rec.gen, lastSeq))
	}
	return b.String()
}

func (ds *debugStore) renderLocked(rec *debugRecording, afterID string, limit int, now time.Time, scrub func(string) string) string {
	var b strings.Builder
	b.WriteString(ds.renderHeaderLocked(rec, now))
	if limit <= 0 {
		return b.String()
	}

	var afterSeq uint64
	if afterID != "" {
		_, _, afterSeq, _ = parseDebugEventID(afterID)
	}
	filtered := make([]DebugRecord, 0, len(rec.events))
	for _, ev := range rec.events {
		if afterSeq == 0 || ev.Seq > afterSeq || ev.LastSeq > afterSeq {
			filtered = append(filtered, ev)
		}
	}
	if afterSeq > 0 && rec.drops.Evicted > 0 && len(filtered) > 0 && filtered[0].Seq > afterSeq+1 {
		fmt.Fprintf(&b, "\ngap: %d events after %s were evicted before this read", filtered[0].Seq-afterSeq-1, afterID)
	}
	if len(filtered) == 0 {
		b.WriteString("\n---\n(no events)")
		return b.String()
	}

	priorOmitted := 0
	if len(filtered) > limit {
		priorOmitted = len(filtered) - limit
		filtered = filtered[priorOmitted:]
	}
	if scrub == nil {
		scrub = func(s string) string { return s }
	}
	lines := make([]string, len(filtered))
	for i, ev := range filtered {
		lines[i] = formatDebugRecordLine(ev, scrub)
	}
	b.WriteByte('\n')
	appendBoundedSection(&b, "---\n", lines, priorOmitted, "events", maxDebugStatusBytes)
	return strings.TrimRight(b.String(), "\n")
}

func formatDebugRecordLine(ev DebugRecord, scrub func(string) string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s +%dms %s", ev.ID, ev.OffsetMS, ev.Kind)
	if ev.SubKind != "" {
		b.WriteByte(':')
		b.WriteString(ev.SubKind)
	}
	switch ev.Kind {
	case "mark":
		b.WriteByte(' ')
		b.WriteString(scrub(ev.Label))
	case "action":
		if ev.Message != "" {
			b.WriteByte(' ')
			b.WriteString(scrub(ev.Message))
		}
	case "navigation":
		if ev.URL != "" {
			b.WriteByte(' ')
			b.WriteString(scrub(ev.URL))
		}
	case "popup":
		if ev.Message != "" {
			b.WriteByte(' ')
			b.WriteString(scrub(ev.Message))
		}
		if ev.URL != "" {
			b.WriteByte(' ')
			b.WriteString(scrub(ev.URL))
		}
	case "console":
		if ev.Context == "worker" || ev.Context == "service_worker" {
			b.WriteString(" [")
			b.WriteString(ev.Context)
			if ev.WorkerURL != "" {
				b.WriteByte(' ')
				b.WriteString(scrub(ev.WorkerURL))
			}
			b.WriteByte(']')
		}
		b.WriteByte(' ')
		b.WriteString(scrub(ev.Message))
		if ev.Count > 1 {
			fmt.Fprintf(&b, " (x%d)", ev.Count)
		}
		if loc := formatFrames(ev.Frames, scrub); loc != "" {
			b.WriteString(" @ ")
			b.WriteString(loc)
		}
	case "network":
		fmt.Fprintf(&b, " %s", ev.Method)
		if ev.SubKind == "failed" {
			fmt.Fprintf(&b, " %s %dms", scrub(ev.Error), ev.DurationMS)
		} else if ev.SubKind == "pending" && ev.Status == 0 {
			fmt.Fprintf(&b, " in-flight %dms", ev.DurationMS)
		} else {
			fmt.Fprintf(&b, " status %d %dms", ev.Status, ev.DurationMS)
			if ev.Cached {
				b.WriteString(" (cache)")
			}
		}
		if ev.URL != "" {
			b.WriteByte(' ')
			b.WriteString(scrub(ev.URL))
		}
	case "intervention":
		b.WriteByte(' ')
		b.WriteString(ev.Message)
	default:
		if ev.Message != "" {
			b.WriteByte(' ')
			b.WriteString(scrub(ev.Message))
		}
	}
	return b.String()
}

func actStepSummary(steps []Step) string {
	names := make([]string, 0, len(steps))
	for _, st := range steps {
		if !slices.Contains(names, st.Action) {
			names = append(names, st.Action)
		}
	}
	noun := "steps"
	if len(steps) == 1 {
		noun = "step"
	}
	return fmt.Sprintf("%d %s (%s)", len(steps), noun, strings.Join(names, ", "))
}
