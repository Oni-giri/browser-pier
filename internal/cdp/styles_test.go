package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"

	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
)

func TestInspectCSSCapabilityIsolation(t *testing.T) {
	base := NewAllowList("normal", "Target.attachToTarget")
	c := &Conn{allow: base}
	tgt := Target{c: c, SessionID: "S1"}

	if _, err := tgt.BoxModel(context.Background(), 10); !errors.Is(err, ErrNotAllowed) || !errors.Is(err, ErrNotSent) {
		t.Fatalf("BoxModel without capability: %v", err)
	}
	if _, err := tgt.MatchedStyles(context.Background(), 10, ""); !errors.Is(err, ErrNotAllowed) || !errors.Is(err, ErrNotSent) {
		t.Fatalf("MatchedStyles without capability: %v", err)
	}
	if _, _, err := tgt.ScriptLocations(context.Background(), []string{"1"}); !errors.Is(err, ErrNotAllowed) || !errors.Is(err, ErrNotSent) {
		t.Fatalf("ScriptLocations without capability: %v", err)
	}

	cssAllow := WithInspectCSS(base)
	if base.inspectCSS {
		t.Fatal("WithInspectCSS mutated base allow-list")
	}
	c.allow = cssAllow
	// Generic Call must still forbid all enables, DOM.getDocument, CSS.*, Debugger.* and DOM.getBoxModel.
	for _, m := range []string{
		"DOM.enable", "CSS.enable", "Debugger.enable", "DOM.getDocument",
		"DOM.getBoxModel", "CSS.getMatchedStylesForNode", "CSS.getComputedStyleForNode",
		"DOM.pushNodesByBackendIdsToFrontend", "CSS.setStyleTexts", "Debugger.getScriptSource",
	} {
		if err := tgt.Call(context.Background(), m, nil, nil); !errors.Is(err, ErrNotAllowed) || !errors.Is(err, ErrNotSent) {
			t.Errorf("generic Call(%s) = %v, want ErrNotAllowed+ErrNotSent", m, err)
		}
	}
	// Untrusted objectID must be refused before sending.
	if _, err := tgt.MatchedStyles(context.Background(), 10, "untrusted-obj"); !errors.Is(err, ErrNotAllowed) || !errors.Is(err, ErrNotSent) {
		t.Fatalf("MatchedStyles untrusted object: %v", err)
	}
}

