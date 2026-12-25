package pagetools

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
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
	// DefaultDebugMaxRequests caps retained detailed HTTP hops per recording.
	DefaultDebugMaxRequests = 200
	// DefaultDebugMaxRequestBytes caps accounted memory for detailed HTTP hops per recording.
	DefaultDebugMaxRequestBytes = 512 << 10 // 512 KiB
	// DefaultDebugGlobalRequestBytes caps accounted memory for detailed HTTP hops server-wide.
	DefaultDebugGlobalRequestBytes = 4 << 20 // 4 MiB

	defaultRecordedNetworkLimit = 50
	maxRecordedNetworkLimit     = 100
	maxRecordedNetworkBytes     = 8000
	maxRequestOutputBytes       = 12000
	maxRequestURLFilterRunes    = 256
	maxRequestPayloadOutBytes   = 4096
	maxRequestQueryOutBytes     = 2048
	requestRecordOverheadBytes  = 256
)

var debugRequestIDPattern = regexp.MustCompile(`^([a-z][a-z0-9]{3})-g([1-9][0-9]{0,8})-r([1-9][0-9]{0,11})$`)

func parseDebugRequestID(id string) (epoch string, gen uint64, seq uint64, ok bool) {
	m := debugRequestIDPattern.FindStringSubmatch(id)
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

func formatDebugRequestID(epoch string, gen, seq uint64) string {
	return fmt.Sprintf("%s-g%d-r%d", epoch, gen, seq)
}

// DebugStreamHook is a reusable observer hook for in-process WebSocket
// and EventSource (SSE) consumers. Implementations must not block or call back
// into Tools.
type DebugStreamHook interface {
	OnStreamEvent(sessionID, profile string, ev cdp.DebugStreamEvent)
}

// AddDebugStreamHook registers a stream-protocol hook (WebSocket/SSE) on t and
// returns an unsubscribe function.
func (t *Tools) AddDebugStreamHook(h DebugStreamHook) func() {
	if t == nil || t.debug == nil || h == nil {
		return func() {}
	}
	return t.debug.addStreamHook(h)
}

func (ds *debugStore) addStreamHook(h DebugStreamHook) func() {
	ds.mu.Lock()
	ds.nextStreamHookID++
	id := ds.nextStreamHookID
	if ds.streamHooks == nil {
		ds.streamHooks = map[uint64]DebugStreamHook{}
	}
	ds.streamHooks[id] = h
	ds.mu.Unlock()
	return func() {
		ds.mu.Lock()
		delete(ds.streamHooks, id)
		ds.mu.Unlock()
	}
}

func (ds *debugStore) streamHooksSnapshotLocked() []DebugStreamHook {
	if len(ds.streamHooks) == 0 {
		return nil
	}
	out := make([]DebugStreamHook, 0, len(ds.streamHooks))
	for _, h := range ds.streamHooks {
		out = append(out, h)
	}
	return out
}

// NetworkIn configures browser_network / POST /api/sessions/{id}/network.
// An empty input preserves non-recorded PerformanceResourceTiming behavior when
// no debug recording exists, and lists recorded requests with IDs when a debug
// recording is active or retained.
type NetworkIn struct {
	URL          string `json:"url,omitempty"`
	Method       string `json:"method,omitempty"`
	Status       string `json:"status,omitempty"`
	ResourceType string `json:"resource_type,omitempty"`
	Limit        *int   `json:"limit,omitempty"`
}

func (in NetworkIn) hasFilters() bool {
	return in.URL != "" || in.Method != "" || in.Status != "" || in.ResourceType != "" || in.Limit != nil
}

type networkFilter struct {
	urlSub       string
	method       string
	statusExact  int
	statusClass  int // 1..5 for 1xx..5xx
	statusMode   string
	resourceType string
	limit        int
}

func (in NetworkIn) validate() (networkFilter, error) {
	f := networkFilter{limit: defaultRecordedNetworkLimit}
	if in.URL != "" {
		if !utf8.ValidString(in.URL) {
			return f, &Error{Status: http.StatusBadRequest, Msg: "url: must be valid UTF-8"}
		}
		if utf8.RuneCountInString(in.URL) > maxRequestURLFilterRunes {
			return f, &Error{Status: http.StatusBadRequest, Msg: fmt.Sprintf("url: at most %d characters", maxRequestURLFilterRunes)}
		}
		for _, r := range in.URL {
			if r < 0x20 || r == 0x7f {
				return f, &Error{Status: http.StatusBadRequest, Msg: "url: control characters are not allowed"}
			}
		}
		f.urlSub = strings.ToLower(strings.TrimSpace(in.URL))
	}
	if in.Method != "" {
		m := strings.ToUpper(strings.TrimSpace(in.Method))
		if m == "" || len(m) > 16 {
			return f, &Error{Status: http.StatusBadRequest, Msg: "method: want 1 to 16 ASCII letters"}
		}
		for i := range len(m) {
			if m[i] < 'A' || m[i] > 'Z' {
				return f, &Error{Status: http.StatusBadRequest, Msg: "method: want 1 to 16 ASCII letters"}
			}
		}
		f.method = m
	}
	if in.Status != "" {
		st := strings.ToLower(strings.TrimSpace(in.Status))
		switch st {
		case "1xx":
			f.statusClass = 1
		case "2xx":
			f.statusClass = 2
		case "3xx":
			f.statusClass = 3
		case "4xx":
			f.statusClass = 4
		case "5xx":
			f.statusClass = 5
		case "failed", "error", "redirect", "pending", "cached":
			f.statusMode = st
		default:
			code, err := strconv.Atoi(st)
			if err != nil || code < 100 || code > 599 || len(st) != 3 {
				return f, &Error{Status: http.StatusBadRequest, Msg: "status: want an HTTP code (100-599), class (1xx-5xx), or failed, error, redirect, pending, cached"}
			}
			f.statusExact = code
		}
	}
	if in.ResourceType != "" {
		rt, ok := normalizeResourceTypeInput(in.ResourceType)
		if !ok {
			return f, &Error{Status: http.StatusBadRequest, Msg: "resource_type: unsupported resource type"}
		}
		f.resourceType = rt
	}
	if in.Limit != nil {
		if *in.Limit < 1 || *in.Limit > maxRecordedNetworkLimit {
			return f, &Error{Status: http.StatusBadRequest, Msg: fmt.Sprintf("limit: want 1 to %d", maxRecordedNetworkLimit)}
		}
		f.limit = *in.Limit
	}
	return f, nil
}

func normalizeResourceTypeInput(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "document":
		return "document", true
	case "stylesheet", "css":
		return "stylesheet", true
	case "image", "img":
		return "image", true
	case "media":
		return "media", true
	case "font":
		return "font", true
	case "script":
		return "script", true
	case "xhr", "xmlhttprequest":
		return "xhr", true
	case "fetch":
		return "fetch", true
	case "preflight":
		return "preflight", true
	case "websocket":
		return "websocket", true
	case "eventsource", "sse":
		return "eventsource", true
	case "ping":
		return "ping", true
	case "prefetch":
		return "prefetch", true
	case "manifest":
		return "manifest", true
	case "cspviolationreport", "csp":
		return "cspviolationreport", true
	case "other":
		return "other", true
	default:
		return "", false
	}
}

func normalizeCDPResourceType(raw string) string {
	if rt, ok := normalizeResourceTypeInput(raw); ok {
		return rt
	}
	return "other"
}

// RequestIn configures browser_request / POST /api/sessions/{id}/request.
type RequestIn struct {
	RequestID string `json:"request_id"`
}

func (in RequestIn) validate() (epoch string, gen, seq uint64, err error) {
	epoch, gen, seq, ok := parseDebugRequestID(strings.TrimSpace(in.RequestID))
	if !ok {
		return "", 0, 0, &Error{Status: http.StatusBadRequest, Msg: "request_id: invalid recorded request id"}
	}
	return epoch, gen, seq, nil
}

