package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	maxStyleEventWireBytes   = 64 << 10
	maxStyleSheetHeaders     = 128
	maxStyleURLBytes         = 2 << 10
	maxMatchedRules          = 64
	maxInheritedLevels       = 8
	maxInheritedRulesLevel   = 32
	maxStyleProperties       = 64
	maxComputedProperties    = 1024
	maxCSSPropertyValueBytes = 4 << 10
	maxCSSSelectorBytes      = 1 << 10
	maxCSSSelectorsPerRule   = 32
	maxCSSPropertyRules      = 64
	maxScriptIDsLookup       = 32
	maxScriptParsedEvents    = 1024
	inspectDisableTimeout    = 1500 * time.Millisecond
)

// WithInspectCSS authorizes only the fixed read-only CSS, box-model, and
// script-location inspection helpers on a short-lived diagnostic connection.
// Generic Call still rejects every domain enable and banned method.
func WithInspectCSS(base *AllowList) *AllowList {
	if base == nil {
		return nil
	}
	a := *base
	a.inspectCSS = true
	return &a
}

// BoxModel is the content, padding, border, and margin quads returned by
// DOM.getBoxModel for one element.
type BoxModel struct {
	Content []float64
	Padding []float64
	Border  []float64
	Margin  []float64
	Width   int
	Height  int
}

// BoxModel reads one element's content, padding, border, and margin boxes
// via DOM.getBoxModel on an inspectCSS-authorized connection.
func (t *Target) BoxModel(ctx context.Context, backendNodeID int64) (BoxModel, error) {
	if t == nil || t.c == nil || t.SessionID == "" || backendNodeID <= 0 || t.c.allow == nil || !t.c.allow.inspectCSS {
		return BoxModel{}, fmt.Errorf("cdp: %w: %w: box model diagnostics unavailable", ErrNotSent, ErrNotAllowed)
	}
	raw, err := json.Marshal(map[string]any{"backendNodeId": backendNodeID})
	if err != nil {
		return BoxModel{}, err
	}
	var r struct {
		Model struct {
			Content []float64 `json:"content"`
			Padding []float64 `json:"padding"`
			Border  []float64 `json:"border"`
			Margin  []float64 `json:"margin"`
			Width   int       `json:"width"`
			Height  int       `json:"height"`
		} `json:"model"`
	}
	if err := t.c.send(ctx, t.SessionID, "DOM.getBoxModel", raw, &r); err != nil {
		return BoxModel{}, WorldGone(err)
	}
	if !validQuad(r.Model.Content) || !validQuad(r.Model.Padding) || !validQuad(r.Model.Border) || !validQuad(r.Model.Margin) {
		return BoxModel{}, errors.New("cdp: malformed box model")
	}
	return BoxModel{
		Content: r.Model.Content,
		Padding: r.Model.Padding,
		Border:  r.Model.Border,
		Margin:  r.Model.Margin,
		Width:   r.Model.Width,
		Height:  r.Model.Height,
	}, nil
}

