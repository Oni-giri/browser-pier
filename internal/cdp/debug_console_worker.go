package cdp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// Capture-mode console bounds (strictly bounded in depth, count, and memory).
	maxCaptureConsoleFrames   = 10
	maxCaptureAsyncStackDepth = 8
	maxCaptureConsoleArgs     = 16
	maxCapturePreviewDepth    = 3
	maxCapturePreviewProps    = 12
	maxCapturePreviewEntries  = 12
	maxCapturePreviewNodes    = 48
	maxCaptureScalarBytes     = 4096
	maxCaptureMessageBytes    = 4096
	maxCaptureFuncNameBytes   = 128

	// Worker target bounds for one managed debugging stream.
	maxDebugWorkers          = 16
	defaultSWPollInterval    = 250 * time.Millisecond
	workerStepTimeout        = 1 * time.Second
	maxWorkerPendingDetaches = 32

	// Sane Unix-millisecond epoch window for CDP Runtime.Timestamp conversion
	// (2000-01-01T00:00:00Z .. 2100-01-01T00:00:00Z). Guards against int64
	// nanosecond overflow, seconds-vs-ms confusion, and synthetic small values.
	minValidEpochMS = 946684800000.0
	maxValidEpochMS = 4102444800000.0
)

// Target-scoped auto-attach parameters for dedicated workers ONLY on the
// single recorded page session. waitForDebuggerOnStart is always false (we
// never pause workers or send Runtime.runIfWaitingForDebugger), flatten is
// always true, and the filter excludes every non-worker target type.
var (
	workerAutoAttachEnableParams  = []byte(`{"autoAttach":true,"waitForDebuggerOnStart":false,"flatten":true,"filter":[{"type":"worker","exclude":false},{"exclude":true}]}`)
	workerAutoAttachDisableParams = []byte(`{"autoAttach":false,"waitForDebuggerOnStart":false,"flatten":true}`)
)

// ConsolePreviewProperty is one bounded property from a CDP ObjectPreview.
// Accessors (getters/setters) keep Type == "accessor" and are never evaluated.
type ConsolePreviewProperty struct {
	Name    string
	Type    string          // string, number, boolean, undefined, bigint, object, function, symbol, accessor
	Subtype string          // null, array, error, regexp, date, map, set, node, promise, ...
	Value   string          // scalar value text; empty for function, symbol, accessor
	Preview *ConsolePreview // nested ObjectPreview when present within depth/node bounds
}

// ConsolePreviewEntry is one bounded entry from a Map or Set ObjectPreview.
type ConsolePreviewEntry struct {
	Key   *ConsolePreview // nil for Set entries
	Value *ConsolePreview
}

// ConsolePreview is a bounded, handle-free representation of a CDP
// Runtime.ObjectPreview. It never stores objectId or invokes page getters.
type ConsolePreview struct {
	Type        string
	Subtype     string
	Description string
	Overflow    bool
	Truncated   bool
	Properties  []ConsolePreviewProperty
	Entries     []ConsolePreviewEntry
}

// ConsoleArg is one bounded decoded argument from Runtime.consoleAPICalled or
// Runtime.exceptionThrown during a capture session.
type ConsoleArg struct {
	Type      string
	Subtype   string
	Text      string
	Preview   *ConsolePreview
	Truncated bool
}

// ConsoleCoverage reports worker attachment and completeness state for a
// DebugStream so incomplete coverage is always exposed explicitly.
type ConsoleCoverage struct {
	DedicatedWorkersAttached int
	ServiceWorkersAttached   int
	DedicatedWorkersSeen     int
	ServiceWorkersSeen       int
	AutoAttachUnavailable    bool
	WorkerCapReached         bool
	WorkerAttachFailed       int
	ServiceWorkerSyncFailed  int
	OpaqueTopOrigin          bool
	PreviewTruncated         bool
	StackTruncated           bool
	MalformedFrames          int
}

// Incomplete reports whether any worker coverage or console decoding gap
// occurred on this stream.
func (c ConsoleCoverage) Incomplete() bool {
	return c.AutoAttachUnavailable || c.WorkerCapReached || c.WorkerAttachFailed > 0 ||
		c.ServiceWorkerSyncFailed > 0 || c.PreviewTruncated || c.StackTruncated || c.MalformedFrames > 0
}

// --- CDP wire types for capture-mode console decoding (no objectId field) ---

type captureRemoteObject struct {
	Type                string          `json:"type"`
	Subtype             string          `json:"subtype"`
	ClassName           string          `json:"className"`
	Value               json.RawMessage `json:"value"`
	UnserializableValue string          `json:"unserializableValue"`
	Description         string          `json:"description"`
	Preview             json.RawMessage `json:"preview"`
}

type captureCallFrame struct {
	FunctionName string `json:"functionName"`
	URL          string `json:"url"`
	LineNumber   *int   `json:"lineNumber"`
	ColumnNumber *int   `json:"columnNumber"`
}

type captureStackTrace struct {
	CallFrames []captureCallFrame `json:"callFrames"`
	Parent     json.RawMessage    `json:"parent"`
}

type captureExceptionDetails struct {
	Text         string               `json:"text"`
	URL          string               `json:"url"`
	LineNumber   *int                 `json:"lineNumber"`
	ColumnNumber *int                 `json:"columnNumber"`
	StackTrace   *captureStackTrace   `json:"stackTrace"`
	Exception    *captureRemoteObject `json:"exception"`
}

type wireObjectPreview struct {
	Type        string                `json:"type"`
	Subtype     string                `json:"subtype"`
	Description string                `json:"description"`
	Overflow    bool                  `json:"overflow"`
	Properties  []wirePropertyPreview `json:"properties"`
	Entries     []wireEntryPreview    `json:"entries"`
}

type wirePropertyPreview struct {
	Name         string          `json:"name"`
	Type         string          `json:"type"`
	Subtype      string          `json:"subtype"`
	Value        string          `json:"value"`
	ValuePreview json.RawMessage `json:"valuePreview"`
}

type wireEntryPreview struct {
	Key   json.RawMessage `json:"key"`
	Value json.RawMessage `json:"value"`
}

// --- Timestamp conversion ---

// runtimeTimestampToTime converts a CDP Runtime.Timestamp (milliseconds since
// Unix epoch as float64) into a UTC time.Time without float64 precision loss or
// int64 nanosecond overflow. Non-finite, non-positive, or out-of-range values
// return (time.Time{}, false).
func runtimeTimestampToTime(ts float64) (time.Time, bool) {
	if math.IsNaN(ts) || math.IsInf(ts, 0) || ts < minValidEpochMS || ts > maxValidEpochMS {
		return time.Time{}, false
	}
	wholeMS := math.Floor(ts)
	fracNS := math.Round((ts - wholeMS) * 1e6)
	ms := int64(wholeMS)
	ns := int64(fracNS)
	if ns >= 1e6 {
		ms++
		ns -= 1e6
	}
	return time.Unix(ms/1000, (ms%1000)*1e6+ns).UTC(), true
}

