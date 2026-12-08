package pagetools

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
)

// What the fake's elements do when acted on.
type behaviour struct {
	cover     *fnode // what's on top of it at its centre
	field     string // an input's type ("text", "date", "checkbox"…); "" for not a field
	checked   bool
	options   []string // a select's options
	selected  string
	onClick   func()
	stealsTo  *fnode // focus moves here after the first character
	unfocused bool   // refuses the focus
	// A file input's multiple and disabled, and the files set on it;
	// control is the input a <label> controls.
	multiple, disabled bool
	files              []string
	control            *fnode
	// quads are its content quads, instead of one from its box.
	quads [][]float64
	// dialog is the title of a dialog open over the page, nil for none.
	dialog *string
	// onHit is called (with the fake locked) before each hit test on it,
	// with how many there have been; it can move it or lift its cover.
	onHit func(hits int)
	// hits counts hit tests on it; centred, scrolls to the middle.
	hits, centred int
}

// tabState of the fake: what has the focus, what was aimed at, and the
// input events, in order.
type fakeInput struct {
	focused  *fnode
	selected bool // everything in the focused field is selected
	aimed    *fnode
	events   []string
	mouse    []mouseEvent // the mouse events, with where they were
	released int          // objects released
	hits     []hitAt      // the hit tests, with where they looked
}

// hitAt is a hit test on a node (by name) at a point in its document's
// viewport.
type hitAt struct {
	name string
	x, y float64
}

type mouseEvent struct {
	typ  string
	x, y float64
}

// node finds a node of tb's page, in its in-process iframes' documents too.
func (fb *fakeBrowser) node(tb *ftab, backend int64) *fnode {
	var found *fnode
	var walk func(n *fnode)
	walk = func(n *fnode) {
		if n.backend == backend {
			found = n
		}
		for _, k := range n.kids {
			walk(k)
		}
		if n.frameDoc != nil {
			walk(n.frameDoc)
		}
	}
	walk(tb.doc)
	return found
}

// frameOrigin is where iframe o's frame's viewport starts in the top
// frame's viewport: its box and inset, and those of the iframes it is in
// (the fake's viewports don't scroll).
func frameOrigin(o *fnode) (x, y float64) {
	for ; o != nil; o = ownerOf(o) {
		x, y = x+o.box[0]+o.inset, y+o.box[1]+o.inset
	}
	return x, y
}

// within says whether node n is in document doc's tree, in its iframes'
// documents too.
func within(n, doc *fnode) bool {
	for n != nil {
		top := n
		for top.parent != nil {
			top = top.parent
		}
		if top == doc {
			return true
		}
		n = top.owner
	}
	return false
}

// ownerOf is the iframe whose document node n is in, nil for the top one.
func ownerOf(n *fnode) *fnode {
	for n.parent != nil {
		n = n.parent
	}
	return n.owner
}

// worldDoc is the document a world is in: the iframe owning it, nil for
// the top document.
func worldDoc(tb *ftab, world string) *fnode {
	rest := strings.TrimPrefix(world, tb.id+"/"+tb.loader)
	id, _, framed := strings.Cut(strings.TrimPrefix(rest, "/"), "@")
	if !framed {
		return nil
	}
	return frameOwner(tb.doc, id)
}

func objID(n *fnode) string { return "obj-" + strconv.FormatInt(n.backend, 10) }
func objBackend(id string) int64 {
	b, _ := strconv.ParseInt(strings.TrimPrefix(id, "obj-"), 10, 64)
	return b
}

// topmostIn is the last-drawn node in n's subtree (n included) whose box
// holds (x, y), nil if none does.
func topmostIn(n *fnode, x, y float64) *fnode {
	var hit *fnode
	if b := n.box; !strings.HasPrefix(n.tag, "#") && b != nil && x >= b[0] && x < b[0]+b[2] && y >= b[1] && y < b[1]+b[3] {
		hit = n
	}
	for _, k := range n.kids {
		if h := topmostIn(k, x, y); h != nil {
			hit = h
		}
	}
	return hit
}

