package ui

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/profiles"
)

func TestDesignInvariants(t *testing.T) {
	b, err := embedded.ReadFile("static/app.css")
	if err != nil {
		t.Fatal(err)
	}
	css := string(b)

	// grey-dot is decoration only (contrast is too low for dark-mode text).
	greyTextRE := regexp.MustCompile(`(?:^|[;{])\s*color\s*:\s*var\(--grey-dot\)`)
	if greyTextRE.MatchString(css) {
		t.Error("app.css uses var(--grey-dot) for text color; use --ink-3 or brighter")
	}

	// Reduced-motion disables the pulsing dot animation on the needs-you chip.
	reducedRE := regexp.MustCompile(`@media\s*\(\s*prefers-reduced-motion\s*:\s*reduce\s*\)\s*\{[^}]*\.chip-help::before\s*\{[^}]*animation\s*:\s*none`)
	if !reducedRE.MatchString(css) {
		t.Error("app.css must disable .chip-help::before animation under prefers-reduced-motion: reduce")
	}

	// Adaptive surface/text/tint tokens must use light-dark().
	rootEnd := strings.Index(css, "*{box-sizing:border-box}")
	if rootEnd < 0 {
		t.Fatal("app.css: cannot locate end of :root tokens")
	}
	rootBlock := css[:rootEnd]
	for _, token := range []string{
		"--bg:", "--surface:", "--surface-2:", "--fill:",
		"--line-soft:", "--line:", "--line-strong:",
		"--ink:", "--ink-body:", "--ink-2:", "--ink-3:",
		"--blue-text:", "--blue-tint:",
		"--orange-text:", "--orange-tint:",
		"--green-text:", "--green-tint:",
		"--red-text:", "--red-tint:",
	} {
		idx := strings.Index(rootBlock, token)
		if idx < 0 {
			t.Errorf("app.css :root missing token %s", token)
			continue
		}
		rest := rootBlock[idx:]
		semi := strings.IndexByte(rest, ';')
		if semi < 0 || !strings.Contains(rest[:semi], "light-dark(") {
			t.Errorf("app.css token %s must use light-dark(light, dark)", token)
		}
	}

	// Profile icon colours must be cool hues only (no orange or red) and match app.css .c-* classes.
	for _, forbidden := range []string{"orange", "red"} {
		if slices.Contains(profiles.Colors, forbidden) {
			t.Errorf("profiles.Colors must not contain %q", forbidden)
		}
	}
	for _, c := range profiles.Colors {
		if !strings.Contains(css, ".c-"+c+"{") {
			t.Errorf("app.css missing .c-%s rule for profiles.Colors", c)
		}
	}
}