type debugFieldState struct {
	Present     bool
	ContentType string
	Content     string
	Unavailable cdp.DebugBodyUnavailableReason
	Detail      string
}

type debugHeaderSection struct {
	Pairs       []debugsanitize.HeaderPair
	Unavailable cdp.DebugBodyUnavailableReason
	Detail      string
}

type debugRequestRecord struct {
	stream     *requestStream
	ID         string
	Generation uint64
	Seq        uint64
	HopSeq     uint64
	HopIndex   int
	OffsetMS   int64
	DurationMS int64

	RedirectFromHopSeq uint64
	RedirectFromID     string
	RedirectToHopSeq   uint64
	RedirectToID       string
	RedirectToMetaURL  string
	RedirectToURL      string
	RedirectToOrigin   string

	State             string // pending, completed, redirect, failed
	Method            string
	ResourceType      string
	MetaURL           string   // always metadata-only (no query)
	DisplayURL        string   // sanitized query included only when origin allowed
	HopOrigins        []string // canonical HTTP(S) origins in hop chain ("" if opaque)
	OriginAllowed     bool
	Status            int
	StatusText        string
	Protocol          string
	MIMEType          string
	CacheSource       string
	Timing            *cdp.DebugResourceTiming
	EncodedBytes      int64
	UncompressedBytes int64

	Query         debugFieldState
	ReqHeaders    debugHeaderSection
	RespHeaders   debugHeaderSection
	HasReqBody    bool
	ReqBody       debugFieldState
	RespBody      debugFieldState
	Failure       string
	Canceled      bool
	Blocked       string
	CORSError     string
	CrossOrigin   bool
	AuthRedirect  bool
	AuthChallenge bool
	Preflight     bool
}

func requestRecordSize(r *debugRequestRecord) int {
	if r == nil {
		return 0
	}
	// Reserve the longest lifecycle label so a socket can close at the cap.
	n := requestRecordOverheadBytes + r.stream.size() +
		len(r.ID) + len(r.RedirectFromID) + len(r.RedirectToID) + len(r.RedirectToMetaURL) + len(r.RedirectToURL) + len(r.RedirectToOrigin) +
		max(len("completed"), len(r.State)) + len(r.Method) + len(r.ResourceType) + len(r.MetaURL) + len(r.DisplayURL) +
		len(r.StatusText) + len(r.Protocol) + len(r.MIMEType) + len(r.CacheSource) +
		len(r.Query.Content) + len(r.Query.Detail) +
		len(r.ReqHeaders.Detail) + len(r.RespHeaders.Detail) +
		len(r.ReqBody.ContentType) + len(r.ReqBody.Content) + len(r.ReqBody.Detail) +
		len(r.RespBody.ContentType) + len(r.RespBody.Content) + len(r.RespBody.Detail) +
		len(r.Failure) + len(r.Blocked) + len(r.CORSError)
	for _, o := range r.HopOrigins {
		n += len(o) + 16
	}
	for _, p := range r.ReqHeaders.Pairs {
		n += len(p.Name) + len(p.Value) + 16
	}
	for _, p := range r.RespHeaders.Pairs {
		n += len(p.Name) + len(p.Value) + 16
	}
	return n
}

func (ds *debugStore) clearRequestsLocked(rec *debugRecording) {
	ds.totalReqBytes -= rec.reqBytes
	rec.requests = nil
	rec.reqByHop = nil
	rec.reqBytes = 0
	rec.reqEvicted = 0
}

func (ds *debugStore) finalizePendingBodiesOnStopLocked(rec *debugRecording) {
	for _, r := range rec.requests {
		oldSize := requestRecordSize(r)
		if r.State != "pending" && r.RespBody.Unavailable == cdp.BodyUnavailablePending {
			r.RespBody.Unavailable = cdp.BodyUnavailableFailed
			r.RespBody.Detail = "recording stopped before body capture finished"
		}
		if r.ReqBody.Unavailable == cdp.BodyUnavailablePending {
			r.ReqBody.Unavailable = cdp.BodyUnavailableFailed
			r.ReqBody.Detail = "recording stopped before body capture finished"
		}
		delta := requestRecordSize(r) - oldSize
		rec.reqBytes += delta
		ds.totalReqBytes += delta
	}
	ds.enforceRequestBudgetLocked(rec)
}

// Metadata and short unavailable reasons can grow after admission even when
// the body was discarded. Never retain a hop that exceeds either byte cap.
func (ds *debugStore) enforceRequestBudgetLocked(rec *debugRecording) {
	for rec.reqBytes > ds.cfg.MaxRequestBytes || ds.totalReqBytes > ds.cfg.GlobalRequestBytes {
		if !ds.evictOldestRequestLocked(rec) {
			break
		}
	}
}

func (ds *debugStore) evictOldestRequestLocked(rec *debugRecording) bool {
	if len(rec.requests) == 0 {
		return false
	}
	old := rec.requests[0]
	sz := requestRecordSize(old)
	rec.reqBytes -= sz
	ds.totalReqBytes -= sz
	delete(rec.reqByHop, old.HopSeq)
	copy(rec.requests, rec.requests[1:])
	rec.requests[len(rec.requests)-1] = nil
	rec.requests = rec.requests[:len(rec.requests)-1]
	rec.reqEvicted++
	return true
}

func (ds *debugStore) evictOldestInactiveForRequestsLocked() bool {
	var oldestKey debugKey
	var oldest *debugRecording
	for k, r := range ds.records {
		if r.state == debugActive || (r.reqBytes == 0 && len(r.requests) == 0) {
			continue
		}
		if oldest == nil || r.expiresAt.Before(oldest.expiresAt) {
			oldestKey = k
			oldest = r
		}
	}
	if oldest == nil {
		return false
	}
	ds.removeRecordLocked(oldestKey, oldest)
	return true
}

func (ds *debugStore) makeRoomForRequestLocked(rec *debugRecording, delta int, keep *debugRequestRecord) bool {
	if delta <= 0 {
		return true
	}
	for rec.reqBytes+delta > ds.cfg.MaxRequestBytes {
		if len(rec.requests) == 0 || (len(rec.requests) == 1 && rec.requests[0] == keep) {
			return false
		}
		if rec.requests[0] == keep {
			return false
		}
		ds.evictOldestRequestLocked(rec)
	}
	for ds.totalReqBytes+delta > ds.cfg.GlobalRequestBytes {
		if ds.evictOldestInactiveForRequestsLocked() {
			continue
		}
		if len(rec.requests) > 0 && rec.requests[0] != keep {
			ds.evictOldestRequestLocked(rec)
			continue
		}
		return false
	}
	return true
}

// Network executes browser_network / POST /api/sessions/{id}/network.
// When no debug recording exists and no filters are provided, it preserves the
// existing PerformanceResourceTiming snapshot behavior. When a debug recording
// exists, it lists and filters recorded requests with generation-scoped IDs for
// browser_request drilldown.
func (t *Tools) Network(ctx context.Context, s sessions.Session, who Caller, in NetworkIn) (string, error) {
	filter, err := in.validate()
	if err != nil {
		return "", err
	}
	if s.Mode != profiles.ModeAPI {
		return "", &Error{Status: http.StatusConflict, Msg: "DevTools require API mode. Visual mode cannot attach to the page."}
	}
	_, ok := t.devToolsProfile(ctx, s.Profile)
	if !ok {
		return "", &Error{Status: http.StatusForbidden, Msg: "DevTools are disabled for this profile."}
	}

	ds := t.debug
	ds.mu.Lock()
	now := ds.now()
	ds.pruneExpiredLocked(now)
	key := debugKey{sessionID: s.ID, tokenID: who.TokenID}
	_, hasRec := ds.records[key]
	ds.mu.Unlock()

	if !hasRec {
		if !in.hasFilters() {
			return t.Diagnostic(ctx, s, who, "network")
		}
		if err := t.m.SessionCanDebug(s.ID); err != nil {
			return "", leaseError(err)
		}
		if err := t.m.CheckToken(ctx, who.TokenID); err != nil {
			return "", leaseError(err)
		}
		return "", &Error{Status: http.StatusConflict, Msg: "no active or retained debug recording for this agent on this session; start one with browser_debug (action: start) to filter recorded requests"}
	}

	if err := t.m.SessionCanDebug(s.ID); err != nil {
		return "", leaseError(err)
	}
	if err := t.m.CheckToken(ctx, who.TokenID); err != nil {
		return "", leaseError(err)
	}
	prof, ok := t.devToolsProfile(ctx, s.Profile)
	if !ok {
		return "", &Error{Status: http.StatusForbidden, Msg: "DevTools are disabled for this profile."}
	}
	livePolicy := prof.DevToolsOriginPolicy()
	scrub := ds.scrubFunc(s.Profile)

	ds.mu.Lock()
	now = ds.now()
	ds.pruneExpiredLocked(now)
	rec, ok := ds.records[key]
	if !ok {
		ds.mu.Unlock()
		if !in.hasFilters() {
			return t.Diagnostic(ctx, s, who, "network")
		}
		return "", &Error{Status: http.StatusConflict, Msg: "no active or retained debug recording for this agent on this session; start one with browser_debug (action: start) to filter recorded requests"}
	}
	text := ds.renderRecordedNetworkLocked(rec, filter, in, livePolicy, scrub)
	ds.mu.Unlock()
	return fence.Wrap("browser network", text), nil
}

