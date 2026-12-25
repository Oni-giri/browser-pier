package cdp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"mime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// DefaultDebugMaxBodyBytes caps one inspected request or response payload.
	DefaultDebugMaxBodyBytes = 64 << 10
	// DefaultDebugMaxBodyWireBytes caps one CDP body-fetch reply before decoding.
	DefaultDebugMaxBodyWireBytes = 128 << 10
	// DefaultDebugMaxBodyJobs bounds queued asynchronous body-fetch RPCs per stream.
	DefaultDebugMaxBodyJobs = 16
	// DebugDropBodyQueueFull reports that an eligible body fetch was skipped
	// because the bounded body job queue was full.
	DebugDropBodyQueueFull DebugDropReason = "body_queue_full"

	debugBodyFetchTimeout = 2 * time.Second
	maxOrphanExtraInfo    = 64
	maxTrackedRequestIDs  = 1024
	maxDebugHeaders       = 128
	headerLengthHeadroom  = 8192
)

var (
	// debugNetworkPayloadEnableParams enables Network with bounded Chromium-side
	// payload buffers when trusted debugging origins are configured.
	debugNetworkPayloadEnableParams = []byte(`{"maxTotalBufferSize":1048576,"maxResourceBufferSize":131072,"maxPostDataSize":32768}`)
)

func debugNetworkEnableParams(captureBodies bool) []byte {
	if captureBodies {
		return debugNetworkPayloadEnableParams
	}
	return networkEnableParams
}

// DebugHeader is one wire HTTP header pair preserving casing and duplicates.
type DebugHeader struct {
	Name  string
	Value string
}

// DebugResourceTiming carries hop-specific CDP Network.ResourceTiming values
// (all phase fields are milliseconds relative to RequestTime, or -1 when unused).
type DebugResourceTiming struct {
	RequestTime         float64 `json:"requestTime"`
	ProxyStart          float64 `json:"proxyStart"`
	ProxyEnd            float64 `json:"proxyEnd"`
	DNSStart            float64 `json:"dnsStart"`
	DNSEnd              float64 `json:"dnsEnd"`
	ConnectStart        float64 `json:"connectStart"`
	ConnectEnd          float64 `json:"connectEnd"`
	SSLStart            float64 `json:"sslStart"`
	SSLEnd              float64 `json:"sslEnd"`
	SendStart           float64 `json:"sendStart"`
	SendEnd             float64 `json:"sendEnd"`
	ReceiveHeadersStart float64 `json:"receiveHeadersStart"`
	ReceiveHeadersEnd   float64 `json:"receiveHeadersEnd"`
}

// DebugBodyUnavailableReason classifies why a request or response payload is
// unavailable without echoing raw browser errors or sensitive data.
type DebugBodyUnavailableReason string

const (
	BodyUnavailableNone       DebugBodyUnavailableReason = ""
	BodyUnavailableDisallowed DebugBodyUnavailableReason = "disallowed"
	BodyUnavailablePending    DebugBodyUnavailableReason = "pending"
	BodyUnavailableEvicted    DebugBodyUnavailableReason = "evicted"
	BodyUnavailableOversized  DebugBodyUnavailableReason = "oversized"
	BodyUnavailableBinary     DebugBodyUnavailableReason = "binary"
	BodyUnavailableFailed     DebugBodyUnavailableReason = "failed"
)

// DebugRequestPhase identifies lifecycle transitions for one recorded HTTP hop.
type DebugRequestPhase string

const (
	DebugRequestStarted   DebugRequestPhase = "started"
	DebugRequestUpdated   DebugRequestPhase = "updated"
	DebugRequestRedirect  DebugRequestPhase = "redirect"
	DebugRequestCompleted DebugRequestPhase = "completed"
	DebugRequestFailed    DebugRequestPhase = "failed"
)