func TestInspectCSSWireReplayAndCleanup(t *testing.T) {
	var mu sync.Mutex
	var methods []string

	mux := http.NewServeMux()
	mux.HandleFunc("GET /cdp/json/version", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"Browser":"Chrome/156","webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/fake"}`)
	})
	mux.HandleFunc("GET /cdp/devtools/browser/fake", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var req struct {
				ID        int64           `json:"id"`
				SessionID string          `json:"sessionId"`
				Method    string          `json:"method"`
				Params    json.RawMessage `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			mu.Lock()
			methods = append(methods, req.Method)
			mu.Unlock()

			writeJSON := func(v any) bool {
				b, _ := json.Marshal(v)
				return conn.Write(r.Context(), websocket.MessageText, b) == nil
			}
			reply := func(res any) bool {
				out := map[string]any{"id": req.ID, "result": res}
				if req.SessionID != "" {
					out["sessionId"] = req.SessionID
				}
				return writeJSON(out)
			}

			switch req.Method {
			case "Target.attachToTarget":
				if !reply(map[string]any{"sessionId": "S1"}) {
					return
				}
			case "DOM.getBoxModel":
				if !reply(map[string]any{
					"model": map[string]any{
						"content": []float64{20, 20, 120, 20, 120, 50, 20, 50},
						"padding": []float64{10, 10, 130, 10, 130, 60, 10, 60},
						"border":  []float64{8, 8, 132, 8, 132, 62, 8, 62},
						"margin":  []float64{4, 4, 136, 4, 136, 66, 4, 66},
						"width":   124,
						"height":  54,
					},
				}) {
					return
				}
			case "DOM.enable", "DOM.disable", "CSS.disable", "Debugger.disable":
				if !reply(map[string]any{}) {
					return
				}
			case "CSS.enable":
				// Other session event must be ignored; S1 sheets captured.
				events := []string{
					`{"sessionId":"S2","method":"CSS.styleSheetAdded","params":{"header":{"styleSheetId":"other","sourceURL":"https://other.test/o.css","origin":"regular"}}}`,
					`{"sessionId":"S1","method":"CSS.styleSheetAdded","params":{"header":{"styleSheetId":"ss1","sourceURL":"https://app.test/app.css","origin":"regular","isInline":false,"startLine":0,"startColumn":0}}}`,
					`{"sessionId":"S1","method":"CSS.styleSheetAdded","params":{"header":{"styleSheetId":"ss2","sourceURL":"https://cdn.other.test/theme.css","origin":"regular","isInline":false,"startLine":0,"startColumn":0}}}`,
				}
				for _, ev := range events {
					if conn.Write(r.Context(), websocket.MessageText, []byte(ev)) != nil {
						return
					}
				}
				if !reply(map[string]any{}) {
					return
				}
			case "DOM.getDocument":
				if !reply(map[string]any{"root": map[string]any{"nodeId": 1}}) {
					return
				}
			case "DOM.pushNodesByBackendIdsToFrontend":
				if !reply(map[string]any{"nodeIds": []int{42}}) {
					return
				}
			case "CSS.getMatchedStylesForNode":
				if !reply(map[string]any{
					"inlineStyle": map[string]any{
						"cssProperties": []any{
							map[string]any{"name": "color", "value": "green", "important": false, "parsedOk": true},
						},
					},
					"matchedCSSRules": []any{
						map[string]any{
							"matchingSelectors": []int{0},
							"rule": map[string]any{
								"styleSheetId": "ss1",
								"origin":       "regular",
								"selectorList": map[string]any{
									"text": ".btn",
									"selectors": []any{
										map[string]any{
											"text":        ".btn",
											"range":       map[string]any{"startLine": 3, "startColumn": 2},
											"specificity": map[string]any{"a": 0, "b": 1, "c": 0},
										},
									},
								},
								"layers": []any{map[string]any{"text": "base"}},
								"style": map[string]any{
									"styleSheetId": "ss1",
									"cssProperties": []any{
										map[string]any{
											"name":      "color",
											"value":     "red",
											"important": true,
											"parsedOk":  true,
											"range":     map[string]any{"startLine": 4, "startColumn": 4},
										},
									},
								},
							},
						},
					},
				}) {
					return
				}
			case "CSS.getComputedStyleForNode":
				if !reply(map[string]any{
					"computedStyle": []any{
						map[string]any{"name": "color", "value": "rgb(255, 0, 0)"},
						map[string]any{"name": "--accent", "value": "#e11d48"},
					},
				}) {
					return
				}
			case "Debugger.enable":
				events := []string{
					`{"sessionId":"S2","method":"Debugger.scriptParsed","params":{"scriptId":"99","url":"https://other.test/wrong.js"}}`,
					`{"sessionId":"S1","method":"Debugger.scriptParsed","params":{"scriptId":"99","url":"https://app.test/app.js"}}`,
					`{"sessionId":"S1","method":"Debugger.scriptParsed","params":{"scriptId":"100","url":"https://app.test/ignored.js"}}`,
				}
				for _, ev := range events {
					if conn.Write(r.Context(), websocket.MessageText, []byte(ev)) != nil {
						return
					}
				}
				if !reply(map[string]any{}) {
					return
				}
			}
		}
	})
	sock := cdptest.Serve(t, mux)

	allow := WithInspectCSS(NewAllowList("inspect", "Target.attachToTarget"))
	c, err := Dial(context.Background(), sock, allow, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	tgt, err := c.Attach(context.Background(), "T1")
	if err != nil {
		t.Fatal(err)
	}

	bm, err := tgt.BoxModel(context.Background(), 10)
	if err != nil {
		t.Fatalf("BoxModel: %v", err)
	}
	if len(bm.Content) != 8 || bm.Content[2]-bm.Content[0] != 100 || bm.Border[2]-bm.Border[0] != 124 {
		t.Fatalf("unexpected box model: %+v", bm)
	}

	ms, err := tgt.MatchedStyles(context.Background(), 10, "")
	if err != nil {
		t.Fatalf("MatchedStyles: %v", err)
	}
	if len(ms.StyleSheets) != 2 || ms.StyleSheets["ss1"].SourceURL != "https://app.test/app.css" || ms.StyleSheets["other"].ID != "" {
		t.Fatalf("unexpected stylesheets: %+v", ms.StyleSheets)
	}
	if len(ms.MatchedCSSRules) != 1 || ms.MatchedCSSRules[0].Rule.Selectors[0].Range.StartLine != 4 || ms.MatchedCSSRules[0].Rule.Style.Properties[0].Range.StartLine != 5 {
		t.Fatalf("unexpected matched rules (want 1-based lines): %+v", ms.MatchedCSSRules)
	}
	if ms.Computed["color"] != "rgb(255, 0, 0)" || ms.Computed["--accent"] != "#e11d48" {
		t.Fatalf("unexpected computed: %+v", ms.Computed)
	}

	locs, partial, err := tgt.ScriptLocations(context.Background(), []string{"99"})
	if err != nil {
		t.Fatalf("ScriptLocations: %v", err)
	}
	if partial || len(locs) != 1 || locs["99"] != "https://app.test/app.js" {
		t.Fatalf("unexpected script locations: %+v partial=%v", locs, partial)
	}

	mu.Lock()
	gotMethods := append([]string(nil), methods...)
	mu.Unlock()
	for _, want := range []string{"CSS.disable", "DOM.disable", "Debugger.disable"} {
		if !slices.Contains(gotMethods, want) {
			t.Errorf("missing cleanup call %s in %v", want, gotMethods)
		}
	}
}