// Request executes browser_request / POST /api/sessions/{id}/request to inspect
// one recorded HTTP request hop by its generation-scoped ID.
func (t *Tools) Request(ctx context.Context, s sessions.Session, who Caller, in RequestIn) (string, error) {
	epoch, gen, seq, err := in.validate()
	if err != nil {
		return "", err
	}
	if s.Mode != profiles.ModeAPI {
		return "", &Error{Status: http.StatusConflict, Msg: "DevTools require API mode. Visual mode cannot attach to the page."}
	}
	_, ok := t.devToolsProfile(ctx, s.Profile)
	if !ok {
		return "", &Error{Status: http.StatusForbidden, Msg: "DevTools are disabled for this profile."}
	}
	if err := t.m.SessionCanDebug(s.ID); err != nil {
		return "", leaseError(err)
	}
	if err := t.m.CheckToken(ctx, who.TokenID); err != nil {
		return "", leaseError(err)
	}
	prof, ok := t.devToolsProfile(ctx, s.Profile)
	if !ok {
		return "", &Error{Status: http.StatusForbidden, Msg: "DevTools are disabled for this profile."}
	}
	livePolicy := prof.DevToolsOriginPolicy()
	scrub := t.debug.scrubFunc(s.Profile)

	ds := t.debug
	ds.mu.Lock()
	now := ds.now()
	ds.pruneExpiredLocked(now)
	key := debugKey{sessionID: s.ID, tokenID: who.TokenID}
	rec, ok := ds.records[key]
	if !ok || epoch != rec.epoch || gen != rec.gen {
		ds.mu.Unlock()
		return "", &Error{Status: http.StatusConflict, Msg: "stale or unknown request id: the debug recording was cleared, expired, restarted, or belongs to another session"}
	}
	if seq > rec.lastReqSeq {
		ds.mu.Unlock()
		return "", &Error{Status: http.StatusNotFound, Msg: "unknown request id"}
	}
	var found *debugRequestRecord
	for _, r := range rec.requests {
		if r.Seq == seq {
			found = r
			break
		}
	}
	if found == nil {
		ds.mu.Unlock()
		text := fmt.Sprintf("request_id: %s\nstate: unavailable\nreason: evicted (request record was evicted from the bounded recording buffer)", strings.TrimSpace(in.RequestID))
		return fence.Wrap("browser request", text), nil
	}
	text := renderDebugRequestDetail(found, livePolicy, scrub)
	ds.mu.Unlock()
	return fence.Wrap("browser request", text), nil
}

// --- debugStreamObserver request & stream callbacks ---

func (o *debugStreamObserver) OnDebugRequest(ev cdp.DebugRequestEvent) {
	ds := o.ds
	ds.mu.Lock()
	rec, ok := ds.records[o.key]
	if !ok || rec.epoch != o.epoch || rec.state != debugActive {
		ds.mu.Unlock()
		return
	}
	now := ev.At
	if now.IsZero() {
		now = ds.now()
	}
	if !now.Before(rec.expiresAt) {
		profile := rec.profile
		ds.startTeardownLocked(rec)
		ds.removeRecordLocked(o.key, rec)
		hooks := ds.hooksSnapshotLocked()
		ds.mu.Unlock()
		for _, h := range hooks {
			h.OnReset(o.key.sessionID, profile, "expired")
		}
		return
	}
	profile := rec.profile
	policy := rec.policy
	startedAt, gen := rec.startedAt, rec.gen
	ds.mu.Unlock()

	scrub := ds.scrubFunc(profile)
	san := sanitizeDebugRequestUpdate(ev, policy, scrub, startedAt, now)

	ds.mu.Lock()
	defer ds.mu.Unlock()
	rec, ok = ds.records[o.key]
	if !ok || rec.epoch != o.epoch || rec.gen != gen || rec.state != debugActive {
		return
	}
	if rec.reqByHop == nil {
		rec.reqByHop = map[uint64]*debugRequestRecord{}
	}
	existing := rec.reqByHop[ev.HopSeq]
	if existing == nil {
		// Ignore late updates for a hop that was already cleared or evicted.
		if ev.Phase != cdp.DebugRequestStarted {
			return
		}
		san.initStream()
		rec.lastReqSeq++
		san.Seq = rec.lastReqSeq
		san.Generation = rec.gen
		san.ID = formatDebugRequestID(rec.epoch, rec.gen, san.Seq)
		if san.RedirectFromHopSeq > 0 {
			if prev := rec.reqByHop[san.RedirectFromHopSeq]; prev != nil {
				san.RedirectFromID = prev.ID
				oldPrevSize := requestRecordSize(prev)
				prev.RedirectToID = san.ID
				prev.RedirectToHopSeq = san.HopSeq
				prevDelta := requestRecordSize(prev) - oldPrevSize
				rec.reqBytes += prevDelta
				ds.totalReqBytes += prevDelta
				ds.enforceRequestBudgetLocked(rec)
			}
		}
		sz := requestRecordSize(san)
		if sz > ds.cfg.MaxRequestBytes {
			rec.reqEvicted++
			return
		}
		for len(rec.requests) >= ds.cfg.MaxRequests {
			ds.evictOldestRequestLocked(rec)
		}
		if !ds.makeRoomForRequestLocked(rec, sz, nil) {
			rec.reqEvicted++
			return
		}
		rec.requests = append(rec.requests, san)
		rec.reqByHop[san.HopSeq] = san
		rec.reqBytes += sz
		ds.totalReqBytes += sz
		return
	}

	oldSize := requestRecordSize(existing)
	mergeDebugRequestRecord(existing, san)
	existing.updateEventSource(ev, san.OffsetMS)
	if existing.RedirectToHopSeq > 0 {
		if next := rec.reqByHop[existing.RedirectToHopSeq]; next != nil {
			existing.RedirectToID = next.ID
		}
	}
	newSize := requestRecordSize(existing)
	delta := newSize - oldSize
	if delta > 0 && !ds.makeRoomForRequestLocked(rec, delta, existing) {
		// Trim body before violating the byte cap.
		if existing.RespBody.Content != "" {
			existing.RespBody = debugFieldState{Unavailable: cdp.BodyUnavailableEvicted, Detail: "recording byte budget exceeded"}
		}
		if existing.ReqBody.Content != "" && requestRecordSize(existing)-oldSize > 0 && !ds.makeRoomForRequestLocked(rec, requestRecordSize(existing)-oldSize, existing) {
			existing.ReqBody = debugFieldState{Unavailable: cdp.BodyUnavailableEvicted, Detail: "recording byte budget exceeded"}
		}
		newSize = requestRecordSize(existing)
		delta = newSize - oldSize
	}
	rec.reqBytes += delta
	ds.totalReqBytes += delta
	ds.enforceRequestBudgetLocked(rec)
}