// DebugRequestEvent carries hop-specific HTTP request metadata and, only when
// OriginAllowed is true, wire headers and bounded inline request payloads.
// Disallowed hops never populate RequestHeaders, ResponseHeaders, or RequestBody.
type DebugRequestEvent struct {
	Phase              DebugRequestPhase
	HopSeq             uint64
	HopIndex           int
	RedirectFromHopSeq uint64
	RedirectToHopSeq   uint64
	RedirectToURL      string
	CDPRequestID       string
	ChainURLs          []string
	Method             string
	URL                string
	ResponseURL        string
	ResourceType       string
	Status             int
	StatusText         string
	Protocol           string
	MIMEType           string
	CacheSource        string
	Timing             *DebugResourceTiming
	Duration           time.Duration
	EncodedBytes       int64
	UncompressedBytes  int64

	OriginAllowed           bool
	RequestHeaders          []DebugHeader
	ResponseHeaders         []DebugHeader
	HasRequestBody          bool
	RequestContentType      string
	RequestBody             []byte
	RequestBodyUnavailable  DebugBodyUnavailableReason
	RequestBodyDetail       string
	ResponseContentType     string
	ResponseBodyUnavailable DebugBodyUnavailableReason
	ResponseBodyDetail      string
	Canceled                bool
	ErrorText               string
	BlockedReason           string
	CORSError               string
	At                      time.Time
}

// DebugBodyResult is the outcome of one bounded asynchronous CDP body fetch
// (Network.getResponseBody or Network.getRequestPostData) for an allowed hop.
type DebugBodyResult struct {
	HopSeq      uint64
	IsRequest   bool
	ChainURLs   []string
	ContentType string
	MIMEType    string
	Body        []byte
	Unavailable DebugBodyUnavailableReason
	Detail      string
}

// DebugRequestObserver receives hop-specific request lifecycle updates and
// bounded body-fetch results from a DebugStream. Implementations must be fast,
// non-blocking, and never call back into DebugStream or its Conn.
type DebugRequestObserver interface {
	OnDebugRequest(ev DebugRequestEvent)
	OnDebugBody(res DebugBodyResult)
}

// DebugStreamEventKind identifies stream-protocol CDP events (WebSocket and
// Server-Sent Events) exposed to optional DebugStreamHook consumers.
type DebugStreamEventKind string

const (
	DebugStreamWebSocketCreated       DebugStreamEventKind = "websocket_created"
	DebugStreamWebSocketHandshakeReq  DebugStreamEventKind = "websocket_handshake_request"
	DebugStreamWebSocketHandshakeResp DebugStreamEventKind = "websocket_handshake_response"
	DebugStreamWebSocketFrameSent     DebugStreamEventKind = "websocket_frame_sent"
	DebugStreamWebSocketFrameRecv     DebugStreamEventKind = "websocket_frame_received"
	DebugStreamWebSocketFrameError    DebugStreamEventKind = "websocket_frame_error"
	DebugStreamWebSocketClosed        DebugStreamEventKind = "websocket_closed"
	DebugStreamEventSourceMessage     DebugStreamEventKind = "eventsource_message"
)

// DebugStreamEvent is a bounded metadata notification for a WebSocket or
// EventSource (SSE) CDP event. Raw frame/message bytes are never retained here.
type DebugStreamEvent struct {
	HopSeq     uint64
	Opcode     int
	Kind       DebugStreamEventKind
	Method     string
	RequestID  string
	URL        string
	Status     int
	EventName  string
	EventID    string
	ErrorText  string
	PayloadLen int
	Timestamp  float64
	At         time.Time
}

// DebugStreamHook is an optional non-blocking hook for WebSocket and
// EventSource (SSE) consumers. When nil, stream-protocol events are ignored.
type DebugStreamHook interface {
	OnStreamEvent(ev DebugStreamEvent)
}

// One queued or running job per side of a hop. Only jobs that could
// still return bytes need a reuse guard, never a lifetime list of IDs.
type debugBodyKey struct {
	id      string
	request bool
}

func (job debugBodyJob) key() debugBodyKey { return debugBodyKey{job.cdpRequestID, job.isRequest} }

type debugBodyJob struct {
	hopSeq       uint64
	cdpRequestID string
	isRequest    bool
	chainURLs    []string
	contentType  string
	mimeType     string
}

func isDebugStreamMethod(method string) bool {
	switch method {
	case "Network.webSocketCreated",
		"Network.webSocketWillSendHandshakeRequest",
		"Network.webSocketHandshakeResponseReceived",
		"Network.webSocketFrameSent",
		"Network.webSocketFrameReceived",
		"Network.webSocketFrameError",
		"Network.webSocketClosed",
		"Network.eventSourceMessageReceived":
		return true
	}
	return false
}

