package ui

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/profiles"
)

// writeIcon caches a 64×64 icon for the profile, as a stop would.
func (f *fixture) writeIcon(name string) []byte {
	f.t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, 64, 64))); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(f.m.Layout().IconFile(name), b.Bytes(), 0o600); err != nil {
		f.t.Fatal(err)
	}
	return b.Bytes()
}

func TestIconIsServedToTheAdmin(t *testing.T) {
	f := newFixture(t)
	f.profile("google")
	if err := os.MkdirAll(f.m.Layout().ProfileDir("google"), 0o700); err != nil {
		t.Fatal(err)
	}
	ui := &UI{m: f.m}
	if ui.IconTag("google") != "" || ui.IconURL("google") != "" {
		t.Fatal("a tag for no icon")
	}
	if r := f.get("/profiles/google/icon"); r.code != http.StatusNotFound {
		t.Fatalf("no icon yet: %d", r.code)
	}

	png := f.writeIcon("google")
	tag := ui.IconTag("google")
	if tag == "" || ui.IconURL("google") != "/profiles/google/icon?v="+tag {
		t.Fatalf("tag %q, url %q", tag, ui.IconURL("google"))
	}
	r := f.get(ui.IconURL("google"))
	if r.code != http.StatusOK || r.body != string(png) {
		t.Fatalf("icon: %d, %d bytes", r.code, len(r.body))
	}
	for k, v := range map[string]string{
		"Content-Type":           "image/png",
		"X-Content-Type-Options": "nosniff",
		"Cache-Control":          "private, max-age=3600",
		"ETag":                   `"` + tag + `"`,
	} {
		if got := r.header.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if r := f.get("/profiles/google/icon", "If-None-Match", `"`+tag+`"`); r.code != http.StatusNotModified {
		t.Fatalf("If-None-Match: %d, want 304", r.code)
	}

	// A new icon gets a new tag.
	var b bytes.Buffer
	_ = pngEncode(&b, 64)
	if err := os.WriteFile(f.m.Layout().IconFile("google"), b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if ui.IconTag("google") == tag {
		t.Fatal("the tag didn't change with the icon")
	}

	if r := f.get("/profiles/nobody/icon"); r.code != http.StatusNotFound {
		t.Fatalf("unknown profile: %d", r.code)
	}
	if r := f.get("/profiles/..%2F..%2Fetc/icon"); r.code != http.StatusNotFound {
		t.Fatalf("a path for a name: %d", r.code)
	}
}

func pngEncode(b *bytes.Buffer, side int) error {
	img := image.NewNRGBA(image.Rect(0, 0, side, side))
	img.Pix[3] = 255
	return png.Encode(b, img)
}

func TestIconNeedsTheAdminSession(t *testing.T) {
	f := newFixture(t)
	f.profile("google")
	if err := os.MkdirAll(f.m.Layout().ProfileDir("google"), 0o700); err != nil {
		t.Fatal(err)
	}
	f.writeIcon("google")
	_, token, err := f.tokens.Create(context.Background(), "research-bot", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, header := range map[string][]string{
		"signed out":  nil,
		"agent token": {"Authorization", "Bearer " + token},
	} {
		req, _ := http.NewRequest(http.MethodGet, f.srv.URL+"/profiles/google/icon", nil)
		for i := 0; i+1 < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK || resp.Header.Get("Content-Type") == "image/png" {
			t.Errorf("%s: got the icon (%d)", name, resp.StatusCode)
		}
	}
}

func TestFormSavesSiteAndIcon(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	r := f.post("/profiles", url.Values{"name": {"mail"}, "site": {"https://Mail.Google.com/mail/u/0/"},
		"icon_glyph": {"envelope"}, "icon_color": {"sky"}})
	if r.code != http.StatusSeeOther {
		t.Fatalf("create: %d %.300s", r.code, r.body)
	}
	p, err := f.m.Profiles().Get(ctx, "mail")
	if err != nil || p.Site != "mail.google.com" || p.IconGlyph != "envelope" || p.IconColor != "sky" {
		t.Fatalf("created %+v, %v", p, err)
	}

	// A form without the fields (today's templates) keeps them.
	if r := f.post("/profiles/mail/edit", url.Values{"mode": {"api"}}); r.code != http.StatusSeeOther {
		t.Fatalf("edit: %d %.300s", r.code, r.body)
	}
	if p, _ := f.m.Profiles().Get(ctx, "mail"); p.Site != "mail.google.com" || p.IconGlyph != "envelope" || p.DefaultMode != profiles.ModeAPI {
		t.Fatalf("after an edit without them: %+v", p)
	}

	// Cleared: back to the default icon and no site.
	if r := f.post("/profiles/mail/edit", url.Values{"site": {""}, "icon_glyph": {""}, "icon_color": {""}}); r.code != http.StatusSeeOther {
		t.Fatalf("clear: %d", r.code)
	}
	if p, _ := f.m.Profiles().Get(ctx, "mail"); p.Site != "" || p.IconGlyph != "" || p.IconColor != "" {
		t.Fatalf("after clearing: %+v", p)
	}

	for field, value := range map[string]string{"site": "not a site", "icon_glyph": "<svg onload=x>", "icon_color": "orange"} {
		r := f.post("/profiles/mail/edit", url.Values{field: {value}})
		if r.code != http.StatusUnprocessableEntity {
			t.Errorf("%s %q: %d, want 422", field, value, r.code)
		}
		if strings.Contains(r.body, "<svg onload=x>") {
			t.Errorf("%s: echoed unescaped", field)
		}
	}
}

// The Advanced settings' Pace persists, on a new profile and an edit,
// and a form without it keeps the profile's.
func TestFormSavesPace(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if r := f.get("/profiles/new"); !strings.Contains(r.body, `name="pace" value="human" checked`) || !strings.Contains(r.body, "Human (default)") {
		t.Fatalf("new profile form: %d, no Pace with Human checked", r.code)
	}
	if r := f.post("/profiles", url.Values{"name": {"fast"}, "pace": {"instant"}}); r.code != http.StatusSeeOther {
		t.Fatalf("create: %d %.300s", r.code, r.body)
	}
	if p, err := f.m.Profiles().Get(ctx, "fast"); err != nil || p.Pace != profiles.PaceInstant {
		t.Fatalf("created %+v, %v", p, err)
	}
	if r := f.get("/profiles/fast/edit"); !strings.Contains(r.body, `name="pace" value="instant" checked`) {
		t.Fatalf("edit form: %d, Instant not checked", r.code)
	}
	if r := f.post("/profiles/fast/edit", url.Values{"mode": {"api"}}); r.code != http.StatusSeeOther {
		t.Fatalf("edit without pace: %d %.300s", r.code, r.body)
	}
	if p, _ := f.m.Profiles().Get(ctx, "fast"); p.Pace != profiles.PaceInstant {
		t.Fatalf("after an edit without it: %q", p.Pace)
	}
	if r := f.post("/profiles/fast/edit", url.Values{"pace": {"human"}}); r.code != http.StatusSeeOther {
		t.Fatalf("edit: %d %.300s", r.code, r.body)
	}
	if p, _ := f.m.Profiles().Get(ctx, "fast"); p.Pace != profiles.PaceHuman {
		t.Fatalf("after the edit: %q", p.Pace)
	}
	if r := f.post("/profiles/fast/edit", url.Values{"pace": {"slow"}}); r.code != http.StatusUnprocessableEntity {
		t.Fatalf("pace slow: %d, want 422", r.code)
	}
}

func TestProfilesShowTheirIcon(t *testing.T) {
	f := newFixture(t)
	for _, name := range []string{"google", "notion"} {
		f.profile(name)
	}
	ctx := context.Background()
	if _, _, err := f.m.Start(ctx, "google", ""); err != nil {
		t.Fatal(err)
	}
	f.writeIcon("google")
	if _, _, err := f.tokens.Create(ctx, "research-bot", true, nil); err != nil {
		t.Fatal(err)
	}
	notion, _ := f.m.Profiles().Get(ctx, "notion")
	fallback := fmt.Sprintf(`<span class="icon c-%s"><svg><use href="#g-%s"/>`, notion.Color(), notion.Glyph())
	for _, path := range []string{"/", "/profiles", "/profiles?view=table"} {
		r := f.get(path)
		want(t, r, http.StatusOK, `<span class="icon fav"><img src="/profiles/google/icon?v=`, fallback, `<symbol id="g-envelope"`)
		if strings.Contains(r.body, `class="initial"`) {
			t.Errorf("%s: a profile still has initials", path)
		}
	}
	want(t, f.get("/profiles/google"), http.StatusOK, `<span class="icon fav"><img src="/profiles/google/icon?v=`)
	want(t, f.get("/profiles/notion"), http.StatusOK, fallback)
	// Agents keep their initials.
	want(t, f.get("/agents"), http.StatusOK, `>RB</span>`)
	// The picker offers every glyph and colour, never orange or red.
	r := f.get("/profiles/notion/edit")
	for _, g := range profiles.Glyphs {
		want(t, r, http.StatusOK, `name="icon_glyph" value="`+g+`"`)
	}
	for _, c := range profiles.Colors {
		want(t, r, http.StatusOK, `name="icon_color" value="`+c+`"`)
	}
	if strings.Contains(r.body, `value="orange"`) || strings.Contains(r.body, `value="red"`) {
		t.Fatal("the picker offers a warm colour")
	}
	want(t, r, http.StatusOK, `id="icon-preview"`, `name="site"`)
}

// TestBrandLogoConsistency keeps the favicon, the Umbrel store icon, and the
// inline logo SVGs across UI, auth and handoff templates in sync (#119).
func TestBrandLogoConsistency(t *testing.T) {
	staticIcon, err := os.ReadFile("static/icon.svg")
	if err != nil {
		t.Fatal(err)
	}
	umbrelIcon, err := os.ReadFile("../../umbrel/yakitori-browserpier/icon.svg")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(staticIcon, umbrelIcon) {
		t.Fatalf("umbrel/yakitori-browserpier/icon.svg differs from internal/ui/static/icon.svg")
	}
	siteFavicon, err := os.ReadFile("../../site/public/favicon.svg")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(staticIcon, siteFavicon) {
		t.Fatalf("site/public/favicon.svg differs from internal/ui/static/icon.svg")
	}
	for path, wantSVG := range map[string]string{
		"../../site/src/assets/logo-light.svg": `<svg xmlns="http://www.w3.org/2000/svg" width="28" height="28" viewBox="0 0 28 28"><rect width="28" height="28" rx="7" fill="#0F172A"/><path d="M5.5 13.8h17M8.5 5.6v13M14 13.8v4.8M19.5 13.8v4.8" fill="none" stroke="#FFFFFF" stroke-width="2" stroke-linecap="round"/><polygon points="10.8,5.4 21.5,5.4 19,8.1 21.5,10.8 10.8,10.8" fill="#2F6BFF"/><path d="M5.5 22.2q4.25-1.5 8.5 0t8.5 0" fill="none" stroke="#2F6BFF" stroke-width="2" stroke-linecap="round"/></svg>`,
		"../../site/src/assets/logo-dark.svg":  `<svg xmlns="http://www.w3.org/2000/svg" width="28" height="28" viewBox="0 0 28 28"><rect width="28" height="28" rx="7" fill="#E8EDF5"/><path d="M5.5 13.8h17M8.5 5.6v13M14 13.8v4.8M19.5 13.8v4.8" fill="none" stroke="#111A2E" stroke-width="2" stroke-linecap="round"/><polygon points="10.8,5.4 21.5,5.4 19,8.1 21.5,10.8 10.8,10.8" fill="#2F6BFF"/><path d="M5.5 22.2q4.25-1.5 8.5 0t8.5 0" fill="none" stroke="#2F6BFF" stroke-width="2" stroke-linecap="round"/></svg>`,
	} {
		b, err := os.ReadFile(path) //nolint:gosec // fixed repo paths in test
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if strings.TrimSpace(string(b)) != wantSVG {
			t.Errorf("%s does not match the canonical navy logo SVG:\ngot:  %s\nwant: %s", path, strings.TrimSpace(string(b)), wantSVG)
		}
	}
	iconStr := string(staticIcon)
	for _, needle := range []string{
		`viewBox="0 0 28 28"`,
		`fill="#0F172A"`,
		`stroke="#FFFFFF"`,
		`fill="#2F6BFF"`,
		`stroke="#2F6BFF"`,
	} {
		if !strings.Contains(iconStr, needle) {
			t.Errorf("static/icon.svg missing %q", needle)
		}
	}
	if strings.Contains(iconStr, "#09090B") || strings.Contains(iconStr, "#FF6A3D") {
		t.Errorf("static/icon.svg uses an off-palette colour: %s", iconStr)
	}

	const wantInline = `<svg width="22" height="22" viewBox="0 0 28 28" aria-hidden="true"><rect width="28" height="28" rx="7" fill="#0F172A"/><path class="logo-mark" d="M5.5 13.8h17M8.5 5.6v13M14 13.8v4.8M19.5 13.8v4.8" fill="none" stroke="#FFFFFF" stroke-width="2" stroke-linecap="round"/><polygon points="10.8,5.4 21.5,5.4 19,8.1 21.5,10.8 10.8,10.8" fill="#2F6BFF"/><path d="M5.5 22.2q4.25-1.5 8.5 0t8.5 0" fill="none" stroke="#2F6BFF" stroke-width="2" stroke-linecap="round"/></svg>`
	for _, path := range []string{
		"templates/layout.html",
		"../auth/pages.html",
		"../handoff/handoff.html",
	} {
		b, err := os.ReadFile(path) //nolint:gosec // fixed repo paths in test
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if !strings.Contains(string(b), wantInline) {
			t.Errorf("%s does not carry the canonical inline navy logo SVG", path)
		}
	}

	// Verify /static/icon.svg is served with the expected bytes and MIME type.
	f := newFixture(t)
	r := f.get("/static/icon.svg")
	if r.code != http.StatusOK || r.body != iconStr {
		t.Fatalf("GET /static/icon.svg: status=%d len=%d want %d", r.code, len(r.body), len(iconStr))
	}
	if ct := r.header.Get("Content-Type"); !strings.HasPrefix(ct, "image/svg+xml") {
		t.Errorf("Content-Type = %q, want image/svg+xml", ct)
	}
}