func (o *debugStreamObserver) OnDebugBody(res cdp.DebugBodyResult) {
	ds := o.ds
	ds.mu.Lock()
	rec, ok := ds.records[o.key]
	if !ok || rec.epoch != o.epoch || rec.state != debugActive {
		ds.mu.Unlock()
		return
	}
	profile := rec.profile
	policy := rec.policy
	ds.mu.Unlock()

	scrub := ds.scrubFunc(profile)
	field := sanitizeDebugBodyResult(res, policy, scrub)

	ds.mu.Lock()
	defer ds.mu.Unlock()
	rec, ok = ds.records[o.key]
	if !ok || rec.epoch != o.epoch || rec.state != debugActive {
		return
	}
	existing := rec.reqByHop[res.HopSeq]
	if existing == nil || !existing.OriginAllowed {
		return
	}
	oldSize := requestRecordSize(existing)
	if res.IsRequest {
		existing.ReqBody = field
	} else {
		existing.RespBody = field
	}
	newSize := requestRecordSize(existing)
	delta := newSize - oldSize
	if delta > 0 && !ds.makeRoomForRequestLocked(rec, delta, existing) {
		evicted := debugFieldState{Unavailable: cdp.BodyUnavailableEvicted, Detail: "recording byte budget exceeded"}
		if res.IsRequest {
			existing.ReqBody = evicted
		} else {
			existing.RespBody = evicted
		}
		newSize = requestRecordSize(existing)
		delta = newSize - oldSize
	}
	rec.reqBytes += delta
	ds.totalReqBytes += delta
	ds.enforceRequestBudgetLocked(rec)
}

func (o *debugStreamObserver) OnStreamEvent(ev cdp.DebugStreamEvent) {
	ds := o.ds
	ds.mu.Lock()
	rec, ok := ds.records[o.key]
	if !ok || rec.epoch != o.epoch || rec.state != debugActive {
		ds.mu.Unlock()
		return
	}
	profile := rec.profile
	hooks := ds.streamHooksSnapshotLocked()
	ds.mu.Unlock()
	if len(hooks) == 0 {
		return
	}
	scrub := ds.scrubFunc(profile)
	if ev.URL != "" {
		ev.URL = debugURL(ev.URL, scrub)
	}
	if ev.ErrorText != "" {
		ev.ErrorText = capText(collapse(debugText(ev.ErrorText, scrub)), 120)
	}
	if ev.EventName != "" {
		ev.EventName = capText(collapse(debugText(ev.EventName, scrub)), 64)
	}
	ev.EventID = ""
	for _, h := range hooks {
		h.OnStreamEvent(o.key.sessionID, profile, ev)
	}
}

// --- Sanitization helpers ---

func extractChainOrigins(chainURLs []string) []string {
	if len(chainURLs) == 0 {
		return nil
	}
	out := make([]string, 0, len(chainURLs))
	for _, raw := range chainURLs {
		origin, ok := profiles.ExtractHTTPOrigin(raw)
		if !ok {
			out = append(out, "")
			continue
		}
		if len(out) == 0 || out[len(out)-1] != origin {
			out = append(out, origin)
		}
	}
	return out
}

func originsAllowedByPolicy(origins []string, policy profiles.DevToolsOriginPolicy) bool {
	if !policy.Enabled() || len(origins) == 0 {
		return false
	}
	for _, o := range origins {
		if o == "" || !policy.AllowsOrigin(o) {
			return false
		}
	}
	return true
}

func sanitizeDebugRequestUpdate(ev cdp.DebugRequestEvent, policy profiles.DevToolsOriginPolicy, scrub func(string) string, startedAt, now time.Time) *debugRequestRecord {
	hopOrigins := extractChainOrigins(ev.ChainURLs)
	allowed := ev.OriginAllowed && policy.AllowsRedirectChain(ev.ChainURLs...) && originsAllowedByPolicy(hopOrigins, policy)

	state := "pending"
	switch ev.Phase {
	case cdp.DebugRequestCompleted:
		state = "completed"
	case cdp.DebugRequestRedirect:
		state = "redirect"
	case cdp.DebugRequestFailed:
		state = "failed"
	}

	r := &debugRequestRecord{
		HopSeq:             ev.HopSeq,
		HopIndex:           ev.HopIndex,
		OffsetMS:           max(0, now.Sub(startedAt).Milliseconds()),
		DurationMS:         max(0, ev.Duration.Milliseconds()),
		RedirectFromHopSeq: ev.RedirectFromHopSeq,
		RedirectToHopSeq:   ev.RedirectToHopSeq,
		State:              state,
		Method:             sanitizeHTTPMethod(ev.Method),
		ResourceType:       normalizeCDPResourceType(ev.ResourceType),
		HopOrigins:         hopOrigins,
		OriginAllowed:      allowed,
		Status:             ev.Status,
		StatusText:         sanitizeSafeToken(ev.StatusText, scrub, 48),
		Protocol:           sanitizeSafeToken(ev.Protocol, scrub, 24),
		MIMEType:           sanitizeSafeToken(ev.MIMEType, scrub, 64),
		CacheSource:        ev.CacheSource,
		Timing:             ev.Timing,
		EncodedBytes:       ev.EncodedBytes,
		UncompressedBytes:  ev.UncompressedBytes,
		HasReqBody:         ev.HasRequestBody,
		Canceled:           ev.Canceled,
		CrossOrigin:        len(hopOrigins) > 1,
	}
	if ev.URL != "" {
		r.MetaURL = debugURL(ev.URL, scrub)
		if allowed {
			r.DisplayURL = debugURLWithPolicy(ev.URL, policy, scrub, 240)
		} else {
			r.DisplayURL = r.MetaURL
		}
	}
	if ev.RedirectToURL != "" {
		r.RedirectToMetaURL = debugURL(ev.RedirectToURL, scrub)
		if o, ok := profiles.ExtractHTTPOrigin(ev.RedirectToURL); ok {
			r.RedirectToOrigin = o
		}
		if allowed && policy.AllowsURL(ev.RedirectToURL) {
			r.RedirectToURL = debugURLWithPolicy(ev.RedirectToURL, policy, scrub, 240)
		} else {
			r.RedirectToURL = r.RedirectToMetaURL
		}
		if o1, ok1 := profiles.ExtractHTTPOrigin(ev.URL); ok1 {
			if o2, ok2 := profiles.ExtractHTTPOrigin(ev.RedirectToURL); !ok2 || o1 != o2 {
				r.CrossOrigin = true
			}
		}
		r.AuthRedirect = isAuthRedirectTarget(ev.RedirectToURL, ev.Status)
	}
	if r.ResourceType == "preflight" || (r.Method == "OPTIONS" && hasHeaderName(ev.RequestHeaders, "access-control-request-method")) {
		r.Preflight = true
		if r.ResourceType == "other" || r.ResourceType == "fetch" {
			r.ResourceType = "preflight"
		}
	}
	if (ev.Status == 401 || ev.Status == 403) && hasHeaderName(ev.ResponseHeaders, "www-authenticate") {
		r.AuthChallenge = true
	}

	// Failure metadata (survives even for disallowed origins).
	if ev.Phase == cdp.DebugRequestFailed {
		if ev.BlockedReason != "" {
			r.Blocked = capText(collapse(debugText(ev.BlockedReason, scrub)), 60)
		}
		if ev.CORSError != "" {
			r.CORSError = capText(collapse(debugText(ev.CORSError, scrub)), 60)
		}
		var parts []string
		if ev.Canceled {
			parts = append(parts, "canceled")
		}
		if r.Blocked != "" {
			parts = append(parts, "blocked:"+r.Blocked)
		}
		if r.CORSError != "" {
			parts = append(parts, "cors:"+r.CORSError)
		}
		if ev.ErrorText != "" {
			parts = append(parts, capText(collapse(debugText(ev.ErrorText, scrub)), 120))
		}
		if len(parts) == 0 {
			parts = append(parts, "failed")
		}
		r.Failure = strings.Join(parts, " ")
	}

	// Origin-gated details: query, headers, and bodies.
	if !allowed {
		disallowedField := debugFieldState{
			Unavailable: cdp.BodyUnavailableDisallowed,
			Detail:      "hop origin is not in trusted debugging origins",
		}
		disallowedHdr := debugHeaderSection{
			Unavailable: cdp.BodyUnavailableDisallowed,
			Detail:      "hop origin is not in trusted debugging origins",
		}
		r.Query = disallowedField
		r.ReqHeaders = disallowedHdr
		r.RespHeaders = disallowedHdr
		r.ReqBody = disallowedField
		r.RespBody = disallowedField
		return r
	}

	// Sanitized query parameters for allowed origin.
	if ev.URL != "" {
		r.Query = sanitizeURLQuery(ev.URL, policy, scrub)
	}

	// Sanitized request and response headers (preserving duplicates).
	hdrCfg := debugsanitize.Config{
		Scrub:  scrub,
		Policy: policy,
	}
	if len(ev.RequestHeaders) > 0 {
		r.ReqHeaders = sanitizeHeaderSlice(ev.RequestHeaders, hdrCfg)
	}
	if len(ev.ResponseHeaders) > 0 {
		r.RespHeaders = sanitizeHeaderSlice(ev.ResponseHeaders, hdrCfg)
	}

	// Inline request body (when present on started).
	if ev.HasRequestBody {
		if len(ev.RequestBody) > 0 {
			r.ReqBody = sanitizePayloadField(ev.ChainURLs, ev.RequestContentType, "", ev.RequestBody, policy, scrub)
		} else if ev.RequestBodyUnavailable != cdp.BodyUnavailableNone {
			r.ReqBody = debugFieldState{
				ContentType: sanitizeSafeToken(ev.RequestContentType, scrub, 64),
				Unavailable: ev.RequestBodyUnavailable,
				Detail:      ev.RequestBodyDetail,
			}
		}
	}
	if ev.ResponseBodyUnavailable != cdp.BodyUnavailableNone || ev.ResponseBodyDetail != "" {
		r.RespBody = debugFieldState{
			ContentType: sanitizeSafeToken(ev.ResponseContentType, scrub, 64),
			Unavailable: ev.ResponseBodyUnavailable,
			Detail:      ev.ResponseBodyDetail,
		}
	}
	return r
}

