package pagetools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Oni-giri/browser-pier/internal/cdp"
	"github.com/Oni-giri/browser-pier/internal/fence"
)

// maxDOMNodes is the size cap set by the spike (images/chromium/ANTI-BOT.md):
// a page whose DOM snapshot holds more nodes is too large for the
// accessibility tree, which grows about four times as big and much
// slower. snapshot refuses it; find reads the DOM snapshot's text alone.
const maxDOMNodes = 60000

// Tiers, in the order the snapshot's budget is spent.
const (
	tierModal   = iota // inside an open modal
	tierOverlay        // in a position:fixed box or an open popover (overlayBoxes)
	tierViewport
	tierMain
	tierRest
	nTiers
)

var tierNames = [nTiers]string{"in the open dialog", "on top of the page", "in view", "in the main content", "elsewhere"}

// item is one line of a page read: a control, an iframe marker or a run
// of text.
type item struct {
	control bool
	iframe  bool
	backend int64 // the node a ref names: the control, or the text's block
	role    string
	name    string
	value   string
	states  []string
	text    string // for text
	tier    int
	// group is the navigation or menu the control is in (0: none);
	// snapshot sums up a big one in a line (find still sees each).
	group int
	// label marks the text of a <label>; its ref is the label itself.
	label bool
	// parent is the nearest item enclosing this one in the DOM, plus one
	// (0: none), which a diff shows a changed line under (linkParents).
	parent int
	// key is itemKey's, once worked out for a kept list (compact).
	key uint64
	// in is the same-process iframe document the item is in, nil for the
	// top document; sub, on an iframe's line, is the document of it that
	// was read, nil if it wasn't (out of process, past the bounds).
	in, sub *subDoc
}

// subDoc is a same-process iframe's document that a page read read: its
// frame and document, and how it is reached from the top document.
type subDoc struct {
	id, loader string
	// owner is the iframe element showing it, in parent's document (nil:
	// the top document); owners the path of such elements from the top
	// document down, as refKey.owners holds it.
	owner  int64
	owners string
	parent *subDoc
}

// group is a navigation landmark or a menu.
type group struct {
	role, name string
	controls   int
}

// navLimit is how many controls a navigation or menu may have before
// snapshot sums it up in one line.
const navLimit = 20

// page is what one read of the active tab found.
type page struct {
	url, title string
	frame      string
	loader     string
	items      []item
	groups     map[int]*group
	// textCut is set when the page had more text than maxPageText.
	textCut bool
	// axRead is false when the page was too large for the AX tree: items
	// are text only, from the DOM snapshot.
	axRead bool
	// cf is set when the page is a Cloudflare challenge (PROJ-120).
	cf *cfInfo
	// live lists the documents the tab's frames showed as it was read,
	// whose refs stay (refs.dropStale).
	live []string
}

// key is the ref key of node backend in document fd of the page (nil:
// its top document).
func (p *page) key(target string, fd *subDoc, backend int64) refKey {
	if fd == nil {
		return refKey{target: target, frame: p.frame, loader: p.loader, backend: backend}
	}
	return refKey{target: target, frame: fd.id, loader: fd.loader, backend: backend, owners: fd.owners}
}

// controlRoles are the AX roles shown as controls, with a ref.
var controlRoles = map[string]bool{
	"button": true, "link": true, "textbox": true, "searchbox": true, "checkbox": true, "radio": true,
	"combobox": true, "listbox": true, "menuitem": true, "menuitemcheckbox": true, "menuitemradio": true,
	"option": true, "slider": true, "spinbutton": true, "switch": true, "tab": true, "treeitem": true,
	// Chromium's own names for some native controls.
	"DisclosureTriangle": true, "PopUpButton": true, "ToggleButton": true,
}

// snapshotStyles are the computed styles asked of DOMSnapshot.captureSnapshot, in order:
// display and visibility first, as dom.shown expects; pointer-events and
// z-index tell an iframe that clicks would land on (see markCovered);
// cursor tells a control built from a div (styleCursor, findGenerics);
// position finds a box fixed on top of the page (overlayBoxes).
var snapshotStyles = []string{"display", "visibility", "pointer-events", "z-index", "cursor", "position"}

// stylePosition is position's place in snapshotStyles.
const stylePosition = 5

type rareStrings struct {
	Index []int `json:"index"`
	Value []int `json:"value"`
}

type rareBools struct {
	Index []int `json:"index"`
}

type rareInts struct {
	Index []int   `json:"index"`
	Value []int64 `json:"value"`
}

type domSnapshot struct {
	Documents []snapDoc `json:"documents"`
	Strings   []string  `json:"strings"`
}

// snapDoc is one document of a DOM snapshot: the top document first, then
// those of the iframes in the page's process (contentDocumentIndex).
type snapDoc struct {
	DocumentURL int `json:"documentURL"`
	BaseURL     int `json:"baseURL"`
	Title       int `json:"title"`
	FrameID     int `json:"frameId"`
	Nodes       struct {
		ParentIndex          []int       `json:"parentIndex"`
		NodeType             []int       `json:"nodeType"`
		NodeName             []int       `json:"nodeName"`
		NodeValue            []int       `json:"nodeValue"`
		BackendNodeID        []int64     `json:"backendNodeId"`
		Attributes           [][]int     `json:"attributes"`
		InputValue           rareStrings `json:"inputValue"`
		TextValue            rareStrings `json:"textValue"`
		InputChecked         rareBools   `json:"inputChecked"`
		OptionSelected       rareBools   `json:"optionSelected"`
		ContentDocumentIndex rareInts    `json:"contentDocumentIndex"`
	} `json:"nodes"`
	Layout struct {
		NodeIndex []int        `json:"nodeIndex"`
		Styles    [][]int      `json:"styles"`
		Bounds    [][4]float64 `json:"bounds"`
		// PaintOrders is each layout node's paint layer, in the order
		// layers are painted (includePaintOrder): nodes of one layer
		// share it.
		PaintOrders []int `json:"paintOrders"`
	} `json:"layout"`
	ScrollOffsetX float64 `json:"scrollOffsetX"`
	ScrollOffsetY float64 `json:"scrollOffsetY"`
}

