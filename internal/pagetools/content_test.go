package pagetools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
	"github.com/Oni-giri/browser-pier/internal/pagetext"
)

// articlePage is a page with a nav, an article, hidden text and a field.
func articlePage() *fnode {
	vb := box(0, 0, 1280, 20)
	pw := "hunter2"
	return el("#document", "RootWebArea", "", box(0, 0, 1280, 800),
		el("html", "", "", vb,
			el("body", "", "", vb,
				el("nav", "navigation", "", vb,
					el("a", "link", "Home", vb, txt("Home", vb)).attr("href", "/"),
					el("a", "link", "News", vb, txt("News", vb)).attr("href", "/news")),
				el("main", "main", "", vb,
					el("article", "article", "", vb,
						el("h1", "heading", "Library opens", vb, txt("Library opens", vb)),
						el("p", "paragraph", "", vb, txt(prose, vb), el("a", "link", "the plan", vb, txt("the plan", vb)).attr("href", "plan.html")),
						el("p", "paragraph", "", vb, txt(prose, vb)),
						el("p", "paragraph", "", nil, txt("HIDDEN-TEXT", nil)),
						el("p", "paragraph", "", vb, txt("VISIBILITY-HIDDEN", vb).with(func(n *fnode) { n.visib = "hidden" })),
						el("input", "textbox", "Password", vb).attr("type", "password").with(func(n *fnode) { n.value = &pw }))),
				el("footer", "contentinfo", "", vb, txt("Copyright footer", vb)))))
}

const prose = "The committee met on Tuesday to discuss the new library, which opens next spring. Members agreed on the budget, the opening hours and the staffing plan. "

func (f *fixture) text(in TextIn) (string, error) {
	return f.tools.Text(context.Background(), f.session(), f.who, in)
}

// checkContentSent checks the fake browser was sent only what the
// content endpoints may send.
func checkContentSent(t *testing.T, fb *fakeBrowser) {
	t.Helper()
	allowed := ContentAllowedMethods()
	for _, m := range fb.Received() {
		if !slices.Contains(allowed, m.Method) {
			t.Errorf("sent %s", m.Method)
		}
	}
	for _, m := range []string{"Input.dispatchMouseEvent", "Input.insertText", "Page.navigate", "DOM.focus", "DOM.resolveNode", "Accessibility.getFullAXTree"} {
		if slices.Contains(allowed, m) {
			t.Errorf("the content endpoints may send %s", m)
		}
	}
}