func (s *DebugStream) isChainAllowed(chainURLs []string) bool {
	if s.originAllowed == nil || len(chainURLs) == 0 {
		return false
	}
	return s.originAllowed(chainURLs)
}

func (s *DebugStream) nextHopSeqLocked() uint64 {
	s.hopSeq++
	return s.hopSeq
}

// Remove consumed IDs from the eviction queue as well as the map. In
// particular, redirects reuse IDs and must not duplicate pending stop rows.
func removeOrderedID[T any](items map[string]T, order *[]string, id string) {
	if _, ok := items[id]; !ok {
		return
	}
	delete(items, id)
	if i := slices.Index(*order, id); i >= 0 {
		*order = slices.Delete(*order, i, i+1)
	}
}

func (s *DebugStream) invalidateHopLocked(id string) {
	delete(s.sockets, id)
	delete(s.bodyHops, debugBodyKey{id, true})
	delete(s.bodyHops, debugBodyKey{id, false})
}

func (s *DebugStream) setPendingLocked(id string, req *debugPendingReq) {
	s.pending[id] = req
	s.pendingOrder = append(s.pendingOrder, id)
	s.pendingCount.Store(int32(len(s.pending))) //nolint:gosec // bounded by maxPending (<= 256)
}

func (s *DebugStream) deletePendingLocked(id string) {
	removeOrderedID(s.pending, &s.pendingOrder, id)
	s.pendingCount.Store(int32(len(s.pending))) //nolint:gosec // bounded by maxPending (<= 256)
}

func (s *DebugStream) startBodyWorker() {
	if !s.captureBodies || s.reqObs == nil {
		return
	}
	s.bodyWG.Add(1)
	go s.runBodyWorker()
}

func (s *DebugStream) runBodyWorker() {
	defer s.bodyWG.Done()
	for {
		select {
		case <-s.bodyCtx.Done():
			return
		case job := <-s.bodyQueue:
			s.executeBodyJob(job)
		}
	}
}

func (s *DebugStream) enqueueBodyJobLocked(job debugBodyJob) bool {
	if !s.captureBodies || s.reqObs == nil || s.bodyQueue == nil || s.detached {
		return false
	}
	if !s.isChainAllowed(job.chainURLs) {
		return false
	}
	select {
	case s.bodyQueue <- job:
		s.bodyHops[job.key()] = job.hopSeq
		return true
	default:
		if s.obs != nil {
			s.obs.OnDebugDrop(DebugDropBodyQueueFull)
		}
		return false
	}
}

