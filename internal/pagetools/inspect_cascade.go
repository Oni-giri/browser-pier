package pagetools

import (
	"cmp"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Oni-giri/browser-pier/internal/cdp"
	"github.com/Oni-giri/browser-pier/internal/fence"
)

const (
	maxInspectRequestedProps    = 20
	maxInspectPropNameLen       = 64
	maxInspectDevToolsChars     = 6000
	maxInspectSources           = 16
	maxInspectRules             = 16
	maxInspectCascadeProps      = 20
	maxInspectOverriddenPerProp = 4
	maxInspectClipAncestors     = 6
	maxInspectStackAncestors    = 8
	maxInspectListenerLocs      = 12
	maxInspectSelectorLen       = 80
	maxInspectValueLen          = 80
	maxInspectSourceURLLen      = 100
	maxInspectDescLen           = 48
	maxInspectTrackLen          = 96
)

var (
	inspectPropPattern = regexp.MustCompile(`^(?:--[a-zA-Z0-9_-]+|[a-zA-Z][a-zA-Z0-9-]*)$`)

	cssURLPattern    = regexp.MustCompile(`(?i)url\(\s*(?:"[^"]*"|'[^']*'|[^)]*)\s*\)`)
	cssSecretPattern = regexp.MustCompile(`(?i)(authorization|cookie|bearer\s+|basic\s+|pass(word|wd|phrase)|secret|session[_-]?id|api[_-]?key|private[ _-]?key|(?:access|auth|refresh|csrf|session)[_-]?token|token\s*[:=]|[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,}|data:|blob:|file:|https?://)`)
)

