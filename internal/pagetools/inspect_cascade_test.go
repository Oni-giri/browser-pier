package pagetools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"github.com/Oni-giri/browser-pier/internal/cdp"
	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
	"github.com/Oni-giri/browser-pier/internal/db"
	"github.com/Oni-giri/browser-pier/internal/motion"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/scrub"
	"github.com/Oni-giri/browser-pier/internal/sessions"
	"github.com/Oni-giri/browser-pier/internal/sessions/sessionstest"
)

func TestInspectPropertiesValidation(t *testing.T) {
	for _, bad := range [][]string{
		{""},
		{"color; evil"},
		{"123invalid"},
		{"color: red"},
		{"--bad name"},
		{strings.Repeat("a", maxInspectPropNameLen+1)},
	} {
		in := InspectIn{Ref: "a7e1", Properties: bad}
		if err := in.validate(); !isStatus(err, http.StatusBadRequest) {
			t.Errorf("accepted invalid properties %v: %v", bad, err)
		}
	}
	tooMany := make([]string, maxInspectRequestedProps+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("--p-%d", i)
	}
	if err := (InspectIn{Ref: "a7e1", Properties: tooMany}).validate(); !isStatus(err, http.StatusBadRequest) {
		t.Errorf("accepted %d properties: %v", len(tooMany), err)
	}
	got, err := validateInspectProperties([]string{"Color", "--Brand-Accent", "color", "z-index"})
	if err != nil {
		t.Fatalf("valid properties failed: %v", err)
	}
	want := []string{"color", "--Brand-Accent", "z-index"}
	if !slices.Equal(got, want) {
		t.Fatalf("normalized properties = %v, want %v", got, want)
	}
}

func TestInspectBoxModelGeometry(t *testing.T) {
	// Border-box: 200x60 border box, 3px border, 10px/16px padding, 5px/12px margin.
	// content = 162x34, padding = 194x54, border = 200x60, margin = 224x70.
	bm := &cdp.BoxModel{
		Content: []float64{31, 18, 193, 18, 193, 52, 31, 52},
		Padding: []float64{15, 8, 209, 8, 209, 62, 15, 62},
		Border:  []float64{12, 5, 212, 5, 212, 65, 12, 65},
		Margin:  []float64{0, 0, 224, 0, 224, 70, 0, 70},
		Width:   200,
		Height:  60,
	}
	got := formatBoxModelLine(bm, inspectState{BoxSizing: "border-box"})
	want := "box-model sizing=border-box content=162.0x34.0 padding=10.0,16.0,10.0,16.0(194.0x54.0) border=3.0,3.0,3.0,3.0(200.0x60.0) margin=5.0,12.0,5.0,12.0(224.0x70.0)"
	if got != want {
		t.Fatalf("border-box:\n got %s\nwant %s", got, want)
	}

	// Negative margin left (-8px): margin quad lies inside border quad on the left.
	bmNeg := &cdp.BoxModel{
		Content: []float64{10, 10, 110, 10, 110, 40, 10, 40},
		Padding: []float64{10, 10, 110, 10, 110, 40, 10, 40},
		Border:  []float64{10, 10, 110, 10, 110, 40, 10, 40},
		Margin:  []float64{18, 10, 110, 10, 110, 40, 18, 40},
	}
	if neg := formatBoxModelLine(bmNeg, inspectState{BoxSizing: "content-box"}); !strings.Contains(neg, "margin=0.0,0.0,0.0,-8.0") {
		t.Errorf("negative margin: %s", neg)
	}

	// Rotated quad falls back to computed side thicknesses and marks (transformed).
	bmRot := &cdp.BoxModel{
		Content: []float64{10, 10, 110, 20, 105, 50, 5, 40},
		Padding: []float64{6, 6, 114, 16, 109, 54, 1, 44},
		Border:  []float64{4, 4, 116, 14, 111, 56, -1, 46},
		Margin:  []float64{0, 0, 120, 10, 115, 60, -5, 50},
	}
	rot := formatBoxModelLine(bmRot, inspectState{BoxSizing: "border-box", PadTop: 4, PadRight: 4, PadBottom: 4, PadLeft: 4})
	if !strings.Contains(rot, "(transformed)") || !strings.Contains(rot, "padding=4.0,4.0,4.0,4.0") {
		t.Errorf("transformed box model: %s", rot)
	}

	if unavail := formatBoxModelLine(nil, inspectState{BoxSizing: "border-box"}); unavail != "box-model sizing=border-box unavailable" {
		t.Errorf("nil box model: %s", unavail)
	}
}