// dom is one document of a DOM snapshot, indexed: the top document
// (indexDOM) or a same-process iframe's (indexDoc).
type dom struct {
	s      *domSnapshot
	di     int           // the document's index in s.Documents
	byBack map[int64]int // backend node ID → node index
	layout map[int]int   // node index → layout index
	values map[int]string
	texts  map[int]string // textarea values
	check  map[int]bool
	sel    map[int]bool
	sub    map[int]int // node index → content document index
	// valueIdx is a field's value as a string index (values holds it as
	// a string); text caches collapse by string index; blocks memoises
	// blockOf (0: not known yet, else the block's index + 1).
	valueIdx map[int]int
	text     map[int]string
	blocks   []int32
	// secrets caches fence.Secret's verdict by the string indices of the
	// attributes it reads: fields that share them are judged once.
	secrets map[[6]int]bool
	// secretPart caches fence.Secret's verdict on one attribute string,
	// by its kind (0 type, 1 autocomplete, 2 a name) and string index.
	secretPart map[[2]int]bool
	// cut is set once some text was cut short (collapsed).
	cut bool
}

// The DOM snapshot keeps one copy of each string, so a page can give
// thousands of nodes the same long string (a megabyte of spaces as text,
// a megabyte name attribute) in a small answer. So no per-node work may
// be proportional to a string's length: strings are cut to what the
// output can use first, text is collapsed once per distinct string, and
// the text gathered has a byte budget.
const (
	// maxAttr is how much of an attribute fence.Secret reads: enough
	// for any real label or name (its verdict is cached per set of
	// attribute strings, so this is paid once per distinct set).
	maxAttr = 8 << 10
	// maxURL is how much of a frame's URL is parsed.
	maxURL = 2048
	// maxName is how much of an AX name a control or group keeps.
	maxName = 1024
	// maxPageText caps all the text a page read keeps. One text node,
	// and one block's text, may take all of it: find searches whole
	// blocks; snapshot's budget shows less. Text is collapsed once per
	// distinct string, and the distinct strings are bounded by the
	// answer's size, so the work stays linear.
	maxPageText = 4 << 20
	maxNodeText = maxPageText
	maxRunText  = maxPageText
	// checkEvery is how many nodes a loop handles between looks at its
	// context, so a handoff or stop isn't kept waiting.
	checkEvery = 1024
)

// cutBytes keeps at most n bytes of s, at a character boundary.
func cutBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// collapse joins s's words with single spaces.
func collapse(s string) string { return strings.Join(strings.Fields(s), " ") }

// collapsed is string i collapsed and cut to maxNodeText, worked out once
// per distinct string however many nodes share it. A cut sets d.cut.
func (d *dom) collapsed(i int) string {
	if t, ok := d.text[i]; ok {
		return t
	}
	c := collapse(d.str(i))
	t := cutBytes(c, maxNodeText)
	if len(t) < len(c) {
		d.cut = true
	}
	d.text[i] = t
	return t
}

func (d *dom) str(i int) string {
	if i < 0 || i >= len(d.s.Strings) {
		return ""
	}
	return d.s.Strings[i]
}

// doc is the document d indexes.
func (d *dom) doc() *snapDoc { return &d.s.Documents[d.di] }

func indexDOM(s *domSnapshot) *dom { return indexDoc(s, 0) }

// indexDoc indexes document di of a snapshot.
func indexDoc(s *domSnapshot, di int) *dom {
	doc := &s.Documents[di]
	d := &dom{s: s, di: di, byBack: map[int64]int{}, layout: map[int]int{}, values: map[int]string{},
		texts: map[int]string{}, check: map[int]bool{}, sel: map[int]bool{}, sub: map[int]int{},
		valueIdx: map[int]int{}, text: map[int]string{}, blocks: make([]int32, len(doc.Nodes.ParentIndex)),
		secrets: map[[6]int]bool{}, secretPart: map[[2]int]bool{}}
	for i, b := range doc.Nodes.BackendNodeID {
		d.byBack[b] = i
	}
	for li, ni := range doc.Layout.NodeIndex {
		d.layout[ni] = li
	}
	for k, ni := range doc.Nodes.InputValue.Index {
		d.values[ni] = d.str(doc.Nodes.InputValue.Value[k])
		d.valueIdx[ni] = doc.Nodes.InputValue.Value[k]
	}
	for k, ni := range doc.Nodes.TextValue.Index {
		d.texts[ni] = d.str(doc.Nodes.TextValue.Value[k])
		if _, ok := d.valueIdx[ni]; !ok {
			d.valueIdx[ni] = doc.Nodes.TextValue.Value[k]
		}
	}
	for _, ni := range doc.Nodes.InputChecked.Index {
		d.check[ni] = true
	}
	for _, ni := range doc.Nodes.OptionSelected.Index {
		d.sel[ni] = true
	}
	for k, ni := range doc.Nodes.ContentDocumentIndex.Index {
		d.sub[ni] = int(doc.Nodes.ContentDocumentIndex.Value[k])
	}
	return d
}

func (d *dom) name(i int) string { return d.str(d.doc().Nodes.NodeName[i]) }

func (d *dom) attr(i int, key string) (string, bool) {
	idx := d.attrIdx(i, key)
	return d.str(idx), idx >= 0
}

// attrIdx is the string index of node i's attribute key, -1 if it has none.
func (d *dom) attrIdx(i int, key string) int {
	attrs := d.doc().Nodes.Attributes
	if i >= len(attrs) {
		return -1
	}
	a := attrs[i]
	for k := 0; k+1 < len(a); k += 2 {
		if strings.EqualFold(d.str(a[k]), key) {
			return a[k+1]
		}
	}
	return -1
}

func (d *dom) parent(i int) int { return d.doc().Nodes.ParentIndex[i] }

// shown reports whether node i is laid out, not display:none or
// visibility:hidden, with a non-zero box; and its bounds if so.
func (d *dom) shown(i int) (box [4]float64, ok bool) {
	li, ok := d.layout[i]
	if !ok {
		return box, false // display:none, or under it
	}
	l := d.doc().Layout
	if li < len(l.Styles) {
		st := l.Styles[li]
		if len(st) > 0 && d.str(st[0]) == "none" {
			return box, false
		}
		if len(st) > 1 {
			if v := d.str(st[1]); v == "hidden" || v == "collapse" {
				return box, false
			}
		}
	}
	if li >= len(l.Bounds) {
		return box, false
	}
	box = l.Bounds[li]
	if box[2] <= 0 || box[3] <= 0 {
		return box, false
	}
	return box, true
}

// display is node i's computed display, "" if it isn't laid out.
func (d *dom) display(i int) string {
	li, ok := d.layout[i]
	if !ok {
		return ""
	}
	if st := d.doc().Layout.Styles; li < len(st) && len(st[li]) > 0 {
		return d.str(st[li][0])
	}
	return ""
}

// block is the nearest ancestor element of node i that isn't inline,
// which text is grouped by.
func (d *dom) block(i int) int {
	if p := d.parent(i); p >= 0 {
		return d.blockOf(p)
	}
	return 0
}

