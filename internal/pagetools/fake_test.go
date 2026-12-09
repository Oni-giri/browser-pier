package pagetools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
	"github.com/Oni-giri/browser-pier/internal/db"
	"github.com/Oni-giri/browser-pier/internal/motion"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
	"github.com/Oni-giri/browser-pier/internal/sessions/sessionstest"
)

// fnode is a node of a fake page: an element, a text or the document.
type fnode struct {
	tag     string // "#text", "#document", or an element's tag
	text    string // a text node's text
	attrs   []string
	role    string // AX role; "" for none (transparent in the AX tree)
	name    string // AX name
	ignored bool
	props   map[string]string
	box     *[4]float64 // nil: not laid out
	display string
	visib   string
	// pointer and zIndex are the computed pointer-events and z-index
	// ("" for auto); paint is the node's paint order.
	pointer string
	zIndex  string
	paint   int
	// cursor is the node's own cursor ("" inherits its parent's, as the
	// computed style does; auto at the top).
	cursor string
	// position is the computed position ("" for static).
	position string
	value    *string // the DOM snapshot's inputValue
	kids     []*fnode
	backend  int64
	parent   *fnode

	// An iframe's document: docURL if it is in the page's process,
	// remoteURL if out of it (a target of its own, as from another site).
	// frameDoc is an in-process iframe's whole document (docURL its URL),
	// frameLoader its document's loader ID (set by number if empty); a
	// frame document's owner is its iframe. inset is an iframe's border
	// and padding: where its frame's viewport starts in its box.
	docURL, remoteURL string
	frameDoc          *fnode
	frameLoader       string
	owner             *fnode
	inset             float64
}

func box(x, y, w, h float64) *[4]float64 { return &[4]float64{x, y, w, h} }

func el(tag, role, name string, b *[4]float64, kids ...*fnode) *fnode {
	return &fnode{tag: tag, role: role, name: name, box: b, display: "block", visib: "visible", kids: kids}
}

func txt(s string, b *[4]float64) *fnode {
	return &fnode{tag: "#text", text: s, role: "StaticText", name: s, box: b, display: "inline", visib: "visible"}
}

func (n *fnode) with(f func(*fnode)) *fnode { f(n); return n }

func (n *fnode) attr(k, v string) *fnode { n.attrs = append(n.attrs, k, v); return n }

// fhist is one entry in a fake tab's navigation history. Entries with the
// same doc belong to the same document (e.g. fragment-only navigations).
type fhist struct {
	url string
	doc int
}

// ftab is a tab of the fake browser.
type ftab struct {
	id, url, title, opener string
	loader                 string
	doc                    *fnode
	docID                  int
	history                []fhist
	at                     int
	// stuck tabs answer nothing the renderer handles, as with an alert open.
	stuck bool
	// readyAfter is how many more readyState reads say "loading".
	readyAfter int
	scroll     [2]float64
	// hopIn is how many more frame-tree reads before the document moves
	// on by script (fakeBrowser.scripted); unreachable is the address
	// that failed, when the document is the browser's error page.
	hopIn       int
	unreachable string
}

