package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultDebugMaxWireBytes caps one CDP event frame decoded by a
	// DebugStream; larger frames are skipped without unmarshaling.
	DefaultDebugMaxWireBytes = 64 << 10
	// DefaultDebugMaxPendingReqs bounds in-flight request tracking per stream.
	DefaultDebugMaxPendingReqs = 256
	// debugTeardownStepTimeout bounds each best-effort disable/restore RPC.
	debugTeardownStepTimeout = 1 * time.Second
)

var (
	cacheDisableTrueParams  = []byte(`{"cacheDisabled":true}`)
	cacheDisableFalseParams = []byte(`{"cacheDisabled":false}`)
	swBypassTrueParams      = []byte(`{"bypass":true}`)
	swBypassFalseParams     = []byte(`{"bypass":false}`)
)

// WithDebugSession authorizes only Target.StartDebugStream on a managed
// debugging connection. Generic Call still rejects every domain enable,
// disable, Network.setCacheDisabled and Network.setBypassServiceWorker, even
// on this list.
func WithDebugSession(base *AllowList) *AllowList {
	if base == nil {
		return nil
	}
	a := *base
	a.debugSession = true
	return &a
}

// DebugEventKind classifies bounded events emitted by a DebugStream.
type DebugEventKind string

const (
	DebugEventConsole    DebugEventKind = "console"
	DebugEventNetwork    DebugEventKind = "network"
	DebugEventNavigation DebugEventKind = "navigation"
	DebugEventPopup      DebugEventKind = "popup"
	DebugEventDialog     DebugEventKind = "dialog"
)

// DebugDropReason identifies why a DebugStream dropped a wire event.
type DebugDropReason string

const (
	DebugDropOversize        DebugDropReason = "oversize"
	DebugDropMalformed       DebugDropReason = "malformed"
	DebugDropPendingOverflow DebugDropReason = "pending_overflow"
)

// DebugEvent is one bounded, parsed CDP debugging event for a single target.
// It never carries request/response headers, cookies, bodies, remote object
// handles, or raw JSON payloads.
type DebugEvent struct {
	Kind             DebugEventKind
	HopSeq           uint64
	Initiator        string // CDP initiator type only
	FrameScope       string // top, child, or unknown (empty)
	SubKind          string
	Method           string
	URL              string
	Status           int
	Cached           bool
	Canceled         bool
	ErrorText        string
	BlockedReason    string
	CORSError        string
	Duration         time.Duration
	Message          string
	Args             []ConsoleArg
	Frames           []ConsoleFrame
	FramesTruncated  bool
	OmittedFrames    int
	PreviewTruncated bool
	Context          string // "page", "worker", or "service_worker" for console events
	WorkerURL        string
	TimestampMS      float64
	FrameID          string
	LoaderID         string
	UserGesture      bool
	At               time.Time
}

// DebugObserver is the reusable consumer hook for a managed DebugStream.
// Implementations of OnDebugEvent and OnDebugDrop must be fast, non-blocking,
// and must never call back into DebugStream or its Conn.
type DebugObserver interface {
	OnDebugEvent(ev DebugEvent)
	OnDebugDrop(reason DebugDropReason)
	OnDebugClose(err error)
}

// DebugStreamOptions configures Target.StartDebugStream.
type DebugStreamOptions struct {
	DisableCache        bool
	BypassServiceWorker bool
	TopFrameID          string
	TopFrameURL         string
	MinTimestampMS      float64
	WorkerPollPeriod    time.Duration
	MaxWireBytes        int
	MaxPendingReqs      int
	CaptureBodies       bool
	MaxBodyBytes        int
	MaxBodyWireBytes    int
	MaxPendingBodyJobs  int
	OriginAllowed       func(chainURLs []string) bool
	Now                 func() time.Time
	Observer            DebugObserver
	RequestObserver     DebugRequestObserver
	StreamHook          DebugStreamHook
}

// DebugStopResult summarizes the teardown of a DebugStream.
type DebugStopResult struct {
	CacheRestored               bool
	ServiceWorkerBypassRestored bool
	ViewportRestored            bool
	NetworkRestored             bool
	Pending                     []DebugEvent
}

type debugPendingReq struct {
	id                 string
	hopSeq             uint64
	initiator          string
	frameScope         string
	hopIndex           int
	redirectFromHopSeq uint64
	chainURLs          []string
	method             string
	url                string
	responseURL        string
	resourceType       string
	status             int
	statusText         string
	protocol           string
	mimeType           string
	cached             bool
	cacheSource        string
	timing             *DebugResourceTiming
	startTS            float64
	wallStart          time.Time
	encodedBytes       int64
	uncompressedBytes  int64

	hasPostData      bool
	reqHeaders       []DebugHeader
	reqExtraHeaders  []DebugHeader
	hasReqExtra      bool
	respHeaders      []DebugHeader
	respExtraHeaders []DebugHeader
	hasRespExtra     bool
	extraStatus      int
	allowExtra       bool
}

// DebugStream owns one narrow, fixed-command CDP debugging attachment on a
// single target session.
type DebugStream struct {
	c                *Conn
	session          string
	captureBodies    bool
	maxWireBytes     int
	maxPending       int
	maxBodyBytes     int
	maxBodyWireBytes int
	originAllowed    func(chainURLs []string) bool
	now              func() time.Time

	evMu             sync.Mutex
	obs              DebugObserver
	reqObs           DebugRequestObserver
	streamHook       DebugStreamHook
	sockets          map[string]debugSocket
	detached         bool
	pageRuntimeReady bool
	minTimestampMS   float64
	topFrameID       string
	workers          *debugWorkerTracker
	hopSeq           uint64
	pending          map[string]*debugPendingReq
	pendingOrder     []string
	pendingCount     atomic.Int32
	targetClosed     atomic.Bool
	bodyHops         map[debugBodyKey]uint64
	orphanReqExtra   map[string][]DebugHeader
	orphanOrder      []string
	startedIDs       map[string]struct{}
	extraDisabled    bool

	bodyCtx    context.Context
	bodyCancel context.CancelFunc
	bodyQueue  chan debugBodyJob
	bodyWG     sync.WaitGroup

	teardownOnce     sync.Once
	cacheRestored    bool
	swBypassRestored bool
	viewportRestored bool
	networkRestored  bool

	// Serialized simulation and reversible override state (separate from evMu
	// so event dispatch never blocks on simulation RPCs).
	simMu              sync.Mutex
	simCtx             context.Context
	simCancel          context.CancelFunc
	simClosed          bool
	sim                DebugSimulationState
	startCacheDisabled bool
	startBypassSW      bool
	viewportTouched    bool
	networkTouched     bool
	cacheTouched       bool
	swBypassTouched    bool
	viewportDirty      bool
	networkDirty       bool
	cacheDirty         bool
	swBypassDirty      bool
}