func TestInspectCascadeRulesLayersShorthandAndUncertainty(t *testing.T) {
	spec := func(a, b, c int) *cdp.CSSSpecificity { return &cdp.CSSSpecificity{A: a, B: b, C: c} }
	makeRule := func(sheetID, sel string, sp *cdp.CSSSpecificity, line int, layers []cdp.CSSLayer, props []cdp.CSSProperty) cdp.CSSRuleMatch {
		return cdp.CSSRuleMatch{
			MatchingSelectors: []int{0},
			Rule: cdp.CSSRule{
				StyleSheetID: sheetID,
				Origin:       "regular",
				SelectorText: sel,
				Selectors:    []cdp.CSSSelector{{Text: sel, Range: cdp.CSSRange{StartLine: line, StartColumn: 1}, Specificity: sp}},
				Layers:       layers,
				Style: cdp.CSSStyle{
					StyleSheetID: sheetID,
					Properties:   props,
				},
			},
		}
	}

	sheets := map[string]cdp.StyleSheetHeader{
		"s-local": {ID: "s-local", SourceURL: "https://app.test/app.css?token=secret-q", Origin: "regular"},
		"s-xorig": {ID: "s-xorig", SourceURL: "https://cdn.other.test/theme.css#frag", Origin: "regular"},
	}

	t.Run("specificity_important_inline_layers_shorthand_inheritance_custom_props", func(t *testing.T) {
		no := false
		ms := cdp.MatchedStylesResult{
			StyleSheets: sheets,
			InlineStyle: &cdp.CSSStyle{
				Properties: []cdp.CSSProperty{
					{Name: "background-color", Value: "yellow", ParsedOK: true, HasRange: true},
					{Name: "opacity", Value: "0.8", ParsedOK: true, HasRange: true},
				},
			},
			MatchedCSSRules: []cdp.CSSRuleMatch{
				// Earlier layer "base": normal loses to "theme", but !important BEATS "theme" !important and unlayered !important!
				makeRule("s-local", ".btn", spec(0, 1, 0), 10, []cdp.CSSLayer{{Text: "base"}}, []cdp.CSSProperty{
					{Name: "font-weight", Value: "400", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 11, StartColumn: 3}},
					{Name: "opacity", Value: "0.5", Important: true, ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 12, StartColumn: 3}},
					{Name: "z-index", Value: "5", Important: true, ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 13, StartColumn: 3}},
				}),
				// Later layer "theme": normal beats "base" even with lower specificity, !important loses to "base" !important.
				makeRule("s-xorig", "button", spec(0, 0, 1), 20, []cdp.CSSLayer{{Text: "theme"}}, []cdp.CSSProperty{
					{Name: "font-weight", Value: "700", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 21, StartColumn: 3}},
					{Name: "z-index", Value: "99", Important: true, ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 22, StartColumn: 3}},
				}),
				// Unlayered rules: beat layered normal; specificity decides among unlayered; shorthand + longhand override.
				makeRule("s-local", ".btn", spec(0, 1, 0), 30, nil, []cdp.CSSProperty{
					{Name: "background-color", Value: "gray", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 31, StartColumn: 3}},
					{Name: "padding", Value: "10px 20px", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 32, StartColumn: 3}, LonghandProperties: []cdp.CSSLonghand{
						{Name: "padding-top", Value: "10px"},
						{Name: "padding-right", Value: "20px"},
						{Name: "padding-bottom", Value: "10px"},
						{Name: "padding-left", Value: "20px"},
					}},
					// Rangeless Blink duplicate should be deduplicated cleanly.
					{Name: "padding-left", Value: "20px", ParsedOK: true, HasRange: false},
					// Disabled and invalid declarations must never win.
					{Name: "background-color", Value: "purple", Important: true, Disabled: true, ParsedOK: true, HasRange: true},
					{Name: "background-color", Value: "not-a-color", Important: true, ParsedOK: false, HasRange: true},
				}),
				makeRule("s-local", "#save.btn", spec(1, 1, 0), 40, nil, []cdp.CSSProperty{
					{Name: "padding-left", Value: "30px", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 41, StartColumn: 3}},
					{Name: "border-top-color", Value: "var(--accent)", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 42, StartColumn: 3}},
					{Name: "z-index", Value: "50", Important: true, ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 43, StartColumn: 3}},
				}),
			},
			Inherited: []cdp.CSSInheritedEntry{
				{
					MatchedCSSRules: []cdp.CSSRuleMatch{
						makeRule("s-local", ".panel", spec(0, 1, 0), 50, nil, []cdp.CSSProperty{
							{Name: "color", Value: "navy", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 51, StartColumn: 3}},
							{Name: "--accent", Value: "#e11d48", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 52, StartColumn: 3}},
							{Name: "--non-inh", Value: "parent-val", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 53, StartColumn: 3}},
						}),
					},
				},
				{
					MatchedCSSRules: []cdp.CSSRuleMatch{
						makeRule("s-local", ":root", spec(0, 1, 0), 1, nil, []cdp.CSSProperty{
							{Name: "color", Value: "black", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 2, StartColumn: 3}},
							{Name: "--accent", Value: "#000000", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 3, StartColumn: 3}},
						}),
					},
				},
			},
			PropertyRules: []cdp.CSSPropertyRule{
				{Name: "--non-inh", Inherits: &no},
			},
			Computed: map[string]string{
				"font-weight":      "700",
				"opacity":          "0.5",
				"z-index":          "5",
				"background-color": "rgb(255, 255, 0)",
				"padding-top":      "10px",
				"padding-left":     "30px",
				"border-top-color": "rgb(225, 29, 72)",
				"color":            "rgb(0, 0, 128)",
				"--accent":         "#e11d48",
			},
		}

		sources := newSourceTable("https://app.test", nil)
		analysis := analyzeCascade(ms, inspectState{Position: "relative"}, []string{
			"font-weight", "opacity", "z-index", "background-color",
			"padding-top", "padding-left", "border-top-color", "color", "--non-inh",
		}, sources, nil)

		byProp := map[string]resolvedProperty{}
		for _, rp := range analysis.props {
			byProp[rp.prop] = rp
		}
		if w := byProp["font-weight"].winner; w == nil || w.value != "700" || w.layerName != "theme" {
			t.Errorf("layered normal font-weight: %+v", byProp["font-weight"])
		}
		if w := byProp["opacity"].winner; w == nil || w.value != "0.5" || !w.important || len(byProp["opacity"].overridden) != 1 {
			t.Errorf("important over inline opacity: %+v", byProp["opacity"])
		}
		if w := byProp["z-index"].winner; w == nil || w.value != "5" || w.layerName != "base" || len(byProp["z-index"].overridden) != 2 {
			t.Errorf("reversed layered !important z-index: %+v", byProp["z-index"])
		}
		if w := byProp["background-color"].winner; w == nil || w.sourceKind != "inline" || w.value != "yellow" || len(byProp["background-color"].overridden) != 1 {
			t.Errorf("inline override background-color: %+v", byProp["background-color"])
		}
		if w := byProp["padding-top"].winner; w == nil || w.value != "10px" || w.viaShorthand != "padding" {
			t.Errorf("shorthand padding-top: %+v", byProp["padding-top"])
		}
		if w := byProp["padding-left"].winner; w == nil || w.value != "30px" || len(byProp["padding-left"].overridden) != 1 {
			t.Errorf("longhand override padding-left: %+v", byProp["padding-left"])
		}
		if w := byProp["color"].winner; w == nil || w.value != "navy" || w.ancestorDist != 1 || len(byProp["color"].overridden) != 1 {
			t.Errorf("inherited color: %+v", byProp["color"])
		}
		// --accent auto-included via var(--accent) in border-color!
		if w := byProp["--accent"].winner; w == nil || w.value != "#e11d48" || w.ancestorDist != 1 || len(byProp["--accent"].overridden) != 1 {
			t.Errorf("referenced custom property --accent: %+v", byProp["--accent"])
		}
		// @property inherits: false prevents inheriting --non-inh.
		if byProp["--non-inh"].winner != nil {
			t.Errorf("non-inheritable @property --non-inh should not inherit: %+v", byProp["--non-inh"])
		}

		// Cross-origin stylesheet tagged and query/fragment stripped.
		srcLines := strings.Join(sources.formatLines(), "\n")
		if !strings.Contains(srcLines, "https://cdn.other.test/theme.css [cross-origin]") {
			t.Errorf("missing cross-origin tag:\n%s", srcLines)
		}
		if strings.Contains(srcLines, "secret-q") || strings.Contains(srcLines, "#frag") {
			t.Errorf("leaked URL query/fragment:\n%s", srcLines)
		}
	})

	t.Run("explicit_uncertainty_never_fabricates_winner", func(t *testing.T) {
		// 1. Shorthand with var() competing against an earlier longhand -> uncertain=shorthand-var.
		msVar := cdp.MatchedStylesResult{
			StyleSheets: sheets,
			MatchedCSSRules: []cdp.CSSRuleMatch{
				makeRule("s-local", ".a", spec(0, 1, 0), 1, nil, []cdp.CSSProperty{
					{Name: "padding-top", Value: "12px", ParsedOK: true, HasRange: true},
				}),
				makeRule("s-local", ".a.b", spec(0, 2, 0), 5, nil, []cdp.CSSProperty{
					{Name: "padding", Value: "var(--pad)", ParsedOK: true, HasRange: true},
				}),
			},
			Computed: map[string]string{"padding-top": "20px"},
		}
		aVar := analyzeCascade(msVar, inspectState{}, []string{"padding-top"}, newSourceTable("https://app.test", nil), nil)
		if len(aVar.props) != 1 || aVar.props[0].winner != nil || aVar.props[0].uncertain != "shorthand-var" {
			t.Fatalf("shorthand var: got %+v, want uncertain=shorthand-var", aVar.props)
		}
		// When the referenced var(--pad) IS declared (e.g. inherited), it is auto-included
		// while padding-top still reports uncertain=shorthand-var; undefined fallback vars are skipped.
		msVarDefined := msVar
		msVarDefined.MatchedCSSRules = append(slices.Clone(msVar.MatchedCSSRules),
			makeRule("s-local", ".a.b", spec(0, 2, 0), 7, nil, []cdp.CSSProperty{
				{Name: "color", Value: "var(--unset-fallback, red)", ParsedOK: true, HasRange: true},
			}),
		)
		msVarDefined.Inherited = []cdp.CSSInheritedEntry{
			{
				MatchedCSSRules: []cdp.CSSRuleMatch{
					makeRule("s-local", ".wrap", spec(0, 1, 0), 9, nil, []cdp.CSSProperty{
						{Name: "--pad", Value: "20px", ParsedOK: true, HasRange: true},
					}),
				},
			},
		}
		aVarDefined := analyzeCascade(msVarDefined, inspectState{}, []string{"padding-top", "color"}, newSourceTable("https://app.test", nil), nil)
		if len(aVarDefined.props) != 3 ||
			aVarDefined.props[0].prop != "padding-top" || aVarDefined.props[0].winner != nil || aVarDefined.props[0].uncertain != "shorthand-var" ||
			aVarDefined.props[1].prop != "color" || aVarDefined.props[1].winner == nil ||
			aVarDefined.props[2].prop != "--pad" || aVarDefined.props[2].winner == nil || aVarDefined.props[2].winner.value != "20px" || aVarDefined.props[2].winner.ancestorDist != 1 {
			t.Fatalf("defined shorthand var + undefined fallback: got %+v", aVarDefined.props)
		}

		// 2. Non-monotonic layer order -> uncertain=layer-order-ambiguous.
		msLayer := cdp.MatchedStylesResult{
			StyleSheets: sheets,
			MatchedCSSRules: []cdp.CSSRuleMatch{
				makeRule("s-local", ".a", spec(0, 1, 0), 1, []cdp.CSSLayer{{Text: "base"}}, []cdp.CSSProperty{
					{Name: "color", Value: "red", ParsedOK: true, HasRange: true},
				}),
				makeRule("s-local", ".b", spec(0, 1, 0), 2, []cdp.CSSLayer{{Text: "theme"}}, []cdp.CSSProperty{
					{Name: "color", Value: "blue", ParsedOK: true, HasRange: true},
				}),
				makeRule("s-local", ".c", spec(0, 1, 0), 3, []cdp.CSSLayer{{Text: "base"}}, []cdp.CSSProperty{
					{Name: "color", Value: "green", ParsedOK: true, HasRange: true},
				}),
			},
		}
		aLayer := analyzeCascade(msLayer, inspectState{}, []string{"color"}, newSourceTable("https://app.test", nil), nil)
		if len(aLayer.props) != 1 || aLayer.props[0].winner != nil || aLayer.props[0].uncertain != "layer-order-ambiguous" {
			t.Fatalf("ambiguous layer order: got %+v", aLayer.props)
		}

		// 3. @scope rule competing -> uncertain=scope-proximity.
		rScoped := makeRule("s-local", ".btn", spec(0, 1, 0), 1, nil, []cdp.CSSProperty{
			{Name: "color", Value: "red", ParsedOK: true, HasRange: true},
		})
		rScoped.Rule.Scopes = []string{"(.card)"}
		msScope := cdp.MatchedStylesResult{
			StyleSheets: sheets,
			MatchedCSSRules: []cdp.CSSRuleMatch{
				rScoped,
				makeRule("s-local", ".btn", spec(0, 1, 0), 5, nil, []cdp.CSSProperty{
					{Name: "color", Value: "blue", ParsedOK: true, HasRange: true},
				}),
			},
		}
		aScope := analyzeCascade(msScope, inspectState{}, []string{"color"}, newSourceTable("https://app.test", nil), nil)
		if len(aScope.props) != 1 || aScope.props[0].winner != nil || aScope.props[0].uncertain != "scope-proximity" {
			t.Fatalf("@scope proximity: got %+v", aScope.props)
		}

		// 4. revert-layer -> uncertain=revert-keyword.
		msRevert := cdp.MatchedStylesResult{
			StyleSheets: sheets,
			MatchedCSSRules: []cdp.CSSRuleMatch{
				makeRule("s-local", ".btn", spec(0, 1, 0), 1, []cdp.CSSLayer{{Text: "base"}}, []cdp.CSSProperty{
					{Name: "color", Value: "red", ParsedOK: true, HasRange: true},
				}),
				makeRule("s-local", ".btn", spec(0, 1, 0), 5, []cdp.CSSLayer{{Text: "theme"}}, []cdp.CSSProperty{
					{Name: "color", Value: "revert-layer", ParsedOK: true, HasRange: true},
				}),
			},
		}
		aRevert := analyzeCascade(msRevert, inspectState{}, []string{"color"}, newSourceTable("https://app.test", nil), nil)
		if len(aRevert.props) != 1 || aRevert.props[0].winner != nil || aRevert.props[0].uncertain != "revert-keyword" {
			t.Fatalf("revert-layer: got %+v", aRevert.props)
		}

		// 5. Computed value mismatch against static winner -> uncertain=computed-mismatch (or active-animation).
		msMismatch := cdp.MatchedStylesResult{
			StyleSheets: sheets,
			MatchedCSSRules: []cdp.CSSRuleMatch{
				makeRule("s-local", ".btn", spec(0, 1, 0), 1, nil, []cdp.CSSProperty{
					{Name: "visibility", Value: "visible", ParsedOK: true, HasRange: true},
				}),
			},
			Computed: map[string]string{"visibility": "hidden"},
		}
		aMismatch := analyzeCascade(msMismatch, inspectState{}, []string{"visibility"}, newSourceTable("https://app.test", nil), nil)
		if len(aMismatch.props) != 1 || aMismatch.props[0].winner != nil || aMismatch.props[0].uncertain != "computed-mismatch" {
			t.Fatalf("computed mismatch: got %+v", aMismatch.props)
		}
		aAnim := analyzeCascade(msMismatch, inspectState{ActiveAnimations: true}, []string{"visibility"}, newSourceTable("https://app.test", nil), nil)
		if len(aAnim.props) != 1 || aAnim.props[0].winner != nil || aAnim.props[0].uncertain != "active-animation" {
			t.Fatalf("active animation mismatch: got %+v", aAnim.props)
		}

		// 6. Truncated rules -> uncertain=cascade-truncated (with or without direct candidates).
		msTrunc := cdp.MatchedStylesResult{
			StyleSheets:    sheets,
			RulesTruncated: true,
			Partial:        true,
			MatchedCSSRules: []cdp.CSSRuleMatch{
				makeRule("s-local", ".btn", spec(0, 1, 0), 1, nil, []cdp.CSSProperty{
					{Name: "color", Value: "red", ParsedOK: true, HasRange: true},
				}),
			},
		}
		aTrunc := analyzeCascade(msTrunc, inspectState{}, []string{"color"}, newSourceTable("https://app.test", nil), nil)
		if len(aTrunc.props) != 1 || aTrunc.props[0].winner != nil || aTrunc.props[0].uncertain != "cascade-truncated" {
			t.Fatalf("truncated cascade: got %+v", aTrunc.props)
		}
		msTruncNoDirect := cdp.MatchedStylesResult{
			StyleSheets:    sheets,
			RulesTruncated: true,
			Partial:        true,
			Inherited: []cdp.CSSInheritedEntry{
				{
					MatchedCSSRules: []cdp.CSSRuleMatch{
						makeRule("s-local", ".parent", spec(0, 1, 0), 1, nil, []cdp.CSSProperty{
							{Name: "color", Value: "red", ParsedOK: true, HasRange: true},
						}),
					},
				},
			},
		}
		aTruncNoDirect := analyzeCascade(msTruncNoDirect, inspectState{}, []string{"color", "display"}, newSourceTable("https://app.test", nil), nil)
		if len(aTruncNoDirect.props) != 2 ||
			aTruncNoDirect.props[0].winner != nil || aTruncNoDirect.props[0].uncertain != "cascade-truncated" ||
			aTruncNoDirect.props[1].winner != nil || aTruncNoDirect.props[1].uncertain != "cascade-truncated" {
			t.Fatalf("truncated cascade without direct decl: got %+v", aTruncNoDirect.props)
		}
		msSheetsTrunc := msTruncNoDirect
		msSheetsTrunc.RulesTruncated = false
		msSheetsTrunc.SheetsTruncated = true
		msSheetsTrunc.StyleSheets = nil
		aSheetsTrunc := analyzeCascade(msSheetsTrunc, inspectState{}, []string{"color"}, newSourceTable("https://app.test", nil), nil)
		if len(aSheetsTrunc.props) != 1 || aSheetsTrunc.props[0].winner == nil || aSheetsTrunc.props[0].winner.value != "red" || !strings.HasPrefix(aSheetsTrunc.props[0].winner.loc, "[s?]") || aSheetsTrunc.props[0].uncertain != "" {
			t.Fatalf("sheets truncated without direct decl: got %+v", aSheetsTrunc.props)
		}

		// 7. Direct `all` shorthand without direct longhand decl must not fabricate
		// inherited or initial/ua winners, while exempt properties (--*, direction,
		// unicode-bidi) still resolve normally.
		msDirectAll := cdp.MatchedStylesResult{
			StyleSheets: sheets,
			MatchedCSSRules: []cdp.CSSRuleMatch{
				makeRule("s-local", ".reset", spec(0, 1, 0), 1, nil, []cdp.CSSProperty{
					{Name: "all", Value: "initial", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 2, StartColumn: 3}},
					{Name: "unicode-bidi", Value: "isolate", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 3, StartColumn: 3}},
				}),
			},
			Inherited: []cdp.CSSInheritedEntry{
				{
					MatchedCSSRules: []cdp.CSSRuleMatch{
						makeRule("s-local", ".parent", spec(0, 1, 0), 10, nil, []cdp.CSSProperty{
							{Name: "color", Value: "red", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 11, StartColumn: 3}},
							{Name: "direction", Value: "rtl", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 12, StartColumn: 3}},
							{Name: "--accent", Value: "#123456", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 13, StartColumn: 3}},
						}),
					},
				},
			},
		}
		aDirectAll := analyzeCascade(msDirectAll, inspectState{}, []string{"color", "display", "direction", "unicode-bidi", "--accent"}, newSourceTable("https://app.test", nil), nil)
		directAllByProp := map[string]resolvedProperty{}
		for _, rp := range aDirectAll.props {
			directAllByProp[rp.prop] = rp
		}
		for _, p := range []string{"color", "display"} {
			if rp := directAllByProp[p]; rp.winner != nil || rp.uncertain != "shorthand-all" {
				t.Fatalf("direct all shorthand for %s: got %+v, want uncertain=shorthand-all", p, rp)
			}
		}
		if rp := directAllByProp["direction"]; rp.uncertain != "" || rp.winner == nil || rp.winner.value != "rtl" {
			t.Fatalf("direction exempt from direct all: got %+v", rp)
		}
		if rp := directAllByProp["unicode-bidi"]; rp.uncertain != "" || rp.winner == nil || rp.winner.value != "isolate" {
			t.Fatalf("unicode-bidi exempt from direct all: got %+v", rp)
		}
		if rp := directAllByProp["--accent"]; rp.uncertain != "" || rp.winner == nil || rp.winner.value != "#123456" {
			t.Fatalf("custom property exempt from direct all: got %+v", rp)
		}

		// 8. Ancestor `all: initial` below grandparent declaration must report
		// uncertain=shorthand-all for affected properties while preserving exempt ones.
		msAncestorAll := cdp.MatchedStylesResult{
			StyleSheets: sheets,
			Inherited: []cdp.CSSInheritedEntry{
				{
					MatchedCSSRules: []cdp.CSSRuleMatch{
						makeRule("s-local", ".p", spec(0, 1, 0), 10, nil, []cdp.CSSProperty{
							{Name: "all", Value: "initial", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 11, StartColumn: 3}},
						}),
					},
				},
				{
					MatchedCSSRules: []cdp.CSSRuleMatch{
						makeRule("s-local", ".gp", spec(0, 1, 0), 20, nil, []cdp.CSSProperty{
							{Name: "color", Value: "red", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 21, StartColumn: 3}},
							{Name: "direction", Value: "rtl", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 22, StartColumn: 3}},
							{Name: "--accent", Value: "#abcdef", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 23, StartColumn: 3}},
						}),
					},
				},
			},
		}
		aAncestorAll := analyzeCascade(msAncestorAll, inspectState{}, []string{"color", "direction", "--accent"}, newSourceTable("https://app.test", nil), nil)
		ancAllByProp := map[string]resolvedProperty{}
		for _, rp := range aAncestorAll.props {
			ancAllByProp[rp.prop] = rp
		}
		if rp := ancAllByProp["color"]; rp.winner != nil || rp.uncertain != "shorthand-all" {
			t.Fatalf("ancestor all shorthand for color: got %+v, want uncertain=shorthand-all", rp)
		}
		if rp := ancAllByProp["direction"]; rp.uncertain != "" || rp.winner == nil || rp.winner.value != "rtl" {
			t.Fatalf("direction exempt from ancestor all: got %+v", rp)
		}
		if rp := ancAllByProp["--accent"]; rp.uncertain != "" || rp.winner == nil || rp.winner.value != "#abcdef" {
			t.Fatalf("custom property exempt from ancestor all: got %+v", rp)
		}
	})
}

