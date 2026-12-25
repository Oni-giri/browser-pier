package mcp

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
	"github.com/Oni-giri/browser-pier/internal/pagetools"
	"github.com/Oni-giri/browser-pier/internal/profiles"
)

func TestMCPBrowserNetworkAndRequestContract(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	cs := f.connect(f.all, versions[0], nil)

	// 1. Tool discovery and API-mode description contract for both tools.
	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	descs := map[string]string{}
	for _, tl := range list.Tools {
		descs[tl.Name] = tl.Description
	}
	for _, name := range []string{"browser_network", "browser_request"} {
		if !strings.HasPrefix(descs[name], "API mode only.") || !strings.Contains(descs[name], "WebSocket") || !strings.Contains(descs[name], "SSE") {
			t.Fatalf("%s missing or wrong description prefix: %q", name, descs[name])
		}
	}

	// 2. MCP args match REST pagetools input structs 1-for-1 (minus session_id).
	jsonFields := func(v any) []string {
		var out []string
		ty := reflect.TypeOf(v)
		for i := range ty.NumField() {
			out = append(out, strings.Split(ty.Field(i).Tag.Get("json"), ",")[0])
		}
		slices.Sort(out)
		return out
	}
	if got, want := slices.DeleteFunc(jsonFields(networkArgs{}), func(n string) bool { return n == "session_id" }), jsonFields(pagetools.NetworkIn{}); !slices.Equal(got, want) {
		t.Fatalf("MCP networkArgs fields %v != REST NetworkIn fields %v", got, want)
	}
	if got, want := slices.DeleteFunc(jsonFields(requestArgs{}), func(n string) bool { return n == "session_id" }), jsonFields(pagetools.RequestIn{}); !slices.Equal(got, want) {
		t.Fatalf("MCP requestArgs fields %v != REST RequestIn fields %v", got, want)
	}

	// 3. Visual mode refusal for both tools.
	call(t, cs, "start_browser", map[string]any{"profile": "google"})
	vis, _ := f.m.Live("google")
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"browser_network", map[string]any{"session_id": vis.ID}},
		{"browser_request", map[string]any{"session_id": vis.ID, "request_id": "abcd-g1-r1"}},
	} {
		res, out := call(t, cs, tc.tool, tc.args)
		if !res.IsError || !strings.Contains(out, "Visual mode") {
			t.Fatalf("Visual mode %s: isError=%t out=%q", tc.tool, res.IsError, out)
		}
	}

	// 4. DevTools disabled API profile refusal for both tools.
	apiSess, _, err := f.m.Start(ctx, "github", profiles.ModeAPI)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"browser_network", map[string]any{"session_id": apiSess.ID}},
		{"browser_request", map[string]any{"session_id": apiSess.ID, "request_id": "abcd-g1-r1"}},
	} {
		res, out := call(t, cs, tc.tool, tc.args)
		if !res.IsError || !strings.Contains(out, "DevTools are disabled") {
			t.Fatalf("disabled profile %s: isError=%t out=%q", tc.tool, res.IsError, out)
		}
	}

	// 5. Invalid inputs return tool errors.
	if res, out := call(t, cs, "browser_network", map[string]any{"session_id": apiSess.ID, "status": "999"}); !res.IsError || !strings.Contains(out, "status:") {
		t.Fatalf("invalid browser_network status: isError=%t out=%q", res.IsError, out)
	}
	if res, out := call(t, cs, "browser_request", map[string]any{"session_id": apiSess.ID, "request_id": "bad-id"}); !res.IsError || !strings.Contains(out, "invalid recorded request id") {
		t.Fatalf("invalid browser_request id: isError=%t out=%q", res.IsError, out)
	}

	if res, out := call(t, cs, "browser_network", map[string]any{"session_id": apiSess.ID, "resource_type": "raw_frames"}); !res.IsError || !strings.Contains(out, "resource_type:") {
		t.Fatalf("unknown stream filter: %s", out)
	}

	// 6. Scoped token cannot access github's session.
	scopedCS := f.connect(f.scoped, versions[0], nil)
	if res, out := call(t, scopedCS, "browser_request", map[string]any{"session_id": apiSess.ID, "request_id": "abcd-g1-r1"}); !res.IsError || !strings.Contains(out, "no such session") {
		t.Fatalf("scoped browser_request: isError=%t out=%q", res.IsError, out)
	}

	// 7. Enable DevTools: non-recorded browser_network works; filtered without recording returns conflict;
	//    recorded browser_network returns fenced summary and stale browser_request returns conflict.
	p, err := f.m.Profiles().Get(ctx, "github")
	if err != nil {
		t.Fatal(err)
	}
	p.DevTools = true
	p.DevToolsOrigins = "https://app.example"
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
			if !strings.Contains(string(m.Params), "getEntriesByType") {
				return map[string]any{"result": map[string]any{"type": "string", "value": "visible"}}, nil
			}
			return map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{
				"available": true, "origin": time.Now().UnixMilli(), "resources": []map[string]any{{"url": "https://app.example/app.js", "kind": "script", "status": 200, "duration": 5, "id": 1}},
			}}}, nil
		default:
			return map[string]any{}, nil
		}
	}
	f.mu.Unlock()

	// Non-recorded compatibility via MCP.
	if res, out := call(t, cs, "browser_network", map[string]any{"session_id": apiSess.ID}); res.IsError || !strings.HasPrefix(out, "<untrusted-content-") || !strings.Contains(out, "app.js") {
		t.Fatalf("non-recorded MCP browser_network: isError=%t out=%s", res.IsError, out)
	}
	if res, out := call(t, cs, "browser_network", map[string]any{"session_id": apiSess.ID, "method": "POST"}); !res.IsError || !strings.Contains(out, "no active or retained debug recording") {
		t.Fatalf("filtered MCP browser_network without recording: isError=%t out=%s", res.IsError, out)
	}

	// Start recording, list via browser_network with combined filters, verify stale browser_request returns error.
	if res, out := call(t, cs, "browser_debug", map[string]any{"session_id": apiSess.ID, "action": "start"}); res.IsError {
		t.Fatalf("MCP debug start failed: %s", out)
	}
	if res, out := call(t, cs, "browser_network", map[string]any{
		"session_id":    apiSess.ID,
		"url":           "/api/save",
		"method":        "POST",
		"status":        "422",
		"resource_type": "fetch",
		"limit":         10,
	}); res.IsError || !strings.HasPrefix(out, "<untrusted-content-") || !strings.Contains(out, "filters: url=/api/save, method=POST, status=422, resource_type=fetch") {
		t.Fatalf("recorded MCP browser_network: isError=%t out=%s", res.IsError, out)
	}
	for kind, canonical := range map[string]string{"websocket": "websocket", "sse": "eventsource", "eventsource": "eventsource"} {
		res, out := call(t, cs, "browser_network", map[string]any{"session_id": apiSess.ID, "resource_type": kind})
		if res.IsError || !strings.HasPrefix(out, "<untrusted-content-") || !strings.Contains(out, "filters: resource_type="+canonical) {
			t.Fatalf("stream filter %s: %s", kind, out)
		}
	}
	if res, out := call(t, cs, "browser_request", map[string]any{"session_id": apiSess.ID, "request_id": "zzzz-g1-r1"}); !res.IsError || !strings.Contains(out, "stale or unknown request id") {
		t.Fatalf("stale MCP browser_request: isError=%t out=%s", res.IsError, out)
	}
	if res, out := call(t, cs, "browser_debug", map[string]any{"session_id": apiSess.ID, "action": "stop"}); res.IsError {
		t.Fatalf("MCP debug stop failed: %s", out)
	}
}