func validateInspectProperties(props []string) ([]string, error) {
	if len(props) == 0 {
		return nil, nil
	}
	if len(props) > maxInspectRequestedProps {
		return nil, &Error{Status: http.StatusBadRequest, Msg: fmt.Sprintf("properties: at most %d CSS property names", maxInspectRequestedProps)}
	}
	seen := make(map[string]bool, len(props))
	out := make([]string, 0, len(props))
	for _, raw := range props {
		if raw == "" || len(raw) > maxInspectPropNameLen || !inspectPropPattern.MatchString(raw) {
			return nil, &Error{Status: http.StatusBadRequest, Msg: "properties: give valid CSS property names (letters, digits, hyphens, or --custom)"}
		}
		name := normalizeCSSProp(raw)
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out, nil
}

func normalizeCSSProp(name string) string {
	if strings.HasPrefix(name, "--") {
		return name
	}
	return strings.ToLower(name)
}

type inspectFlexContainer struct {
	Direction      string `json:"direction"`
	Wrap           string `json:"wrap"`
	JustifyContent string `json:"justifyContent"`
	AlignItems     string `json:"alignItems"`
	AlignContent   string `json:"alignContent"`
	RowGap         string `json:"rowGap"`
	ColumnGap      string `json:"columnGap"`
}

type inspectFlexItem struct {
	ParentDisplay   string `json:"parentDisplay"`
	ParentDirection string `json:"parentDirection"`
	ParentWrap      string `json:"parentWrap"`
	ParentJustify   string `json:"parentJustify"`
	ParentAlign     string `json:"parentAlign"`
	OutOfFlow       bool   `json:"outOfFlow"`
	Grow            string `json:"grow"`
	Shrink          string `json:"shrink"`
	Basis           string `json:"basis"`
	AlignSelf       string `json:"alignSelf"`
	Order           string `json:"order"`
	MinWidth        string `json:"minWidth"`
	MinHeight       string `json:"minHeight"`
}

type inspectGridContainer struct {
	TemplateColumns string `json:"templateColumns"`
	TemplateRows    string `json:"templateRows"`
	AutoFlow        string `json:"autoFlow"`
	RowGap          string `json:"rowGap"`
	ColumnGap       string `json:"columnGap"`
	JustifyItems    string `json:"justifyItems"`
	AlignItems      string `json:"alignItems"`
	JustifyContent  string `json:"justifyContent"`
	AlignContent    string `json:"alignContent"`
}

type inspectGridItem struct {
	ParentDisplay string `json:"parentDisplay"`
	ParentColumns string `json:"parentColumns"`
	ParentRows    string `json:"parentRows"`
	ParentRowGap  string `json:"parentRowGap"`
	ParentColGap  string `json:"parentColGap"`
	OutOfFlow     bool   `json:"outOfFlow"`
	ColStart      string `json:"colStart"`
	ColEnd        string `json:"colEnd"`
	RowStart      string `json:"rowStart"`
	RowEnd        string `json:"rowEnd"`
	JustifySelf   string `json:"justifySelf"`
	AlignSelf     string `json:"alignSelf"`
	Order         string `json:"order"`
}

type inspectClipAncestor struct {
	Desc         string  `json:"desc"`
	OverflowX    string  `json:"overflowX"`
	OverflowY    string  `json:"overflowY"`
	ClipPath     bool    `json:"clipPath"`
	ContainPaint bool    `json:"containPaint"`
	Clip         string  `json:"clip"`
	X            float64 `json:"x"`
	Y            float64 `json:"y"`
	W            float64 `json:"w"`
	H            float64 `json:"h"`
}

type inspectStackingInfo struct {
	Creates  bool     `json:"creates"`
	ZIndex   string   `json:"zIndex"`
	Position string   `json:"position"`
	Reasons  []string `json:"reasons"`
}

type inspectStackAncestor struct {
	Desc     string   `json:"desc"`
	ZIndex   string   `json:"zIndex"`
	Position string   `json:"position"`
	Reasons  []string `json:"reasons"`
}

var (
	knownBoxSizing = map[string]string{
		"content-box": "content-box",
		"border-box":  "border-box",
	}
	knownFlexDirection = map[string]string{
		"row":            "row",
		"row-reverse":    "row-reverse",
		"column":         "column",
		"column-reverse": "column-reverse",
	}
	knownFlexWrap = map[string]string{
		"nowrap":       "nowrap",
		"wrap":         "wrap",
		"wrap-reverse": "wrap-reverse",
	}
	knownGridAutoFlow = map[string]string{
		"row":          "row",
		"column":       "column",
		"dense":        "dense",
		"row dense":    "row dense",
		"column dense": "column dense",
	}
	knownClipExtent = map[string]string{
		"full":     "full",
		"partial":  "partial",
		"possible": "possible",
	}
	knownStackReasons = map[string]string{
		"root":                 "root",
		"position+z-index":     "position+z-index",
		"position=fixed":       "position=fixed",
		"position=sticky":      "position=sticky",
		"flex-item+z-index":    "flex-item+z-index",
		"grid-item+z-index":    "grid-item+z-index",
		"opacity":              "opacity",
		"mix-blend-mode":       "mix-blend-mode",
		"transform":            "transform",
		"individual-transform": "individual-transform",
		"filter":               "filter",
		"backdrop-filter":      "backdrop-filter",
		"perspective":          "perspective",
		"clip-path":            "clip-path",
		"mask":                 "mask",
		"isolation":            "isolation",
		"contain":              "contain",
		"container-type":       "container-type",
		"will-change":          "will-change",
		"content-visibility":   "content-visibility",
		"top-layer":            "top-layer",
	}
)

func cleanBoxSizing(raw string) string { return cleanEnum(raw, knownBoxSizing, "other") }

func cleanStackReasons(reasons []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, r := range reasons {
		if k, ok := knownStackReasons[strings.TrimSpace(strings.ToLower(r))]; ok && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}

func formatBoxModelLine(bm *cdp.BoxModel, s inspectState) string {
	sizing := cleanBoxSizing(s.BoxSizing)
	if bm == nil {
		return fmt.Sprintf("box-model sizing=%s unavailable", sizing)
	}
	cw, ch := quadDims(bm.Content)
	pw, ph := quadDims(bm.Padding)
	bw, bh := quadDims(bm.Border)
	mw, mh := quadDims(bm.Margin)

	var pt, pr, pb, pl float64
	var bt, br, bb, bl float64
	var mt, mr, mb, ml float64
	transformed := false
	if isAxisAligned(bm.Content) && isAxisAligned(bm.Padding) && isAxisAligned(bm.Border) && isAxisAligned(bm.Margin) {
		pt, pr, pb, pl = quadInsets(bm.Padding, bm.Content)
		bt, br, bb, bl = quadInsets(bm.Border, bm.Padding)
		mt, mr, mb, ml = quadInsets(bm.Margin, bm.Border)
	} else {
		transformed = true
		pt, pr, pb, pl = cleanDim(s.PadTop), cleanDim(s.PadRight), cleanDim(s.PadBottom), cleanDim(s.PadLeft)
		bt, br, bb, bl = cleanDim(s.BorderTop), cleanDim(s.BorderRight), cleanDim(s.BorderBottom), cleanDim(s.BorderLeft)
		mt, mr, mb, ml = cleanSignedDim(s.MarginTop), cleanSignedDim(s.MarginRight), cleanSignedDim(s.MarginBottom), cleanSignedDim(s.MarginLeft)
	}
	line := fmt.Sprintf("box-model sizing=%s content=%.1fx%.1f padding=%.1f,%.1f,%.1f,%.1f(%.1fx%.1f) border=%.1f,%.1f,%.1f,%.1f(%.1fx%.1f) margin=%.1f,%.1f,%.1f,%.1f(%.1fx%.1f)",
		sizing,
		normZero(cw), normZero(ch),
		normZero(pt), normZero(pr), normZero(pb), normZero(pl), normZero(pw), normZero(ph),
		normZero(bt), normZero(br), normZero(bb), normZero(bl), normZero(bw), normZero(bh),
		normZero(mt), normZero(mr), normZero(mb), normZero(ml), normZero(mw), normZero(mh),
	)
	if transformed {
		line += " (transformed)"
	}
	return line
}

func quadDims(q []float64) (w, h float64) {
	if len(q) != 8 {
		return 0, 0
	}
	w = math.Hypot(q[2]-q[0], q[3]-q[1])
	h = math.Hypot(q[6]-q[0], q[7]-q[1])
	return w, h
}

func isAxisAligned(q []float64) bool {
	if len(q) != 8 {
		return false
	}
	const eps = 0.05
	return math.Abs(q[1]-q[3]) <= eps &&
		math.Abs(q[5]-q[7]) <= eps &&
		math.Abs(q[0]-q[6]) <= eps &&
		math.Abs(q[2]-q[4]) <= eps &&
		q[2] >= q[0]-eps &&
		q[7] >= q[1]-eps
}

func quadInsets(outer, inner []float64) (top, right, bottom, left float64) {
	if len(outer) != 8 || len(inner) != 8 {
		return 0, 0, 0, 0
	}
	top = inner[1] - outer[1]
	right = outer[2] - inner[2]
	bottom = outer[7] - inner[7]
	left = inner[0] - outer[0]
	return top, right, bottom, left
}

func normZero(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) < 0.05 {
		return 0
	}
	return v
}

func cleanDim(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

func cleanSignedDim(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

func formatFlexGridLines(s inspectState, scrub func(string) string) []string {
	var lines []string
	if fc := s.FlexContainer; fc != nil {
		gap := formatGap(fc.RowGap, fc.ColumnGap, scrub)
		lines = append(lines, fmt.Sprintf("flex-container direction=%s wrap=%s justify=%s align-items=%s align-content=%s gap=%s",
			cleanEnum(fc.Direction, knownFlexDirection, "other"),
			cleanEnum(fc.Wrap, knownFlexWrap, "other"),
			sanitizeCSSKeywordish(fc.JustifyContent, scrub, 32),
			sanitizeCSSKeywordish(fc.AlignItems, scrub, 32),
			sanitizeCSSKeywordish(fc.AlignContent, scrub, 32),
			gap,
		))
	}
	if fi := s.FlexItem; fi != nil {
		outOfFlow := ""
		if fi.OutOfFlow {
			outOfFlow = " out-of-flow=true"
		}
		lines = append(lines, fmt.Sprintf("flex-item parent=%s(%s,%s,justify=%s,align=%s) grow=%s shrink=%s basis=%s align-self=%s order=%s min=%s/%s%s",
			cleanDisplay(fi.ParentDisplay),
			cleanEnum(fi.ParentDirection, knownFlexDirection, "other"),
			cleanEnum(fi.ParentWrap, knownFlexWrap, "other"),
			sanitizeCSSKeywordish(fi.ParentJustify, scrub, 24),
			sanitizeCSSKeywordish(fi.ParentAlign, scrub, 24),
			sanitizeCSSNumber(fi.Grow),
			sanitizeCSSNumber(fi.Shrink),
			sanitizeCSSKeywordish(fi.Basis, scrub, 32),
			sanitizeCSSKeywordish(fi.AlignSelf, scrub, 24),
			sanitizeCSSInt(fi.Order),
			sanitizeCSSKeywordish(fi.MinWidth, scrub, 24),
			sanitizeCSSKeywordish(fi.MinHeight, scrub, 24),
			outOfFlow,
		))
	}
	if gc := s.GridContainer; gc != nil {
		gap := formatGap(gc.RowGap, gc.ColumnGap, scrub)
		lines = append(lines, fmt.Sprintf("grid-container cols=%q rows=%q auto-flow=%s gap=%s justify-items=%s align-items=%s",
			sanitizeCSSTrackList(gc.TemplateColumns, scrub),
			sanitizeCSSTrackList(gc.TemplateRows, scrub),
			cleanEnum(gc.AutoFlow, knownGridAutoFlow, "other"),
			gap,
			sanitizeCSSKeywordish(gc.JustifyItems, scrub, 24),
			sanitizeCSSKeywordish(gc.AlignItems, scrub, 24),
		))
	}
	if gi := s.GridItem; gi != nil {
		outOfFlow := ""
		if gi.OutOfFlow {
			outOfFlow = " out-of-flow=true"
		}
		gap := formatGap(gi.ParentRowGap, gi.ParentColGap, scrub)
		lines = append(lines, fmt.Sprintf("grid-item parent=%s(cols=%q,rows=%q,gap=%s) col=%s/%s row=%s/%s justify-self=%s align-self=%s order=%s%s",
			cleanDisplay(gi.ParentDisplay),
			sanitizeCSSTrackList(gi.ParentColumns, scrub),
			sanitizeCSSTrackList(gi.ParentRows, scrub),
			gap,
			sanitizeCSSKeywordish(gi.ColStart, scrub, 24),
			sanitizeCSSKeywordish(gi.ColEnd, scrub, 24),
			sanitizeCSSKeywordish(gi.RowStart, scrub, 24),
			sanitizeCSSKeywordish(gi.RowEnd, scrub, 24),
			sanitizeCSSKeywordish(gi.JustifySelf, scrub, 24),
			sanitizeCSSKeywordish(gi.AlignSelf, scrub, 24),
			sanitizeCSSInt(gi.Order),
			outOfFlow,
		))
	}
	return lines
}

func formatGap(row, col string, scrub func(string) string) string {
	r := sanitizeCSSKeywordish(row, scrub, 24)
	c := sanitizeCSSKeywordish(col, scrub, 24)
	if r == c {
		return r
	}
	return r + "/" + c
}

func formatClippingAncestorsLine(s inspectState, scrub func(string) string) string {
	if len(s.ClipAncestors) == 0 {
		return ""
	}
	limit := min(len(s.ClipAncestors), maxInspectClipAncestors)
	parts := make([]string, 0, limit)
	for _, a := range s.ClipAncestors[:limit] {
		desc := sanitizeElemDesc(a.Desc, scrub)
		var causes []string
		ox, oy := cleanOverflow(a.OverflowX), cleanOverflow(a.OverflowY)
		if ox != "visible" && ox != "unknown" || oy != "visible" && oy != "unknown" {
			ov := ox
			if ox != oy {
				ov = ox + "/" + oy
			}
			causes = append(causes, "overflow="+ov)
		}
		if a.ClipPath {
			causes = append(causes, "clip-path")
		}
		if a.ContainPaint {
			causes = append(causes, "contain=paint")
		}
		if len(causes) == 0 {
			causes = append(causes, "clip")
		}
		ext := cleanEnum(a.Clip, knownClipExtent, "possible")
		parts = append(parts, fmt.Sprintf("%s[%s,%s,box=%.1f,%.1f,%.1fx%.1f]",
			desc, ext, strings.Join(causes, "+"),
			normZero(a.X), normZero(a.Y), cleanDim(a.W), cleanDim(a.H),
		))
	}
	out := "clipping-ancestors=" + strings.Join(parts, " -> ")
	more := s.ClipAncestorsMore + (len(s.ClipAncestors) - limit)
	if more > 0 {
		out += fmt.Sprintf(" (+%d more)", more)
	}
	return out
}

func formatStackingLine(s inspectState, scrub func(string) string) string {
	var parts []string
	if s.SelfStacking != nil {
		if s.SelfStacking.Creates {
			reasons := cleanStackReasons(s.SelfStacking.Reasons)
			reasonStr := "context"
			if len(reasons) > 0 {
				reasonStr = strings.Join(reasons, "+")
			}
			parts = append(parts, fmt.Sprintf("self=context(%s,z=%s)", reasonStr, cleanZIndex(s.SelfStacking.ZIndex)))
		} else {
			parts = append(parts, fmt.Sprintf("self=none(z=%s)", cleanZIndex(s.SelfStacking.ZIndex)))
		}
	}
	if len(s.StackAncestors) > 0 {
		limit := min(len(s.StackAncestors), maxInspectStackAncestors)
		chain := make([]string, 0, limit)
		for _, a := range s.StackAncestors[:limit] {
			desc := sanitizeElemDesc(a.Desc, scrub)
			reasons := cleanStackReasons(a.Reasons)
			reasonStr := "context"
			if len(reasons) > 0 {
				reasonStr = strings.Join(reasons, "+")
			}
			chain = append(chain, fmt.Sprintf("%s(%s,z=%s)", desc, reasonStr, cleanZIndex(a.ZIndex)))
		}
		anc := strings.Join(chain, " -> ")
		more := s.StackAncestorsMore + (len(s.StackAncestors) - limit)
		if more > 0 {
			anc += fmt.Sprintf(" (+%d more)", more)
		}
		parts = append(parts, "ancestors="+anc)
	}
	if len(parts) == 0 {
		return ""
	}
	return "stacking " + strings.Join(parts, " ")
}

// sourceTable maps stylesheet IDs and script URLs to compact 1-based [sN]
// source indices so URLs appear once and stay strictly bounded.
type sourceTable struct {
	docOrigin string
	scrub     func(string) string
	entries   []sourceEntry
	byKey     map[string]string
	omitted   int
}

type sourceEntry struct {
	id          string
	kind        string
	label       string
	crossOrigin bool
}

func newSourceTable(docOrigin string, scrub func(string) string) *sourceTable {
	if scrub == nil {
		scrub = func(s string) string { return s }
	}
	return &sourceTable{
		docOrigin: normalizeOrigin(docOrigin),
		scrub:     scrub,
		byKey:     map[string]string{},
	}
}

func normalizeOrigin(raw string) string {
	if raw == "" || raw == "null" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

func (st *sourceTable) addStyleSheet(sheetID string, headers map[string]cdp.StyleSheetHeader, origin string) string {
	if origin == "user-agent" {
		return "[ua]"
	}
	if sheetID == "" {
		return "[s?]"
	}
	key := "sheet:" + sheetID
	if id, ok := st.byKey[key]; ok {
		return id
	}
	hdr, ok := headers[sheetID]
	if !ok {
		return "[s?]"
	}
	if hdr.Origin == "user-agent" {
		return "[ua]"
	}
	kind := "stylesheet"
	label := ""
	crossOrigin := false
	switch {
	case hdr.IsConstructed:
		kind = "constructed-style"
	case hdr.IsInline:
		kind = "inline-style"
		if hdr.SourceURL != "" {
			label = formatSourceURL(hdr.SourceURL, st.scrub)
		}
	case hdr.SourceURL != "":
		label = formatSourceURL(hdr.SourceURL, st.scrub)
		if sheetOrigin := normalizeOrigin(hdr.SourceURL); sheetOrigin != "" && st.docOrigin != "" && sheetOrigin != st.docOrigin {
			crossOrigin = true
		}
	default:
		kind = "stylesheet"
		label = "(inline or unnamed)"
	}
	return st.assign(key, kind, label, crossOrigin)
}

func (st *sourceTable) addScript(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	label := formatSourceURL(rawURL, st.scrub)
	key := "script:" + label
	if id, ok := st.byKey[key]; ok {
		return id
	}
	crossOrigin := false
	if scOrigin := normalizeOrigin(rawURL); scOrigin != "" && st.docOrigin != "" && scOrigin != st.docOrigin {
		crossOrigin = true
	}
	return st.assign(key, "script", label, crossOrigin)
}

func (st *sourceTable) assign(key, kind, label string, crossOrigin bool) string {
	if len(st.entries) >= maxInspectSources {
		st.omitted++
		return "[s+]"
	}
	id := fmt.Sprintf("[s%d]", len(st.entries)+1)
	st.byKey[key] = id
	st.entries = append(st.entries, sourceEntry{
		id:          id,
		kind:        kind,
		label:       label,
		crossOrigin: crossOrigin,
	})
	return id
}

func (st *sourceTable) formatLines() []string {
	if len(st.entries) == 0 {
		return nil
	}
	lines := make([]string, 0, len(st.entries)+2)
	lines = append(lines, "sources:")
	for _, e := range st.entries {
		line := "  " + e.id + " " + e.kind
		if e.label != "" {
			line += " " + e.label
		}
		if e.crossOrigin {
			line += " [cross-origin]"
		}
		lines = append(lines, line)
	}
	if st.omitted > 0 {
		lines = append(lines, fmt.Sprintf("  (+%d more sources omitted)", st.omitted))
	}
	return lines
}

func formatSourceURL(raw string, scrub func(string) string) string {
	if (raw == "about:srcdoc" || raw == "about:blank") && scrub(raw) == raw {
		return raw
	}
	return capText(collapse(debugURL(raw, scrub)), maxInspectSourceURLLen)
}

func formatRangeRef(src string, r cdp.CSSRange) string {
	if r.StartLine > 0 {
		if r.StartColumn > 0 {
			return fmt.Sprintf("%s:%d:%d", src, r.StartLine, r.StartColumn)
		}
		return fmt.Sprintf("%s:%d", src, r.StartLine)
	}
	return src
}

type rawDecl struct {
	prop          string
	value         string
	important     bool
	implicit      bool
	viaShorthand  string
	pendingReason string
	rng           cdp.CSSRange
	order         int
}

func extractStyleDecls(st cdp.CSSStyle) (decls []rawDecl, hasAllShorthand bool) {
	seenRange := make(map[string]bool, len(st.Properties))
	for i, p := range st.Properties {
		if p.Disabled || !p.ParsedOK || !p.HasRange {
			continue
		}
		name := normalizeCSSProp(p.Name)
		if name == "all" {
			hasAllShorthand = true
			decls = append(decls, rawDecl{
				prop:          "all",
				value:         p.Value,
				important:     p.Important,
				implicit:      p.Implicit,
				viaShorthand:  "all",
				pendingReason: "shorthand-all",
				rng:           p.Range,
				order:         i,
			})
			continue
		}
		if len(p.LonghandProperties) > 0 {
			for _, lh := range p.LonghandProperties {
				lhName := normalizeCSSProp(lh.Name)
				seenRange[lhName] = true
				val := lh.Value
				pending := ""
				if strings.TrimSpace(val) == "" {
					val = p.Value
					pending = "shorthand-var"
				}
				decls = append(decls, rawDecl{
					prop:          lhName,
					value:         val,
					important:     p.Important || lh.Important,
					implicit:      p.Implicit,
					viaShorthand:  name,
					pendingReason: pending,
					rng:           p.Range,
					order:         i,
				})
			}
			continue
		}
		if targets := knownShorthandLonghands(name); len(targets) > 0 {
			for _, t := range targets {
				seenRange[t] = true
				decls = append(decls, rawDecl{
					prop:          t,
					value:         p.Value,
					important:     p.Important,
					implicit:      p.Implicit,
					viaShorthand:  name,
					pendingReason: "shorthand-var",
					rng:           p.Range,
					order:         i,
				})
			}
			continue
		}
		seenRange[name] = true
		decls = append(decls, rawDecl{
			prop:      name,
			value:     p.Value,
			important: p.Important,
			implicit:  p.Implicit,
			rng:       p.Range,
			order:     i,
		})
	}
	for i, p := range st.Properties {
		if p.Disabled || !p.ParsedOK || p.HasRange {
			continue
		}
		name := normalizeCSSProp(p.Name)
		if name == "all" {
			hasAllShorthand = true
			decls = append(decls, rawDecl{
				prop:          "all",
				value:         p.Value,
				important:     p.Important,
				implicit:      p.Implicit,
				viaShorthand:  "all",
				pendingReason: "shorthand-all",
				rng:           p.Range,
				order:         i,
			})
			continue
		}
		if len(p.LonghandProperties) > 0 {
			for _, lh := range p.LonghandProperties {
				lhName := normalizeCSSProp(lh.Name)
				if seenRange[lhName] {
					continue
				}
				val := lh.Value
				pending := ""
				if strings.TrimSpace(val) == "" {
					val = p.Value
					pending = "shorthand-var"
				}
				decls = append(decls, rawDecl{
					prop:          lhName,
					value:         val,
					important:     p.Important || lh.Important,
					implicit:      p.Implicit,
					viaShorthand:  name,
					pendingReason: pending,
					rng:           p.Range,
					order:         i,
				})
			}
			continue
		}
		if seenRange[name] {
			continue
		}
		if targets := knownShorthandLonghands(name); len(targets) > 0 {
			for _, t := range targets {
				if seenRange[t] {
					continue
				}
				decls = append(decls, rawDecl{
					prop:          t,
					value:         p.Value,
					important:     p.Important,
					implicit:      p.Implicit,
					viaShorthand:  name,
					pendingReason: "shorthand-var",
					rng:           p.Range,
					order:         i,
				})
			}
			continue
		}
		decls = append(decls, rawDecl{
			prop:      name,
			value:     p.Value,
			important: p.Important,
			implicit:  p.Implicit,
			rng:       p.Range,
			order:     i,
		})
	}
	return decls, hasAllShorthand
}

func knownShorthandLonghands(shorthand string) []string {
	switch shorthand {
	case "padding":
		return []string{"padding-top", "padding-right", "padding-bottom", "padding-left"}
	case "margin":
		return []string{"margin-top", "margin-right", "margin-bottom", "margin-left"}
	case "inset":
		return []string{"top", "right", "bottom", "left"}
	case "overflow":
		return []string{"overflow-x", "overflow-y"}
	case "gap":
		return []string{"row-gap", "column-gap"}
	case "flex":
		return []string{"flex-grow", "flex-shrink", "flex-basis"}
	case "flex-flow":
		return []string{"flex-direction", "flex-wrap"}
	case "grid-column":
		return []string{"grid-column-start", "grid-column-end"}
	case "grid-row":
		return []string{"grid-row-start", "grid-row-end"}
	case "grid-area":
		return []string{"grid-row-start", "grid-column-start", "grid-row-end", "grid-column-end"}
	case "border":
		return []string{
			"border-top-width", "border-right-width", "border-bottom-width", "border-left-width",
			"border-top-style", "border-right-style", "border-bottom-style", "border-left-style",
			"border-top-color", "border-right-color", "border-bottom-color", "border-left-color",
		}
	case "border-width":
		return []string{"border-top-width", "border-right-width", "border-bottom-width", "border-left-width"}
	case "border-style":
		return []string{"border-top-style", "border-right-style", "border-bottom-style", "border-left-style"}
	case "border-color":
		return []string{"border-top-color", "border-right-color", "border-bottom-color", "border-left-color"}
	case "border-top":
		return []string{"border-top-width", "border-top-style", "border-top-color"}
	case "border-right":
		return []string{"border-right-width", "border-right-style", "border-right-color"}
	case "border-bottom":
		return []string{"border-bottom-width", "border-bottom-style", "border-bottom-color"}
	case "border-left":
		return []string{"border-left-width", "border-left-style", "border-left-color"}
	case "background":
		return []string{"background-color", "background-image"}
	case "place-items":
		return []string{"align-items", "justify-items"}
	case "place-content":
		return []string{"align-content", "justify-content"}
	case "place-self":
		return []string{"align-self", "justify-self"}
	case "font":
		return []string{"font-size", "font-family", "font-weight", "line-height"}
	default:
		return nil
	}
}

type ruleInfo struct {
	id         string // [r1], [r2], ... (only for direct element matched rules)
	loc        string // [s1]:5:3
	selector   string
	spec       cdp.CSSSpecificity
	hasSpec    bool
	isLayered  bool
	layerName  string
	layerRank  int
	hasScope   bool
	conditions []string
}

type cascadeCandidate struct {
	prop           string
	value          string
	important      bool
	implicit       bool
	viaShorthand   string
	pendingReason  string
	sourceKind     string // "inline", "attr", "rule", "ua"
	ruleID         string // e.g. "[r2]" for direct rules, "" for inherited/inline/attr
	loc            string // e.g. "[s1]:5:3", "[inline]", "[attr]", "[ua]"
	selector       string
	spec           cdp.CSSSpecificity
	hasSpec        bool
	isLayered      bool
	layerName      string
	layerRank      int
	hasScope       bool
	ruleIdx        int
	declOrder      int
	orderTruncated bool
	ancestorDist   int // 0 = direct element, 1 = parent, 2 = grandparent, ...
}

func (c cascadeCandidate) tier() int {
	switch {
	case c.sourceKind == "ua" && c.important:
		return 8
	case c.sourceKind == "inline" && c.important:
		return 7
	case c.sourceKind == "rule" && c.isLayered && c.important:
		return 6
	case c.sourceKind == "rule" && !c.isLayered && c.important:
		return 5
	case c.sourceKind == "inline":
		return 4
	case c.sourceKind == "rule" && !c.isLayered:
		return 3
	case c.sourceKind == "rule" && c.isLayered:
		return 2
	case c.sourceKind == "attr":
		return 1
	default:
		return 0 // ua normal
	}
}

// compareCandidates returns +1 if a beats b, -1 if b beats a, and 0 if ambiguous.
func compareCandidates(a, b cascadeCandidate) (int, string) {
	ta, tb := a.tier(), b.tier()
	if ta != tb {
		if ta > tb {
			return 1, ""
		}
		return -1, ""
	}
	// The layer identity or the highest matched specificity may be missing.
	// This only affects competition between rules in the same tier.
	if a.ruleIdx != b.ruleIdx && (a.orderTruncated || b.orderTruncated) {
		return 0, "cascade-truncated"
	}
	// Same tier: check layer rank for layered author rules.
	switch ta {
	case 6: // layered !important: LOWER layer rank wins (reversed order).
		if a.layerRank != b.layerRank {
			if a.layerRank < b.layerRank {
				return 1, ""
			}
			return -1, ""
		}
	case 2: // layered normal: HIGHER layer rank wins.
		if a.layerRank != b.layerRank {
			if a.layerRank > b.layerRank {
				return 1, ""
			}
			return -1, ""
		}
	}
	// Same tier & same layer: compare specificity for author rules.
	if a.sourceKind == "rule" && b.sourceKind == "rule" && a.ruleIdx != b.ruleIdx {
		if a.hasSpec && b.hasSpec {
			if sc := compareSpec(a.spec, b.spec); sc != 0 {
				return sc, ""
			}
		} else if a.important && b.important {
			return 0, "specificity-unavailable"
		}
	}
	if a.ruleIdx != b.ruleIdx {
		if a.ruleIdx > b.ruleIdx {
			return 1, ""
		}
		return -1, ""
	}
	if a.declOrder != b.declOrder {
		if a.declOrder > b.declOrder {
			return 1, ""
		}
		return -1, ""
	}
	return 0, ""
}

func compareSpec(a, b cdp.CSSSpecificity) int {
	if c := cmp.Compare(a.A, b.A); c != 0 {
		return c
	}
	if c := cmp.Compare(a.B, b.B); c != 0 {
		return c
	}
	return cmp.Compare(a.C, b.C)
}

func computeLayerRanks(rules []cdp.CSSRuleMatch) (ranks []int, names []string, layered []bool, ambiguous bool) {
	ranks = make([]int, len(rules))
	names = make([]string, len(rules))
	layered = make([]bool, len(rules))
	seen := map[string]int{}
	prevKey := ""
	seenUnlayered := false
	nextRank := 0
	for i, rm := range rules {
		r := rm.Rule
		if r.Origin == "user-agent" {
			continue
		}
		if len(r.Layers) == 0 {
			seenUnlayered = true
			prevKey = ""
			continue
		}
		layered[i] = true
		if seenUnlayered {
			ambiguous = true
		}
		var keyParts, dispParts []string
		for _, l := range r.Layers {
			if l.Text != "" {
				keyParts = append(keyParts, l.Text)
				dispParts = append(dispParts, l.Text)
			} else if l.StyleSheetID != "" && l.Range.StartLine > 0 {
				keyParts = append(keyParts, fmt.Sprintf("@anon:%s:%d:%d", l.StyleSheetID, l.Range.StartLine, l.Range.StartColumn))
				dispParts = append(dispParts, "(anonymous)")
			} else {
				ambiguous = true
				keyParts = append(keyParts, "@anon:unknown")
				dispParts = append(dispParts, "(anonymous)")
			}
		}
		key := strings.Join(keyParts, ".")
		names[i] = strings.Join(dispParts, ".")
		if key != prevKey {
			if existing, ok := seen[key]; ok {
				ambiguous = true
				ranks[i] = existing
			} else {
				seen[key] = nextRank
				ranks[i] = nextRank
				nextRank++
			}
			prevKey = key
		} else {
			ranks[i] = seen[key]
		}
	}
	return ranks, names, layered, ambiguous
}

func matchedSelectorSummary(rm cdp.CSSRuleMatch) (selText string, rng cdp.CSSRange, spec cdp.CSSSpecificity, hasSpec bool) {
	r := rm.Rule
	var matchedTexts []string
	for _, idx := range rm.MatchingSelectors {
		if idx < 0 || idx >= len(r.Selectors) {
			continue
		}
		s := r.Selectors[idx]
		if s.Text != "" {
			matchedTexts = append(matchedTexts, s.Text)
		}
		if rng.StartLine == 0 && s.Range.StartLine > 0 {
			rng = s.Range
		}
		if s.Specificity != nil {
			if !hasSpec || compareSpec(*s.Specificity, spec) > 0 {
				spec = *s.Specificity
				hasSpec = true
			}
		}
	}
	if len(matchedTexts) > 0 {
		selText = strings.Join(matchedTexts, ", ")
	} else {
		selText = r.SelectorText
		if len(r.Selectors) == 1 && r.Selectors[0].Specificity != nil {
			spec = *r.Selectors[0].Specificity
			hasSpec = true
		}
		if rng.StartLine == 0 && len(r.Selectors) > 0 {
			rng = r.Selectors[0].Range
		}
	}
	if rng.StartLine == 0 {
		rng = r.Style.Range
	}
	if len(r.NestingSelectors) > 0 && selText != "" {
		selText = strings.Join(r.NestingSelectors, " ") + " " + selText
	}
	return selText, rng, spec, hasSpec && !rm.OrderTruncated
}

type resolvedProperty struct {
	prop        string
	computed    string
	hasComputed bool
	winner      *cascadeCandidate
	overridden  []cascadeCandidate
	uncertain   string
	candidates  []cascadeCandidate
	hasAuthor   bool
	hasCompete  bool
	allImplicit bool
}

type cascadeAnalysis struct {
	rules       []ruleInfo
	rulesHidden int
	props       []resolvedProperty
	propsHidden int
	computed    []string
}

func analyzeCascade(
	ms cdp.MatchedStylesResult,
	state inspectState,
	requestedProps []string,
	sources *sourceTable,
	scrub func(string) string,
) cascadeAnalysis {
	if scrub == nil {
		scrub = func(s string) string { return s }
	}
	var out cascadeAnalysis

	// Build @property inheritance overrides.
	propInherits := map[string]bool{}
	for _, pr := range ms.PropertyRules {
		if pr.Inherits != nil {
			propInherits[pr.Name] = *pr.Inherits
		}
	}

	// Process direct matched rules and layer ranks.
	layerRanks, layerNames, isLayered, layerAmbig := computeLayerRanks(ms.MatchedCSSRules)
	directByProp := map[string][]cascadeCandidate{}
	directHasAll := false
	// An omitted declaration can override a retained candidate, or supply
	// a direct value where we would otherwise look for an inherited one.
	directTruncated := ms.RulesTruncated ||
		(ms.InlineStyle != nil && ms.InlineStyle.Truncated) ||
		(ms.AttributesStyle != nil && ms.AttributesStyle.Truncated)

	allDirectRules := make([]ruleInfo, 0, len(ms.MatchedCSSRules))
	authorRuleNum := 0
	for i, rm := range ms.MatchedCSSRules {
		r := rm.Rule
		directTruncated = directTruncated || r.Style.Truncated
		srcID := sources.addStyleSheet(r.StyleSheetID, ms.StyleSheets, r.Origin)
		selText, selRng, spec, hasSpec := matchedSelectorSummary(rm)
		cleanSel := sanitizeCSSSelector(selText, scrub)
		var conds []string
		for _, m := range r.Media {
			conds = append(conds, "@media "+sanitizeCSSCondition(m, scrub))
		}
		for _, sp := range r.Supports {
			conds = append(conds, "@supports "+sanitizeCSSCondition(sp, scrub))
		}
		for _, cq := range r.ContainerQueries {
			conds = append(conds, "@container "+sanitizeCSSCondition(cq, scrub))
		}
		for _, sc := range r.Scopes {
			conds = append(conds, "@scope "+sanitizeCSSCondition(sc, scrub))
		}
		ri := ruleInfo{
			loc:        formatRangeRef(srcID, selRng),
			selector:   cleanSel,
			spec:       spec,
			hasSpec:    hasSpec,
			isLayered:  isLayered[i],
			layerName:  sanitizeCSSCondition(layerNames[i], scrub),
			layerRank:  layerRanks[i],
			hasScope:   len(r.Scopes) > 0,
			conditions: conds,
		}
		if r.Origin != "user-agent" {
			authorRuleNum++
			ri.id = fmt.Sprintf("[r%d]", authorRuleNum)
			allDirectRules = append(allDirectRules, ri)
		}
		decls, hasAll := extractStyleDecls(r.Style)
		if hasAll {
			directHasAll = true
		}
		srcKind := "rule"
		if r.Origin == "user-agent" {
			srcKind = "ua"
		}
		for _, d := range decls {
			loc := ri.loc
			if d.rng.StartLine > 0 {
				loc = formatRangeRef(srcID, d.rng)
			}
			directByProp[d.prop] = append(directByProp[d.prop], cascadeCandidate{
				prop:           d.prop,
				value:          d.value,
				important:      d.important,
				implicit:       d.implicit,
				viaShorthand:   d.viaShorthand,
				pendingReason:  d.pendingReason,
				sourceKind:     srcKind,
				ruleID:         ri.id,
				loc:            loc,
				selector:       ri.selector,
				spec:           ri.spec,
				hasSpec:        ri.hasSpec,
				isLayered:      ri.isLayered,
				layerName:      ri.layerName,
				layerRank:      ri.layerRank,
				hasScope:       ri.hasScope,
				ruleIdx:        i,
				orderTruncated: rm.OrderTruncated,
				declOrder:      d.order,
			})
		}
	}

	if ms.AttributesStyle != nil {
		decls, hasAll := extractStyleDecls(*ms.AttributesStyle)
		if hasAll {
			directHasAll = true
		}
		for _, d := range decls {
			directByProp[d.prop] = append(directByProp[d.prop], cascadeCandidate{
				prop:          d.prop,
				value:         d.value,
				important:     d.important,
				implicit:      d.implicit,
				viaShorthand:  d.viaShorthand,
				pendingReason: d.pendingReason,
				sourceKind:    "attr",
				loc:           "[attr]",
				declOrder:     d.order,
			})
		}
	}

	if ms.InlineStyle != nil {
		decls, hasAll := extractStyleDecls(*ms.InlineStyle)
		if hasAll {
			directHasAll = true
		}
		for _, d := range decls {
			directByProp[d.prop] = append(directByProp[d.prop], cascadeCandidate{
				prop:          d.prop,
				value:         d.value,
				important:     d.important,
				implicit:      d.implicit,
				viaShorthand:  d.viaShorthand,
				pendingReason: d.pendingReason,
				sourceKind:    "inline",
				loc:           "[inline]",
				declOrder:     d.order,
			})
		}
	}

	// Keep the highest-priority author rules up to maxInspectRules.
	if len(allDirectRules) > maxInspectRules {
		out.rulesHidden = len(allDirectRules) - maxInspectRules
		out.rules = allDirectRules[out.rulesHidden:]
	} else {
		out.rules = allDirectRules
	}

	// Pre-extract inherited candidates per ancestor level.
	inhLevels := make([]inheritedLevelData, 0, len(ms.Inherited))
	for idx, entry := range ms.Inherited {
		dist := idx + 1
		lvl := inheritedLevelData{
			byProp:         map[string][]cascadeCandidate{},
			rulesTruncated: entry.RulesTruncated || (entry.InlineStyle != nil && entry.InlineStyle.Truncated),
		}
		lRanks, lNames, lLayered, lAmbig := computeLayerRanks(entry.MatchedCSSRules)
		lvl.layerAmbig = lAmbig
		for ri, rm := range entry.MatchedCSSRules {
			r := rm.Rule
			lvl.rulesTruncated = lvl.rulesTruncated || r.Style.Truncated
			srcID := sources.addStyleSheet(r.StyleSheetID, ms.StyleSheets, r.Origin)
			selText, selRng, spec, hasSpec := matchedSelectorSummary(rm)
			cleanSel := sanitizeCSSSelector(selText, scrub)
			decls, hasAll := extractStyleDecls(r.Style)
			if hasAll {
				lvl.hasAll = true
			}
			srcKind := "rule"
			if r.Origin == "user-agent" {
				srcKind = "ua"
			}
			for _, d := range decls {
				rng := selRng
				if d.rng.StartLine > 0 {
					rng = d.rng
				}
				lvl.byProp[d.prop] = append(lvl.byProp[d.prop], cascadeCandidate{
					prop:           d.prop,
					value:          d.value,
					important:      d.important,
					implicit:       d.implicit,
					viaShorthand:   d.viaShorthand,
					pendingReason:  d.pendingReason,
					sourceKind:     srcKind,
					loc:            formatRangeRef(srcID, rng),
					selector:       cleanSel,
					spec:           spec,
					hasSpec:        hasSpec,
					isLayered:      lLayered[ri],
					layerName:      sanitizeCSSCondition(lNames[ri], scrub),
					layerRank:      lRanks[ri],
					hasScope:       len(r.Scopes) > 0,
					ruleIdx:        ri,
					orderTruncated: rm.OrderTruncated,
					declOrder:      d.order,
					ancestorDist:   dist,
				})
			}
		}
		if entry.InlineStyle != nil {
			decls, hasAll := extractStyleDecls(*entry.InlineStyle)
			if hasAll {
				lvl.hasAll = true
			}
			for _, d := range decls {
				lvl.byProp[d.prop] = append(lvl.byProp[d.prop], cascadeCandidate{
					prop:          d.prop,
					value:         d.value,
					important:     d.important,
					implicit:      d.implicit,
					viaShorthand:  d.viaShorthand,
					pendingReason: d.pendingReason,
					sourceKind:    "inline",
					loc:           fmt.Sprintf("[inline ancestor-%d]", dist),
					declOrder:     d.order,
					ancestorDist:  dist,
				})
			}
		}
		inhLevels = append(inhLevels, lvl)
	}

	// A missing outer ancestor matters only if inheritance reaches it.
	if ms.InheritedTruncated {
		inhLevels = append(inhLevels, inheritedLevelData{rulesTruncated: true})
	}

	resolveOne := func(prop string) resolvedProperty {
		rp := resolvedProperty{prop: prop}
		if comp, ok := ms.Computed[prop]; ok {
			rp.computed = comp
			rp.hasComputed = true
		}

		// Large declaration blocks retain only selected custom properties.
		// A declaration elsewhere cannot prove a winner for an omitted token.
		if ms.RetainedTokens != nil && strings.HasPrefix(prop, "--") && !ms.RetainedTokens[prop] {
			rp.uncertain = "cascade-truncated"
			return rp
		}
		cands := directByProp[prop]
		missingRegistration := ms.PropertyRulesTruncated && strings.HasPrefix(prop, "--")
		if _, known := propInherits[prop]; known {
			missingRegistration = false
		}
		if len(cands) > 0 {
			rp.allImplicit = true
			for _, c := range cands {
				if c.sourceKind != "ua" {
					rp.hasAuthor = true
				}
				if !c.implicit {
					rp.allImplicit = false
				}
			}
			winner, losers, unc := pickWinner(cands, layerAmbig, directHasAll, directTruncated)
			if unc != "" {
				rp.uncertain = unc
				rp.candidates = cands
				rp.hasCompete = len(cands) > 1
				return rp
			}
			// Check if winning value explicitly delegates to inheritance (inherit, or unset on inheritable property).
			wVal := strings.TrimSpace(strings.ToLower(winner.value))
			inh, inhKnown := isInheritable(prop, propInherits)
			if wVal == "unset" && missingRegistration {
				rp.uncertain = "cascade-truncated"
				rp.candidates = cands
				return rp
			}
			if wVal == "inherit" || (wVal == "unset" && inhKnown && inh) {
				// Still keep direct rule as context, and look up inherited source if available.
				if inhCand, inhLosers, inhUnc := resolveInherited(prop, inhLevels); inhUnc != "" {
					rp.uncertain = inhUnc
					rp.candidates = append([]cascadeCandidate{winner}, losers...)
					rp.hasCompete = true
					return rp
				} else if inhCand != nil {
					rp.winner = inhCand
					rp.overridden = append(losers, inhLosers...)
					rp.hasCompete = len(rp.overridden) > 0
					return rp
				}
			}
			// Cross-check static winner against computed value for canonical keyword properties.
			if rp.hasComputed && !strings.HasPrefix(prop, "--") {
				if mismatch := checkComputedMismatch(prop, winner.value, rp.computed, state); mismatch != "" {
					if state.ActiveAnimations {
						rp.uncertain = "active-animation"
					} else {
						rp.uncertain = mismatch
					}
					rp.candidates = append([]cascadeCandidate{winner}, losers...)
					rp.hasCompete = true
					return rp
				}
			}
			rp.winner = &winner
			rp.overridden = losers
			rp.hasCompete = len(losers) > 0
			return rp
		}

		// No direct declaration on the element: check truncation, `all` shorthand, and inheritance.
		if directTruncated || missingRegistration {
			rp.uncertain = "cascade-truncated"
			return rp
		}
		if directHasAll && affectedByAll(prop) {
			rp.uncertain = "shorthand-all"
			rp.candidates = directByProp["all"]
			rp.hasAuthor = hasAuthorDecl(directByProp["all"])
			return rp
		}

		// Check inheritance.
		inh, inhKnown := isInheritable(prop, propInherits)
		if !inhKnown {
			// Check if any ancestor declared it; if so, report uncertainty rather than guessing.
			for _, lvl := range inhLevels {
				if lvl.rulesTruncated {
					rp.uncertain = "cascade-truncated"
					return rp
				}
				if len(lvl.byProp[prop]) > 0 {
					rp.uncertain = "inheritance-unknown"
					rp.candidates = lvl.byProp[prop]
					rp.hasAuthor = true
					return rp
				}
			}
			return rp
		}
		if !inh {
			return rp
		}
		inhWinner, inhLosers, inhUnc := resolveInherited(prop, inhLevels)
		if inhUnc != "" {
			rp.uncertain = inhUnc
			rp.candidates = inhLosers
			rp.hasAuthor = true
			return rp
		}
		if inhWinner != nil {
			rp.winner = inhWinner
			rp.overridden = inhLosers
			rp.hasAuthor = inhWinner.sourceKind != "ua"
			rp.hasCompete = len(inhLosers) > 0
		}
		return rp
	}

	// Determine which properties to resolve and report.
	var selected []string
	seenSelected := map[string]bool{}
	addProp := func(p string) {
		if p == "" || seenSelected[p] {
			return
		}
		seenSelected[p] = true
		selected = append(selected, p)
	}

	hasPropEvidence := func(p string) bool {
		if _, ok := ms.Computed[p]; ok {
			return true
		}
		if len(directByProp[p]) > 0 {
			return true
		}
		for _, lvl := range inhLevels {
			if len(lvl.byProp[p]) > 0 {
				return true
			}
		}
		return false
	}

	if len(requestedProps) > 0 {
		for _, p := range requestedProps {
			if len(directByProp[p]) == 0 {
				if longhands := knownShorthandLonghands(p); len(longhands) > 0 {
					for _, lh := range longhands {
						if len(selected) >= maxInspectCascadeProps {
							break
						}
						addProp(lh)
					}
					continue
				}
			}
			if len(selected) >= maxInspectCascadeProps {
				break
			}
			addProp(p)
		}
		// Also include custom properties referenced via var(--*) in requested properties
		// when defined in computed styles or direct/inherited declarations.
		for i := 0; i < len(selected) && len(selected) < maxInspectCascadeProps; i++ {
			rp := resolveOne(selected[i])
			for _, ref := range referencedCustomProps(rp) {
				if len(selected) >= maxInspectCascadeProps {
					break
				}
				if hasPropEvidence(ref) {
					addProp(ref)
				}
			}
		}
		for _, p := range selected {
			out.props = append(out.props, resolveOne(p))
		}
		out.computed = formatComputedSummary(ms.Computed, selected, out.props, state, scrub)
		return out
	}

	// Default property selection: gather all authored/inline/key-inherited properties,
	// resolve them, then rank by diagnostic value so bounds keep the most useful facts.
	candidateProps := map[string]bool{}
	for p, cands := range directByProp {
		if p == "all" {
			continue
		}
		for _, c := range cands {
			if c.sourceKind != "ua" {
				candidateProps[p] = true
				break
			}
		}
	}
	// Include key inheritable properties if declared on any ancestor.
	for _, p := range keyInheritedDefaultProps {
		if candidateProps[p] {
			continue
		}
		for _, lvl := range inhLevels {
			if hasAuthorDecl(lvl.byProp[p]) {
				candidateProps[p] = true
				break
			}
		}
	}
	// Resolve initial set and pull in any referenced var(--*) custom properties.
	resolvedMap := map[string]resolvedProperty{}
	var varQueue []string
	for p := range candidateProps {
		rp := resolveOne(p)
		if rp.allImplicit && !rp.hasCompete && rp.uncertain == "" && !keyDiagnosticProps[p] {
			continue
		}
		resolvedMap[p] = rp
		varQueue = append(varQueue, referencedCustomProps(rp)...)
	}
	for len(varQueue) > 0 && len(resolvedMap) < 64 {
		vp := varQueue[0]
		varQueue = varQueue[1:]
		if _, ok := resolvedMap[vp]; ok {
			continue
		}
		if !hasPropEvidence(vp) {
			continue
		}
		rp := resolveOne(vp)
		resolvedMap[vp] = rp
		varQueue = append(varQueue, referencedCustomProps(rp)...)
	}

	ranked := make([]resolvedProperty, 0, len(resolvedMap))
	for _, rp := range resolvedMap {
		ranked = append(ranked, rp)
	}
	slices.SortFunc(ranked, func(a, b resolvedProperty) int {
		if c := cmp.Compare(propPriority(b), propPriority(a)); c != 0 {
			return c
		}
		return cmp.Compare(a.prop, b.prop)
	})

	if len(ranked) > maxInspectCascadeProps {
		out.propsHidden = len(ranked) - maxInspectCascadeProps
		out.props = ranked[:maxInspectCascadeProps]
	} else {
		out.props = ranked
	}
	out.computed = formatComputedSummary(ms.Computed, nil, out.props, state, scrub)
	return out
}

type inheritedLevelData struct {
	byProp         map[string][]cascadeCandidate
	layerAmbig     bool
	rulesTruncated bool
	hasAll         bool
}

func affectedByAll(prop string) bool {
	return !strings.HasPrefix(prop, "--") && prop != "direction" && prop != "unicode-bidi"
}

func resolveInherited(prop string, levels []inheritedLevelData) (*cascadeCandidate, []cascadeCandidate, string) {
	var winner *cascadeCandidate
	var losers []cascadeCandidate
	for _, lvl := range levels {
		cands := lvl.byProp[prop]
		if len(cands) == 0 {
			if winner == nil {
				if lvl.rulesTruncated {
					return nil, nil, "cascade-truncated"
				}
				if lvl.hasAll && affectedByAll(prop) {
					return nil, lvl.byProp["all"], "shorthand-all"
				}
			}
			continue
		}
		if winner == nil {
			w, l, unc := pickWinner(cands, lvl.layerAmbig, lvl.hasAll, lvl.rulesTruncated)
			if unc != "" {
				return nil, cands, unc
			}
			if strings.TrimSpace(strings.ToLower(w.value)) == "inherit" {
				losers = append(losers, l...)
				continue
			}
			wc := w
			winner = &wc
			losers = append(losers, l...)
		} else {
			losers = append(losers, cands...)
		}
	}
	return winner, losers, ""
}

func pickWinner(cands []cascadeCandidate, layerAmbig, hasAll, truncated bool) (cascadeCandidate, []cascadeCandidate, string) {
	if len(cands) == 0 {
		return cascadeCandidate{}, nil, ""
	}
	if truncated {
		return cascadeCandidate{}, nil, "cascade-truncated"
	}
	if hasAll && affectedByAll(cands[0].prop) {
		return cascadeCandidate{}, nil, "shorthand-all"
	}
	if len(cands) > 1 {
		hasLayered := false
		hasScope := false
		for _, c := range cands {
			if c.isLayered {
				hasLayered = true
			}
			if c.hasScope {
				hasScope = true
			}
			v := strings.TrimSpace(strings.ToLower(c.value))
			if v == "revert" || v == "revert-layer" {
				return cascadeCandidate{}, nil, "revert-keyword"
			}
		}
		if layerAmbig && hasLayered {
			return cascadeCandidate{}, nil, "layer-order-ambiguous"
		}
		if hasScope {
			return cascadeCandidate{}, nil, "scope-proximity"
		}
	} else {
		v := strings.TrimSpace(strings.ToLower(cands[0].value))
		if v == "revert" || v == "revert-layer" {
			return cascadeCandidate{}, nil, "revert-keyword"
		}
	}

	// Sort candidates highest priority first using compareCandidates.
	ordered := slices.Clone(cands)
	ambigReason := ""
	for i := 0; i < len(ordered); i++ {
		for j := i + 1; j < len(ordered); j++ {
			cmpRes, reason := compareCandidates(ordered[i], ordered[j])
			if reason != "" {
				ambigReason = reason
			}
			if cmpRes < 0 {
				ordered[i], ordered[j] = ordered[j], ordered[i]
			}
		}
	}
	if ambigReason != "" {
		return cascadeCandidate{}, nil, ambigReason
	}
	winner := ordered[0]
	losers := ordered[1:]
	if len(losers) > 0 && winner.pendingReason != "" {
		return cascadeCandidate{}, nil, winner.pendingReason
	}
	return winner, losers, ""
}

var (
	keyInheritedDefaultProps = []string{
		"color", "visibility", "pointer-events", "cursor", "font-size",
	}
	keyDiagnosticProps = map[string]bool{
		"display": true, "visibility": true, "opacity": true, "pointer-events": true,
		"position": true, "z-index": true, "top": true, "right": true, "bottom": true, "left": true,
		"box-sizing": true, "width": true, "height": true, "min-width": true, "min-height": true,
		"max-width": true, "max-height": true,
		"margin-top": true, "margin-right": true, "margin-bottom": true, "margin-left": true,
		"padding-top": true, "padding-right": true, "padding-bottom": true, "padding-left": true,
		"border-top-width": true, "border-right-width": true, "border-bottom-width": true, "border-left-width": true,
		"overflow-x": true, "overflow-y": true, "clip-path": true, "transform": true,
		"isolation": true, "contain": true, "content-visibility": true,
		"flex-direction": true, "flex-wrap": true, "justify-content": true, "align-items": true, "align-content": true,
		"flex-grow": true, "flex-shrink": true, "flex-basis": true, "align-self": true, "order": true,
		"grid-template-columns": true, "grid-template-rows": true,
		"grid-column-start": true, "grid-column-end": true, "grid-row-start": true, "grid-row-end": true,
		"justify-self": true, "row-gap": true, "column-gap": true,
		"color": true, "background-color": true, "font-size": true, "cursor": true,
	}
	knownInheritedProps = map[string]bool{
		"color": true, "visibility": true, "pointer-events": true, "cursor": true,
		"font-family": true, "font-size": true, "font-weight": true, "font-style": true,
		"font-variant": true, "line-height": true, "letter-spacing": true, "word-spacing": true,
		"text-align": true, "text-indent": true, "text-transform": true, "white-space": true,
		"word-break": true, "overflow-wrap": true, "direction": true, "writing-mode": true,
		"list-style-type": true, "list-style-position": true, "quotes": true,
		"border-collapse": true, "border-spacing": true, "caption-side": true, "empty-cells": true,
		"tab-size": true, "orphans": true, "widows": true, "text-shadow": true,
		"caret-color": true, "accent-color": true, "color-scheme": true, "user-select": true,
	}
	knownNonInheritedProps = map[string]bool{
		"display": true, "opacity": true, "position": true, "z-index": true,
		"top": true, "right": true, "bottom": true, "left": true,
		"box-sizing": true, "width": true, "height": true, "min-width": true, "min-height": true,
		"max-width": true, "max-height": true,
		"margin-top": true, "margin-right": true, "margin-bottom": true, "margin-left": true,
		"padding-top": true, "padding-right": true, "padding-bottom": true, "padding-left": true,
		"border-top-width": true, "border-right-width": true, "border-bottom-width": true, "border-left-width": true,
		"border-top-style": true, "border-right-style": true, "border-bottom-style": true, "border-left-style": true,
		"border-top-color": true, "border-right-color": true, "border-bottom-color": true, "border-left-color": true,
		"border-radius": true, "background-color": true, "background-image": true,
		"overflow-x": true, "overflow-y": true, "clip-path": true, "transform": true,
		"isolation": true, "contain": true, "content-visibility": true, "will-change": true,
		"flex-direction": true, "flex-wrap": true, "justify-content": true, "align-items": true, "align-content": true,
		"flex-grow": true, "flex-shrink": true, "flex-basis": true, "align-self": true, "order": true,
		"grid-template-columns": true, "grid-template-rows": true, "grid-auto-flow": true,
		"grid-column-start": true, "grid-column-end": true, "grid-row-start": true, "grid-row-end": true,
		"justify-items": true, "justify-self": true, "row-gap": true, "column-gap": true,
		"float": true, "clear": true, "vertical-align": true, "outline-width": true, "outline-style": true, "outline-color": true,
	}
	strictKeywordProps = map[string]bool{
		"visibility": true, "pointer-events": true, "position": true, "box-sizing": true,
		"overflow-x": true, "overflow-y": true, "flex-direction": true, "flex-wrap": true,
		"content-visibility": true, "isolation": true, "z-index": true,
	}
)

func isInheritable(prop string, propRules map[string]bool) (inheritable, known bool) {
	if strings.HasPrefix(prop, "--") {
		if v, ok := propRules[prop]; ok {
			return v, true
		}
		return true, true
	}
	if knownInheritedProps[prop] {
		return true, true
	}
	if knownNonInheritedProps[prop] {
		return false, true
	}
	return false, false
}

func checkComputedMismatch(prop, winnerVal, computedVal string, state inspectState) string {
	if !strictKeywordProps[prop] {
		return ""
	}
	w := strings.TrimSpace(strings.ToLower(winnerVal))
	c := strings.TrimSpace(strings.ToLower(computedVal))
	if w == "" || c == "" || strings.Contains(w, "var(") || strings.Contains(w, "calc(") {
		return ""
	}
	switch w {
	case "inherit", "initial", "unset", "revert", "revert-layer":
		return ""
	}
	// Overflow can coerce visible -> auto when the opposite axis is non-visible.
	if (prop == "overflow-x" || prop == "overflow-y") && w == "visible" && (c == "auto" || c == "clip") {
		return ""
	}
	// Static elements compute z-index to auto even if declared; flex/grid items still honor z-index.
	if prop == "z-index" && c == "auto" && state.Position == "static" && state.FlexItem == nil && state.GridItem == nil {
		return ""
	}
	if w != c {
		return "computed-mismatch"
	}
	return ""
}

func hasAuthorDecl(cands []cascadeCandidate) bool {
	for _, c := range cands {
		if c.sourceKind != "ua" {
			return true
		}
	}
	return false
}

func referencedCustomProps(rp resolvedProperty) []string {
	var out []string
	seen := map[string]bool{}
	scan := func(val string) {
		for _, name := range cdp.CSSVarReferences(val) {
			if !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	if rp.winner != nil {
		scan(rp.winner.value)
	}
	for _, c := range rp.candidates {
		scan(c.value)
	}
	return out
}

func propPriority(rp resolvedProperty) int {
	score := 0
	if rp.uncertain != "" {
		score += 400
	}
	if rp.hasCompete && !rp.allImplicit {
		score += 300
	}
	if strings.HasPrefix(rp.prop, "--") {
		score += 220
	}
	if keyDiagnosticProps[rp.prop] {
		score += 180
	}
	if rp.hasAuthor && !rp.allImplicit {
		score += 100
	}
	// De-prioritize non-top sides of 4-sided shorthands when they have no competition
	// so padding/margin/border expansions don't crowd out other properties.
	if !rp.hasCompete && rp.uncertain == "" && rp.winner != nil && rp.winner.viaShorthand != "" {
		if strings.HasSuffix(rp.prop, "-right") || strings.HasSuffix(rp.prop, "-bottom") || strings.HasSuffix(rp.prop, "-left") ||
			strings.HasSuffix(rp.prop, "-right-width") || strings.HasSuffix(rp.prop, "-bottom-width") || strings.HasSuffix(rp.prop, "-left-width") ||
			strings.HasSuffix(rp.prop, "-style") || strings.HasSuffix(rp.prop, "-color") {
			score -= 90
		}
	}
	return score
}

func formatComputedSummary(
	computed map[string]string,
	requestedProps []string,
	resolved []resolvedProperty,
	state inspectState,
	scrub func(string) string,
) []string {
	if len(computed) == 0 {
		return nil
	}
	var keys []string
	seen := map[string]bool{}
	add := func(k string) {
		if seen[k] {
			return
		}
		if _, ok := computed[k]; !ok {
			return
		}
		seen[k] = true
		keys = append(keys, k)
	}
	if len(requestedProps) > 0 {
		for _, p := range requestedProps {
			add(p)
		}
	} else {
		for _, p := range []string{"box-sizing", "width", "height"} {
			add(p)
		}
		if state.Position != "" && state.Position != "static" {
			for _, p := range []string{"top", "right", "bottom", "left"} {
				if v := computed[p]; v != "" && v != "auto" {
					add(p)
				}
			}
		}
		for _, p := range []string{"color", "background-color", "font-size"} {
			add(p)
		}
	}
	for _, rp := range resolved {
		if strings.HasPrefix(rp.prop, "--") {
			add(rp.prop)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	var pairs []string
	for _, k := range keys {
		if len(pairs) >= 16 {
			break
		}
		pairs = append(pairs, fmt.Sprintf("%s=%s", sanitizeCSSPropName(k, scrub), sanitizeCSSValue(k, computed[k], scrub)))
	}
	return []string{"computed " + strings.Join(pairs, " ")}
}

func formatCascadeLines(analysis cascadeAnalysis, scrub func(string) string) []string {
	var lines []string
	if len(analysis.computed) > 0 {
		lines = append(lines, analysis.computed...)
	}
	if len(analysis.rules) > 0 {
		lines = append(lines, "rules:")
		for _, r := range analysis.rules {
			line := fmt.Sprintf("  %s %s %s", r.id, r.loc, r.selector)
			if r.hasSpec {
				line += fmt.Sprintf(" spec=(%d,%d,%d)", r.spec.A, r.spec.B, r.spec.C)
			}
			if r.isLayered {
				line += " layer=" + r.layerName
			}
			if len(r.conditions) > 0 {
				line += " [" + strings.Join(r.conditions, ", ") + "]"
			}
			lines = append(lines, line)
		}
		if analysis.rulesHidden > 0 {
			lines = append(lines, fmt.Sprintf("  (+%d more matched rules omitted)", analysis.rulesHidden))
		}
	}
	if len(analysis.props) > 0 {
		lines = append(lines, "cascade:")
		for _, rp := range analysis.props {
			var b strings.Builder
			b.WriteString("  ")
			b.WriteString(sanitizeCSSPropName(rp.prop, scrub))
			b.WriteString(":")
			if rp.hasComputed {
				b.WriteString(" computed=")
				b.WriteString(sanitizeCSSValue(rp.prop, rp.computed, scrub))
			} else {
				b.WriteString(" computed=none")
			}
			switch {
			case rp.uncertain != "":
				b.WriteString(" | uncertain=")
				b.WriteString(rp.uncertain)
				if len(rp.candidates) > 0 {
					b.WriteString(" | candidates: ")
					limit := min(len(rp.candidates), maxInspectOverriddenPerProp)
					parts := make([]string, 0, limit)
					for _, c := range rp.candidates[:limit] {
						parts = append(parts, formatCandidate(c, scrub))
					}
					b.WriteString(strings.Join(parts, "; "))
					if more := len(rp.candidates) - limit; more > 0 {
						fmt.Fprintf(&b, " (+%d more)", more)
					}
				}
			case rp.winner != nil:
				b.WriteString(" | winner=")
				b.WriteString(formatCandidate(*rp.winner, scrub))
				if len(rp.overridden) > 0 {
					b.WriteString(" | overridden: ")
					limit := min(len(rp.overridden), maxInspectOverriddenPerProp)
					parts := make([]string, 0, limit)
					for _, c := range rp.overridden[:limit] {
						parts = append(parts, formatCandidate(c, scrub))
					}
					b.WriteString(strings.Join(parts, "; "))
					if more := len(rp.overridden) - limit; more > 0 {
						fmt.Fprintf(&b, " (+%d more)", more)
					}
				}
			default:
				b.WriteString(" | winner=initial/ua")
			}
			lines = append(lines, b.String())
		}
		if analysis.propsHidden > 0 {
			lines = append(lines, fmt.Sprintf("  (+%d more properties omitted)", analysis.propsHidden))
		}
	}
	return lines
}

func formatCandidate(c cascadeCandidate, scrub func(string) string) string {
	var b strings.Builder
	if c.ruleID != "" {
		b.WriteString(c.ruleID)
		b.WriteByte(' ')
	}
	b.WriteString(c.loc)
	b.WriteByte(' ')
	b.WriteString(sanitizeCSSValue(c.prop, c.value, scrub))
	if c.important {
		b.WriteString(" !important")
	}
	var tags []string
	if c.selector != "" {
		tags = append(tags, c.selector)
	}
	if c.hasSpec {
		tags = append(tags, fmt.Sprintf("spec=%d,%d,%d", c.spec.A, c.spec.B, c.spec.C))
	}
	if c.isLayered {
		tags = append(tags, "layer="+c.layerName)
	}
	if c.viaShorthand != "" {
		tags = append(tags, "via "+sanitizeCSSPropName(c.viaShorthand, scrub))
	}
	if c.ancestorDist > 0 {
		tags = append(tags, fmt.Sprintf("inherited(ancestor-%d)", c.ancestorDist))
	}
	if len(tags) > 0 {
		b.WriteString(" (")
		b.WriteString(strings.Join(tags, ", "))
		b.WriteByte(')')
	}
	return b.String()
}

type listenerLocKey struct {
	typ        string
	useCapture bool
	once       bool
	passive    bool
	scriptID   string
	line       int
	col        int
}

type listenerLocGroup struct {
	key   listenerLocKey
	count int
}

func formatListenerLocationsLines(
	res cdp.EventListenersResult,
	scriptURLs map[string]string,
	scriptPartial bool,
	sources *sourceTable,
	scrub func(string) string,
) []string {
	if len(res.Listeners) == 0 {
		return nil
	}
	hasAnyLoc := false
	groups := make([]listenerLocGroup, 0, len(res.Listeners))
	index := make(map[listenerLocKey]int, len(res.Listeners))
	for _, l := range res.Listeners {
		if l.Line > 0 || l.ScriptID != "" {
			hasAnyLoc = true
		}
		k := listenerLocKey{
			typ:        l.Type,
			useCapture: l.UseCapture,
			once:       l.Once,
			passive:    l.Passive,
			scriptID:   l.ScriptID,
			line:       l.Line,
			col:        l.Column,
		}
		if i, ok := index[k]; ok {
			groups[i].count++
			continue
		}
		index[k] = len(groups)
		groups = append(groups, listenerLocGroup{key: k, count: 1})
	}
	if !hasAnyLoc {
		return nil
	}
	slices.SortFunc(groups, func(a, b listenerLocGroup) int {
		if c := cmp.Compare(a.key.typ, b.key.typ); c != 0 {
			return c
		}
		if c := cmpBool(a.key.useCapture, b.key.useCapture); c != 0 {
			return c
		}
		if c := cmpBool(a.key.once, b.key.once); c != 0 {
			return c
		}
		if c := cmpBool(a.key.passive, b.key.passive); c != 0 {
			return c
		}
		if c := cmp.Compare(a.key.line, b.key.line); c != 0 {
			return c
		}
		if c := cmp.Compare(a.key.col, b.key.col); c != 0 {
			return c
		}
		return cmp.Compare(a.key.scriptID, b.key.scriptID)
	})

	shown := min(len(groups), maxInspectListenerLocs)
	lines := make([]string, 0, shown+2)
	lines = append(lines, "listener-locations:")
	for _, g := range groups[:shown] {
		label := formatListenerGroup(listenerGroup{
			key: listenerKey{
				typ:        g.key.typ,
				useCapture: g.key.useCapture,
				once:       g.key.once,
				passive:    g.key.passive,
			},
			count: g.count,
		})
		loc := "unavailable"
		if rawURL := scriptURLs[g.key.scriptID]; rawURL != "" {
			srcID := sources.addScript(rawURL)
			if srcID != "" {
				loc = formatRangeRef(srcID, cdp.CSSRange{StartLine: g.key.line, StartColumn: g.key.col})
			} else {
				loc = formatSourceURL(rawURL, scrub)
				if g.key.line > 0 {
					if g.key.col > 0 {
						loc = fmt.Sprintf("%s:%d:%d", loc, g.key.line, g.key.col)
					} else {
						loc = fmt.Sprintf("%s:%d", loc, g.key.line)
					}
				}
			}
		} else if g.key.line > 0 {
			if g.key.col > 0 {
				loc = fmt.Sprintf("line %d:%d (source unavailable)", g.key.line, g.key.col)
			} else {
				loc = fmt.Sprintf("line %d (source unavailable)", g.key.line)
			}
		}
		lines = append(lines, fmt.Sprintf("  %s @ %s", label, loc))
	}
	var notes []string
	if more := len(groups) - shown; more > 0 {
		notes = append(notes, fmt.Sprintf("+%d more", more))
	}
	if scriptPartial {
		notes = append(notes, "script list truncated")
	}
	if len(notes) > 0 {
		lines = append(lines, "  ("+strings.Join(notes, ", ")+")")
	}
	return lines
}

// formatInspectDevTools assembles all DevTools-only inspect sections within
// maxInspectDevToolsChars, always keeping style, layout and direct-listeners.
func formatInspectDevTools(
	state inspectState,
	inIframe bool,
	bm *cdp.BoxModel,
	bmAttempted bool,
	ms *cdp.MatchedStylesResult,
	requestedProps []string,
	listeners cdp.EventListenersResult,
	listenersLine string,
	scriptURLs map[string]string,
	scriptPartial bool,
	scrub func(string) string,
) string {
	if scrub == nil {
		scrub = func(s string) string { return s }
	}
	sources := newSourceTable(state.DocOrigin, scrub)

	// Mandatory baseline DevTools lines (preserved for backwards compatibility).
	required := []string{
		formatStyleLine(state),
		formatLayoutLine(state, inIframe),
	}
	if bmAttempted {
		required = append(required, formatBoxModelLine(bm, state))
	}
	required = append(required, listenersLine)

	// Optional extended diagnostic lines.
	var extended []string
	extended = append(extended, formatFlexGridLines(state, scrub)...)
	if clipLine := formatClippingAncestorsLine(state, scrub); clipLine != "" {
		extended = append(extended, clipLine)
	}
	if stackLine := formatStackingLine(state, scrub); stackLine != "" {
		extended = append(extended, stackLine)
	}

	var cascadeLines []string
	if ms != nil {
		analysis := analyzeCascade(*ms, state, requestedProps, sources, scrub)
		cascadeLines = formatCascadeLines(analysis, scrub)
		if ms.Partial {
			cascadeLines = append(cascadeLines, "cascade-note: partial (some stylesheets, rules, or properties exceeded limits)")
		}
	} else if len(requestedProps) > 0 {
		cascadeLines = []string{"cascade: unavailable"}
	}

	listenerLocLines := formatListenerLocationsLines(listeners, scriptURLs, scriptPartial, sources, scrub)
	sourceLines := sources.formatLines()

	extended = append(extended, sourceLines...)
	extended = append(extended, cascadeLines...)
	extended = append(extended, listenerLocLines...)

	var b strings.Builder
	used := 0
	for i, line := range required {
		if i > 0 {
			b.WriteByte('\n')
			used++
		}
		b.WriteString(line)
		used += utf8.RuneCountInString(line)
	}

	const omissionReserve = 64
	omitted := 0
	for i, line := range extended {
		need := utf8.RuneCountInString(line) + 1
		if used+need+omissionReserve > maxInspectDevToolsChars {
			omitted = len(extended) - i
			break
		}
		b.WriteByte('\n')
		b.WriteString(line)
		used += need
	}
	if omitted > 0 {
		fmt.Fprintf(&b, "\n... (%d more inspection lines omitted; pass properties to focus)", omitted)
	}
	return b.String()
}

func sanitizeCSSPropName(raw string, scrub func(string) string) string {
	if scrub == nil {
		scrub = func(s string) string { return s }
	}
	s := scrub(fence.StripInvisible(scrub(raw)))
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return "(unknown)"
	}
	if cssSecretPattern.MatchString(s) {
		return "[redacted]"
	}
	s = scrub(s)
	return capText(s, maxInspectPropNameLen)
}

func sanitizeCSSValue(prop, raw string, scrub func(string) string) string {
	if scrub == nil {
		scrub = func(s string) string { return s }
	}
	s := scrub(fence.StripInvisible(scrub(raw)))
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return "(empty)"
	}
	if prop == "content" && s != "none" && s != "normal" {
		return "[string]"
	}
	s = cssURLPattern.ReplaceAllString(s, "url([omitted])")
	if cssSecretPattern.MatchString(s) {
		return "[redacted]"
	}
	s = scrub(s)
	return capText(s, maxInspectValueLen)
}

func sanitizeCSSSelector(raw string, scrub func(string) string) string {
	if scrub == nil {
		scrub = func(s string) string { return s }
	}
	s := scrub(fence.StripInvisible(scrub(raw)))
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return "(unknown)"
	}
	if cssSecretPattern.MatchString(s) {
		return "[selector redacted]"
	}
	s = scrub(s)
	return capText(s, maxInspectSelectorLen)
}

func sanitizeCSSCondition(raw string, scrub func(string) string) string {
	if scrub == nil {
		scrub = func(s string) string { return s }
	}
	s := scrub(fence.StripInvisible(scrub(raw)))
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return "(anonymous)"
	}
	if cssSecretPattern.MatchString(s) {
		return "[redacted]"
	}
	s = scrub(s)
	return capText(s, 48)
}

func sanitizeElemDesc(raw string, scrub func(string) string) string {
	if scrub == nil {
		scrub = func(s string) string { return s }
	}
	s := scrub(fence.StripInvisible(scrub(raw)))
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return "element"
	}
	if cssSecretPattern.MatchString(s) {
		return "[element]"
	}
	s = scrub(s)
	return capText(s, maxInspectDescLen)
}

func sanitizeCSSKeywordish(raw string, scrub func(string) string, maxLen int) string {
	if scrub == nil {
		scrub = func(s string) string { return s }
	}
	s := scrub(fence.StripInvisible(scrub(raw)))
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return "unknown"
	}
	s = cssURLPattern.ReplaceAllString(s, "url([omitted])")
	if cssSecretPattern.MatchString(s) {
		return "[redacted]"
	}
	s = scrub(s)
	return capText(s, maxLen)
}

func sanitizeCSSTrackList(raw string, scrub func(string) string) string {
	return sanitizeCSSKeywordish(raw, scrub, maxInspectTrackLen)
}

func sanitizeCSSNumber(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "unknown"
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return "other"
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func sanitizeCSSInt(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "unknown"
	}
	n, err := strconv.ParseInt(s, 10, 32)
	if err != nil {
		return "other"
	}
	return strconv.FormatInt(n, 10)
}