func TestMarkdown(t *testing.T) {
	f := newFixture(t)
	f.fb.addTab("https://example.com/dir/article", articlePage(), true)
	out, err := f.text(TextIn{Format: "markdown"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "<untrusted-content-") || !strings.Contains(out, `source="page as Markdown"`) || strings.Count(out, "</untrusted-content-") != 2 {
		t.Fatalf("not one fenced block:\n%s", out)
	}
	if e := envelope(t, out); e.url != "https://example.com/dir/article" || e.title != "Page https://example.com/dir/article" ||
		e.format != "markdown" || !strings.HasPrefix(e.content, "[Home]") {
		t.Errorf("envelope: %+v", e)
	}
	for _, want := range []string{
		"[Home](https://example.com/)", "# Library opens", "[the plan](https://example.com/dir/plan.html)", "Copyright footer"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	for _, bad := range []string{"HIDDEN", "hunter2"} {
		if strings.Contains(out, bad) {
			t.Errorf("%s in\n%s", bad, out)
		}
	}
	if strings.HasSuffix(out, ".") {
		t.Errorf("a whole page has no trailer:\n%s", out)
	}
	f.closedAfter()
	checkContentSent(t, f.fb)
	if acts := f.m.Activity(f.sess.ID); len(acts) == 0 || acts[0].What != "Read the page as Markdown" {
		t.Errorf("activity: %+v", acts)
	}
}

func TestReadability(t *testing.T) {
	f := newFixture(t)
	f.fb.addTab("https://example.com/dir/article", articlePage(), true)
	out, err := f.text(TextIn{Format: "readability"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `source="page's main text"`) || !strings.Contains(out, "Library opens\n\nThe committee met") {
		t.Errorf("readability:\n%s", out)
	}
	for _, bad := range []string{"Home", "News", "Copyright", "HIDDEN", "https://example.com/dir/plan.html"} {
		if strings.Contains(out, bad) {
			t.Errorf("%s in\n%s", bad, out)
		}
	}
}

func TestTextInParts(t *testing.T) {
	f := newFixture(t)
	var kids []*fnode
	for i := range 300 {
		b := box(0, float64(i*20), 800, 20)
		kids = append(kids, el("p", "paragraph", "", b, txt(fmt.Sprintf("Paragraph %03d %s", i, strings.Repeat("word ", 10)), b)))
	}
	f.fb.addTab("https://example.com/long", el("#document", "RootWebArea", "", box(0, 0, 1280, 800), kids...), true)
	var all strings.Builder
	offset, calls := 0, 0
	markers := map[string]bool{}
	for {
		out, err := f.text(TextIn{Format: "markdown", MaxChars: 5000, Offset: offset})
		if err != nil {
			t.Fatal(err)
		}
		calls++
		// Each part is a whole envelope of its own (PROJ-167).
		e := envelope(t, out)
		if markers[e.marker] {
			t.Errorf("two parts share the marker %s", e.marker)
		}
		markers[e.marker] = true
		body := e.content
		if offset > 0 {
			var ok bool
			if body, ok = strings.CutPrefix(body, "…\n"); !ok {
				t.Errorf("a later part doesn't start with …:\n%s", out)
			}
		}
		all.WriteString(body)
		m := strings.LastIndex(out, "Read on with offset ")
		if m < 0 {
			if !strings.Contains(out, " of ") {
				t.Errorf("the last part doesn't say where it is:\n%s", out[len(out)-200:])
			}
			break
		}
		next := 0
		if _, err := fmt.Sscanf(out[m:], "Read on with offset %d.", &next); err != nil || next <= offset {
			t.Fatalf("bad offset in %q", out[m:])
		}
		if len([]rune(body)) > 5200 {
			t.Errorf("a part of %d characters", len([]rune(body)))
		}
		offset = next
		if calls > 50 {
			t.Fatal("never ends")
		}
	}
	for i := range 300 {
		if p := fmt.Sprintf("Paragraph %03d", i); strings.Count(all.String(), p) != 1 {
			t.Fatalf("%s appears %d times across the parts", p, strings.Count(all.String(), p))
		}
	}
	if calls < 4 {
		t.Errorf("%d calls for ~20,000 characters in parts of 5,000", calls)
	}
	if _, err := f.text(TextIn{Format: "markdown", Offset: 10_000_000}); !isStatus(err, 400) {
		t.Errorf("offset past the end: %v", err)
	}
	for _, in := range []TextIn{{Format: "html"}, {Format: "markdown", MaxChars: MaxContentChars + 1}, {Format: "markdown", Offset: -1}} {
		if _, err := f.text(in); !isStatus(err, 400) {
			t.Errorf("%+v: %v", in, err)
		}
	}
}

func TestContentRefusesVisualModeAndStuckPages(t *testing.T) {
	f := newFixture(t)
	s, _, err := f.m.Start(context.Background(), "shot", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.tools.Text(context.Background(), s, f.who, TextIn{Format: "markdown"}); !isStatus(err, http.StatusConflict) || !strings.Contains(err.Error(), "Visual mode") {
		t.Errorf("markdown: %v", err)
	}
	if _, err := f.tools.PDF(context.Background(), s, f.who, PDFIn{}); !isStatus(err, http.StatusConflict) {
		t.Errorf("pdf: %v", err)
	}
	if f.fb.Dials() != 0 {
		t.Error("content connected to a Visual-mode browser")
	}
	// A page held by a dialog.
	tb := f.fb.addTab("https://example.com/", articlePage(), true)
	if _, err := f.text(TextIn{Format: "markdown"}); err != nil {
		t.Fatal(err)
	}
	tb.stuck = true
	f.fb.call = printer(nil)
	for _, call := range []func() error{
		func() error { _, err := f.text(TextIn{Format: "readability"}); return err },
		func() error { _, err := f.tools.PDF(context.Background(), f.session(), f.who, PDFIn{}); return err },
	} {
		if err := call(); !isStatus(err, http.StatusGatewayTimeout) {
			t.Errorf("stuck page: %v", err)
		}
	}
	f.closedAfter()
}

// printer answers Page.printToPDF with pdf, recording its params.
func printer(got *map[string]any) func(*ftab, cdptest.Message) (any, bool, error) {
	return printerOf([]byte("%PDF-1.4 fake"), got)
}

func printerOf(pdf []byte, got *map[string]any) func(*ftab, cdptest.Message) (any, bool, error) {
	return func(_ *ftab, m cdptest.Message) (any, bool, error) {
		if m.Method != "Page.printToPDF" {
			return nil, false, nil
		}
		var p map[string]any
		_ = json.Unmarshal(m.Params, &p)
		if got != nil {
			*got = p
		}
		if r, _ := p["pageRanges"].(string); r == "99" {
			return nil, true, cdptest.Error{Message: "Page range exceeds page count"}
		}
		return map[string]any{"data": base64.StdEncoding.EncodeToString(pdf)}, true, nil
	}
}

func TestPDF(t *testing.T) {
	f := newFixture(t)
	f.fb.addTab("https://example.com/", articlePage(), true)
	var params map[string]any
	f.fb.call = printer(&params)
	pdf, err := f.tools.PDF(context.Background(), f.session(), f.who, PDFIn{Landscape: true, Pages: "1-2, 5"})
	if err != nil {
		t.Fatal(err)
	}
	if string(pdf) != "%PDF-1.4 fake" {
		t.Errorf("pdf: %q", pdf)
	}
	if params["landscape"] != true || params["printBackground"] != false || params["pageRanges"] != "1-2,5" {
		t.Errorf("params: %v", params)
	}
	if acts := f.m.Activity(f.sess.ID); len(acts) == 0 || !strings.HasPrefix(acts[0].What, "Printed the page to PDF") {
		t.Errorf("activity: %+v", acts)
	}
	f.closedAfter()
	checkContentSent(t, f.fb)

	// Bad ranges are refused before printing; one past the end after.
	for _, p := range []string{"abc", "1;2", strings.Repeat("1,", 60)} {
		if _, err := f.tools.PDF(context.Background(), f.session(), f.who, PDFIn{Pages: p}); !isStatus(err, 400) {
			t.Errorf("pages %q: %v", p, err)
		}
	}
	if _, err := f.tools.PDF(context.Background(), f.session(), f.who, PDFIn{Pages: "99"}); !isStatus(err, 400) {
		t.Errorf("pages past the end: %v", err)
	}
	// Too large, and not a PDF.
	f.fb.call = printerOf(append([]byte("%PDF-"), make([]byte, MaxPDF)...), nil)
	if _, err := f.tools.PDF(context.Background(), f.session(), f.who, PDFIn{}); !isStatus(err, 422) {
		t.Errorf("too large: %v", err)
	}
	f.fb.call = printerOf([]byte("<html>"), nil)
	if _, err := f.tools.PDF(context.Background(), f.session(), f.who, PDFIn{}); !isStatus(err, http.StatusBadGateway) {
		t.Errorf("not a PDF: %v", err)
	}
	f.closedAfter()
}

func TestContentLeavesNothingAttachedOnCancel(t *testing.T) {
	f := newFixture(t)
	tb := f.fb.addTab("https://example.com/", articlePage(), true)
	tb.stuck = true
	f.tools.slow = 10 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := f.tools.Text(ctx, f.session(), f.who, TextIn{Format: "markdown"}); err == nil {
		t.Fatal("a stuck page answered")
	}
	f.closedAfter()
}

// Content calls share the whole-page read slots with the page tools:
// when other sessions hold them all, they answer busy.
func TestContentWaitsForAReadSlot(t *testing.T) {
	f := newFixture(t)
	f.fb.addTab("https://example.com/", articlePage(), true)
	f.fb.call = printer(nil)
	for range maxReads {
		f.tools.reads <- struct{}{}
	}
	f.tools.readWait = 100 * time.Millisecond
	if _, err := f.text(TextIn{Format: "markdown"}); !isStatus(err, http.StatusServiceUnavailable) {
		t.Errorf("markdown: %v", err)
	}
	if _, err := f.tools.PDF(context.Background(), f.session(), f.who, PDFIn{}); !isStatus(err, http.StatusServiceUnavailable) {
		t.Errorf("pdf: %v", err)
	}
	for range maxReads {
		<-f.tools.reads
	}
	if _, err := f.text(TextIn{Format: "markdown"}); err != nil {
		t.Errorf("with a slot free: %v", err)
	}
	if len(f.tools.reads) != 0 {
		t.Errorf("%d read slots still held", len(f.tools.reads))
	}
	f.closedAfter()
}

// A hidden chain of many elements (display:none: nothing laid out) costs
// nothing to render; the page around it is read as usual.
func TestHiddenDeepChainIsCheap(t *testing.T) {
	f := newFixture(t)
	vb := box(0, 0, 800, 20)
	leaf := txt("HIDDEN-LEAF", nil)
	cur := leaf
	for range 50000 {
		cur = el("em", "", "", nil, cur)
	}
	f.fb.addTab("https://example.com/", el("#document", "RootWebArea", "", box(0, 0, 1280, 800),
		el("body", "", "", vb, el("p", "paragraph", "", vb, txt("VISIBLE", vb)), el("div", "", "", nil, cur))), true)
	start := time.Now()
	for _, format := range []string{"markdown", "readability"} {
		out, err := f.text(TextIn{Format: format})
		if err != nil || !strings.Contains(out, "VISIBLE") || strings.Contains(out, "HIDDEN-LEAF") {
			t.Errorf("%s: %v\n%s", format, err, out)
		}
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v", d)
	}
}

// An offset that turns out past the end is refused, and not logged as a
// read; a part starting inside a code block opens it again.
func TestTextOffsets(t *testing.T) {
	f := newFixture(t)
	vb := box(0, 0, 800, 20)
	var code []string
	for i := range 200 {
		code = append(code, fmt.Sprintf("line %03d of the code", i))
	}
	f.fb.addTab("https://example.com/", el("#document", "RootWebArea", "", box(0, 0, 1280, 800),
		el("body", "", "", vb, el("p", "paragraph", "", vb, txt("Intro.", vb)),
			el("pre", "", "", vb, el("code", "", "", vb, txt(strings.Join(code, "\n"), vb)).attr("class", "language-go")))), true)
	before := len(f.m.Activity(f.sess.ID))
	if _, err := f.text(TextIn{Format: "markdown", Offset: 1_000_000}); !isStatus(err, 400) {
		t.Fatalf("offset past the end: %v", err)
	}
	if n := len(f.m.Activity(f.sess.ID)); n != before {
		t.Errorf("a refused read was logged (%d → %d)", before, n)
	}
	out, err := f.text(TextIn{Format: "markdown", Offset: 2000, MaxChars: 500})
	if err != nil {
		t.Fatal(err)
	}
	// Inside the content tag: … first, then the code block opened again.
	if e := envelope(t, out); !strings.HasPrefix(e.content, "…\n```go\n") {
		t.Errorf("a part inside the code block doesn't open it:\n%s", out)
	}
}

// Only Chromium's refusal of a page range is the agent's mistake; a page
// that navigates while printing is a conflict.
func TestPDFErrors(t *testing.T) {
	f := newFixture(t)
	f.fb.addTab("https://example.com/", articlePage(), true)
	for _, tc := range []struct {
		msg    string
		status int
	}{
		{"Page range syntax error", 400},
		{"Inspected target navigated or closed", 409},
		{"Printing failed", http.StatusBadGateway},
	} {
		f.fb.call = func(_ *ftab, m cdptest.Message) (any, bool, error) {
			if m.Method != "Page.printToPDF" {
				return nil, false, nil
			}
			return nil, true, cdptest.Error{Message: tc.msg}
		}
		if _, err := f.tools.PDF(context.Background(), f.session(), f.who, PDFIn{Pages: "1"}); !isStatus(err, tc.status) {
			t.Errorf("%s: %v", tc.msg, err)
		}
	}
	f.closedAfter()
}

// TestSharedStringsInTheSnapshot: the DOM snapshot shares one string among
// every node that has it, so thousands of nodes can carry the same long
// class or text. Reading stays fast, and a handoff isn't held up.
func TestSharedStringsInTheSnapshot(t *testing.T) {
	f := newFixture(t)
	vb := box(0, 0, 800, 20)
	cls := strings.Repeat("abcdefg hijkl ", 10000) // 140 KB
	ws := strings.Repeat(" ", 1<<20)
	kids := []*fnode{el("p", "paragraph", "", vb, txt("SHARED-PAGE", vb))}
	for range 5000 {
		kids = append(kids, el("div", "", "", vb, txt("x", vb)).attr("class", cls))
	}
	for range 2000 {
		kids = append(kids, el("span", "", "", vb, txt(ws, vb)))
	}
	f.fb.addTab("https://example.com/", el("#document", "RootWebArea", "", box(0, 0, 1280, 800), el("body", "", "", vb, kids...)), true)
	for _, format := range []string{"markdown", "readability"} {
		start := time.Now()
		out, err := f.text(TextIn{Format: format})
		if err != nil || !strings.Contains(out, "SHARED-PAGE") {
			t.Errorf("%s: %v\n%.300s", format, err, out)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("%s took %v", format, d)
		}
	}
	// A handoff during a read ends it at once.
	done := make(chan error, 1)
	go func() { _, err := f.text(TextIn{Format: "readability"}); done <- err }()
	time.Sleep(20 * time.Millisecond)
	start := time.Now()
	if _, err := f.m.SetNeedsHelp(f.sess.ID, true); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		t.Logf("the read ended with %v", err)
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("the read ended %v after the handoff", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the read went on after the handoff")
	}
}

// TestDisplayContentsKeepsItsRole: an element with no box of its own but
// shown content (display:contents) keeps what it is.
func TestDisplayContentsKeepsItsRole(t *testing.T) {
	f := newFixture(t)
	vb := box(0, 0, 800, 20)
	f.fb.addTab("https://example.com/dir/", el("#document", "RootWebArea", "", box(0, 0, 1280, 800), el("body", "", "", vb,
		el("h1", "heading", "", nil, txt("CONTENTS-HEADING", vb)),
		el("a", "link", "", nil, txt("CONTENTS-LINK", vb)).attr("href", "/contents-link"),
		el("div", "", "", nil, el("div", "", "", nil, el("p", "", "", nil, txt("NONE-HIDDEN", nil)))),
	)), true)
	out, err := f.text(TextIn{Format: "markdown"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# CONTENTS-HEADING", "[CONTENTS-LINK](https://example.com/contents-link)"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "NONE-HIDDEN") {
		t.Errorf("hidden text in\n%s", out)
	}
}

// TestHiddenTextSpendsNoBudget: 9 MB of display:none text before an
// article doesn't push it out; 9 MB of shown text does, and both formats
// then say the page has more, after the fence.
func TestHiddenTextSpendsNoBudget(t *testing.T) {
	vb := box(0, 0, 800, 20)
	blob := strings.Repeat("var words = 1; ", 69906) // 1 MB
	long := strings.Repeat("The committee met on Tuesday, and agreed on the budget, the hours and the plan. ", 4)
	page := func(shown bool) *fnode {
		kids := []*fnode{el("p", "paragraph", "", vb, txt("BEFORE-BIG", vb))}
		for range 9 {
			b := vb
			if !shown {
				b = nil
			}
			kids = append(kids, el("div", "", "", b, txt(blob, b)))
		}
		kids = append(kids, el("article", "article", "", vb, el("h1", "heading", "", vb, txt("AFTER-BIG-HEADING", vb)), el("p", "paragraph", "", vb, txt(long+"AFTER-BIG-END", vb))))
		return el("#document", "RootWebArea", "", box(0, 0, 1280, 800), el("body", "", "", vb, kids...))
	}
	for _, shown := range []bool{false, true} {
		f := newFixture(t)
		f.fb.addTab("https://example.com/", page(shown), true)
		for _, format := range []string{"markdown", "readability"} {
			out, err := f.text(TextIn{Format: format, MaxChars: MaxContentChars})
			if err != nil {
				t.Fatal(err)
			}
			// The notice comes after the last part.
			if m := regexp.MustCompile(`of ([0-9,]+)\.`).FindStringSubmatch(out[strings.LastIndex(out, "</untrusted-content-"):]); m != nil {
				total, _ := strconv.Atoi(strings.ReplaceAll(m[1], ",", ""))
				if out, err = f.text(TextIn{Format: format, Offset: total - 100}); err != nil {
					t.Fatal(err)
				}
			}
			says := strings.Contains(out[strings.LastIndex(out, "</untrusted-content-"):], "more than BrowserPier renders")
			switch {
			case !shown && (!strings.Contains(out, "AFTER-BIG-HEADING") || says):
				t.Errorf("%s after 9 MB of hidden text: says %v\n%.300s", format, says, out)
			case shown && !says:
				t.Errorf("%s after 9 MB of shown text doesn't say the page has more:\n%s", format, out[max(0, len(out)-300):])
			}
		}
	}
}

// TestMarkdownIframeOrigins checks that page_content Markdown resolves each
// iframe's origin from its document (in-process DOM snapshot or out-of-process
// DOM.describeNode + Target.getTargets) and falls back to "unknown origin"
// rather than the raw src attribute.
func TestMarkdownIframeOrigins(t *testing.T) {
	cases := []struct {
		name              string
		src               string
		docURL, remoteURL string
		want, notWant     string
	}{
		{
			name:   "same-origin in-process",
			src:    "https://other.example/embed?x=1",
			docURL: "https://news.example/frame?y=2",
			want:   "[iframe: https://news.example]", notWant: "other.example",
		},
		{
			name:      "out-of-process target",
			src:       "https://initial.example/start?x=1",
			remoteURL: "https://frame.example/landing?y=2",
			want:      "[iframe: https://frame.example]", notWant: "initial.example",
		},
		{
			name:   "about:srcdoc",
			src:    "/embed?session=abc",
			docURL: "about:srcdoc",
			want:   "[iframe: about:srcdoc]", notWant: "session=abc",
		},
		{
			name:   "about:blank",
			src:    "/embed?session=abc",
			docURL: "about:blank",
			want:   "[iframe: about:blank]", notWant: "session=abc",
		},
		{
			name:   "data document",
			docURL: "data:text/html,<p>inline</p>",
			want:   "[iframe: data:]", notWant: "inline",
		},
		{
			name: "unresolved relative src",
			src:  "/embed?session=abc",
			want: "[iframe: unknown origin]", notWant: "session=abc",
		},
		{
			name: "unresolved absolute src",
			src:  "https://attr.example/page",
			want: "[iframe: unknown origin]", notWant: "attr.example",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			vb := box(0, 0, 800, 200)
			fr := el("iframe", "Iframe", "", vb)
			if tc.src != "" {
				fr.attr("src", tc.src)
			}
			fr.docURL, fr.remoteURL = tc.docURL, tc.remoteURL
			f.fb.addTab("https://news.example/", el("#document", "RootWebArea", "Frames", box(0, 0, 1280, 800),
				el("body", "", "", box(0, 0, 1280, 800), fr)), true)

			out, err := f.text(TextIn{Format: "markdown"})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("missing %q in\n%s", tc.want, out)
			}
			if strings.Contains(out, tc.notWant) {
				t.Errorf("%q should not appear in\n%s", tc.notWant, out)
			}
			f.closedAfter()
			checkContentSent(t, f.fb)
		})
	}

	t.Run("tier priority and cap on DOM.describeNode", func(t *testing.T) {
		f := newFixture(t)
		var kids []*fnode
		// Place more than maxDescribeFrames off-screen frames ahead of a visible one.
		for i := range maxDescribeFrames + 6 {
			fr := el("iframe", "Iframe", "", box(0, float64(2000+i*20), 100, 10)).attr("src", "https://attr.example/")
			fr.remoteURL = "https://offscreen.example/embed"
			kids = append(kids, fr)
		}
		visible := el("iframe", "Iframe", "", box(20, 40, 300, 200)).attr("src", "https://attr.example/")
		visible.remoteURL = "https://visible.example/widget"
		kids = append(kids, visible)

		f.fb.addTab("https://news.example/", el("#document", "RootWebArea", "Many", box(0, 0, 1280, 800),
			el("body", "", "", box(0, 0, 1280, 4000), kids...)), true)
		before := len(f.fb.Received())
		out, err := f.text(TextIn{Format: "markdown"})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out, "attr.example") {
			t.Fatalf("raw src attribute appeared:\n%s", out)
		}
		if !strings.Contains(out, "[iframe: https://visible.example]") {
			t.Fatalf("in-viewport iframe was not prioritized ahead of off-screen frames:\n%s", out)
		}
		if !strings.Contains(out, "[iframe: unknown origin]") {
			t.Fatalf("frames past cap should fall back to unknown origin:\n%s", out)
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
		if targets > 2 {
			t.Errorf("Target.getTargets called %d times, want at most 2", targets)
		}
		if describes != maxDescribeFrames {
			t.Errorf("DOM.describeNode called %d times, want cap %d", describes, maxDescribeFrames)
		}
		f.closedAfter()
		checkContentSent(t, f.fb)
	})

	t.Run("CDP error continues and renderer timeout aborts", func(t *testing.T) {
		f := newFixture(t)
		f.tools.quick = 40 * time.Millisecond
		fr1 := el("iframe", "Iframe", "", box(0, 0, 100, 50)).attr("src", "https://attr1.example/")
		fr1.remoteURL = "https://first.example/"
		fr2 := el("iframe", "Iframe", "", box(0, 60, 100, 50)).attr("src", "https://attr2.example/")
		fr2.remoteURL = "https://second.example/"
		fr3 := el("iframe", "Iframe", "", box(0, 120, 100, 50)).attr("src", "https://attr3.example/")
		fr3.remoteURL = "https://third.example/"
		f.fb.addTab("https://news.example/", el("#document", "RootWebArea", "Errors", box(0, 0, 1280, 800),
			el("body", "", "", box(0, 0, 1280, 800), fr1, fr2, fr3)), true)

		describes := 0
		f.fb.intercept = func(_ *ftab, m cdptest.Message) (any, bool, error) {
			if m.Method != "DOM.describeNode" {
				return nil, false, nil
			}
			describes++
			switch describes {
			case 1:
				return nil, true, cdptest.Error{Message: "No node with given id found"}
			case 2:
				return nil, true, cdptest.NoReply
			}
			return nil, false, nil
		}
		out, err := f.text(TextIn{Format: "markdown"})
		if err != nil {
			t.Fatal(err)
		}
		if describes != 2 {
			t.Errorf("DOM.describeNode called %d times, want 2 (continue on CDP error, abort on timeout)", describes)
		}
		if strings.Count(out, "[iframe: unknown origin]") != 3 {
			t.Errorf("expected 3 unknown-origin iframes:\n%s", out)
		}
		for _, bad := range []string{"attr1.example", "attr2.example", "attr3.example", "third.example"} {
			if strings.Contains(out, bad) {
				t.Errorf("%q should not appear:\n%s", bad, out)
			}
		}
		f.closedAfter()
		checkContentSent(t, f.fb)
	})

	t.Run("Target.getTargets failure skips DOM.describeNode", func(t *testing.T) {
		f := newFixture(t)
		fr := el("iframe", "Iframe", "", box(0, 0, 100, 50)).attr("src", "https://attr.example/")
		fr.remoteURL = "https://remote.example/"
		f.fb.addTab("https://news.example/", el("#document", "RootWebArea", "TargetsFail", box(0, 0, 1280, 800),
			el("body", "", "", box(0, 0, 1280, 800), fr)), true)

		getTargetsCalls := 0
		f.fb.browserIntercept = func(m cdptest.Message) (any, bool, error) {
			if m.Method == "Target.getTargets" {
				getTargetsCalls++
				if getTargetsCalls >= 2 {
					return nil, true, cdptest.Error{Message: "targets unavailable"}
				}
			}
			return nil, false, nil
		}
		before := len(f.fb.Received())
		out, err := f.text(TextIn{Format: "markdown"})
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range f.fb.Received()[before:] {
			if m.Method == "DOM.describeNode" {
				t.Errorf("DOM.describeNode should be skipped after Target.getTargets failure")
			}
		}
		if !strings.Contains(out, "[iframe: unknown origin]") || strings.Contains(out, "attr.example") {
			t.Errorf("unexpected output:\n%s", out)
		}
		f.closedAfter()
		checkContentSent(t, f.fb)
	})

	t.Run("readability skips DOM.describeNode", func(t *testing.T) {
		f := newFixture(t)
		vb := box(0, 0, 800, 20)
		fr := el("iframe", "Iframe", "", box(0, 100, 400, 200)).attr("src", "https://attr.example/")
		fr.remoteURL = "https://remote.example/"
		f.fb.addTab("https://news.example/", el("#document", "RootWebArea", "Article", box(0, 0, 1280, 800),
			el("body", "", "", vb,
				el("article", "article", "", vb,
					el("h1", "heading", "Story", vb, txt("Story", vb)),
					el("p", "paragraph", "", vb, txt(prose, vb)),
					fr))), true)
		before := len(f.fb.Received())
		out, err := f.text(TextIn{Format: "readability"})
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range f.fb.Received()[before:] {
			if m.Method == "DOM.describeNode" {
				t.Errorf("readability should not call DOM.describeNode")
			}
		}
		if strings.Contains(out, "attr.example") || strings.Contains(out, "remote.example") {
			t.Errorf("iframe origin appeared in readability:\n%s", out)
		}
		f.closedAfter()
		checkContentSent(t, f.fb)
	})
}

// framedPage is an article with a same-process iframe whose document has
// a heading, a hidden paragraph and an iframe of its own, a hidden
// same-process iframe, and an out-of-process one.
func framedPage() *fnode {
	inner := el("#document", "", "", box(0, 0, 200, 100),
		el("p", "", "", box(0, 0, 200, 20), txt("INNER-FRAME-TEXT", box(0, 0, 200, 20))))
	child := el("#document", "", "", box(0, 0, 400, 300),
		el("h2", "", "", box(0, 0, 400, 30), txt("Comments", box(0, 0, 100, 30))),
		el("p", "", "", box(0, 40, 400, 20), txt("FRAME-TEXT visible in the frame", box(0, 40, 300, 20))),
		el("p", "", "", nil, txt("FRAME-HIDDEN", nil)).with(func(n *fnode) { n.display = "none" }),
		el("iframe", "", "", box(0, 100, 200, 100)).with(func(n *fnode) { n.docURL, n.frameDoc = "https://news.example/inner", inner }),
	)
	hidden := el("#document", "", "", box(0, 0, 10, 10), el("p", "", "", box(0, 0, 10, 10), txt("HIDDEN-FRAME-TEXT", box(0, 0, 10, 10))))
	errPage := el("#document", "", "", box(0, 0, 10, 10), el("h1", "", "", box(0, 0, 10, 10), txt("This site can't be reached", box(0, 0, 10, 10))))
	return el("#document", "RootWebArea", "", box(0, 0, 1280, 800),
		el("main", "", "", box(0, 0, 1280, 800),
			el("h1", "", "", box(0, 0, 600, 40), txt("Article", box(0, 0, 100, 40))),
			el("iframe", "", "", box(0, 50, 400, 300)).with(func(n *fnode) { n.docURL, n.frameDoc = "https://news.example/comments", child }),
			el("iframe", "", "", nil).with(func(n *fnode) { n.docURL, n.frameDoc, n.display = "https://news.example/hidden", hidden, "none" }),
			el("iframe", "", "", box(0, 400, 50, 50)).with(func(n *fnode) { n.docURL, n.frameDoc = "chrome-error://chromewebdata/", errPage }),
			el("iframe", "", "", box(0, 500, 300, 100)).with(func(n *fnode) { n.remoteURL = "https://ads.example/x" }),
			el("p", "", "", box(0, 700, 600, 20), txt("After the frames.", box(0, 700, 200, 20))),
		))
}

// TestMarkdownReadsSameProcessFrames: a shown iframe in the page's
// process is rendered in its place, by the same rules (hidden text left
// out), nested ones too; a hidden one, an error page and one out of
// process aren't.
func TestMarkdownReadsSameProcessFrames(t *testing.T) {
	f := newFixture(t)
	f.fb.addTab("https://news.example/", framedPage(), true)
	out, err := f.text(TextIn{Format: "markdown"})
	if err != nil {
		t.Fatal(err)
	}
	md := envelope(t, out).content
	order := []string{"# Article", "## Comments", "FRAME-TEXT visible in the frame", "INNER-FRAME-TEXT", "[iframe: chrome-error://chromewebdata]", "[iframe: https://ads.example]", "After the frames."}
	at := 0
	for _, w := range order {
		i := strings.Index(md[at:], w)
		if i < 0 {
			t.Fatalf("%q missing or out of order in\n%s", w, md)
		}
		at += i
	}
	for _, gone := range []string{"FRAME-HIDDEN", "HIDDEN-FRAME-TEXT", "reached", "news.example/comments"} {
		if strings.Contains(md, gone) {
			t.Errorf("%s is in\n%s", gone, md)
		}
	}
	if strings.Contains(md, "[iframe: https://news.example") {
		t.Errorf("a frame that was read is still a marker:\n%s", md)
	}
	checkContentSent(t, f.fb)
}

// TestFramesShareTheNodeBudget: a frame's document past what is left of
// maxContentNodes stays a marker, and the answer says the page has more.
func TestFramesShareTheNodeBudget(t *testing.T) {
	d, _ := readFake(t, framedPage())
	cb := &contentBudget{text: 1 << 20, boiler: 1 << 20, nodes: 5, seen: map[int]bool{0: true}}
	root, _, err := docTree(context.Background(), d, [4]float64{}, cb)
	if err != nil {
		t.Fatal(err)
	}
	md, _, err := pagetext.Markdown(context.Background(), root, nil, maxRendered)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(md, "Comments") || !strings.Contains(md, "[iframe: https://news.example]") || !cb.truncated {
		t.Errorf("truncated %v:\n%s", cb.truncated, md)
	}
}

// TestFrameUnderSkippedElement: an iframe under an element whose content
// is never page text (an svg's foreignObject) isn't read, and its
// document spends none of the node budget.
func TestFrameUnderSkippedElement(t *testing.T) {
	doc := el("#document", "", "", box(0, 0, 400, 300), el("p", "", "", box(0, 0, 400, 20), txt("SVG-FRAME-TEXT", box(0, 0, 200, 20))))
	page := el("#document", "RootWebArea", "", box(0, 0, 1280, 800),
		el("p", "", "", box(0, 0, 600, 20), txt("Before.", box(0, 0, 100, 20))),
		el("svg", "", "", box(0, 50, 400, 300),
			el("foreignObject", "", "", box(0, 50, 400, 300),
				el("iframe", "", "", box(0, 50, 400, 300)).with(func(n *fnode) { n.docURL, n.frameDoc = "https://news.example/svg", doc }))))
	d, _ := readFake(t, page)
	cb := &contentBudget{text: 1 << 20, boiler: 1 << 20, nodes: 1000, seen: map[int]bool{0: true}}
	root, _, err := docTree(context.Background(), d, [4]float64{}, cb)
	if err != nil {
		t.Fatal(err)
	}
	md, _, err := pagetext.Markdown(context.Background(), root, nil, maxRendered)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(md, "SVG-FRAME-TEXT") || !strings.Contains(md, "Before.") || cb.nodes != 1000 {
		t.Errorf("%d nodes left:\n%s", cb.nodes, md)
	}
}
