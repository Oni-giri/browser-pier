//go:build docker

package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/browsertest"
	"github.com/Oni-giri/browser-pier/internal/handoff"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// TestTimingOwnership compares raw fixture evidence with the filtered
// summaries that both agents can read after a hand-back.
func TestTimingOwnership(t *testing.T) {
	for _, mode := range []string{"handoff", "takeover"} {
		t.Run(mode, func(t *testing.T) { timingOwnership(t, mode) })
	}
}

func timingOwnership(t *testing.T, mode string) {
	ctx := context.Background()
	a := newRealAPI(t)
	s := a.startAPIBrowser(t, "own")
	a.enableDiagnostics(t, s.Profile)
	if err := a.m.RegisterSecret(s.ID, "private-"); err != nil {
		t.Fatal(err)
	}
	other := a
	_, token, err := a.web.Tokens().Create(ctx, "second reader", false, []string{s.Profile})
	if err != nil {
		t.Fatal(err)
	}
	other.token = token
	sock := a.m.Layout().ControlSocket(s.Profile)
	control := browsertest.ControlClient(sock)

	// The test releases the callback only after the second token has opened
	// its own document. No timer or assumption about how long handback takes.
	release := make(chan struct{})
	arrived := make(chan struct{}, 1)
	confirmed := make(chan struct{}, 1)
	mux := http.NewServeMux()
	loaded := timingMilestones(mux)
	const probe = `async function missing(path) {
 const response = await fetch(path);
 await response.text();
 const found = performance.getEntriesByName(new URL(path,location.href).href);
 return found.length === 1 && found[0].responseStatus === 404;
 }`
	mux.HandleFunc("GET /source", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<!doctype html><button style="position:fixed;inset:0;width:100%;height:100%">Start</button>
 <script>`+probe+`
 document.querySelector("button").onclick = async () => {
 if (!await missing("/private-immediate")) return;
 await fetch("/gate");
 if (await missing("/private-delayed")) localStorage.setItem("callback","ready");
 };
 </script>`)
	})
	mux.HandleFunc("GET /fresh", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<!doctype html><title>Fresh</title><script>`+probe+`
 addEventListener("storage",async e=>{
 if(e.key==="callback" && await missing("/private-inherited")) await fetch("/confirmed");
 });
 </script>`)
	})
	mux.HandleFunc("GET /gate", func(w http.ResponseWriter, r *http.Request) {
		select {
		case arrived <- struct{}{}:
		default:
		}
		select {
		case <-release:
			w.WriteHeader(204)
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("GET /confirmed", func(w http.ResponseWriter, _ *http.Request) {
		select {
		case confirmed <- struct{}{}:
		default:
		}
		w.WriteHeader(204)
	})
	ln, err := net.Listen("tcp", ":0") //nolint:gosec // Chromium reaches the test across the bridge
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()
	base := fmt.Sprintf("http://%s:%d", browsertest.SiteHost(t), ln.Addr().(*net.TCPAddr).Port)
	checkLoad := func(inherited bool) {
		t.Helper()
		other.mustTool(s.ID, "navigate", map[string]string{"url": base + "/milestones"})
		select {
		case got := <-loaded:
			if got != inherited {
				t.Fatalf("expected inherited load %t, got %t", inherited, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("missing milestone fixture confirmation")
		}
	}
	checkLoad(false)
	a.mustTool(s.ID, "navigate", map[string]string{"url": base + "/source"})
	const holder = "test person"
	var h handoff.Handoff
	if mode == "handoff" {
		profile, err := a.m.Profiles().Get(ctx, s.Profile)
		if err != nil {
			t.Fatal(err)
		}
		profile.HandoffPolicy = profiles.PolicyLink
		if _, err = a.m.Profiles().Update(ctx, profile); err != nil {
			t.Fatal(err)
		}
		var link handoffJSON
		if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/handoff", `{"reason":"sensitive_input","detail":"Test"}`, &link); code != 201 {
			t.Fatalf("handoff: %d", code)
		}
		h, err = a.ho.Get(ctx, link.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err = a.ho.Unlock(ctx, h, holder); err != nil {
			t.Fatal(err)
		}
		epoch, ok := a.m.HelpEpoch(s.ID)
		if !ok {
			t.Fatal("no open handoff")
		}
		if _, err = a.m.TakeControlTurnByLink(s.ID, holder, epoch); err != nil {
			t.Fatal(err)
		}
	} else {
		deadline := time.Now().Add(12 * time.Second)
		for {
			err = a.m.TakeControl(s.ID, holder)
			if err == nil {
				break
			}
			if !errors.Is(err, sessions.ErrAgentDriving) || time.Now().After(deadline) {
				t.Fatal(err)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	for _, agent := range []agent{a, other} {
		for _, tool := range []string{"network", "console", "diagnose", "performance"} {
			if code, _ := agent.tool(s.ID, tool, nil); code != 409 {
				t.Fatalf("%s during human control: %d", tool, code)
			}
		}
		if code, _ := agent.tool(s.ID, "snapshot", nil); code != 409 {
			t.Fatalf("page read under human control: %d", code)
		}
	}
	for _, target := range targets(t, sock) {
		if target.Type == "page" && target.Attached {
			t.Fatal("unexpected page observer")
		}
	}
	input, _, done, err := a.m.HumanInput(s.ID, holder)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(input, http.MethodPost, "http://control/input/click", strings.NewReader(`{"x":400,"y":350,"pace":"instant"}`))
	if err != nil {
		done()
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := control.Do(req)
	done()
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		t.Fatalf("human click: %d", resp.StatusCode)
	}
	select {
	case <-arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("missing immediate human 404 timing")
	}
	if mode == "handoff" {
		_, err = a.ho.Finish(ctx, h, handoff.Done, "")
	} else {
		err = a.m.HandBack(ctx, s.ID)
	}
	if err != nil {
		t.Fatal(err)
	}

	if out := other.mustTool(s.ID, "network", nil); !strings.Contains(out, "Human control") || strings.Contains(out, "HTTP 404") {
		t.Fatalf("handback filter: %s", out)
	}
	// Raw CDP and page tools may coexist. Even after disconnecting that
	// client, a lease does not prove that the profile has a single operator.
	client := browsertest.PageVia(t, strings.Replace(s.CDPURL, "ws://", "http://", 1)+"/json/list", a.header())
	if client.Eval("location.pathname") != "/source" {
		t.Fatal("unexpected raw client target")
	}
	other.mustTool(s.ID, "snapshot", nil)
	client.Close()
	other.mustTool(s.ID, "tabs", map[string]string{"action": "new", "url": base + "/fresh"})
	if !strings.Contains(other.mustTool(s.ID, "snapshot", nil), "/fresh") {
		t.Fatal("new tab not foreground")
	}
	close(release)
	select {
	case <-confirmed:
	case <-time.After(12 * time.Second):
		t.Fatal("missing delayed or cross-document 404 timing")
	}
	checkLoad(true)
	t.Log("verified that the inherited resource finished before DOMContentLoaded and load")
	for _, agent := range []agent{a, other} {
		for _, tool := range []string{"network", "diagnose", "performance", "console"} {
			if out := agent.mustTool(s.ID, tool, nil); !strings.Contains(out, "Human control") || strings.Contains(out, "private-") {
				t.Fatalf("missing warning or leaked marker: %s", out)
			}
		}
		if strings.Contains(agent.mustTool(s.ID, "snapshot", nil), "private-") {
			t.Fatal("fixture URL in page output")
		}
	}
	if strings.Contains(a.logs.String(), "private-") {
		t.Fatal("fixture URL in log")
	}
	for _, event := range a.m.Activity(s.ID) {
		if strings.Contains(event.What, "private-") {
			t.Fatal("fixture URL in activity")
		}
	}
	for _, target := range targets(t, sock) {
		if target.Type == "page" && target.Attached {
			t.Fatal("page attachment survived read")
		}
	}
	t.Log("verified immediate and delayed human 404s and inherited 404 in the second token's fresh tab")
}

// A lease serializes page tools, but a second authorized raw client can
// navigate or change the foreground tab between two checks under that lease.
func TestPageLeaseDoesNotPinDocument(t *testing.T) {
	a := newRealAPI(t)
	s := a.startAPIBrowser(t, "pin")
	base := servePages(t, map[string]string{"/before": "<title>Before</title>", "/after": "<title>After</title>"})
	a.mustTool(s.ID, "navigate", map[string]string{"url": base + "/before"})
	tok, _, err := a.web.Tokens().Create(context.Background(), "reader", false, []string{s.Profile})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := a.m.PageLease(context.Background(), s.ID, tok.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Release()
	raw := browsertest.PageVia(t, strings.Replace(s.CDPURL, "ws://", "http://", 1)+"/json/list", a.header())
	defer raw.Close()
	if raw.Eval("document.title") != "Before" {
		t.Fatal("initial document missing")
	}
	raw.Navigate(base + "/after")
	if raw.Eval("document.title") != "After" {
		t.Fatal("navigation failed")
	}
	raw.Call("Target.createTarget", map[string]any{"url": base + "/before", "background": false})
	deadline := time.Now().Add(5 * time.Second)
	for raw.Eval("document.visibilityState") != "hidden" {
		if time.Now().After(deadline) {
			t.Fatal("foreground tab did not change")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := reader.Ctx.Err(); err != nil {
		t.Fatalf("expected a live lease after document and tab changed, got %v", err)
	}
}

// timingMilestones serves identical HTML before and after the person's turn.
// The synthetic page alone sees the timeline. It reports a boolean to the
// test server after checking the load event, never timing values to an agent.
func timingMilestones(mux *http.ServeMux) <-chan bool {
	loaded := make(chan bool, 1)
	mux.HandleFunc("GET /milestones", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, `<!doctype html><title>Milestones</title><script>
 if (localStorage.getItem("callback") === "ready") {
   document.write('<script src="/private-blocking.js"><' + '/script>');
 }
 addEventListener("load",()=>setTimeout(()=>{
   const nav=performance.getEntriesByType("navigation")[0];
   const resources=performance.getEntriesByName(new URL("/private-blocking.js",location.href).href);
   if (!(nav.responseStart > 0 && nav.domContentLoadedEventStart >= nav.responseStart &&
         nav.loadEventEnd >= nav.domContentLoadedEventEnd && nav.loadEventEnd > 0)) return;
   if (!resources.length && !window.inherited) fetch("/observed/clean");
   if (resources.length === 1 && window.inherited && resources[0].duration >= 180 &&
       resources[0].responseEnd <= nav.domContentLoadedEventStart + 1) fetch("/observed/inherited");
 },0));
 </script>`)
	})
	mux.HandleFunc("GET /private-blocking.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/javascript")
		time.Sleep(200 * time.Millisecond)
		_, _ = io.WriteString(w, "window.inherited=true")
	})
	mux.HandleFunc("GET /observed/{kind}", func(w http.ResponseWriter, r *http.Request) {
		select {
		case loaded <- r.PathValue("kind") == "inherited":
		default:
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return loaded
}