func (s *DebugStream) executeBodyJob(job debugBodyJob) {
	defer func() {
		s.evMu.Lock()
		defer s.evMu.Unlock()
		if s.bodyHops[job.key()] == job.hopSeq {
			delete(s.bodyHops, job.key())
		}
	}()

	// Never fetch bodies for disallowed origins.
	if !s.isChainAllowed(job.chainURLs) {
		s.deliverBodyResult(DebugBodyResult{
			HopSeq:      job.hopSeq,
			IsRequest:   job.isRequest,
			ChainURLs:   job.chainURLs,
			ContentType: job.contentType,
			MIMEType:    job.mimeType,
			Unavailable: BodyUnavailableDisallowed,
			Detail:      "hop origin is not in trusted debugging origins",
		})
		return
	}

	// Verify the stream is still live and CDP has not reused this requestId.
	s.evMu.Lock()
	if s.detached || s.reqObs == nil {
		s.evMu.Unlock()
		return
	}
	if s.bodyHops[job.key()] != job.hopSeq {
		s.evMu.Unlock()
		s.deliverBodyResult(DebugBodyResult{
			HopSeq:      job.hopSeq,
			IsRequest:   job.isRequest,
			ChainURLs:   job.chainURLs,
			ContentType: job.contentType,
			MIMEType:    job.mimeType,
			Unavailable: BodyUnavailableEvicted,
			Detail:      "request identifier was reused before body capture",
		})
		return
	}
	s.evMu.Unlock()

	if s.bodyCtx.Err() != nil {
		return
	}

	params, err := json.Marshal(struct {
		RequestID string `json:"requestId"`
	}{RequestID: job.cdpRequestID})
	if err != nil {
		return
	}

	fetchCtx, cancel := context.WithTimeout(s.bodyCtx, debugBodyFetchTimeout)
	defer cancel()

	var bodyBytes []byte
	var unavail DebugBodyUnavailableReason
	var detail string

	if job.isRequest {
		var out struct {
			PostData string `json:"postData"`
		}
		err = s.c.sendBounded(fetchCtx, s.session, "Network.getRequestPostData", params, s.maxBodyWireBytes, &out)
		if err != nil {
			unavail, detail = classifyBodyFetchError(err)
		} else if len(out.PostData) > s.maxBodyBytes {
			unavail = BodyUnavailableOversized
			detail = "request body exceeded capture size limit"
		} else {
			bodyBytes = []byte(out.PostData)
		}
	} else {
		var out struct {
			Body          string `json:"body"`
			Base64Encoded bool   `json:"base64Encoded"`
		}
		err = s.c.sendBounded(fetchCtx, s.session, "Network.getResponseBody", params, s.maxBodyWireBytes, &out)
		if err != nil {
			unavail, detail = classifyBodyFetchError(err)
		} else if out.Base64Encoded {
			if base64.StdEncoding.DecodedLen(len(out.Body)) > s.maxBodyBytes {
				unavail = BodyUnavailableOversized
				detail = "response body exceeded capture size limit"
			} else {
				dec, decErr := base64.StdEncoding.DecodeString(out.Body)
				switch {
				case decErr != nil:
					unavail = BodyUnavailableFailed
					detail = "response body could not be decoded"
				case len(dec) > s.maxBodyBytes:
					unavail = BodyUnavailableOversized
					detail = "response body exceeded capture size limit"
				case bytes.IndexByte(dec, 0) >= 0 || !utf8.Valid(dec):
					unavail = BodyUnavailableBinary
					detail = "response body contains binary data"
				default:
					bodyBytes = dec
				}
			}
		} else if len(out.Body) > s.maxBodyBytes {
			unavail = BodyUnavailableOversized
			detail = "response body exceeded capture size limit"
		} else if strings.IndexByte(out.Body, 0) >= 0 || !utf8.ValidString(out.Body) {
			unavail = BodyUnavailableBinary
			detail = "response body contains binary data"
		} else {
			bodyBytes = []byte(out.Body)
		}
	}

	// Re-check under evMu after RPC: if detached or requestId was reused while
	// our RPC was in flight, discard the returned bytes to prevent any leak.
	s.evMu.Lock()
	defer s.evMu.Unlock()
	if s.detached || s.reqObs == nil {
		return
	}
	if s.bodyHops[job.key()] != job.hopSeq {
		s.reqObs.OnDebugBody(DebugBodyResult{
			HopSeq:      job.hopSeq,
			IsRequest:   job.isRequest,
			ChainURLs:   job.chainURLs,
			ContentType: job.contentType,
			MIMEType:    job.mimeType,
			Unavailable: BodyUnavailableEvicted,
			Detail:      "request identifier was reused during body capture",
		})
		return
	}
	s.reqObs.OnDebugBody(DebugBodyResult{
		HopSeq:      job.hopSeq,
		IsRequest:   job.isRequest,
		ChainURLs:   job.chainURLs,
		ContentType: job.contentType,
		MIMEType:    job.mimeType,
		Body:        bodyBytes,
		Unavailable: unavail,
		Detail:      detail,
	})
}

func (s *DebugStream) deliverBodyResult(res DebugBodyResult) {
	s.evMu.Lock()
	defer s.evMu.Unlock()
	if s.detached || s.reqObs == nil {
		return
	}
	s.reqObs.OnDebugBody(res)
}

// classifyBodyFetchError maps CDP and transport errors to fixed static reasons
// without ever echoing raw browser errors, URLs, or payloads.
func classifyBodyFetchError(err error) (DebugBodyUnavailableReason, string) {
	if errors.Is(err, ErrTooLarge) {
		return BodyUnavailableOversized, "payload exceeded CDP read size limit"
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, ErrClosed) {
		return BodyUnavailableFailed, "capture interrupted"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return BodyUnavailableFailed, "body capture timed out"
	}
	var ce *Error
	if errors.As(err, &ce) {
		lower := strings.ToLower(ce.Message)
		if strings.Contains(lower, "no resource") || strings.Contains(lower, "no data found") || strings.Contains(lower, "evicted") {
			return BodyUnavailableEvicted, "body was evicted by the browser before capture"
		}
	}
	return BodyUnavailableFailed, "browser could not supply body"
}