func isValidTimestamp(ts float64) bool {
	return !math.IsNaN(ts) && !math.IsInf(ts, 0) && ts > 0
}

// --- Console argument and bounded nested preview decoding ---

func decodeCaptureArgs(rawArgs []captureRemoteObject) (args []ConsoleArg, summary string, truncated bool) {
	if len(rawArgs) == 0 {
		return nil, "", false
	}
	limit := len(rawArgs)
	if limit > maxCaptureConsoleArgs {
		limit = maxCaptureConsoleArgs
		truncated = true
	}
	args = make([]ConsoleArg, 0, limit)
	var b strings.Builder
	for _, raw := range rawArgs[:limit] {
		arg := decodeCaptureRemoteObject(raw, false)
		if arg.Truncated || (arg.Preview != nil && (arg.Preview.Truncated || arg.Preview.Overflow)) {
			truncated = true
		}
		args = append(args, arg)
		part := argFallbackText(arg)
		if part == "" {
			continue
		}
		if b.Len() > 0 {
			if b.Len()+1+len(part) > maxCaptureMessageBytes {
				truncated = true
				continue
			}
			b.WriteByte(' ')
		} else if len(part) > maxCaptureMessageBytes {
			truncated = true
			continue
		}
		b.WriteString(part)
	}
	return args, b.String(), truncated
}

func decodeCaptureException(ed captureExceptionDetails) (args []ConsoleArg, summary string, truncated bool) {
	if ed.Exception != nil {
		arg := decodeCaptureRemoteObject(*ed.Exception, true)
		if arg.Truncated || (arg.Preview != nil && (arg.Preview.Truncated || arg.Preview.Overflow)) {
			truncated = true
		}
		text := argFallbackText(arg)
		if text != "" && text != "undefined" {
			return []ConsoleArg{arg}, text, truncated
		}
	}
	msg := firstLine(ed.Text)
	if msg == "" && ed.Exception != nil && ed.Exception.Type == "object" && ed.Exception.Subtype == "error" {
		msg = "[error]"
	}
	if !utf8.ValidString(msg) {
		return []ConsoleArg{{Type: "string", Text: "[invalid text]", Truncated: true}}, "[invalid text]", true
	}
	if len(msg) > maxCaptureScalarBytes {
		t := fmt.Sprintf("[string truncated; %d bytes]", len(msg))
		return []ConsoleArg{{Type: "string", Text: t, Truncated: true}}, t, true
	}
	if msg == "" {
		return nil, "", truncated
	}
	return []ConsoleArg{{Type: "string", Text: msg}}, msg, truncated
}

func decodeCaptureRemoteObject(o captureRemoteObject, forException bool) ConsoleArg {
	switch o.Type {
	case "string":
		v := bytes.TrimSpace(o.Value)
		if len(v) == 0 || v[0] != '"' {
			return ConsoleArg{Type: "string", Text: "", Truncated: true}
		}
		var s string
		if json.Unmarshal(v, &s) != nil || !utf8.ValidString(s) {
			return ConsoleArg{Type: "string", Text: "[invalid text]", Truncated: true}
		}
		if len(s) > maxCaptureScalarBytes {
			return ConsoleArg{
				Type:      "string",
				Text:      fmt.Sprintf("[string truncated; %d bytes]", len(s)),
				Truncated: true,
			}
		}
		return ConsoleArg{Type: "string", Text: s}

	case "number":
		if o.UnserializableValue != "" {
			switch o.UnserializableValue {
			case "NaN", "Infinity", "-Infinity", "-0":
				return ConsoleArg{Type: "number", Text: o.UnserializableValue}
			}
			return ConsoleArg{Type: "number", Text: "[number]", Truncated: true}
		}
		if n, ok := rawJSONNumber(o.Value); ok {
			return ConsoleArg{Type: "number", Text: n}
		}
		return ConsoleArg{Type: "number", Text: "[number]", Truncated: true}

	case "boolean":
		switch string(bytes.TrimSpace(o.Value)) {
		case "true":
			return ConsoleArg{Type: "boolean", Text: "true"}
		case "false":
			return ConsoleArg{Type: "boolean", Text: "false"}
		default:
			return ConsoleArg{Type: "boolean", Text: "[boolean]", Truncated: true}
		}

	case "bigint":
		if isBigIntLiteral(o.UnserializableValue) {
			return ConsoleArg{Type: "bigint", Text: o.UnserializableValue}
		}
		return ConsoleArg{Type: "bigint", Text: "[bigint]"}

	case "undefined":
		return ConsoleArg{Type: "undefined", Text: "undefined"}

	case "function":
		// Never decode or return function body from Description.
		return ConsoleArg{Type: "function", Text: "[function]"}

	case "symbol":
		// Never decode or return symbol description.
		return ConsoleArg{Type: "symbol", Text: "[symbol]"}

	case "object":
		switch o.Subtype {
		case "null":
			return ConsoleArg{Type: "object", Subtype: "null", Text: "null"}
		case "error":
			line := firstLine(o.Description)
			if !utf8.ValidString(line) {
				return ConsoleArg{Type: "object", Subtype: "error", Text: "[error]", Truncated: true}
			}
			if len(line) > maxCaptureScalarBytes {
				return ConsoleArg{
					Type:      "object",
					Subtype:   "error",
					Text:      fmt.Sprintf("[error truncated; %d bytes]", len(line)),
					Truncated: true,
				}
			}
			if line == "" {
				line = "[error]"
			}
			var prev *ConsolePreview
			var trunc bool
			if len(o.Preview) > 0 && !forException {
				nodes := 0
				prev, trunc = decodeObjectPreview(o.Preview, 1, &nodes, true)
				if prev != nil && len(prev.Properties) == 0 && len(prev.Entries) == 0 {
					prev = nil
				}
			}
			return ConsoleArg{Type: "object", Subtype: "error", Text: line, Preview: prev, Truncated: trunc}
		case "regexp", "date", "node":
			line := firstLine(o.Description)
			if !utf8.ValidString(line) {
				return ConsoleArg{Type: "object", Subtype: o.Subtype, Text: "[" + o.Subtype + "]", Truncated: true}
			}
			if len(line) > maxCaptureScalarBytes {
				return ConsoleArg{Type: "object", Subtype: o.Subtype, Text: "[" + o.Subtype + "]", Truncated: true}
			}
			if line == "" {
				line = "[" + o.Subtype + "]"
			}
			return ConsoleArg{Type: "object", Subtype: o.Subtype, Text: line}
		default:
			var prev *ConsolePreview
			var trunc bool
			if len(o.Preview) > 0 {
				nodes := 0
				prev, trunc = decodeObjectPreview(o.Preview, 1, &nodes, false)
			}
			label := safeObjectLabel(o.Subtype, o.ClassName, o.Description)
			return ConsoleArg{
				Type:      "object",
				Subtype:   o.Subtype,
				Text:      label,
				Preview:   prev,
				Truncated: trunc,
			}
		}

	default:
		return ConsoleArg{Type: "unknown", Text: "[value]", Truncated: true}
	}
}

