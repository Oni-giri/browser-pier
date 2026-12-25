package cdp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strings"
)

const (
	maxConsoleWireBytes    = 64 << 10
	maxConsoleMessageBytes = 4 << 10
	maxConsoleURLBytes     = 2 << 10
	maxConsoleTotalBytes   = 128 << 10
	maxConsoleEvents       = 250
	maxConsoleFrames       = 3
	maxConsoleArgs         = 16
	maxConsoleStackDepth   = 4
)

// WithConsole authorizes only ConsoleSummary on a short-lived diagnostic
// connection. Call still rejects every domain enable, even on this list.
func WithConsole(base *AllowList) *AllowList {
	a := *base
	a.console = true
	return &a
}

// ConsoleFrame is one structured source location in one-based generated
// file coordinates (zero means unavailable). Function is populated only during
// capture-mode debugging sessions.
type ConsoleFrame struct {
	Function string
	URL      string
	Line     int
	Column   int
}

// ConsoleEvent is one bounded raw console warning/error, exception, or
// unhandled promise rejection replayed during ConsoleSummary.
type ConsoleEvent struct {
	Timestamp float64
	Kind      string
	Message   string
	Frames    []ConsoleFrame
}

type ConsoleCounts struct {
	Warnings, Errors, Exceptions, Rejections int
	Partial                                  bool
	Events                                   []ConsoleEvent
}

type consoleReader struct {
	session    string
	since      float64
	counts     ConsoleCounts
	eventBytes int
}

type consoleRemoteObject struct {
	Type                string          `json:"type"`
	Subtype             string          `json:"subtype"`
	Value               json.RawMessage `json:"value"`
	UnserializableValue string          `json:"unserializableValue"`
	Description         string          `json:"description"`
}

type consoleCallFrame struct {
	URL          string `json:"url"`
	LineNumber   *int   `json:"lineNumber"`
	ColumnNumber *int   `json:"columnNumber"`
}

type consoleStackTrace struct {
	CallFrames []consoleCallFrame `json:"callFrames"`
	Parent     json.RawMessage    `json:"parent"`
}

type consoleExceptionDetails struct {
	Text         string               `json:"text"`
	URL          string               `json:"url"`
	LineNumber   *int                 `json:"lineNumber"`
	ColumnNumber *int                 `json:"columnNumber"`
	StackTrace   *consoleStackTrace   `json:"stackTrace"`
	Exception    *consoleRemoteObject `json:"exception"`
}

