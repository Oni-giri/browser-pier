package mcp

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
	"github.com/Oni-giri/browser-pier/internal/pagetools"
	"github.com/Oni-giri/browser-pier/internal/profiles"
)

func TestMCPBrowserConsoleContract(t *testing.T) {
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
		if tl.Name == "browser_console" {
			desc = tl.Description
			break
		}
	}
	if !strings.HasPrefix(desc, "API mode only.") || !strings.Contains(desc, "worker") {
		t.Fatalf("browser_console tool missing or wrong description: %q", desc)
	}

	// 2. MCP consoleArgs fields match REST pagetools.ConsoleIn fields 1-for-1.
	jsonFields := func(v any) []string {
		var out []string
		ty := reflect.TypeOf(v)
		for i := range ty.NumField() {
			out = append(out, strings.Split(ty.Field(i).Tag.Get("json"), ",")[0])
		}
		slices.Sort(out)
		return out
	}
	mcpFields := slices.DeleteFunc(jsonFields(consoleArgs{}), func(n string) bool { return n == "session_id" })
	restFields := jsonFields(pagetools.ConsoleIn{})
	if !slices.Equal(mcpFields, restFields) {
		t.Fatalf("MCP consoleArgs fields %v != REST ConsoleIn fields %v", mcpFields, restFields)
	}

	// 3. Visual mode refusal.
	call(t, cs, "start_browser", map[string]any{"profile": "google"})
	vis, _ := f.m.Live("google")
	res, out := call(t, cs, "browser_console", map[string]any{"session_id": vis.ID})
	if !res.IsError || !strings.Contains(out, "Visual mode") {
		t.Fatalf("Visual mode browser_console: isError=%t out=%q", res.IsError, out)
	}

	// 4. DevTools disabled API profile refusal.
	apiSess, _, err := f.m.Start(ctx, "github", profiles.ModeAPI)
	if err != nil {
		t.Fatal(err)
	}
	res, out = call(t, cs, "browser_console", map[string]any{"session_id": apiSess.ID})
	if !res.IsError || !strings.Contains(out, "DevTools are disabled") {
		t.Fatalf("disabled profile browser_console: isError=%t out=%q", res.IsError, out)
	}

	// 5. Invalid arguments refusal (400).
	for _, args := range []map[string]any{
		{"session_id": apiSess.ID, "levels": []string{"bogus"}},
		{"session_id": apiSess.ID, "context": "iframe"},
		{"session_id": apiSess.ID, "after": "bad"},
		{"session_id": apiSess.ID, "limit": 0},
	} {
		res, out = call(t, cs, "browser_console", args)
		if !res.IsError {
			t.Fatalf("invalid args %v unexpectedly succeeded: %s", args, out)
		}
	}

	// 6. Scoped token cannot access github's session.
	scopedCS := f.connect(f.scoped, versions[0], nil)
	res, out = call(t, scopedCS, "browser_console", map[string]any{"session_id": apiSess.ID})
	if !res.IsError || !strings.Contains(out, "no such session") {
		t.Fatalf("scoped token browser_console: isError=%t out=%q", res.IsError, out)
	}

	// 7. End-to-end capture mode through MCP (no extra token grant required).
	p, err := f.m.Profiles().Get(ctx, "github")
	if err != nil {
		t.Fatal(err)
	}
	p.DevTools = true
	if _, err := f.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}

	f.mu.Lock()
	f.cdp = func(m cdptest.Message) (any, error) {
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
	f.mu.Unlock()

	res, out = call(t, cs, "browser_debug", map[string]any{
		"session_id": apiSess.ID,
		"action":     "start",
	})
	if res.IsError || !strings.Contains(out, "state: active") {
		t.Fatalf("MCP debug start: isError=%t out=%s", res.IsError, out)
	}

	res, out = call(t, cs, "browser_console", map[string]any{
		"session_id": apiSess.ID,
		"levels":     []string{"log", "error"},
		"context":    "all",
		"limit":      25,
	})
	if res.IsError || !strings.HasPrefix(out, "<untrusted-content-") || !strings.Contains(out, "source: debug recording ") || !strings.Contains(out, "coverage: complete") {
		t.Fatalf("MCP browser_console during capture: isError=%t out=%s", res.IsError, out)
	}

	// Stale cursor returns error.
	res, out = call(t, cs, "browser_console", map[string]any{
		"session_id": apiSess.ID,
		"after":      "zzzz-g9-e1",
	})
	if !res.IsError || !strings.Contains(out, "stale debug event id") {
		t.Fatalf("MCP browser_console stale cursor: isError=%t out=%s", res.IsError, out)
	}

	res, out = call(t, cs, "browser_debug", map[string]any{"session_id": apiSess.ID, "action": "stop"})
	if res.IsError || !strings.Contains(out, "state: stopped") {
		t.Fatalf("MCP debug stop: isError=%t out=%s", res.IsError, out)
	}
	// Retained stopped capture still readable via browser_console.
	res, out = call(t, cs, "browser_console", map[string]any{"session_id": apiSess.ID})
	if res.IsError || !strings.Contains(out, "state: stopped") {
		t.Fatalf("MCP browser_console after stop: isError=%t out=%s", res.IsError, out)
	}
}
