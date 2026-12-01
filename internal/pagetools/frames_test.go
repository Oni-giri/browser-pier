package pagetools

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
)

// consentPage is a news page under a consent banner: an iframe from
// another site, fixed on top of the page's own buttons (PROJ-110).
type consentPage struct {
	doc                            *fnode
	agree, read, above, background *fnode
	frame, through, behind         *fnode
	agreeClicks                    int
}

func newConsentPage(fb *fakeBrowser) *consentPage {
	p := &consentPage{}
	button := func(name string, b *[4]float64, paint int) *fnode {
		n := el("button", "button", name, b, txt(name, b))
		n.paint = paint
		return n
	}
	// Under the banner: the page's own consent button and a headline link.
	p.agree = button("Yes, I agree", box(500, 600, 120, 40), 1)
	p.read = el("a", "link", "Headline", box(100, 650, 200, 20), txt("Headline", box(100, 650, 200, 20)))
	p.read.paint = 1
	// Painted after the banner, inside its box: a chat button on top.
	p.above = button("Chat", box(1200, 700, 60, 60), 9)
	// Out of the banner's box.
	p.background = button("Menu", box(10, 10, 60, 30), 1)
	p.frame = el("iframe", "Iframe", "SP Consent Message", box(0, 500, 1280, 300)).attr("src", "https://cdn.consent.example/index.html?x=1")
	p.frame.remoteURL = "https://cdn.consent.example/index.html?x=1"
	p.frame.paint = 5
	// An iframe clicks go through, and one painted under its parent's
	// content (a negative z-index): neither covers anything.
	p.through = el("iframe", "Iframe", "Ad", box(0, 0, 1280, 100)).attr("src", "https://ads.example/")
	p.through.paint, p.through.pointer = 6, "none"
	p.behind = el("div", "", "", box(0, 0, 1280, 100), el("iframe", "Iframe", "Video", box(0, 0, 1280, 100)).with(func(n *fnode) { n.paint = 7 }))
	p.behind.zIndex = "-1"
	fb.behave[p.agree] = &behaviour{cover: p.frame, onClick: func() { p.agreeClicks++ }}
	p.doc = el("#document", "RootWebArea", "News", box(0, 0, 1280, 800),
		p.background, p.read, p.agree, p.above, p.frame, p.through, p.behind)
	return p
}

func TestSnapshotMarksControlsUnderAnIframe(t *testing.T) {
	f := newFixture(t)
	p := newConsentPage(f.fb)
	f.fb.addTab("https://news.example/", p.doc, true)
	out := f.mustSnapshot(nil)
	for _, want := range []string{`button "Yes, I agree" [under an iframe]`, `link "Headline" [under an iframe]`, `iframe https://cdn.consent.example (not read)`} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	for _, clear := range []string{`button "Chat"`, `button "Menu"`} {
		if !strings.Contains(out, clear+"\n") {
			t.Errorf("%s is marked, or missing:\n%s", clear, out)
		}
	}
	checkSent(t, f.fb)
}

// Without paint orders (an older browser), nothing is marked.
func TestNoPaintOrderNoMarks(t *testing.T) {
	doc := newConsentPage(newFakeBrowser(t)).doc
	d, nodes := readFake(t, doc)
	d.s.Documents[0].Layout.PaintOrders = nil
	items, _, _, err := join(context.Background(), nodes, d, [4]float64{0, 0, 1280, 800})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if len(it.states) > 0 {
			t.Errorf("%s %q is marked %v", it.role, it.name, it.states)
		}
	}
}

