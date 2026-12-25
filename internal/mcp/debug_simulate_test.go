package mcp

import (
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
	"github.com/Oni-giri/browser-pier/internal/profiles"
)

func TestMCPBrowserSimulateContract(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	cs := f.connect(f.all, versions[0], nil)
	s, _, err := f.m.Start(ctx, "github", profiles.ModeAPI)
	if err != nil {
		t.Fatal(err)
	}
	simulate := func(in map[string]any, wantErr bool, fields ...string) {
		t.Helper()
		in["session_id"] = s.ID
		res, out := call(t, cs, "browser_simulate", in)
		if strings.Contains(out, "raw-browser-marker") {
			t.Fatal("returned unsanitized browser error")
		}
		if res.IsError != wantErr || (!wantErr && !strings.HasPrefix(out, "<untrusted-content-")) {
			t.Fatalf("unexpected simulation result: isError=%t %s", res.IsError, out)
		}
		for _, field := range fields {
			if !strings.Contains(out, field) {
				t.Errorf("missing %q in %s", field, out)
			}
		}
	}
	simulate(map[string]any{"reset": true}, true, "DevTools are disabled")
	simulate(map[string]any{"latency_ms": -1}, true, "latency_ms")
	p, err := f.m.Profiles().Get(ctx, "github")
	if err != nil {
		t.Fatal(err)
	}
	p.DevTools = true
	if _, err := f.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	simulate(map[string]any{"offline": true}, true, "no active debug recording")
	var failNetwork atomic.Bool
	f.mu.Lock()
	f.cdp = func(m cdptest.Message) (any, error) {
		if m.Method == "Network.emulateNetworkConditions" && failNetwork.Swap(false) {
			return nil, cdptest.Error{Message: "raw-browser-marker?token=redact"}
		}
		return debugBrowserResponse(m)
	}
	f.mu.Unlock()
	debug := func(action string) string {
		t.Helper()
		res, out := call(t, cs, "browser_debug", map[string]any{"session_id": s.ID, "action": action})
		if res.IsError {
			t.Fatal(out)
		}
		return out
	}
	debug("start")
	viewport := map[string]int{"width": 360, "height": 700}
	failNetwork.Store(true)
	simulate(map[string]any{"viewport": viewport, "offline": true}, true, "simulation")
	if out := debug("status"); strings.Contains(out, "360x700") || strings.Contains(out, "simulate:apply") {
		t.Fatalf("failed change recorded as applied: %s", out)
	}
	simulate(map[string]any{
		"viewport": viewport, "offline": true, "latency_ms": 150,
		"download_kbps": 512, "upload_kbps": 64, "disable_cache": true, "bypass_service_worker": true,
	}, false, "viewport: 360x700", "offline: true", "latency_ms: 150", "download_kbps: 512kbps",
		"upload_kbps: 64kbps", "cache_disabled: true", "service_worker_bypass: true", "simulate:apply")
	simulate(map[string]any{"offline": false, "latency_ms": 0, "disable_cache": false, "reset_viewport": true},
		false, "viewport: original", "offline: false", "latency_ms: 0", "cache_disabled: false", "download_kbps: 512kbps", "HTTP cache is enabled")
	simulate(map[string]any{"reset_network": true}, false, "download_kbps: unlimited", "service_worker_bypass: true")
	simulate(map[string]any{"reset": true}, false, "service_worker_bypass: false", "simulate:reset")
	debug("stop")
}
