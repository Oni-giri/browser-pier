//go:build docker

package api

import (
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/browsertest"
)

func TestDebugSimulationRealChromium(t *testing.T) {
	a := newRealAPI(t)
	base := servePages(t, map[string]string{
		"/screen": `<!doctype html><style>
			body{--layout:wide}
			@media(max-width:500px){body{--layout:narrow}}
			</style><body>Responsive layout</body>`,
		"/probe": "ok",
		"/other": `<!doctype html><body><script>
			fetch('/probe', {cache:'no-store'}).then(r => r.text()).then(text => {
				document.body.innerText = text + (innerWidth > 500 ? ' wide' : ' narrow')
			})
		</script></body>`,
	})
	s := a.startAPIBrowser(t, "sim")
	a.enableDiagnostics(t, s.Profile)
	a.mustTool(s.ID, "navigate", map[string]string{"url": base + "/screen"})
	page := browsertest.Page(t, browsertest.ControlClient(a.m.Layout().ControlSocket(s.Profile)))
	defer page.Close()

	const (
		dimensions = `[innerWidth,innerHeight,getComputedStyle(document.body).getPropertyValue('--layout')].join('x')`
		identity   = `JSON.stringify([navigator.userAgent,navigator.platform,navigator.maxTouchPoints,devicePixelRatio,screen.width,screen.height])`
		fetchMS    = `(async () => {
			const start = performance.now()
			try {
				const r = await fetch('/probe', {cache:'no-store'})
				return await r.text() === 'ok' ? performance.now()-start : -2
			} catch { return -1 }
		})()`
	)
	original, _ := page.Eval(dimensions).(string)
	before := page.Eval(identity)
	if !strings.HasSuffix(original, "xwide") || before == nil {
		t.Fatalf("unexpected initial viewport %q or missing identity", original)
	}
	// The renderer can process its resize after the command acknowledgment.
	// Wait for the actual CSS change on both sides of each transition.
	checkViewport := func(want string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			got := page.Eval(dimensions)
			if got == want {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("viewport = %v, want %q", got, want)
			}
			time.Sleep(20 * time.Millisecond)
		}
		if page.Eval(identity) != before {
			t.Fatal("browser identity changed")
		}
	}
	checkRestored := func() {
		t.Helper()
		checkViewport(original)
		if ms, ok := page.Eval(fetchMS).(float64); !ok || ms < 0 {
			t.Fatal("fetch failed after restore")
		}
	}

	a.mustTool(s.ID, "debug", map[string]any{"action": "start", "disable_cache": true})
	viewport := map[string]int{"width": 375, "height": 667}
	out := a.mustTool(s.ID, "simulate", map[string]any{
		"viewport": viewport, "latency_ms": 600, "download_kbps": 512, "upload_kbps": 128, "bypass_service_worker": true,
	})
	if !strings.HasPrefix(out, "<untrusted-content-") || !strings.Contains(out, "simulate:apply") {
		t.Fatalf("missing simulation marker in %s", out)
	}
	checkViewport("375x667xnarrow")
	if ms, ok := page.Eval(fetchMS).(float64); !ok || ms < 500 {
		t.Fatalf("expected delayed fetch, got %v ms", ms)
	}
	a.mustTool(s.ID, "simulate", map[string]bool{"offline": true})
	if got := page.Eval(fetchMS); got != float64(-1) {
		t.Fatalf("expected rejected offline fetch, got %v", got)
	}

	// A second tab still loads from the server at the profile's usual size.
	a.mustTool(s.ID, "tabs", map[string]string{"action": "new", "url": base + "/other"})
	if wait := a.mustTool(s.ID, "wait", map[string]string{"text": "ok wide"}); strings.Contains(wait, "timed out") {
		t.Fatalf("simulation affected the second tab: %s", wait)
	}
	reset := a.mustTool(s.ID, "simulate", map[string]bool{"reset": true})
	for _, want := range []string{"viewport: original", "offline: false", "latency_ms: 0", "cache_disabled: true", "service_worker_bypass: false"} {
		if !strings.Contains(reset, want) {
			t.Errorf("missing %q in %s", want, reset)
		}
	}
	a.mustTool(s.ID, "tabs", map[string]string{"action": "switch", "id": "t1"})
	checkRestored()

	a.mustTool(s.ID, "simulate", map[string]any{"viewport": viewport, "offline": true})
	checkViewport("375x667xnarrow")
	if got := page.Eval(fetchMS); got != float64(-1) {
		t.Fatalf("expected offline fetch rejection before stop, got %v", got)
	}
	stopped := a.mustTool(s.ID, "debug", map[string]string{"action": "stop"})
	for _, want := range []string{"simulate:apply", "simulate:reset", "viewport_override: 375x667 (restored: true)", "network_override: offline=true"} {
		if !strings.Contains(stopped, want) {
			t.Errorf("missing %q in %s", want, stopped)
		}
	}
	checkRestored()
}
