package pagetools

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Oni-giri/browser-pier/internal/cdp"
	"github.com/Oni-giri/browser-pier/internal/pagetext"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// The content endpoints (PROJ-20): the active tab as Markdown, as its
// main text alone, or as a PDF. They are calls like the page tools' (a
// lease, one short-lived connection, nothing enabled), with their own
// allow-list: they read the page and print it, and can't navigate, type
// or touch the DOM. Markdown and the main text come from a DOM snapshot,
// rendered in Go (internal/pagetext): no script of BrowserPier's runs to
// read them. Screenshots aren't here: they come from the X display, in
// both modes, with no CDP at all (internal/api).
var contentAllowList = cdp.NewAllowList("content endpoints",
	"Target.getTargets", "Target.attachToTarget", "Target.detachFromTarget",
	"Page.getFrameTree", "Page.createIsolatedWorld", "Page.getNavigationHistory",
	// The active tab is found as the page tools find it: its visibility,
	// read in an isolated world (its `this`, then a function on it).
	"Runtime.evaluate", "Runtime.callFunctionOn",
	"DOM.describeNode", "DOMSnapshot.captureSnapshot", "Page.printToPDF",
)

// ContentAllowedMethods lists the CDP methods the content endpoints may
// send, for docs and tests.
func ContentAllowedMethods() []string { return contentAllowList.Methods() }

const (
	// DefaultContentChars is how much text a content call returns unless
	// asked; MaxContentChars caps what it may ask. Longer pages are read
	// in parts with offset.
	DefaultContentChars = 20000
	MaxContentChars     = 100000
	// maxRendered caps the text rendered from one page, so a huge page
	// can't make the orchestrator build megabytes it will never send.
	maxRendered = 2 << 20
	// maxContentNodes caps the DOM a content call renders. It is higher
	// than the snapshot's cap: the DOM snapshot alone is about four times
	// cheaper than the AX tree (see the spike).
	maxContentNodes = 200000
	// MaxPDF caps a PDF's size: ask for fewer pages beyond it.
	MaxPDF = 10 << 20
	// renderTimeout bounds rendering, which is linear and takes well under
	// a second on the largest pages; with the snapshot's own time, it
	// bounds how long a content call holds a read slot.
	renderTimeout = 10 * time.Second
	// pdfTimeout is how long printing may take.
	pdfTimeout = 60 * time.Second
)

// contentStyles are the computed styles content reads: display and
// visibility first, as dom.shown expects, then white-space.
var contentStyles = []string{"display", "visibility", "white-space"}

// TextIn is the input of the text formats.
type TextIn struct {
	// Format is "markdown" (the whole page) or "readability" (its main
	// text, as plain text).
	Format   string
	MaxChars int
	Offset   int
}

// ContentIn is the input of the content endpoint's text formats.
type ContentIn struct {
	// Format is "outline" (snapshot's, PROJ-167), "markdown" or
	// "readability".
	Format string
	// MaxChars is a pointer: for outline, 0 is only the URL and title and
	// nil the default; for the others, nil and 0 are the default.
	MaxChars *int
	// Offset is for markdown and readability, Diff for outline.
	Offset int
	Diff   bool
}

// Content reads the active tab in one of the text formats: outline is
// snapshot, as it is (its budget, refs, diff baseline, allow-list and
// Visual-mode refusal), so reading it counts as a snapshot; markdown and
// readability are Text.
func (t *Tools) Content(ctx context.Context, s sessions.Session, who Caller, in ContentIn) (string, error) {
	switch in.Format {
	case "outline":
		if in.Offset != 0 {
			return "", &Error{Status: 400, Msg: "offset: not with format outline"}
		}
		return t.Snapshot(ctx, s, who, SnapshotIn{MaxChars: in.MaxChars, Diff: in.Diff})
	case "markdown", "readability":
		if in.Diff {
			return "", &Error{Status: 400, Msg: "diff: only with format outline"}
		}
		limit := 0
		if in.MaxChars != nil {
			limit = *in.MaxChars
		}
		return t.Text(ctx, s, who, TextIn{Format: in.Format, MaxChars: limit, Offset: in.Offset})
	}
	return "", &Error{Status: 400, Msg: "format: outline, markdown, readability, screenshot or pdf"}
}

// errContentVisual refuses what needs CDP in Visual mode.
var errContentVisual = &Error{Status: http.StatusConflict, Msg: "Markdown, readability text and PDF read the page over CDP, which nothing may attach to in Visual mode. Use format screenshot, or restart the browser with mode api"}