func (s *DebugStream) handleRequestExtraInfoLocked(data []byte) {
	if s.reqObs == nil {
		return
	}
	var e struct {
		SessionID string `json:"sessionId"`
		Params    struct {
			RequestID string            `json:"requestId"`
			Headers   map[string]string `json:"headers"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &e) != nil {
		s.obs.OnDebugDrop(DebugDropMalformed)
		return
	}
	if e.SessionID != s.session || e.Params.RequestID == "" {
		return
	}
	hdrs := parseHeaderMap(e.Params.Headers, false)
	if req := s.pending[e.Params.RequestID]; req != nil {
		if req.allowExtra && !req.hasReqExtra {
			req.hasReqExtra, req.reqExtraHeaders = true, hdrs
			if req.extraReady() {
				s.emitRequestUpdateLocked(req)
			}
		}
		return
	}
	if _, seen := s.startedIDs[e.Params.RequestID]; seen || s.extraDisabled {
		return
	}
	// ExtraInfo can arrive ahead of requestWillBeSent; buffer bounded orphans.
	if s.orphanReqExtra == nil {
		s.orphanReqExtra = map[string][]DebugHeader{}
	}
	if _, exists := s.orphanReqExtra[e.Params.RequestID]; !exists {
		if len(s.orphanReqExtra) >= maxOrphanExtraInfo && len(s.orphanOrder) > 0 {
			oldest := s.orphanOrder[0]
			s.orphanOrder = s.orphanOrder[1:]
			delete(s.orphanReqExtra, oldest)
		}
		s.orphanOrder = append(s.orphanOrder, e.Params.RequestID)
	}
	s.orphanReqExtra[e.Params.RequestID] = hdrs
}

func (s *DebugStream) handleResponseExtraInfoLocked(data []byte) {
	if s.reqObs == nil {
		return
	}
	var e struct {
		SessionID string `json:"sessionId"`
		Params    struct {
			RequestID   string            `json:"requestId"`
			StatusCode  int               `json:"statusCode"`
			Headers     map[string]string `json:"headers"`
			HeadersText string            `json:"headersText"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &e) != nil {
		s.obs.OnDebugDrop(DebugDropMalformed)
		return
	}
	if e.SessionID != s.session || e.Params.RequestID == "" {
		return
	}
	var hdrs []DebugHeader
	if e.Params.HeadersText != "" {
		hdrs = parseHeadersText(e.Params.HeadersText)
	}
	if len(hdrs) == 0 && len(e.Params.Headers) > 0 {
		hdrs = parseHeaderMap(e.Params.Headers, true)
	}
	if req := s.pending[e.Params.RequestID]; req != nil && req.allowExtra && !req.hasRespExtra {
		req.hasRespExtra, req.respExtraHeaders, req.extraStatus = true, hdrs, e.Params.StatusCode
		if req.extraReady() {
			s.emitRequestUpdateLocked(req)
		}
	}
}

func (s *DebugStream) handleDataReceivedLocked(data []byte) {
	var e struct {
		SessionID string `json:"sessionId"`
		Params    struct {
			RequestID         string `json:"requestId"`
			DataLength        int64  `json:"dataLength"`
			EncodedDataLength int64  `json:"encodedDataLength"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &e) != nil {
		s.obs.OnDebugDrop(DebugDropMalformed)
		return
	}
	if e.SessionID != s.session || e.Params.RequestID == "" {
		return
	}
	if req, ok := s.pending[e.Params.RequestID]; ok {
		if e.Params.DataLength > 0 {
			req.uncompressedBytes += e.Params.DataLength
		}
		if e.Params.EncodedDataLength > 0 {
			req.encodedBytes += e.Params.EncodedDataLength
		}
	}
}

func (s *DebugStream) handleServedFromCacheLocked(data []byte) {
	var e struct {
		SessionID string `json:"sessionId"`
		Params    struct {
			RequestID string `json:"requestId"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &e) != nil {
		s.obs.OnDebugDrop(DebugDropMalformed)
		return
	}
	if e.SessionID != s.session || e.Params.RequestID == "" {
		return
	}
	if req, ok := s.pending[e.Params.RequestID]; ok {
		req.cached = true
		if req.cacheSource == "" {
			req.cacheSource = "memory"
		}
		if s.reqObs != nil {
			s.emitRequestUpdateLocked(req)
		}
	}
}

func (s *DebugStream) emitRequestUpdateLocked(req *debugPendingReq) {
	if s.reqObs == nil {
		return
	}
	allowed := s.isChainAllowed(req.chainURLs)
	ev := DebugRequestEvent{
		Phase:              DebugRequestUpdated,
		HopSeq:             req.hopSeq,
		HopIndex:           req.hopIndex,
		RedirectFromHopSeq: req.redirectFromHopSeq,
		CDPRequestID:       req.id,
		ChainURLs:          slices.Clone(req.chainURLs),
		Method:             req.method,
		URL:                req.url,
		ResponseURL:        req.responseURL,
		ResourceType:       req.resourceType,
		Status:             req.status,
		StatusText:         req.statusText,
		Protocol:           req.protocol,
		MIMEType:           req.mimeType,
		CacheSource:        req.cacheSource,
		Timing:             cloneTiming(req.timing),
		EncodedBytes:       req.encodedBytes,
		UncompressedBytes:  req.uncompressedBytes,
		OriginAllowed:      allowed,
		HasRequestBody:     req.hasPostData,
		At:                 s.now(),
	}
	if allowed {
		reqHdrs, respHdrs := req.headers()
		ev.RequestHeaders = reqHdrs
		ev.ResponseHeaders = respHdrs
		ev.RequestContentType = headerValue(reqHdrs, "content-type")
		ev.ResponseContentType = headerValue(respHdrs, "content-type")
	}
	s.reqObs.OnDebugRequest(ev)
}

// Supplemental headers have no URL. Only merge them for the first use
// of an ID after a non-redirect response has established the actual URL.
// A redirect can deliver the NEXT hop's headers before its start event.
func (req *debugPendingReq) extraReady() bool {
	return req.allowExtra && req.responseURL != "" && req.status >= 200 && (req.status < 300 || req.status >= 400)
}

func (req *debugPendingReq) headers() ([]DebugHeader, []DebugHeader) {
	if !req.extraReady() {
		return req.reqHeaders, req.respHeaders
	}
	resp := req.respHeaders
	if req.extraStatus == req.status {
		resp = mergeHeaders(req.respExtraHeaders, resp)
	}
	return mergeHeaders(req.reqExtraHeaders, req.reqHeaders), resp
}

// Never forget a reused ID and accidentally consider it fresh again. Once
// full, fall back to the URL-bearing events' own headers for new requests.
func (s *DebugStream) firstRequestIDLocked(id string) bool {
	if s.extraDisabled || len(id) > 128 || len(s.startedIDs) >= maxTrackedRequestIDs {
		s.extraDisabled = true
		return false
	}
	if s.startedIDs == nil {
		s.startedIDs = map[string]struct{}{}
	}
	_, seen := s.startedIDs[id]
	s.startedIDs[id] = struct{}{}
	return !seen
}

func (s *DebugStream) extractPostDataLocked(req *debugPendingReq, postData string, entries []postDataEntry) ([]byte, DebugBodyUnavailableReason, string, bool) {
	if !req.hasPostData && postData == "" && len(entries) == 0 {
		return nil, BodyUnavailableNone, "", false
	}
	req.hasPostData = true
	if !s.isChainAllowed(req.chainURLs) {
		return nil, BodyUnavailableDisallowed, "hop origin is not in trusted debugging origins", false
	}
	if !s.captureBodies {
		return nil, BodyUnavailableDisallowed, "metadata-only profile policy", false
	}
	reqHdrs := req.reqHeaders
	ct := headerValue(reqHdrs, "content-type")
	if cl, ok := parseContentLength(reqHdrs); ok && cl > int64(s.maxBodyBytes) {
		return nil, BodyUnavailableOversized, "request body exceeded capture size limit", false
	}
	if ct != "" {
		if _, ok := isInspectableContentType(ct, ""); !ok {
			return nil, BodyUnavailableBinary, "request content type is binary or unsupported", false
		}
	}
	if postData != "" {
		if len(postData) > s.maxBodyBytes {
			return nil, BodyUnavailableOversized, "request body exceeded capture size limit", false
		}
		if strings.IndexByte(postData, 0) >= 0 || !utf8.ValidString(postData) {
			return nil, BodyUnavailableBinary, "request body contains binary data", false
		}
		return []byte(postData), BodyUnavailableNone, "", false
	}
	if len(entries) > 0 {
		total := 0
		for _, ent := range entries {
			total += base64.StdEncoding.DecodedLen(len(ent.Bytes))
			if total > s.maxBodyBytes {
				return nil, BodyUnavailableOversized, "request body exceeded capture size limit", false
			}
		}
		var buf bytes.Buffer
		for _, ent := range entries {
			if ent.Bytes == "" {
				continue
			}
			dec, err := base64.StdEncoding.DecodeString(ent.Bytes)
			if err != nil {
				return nil, BodyUnavailableFailed, "request body could not be decoded", false
			}
			if buf.Len()+len(dec) > s.maxBodyBytes {
				return nil, BodyUnavailableOversized, "request body exceeded capture size limit", false
			}
			buf.Write(dec)
		}
		raw := buf.Bytes()
		if bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
			return nil, BodyUnavailableBinary, "request body contains binary data", false
		}
		return raw, BodyUnavailableNone, "", false
	}
	// Body omitted from requestWillBeSent: fetch asynchronously via Network.getRequestPostData.
	return nil, BodyUnavailablePending, "request body capture in progress", true
}

type postDataEntry struct {
	Bytes string `json:"bytes"`
}

func parseHeadersText(raw string) []DebugHeader {
	if raw == "" {
		return nil
	}
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(raw, "\n")
	out := make([]DebugHeader, 0, min(len(lines), maxDebugHeaders))
	for i, line := range lines {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		if i == 0 && strings.HasPrefix(strings.ToUpper(line), "HTTP/") {
			continue
		}
		if (line[0] == ' ' || line[0] == '\t') && len(out) > 0 {
			out[len(out)-1].Value += "\r\n" + line
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		if len(out) >= maxDebugHeaders {
			break
		}
		name := strings.TrimRight(line[:colon], " \t")
		val := strings.Trim(line[colon+1:], " \t")
		if name != "" {
			out = append(out, DebugHeader{Name: name, Value: val})
		}
	}
	return out
}

func parseHeaderMap(m map[string]string, splitNewlines bool) []DebugHeader {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		// Skip HTTP/2 pseudo-headers (:authority, :method, :path, :scheme, :status);
		// those are captured as structured fields and are not valid RFC 9110 header names.
		if k == "" || strings.HasPrefix(k, ":") {
			continue
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]DebugHeader, 0, min(len(keys), maxDebugHeaders))
	for _, k := range keys {
		if len(out) >= maxDebugHeaders {
			break
		}
		val := m[k]
		if splitNewlines && strings.ContainsRune(val, '\n') && !strings.ContainsRune(val, '\r') && !hasFoldedHeaderLine(val) {
			for part := range strings.SplitSeq(val, "\n") {
				if len(out) >= maxDebugHeaders {
					break
				}
				out = append(out, DebugHeader{Name: k, Value: part})
			}
			continue
		}
		out = append(out, DebugHeader{Name: k, Value: val})
	}
	return out
}

// hasFoldedHeaderLine detects multiline values that look like folded/injected
// HTTP headers (e.g. "line1\nCookie: sid=...") so they stay intact and fail
// closed inside debugsanitize instead of being split as duplicate headers.
func hasFoldedHeaderLine(val string) bool {
	lines := strings.Split(val, "\n")
	for _, line := range lines[1:] {
		if line == "" {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			return true
		}
		if colon := strings.IndexByte(line, ':'); colon > 0 && colon < 48 {
			name := strings.ToLower(strings.TrimSpace(line[:colon]))
			switch name {
			case "authorization", "proxy-authorization", "cookie", "set-cookie",
				"x-api-key", "x-auth-token", "x-csrf-token", "x-xsrf-token":
				return true
			}
		}
	}
	return false
}

func mergeHeaders(extra, base []DebugHeader) []DebugHeader {
	if len(extra) == 0 {
		return slices.Clone(base)
	}
	if len(base) == 0 {
		return slices.Clone(extra)
	}
	seen := make(map[string]bool, len(extra))
	out := make([]DebugHeader, 0, min(len(extra)+len(base), maxDebugHeaders))
	for _, h := range extra {
		if len(out) >= maxDebugHeaders {
			return out
		}
		seen[strings.ToLower(h.Name)] = true
		out = append(out, h)
	}
	for _, h := range base {
		if len(out) >= maxDebugHeaders {
			break
		}
		if !seen[strings.ToLower(h.Name)] {
			out = append(out, h)
		}
	}
	return out
}

func headerValue(hdrs []DebugHeader, lowerName string) string {
	for _, h := range hdrs {
		if strings.EqualFold(h.Name, lowerName) {
			return h.Value
		}
	}
	return ""
}

func parseContentLength(hdrs []DebugHeader) (int64, bool) {
	raw := strings.TrimSpace(headerValue(hdrs, "content-length"))
	if raw == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func isInspectableContentType(contentType, mimeType string) (string, bool) {
	raw := strings.TrimSpace(contentType)
	if raw == "" {
		raw = strings.TrimSpace(mimeType)
	}
	if raw == "" {
		return "", false
	}
	mediaType, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return "", false
	}
	switch {
	case mediaType == "application/json" || mediaType == "text/json" ||
		(strings.HasPrefix(mediaType, "application/") && strings.HasSuffix(mediaType, "+json")):
		return mediaType, true
	case mediaType == "application/x-www-form-urlencoded" || mediaType == "multipart/form-data":
		return mediaType, true
	case mediaType == "text/plain":
		return mediaType, true
	default:
		return mediaType, false
	}
}

func cloneTiming(t *DebugResourceTiming) *DebugResourceTiming {
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}

func appendUniqueChainURL(chain []string, raw string) []string {
	if raw == "" {
		return chain
	}
	if len(chain) > 0 && chain[len(chain)-1] == raw {
		return chain
	}
	// A chain beyond Chromium's normal redirect limit cannot grow the
	// pending request forever. Keep it permanently ineligible for details.
	if len(chain) >= 64 {
		return []string{""}
	}
	return append(chain, raw)
}

func cleanEncodedLength(v float64) int64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0
	}
	if v > float64(1<<40) {
		return 1 << 40
	}
	return int64(math.Round(v))
}

