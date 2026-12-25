package profiles

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/db"
)

func TestParseDevToolsOrigin(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"https://app.example.com", "https://app.example.com"},
		{"HTTPS://App.Example.COM:443", "https://app.example.com"},
		{"http://localhost:80", "http://localhost"},
		{"http://localhost:3000", "http://localhost:3000"},
		{"http://app.example.com:443", "http://app.example.com:443"},
		{"https://app.example.com:80", "https://app.example.com:80"},
		{"https://app.example.com:8443", "https://app.example.com:8443"},
		{"http://127.0.0.1:80", "http://127.0.0.1"},
		{"https://127.0.0.1:443", "https://127.0.0.1"},
		{"http://127.0.0.1:8080", "http://127.0.0.1:8080"},
		{"http://[::1]:80", "http://[::1]"},
		{"http://[0:0:0:0:0:0:0:1]:3000", "http://[::1]:3000"},
		{"https://[2001:0DB8:0000:0000::1]:443", "https://[2001:db8::1]"},
		{"https://[2001:db8::1]:8443", "https://[2001:db8::1]:8443"},
		{"  https://staging.example.test  ", "https://staging.example.test"},
		{"http://backend-1:9000", "http://backend-1:9000"},
	}
	for _, tc := range valid {
		got, err := ParseDevToolsOrigin(tc.in)
		if err != nil {
			t.Errorf("ParseDevToolsOrigin(%q) error = %v, want %q", tc.in, err, tc.want)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseDevToolsOrigin(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"",
		"   ",
		"null",
		"about:blank",
		"data:text/html,hi",
		"blob:https://app.example.com/123",
		"file:///etc/passwd",
		"ftp://app.example.com",
		"ws://app.example.com",
		"wss://app.example.com",
		"javascript:alert(1)",
		"chrome://settings",
		"app.example.com",
		"//app.example.com",
		"https://",
		"https://*.example.com",
		"https://app.*.example.com",
		"https://app.example.com/",
		"https://app.example.com/api",
		"https://app.example.com?a=1",
		"https://app.example.com#frag",
		"https://user:pass@app.example.com",
		"https://user@app.example.com",
		"https://app.example.com\\@evil.example",
		"https://app.example.com.",
		"https://.app.example.com",
		"https://app..example.com",
		"https://-app.example.com",
		"https://app-.example.com",
		"https://app.example.com:",
		"https://app.example.com:0",
		"https://app.example.com:080",
		"https://app.example.com:65536",
		"https://app.example.com:abc",
		"http://0177.0.0.1",
		"http://0x7f000001",
		"http://0x7f.0.0.1",
		"http://2130706433",
		"http://127.1",
		"http://127.0.1",
		"http://::1",
		"http://[127.0.0.1]",
		"http://[::1",
		"http://[fe80::1%eth0]",
		"http://[fe80::1%25eth0]",
		"https://app%2eexample.com",
		"https://app.example.com\nhttps://evil.example",
		"https://app.example.com\x00",
		"https://exämple.com",
	}
	for _, raw := range invalid {
		if got, err := ParseDevToolsOrigin(raw); err == nil {
			t.Errorf("ParseDevToolsOrigin(%q) = %q, want error", raw, got)
		}
	}
}

func TestDevToolsOriginPolicyMatching(t *testing.T) {
	// Default empty policy (DevTools on, no origins, all-origins off): metadata only.
	emptyPol, err := NewDevToolsOriginPolicy(true, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !emptyPol.MetadataOnly() || emptyPol.AllOrigins() {
		t.Fatalf("empty policy: metadataOnly=%v all=%v", emptyPol.MetadataOnly(), emptyPol.AllOrigins())
	}
	if emptyPol.AllowsURL("https://app.example.com/api") || emptyPol.AllowsOrigin("https://app.example.com") {
		t.Fatal("empty policy must not allow any origin")
	}

	// Disabled DevTools denies everything even if origins / allOrigins are passed.
	disabledPol, err := NewDevToolsOriginPolicy(false, true, []string{"https://app.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if disabledPol.Enabled() || !disabledPol.MetadataOnly() || disabledPol.AllOrigins() {
		t.Fatalf("disabled policy must fail closed: %+v", disabledPol)
	}
	if disabledPol.AllowsURL("https://app.example.com/api") {
		t.Fatal("disabled policy allowed URL")
	}

	// Explicit origins policy.
	pol, err := NewDevToolsOriginPolicy(true, false, []string{
		"HTTPS://App.Example.com:443",
		"http://[::1]:80",
		"https://api.example.com:8443",
	})
	if err != nil {
		t.Fatal(err)
	}
	if pol.MetadataOnly() || pol.AllOrigins() {
		t.Fatalf("explicit policy flags wrong: metadataOnly=%v all=%v", pol.MetadataOnly(), pol.AllOrigins())
	}

	allowedURLs := []string{
		"https://app.example.com/api/orders?page=1",
		"HTTPS://APP.EXAMPLE.COM:443/dashboard",
		"http://[::1]/health",
		"http://[0:0:0:0:0:0:0:1]:80/health",
		"https://api.example.com:8443/v1/items",
	}
	for _, u := range allowedURLs {
		if !pol.AllowsURL(u) {
			t.Errorf("explicit policy should allow %q", u)
		}
	}

	deniedURLs := []string{
		// Suffix and subdomain tricks
		"https://app.example.com.evil.com/api",
		"https://evil-app.example.com/api",
		"https://sub.app.example.com/api",
		"https://evil.com/https://app.example.com",
		// Scheme & port mismatches
		"http://app.example.com/api",
		"https://app.example.com:8443/api",
		"https://api.example.com/v1/items",
		"http://[::1]:3000/health",
		// Userinfo and backslash authority tricks
		"https://app.example.com@evil.com/api",
		"https://user:pass@app.example.com/api",
		"https://app.example.com\\@evil.com/api",
		// Trailing dot / non-canonical IPv4
		"https://app.example.com./api",
		"http://0177.0.0.1/api",
		// Opaque and non-HTTP(S) origins
		"null",
		"about:blank",
		"data:text/html,hello",
		"blob:https://app.example.com/550e8400-e29b-41d4-a716-446655440000",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"ws://app.example.com/socket",
		"wss://app.example.com/socket",
		"/relative/path",
		"",
	}
	for _, u := range deniedURLs {
		if pol.AllowsURL(u) {
			t.Errorf("explicit policy must deny %q", u)
		}
	}

	// Redirect chains: every hop must be trusted.
	if !pol.AllowsRedirect("https://app.example.com/login", "https://api.example.com:8443/session") {
		t.Error("redirect between two trusted origins should be allowed")
	}
	for _, chain := range [][]string{
		{},
		{"https://app.example.com/login", "https://sso.idp.example/authorize"},
		{"https://sso.idp.example/callback", "https://app.example.com/auth"},
		{"https://app.example.com/a", "https://sso.idp.example/b", "https://app.example.com/c"},
		{"https://app.example.com/a", "data:text/html,hi"},
		{"https://app.example.com/a", "about:blank"},
	} {
		if pol.AllowsRedirectChain(chain...) {
			t.Errorf("redirect chain %v must be denied", chain)
		}
	}

	// ResolveRedirectURL safety checks.
	if got, ok := ResolveRedirectURL("https://app.example.com/start", "/next?view=1"); !ok || got != "https://app.example.com/next?view=1" {
		t.Errorf("relative redirect = (%q, %v)", got, ok)
	}
	if got, ok := ResolveRedirectURL("https://app.example.com/start", "//sso.idp.example/authorize"); !ok || pol.AllowsURL(got) {
		t.Errorf("protocol-relative redirect to SSO = (%q, %v), allowed=%v", got, ok, pol.AllowsURL(got))
	}
	for _, badLoc := range []string{"", `\\evil.example/x`, "javascript:alert(1)", "data:text/html,1", "https://u:p@app.example.com/x", "https://app.example.com/\r\nSet-Cookie: a=1"} {
		if got, ok := ResolveRedirectURL("https://app.example.com/start", badLoc); ok {
			t.Errorf("ResolveRedirectURL(%q) = %q, want fail closed", badLoc, got)
		}
	}

	// Explicit all-origins policy: allows any valid HTTP(S) origin, still fails
	// closed on opaque, non-HTTP(S), malformed, and userinfo-bearing URLs.
	allPol, err := NewDevToolsOriginPolicy(true, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if allPol.MetadataOnly() || !allPol.AllOrigins() {
		t.Fatalf("all-origins flags wrong: metadataOnly=%v all=%v", allPol.MetadataOnly(), allPol.AllOrigins())
	}
	if !allPol.AllowsURL("https://any-site.example/api") || !allPol.AllowsURL("http://[::1]:9000/test") {
		t.Error("all-origins policy should allow valid HTTP(S) URLs")
	}
	for _, opaque := range []string{
		"null",
		"about:blank",
		"data:text/plain,abc",
		"blob:https://any-site.example/id",
		"file:///etc/passwd",
		"javascript:void(0)",
		"https://user:pass@any-site.example/api",
		"https://any-site.example\\@evil.com/x",
	} {
		if allPol.AllowsURL(opaque) || allPol.AllowsOrigin(opaque) {
			t.Errorf("all-origins policy must still deny opaque/malformed %q", opaque)
		}
	}
	if allPol.AllowsRedirect("https://any-site.example/start", "data:text/html,hi") {
		t.Error("all-origins policy must deny redirect into opaque origin")
	}
}

func TestStoreDevToolsOriginsPersistenceAndValidation(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "profiles.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	store := NewStore(d)

	// Default profile is metadata-only and comparable.
	p := New("debug")
	p.DefaultMode = ModeAPI
	p.DevTools = true
	created, err := store.Create(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.Get(ctx, "debug")
	if err != nil {
		t.Fatal(err)
	}
	if got != created {
		t.Fatalf("Profile comparability / round-trip mismatch: got %+v want %+v", got, created)
	}
	if !got.DevToolsOriginPolicy().MetadataOnly() || got.DevToolsOrigins != "" || got.DevToolsAllOrigins {
		t.Fatalf("new DevTools profile should default to metadata only: %+v", got)
	}

	// Update normalizes and deduplicates origins.
	got.DevToolsOrigins = "HTTPS://App.Example.com:443\n\nhttp://[::1]:80\nhttps://app.example.com\n"
	got.DevToolsAllOrigins = true
	updated, err := store.Update(ctx, got)
	if err != nil {
		t.Fatal(err)
	}
	wantOrigins := []string{"https://app.example.com", "http://[::1]"}
	if !slices.Equal(updated.DevToolsOriginList(), wantOrigins) || !updated.DevToolsAllOrigins {
		t.Fatalf("updated origins = %v, all = %v", updated.DevToolsOriginList(), updated.DevToolsAllOrigins)
	}
	if updated.DevToolsOrigins != strings.Join(wantOrigins, "\n") {
		t.Fatalf("stored canonical text = %q", updated.DevToolsOrigins)
	}

	// Explicit clearing restores metadata-only.
	updated.DevToolsOrigins = ""
	updated.DevToolsAllOrigins = false
	cleared, err := store.Update(ctx, updated)
	if err != nil {
		t.Fatal(err)
	}
	if !cleared.DevToolsOriginPolicy().MetadataOnly() || cleared.DevToolsOrigins != "" || cleared.DevToolsAllOrigins {
		t.Fatalf("cleared profile should be metadata only: %+v", cleared)
	}

	// Invalid origins rejected by Create and Update.
	bad := New("bad")
	bad.DevToolsOrigins = "https://*.example.com"
	if _, err := store.Create(ctx, bad); err == nil {
		t.Fatal("expected invalid origin error on Create")
	}
	cleared.DevToolsOrigins = "ftp://example.com"
	if _, err := store.Update(ctx, cleared); err == nil {
		t.Fatal("expected invalid origin error on Update")
	}

	// Cap at MaxDevToolsOrigins.
	var tooMany []string
	for i := range MaxDevToolsOrigins + 1 {
		tooMany = append(tooMany, fmt.Sprintf("https://app-%d.example.com", i))
	}
	cleared.DevToolsOrigins = strings.Join(tooMany, "\n")
	if _, err := store.Update(ctx, cleared); err == nil {
		t.Fatal("expected max origins error")
	}
}