// ownControl is the fake's version of jsHitTest's control test.
func ownControl(n *fnode) bool {
	switch n.tag {
	case "a", "button", "input", "select", "textarea", "summary":
		return true
	}
	return n.role == "button" || n.role == "link"
}

func value(v any) map[string]any {
	return map[string]any{"result": map[string]any{"type": "object", "value": v}}
}
func nodeObj(n *fnode) map[string]any {
	return map[string]any{"result": map[string]any{"type": "object", "subtype": "node", "objectId": objID(n)}}
}

// dom answers the DOM, Accessibility and Input methods act uses.
func (fb *fakeBrowser) dom(tb *ftab, m cdptest.Message, p map[string]any) (any, bool, error) {
	in := fb.input(tb)
	backend := func() *fnode {
		if b, ok := p["backendNodeId"].(float64); ok {
			return fb.node(tb, int64(b))
		}
		if id, ok := p["objectId"].(string); ok {
			return fb.node(tb, objBackend(id))
		}
		return nil
	}
	gone := cdptest.Error{Message: "No node with given id found"}
	switch m.Method {
	case "DOM.resolveNode":
		n := backend()
		if n == nil {
			return nil, true, gone
		}
		return map[string]any{"object": map[string]any{"type": "object", "subtype": "node", "objectId": objID(n)}}, true, nil
	case "DOM.describeNode":
		n := backend()
		if n == nil {
			return nil, true, gone
		}
		node := map[string]any{"backendNodeId": n.backend, "nodeName": strings.ToUpper(n.tag), "attributes": append([]string{}, n.attrs...)}
		if n.tag == "iframe" || n.tag == "frame" {
			node["frameId"] = frameID(n)
			if n.docURL != "" {
				node["contentDocument"] = map[string]any{"nodeName": "#document", "documentURL": n.docURL}
			}
		}
		return map[string]any{"node": node}, true, nil
	case "Accessibility.getPartialAXTree":
		n := backend()
		if n == nil {
			return nil, true, gone
		}
		return map[string]any{"nodes": []any{map[string]any{"nodeId": "1", "ignored": n.role == "", "role": map[string]any{"value": n.role}, "name": map[string]any{"value": n.name}}}}, true, nil
	case "DOM.scrollIntoViewIfNeeded":
		if backend() == nil {
			return nil, true, gone
		}
		return nil, true, nil
	case "DOM.getContentQuads":
		n := backend()
		if n == nil || n.box == nil {
			return nil, true, cdptest.Error{Message: "Could not compute content quads."}
		}
		b := *n.box
		in.aimed = n
		if bh := fb.behave[n]; bh != nil && bh.quads != nil {
			return map[string]any{"quads": bh.quads}, true, nil
		}
		// In the top frame's viewport, as Chromium gives an iframe's nodes'.
		ox, oy := frameOrigin(ownerOf(n))
		b[0], b[1] = b[0]+ox, b[1]+oy
		return map[string]any{"quads": [][]float64{{b[0], b[1], b[0] + b[2], b[1], b[0] + b[2], b[1] + b[3], b[0], b[1] + b[3]}}}, true, nil
	case "DOM.focus":
		n := backend()
		if n == nil {
			return nil, true, gone
		}
		if bh := fb.behave[n]; bh == nil || !bh.unfocused {
			in.focused, in.selected = n, false
		}
		return nil, true, nil
	case "Runtime.callFunctionOn":
		n := fb.node(tb, objBackend(p["objectId"].(string)))
		if n == nil {
			return nil, true, cdptest.Error{Message: "Could not find object with given id"}
		}
		if fn, _ := p["functionDeclaration"].(string); !strings.Contains(fn, "/*bp:") {
			// The helper's check that the node is in the world: the
			// world's global must still be this document's.
			as, _ := p["arguments"].([]any)
			if len(as) != 1 {
				return nil, true, cdptest.Error{Message: "fake: unexpected function " + fn}
			}
			g, _ := as[0].(map[string]any)["objectId"].(string)
			if !strings.Contains(g, "/"+tb.id+"/"+tb.loader) || strings.HasSuffix(g, "/main") {
				return nil, true, cdptest.Error{Message: "Argument should belong to the same JavaScript world as target object"}
			}
			// A node is resolved in its own document's world only.
			if parts := strings.SplitN(g, "/", 3); len(parts) == 3 && (!fb.worldLive(tb, parts[2]) || worldDoc(tb, parts[2]) != ownerOf(n)) {
				return nil, true, cdptest.Error{Message: "Argument should belong to the same JavaScript world as target object"}
			}
			return value(true), true, nil
		}
		return fb.function(tb, n, p)
	case "Input.dispatchMouseEvent":
		typ := p["type"].(string)
		at := ""
		if in.aimed != nil {
			at = in.aimed.name
		}
		in.events = append(in.events, typ+" "+at)
		x, _ := p["x"].(float64)
		y, _ := p["y"].(float64)
		in.mouse = append(in.mouse, mouseEvent{typ, x, y})
		if fb.onInput != nil {
			fb.onInput(typ)
		}
		if typ == "mouseReleased" && in.aimed != nil {
			fb.clickOn(tb, in.aimed)
		}
		return nil, true, nil
	case "Input.dispatchKeyEvent":
		typ := p["type"].(string)
		key, _ := p["key"].(string)
		in.events = append(in.events, typ+" "+key)
		if fb.onInput != nil {
			fb.onInput(typ)
		}
		if cmds, ok := p["commands"].([]any); ok && len(cmds) > 0 && cmds[0] == "selectAll" {
			in.selected = true
		}
		switch {
		case typ == "char":
			fb.typeText(tb, p["text"].(string))
		case typ == "rawKeyDown" && key == "Backspace" && in.focused != nil && in.focused.value != nil:
			if in.selected {
				*in.focused.value = ""
			}
		}
		return nil, true, nil
	case "Runtime.releaseObject":
		in.released++
		return nil, true, nil
	case "Input.insertText":
		in.events = append(in.events, "insertText")
		fb.typeText(tb, p["text"].(string))
		return nil, true, nil
	case "DOM.setFileInputFiles":
		n := backend()
		if n == nil {
			return nil, true, gone
		}
		bh := fb.behave[n]
		if bh == nil || bh.field != "file" {
			return nil, true, cdptest.Error{Message: "Node is not a file input element"}
		}
		bh.files = nil
		fs, _ := p["files"].([]any)
		for _, f := range fs {
			bh.files = append(bh.files, f.(string))
		}
		in.events = append(in.events, "setFileInputFiles "+n.name)
		return nil, true, nil
	}
	return nil, false, nil
}

