package pagetools

import (
	"fmt"
	"strings"

	"github.com/Oni-giri/browser-pier/internal/cdp"
	"github.com/Oni-giri/browser-pier/internal/debugsanitize"
)

const (
	streamEventLimit   = 32
	streamTextBudget   = 8 << 10
	streamMessageLimit = 4096
	streamPreviewLimit = 512
)

type streamEntry struct {
	seq, offset int64
	kind        string
	size        int
	name, text  string
	unavailable cdp.DebugBodyUnavailableReason
}

// The array is charged when the hop starts. Even at the global memory limit
// lifecycle transitions and loss counters can still be recorded.
type requestStream struct {
	entries                   [streamEventLimit]streamEntry
	count, textBytes          int
	seq, sent, received, lost int64
	state                     string
}

func (s *requestStream) size() int {
	if s == nil {
		return 0
	}
	// Include array capacity (four strings and three integers per slot).
	return 128 + 96*streamEventLimit + s.textBytes
}

func (s *requestStream) append(e streamEntry, spare int) {
	s.seq++
	e.seq = s.seq
	n := len(e.name) + len(e.text)
	budget := min(streamTextBudget, s.textBytes+max(0, spare))
	for s.count > 0 && (s.count == streamEventLimit || s.textBytes+n > budget) {
		s.textBytes -= len(s.entries[0].text) + len(s.entries[0].name)
		s.count--
		copy(s.entries[:], s.entries[1:s.count+1])
		s.entries[s.count] = streamEntry{}
		s.lost++
	}
	if n > budget {
		e.name, e.text, e.unavailable = "", "", cdp.BodyUnavailableEvicted
		n = 0
	}
	s.entries[s.count] = e
	s.count++
	s.textBytes += n
}

func (r *debugRequestRecord) initStream() {
	if r.ResourceType == "websocket" || r.ResourceType == "eventsource" {
		r.stream = &requestStream{state: "connecting"}
		if r.ResourceType == "websocket" {
			// CDP already mapped the scheme to an HTTP origin for policy and
			// URL sanitization. Restore the original protocol for display.
			r.MetaURL = strings.Replace(r.MetaURL, "http", "ws", 1)
			r.DisplayURL = r.MetaURL
		}
	}
}

func (r *debugRequestRecord) updateEventSource(ev cdp.DebugRequestEvent, offset int64) {
	if r.ResourceType != "eventsource" {
		return
	}
	if r.stream == nil {
		// Chromium can first classify the resource at response time.
		r.initStream()
	}
	s := r.stream
	if !r.OriginAllowed {
		for i := range s.entries[:s.count] {
			s.entries[i].name, s.entries[i].text = "", ""
		}
		s.textBytes = 0
	}
	switch ev.Phase {
	case cdp.DebugRequestUpdated:
		if s.state == "connecting" && ev.Status == 200 && ev.ResponseURL != "" {
			s.state = "open"
			s.append(streamEntry{kind: "open", offset: offset}, 0)
		}
	case cdp.DebugRequestCompleted, cdp.DebugRequestFailed, cdp.DebugRequestRedirect:
		s.state = "closed"
		if ev.Phase == cdp.DebugRequestFailed && !ev.Canceled {
			s.state = "error"
			s.append(streamEntry{kind: "error", offset: offset}, 0)
		}
		s.append(streamEntry{kind: "close", offset: offset}, 0)
	}
}

