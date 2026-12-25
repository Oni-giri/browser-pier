//go:build docker

package api

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/browsertest"
)

func (a agent) enableDiagnostics(t *testing.T, name string) {
	ctx := context.Background()
	p, err := a.m.Profiles().Get(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	p.DevTools = true
	if _, err = a.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
}

func TestProfileDevTools(t *testing.T) {
	a := newRealAPI(t)
	base := servePages(t, map[string]string{"/debug": `<!doctype html><link rel="icon" href="data:,"><script>
 const cycle={get data(){console.warn("getter-called")}};cycle.self=cycle;
 console.warn("private-marker",cycle);console.error("invoice unavailable");
 Promise.reject(new Error("private-marker"));
 fetch("/missing?token=hidden-query");
 fetch("/ok");setTimeout(()=>{throw TypeError("Invoice unavailable")},0);
 </script>`, "/ok": "ok"})
	s := a.startAPIBrowser(t, "debug")
	a.enableDiagnostics(t, s.Profile)
	if err := a.m.RegisterSecret(s.ID, "private-marker"); err != nil {
		t.Fatal(err)
	}
	a.mustTool(s.ID, "navigate", map[string]string{"url": base + "/debug"})
	time.Sleep(500 * time.Millisecond)
	for _, test := range []struct {
		name string
		want []string
	}{
		{"console", []string{"invoice unavailable", "Invoice unavailable", "warnings: 1", "errors: 1", "exceptions: 1", "promise rejections: 1"}},
		{"network", []string{"HTTP 404 fetch: 1", "HTTP 200 fetch: 1", "/missing"}},
		{"diagnose", []string{"HTTP 404 fetch: 1", "exceptions: 1"}},
		{"performance", []string{"DOMContentLoaded", "fetch", "load "}},
	} {
		out := a.mustTool(s.ID, test.name, nil)
		if strings.Contains(out, "private-marker") {
			t.Fatal("leaked marker")
		}
		for _, want := range test.want {
			if !strings.Contains(out, want) {
				t.Errorf("%s missing %s: %s", test.name, want, out)
			}
		}
	}
	if strings.Contains(a.logs.String(), "private-marker") {
		t.Fatal("marker in logs")
	}
}

func TestDiagnosticOutcomes(t *testing.T) {
	a := newRealAPI(t)
	s := a.startAPIBrowser(t, "outcomes")
	a.enableDiagnostics(t, s.Profile)
	if err := a.m.RegisterSecret(s.ID, "private-marker"); err != nil {
		t.Fatal(err)
	}
	var posts atomic.Int32
	mux := http.NewServeMux()
	release := make(chan struct{})
	defer close(release)
	mux.HandleFunc("GET /pending", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		time.Sleep(150 * time.Millisecond)
		_, _ = fmt.Fprint(w, `<!doctype html><title>pending</title><img src="/hold">`)
	})
	mux.HandleFunc("GET /hold", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	mux.HandleFunc("GET /test", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, `<!doctype html><link rel="icon" href="data:,"><script>
 Promise.all([fetch("/invoice?token=hidden-query#hidden-fragment",{method:"POST",headers:{"X-Test":"private-marker"},body:"private-marker"}),
 ...[200,204,404,429,503].map(n=>fetch("/"+n)),
 fetch("/slow"),fetch("/redirect")]).then(()=>document.title="complete")
 </script>`)
	})
	mux.HandleFunc("POST /success", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	mux.HandleFunc("GET /403", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(403) })
	mux.HandleFunc("POST /invoice", func(w http.ResponseWriter, _ *http.Request) { posts.Add(1); w.WriteHeader(401) })
	mux.HandleFunc("GET /redirect", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/200", http.StatusFound) })
	mux.HandleFunc("GET /slow", func(w http.ResponseWriter, _ *http.Request) { time.Sleep(350 * time.Millisecond); w.WriteHeader(200) })
	for _, code := range []int{200, 204, 404, 429, 503} {
		mux.HandleFunc(fmt.Sprintf("GET /%d", code), func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) })
	}
	ln, err := net.Listen("tcp", ":0") //nolint:gosec // browser reaches the fixture across the bridge
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()
	a.mustTool(s.ID, "navigate", map[string]string{"url": fmt.Sprintf("http://%s:%d/test", browsertest.SiteHost(t), ln.Addr().(*net.TCPAddr).Port)})
	page := browsertest.Page(t, browsertest.ControlClient(a.m.Layout().ControlSocket(s.Profile)))
	defer page.Close()
	deadline := time.Now().Add(5 * time.Second)
	for page.Eval("document.title") != "complete" {
		if time.Now().After(deadline) {
			t.Fatal("fixture stalled")
		}
		time.Sleep(50 * time.Millisecond)
	}
	const entries = "JSON.stringify(performance.getEntriesByType('resource'))"
	before := page.Eval(entries)
	netOut := a.mustTool(s.ID, "network", nil)
	for _, want := range []string{"200 fetch: 3", "204 fetch: 1", "401 fetch: 1", "404 fetch: 1", "429 fetch: 1", "503 fetch: 1"} {
		if !strings.Contains(netOut, want) {
			t.Errorf("want %s in %s", want, netOut)
		}
	}
	diag := a.mustTool(s.ID, "diagnose", nil)
	perf := a.mustTool(s.ID, "performance", nil)
	if !strings.Contains(diag, "401 fetch: 1") || strings.Contains(diag+netOut+perf, "private-marker") || strings.Contains(netOut, "302 fetch") || posts.Load() != 1 || before != page.Eval(entries) {
		t.Errorf("unexpected diagnostics: %s %s %s", diag, netOut, perf)
	}
	if strings.Count(perf, "#") != 5 || !strings.Contains(perf, "\n#7 fetch") {
		t.Errorf("slow resources: %s", perf)
	}
	if page.Eval(`(async()=>{
 performance.clearResourceTimings()
 const submitted=await fetch("/success",{method:"POST"})
 await fetch("/403")
 await new Promise(done=>{const img=new Image();img.onerror=done;img.src="/private-marker.png?private-marker#private-marker"})
 return submitted.ok
 })()`) != true {
		t.Fatal("test submission failed")
	}
	mixed := a.mustTool(s.ID, "diagnose", nil)
	if !strings.Contains(mixed, "404 img") || !strings.Contains(mixed, "403 fetch") || strings.Contains(mixed, "expired") || strings.Contains(mixed, "private-marker") || strings.Contains(mixed, "submission failed") {
		t.Error(mixed)
	}
	page.Call("Page.navigate", map[string]string{"url": fmt.Sprintf("http://%s:%d/pending", browsertest.SiteHost(t), ln.Addr().(*net.TCPAddr).Port)})
	deadline = time.Now().Add(5 * time.Second)
	for page.Eval("document.title==='pending' && document.readyState==='interactive'") != true {
		if time.Now().After(deadline) {
			t.Fatal("missing pending document")
		}
		time.Sleep(50 * time.Millisecond)
	}
	pending := a.mustTool(s.ID, "performance", nil)
	if !strings.Contains(pending, "load pending") || strings.Contains(pending, "DOMContentLoaded pending") || !strings.Contains(pending, "0 completed") {
		t.Fatal(pending)
	}
}

