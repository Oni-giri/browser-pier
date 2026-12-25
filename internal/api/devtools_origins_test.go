package api

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/profiles"
)

func TestAPIDevToolsOriginsReadOnlyAndNoAgentExpansion(t *testing.T) {
	f := newHandlerFixture(t)
	ctx := context.Background()

	// Configure "google" as a DevTools-enabled profile with trusted origins;
	// leave "github" as an ordinary profile (DevTools disabled).
	p, err := f.profiles.Get(ctx, "google")
	if err != nil {
		t.Fatal(err)
	}
	p.DevTools = true
	p.DevToolsOrigins = "HTTPS://App.Example.com:443\nhttp://[::1]:80"
	p.DevToolsAllOrigins = false
	if _, err := f.profiles.Update(ctx, p); err != nil {
		t.Fatal(err)
	}

	// GET /api/profiles exposes read-only trusted origins on DevTools profiles
	// and omits them on ordinary profiles.
	var list struct {
		Profiles []profileJSON `json:"profiles"`
	}
	if code := f.call(f.all, http.MethodGet, "/api/profiles", "", &list); code != http.StatusOK {
		t.Fatalf("GET /api/profiles: %d", code)
	}
	byName := map[string]profileJSON{}
	for _, pr := range list.Profiles {
		byName[pr.Name] = pr
	}
	if g := byName["google"]; !g.DevTools || g.DevToolsAllOrigins || !slices.Equal(g.DevToolsOrigins, []string{"https://app.example.com", "http://[::1]"}) {
		t.Fatalf("google profileJSON = %+v", g)
	}
	if gh := byName["github"]; gh.DevTools || gh.DevToolsAllOrigins || len(gh.DevToolsOrigins) != 0 {
		t.Fatalf("ordinary profile github should have no DevTools settings: %+v", gh)
	}

	// Agents cannot set devtools, devtools_origins, or devtools_all_origins via
	// POST /api/profiles (strict unknown-field rejection, no agent-writable expansion).
	for _, body := range []string{
		`{"name":"agent-dt","devtools":true}`,
		`{"name":"agent-orig","devtools_origins":["https://app.example.com"]}`,
		`{"name":"agent-all","devtools_all_origins":true}`,
	} {
		var e map[string]string
		if code := f.call(f.all, http.MethodPost, "/api/profiles", body, &e); code != http.StatusBadRequest {
			t.Errorf("POST /api/profiles %s: code=%d want 400 (%v)", body, code, e)
		}
	}

	// Visual mode refuses DevTools diagnostics with 409 even when trusted
	// origins or all-origins are configured on the profile.
	p, _ = f.profiles.Get(ctx, "google")
	p.DevToolsAllOrigins = true
	if _, err := f.profiles.Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	vis := f.start(f.all, "google", string(profiles.ModeVisual))
	for _, tool := range []string{"console", "network", "diagnose", "performance"} {
		var e map[string]string
		if code := f.call(f.all, http.MethodPost, "/api/sessions/"+vis.ID+"/"+tool, `{}`, &e); code != http.StatusConflict || !strings.Contains(e["error"], "Visual mode") {
			t.Errorf("Visual %s: code=%d err=%v", tool, code, e)
		}
	}

	// Disabled DevTools profile refuses diagnostics with 403 even if origins
	// were persisted while DevTools is off.
	gh, _ := f.profiles.Get(ctx, "github")
	gh.DevTools = false
	gh.DevToolsOrigins = "https://app.example.com"
	if _, err := f.profiles.Update(ctx, gh); err != nil {
		t.Fatal(err)
	}
	apiSess := f.start(f.all, "github", string(profiles.ModeAPI))
	for _, tool := range []string{"console", "network", "diagnose", "performance"} {
		var e map[string]string
		if code := f.call(f.all, http.MethodPost, "/api/sessions/"+apiSess.ID+"/"+tool, `{}`, &e); code != http.StatusForbidden {
			t.Errorf("disabled %s: code=%d want 403 (%v)", tool, code, e)
		}
	}
}