// blockOf is node i if it is a block element, else its nearest ancestor
// that is; 0 if none. Memoised, so a deep tree costs one walk in all.
func (d *dom) blockOf(i int) int {
	var path []int
	found := 0
	for p := i; p >= 0; p = d.parent(p) {
		if p < len(d.blocks) && d.blocks[p] != 0 {
			found = int(d.blocks[p]) - 1
			break
		}
		if d.doc().Nodes.NodeType[p] == 1 {
			if disp := d.display(p); disp != "" && disp != "inline" && disp != "contents" {
				found = p
				break
			}
		}
		path = append(path, p)
	}
	for _, p := range path {
		if p < len(d.blocks) {
			d.blocks[p] = int32(found) + 1
		}
	}
	if found < len(d.blocks) && found > 0 && d.blocks[found] == 0 {
		d.blocks[found] = int32(found) + 1
	}
	return found
}

// secret reports whether field i is a password or code, as fence.Secret
// judges it from the DOM snapshot's attributes.
func (d *dom) secret(i int) bool {
	keys := [6]string{"type", "autocomplete", "name", "id", "aria-label", "placeholder"}
	var idx [6]int
	for k, key := range keys {
		idx[k] = d.attrIdx(i, key)
	}
	if v, ok := d.secrets[idx]; ok {
		return v
	}
	v := d.secretParts(idx)
	d.secrets[idx] = v
	return v
}

// junction is how much of each side of two name parts' meeting point is
// checked for a keyword split across them ("one" + "time code"); the
// longest keyword is about 20 characters.
const junction = 64

// secretParts is fence.Secret over the attributes, worked out part by
// part: each attribute string is judged once however many fields share it
// (fields often share long attributes but each has its own id), and only
// the short junctions between adjacent name parts are judged per field.
// That is fence.Secret(type, autocomplete, the names joined by spaces),
// since a name keyword either lies within one part or spans a junction.
func (d *dom) secretParts(idx [6]int) bool {
	part := func(kind, k int) bool {
		key := [2]int{kind, idx[k]}
		if v, ok := d.secretPart[key]; ok {
			return v
		}
		str := cutBytes(d.str(idx[k]), maxAttr)
		var v bool
		switch kind {
		case 0:
			v = fence.Secret(str, "", "")
		case 1:
			v = fence.Secret("", str, "")
		default:
			v = fence.Secret("", "", str)
		}
		d.secretPart[key] = v
		return v
	}
	if part(0, 0) || part(1, 1) {
		return true
	}
	var names []string
	for k := 2; k < 6; k++ {
		if idx[k] < 0 || d.str(idx[k]) == "" {
			continue
		}
		if part(2, k) {
			return true
		}
		names = append(names, cutBytes(d.str(idx[k]), maxAttr))
	}
	for k := 0; k+1 < len(names); k++ {
		a, b := names[k], names[k+1]
		tail := a
		if len(a) > junction {
			// The last junction bytes, from a character boundary.
			start := len(a) - junction
			for start < len(a) && !utf8.RuneStart(a[start]) {
				start++
			}
			tail = a[start:]
		}
		if fence.Secret("", "", tail+" "+cutBytes(b, junction)) {
			return true
		}
	}
	return false
}

// value is a field's current value from the DOM snapshot.
func (d *dom) value(i int) (string, bool) {
	if v, ok := d.values[i]; ok {
		return v, true
	}
	if v, ok := d.texts[i]; ok {
		return v, true
	}
	return "", false
}

type axValue struct {
	Value json.RawMessage `json:"value"`
}

func (v *axValue) String() string {
	if v == nil || len(v.Value) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(v.Value, &s) == nil {
		return s
	}
	return strings.Trim(string(v.Value), `"`)
}

type axNode struct {
	NodeID     string   `json:"nodeId"`
	Ignored    bool     `json:"ignored"`
	Role       *axValue `json:"role"`
	Name       *axValue `json:"name"`
	Value      *axValue `json:"value"`
	Properties []axProp `json:"properties"`
	ParentID   string   `json:"parentId"`
	ChildIDs   []string `json:"childIds"`
	Backend    int64    `json:"backendDOMNodeId"`
	FrameID    string   `json:"frameId"`
}

type axProp struct {
	Name  string  `json:"name"`
	Value axValue `json:"value"`
}

func (n *axNode) prop(name string) string {
	for _, p := range n.Properties {
		if p.Name == name {
			return p.Value.String()
		}
	}
	return ""
}

// errBusy: every whole-page read slot (maxReads) stayed taken for
// readWait.
var errBusy = &Error{Status: http.StatusServiceUnavailable, Msg: "BrowserPier is busy reading other large pages; try again in a few seconds"}