// fakeBrowser is a browser with a few tabs whose pages are fnode trees.
type fakeBrowser struct {
	t *testing.T
	*cdptest.Browser

	mu      sync.Mutex
	tabs    []*ftab
	front   string
	nextID  int
	worlds  map[int64]string // execution context → tab
	nextCtx int64
	// pages makes the document a navigation lands on, by URL; redirects
	// sends a navigation to one URL on to another.
	pages     func(url string) *fnode
	redirects map[string]string
	// scripted is where a page at url sends itself by script once loaded
	// ("" for nowhere), hopReads frame-tree reads after it loads; fails
	// is the browser error of a URL that can't be loaded.
	scripted func(url string) string
	hopReads int
	fails    map[string]string
	// eval answers isolated-world scripts the fake doesn't know.
	eval func(tab *ftab, expr string) (any, error)
	// extract answers extract's page function, given its arguments.
	extract func(tab *ftab, args []any) (any, error)
	// challenge is what jsPageInfo reports of a Cloudflare challenge
	// widget on a page, by URL (PROJ-120); none: null.
	challenge map[string]map[string]any
	// intercept, if set, answers any method on a tab before the fake does
	// (an injected refusal, say), when it says it handled it.
	intercept func(tab *ftab, m cdptest.Message) (res any, handled bool, err error)
	// browserIntercept, if set, answers browser-level methods (SessionID == "")
	// before the fake does, when it says it handled it.
	browserIntercept func(m cdptest.Message) (res any, handled bool, err error)
	// call answers methods the fake doesn't know (phase 2's DOM and Input).
	call func(tab *ftab, m cdptest.Message) (res any, handled bool, err error)
	// maxNodes makes the DOM snapshot claim this many nodes, if set.
	bigDOM int
	// behave is what elements do when acted on; removed are detached
	// nodes the page still holds; inputs is each tab's focus and events.
	behave  map[*fnode]*behaviour
	removed map[*fnode]bool
	inputs  map[*ftab]*fakeInput
	// onInput is called (with the fake locked) on each input event.
	onInput func(typ string)
	// onFunction is called (with the fake locked) each time one of act's
	// isolated-world scripts runs on an element, by its marker, before it
	// answers: a test changes the page at an exact point with it.
	onFunction func(marker string)
	// reuseIDs makes navigations start context numbers again, as a new
	// renderer does; mainRuns counts code that ran in a page's own world.
	reuseIDs bool
	mainRuns int
	// blocked is what the forwarder's /proxy/stats says it refused for
	// the ad and tracker list; nil: it answers 404. statsReads counts
	// the reads.
	blocked    *int64
	statsReads int
}

// serveControl answers the control socket's paths other than CDP's:
// the forwarder's stats, and the lift that ends a person's control, which
// the orchestrator waits for (sessionstest answers it only for a mux with
// no catch-all, which this is).
func (fb *fakeBrowser) serveControl(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/input/release":
		sessionstest.AnswerLift(w, r)
		return
	case r.Method != http.MethodGet || r.URL.Path != "/proxy/stats":
		http.NotFound(w, r)
		return
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.statsReads++
	if fb.blocked == nil {
		http.NotFound(w, r)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]int64{"bytes_sent": 0, "blocked": *fb.blocked, "block_list": 3})
}

func newFakeBrowser(t *testing.T) *fakeBrowser {
	fb := &fakeBrowser{t: t, worlds: map[int64]string{}, nextCtx: 100, behave: map[*fnode]*behaviour{}, removed: map[*fnode]bool{}}
	fb.Browser = cdptest.New(fb.handle)
	fb.pages = func(string) *fnode { return el("#document", "RootWebArea", "", box(0, 0, 1280, 800)) }
	return fb
}

// addTab opens a tab on doc; it is in front if front.
func (fb *fakeBrowser) addTab(url string, doc *fnode, front bool) *ftab {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.nextID++
	tb := &ftab{id: fmt.Sprintf("T%d", fb.nextID), url: url, title: "Page " + url, doc: doc, docID: 1, history: []fhist{{url: url, doc: 1}}}
	tb.loader = fmt.Sprintf("L%d-%d", fb.nextID, time.Now().UnixNano())
	number(doc)
	fb.tabs = append(fb.tabs, tb)
	if front || fb.front == "" {
		fb.front = tb.id
	}
	return tb
}