func TestDiagnosticTimeline(t *testing.T) {
	a := newRealAPI(t)
	s := a.startAPIBrowser(t, "timeline")
	a.enableDiagnostics(t, s.Profile)
	if err := a.m.RegisterSecret(s.ID, "private-marker"); err != nil {
		t.Fatal(err)
	}
	other := servePages(t, map[string]string{"/ok": "ok"})
	site := servePages(t, map[string]string{"/test": `<!doctype html><link rel="icon" href="data:,"><title>ready</title>`})
	a.mustTool(s.ID, "navigate", map[string]string{"url": site + "/test"})
	page := browsertest.Page(t, browsertest.ControlClient(a.m.Layout().ControlSocket(s.Profile)))
	defer page.Close()
	page.Eval("performance.clearResourceTimings()")
	first := a.mustTool(s.ID, "performance", nil)
	if !strings.Contains(first, "0 completed") || strings.Contains(first, "load pending") {
		t.Fatal(first)
	}
	page.Eval("history.pushState({},'', '/private-marker');fetch('" + other + "/ok?private-marker',{mode:'no-cors'}).then(()=>true)")
	deadline := time.Now().Add(5 * time.Second)
	for page.Eval("performance.getEntriesByType('resource').length") != float64(1) {
		if time.Now().After(deadline) {
			t.Fatal("missing timing")
		}
		time.Sleep(50 * time.Millisecond)
	}
	network := a.mustTool(s.ID, "network", nil)
	if !strings.Contains(network, "unknown fetch: 1") || strings.Contains(network, "private-marker") {
		t.Fatal(network)
	}
	for _, line := range strings.Split(first, "\n") {
		if strings.HasPrefix(line, "DOMContentLoaded") && !strings.Contains(a.mustTool(s.ID, "performance", nil), line) {
			t.Fatal("client navigation reset the timeline")
		}
	}
	page.Eval("performance.clearResourceTimings()")
	if out := a.mustTool(s.ID, "network", nil); !strings.Contains(out, "0 completed") {
		t.Fatal(out)
	}
}