func mergeDebugRequestRecord(dst, src *debugRequestRecord) {
	if src.State != "pending" || dst.State == "" {
		dst.State = src.State
	}
	if src.DurationMS > 0 {
		dst.DurationMS = src.DurationMS
	}
	if src.Status > 0 {
		dst.Status = src.Status
	}
	if src.StatusText != "" {
		dst.StatusText = src.StatusText
	}
	if src.Protocol != "" {
		dst.Protocol = src.Protocol
	}
	if src.MIMEType != "" {
		dst.MIMEType = src.MIMEType
	}
	if src.CacheSource != "" {
		dst.CacheSource = src.CacheSource
	}
	if src.Timing != nil {
		dst.Timing = src.Timing
	}
	if src.EncodedBytes > dst.EncodedBytes {
		dst.EncodedBytes = src.EncodedBytes
	}
	if src.UncompressedBytes > dst.UncompressedBytes {
		dst.UncompressedBytes = src.UncompressedBytes
	}
	if src.ResourceType != "" && (dst.ResourceType == "" || dst.ResourceType == "other" || src.ResourceType == "preflight") {
		dst.ResourceType = src.ResourceType
	}
	if src.Preflight {
		dst.Preflight = true
	}
	if src.AuthChallenge {
		dst.AuthChallenge = true
	}
	if src.RedirectToHopSeq > 0 {
		dst.RedirectToHopSeq = src.RedirectToHopSeq
	}
	if src.RedirectToURL != "" {
		dst.RedirectToMetaURL = src.RedirectToMetaURL
		dst.RedirectToURL = src.RedirectToURL
		dst.RedirectToOrigin = src.RedirectToOrigin
	}
	if src.CrossOrigin {
		dst.CrossOrigin = true
	}
	if src.AuthRedirect {
		dst.AuthRedirect = true
	}
	if src.Failure != "" {
		dst.Failure = src.Failure
		dst.Canceled = src.Canceled
		dst.Blocked = src.Blocked
		dst.CORSError = src.CORSError
	}

	// If a response URL introduced a disallowed origin, fail closed immediately
	// and wipe any previously stored sensitive details for this hop.
	if len(src.HopOrigins) > len(dst.HopOrigins) {
		dst.HopOrigins = src.HopOrigins
	}
	if !src.OriginAllowed || !dst.OriginAllowed {
		// Permission can narrow as a hop unfolds. A late update cannot undo
		// an earlier denial or reintroduce a query from a trusted destination.
		dst.OriginAllowed = false
		dst.RedirectToURL = dst.RedirectToMetaURL
		if s := dst.stream; s != nil && s.textBytes > 0 {
			for i := range s.entries[:s.count] {
				s.entries[i].name = ""
				s.entries[i].text = ""
			}
			s.textBytes = 0
		}
		dst.DisplayURL = dst.MetaURL
		disallowedField := debugFieldState{
			Unavailable: cdp.BodyUnavailableDisallowed,
			Detail:      "hop origin is not in trusted debugging origins",
		}
		disallowedHdr := debugHeaderSection{
			Unavailable: cdp.BodyUnavailableDisallowed,
			Detail:      "hop origin is not in trusted debugging origins",
		}
		dst.Query = disallowedField
		dst.ReqHeaders = disallowedHdr
		dst.RespHeaders = disallowedHdr
		dst.ReqBody = disallowedField
		dst.RespBody = disallowedField
		return
	}

	if len(src.ReqHeaders.Pairs) > 0 || src.ReqHeaders.Unavailable != cdp.BodyUnavailableNone {
		dst.ReqHeaders = src.ReqHeaders
	}
	if len(src.RespHeaders.Pairs) > 0 || src.RespHeaders.Unavailable != cdp.BodyUnavailableNone {
		dst.RespHeaders = src.RespHeaders
	}
	if src.ReqBody.Present || src.ReqBody.Unavailable != cdp.BodyUnavailableNone {
		dst.ReqBody = src.ReqBody
	}
	if src.RespBody.Present || src.RespBody.Unavailable != cdp.BodyUnavailableNone || src.RespBody.Detail != "" {
		// Do not overwrite an already captured response body with a trailing metadata update.
		if !dst.RespBody.Present {
			dst.RespBody = src.RespBody
		}
	}
}

func sanitizeDebugBodyResult(res cdp.DebugBodyResult, policy profiles.DevToolsOriginPolicy, scrub func(string) string) debugFieldState {
	if !policy.AllowsRedirectChain(res.ChainURLs...) {
		return debugFieldState{
			Unavailable: cdp.BodyUnavailableDisallowed,
			Detail:      "hop origin is not in trusted debugging origins",
		}
	}
	if res.Unavailable != cdp.BodyUnavailableNone {
		return debugFieldState{
			ContentType: sanitizeSafeToken(res.ContentType, scrub, 64),
			Unavailable: res.Unavailable,
			Detail:      res.Detail,
		}
	}
	if len(res.Body) == 0 {
		return debugFieldState{
			Present:     false,
			ContentType: sanitizeSafeToken(res.ContentType, scrub, 64),
			Detail:      "empty body",
		}
	}
	return sanitizePayloadField(res.ChainURLs, res.ContentType, res.MIMEType, res.Body, policy, scrub)
}

