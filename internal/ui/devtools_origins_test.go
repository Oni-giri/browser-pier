package ui

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/profiles"
)

func (f *fixture) doJSON(c *http.Client, method, path, body string, headers ...string) reply {
	f.t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, f.srv.URL+path, r)
	if err != nil {
		f.t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := c.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return reply{resp.StatusCode, resp.Header.Get("Location"), string(b), resp.Header}
}

func TestDevToolsOriginsUIRoundTripAndRunningRejection(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// New profile form renders trusted origins, all-origins checkbox, and the
	// conspicuous isolated-development warning.
	want(t, f.get("/profiles/new"), http.StatusOK,
		`name="devtools_origins"`,
		`name="devtools_all_origins"`,
		"Isolated development warning",
		"metadata only",
	)

	// Invalid origin on create returns 422 and preserves raw input.
	badCreate := url.Values{
		"name":                       {"debug"},
		"mode":                       {"api"},
		"policy":                     {"pin"},
		"screen":                     {"1440x900"},
		"auto_stop":                  {"15"},
		"devtools_field":             {"1"},
		"devtools":                   {"1"},
		"devtools_origins_field":     {"1"},
		"devtools_origins":           {"https://*.example.com"},
		"devtools_all_origins_field": {"1"},
	}
	want(t, f.post("/profiles", badCreate), http.StatusUnprocessableEntity, "https://*.example.com")
	if _, err := f.m.Profiles().Get(ctx, "debug"); err == nil {
		t.Fatal("invalid create should not persist profile")
	}

	// Create profile with mixed-case, default-port, and IPv6 origins.
	form := url.Values{
		"name":                       {"debug"},
		"mode":                       {"api"},
		"policy":                     {"pin"},
		"screen":                     {"1440x900"},
		"auto_stop":                  {"15"},
		"devtools_field":             {"1"},
		"devtools":                   {"1"},
		"devtools_origins_field":     {"1"},
		"devtools_origins":           {"HTTPS://App.Example.com:443\nhttp://[0:0:0:0:0:0:0:1]:80\nhttps://app.example.com"},
		"devtools_all_origins_field": {"1"},
	}
	if r := f.post("/profiles", form); r.code != http.StatusSeeOther {
		t.Fatalf("create: %d %.400s", r.code, r.body)
	}
	p, err := f.m.Profiles().Get(ctx, "debug")
	if err != nil {
		t.Fatal(err)
	}
	if !p.DevTools || p.DevToolsAllOrigins || !slices.Equal(p.DevToolsOriginList(), []string{"https://app.example.com", "http://[::1]"}) {
		t.Fatalf("created profile = %+v", p)
	}

	// Edit page displays canonical origins and warning.
	const edit = "/profiles/debug/edit"
	want(t, f.get(edit), http.StatusOK,
		"https://app.example.com\nhttp://[::1]",
		"Isolated development warning",
	)

	// Enable all-origins via edit form, then explicitly clear both settings.
	form.Del("name")
	form.Set("devtools_all_origins", "1")
	if r := f.post(edit, form); r.code != http.StatusSeeOther {
		t.Fatalf("enable all origins: %d %.400s", r.code, r.body)
	}
	p, _ = f.m.Profiles().Get(ctx, "debug")
	if !p.DevToolsAllOrigins {
		t.Fatal("expected DevToolsAllOrigins = true")
	}

	form.Set("devtools_origins", "")
	form.Del("devtools_all_origins")
	if r := f.post(edit, form); r.code != http.StatusSeeOther {
		t.Fatalf("clear origins: %d %.400s", r.code, r.body)
	}
	p, _ = f.m.Profiles().Get(ctx, "debug")
	if p.DevToolsOrigins != "" || p.DevToolsAllOrigins || !p.DevToolsOriginPolicy().MetadataOnly() {
		t.Fatalf("expected metadata-only after UI clear: %+v", p)
	}

	// Set one origin while stopped, then start browser and verify running edits
	// to DevTools settings are rejected while unrelated edits still work.
	form.Set("devtools_origins", "https://app.example.com")
	if r := f.post(edit, form); r.code != http.StatusSeeOther {
		t.Fatalf("set origin: %d %.400s", r.code, r.body)
	}
	if _, _, err := f.m.Start(ctx, "debug", ""); err != nil {
		t.Fatal(err)
	}
	want(t, f.get(edit), http.StatusOK,
		`name="devtools" value="1" checked disabled`,
		`name="devtools_origins"`,
		`name="devtools_all_origins" value="1" disabled`,
	)

	// Crafted POST attempting to modify origins while running -> 422.
	form.Set("devtools_origins", "https://evil.example.com")
	want(t, f.post(edit, form), http.StatusUnprocessableEntity, "Stop the browser before changing DevTools settings")
	p, _ = f.m.Profiles().Get(ctx, "debug")
	if p.DevToolsOrigins != "https://app.example.com" || p.DevToolsAllOrigins {
		t.Fatalf("origins changed while running: %+v", p)
	}

	// Crafted POST attempting to enable all-origins while running -> 422.
	form.Set("devtools_origins", "https://app.example.com")
	form.Set("devtools_all_origins", "1")
	want(t, f.post(edit, form), http.StatusUnprocessableEntity, "Stop the browser before changing DevTools settings")
	p, _ = f.m.Profiles().Get(ctx, "debug")
	if p.DevToolsAllOrigins {
		t.Fatal("all_origins changed while running")
	}

	// Unrelated edit while running (omitting disabled devtools_*_field) succeeds.
	unrelated := url.Values{
		"mode":      {"api"},
		"policy":    {"pin"},
		"screen":    {"1440x900"},
		"auto_stop": {"15"},
		"site":      {"app.example.com"},
	}
	if r := f.post(edit, unrelated); r.code != http.StatusSeeOther {
		t.Fatalf("unrelated running edit: %d %.400s", r.code, r.body)
	}
	p, _ = f.m.Profiles().Get(ctx, "debug")
	if p.Site != "app.example.com" || p.DevToolsOrigins != "https://app.example.com" {
		t.Fatalf("unrelated edit unexpected state: %+v", p)
	}
}