// readSlot takes one of the whole-page read slots (maxReads), shared by
// every session's snapshots, finds and content calls, waiting at most
// readWait (or the call's shorter slotWait); release gives it back. Hold
// it for as long as the page's answer is held in memory, rendering
// included. A watch's read takes one only if it is free and the other
// isn't taken either, so a watch never holds the last slot an agent's
// call could have had: else it is busy at once.
func (c *call) readSlot(ctx context.Context) (release func(), err error) {
	if c.watch {
		select {
		case c.t.reads <- struct{}{}:
		default:
			return nil, errBusy
		}
		if len(c.t.reads) > 1 {
			<-c.t.reads
			return nil, errBusy
		}
		return func() { <-c.t.reads }, nil
	}
	d := c.t.readWait
	if c.slotWait > 0 {
		d = min(d, c.slotWait)
	}
	wait := time.NewTimer(d)
	defer wait.Stop()
	select {
	case c.t.reads <- struct{}{}:
		return func() { <-c.t.reads }, nil
	case <-wait.C:
		// Other sessions' large pages have the slots: don't hold this
		// session's lease (and keep a person from taking control) for long.
		return nil, errBusy
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// errTooLarge is snapshot's answer on a page past the size cap.
var errTooLarge = &Error{Status: 422, Msg: "page too large to snapshot; use find"}

// errNoDocument: the DOM snapshot found no document, as between a
// navigation's start and its new document.
var errNoDocument = &Error{Status: 502, Msg: "the page has no document yet; try again"}

// readDOM takes the DOM snapshot of the target's top document.
func (c *call) readDOM(ctx context.Context) (*dom, error) {
	var s domSnapshot
	if err := c.renderer(ctx, c.t.slow, "DOMSnapshot.captureSnapshot", map[string]any{"computedStyles": snapshotStyles, "includeDOMRects": true, "includePaintOrder": true}, &s); err != nil {
		if errors.Is(err, cdp.ErrTooLarge) {
			return nil, &Error{Status: 422, Msg: "page too large to read"}
		}
		return nil, err
	}
	if len(s.Documents) == 0 || len(s.Documents[0].Nodes.BackendNodeID) == 0 {
		return nil, errNoDocument
	}
	return indexDOM(&s), nil
}

// readAX takes the accessibility tree of the target's top frame.
func (c *call) readAX(ctx context.Context) ([]axNode, error) {
	return c.readFrameAX(ctx, "")
}

// readFrameAX takes the accessibility tree of one frame's document, the
// top frame's when frameID is "". The browser gives only that document's
// nodes: an iframe in it is one node.
func (c *call) readFrameAX(ctx context.Context, frameID string) ([]axNode, error) {
	var params map[string]any
	if frameID != "" {
		params = map[string]any{"frameId": frameID}
	}
	var r struct {
		Nodes []axNode `json:"nodes"`
	}
	if err := c.renderer(ctx, c.t.slow, "Accessibility.getFullAXTree", params, &r); err != nil {
		if errors.Is(err, cdp.ErrTooLarge) {
			return nil, errTooLarge
		}
		return nil, err
	}
	return r.Nodes, nil
}

// pageInfo is what the isolated world says about the page.
type pageInfo struct {
	URL        string  `json:"url"`
	Title      string  `json:"title"`
	Ready      string  `json:"ready"`
	Visibility string  `json:"visibility"`
	W          float64 `json:"w"`
	H          float64 `json:"h"`
	X          float64 `json:"x"`
	Y          float64 `json:"y"`
	// CF is set on a Cloudflare challenge page (PROJ-120).
	CF *cfInfo `json:"cf"`
}

const jsPageInfo = `/*bp:info*/ ({url: location.href, title: document.title, ready: document.readyState, visibility: document.visibilityState, w: innerWidth, h: innerHeight, x: scrollX, y: scrollY, cf: ` + jsChallenge + `})`

func (c *call) info(ctx context.Context) (pageInfo, error) {
	var pi pageInfo
	err := c.eval(ctx, jsPageInfo, &pi)
	return pi, err
}

// read reads the active tab: the DOM snapshot first, then, unless the page
// is past the size cap, the AX tree, joined on backend node IDs, with the
// shown iframes in the page's process read in their place (joinFrames).
func (c *call) read(ctx context.Context, needAX bool) (*page, error) {
	release, err := c.readSlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	pi, err := c.info(ctx)
	if err != nil {
		return nil, err
	}
	d, err := c.readDOM(ctx)
	if err != nil {
		return nil, err
	}
	p := &page{url: pi.URL, title: pi.Title, frame: c.frame, loader: c.loader, cf: pi.CF, live: []string{c.loader}}
	var loaders map[string]string
	if len(d.s.Documents) > 1 {
		// Iframes in the page's process: their frames' documents, for
		// reading them and keeping their refs.
		tree, err := c.frames(ctx, c.tgt)
		if err != nil {
			return nil, err
		}
		loaders, p.live = tree.loaders(), tree.live()
	}
	view := [4]float64{pi.X, pi.Y, pi.W, pi.H}
	if len(d.doc().Nodes.BackendNodeID) > maxDOMNodes {
		if needAX {
			return nil, errTooLarge
		}
		p.items, p.textCut, err = textOnly(ctx, d, view)
		return p, err
	}
	nodes, err := c.readAX(ctx)
	if errors.Is(err, errTooLarge) && !needAX {
		p.items, p.textCut, err = textOnly(ctx, d, view)
		return p, err
	}
	if err != nil {
		return nil, err
	}
	p.axRead = true
	p.items, p.groups, p.textCut, err = joinFrames(ctx, nodes, d, view, loaders, c.readFrameAX)
	if err == nil {
		c.resolveFrameOrigins(ctx, p.items)
		err = ctx.Err()
	}
	return p, err
}

// maxDescribeFrames caps DOM.describeNode calls for out-of-process
// iframes in one page read so a page with many iframes can't turn a
// snapshot into hundreds of CDP round-trips.
const maxDescribeFrames = 32

// frameRef is an unresolved iframe waiting for its document origin to be
// read via DOM.describeNode and Target.getTargets.
type frameRef struct {
	backend int64
	tier    int
	origin  string
}

// resolveFrameOrigins resolves the document origin of out-of-process
// iframes (whose documents aren't in DOMSnapshot.captureSnapshot) using
// one Target.getTargets call and DOM.describeNode per unresolved frame,
// up to maxDescribeFrames. Unresolved frames keep name == "" and render
// as "unknown origin", never falling back to src.
func (c *call) resolveFrameOrigins(ctx context.Context, items []item) {
	var indices []int
	var frames []frameRef
	for i := range items {
		if items[i].iframe && items[i].name == "" && items[i].backend != 0 {
			indices = append(indices, i)
			frames = append(frames, frameRef{backend: items[i].backend, tier: items[i].tier})
		}
	}
	if len(frames) == 0 {
		return
	}
	c.resolveFrames(ctx, frames)
	for i, idx := range indices {
		items[idx].name = frames[i].origin
	}
}

// resolveFrames fills origin on each frameRef using one Target.getTargets
// call and DOM.describeNode per frame, prioritized by tier and capped at
// maxDescribeFrames.
func (c *call) resolveFrames(ctx context.Context, frames []frameRef) {
	if len(frames) == 0 {
		return
	}
	order := make([]int, len(frames))
	for i := range frames {
		order[i] = i
	}
	// Resolve modal, viewport and main frames before off-screen siblings
	// so off-screen iframes can't exhaust maxDescribeFrames ahead of them.
	slices.SortStableFunc(order, func(a, b int) int {
		return frames[a].tier - frames[b].tier
	})
	targets := c.iframeTargets(ctx)
	if targets == nil {
		return
	}
	described := 0
	for _, idx := range order {
		if ctx.Err() != nil || described >= maxDescribeFrames {
			return
		}
		described++
		var d struct {
			Node struct {
				FrameID         string `json:"frameId"`
				ContentDocument *struct {
					DocumentURL string `json:"documentURL"`
				} `json:"contentDocument"`
			} `json:"node"`
		}
		if err := c.renderer(ctx, c.t.quick, "DOM.describeNode", map[string]any{"backendNodeId": frames[idx].backend}, &d); err != nil {
			var ce *cdp.Error
			if errors.As(err, &ce) {
				// One iframe node may have disappeared mid-read; try the rest.
				continue
			}
			// A timeout, unresponsive renderer, transport failure or cancelled
			// context applies to the whole page: stop rather than repeat it.
			return
		}
		raw := ""
		if cd := d.Node.ContentDocument; cd != nil {
			raw = cd.DocumentURL
		}
		if raw == "" && d.Node.FrameID != "" {
			raw = targets[d.Node.FrameID]
		}
		frames[idx].origin = frameAddress(raw)
	}
}

// Caps on the overlay tier, so a page whose CSS fixes everything in place
// can't take the budget ahead of what is in view: a box's first few
// controls, and so many in all. Past them, a control is in the tier it
// would be in otherwise, listed once all the same.
const (
	maxOverlayPerBox = 8
	maxOverlay       = 16
)

// overlayBoxes finds, in one pass over the DOM snapshot (a parent comes
// before its children), the box on top of the page that each node is in:
// an element with position:fixed, or an open popover (a closed one isn't
// laid out). A node's entry is its box's index + 1; 0 or less for none.
// A cookie bar or a chat prompt is such a box, often at the end of the
// document, where a long page's budget would never reach it. A fixed
// header or navigation isn't (it would come first on every page): nothing
// inside <header>, <nav> or an element whose role is banner or navigation
// is in a box, whatever its position. position:sticky isn't fixed.
func overlayBoxes(d *dom) []int32 {
	nodes := d.doc().Nodes
	in := make([]int32, len(nodes.ParentIndex))
	for i, p := range nodes.ParentIndex {
		if p >= 0 && p < i {
			in[i] = in[p]
		}
		if in[i] < 0 || i >= len(nodes.NodeType) || nodes.NodeType[i] != 1 {
			continue
		}
		tag := localName(d.name(i))
		role, _ := d.attr(i, "role")
		switch {
		case tag == "header" || tag == "nav" || barRole(firstToken(cutBytes(role, 64))):
			in[i] = -1
		case in[i] == 0 && (d.style(i, stylePosition) == "fixed" || d.attrIdx(i, "popover") >= 0):
			if _, ok := d.shown(i); ok {
				in[i] = int32(i) + 1
			}
		}
	}
	return in
}

// barRole reports whether an element with role r is a page's banner or
// navigation, which the overlay tier leaves out.
func barRole(r string) bool { return r == "banner" || r == "navigation" }

// firstToken is a role attribute's first token, in lower case: the role
// the browser uses when it knows it.
func firstToken(s string) string {
	if f := strings.Fields(s); len(f) > 0 {
		return strings.ToLower(f[0])
	}
	return ""
}

func intersects(box, view [4]float64) bool {
	return box[0] < view[0]+view[2] && box[0]+box[2] > view[0] && box[1] < view[1]+view[3] && box[1]+box[3] > view[1]
}

// join walks the AX tree in document order and builds the page's items.
//
// A generic control (findGenerics) is a control line; the text inside it
// isn't a line of its own when its name shows it whole, and is kept as
// text otherwise (a long one's name is cut), so nothing is lost or said
// twice.
//
// Excluded: AX-ignored nodes, nodes that are display:none or
// visibility:hidden (not laid out, or so by their computed style), and
// nodes with a zero-size box. Kept: everything else, including text a
// person can't see (opacity:0, off-screen, clipped, the page's colour)
// and names from aria-label, aria-labelledby (even to a hidden node), alt,
// title and placeholder. That kept text is contained, not filtered: it is
// fenced and capped like the rest.
//
// join reads the top document alone: each iframe is one line, not read.
func join(ctx context.Context, nodes []axNode, d *dom, view [4]float64) ([]item, map[int]*group, bool, error) {
	return joinFrames(ctx, nodes, d, view, nil, nil)
}

// Bounds on the iframes one page read reads, besides maxDOMNodes for all
// its documents together, as page_content bounds them by its node cap:
// each costs a call for its AX tree, and nesting is followed so deep.
const (
	maxReadFrames = 16
	maxFrameDepth = 4
)

// axFetch reads the AX tree of a frame's document (readFrameAX).
type axFetch func(ctx context.Context, frameID string) ([]axNode, error)

// joinFrames is join, with each shown iframe whose document is in the
// page's process (in the DOM snapshot: same origin, srcdoc, about:blank,
// most same-site frames) read in its place, nested ones too: its AX tree
// is fetched by its frame ID (fetch), and walked by the same rules, its
// items marked as in it (item.in) right after its iframe's line. A frame
// is read only while its frame tree entry (loaders: frame ID to document)
// is known, within maxReadFrames, maxFrameDepth and, for all the
// documents read, maxDOMNodes (a frame whose AX tree can't be had counts
// against maxReadFrames too); past them, or out of process, an iframe
// stays one line. Every document shares the page's text budget, its tiers
// and its overlay caps: boxes are translated into the top view (frameView).
func joinFrames(ctx context.Context, nodes []axNode, d *dom, view [4]float64, loaders map[string]string, fetch axFetch) ([]item, map[int]*group, bool, error) {
	j := &joiner{ctx: ctx, fetch: fetch, loaders: loaders, groups: map[int]*group{}, runs: map[runKey]*run{},
		budget: textBudget{left: maxPageText}, perBox: map[boxKey]int{}, nodes: len(d.doc().Nodes.ParentIndex),
		seen: map[int]bool{d.di: true}}
	j.doc(nodes, d, nil, place{tier: tierRest, view: view, hasView: true}, 0)
	if j.stop != nil {
		return nil, nil, false, j.stop
	}
	out := j.out
	for _, r := range j.all {
		if r.gen > 0 && fitsLine(out[r.gen-1].name) {
			continue // the generic's line says it all
		}
		out[r.at].text = r.String()
	}
	out = slices.DeleteFunc(out, func(it item) bool { return !it.control && !it.iframe && it.text == "" })
	cut := j.budget.cut
	for _, dr := range j.docs {
		markCovered(out, dr.d, dr.fd)
		cut = cut || dr.d.cut
	}
	out = dropLabelEchoes(out)
	for _, dr := range j.docs {
		linkParents(out, dr.d, dr.fd)
	}
	return out, j.groups, cut, nil
}

// joiner is one page read's walk over its documents.
type joiner struct {
	ctx     context.Context
	fetch   axFetch
	loaders map[string]string
	out     []item
	groups  map[int]*group
	// Runs are keyed by their document, their block (or label), and the
	// generic control they are in (its item's index + 1; 0 for none).
	runs     map[runKey]*run
	all      []*run
	budget   textBudget
	perBox   map[boxKey]int
	overlays int
	visited  int
	stop     error
	// frames and nodes count the iframes' documents read and the DOM
	// nodes of every document read; seen marks them, by snapshot index.
	frames, nodes int
	seen          map[int]bool
	docs          []docRead
}

type runKey struct {
	in       *subDoc
	gen, key int
}

// boxKey names a box on top of the page (overlayBoxes) in one document.
type boxKey struct {
	in  *subDoc
	box int32
}

// docRead is a document the walk read, for the passes after it.
type docRead struct {
	d  *dom
	fd *subDoc
}

// place is what a document's walk starts with: the top document's is the
// page's; an iframe's document takes its iframe's (the open modal, the
// main landmark, a banner or navigation, a navigation group or a box on
// top of the page it is in), and its view (frameView).
type place struct {
	tier          int
	inMain, inBar bool
	grp           int
	box           *boxKey
	view          [4]float64
	hasView       bool
}

// frameView is what of an iframe's document is in view, in its own
// coordinates, as the DOM snapshot gives each document's boxes: view (the
// parent document's, in its coordinates) cut to the iframe's box, then
// moved by the box's place and the document's scroll. The border box
// stands for the content box: a border or padding of a few pixels doesn't
// change a tier. ok is false when none of the document is in view.
func frameView(view, box [4]float64, scroll [2]float64) (v [4]float64, ok bool) {
	x0, y0 := max(view[0], box[0]), max(view[1], box[1])
	x1, y1 := min(view[0]+view[2], box[0]+box[2]), min(view[1]+view[3], box[1]+box[3])
	if x1 <= x0 || y1 <= y0 {
		return v, false
	}
	return [4]float64{x0 - box[0] + scroll[0], y0 - box[1] + scroll[1], x1 - x0, y1 - y0}, true
}

// doc walks one document's AX tree (nodes, with d its DOM snapshot), in
// fd (nil: the top document), adding its items.
func (j *joiner) doc(nodes []axNode, d *dom, fd *subDoc, at place, depth int) {
	byID := make(map[string]*axNode, len(nodes))
	for i := range nodes {
		byID[nodes[i].NodeID] = &nodes[i]
	}
	gs, err := findGenerics(j.ctx, nodes, d)
	if err != nil {
		j.stop = err
		return
	}
	j.docs = append(j.docs, docRead{d, fd})
	prunedAt := map[int]int{} // a generic the AX tree leaves out: its item's index + 1
	boxes := overlayBoxes(d)
	var walk func(n *axNode, tier int, inMain, inControl, inBar bool, grp int, label int64, gen int)
	walk = func(n *axNode, tier int, inMain, inControl, inBar bool, grp int, label int64, gen int) {
		if j.visited++; j.visited%checkEvery == 0 && j.stop == nil {
			j.stop = j.ctx.Err()
		}
		if j.stop != nil {
			return
		}
		role := n.Role.String()
		if !n.Ignored && (role == "navigation" || role == "menubar" || role == "menu") && grp == 0 {
			grp = len(j.groups) + 1
			j.groups[grp] = &group{role: role, name: cutBytes(n.Name.String(), maxName)}
		}
		ni, hasDOM := d.byBack[n.Backend]
		if !n.Ignored && role == "LabelText" && hasDOM {
			// Its text is gathered on the label itself, which a click can
			// hit (a hidden checkbox's label, say).
			label = n.Backend
		}
		if !n.Ignored && (role == "dialog" || role == "alertdialog") && hasDOM {
			_, hasOpen := d.attr(ni, "open")
			if n.prop("modal") == "true" || (strings.EqualFold(d.name(ni), "DIALOG") && hasOpen) {
				tier = tierModal
			}
		}
		if !n.Ignored && role == "main" {
			inMain = true
		}
		if !n.Ignored && barRole(role) {
			inBar = true
		}
		tierOf := func(box [4]float64) int {
			switch {
			case tier == tierModal:
				return tierModal
			case at.hasView && intersects(box, at.view):
				return tierViewport
			case inMain:
				return tierMain
			}
			return tierRest
		}
		// boxOf is the box on top of the page node ni is in, if any: its
		// own document's, else the one its iframe is in.
		boxOf := func(ni int) *boxKey {
			if ni >= 0 && ni < len(boxes) && boxes[ni] > 0 {
				return &boxKey{fd, boxes[ni]}
			}
			return at.box
		}
		// lineTier is a control's or an iframe's tier: the overlay's while
		// its box and the tier have room (maxOverlayPerBox, maxOverlay),
		// unless it is in the open modal.
		lineTier := func(ni int, box [4]float64) int {
			t := tierOf(box)
			b := boxOf(ni)
			if t == tierModal || inBar || b == nil {
				return t
			}
			if j.perBox[*b] < maxOverlayPerBox && j.overlays < maxOverlay {
				j.perBox[*b]++
				j.overlays++
				return tierOverlay
			}
			return t
		}
		addGeneric := func(gi int, backend int64) int {
			box, _ := d.shown(gi)
			it := item{control: true, backend: backend, role: "generic", name: gs.names[gi], tier: lineTier(gi, box), in: fd}
			if grp != 0 {
				it.group = grp
				j.groups[grp].controls++
			}
			j.out = append(j.out, it)
			return len(j.out)
		}
		if _, ok := gs.names[ni]; ok && hasDOM && gen == 0 && !inControl && role != "StaticText" {
			gen = addGeneric(ni, n.Backend)
		}
		switch {
		case n.Ignored || !hasDOM:
		case role == "Iframe" || role == "iframe":
			if box, ok := d.shown(ni); ok {
				j.out = append(j.out, item{iframe: true, backend: n.Backend, role: "iframe", name: docFrameOrigin(d, ni), tier: lineTier(ni, box), in: fd})
				sub := place{tier: tierRest, inMain: inMain, inBar: inBar, grp: grp, box: boxOf(ni)}
				if tier == tierModal {
					sub.tier = tierModal
				}
				if at.hasView {
					sub.view, sub.hasView = frameView(at.view, box, frameScroll(d, ni))
				}
				j.frame(d, ni, fd, len(j.out)-1, sub, depth)
			}
			return // its document, if read, was walked by j.frame
		case controlRoles[role] && !inControl:
			if box, ok := d.shown(ni); ok {
				it := control(n, role, d, ni, lineTier(ni, box))
				it.in = fd
				if grp != 0 {
					it.group = grp
					j.groups[grp].controls++
				}
				j.out = append(j.out, it)
			}
			// A hidden or zero-size control's content is hidden with it.
			inControl = true
		case role == "StaticText" && !inControl:
			box, ok := d.shown(ni)
			in := gen
			if ok && in == 0 {
				if o := gs.prunedOwner(ni); o >= 0 {
					if _, isGen := gs.names[o]; isGen {
						if in = prunedAt[o]; in == 0 {
							in = addGeneric(o, d.doc().Nodes.BackendNodeID[o])
							prunedAt[o] = in
						}
					}
				}
			}
			if !ok || j.budget.left <= 0 {
				j.budget.cut = j.budget.cut || ok
				break
			}
			name := n.Name.String()
			text := cutBytes(collapse(cutBytes(name, 4*maxNodeText)), maxNodeText)
			if len(name) > 4*maxNodeText || len(text) == maxNodeText {
				j.budget.cut = true
			}
			if text == "" {
				break
			}
			key, ref := d.block(ni), int64(0)
			if label != 0 {
				key, ref = -int(label), label
			} else {
				ref = d.doc().Nodes.BackendNodeID[key]
			}
			rk := runKey{fd, in, key}
			r := j.runs[rk]
			if r == nil || j.out[r.at].tier != tierOf(box) {
				r = &run{at: len(j.out), gen: in}
				j.runs[rk] = r
				j.all = append(j.all, r)
				j.out = append(j.out, item{backend: ref, tier: tierOf(box), label: label != 0, in: fd})
			}
			j.budget.add(r, text)
		}
		for _, id := range n.ChildIDs {
			if c := byID[id]; c != nil {
				walk(c, tier, inMain, inControl, inBar, grp, label, gen)
			}
		}
	}
	for i := range nodes {
		if nodes[i].ParentID == "" {
			walk(&nodes[i], at.tier, at.inMain, false, at.inBar, at.grp, 0, 0)
		}
	}
}

// frameScroll is the scroll offset of the document iframe node ni shows,
// if the DOM snapshot holds it.
func frameScroll(d *dom, ni int) [2]float64 {
	if di, ok := d.sub[ni]; ok && di > 0 && di < len(d.s.Documents) {
		doc := &d.s.Documents[di]
		return [2]float64{doc.ScrollOffsetX, doc.ScrollOffsetY}
	}
	return [2]float64{}
}

// frame reads the document iframe node ni of d (in parent) shows, if it
// is in the page's process and within the bounds, and walks it: its items
// follow the iframe's line, j.out[line], which is marked as read (sub).
// A frame that went (detached, navigated) or whose tree is too large stays
// unread; a page that stopped answering stops the read.
func (j *joiner) frame(d *dom, ni int, parent *subDoc, line int, at place, depth int) {
	di, ok := d.sub[ni]
	if !ok || j.fetch == nil || di <= 0 || di >= len(d.s.Documents) || j.seen[di] || errorDoc(d.s, di) ||
		depth >= maxFrameDepth || j.frames >= maxReadFrames {
		return
	}
	doc := &d.s.Documents[di]
	n := len(doc.Nodes.ParentIndex)
	id := d.str(doc.FrameID)
	loader := j.loaders[id]
	if n == 0 || j.nodes+n > maxDOMNodes || id == "" || loader == "" {
		return
	}
	j.frames++ // a fetch that fails counts too: maxReadFrames bounds the calls
	nodes, err := j.fetch(j.ctx, id)
	var ce *cdp.Error
	switch {
	case errors.Is(err, errTooLarge), errors.As(err, &ce):
		return
	case err != nil:
		j.stop = err
		return
	}
	j.nodes += n
	j.seen[di] = true
	owner := d.doc().Nodes.BackendNodeID[ni]
	fd := &subDoc{id: id, loader: loader, owner: owner, owners: strconv.FormatInt(owner, 10), parent: parent}
	if parent != nil {
		fd.owners = parent.owners + "/" + fd.owners
	}
	j.out[line].sub = fd
	j.doc(nodes, indexDoc(d.s, di), fd, at, depth+1)
}

// underFrame is the state of a control an iframe covers.
const underFrame = "under an iframe"

// Bounds on markCovered's work, whatever the page: it tries the iframes
// painted last, and uses the first few that clicks would land on.
const (
	maxCoverTries  = 64
	maxCoverFrames = 16
)

// markCovered marks the controls whose centre an iframe covers (a consent
// banner from another site, most often), which act probably can't click
// (it hit-tests before clicking), from what
// the DOM snapshot already holds: boxes and paint order. Nothing more is
// asked of the page.
//
// An iframe covers a control when its box holds the control's centre and
// its paint layer comes later in paint order. Chromium numbers layers
// parent first, so a layer with a negative z-index, painted under its
// parent's content, still comes after it: an iframe with a negative
// z-index on it or an ancestor (a video behind a hero banner) is left
// out, as is one with pointer-events: none, which clicks go through, as
// act's hit test does. The boxes aren't clipped, so an iframe cut short
// by an ancestor's overflow marks controls in the part that's cut away:
// a false mark, which act's hit test then clicks through. What this
// can't see (a control out of view that a fixed banner will cover once
// scrolled to) act still finds when it hit-tests.
//
// It marks the items of one document, fd (nil: the top document), with
// that document's iframes: a frame's boxes and paint order are its own.
func markCovered(items []item, d *dom, fd *subDoc) {
	l := d.doc().Layout
	if len(l.PaintOrders) == 0 {
		return
	}
	order := func(ni int) (int, bool) {
		li, ok := d.layout[ni]
		if !ok || li >= len(l.PaintOrders) {
			return 0, false
		}
		return l.PaintOrders[li], true
	}
	type cover struct {
		ni    int
		box   [4]float64
		order int
	}
	var frames []cover
	for _, it := range items {
		if !it.iframe || it.in != fd {
			continue
		}
		ni := d.byBack[it.backend]
		box, ok := d.shown(ni)
		o, has := order(ni)
		if ok && has {
			frames = append(frames, cover{ni, box, o})
		}
	}
	if len(frames) == 0 {
		return
	}
	slices.SortStableFunc(frames, func(a, b cover) int { return b.order - a.order })
	var covers []cover
	for k, f := range frames {
		if k >= maxCoverTries || len(covers) >= maxCoverFrames {
			break
		}
		if d.takesClicks(f.ni) {
			covers = append(covers, f)
		}
	}
	for i := range items {
		it := &items[i]
		if !it.control || it.in != fd {
			continue
		}
		ni := d.byBack[it.backend]
		box, ok := d.shown(ni)
		o, has := order(ni)
		if !ok || !has {
			continue
		}
		x, y := box[0]+box[2]/2, box[1]+box[3]/2
		for _, f := range covers {
			if f.order > o && x >= f.box[0] && x < f.box[0]+f.box[2] && y >= f.box[1] && y < f.box[1]+f.box[3] {
				it.states = append(it.states, underFrame)
				break
			}
		}
	}
}

// takesClicks reports whether clicks on node i's box land on it, as far as
// the DOM snapshot tells: its pointer-events aren't none, and neither it
// nor an ancestor has a negative z-index (see markCovered).
func (d *dom) takesClicks(i int) bool {
	if d.style(i, 2) == "none" {
		return false
	}
	for p := i; p >= 0; p = d.parent(p) {
		if strings.HasPrefix(d.style(p, 3), "-") {
			return false
		}
	}
	return true
}

// run gathers a block's text, joined once at the end (joining as it grew
// would cost the square of its length).
type run struct {
	at  int // index in the items
	gen int // the generic control it is in: its index + 1, 0 for none
	b   strings.Builder
}

func (r *run) String() string { return r.b.String() }

// textBudget is what text a page read may still gather (maxPageText),
// each run at most maxRunText.
type textBudget struct {
	left int
	cut  bool // some text was left out
}

func (tb *textBudget) add(r *run, text string) {
	if r.b.Len() > 0 {
		text = " " + text
	}
	room := min(tb.left, maxRunText-r.b.Len())
	if len(text) > room {
		text, tb.cut = cutBytes(text, max(room, 0)), true
	}
	r.b.WriteString(text)
	tb.left -= len(text)
}

// dropLabelEchoes drops label text that a shown control of its document
// already has as its name ("Email" by textbox "Email"). A label whose
// control isn't shown (a display:none checkbox under a styled one) stays:
// the agent finds it and clicks it instead.
func dropLabelEchoes(items []item) []item {
	type docName struct {
		in   *subDoc
		name string
	}
	names := map[docName]bool{}
	for _, it := range items {
		if it.control && it.role != "generic" { // a generic has no label
			names[docName{it.in, strings.ToLower(strings.Join(strings.Fields(it.name), " "))}] = true
		}
	}
	return slices.DeleteFunc(items, func(it item) bool {
		return it.label && names[docName{it.in, strings.ToLower(it.text)}]
	})
}

// control makes a control's line from its AX node and DOM node.
func control(n *axNode, role string, d *dom, ni int, tier int) item {
	it := item{control: true, backend: n.Backend, role: role, name: cutBytes(n.Name.String(), maxName), tier: tier}
	switch role {
	case "textbox", "searchbox", "combobox", "spinbutton", "slider":
		v, ok := d.value(ni)
		shown := ""
		if idx, has := d.valueIdx[ni]; has {
			shown = d.collapsed(idx) // once per distinct value
		} else if !ok {
			v = n.Value.String()
			shown = collapse(cutBytes(v, 4*maxNodeText))
		}
		if d.secret(ni) {
			if v == "" {
				it.value = "[empty]"
			} else {
				it.value = "[filled]"
			}
		} else if v != "" || ok {
			it.value = quote(capText(shown, maxField))
		}
	}
	switch n.prop("checked") {
	case "true":
		it.states = append(it.states, "checked")
	case "mixed":
		it.states = append(it.states, "mixed")
	}
	if n.prop("pressed") == "true" {
		it.states = append(it.states, "pressed")
	}
	if n.prop("selected") == "true" && role != "option" {
		it.states = append(it.states, "selected")
	}
	switch n.prop("expanded") {
	case "true":
		it.states = append(it.states, "expanded")
	case "false":
		it.states = append(it.states, "collapsed")
	}
	if n.prop("disabled") == "true" {
		it.states = append(it.states, "disabled")
	}
	return it
}

// errorDoc reports whether document di is the browser's error page (an
// iframe that failed to load), whose text isn't the page's.
func errorDoc(s *domSnapshot, di int) bool {
	d := dom{s: s}
	return strings.HasPrefix(d.str(s.Documents[di].DocumentURL), "chrome-error:")
}

// shownFrames is the snapshot's top document, then, depth first, the
// document of each shown iframe in the page's process (not an error
// page), indexed, while they have at most maxNodes nodes together. The
// snapshot holds them all; a hidden iframe's document isn't the page's.
func shownFrames(ctx context.Context, s *domSnapshot, maxNodes int) ([]*dom, error) {
	var out []*dom
	seen := map[int]bool{}
	nodes := 0
	var visit func(di int) error
	visit = func(di int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := len(s.Documents[di].Nodes.ParentIndex)
		if seen[di] || n == 0 || nodes+n > maxNodes || di > 0 && errorDoc(s, di) {
			return nil
		}
		seen[di], nodes = true, nodes+n
		d := indexDoc(s, di)
		out = append(out, d)
		kids := make([]int, 0, len(d.sub))
		for ni := range d.sub {
			kids = append(kids, ni)
		}
		slices.Sort(kids) // document order
		for _, ni := range kids {
			if sub := d.sub[ni]; sub > 0 && sub < len(s.Documents) {
				if _, ok := d.shown(ni); ok {
					if err := visit(sub); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	if len(s.Documents) == 0 {
		return nil, nil
	}
	return out, visit(0)
}

// docFrameOrigin is an in-process iframe's document origin from the DOM
// snapshot, or "" when its document isn't in d.sub (out of process or
// unknown).
func docFrameOrigin(d *dom, ni int) string {
	if di, ok := d.sub[ni]; ok && di > 0 && di < len(d.s.Documents) {
		return frameAddress(d.str(d.s.Documents[di].DocumentURL))
	}
	return ""
}

// textOnly reads a page's text from the DOM snapshot alone, for pages too
// large for the AX tree: text nodes that are laid out, not hidden and not
// zero-size, grouped by block. Without the AX tree there are no controls
// or ARIA names, and aria-hidden text isn't known.
func textOnly(ctx context.Context, d *dom, view [4]float64) ([]item, bool, error) {
	doc := d.doc()
	var out []item
	runs := map[int]*run{}
	var all []*run
	budget := textBudget{left: maxPageText}
	for i, typ := range doc.Nodes.NodeType {
		if i%checkEvery == 0 {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
		}
		if typ != 3 {
			continue
		}
		box, ok := d.shown(i)
		if !ok {
			continue
		}
		if budget.left <= 0 {
			budget.cut = true
			break
		}
		text := d.collapsed(doc.Nodes.NodeValue[i])
		if text == "" {
			continue
		}
		tier := tierRest
		if intersects(box, view) {
			tier = tierViewport
		}
		b := d.block(i)
		r := runs[b]
		if r == nil || out[r.at].tier != tier {
			r = &run{at: len(out)}
			runs[b] = r
			all = append(all, r)
			out = append(out, item{backend: doc.Nodes.BackendNodeID[b], tier: tier})
		}
		budget.add(r, text)
	}
	for _, r := range all {
		out[r.at].text = r.String()
	}
	out = slices.DeleteFunc(out, func(it item) bool { return it.text == "" })
	linkParents(out, d, nil)
	return out, budget.cut || d.cut, nil
}

// maxField caps names and values in a line.
const maxField = 80

// capText cuts s to n characters, marking the cut with "…". It looks at
// no more than n+1 of them, however long s is.
func capText(s string, n int) string {
	if len(s) <= n {
		return s // n bytes are at most n characters
	}
	count, cut := 0, 0
	for i := range s {
		if count == n-1 {
			cut = i
		}
		if count == n {
			return strings.TrimRightFunc(s[:cut], unicode.IsSpace) + "…"
		}
		count++
	}
	return s
}