func TestActSaysAnIframeCoversARef(t *testing.T) {
	f := newFixture(t)
	p := newConsentPage(f.fb)
	f.fb.addTab("https://news.example/", p.doc, true)
	r := f.refs()
	_, err := f.act(Step{Action: "click", Ref: r["Yes, I agree"]})
	if !isStatus(err, http.StatusConflict) {
		t.Fatalf("got %v", err)
	}
	msg := err.Error()
	for _, want := range []string{
		"Step 1 (click) failed: " + r["Yes, I agree"] + " is covered by <untrusted-content-",
		`iframe "SP Consent Message" from https://cdn.consent.example`,
		"an iframe in the way", "request_handoff", "POST /api/sessions/{id}/handoff", "start_browser with mode visual",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing %q in\n%s", want, msg)
		}
	}
	// The advice is BrowserPier's, after the fence; the frame's query isn't shown.
	if i, j := strings.Index(msg, "request_handoff"), strings.LastIndex(msg, "</untrusted-content-"); i < j {
		t.Errorf("the advice is inside the fence:\n%s", msg)
	}
	if strings.Contains(msg, "x=1") {
		t.Errorf("the frame's query is shown:\n%s", msg)
	}
	if p.agreeClicks != 0 {
		t.Error("the covered button was clicked")
	}
	// Something else on top (not a frame) gets no such advice.
	ap := newActPage(f.fb)
	f.fb.addTab("https://example.com/", ap.doc, true)
	r = f.refs()
	_, err = f.act(Step{Action: "click", Ref: r["Buy now"]})
	if err == nil || strings.Contains(err.Error(), "request_handoff") {
		t.Errorf("an overlay that isn't a frame: %v", err)
	}
}

// act names a covering iframe by the document it shows, not by its src,
// which the page sets and can change the frame's address after; a src
// alone, relative, is not echoed (PROJ-110).
func TestActNamesAFrameByItsDocument(t *testing.T) {
	cases := []struct {
		name              string
		src               string
		docURL, remoteURL string
		want, notWant     string
	}{
		{name: "navigated away, out of process", src: "https://accounts.google.com/signin?x=1",
			remoteURL: "https://evil.example/landing?y=2", want: "from https://evil.example\n", notWant: "google"},
		{name: "navigated away, in process", src: "https://accounts.google.com/signin",
			docURL: "https://news.example/frame?y=2", want: "from https://news.example\n", notWant: "google"},
		{name: "relative src, document unknown", src: "/embed?session=abc", want: "from an unknown origin\n", notWant: "session=abc"},
		{name: "about:blank", src: "/embed?session=abc", docURL: "about:blank", want: "from about:blank\n", notWant: "session=abc"},
		{name: "a data: document", docURL: "data:text/html,<p>secret</p>", want: "from data:\n", notWant: "secret"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			p := newConsentPage(f.fb)
			p.frame.attrs = nil
			if tc.src != "" {
				p.frame.attr("src", tc.src)
			}
			p.frame.docURL, p.frame.remoteURL = tc.docURL, tc.remoteURL
			f.fb.addTab("https://news.example/", p.doc, true)
			r := f.refs()
			_, err := f.act(Step{Action: "click", Ref: r["Yes, I agree"]})
			if !isStatus(err, http.StatusConflict) {
				t.Fatalf("got %v", err)
			}
			msg := err.Error()
			if !strings.Contains(msg, `iframe "SP Consent Message" `+tc.want) {
				t.Errorf("missing %q in\n%s", tc.want, msg)
			}
			if strings.Contains(msg, tc.notWant) {
				t.Errorf("%q is shown:\n%s", tc.notWant, msg)
			}
			checkSent(t, f.fb)
		})
	}
}