func TestDevToolsManagementAPI(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.profile("debug")

	_, agentTok, err := f.tokens.Create(ctx, "agent-all", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	anon := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	const path = "/api/admin/profiles/debug/devtools"

	// Authorization: unauthenticated and agent tokens must get 401 JSON (never
	// 303 redirect and never agent-writable expansion).
	for _, tc := range []struct {
		name    string
		client  *http.Client
		method  string
		body    string
		headers []string
	}{
		{"anon_get", anon, http.MethodGet, "", nil},
		{"anon_patch", anon, http.MethodPatch, `{"devtools":true}`, nil},
		{"agent_get", anon, http.MethodGet, "", []string{"Authorization", "Bearer " + agentTok}},
		{"agent_patch", anon, http.MethodPatch, `{"devtools":true,"devtools_all_origins":true}`, []string{"Authorization", "Bearer " + agentTok}},
		{"agent_with_admin_cookie", f.client, http.MethodPatch, `{"devtools":true}`, []string{"Authorization", "Bearer " + agentTok}},
	} {
		r := f.doJSON(tc.client, tc.method, path, tc.body, tc.headers...)
		if r.code != http.StatusUnauthorized || !strings.Contains(r.header.Get("Content-Type"), "application/json") {
			t.Errorf("%s: code=%d ct=%q body=%s", tc.name, r.code, r.header.Get("Content-Type"), r.body)
		}
	}

	// Cross-origin PATCH is blocked by http.CrossOriginProtection.
	if r := f.doJSON(f.client, http.MethodPatch, path, `{"devtools":true}`, "Sec-Fetch-Site", "cross-site", "Origin", "https://evil.example"); r.code != http.StatusForbidden {
		t.Fatalf("cross-origin PATCH: code=%d body=%s", r.code, r.body)
	}

	// Default GET returns metadata-only empty state.
	decode := func(r reply, wantCode int) devToolsSettingsJSON {
		t.Helper()
		if r.code != wantCode {
			t.Fatalf("code=%d want %d body=%s", r.code, wantCode, r.body)
		}
		var out devToolsSettingsJSON
		if err := json.Unmarshal([]byte(r.body), &out); err != nil {
			t.Fatalf("decode %s: %v", r.body, err)
		}
		return out
	}

	got := decode(f.doJSON(f.client, http.MethodGet, path, ""), http.StatusOK)
	if got.DevTools || len(got.DevToolsOrigins) != 0 || got.DevToolsAllOrigins || !got.MetadataOnly || got.Warning != "" {
		t.Fatalf("default GET = %+v", got)
	}

	// Missing profile returns 404.
	if r := f.doJSON(f.client, http.MethodGet, "/api/admin/profiles/missing/devtools", ""); r.code != http.StatusNotFound {
		t.Fatalf("missing GET = %d %s", r.code, r.body)
	}

	// PATCH sets devtools and canonicalizes explicit origins.
	got = decode(f.doJSON(f.client, http.MethodPatch, path,
		`{"devtools":true,"devtools_origins":["HTTPS://App.Example.com:443","http://[::1]:80","https://app.example.com"]}`),
		http.StatusOK)
	if !got.DevTools || got.DevToolsAllOrigins || got.MetadataOnly || !slices.Equal(got.DevToolsOrigins, []string{"https://app.example.com", "http://[::1]"}) {
		t.Fatalf("PATCH origins = %+v", got)
	}

	// Omission semantics: omitting devtools and devtools_origins preserves them
	// while enabling devtools_all_origins returns the isolated-dev warning.
	got = decode(f.doJSON(f.client, http.MethodPatch, path, `{"devtools_all_origins":true}`), http.StatusOK)
	if !got.DevTools || !got.DevToolsAllOrigins || got.MetadataOnly || !slices.Equal(got.DevToolsOrigins, []string{"https://app.example.com", "http://[::1]"}) || !strings.Contains(got.Warning, "Isolated development only") {
		t.Fatalf("PATCH all_origins omission = %+v", got)
	}

	// Empty object omits all fields and preserves everything.
	got = decode(f.doJSON(f.client, http.MethodPatch, path, `{}`), http.StatusOK)
	if !got.DevTools || !got.DevToolsAllOrigins || len(got.DevToolsOrigins) != 2 {
		t.Fatalf("empty PATCH changed state = %+v", got)
	}

	// Explicit clearing: [] clears origins, false clears all-origins -> metadata only.
	got = decode(f.doJSON(f.client, http.MethodPatch, path, `{"devtools_origins":[]}`), http.StatusOK)
	if len(got.DevToolsOrigins) != 0 || !got.DevToolsAllOrigins || got.MetadataOnly {
		t.Fatalf("clear origins = %+v", got)
	}
	got = decode(f.doJSON(f.client, http.MethodPatch, path, `{"devtools_all_origins":false}`), http.StatusOK)
	if !got.DevTools || len(got.DevToolsOrigins) != 0 || got.DevToolsAllOrigins || !got.MetadataOnly || got.Warning != "" {
		t.Fatalf("clear all_origins = %+v", got)
	}

	// Invalid inputs: explicit null, unknown field, invalid origins, trailing JSON.
	for _, body := range []string{
		`{"devtools":null}`,
		`{"devtools_origins":null}`,
		`{"devtools_all_origins":null}`,
		`{"unknown_field":1}`,
		`{"devtools_origins":["ftp://example.com"]}`,
		`{"devtools_origins":["https://*.example.com"]}`,
		`{"devtools_origins":["https://user:pass@example.com"]}`,
		`{"devtools_origins":["https://example.com/path"]}`,
		`{"devtools_origins":["http://0177.0.0.1"]}`,
		`{"devtools_origins":["null"]}`,
		`{"devtools":true}{"devtools":false}`,
	} {
		if r := f.doJSON(f.client, http.MethodPatch, path, body); r.code != http.StatusBadRequest {
			t.Errorf("body %s: code=%d want 400 body=%s", body, r.code, r.body)
		}
	}

	// Running-profile PATCH rejection (409 Conflict).
	if _, _, err := f.m.Start(ctx, "debug", ""); err != nil {
		t.Fatal(err)
	}
	got = decode(f.doJSON(f.client, http.MethodGet, path, ""), http.StatusOK)
	if !got.Running {
		t.Fatal("expected running=true in GET")
	}
	if r := f.doJSON(f.client, http.MethodPatch, path, `{"devtools_origins":["https://app.example.com"]}`); r.code != http.StatusConflict {
		t.Fatalf("running PATCH: code=%d want 409 body=%s", r.code, r.body)
	}
	p, _ := f.m.Profiles().Get(ctx, "debug")
	if p.DevToolsOrigins != "" || p.DevToolsAllOrigins {
		t.Fatalf("running PATCH modified DB: %+v", p)
	}

	// Stop browser and confirm PATCH works again.
	if r := f.post("/profiles/debug/stop", nil); r.code != http.StatusSeeOther {
		t.Fatalf("stop: %d %s", r.code, r.body)
	}
	got = decode(f.doJSON(f.client, http.MethodPatch, path, `{"devtools_origins":["https://app.example.com"]}`), http.StatusOK)
	if got.Running || !slices.Equal(got.DevToolsOrigins, []string{"https://app.example.com"}) {
		t.Fatalf("post-stop PATCH = %+v", got)
	}
}

func TestDevToolsHoldPreventsTOCTOURace(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.profile("debug")

	const apiPath = "/api/admin/profiles/debug/devtools"
	const editPath = "/profiles/debug/edit"

	// Set an initial origin while stopped.
	if r := f.doJSON(f.client, http.MethodPatch, apiPath, `{"devtools":true,"devtools_origins":["https://app.example.com"]}`); r.code != http.StatusOK {
		t.Fatalf("initial PATCH: %d %s", r.code, r.body)
	}

	// Acquire a profile hold (as export/import or a concurrent DevTools update does).
	release, err := f.m.Hold("debug")
	if err != nil {
		t.Fatal(err)
	}

	// Management API PATCH must fail closed with 409 Conflict while held.
	if r := f.doJSON(f.client, http.MethodPatch, apiPath, `{"devtools_all_origins":true}`); r.code != http.StatusConflict {
		release()
		t.Fatalf("held PATCH: code=%d want 409 body=%s", r.code, r.body)
	}
	p, err := f.m.Profiles().Get(ctx, "debug")
	if err != nil {
		release()
		t.Fatal(err)
	}
	if p.DevToolsAllOrigins || p.DevToolsOrigins != "https://app.example.com" {
		release()
		t.Fatalf("held PATCH modified profile: %+v", p)
	}

	// UI edit changing DevTools settings must fail with 422 while held.
	form := url.Values{
		"mode":                       {"api"},
		"policy":                     {"pin"},
		"screen":                     {"1440x900"},
		"auto_stop":                  {"15"},
		"devtools_field":             {"1"},
		"devtools":                   {"1"},
		"devtools_origins_field":     {"1"},
		"devtools_origins":           {"https://other.example.com"},
		"devtools_all_origins_field": {"1"},
		"devtools_all_origins":       {"1"},
	}
	if r := f.post(editPath, form); r.code != http.StatusUnprocessableEntity {
		release()
		t.Fatalf("held UI edit: code=%d want 422 body=%.300s", r.code, r.body)
	}
	p, _ = f.m.Profiles().Get(ctx, "debug")
	if p.DevToolsAllOrigins || p.DevToolsOrigins != "https://app.example.com" {
		release()
		t.Fatalf("held UI edit modified profile: %+v", p)
	}

	// Releasing the hold lets both API PATCH and UI edit succeed.
	release()

	if r := f.doJSON(f.client, http.MethodPatch, apiPath, `{"devtools_origins":["https://next.example.com"]}`); r.code != http.StatusOK {
		t.Fatalf("post-release PATCH: %d %s", r.code, r.body)
	}
	p, _ = f.m.Profiles().Get(ctx, "debug")
	if p.DevToolsOrigins != "https://next.example.com" {
		t.Fatalf("post-release PATCH profile = %+v", p)
	}

	form.Set("devtools_origins", "https://final.example.com")
	form.Del("devtools_all_origins")
	if r := f.post(editPath, form); r.code != http.StatusSeeOther {
		t.Fatalf("post-release UI edit: %d %.300s", r.code, r.body)
	}
	p, _ = f.m.Profiles().Get(ctx, "debug")
	if p.DevToolsOrigins != "https://final.example.com" || p.DevToolsAllOrigins {
		t.Fatalf("post-release UI edit profile = %+v", p)
	}
}

type changeOnRead struct {
	io.Reader
	first func()
}

func (r changeOnRead) Read(b []byte) (int, error) { r.first(); return r.Reader.Read(b) }
func TestStaleFormCannotRestoreDevToolsGrants(t *testing.T) {
	f := newFixture(t)
	f.profile("debug")
	patch := func(body string) {
		t.Helper()
		if r := f.doJSON(f.client, "PATCH", "/api/admin/profiles/debug/devtools", body); r.code != 200 {
			t.Fatal(r.code)
		}
	}
	patch(`{"devtools":true,"devtools_all_origins":true}`)
	body := changeOnRead{strings.NewReader("mode=api&policy=pin&screen=1440x900&auto_stop=15"), sync.OnceFunc(func() {
		patch(`{"devtools_all_origins":false}`)
		if _, _, err := f.m.Start(t.Context(), "debug", profiles.ModeAPI); err != nil {
			t.Fatal(err)
		}
	})}
	req := httptest.NewRequest("POST", "/profiles/debug/edit", body)
	req.SetPathValue("name", "debug")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	f.app.saveProfile(w, req)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("save failed: %d", w.Code)
	}
	p, err := f.m.Profiles().Get(t.Context(), "debug")
	if err != nil {
		t.Fatal(err)
	}
	if p.DevToolsAllOrigins {
		t.Fatalf("stale form enabled all origins on a running profile (%d)", w.Code)
	}
}