func TestInspectBoundsAndSecretScrubbing(t *testing.T) {
	const vaultSecret = "VaultCascadeSecret77"
	sc := scrub.New([]string{vaultSecret}).String

	// Build a huge synthetic inspection payload to assert hard bounding and secret scrubbing before clipping.
	sheets := map[string]cdp.StyleSheetHeader{}
	var rules []cdp.CSSRuleMatch
	computed := map[string]string{}
	for i := range 40 {
		sid := fmt.Sprintf("ss-%d", i)
		sheets[sid] = cdp.StyleSheetHeader{
			ID:        sid,
			SourceURL: fmt.Sprintf("https://app.test/sheet-%d/%s.css?token=bad", i, vaultSecret),
			Origin:    "regular",
		}
		prop := fmt.Sprintf("--custom-%d", i)
		val := strings.Repeat("v", maxInspectValueLen-5) + vaultSecret + "tail"
		computed[prop] = val
		rules = append(rules, cdp.CSSRuleMatch{
			MatchingSelectors: []int{0},
			Rule: cdp.CSSRule{
				StyleSheetID: sid,
				Origin:       "regular",
				Selectors: []cdp.CSSSelector{{
					Text:        ".cls-" + strings.Repeat("x", maxInspectSelectorLen-4) + vaultSecret,
					Range:       cdp.CSSRange{StartLine: i + 1, StartColumn: 1},
					Specificity: &cdp.CSSSpecificity{A: 0, B: 1, C: 0},
				}},
				Style: cdp.CSSStyle{
					StyleSheetID: sid,
					Properties: []cdp.CSSProperty{
						{Name: prop, Value: val, ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: i + 2, StartColumn: 3}},
						{Name: "background-image", Value: `url("https://evil.example/leak?key=123")`, ParsedOK: true, HasRange: true},
						{Name: "content", Value: `"sensitive text"`, ParsedOK: true, HasRange: true},
					},
				},
			},
		})
	}
	var listeners []cdp.EventListener
	scriptURLs := map[string]string{}
	for i := range 25 {
		sid := fmt.Sprintf("sc-%d", i)
		scriptURLs[sid] = fmt.Sprintf("https://app.test/js/%d.js?auth=%s", i, vaultSecret)
		listeners = append(listeners, cdp.EventListener{
			Type:     "click",
			ScriptID: sid,
			Line:     i + 10,
			Column:   3,
		})
	}
	ms := &cdp.MatchedStylesResult{
		StyleSheets:     sheets,
		MatchedCSSRules: rules,
		Computed:        computed,
	}
	state := inspectState{
		Display:   "flex",
		Position:  "relative",
		ZIndex:    "10",
		BoxSizing: "border-box",
		DocOrigin: "https://app.test",
		ClipAncestors: []inspectClipAncestor{
			{Desc: "div#" + vaultSecret + ".clip", OverflowX: "hidden", OverflowY: "hidden", Clip: "partial", W: 50, H: 50},
		},
		StackAncestors: []inspectStackAncestor{
			{Desc: "section#" + vaultSecret, ZIndex: "2", Position: "relative", Reasons: []string{"position+z-index"}},
		},
	}

	out := formatInspectDevTools(
		state, false, nil, true, ms, nil,
		cdp.EventListenersResult{Listeners: listeners},
		"direct-listeners=click x25",
		scriptURLs, true, sc,
	)

	// Allow small reserve for omission footer line.
	if n := utf8.RuneCountInString(out); n > maxInspectDevToolsChars+80 {
		t.Fatalf("inspect DevTools output exceeded cap: %d runes\n%s", n, out)
	}
	for _, leak := range []string{vaultSecret, vaultSecret[:10], "evil.example", "sensitive text", "token=bad"} {
		if strings.Contains(out, leak) {
			t.Errorf("leaked %q in bounded output:\n%s", leak, out)
		}
	}
	if !strings.Contains(out, "omitted") && !strings.Contains(out, "+") {
		t.Errorf("expected truncation/omission notice:\n%s", out)
	}

	t.Run("page_authored_property_and_shorthand_names", func(t *testing.T) {
		longProp := "--long-" + strings.Repeat("p", maxInspectPropNameLen+20)
		msProps := &cdp.MatchedStylesResult{
			StyleSheets: map[string]cdp.StyleSheetHeader{
				"ss-prop": {ID: "ss-prop", SourceURL: "https://app.test/props.css", Origin: "regular"},
			},
			MatchedCSSRules: []cdp.CSSRuleMatch{
				{
					MatchingSelectors: []int{0},
					Rule: cdp.CSSRule{
						StyleSheetID: "ss-prop",
						Origin:       "regular",
						Selectors: []cdp.CSSSelector{{
							Text:        "button",
							Range:       cdp.CSSRange{StartLine: 1, StartColumn: 1},
							Specificity: &cdp.CSSSpecificity{A: 0, B: 0, C: 1},
						}},
						Style: cdp.CSSStyle{
							StyleSheetID: "ss-prop",
							Properties: []cdp.CSSProperty{
								{Name: "--tok-" + vaultSecret, Value: "1px", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 2, StartColumn: 3}},
								{Name: "--split-Vault\u200bCascadeSecret77", Value: "2px", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 3, StartColumn: 3}},
								{Name: "--a\nfake-line", Value: "3px", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 4, StartColumn: 3}},
								{Name: "--api-key", Value: "4px", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 5, StartColumn: 3}},
								{Name: longProp, Value: "5px", ParsedOK: true, HasRange: true, Range: cdp.CSSRange{StartLine: 6, StartColumn: 3}},
								{
									Name:     "--pad-\u200b" + vaultSecret + "\nfake-sh",
									Value:    "6px",
									ParsedOK: true,
									HasRange: true,
									Range:    cdp.CSSRange{StartLine: 7, StartColumn: 3},
									LonghandProperties: []cdp.CSSLonghand{
										{Name: "padding-top", Value: "6px"},
									},
								},
								{
									Name:     "secret-shorthand",
									Value:    "8px",
									ParsedOK: true,
									HasRange: true,
									Range:    cdp.CSSRange{StartLine: 8, StartColumn: 3},
									LonghandProperties: []cdp.CSSLonghand{
										{Name: "margin-top", Value: "8px"},
									},
								},
							},
						},
					},
				},
			},
			Computed: map[string]string{
				"--tok-" + vaultSecret:               "1px",
				"--split-Vault\u200bCascadeSecret77": "2px",
				"--a\nfake-line":                     "3px",
				"--api-key":                          "4px",
				longProp:                             "5px",
				"padding-top":                        "6px",
				"margin-top":                         "8px",
			},
		}
		got := formatInspectDevTools(
			inspectState{Display: "block", Position: "static", ZIndex: "auto", BoxSizing: "border-box", DocOrigin: "https://app.test"},
			false, nil, false, msProps, nil,
			cdp.EventListenersResult{}, "direct-listeners=none", nil, false, sc,
		)
		for _, leak := range []string{vaultSecret, vaultSecret[:10], "\u200b", "\nfake-line", "\nfake-sh", "--api-key", "secret-shorthand", strings.Repeat("p", maxInspectPropNameLen)} {
			if strings.Contains(got, leak) {
				t.Errorf("leaked or unsanitized %q in property-name output:\n%s", leak, got)
			}
		}
		for _, want := range []string{
			"--tok-" + scrub.Hidden + "=1px",
			"--split-" + scrub.Hidden + "=2px",
			"--a fake-line=3px",
			"[redacted]=4px",
			"  --tok-" + scrub.Hidden + ": computed=1px",
			"  --split-" + scrub.Hidden + ": computed=2px",
			"  --a fake-line: computed=3px",
			"  [redacted]: computed=4px",
			"via --pad-" + scrub.Hidden + " fake-sh",
			"via [redacted]",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("missing expected sanitized output %q:\n%s", want, got)
			}
		}
	})
}

