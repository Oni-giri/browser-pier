//go:build docker

package api

import (
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Oni-giri/browser-pier/internal/browsertest"
)

func startStaticServer(t *testing.T, handler http.Handler) string {
	t.Helper()
	ln, err := net.Listen("tcp", ":0") //nolint:gosec // test browser reaches fixture across bridge
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return fmt.Sprintf("http://%s:%d", browsertest.SiteHost(t), ln.Addr().(*net.TCPAddr).Port)
}

func TestInspectCascadeAndLayoutRealChromium(t *testing.T) {
	a := newRealAPI(t)
	s := a.startAPIBrowser(t, "cascade")

	// Second HTTP server on a separate port supplies a genuine cross-origin stylesheet.
	crossMux := http.NewServeMux()
	crossMux.HandleFunc("GET /xorig.css", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		_, _ = fmt.Fprint(w, "#cascade-btn.primary {\n  color: rgb(0, 0, 255);\n}\n")
	})
	crossBase := startStaticServer(t, crossMux)

	// Main site server with external CSS, external JS, and heavy-cascade bounds page.
	mainMux := http.NewServeMux()
	mainMux.HandleFunc("GET /base.css", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		_, _ = fmt.Fprint(w, strings.Join([]string{
			"@layer base, theme;",
			"@layer base {",
			"  .btn { font-weight: 400; opacity: 0.5 !important; letter-spacing: 1px !important; }",
			"}",
			"@layer theme {",
			"  button { font-weight: 700; letter-spacing: 4px !important; }",
			"}",
			"body { margin: 0; font-family: sans-serif; }",
			".btn { color: rgb(255, 0, 0); background-color: rgb(100, 100, 100); padding: 10px 20px; }",
			".btn.primary { color: rgb(0, 128, 0); }",
			"#cascade-btn.btn { padding-left: 30px; }",
			".theme-outer { color: rgb(10, 20, 30); --btn-accent: rgb(220, 38, 38); }",
			".theme-inner { color: rgb(12, 34, 56); --btn-accent: rgb(16, 185, 129); --dyn-pad: 6px 14px; }",
			"#inherit-btn { border: 2px solid black; border-top-color: var(--btn-accent); padding-top: 2px; padding: var(--dyn-pad); --secret-var: cascade-vault-secret; }",
			"#box-btn { box-sizing: border-box; width: 200px; height: 60px; padding: 10px 16px; border: 3px solid rgb(0, 0, 0); margin: 5px 12px; display: block; }",
			".flex-bar { display: flex; flex-direction: row; flex-wrap: nowrap; justify-content: space-between; align-items: center; gap: 12px; width: 400px; }",
			"#flex-btn { flex: 2 0 120px; order: 3; align-self: flex-end; }",
			".grid-board { display: grid; grid-template-columns: 100px 180px; grid-template-rows: 40px 50px; gap: 8px; }",
			"#grid-btn { grid-column: 2 / 3; grid-row: 2 / 3; justify-self: center; align-self: end; }",
			".stack-outer { position: relative; z-index: 2; }",
			".clip-pane { overflow: hidden; width: 90px; height: 40px; opacity: 0.95; }",
			"#clipped-btn { position: relative; left: 40px; width: 120px; height: 30px; z-index: 99; }",
		}, "\n")+"\n")
	})
	mainMux.HandleFunc("GET /app.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		_, _ = fmt.Fprint(w, strings.Join([]string{
			"// line 1",
			"function handleClippedClick() {",
			"  return 'secretListenerBody';",
			"}",
			"document.getElementById('clipped-btn').addEventListener('click', handleClippedClick, {capture: true, once: true});",
		}, "\n")+"\n")
	})
	mainMux.HandleFunc("GET /cascade", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, `<!doctype html>
<link rel="icon" href="data:,">
<link rel="stylesheet" href="/base.css?token=hidden-css-token">
<link rel="stylesheet" href="%s/xorig.css?token=hidden-xorig-token">
<button id="cascade-btn" class="btn primary" style="background-color: rgb(255, 255, 0); opacity: 0.9">Cascade</button>
<div class="theme-outer"><div class="theme-inner"><div id="inherit-btn" role="button" tabindex="0">Inherit</div></div></div>
<button id="box-btn">Boxed</button>
<div class="flex-bar"><span>Lead</span><button id="flex-btn">FlexItem</button></div>
<div class="grid-board"><button id="grid-btn">GridItem</button></div>
<div class="stack-outer"><div class="clip-pane"><button id="clipped-btn">Clipped</button></div></div>
<script src="/app.js?token=hidden-js-token"></script>
`, crossBase)
	})
	mainMux.HandleFunc("GET /heavy", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		var css strings.Builder
		for i := range 80 {
			fmt.Fprintf(&css, "button.heavy { --k-%d: %dpx; color: rgb(%d, 10, 20); }\n", i, i, i%255)
		}
		_, _ = fmt.Fprintf(w, `<!doctype html><link rel="icon" href="data:,"><style>%s</style><button class="heavy">Heavy</button>`, css.String())
	})
	mainBase := startStaticServer(t, mainMux)

	a.mustTool(s.ID, "navigate", map[string]string{"url": mainBase + "/cascade"})

	// 1. Disabled path (ordinary profile): plain inspect keeps basic geometry only; properties returns 403.
	plainDisabled := a.mustTool(s.ID, "inspect", map[string]string{"target": `role=button[name="Cascade"]`})
	if !strings.HasPrefix(plainDisabled, "<untrusted-content-") || !strings.Contains(plainDisabled, "disabled=false") || !strings.Contains(plainDisabled, "box x=") {
		t.Fatalf("disabled basic inspect missing geometry:\n%s", plainDisabled)
	}
	for _, forbidden := range []string{"box-model", "cascade:", "rules:", "sources:", "flex-item", "grid-item", "clipping-ancestors", "stacking ", "direct-listeners=", "listener-locations:"} {
		if strings.Contains(plainDisabled, forbidden) {
			t.Errorf("disabled profile leaked DevTools section %q:\n%s", forbidden, plainDisabled)
		}
	}
	if code, msg := a.tool(s.ID, "inspect", map[string]any{"target": `role=button[name="Cascade"]`, "properties": []string{"color"}}); code != http.StatusForbidden || !strings.Contains(msg, "DevTools are disabled") {
		t.Fatalf("disabled profile with properties: %d %s", code, msg)
	}

	// Enable DevTools and register a vault secret to verify scrubbing.
	a.enableDiagnostics(t, s.Profile)
	if err := a.m.RegisterSecret(s.ID, "cascade-vault-secret"); err != nil {
		t.Fatal(err)
	}

	// Invalid properties still return 400 on enabled profiles.
	if code, _ := a.tool(s.ID, "inspect", map[string]any{"target": `role=button[name="Cascade"]`, "properties": []string{"color; bad"}}); code != http.StatusBadRequest {
		t.Fatalf("invalid properties: got %d, want 400", code)
	}

	// 2. Competing selectors, !important, inline override, @layer (normal & reversed !important), shorthand/longhand, cross-origin stylesheet.
	cascadeDefault := a.mustTool(s.ID, "inspect", map[string]string{"target": `role=button[name="Cascade"]`})
	if !strings.HasPrefix(cascadeDefault, "<untrusted-content-") || !strings.Contains(cascadeDefault, "cascade:") || !strings.Contains(cascadeDefault, "sources:") {
		t.Fatalf("default DevTools inspect missing cascade/sources:\n%s", cascadeDefault)
	}

	cascadeFocused := a.mustTool(s.ID, "inspect", map[string]any{
		"target":     `role=button[name="Cascade"]`,
		"properties": []string{"color", "background-color", "opacity", "font-weight", "letter-spacing", "padding-top", "padding-left"},
	})
	for _, want := range []string{
		"/base.css",
		"/xorig.css [cross-origin]",
		"spec=(1,1,0)",
		"layer=base",
		"layer=theme",
		"color: computed=rgb(0, 0, 255) | winner=",
		"#cascade-btn.primary",
		"overridden:",
		"background-color: computed=rgb(255, 255, 0) | winner=[inline]",
		"opacity: computed=0.5 | winner=",
		"0.5 !important",
		"font-weight: computed=700 | winner=",
		"layer=theme",
		"letter-spacing: computed=1px | winner=",
		"1px !important",
		"padding-top: computed=10px | winner=",
		"via padding",
		"padding-left: computed=30px | winner=",
		"#cascade-btn.btn",
	} {
		if !strings.Contains(cascadeFocused, want) {
			t.Errorf("cascade inspection missing %q:\n%s", want, cascadeFocused)
		}
	}
	for _, leak := range []string{"hidden-css-token", "hidden-xorig-token"} {
		if strings.Contains(cascadeFocused, leak) {
			t.Errorf("leaked query param %q:\n%s", leak, cascadeFocused)
		}
	}

	// 3. Inheritance, custom properties (var(--btn-accent)), shorthand-var uncertainty, and vault secret scrubbing.
	inheritOut := a.mustTool(s.ID, "inspect", map[string]any{
		"target":     `role=button[name="Inherit"]`,
		"properties": []string{"color", "border-top-color", "padding-top", "--secret-var"},
	})
	for _, want := range []string{
		"color: computed=rgb(12, 34, 56) | winner=",
		"inherited(ancestor-1)",
		"inherited(ancestor-2)",
		"border-top-color: computed=rgb(16, 185, 129) | winner=",
		"--btn-accent: computed=rgb(16, 185, 129) | winner=",
		"padding-top: computed=6px | uncertain=shorthand-var",
	} {
		if !strings.Contains(inheritOut, want) {
			t.Errorf("inherit/custom-prop inspection missing %q:\n%s", want, inheritOut)
		}
	}
	if strings.Contains(inheritOut, "cascade-vault-secret") || strings.Contains(a.logs.String(), "cascade-vault-secret") {
		t.Fatalf("vault secret leaked in inspect or logs:\n%s", inheritOut)
	}

	// 4. Border-box sizing: exact computed content/padding/border/margin dimensions.
	boxOut := a.mustTool(s.ID, "inspect", map[string]string{"target": `role=button[name="Boxed"]`})
	wantBox := "box-model sizing=border-box content=162.0x34.0 padding=10.0,16.0,10.0,16.0(194.0x54.0) border=3.0,3.0,3.0,3.0(200.0x60.0) margin=5.0,12.0,5.0,12.0(224.0x70.0)"
	if !strings.Contains(boxOut, wantBox) {
		t.Errorf("box-model mismatch:\nwant %s\ngot:\n%s", wantBox, boxOut)
	}

	// 5. Flex item facts.
	flexOut := a.mustTool(s.ID, "inspect", map[string]string{"target": `role=button[name="FlexItem"]`})
	wantFlex := "flex-item parent=flex(row,nowrap,justify=space-between,align=center) grow=2 shrink=0 basis=120px align-self=flex-end order=3"
	if !strings.Contains(flexOut, wantFlex) {
		t.Errorf("flex-item mismatch:\nwant %s\ngot:\n%s", wantFlex, flexOut)
	}

	// 6. Grid track & item facts.
	gridOut := a.mustTool(s.ID, "inspect", map[string]string{"target": `role=button[name="GridItem"]`})
	wantGrid := `grid-item parent=grid(cols="100px 180px",rows="40px 50px",gap=8px) col=2/3 row=2/3 justify-self=center align-self=end`
	if !strings.Contains(gridOut, wantGrid) {
		t.Errorf("grid-item mismatch:\nwant %s\ngot:\n%s", wantGrid, gridOut)
	}

	// 7. Overflow clipping, stacking ancestors, and listener locations.
	clipOut := a.mustTool(s.ID, "inspect", map[string]string{"target": `role=button[name="Clipped"]`})
	for _, want := range []string{
		"ancestor-clip=partial",
		"clipping-ancestors=div.clip-pane[partial,overflow=hidden",
		"stacking self=context(position+z-index,z=99) ancestors=div.clip-pane(opacity,z=auto) -> div.stack-outer(position+z-index,z=2)",
		"html(root,z=auto)",
		"direct-listeners=click[capture,once]",
		"/app.js",
		"listener-locations:",
		"click[capture,once] @ [s",
		":2:",
	} {
		if !strings.Contains(clipOut, want) {
			t.Errorf("clipping/stacking/listener inspection missing %q:\n%s", want, clipOut)
		}
	}
	for _, leak := range []string{"secretListenerBody", "hidden-js-token"} {
		if strings.Contains(clipOut, leak) {
			t.Errorf("leaked %q in listener inspection:\n%s", leak, clipOut)
		}
	}

	// 8. Heavy page bounds and explicit truncation uncertainty (no unbounded output, no fabricated winner).
	a.mustTool(s.ID, "navigate", map[string]string{"url": mainBase + "/heavy"})
	heavyOut := a.mustTool(s.ID, "inspect", map[string]any{
		"target":     `role=button[name="Heavy"]`,
		"properties": []string{"color"},
	})
	if n := utf8.RuneCountInString(heavyOut); n > 7500 {
		t.Errorf("heavy inspect output not bounded: %d runes", n)
	}
	if !strings.Contains(heavyOut, "uncertain=cascade-truncated") || !strings.Contains(heavyOut, "cascade-note: partial") {
		t.Errorf("heavy truncated cascade did not report explicit uncertainty:\n%s", heavyOut)
	}
}