func TestDebugAnAction(t *testing.T) {
	a := newRealAPI(t)
	s := a.startAPIBrowser(t, "debugact")
	var posts atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, `<!doctype html><link rel="icon" href="data:,">
 <button style="display:flex;position:relative">Submit</button>
 <script>
 document.addEventListener('keydown',()=>{})
 document.querySelector("button").addEventListener("click", async function submit(){
 const result=await fetch("/api/invoices?token=hidden-query",{method:"POST",body:"hidden-body",headers:{"X-Test":"hidden-header"}})
 if(!result.ok)throw new TypeError("Invoice validation failed")
 },{capture:true,once:true})
 </script>`)
	})
	mux.HandleFunc("POST /api/invoices", func(w http.ResponseWriter, _ *http.Request) { posts.Add(1); w.WriteHeader(500) })
	ln, err := net.Listen("tcp", ":0") //nolint:gosec // Chromium reaches the test across the bridge
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()
	a.mustTool(s.ID, "navigate", map[string]string{"url": fmt.Sprintf("http://%s:%d/", browsertest.SiteHost(t), ln.Addr().(*net.TCPAddr).Port)})
	const target = `role=button[name="Submit"]`
	in := map[string]any{"debug": true, "steps": []map[string]any{{"action": "click", "target": target}}, "changes": false}
	if code, _ := a.tool(s.ID, "act", in); code != 403 || posts.Load() != 0 {
		t.Fatalf("disabled debug act %d, posts %d", code, posts.Load())
	}
	a.enableDiagnostics(t, s.Profile)
	inspect := a.mustTool(s.ID, "inspect", map[string]string{"target": target})
	if !strings.Contains(inspect, "flex") || !strings.Contains(inspect, "click") || strings.Contains(inspect, "keydown") || strings.Contains(inspect, "hidden-body") {
		t.Errorf("inspection: %s", inspect)
	}
	out := a.mustTool(s.ID, "act", in)
	if !strings.Contains(out, "POST") || !strings.Contains(out, "/api/invoices") || !strings.Contains(out, "500") {
		t.Errorf("debug action: %s", out)
	}
	diag := a.mustTool(s.ID, "diagnose", nil)
	console := a.mustTool(s.ID, "console", nil)
	if !strings.Contains(console, "Invoice validation failed") || !strings.Contains(diag, "500") || !strings.Contains(diag, "/api/invoices") {
		t.Errorf("diagnosis: %s console: %s", diag, console)
	}
	if posts.Load() != 1 || strings.Contains(out+console+diag+a.logs.String(), "hidden-") {
		t.Fatal("submission repeated or sensitive request details disclosed")
	}
}

func TestInspectPositionedAncestors(t *testing.T) {
	a := newRealAPI(t)
	s := a.startAPIBrowser(t, "layer")
	a.enableDiagnostics(t, s.Profile)
	base := servePages(t, map[string]string{"/layers": `<!doctype html>
 <style>
 body{margin:0}
 .clip{overflow:hidden;width:40px;height:40px}
 .modal{position:fixed;left:120px;top:15px}
 .menu{position:absolute;left:140px;top:100px}
 </style>
 <div class=clip>
  <div class=modal><button>Modal</button></div>
  <div class=menu><button>Menu</button></div>
 </div>
 <div class=clip style="will-change: transform"><div class=modal><button>Clipped</button></div></div>
 `})
	a.mustTool(s.ID, "navigate", map[string]string{"url": base + "/layers"})
	for _, tc := range []struct{ name, want string }{{"Modal", "none"}, {"Menu", "none"}, {"Clipped", "full"}} {
		out := a.mustTool(s.ID, "inspect", map[string]string{"target": fmt.Sprintf(`role=button[name="%s"]`, tc.name)})
		if !strings.Contains(out, "ancestor-clip="+tc.want) {
			t.Errorf("%s want %s: %s", tc.name, tc.want, out)
		}
	}
}