// number gives a tree's nodes backend IDs (once: new nodes get IDs past
// every one already given) and parents, and its in-process frames their
// documents' owners and loaders.
func number(doc *fnode) {
	next := int64(1)
	var top func(n *fnode)
	top = func(n *fnode) {
		next = max(next, n.backend+1)
		for _, k := range n.kids {
			top(k)
		}
		if n.frameDoc != nil {
			top(n.frameDoc)
		}
	}
	top(doc)
	var walk func(n, p *fnode)
	walk = func(n, p *fnode) {
		n.parent = p
		if n.backend == 0 {
			n.backend = next
			next++
		}
		for _, k := range n.kids {
			walk(k, n)
		}
		if n.frameDoc != nil {
			walk(n.frameDoc, nil) // a document of its own
			n.frameDoc.owner = n
			if n.frameLoader == "" {
				n.frameLoader = fmt.Sprintf("FL-%d", n.backend)
			}
		}
	}
	walk(doc, nil)
}

// fakeFrames is Page.getFrameTree's child frames of document doc: its
// in-process iframes' documents, nested ones under theirs.
func fakeFrames(doc *fnode) []any {
	var out []any
	var walk func(n *fnode)
	walk = func(n *fnode) {
		if n.frameDoc != nil {
			out = append(out, map[string]any{"frame": map[string]any{"id": frameID(n), "loaderId": n.frameLoader, "url": n.docURL},
				"childFrames": fakeFrames(n.frameDoc)})
			return
		}
		for _, k := range n.kids {
			walk(k)
		}
	}
	walk(doc)
	return out
}

// frameOwner is the in-process iframe whose frame ID is id, nil if none.
func frameOwner(doc *fnode, id string) *fnode {
	var found *fnode
	var walk func(n *fnode)
	walk = func(n *fnode) {
		if found != nil {
			return
		}
		if n.frameDoc != nil && frameID(n) == id {
			found = n
			return
		}
		for _, k := range n.kids {
			walk(k)
		}
		if n.frameDoc != nil {
			walk(n.frameDoc)
		}
	}
	walk(doc)
	return found
}

func (fb *fakeBrowser) tab(id string) *ftab {
	for _, tb := range fb.tabs {
		if tb.id == id {
			return tb
		}
	}
	return nil
}

func (fb *fakeBrowser) bySession(sid string) *ftab {
	return fb.tab(strings.TrimPrefix(sid, "S-"))
}

// rendererMethods are answered by the page's renderer: a stuck tab
// answers none of them.
func rendererMethod(m string) bool {
	switch m {
	case "Page.getNavigationHistory", "Target.getTargets", "Target.attachToTarget", "Target.detachFromTarget",
		"Target.activateTarget", "Target.createTarget", "Target.closeTarget":
		return false
	}
	return true
}

