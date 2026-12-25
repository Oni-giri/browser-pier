//go:build docker

package api

import (
	"html"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/browsertest"
)

// TestPageToolsConsentFrame is PROJ-110's case on a real browser: a
// consent banner in an iframe from another site, fixed on top of the
// page's own button. The snapshot marks what it covers, and only that;
// act's error names the iframe and points to a handoff.
func TestPageToolsConsentFrame(t *testing.T) {
	a := newRealAPI(t)
	host := browsertest.SiteHost(t)
	site := browsertest.NewPageSite(t, host)
	s := a.startAPIBrowser(t, "f")
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(site.URL, "http://"))
	other := strings.Replace(site.URL, host, browsertest.OtherAddress(t, "browserpier-"+s.Profile, host, port), 1)
	if other == site.URL {
		t.Fatalf("no second site from %s", site.URL)
	}
	a.mustTool(s.ID, "navigate", map[string]string{"url": site.URL + "/consent?frame=" + url.QueryEscape(other+"/consent-frame")})
	snap := a.mustTool(s.ID, "snapshot", nil)
	for _, want := range []string{`button "Yes, I agree" [under an iframe]`, "iframe " + other + " (not read)"} {
		if !strings.Contains(snap, want) {
			t.Errorf("missing %q in\n%s", want, snap)
		}
	}
	if out := a.mustTool(s.ID, "inspect", map[string]string{"ref": refFor(t, snap, `button "Yes, I agree"`)}); !strings.Contains(out, "covered=true") || strings.Contains(out, other) {
		t.Fatalf("iframe cover: %s", out)
	}
	// Clear of the banner, on top of an iframe with a negative z-index,
	// under one that clicks go through: not marked.
	for _, clear := range []string{`button "Menu"`, `button "Watch"`, `button "Behind the ad"`} {
		if !strings.Contains(snap, clear+"\n") {
			t.Errorf("%s is marked, or missing:\n%s", clear, snap)
		}
	}
	// What the snapshot leaves unmarked, act clicks.
	for _, name := range []string{`button "Watch"`, `button "Behind the ad"`} {
		if code, msg := a.tool(s.ID, "act", steps(map[string]any{"action": "click", "ref": refFor(t, snap, name)})); code != http.StatusOK {
			t.Errorf("%s: %d %s", name, code, msg)
		}
	}
	code, msg := a.tool(s.ID, "act", steps(map[string]any{"action": "click", "ref": refFor(t, snap, `button "Yes, I agree"`)}))
	if code != http.StatusConflict {
		t.Fatalf("covered button: %d %s", code, msg)
	}
	for _, want := range []string{"is covered by <untrusted-content-", `iframe "SP Consent Message" from ` + other, "an iframe in the way", "request_handoff", "mode visual"} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing %q in\n%s", want, msg)
		}
	}
	time.Sleep(500 * time.Millisecond)
	if site.HasEvent("page agree") {
		t.Error("the covered button was clicked")
	}
}

// TestContentAndWaitReadSameProcessFrames: page_content renders an
// iframe in the page's process (srcdoc, same origin) in its place, a
// nested one too, and not a hidden one; wait_for sees text a script puts
// in one; snapshot still lists it as one line.
func TestContentAndWaitReadSameProcessFrames(t *testing.T) {
	a := newRealAPI(t)
	base := servePages(t, map[string]string{
		"/framed": `<!doctype html><title>Framed</title><h1>Article</h1>
<iframe id="f" width="400" height="300" srcdoc="<h2>Comments</h2><p>FRAME-TEXT</p><p style='display:none'>FRAME-HIDDEN</p><iframe srcdoc='<p>NESTED-FRAME-TEXT</p>'></iframe>"></iframe>
<iframe style="display:none" srcdoc="<p>HIDDEN-FRAME-TEXT</p>"></iframe>
<p>After the frames.</p>
<script>setTimeout(() => { const d = document.getElementById('f').contentDocument; d.body.insertAdjacentHTML('beforeend', '<p>FRAME-LATER</p>'); }, 1200);</script>`,
	})
	s := a.startAPIBrowser(t, "fr")
	a.mustTool(s.ID, "navigate", map[string]string{"url": base + "/framed"})
	md := a.contentText(s.ID, map[string]any{"format": "markdown"})
	for _, want := range []string{"# Article", "## Comments", "FRAME-TEXT", "NESTED-FRAME-TEXT", "After the frames."} {
		if !inFence(md, want) {
			t.Errorf("markdown: %q isn't in the fence:\n%s", want, md)
		}
	}
	for _, gone := range []string{"FRAME-HIDDEN", "HIDDEN-FRAME-TEXT"} {
		if strings.Contains(md, gone) {
			t.Errorf("markdown has %s:\n%s", gone, md)
		}
	}
	out := a.mustTool(s.ID, "wait", map[string]any{"text": "frame-later", "timeout_ms": 5000})
	if !strings.HasPrefix(out, "waited ") {
		t.Errorf("wait for text in the frame: %q", out)
	}
	if out := a.mustTool(s.ID, "wait", map[string]any{"text": "hidden-frame-text", "timeout_ms": 500}); !strings.HasPrefix(out, "timed out") {
		t.Errorf("hidden frame: %q", out)
	}
	// snapshot reads them in place too, each line marked with its
	// iframe's ref, and not the hidden one.
	snap := a.mustTool(s.ID, "snapshot", nil)
	for _, want := range []string{"] FRAME-TEXT", "] FRAME-LATER", "] NESTED-FRAME-TEXT"} {
		if !strings.Contains(snap, want) {
			t.Errorf("snapshot: missing %q in\n%s", want, snap)
		}
	}
	for _, gone := range []string{"FRAME-HIDDEN", "HIDDEN-FRAME-TEXT", "about:srcdoc (not read)"} {
		if strings.Contains(snap, gone) {
			t.Errorf("snapshot has %s:\n%s", gone, snap)
		}
	}
}

