package mcp

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Oni-giri/browser-pier/internal/pagetools"
)

func TestPerformanceMCPContract(t *testing.T) {
	// MCP performanceArgs fields (excluding session_id) must match REST PerformanceIn.
	names := func(v any) []string {
		var out []string
		ty := reflect.TypeOf(v)
		for i := range ty.NumField() {
			out = append(out, strings.Split(ty.Field(i).Tag.Get("json"), ",")[0])
		}
		slices.Sort(out)
		return out
	}
	mcpFields := slices.DeleteFunc(names(performanceArgs{}), func(n string) bool { return n == "session_id" })
	restFields := names(pagetools.PerformanceIn{})
	if !slices.Equal(mcpFields, restFields) {
		t.Fatalf("MCP performance fields %v != REST fields %v", mcpFields, restFields)
	}

	// Verify observe_ms forwarding through MCP to REST (and existing caller compatibility without observe_ms).
	cs, fakeAPI := leakyServer(t, true)
	fakeAPI.mu.Lock()
	fakeAPI.ok = true
	fakeAPI.text = "ok"
	fakeAPI.mu.Unlock()

	list, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var perfTool *sdk.Tool
	for _, tl := range list.Tools {
		if tl.Name == "browser_performance" {
			perfTool = tl
			break
		}
	}
	if perfTool == nil {
		t.Fatal("browser_performance tool not listed")
	}
	for _, want := range []string{"API mode only.", "DevTools", "observe_ms", "DNS", "LCP", "CLS", "INP"} {
		if !strings.Contains(perfTool.Description, want) {
			t.Errorf("browser_performance description missing %q: %q", want, perfTool.Description)
		}
	}

	// Existing callers passing only session_id send an empty object {}.
	if _, err := cs.CallTool(context.Background(), &sdk.CallToolParams{
		Name:      "browser_performance",
		Arguments: map[string]any{"session_id": "s1"},
	}); err != nil {
		t.Fatal(err)
	}
	fakeAPI.mu.Lock()
	gotDefault := strings.TrimSpace(fakeAPI.body)
	fakeAPI.mu.Unlock()
	if gotDefault != `{}` {
		t.Errorf("default body = %q, want {}", gotDefault)
	}

	// Explicit observe_ms is forwarded cleanly.
	if _, err := cs.CallTool(context.Background(), &sdk.CallToolParams{
		Name:      "browser_performance",
		Arguments: map[string]any{"session_id": "s1", "observe_ms": 300},
	}); err != nil {
		t.Fatal(err)
	}
	fakeAPI.mu.Lock()
	gotObserve := strings.TrimSpace(fakeAPI.body)
	fakeAPI.mu.Unlock()
	var sent pagetools.PerformanceIn
	if err := json.Unmarshal([]byte(gotObserve), &sent); err != nil || sent.ObserveMS != 300 {
		t.Errorf("forwarded body = %q, want observe_ms=300", gotObserve)
	}

	// Gate and invalid-input behavior against the full in-process API fixture.
	f := newFixture(t)
	session := f.connect(f.all, versions[0], nil)
	call(t, session, "start_browser", map[string]any{"profile": "github", "mode": "api"})
	s, _ := f.m.Live("github")

	// Disabled DevTools returns tool error mentioning DevTools.
	res, out := call(t, session, "browser_performance", map[string]any{"session_id": s.ID})
	if !res.IsError || !strings.Contains(out, "DevTools") {
		t.Errorf("disabled DevTools via MCP: err=%v out=%q", res.IsError, out)
	}

	// Out-of-range observe_ms returns validation error.
	for _, bad := range []int{-1, pagetools.MaxPerformanceObserveMS + 1} {
		res, out := call(t, session, "browser_performance", map[string]any{"session_id": s.ID, "observe_ms": bad})
		if !res.IsError || !strings.Contains(out, "observe_ms") {
			t.Errorf("invalid observe_ms=%d via MCP: err=%v out=%q", bad, res.IsError, out)
		}
	}
}