// Text returns the active tab as Markdown or as its main text, fenced,
// from offset, at most max_chars characters, with a line after the fence
// saying how to read on.
func (t *Tools) Text(ctx context.Context, s sessions.Session, who Caller, in TextIn) (string, error) {
	limit := in.MaxChars
	if limit == 0 {
		limit = DefaultContentChars
	}
	switch {
	case in.Format != "markdown" && in.Format != "readability":
		return "", &Error{Status: 400, Msg: "format: outline, markdown, readability, screenshot or pdf"}
	case limit < 1 || limit > MaxContentChars:
		return "", &Error{Status: 400, Msg: fmt.Sprintf("max_chars: want 1 to %d", MaxContentChars)}
	case in.Offset < 0:
		return "", &Error{Status: 400, Msg: "offset: want 0 or more"}
	case s.Mode != profiles.ModeAPI:
		return "", errContentVisual
	}
	return runWith(ctx, t, s, who, contentAllowList, func(c *call) (string, error) {
		// The slot is held through rendering: the snapshot and what is
		// made from it are in memory until then.
		release, err := c.readSlot(c.lease.Ctx)
		if err != nil {
			return "", err
		}
		defer release()
		root, cut, base, pageURL, title, err := c.readTree(c.lease.Ctx, in.Format == "markdown")
		if err != nil {
			return "", err
		}
		// Rendering is linear, but a handoff, a stop or the caller going
		// away still ends it, and it never runs long.
		rctx, cancel := context.WithTimeout(c.lease.Ctx, renderTimeout)
		defer cancel()
		var body, source, what string
		var full bool
		if in.Format == "markdown" {
			body, full, err = pagetext.Markdown(rctx, root, base, maxRendered)
			source, what = "page as Markdown", "Read the page as Markdown"
		} else {
			body, full, err = pagetext.Readable(rctx, root, maxRendered)
			source, what = "page's main text", "Read the page's main text"
		}
		if err != nil {
			if c.lease.Ctx.Err() == nil {
				return "", &Error{Status: 422, Msg: "page too large to read; use find"}
			}
			return "", err
		}
		// What the page had past the text budget isn't in the body: say so
		// after the last part, as for text past the render limit.
		full = full || cut
		total := utf8.RuneCountInString(body)
		if in.Offset > total || in.Offset > 0 && in.Offset == total {
			return "", &Error{Status: 400, Msg: fmt.Sprintf("offset: the text has %s characters", thousands(total))}
		}
		c.noteTitle(c.title)
		c.note(what)
		part, end := window(body, in.Offset, limit)
		if in.Format == "markdown" && part != "" {
			// A part that starts inside a code block opens it again.
			if open := openFence(body, in.Offset); open != "" {
				part = open + "\n" + part
			}
		}
		trailer := ""
		switch {
		case in.Offset > 0 || end < total:
			trailer = fmt.Sprintf("Characters %s to %s of %s.", thousands(in.Offset), thousands(end), thousands(total))
			if end < total {
				trailer += fmt.Sprintf(" Read on with offset %d.", end)
			}
		case body == "":
			trailer = "The page shows no text."
		}
		if full && end >= total {
			trailer = strings.TrimSpace(trailer + fmt.Sprintf(" The page has more than BrowserPier renders (%s characters); use find for the rest.", thousands(total)))
		}
		if in.Offset > 0 && part != "" {
			part = "…\n" + part
		}
		return c.pageResult(source, pageURL, title, in.Format, part, trailer, true), nil
	})
}

// window cuts s to at most n characters from offset, at a line's end
// when one is close, and says where it ended.
func window(s string, offset, n int) (string, int) {
	r := []rune(s)
	if offset >= len(r) {
		return "", len(r)
	}
	end := min(len(r), offset+n)
	if end < len(r) {
		for i := end; i > offset+n*4/5; i-- {
			if r[i-1] == '\n' {
				end = i
				break
			}
		}
	}
	return strings.TrimRight(string(r[offset:end]), "\n"), end
}