func safeObjectLabel(subtype, className, desc string) string {
	switch subtype {
	case "array":
		if d := firstLine(desc); d != "" && len(d) <= 64 && utf8.ValidString(d) {
			return d
		}
		return "[array]"
	case "map":
		if d := firstLine(desc); d != "" && len(d) <= 64 && utf8.ValidString(d) {
			return d
		}
		return "[map]"
	case "set":
		if d := firstLine(desc); d != "" && len(d) <= 64 && utf8.ValidString(d) {
			return d
		}
		return "[set]"
	case "promise":
		return "Promise"
	case "typedarray":
		if d := firstLine(desc); d != "" && len(d) <= 64 && utf8.ValidString(d) {
			return d
		}
		return "[typedarray]"
	default:
		if className != "" && len(className) <= 48 && isSafeIdentifier(className) {
			return className
		}
		return "[object]"
	}
}

func isSafeIdentifier(s string) bool {
	if s == "" || !utf8.ValidString(s) {
		return false
	}
	for i := range len(s) {
		b := s[i]
		valid := ((b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '$' || b == '.')
		if !valid {
			return false
		}
	}
	return true
}

func decodeObjectPreview(raw json.RawMessage, depth int, nodes *int, skipStack bool) (*ConsolePreview, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, false
	}
	if depth > maxCapturePreviewDepth || *nodes >= maxCapturePreviewNodes {
		return &ConsolePreview{Truncated: true}, true
	}
	if len(trimmed) > maxConsoleWireBytes {
		return &ConsolePreview{Truncated: true}, true
	}
	var wp wireObjectPreview
	if json.Unmarshal(trimmed, &wp) != nil {
		return &ConsolePreview{Truncated: true}, true
	}
	*nodes++
	out := &ConsolePreview{
		Type:     wp.Type,
		Subtype:  wp.Subtype,
		Overflow: wp.Overflow,
	}
	if d := firstLine(wp.Description); d != "" && len(d) <= 128 && utf8.ValidString(d) {
		// Never copy function bodies or symbol descriptions into preview description.
		if wp.Type != "function" && wp.Type != "symbol" {
			out.Description = d
		}
	}
	truncated := wp.Overflow

	for _, p := range wp.Properties {
		if skipStack && (p.Name == "stack" || p.Name == "message") {
			continue
		}
		if len(out.Properties) >= maxCapturePreviewProps || *nodes >= maxCapturePreviewNodes {
			out.Truncated = true
			truncated = true
			break
		}
		if !utf8.ValidString(p.Name) || len(p.Name) > 256 {
			out.Truncated = true
			truncated = true
			continue
		}
		*nodes++
		prop := ConsolePreviewProperty{
			Name:    p.Name,
			Type:    p.Type,
			Subtype: p.Subtype,
		}
		switch p.Type {
		case "accessor":
			// Getter/setter reported by V8 without evaluation.
			prop.Value = ""
		case "function":
			prop.Value = ""
		case "symbol":
			prop.Value = ""
		case "object":
			if p.Subtype == "null" {
				prop.Value = "null"
			} else if len(p.ValuePreview) > 0 && !bytes.Equal(bytes.TrimSpace(p.ValuePreview), []byte("null")) {
				sub, subTrunc := decodeObjectPreview(p.ValuePreview, depth+1, nodes, false)
				prop.Preview = sub
				if subTrunc {
					truncated = true
				}
			} else {
				v := firstLine(p.Value)
				if !utf8.ValidString(v) || len(v) > 128 {
					v = "[object]"
					truncated = true
				}
				prop.Value = v
			}
		case "string", "number", "boolean", "undefined", "bigint":
			if !utf8.ValidString(p.Value) {
				prop.Value = "[invalid text]"
				truncated = true
			} else if len(p.Value) > maxCaptureScalarBytes {
				prop.Value = fmt.Sprintf("[string truncated; %d bytes]", len(p.Value))
				out.Truncated = true
				truncated = true
			} else {
				prop.Value = p.Value
			}
		default:
			prop.Value = "[value]"
			truncated = true
		}
		out.Properties = append(out.Properties, prop)
	}

	for _, entry := range wp.Entries {
		if len(out.Entries) >= maxCapturePreviewEntries || *nodes >= maxCapturePreviewNodes {
			out.Truncated = true
			truncated = true
			break
		}
		*nodes++
		var kPrev, vPrev *ConsolePreview
		if len(entry.Key) > 0 && !bytes.Equal(bytes.TrimSpace(entry.Key), []byte("null")) {
			var kt bool
			kPrev, kt = decodeObjectPreview(entry.Key, depth+1, nodes, false)
			if kt {
				truncated = true
			}
		}
		if len(entry.Value) > 0 && !bytes.Equal(bytes.TrimSpace(entry.Value), []byte("null")) {
			var vt bool
			vPrev, vt = decodeObjectPreview(entry.Value, depth+1, nodes, false)
			if vt {
				truncated = true
			}
		}
		out.Entries = append(out.Entries, ConsolePreviewEntry{Key: kPrev, Value: vPrev})
	}
	return out, truncated
}

func argFallbackText(arg ConsoleArg) string {
	if arg.Preview != nil {
		return previewFallbackText(arg.Preview)
	}
	return arg.Text
}

func previewFallbackText(p *ConsolePreview) string {
	if p == nil {
		return ""
	}
	if p.Type == "string" || p.Type == "number" || p.Type == "boolean" || p.Type == "undefined" || p.Type == "bigint" {
		return p.Description
	}
	if p.Type == "function" {
		return "[function]"
	}
	if p.Type == "symbol" {
		return "[symbol]"
	}
	if p.Subtype == "null" {
		return "null"
	}
	if len(p.Properties) == 0 && len(p.Entries) == 0 {
		if p.Truncated {
			return "{…}"
		}
		if p.Description != "" {
			return p.Description
		}
		return "[object]"
	}
	var b strings.Builder
	switch p.Subtype {
	case "array":
		b.WriteByte('[')
		for i, prop := range p.Properties {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(propFallbackText(prop))
		}
		if p.Overflow || p.Truncated {
			if len(p.Properties) > 0 {
				b.WriteString(", ")
			}
			b.WriteString("…")
		}
		b.WriteByte(']')
	case "map", "set":
		if p.Subtype == "map" {
			b.WriteString("Map{")
		} else {
			b.WriteString("Set{")
		}
		for i, e := range p.Entries {
			if i > 0 {
				b.WriteString(", ")
			}
			if e.Key != nil {
				b.WriteString(previewFallbackText(e.Key))
				b.WriteString(" => ")
			}
			b.WriteString(previewFallbackText(e.Value))
		}
		if p.Overflow || p.Truncated {
			if len(p.Entries) > 0 {
				b.WriteString(", ")
			}
			b.WriteString("…")
		}
		b.WriteByte('}')
	default:
		b.WriteByte('{')
		for i, prop := range p.Properties {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(prop.Name)
			b.WriteString(": ")
			b.WriteString(propFallbackText(prop))
		}
		if p.Overflow || p.Truncated {
			if len(p.Properties) > 0 {
				b.WriteString(", ")
			}
			b.WriteString("…")
		}
		b.WriteByte('}')
	}
	return b.String()
}

