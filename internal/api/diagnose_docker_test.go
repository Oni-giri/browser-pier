//go:build docker

package api

import (
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Reconstruct a failed save through public tools alone, even though a
// separate page task makes a successful request during the same recording.
func TestDiagnoseTimelineRealChromium(t *testing.T) {
	a := newRealAPI(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /app", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<!doctype html><link rel="icon" href="data:,">
<button id="save">Save</button>
<script>
document.getElementById('save').onclick = async function submit() {
 history.pushState({}, "", "/edit?draft=privatequery");
 const response = await fetch('/save?draft=privatequery', {
  method:'POST', headers:{'Content-Type':'application/json','X-Trace':'privateheader'},
  body:JSON.stringify({name:"privateinput"})
 });
 await response.json();
 if (!response.ok) throw new Error("Save rejected");
};
setInterval(() => fetch('/heartbeat').then(r => r.text()), 750);
</script>`)
	})
	mux.HandleFunc("POST /save", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(422)
		_, _ = io.WriteString(w, `{"name":"privateoutput"}`)
	})
	mux.HandleFunc("GET /heartbeat", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	base := startLocalFixtureServer(t, mux)
	s := a.startAPIBrowser(t, "timeline")
	p, err := a.m.Profiles().Get(t.Context(), s.Profile)
	if err != nil {
		t.Fatal(err)
	}
	p.DevTools = true
	p.DevToolsOrigins = base
	if _, err := a.m.Profiles().Update(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	a.mustTool(s.ID, "navigate", map[string]string{"url": base + "/app"})
	if out := a.mustTool(s.ID, "diagnose", nil); !strings.Contains(out, "Partial snapshot") {
		t.Fatal(out)
	}
	a.mustTool(s.ID, "debug", map[string]string{"action": "start"})
	a.mustTool(s.ID, "debug", map[string]string{"action": "mark", "label": "Save"})
	a.mustTool(s.ID, "act", map[string]any{"steps": []map[string]string{{"action": "click", "target": `role=button[name="Save"]`, "pace": "instant"}}})
	deadline := time.Now().Add(10 * time.Second)
	var out string
	for {
		out = a.mustTool(s.ID, "diagnose", nil)
		if strings.Contains(out, "console:rejection") && strings.Contains(out, "GET status 200") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("missing recorded outcomes:\n%s", out)
		}
		time.Sleep(100 * time.Millisecond)
	}
	assertFencedDiagnostic(t, out, "browser diagnose")
	rest := out
	for _, want := range []string{"mark Save", "action:start", "navigation:same_document", "POST status 422", "console:rejection", "Save rejected", "stack="} {
		var found bool
		_, rest, found = strings.Cut(rest, want)
		if !found {
			t.Fatalf("missing or misplaced %q:\n%s", want, out)
		}
	}
	for _, want := range []string{"HTTP 422: 1", "console rejection: 1", "initiator=script", "frame=top", "Proximity does not imply cause", "/heartbeat"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	for _, bad := range []string{"privatequery", "privateheader", "privateinput", "privateoutput", "caused by", "HTTP 200:"} {
		if strings.Contains(out, bad) {
			t.Errorf("unexpected %q:\n%s", bad, out)
		}
	}
	req := regexp.MustCompile(`request_id=([a-z0-9]+-g\d+-r\d+) POST status 422`).FindStringSubmatch(out)
	if req == nil {
		t.Fatalf("no request reference:\n%s", out)
	}
	for {
		detail := a.mustTool(s.ID, "request", map[string]string{"request_id": req[1]})
		if strings.Contains(detail, "privateinput") && strings.Contains(detail, "privateoutput") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("request drilldown missing payloads:\n%s", detail)
		}
		time.Sleep(100 * time.Millisecond)
	}
	id := regexp.MustCompile(`([a-z0-9]+-g\d+-e\d+) \+\d+ms console:rejection`).FindStringSubmatch(out)
	console := a.mustTool(s.ID, "console", map[string]any{"levels": []string{"rejection"}})
	if id == nil || !strings.Contains(console, id[1]) || !strings.Contains(console, "Save rejected") {
		t.Fatalf("console reference mismatch:\n%s\n%s", out, console)
	}
	a.mustTool(s.ID, "debug", map[string]string{"action": "stop"})
	failures := a.mustTool(s.ID, "diagnose", map[string]any{"failures_only": true})
	if !strings.Contains(failures, req[1]) || !strings.Contains(failures, id[1]) || strings.Contains(failures, "/heartbeat") {
		t.Fatal(failures)
	}
}