func (fb *fakeBrowser) typeText(tb *ftab, s string) {
	in := fb.input(tb)
	f := in.focused
	if f == nil {
		return
	}
	if f.value == nil {
		f.value = new("")
	}
	if in.selected {
		*f.value, in.selected = "", false
	}
	*f.value += s
	if bh := fb.behave[f]; bh != nil && bh.stealsTo != nil {
		in.focused = bh.stealsTo
	}
}

func (fb *fakeBrowser) clickOn(tb *ftab, n *fnode) {
	bh := fb.behave[n]
	if bh == nil {
		return
	}
	if bh.field == "checkbox" {
		bh.checked = !bh.checked
	}
	if bh.onClick != nil {
		bh.onClick()
	}
}

func (fb *fakeBrowser) input(tb *ftab) *fakeInput {
	if fb.inputs == nil {
		fb.inputs = map[*ftab]*fakeInput{}
	}
	if fb.inputs[tb] == nil {
		fb.inputs[tb] = &fakeInput{}
	}
	return fb.inputs[tb]
}

// function runs one of act's isolated-world scripts, by its marker.
func (fb *fakeBrowser) function(tb *ftab, n *fnode, p map[string]any) (any, bool, error) {
	fn := p["functionDeclaration"].(string)
	var args []any
	if as, ok := p["arguments"].([]any); ok {
		for _, a := range as {
			args = append(args, a.(map[string]any)["value"])
		}
	}
	bh := fb.behave[n]
	if bh == nil {
		bh = &behaviour{}
	}
	in := fb.input(tb)
	marker := fn[strings.Index(fn, "/*bp:")+5 : strings.Index(fn, "*/")]
	if fb.onFunction != nil {
		fb.onFunction(marker)
	}
	switch marker {
	case "connected":
		return value(!fb.removed[n]), true, nil
	case "hittest":
		if len(args) >= 2 {
			in.hits = append(in.hits, hitAt{n.name, args[0].(float64), args[1].(float64)})
		}
		bh.hits++
		if bh.onHit != nil {
			bh.onHit(bh.hits)
		}
		if bh.cover != nil {
			return nodeObj(bh.cover), true, nil
		}
		// The strict test, for a scattered point: a control inside the
		// element, topmost there, is "nested".
		if len(args) == 3 && args[2] == true {
			if hit := topmostIn(n, args[0].(float64), args[1].(float64)); hit != nil && hit != n && ownControl(hit) {
				return map[string]any{"result": map[string]any{"type": "string", "value": "nested"}}, true, nil
			}
		}
		return map[string]any{"result": map[string]any{"type": "boolean", "value": true}}, true, nil
	case "centre":
		bh.centred++
		return map[string]any{"result": map[string]any{"type": "undefined"}}, true, nil
	case "dialog":
		if bh.dialog == nil {
			return map[string]any{"result": map[string]any{"type": "object", "subtype": "null", "value": nil}}, true, nil
		}
		return value(*bh.dialog), true, nil
	case "focused":
		// An iframe is its document's active element while the focus is
		// in its frame.
		return value(in.focused == n || n.frameDoc != nil && in.focused != nil && within(in.focused, n.frameDoc)), true, nil
	case "frameorigin":
		return value(map[string]any{"x": n.box[0] + n.inset, "y": n.box[1] + n.inset}), true, nil
	case "active":
		if in.focused == nil {
			return map[string]any{"result": map[string]any{"type": "object", "subtype": "null", "value": nil}}, true, nil
		}
		return nodeObj(in.focused), true, nil
	case "field":
		var checked any
		if bh.field == "checkbox" || bh.field == "radio" {
			checked = bh.checked
		}
		tag := n.tag
		typ := bh.field
		if len(bh.options) > 0 {
			tag, typ = "select", ""
		}
		return value(map[string]any{"tag": tag, "type": typ, "editable": false, "disabled": false, "checked": checked, "file": typ == "file"}), true, nil
	case "select":
		want := args[0].(string)
		for _, o := range bh.options {
			if o == want {
				bh.selected = o
				return value(map[string]any{"text": o}), true, nil
			}
		}
		return value(map[string]any{"error": "no option", "options": bh.options}), true, nil
	case "fileinput":
		if bh.field == "file" {
			return nodeObj(n), true, nil
		}
		if c := bh.control; n.tag == "label" && c != nil && fb.behave[c] != nil && fb.behave[c].field == "file" {
			return nodeObj(c), true, nil
		}
		return map[string]any{"result": map[string]any{"type": "object", "subtype": "null", "value": nil}}, true, nil
	case "fileinfo":
		return value(map[string]any{"multiple": bh.multiple, "disabled": bh.disabled, "count": len(bh.files)}), true, nil
	case "visible":
		return value(!fb.removed[n] && n.box != nil && (*n.box)[2] > 0), true, nil
	}
	return nil, true, cdptest.Error{Message: "fake: unknown function " + marker}
}

var _ = json.Marshal

// frameID is the frame ID of an iframe's document, and the target ID of
// one out of process, as in Chromium.
func frameID(n *fnode) string { return "FR-" + strconv.FormatInt(n.backend, 10) }