func TestInspectCSSCollectorBounds(t *testing.T) {
	sc := &styleSheetCollector{session: "S1", sheets: map[string]StyleSheetHeader{}}
	for i := range maxStyleSheetHeaders + 5 {
		payload := fmt.Appendf(nil,
			`{"sessionId":"S1","params":{"header":{"styleSheetId":"ss-%d","sourceURL":"https://app.test/%d.css","origin":"regular"}}}`, i, i)
		sc.record(payload)
	}
	if !sc.truncated || len(sc.sheets) != maxStyleSheetHeaders {
		t.Fatalf("sheets cap: len=%d truncated=%v", len(sc.sheets), sc.truncated)
	}
	sc.record([]byte(strings.Repeat("x", maxStyleEventWireBytes+1)))
	if !sc.truncated {
		t.Fatal("oversize wire event did not mark truncated")
	}

	// Oversized matched rules retain the highest-priority tail and mark RulesTruncated.
	var raw wireMatchedStyles
	for i := range maxMatchedRules + 10 {
		raw.MatchedCSSRules = append(raw.MatchedCSSRules, wireRuleMatch{
			Rule: wireCSSRule{
				StyleSheetID: fmt.Sprintf("s%d", i),
				Origin:       "regular",
			},
		})
	}
	got := decodeMatchedStyles(raw)
	if !got.RulesTruncated || !got.Partial || len(got.MatchedCSSRules) != maxMatchedRules {
		t.Fatalf("rules cap: len=%d trunc=%v partial=%v", len(got.MatchedCSSRules), got.RulesTruncated, got.Partial)
	}
	if got.MatchedCSSRules[0].Rule.StyleSheetID != "s10" || got.MatchedCSSRules[maxMatchedRules-1].Rule.StyleSheetID != fmt.Sprintf("s%d", maxMatchedRules+9) {
		t.Fatalf("did not keep highest-priority tail: first=%s last=%s",
			got.MatchedCSSRules[0].Rule.StyleSheetID, got.MatchedCSSRules[maxMatchedRules-1].Rule.StyleSheetID)
	}
}

