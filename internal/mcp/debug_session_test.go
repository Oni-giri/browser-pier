package mcp

import (
	"context"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
	"github.com/Oni-giri/browser-pier/internal/pagetools"
	"github.com/Oni-giri/browser-pier/internal/profiles"
)

func TestMCPBrowserDebugContract(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	cs := f.connect(f.all, versions[0], nil)

	// 1. Tool discovery and API-mode description contract.
	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	desc := ""
	for _, tl := range list.Tools {
		if tl.Name == "browser_debug" {
			desc = tl.Description
			break
		}
	}
	if !strings.HasPrefix(desc, "API mode only.") {
		t.Fatalf("browser_debug tool missing or wrong prefix: %q", desc)
	}

	// 2. MCP debugArgs fields match REST pagetools.DebugIn fields 1-for-1.
	jsonFields := func(v any) []string {
		var out []string
		ty := reflect.TypeOf(v)
		for i := range ty.NumField() {
			out = append(out, strings.Split(ty.Field(i).Tag.Get("json"), ",")[0])
		}
		slices.Sort(out)
		return out
	}
	mcpFields := slices.DeleteFunc(jsonFields(debugArgs{}), func(n string) bool { return n == "session_id" })
	restFields := jsonFields(pagetools.DebugIn{})
	if !slices.Equal(mcpFields, restFields) {
		t.Fatalf("MCP debugArgs fields %v != REST DebugIn fields %v", mcpFields, restFields)
	}

	// 3. Visual mode refusal.
	call(t, cs, "start_browser", map[string]any{"profile": "google"})
	vis, _ := f.m.Live("google")
	res, out := call(t, cs, "browser_debug", map[string]any{"session_id": vis.ID, "action": "status"})
	if !res.IsError || !strings.Contains(out, "Visual mode") {
		t.Fatalf("Visual mode browser_debug: isError=%t out=%q", res.IsError, out)
	}

	// 4. DevTools disabled API profile refusal.
	apiSess, _, err := f.m.Start(ctx, "github", profiles.ModeAPI)
	if err != nil {
		t.Fatal(err)
	}
	res, out = call(t, cs, "browser_debug", map[string]any{"session_id": apiSess.ID, "action": "status"})
	if !res.IsError || !strings.Contains(out, "DevTools are disabled") {
		t.Fatalf("disabled profile browser_debug: isError=%t out=%q", res.IsError, out)
	}

	// 5. Invalid arguments refusal.
	res, out = call(t, cs, "browser_debug", map[string]any{"session_id": apiSess.ID, "action": "invalid"})
	if !res.IsError || !strings.Contains(out, "want start, status, mark, clear or stop") {
		t.Fatalf("invalid action browser_debug: isError=%t out=%q", res.IsError, out)
	}

	// 6. Scoped token cannot access github's session.
	scopedCS := f.connect(f.scoped, versions[0], nil)
	res, out = call(t, scopedCS, "browser_debug", map[string]any{"session_id": apiSess.ID, "action": "status"})
	if !res.IsError || !strings.Contains(out, "no such session") {
		t.Fatalf("scoped token browser_debug: isError=%t out=%q", res.IsError, out)
	}

	// 7. End-to-end start/mark/status/clear/stop through MCP with secret scrubbing.
	p, err := f.m.Profiles().Get(ctx, "github")
	if err != nil {
		t.Fatal(err)
	}
	p.DevTools = true
	if _, err := f.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	const secret = "VaultMCPSecret88"
	if err := f.m.RegisterSecret(apiSess.ID, secret); err != nil {
		t.Fatal(err)
	}

	f.mu.Lock()
	f.cdp = debugBrowserResponse
	f.mu.Unlock()

	res, out = call(t, cs, "browser_debug", map[string]any{
		"session_id":    apiSess.ID,
		"action":        "start",
		"ttl_seconds":   120,
		"disable_cache": true,
	})
	if res.IsError || !strings.HasPrefix(out, "<untrusted-content-") || !strings.Contains(out, "state: active") {
		t.Fatalf("MCP start: isError=%t out=%s", res.IsError, out)
	}

	res, out = call(t, cs, "browser_debug", map[string]any{
		"session_id": apiSess.ID,
		"action":     "mark",
		"label":      "checkout " + secret,
	})
	if res.IsError || strings.Contains(out, secret) || !strings.Contains(out, "mark checkout") {
		t.Fatalf("MCP mark: isError=%t out=%s", res.IsError, out)
	}
	firstID := regexp.MustCompile(`([a-z][a-z0-9]{3}-g\d+-e\d+)`).FindString(out)
	if firstID == "" {
		t.Fatalf("MCP mark missing ID: %s", out)
	}

	res, out = call(t, cs, "browser_debug", map[string]any{"session_id": apiSess.ID, "action": "clear"})
	if res.IsError || !strings.Contains(out, "generation: 2") {
		t.Fatalf("MCP clear: isError=%t out=%s", res.IsError, out)
	}

	res, out = call(t, cs, "browser_debug", map[string]any{
		"session_id": apiSess.ID,
		"action":     "status",
		"after":      firstID,
	})
	if !res.IsError || !strings.Contains(out, "stale debug event id") {
		t.Fatalf("MCP stale after ID: isError=%t out=%s", res.IsError, out)
	}

	res, out = call(t, cs, "browser_debug", map[string]any{"session_id": apiSess.ID, "action": "stop"})
	if res.IsError || !strings.Contains(out, "state: stopped") {
		t.Fatalf("MCP stop: isError=%t out=%s", res.IsError, out)
	}
}

func debugBrowserResponse(m cdptest.Message) (any, error) {
	switch m.Method {
	case "Target.getTargets":
		return map[string]any{"targetInfos": []map[string]any{
			{"targetId": "T1", "type": "page", "url": "https://app.example/home", "title": "Home"},
		}}, nil
	case "Target.attachToTarget":
		return map[string]any{"sessionId": "S1"}, nil
	case "Page.getFrameTree":
		return map[string]any{"frameTree": map[string]any{
			"frame": map[string]any{"id": "F1", "loaderId": "L1", "url": "https://app.example/home"},
		}}, nil
	case "Page.createIsolatedWorld":
		return map[string]any{"executionContextId": 101}, nil
	case "Runtime.evaluate":
		return map[string]any{"result": map[string]any{"type": "object", "objectId": "obj-global"}}, nil
	case "Runtime.callFunctionOn":
		return map[string]any{"result": map[string]any{"type": "string", "value": "visible"}}, nil
	default:
		return map[string]any{}, nil
	}
}