// TestPageToolsActInSameProcessFrames: snapshot, find and act read and
// act inside same-process iframes in a real browser: a bordered, padded
// srcdoc iframe out of view, so act scrolls it in and its clicks land
// inside it, a control far down inside it, so act scrolls the frame's own
// document too, and an about:srcdoc one nested in it. A frame that
// navigates makes its own refs stale, not the page's.
func TestPageToolsActInSameProcessFrames(t *testing.T) {
	a := newRealAPI(t)
	nested := `<!doctype html><button type="button" onclick="document.body.insertAdjacentHTML('beforeend', '<p>LIKED</p>')">Like</button>`
	inner := `<!doctype html><style>body{margin:0;padding-top:30px;font:16px sans-serif}</style>
<p>Comments are moderated.</p>
<input id="c" aria-label="Comment">
<button id="post" type="button" onclick="document.getElementById('out').textContent = 'Posted: ' + document.getElementById('c').value">Post</button>
<p id="out"></p>
<iframe title="Reactions" width="200" height="60" srcdoc="` + html.EscapeString(nested) + `"></iframe>
<p><a href="/next">Next comments</a></p>
<div style="height:900px"></div>
<button type="button" onclick="document.getElementById('deep').textContent = scrollY > 0 ? 'DEEP-CLICKED-SCROLLED' : 'DEEP-CLICKED-UNSCROLLED'">Deep</button>
<p id="deep"></p>`
	base := servePages(t, map[string]string{
		"/form": `<!doctype html><title>Framed form</title><style>body{margin:0;font:16px sans-serif}</style>
<h1>Article</h1>
<button type="button" onclick="document.getElementById('top').textContent = 'TOP-CLICKED'">Top</button>
<p id="top"></p>
<div style="height:1600px"></div>
<iframe title="Comments" width="420" height="320" style="border:7px solid #888;padding:13px 21px" srcdoc="` + html.EscapeString(inner) + `"></iframe>
<div style="height:400px"></div>`,
		"/next": `<!doctype html><p>Older comments.</p>`,
	})
	s := a.startAPIBrowser(t, "fa")
	a.mustTool(s.ID, "navigate", map[string]string{"url": base + "/form"})
	snap := a.mustTool(s.ID, "snapshot", map[string]any{"max_chars": 20000})
	frame := refFor(t, snap, "iframe about:srcdoc")
	in, comment := frameRefFor(t, snap, `textbox "Comment"`)
	inPost, post := frameRefFor(t, snap, `button "Post"`)
	inLike, like := frameRefFor(t, snap, `button "Like"`)
	inDeep, deep := frameRefFor(t, snap, `button "Deep"`)
	top := refFor(t, snap, `button "Top"`)
	if in != frame || inPost != frame || inDeep != frame || inLike == "" || inLike == frame {
		t.Fatalf("the frames' controls aren't in their frames (%s; %s %s %s):\n%s", frame, in, inPost, inLike, snap)
	}
	if out := a.mustTool(s.ID, "find", map[string]any{"text": "moderated"}); !strings.Contains(out, "[in "+frame+"]") {
		t.Errorf("find in the frame:\n%s", out)
	}

	out := a.mustTool(s.ID, "act", steps(
		map[string]any{"action": "fill", "ref": comment, "text": "hello"},
		map[string]any{"action": "type", "ref": comment, "text": " there"},
		map[string]any{"action": "click", "ref": post},
		map[string]any{"action": "click", "ref": like},
	))
	for _, want := range []string{`textbox "Comment"`, `button "Post"`, `button "Like"`, "### Changes", "Posted: hello there", "LIKED"} {
		if !strings.Contains(out, want) {
			t.Errorf("act in the frames: missing %q in\n%s", want, out)
		}
	}

	// A control below the frame's fold: the frame's own document scrolls
	// to it, and the click lands on it there.
	if out := a.mustTool(s.ID, "act", steps(map[string]any{"action": "click", "ref": deep})); !strings.Contains(out, "DEEP-CLICKED-SCROLLED") {
		t.Errorf("click below the frame's fold:\n%s", out)
	}

	// The frame navigates: its refs go stale, the page's still work.
	_, next := frameRefFor(t, a.mustTool(s.ID, "snapshot", map[string]any{"max_chars": 20000}), `link "Next comments"`)
	a.mustTool(s.ID, "act", steps(map[string]any{"action": "click", "ref": next}))
	if out := a.mustTool(s.ID, "wait", map[string]any{"text": "older comments", "timeout_ms": 5000}); strings.HasPrefix(out, "timed out") {
		t.Fatalf("the frame didn't navigate: %s", out)
	}
	if code, msg := a.tool(s.ID, "act", steps(map[string]any{"action": "click", "ref": post})); code != http.StatusConflict || !strings.Contains(msg, "stale ref") {
		t.Errorf("a ref in the frame that navigated: %d %s", code, msg)
	}
	a.mustTool(s.ID, "act", steps(map[string]any{"action": "click", "ref": top}))
	if out := a.mustTool(s.ID, "find", map[string]any{"text": "top-clicked"}); !strings.Contains(out, "TOP-CLICKED") {
		t.Errorf("the page's ref after the frame navigated:\n%s", out)
	}
}