func isDebugEvent(method string) bool {
	switch method {
	case "Runtime.consoleAPICalled",
		"Runtime.exceptionThrown",
		"Target.attachedToTarget",
		"Target.detachedFromTarget",
		"Network.requestWillBeSent",
		"Network.requestWillBeSentExtraInfo",
		"Network.responseReceived",
		"Network.responseReceivedExtraInfo",
		"Network.dataReceived",
		"Network.requestServedFromCache",
		"Network.loadingFinished",
		"Network.loadingFailed",
		"Page.frameNavigated",
		"Page.navigatedWithinDocument",
		"Page.domContentEventFired",
		"Page.loadEventFired",
		"Page.windowOpen",
		"Page.javascriptDialogOpening",
		"Page.javascriptDialogClosed",
		"Inspector.detached",
		"Inspector.targetCrashed":
		return true
	}
	return isDebugStreamMethod(method)
}

// StartDebugStream enables the narrow fixed debugging domains (Runtime,
// Network with zero body/postData buffering, Page, and optional reversible
// Network.setCacheDisabled) on target t and attaches opts.Observer.
// On any setup error, already-enabled state (including cache disabling) is
// rolled back before returning.
func (t *Target) StartDebugStream(ctx context.Context, opts DebugStreamOptions) (*DebugStream, error) {
	if t == nil || t.c == nil || t.SessionID == "" {
		return nil, errors.New("debug session unavailable")
	}
	if opts.Observer == nil {
		return nil, errors.New("debug session requires an observer")
	}
	maxWire := opts.MaxWireBytes
	if maxWire <= 0 || maxWire > DefaultDebugMaxWireBytes {
		maxWire = DefaultDebugMaxWireBytes
	}
	maxPending := opts.MaxPendingReqs
	if maxPending <= 0 || maxPending > DefaultDebugMaxPendingReqs {
		maxPending = DefaultDebugMaxPendingReqs
	}
	maxBody := opts.MaxBodyBytes
	if maxBody <= 0 || maxBody > DefaultDebugMaxBodyBytes {
		maxBody = DefaultDebugMaxBodyBytes
	}
	maxBodyWire := opts.MaxBodyWireBytes
	if maxBodyWire <= 0 || maxBodyWire > DefaultDebugMaxBodyWireBytes {
		maxBodyWire = DefaultDebugMaxBodyWireBytes
	}
	maxBodyJobs := opts.MaxPendingBodyJobs
	if maxBodyJobs <= 0 || maxBodyJobs > DefaultDebugMaxBodyJobs {
		maxBodyJobs = DefaultDebugMaxBodyJobs
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}

	bodyCtx, bodyCancel := context.WithCancel(context.Background())
	var bodyQueue chan debugBodyJob
	if opts.CaptureBodies && opts.RequestObserver != nil {
		bodyQueue = make(chan debugBodyJob, maxBodyJobs)
	}

	c := t.c
	s := &DebugStream{
		c:                c,
		session:          t.SessionID,
		captureBodies:    opts.CaptureBodies,
		maxWireBytes:     maxWire,
		maxPending:       maxPending,
		maxBodyBytes:     maxBody,
		maxBodyWireBytes: maxBodyWire,
		originAllowed:    opts.OriginAllowed,
		now:              now,
		obs:              opts.Observer,
		reqObs:           opts.RequestObserver,
		streamHook:       opts.StreamHook,
		minTimestampMS:   opts.MinTimestampMS,
		topFrameID:       opts.TopFrameID,
		pending:          map[string]*debugPendingReq{},
		bodyHops:         map[debugBodyKey]uint64{},
		bodyCtx:          bodyCtx,
		bodyCancel:       bodyCancel,
		bodyQueue:        bodyQueue,
	}
	s.initSimulation(opts)
	s.workers = newDebugWorkerTracker(s, opts.TopFrameURL, opts.WorkerPollPeriod)

	c.mu.Lock()
	if c.allow == nil || !c.allow.debugSession || c.debug != nil || c.err != nil {
		c.mu.Unlock()
		bodyCancel()
		s.cancelSimulationLocked()
		return nil, errors.New("debug session unavailable")
	}
	c.debug = s
	c.mu.Unlock()

	var runtimeOn, networkOn, pageOn, cacheTouched, swBypassTouched bool
	rollback := func() {
		s.Detach()
		rctx, cancel := context.WithTimeout(context.Background(), debugTeardownStepTimeout)
		defer cancel()
		s.stopWorkers(rctx)
		if swBypassTouched {
			_ = c.send(rctx, t.SessionID, "Network.setBypassServiceWorker", swBypassFalseParams, nil)
		}
		if cacheTouched {
			_ = c.send(rctx, t.SessionID, "Network.setCacheDisabled", cacheDisableFalseParams, nil)
		}
		if pageOn {
			_ = c.send(rctx, t.SessionID, "Page.disable", []byte("{}"), nil)
		}
		if networkOn {
			_ = c.send(rctx, t.SessionID, "Network.disable", []byte("{}"), nil)
		}
		if runtimeOn {
			_ = c.send(rctx, t.SessionID, "Runtime.disable", []byte("{}"), nil)
		}
	}

	if err := c.send(ctx, t.SessionID, "Runtime.enable", []byte("{}"), nil); err != nil {
		rollback()
		return nil, err
	}
	runtimeOn = true
	s.evMu.Lock()
	s.pageRuntimeReady = true
	s.evMu.Unlock()

	if err := c.send(ctx, t.SessionID, "Network.enable", debugNetworkEnableParams(opts.CaptureBodies), nil); err != nil {
		rollback()
		return nil, err
	}
	networkOn = true

	if err := c.send(ctx, t.SessionID, "Page.enable", []byte("{}"), nil); err != nil {
		rollback()
		return nil, err
	}
	pageOn = true

	if opts.DisableCache {
		cacheTouched = true
		if err := c.send(ctx, t.SessionID, "Network.setCacheDisabled", cacheDisableTrueParams, nil); err != nil {
			rollback()
			return nil, err
		}
	}
	if opts.BypassServiceWorker {
		swBypassTouched = true
		if err := c.send(ctx, t.SessionID, "Network.setBypassServiceWorker", swBypassTrueParams, nil); err != nil {
			rollback()
			return nil, err
		}
	}
	if err := s.startWorkers(ctx); err != nil {
		rollback()
		return nil, err
	}
	// Serialize bodyWG.Add and observer access with onConnClosed, which
	// clears the observer and waits for the worker after marking detached.
	s.evMu.Lock()
	if s.detached {
		s.evMu.Unlock()
		rollback()
		return nil, ErrClosed
	}
	s.startBodyWorker()
	s.evMu.Unlock()
	return s, nil
}