func propFallbackText(prop ConsolePreviewProperty) string {
	switch prop.Type {
	case "accessor":
		return "[getter]"
	case "function":
		return "[function]"
	case "symbol":
		return "[symbol]"
	case "string":
		return strconv.Quote(prop.Value)
	case "object":
		if prop.Subtype == "null" {
			return "null"
		}
		if prop.Preview != nil {
			return previewFallbackText(prop.Preview)
		}
		if prop.Value != "" {
			return prop.Value
		}
		return "[object]"
	default:
		if prop.Value != "" {
			return prop.Value
		}
		return prop.Type
	}
}

// --- Deeper generated stack extraction with 1-based index validation ---

func extractCaptureFrames(stack *captureStackTrace, fallbackURL string, fallbackLine, fallbackCol *int) (frames []ConsoleFrame, omitted int, truncated bool, malformed int) {
	if stack != nil {
		cur := stack
		for depth := 0; cur != nil; depth++ {
			if depth >= maxCaptureAsyncStackDepth {
				truncated = true
				break
			}
			for _, cf := range cur.CallFrames {
				f, ok, oversize, bad := makeCaptureFrame(cf.FunctionName, cf.URL, cf.LineNumber, cf.ColumnNumber)
				if bad {
					malformed++
				}
				if oversize {
					truncated = true
					continue
				}
				if !ok {
					continue
				}
				if len(frames) >= maxCaptureConsoleFrames {
					omitted++
					truncated = true
					continue
				}
				frames = append(frames, f)
			}
			parent := bytes.TrimSpace(cur.Parent)
			if len(parent) == 0 || bytes.Equal(parent, []byte("null")) {
				break
			}
			if len(parent) > maxConsoleWireBytes {
				truncated = true
				break
			}
			var next captureStackTrace
			if json.Unmarshal(parent, &next) != nil {
				malformed++
				truncated = true
				break
			}
			cur = &next
		}
	}
	if len(frames) == 0 && omitted == 0 && (fallbackURL != "" || fallbackLine != nil || fallbackCol != nil) {
		f, ok, oversize, bad := makeCaptureFrame("", fallbackURL, fallbackLine, fallbackCol)
		if bad {
			malformed++
		}
		if oversize {
			truncated = true
		} else if ok {
			frames = append(frames, f)
		}
	}
	return frames, omitted, truncated, malformed
}

func makeCaptureFrame(rawFn, rawURL string, line, col *int) (frame ConsoleFrame, ok, oversize, malformed bool) {
	if !utf8.ValidString(rawURL) || hasControlByte(rawURL) {
		return ConsoleFrame{}, false, false, true
	}
	if len(rawURL) > maxConsoleURLBytes {
		return ConsoleFrame{}, false, true, false
	}
	var l, c int
	if line != nil {
		if *line < 0 || *line >= math.MaxInt {
			malformed = true
		} else {
			l = *line + 1
		}
	}
	if col != nil {
		if *col < 0 || *col >= math.MaxInt {
			malformed = true
		} else {
			c = *col + 1
		}
	}
	if rawURL == "" && l == 0 && c == 0 {
		return ConsoleFrame{}, false, false, malformed
	}
	fn := ""
	if rawFn != "" {
		if !utf8.ValidString(rawFn) || hasControlByte(rawFn) {
			malformed = true
		} else {
			fn = clipUTF8Bytes(strings.TrimSpace(rawFn), maxCaptureFuncNameBytes)
		}
	}
	return ConsoleFrame{Function: fn, URL: rawURL, Line: l, Column: c}, true, false, malformed
}

func hasControlByte(s string) bool {
	for i := range len(s) {
		b := s[i]
		if b < 0x20 || b == 0x7f {
			return true
		}
	}
	return false
}

func clipUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		cut = i
	}
	return s[:cut]
}

// --- Canonical HTTP(S) origin helper (self-contained, no internal imports) ---

// canonicalHTTPOrigin returns canonical "http://host[:port]" or
// "https://host[:port]" (with default ports :80/:443 omitted) for a valid
// HTTP(S) URL. Opaque, non-HTTP(S), malformed, backslash, or userinfo URLs
// fail closed and return ("", false).
func canonicalHTTPOrigin(raw string) (string, bool) {
	if raw == "" || len(raw) > 8192 || hasControlByte(raw) || strings.ContainsRune(raw, '\\') {
		return "", false
	}
	idx := strings.Index(raw, "://")
	if idx <= 0 {
		return "", false
	}
	scheme := strings.ToLower(raw[:idx])
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	rest := raw[idx+3:]
	auth := rest
	if cut := strings.IndexAny(rest, "/?#"); cut >= 0 {
		auth = rest[:cut]
	}
	if auth == "" || strings.ContainsAny(auth, "@ \t") {
		return "", false
	}
	var host string
	var port int
	if strings.HasPrefix(auth, "[") {
		closeIdx := strings.IndexByte(auth, ']')
		if closeIdx < 0 {
			return "", false
		}
		ipText := auth[1:closeIdx]
		addr, err := netip.ParseAddr(ipText)
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return "", false
		}
		host = "[" + addr.String() + "]"
		tail := auth[closeIdx+1:]
		if tail != "" {
			if !strings.HasPrefix(tail, ":") {
				return "", false
			}
			p, err := strconv.Atoi(tail[1:])
			if err != nil || p < 1 || p > 65535 {
				return "", false
			}
			port = p
		}
	} else {
		if strings.ContainsAny(auth, "[]") {
			return "", false
		}
		h := auth
		if colon := strings.IndexByte(auth, ':'); colon >= 0 {
			if strings.IndexByte(auth[colon+1:], ':') >= 0 {
				return "", false
			}
			p, err := strconv.Atoi(auth[colon+1:])
			if err != nil || p < 1 || p > 65535 {
				return "", false
			}
			port = p
			h = auth[:colon]
		}
		h = strings.ToLower(h)
		if h == "" || strings.HasPrefix(h, ".") || strings.HasSuffix(h, ".") {
			return "", false
		}
		if addr, err := netip.ParseAddr(h); err == nil {
			if !addr.Is4() {
				return "", false
			}
			host = addr.String()
		} else {
			host = h
		}
	}
	if (scheme == "http" && port == 80) || (scheme == "https" && port == 443) {
		port = 0
	}
	if port > 0 {
		return scheme + "://" + host + ":" + strconv.Itoa(port), true
	}
	return scheme + "://" + host, true
}

