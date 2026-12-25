package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
	"github.com/Oni-giri/browser-pier/internal/profiles"
)

func TestMCPDevToolsOriginsContract(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// Configure "google" with DevTools + explicit trusted origin, keep "github"
	// as an ordinary profile without DevTools.
	p, err := f.m.Profiles().Get(ctx, "google")
	if err != nil {
		t.Fatal(err)
	}
	p.DefaultMode = profiles.ModeAPI
	p.DevTools = true
	p.DevToolsOrigins = "https://app.example.com"
	if _, err := f.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}

	cs := f.connect(f.all, versions[0], nil)

	// MCP exposes no tool that configures DevTools or trusted origins.
	toolsList, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range toolsList.Tools {
		lower := strings.ToLower(tl.Name)
		if strings.Contains(lower, "devtools") || strings.Contains(lower, "trusted_origin") {
			t.Errorf("unexpected MCP tool exposing DevTools config: %s", tl.Name)
		}
	}

	// list_profiles reflects explicit trusted origins on DevTools profiles and
	// stays compatible with ordinary profiles.
	res, out := call(t, cs, "list_profiles", nil)
	if res.IsError {
		t.Fatalf("list_profiles error: %s", out)
	}
	if !strings.Contains(out, "google:") || !strings.Contains(out, "DevTools enabled (trusted origins: https://app.example.com)") {
		t.Errorf("list_profiles missing trusted origins:\n%s", out)
	}
	if !strings.Contains(out, "github: stopped, visual mode, no proxy") || strings.Contains(out, "github: stopped, visual mode, DevTools") {
		t.Errorf("ordinary profile changed unexpectedly:\n%s", out)
	}

	// Check metadata-only and all-origins display in list_profiles too.
	p.DevToolsOrigins = ""
	p.DevToolsAllOrigins = false
	if _, err := f.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	_, out = call(t, cs, "list_profiles", nil)
	if !strings.Contains(out, "DevTools enabled (metadata only)") {
		t.Errorf("expected metadata-only label in list_profiles:\n%s", out)
	}

	p.DevToolsAllOrigins = true
	if _, err := f.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	_, out = call(t, cs, "list_profiles", nil)
	if !strings.Contains(out, "DevTools enabled (all HTTP(S) origins") {
		t.Errorf("expected all-origins warning label in list_profiles:\n%s", out)
	}

	// Restore explicit single trusted origin for runtime diagnostics check.
	p.DevToolsOrigins = "https://app.example.com"
	p.DevToolsAllOrigins = false
	if _, err := f.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}

	// Disabled profile (github) refuses browser_network in API mode.
	call(t, cs, "start_browser", map[string]any{"profile": "github", "mode": "api"})
	ghSess, _ := f.m.Live("github")
	res, out = call(t, cs, "browser_network", map[string]any{"session_id": ghSess.ID})
	if !res.IsError || !strings.Contains(out, "disabled") {
		t.Errorf("disabled browser_network = (%v, %s)", res.IsError, out)
	}

	// Visual mode refuses browser_network even on a DevTools-enabled profile.
	call(t, cs, "start_browser", map[string]any{"profile": "google", "mode": "visual"})
	visSess, _ := f.m.Live("google")
	res, out = call(t, cs, "browser_network", map[string]any{"session_id": visSess.ID})
	if !res.IsError || !strings.Contains(out, "Visual mode") {
		t.Errorf("Visual browser_network = (%v, %s)", res.IsError, out)
	}
	call(t, cs, "stop_browser", map[string]any{"session_id": visSess.ID})

	// API mode on DevTools profile with trusted origin: verify fenced,
	// origin-scoped, sanitized output through MCP browser_network.
	originMS := float64(time.Now().Add(time.Second).UnixMilli())
	const regSecret = "MCP_VAULT_SENTINEL_55"
	f.mu.Lock()
	f.cdp = func(m cdptest.Message) (any, error) {
		switch m.Method {
		case "Target.getTargets":
			return map[string]any{"targetInfos": []map[string]any{{"targetId": "p1", "type": "page", "url": "https://app.example.com/orders"}}}, nil
		case "Target.attachToTarget":
			return map[string]any{"sessionId": "sid1"}, nil
		case "Target.detachFromTarget":
			return map[string]any{}, nil
		case "Page.getFrameTree":
			return map[string]any{"frameTree": map[string]any{"frame": map[string]any{"id": "f1", "loaderId": "l1", "url": "https://app.example.com/orders"}}}, nil
		case "Page.createIsolatedWorld":
			return map[string]any{"executionContextId": 7}, nil
		case "Runtime.evaluate":
			return map[string]any{"result": map[string]any{"type": "object", "objectId": "global"}}, nil
		case "Runtime.callFunctionOn":
			var params struct {
				Expression string `json:"functionDeclaration"`
			}
			_ = json.Unmarshal(m.Params, &params)
			if strings.Contains(params.Expression, "visibilityState") {
				return map[string]any{"result": map[string]any{"type": "string", "value": "visible"}}, nil
			}
			return map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{
				"origin":    originMS,
				"available": true,
				"limited":   false,
				"resources": []map[string]any{
					{"id": 1, "start": 10, "duration": 25, "status": 200, "kind": "fetch", "url": "https://app.example.com/api/orders?view=open&token=MCP_FP_SNT_01"},
					{"id": 2, "start": 20, "duration": 35, "status": 302, "kind": "fetch", "url": "https://sso.idp.example/authorize?sso_hint=MCP_SSO_PARAM&code=MCP_SSO_SNT_02"},
					{"id": 3, "start": 30, "duration": 15, "status": 500, "kind": "fetch", "url": "https://app.example.com/api/secret?q=" + regSecret},
				},
			}}}, nil
		default:
			return nil, cdptest.Error{Message: "unexpected method: " + m.Method}
		}
	}
	f.mu.Unlock()

	call(t, cs, "start_browser", map[string]any{"profile": "google", "mode": "api"})
	apiSess, _ := f.m.Live("google")
	if err := f.m.RegisterSecret(apiSess.ID, regSecret); err != nil {
		t.Fatal(err)
	}

	res, out = call(t, cs, "browser_network", map[string]any{"session_id": apiSess.ID})
	if res.IsError {
		t.Fatalf("browser_network error: %s", out)
	}
	if !strings.Contains(out, "<untrusted-content") {
		t.Errorf("browser_network output must be fenced:\n%s", out)
	}
	if !strings.Contains(out, "https://app.example.com/api/orders?view=open&token=[redacted]") {
		t.Errorf("expected sanitized first-party query:\n%s", out)
	}
	if !strings.Contains(out, "https://sso.idp.example/authorize") {
		t.Errorf("expected SSO path metadata:\n%s", out)
	}
	for _, forbidden := range []string{"MCP_FP_SNT_01", "MCP_SSO_PARAM", "MCP_SSO_SNT_02", regSecret} {
		if strings.Contains(out, forbidden) {
			t.Errorf("MCP browser_network leaked %q:\n%s", forbidden, out)
		}
	}
}