// Disconnected reports loss of the page or transport during startup.
// It does not acquire evMu, so callers may hold the observer's store lock.
func (s *DebugStream) Disconnected() bool {
	select {
	case <-s.c.Done():
		return true
	default:
		return s.targetClosed.Load()
	}
}

// Detach synchronously disconnects the observer from the stream so no further
// OnDebugEvent or OnDebugDrop calls can execute after Detach returns. It does
// not wait on network I/O. Safe to call repeatedly or concurrently.
func (s *DebugStream) Detach() []DebugEvent {
	if s == nil {
		return nil
	}
	if s.c != nil {
		s.c.mu.Lock()
		if s.c.debug == s {
			s.c.debug = nil
		}
		s.c.mu.Unlock()
	}
	s.evMu.Lock()
	defer s.evMu.Unlock()
	if s.detached {
		return nil
	}
	s.detached = true
	s.obs = nil
	s.reqObs = nil
	s.streamHook = nil
	s.sockets = nil
	if s.bodyCancel != nil {
		s.bodyCancel()
	}
	s.cancelSimulationLocked()
	s.cancelWorkersLocked()
	pending := s.drainPendingLocked()
	s.pending = nil
	s.pendingOrder = nil
	s.pendingCount.Store(0)
	s.bodyHops = nil
	s.orphanReqExtra = nil
	s.orphanOrder = nil
	s.startedIDs = nil
	return pending
}

// Stop synchronously detaches the observer, cancels and joins any in-flight
// body fetch worker, then performs bounded best-effort cleanup: restores
// viewport, network, HTTP cache and worker settings, then disables
// Network, Page and Runtime domains. Safe to call repeatedly or concurrently.
func (s *DebugStream) Stop(ctx context.Context) DebugStopResult {
	if s == nil {
		return DebugStopResult{}
	}
	pending := s.Detach()
	s.bodyWG.Wait()
	s.teardownOnce.Do(func() {
		s.markSimulationClosed()
		if !s.targetClosed.Load() && ctx != nil && ctx.Err() == nil && s.c != nil && s.c.done != nil {
			s.restoreSimulationOnStop(ctx)
		}
		s.stopWorkers(ctx)
		if s.targetClosed.Load() || ctx == nil || ctx.Err() != nil || s.c == nil || s.c.done == nil {
			return
		}
		select {
		case <-s.c.Done():
			return
		default:
		}
		sendStep := func(method string, params []byte) error {
			select {
			case <-s.c.Done():
				return ErrClosed
			case <-ctx.Done():
				return ctx.Err()
			default:
			}
			sctx, cancel := context.WithTimeout(ctx, debugTeardownStepTimeout)
			defer cancel()
			return s.c.send(sctx, s.session, method, params, nil)
		}
		_ = sendStep("Network.disable", []byte("{}"))
		_ = sendStep("Page.disable", []byte("{}"))
		_ = sendStep("Runtime.disable", []byte("{}"))
	})
	return DebugStopResult{
		CacheRestored:               s.cacheRestored,
		ServiceWorkerBypassRestored: s.swBypassRestored,
		ViewportRestored:            s.viewportRestored,
		NetworkRestored:             s.networkRestored,
		Pending:                     pending,
	}
}

// PendingCount returns the number of currently tracked in-flight requests.
func (s *DebugStream) PendingCount() int {
	if s == nil {
		return 0
	}
	return int(s.pendingCount.Load())
}

func (s *DebugStream) onConnClosed(err error) {
	s.evMu.Lock()
	if s.detached {
		s.evMu.Unlock()
		return
	}
	s.detached = true
	obs := s.obs
	s.obs = nil
	s.reqObs = nil
	s.streamHook = nil
	s.sockets = nil
	if s.bodyCancel != nil {
		s.bodyCancel()
	}
	s.cancelSimulationLocked()
	s.cancelWorkersLocked()
	s.pending = nil
	s.pendingOrder = nil
	s.pendingCount.Store(0)
	s.bodyHops = nil
	s.orphanReqExtra = nil
	s.orphanOrder = nil
	s.startedIDs = nil
	s.evMu.Unlock()
	s.bodyWG.Wait()
	s.waitWorkersClosed()
	if obs != nil {
		obs.OnDebugClose(err)
	}
}