func (fb *fakeBrowser) handle(m cdptest.Message) (any, error) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	var p map[string]any
	_ = json.Unmarshal(m.Params, &p)
	tb := fb.bySession(m.SessionID)
	if tb != nil && tb.stuck && rendererMethod(m.Method) {
		return nil, cdptest.NoReply
	}
	if fb.intercept != nil && tb != nil {
		if res, ok, err := fb.intercept(tb, m); ok {
			return res, err
		}
	}
	if fb.browserIntercept != nil && tb == nil {
		if res, ok, err := fb.browserIntercept(m); ok {
			return res, err
		}
	}
	switch m.Method {
	case "Target.getTargets":
		var infos []map[string]any
		for _, t := range fb.tabs {
			infos = append(infos, map[string]any{"targetId": t.id, "type": "page", "url": t.url, "title": t.title, "openerId": t.opener})
		}
		infos = append(infos, map[string]any{"targetId": "W1", "type": "service_worker", "url": "https://x/sw.js"})
		for _, t := range fb.tabs {
			var walk func(n *fnode)
			walk = func(n *fnode) {
				if n.remoteURL != "" {
					infos = append(infos, map[string]any{"targetId": frameID(n), "type": "iframe", "url": n.remoteURL})
				}
				for _, k := range n.kids {
					walk(k)
				}
				if n.frameDoc != nil {
					walk(n.frameDoc)
				}
			}
			if t.doc != nil {
				walk(t.doc)
			}
		}
		return map[string]any{"targetInfos": infos}, nil
	case "Target.attachToTarget":
		id, _ := p["targetId"].(string)
		if fb.tab(id) == nil {
			return nil, cdptest.Error{Message: "No target with given id found"}
		}
		return map[string]any{"sessionId": "S-" + id}, nil
	case "Target.detachFromTarget":
		return nil, nil
	case "Target.activateTarget":
		id, _ := p["targetId"].(string)
		if fb.tab(id) == nil {
			return nil, cdptest.Error{Message: "No target with given id found"}
		}
		fb.front = id
		return nil, nil
	case "Target.createTarget":
		url, _ := p["url"].(string)
		fb.mu.Unlock()
		t := fb.addTab(url, fb.pages(url), true)
		fb.mu.Lock()
		return map[string]any{"targetId": t.id}, nil
	case "Target.closeTarget":
		id, _ := p["targetId"].(string)
		for i, t := range fb.tabs {
			if t.id == id {
				fb.tabs = append(fb.tabs[:i], fb.tabs[i+1:]...)
				if fb.front == id {
					fb.front = ""
				}
				return map[string]any{"success": true}, nil
			}
		}
		return nil, cdptest.Error{Message: "No target with given id found"}
	}
	if tb == nil {
		return nil, cdptest.Error{Message: "no session " + m.SessionID}
	}
	switch m.Method {
	case "Page.getFrameTree":
		if tb.hopIn > 0 {
			if tb.hopIn--; tb.hopIn == 0 && fb.scripted != nil {
				// location.replace: the entry is replaced.
				fb.go_(tb, fb.scripted(tb.url))
				tb.history[tb.at] = fhist{url: tb.url, doc: tb.docID}
			}
		}
		frame := map[string]any{"id": "F-" + tb.id, "loaderId": tb.loader, "url": strings.SplitN(tb.url, "#", 2)[0]}
		if tb.unreachable != "" {
			frame["unreachableUrl"] = tb.unreachable
		}
		tree := map[string]any{"frame": frame}
		if kids := fakeFrames(tb.doc); len(kids) > 0 {
			tree["childFrames"] = kids
		}
		return map[string]any{"frameTree": tree}, nil
	case "Page.createIsolatedWorld":
		// A world in an iframe's document is named by its frame and
		// loader too: "<tab>/<loader>/<frame>@<frame loader>".
		world := tb.id + "/" + tb.loader
		if id, _ := p["frameId"].(string); id != "F-"+tb.id {
			o := frameOwner(tb.doc, id)
			if o == nil {
				return nil, cdptest.Error{Message: "No frame for given id found"}
			}
			world += "/" + id + "@" + o.frameLoader
		}
		fb.nextCtx++
		for strings.HasSuffix(fb.worlds[fb.nextCtx], "/main") && strings.HasPrefix(fb.worlds[fb.nextCtx], tb.id+"/"+tb.loader) {
			fb.nextCtx++ // taken by a main world of this document
		}
		fb.worlds[fb.nextCtx] = world
		return map[string]any{"executionContextId": fb.nextCtx}, nil
	case "Runtime.evaluate":
		// Only the bootstrap reaches the browser: globalThis, as a handle.
		ctx := int64(p["contextId"].(float64))
		w, ok := fb.worlds[ctx]
		if !ok {
			return nil, cdptest.Error{Message: "Cannot find context with specified id"}
		}
		if strings.HasSuffix(w, "/main") && p["expression"] != "this" {
			fb.mainRuns++
		}
		return map[string]any{"result": map[string]any{"type": "object", "objectId": fmt.Sprintf("g/%d/%s", ctx, w)}}, nil
	case "DOMSnapshot.captureSnapshot":
		return fb.snapshot(tb, p), nil
	case "Accessibility.getFullAXTree":
		if id, ok := p["frameId"].(string); ok && id != "F-"+tb.id {
			o := frameOwner(tb.doc, id)
			if o == nil {
				return nil, cdptest.Error{Message: "Frame with the given frameId is not found."}
			}
			return map[string]any{"nodes": axTree(o.frameDoc)}, nil
		}
		return map[string]any{"nodes": axTree(tb.doc)}, nil
	case "Page.navigate":
		url, _ := p["url"].(string)
		if doc, frag, ok := strings.Cut(url, "#"); ok && frag != "" && doc == strings.SplitN(tb.url, "#", 2)[0] {
			// Same document: no loader.
			tb.url = url
			tb.history = append(tb.history[:tb.at+1], fhist{url: url, doc: tb.docID})
			tb.at = len(tb.history) - 1
			return map[string]any{"frameId": "F-" + tb.id}, nil
		}
		fb.go_(tb, url)
		tb.history = append(tb.history[:tb.at+1], fhist{url: url, doc: tb.docID})
		tb.at = len(tb.history) - 1
		if tb.unreachable != "" {
			return map[string]any{"frameId": "F-" + tb.id, "loaderId": tb.loader, "errorText": fb.fails[tb.unreachable]}, nil
		}
		return map[string]any{"frameId": "F-" + tb.id, "loaderId": tb.loader}, nil
	case "Page.reload":
		fb.go_(tb, tb.url)
		tb.history[tb.at].doc = tb.docID
		return nil, nil
	case "Page.getNavigationHistory":
		var entries []map[string]any
		for i, h := range tb.history {
			entries = append(entries, map[string]any{"id": i + 1, "url": h.url})
		}
		return map[string]any{"currentIndex": tb.at, "entries": entries}, nil
	case "Page.navigateToHistoryEntry":
		i := int(p["entryId"].(float64)) - 1
		prevDoc := tb.history[tb.at].doc
		tb.at = i
		if tb.history[i].doc == prevDoc {
			// Same-document history traversal (e.g. fragment change): no new loader.
			tb.url = tb.history[i].url
			return nil, nil
		}
		fb.go_(tb, tb.history[i].url)
		tb.history[i].doc = tb.docID
		return nil, nil
	}
	if fb.call != nil {
		if res, ok, err := fb.call(tb, m); ok {
			return res, err
		}
	}
	if m.Method == "Runtime.callFunctionOn" && strings.HasPrefix(p["objectId"].(string), "g/") {
		res, err := fb.onGlobal(tb, p)
		return res, err
	}
	if res, ok, err := fb.dom(tb, m, p); ok {
		return res, err
	}
	return nil, cdptest.Error{Message: "fake: no " + m.Method}
}