// Handle lifecycle events even when the page exhausts its token bucket.
// Sanitize outside the store lock, then verify the exact same hop survived.
func (o *debugStreamObserver) OnDebugStreamData(ev cdp.DebugStreamEvent, text string) {
	ds := o.ds
	ds.mu.Lock()
	rec := ds.records[o.key]
	if rec == nil || rec.epoch != o.epoch || rec.state != debugActive || !ds.now().Before(rec.expiresAt) {
		ds.mu.Unlock()
		return
	}
	r := rec.reqByHop[ev.HopSeq]
	if r == nil || r.stream == nil {
		ds.mu.Unlock()
		return
	}
	s := r.stream
	e := streamEntry{offset: max(0, ev.At.Sub(rec.startedAt).Milliseconds()), size: ev.PayloadLen}
	switch ev.Kind {
	case cdp.DebugStreamWebSocketHandshakeResp:
		s.state, e.kind, r.Status = "open", "open", ev.Status
	case cdp.DebugStreamWebSocketFrameError:
		s.state, e.kind, r.State = "error", "error", "failed"
		if ev.Status > 0 {
			r.Status = ev.Status
		}
	case cdp.DebugStreamWebSocketClosed:
		s.state, e.kind = "closed", "close"
		if r.State != "failed" {
			r.State = "completed"
		}
	case cdp.DebugStreamWebSocketFrameSent:
		s.sent++
		e.kind = "sent"
	case cdp.DebugStreamWebSocketFrameRecv, cdp.DebugStreamEventSourceMessage:
		s.received++
		e.kind = "received"
	default:
		ds.mu.Unlock()
		return
	}
	if r.ResourceType == "websocket" {
		r.DurationMS = max(0, e.offset-r.OffsetMS)
	}
	if e.kind == "sent" || e.kind == "received" {
		if !ds.allowRateLocked(rec, ds.now()) {
			s.lost++
			s.seq++
			rec.drops.Backpressure++
			ds.mu.Unlock()
			return
		}
		switch {
		case !r.OriginAllowed:
			e.unavailable = cdp.BodyUnavailableDisallowed
		case ev.Kind != cdp.DebugStreamEventSourceMessage && ev.Opcode != 1:
			e.unavailable = cdp.BodyUnavailableBinary
		case s.state != "open" || len(text) != ev.PayloadLen:
			e.unavailable = cdp.BodyUnavailableFailed
		case len(text) > streamMessageLimit:
			e.unavailable = cdp.BodyUnavailableOversized
		default:
			profile := rec.profile
			ds.mu.Unlock()
			e.sanitize(text, ev.EventName, ds.scrubFunc(profile))
			ds.mu.Lock()
			if ds.records[o.key] != rec || rec.state != debugActive || rec.reqByHop[ev.HopSeq] != r || !r.OriginAllowed {
				ds.mu.Unlock()
				return
			}
		}
	}
	before := s.textBytes
	s.append(e, min(ds.cfg.MaxRequestBytes-rec.reqBytes, ds.cfg.GlobalRequestBytes-ds.totalReqBytes))
	rec.reqBytes += s.textBytes - before
	ds.totalReqBytes += s.textBytes - before
	ds.mu.Unlock()
}

func (e *streamEntry) sanitize(raw, name string, scrub func(string) string) {
	cfg := debugsanitize.Config{Scrub: scrub, MaxInputBytes: streamMessageLimit, MaxOutputBytes: streamPreviewLimit}
	trim := strings.TrimSpace(raw)
	var err error
	if strings.HasPrefix(trim, "{") || strings.HasPrefix(trim, "[") || strings.HasPrefix(trim, `"`) {
		var safe []byte
		safe, err = debugsanitize.SanitizeJSON([]byte(raw), cfg)
		e.text = string(safe)
	} else {
		e.text, err = debugsanitize.SanitizeText(raw, cfg)
	}
	if err != nil {
		e.text = ""
		e.unavailable = mapSanitizeError(err)
	}
	if name != "" {
		cfg.MaxOutputBytes = 64
		e.name, _ = debugsanitize.SanitizeText(name, cfg)
	}
}

func (s *requestStream) summary() string {
	return fmt.Sprintf("stream=%s sent=%d received=%d lost=%d", s.state, s.sent, s.received, s.lost)
}

func (s *requestStream) render(b *strings.Builder, allowed bool, scrub func(string) string) {
	b.WriteString(s.summary() + "\n")
	lines := make([]string, 0, s.count)
	space := 8000
	// Keep the newest complete entries, including the disconnect.
	for i := s.count - 1; i >= 0; i-- {
		e := s.entries[i]
		line := fmt.Sprintf("  #%d +%dms %s", e.seq, e.offset, e.kind)
		if e.kind == "sent" || e.kind == "received" {
			line += fmt.Sprintf(" %dB", e.size)
			switch {
			case !allowed:
				line += " (disallowed)"
			case e.unavailable != "":
				line += " (" + string(e.unavailable) + ")"
			default:
				if e.name != "" {
					line += " event=" + scrub(e.name)
				}
				line += " " + scrub(e.text)
			}
		}
		space -= len(line) + 1
		if space < 0 {
			fmt.Fprintf(b, "  %d earlier entries omitted from report\n", i+1)
			break
		}
		lines = append(lines, line)
	}
	for i := len(lines) - 1; i >= 0; i-- {
		b.WriteString(lines[i] + "\n")
	}
}