func TestInspectCSSCascadeTruncationMetadata(t *testing.T) {
	// Keep selector 0 but lose a more specific matching selector beyond the limit.
	raw := fmt.Sprintf(`{"matchedCSSRules":[
		{"rule":{"selectorList":{"selectors":[%s{"text":"#target"}]}},"matchingSelectors":[0,%d]},
		{"rule":{"layers":[{"text":%q}]}},
		{"rule":{"style":{"cssProperties":[{"name":"color","value":%q}]}}}],
		"inherited":[%s{}],"cssPropertyRules":[%s{}]}`,
		strings.Repeat(`{"text":"p"},`, maxCSSSelectorsPerRule), maxCSSSelectorsPerRule,
		strings.Repeat("x", 129), strings.Repeat("a", maxCSSPropertyValueBytes+1),
		strings.Repeat("{},", maxInheritedLevels), strings.Repeat("{},", maxCSSPropertyRules))
	var w wireMatchedStyles
	if err := json.Unmarshal([]byte(raw), &w); err != nil {
		t.Fatal(err)
	}
	got := decodeMatchedStyles(w)
	if !got.Partial || !got.InheritedTruncated || !got.PropertyRulesTruncated ||
		!got.MatchedCSSRules[0].OrderTruncated || !got.MatchedCSSRules[1].OrderTruncated ||
		!got.MatchedCSSRules[2].Rule.Style.Truncated {
		t.Fatalf("decoder lost cascade truncation metadata: %+v", got)
	}
	w.MatchedCSSRules[0].MatchingSelectors = []int{0}
	if decodeMatchedStyles(w).MatchedCSSRules[0].OrderTruncated {
		t.Fatal("omitting only unmatched selectors should preserve specificity")
	}
}

func TestInspectCSSTokenSheet(t *testing.T) {
	var raw wireMatchedStyles
	if err := json.Unmarshal([]byte(`{"inlineStyle":{"cssProperties":[{"name":"color","value":"var(--Brand)"}]},"inherited":[{"matchedCSSRules":[{"rule":{"style":{"cssProperties":[{"name":"--Brand","value":"var(--base)"},{"name":"--base","value":"green"},{"name":"--explicit","value":"12px"},{"name":"font-size","value":"16px"}]}}}]}]}`), &raw); err != nil {
		t.Fatal(err)
	}
	st := &raw.Inherited[0].MatchedCSSRules[0].Rule.Style
	for i := range 200 {
		st.CSSProperties = append(st.CSSProperties, wireCSSProperty{Name: fmt.Sprintf("--unused%d", i), Value: fmt.Sprintf("var(--other%d)", i)})
	}
	got := decodeMatchedStyles(raw, "--explicit")
	block := got.Inherited[0].MatchedCSSRules[0].Rule.Style
	if !got.Partial || block.Truncated || len(block.Properties) != 4 {
		t.Fatalf("unexpected token filter result: partial=%v truncated=%v count=%d", got.Partial, block.Truncated, len(block.Properties))
	}
	for i, name := range []string{"--Brand", "--base", "--explicit", "font-size"} {
		if block.Properties[i].Name != name {
			t.Fatalf("property %d: want %s, got %s", i, name, block.Properties[i].Name)
		}
	}

	// Relevant declarations still count against the cap. A lost
	// !important declaration must not yield a confident winner.
	raw = wireMatchedStyles{InlineStyle: &wireCSSStyle{}}
	for range maxStyleProperties + 1 {
		raw.InlineStyle.CSSProperties = append(raw.InlineStyle.CSSProperties, wireCSSProperty{Name: "--explicit", Value: "12px"})
	}
	if res := decodeMatchedStyles(raw, "--explicit"); !res.InlineStyle.Truncated || !res.Partial {
		t.Fatal("missing uncertainty for actual declaration loss")
	}
}