func TestInspectPropertiesGatingDisabledAndVisual(t *testing.T) {
	f := newFixture(t)
	btn := el("button", "button", "Save", box(10, 200, 100, 30), txt("Save", box(10, 200, 100, 30)))
	doc := el("#document", "RootWebArea", "Form", box(0, 0, 1280, 800), btn)
	f.fb.addTab("https://example.com/form", doc, true)

	// Ordinary profile (DevTools disabled): properties request returns 403 before dialing CDP.
	dialsBefore := f.fb.Dials()
	if _, err := f.tools.Inspect(context.Background(), f.session(), f.who, InspectIn{Target: `role=button[name="Save"]`, Properties: []string{"color"}}); !isStatus(err, http.StatusForbidden) {
		t.Fatalf("disabled profile with properties: got %v, want 403", err)
	}
	if f.fb.Dials() != dialsBefore {
		t.Errorf("disabled properties request dialed CDP")
	}

	// Visual mode with properties returns 409 before dialing CDP even if DevTools is enabled.
	setDevTools(t, f, "shot", true)
	visual, _, err := f.m.Start(context.Background(), "shot", "")
	if err != nil {
		t.Fatal(err)
	}
	dialsBefore = f.fb.Dials()
	if _, err := f.tools.Inspect(context.Background(), visual, f.who, InspectIn{Ref: "a7e1", Properties: []string{"color"}}); !isStatus(err, http.StatusConflict) || !strings.Contains(err.Error(), "Visual mode") {
		t.Fatalf("visual mode with properties: got %v, want 409 Visual mode", err)
	}
	if f.fb.Dials() != dialsBefore {
		t.Errorf("visual mode properties request dialed CDP")
	}
}