// go_ loads url in tb: a new document.
func (fb *fakeBrowser) go_(tb *ftab, url string) {
	if to, ok := fb.redirects[url]; ok {
		url = to
	}
	tb.url = url
	tb.title = "Page " + url
	tb.docID++
	tb.loader = fmt.Sprintf("L-%d", time.Now().UnixNano())
	tb.hopIn, tb.unreachable = 0, ""
	if _, ok := fb.fails[url]; ok {
		tb.url, tb.title, tb.unreachable = "chrome-error://chromewebdata/", "", url
	} else if fb.scripted != nil && fb.scripted(url) != "" {
		tb.hopIn = max(fb.hopReads, 1)
	}
	tb.doc = fb.pages(url)
	number(tb.doc)
	if fb.reuseIDs {
		// A new renderer: its context numbers start again, and the first
		// ones are the main worlds of the new document's frames, where
		// the old isolated world's number now points.
		fb.nextCtx = 100
		for range 8 {
			fb.nextCtx++
			fb.worlds[fb.nextCtx] = tb.id + "/" + tb.loader + "/main"
		}
		fb.nextCtx = 100
	}
}

// onGlobal runs a function called on a world's globalThis handle
// ("g/<context>/<tab>/<loader>[/main]"): the handle dies with its document.
func (fb *fakeBrowser) onGlobal(tb *ftab, p map[string]any) (any, error) {
	id := p["objectId"].(string)
	parts := strings.SplitN(id, "/", 3)
	if len(parts) != 3 || !strings.HasPrefix(parts[2], tb.id+"/"+tb.loader) || !fb.worldLive(tb, parts[2]) {
		return nil, cdptest.Error{Message: "Could not find object with given id"}
	}
	if strings.HasSuffix(parts[2], "/main") {
		fb.mainRuns++
	}
	fn := p["functionDeclaration"].(string)
	if strings.Contains(fn, "/*bp:extract*/") && fb.extract != nil {
		var args []any
		raw, _ := p["arguments"].([]any)
		for _, a := range raw {
			args = append(args, a.(map[string]any)["value"])
		}
		v, err := fb.extract(tb, args)
		if err != nil {
			return nil, err
		}
		return map[string]any{"result": map[string]any{"type": "object", "value": v}}, nil
	}
	expr := strings.TrimSuffix(strings.TrimPrefix(fn, "function() { return (\n"), "\n); }")
	if expr == "globalThis" {
		// A handle on the world's global, as EvalObject gets it.
		return map[string]any{"result": map[string]any{"type": "object", "objectId": id}}, nil
	}
	v, err := fb.evaluate(tb, expr)
	if err != nil {
		return nil, err
	}
	return map[string]any{"result": map[string]any{"type": "object", "value": v}}, nil
}

