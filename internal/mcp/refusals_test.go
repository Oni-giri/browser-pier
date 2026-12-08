package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestToolsGiveNoRefusals: no tool, its description or its answer tells
// an agent what the browser was refused or what would allow it, with the
// container's last line a refusal.
func TestToolsGiveNoRefusals(t *testing.T) {
	f := newFixture(t)
	var asked atomic.Int32
	next := f.rt.Control
	f.rt.Control = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/proxy/refusals" {
			asked.Add(1)
			_, _ = io.WriteString(w, `{"local_network":false,"upstream":false,"entries":[{"first_seen":"2026-12-01T10:00:00Z","last_seen":"2026-12-01T10:00:00Z","count":4,"ip":"192.168.77.77","ports":[80]}],"local_evicted":0,"always":{"count":2,"last":"127.0.0.1"}}`)
			return
		}
		next.ServeHTTP(w, r)
	})
	f.rt.LastLog = `{"level":"INFO","msg":"refused a connection","class":"local","to":"10.1.2.3","name":"printer.lan"}`
	hints := []string{"Local network access", "local network access", "Let pages reach the local network", "Edit →", "Edit settings →", "restart the browser to apply", "proxy's network", "always blocked", "applies at the next start", "192.168.77.77"}
	clean := func(where, text string) {
		t.Helper()
		for _, h := range hints {
			if strings.Contains(text, h) {
				t.Errorf("%s holds %q: %s", where, h, text)
			}
		}
	}
	cs := f.connect(f.all, versions[0], nil)
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(tools)
	clean("tools/list", string(b))

	answer := func(tool string, res *sdk.CallToolResult, out string) string {
		t.Helper()
		if res.StructuredContent != nil {
			b, _ := json.Marshal(res.StructuredContent)
			out += string(b)
		}
		clean(tool, out)
		return out
	}
	res, out := call(t, cs, "start_browser", map[string]any{"profile": "google"})
	answer("start_browser", res, out)
	s, ok := f.m.Live("google")
	if !ok {
		t.Fatalf("start_browser: %s", out)
	}
	res, out = call(t, cs, "list_profiles", nil)
	answer("list_profiles", res, out)
	res, out = call(t, cs, "session_status", map[string]any{"session_id": s.ID})
	answer("session_status", res, out)
	res, out = call(t, cs, "stop_browser", map[string]any{"session_id": s.ID})
	answer("stop_browser", res, out)
	res, out = call(t, cs, "session_status", map[string]any{"session_id": s.ID})
	answer("session_status after the stop", res, out)
	// A failed start, whose last line is a refusal.
	status := 1
	f.rt.ExitOnStart = &status
	res, out = call(t, cs, "start_browser", map[string]any{"profile": "google"})
	if answer("a failed start_browser", res, out); !res.IsError {
		t.Errorf("start_browser didn't fail: %s", out)
	}
	if n := asked.Load(); n != 0 {
		t.Errorf("a tool asked the browser for its refusals %d times", n)
	}
}