// TestInspectCascadeWireEndToEnd exercises the full browser_inspect DevTools
// path over a real WebSocket CDP wire with CSS.styleSheetAdded,
// Debugger.scriptParsed, DOM.getBoxModel, CSS.getMatchedStylesForNode,
// CSS.getComputedStyleForNode, and DOMDebugger.getEventListeners.
func TestInspectCascadeWireEndToEnd(t *testing.T) {
	dir, err := os.MkdirTemp("", "bp-inspect-wire")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	d, err := db.Open(context.Background(), filepath.Join(dir, "browserpier.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })

	fb := newFakeBrowser(t)
	btn := el("button", "button", "Apply", box(12, 24, 160, 40), txt("Apply", box(12, 24, 160, 40)))
	doc := el("#document", "RootWebArea", "Cascade", box(0, 0, 1280, 800), btn)
	fb.addTab("https://app.test/page", doc, true)

	var mu sync.Mutex
	var openConns int
	fb.eval = func(_ *ftab, expr string) (any, error) {
		if expr == "({w:innerWidth,h:innerHeight})" {
			return map[string]any{"w": 1280, "h": 800}, nil
		}
		return nil, cdptest.Error{Message: "unexpected eval: " + expr}
	}
	fb.call = func(tb *ftab, m cdptest.Message) (any, bool, error) {
		var p map[string]any
		_ = json.Unmarshal(m.Params, &p)
		switch m.Method {
		case "Runtime.callFunctionOn":
			fn, _ := p["functionDeclaration"].(string)
			if !strings.Contains(fn, "/*bp:inspect-devtools*/") {
				return nil, false, nil
			}
			return value(map[string]any{
				"disabled": false, "readOnly": false, "editable": false,
				"visibility": "visible", "pointerEvents": "auto",
				"display": "block", "opacity": 1.0, "position": "relative", "zIndex": "10",
				"overflowX": "visible", "overflowY": "visible", "cursor": "pointer",
				"contentVisibility": "visible", "visible": true, "opacityVisible": true,
				"rects": 1, "clientWidth": 156, "clientHeight": 36, "scrollWidth": 156, "scrollHeight": 36,
				"ancestorClip": "partial", "inFrameViewport": true,
				"docOrigin": "https://app.test", "boxSizing": "border-box",
				"flexItem": map[string]any{
					"parentDisplay": "flex", "parentDirection": "row", "parentWrap": "nowrap",
					"parentJustify": "space-between", "parentAlign": "center",
					"grow": "1", "shrink": "0", "basis": "160px", "alignSelf": "flex-end", "order": "2",
					"minWidth": "0px", "minHeight": "auto",
				},
				"clipAncestors": []map[string]any{
					{"desc": "div#pane.scroll", "overflowX": "hidden", "overflowY": "auto", "clip": "partial", "x": 0, "y": 0, "w": 100, "h": 100},
				},
				"selfStacking": map[string]any{
					"creates": true, "zIndex": "10", "position": "relative", "reasons": []string{"position+z-index"},
				},
				"stackAncestors": []map[string]any{
					{"desc": "section.card", "zIndex": "1", "position": "relative", "reasons": []string{"position+z-index"}},
					{"desc": "html", "zIndex": "auto", "position": "static", "reasons": []string{"root"}},
				},
			}), true, nil
		case "DOMDebugger.getEventListeners":
			return map[string]any{"listeners": []map[string]any{
				{"type": "click", "useCapture": true, "backendNodeId": btn.backend, "scriptId": "sc-1", "lineNumber": 14, "columnNumber": 7},
			}}, true, nil
		case "DOM.getBoxModel":
			return map[string]any{"model": map[string]any{
				"content": []float64{24, 34, 160, 34, 160, 54, 24, 54},
				"padding": []float64{14, 26, 170, 26, 170, 62, 14, 62},
				"border":  []float64{12, 24, 172, 24, 172, 64, 12, 64},
				"margin":  []float64{8, 20, 176, 20, 176, 68, 8, 68},
				"width":   160, "height": 40,
			}}, true, nil
		case "DOM.enable", "DOM.disable", "CSS.disable", "Debugger.disable":
			return map[string]any{}, true, nil
		case "DOM.getDocument":
			return map[string]any{"root": map[string]any{"nodeId": 1}}, true, nil
		case "DOM.pushNodesByBackendIdsToFrontend":
			return map[string]any{"nodeIds": []int{55}}, true, nil
		case "CSS.getMatchedStylesForNode":
			tokens := []map[string]string{{"name": "--Brand", "value": "green"}}
			for i := range 160 {
				tokens = append(tokens, map[string]string{"name": fmt.Sprintf("--unused%d", i), "value": "red"})
			}
			return map[string]any{
				"inherited": []any{map[string]any{"inlineStyle": map[string]any{"cssProperties": tokens}}},
				"matchedCSSRules": []any{
					map[string]any{
						"matchingSelectors": []int{0},
						"rule": map[string]any{
							"styleSheetId": "ss-1",
							"origin":       "regular",
							"selectorList": map[string]any{
								"text": ".btn",
								"selectors": []any{map[string]any{
									"text":        ".btn",
									"range":       map[string]any{"startLine": 1, "startColumn": 0},
									"specificity": map[string]any{"a": 0, "b": 1, "c": 0},
								}},
							},
							"style": map[string]any{
								"styleSheetId": "ss-1",
								"cssProperties": []any{
									map[string]any{"name": "color", "value": "red", "parsedOk": true, "range": map[string]any{"startLine": 2, "startColumn": 2}},
								},
							},
						},
					},
					map[string]any{
						"matchingSelectors": []int{0},
						"rule": map[string]any{
							"styleSheetId": "ss-2",
							"origin":       "regular",
							"selectorList": map[string]any{
								"text": "#apply.btn",
								"selectors": []any{map[string]any{
									"text":        "#apply.btn",
									"range":       map[string]any{"startLine": 5, "startColumn": 0},
									"specificity": map[string]any{"a": 1, "b": 1, "c": 0},
								}},
							},
							"style": map[string]any{
								"styleSheetId": "ss-2",
								"cssProperties": []any{
									map[string]any{"name": "color", "value": "blue", "parsedOk": true, "range": map[string]any{"startLine": 6, "startColumn": 2}},
								},
							},
						},
					},
				},
			}, true, nil
		case "CSS.getComputedStyleForNode":
			return map[string]any{
				"computedStyle": []any{
					map[string]any{"name": "color", "value": "rgb(0, 0, 255)"},
					map[string]any{"name": "box-sizing", "value": "border-box"},
				},
			}, true, nil
		}
		return nil, false, nil
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	mux.HandleFunc("GET /cdp/json/version", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"Browser":"Chrome/156","webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/fake"}`)
	})
	mux.HandleFunc("GET /cdp/devtools/browser/fake", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		conn.SetReadLimit(64 << 20)
		mu.Lock()
		openConns++
		mu.Unlock()
		defer func() {
			_ = conn.CloseNow()
			mu.Lock()
			openConns--
			mu.Unlock()
		}()
		var wmu sync.Mutex
		writeRaw := func(raw []byte) {
			wmu.Lock()
			defer wmu.Unlock()
			_ = conn.Write(r.Context(), websocket.MessageText, raw)
		}
		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var m cdptest.Message
			if json.Unmarshal(data, &m) != nil {
				continue
			}
			var res any
			var herr error
			switch m.Method {
			case "CSS.enable":
				writeRaw(fmt.Appendf(nil, `{"sessionId":%q,"method":"CSS.styleSheetAdded","params":{"header":{"styleSheetId":"ss-1","sourceURL":"https://app.test/base.css","origin":"regular"}}}`, m.SessionID))
				writeRaw(fmt.Appendf(nil, `{"sessionId":%q,"method":"CSS.styleSheetAdded","params":{"header":{"styleSheetId":"ss-2","sourceURL":"https://cdn.other.test/theme.css?token=secret","origin":"regular"}}}`, m.SessionID))
				res = map[string]any{}
			case "Debugger.enable":
				writeRaw(fmt.Appendf(nil, `{"sessionId":%q,"method":"Debugger.scriptParsed","params":{"scriptId":"sc-1","url":"https://app.test/app.js?sig=hidden"}}`, m.SessionID))
				res = map[string]any{}
			default:
				res, herr = fb.handle(m)
			}
			out := map[string]any{"id": m.ID}
			if m.SessionID != "" {
				out["sessionId"] = m.SessionID
			}
			if herr != nil {
				out["error"] = map[string]any{"code": -32000, "message": herr.Error()}
			} else {
				if res == nil {
					res = map[string]any{}
				}
				out["result"] = res
			}
			raw, _ := json.Marshal(out)
			writeRaw(raw)
		}
	})
	mux.Handle("/", http.HandlerFunc(fb.serveControl))

	rt := sessionstest.New(dir)
	rt.Control = mux
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	m, err := sessions.NewManager(d, rt, sessions.Layout{DataDir: dir, HostDataDir: dir, UID: os.Getuid(), GID: os.Getgid()}, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)

	p := profiles.New("web")
	p.DefaultMode = profiles.ModeAPI
	p.DevTools = true
	if _, err := m.Profiles().Create(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	s, _, err := m.Start(context.Background(), "web", "")
	if err != nil {
		t.Fatal(err)
	}
	tools := New(m, log)
	tools.quick, tools.slow = 2*time.Second, 2*time.Second
	tools.newMotion = func() *motion.Motion { return motion.New(1) }

	out, err := tools.Inspect(context.Background(), s, Caller{TokenID: "tok", Agent: "claude"}, InspectIn{
		Target: `role=button[name="Apply"]`,
	})
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}

	for _, want := range []string{
		`box-model sizing=border-box content=136.0x20.0 padding=8.0,10.0,8.0,10.0(156.0x36.0) border=2.0,2.0,2.0,2.0(160.0x40.0) margin=4.0,4.0,4.0,4.0(168.0x48.0)`,
		`flex-item parent=flex(row,nowrap,justify=space-between,align=center) grow=1 shrink=0 basis=160px align-self=flex-end order=2`,
		`clipping-ancestors=div#pane.scroll[partial,overflow=hidden/auto,box=0.0,0.0,100.0x100.0]`,
		`stacking self=context(position+z-index,z=10) ancestors=section.card(position+z-index,z=1) -> html(root,z=auto)`,
		`[s1] stylesheet https://app.test/base.css`,
		`[s2] stylesheet https://cdn.other.test/theme.css [cross-origin]`,
		`[s3] script https://app.test/app.js`,
		`[r1] [s1]:2:1 .btn spec=(0,1,0)`,
		`[r2] [s2]:6:1 #apply.btn spec=(1,1,0)`,
		`color: computed=rgb(0, 0, 255) | winner=[r2] [s2]:7:3 blue (#apply.btn, spec=1,1,0) | overridden: [r1] [s1]:3:3 red (.btn, spec=0,1,0)`,
		`click[capture] @ [s3]:15:8`,
	} {
		if !inFenceOf(out, want) {
			t.Errorf("missing %q inside fence:\n%s", want, out)
		}
	}
	if strings.Contains(out, "token=secret") || strings.Contains(out, "sig=hidden") {
		t.Errorf("leaked query string:\n%s", out)
	}
	if i, j := strings.Index(out, inspectListenersDelegationNote), strings.LastIndex(out, "</untrusted-content-"); i < 0 || i < j {
		t.Errorf("delegation note must appear after fence:\n%s", out)
	}
	tokenOut, err := tools.Inspect(context.Background(), s, Caller{TokenID: "tok", Agent: "claude"}, InspectIn{
		Target: `role=button[name="Apply"]`, Properties: []string{"--Brand"},
	})
	if err != nil || !inFenceOf(tokenOut, "--Brand: computed=none | winner=[inline ancestor-1] green") || !inFenceOf(tokenOut, "cascade-note: partial") {
		t.Fatalf("inspect inherited token: %v\n%s", err, tokenOut)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		open := openConns
		mu.Unlock()
		if open == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Errorf("%d CDP connections still open after Inspect", open)
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestInspectCascadeMissingDeclarationsAndAncestors(t *testing.T) {
	style := func(name, value string) *cdp.CSSStyle {
		return &cdp.CSSStyle{Properties: []cdp.CSSProperty{{Name: name, Value: value, ParsedOK: true, HasRange: true}}}
	}
	red := style("color", "red")
	parent := cdp.CSSInheritedEntry{InlineStyle: red}
	missing := &cdp.CSSStyle{Truncated: true}
	partialRule := cdp.CSSRuleMatch{Rule: cdp.CSSRule{Style: *missing}}
	specificity := cdp.CSSRuleMatch{Rule: cdp.CSSRule{Style: *red}, OrderTruncated: true}
	blueRule := cdp.CSSRuleMatch{Rule: cdp.CSSRule{Style: *style("color", "blue")}}
	for _, tc := range []struct {
		name, prop string
		ms         cdp.MatchedStylesResult
	}{
		{"inline before inheritance", "color", cdp.MatchedStylesResult{InlineStyle: missing, Inherited: []cdp.CSSInheritedEntry{parent}}},
		{"attributes before inheritance", "color", cdp.MatchedStylesResult{AttributesStyle: missing, Inherited: []cdp.CSSInheritedEntry{parent}}},
		{"direct rule with retained competitor", "color", cdp.MatchedStylesResult{MatchedCSSRules: []cdp.CSSRuleMatch{partialRule, blueRule}}},
		{"direct rule without retained competitor", "color", cdp.MatchedStylesResult{MatchedCSSRules: []cdp.CSSRuleMatch{partialRule}}},
		{"parent inline before grandparent", "color", cdp.MatchedStylesResult{Inherited: []cdp.CSSInheritedEntry{{InlineStyle: missing}, parent}}},
		{"parent rule competing with inline", "color", cdp.MatchedStylesResult{Inherited: []cdp.CSSInheritedEntry{{InlineStyle: red, MatchedCSSRules: []cdp.CSSRuleMatch{partialRule}}}}},
		{"missing outer ancestors", "color", cdp.MatchedStylesResult{InheritedTruncated: true}},
		{"explicit inheritance", "display", cdp.MatchedStylesResult{InlineStyle: style("display", "inherit"), InheritedTruncated: true}},
		{"omitted custom registration", "--accent", cdp.MatchedStylesResult{PropertyRulesTruncated: true}},
		{"incomplete rule ordering", "color", cdp.MatchedStylesResult{MatchedCSSRules: []cdp.CSSRuleMatch{specificity, blueRule}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.ms.Partial = true
			tc.ms.Computed = map[string]string{"color": "rgb(0, 0, 255)"}
			a := analyzeCascade(tc.ms, inspectState{}, []string{tc.prop}, newSourceTable("https://app.test", nil), nil)
			if len(a.props) != 1 || a.props[0].winner != nil || a.props[0].uncertain != "cascade-truncated" {
				t.Fatalf("omitted evidence gave a confident answer: %v", formatCascadeLines(a, func(s string) string { return s }))
			}
		})
	}
	// Missing grandparents cannot change a direct or nearer declaration.
	ms := cdp.MatchedStylesResult{
		Partial: true, InheritedTruncated: true,
		InlineStyle: style("display", "block"), Inherited: []cdp.CSSInheritedEntry{parent},
	}
	a := analyzeCascade(ms, inspectState{}, []string{"color", "display", "opacity"}, newSourceTable("https://app.test", nil), nil)
	if len(a.props) != 3 || a.props[0].winner == nil || a.props[0].winner.value != "red" ||
		a.props[1].winner == nil || a.props[1].winner.value != "block" || a.props[2].uncertain != "" {
		t.Fatalf("unrelated missing ancestors affected known cases: %+v", a.props)
	}
}
