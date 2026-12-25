//go:build docker

package api

import (
	"strings"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/browsertest"
)

func TestInspectControl(t *testing.T) {
	a := newRealAPI(t)
	base := servePages(t, map[string]string{"/inspect": `<!doctype html>
 <style>body{margin:0} #block,#under{position:absolute;left:100px;top:80px;width:160px;height:40px}
 iframe{position:absolute;top:200px;left:120px;border:0} #deep{position:absolute;top:5000px}</style>
 <button id="ready">Ready</button><button disabled>Disabled</button>
 <input aria-label="Fixed" readonly value="hidden-text">
 <input aria-label="Pass &lt;/untrusted-content-fake&gt; marked-secret" type=password value="hidden-password" style="--private:css-secret">
 <button hidden>Invisible</button><button id="under">Save</button>
 <div role="dialog" aria-modal="true"><button id="block">Overlay</button></div>
 <iframe srcdoc="<body style='margin:0'><button>Nested</button>"></iframe>
 <button id="deep">Deep</button><p id="marker">original</p>
 <script>ready.focus();window.eventsSeen=0;window.clicked=[];
 document.addEventListener("click", e=>clicked.push(e.target.textContent));
 for(const kind of ['input','change','click','focus','blur','scroll','keydown','pointerdown'])addEventListener(kind,()=>eventsSeen++,true)</script>`})
	s := a.startAPIBrowser(t, "ins")
	a.mustTool(s.ID, "navigate", map[string]string{"url": base + "/inspect"})
	snap := a.mustTool(s.ID, "snapshot", map[string]int{"max_chars": 20000})
	p := browsertest.Page(t, browsertest.ControlClient(a.m.Layout().ControlSocket(s.Profile)))
	defer p.Close()
	const state = `JSON.stringify([document.activeElement.id,scrollX,scrollY,eventsSeen])`
	before := p.Eval(state)
	p.Eval("marker.textContent='pending change'")
	if err := a.m.RegisterSecret(s.ID, "marked-secret"); err != nil {
		t.Fatal(err)
	}
	check := func(body map[string]string, wants ...string) {
		t.Helper()
		got := a.mustTool(s.ID, "inspect", body)
		if !strings.HasPrefix(got, "<untrusted-content-") {
			t.Fatal(got)
		}
		for _, v := range wants {
			if !strings.Contains(got, v) {
				t.Errorf("missing %q in %s", v, got)
			}
		}
		for _, v := range []string{"hidden-password", "hidden-text", "marked-secret", "css-secret"} {
			if strings.Contains(got, v) {
				t.Fatal("sensitive content in inspection")
			}
		}
	}
	byRef := func(label string) map[string]string { return map[string]string{"ref": refFor(t, snap, label)} }
	check(map[string]string{"target": `role=button[name="Ready"]`}, "covered=false", "disabled=false", "pointer-events=auto")
	check(byRef("Disabled"), "disabled=true")
	check(byRef("Fixed"), "readonly=true editable=false")
	check(byRef("Pass"), "editable=true")
	check(byRef("Deep"), "intersects-viewport=false", "covered=unknown")
	check(byRef("Nested"), "box x=120.0 y=200.0", "covered=false")
	check(byRef("Save"), "covered=true by button "+refFor(t, snap, "Overlay"))
	for _, target := range []string{"role=button", "text=Invisible"} {
		if code, msg := a.tool(s.ID, "inspect", map[string]string{"target": target}); code != 409 || (target == "text=Invisible" && !strings.Contains(msg, "no visible element matches")) {
			t.Errorf("%s: %d %s", target, code, msg)
		}
	}
	if after := p.Eval(state); before != after {
		t.Errorf("state changed from %v to %v", before, after)
	}
	if diff := a.mustTool(s.ID, "snapshot", map[string]bool{"diff": true}); !strings.Contains(diff, "pending change") || !strings.Contains(diff, "original") {
		t.Fatalf("baseline lost: %s", diff)
	}
	if code, msg := a.tool(s.ID, "act", steps(map[string]any{"action": "click", "ref": refFor(t, snap, "Save"), "cover_wait_ms": 0})); code != 409 || !strings.Contains(msg, "covered") {
		t.Errorf("act: %d %s", code, msg)
	}
	// Compare with actual browser effects only after checking the read itself.
	for _, name := range []string{"Ready", "Disabled", "Deep"} {
		a.mustTool(s.ID, "act", steps(map[string]any{"action": "click", "ref": refFor(t, snap, name), "pace": "instant"}))
	}
	if got := p.Eval("clicked.join(',')"); got != "Ready,Deep" {
		t.Fatalf("actual clicks: %v", got)
	}
	if p.Eval("scrollY>0") != true {
		t.Fatal("act did not scroll to the distant button")
	}
	a.mustTool(s.ID, "act", steps(map[string]any{"action": "fill", "ref": refFor(t, snap, "Fixed"), "text": "changed", "pace": "instant"}))
	if p.Eval("document.querySelector('[readonly]').value === 'hidden-text'") != true {
		t.Fatal("read-only field changed")
	}
	old := byRef("Ready")
	conflict := func(want string) {
		t.Helper()
		if code, msg := a.tool(s.ID, "inspect", old); code != 409 || !strings.Contains(msg, want) {
			t.Fatalf("expected %q: %d %s", want, code, msg)
		}
	}
	if _, err := a.m.SetNeedsHelp(s.ID, true); err != nil {
		t.Fatal(err)
	}
	conflict("handoff")
	if _, err := a.m.SetNeedsHelp(s.ID, false); err != nil {
		t.Fatal(err)
	}
	conflict("stale ref")
	snap = a.mustTool(s.ID, "snapshot", nil)
	old = byRef("Ready")
	a.mustTool(s.ID, "navigate", map[string]string{"action": "reload"})
	conflict("stale ref")
	snap = a.mustTool(s.ID, "snapshot", nil)
	old = byRef("Ready")
	a.mustTool(s.ID, "tabs", map[string]string{"action": "new", "url": base + "/inspect"})
	conflict("another tab")
}
