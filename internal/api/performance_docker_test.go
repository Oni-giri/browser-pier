//go:build docker

package api

import (
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/browsertest"
)

func TestPerformanceNetworkPhasesAndResponsiveness(t *testing.T) {
	a := newRealAPI(t)
	s := a.startAPIBrowser(t, "perf")

	// Disabled DevTools profile refuses with 403 and invalid observe_ms refuses with 400.
	if code, _ := a.tool(s.ID, "performance", nil); code != http.StatusForbidden {
		t.Fatalf("disabled profile performance: %d, want 403", code)
	}
	if code, _ := a.tool(s.ID, "performance", map[string]any{"observe_ms": -1}); code != http.StatusBadRequest {
		t.Fatalf("negative observe_ms: %d, want 400", code)
	}
	if code, _ := a.tool(s.ID, "performance", map[string]any{"observe_ms": 5001}); code != http.StatusBadRequest {
		t.Fatalf("oversized observe_ms: %d, want 400", code)
	}

	a.enableDiagnostics(t, s.Profile)
	const secret = "perf-secret-marker"
	if err := a.m.RegisterSecret(s.ID, secret); err != nil {
		t.Fatal(err)
	}

	// Second origin server without Timing-Allow-Origin to produce masked cross-origin timing.
	crossMux := http.NewServeMux()
	crossMux.HandleFunc("GET /cross.json", func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(100 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"cross":true}`)
	})
	crossLn, err := net.Listen("tcp", ":0") //nolint:gosec // browser reaches test server across Docker bridge
	if err != nil {
		t.Fatal(err)
	}
	crossSrv := &http.Server{Handler: crossMux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = crossSrv.Serve(crossLn) }()
	defer func() { _ = crossSrv.Close() }()

	host := browsertest.SiteHost(t)
	crossURL := fmt.Sprintf("http://%s:%d/cross.json", host, crossLn.Addr().(*net.TCPAddr).Port)

	// Primary origin server with render-blocking stylesheet, cacheable resource,
	// delayed fetch with secret query, layout shift, long task, and interactive button.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /blocking.css", func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(120 * time.Millisecond)
		w.Header().Set("Content-Type", "text/css")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = fmt.Fprint(w, "body { font-family: sans-serif; margin: 0; } #below { font-size: 24px; }\n")
	})
	mux.HandleFunc("GET /cached.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=300")
		_, _ = fmt.Fprint(w, `{"cached":true}`)
	})
	mux.HandleFunc("GET /delayed.json", func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(150 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = fmt.Fprint(w, `{"delayed":true}`)
	})
	mux.HandleFunc("GET /perf", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprintf(w, `<!doctype html>
<meta charset="utf-8">
<link rel="icon" href="data:,">
<link rel="stylesheet" href="/blocking.css">
<title>loading</title>
<div id="shift-host"></div>
<h1 id="hero" style="font-size:42px;margin:16px">Performance Fixture Heading</h1>
<p id="below">Content that shifts after first paint.</p>
<button id="busy-btn" type="button" style="padding:12px 24px">Run busy</button>
<span id="click-state">idle</span>
<script>
document.getElementById("busy-btn").addEventListener("click", () => {
  const end = performance.now() + 140;
  while (performance.now() < end) {}
  document.getElementById("click-state").textContent = "clicked";
});
window.addEventListener("load", () => {
  requestAnimationFrame(() => requestAnimationFrame(async () => {
    const banner = document.createElement("div");
    banner.style.height = "220px";
    banner.style.background = "#ddd";
    banner.textContent = "Inserted banner";
    document.getElementById("shift-host").appendChild(banner);
    const r1 = await fetch("/cached.json");
    await r1.text();
    const r2 = await fetch("/cached.json");
    await r2.text();
    const r3 = await fetch("/delayed.json?token=%s");
    await r3.text();
    const r4 = await fetch(%q, { mode: "no-cors" });
    await r4.arrayBuffer();
    const waitEnd = performance.now() + 3000;
    while (performance.getEntriesByType("resource").length < 5 && performance.now() < waitEnd) {
      await new Promise(resolve => setTimeout(resolve, 25));
    }
    document.title = "ready";
  }));
});
</script>`, secret, crossURL)
	})
	mux.HandleFunc("GET /clean", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><link rel="icon" href="data:,"><title>clean</title><h1>Clean page</h1>`)
	})

	ln, err := net.Listen("tcp", ":0") //nolint:gosec // browser reaches test server across Docker bridge
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	base := fmt.Sprintf("http://%s:%d", host, ln.Addr().(*net.TCPAddr).Port)
	a.mustTool(s.ID, "navigate", map[string]string{"url": base + "/perf"})

	page := browsertest.Page(t, browsertest.ControlClient(a.m.Layout().ControlSocket(s.Profile)))
	defer page.Close()

	deadline := time.Now().Add(10 * time.Second)
	for page.Eval("document.title") != "ready" {
		if time.Now().After(deadline) {
			t.Fatal("perf fixture did not reach ready state")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Trigger a real slow user interaction via act so Event Timing and LoAF record it.
	a.mustTool(s.ID, "act", map[string]any{
		"steps":   []map[string]any{{"action": "click", "target": `role=button[name="Run busy"]`, "pace": "instant"}},
		"changes": false,
	})
	deadline = time.Now().Add(5 * time.Second)
	for page.Eval(`document.getElementById("click-state").textContent`) != "clicked" {
		if time.Now().After(deadline) {
			t.Fatal("click handler did not complete")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Allow Chromium to commit the next paint frame and flush Event Timing.
	time.Sleep(150 * time.Millisecond)

	// Capture raw fixture timings and main-world state before calling browser_performance.
	rawResJSON, ok := page.Eval(`JSON.stringify(performance.getEntriesByType("resource").map((r,i)=>({
		id: i+1,
		name: r.name,
		ttfb: (r.requestStart > 0 && r.responseStart >= r.requestStart) ? (r.responseStart - r.requestStart) : -1,
		deliveryType: r.deliveryType || "",
		renderBlockingStatus: r.renderBlockingStatus || ""
	})))`).(string)
	if !ok {
		t.Fatal("could not read raw resource timing")
	}
	var rawResources []struct {
		ID                   int     `json:"id"`
		Name                 string  `json:"name"`
		TTFB                 float64 `json:"ttfb"`
		DeliveryType         string  `json:"deliveryType"`
		RenderBlockingStatus string  `json:"renderBlockingStatus"`
	}
	if err := json.Unmarshal([]byte(rawResJSON), &rawResources); err != nil {
		t.Fatalf("parse raw resources: %v", err)
	}
	if len(rawResources) < 5 {
		t.Fatalf("expected at least 5 raw resources, got %d: %s", len(rawResources), rawResJSON)
	}
	beforeKeys := page.Eval(`Object.keys(window).length`)
	beforeMarks := page.Eval(`performance.getEntriesByType("mark").length`)
	beforeMeasures := page.Eval(`performance.getEntriesByType("measure").length`)

	perf := a.mustTool(s.ID, "performance", nil)
	if !strings.HasPrefix(perf, "<untrusted-content-") {
		t.Fatalf("performance output not fenced:\n%s", perf)
	}
	if strings.Contains(perf, secret) || strings.Contains(perf, "token=") || strings.Contains(a.logs.String(), secret) {
		t.Fatalf("secret leaked in performance output or logs:\n%s", perf)
	}
	if !strings.Contains(perf, "[URL withheld]") {
		t.Errorf("expected secret-bearing resource URL to be withheld:\n%s", perf)
	}

	// Required metadata, responsiveness metrics, and unavailable reasons.
	for _, want := range []string{
		"Observation window: buffered document history",
		"Units: ms, bytes (B/kB/MB), CLS unitless.",
		"Limitations:",
		"navigation phases:",
		"first-contentful-paint",
		"Responsiveness and heap:",
		"LCP: ",
		"CLS: ",
		"INP: ",
		"long tasks (long-animation-frame, buffered): ",
		"JS heap: ",
		" used / ",
		" total / ",
		" limit",
		"Render-blocking resources:",
		"render-blocking: blocking",
		"tls n/a (plain HTTP)",
		"cross-origin timing masked",
		"n/a (cache)",
	} {
		if !strings.Contains(perf, want) {
			t.Errorf("performance missing %q:\n%s", want, perf)
		}
	}
	for _, bad := range []string{
		"LCP: unavailable",
		"CLS: unavailable",
		"CLS: 0.000",
		"INP: unavailable",
		"INP: none",
		"JS heap: unavailable",
		"long tasks (long-animation-frame, buffered): 0",
	} {
		if strings.Contains(perf, bad) {
			t.Errorf("performance unexpectedly reported %q:\n%s", bad, perf)
		}
	}

	// Verify canonical phase order on every resource phase line and cross-check
	// reported TTFB against raw fixture timings.
	ttfbRE := regexp.MustCompile(`ttfb (\d+) ms`)
	phaseLineCount := 0
	ttfbByID := map[int]int{}
	for line := range strings.SplitSeq(perf, "\n") {
		if !strings.HasPrefix(line, "r") || !strings.Contains(line, "render-blocking:") {
			continue
		}
		phaseLineCount++
		tokens := []string{"dns", "connect", "tls", "ttfb", "transfer", "render-blocking:"}
		pos := 0
		for _, tok := range tokens {
			i := strings.Index(line[pos:], tok)
			if i < 0 {
				t.Errorf("phase %q missing or out of order in %q", tok, line)
				break
			}
			pos += i + len(tok)
		}
		idStr, _, ok := strings.Cut(line[1:], " ")
		if ok {
			if id, err := strconv.Atoi(idStr); err == nil {
				if m := ttfbRE.FindStringSubmatch(line); m != nil {
					if v, err := strconv.Atoi(m[1]); err == nil {
						ttfbByID[id] = v
					}
				}
			}
		}
	}
	if phaseLineCount < 5 {
		t.Errorf("expected at least 5 resource phase lines, got %d:\n%s", phaseLineCount, perf)
	}
	checkedBlocking, checkedDelayed := false, false
	for _, r := range rawResources {
		if (strings.Contains(r.Name, "/blocking.css") || strings.Contains(r.Name, "/delayed.json")) && r.TTFB >= 0 {
			if strings.Contains(r.Name, "/blocking.css") {
				checkedBlocking = true
			}
			if strings.Contains(r.Name, "/delayed.json") {
				checkedDelayed = true
			}
			got, ok := ttfbByID[r.ID]
			if !ok {
				t.Errorf("missing reported TTFB for raw resource #%d (%s):\n%s", r.ID, r.Name, perf)
				continue
			}
			want := int(math.Round(r.TTFB))
			if diff := got - want; diff < -1 || diff > 1 {
				t.Errorf("resource #%d (%s) reported ttfb=%d ms, raw fixture=%.2f ms", r.ID, r.Name, got, r.TTFB)
			}
		}
	}
	if !checkedBlocking || !checkedDelayed {
		t.Errorf("did not cross-check both blocking.css (%t) and delayed.json (%t) in raw resources: %s", checkedBlocking, checkedDelayed, rawResJSON)
	}

	// Verify no permanent page instrumentation and zero console warnings from observers.
	if page.Eval(`Object.keys(window).length`) != beforeKeys {
		t.Errorf("window globals changed after browser_performance")
	}
	if page.Eval(`performance.getEntriesByType("mark").length`) != beforeMarks ||
		page.Eval(`performance.getEntriesByType("measure").length`) != beforeMeasures {
		t.Errorf("performance marks or measures added by browser_performance")
	}
	consoleOut := a.mustTool(s.ID, "console", nil)
	for _, want := range []string{"warnings: 0", "errors: 0", "exceptions: 0"} {
		if !strings.Contains(consoleOut, want) {
			t.Errorf("observer left console noise (%q missing):\n%s", want, consoleOut)
		}
	}

	// Verify live observation window (observe_ms) captures a live longtask and disconnects cleanly.
	page.Eval(`setTimeout(()=>{const end=performance.now()+110;while(performance.now()<end){}}, 350)`)
	livePerf := a.mustTool(s.ID, "performance", map[string]any{"observe_ms": 1000})
	if !strings.Contains(livePerf, "Observation window: buffered document history + 1000 ms live window") ||
		!strings.Contains(livePerf, "long tasks (longtask, live window): ") ||
		strings.Contains(livePerf, "long tasks (longtask, live window): 0") {
		t.Errorf("live observe_ms did not capture live longtask:\n%s", livePerf)
	}
	liveConsoleOut := a.mustTool(s.ID, "console", nil)
	for _, want := range []string{"warnings: 0", "errors: 0", "exceptions: 0"} {
		if !strings.Contains(liveConsoleOut, want) {
			t.Errorf("live observer left console noise (%q missing):\n%s", want, liveConsoleOut)
		}
	}

	// Verify navigation resets timelines, layout shifts, and interactions.
	a.mustTool(s.ID, "navigate", map[string]string{"url": base + "/clean"})
	cleanPerf := a.mustTool(s.ID, "performance", nil)
	for _, want := range []string{
		"0 completed resource timings",
		"CLS: 0.000 (0 shifts in 0 windows)",
		"INP: none (no interactions observed)",
		"Resource phases: none (no completed resources)",
	} {
		if !strings.Contains(cleanPerf, want) {
			t.Errorf("after navigation reset, missing %q:\n%s", want, cleanPerf)
		}
	}
	for _, stale := range []string{"/blocking.css", "/delayed.json", "/cross.json"} {
		if strings.Contains(cleanPerf, stale) {
			t.Errorf("stale resource %q survived navigation reset:\n%s", stale, cleanPerf)
		}
	}
}