// openFence is the line that opened the fenced code block offset (in
// characters) falls inside, "" if it isn't in one. Fences are what
// pagetext writes: a run of three or more backticks, after any list
// indent or quote marks.
func openFence(s string, offset int) string {
	r := []rune(s)
	if offset <= 0 || offset > len(r) {
		return ""
	}
	open, fence := "", ""
	for _, l := range strings.Split(string(r[:offset]), "\n") {
		l = strings.TrimLeft(l, " >")
		switch {
		case open == "" && strings.HasPrefix(l, "```"):
			open, fence = l, strings.TrimRight(l, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_+#-")
		case open != "" && l == fence:
			open, fence = "", ""
		}
	}
	return open
}

// contentFrame pairs a rendered iframe node with its unresolved frameRef
// so out-of-process iframe origins can be filled in after contentTree.
type contentFrame struct {
	node  *pagetext.Node
	frame frameRef
}

// readTree takes a DOM snapshot of the active tab and turns what it lays
// out into a pagetext tree, with the page's URL and title. The tab's
// document is checked before and after: a snapshot that straddles a
// navigation is taken again, once. When resolveFrames is true,
// out-of-process iframe origins are resolved via DOM.describeNode and
// Target.getTargets.
func (c *call) readTree(ctx context.Context, resolveFrames bool) (*pagetext.Node, bool, *url.URL, string, string, error) {
	for try := 0; ; try++ {
		_, before, _, err := c.frameTree(ctx, c.tgt)
		if err != nil {
			return nil, false, nil, "", "", err
		}
		d, err := c.readContentDOM(ctx)
		if err != nil {
			return nil, false, nil, "", "", err
		}
		_, after, _, err := c.frameTree(ctx, c.tgt)
		if err != nil {
			return nil, false, nil, "", "", err
		}
		if before != after {
			if try == 0 {
				continue
			}
			return nil, false, nil, "", "", &Error{Status: http.StatusConflict, Msg: "the page kept changing while it was read; try again"}
		}
		// A Cloudflare challenge (PROJ-120) and viewport bounds for
		// prioritizing out-of-process iframe lookups are read in the
		// isolated world; the text doesn't depend on this, so a look
		// that fails leaves the note out, not the page.
		var view [4]float64
		if pi, err := c.info(ctx); err == nil {
			c.noteChallenge(pi.CF)
			view = [4]float64{pi.X, pi.Y, pi.W, pi.H}
		} else if ctx.Err() != nil {
			return nil, false, nil, "", "", err
		}
		doc := d.doc()
		pageURL := d.str(doc.DocumentURL)
		base, err := url.Parse(d.str(doc.BaseURL))
		if err != nil || !base.IsAbs() {
			base, _ = url.Parse(pageURL)
		}
		tree, cut, unresolved, err := contentTree(ctx, d, view)
		if err != nil {
			return nil, false, nil, "", "", err
		}
		if resolveFrames && len(unresolved) > 0 {
			frames := make([]frameRef, len(unresolved))
			for i, u := range unresolved {
				frames[i] = u.frame
			}
			c.resolveFrames(ctx, frames)
			if err := ctx.Err(); err != nil {
				return nil, false, nil, "", "", err
			}
			for i, u := range unresolved {
				if frames[i].origin != "" {
					u.node.Attrs["src"] = pagetext.CutAttr("src", frames[i].origin)
				}
			}
		}
		c.title = d.str(doc.Title)
		return tree, cut, base, pageURL, c.title, nil
	}
}

// readContentDOM takes the DOM snapshot content renders from.
func (c *call) readContentDOM(ctx context.Context) (*dom, error) {
	var s domSnapshot
	if err := c.renderer(ctx, c.t.slow, "DOMSnapshot.captureSnapshot", map[string]any{"computedStyles": contentStyles, "includeDOMRects": true}, &s); err != nil {
		if errors.Is(err, cdp.ErrTooLarge) {
			return nil, &Error{Status: 422, Msg: "page too large to read; use find"}
		}
		return nil, err
	}
	if len(s.Documents) == 0 || len(s.Documents[0].Nodes.BackendNodeID) == 0 {
		return nil, &Error{Status: 502, Msg: "the page has no document yet; try again"}
	}
	if len(s.Documents[0].Nodes.BackendNodeID) > maxContentNodes {
		return nil, &Error{Status: 422, Msg: "page too large to read; use find"}
	}
	return indexDOM(&s), nil
}

// contentAttrs are the attributes pagetext reads.
var contentAttrs = map[string]bool{"href": true, "src": true, "alt": true, "class": true, "id": true, "role": true, "start": true, "colspan": true, "rowspan": true}

// contentBudget is what one page_content read may still spend, the top
// document and the iframes in its process together: text (pagetext's
// TextBudget, boilerplate's MaxText) and DOM nodes (maxContentNodes).
type contentBudget struct {
	text, boiler, nodes int
	truncated           bool
	// seen marks the documents rendered, so none is rendered twice.
	seen map[int]bool
}

// contentTree builds the pagetext tree of the snapshot's top document,
// with each shown iframe whose document is in the page's process
// rendered in its place, by the same rules and against one budget
// (frameDoc). It reports whether something was left out, and the
// out-of-process iframes, whose origins are resolved after.
func contentTree(ctx context.Context, d *dom, view [4]float64) (*pagetext.Node, bool, []contentFrame, error) {
	cb := &contentBudget{text: pagetext.TextBudget, boiler: pagetext.MaxText,
		nodes: maxContentNodes - len(d.doc().Nodes.ParentIndex), seen: map[int]bool{d.di: true}}
	root, unresolved, err := docTree(ctx, d, view, cb)
	return root, cb.truncated, unresolved, err
}

// frameDoc is the document of iframe node i when it is in the page's
// process, not rendered yet, and fits what is left of the node budget;
// nil otherwise (one past the budget counts as left out).
func frameDoc(d *dom, i int, cb *contentBudget) *dom {
	di, ok := d.sub[i]
	if !ok || di <= 0 || di >= len(d.s.Documents) || cb.seen[di] || errorDoc(d.s, di) {
		return nil
	}
	n := len(d.s.Documents[di].Nodes.ParentIndex)
	if n == 0 {
		return nil
	}
	if n > cb.nodes {
		cb.truncated = true
		return nil
	}
	cb.nodes -= n
	cb.seen[di] = true
	return indexDoc(d.s, di)
}

// docTree builds the pagetext tree of one document of the snapshot,
// in the order the page shows it (the snapshot walks the flat tree:
// shadow roots and slots are already in place). Text that isn't laid out
// or is hidden (display:none, visibility:hidden, zero-size) is left out,
// as are images and iframes that aren't shown. An element with no box of
// its own but shown content (display:contents) stays, with its role (a
// heading, a link, a table row), marked display:contents; one with nothing
// shown under it (display:none, and a hidden chain of any length) goes.
// Form fields' values are never copied: pagetext leaves the fields out.
//
// The snapshot's strings are shared among nodes, so each attribute is cut
// to its cap and texts are read against one budget for the page
// (pagetext.TextBudget): the work is linear in the nodes, however many
// share one long string. It stops with ctx's error when ctx ends.
func docTree(ctx context.Context, d *dom, view [4]float64, cb *contentBudget) (*pagetext.Node, []contentFrame, error) {
	doc := d.doc()
	types := doc.Nodes.NodeType
	// Which texts are shown, then, bottom-up (a parent comes before its
	// children in the snapshot), which elements have shown content. Only
	// text that is shown, and not under an element whose content is never
	// page text (a script, a style, a field), spends the budget: hidden
	// text must not push visible text out.
	texts := make([]string, len(types))
	shown := make([]bool, len(types))
	under := make([]bool, len(types))   // under a skipped element
	boiler := make([]bool, len(types))  // under navigation, a form…: its own budget
	inModal := make([]bool, len(types)) // inside an open modal dialog
	inMain := make([]bool, len(types))  // inside a main landmark
	for i, typ := range types {
		if i%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
		}
		p := d.parent(i)
		if p >= 0 && p < len(under) && under[p] {
			under[i] = true
			continue
		}
		inBoiler := p >= 0 && p < len(boiler) && boiler[p]
		inModal[i] = p >= 0 && p < len(inModal) && inModal[p]
		inMain[i] = p >= 0 && p < len(inMain) && inMain[p]
		switch typ {
		case 1:
			_, shown[i] = d.layout[i]
			tag := localName(d.name(i))
			under[i] = pagetext.Skipped(tag)
			role, _ := d.attr(i, "role")
			roleCut := cutBytes(role, 64)
			boiler[i] = inBoiler || pagetext.Boilerplate(tag, roleCut)
			roleLow := strings.ToLower(strings.TrimSpace(roleCut))
			if tag == "dialog" {
				if _, hasOpen := d.attr(i, "open"); hasOpen {
					inModal[i] = true
				}
			}
			if roleLow == "dialog" || roleLow == "alertdialog" {
				if modal, _ := d.attr(i, "aria-modal"); strings.EqualFold(strings.TrimSpace(cutBytes(modal, 16)), "true") {
					inModal[i] = true
				}
			}
			if tag == "main" || roleLow == "main" {
				inMain[i] = true
			}
		case 3:
			if _, ok := d.shown(i); !ok {
				continue // not laid out, hidden or zero-size: read nothing of it
			}
			b := &cb.text
			if inBoiler {
				b = &cb.boiler
			}
			if *b <= 0 {
				// Boilerplate past its budget isn't a cut: the main text
				// never shows it, and Markdown's output is full first.
				cb.truncated = cb.truncated || !inBoiler && !pagetext.Blank(cutBytes(d.str(doc.Nodes.NodeValue[i]), 64))
				continue
			}
			t := cutBytes(d.str(doc.Nodes.NodeValue[i]), min(pagetext.MaxText, *b))
			*b -= max(1, len(t))
			switch {
			case t == "":
			case pagetext.Blank(t) && (p < 0 || !preWhiteSpace(d, p)):
				texts[i], shown[i] = " ", true
			default:
				texts[i], shown[i] = t, true
			}
		}
	}
	keep := make([]bool, len(types))
	for i := len(types) - 1; i >= 0; i-- {
		if shown[i] && (types[i] == 1 || types[i] == 3 && !pagetext.Blank(texts[i])) {
			keep[i] = true
		}
		if keep[i] {
			if p := d.parent(i); p >= 0 && p < len(keep) {
				keep[p] = true
			}
		}
	}
	nodes := make([]*pagetext.Node, len(types))
	root := &pagetext.Node{Tag: "#document"}
	var unresolved []contentFrame
	for i, typ := range types {
		if i%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
		}
		if under[i] && typ != 1 {
			continue
		}
		var n *pagetext.Node
		var unresolvedBackend int64
		var unresolvedTier int
		switch typ {
		case 9: // the document itself
			nodes[i] = root
			continue
		case 1:
			if !keep[i] {
				continue // nothing of it is shown
			}
			tag := localName(d.name(i))
			display := d.display(i)
			if !shown[i] {
				display = "contents" // no box, but shown content
			}
			n = &pagetext.Node{Tag: tag, Display: display, Pre: preWhiteSpace(d, i)}
			if attrs := doc.Nodes.Attributes; i < len(attrs) {
				for k := 0; k+1 < len(attrs[i]); k += 2 {
					if name := strings.ToLower(d.str(attrs[i][k])); contentAttrs[name] {
						if n.Attrs == nil {
							n.Attrs = map[string]string{}
						}
						n.Attrs[name] = pagetext.CutAttr(name, d.str(attrs[i][k+1]))
					}
				}
			}
			switch tag {
			case "img", "iframe":
				box, ok := d.shown(i)
				if !ok {
					n = nil
					break
				}
				if tag != "iframe" {
					break
				}
				if kid := frameDoc(d, i, cb); kid != nil {
					// In the page's process: its document, in its place.
					sub, more, err := docTree(ctx, kid, [4]float64{}, cb)
					if err != nil {
						return nil, nil, err
					}
					unresolved = append(unresolved, more...)
					n = &pagetext.Node{Tag: "div", Display: "block", Kids: sub.Kids}
				} else {
					origin := docFrameOrigin(d, i)
					if origin == "" {
						origin = "unknown origin"
						if i < len(doc.Nodes.BackendNodeID) && doc.Nodes.BackendNodeID[i] != 0 {
							unresolvedBackend = doc.Nodes.BackendNodeID[i]
							unresolvedTier = contentFrameTier(inModal[i], inMain[i], box, view)
						}
					}
					n.Attrs = map[string]string{"src": pagetext.CutAttr("src", origin)}
				}
			}
		case 3:
			if !shown[i] {
				continue
			}
			n = &pagetext.Node{Text: texts[i], Pre: texts[i] != " " && d.parent(i) >= 0 && preWhiteSpace(d, d.parent(i))}
		}
		if n == nil {
			continue
		}
		parent := parentOf(nodes, d.parent(i), root)
		if parent == nil {
			continue // under something left out
		}
		nodes[i] = n
		parent.Kids = append(parent.Kids, n)
		if unresolvedBackend != 0 {
			unresolved = append(unresolved, contentFrame{node: n, frame: frameRef{backend: unresolvedBackend, tier: unresolvedTier}})
		}
	}
	return root, unresolved, nil
}