func sanitizePayloadField(chainURLs []string, contentType, mimeType string, raw []byte, policy profiles.DevToolsOriginPolicy, scrub func(string) string) debugFieldState {
	ct := strings.TrimSpace(contentType)
	if ct == "" {
		ct = strings.TrimSpace(mimeType)
	}
	safeCT := sanitizeSafeToken(ct, scrub, 64)
	cfg := debugsanitize.Config{
		Scrub:          scrub,
		Policy:         policy,
		MaxInputBytes:  cdp.DefaultDebugMaxBodyBytes,
		MaxOutputBytes: maxRequestPayloadOutBytes,
	}
	res, err := debugsanitize.SanitizePayloadWithRedirects(chainURLs, ct, raw, cfg)
	if err != nil {
		return debugFieldState{
			ContentType: safeCT,
			Unavailable: mapSanitizeError(err),
			Detail:      staticSanitizeErrorDetail(err),
		}
	}
	return debugFieldState{
		Present:     true,
		ContentType: safeCT,
		Content:     res.Content,
	}
}

func mapSanitizeError(err error) cdp.DebugBodyUnavailableReason {
	switch {
	case errors.Is(err, debugsanitize.ErrUntrustedOrigin):
		return cdp.BodyUnavailableDisallowed
	case errors.Is(err, debugsanitize.ErrOversizedPayload):
		return cdp.BodyUnavailableOversized
	case errors.Is(err, debugsanitize.ErrUnsupportedContentType):
		return cdp.BodyUnavailableBinary
	default:
		return cdp.BodyUnavailableFailed
	}
}

func staticSanitizeErrorDetail(err error) string {
	switch {
	case errors.Is(err, debugsanitize.ErrUntrustedOrigin):
		return "hop origin is not in trusted debugging origins"
	case errors.Is(err, debugsanitize.ErrOversizedPayload):
		return "payload exceeded inspection size limit"
	case errors.Is(err, debugsanitize.ErrUnsupportedContentType):
		return "binary or unsupported content type"
	case errors.Is(err, debugsanitize.ErrMaxDepthExceeded):
		return "payload exceeded maximum nesting depth"
	default:
		return "malformed or non-UTF-8 payload"
	}
}

func sanitizeURLQuery(rawURL string, policy profiles.DevToolsOriginPolicy, scrub func(string) string) debugFieldState {
	if !policy.AllowsURL(rawURL) {
		return debugFieldState{
			Unavailable: cdp.BodyUnavailableDisallowed,
			Detail:      "hop origin is not in trusted debugging origins",
		}
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return debugFieldState{
			Unavailable: cdp.BodyUnavailableFailed,
			Detail:      "malformed URL",
		}
	}
	if u.RawQuery == "" {
		return debugFieldState{Present: false}
	}
	sanQ, qErr := debugsanitize.SanitizeQuery(u.RawQuery, debugsanitize.Config{
		Scrub:          scrub,
		Policy:         policy,
		MaxOutputBytes: maxRequestQueryOutBytes,
	})
	if qErr != nil {
		return debugFieldState{
			Unavailable: mapSanitizeError(qErr),
			Detail:      staticSanitizeErrorDetail(qErr),
		}
	}
	return debugFieldState{Present: true, Content: sanQ}
}

func sanitizeHeaderSlice(hdrs []cdp.DebugHeader, cfg debugsanitize.Config) debugHeaderSection {
	pairs := make([]debugsanitize.HeaderPair, len(hdrs))
	for i, h := range hdrs {
		pairs[i] = debugsanitize.HeaderPair{Name: h.Name, Value: h.Value}
	}
	san, err := debugsanitize.SanitizeHeaderPairs(pairs, cfg)
	if err != nil {
		return debugHeaderSection{
			Unavailable: mapSanitizeError(err),
			Detail:      staticSanitizeErrorDetail(err),
		}
	}
	return debugHeaderSection{Pairs: san}
}

func sanitizeSafeToken(raw string, scrub func(string) string, limit int) string {
	if raw == "" {
		return ""
	}
	s := scrub(fence.Clean(raw))
	s = strings.Join(strings.Fields(s), " ")
	if debugsanitize.IsSensitiveValue(s, scrub) {
		return debugsanitize.Redacted
	}
	return capText(s, limit)
}

func hasHeaderName(hdrs []cdp.DebugHeader, lowerName string) bool {
	for _, h := range hdrs {
		if strings.EqualFold(h.Name, lowerName) {
			return true
		}
	}
	return false
}

func isAuthRedirectTarget(rawURL string, status int) bool {
	if status < 300 || status >= 400 || rawURL == "" {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, prefix := range []string{"login.", "auth.", "sso.", "idp.", "accounts.", "oauth."} {
		if strings.HasPrefix(host, prefix) {
			return true
		}
	}
	path := strings.ToLower(u.Path)
	for _, seg := range []string{"/login", "/signin", "/sign-in", "/auth", "/oauth", "/sso", "/authorize", "/saml", "/oidc", "/session/new"} {
		if strings.Contains(path, seg) {
			return true
		}
	}
	return false
}

// --- Filtering & Rendering ---

func (r *debugRequestRecord) effectiveAllowed(livePolicy profiles.DevToolsOriginPolicy) bool {
	return r.OriginAllowed && originsAllowedByPolicy(r.HopOrigins, livePolicy)
}

func (r *debugRequestRecord) effectiveURL(livePolicy profiles.DevToolsOriginPolicy, scrub func(string) string) string {
	if r.effectiveAllowed(livePolicy) && r.DisplayURL != "" {
		return scrub(r.DisplayURL)
	}
	return scrub(r.MetaURL)
}

func (r *debugRequestRecord) isRedirect() bool {
	switch r.Status {
	case 301, 302, 303, 307, 308:
		return true
	}
	return r.State == "redirect"
}

func (r *debugRequestRecord) matches(f networkFilter, livePolicy profiles.DevToolsOriginPolicy, scrub func(string) string) bool {
	if f.method != "" && r.Method != f.method {
		return false
	}
	if f.resourceType != "" && r.ResourceType != f.resourceType {
		return false
	}
	if f.urlSub != "" {
		// Match ONLY against the already-sanitized display URL so disallowed
		// query parameters or secrets can never be oracle-probed via url filter.
		display := strings.ToLower(r.effectiveURL(livePolicy, scrub))
		if !strings.Contains(display, f.urlSub) {
			return false
		}
	}
	if f.statusExact > 0 && r.Status != f.statusExact {
		return false
	}
	if f.statusClass > 0 && (r.Status < f.statusClass*100 || r.Status >= (f.statusClass+1)*100) {
		return false
	}
	switch f.statusMode {
	case "failed":
		if r.State != "failed" {
			return false
		}
	case "error":
		if r.State != "failed" && r.Status < 400 {
			return false
		}
	case "redirect":
		if !r.isRedirect() {
			return false
		}
	case "pending":
		if r.State != "pending" {
			return false
		}
	case "cached":
		if r.CacheSource == "" && r.Status != 304 {
			return false
		}
	}
	return true
}

func (ds *debugStore) renderRecordedNetworkLocked(rec *debugRecording, f networkFilter, in NetworkIn, livePolicy profiles.DevToolsOriginPolicy, scrub func(string) string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "recording: %s (state: %s, generation: %d, tab: %s)\n", rec.epoch, rec.state, rec.gen, rec.tabID)
	switch {
	case livePolicy.AllOrigins():
		b.WriteString("origin_policy: all HTTP(S) origins (isolated development)\n")
	case len(livePolicy.Origins()) > 0:
		fmt.Fprintf(&b, "origin_policy: %d trusted origins\n", len(livePolicy.Origins()))
	default:
		b.WriteString("origin_policy: metadata only (no trusted debugging origins configured)\n")
	}
	if rec.state == debugIntervened {
		b.WriteString("Human control took over the browser; earlier recorded requests were purged. Start a new recording explicitly after control returns.")
		return b.String()
	}
	var activeFilters []string
	if in.URL != "" {
		activeFilters = append(activeFilters, "url="+fence.Clean(strings.TrimSpace(in.URL)))
	}
	if f.method != "" {
		activeFilters = append(activeFilters, "method="+f.method)
	}
	if in.Status != "" {
		activeFilters = append(activeFilters, "status="+strings.ToLower(strings.TrimSpace(in.Status)))
	}
	if f.resourceType != "" {
		activeFilters = append(activeFilters, "resource_type="+f.resourceType)
	}
	if len(activeFilters) > 0 {
		fmt.Fprintf(&b, "filters: %s\n", strings.Join(activeFilters, ", "))
	}

	matched := make([]*debugRequestRecord, 0, len(rec.requests))
	pendingCount := 0
	for _, r := range rec.requests {
		if r.State == "pending" {
			pendingCount++
		}
		if r.matches(f, livePolicy, scrub) {
			matched = append(matched, r)
		}
	}
	fmt.Fprintf(&b, "requests: %d matched of %d recorded (in_flight=%d, evicted=%d)\n",
		len(matched), len(rec.requests), pendingCount, rec.reqEvicted)
	if rec.drops.Total() > 0 {
		fmt.Fprintf(&b, "capture drops: oversized=%d malformed=%d backpressure=%d evicted=%d\n", rec.drops.Oversize, rec.drops.Malformed, rec.drops.Backpressure, rec.drops.Evicted)
	}
	if len(matched) == 0 {
		b.WriteString("---\n(no matching requests)")
		return b.String()
	}
	priorOmitted := 0
	if len(matched) > f.limit {
		priorOmitted = len(matched) - f.limit
		matched = matched[priorOmitted:]
	}
	lines := make([]string, len(matched))
	for i, r := range matched {
		lines[i] = formatRecordedNetworkLine(r, livePolicy, scrub)
	}
	appendBoundedSection(&b, "---\n", lines, priorOmitted, "requests", maxRecordedNetworkBytes)
	b.WriteString("Use browser_request with a request_id above to inspect hop timing, sanitized headers and payloads.")
	return strings.TrimRight(b.String(), "\n")
}