// worldLive says whether world (as Page.createIsolatedWorld named it)
// is in a document tb still shows: an iframe's world dies when its frame
// navigates or goes.
func (fb *fakeBrowser) worldLive(tb *ftab, world string) bool {
	rest, ok := strings.CutPrefix(world, tb.id+"/"+tb.loader)
	if !ok {
		return false
	}
	id, loader, framed := strings.Cut(strings.TrimPrefix(rest, "/"), "@")
	if !framed {
		return true
	}
	o := frameOwner(tb.doc, id)
	return o != nil && o.frameLoader == strings.TrimSuffix(loader, "/main")
}

func (fb *fakeBrowser) evaluate(tb *ftab, expr string) (any, error) {
	switch {
	case strings.Contains(expr, "/*bp:info*/"):
		ready := "complete"
		if tb.readyAfter > 0 {
			tb.readyAfter--
			ready = "loading"
		}
		vis := "hidden"
		if fb.front == tb.id {
			vis = "visible"
		}
		return map[string]any{"url": tb.url, "title": tb.title, "ready": ready, "visibility": vis, "w": 1280, "h": 800, "x": tb.scroll[0], "y": tb.scroll[1], "cf": fb.challenge[tb.url]}, nil
	case strings.Contains(expr, "/*bp:visibility*/"):
		if fb.front == tb.id {
			return "visible", nil
		}
		return "hidden", nil
	case strings.Contains(expr, "/*bp:href*/"):
		return tb.url, nil
	case strings.Contains(expr, "/*bp:hastext*/"):
		var want string
		_ = json.Unmarshal([]byte(expr[strings.LastIndex(expr, "(")+1:len(expr)-1]), &want)
		return strings.Contains(strings.ToLower(pageText(tb.doc)), strings.ToLower(want)), nil
	}
	if fb.eval != nil {
		return fb.eval(tb, expr)
	}
	return nil, cdptest.Error{Message: "fake: unknown script " + expr}
}

// pageText is a document's laid-out text.
func pageText(n *fnode) string {
	if n.box == nil || n.ignored {
		return ""
	}
	s := n.text
	for _, k := range n.kids {
		s += " " + pageText(k)
	}
	return s
}