func (s *DebugStream) drainPendingLocked() []DebugEvent {
	if len(s.pendingOrder) == 0 {
		return nil
	}
	now := s.now()
	out := make([]DebugEvent, 0, len(s.pending))
	for _, id := range s.pendingOrder {
		req, ok := s.pending[id]
		if !ok {
			continue
		}
		out = append(out, DebugEvent{
			Kind:       DebugEventNetwork,
			HopSeq:     req.hopSeq,
			Initiator:  req.initiator,
			FrameScope: req.frameScope,
			SubKind:    "pending",
			Method:     req.method,
			URL:        req.url,
			Status:     req.status,
			Cached:     req.cached,
			Duration:   max(0, now.Sub(req.wallStart)),
			At:         now,
		})
	}
	return out
}

func (s *DebugStream) isPageTargetClosed(method string, data []byte) bool {
	if method != "Target.detachedFromTarget" && method != "Inspector.detached" && method != "Inspector.targetCrashed" {
		return false
	}
	var e struct {
		SessionID string `json:"sessionId"`
		Params    struct {
			SessionID string `json:"sessionId"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &e) != nil {
		return false
	}
	if method == "Target.detachedFromTarget" {
		return e.Params.SessionID == s.session
	}
	return e.SessionID == s.session
}

func (s *DebugStream) handlePageTargetClosed(method string) {
	s.targetClosed.Store(true)
	if s.c != nil {
		s.c.mu.Lock()
		if s.c.debug == s {
			s.c.debug = nil
		}
		s.c.mu.Unlock()
	}
	s.onConnClosed(fmt.Errorf("%w: %s", ErrClosed, method))
}

// dropOversized receives only a prefix, which cannot be dispatched as JSON.
func (s *DebugStream) dropOversized(method string, prefix []byte) {
	s.evMu.Lock()
	defer s.evMu.Unlock()
	if !s.detached && s.obs != nil {
		s.discardAssociationLocked(method, prefix)
		s.obs.OnDebugDrop(DebugDropOversize)
	}
}

// dispatch decodes one wire event on Conn.read()'s goroutine without holding
// c.mu. Holding s.evMu ensures Detach() strictly serializes with delivery so
// no late writes occur after Detach returns.
func (s *DebugStream) dispatch(method string, data []byte) {
	if s.isPageTargetClosed(method, data) {
		s.handlePageTargetClosed(method)
		return
	}
	s.evMu.Lock()
	defer s.evMu.Unlock()
	if s.detached || s.obs == nil {
		return
	}
	if !s.pageRuntimeReady && (method == "Runtime.consoleAPICalled" || method == "Runtime.exceptionThrown") {
		return
	}
	if isDebugStreamMethod(method) && s.streamHook == nil {
		return
	}
	if len(data) > s.maxWireBytes {
		s.discardAssociationLocked(method, data)
		s.obs.OnDebugDrop(DebugDropOversize)
		return
	}
	switch method {
	case "Runtime.consoleAPICalled":
		s.handleCaptureConsoleLocked(data)
	case "Runtime.exceptionThrown":
		s.handleCaptureExceptionLocked(data)
	case "Target.attachedToTarget":
		s.handleTargetAttachedLocked(data)
	case "Target.detachedFromTarget":
		s.handleTargetDetachedLocked(data)
	case "Network.requestWillBeSent":
		s.handleRequestLocked(data)
	case "Network.requestWillBeSentExtraInfo":
		s.handleRequestExtraInfoLocked(data)
	case "Network.responseReceived":
		s.handleResponseLocked(data)
	case "Network.responseReceivedExtraInfo":
		s.handleResponseExtraInfoLocked(data)
	case "Network.dataReceived":
		s.handleDataReceivedLocked(data)
	case "Network.requestServedFromCache":
		s.handleServedFromCacheLocked(data)
	case "Network.loadingFinished":
		s.handleLoadingFinishedLocked(data)
	case "Network.loadingFailed":
		s.handleLoadingFailedLocked(data)
	case "Page.frameNavigated":
		s.handleFrameNavigatedLocked(data)
	case "Page.navigatedWithinDocument":
		s.handleNavigatedWithinDocLocked(data)
	case "Page.domContentEventFired":
		s.handleLifecycleLocked("dom_content_loaded", data)
	case "Page.loadEventFired":
		s.handleLifecycleLocked("load", data)
	case "Page.javascriptDialogOpening", "Page.javascriptDialogClosed":
		s.handleDialogLocked(method, data)
	case "Page.windowOpen":
		s.handleWindowOpenLocked(data)
	default:
		if isDebugStreamMethod(method) {
			s.handleStreamEventLocked(method, data)
		}
	}
}

func (s *DebugStream) handleRequestLocked(data []byte) {
	var e struct {
		SessionID string `json:"sessionId"`
		Params    struct {
			FrameID   string `json:"frameId"`
			Initiator struct {
				Type string `json:"type"`
			} `json:"initiator"`
			RequestID string  `json:"requestId"`
			Timestamp float64 `json:"timestamp"`
			Type      string  `json:"type"`

			Request struct {
				URL             string            `json:"url"`
				Method          string            `json:"method"`
				Headers         map[string]string `json:"headers"`
				PostData        string            `json:"postData"`
				HasPostData     bool              `json:"hasPostData"`
				PostDataEntries []postDataEntry   `json:"postDataEntries"`
			} `json:"request"`
			RedirectResponse *struct {
				URL               string               `json:"url"`
				Status            int                  `json:"status"`
				StatusText        string               `json:"statusText"`
				Headers           map[string]string    `json:"headers"`
				MIMEType          string               `json:"mimeType"`
				Protocol          string               `json:"protocol"`
				FromDiskCache     bool                 `json:"fromDiskCache"`
				FromServiceWorker bool                 `json:"fromServiceWorker"`
				FromPrefetchCache bool                 `json:"fromPrefetchCache"`
				EncodedDataLength float64              `json:"encodedDataLength"`
				Timing            *DebugResourceTiming `json:"timing"`
			} `json:"redirectResponse"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &e) != nil || e.Params.RequestID == "" {
		s.discardAssociationLocked("Network.requestWillBeSent", nil)
		s.obs.OnDebugDrop(DebugDropMalformed)
		return
	}
	if e.SessionID != s.session {
		return
	}
	if e.Params.Request.URL == "" {
		s.forgetRequestIDLocked(e.Params.RequestID)
		s.obs.OnDebugDrop(DebugDropMalformed)
		return
	}
	now := s.now()
	var (
		hopIndex           int
		redirectFromHopSeq uint64
		chainURLs          []string
	)

	nextSeq := s.nextHopSeqLocked()
	if e.Params.RedirectResponse != nil {
		if prev, ok := s.pending[e.Params.RequestID]; ok {
			u := prev.url
			if u == "" {
				u = e.Params.RedirectResponse.URL
			}
			rr := e.Params.RedirectResponse
			cached := rr.FromDiskCache || rr.FromServiceWorker || rr.FromPrefetchCache || prev.cached
			cacheSrc := prev.cacheSource
			switch {
			case rr.FromServiceWorker:
				cacheSrc = "service_worker"
			case rr.FromDiskCache:
				cacheSrc = "disk"
			case rr.FromPrefetchCache:
				cacheSrc = "prefetch"
			}
			dur := debugElapsed(prev.startTS, e.Params.Timestamp, prev.wallStart, now)
			s.obs.OnDebugEvent(DebugEvent{
				Kind:       DebugEventNetwork,
				HopSeq:     prev.hopSeq,
				Initiator:  prev.initiator,
				FrameScope: prev.frameScope,
				SubKind:    "redirect",
				Method:     prev.method,
				URL:        u,
				Status:     rr.Status,
				Cached:     cached,
				Duration:   dur,
				At:         now,
			})
			prevChain := appendUniqueChainURL(slices.Clone(prev.chainURLs), rr.URL)
			if s.reqObs != nil {
				prevAllowed := s.isChainAllowed(prevChain)
				ev := DebugRequestEvent{
					Phase:              DebugRequestRedirect,
					HopSeq:             prev.hopSeq,
					HopIndex:           prev.hopIndex,
					RedirectFromHopSeq: prev.redirectFromHopSeq,
					RedirectToHopSeq:   nextSeq,
					RedirectToURL:      e.Params.Request.URL,
					CDPRequestID:       e.Params.RequestID,
					ChainURLs:          prevChain,
					Method:             prev.method,
					URL:                u,
					ResponseURL:        rr.URL,
					ResourceType:       prev.resourceType,
					Status:             rr.Status,
					StatusText:         rr.StatusText,
					Protocol:           rr.Protocol,
					MIMEType:           rr.MIMEType,
					CacheSource:        cacheSrc,
					Timing:             cloneTiming(rr.Timing),
					Duration:           dur,
					EncodedBytes:       max(prev.encodedBytes, cleanEncodedLength(rr.EncodedDataLength)),
					UncompressedBytes:  prev.uncompressedBytes,
					OriginAllowed:      prevAllowed,
					HasRequestBody:     prev.hasPostData,
					At:                 now,
				}
				if prevAllowed {
					reqHdrs := prev.reqHeaders
					respHdrs := parseHeaderMap(rr.Headers, true)
					ev.RequestHeaders = reqHdrs
					ev.ResponseHeaders = respHdrs
					ev.RequestContentType = headerValue(reqHdrs, "content-type")
					ev.ResponseContentType = headerValue(respHdrs, "content-type")
					ev.ResponseBodyUnavailable = BodyUnavailableNone
					ev.ResponseBodyDetail = "redirect response"
				} else {
					ev.ResponseBodyUnavailable = BodyUnavailableDisallowed
					ev.ResponseBodyDetail = "hop origin is not in trusted debugging origins"
				}
				s.reqObs.OnDebugRequest(ev)
			}
			hopIndex = prev.hopIndex + 1
			redirectFromHopSeq = prev.hopSeq
			chainURLs = appendUniqueChainURL(prevChain, e.Params.Request.URL)
			s.deletePendingLocked(e.Params.RequestID)
		} else {
			// Missed predecessor (late attach, overflow or oversized wire
			// event). The final URL alone cannot authorize this chain.
			chainURLs = []string{"", e.Params.Request.URL}
		}
	} else if _, exists := s.pending[e.Params.RequestID]; exists {
		// Reused CDP requestId for a different request while old one was still pending.
		s.deletePendingLocked(e.Params.RequestID)
	}

	if len(chainURLs) == 0 && e.Params.Request.URL != "" {
		chainURLs = []string{e.Params.Request.URL}
	}

	s.evictPendingIfFullLocked()
	// A redirect or identifier reuse invalidates any queued/in-flight
	// body jobs and late metadata for the previous hop.
	s.invalidateHopLocked(e.Params.RequestID)

	req := &debugPendingReq{
		id:                 e.Params.RequestID,
		hopSeq:             nextSeq,
		frameScope:         s.frameScope(e.Params.FrameID),
		hopIndex:           hopIndex,
		redirectFromHopSeq: redirectFromHopSeq,
		chainURLs:          chainURLs,
		method:             e.Params.Request.Method,
		url:                e.Params.Request.URL,
		resourceType:       e.Params.Type,
		startTS:            e.Params.Timestamp,
		wallStart:          now,
		hasPostData:        e.Params.Request.HasPostData || e.Params.Request.PostData != "" || len(e.Params.Request.PostDataEntries) > 0,
		reqHeaders:         parseHeaderMap(e.Params.Request.Headers, false),
		allowExtra:         s.firstRequestIDLocked(e.Params.RequestID) && e.Params.RedirectResponse == nil,
	}
	switch e.Params.Initiator.Type {
	case "parser", "script", "preload", "SignedExchange", "preflight", "other":
		req.initiator = e.Params.Initiator.Type
	}
	if orphan, ok := s.orphanReqExtra[e.Params.RequestID]; ok {
		if req.allowExtra {
			req.reqExtraHeaders, req.hasReqExtra = orphan, true
		}
		removeOrderedID(s.orphanReqExtra, &s.orphanOrder, e.Params.RequestID)
	}

	s.setPendingLocked(e.Params.RequestID, req)

	if s.reqObs != nil {
		allowed := s.isChainAllowed(req.chainURLs)
		reqBody, reqUnavail, reqDetail, needPostFetch := s.extractPostDataLocked(req, e.Params.Request.PostData, e.Params.Request.PostDataEntries)
		reqHdrs := req.reqHeaders
		reqCT := headerValue(reqHdrs, "content-type")
		if needPostFetch {
			enqueued := s.enqueueBodyJobLocked(debugBodyJob{
				hopSeq:       req.hopSeq,
				cdpRequestID: req.id,
				isRequest:    true,
				chainURLs:    slices.Clone(req.chainURLs),
				contentType:  reqCT,
			})
			if !enqueued {
				reqUnavail = BodyUnavailableEvicted
				reqDetail = "body capture queue full"
			}
		}
		ev := DebugRequestEvent{
			Phase:                  DebugRequestStarted,
			HopSeq:                 req.hopSeq,
			HopIndex:               req.hopIndex,
			RedirectFromHopSeq:     req.redirectFromHopSeq,
			CDPRequestID:           req.id,
			ChainURLs:              slices.Clone(req.chainURLs),
			Method:                 req.method,
			URL:                    req.url,
			ResourceType:           req.resourceType,
			Status:                 req.status,
			OriginAllowed:          allowed,
			HasRequestBody:         req.hasPostData,
			RequestBodyUnavailable: reqUnavail,
			RequestBodyDetail:      reqDetail,
			At:                     now,
		}
		if allowed {
			ev.RequestHeaders = reqHdrs
			ev.RequestContentType = reqCT
			ev.RequestBody = reqBody
		} else {
			ev.ResponseBodyUnavailable = BodyUnavailableDisallowed
			ev.ResponseBodyDetail = "hop origin is not in trusted debugging origins"
		}
		s.reqObs.OnDebugRequest(ev)
	}
}

func (s *DebugStream) evictPendingIfFullLocked() {
	if len(s.pending) >= s.maxPending && len(s.pendingOrder) > 0 {
		s.deletePendingLocked(s.pendingOrder[0])
		s.obs.OnDebugDrop(DebugDropPendingOverflow)
	}
}

func (s *DebugStream) handleResponseLocked(data []byte) {
	var e struct {
		SessionID string `json:"sessionId"`
		Params    struct {
			RequestID string `json:"requestId"`
			Type      string `json:"type"`
			Response  struct {
				URL               string               `json:"url"`
				Status            int                  `json:"status"`
				StatusText        string               `json:"statusText"`
				Headers           map[string]string    `json:"headers"`
				MIMEType          string               `json:"mimeType"`
				Protocol          string               `json:"protocol"`
				FromDiskCache     bool                 `json:"fromDiskCache"`
				FromServiceWorker bool                 `json:"fromServiceWorker"`
				FromPrefetchCache bool                 `json:"fromPrefetchCache"`
				EncodedDataLength float64              `json:"encodedDataLength"`
				Timing            *DebugResourceTiming `json:"timing"`
			} `json:"response"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &e) != nil || e.Params.RequestID == "" {
		s.discardAssociationLocked("Network.responseReceived", nil)
		s.obs.OnDebugDrop(DebugDropMalformed)
		return
	}
	if e.SessionID != s.session {
		return
	}
	if req, ok := s.pending[e.Params.RequestID]; ok {
		r := e.Params.Response
		req.status = r.Status
		req.statusText = r.StatusText
		req.protocol = r.Protocol
		req.mimeType = r.MIMEType
		if e.Params.Type != "" && req.resourceType == "" {
			req.resourceType = e.Params.Type
		}
		if r.FromDiskCache || r.FromServiceWorker || r.FromPrefetchCache {
			req.cached = true
		}
		switch {
		case r.FromServiceWorker:
			req.cacheSource = "service_worker"
		case r.FromDiskCache:
			req.cacheSource = "disk"
		case r.FromPrefetchCache:
			req.cacheSource = "prefetch"
		}
		if r.URL != "" {
			req.responseURL = r.URL
			if req.url == "" {
				req.url = r.URL
			}
			req.chainURLs = appendUniqueChainURL(req.chainURLs, r.URL)
		}
		if r.Timing != nil {
			req.timing = cloneTiming(r.Timing)
		}
		if enc := cleanEncodedLength(r.EncodedDataLength); enc > req.encodedBytes {
			req.encodedBytes = enc
		}
		req.respHeaders = parseHeaderMap(r.Headers, true)
		s.emitRequestUpdateLocked(req)
	}
}

func (s *DebugStream) handleLoadingFinishedLocked(data []byte) {
	var e struct {
		SessionID string `json:"sessionId"`
		Params    struct {
			RequestID         string  `json:"requestId"`
			Timestamp         float64 `json:"timestamp"`
			EncodedDataLength float64 `json:"encodedDataLength"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &e) != nil {
		s.obs.OnDebugDrop(DebugDropMalformed)
		return
	}
	if e.SessionID != s.session || e.Params.RequestID == "" {
		return
	}
	req, ok := s.pending[e.Params.RequestID]
	if !ok {
		return
	}
	s.deletePendingLocked(e.Params.RequestID)
	now := s.now()
	dur := debugElapsed(req.startTS, e.Params.Timestamp, req.wallStart, now)
	if enc := cleanEncodedLength(e.Params.EncodedDataLength); enc > req.encodedBytes {
		req.encodedBytes = enc
	}
	s.obs.OnDebugEvent(DebugEvent{
		Kind:       DebugEventNetwork,
		HopSeq:     req.hopSeq,
		Initiator:  req.initiator,
		FrameScope: req.frameScope,
		SubKind:    "completed",
		Method:     req.method,
		URL:        req.url,
		Status:     req.status,
		Cached:     req.cached,
		Duration:   dur,
		At:         now,
	})
	if s.reqObs != nil {
		allowed := s.isChainAllowed(req.chainURLs)
		var reqHdrs, respHdrs []DebugHeader
		var reqCT, respCT string
		if allowed {
			reqHdrs, respHdrs = req.headers()
			reqCT = headerValue(reqHdrs, "content-type")
			respCT = headerValue(respHdrs, "content-type")
		}
		var respUnavail DebugBodyUnavailableReason
		var respDetail string
		switch {
		case !allowed:
			respUnavail = BodyUnavailableDisallowed
			respDetail = "hop origin is not in trusted debugging origins"
		case !s.captureBodies:
			respUnavail = BodyUnavailableDisallowed
			respDetail = "metadata-only profile policy"
		case strings.EqualFold(req.resourceType, "EventSource") || strings.EqualFold(req.mimeType, "text/event-stream"):
			// The raw response also contains application-defined event IDs.
			respDetail = "stream messages reported separately"
		case req.status == 204 || req.status == 304 || req.method == "HEAD":
			respUnavail = BodyUnavailableNone
			respDetail = "no response body"
		case req.method == "OPTIONS" && (strings.EqualFold(req.resourceType, "Preflight") || (req.uncompressedBytes == 0 && req.encodedBytes <= 0)):
			respUnavail = BodyUnavailableNone
			respDetail = "no response body"
		default:
			mediaType, inspectable := isInspectableContentType(respCT, req.mimeType)
			if !inspectable {
				respUnavail = BodyUnavailableBinary
				if mediaType != "" {
					respDetail = "binary or unsupported content type (" + mediaType + ")"
				} else {
					respDetail = "binary or unsupported content type"
				}
			} else if cl, hasCL := parseContentLength(respHdrs); hasCL && cl > int64(s.maxBodyBytes) {
				respUnavail = BodyUnavailableOversized
				respDetail = "response exceeded capture size limit"
			} else if req.uncompressedBytes > int64(s.maxBodyBytes) {
				respUnavail = BodyUnavailableOversized
				respDetail = "response exceeded capture size limit"
			} else if req.uncompressedBytes == 0 && req.encodedBytes > int64(s.maxBodyBytes)+headerLengthHeadroom {
				respUnavail = BodyUnavailableOversized
				respDetail = "response exceeded capture size limit"
			} else {
				enqueued := s.enqueueBodyJobLocked(debugBodyJob{
					hopSeq:       req.hopSeq,
					cdpRequestID: req.id,
					isRequest:    false,
					chainURLs:    slices.Clone(req.chainURLs),
					contentType:  respCT,
					mimeType:     req.mimeType,
				})
				if enqueued {
					respUnavail = BodyUnavailablePending
					respDetail = "response body capture in progress"
				} else {
					respUnavail = BodyUnavailableEvicted
					respDetail = "body capture queue full"
				}
			}
		}
		s.reqObs.OnDebugRequest(DebugRequestEvent{
			Phase:                   DebugRequestCompleted,
			HopSeq:                  req.hopSeq,
			HopIndex:                req.hopIndex,
			RedirectFromHopSeq:      req.redirectFromHopSeq,
			CDPRequestID:            req.id,
			ChainURLs:               slices.Clone(req.chainURLs),
			Method:                  req.method,
			URL:                     req.url,
			ResponseURL:             req.responseURL,
			ResourceType:            req.resourceType,
			Status:                  req.status,
			StatusText:              req.statusText,
			Protocol:                req.protocol,
			MIMEType:                req.mimeType,
			CacheSource:             req.cacheSource,
			Timing:                  cloneTiming(req.timing),
			Duration:                dur,
			EncodedBytes:            req.encodedBytes,
			UncompressedBytes:       req.uncompressedBytes,
			OriginAllowed:           allowed,
			RequestHeaders:          reqHdrs,
			ResponseHeaders:         respHdrs,
			HasRequestBody:          req.hasPostData,
			RequestContentType:      reqCT,
			ResponseContentType:     respCT,
			ResponseBodyUnavailable: respUnavail,
			ResponseBodyDetail:      respDetail,
			At:                      now,
		})
	}
}

func (s *DebugStream) handleLoadingFailedLocked(data []byte) {
	var e struct {
		SessionID string `json:"sessionId"`
		Params    struct {
			RequestID       string  `json:"requestId"`
			Timestamp       float64 `json:"timestamp"`
			Type            string  `json:"type"`
			ErrorText       string  `json:"errorText"`
			Canceled        bool    `json:"canceled"`
			BlockedReason   string  `json:"blockedReason"`
			CORSErrorStatus *struct {
				CORSError string `json:"corsError"`
			} `json:"corsErrorStatus"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &e) != nil {
		s.obs.OnDebugDrop(DebugDropMalformed)
		return
	}
	if e.SessionID != s.session || e.Params.RequestID == "" {
		return
	}
	req, ok := s.pending[e.Params.RequestID]
	if !ok {
		return
	}
	s.deletePendingLocked(e.Params.RequestID)
	now := s.now()
	dur := debugElapsed(req.startTS, e.Params.Timestamp, req.wallStart, now)
	if e.Params.Type != "" && req.resourceType == "" {
		req.resourceType = e.Params.Type
	}
	var corsErr string
	if e.Params.CORSErrorStatus != nil {
		corsErr = e.Params.CORSErrorStatus.CORSError
	}
	s.obs.OnDebugEvent(DebugEvent{
		Kind:          DebugEventNetwork,
		HopSeq:        req.hopSeq,
		Initiator:     req.initiator,
		FrameScope:    req.frameScope,
		SubKind:       "failed",
		Method:        req.method,
		URL:           req.url,
		Status:        req.status,
		Canceled:      e.Params.Canceled,
		ErrorText:     e.Params.ErrorText,
		BlockedReason: e.Params.BlockedReason,
		CORSError:     corsErr,
		Duration:      dur,
		At:            now,
	})
	if s.reqObs != nil {
		allowed := s.isChainAllowed(req.chainURLs)
		var reqHdrs, respHdrs []DebugHeader
		var reqCT, respCT string
		respUnavail := BodyUnavailableFailed
		respDetail := "request failed before response body completed"
		if allowed {
			reqHdrs, respHdrs = req.headers()
			reqCT = headerValue(reqHdrs, "content-type")
			respCT = headerValue(respHdrs, "content-type")
		} else {
			respUnavail = BodyUnavailableDisallowed
			respDetail = "hop origin is not in trusted debugging origins"
		}
		s.reqObs.OnDebugRequest(DebugRequestEvent{
			Phase:                   DebugRequestFailed,
			HopSeq:                  req.hopSeq,
			HopIndex:                req.hopIndex,
			RedirectFromHopSeq:      req.redirectFromHopSeq,
			CDPRequestID:            req.id,
			ChainURLs:               slices.Clone(req.chainURLs),
			Method:                  req.method,
			URL:                     req.url,
			ResponseURL:             req.responseURL,
			ResourceType:            req.resourceType,
			Status:                  req.status,
			StatusText:              req.statusText,
			Protocol:                req.protocol,
			MIMEType:                req.mimeType,
			CacheSource:             req.cacheSource,
			Timing:                  cloneTiming(req.timing),
			Duration:                dur,
			EncodedBytes:            req.encodedBytes,
			UncompressedBytes:       req.uncompressedBytes,
			OriginAllowed:           allowed,
			RequestHeaders:          reqHdrs,
			ResponseHeaders:         respHdrs,
			HasRequestBody:          req.hasPostData,
			RequestContentType:      reqCT,
			ResponseContentType:     respCT,
			ResponseBodyUnavailable: respUnavail,
			ResponseBodyDetail:      respDetail,
			Canceled:                e.Params.Canceled,
			ErrorText:               e.Params.ErrorText,
			BlockedReason:           e.Params.BlockedReason,
			CORSError:               corsErr,
			At:                      now,
		})
	}
}

func (s *DebugStream) handleFrameNavigatedLocked(data []byte) {
	var e struct {
		SessionID string `json:"sessionId"`
		Params    struct {
			Frame struct {
				ID       string `json:"id"`
				ParentID string `json:"parentId"`
				LoaderID string `json:"loaderId"`
				URL      string `json:"url"`
			} `json:"frame"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &e) != nil {
		s.obs.OnDebugDrop(DebugDropMalformed)
		return
	}
	if e.SessionID != s.session || e.Params.Frame.ParentID != "" {
		return
	}
	if e.Params.Frame.ID != "" {
		s.topFrameID = e.Params.Frame.ID
	}
	s.onTopFrameNavigatedLocked(e.Params.Frame.URL)
	s.obs.OnDebugEvent(DebugEvent{
		Kind:       DebugEventNavigation,
		SubKind:    "document",
		URL:        e.Params.Frame.URL,
		FrameID:    e.Params.Frame.ID,
		FrameScope: s.frameScope(e.Params.Frame.ID),
		LoaderID:   e.Params.Frame.LoaderID,
		At:         s.now(),
	})
}

func (s *DebugStream) handleNavigatedWithinDocLocked(data []byte) {
	var e struct {
		SessionID string `json:"sessionId"`
		Params    struct {
			FrameID string `json:"frameId"`
			URL     string `json:"url"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &e) != nil {
		s.obs.OnDebugDrop(DebugDropMalformed)
		return
	}
	if e.SessionID != s.session {
		return
	}
	if s.topFrameID != "" && e.Params.FrameID != "" && e.Params.FrameID != s.topFrameID {
		return
	}
	s.obs.OnDebugEvent(DebugEvent{
		Kind:       DebugEventNavigation,
		SubKind:    "same_document",
		URL:        e.Params.URL,
		FrameID:    e.Params.FrameID,
		FrameScope: s.frameScope(e.Params.FrameID),
		At:         s.now(),
	})
}

func (s *DebugStream) handleLifecycleLocked(subKind string, data []byte) {
	var e struct {
		SessionID string `json:"sessionId"`
	}
	if json.Unmarshal(data, &e) != nil {
		s.obs.OnDebugDrop(DebugDropMalformed)
		return
	}
	if e.SessionID != s.session {
		return
	}
	s.onLifecycleWorkerSyncLocked()
	s.obs.OnDebugEvent(DebugEvent{
		Kind:    DebugEventNavigation,
		SubKind: subKind,
		At:      s.now(),
	})
}

func (s *DebugStream) frameScope(id string) string {
	if id == "" || s.topFrameID == "" {
		return ""
	}
	if id == s.topFrameID {
		return "top"
	}
	return "child"
}

// Page is already enabled. Never decode dialog text or the prompt response.
func (s *DebugStream) handleDialogLocked(method string, data []byte) {
	var e struct {
		SessionID string `json:"sessionId"`
		Params    struct {
			FrameID string `json:"frameId"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &e) != nil {
		s.obs.OnDebugDrop(DebugDropMalformed)
		return
	}
	if e.SessionID != s.session {
		return
	}
	phase := "blocking"
	if method == "Page.javascriptDialogClosed" {
		phase = "closed"
	}
	s.obs.OnDebugEvent(DebugEvent{
		Kind: DebugEventDialog, SubKind: phase, FrameScope: s.frameScope(e.Params.FrameID), At: s.now(),
	})
}

func (s *DebugStream) handleWindowOpenLocked(data []byte) {
	var e struct {
		SessionID string `json:"sessionId"`
		Params    struct {
			URL         string `json:"url"`
			UserGesture bool   `json:"userGesture"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &e) != nil {
		s.obs.OnDebugDrop(DebugDropMalformed)
		return
	}
	if e.SessionID != s.session {
		return
	}
	s.obs.OnDebugEvent(DebugEvent{
		Kind:        DebugEventPopup,
		SubKind:     "window_open",
		URL:         e.Params.URL,
		UserGesture: e.Params.UserGesture,
		At:          s.now(),
	})
}

func debugElapsed(startTS, endTS float64, wallStart, now time.Time) time.Duration {
	if startTS > 0 && endTS > 0 && !math.IsNaN(startTS) && !math.IsInf(startTS, 0) && !math.IsNaN(endTS) && !math.IsInf(endTS, 0) {
		if endTS <= startTS {
			return 0
		}
		return secondsToDuration(endTS - startTS)
	}
	return max(0, now.Sub(wallStart))
}