func formatRecordedNetworkLine(r *debugRequestRecord, livePolicy profiles.DevToolsOriginPolicy, scrub func(string) string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s +%dms %dms %s %s ", r.ID, r.OffsetMS, r.DurationMS, r.Method, r.ResourceType)
	switch r.State {
	case "pending":
		if r.Status > 0 {
			fmt.Fprintf(&b, "status %d (pending)", r.Status)
		} else {
			b.WriteString("pending")
		}
	case "redirect":
		fmt.Fprintf(&b, "status %d (redirect)", r.Status)
	case "failed":
		if r.Status > 0 {
			fmt.Fprintf(&b, "status %d ", r.Status)
		}
		b.WriteString("failed")
		if r.Failure != "" {
			fmt.Fprintf(&b, " (%s)", scrub(r.Failure))
		}
	default:
		if r.Status > 0 {
			fmt.Fprintf(&b, "status %d", r.Status)
		} else {
			b.WriteString("completed")
		}
	}
	if r.CacheSource != "" {
		fmt.Fprintf(&b, " (cache:%s)", r.CacheSource)
	} else if r.Status == 304 {
		b.WriteString(" (cache:revalidated)")
	}
	if r.stream != nil {
		b.WriteString(" " + r.stream.summary())
	}
	if u := r.effectiveURL(livePolicy, scrub); u != "" {
		b.WriteByte(' ')
		b.WriteString(u)
	}
	var flags []string
	if !r.effectiveAllowed(livePolicy) {
		flags = append(flags, "origin=disallowed")
	}
	if r.AuthRedirect {
		flags = append(flags, "auth_redirect")
	}
	if r.Preflight {
		flags = append(flags, "preflight")
	}
	if len(flags) > 0 {
		fmt.Fprintf(&b, " [%s]", strings.Join(flags, ", "))
	}
	return b.String()
}

func renderDebugRequestDetail(r *debugRequestRecord, livePolicy profiles.DevToolsOriginPolicy, scrub func(string) string) string {
	allowed := r.effectiveAllowed(livePolicy)
	var b strings.Builder
	fmt.Fprintf(&b, "request_id: %s\n", r.ID)
	fmt.Fprintf(&b, "state: %s\n", r.State)
	fmt.Fprintf(&b, "method: %s\n", r.Method)
	fmt.Fprintf(&b, "resource_type: %s\n", r.ResourceType)
	fmt.Fprintf(&b, "url: %s\n", r.effectiveURL(livePolicy, scrub))
	if allowed {
		b.WriteString("origin_policy: allowed\n")
	} else {
		b.WriteString("origin_policy: disallowed (metadata only; hop origin is not in trusted debugging origins)\n")
	}
	if r.Status > 0 {
		if r.StatusText != "" {
			fmt.Fprintf(&b, "status: %d %s\n", r.Status, scrub(r.StatusText))
		} else {
			fmt.Fprintf(&b, "status: %d\n", r.Status)
		}
	} else {
		b.WriteString("status: none\n")
	}
	if r.Protocol != "" {
		fmt.Fprintf(&b, "protocol: %s\n", scrub(r.Protocol))
	}
	if r.MIMEType != "" {
		fmt.Fprintf(&b, "mime_type: %s\n", scrub(r.MIMEType))
	}
	switch {
	case r.CacheSource != "":
		fmt.Fprintf(&b, "cache: %s\n", r.CacheSource)
	case r.Status == 304:
		b.WriteString("cache: revalidated\n")
	default:
		b.WriteString("cache: none\n")
	}
	if r.EncodedBytes > 0 || r.UncompressedBytes > 0 {
		fmt.Fprintf(&b, "sizes: encoded=%dB uncompressed=%dB\n", r.EncodedBytes, r.UncompressedBytes)
	}
	if r.HopIndex > 0 || r.RedirectToHopSeq > 0 || r.RedirectToURL != "" {
		fmt.Fprintf(&b, "hop: %d", r.HopIndex+1)
		if r.RedirectFromID != "" {
			fmt.Fprintf(&b, " (redirected from %s)", r.RedirectFromID)
		}
		b.WriteByte('\n')
		if r.RedirectToID != "" || r.RedirectToURL != "" || r.RedirectToMetaURL != "" {
			b.WriteString("redirect_to:")
			if r.RedirectToID != "" {
				b.WriteByte(' ')
				b.WriteString(r.RedirectToID)
			}
			redirURL := r.RedirectToMetaURL
			if allowed && r.RedirectToOrigin != "" && livePolicy.AllowsOrigin(r.RedirectToOrigin) && r.RedirectToURL != "" {
				redirURL = r.RedirectToURL
			}
			if redirURL != "" {
				b.WriteByte(' ')
				b.WriteString(scrub(redirURL))
			}
			b.WriteByte('\n')
		}
	}
	if ev := requestEvidenceTags(r); len(ev) > 0 {
		fmt.Fprintf(&b, "evidence: %s\n", strings.Join(ev, ", "))
	}
	if r.Failure != "" {
		fmt.Fprintf(&b, "failure: %s\n", scrub(r.Failure))
	}
	fmt.Fprintf(&b, "timing: %s\n", formatHopTiming(r))
	if r.stream != nil {
		r.stream.render(&b, allowed, scrub)
		if r.ResourceType == "websocket" {
			return capOutput(strings.TrimRight(b.String(), "\n"), maxRequestOutputBytes)
		}
	}

	if !allowed {
		const why = "unavailable (disallowed: hop origin is not in trusted debugging origins)"
		fmt.Fprintf(&b, "query: %s\n", why)
		fmt.Fprintf(&b, "request_headers: %s\n", why)
		fmt.Fprintf(&b, "response_headers: %s\n", why)
		fmt.Fprintf(&b, "request_body: %s\n", why)
		fmt.Fprintf(&b, "response_body: %s", why)
		return capOutput(b.String(), maxRequestOutputBytes)
	}

	// Query parameters.
	b.WriteString("query: ")
	switch {
	case r.Query.Unavailable != cdp.BodyUnavailableNone:
		fmt.Fprintf(&b, "unavailable (%s: %s)\n", r.Query.Unavailable, r.Query.Detail)
	case r.Query.Present && r.Query.Content != "":
		b.WriteString(scrub(r.Query.Content))
		b.WriteByte('\n')
	default:
		b.WriteString("none\n")
	}

	// Request headers.
	writeHeaderSection(&b, "request_headers", r.ReqHeaders, false, r.State, livePolicy, scrub)
	// Response headers.
	writeHeaderSection(&b, "response_headers", r.RespHeaders, true, r.State, livePolicy, scrub)

	// Request body.
	writeBodySection(&b, "request_body", r.ReqBody, !r.HasReqBody, r.State, true, scrub)
	// Response body.
	writeBodySection(&b, "response_body", r.RespBody, false, r.State, false, scrub)

	return capOutput(strings.TrimRight(b.String(), "\n"), maxRequestOutputBytes)
}