// snapshot is DOMSnapshot.captureSnapshot of tb's document, then the
// documents of its in-process iframes.
func (fb *fakeBrowser) snapshot(tb *ftab, p map[string]any) any {
	names, _ := p["computedStyles"].([]any)
	var strs []string
	idx := map[string]int{}
	s := func(v string) int {
		if i, ok := idx[v]; ok {
			return i
		}
		idx[v] = len(strs)
		strs = append(strs, v)
		return idx[v]
	}
	var docs []any
	// build adds a document (root, with its URL and title) and, as it
	// meets them, its iframes' documents; it returns its index.
	var build func(root *fnode, url, title, fid string, scroll [2]float64, top bool) int
	build = func(root *fnode, url, title, fid string, scroll [2]float64, top bool) int {
		at := len(docs)
		docs = append(docs, nil)
		var parent, typ, name, value []int
		var back []int64
		var attrs [][]int
		inputIdx, inputVal := []int{}, []int{}
		subIdx, subVal := []int{}, []int{}
		var lnode []int
		var styles [][]int
		var bounds [][4]float64
		var paints []int
		var walk func(n *fnode, p int, cursor string)
		walk = func(n *fnode, p int, cursor string) {
			if n.cursor != "" {
				cursor = n.cursor
			}
			i := len(parent)
			parent = append(parent, p)
			switch n.tag {
			case "#document":
				typ = append(typ, 9)
				name = append(name, s("#document"))
				value = append(value, -1)
			case "#text":
				typ = append(typ, 3)
				name = append(name, s("#text"))
				value = append(value, s(n.text))
			case "#shadow-root":
				// Laid out by its host (give it no box): innerText, and so
				// pageText, doesn't see what is in it.
				typ = append(typ, 11)
				name = append(name, s("#document-fragment"))
				value = append(value, -1)
			default:
				typ = append(typ, 1)
				name = append(name, s(strings.ToUpper(n.tag)))
				value = append(value, -1)
			}
			back = append(back, n.backend)
			var a []int
			for _, v := range n.attrs {
				a = append(a, s(v))
			}
			attrs = append(attrs, a)
			if n.value != nil {
				inputIdx = append(inputIdx, i)
				inputVal = append(inputVal, s(*n.value))
			}
			switch {
			case n.frameDoc != nil:
				// An in-process iframe's whole document.
				subIdx = append(subIdx, i)
				subVal = append(subVal, build(n.frameDoc, n.docURL, "", frameID(n), [2]float64{}, false))
			case n.docURL != "":
				// Only its URL.
				subIdx = append(subIdx, i)
				subVal = append(subVal, len(docs))
				docs = append(docs, map[string]any{"documentURL": s(n.docURL)})
			}
			if n.box != nil {
				lnode = append(lnode, i)
				// The styles asked for, in order, up to the first the fake
				// doesn't know.
				var st []int
			styles:
				for _, name := range names {
					v := map[string]string{"display": n.display, "visibility": n.visib, "pointer-events": n.pointer, "z-index": n.zIndex, "cursor": cursor, "position": cmp.Or(n.position, "static")}
					val, ok := v[name.(string)]
					switch {
					case !ok:
						break styles
					case val == "":
						val = "auto"
					}
					st = append(st, s(val))
				}
				styles = append(styles, st)
				bounds = append(bounds, *n.box)
				paints = append(paints, n.paint)
			}
			for _, k := range n.kids {
				walk(k, i, cursor)
			}
		}
		walk(root, -1, "auto")
		layout := map[string]any{"nodeIndex": lnode, "styles": styles, "bounds": bounds}
		if inc, _ := p["includePaintOrder"].(bool); inc {
			layout["paintOrders"] = paints
		}
		if top && fb.bigDOM > 0 {
			for len(back) < fb.bigDOM {
				back = append(back, 0)
			}
		}
		docs[at] = map[string]any{
			"documentURL": s(url), "title": s(title), "frameId": s(fid),
			"nodes": map[string]any{"parentIndex": parent, "nodeType": typ, "nodeName": name, "nodeValue": value,
				"backendNodeId": back, "attributes": attrs,
				"inputValue":           map[string]any{"index": inputIdx, "value": inputVal},
				"contentDocumentIndex": map[string]any{"index": subIdx, "value": subVal}},
			"layout":        layout,
			"scrollOffsetX": scroll[0], "scrollOffsetY": scroll[1],
		}
		return at
	}
	build(tb.doc, tb.url, tb.title, "F-"+tb.id, tb.scroll, true)
	return map[string]any{
		"documents": docs,
		"strings":   strs,
	}
}