func validQuad(q []float64) bool {
	if len(q) != 8 {
		return false
	}
	for _, v := range q {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	return true
}

// StyleSheetHeader holds bounded metadata from CSS.styleSheetAdded.
type StyleSheetHeader struct {
	ID            string
	FrameID       string
	SourceURL     string
	Origin        string
	IsInline      bool
	IsConstructed bool
	Disabled      bool
	StartLine     int // 1-based; 0 if unavailable
	StartColumn   int // 1-based; 0 if unavailable
}

// CSSSpecificity is Blink's (a, b, c) specificity tuple for one selector.
type CSSSpecificity struct {
	A int
	B int
	C int
}

// CSSRange holds a 1-based start line and column (0 if unavailable).
type CSSRange struct {
	StartLine   int
	StartColumn int
}

// CSSLayer describes one enclosing @layer block on a rule.
type CSSLayer struct {
	Text         string
	StyleSheetID string
	Range        CSSRange
}

// CSSLonghand is one expanded longhand entry of a shorthand declaration.
type CSSLonghand struct {
	Name      string
	Value     string
	Important bool
}

// CSSProperty is one parsed declaration inside a style block.
type CSSProperty struct {
	Name               string
	Value              string
	Important          bool
	Implicit           bool
	Disabled           bool
	ParsedOK           bool
	HasRange           bool
	Range              CSSRange
	LonghandProperties []CSSLonghand
}

// CSSStyle is one style declaration block (inline, attribute, or rule).
type CSSStyle struct {
	StyleSheetID string
	Properties   []CSSProperty
	Range        CSSRange
	Truncated    bool
}

// CSSSelector is one selector inside a rule's selector list.
type CSSSelector struct {
	Text        string
	Range       CSSRange
	Specificity *CSSSpecificity
}

// CSSRule is one matched CSS rule with its metadata and declarations.
type CSSRule struct {
	StyleSheetID     string
	Origin           string
	SelectorText     string
	Selectors        []CSSSelector
	NestingSelectors []string
	Layers           []CSSLayer
	Media            []string
	Supports         []string
	ContainerQueries []string
	Scopes           []string
	Style            CSSStyle
}

// CSSRuleMatch pairs a rule with the indices in Selectors that matched.
type CSSRuleMatch struct {
	Rule              CSSRule
	MatchingSelectors []int
	OrderTruncated    bool // missing matched selector or incomplete layer identity
}

// CSSInheritedEntry holds matched styles for one ancestor level (0 = parent).
type CSSInheritedEntry struct {
	InlineStyle     *CSSStyle
	MatchedCSSRules []CSSRuleMatch
	RulesTruncated  bool
}

// CSSPropertyRule records @property inheritance metadata for a custom property.
type CSSPropertyRule struct {
	Name     string
	Inherits *bool
}

// MatchedStylesResult is the bounded CSS cascade and computed-style read for
// one DOM element.
type MatchedStylesResult struct {
	StyleSheets            map[string]StyleSheetHeader
	InlineStyle            *CSSStyle
	AttributesStyle        *CSSStyle
	MatchedCSSRules        []CSSRuleMatch
	Inherited              []CSSInheritedEntry
	PropertyRules          []CSSPropertyRule
	Computed               map[string]string
	Partial                bool
	RulesTruncated         bool
	SheetsTruncated        bool
	RetainedTokens         map[string]bool // nil unless oversized blocks were filtered
	InheritedTruncated     bool
	PropertyRulesTruncated bool
}

type styleSheetCollector struct {
	session   string
	sheets    map[string]StyleSheetHeader
	truncated bool
}

func (s *styleSheetCollector) record(data []byte) {
	if len(data) > maxStyleEventWireBytes {
		s.truncated = true
		return
	}
	var ev struct {
		SessionID string `json:"sessionId"`
		Params    struct {
			Header struct {
				StyleSheetID  string `json:"styleSheetId"`
				FrameID       string `json:"frameId"`
				SourceURL     string `json:"sourceURL"`
				Origin        string `json:"origin"`
				IsInline      bool   `json:"isInline"`
				IsConstructed bool   `json:"isConstructed"`
				Disabled      bool   `json:"disabled"`
				StartLine     *int   `json:"startLine"`
				StartColumn   *int   `json:"startColumn"`
			} `json:"header"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &ev) != nil {
		s.truncated = true
		return
	}
	if ev.SessionID != s.session {
		return
	}
	h := ev.Params.Header
	if h.StyleSheetID == "" || len(h.StyleSheetID) > maxListenerScriptID {
		return
	}
	if _, exists := s.sheets[h.StyleSheetID]; !exists && len(s.sheets) >= maxStyleSheetHeaders {
		s.truncated = true
		return
	}
	srcURL := h.SourceURL
	if len(srcURL) > maxStyleURLBytes {
		srcURL = ""
		s.truncated = true
	}
	s.sheets[h.StyleSheetID] = StyleSheetHeader{
		ID:            h.StyleSheetID,
		FrameID:       h.FrameID,
		SourceURL:     srcURL,
		Origin:        h.Origin,
		IsInline:      h.IsInline,
		IsConstructed: h.IsConstructed,
		Disabled:      h.Disabled,
		StartLine:     oneBased(h.StartLine),
		StartColumn:   oneBased(h.StartColumn),
	}
}

type scriptCollector struct {
	session   string
	want      map[string]bool
	urls      map[string]string
	seen      int
	truncated bool
}

func (s *scriptCollector) record(data []byte) {
	if len(data) > maxStyleEventWireBytes {
		s.truncated = true
		return
	}
	if s.seen >= maxScriptParsedEvents {
		s.truncated = true
		return
	}
	s.seen++
	var ev struct {
		SessionID string `json:"sessionId"`
		Params    struct {
			ScriptID string `json:"scriptId"`
			URL      string `json:"url"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &ev) != nil {
		s.truncated = true
		return
	}
	if ev.SessionID != s.session || !s.want[ev.Params.ScriptID] {
		return
	}
	if len(ev.Params.URL) > maxStyleURLBytes {
		s.truncated = true
		return
	}
	if ev.Params.URL != "" {
		s.urls[ev.Params.ScriptID] = ev.Params.URL
	}
}

// MatchedStyles briefly enables DOM and CSS on t, reads stylesheet headers,
// matched rules, inherited rules, and computed styles for one element, and
// disables both domains before returning. Nothing is mutated or persisted.
func (t *Target) MatchedStyles(ctx context.Context, backendNodeID int64, objectID string, requested ...string) (MatchedStylesResult, error) {
	if t == nil || t.c == nil || t.SessionID == "" || backendNodeID <= 0 {
		return MatchedStylesResult{}, fmt.Errorf("cdp: %w: %w: style diagnostics unavailable", ErrNotSent, ErrNotAllowed)
	}
	c := t.c
	c.mu.Lock()
	if c.allow == nil || !c.allow.inspectCSS || c.styles != nil || c.err != nil {
		c.mu.Unlock()
		return MatchedStylesResult{}, fmt.Errorf("cdp: %w: %w: style diagnostics unavailable", ErrNotSent, ErrNotAllowed)
	}
	if objectID != "" && !c.trusted[objKey{t.SessionID, objectID}] {
		c.mu.Unlock()
		return MatchedStylesResult{}, fmt.Errorf("cdp: %w: %w: style diagnostics on untrusted object", ErrNotSent, ErrNotAllowed)
	}
	collector := &styleSheetCollector{
		session: t.SessionID,
		sheets:  map[string]StyleSheetHeader{},
	}
	c.styles = collector
	c.mu.Unlock()

	var domEnabled, cssEnabled bool
	defer func() {
		c.mu.Lock()
		if c.styles == collector {
			c.styles = nil
		}
		closed := c.err != nil
		c.mu.Unlock()
		if closed {
			return
		}
		if cssEnabled {
			dctx, cancel := context.WithTimeout(context.Background(), inspectDisableTimeout)
			_ = c.send(dctx, t.SessionID, "CSS.disable", []byte("{}"), nil)
			cancel()
		}
		if domEnabled {
			dctx, cancel := context.WithTimeout(context.Background(), inspectDisableTimeout)
			_ = c.send(dctx, t.SessionID, "DOM.disable", []byte("{}"), nil)
			cancel()
		}
	}()

	if err := c.send(ctx, t.SessionID, "DOM.enable", []byte("{}"), nil); err != nil {
		return MatchedStylesResult{}, WorldGone(err)
	}
	domEnabled = true

	if err := c.send(ctx, t.SessionID, "CSS.enable", []byte("{}"), nil); err != nil {
		return MatchedStylesResult{}, WorldGone(err)
	}
	cssEnabled = true

	if err := c.send(ctx, t.SessionID, "DOM.getDocument", []byte(`{"depth":0,"pierce":false}`), nil); err != nil {
		return MatchedStylesResult{}, WorldGone(err)
	}

	nodeID, err := t.resolveFrontendNode(ctx, backendNodeID, objectID)
	if err != nil {
		return MatchedStylesResult{}, err
	}

	nodeParams, err := json.Marshal(map[string]any{"nodeId": nodeID})
	if err != nil {
		return MatchedStylesResult{}, err
	}

	var rawMatched wireMatchedStyles
	if err := c.send(ctx, t.SessionID, "CSS.getMatchedStylesForNode", nodeParams, &rawMatched); err != nil {
		return MatchedStylesResult{}, WorldGone(err)
	}

	var rawComputed struct {
		ComputedStyle []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"computedStyle"`
	}
	if err := c.send(ctx, t.SessionID, "CSS.getComputedStyleForNode", nodeParams, &rawComputed); err != nil {
		return MatchedStylesResult{}, WorldGone(err)
	}

	res := decodeMatchedStyles(rawMatched, requested...)
	res.Computed = make(map[string]string, min(len(rawComputed.ComputedStyle), maxComputedProperties))
	for i, prop := range rawComputed.ComputedStyle {
		if i >= maxComputedProperties {
			res.Partial = true
			break
		}
		if prop.Name == "" || len(prop.Name) > 128 || len(prop.Value) > maxCSSPropertyValueBytes {
			res.Partial = true
			continue
		}
		res.Computed[prop.Name] = prop.Value
	}

	c.mu.Lock()
	res.StyleSheets = make(map[string]StyleSheetHeader, len(collector.sheets))
	for k, v := range collector.sheets {
		res.StyleSheets[k] = v
	}
	if collector.truncated {
		res.SheetsTruncated = true
		res.Partial = true
	}
	c.mu.Unlock()
	return res, nil
}

func (t *Target) resolveFrontendNode(ctx context.Context, backendNodeID int64, objectID string) (int64, error) {
	pushParams, err := json.Marshal(map[string]any{"backendNodeIds": []int64{backendNodeID}})
	if err != nil {
		return 0, err
	}
	var pushed struct {
		NodeIDs []int64 `json:"nodeIds"`
	}
	pushErr := t.c.send(ctx, t.SessionID, "DOM.pushNodesByBackendIdsToFrontend", pushParams, &pushed)
	if pushErr == nil && len(pushed.NodeIDs) > 0 && pushed.NodeIDs[0] > 0 {
		return pushed.NodeIDs[0], nil
	}
	if objectID != "" {
		reqParams, err := json.Marshal(map[string]any{"objectId": objectID})
		if err != nil {
			return 0, err
		}
		var req struct {
			NodeID int64 `json:"nodeId"`
		}
		if err := t.c.send(ctx, t.SessionID, "DOM.requestNode", reqParams, &req); err == nil && req.NodeID > 0 {
			return req.NodeID, nil
		}
	}
	if pushErr != nil {
		return 0, WorldGone(pushErr)
	}
	return 0, &Error{Method: "DOM.pushNodesByBackendIdsToFrontend", Message: "node not found in document"}
}

// ScriptLocations briefly enables Debugger (without pausing, breakpoints, or
// reading script sources) to resolve URLs for the requested script IDs from
// Debugger.scriptParsed events, then disables Debugger before returning.
func (t *Target) ScriptLocations(ctx context.Context, scriptIDs []string) (map[string]string, bool, error) {
	if t == nil || t.c == nil || t.SessionID == "" {
		return nil, false, fmt.Errorf("cdp: %w: %w: script locations unavailable", ErrNotSent, ErrNotAllowed)
	}
	want := map[string]bool{}
	partial := false
	for _, id := range scriptIDs {
		if id == "" || len(id) > maxListenerScriptID {
			continue
		}
		if len(want) >= maxScriptIDsLookup {
			partial = true
			break
		}
		want[id] = true
	}
	if len(want) == 0 {
		return nil, false, nil
	}
	c := t.c
	c.mu.Lock()
	if c.allow == nil || !c.allow.inspectCSS || c.scripts != nil || c.err != nil {
		c.mu.Unlock()
		return nil, false, fmt.Errorf("cdp: %w: %w: script locations unavailable", ErrNotSent, ErrNotAllowed)
	}
	collector := &scriptCollector{
		session: t.SessionID,
		want:    want,
		urls:    map[string]string{},
	}
	c.scripts = collector
	c.mu.Unlock()

	var dbgEnabled bool
	defer func() {
		c.mu.Lock()
		if c.scripts == collector {
			c.scripts = nil
		}
		closed := c.err != nil
		c.mu.Unlock()
		if closed || !dbgEnabled {
			return
		}
		dctx, cancel := context.WithTimeout(context.Background(), inspectDisableTimeout)
		_ = c.send(dctx, t.SessionID, "Debugger.disable", []byte("{}"), nil)
		cancel()
	}()

	if err := c.send(ctx, t.SessionID, "Debugger.enable", []byte(`{"maxScriptsCacheSize":0}`), nil); err != nil {
		return nil, false, WorldGone(err)
	}
	dbgEnabled = true

	c.mu.Lock()
	out := make(map[string]string, len(collector.urls))
	for k, v := range collector.urls {
		out[k] = v
	}
	if collector.truncated {
		partial = true
	}
	c.mu.Unlock()
	return out, partial, nil
}

type wireRange struct {
	StartLine   *int `json:"startLine"`
	StartColumn *int `json:"startColumn"`
}

type wireSpecificity struct {
	A int `json:"a"`
	B int `json:"b"`
	C int `json:"c"`
}

type wireLonghand struct {
	Name      string `json:"name"`
	Value     string `json:"value"`
	Important bool   `json:"important"`
}

type wireCSSProperty struct {
	Name               string         `json:"name"`
	Value              string         `json:"value"`
	Important          bool           `json:"important"`
	Implicit           bool           `json:"implicit"`
	Disabled           bool           `json:"disabled"`
	ParsedOK           *bool          `json:"parsedOk"`
	Range              *wireRange     `json:"range"`
	LonghandProperties []wireLonghand `json:"longhandProperties"`
}

type wireCSSStyle struct {
	StyleSheetID  string            `json:"styleSheetId"`
	CSSProperties []wireCSSProperty `json:"cssProperties"`
	Range         *wireRange        `json:"range"`
}

type wireCSSRule struct {
	StyleSheetID string `json:"styleSheetId"`
	Origin       string `json:"origin"`
	SelectorList struct {
		Text      string `json:"text"`
		Selectors []struct {
			Text        string           `json:"text"`
			Range       *wireRange       `json:"range"`
			Specificity *wireSpecificity `json:"specificity"`
		} `json:"selectors"`
	} `json:"selectorList"`
	NestingSelectors []string `json:"nestingSelectors"`
	Layers           []struct {
		Text         string     `json:"text"`
		StyleSheetID string     `json:"styleSheetId"`
		Range        *wireRange `json:"range"`
	} `json:"layers"`
	Media []struct {
		Text string `json:"text"`
	} `json:"media"`
	Supports []struct {
		Text   string `json:"text"`
		Active *bool  `json:"active"`
	} `json:"supports"`
	ContainerQueries []struct {
		Text string `json:"text"`
	} `json:"containerQueries"`
	Scopes []struct {
		Text string `json:"text"`
	} `json:"scopes"`
	Style wireCSSStyle `json:"style"`
}

type wireRuleMatch struct {
	Rule              wireCSSRule `json:"rule"`
	MatchingSelectors []int       `json:"matchingSelectors"`
}

type wireMatchedStyles struct {
	InlineStyle     *wireCSSStyle   `json:"inlineStyle"`
	AttributesStyle *wireCSSStyle   `json:"attributesStyle"`
	MatchedCSSRules []wireRuleMatch `json:"matchedCSSRules"`
	Inherited       []struct {
		InlineStyle     *wireCSSStyle   `json:"inlineStyle"`
		MatchedCSSRules []wireRuleMatch `json:"matchedCSSRules"`
	} `json:"inherited"`
	CSSPropertyRules []struct {
		PropertyName struct {
			Text string `json:"text"`
		} `json:"propertyName"`
		Style wireCSSStyle `json:"style"`
	} `json:"cssPropertyRules"`
}

func oneBased(v *int) int {
	if v == nil || *v < 0 || *v >= math.MaxInt {
		return 0
	}
	return *v + 1
}

func decodeRange(r *wireRange) (CSSRange, bool) {
	if r == nil {
		return CSSRange{}, false
	}
	cr := CSSRange{
		StartLine:   oneBased(r.StartLine),
		StartColumn: oneBased(r.StartColumn),
	}
	return cr, cr.StartLine > 0 || cr.StartColumn > 0
}

func decodeStyle(w wireCSSStyle) CSSStyle {
	rng, _ := decodeRange(w.Range)
	st := CSSStyle{
		StyleSheetID: w.StyleSheetID,
		Range:        rng,
	}
	props := w.CSSProperties
	if len(props) > maxStyleProperties {
		// Keep the last maxStyleProperties so later authored overrides in the same block survive.
		props = props[len(props)-maxStyleProperties:]
		st.Truncated = true
	}
	st.Properties = make([]CSSProperty, 0, len(props))
	for _, p := range props {
		if p.Name == "" || len(p.Name) > 128 || len(p.Value) > maxCSSPropertyValueBytes {
			st.Truncated = true
			continue
		}
		parsedOK := true
		if p.ParsedOK != nil {
			parsedOK = *p.ParsedOK
		}
		pr, hasRange := decodeRange(p.Range)
		var lhs []CSSLonghand
		if len(p.LonghandProperties) > 0 {
			limit := min(len(p.LonghandProperties), 32)
			lhs = make([]CSSLonghand, 0, limit)
			for _, lh := range p.LonghandProperties[:limit] {
				if lh.Name == "" || len(lh.Name) > 128 || len(lh.Value) > maxCSSPropertyValueBytes {
					st.Truncated = true
					continue
				}
				lhs = append(lhs, CSSLonghand(lh))
			}
			if len(p.LonghandProperties) > limit {
				st.Truncated = true
			}
		}
		st.Properties = append(st.Properties, CSSProperty{
			Name:               p.Name,
			Value:              p.Value,
			Important:          p.Important,
			Implicit:           p.Implicit,
			Disabled:           p.Disabled,
			ParsedOK:           parsedOK,
			HasRange:           hasRange,
			Range:              pr,
			LonghandProperties: lhs,
		})
	}
	return st
}

func decodeRuleMatches(raw []wireRuleMatch, maxRules int) ([]CSSRuleMatch, bool, bool) {
	rulesTrunc := false
	partial := false
	if len(raw) > maxRules {
		// Matched rules arrive in ascending normal cascade order; retain the highest-priority tail.
		raw = raw[len(raw)-maxRules:]
		rulesTrunc = true
		partial = true
	}
	out := make([]CSSRuleMatch, 0, len(raw))
	for _, rm := range raw {
		r := rm.Rule
		st := decodeStyle(r.Style)
		if st.Truncated {
			partial = true
		}
		selText := r.SelectorList.Text
		if len(selText) > maxCSSSelectorBytes {
			selText = selText[:maxCSSSelectorBytes]
			partial = true
		}
		sels := r.SelectorList.Selectors
		if len(sels) > maxCSSSelectorsPerRule {
			sels = sels[:maxCSSSelectorsPerRule]
			partial = true
		}
		decodedSels := make([]CSSSelector, 0, len(sels))
		for _, s := range sels {
			txt := s.Text
			if len(txt) > maxCSSSelectorBytes {
				txt = txt[:maxCSSSelectorBytes]
				partial = true
			}
			sr, _ := decodeRange(s.Range)
			var spec *CSSSpecificity
			if s.Specificity != nil {
				sp := CSSSpecificity{A: s.Specificity.A, B: s.Specificity.B, C: s.Specificity.C}
				spec = &sp
			}
			decodedSels = append(decodedSels, CSSSelector{
				Text:        txt,
				Range:       sr,
				Specificity: spec,
			})
		}
		orderTruncated := false
		var layers []CSSLayer
		for _, l := range r.Layers {
			if len(layers) >= 8 {
				orderTruncated = true
				partial = true
				break
			}
			lr, _ := decodeRange(l.Range)
			txt := l.Text
			if len(txt) > 128 {
				orderTruncated = true
				txt = txt[:128]
				partial = true
			}
			layers = append(layers, CSSLayer{
				Text:         txt,
				StyleSheetID: l.StyleSheetID,
				Range:        lr,
			})
		}
		var media, supports, containers, scopes []string
		for _, m := range r.Media {
			if m.Text != "" && len(media) < 4 {
				media = append(media, clipRaw(m.Text, 128))
			}
		}
		for _, sp := range r.Supports {
			if sp.Active != nil && !*sp.Active {
				continue
			}
			if sp.Text != "" && len(supports) < 4 {
				supports = append(supports, clipRaw(sp.Text, 128))
			}
		}
		for _, cq := range r.ContainerQueries {
			if cq.Text != "" && len(containers) < 4 {
				containers = append(containers, clipRaw(cq.Text, 128))
			}
		}
		for _, sc := range r.Scopes {
			if sc.Text != "" && len(scopes) < 4 {
				scopes = append(scopes, clipRaw(sc.Text, 128))
			}
		}
		var nesting []string
		for _, ns := range r.NestingSelectors {
			if ns != "" && len(nesting) < 4 {
				nesting = append(nesting, clipRaw(ns, 128))
			}
		}
		var matching []int
		for _, idx := range rm.MatchingSelectors {
			if idx >= 0 && idx < len(decodedSels) {
				matching = append(matching, idx)
			} else {
				// The omitted selector could be the most specific match.
				orderTruncated = true
				partial = true
			}
		}
		out = append(out, CSSRuleMatch{
			Rule: CSSRule{
				StyleSheetID:     r.StyleSheetID,
				Origin:           r.Origin,
				SelectorText:     selText,
				Selectors:        decodedSels,
				NestingSelectors: nesting,
				Layers:           layers,
				Media:            media,
				Supports:         supports,
				ContainerQueries: containers,
				Scopes:           scopes,
				Style:            st,
			},
			MatchingSelectors: matching,
			OrderTruncated:    orderTruncated,
		})
	}
	return out, rulesTrunc, partial
}

var cssVarRefPattern = regexp.MustCompile(`var\(\s*(--[a-zA-Z0-9_-]+)`)

// CSSVarReferences is shared by the declaration filter and cascade analysis
// so both follow the same bounded set of var() references.
func CSSVarReferences(value string) []string {
	var names []string
	for _, m := range cssVarRefPattern.FindAllStringSubmatch(value, 4) {
		names = append(names, m[1])
	}
	return names
}

// filterTokenSheets runs before the per-block cap. A large :root token
// dictionary must not crowd out inherited declarations such as color.
// Keep every ordinary declaration (including shorthands and all), requested
// tokens and var() dependencies. decodeStyle still flags real overflow.
func filterTokenSheets(w *wireMatchedStyles, requested []string) map[string]bool {
	var blocks []*wireCSSStyle
	add := func(inline *wireCSSStyle, rules []wireRuleMatch, limit int) {
		if inline != nil {
			blocks = append(blocks, inline)
		}
		for i := max(0, len(rules)-limit); i < len(rules); i++ {
			blocks = append(blocks, &rules[i].Rule.Style)
		}
	}
	add(w.InlineStyle, w.MatchedCSSRules, maxMatchedRules)
	add(w.AttributesStyle, nil, 0)
	for _, e := range w.Inherited[:min(len(w.Inherited), maxInheritedLevels)] {
		add(e.InlineStyle, e.MatchedCSSRules, maxInheritedRulesLevel)
	}
	if !slices.ContainsFunc(blocks, func(b *wireCSSStyle) bool { return len(b.CSSProperties) > maxStyleProperties }) {
		return nil
	}
	keep := map[string]bool{}
	for _, name := range requested {
		if strings.HasPrefix(name, "--") {
			keep[name] = true
		}
	}
	// Only follow aliases of selected tokens. Stop on convergence or at the
	// depth and name bounds. Untracked names stay explicitly uncertain.
	scan := func(v string) {
		if len(keep) >= maxStyleProperties || len(v) > maxCSSPropertyValueBytes || !strings.Contains(v, "var(") {
			return
		}
		for _, name := range CSSVarReferences(v) {
			if len(keep) < maxStyleProperties && len(name) <= 128 {
				keep[name] = true
			}
		}
	}
	for depth := range 8 {
		before := len(keep)
		for _, b := range blocks {
			for _, p := range b.CSSProperties {
				if depth == 0 {
					if strings.HasPrefix(p.Name, "--") {
						continue
					}
				} else if !keep[p.Name] {
					continue
				}
				scan(p.Value)
				for _, lh := range p.LonghandProperties[:min(len(p.LonghandProperties), 32)] {
					scan(lh.Value)
				}
			}
		}
		if len(keep) == 0 || len(keep) >= maxStyleProperties || (depth > 0 && len(keep) == before) {
			break
		}
	}
	filtered := false
	for _, b := range blocks {
		if len(b.CSSProperties) <= maxStyleProperties {
			continue
		}
		n := len(b.CSSProperties)
		b.CSSProperties = slices.DeleteFunc(b.CSSProperties, func(p wireCSSProperty) bool {
			return strings.HasPrefix(p.Name, "--") && !keep[p.Name]
		})
		filtered = filtered || len(b.CSSProperties) < n
	}
	if !filtered {
		return nil
	}
	return keep
}

func decodeMatchedStyles(w wireMatchedStyles, requested ...string) MatchedStylesResult {
	var res MatchedStylesResult
	res.RetainedTokens = filterTokenSheets(&w, requested)
	res.Partial = res.RetainedTokens != nil
	if w.InlineStyle != nil {
		st := decodeStyle(*w.InlineStyle)
		if st.Truncated {
			res.Partial = true
		}
		res.InlineStyle = &st
	}
	if w.AttributesStyle != nil {
		st := decodeStyle(*w.AttributesStyle)
		if st.Truncated {
			res.Partial = true
		}
		res.AttributesStyle = &st
	}
	var partial bool
	res.MatchedCSSRules, res.RulesTruncated, partial = decodeRuleMatches(w.MatchedCSSRules, maxMatchedRules)
	if partial {
		res.Partial = true
	}
	inh := w.Inherited
	if len(inh) > maxInheritedLevels {
		inh = inh[:maxInheritedLevels]
		res.InheritedTruncated = true
		res.Partial = true
	}
	if len(inh) > 0 {
		res.Inherited = make([]CSSInheritedEntry, 0, len(inh))
		for _, entry := range inh {
			var ie CSSInheritedEntry
			if entry.InlineStyle != nil {
				st := decodeStyle(*entry.InlineStyle)
				if st.Truncated {
					res.Partial = true
				}
				ie.InlineStyle = &st
			}
			var ip bool
			ie.MatchedCSSRules, ie.RulesTruncated, ip = decodeRuleMatches(entry.MatchedCSSRules, maxInheritedRulesLevel)
			if ip {
				res.Partial = true
			}
			res.Inherited = append(res.Inherited, ie)
		}
	}
	prLimit := min(len(w.CSSPropertyRules), maxCSSPropertyRules)
	if len(w.CSSPropertyRules) > prLimit {
		res.PropertyRulesTruncated = true
		res.Partial = true
	}
	for _, pr := range w.CSSPropertyRules[:prLimit] {
		if pr.PropertyName.Text == "" || len(pr.PropertyName.Text) > 128 {
			continue
		}
		rule := CSSPropertyRule{Name: pr.PropertyName.Text}
		for _, p := range pr.Style.CSSProperties {
			if p.Name == "inherits" {
				switch p.Value {
				case "true":
					v := true
					rule.Inherits = &v
				case "false":
					v := false
					rule.Inherits = &v
				}
			}
		}
		res.PropertyRules = append(res.PropertyRules, rule)
	}
	return res
}

func clipRaw(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes]
}