// --- Attributable dedicated and service worker target tracking ---

type trackedWorker struct {
	sessionID    string
	targetID     string
	kind         string // "worker" or "service_worker"
	url          string
	origin       string
	manualAttach bool // true for service workers attached via Target.attachToTarget
	runtimeReady bool // false during pre-existing worker Runtime.enable to drop replay
}

type debugWorkerTracker struct {
	stream *DebugStream

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	wake   chan struct{}

	// Guarded by stream.evMu.
	starting        bool
	autoAttachOn    bool
	topOrigin       string
	bySession       map[string]*trackedWorker
	swByTarget      map[string]string // targetID -> sessionID
	initialEnable   []string          // pre-existing dedicated worker sessions to Runtime.enable during start
	pendingEnable   []string          // post-start dedicated worker sessions to Runtime.enable in workerLoop
	pendingDetaches []string          // unwanted auto-attached child sessions to detach in workerLoop
	needSWSync      bool
	pollInterval    time.Duration

	// Leaf mutex (never calls observers or acquires any other lock).
	coverageMu sync.Mutex
	coverage   ConsoleCoverage
}

func newDebugWorkerTracker(s *DebugStream, topFrameURL string, pollInterval time.Duration) *debugWorkerTracker {
	if pollInterval <= 0 {
		pollInterval = defaultSWPollInterval
	}
	ctx, cancel := context.WithCancel(context.Background())
	origin, ok := canonicalHTTPOrigin(topFrameURL)
	w := &debugWorkerTracker{
		stream:       s,
		ctx:          ctx,
		cancel:       cancel,
		wake:         make(chan struct{}, 1),
		starting:     true,
		topOrigin:    origin,
		bySession:    map[string]*trackedWorker{},
		swByTarget:   map[string]string{},
		pollInterval: pollInterval,
	}
	if topFrameURL != "" && !ok {
		w.coverage.OpaqueTopOrigin = true
	}
	return w
}

// ConsoleCoverage returns a snapshot of worker attachment and completeness
// metadata for s. Safe to call concurrently from any goroutine or lock context.
func (s *DebugStream) ConsoleCoverage() ConsoleCoverage {
	if s == nil || s.workers == nil {
		return ConsoleCoverage{}
	}
	w := s.workers
	w.coverageMu.Lock()
	defer w.coverageMu.Unlock()
	return w.coverage
}

func (w *debugWorkerTracker) updateCoverage(fn func(*ConsoleCoverage)) {
	w.coverageMu.Lock()
	fn(&w.coverage)
	w.coverageMu.Unlock()
}

func (w *debugWorkerTracker) recountAttachedLocked() {
	var ded, sw int
	for _, item := range w.bySession {
		switch item.kind {
		case "worker":
			ded++
		case "service_worker":
			sw++
		}
	}
	w.updateCoverage(func(c *ConsoleCoverage) {
		c.DedicatedWorkersAttached = ded
		c.ServiceWorkersAttached = sw
	})
}

func (w *debugWorkerTracker) signal() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// startWorkers enables target-scoped dedicated worker auto-attach on the
// recorded page session, suppresses replay on pre-existing dedicated and
// same-origin service workers, and launches the background worker manager.
func (s *DebugStream) startWorkers(ctx context.Context) error {
	w := s.workers
	if w == nil {
		return nil
	}

	// 1. Target-scoped dedicated worker auto-attach on s.session ONLY (never global "").
	if err := s.c.send(ctx, s.session, "Target.setAutoAttach", workerAutoAttachEnableParams, nil); err != nil {
		var ce *Error
		if errors.As(err, &ce) {
			w.updateCoverage(func(c *ConsoleCoverage) {
				c.AutoAttachUnavailable = true
			})
		} else {
			return err
		}
	} else {
		s.evMu.Lock()
		w.autoAttachOn = true
		s.evMu.Unlock()
	}

	// 2. Enable Runtime on any pre-existing dedicated workers attached during
	// Target.setAutoAttach, dropping their pre-start console history.
	for {
		s.evMu.Lock()
		if s.detached {
			s.evMu.Unlock()
			return ErrClosed
		}
		if len(w.initialEnable) == 0 {
			s.evMu.Unlock()
			break
		}
		batch := w.initialEnable
		w.initialEnable = nil
		s.evMu.Unlock()
		for _, sid := range batch {
			s.enableWorkerRuntime(ctx, sid, true)
		}
	}

	// 3. Attach and enable any pre-existing same-origin service workers,
	// dropping their pre-start console history.
	s.syncServiceWorkers(ctx, true)

	// 4. Transition out of startup phase and launch workerLoop.
	s.evMu.Lock()
	if s.detached {
		s.evMu.Unlock()
		return ErrClosed
	}
	w.starting = false
	hasPending := len(w.pendingEnable) > 0 || len(w.pendingDetaches) > 0 || w.needSWSync
	w.wg.Add(1)
	go s.workerLoop()
	s.evMu.Unlock()
	if hasPending {
		w.signal()
	}
	return nil
}

func (s *DebugStream) workerLoop() {
	w := s.workers
	defer w.wg.Done()

	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()

	for {
		s.drainWorkerWork()
		select {
		case <-w.ctx.Done():
			return
		case <-s.c.Done():
			return
		case <-w.wake:
		case <-ticker.C:
			s.evMu.Lock()
			hasOrigin := !s.detached && (w.topOrigin != "" || len(w.swByTarget) > 0)
			if hasOrigin {
				w.needSWSync = true
			}
			s.evMu.Unlock()
		}
	}
}

func (s *DebugStream) drainWorkerWork() {
	w := s.workers
	for {
		s.evMu.Lock()
		if s.detached {
			s.evMu.Unlock()
			return
		}
		var detaches, enables []string
		if len(w.pendingDetaches) > 0 {
			detaches = w.pendingDetaches
			w.pendingDetaches = nil
		}
		if len(w.pendingEnable) > 0 {
			enables = w.pendingEnable
			w.pendingEnable = nil
		}
		doSync := w.needSWSync
		w.needSWSync = false
		s.evMu.Unlock()

		if len(detaches) == 0 && len(enables) == 0 && !doSync {
			return
		}
		for _, sid := range detaches {
			dctx, cancel := context.WithTimeout(w.ctx, workerStepTimeout)
			_ = s.c.send(dctx, "", "Target.detachFromTarget", mustJSON(map[string]string{"sessionId": sid}), nil)
			cancel()
		}
		for _, sid := range enables {
			s.enableWorkerRuntime(w.ctx, sid, false)
		}
		if doSync {
			s.syncServiceWorkers(w.ctx, false)
		}
	}
}