// axTree is Accessibility.getFullAXTree of a document: one AX node per
// fnode with a role, nodes without one being transparent.
func axTree(doc *fnode) []map[string]any {
	var out []map[string]any
	var walk func(n *fnode, parent string) []string
	walk = func(n *fnode, parent string) []string {
		if n.role == "" {
			var ids []string
			for _, k := range n.kids {
				ids = append(ids, walk(k, parent)...)
			}
			return ids
		}
		id := fmt.Sprint(n.backend)
		node := map[string]any{"nodeId": id, "ignored": n.ignored, "role": map[string]any{"type": "role", "value": n.role},
			"name": map[string]any{"type": "computedString", "value": n.name}, "backendDOMNodeId": n.backend}
		if parent != "" {
			node["parentId"] = parent
		}
		var props []map[string]any
		for k, v := range n.props {
			props = append(props, map[string]any{"name": k, "value": map[string]any{"type": "string", "value": v}})
		}
		node["properties"] = props
		out = append(out, node)
		var kids []string
		for _, k := range n.kids {
			kids = append(kids, walk(k, id)...)
		}
		node["childIds"] = kids
		return []string{id}
	}
	walk(doc, "")
	return out
}

// fixture is a running API-mode session whose browser is a fakeBrowser.
type fixture struct {
	t     *testing.T
	m     *sessions.Manager
	tools *Tools
	fb    *fakeBrowser
	sess  sessions.Session
	who   Caller
	// pauses are act's human-pace pauses, which the fixture skips.
	pauseMu sync.Mutex
	pauses  []time.Duration
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir, err := os.MkdirTemp("", "bp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	d, err := db.Open(context.Background(), filepath.Join(dir, "browserpier.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	fb := newFakeBrowser(t)
	rt := sessionstest.New(dir)
	rt.Control = fb.Handler(http.HandlerFunc(fb.serveControl))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	m, err := sessions.NewManager(d, rt, sessions.Layout{DataDir: dir, HostDataDir: dir, UID: os.Getuid(), GID: os.Getgid()}, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	for _, name := range []string{"web", "shot"} {
		p := profiles.New(name)
		p.DefaultMode = profiles.ModeAPI
		if name == "shot" {
			p.DefaultMode = profiles.ModeVisual
		}
		if _, err := m.Profiles().Create(context.Background(), p); err != nil {
			t.Fatal(err)
		}
	}
	s, _, err := m.Start(context.Background(), "web", "")
	if err != nil {
		t.Fatal(err)
	}
	tools := New(m, log)
	tools.quick, tools.slow, tools.poll, tools.settle = 1500*time.Millisecond, 1500*time.Millisecond, 10*time.Millisecond, 0
	tools.coverWait, tools.coverPoll = 30*time.Millisecond, 10*time.Millisecond
	tools.chainQuiet, tools.chainPoll, tools.chainCap = 20*time.Millisecond, 5*time.Millisecond, time.Second
	f := &fixture{t: t, m: m, tools: tools, fb: fb, sess: s, who: Caller{TokenID: "tok", Agent: "claude"}}
	// Human pace with a fixed seed, its pauses noted and skipped.
	tools.newMotion = func() *motion.Motion { return motion.New(1) }
	tools.pause = func(ctx context.Context, d time.Duration) error {
		f.pauseMu.Lock()
		f.pauses = append(f.pauses, d)
		f.pauseMu.Unlock()
		return ctx.Err()
	}
	return f
}

// session is the current state of the fixture's session.
func (f *fixture) session() sessions.Session {
	s, err := f.m.Get(context.Background(), f.sess.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

// closedAfter checks the tools left no connection open.
func (f *fixture) closedAfter() {
	f.t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for f.fb.Open() > 0 {
		if time.Now().After(deadline) {
			f.t.Fatalf("%d CDP connections still open after the call", f.fb.Open())
		}
		time.Sleep(5 * time.Millisecond)
	}
}