func requestEvidenceTags(r *debugRequestRecord) []string {
	var tags []string
	if r.isRedirect() {
		tags = append(tags, "redirect")
	}
	if r.CrossOrigin {
		tags = append(tags, "cross_origin_redirect")
	}
	if r.AuthRedirect {
		tags = append(tags, "auth_redirect")
	}
	if r.AuthChallenge {
		tags = append(tags, "auth_challenge")
	}
	if r.Preflight {
		tags = append(tags, "preflight")
	}
	if r.CORSError != "" {
		tags = append(tags, "cors_error")
	}
	lowerBlocked := strings.ToLower(r.Blocked)
	lowerFail := strings.ToLower(r.Failure)
	if strings.Contains(lowerBlocked, "csp") || strings.Contains(lowerBlocked, "content-security-policy") || strings.Contains(lowerFail, "err_blocked_by_csp") {
		tags = append(tags, "csp_blocked")
	} else if r.Blocked != "" {
		tags = append(tags, "blocked")
	}
	if r.State == "failed" && r.CORSError == "" && r.Blocked == "" && !strings.Contains(lowerFail, "err_blocked_by_csp") {
		tags = append(tags, "transport_failure")
	}
	if r.Canceled {
		tags = append(tags, "canceled")
	}
	if r.CacheSource != "" || r.Status == 304 {
		tags = append(tags, "cache_hit")
	}
	if r.Status >= 400 {
		tags = append(tags, "api_error")
	}
	return tags
}

func formatHopTiming(r *debugRequestRecord) string {
	parts := []string{
		fmt.Sprintf("offset=+%dms", r.OffsetMS),
		fmt.Sprintf("total=%dms", r.DurationMS),
	}
	if r.CacheSource != "" {
		parts = append(parts, "cached="+r.CacheSource)
		return strings.Join(parts, ", ")
	}
	t := r.Timing
	if t == nil {
		if r.State == "pending" {
			parts = append(parts, "phases=pending")
		} else {
			parts = append(parts, "phases=unavailable")
		}
		return strings.Join(parts, ", ")
	}
	if d, ok := validPhaseDelta(t.DNSStart, t.DNSEnd); ok {
		parts = append(parts, fmt.Sprintf("dns=%.1fms", d))
	} else {
		parts = append(parts, "dns=reused")
	}
	if t.ConnectStart >= 0 && t.ConnectEnd >= t.ConnectStart && validFinite(t.ConnectStart) && validFinite(t.ConnectEnd) {
		connEnd := t.ConnectEnd
		if t.SSLStart >= t.ConnectStart && t.SSLStart <= t.ConnectEnd && validFinite(t.SSLStart) {
			connEnd = t.SSLStart
		}
		parts = append(parts, fmt.Sprintf("connect=%.1fms", connEnd-t.ConnectStart))
	} else {
		parts = append(parts, "connect=reused")
	}
	if d, ok := validPhaseDelta(t.SSLStart, t.SSLEnd); ok {
		parts = append(parts, fmt.Sprintf("tls=%.1fms", d))
	}
	if d, ok := validPhaseDelta(t.SendStart, t.SendEnd); ok {
		parts = append(parts, fmt.Sprintf("send=%.1fms", d))
	}
	if t.SendEnd >= 0 && validFinite(t.SendEnd) {
		if t.ReceiveHeadersStart >= t.SendEnd && validFinite(t.ReceiveHeadersStart) {
			parts = append(parts, fmt.Sprintf("ttfb=%.1fms", t.ReceiveHeadersStart-t.SendEnd))
		} else if t.ReceiveHeadersEnd >= t.SendEnd && validFinite(t.ReceiveHeadersEnd) {
			parts = append(parts, fmt.Sprintf("ttfb=%.1fms", t.ReceiveHeadersEnd-t.SendEnd))
		}
	}
	if r.State == "completed" && t.ReceiveHeadersEnd >= 0 && validFinite(t.ReceiveHeadersEnd) {
		dl := max(0.0, float64(r.DurationMS)-t.ReceiveHeadersEnd)
		parts = append(parts, fmt.Sprintf("download=%.1fms", dl))
	}
	return strings.Join(parts, ", ")
}

func validFinite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

func validPhaseDelta(start, end float64) (float64, bool) {
	if !validFinite(start) || !validFinite(end) || start < 0 || end < start {
		return 0, false
	}
	return end - start, true
}

func writeHeaderSection(b *strings.Builder, label string, sec debugHeaderSection, isResp bool, state string, livePolicy profiles.DevToolsOriginPolicy, scrub func(string) string) {
	if sec.Unavailable != cdp.BodyUnavailableNone {
		fmt.Fprintf(b, "%s: unavailable (%s: %s)\n", label, sec.Unavailable, sec.Detail)
		return
	}
	if len(sec.Pairs) == 0 {
		if isResp {
			switch state {
			case "pending":
				fmt.Fprintf(b, "%s: unavailable (pending: response headers not received yet)\n", label)
				return
			case "failed":
				fmt.Fprintf(b, "%s: unavailable (failed: no response headers received)\n", label)
				return
			}
		}
		fmt.Fprintf(b, "%s: none\n", label)
		return
	}
	fmt.Fprintf(b, "%s:\n", label)
	for _, p := range sec.Pairs {
		// A Location or Referer can name a different origin from this hop.
		// Never replay its saved query if that origin is no longer trusted.
		if base, _, hasQuery := strings.Cut(p.Value, "?"); hasQuery && !livePolicy.AllowsURL(p.Value) {
			p.Value = base
		}
		fmt.Fprintf(b, "  %s: %s\n", scrub(p.Name), scrub(p.Value))
	}
}

func writeBodySection(b *strings.Builder, label string, f debugFieldState, noBody bool, state string, isReq bool, scrub func(string) string) {
	if noBody && !f.Present && f.Unavailable == cdp.BodyUnavailableNone {
		fmt.Fprintf(b, "%s: none\n", label)
		return
	}
	if f.Unavailable != cdp.BodyUnavailableNone {
		if f.Detail != "" {
			fmt.Fprintf(b, "%s: unavailable (%s: %s)\n", label, f.Unavailable, f.Detail)
		} else {
			fmt.Fprintf(b, "%s: unavailable (%s)\n", label, f.Unavailable)
		}
		return
	}
	if f.Present {
		if f.ContentType != "" {
			fmt.Fprintf(b, "%s (%s):\n%s\n", label, scrub(f.ContentType), scrub(f.Content))
		} else {
			fmt.Fprintf(b, "%s:\n%s\n", label, scrub(f.Content))
		}
		return
	}
	if !isReq {
		switch state {
		case "pending":
			fmt.Fprintf(b, "%s: unavailable (pending: request still in flight)\n", label)
			return
		case "failed":
			fmt.Fprintf(b, "%s: unavailable (failed: request failed before response body completed)\n", label)
			return
		}
	}
	if f.Detail != "" {
		fmt.Fprintf(b, "%s: none (%s)\n", label, f.Detail)
		return
	}
	fmt.Fprintf(b, "%s: none\n", label)
}

func capOutput(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	const suffix = "\n...(truncated)"
	cut := max(0, maxBytes-len(suffix))
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + suffix
}