func (s *DebugStream) enableWorkerRuntime(ctx context.Context, sid string, preExisting bool) {
	if ctx.Err() != nil {
		return
	}
	s.evMu.Lock()
	if s.detached {
		s.evMu.Unlock()
		return
	}
	tw, ok := s.workers.bySession[sid]
	if !ok {
		s.evMu.Unlock()
		return
	}
	// Pre-existing workers suppress replay during Runtime.enable; newly
	// spawned post-start workers keep events whose timestamp > minTimestampMS
	// so immediate startup errors are never missed.
	tw.runtimeReady = !preExisting
	s.evMu.Unlock()

	rctx, cancel := context.WithTimeout(ctx, workerStepTimeout)
	err := s.c.send(rctx, sid, "Runtime.enable", []byte("{}"), nil)
	cancel()

	s.evMu.Lock()
	defer s.evMu.Unlock()
	if s.detached {
		return
	}
	tw, ok = s.workers.bySession[sid]
	if !ok {
		return
	}
	if err != nil {
		delete(s.workers.bySession, sid)
		if tw.manualAttach {
			delete(s.workers.swByTarget, tw.targetID)
		}
		s.workers.recountAttachedLocked()
		s.workers.updateCoverage(func(c *ConsoleCoverage) {
			c.WorkerAttachFailed++
		})
		return
	}
	tw.runtimeReady = true
}

func (s *DebugStream) syncServiceWorkers(ctx context.Context, preExisting bool) {
	if ctx.Err() != nil || s.c == nil || s.workers == nil {
		return
	}
	w := s.workers
	s.evMu.Lock()
	if s.detached {
		s.evMu.Unlock()
		return
	}
	topOrigin := w.topOrigin
	var toDetach []*trackedWorker
	for tid, sid := range w.swByTarget {
		tw := w.bySession[sid]
		if tw == nil {
			delete(w.swByTarget, tid)
			continue
		}
		if topOrigin == "" || tw.origin != topOrigin {
			delete(w.swByTarget, tid)
			delete(w.bySession, sid)
			toDetach = append(toDetach, tw)
		}
	}
	if len(toDetach) > 0 {
		w.recountAttachedLocked()
	}
	s.evMu.Unlock()

	for _, tw := range toDetach {
		s.detachOneWorker(ctx, tw)
	}
	if topOrigin == "" {
		return
	}

	gctx, cancel := context.WithTimeout(ctx, workerStepTimeout)
	var resp struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
			URL      string `json:"url"`
		} `json:"targetInfos"`
	}
	err := s.c.send(gctx, "", "Target.getTargets", []byte("{}"), &resp)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			w.updateCoverage(func(c *ConsoleCoverage) {
				c.ServiceWorkerSyncFailed++
			})
		}
		return
	}

	liveSW := map[string]bool{}
	type candidate struct {
		targetID string
		url      string
		origin   string
	}
	var attachList []candidate
	for _, ti := range resp.TargetInfos {
		if ti.Type != "service_worker" || ti.TargetID == "" {
			continue
		}
		orig, ok := canonicalHTTPOrigin(ti.URL)
		if !ok || orig != topOrigin {
			continue
		}
		liveSW[ti.TargetID] = true
		attachList = append(attachList, candidate{targetID: ti.TargetID, url: ti.URL, origin: orig})
	}

	// Clean up any tracked service workers that exited.
	s.evMu.Lock()
	if s.detached {
		s.evMu.Unlock()
		return
	}
	for tid, sid := range w.swByTarget {
		if !liveSW[tid] {
			delete(w.swByTarget, tid)
			delete(w.bySession, sid)
		}
	}
	w.recountAttachedLocked()
	// Filter to candidates not yet attached and verify origin didn't change.
	if w.topOrigin != topOrigin {
		s.evMu.Unlock()
		return
	}
	var needAttach []candidate
	for _, cand := range attachList {
		if _, already := w.swByTarget[cand.targetID]; already {
			continue
		}
		needAttach = append(needAttach, cand)
	}
	s.evMu.Unlock()

	for _, cand := range needAttach {
		if ctx.Err() != nil {
			return
		}
		s.evMu.Lock()
		if s.detached || w.topOrigin != cand.origin {
			s.evMu.Unlock()
			return
		}
		if _, already := w.swByTarget[cand.targetID]; already {
			s.evMu.Unlock()
			continue
		}
		if len(w.bySession) >= maxDebugWorkers {
			w.updateCoverage(func(c *ConsoleCoverage) {
				c.WorkerCapReached = true
			})
			s.evMu.Unlock()
			return
		}
		s.evMu.Unlock()

		actx, acancel := context.WithTimeout(ctx, workerStepTimeout)
		var ar struct {
			SessionID string `json:"sessionId"`
		}
		aerr := s.c.send(actx, "", "Target.attachToTarget", mustJSON(map[string]any{
			"targetId": cand.targetID,
			"flatten":  true,
		}), &ar)
		acancel()
		if aerr != nil || ar.SessionID == "" {
			if ctx.Err() == nil {
				w.updateCoverage(func(c *ConsoleCoverage) {
					c.WorkerAttachFailed++
				})
			}
			continue
		}

		s.evMu.Lock()
		if s.detached || w.topOrigin != cand.origin || len(w.bySession) >= maxDebugWorkers {
			overCap := !s.detached && w.topOrigin == cand.origin && len(w.bySession) >= maxDebugWorkers
			if overCap {
				w.updateCoverage(func(c *ConsoleCoverage) {
					c.WorkerCapReached = true
				})
			}
			s.evMu.Unlock()
			s.detachOneWorker(ctx, &trackedWorker{sessionID: ar.SessionID, manualAttach: true})
			continue
		}
		tw := &trackedWorker{
			sessionID:    ar.SessionID,
			targetID:     cand.targetID,
			kind:         "service_worker",
			url:          cand.url,
			origin:       cand.origin,
			manualAttach: true,
			runtimeReady: !preExisting,
		}
		w.bySession[ar.SessionID] = tw
		w.swByTarget[cand.targetID] = ar.SessionID
		w.recountAttachedLocked()
		w.updateCoverage(func(c *ConsoleCoverage) {
			c.ServiceWorkersSeen++
		})
		s.evMu.Unlock()

		// Enable Runtime on the service worker; if that fails, detach cleanly.
		rctx, rcancel := context.WithTimeout(ctx, workerStepTimeout)
		rerr := s.c.send(rctx, ar.SessionID, "Runtime.enable", []byte("{}"), nil)
		rcancel()
		if rerr != nil {
			s.evMu.Lock()
			if cur, exists := w.bySession[ar.SessionID]; exists && cur == tw {
				delete(w.bySession, ar.SessionID)
				delete(w.swByTarget, cand.targetID)
				w.recountAttachedLocked()
			}
			if ctx.Err() == nil {
				w.updateCoverage(func(c *ConsoleCoverage) {
					c.WorkerAttachFailed++
				})
			}
			s.evMu.Unlock()
			s.detachOneWorker(ctx, tw)
			continue
		}
		s.evMu.Lock()
		if !s.detached {
			if cur, exists := w.bySession[ar.SessionID]; exists && cur == tw {
				cur.runtimeReady = true
			}
		}
		s.evMu.Unlock()
	}
}