func contentFrameTier(modal, main bool, box, view [4]float64) int {
	switch {
	case modal:
		return tierModal
	case view[2] > 0 && view[3] > 0 && intersects(box, view):
		return tierViewport
	case main:
		return tierMain
	}
	return tierRest
}

// localName is an element's lower-case name without an XHTML prefix
// (h:input is input).
func localName(name string) string {
	tag := strings.ToLower(name)
	if k := strings.LastIndexByte(tag, ':'); k >= 0 {
		tag = tag[k+1:]
	}
	return tag
}

// parentOf is the tree node that snapshot node p's children go under:
// root for none, nil when p was left out.
func parentOf(nodes []*pagetext.Node, p int, root *pagetext.Node) *pagetext.Node {
	if p < 0 || p >= len(nodes) {
		return root
	}
	return nodes[p]
}

// preWhiteSpace reports whether node i's white-space keeps line breaks.
func preWhiteSpace(d *dom, i int) bool {
	li, ok := d.layout[i]
	if !ok {
		return false
	}
	st := d.doc().Layout.Styles
	if li >= len(st) || len(st[li]) < 3 {
		return false
	}
	switch d.str(st[li][2]) {
	case "pre", "pre-wrap", "pre-line", "break-spaces":
		return true
	}
	return false
}

