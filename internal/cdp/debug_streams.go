package cdp

import (
	"encoding/json"
	"net/url"
	"strings"
	"unicode/utf8"
)

// DebugStreamDataObserver is the request recorder's optional stream extension.
// Text is ephemeral. Only opcode 1 or SSE data from an approved, established
// stream reaches this callback. The separate metadata hook never sees it.
type DebugStreamDataObserver interface {
	OnDebugStreamData(ev DebugStreamEvent, text string)
}

type debugSocket struct {
	hop                       uint64
	allowed, opened, rejected bool
}

// Apply the HTTP origin policy to the actual WebSocket destination. Never
// inspect handshake queries, fragments, credentials, headers or redirects.
func socketHTTPURL(raw string) string {
	if len(raw) > 8192 || strings.ContainsAny(raw, "\\#") {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return ""
	}
	switch u.Scheme {
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	default:
		return ""
	}
	u.RawQuery, u.ForceQuery = "", false
	return u.String()
}

func (s *DebugStream) handleStreamEventLocked(method string, data []byte) {
	var wire struct {
		SessionID string
		Params    struct {
			RequestID, URL, EventName string
			Data                      *string
			Timestamp                 float64
			Response                  struct {
				Status, Opcode int
				PayloadData    *string
			}
		}
	}
	if !utf8.Valid(data) || json.Unmarshal(data, &wire) != nil {
		s.discardAssociationLocked(method, nil)
		s.obs.OnDebugDrop(DebugDropMalformed)
		return
	}
	if wire.SessionID != s.session {
		return
	}
	p := wire.Params
	id := p.RequestID
	if id == "" || len(id) > 128 {
		s.discardAssociationLocked(method, nil)
		s.obs.OnDebugDrop(DebugDropMalformed)
		return
	}
	ev := DebugStreamEvent{Method: method, RequestID: id, At: s.now(), Timestamp: p.Timestamp}
	var text string
	switch method {
	case "Network.eventSourceMessageReceived":
		if p.Data == nil {
			s.obs.OnDebugDrop(DebugDropMalformed)
			return
		}
		ev.Kind, ev.PayloadLen = DebugStreamEventSourceMessage, len(*p.Data)
		if req := s.pending[id]; req != nil && strings.EqualFold(req.resourceType, "EventSource") {
			ev.HopSeq = req.hopSeq
			if s.captureBodies && req.status == 200 && req.responseURL != "" && s.isChainAllowed(req.chainURLs) {
				text, ev.EventName = *p.Data, p.EventName
			}
		}
	case "Network.webSocketCreated":
		if s.sockets == nil {
			s.sockets = make(map[string]debugSocket)
		}
		s.forgetRequestIDLocked(id)
		if len(s.sockets) >= s.maxPending {
			s.obs.OnDebugDrop(DebugDropPendingOverflow)
			return
		}
		ev.Kind, ev.HopSeq = DebugStreamWebSocketCreated, s.nextHopSeqLocked()
		httpURL := socketHTTPURL(p.URL)
		ev.URL = strings.Replace(httpURL, "http", "ws", 1)
		chain := []string{httpURL}
		allowed := httpURL != "" && s.isChainAllowed(chain)
		s.sockets[id] = debugSocket{hop: ev.HopSeq, allowed: allowed}
		if s.reqObs != nil {
			s.reqObs.OnDebugRequest(DebugRequestEvent{
				Phase: DebugRequestStarted, HopSeq: ev.HopSeq, CDPRequestID: id,
				Method: "GET", ResourceType: "WebSocket", URL: httpURL, ChainURLs: chain,
				OriginAllowed: allowed, At: ev.At,
			})
		}
	default:
		socket, found := s.sockets[id]
		ev.HopSeq = socket.hop
		switch method {
		case "Network.webSocketWillSendHandshakeRequest":
			ev.Kind = DebugStreamWebSocketHandshakeReq
		case "Network.webSocketHandshakeResponseReceived":
			ev.Kind, ev.Status = DebugStreamWebSocketHandshakeResp, p.Response.Status
			if found {
				// A second handshake or a redirect has no verifiable destination.
				// Chromium reports 200 for HTTP/2 extended CONNECT (RFC 8441).
				success := ev.Status == 101 || ev.Status == 200
				socket.rejected = socket.rejected || socket.opened || !success
				socket.opened = !socket.rejected
				s.sockets[id] = socket
				if socket.rejected {
					ev.Kind = DebugStreamWebSocketFrameError
				}
			}
		case "Network.webSocketFrameSent", "Network.webSocketFrameReceived":
			if p.Response.PayloadData == nil {
				s.obs.OnDebugDrop(DebugDropMalformed)
				return
			}
			ev.Kind = DebugStreamWebSocketFrameSent
			if method == "Network.webSocketFrameReceived" {
				ev.Kind = DebugStreamWebSocketFrameRecv
			}
			ev.Opcode, ev.PayloadLen = p.Response.Opcode, len(*p.Response.PayloadData)
			if ev.Opcode == 1 && socket.opened && socket.allowed && s.captureBodies {
				text = *p.Response.PayloadData
			}
		case "Network.webSocketFrameError":
			ev.Kind = DebugStreamWebSocketFrameError
			if found {
				socket.rejected, socket.opened = true, false
				s.sockets[id] = socket
			}
		case "Network.webSocketClosed":
			ev.Kind = DebugStreamWebSocketClosed
			delete(s.sockets, id)
		}
	}
	if ob, ok := s.reqObs.(DebugStreamDataObserver); ok && ev.HopSeq != 0 {
		ob.OnDebugStreamData(ev, text)
	}
	s.streamHook.OnStreamEvent(ev)
}