func (s *DebugStream) detachOneWorker(ctx context.Context, tw *trackedWorker) {
	if tw == nil || tw.sessionID == "" || s.c == nil {
		return
	}
	// Never renew an expired teardown budget. Closing the recorder socket
	// also releases any worker sessions we didn't have time to detach.
	if ctx == nil || ctx.Err() != nil {
		return
	}
	step, cancel := context.WithTimeout(ctx, workerStepTimeout)
	defer cancel()
	disable := step
	if tw.manualAttach {
		// Reserve half of the remaining budget for the explicit detach,
		// even if Chromium never acknowledges Runtime.disable.
		deadline, _ := step.Deadline()
		var stop context.CancelFunc
		disable, stop = context.WithTimeout(step, time.Until(deadline)/2)
		defer stop()
	}
	_ = s.c.send(disable, tw.sessionID, "Runtime.disable", []byte("{}"), nil)
	if tw.manualAttach && step.Err() == nil {
		_ = s.c.send(step, "", "Target.detachFromTarget", mustJSON(map[string]string{"sessionId": tw.sessionID}), nil)
	}
}

// cancelWorkersLocked synchronously cancels the background worker loop context.
// Must be called with s.evMu held.
func (s *DebugStream) cancelWorkersLocked() {
	if s.workers != nil && s.workers.cancel != nil {
		s.workers.cancel()
	}
}

func (s *DebugStream) waitWorkersClosed() {
	if s.workers != nil {
		s.workers.wg.Wait()
	}
}

// stopWorkers waits for workerLoop exit and performs best-effort cleanup of
// every attached worker session and page-scoped auto-attach.
func (s *DebugStream) stopWorkers(ctx context.Context) {
	w := s.workers
	if w == nil {
		return
	}
	w.cancel()
	w.wg.Wait()

	s.evMu.Lock()
	var attached []*trackedWorker
	for sid, tw := range w.bySession {
		attached = append(attached, tw)
		delete(w.bySession, sid)
	}
	clear(w.swByTarget)
	autoAttach := w.autoAttachOn
	w.autoAttachOn = false
	w.recountAttachedLocked()
	s.evMu.Unlock()

	if ctx == nil || ctx.Err() != nil || s.c == nil || s.c.done == nil {
		return
	}
	select {
	case <-s.c.Done():
		return
	default:
	}

	for _, tw := range attached {
		select {
		case <-s.c.Done():
			return
		case <-ctx.Done():
			return
		default:
		}
		s.detachOneWorker(ctx, tw)
	}
	if autoAttach {
		select {
		case <-s.c.Done():
			return
		case <-ctx.Done():
			return
		default:
		}
		sctx, cancel := context.WithTimeout(ctx, workerStepTimeout)
		_ = s.c.send(sctx, s.session, "Target.setAutoAttach", workerAutoAttachDisableParams, nil)
		cancel()
	}
}

func (s *DebugStream) onTopFrameNavigatedLocked(rawURL string) {
	if s.workers == nil {
		return
	}
	orig, ok := canonicalHTTPOrigin(rawURL)
	if rawURL != "" && !ok {
		s.workers.updateCoverage(func(c *ConsoleCoverage) {
			c.OpaqueTopOrigin = true
		})
	} else if ok {
		s.workers.updateCoverage(func(c *ConsoleCoverage) {
			c.OpaqueTopOrigin = false
		})
	}
	if orig != s.workers.topOrigin {
		s.workers.topOrigin = orig
	}
	s.workers.needSWSync = true
	if !s.workers.starting {
		s.workers.signal()
	}
}

func (s *DebugStream) onLifecycleWorkerSyncLocked() {
	if s.workers == nil || s.workers.starting || s.workers.topOrigin == "" {
		return
	}
	s.workers.needSWSync = true
	s.workers.signal()
}

