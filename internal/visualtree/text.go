package visualtree

import (
	"context"
	"net/http"
	"strings"
)

// Found is what Find found.
type Found struct {
	// Texts says of each text, in order, whether the page has it, its
	// frames included. It may only look as if it does: the tree doesn't
	// always say whether two pieces of text run on (liner).
	Texts []bool
	// Complete: the read was of the whole of one document, with none of
	// its text cut, so a text not found isn't in its tree. It may still be
	// on the screen: a page can hide text from its tree, as a modal dialog
	// does what is behind it. One found is there either way. A page may
	// still be loading: nothing on the bus says so.
	Complete bool
	// Doc is the document read, the object refs belong to (refKey): a
	// reload or navigation makes another, and nothing a page does within
	// one changes it. It is only for comparing.
	Doc string
}

// Find looks for texts, ignoring case and how their spaces run, in the
// text of the page in front of the browser whose control socket is sock:
// what a text watch asks in Visual mode (PROJ-214).
//
// It returns only whether each is there, never what the page says. Like
// innerText, the page's text has no field's value, so a watch can't be
// used to guess one that visual_snapshot shows as [filled]: of a control,
// only its name is text. It takes no lease: its caller holds a probe, and
// ctx ends the read.
func Find(ctx context.Context, sock string, texts []string) (Found, error) {
	t, err := reader{sock}.readVerified(ctx)
	if err != nil {
		return Found{}, err
	}
	if t.Doc.App == "" || t.Doc.ID == "" {
		return Found{}, &ReadError{Status: http.StatusBadGateway, Msg: "the browser didn't say which page it read"}
	}
	page, cut := pageText(t)
	out := Found{Complete: t.Whole && t.Cut == "" && !cut, Doc: t.Doc.App + " " + t.Doc.ID}
	for _, text := range texts {
		want := strings.ToLower(clean(text))
		out.Texts = append(out.Texts, want != "" && strings.Contains(page, want))
	}
	return out, nil
}

// inline is how an element is displayed if its text runs on with what is
// around it, as innerText has it. What it holds may still not.
var inline = map[string]bool{"inline": true, "inline-block": true, "inline-flex": true, "inline-grid": true, "inline-table": true,
	"contents": true, "ruby": true}

// apart are the roles whose text never runs on with what is around it,
// however they are displayed. A frame is an internal frame, an object or
// an embed, each holding its document, which is a document web: only a
// real one is, and no ARIA role makes one.
var apart = map[uint32]bool{roleInternalFrame: true, roleDocumentWeb: true, roleListItem: true,
	roleTableCell: true, roleColumnHeader: true, roleRowHeader: true}

// liner makes lines of the pieces of a page's text, in order: a block, an
// element that isn't inline, starts a line and ends one, and what is in
// none but the same block runs on, inline elements, links and buttons
// among it, but for two controls in a row ("Yes", "No").
//
// Two things the tree doesn't say. Some elements aren't in it, and their
// text is their parent's: a plain span or b, which seldom makes a line, but
// may be displayed as a block, and a block that only holds others besides
// its text. And how an element is displayed, if that couldn't be read.
// What may run on does: missing a pop-up is worse than finding a text that
// only looks joined.
type liner struct {
	lines []string
	run   strings.Builder
	// block and control are the last piece's: the block it is in, and
	// whether it is a control's name.
	block   int
	control bool
}

func (l *liner) end() {
	if s := clean(l.run.String()); s != "" {
		l.lines = append(l.lines, strings.ToLower(s))
	}
	l.run.Reset()
}

func (l *liner) add(name string, block int, control bool) {
	if name == "" {
		return
	}
	if block != l.block || (control && l.control) {
		l.end()
	}
	l.run.WriteString(name)
	l.block, l.control = block, control
}

func (l *liner) text() string {
	l.end()
	return strings.Join(l.lines, "\n")
}

// pageText is the page's text, its frames' among it: that of its text nodes
// that aren't hidden nor in a control, and its controls' names. Each says
// itself whether it is hidden: what is in an element with visibility:
// hidden can be visible, as a pop-up in a hidden layer is. It is in
// lower case, its spaces collapsed, one line for each run of it (liner).
// cut: a piece of it is cut short, so more may be there.
func pageText(t *Tree) (text string, cut bool) {
	nodes := t.Nodes
	type in struct {
		gone    bool // defunct, or in something that is
		control bool // in a control, whose name stands for it
		block   int  // the block it is in, or is
	}
	at := make([]in, len(nodes))
	var l liner
	for i, nd := range nodes {
		n := in{block: -1}
		if p := nd.Parent; p >= 0 && p < i {
			n = at[p]
			_, is := controlRoles[nodes[p].Role]
			n.control = n.control || is
		}
		n.gone = n.gone || has(nd.States, stateDefunct)
		if n.gone || n.control {
			at[i] = n
			continue
		}
		visible := has(nd.States, stateVisible)
		_, isControl := controlRoles[nd.Role]
		// An inline element can have text's role too (em, code): it has
		// children, and any name of its own isn't text (an abbr's title).
		isText := nd.Role == roleStatic && nd.Kids == 0
		if !isText && (apart[nd.Role] || nd.Display != "" && !inline[nd.Display]) {
			n.block = i
			if visible { // else only what is visible in it is apart
				l.end()
			}
		}
		at[i] = n
		if !visible || !isText && !isControl {
			continue
		}
		cut = cut || nd.NameCut
		l.add(nd.Name, n.block, isControl)
	}
	return l.text(), cut
}
