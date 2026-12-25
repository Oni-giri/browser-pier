package mcp

import (
	"regexp"
	"strings"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/profiles"
)

func TestMCPBrowserDiagnoseTimeline(t *testing.T) {
	f := newFixture(t)
	cs := f.connect(f.all, versions[0], nil)
	s, _, err := f.m.Start(t.Context(), "github", profiles.ModeAPI)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range []map[string]any{
		{"session_id": s.ID, "kinds": []string{"bad"}},
		{"session_id": s.ID, "after": "bad"},
		{"session_id": s.ID, "limit": 51},
	} {
		if res, out := call(t, cs, "browser_diagnose", args); !res.IsError || strings.Contains(out, "DevTools are disabled") {
			t.Fatalf("invalid args: %s", out)
		}
	}
	p, err := f.m.Profiles().Get(t.Context(), "github")
	if err != nil {
		t.Fatal(err)
	}
	p.DevTools = true
	if _, err := f.m.Profiles().Update(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.cdp = debugBrowserResponse
	f.mu.Unlock()
	const secret = "HiddenMarker9988"
	if err := f.m.RegisterSecret(s.ID, secret); err != nil {
		t.Fatal(err)
	}
	debug := func(action string) {
		t.Helper()
		args := map[string]any{"session_id": s.ID, "action": action}
		if action == "mark" {
			args["label"] = "Save " + secret
		}
		if res, out := call(t, cs, "browser_debug", args); res.IsError {
			t.Fatal(out)
		}
	}
	debug("start")
	debug("mark")
	res, out := call(t, cs, "browser_diagnose", map[string]any{"session_id": s.ID, "kinds": []string{"mark"}, "limit": 1})
	cursor := regexp.MustCompile(`next_after: ([a-z0-9]+-g1-e1)`).FindStringSubmatch(out)
	if res.IsError || cursor == nil || !strings.HasPrefix(out, "<untrusted-content-") || !strings.Contains(out, "mark Save") || strings.Contains(out, secret) {
		t.Fatal(out)
	}
	res, out = call(t, cs, "browser_diagnose", map[string]any{"session_id": s.ID, "failures_only": true})
	if res.IsError || !strings.Contains(out, "no matching events") || strings.Contains(out, "mark Save") {
		t.Fatal(out)
	}
	debug("clear")
	res, out = call(t, cs, "browser_diagnose", map[string]any{"session_id": s.ID, "after": cursor[1]})
	if !res.IsError || !strings.Contains(out, "stale debug event id") {
		t.Fatal(out)
	}
	debug("stop")
}