// A skipped start can reuse an ID or move it across an origin boundary.
// Invalidate even in-flight RPCs before another event or reply can use it.
// Only inspect a small header prefix. If the ID is unavailable, no earlier
// association can safely authorize a later payload.
func (s *DebugStream) discardAssociationLocked(method string, data []byte) {
	switch method {
	case "Network.requestWillBeSent", "Network.responseReceived",
		"Network.webSocketCreated", "Network.webSocketWillSendHandshakeRequest",
		"Network.webSocketHandshakeResponseReceived", "Network.webSocketFrameError", "Network.webSocketClosed":
	default:
		return
	}
	if id := droppedRequestID(data[:min(len(data), s.maxWireBytes, 512)]); id != "" {
		s.forgetRequestIDLocked(id)
		return
	}
	clear(s.bodyHops)
	clear(s.pending)
	s.pendingCount.Store(0)
	s.pendingOrder = nil
	clear(s.sockets)
	clear(s.orphanReqExtra)
	s.orphanOrder = nil
	s.extraDisabled = true
}

func (s *DebugStream) forgetRequestIDLocked(id string) {
	s.invalidateHopLocked(id)
	s.deletePendingLocked(id)
	removeOrderedID(s.orphanReqExtra, &s.orphanOrder, id)
	s.firstRequestIDLocked(id)
}

// Chromium normally writes requestId first in params. Never walk headers,
// bodies or other nested fields looking for it.
func droppedRequestID(prefix []byte) string {
	d := json.NewDecoder(bytes.NewReader(prefix))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return ""
	}
	for d.More() {
		k, err := d.Token()
		if err != nil {
			return ""
		}
		v, err := d.Token()
		if err != nil {
			return ""
		}
		switch k {
		case "method", "sessionId":
			if _, ok := v.(string); !ok {
				return ""
			}
		case "params":
			if v != json.Delim('{') {
				return ""
			}
			if key, err := d.Token(); err != nil || key != "requestId" {
				return ""
			}
			var id string
			if d.Decode(&id) != nil {
				return ""
			}
			return id
		default:
			return ""
		}
	}
	return ""
}