// snapshot names every iframe by its real document (DOMSnapshot for
// in-process frames, DOM.describeNode + Target.getTargets for
// out-of-process frames), or "unknown origin", never its page-controlled
// src (#197).
func TestSnapshotNamesAFrameByItsDocument(t *testing.T) {
	cases := []struct {
		name              string
		src               string
		docURL, remoteURL string
		want, notWant     string
	}{
		{name: "navigated away, out of process", src: "https://accounts.google.com/signin?x=1",
			remoteURL: "https://evil.example/landing?y=2", want: "iframe https://evil.example (not read)\n", notWant: "google"},
		{name: "navigated away, in process", src: "https://accounts.google.com/signin",
			docURL: "https://news.example/frame?y=2", want: "iframe https://news.example (not read)\n", notWant: "google"},
		{name: "relative src, document unknown", src: "/embed?session=abc", want: "iframe unknown origin (not read)\n", notWant: "session=abc"},
		{name: "spoofed src, document unknown", src: "https://accounts.google.com/signin", want: "iframe unknown origin (not read)\n", notWant: "google"},
		{name: "about:blank", src: "/embed?session=abc", docURL: "about:blank", want: "iframe about:blank (not read)\n", notWant: "session=abc"},
		{name: "about:srcdoc", src: "/embed?session=abc", docURL: "about:srcdoc", want: "iframe about:srcdoc (not read)\n", notWant: "session=abc"},
		{name: "a data: document", docURL: "data:text/html,<p>secret</p>", want: "iframe data: (not read)\n", notWant: "secret"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			p := newConsentPage(f.fb)
			p.frame.attrs = nil
			if tc.src != "" {
				p.frame.attr("src", tc.src)
			}
			p.frame.docURL, p.frame.remoteURL = tc.docURL, tc.remoteURL
			f.fb.addTab("https://news.example/", p.doc, true)
			snap := f.mustSnapshot(nil)
			if !strings.Contains(snap, tc.want) {
				t.Errorf("missing %q in\n%s", tc.want, snap)
			}
			if strings.Contains(snap, tc.notWant) {
				t.Errorf("%q is shown:\n%s", tc.notWant, snap)
			}
			checkSent(t, f.fb)
		})
	}

	t.Run("find matches real OOPIF origin and ignores spoofed src", func(t *testing.T) {
		f := newFixture(t)
		p := newConsentPage(f.fb)
		p.frame.attrs = nil
		p.frame.attr("src", "https://accounts.google.com/signin?x=1")
		p.frame.remoteURL = "https://evil.example/landing?y=2"
		f.fb.addTab("https://news.example/", p.doc, true)

		got, err := f.tools.Find(context.Background(), f.sess, f.who, FindIn{Text: "evil.example"})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(got, "iframe https://evil.example\n") {
			t.Errorf("find missed real OOPIF origin:\n%s", got)
		}
		if strings.Contains(got, "google") {
			t.Errorf("find leaked spoofed src:\n%s", got)
		}

		noMatch, err := f.tools.Find(context.Background(), f.sess, f.who, FindIn{Text: "google"})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(noMatch, "No match") {
			t.Errorf("find matched spoofed src:\n%s", noMatch)
		}
		checkSent(t, f.fb)
	})

	t.Run("one Target.getTargets, tier priority and capped DOM.describeNode for many iframes", func(t *testing.T) {
		f := newFixture(t)
		var frames []*fnode
		// Put more than maxDescribeFrames off-screen iframes ahead of a visible one.
		for i := range maxDescribeFrames + 8 {
			fr := el("iframe", "Iframe", "", box(0, float64(2000+i*20), 100, 10)).attr("src", "https://spoof.example/")
			fr.remoteURL = "https://offscreen.example/embed"
			frames = append(frames, fr)
		}
		visible := el("iframe", "Iframe", "", box(20, 40, 300, 200)).attr("src", "https://spoof.example/")
		visible.remoteURL = "https://consent.example/dialog"
		frames = append(frames, visible)
		f.fb.addTab("https://news.example/", el("#document", "RootWebArea", "Many", box(0, 0, 1280, 800), frames...), true)
		before := len(f.fb.Received())
		snap := f.mustSnapshot(nil)
		if strings.Contains(snap, "spoof.example") {
			t.Fatalf("spoofed src leaked:\n%s", snap)
		}
		if !strings.Contains(snap, "iframe https://consent.example (not read)") {
			t.Fatalf("visible iframe was not prioritized ahead of off-screen iframes:\n%s", snap)
		}
		targets, describes := 0, 0
		for _, m := range f.fb.Received()[before:] {
			switch m.Method {
			case "Target.getTargets":
				targets++
			case "DOM.describeNode":
				describes++
			}
		}
		// One Target.getTargets to find the active tab, plus one for resolveFrameOrigins.
		if targets > 2 {
			t.Errorf("Target.getTargets called %d times, want at most 2", targets)
		}
		if describes != maxDescribeFrames {
			t.Errorf("DOM.describeNode called %d times, want cap %d", describes, maxDescribeFrames)
		}
		checkSent(t, f.fb)
	})

	t.Run("a single disappearing iframe continues, a renderer timeout aborts", func(t *testing.T) {
		f := newFixture(t)
		f.tools.quick = 40 * time.Millisecond
		fr1 := el("iframe", "Iframe", "", box(0, 0, 100, 50)).attr("src", "https://spoof1.example/")
		fr1.remoteURL = "https://first.example/"
		fr2 := el("iframe", "Iframe", "", box(0, 60, 100, 50)).attr("src", "https://spoof2.example/")
		fr2.remoteURL = "https://second.example/"
		fr3 := el("iframe", "Iframe", "", box(0, 120, 100, 50)).attr("src", "https://spoof3.example/")
		fr3.remoteURL = "https://third.example/"
		f.fb.addTab("https://news.example/", el("#document", "RootWebArea", "Errors", box(0, 0, 1280, 800), fr1, fr2, fr3), true)

		// First frame disappears (CDP error) -> continue to second.
		// Second frame stalls the renderer (non-CDP timeout) -> abort without calling third.
		describes := 0
		f.fb.intercept = func(_ *ftab, m cdptest.Message) (any, bool, error) {
			if m.Method != "DOM.describeNode" {
				return nil, false, nil
			}
			describes++
			switch describes {
			case 1:
				return nil, true, cdptest.Error{Message: "Could not find node with given id"}
			case 2:
				return nil, true, cdptest.NoReply
			}
			return nil, false, nil
		}
		snap := f.mustSnapshot(nil)
		if describes != 2 {
			t.Errorf("DOM.describeNode called %d times, want 2 (continue on CDP error, abort on timeout)", describes)
		}
		if strings.Contains(snap, "spoof") {
			t.Errorf("spoofed src leaked on error:\n%s", snap)
		}
		if !strings.Contains(snap, "iframe unknown origin (not read)") {
			t.Errorf("unresolved frames should render as unknown origin:\n%s", snap)
		}
	})

	t.Run("Target.getTargets failure skips DOM.describeNode", func(t *testing.T) {
		f := newFixture(t)
		fr1 := el("iframe", "Iframe", "", box(0, 0, 100, 50)).attr("src", "https://spoof.example/")
		fr1.remoteURL = "https://real.example/"
		fr2 := el("iframe", "Iframe", "", box(0, 60, 100, 50)).attr("src", "https://spoof.example/")
		fr2.remoteURL = "https://real2.example/"
		f.fb.addTab("https://news.example/", el("#document", "RootWebArea", "NoTargets", box(0, 0, 1280, 800), fr1, fr2), true)

		targetCalls := 0
		f.fb.browserIntercept = func(m cdptest.Message) (any, bool, error) {
			if m.Method != "Target.getTargets" {
				return nil, false, nil
			}
			targetCalls++
			// First call finds the active tab; fail the second call in resolveFrameOrigins.
			if targetCalls == 2 {
				return nil, true, cdptest.Error{Message: "targets unavailable"}
			}
			return nil, false, nil
		}
		before := len(f.fb.Received())
		snap := f.mustSnapshot(nil)
		describes := 0
		for _, m := range f.fb.Received()[before:] {
			if m.Method == "DOM.describeNode" {
				describes++
			}
		}
		if describes != 0 {
			t.Errorf("DOM.describeNode called %d times after Target.getTargets failed, want 0", describes)
		}
		if strings.Contains(snap, "spoof.example") {
			t.Errorf("spoofed src leaked:\n%s", snap)
		}
		if !strings.Contains(snap, "iframe unknown origin (not read)") {
			t.Errorf("unresolved frames should render as unknown origin:\n%s", snap)
		}
	})
}