// Decode bounded raw warning/error text, exception/rejection messages, and
// up to three structured source frames. Decode no object previews, object
// handles, function bodies, or raw stack traces, and skip oversize values
// instead of truncating them.
func (r *consoleReader) record(method string, data []byte) {
	if len(data) > maxConsoleWireBytes {
		r.counts.Partial = true
		return
	}
	var e struct {
		SessionID string `json:"sessionId"`
		Params    struct {
			Timestamp        float64                 `json:"timestamp"`
			Type             string                  `json:"type"`
			Args             []consoleRemoteObject   `json:"args"`
			StackTrace       *consoleStackTrace      `json:"stackTrace"`
			ExceptionDetails consoleExceptionDetails `json:"exceptionDetails"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &e) != nil {
		r.counts.Partial = true
		return
	}
	if e.SessionID != r.session || e.Params.Timestamp <= r.since {
		return
	}
	switch method {
	case "Runtime.exceptionThrown":
		kind := "exception"
		if strings.HasPrefix(e.Params.ExceptionDetails.Text, "Uncaught (in promise)") {
			r.counts.Rejections++
			kind = "rejection"
		} else {
			r.counts.Exceptions++
		}
		msg, oversize := exceptionMessage(e.Params.ExceptionDetails)
		if oversize {
			r.counts.Partial = true
			return
		}
		frames, skipped := extractFrames(
			e.Params.ExceptionDetails.StackTrace,
			e.Params.ExceptionDetails.URL,
			e.Params.ExceptionDetails.LineNumber,
			e.Params.ExceptionDetails.ColumnNumber,
		)
		if skipped {
			r.counts.Partial = true
		}
		r.appendEvent(ConsoleEvent{
			Timestamp: e.Params.Timestamp,
			Kind:      kind,
			Message:   msg,
			Frames:    frames,
		})
	case "Runtime.consoleAPICalled":
		var kind string
		switch e.Params.Type {
		case "warning":
			r.counts.Warnings++
			kind = "warning"
		case "error", "assert":
			r.counts.Errors++
			kind = "error"
		default:
			return
		}
		msg, oversize := consoleArgsMessage(e.Params.Args)
		if oversize {
			r.counts.Partial = true
			return
		}
		frames, skipped := extractFrames(e.Params.StackTrace, "", nil, nil)
		if skipped {
			r.counts.Partial = true
		}
		r.appendEvent(ConsoleEvent{
			Timestamp: e.Params.Timestamp,
			Kind:      kind,
			Message:   msg,
			Frames:    frames,
		})
	}
}

func (r *consoleReader) appendEvent(ev ConsoleEvent) {
	sz := eventBytes(ev)
	if sz > maxConsoleTotalBytes {
		r.counts.Partial = true
		return
	}
	for len(r.counts.Events) >= maxConsoleEvents || (len(r.counts.Events) > 0 && r.eventBytes+sz > maxConsoleTotalBytes) {
		r.dropOldest()
	}
	r.counts.Events = append(r.counts.Events, ev)
	r.eventBytes += sz
}

func (r *consoleReader) dropOldest() {
	r.eventBytes -= eventBytes(r.counts.Events[0])
	copy(r.counts.Events, r.counts.Events[1:])
	r.counts.Events[len(r.counts.Events)-1] = ConsoleEvent{}
	r.counts.Events = r.counts.Events[:len(r.counts.Events)-1]
	r.counts.Partial = true
}

func eventBytes(ev ConsoleEvent) int {
	n := len(ev.Kind) + len(ev.Message)
	for _, f := range ev.Frames {
		n += len(f.URL)
	}
	return n
}

func consoleArgsMessage(args []consoleRemoteObject) (string, bool) {
	if len(args) == 0 {
		return "", false
	}
	if len(args) > maxConsoleArgs {
		return "", true
	}
	var b strings.Builder
	for _, arg := range args {
		part, ok := remoteObjectText(arg)
		if !ok || part == "" {
			continue
		}
		sep := 0
		if b.Len() > 0 {
			sep = 1
		}
		if b.Len()+sep+len(part) > maxConsoleMessageBytes {
			return "", true
		}
		if sep == 1 {
			b.WriteByte(' ')
		}
		b.WriteString(part)
	}
	return b.String(), false
}

func exceptionMessage(ed consoleExceptionDetails) (string, bool) {
	var msg string
	if ed.Exception != nil {
		if ed.Exception.Type == "object" && ed.Exception.Subtype == "error" {
			msg = firstLine(ed.Exception.Description)
		} else if text, ok := remoteObjectText(*ed.Exception); ok {
			msg = text
		}
	}
	if msg == "" {
		msg = firstLine(ed.Text)
	}
	if msg == "" && ed.Exception != nil && ed.Exception.Type == "object" && ed.Exception.Subtype == "error" {
		msg = "[error]"
	}
	if len(msg) > maxConsoleMessageBytes {
		return "", true
	}
	return msg, false
}

func remoteObjectText(o consoleRemoteObject) (string, bool) {
	switch o.Type {
	case "string":
		v := bytes.TrimSpace(o.Value)
		if len(v) == 0 || v[0] != '"' {
			return "", false
		}
		var s string
		if json.Unmarshal(v, &s) != nil {
			return "", false
		}
		return s, true
	case "number":
		if o.UnserializableValue != "" {
			switch o.UnserializableValue {
			case "NaN", "Infinity", "-Infinity", "-0":
				return o.UnserializableValue, true
			}
			return "", false
		}
		return rawJSONNumber(o.Value)
	case "boolean":
		switch string(bytes.TrimSpace(o.Value)) {
		case "true":
			return "true", true
		case "false":
			return "false", true
		default:
			return "", false
		}
	case "bigint":
		if isBigIntLiteral(o.UnserializableValue) {
			return o.UnserializableValue, true
		}
		return "[bigint]", true
	case "undefined":
		return "undefined", true
	case "object":
		switch o.Subtype {
		case "null":
			return "null", true
		case "error":
			if line := firstLine(o.Description); line != "" {
				return line, true
			}
			return "[error]", true
		default:
			return "[object]", true
		}
	case "function":
		return "[function]", true
	case "symbol":
		return "[symbol]", true
	default:
		return "", false
	}
}

func firstLine(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		return s[:i]
	}
	return s
}

func rawJSONNumber(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || len(raw) > 64 {
		return "", false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return "", false
	}
	n, ok := tok.(json.Number)
	if !ok {
		return "", false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", false
	}
	return n.String(), true
}

func isBigIntLiteral(s string) bool {
	if len(s) < 2 || len(s) > 64 || s[len(s)-1] != 'n' {
		return false
	}
	digits := s[:len(s)-1]
	if digits[0] == '-' {
		digits = digits[1:]
	}
	if len(digits) == 0 {
		return false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	return true
}

func extractFrames(stack *consoleStackTrace, fallbackURL string, fallbackLine, fallbackCol *int) ([]ConsoleFrame, bool) {
	var frames []ConsoleFrame
	var skipped bool
	if stack != nil {
		cur := stack
		for depth := 0; cur != nil && depth < maxConsoleStackDepth && len(frames) < maxConsoleFrames; depth++ {
			for _, cf := range cur.CallFrames {
				if len(frames) >= maxConsoleFrames {
					break
				}
				f, ok, oversize := makeFrame(cf.URL, cf.LineNumber, cf.ColumnNumber)
				if oversize {
					skipped = true
					continue
				}
				if ok {
					frames = append(frames, f)
				}
			}
			if len(frames) >= maxConsoleFrames || len(cur.Parent) == 0 || string(bytes.TrimSpace(cur.Parent)) == "null" {
				break
			}
			var next consoleStackTrace
			if json.Unmarshal(cur.Parent, &next) != nil {
				break
			}
			cur = &next
		}
	}
	if len(frames) == 0 && !skipped && (fallbackURL != "" || fallbackLine != nil || fallbackCol != nil) {
		f, ok, oversize := makeFrame(fallbackURL, fallbackLine, fallbackCol)
		if oversize {
			skipped = true
		} else if ok {
			frames = append(frames, f)
		}
	}
	return frames, skipped
}

func makeFrame(rawURL string, line, col *int) (ConsoleFrame, bool, bool) {
	if len(rawURL) > maxConsoleURLBytes {
		return ConsoleFrame{}, false, true
	}
	var l, c int
	if line != nil && *line >= 0 && *line < math.MaxInt {
		l = *line + 1
	}
	if col != nil && *col >= 0 && *col < math.MaxInt {
		c = *col + 1
	}
	if rawURL == "" && l == 0 && c == 0 {
		return ConsoleFrame{}, false, false
	}
	return ConsoleFrame{URL: rawURL, Line: l, Column: c}, true, false
}

// ConsoleSummary samples Chrome's retained events during Runtime.enable.
// The caller closes this connection at the end of the read.
func (t *Target) ConsoleSummary(ctx context.Context, since float64) (ConsoleCounts, error) {
	c := t.c
	c.mu.Lock()
	if !c.allow.console || t.SessionID == "" || c.console != nil {
		c.mu.Unlock()
		return ConsoleCounts{}, errors.New("console diagnostics unavailable")
	}
	r := &consoleReader{session: t.SessionID, since: since}
	c.console = r
	c.mu.Unlock()
	err := c.send(ctx, t.SessionID, "Runtime.enable", []byte("{}"), nil)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.console = nil
	if err != nil {
		return ConsoleCounts{}, err
	}
	return r.counts, nil
}