func (s *DebugStream) handleTargetAttachedLocked(data []byte) {
	if s.workers == nil {
		return
	}
	var e struct {
		SessionID string `json:"sessionId"`
		Params    struct {
			SessionID  string `json:"sessionId"`
			TargetInfo struct {
				TargetID string `json:"targetId"`
				Type     string `json:"type"`
				URL      string `json:"url"`
			} `json:"targetInfo"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &e) != nil {
		s.obs.OnDebugDrop(DebugDropMalformed)
		return
	}
	// Accept ONLY child targets auto-attached to our own recorded page session.
	// Browser-level or other-tab Target.attachedToTarget events are ignored.
	if e.SessionID != s.session || e.Params.SessionID == "" {
		return
	}
	w := s.workers
	// Strictly accept dedicated workers ONLY; immediately detach any other child
	// target type (such as an OOPIF iframe if a Chromium build ignored filter).
	if e.Params.TargetInfo.Type != "worker" {
		if len(w.pendingDetaches) < maxWorkerPendingDetaches {
			w.pendingDetaches = append(w.pendingDetaches, e.Params.SessionID)
		}
		if !w.starting {
			w.signal()
		}
		return
	}
	if _, exists := w.bySession[e.Params.SessionID]; exists {
		return
	}
	if len(w.bySession) >= maxDebugWorkers {
		w.updateCoverage(func(c *ConsoleCoverage) {
			c.WorkerCapReached = true
		})
		if len(w.pendingDetaches) < maxWorkerPendingDetaches {
			w.pendingDetaches = append(w.pendingDetaches, e.Params.SessionID)
		}
		if !w.starting {
			w.signal()
		}
		return
	}
	orig, _ := canonicalHTTPOrigin(e.Params.TargetInfo.URL)
	tw := &trackedWorker{
		sessionID:    e.Params.SessionID,
		targetID:     e.Params.TargetInfo.TargetID,
		kind:         "worker",
		url:          e.Params.TargetInfo.URL,
		origin:       orig,
		manualAttach: false,
		runtimeReady: !w.starting,
	}
	w.bySession[e.Params.SessionID] = tw
	w.recountAttachedLocked()
	w.updateCoverage(func(c *ConsoleCoverage) {
		c.DedicatedWorkersSeen++
	})
	if w.starting {
		w.initialEnable = append(w.initialEnable, e.Params.SessionID)
	} else {
		w.pendingEnable = append(w.pendingEnable, e.Params.SessionID)
		w.signal()
	}
}

func (s *DebugStream) handleTargetDetachedLocked(data []byte) {
	if s.workers == nil {
		return
	}
	var e struct {
		SessionID string `json:"sessionId"`
		Params    struct {
			SessionID string `json:"sessionId"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &e) != nil {
		return
	}
	// Match only sessions owned by our tracker.
	if e.SessionID != "" && e.SessionID != s.session {
		return
	}
	sid := e.Params.SessionID
	if sid == "" {
		return
	}
	w := s.workers
	tw, ok := w.bySession[sid]
	if !ok {
		return
	}
	delete(w.bySession, sid)
	if tw.manualAttach {
		delete(w.swByTarget, tw.targetID)
	}
	w.recountAttachedLocked()
}

func (s *DebugStream) resolveConsoleSessionLocked(sessionID string) (ctxKind, workerURL string, allowed bool) {
	if sessionID == s.session {
		if !s.pageRuntimeReady {
			return "", "", false
		}
		return "page", "", true
	}
	if s.workers == nil {
		return "", "", false
	}
	tw, ok := s.workers.bySession[sessionID]
	if !ok || !tw.runtimeReady {
		return "", "", false
	}
	// An old worker may still be attached while asynchronous detach runs.
	if tw.kind == "service_worker" && (s.workers.topOrigin == "" || s.workers.topOrigin != tw.origin) {
		return "", "", false
	}
	return tw.kind, tw.url, true
}

// --- Capture-mode console & exception event handlers ---

func mapCaptureConsoleSubKind(cdpType string) (string, bool) {
	switch cdpType {
	case "log", "dir", "dirxml", "table", "count", "timeEnd":
		return "log", true
	case "info":
		return "info", true
	case "debug", "trace":
		return "debug", true
	case "warning":
		return "warning", true
	case "error", "assert":
		return "error", true
	default:
		return "", false
	}
}

func (s *DebugStream) handleCaptureConsoleLocked(data []byte) {
	var e struct {
		SessionID string `json:"sessionId"`
		Params    struct {
			Timestamp  float64               `json:"timestamp"`
			Type       string                `json:"type"`
			Args       []captureRemoteObject `json:"args"`
			StackTrace *captureStackTrace    `json:"stackTrace"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &e) != nil {
		s.obs.OnDebugDrop(DebugDropMalformed)
		return
	}
	ctxKind, workerURL, ok := s.resolveConsoleSessionLocked(e.SessionID)
	if !ok {
		return
	}
	// Replay cutoff: drop events timestamped at or before capture start/handback.
	if isValidTimestamp(e.Params.Timestamp) && s.minTimestampMS > 0 && e.Params.Timestamp <= s.minTimestampMS {
		return
	}
	subKind, keep := mapCaptureConsoleSubKind(e.Params.Type)
	if !keep {
		return
	}

	args, msg, previewTrunc := decodeCaptureArgs(e.Params.Args)
	frames, omittedFrames, stackTrunc, badFrames := extractCaptureFrames(e.Params.StackTrace, "", nil, nil)
	if s.workers != nil && (previewTrunc || stackTrunc || badFrames > 0) {
		s.workers.updateCoverage(func(c *ConsoleCoverage) {
			if previewTrunc {
				c.PreviewTruncated = true
			}
			if stackTrunc {
				c.StackTruncated = true
			}
			c.MalformedFrames += badFrames
		})
	}

	at := s.now()
	var tsMS float64
	if isValidTimestamp(e.Params.Timestamp) {
		tsMS = e.Params.Timestamp
		if converted, ok := runtimeTimestampToTime(tsMS); ok {
			at = converted
		}
	}

	s.obs.OnDebugEvent(DebugEvent{
		Kind:             DebugEventConsole,
		SubKind:          subKind,
		Message:          msg,
		Args:             args,
		Frames:           frames,
		FramesTruncated:  stackTrunc,
		OmittedFrames:    omittedFrames,
		PreviewTruncated: previewTrunc,
		Context:          ctxKind,
		WorkerURL:        workerURL,
		TimestampMS:      tsMS,
		At:               at,
	})
}

func (s *DebugStream) handleCaptureExceptionLocked(data []byte) {
	var e struct {
		SessionID string `json:"sessionId"`
		Params    struct {
			Timestamp        float64                 `json:"timestamp"`
			ExceptionDetails captureExceptionDetails `json:"exceptionDetails"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &e) != nil {
		s.obs.OnDebugDrop(DebugDropMalformed)
		return
	}
	ctxKind, workerURL, ok := s.resolveConsoleSessionLocked(e.SessionID)
	if !ok {
		return
	}
	// Replay cutoff: drop events timestamped at or before capture start/handback.
	if isValidTimestamp(e.Params.Timestamp) && s.minTimestampMS > 0 && e.Params.Timestamp <= s.minTimestampMS {
		return
	}

	subKind := "exception"
	if strings.HasPrefix(e.Params.ExceptionDetails.Text, "Uncaught (in promise)") {
		subKind = "rejection"
	}

	args, msg, previewTrunc := decodeCaptureException(e.Params.ExceptionDetails)
	frames, omittedFrames, stackTrunc, badFrames := extractCaptureFrames(
		e.Params.ExceptionDetails.StackTrace,
		e.Params.ExceptionDetails.URL,
		e.Params.ExceptionDetails.LineNumber,
		e.Params.ExceptionDetails.ColumnNumber,
	)
	if s.workers != nil && (previewTrunc || stackTrunc || badFrames > 0) {
		s.workers.updateCoverage(func(c *ConsoleCoverage) {
			if previewTrunc {
				c.PreviewTruncated = true
			}
			if stackTrunc {
				c.StackTruncated = true
			}
			c.MalformedFrames += badFrames
		})
	}

	at := s.now()
	var tsMS float64
	if isValidTimestamp(e.Params.Timestamp) {
		tsMS = e.Params.Timestamp
		if converted, ok := runtimeTimestampToTime(tsMS); ok {
			at = converted
		}
	}

	s.obs.OnDebugEvent(DebugEvent{
		Kind:             DebugEventConsole,
		SubKind:          subKind,
		Message:          msg,
		Args:             args,
		Frames:           frames,
		FramesTruncated:  stackTrunc,
		OmittedFrames:    omittedFrames,
		PreviewTruncated: previewTrunc,
		Context:          ctxKind,
		WorkerURL:        workerURL,
		TimestampMS:      tsMS,
		At:               at,
	})
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