// PDFIn is the input of the pdf format.
type PDFIn struct {
	Landscape  bool
	Background bool
	// Pages is a page range like "1-5, 8", empty for all.
	Pages string
}

// pageRangeError matches Chromium's refusals of a page range ("Page range
// syntax error", "Page range exceeds page count").
var pageRangeError = regexp.MustCompile(`(?i)page range`)

var pageRanges = regexp.MustCompile(`^\s*\d{1,5}(\s*-\s*\d{0,5})?(\s*,\s*\d{1,5}(\s*-\s*\d{0,5})?)*\s*$`)

// PDF prints the active tab to PDF, as Chromium's print does: the page
// sees it print (beforeprint, afterprint, print media), as when a person
// presses ctrl+P; see images/chromium/ANTI-BOT.md.
func (t *Tools) PDF(ctx context.Context, s sessions.Session, who Caller, in PDFIn) ([]byte, error) {
	switch {
	case len(in.Pages) > 100 || in.Pages != "" && !pageRanges.MatchString(in.Pages):
		return nil, &Error{Status: 400, Msg: `pages: a range like "1-5, 8"`}
	case s.Mode != profiles.ModeAPI:
		return nil, errContentVisual
	}
	return runWith(ctx, t, s, who, contentAllowList, func(c *call) ([]byte, error) {
		// A PDF is held in memory as a whole (its base64, then its bytes):
		// it takes a read slot like a whole-page read.
		release, err := c.readSlot(c.lease.Ctx)
		if err != nil {
			return nil, err
		}
		defer release()
		params := map[string]any{"landscape": in.Landscape, "printBackground": in.Background}
		if p := strings.TrimSpace(in.Pages); p != "" {
			params["pageRanges"] = strings.Join(strings.Fields(p), "")
		}
		var r struct {
			Data string `json:"data"`
		}
		err = c.renderer(c.lease.Ctx, pdfTimeout, "Page.printToPDF", params, &r)
		var ce *cdp.Error
		switch {
		case errors.Is(err, cdp.ErrTooLarge):
			return nil, &Error{Status: 422, Msg: fmt.Sprintf("the PDF is larger than %d MiB; ask for fewer pages", MaxPDF>>20)}
		case errors.As(err, &ce) && in.Pages != "" && pageRangeError.MatchString(ce.Message):
			return nil, &Error{Status: 400, Msg: "pages: the page has no such page range"}
		case errors.As(err, &ce) && strings.Contains(ce.Message, "navigated or closed"):
			return nil, &Error{Status: http.StatusConflict, Msg: "the page changed while it was printed; try again"}
		case err != nil:
			return nil, err
		}
		if base64.StdEncoding.DecodedLen(len(r.Data)) > MaxPDF+3 {
			return nil, &Error{Status: 422, Msg: fmt.Sprintf("the PDF is larger than %d MiB; ask for fewer pages", MaxPDF>>20)}
		}
		pdf, err := base64.StdEncoding.DecodeString(r.Data)
		if err != nil || !strings.HasPrefix(string(pdf), "%PDF-") {
			return nil, &Error{Status: http.StatusBadGateway, Msg: "the browser didn't print a PDF"}
		}
		if len(pdf) > MaxPDF {
			return nil, &Error{Status: 422, Msg: fmt.Sprintf("the PDF is larger than %d MiB; ask for fewer pages", MaxPDF>>20)}
		}
		c.note(fmt.Sprintf("Printed the page to PDF (%s kB)", thousands((len(pdf)+1023)/1024)))
		return pdf, nil
	})
}
