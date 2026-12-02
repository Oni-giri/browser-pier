package visualtree

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
)

// textTree is a page: a heading, a paragraph with a link in it, a hidden
// one, two buttons, and fields whose values the reader sends.
func textTree() *Tree {
	const seen = 1<<stateVisible | 1<<stateShowing
	four := 4321.0
	return &Tree{Nodes: []Node{
		{Parent: -1, Role: roleHeading, States: seen, Name: "Part 3", Kids: 1, Display: "block"}, // 0
		{Parent: 0, Role: roleStatic, States: seen, Name: "Part 3"},
		{Parent: -1, Role: roleParagraph, States: seen, Display: "block"}, // 2
		{Parent: 2, Role: roleStatic, States: seen, Name: "Are you  "},
		{Parent: 2, Role: roleLink, States: seen, Name: "still here", Display: "inline"}, // 4
		{Parent: 4, Role: roleStatic, States: seen, Name: "never read twice"},
		{Parent: 2, Role: roleStatic, States: seen, Name: "?"},
		{Parent: -1, Role: roleParagraph, States: 0},                   // 7, hidden
		{Parent: 7, Role: roleStatic, States: 0, Name: "hidden words"}, // as Chromium has a hidden element's own text
		{Parent: -1, Role: rolePushButton, States: seen, Name: "Yes"},
		{Parent: -1, Role: rolePushButton, States: seen, Name: "No"},
		{Parent: -1, Role: roleEntry, States: seen, Name: "Card", Text: "field-value"}, // 11
		{Parent: 11, Role: roleStatic, States: seen, Name: "field-value"},
		{Parent: -1, Role: rolePasswordText, States: seen, Name: "Password", Text: "password-value"}, // 13
		{Parent: 13, Role: roleStatic, States: seen, Name: "password-value"},
		{Parent: -1, Role: roleSpinButton, States: seen, Name: "Code", Value: &four},
	}}
}

func TestPageText(t *testing.T) {
	page, cut := pageText(textTree())
	for _, c := range []struct {
		text string
		want bool
	}{
		{"are you still here?", true}, {"part 3", true}, {"yes", true}, {"card", true}, {"password", true},
		{"yesno", false}, {"yes no", false}, {"part 3 are", false}, {"hidden words", false}, {"never read twice", false},
		{"field-value", false}, {"password-value", false}, {"4321", false},
	} {
		if got := strings.Contains(page, c.text); got != c.want {
			t.Errorf("%q: found %v, want %v in %q", c.text, got, c.want, page)
		}
	}
	if cut {
		t.Error("it says it is cut")
	}
}

// el is an element of a page's tree, or with no kids and text's role, text.
type el struct {
	role    uint32
	display string
	name    string
	kids    []el
	hidden  bool
	defunct bool
	cut     bool
}

func txt(s string) el { return el{role: roleStatic, name: s} }

// hid is an element with visibility: hidden, and hidTxt text in one.
func hid(display string, kids ...el) el {
	return el{role: roleSection, display: display, hidden: true, kids: kids}
}

func hidTxt(s string) el { return el{role: roleStatic, name: s, hidden: true} }

func tag(role uint32, display string, kids ...el) el {
	return el{role: role, display: display, kids: kids}
}

// block is a p, and section what a div and a span with an id both are.
func block(kids ...el) el   { return tag(roleParagraph, "block", kids...) }
func section(kids ...el) el { return tag(roleSection, "block", kids...) }

// frame is an iframe and its document.
func frame(kids ...el) el {
	return tag(roleInternalFrame, "inline", tag(roleDocumentWeb, "", kids...))
}

func treeOf(els ...el) *Tree {
	t := &Tree{Whole: true, Doc: Doc{App: ":1.0", ID: "/doc/7"}}
	var add func(parent int, els []el)
	add = func(parent int, els []el) {
		for _, e := range els {
			nd := Node{Parent: parent, Role: e.role, Display: e.display, Name: e.name, Kids: len(e.kids), NameCut: e.cut, States: 1 << stateVisible}
			if e.hidden {
				nd.States = 0
			}
			if e.defunct {
				nd.States |= 1 << stateDefunct
			}
			t.Nodes = append(t.Nodes, nd)
			add(len(t.Nodes)-1, e.kids)
		}
	}
	add(-1, els)
	return t
}

// find is what Find says of text in t.
func find(t *testing.T, tree *Tree, text string) (found, complete bool) {
	t.Helper()
	sock := cdptest.Serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(tree) }))
	got, err := Find(context.Background(), sock, []string{text})
	if err != nil || len(got.Texts) != 1 {
		t.Fatalf("%+v, %v", got, err)
	}
	return got.Texts[0], got.Complete
}

// Text runs on through inline elements, however the tree has them, and
// never out of a block, a list item, a cell or a frame. The shapes are
// Chromium's own (TestTextRunsOnAsThePageShowsIt reads them from it).
func TestTextRunsOn(t *testing.T) {
	const want = "still here"
	const yes, no = true, false
	inline := func(role uint32) el { return tag(role, "inline", txt("still")) }
	for name, c := range map[string]struct {
		els  []el
		want bool
	}{
		"one text":                    {[]el{block(txt("Are you still here?"))}, yes},
		"b, span: no element":         {[]el{block(txt("Are you "), txt("still"), txt(" here?"))}, yes},
		"em, mark, code: text's role": {[]el{block(txt("Are you "), inline(roleStatic), txt(" here?"))}, yes},
		"a span with an id":           {[]el{block(txt("Are you "), inline(roleSection), txt(" here?"))}, yes},
		"del, ins, a role of its own": {[]el{block(txt("Are you "), inline(125), txt(" here?"))}, yes},
		"nested":                      {[]el{block(txt("Are "), tag(roleStatic, "inline", txt("you "), tag(roleStatic, "inline", txt("still"))), txt(" here?"))}, yes},
		"a link":                      {[]el{block(txt("Are you "), el{role: roleLink, display: "inline", name: "still", kids: []el{txt("still")}}, txt(" here?"))}, yes},
		"an inline block":             {[]el{block(tag(roleSection, "inline-block", txt("still")), txt(" here?"))}, yes},
		"an image between":            {[]el{block(txt("still "), el{role: roleImage, display: "inline", name: "alt"}, txt("here?"))}, yes},
		"a line break":                {[]el{block(txt("still"), txt("\n"), txt("here?"))}, yes},
		"hidden text between":         {[]el{block(txt("still "), el{role: roleSection, display: "block", hidden: true, kids: []el{hidTxt("x")}}, txt("here?"))}, yes},

		"split within a word":               {[]el{block(txt("sti"), txt("ll here?"))}, yes},
		"split in one by an inline element": {[]el{block(txt("sti"), tag(roleStatic, "inline", txt("ll")), txt(" here?"))}, yes},
		"a word's end in an inline element": {[]el{block(txt("still her"), tag(roleStatic, "inline", txt("e")))}, yes},
		"a display not read":                {[]el{block(txt("still "), tag(roleSection, "", txt("here?")))}, yes},

		"blocks":                              {[]el{block(txt("Are you still ")), block(txt(" here?"))}, no},
		"a block in text":                     {[]el{section(txt("still "), section(txt("in between")), txt(" here?"))}, no},
		"text, then a block":                  {[]el{section(txt("still "), section(txt("here?")))}, no},
		"a block, then text":                  {[]el{section(section(txt("still ")), txt("here?"))}, no},
		"an empty block":                      {[]el{section(txt("still "), section(), txt("here?"))}, no},
		"a block in an inline element":        {[]el{tag(roleStatic, "inline", txt("still "), section(txt("here?")))}, no},
		"an em shown as a block":              {[]el{section(txt("still "), tag(roleStatic, "block", txt("here?")))}, no},
		"a link shown as a block":             {[]el{section(txt("still "), el{role: roleLink, display: "block", name: "here?"})}, no},
		"list items":                          {[]el{tag(roleList, "block", tag(roleListItem, "list-item", txt("still ")), tag(roleListItem, "list-item", txt("here?")))}, no},
		"inline list items":                   {[]el{tag(roleList, "block", tag(roleListItem, "inline", txt("still ")), tag(roleListItem, "inline", txt("here?")))}, no},
		"layout cells":                        {[]el{tag(roleSection, "table-row", tag(roleSection, "table-cell", txt("still ")), tag(roleSection, "table-cell", txt("here?")))}, no},
		"inline cells":                        {[]el{block(tag(roleTableCell, "inline", txt("still ")), tag(roleTableCell, "inline", txt("here?")))}, no},
		"an inline column header":             {[]el{block(tag(roleColumnHeader, "inline", txt("still ")), txt("here?"))}, no},
		"an inline row header":                {[]el{block(tag(roleRowHeader, "inline", txt("still ")), txt("here?"))}, no},
		"controls":                            {[]el{block(el{role: rolePushButton, display: "inline-block", name: "still "}, el{role: rolePushButton, display: "inline-block", name: " here"})}, no},
		"blocks with no element of their own": {[]el{txt("Are you still"), txt("here?")}, no},
		"a name that isn't text":              {[]el{block(el{role: roleStatic, display: "inline", name: "still here", kids: []el{txt("abbr")}})}, no},
		"a field's value":                     {[]el{block(txt("still "), el{role: roleEntry, display: "inline-block", kids: []el{txt("here?")}})}, no},
		"text in a control":                   {[]el{{role: rolePushButton, display: "inline-block", name: "Go", kids: []el{section(txt("still here"))}}}, no},
		"a defunct element":                   {[]el{block(el{role: roleStatic, name: "still here", defunct: true})}, no},
		"in a defunct element":                {[]el{{role: roleSection, display: "block", defunct: true, kids: []el{section(txt("still here"))}}}, no},

		// visibility: hidden, which what is in it can undo for itself.
		"visible in a hidden element":      {[]el{hid("block", section(block(txt("Are you "), txt("still"), txt(" here?"))))}, yes},
		"visible, deep in hidden elements": {[]el{hid("block", hid("block", hid("inline", section(txt("still here")))))}, yes},
		"a control in a hidden element":    {[]el{hid("block", el{role: rolePushButton, display: "inline-block", name: "Still here"})}, yes},
		"visible in a hidden frame":        {[]el{{role: roleInternalFrame, display: "inline", hidden: true, kids: []el{tag(roleDocumentWeb, "", txt("still here"))}}}, yes},
		// A plain b or span that is visible has no object: its text is the
		// hidden element's, and says itself that it is visible.
		"visible in a hidden element, with no object between": {[]el{hid("block", txt("still here"))}, yes},
		"hidden text":                        {[]el{hid("block", hidTxt("still here"))}, no},
		"hidden text in a visible element":   {[]el{section(hidTxt("still here"))}, no},
		"hidden in visible in hidden":        {[]el{hid("block", section(txt("Are you"), hid("inline", hidTxt("still here"))))}, no},
		"visible in defunct in hidden":       {[]el{hid("block", el{role: roleSection, defunct: true, kids: []el{section(txt("still here"))}})}, no},
		"a hidden control's name":            {[]el{{role: rolePushButton, display: "inline-block", name: "still here", hidden: true}}, no},
		"text in a hidden control":           {[]el{{role: rolePushButton, display: "inline-block", name: "Go", hidden: true, kids: []el{txt("still here")}}}, no},
		"a field's value in hidden elements": {[]el{hid("block", el{role: roleEntry, display: "inline-block", kids: []el{section(txt("still here"))}})}, no},
		"a hidden field's value":             {[]el{{role: rolePasswordText, display: "inline-block", hidden: true, kids: []el{txt("still here")}}}, no},
		"a closed list's options":            {[]el{{role: roleComboBox, display: "inline-block", kids: []el{{role: 33, hidden: true, kids: []el{{role: roleMenuItem, name: "still here"}}}}}}, no},
		"text and what a hidden block has":   {[]el{section(txt("still "), hid("block", tag(roleStatic, "inline", txt("here?"))))}, no},
		"what a hidden block has, and text":  {[]el{section(hid("block", tag(roleStatic, "inline", txt("still "))), txt("here?"))}, no},
		"visible in a hidden inline element": {[]el{section(txt("still "), hid("inline", tag(roleStatic, "inline", txt("here?"))))}, yes},
		"a hidden block with nothing in it":  {[]el{block(txt("still "), hid("block", hidTxt("x")), txt("here?"))}, yes},

		"text and a frame's":                {[]el{block(txt("still "), frame(txt("here?")))}, no},
		"a frame's and text":                {[]el{block(frame(txt("still ")), txt("here?"))}, no},
		"two frames'":                       {[]el{block(frame(txt("still ")), frame(txt("here?")))}, no},
		"text around a frame":               {[]el{block(txt("still "), frame(), txt("here?"))}, no},
		"in a frame":                        {[]el{section(frame(block(txt("Are you "), txt("still"), txt(" here?"))))}, yes},
		"in a frame's frame":                {[]el{section(frame(section(frame(txt("still here")))))}, yes},
		"in an object or embed":             {[]el{section(tag(78, "inline", tag(roleDocumentWeb, "", txt("still here"))))}, yes},
		"a control in a frame":              {[]el{section(frame(el{role: rolePushButton, display: "inline-block", name: "Still here"}))}, yes},
		"a frame of no document":            {[]el{section(tag(roleInternalFrame, "inline", txt("still here")))}, yes},
		"in a role=document or application": {[]el{tag(82, "block", txt("not it")), tag(78, "block", txt("still here"))}, yes},
	} {
		if got, complete := find(t, treeOf(c.els...), want); got != c.want || !complete {
			t.Errorf("%s: %v, complete %v, want %v", name, got, complete, c.want)
		}
	}
}

// However many modal elements are open, a look at a whole page is
// complete: one without the text re-arms a watch for it, so the next
// pop-up is told of. The text is found in one as anywhere.
func TestOpenModalsLeaveALookComplete(t *testing.T) {
	for _, text := range []string{"still here", "other words"} {
		tree := treeOf(section(txt(text)))
		tree.Nodes[0].Role = roleDialog
		for range 20 {
			tree.Nodes = append(tree.Nodes, Node{Parent: -1, Role: roleDialog, Display: "block"})
		}
		for i := range tree.Nodes {
			if tree.Nodes[i].Role == roleDialog {
				tree.Nodes[i].States = 1<<stateVisible | 1<<stateModal
			}
		}
		if got, complete := find(t, tree, "still here"); got != (text == "still here") || !complete {
			t.Errorf("%q: found %v, complete %v", text, got, complete)
		}
	}
}

// A no-break space between two texts is a space.
func TestANoBreakSpaceIsASpace(t *testing.T) {
	if got, _ := find(t, treeOf(txt("still\u00a0"), txt("here")), "still here"); !got {
		t.Error("not found")
	}
}

// Text cut short is there as far as it goes, but what isn't found may be
// in the rest: the look isn't whole. A name that isn't text doesn't count.
func TestCutText(t *testing.T) {
	cut := func(e el) el { e.cut = true; return e }
	for name, c := range map[string]struct {
		els      []el
		complete bool
	}{
		"none":              {[]el{block(txt("still here"))}, true},
		"a text":            {[]el{block(txt("still here")), block(cut(txt("long")))}, false},
		"the text":          {[]el{block(cut(txt("still here and")))}, false},
		"a control's name":  {[]el{block(txt("still here")), cut(el{role: rolePushButton, name: "long"})}, false},
		"a frame's text":    {[]el{block(txt("still here")), frame(cut(txt("long")))}, false},
		"a block's name":    {[]el{cut(section(txt("still here")))}, true},
		"hidden text":       {[]el{block(txt("still here")), {role: roleStatic, name: "x", hidden: true, cut: true}}, true},
		"text in a control": {[]el{block(txt("still here")), {role: rolePushButton, name: "x", kids: []el{cut(txt("long"))}}}, true},
	} {
		got, complete := find(t, treeOf(c.els...), "still here")
		if !got || complete != c.complete {
			t.Errorf("%s: %v, complete %v, want %v", name, got, complete, c.complete)
		}
	}
}

// Find says whether each text is there, whether what isn't is known not
// to be (only from a read the browser says was of the whole of one
// document), and which document that was.
func TestFind(t *testing.T) {
	for _, c := range []struct {
		name         string
		change       func(*Tree)
		ok, complete bool
	}{
		{"whole", func(tr *Tree) { tr.Whole = true }, true, true},
		{"not said to be whole", func(*Tree) {}, true, false},
		{"cut", func(tr *Tree) { tr.Cut, tr.Whole = "nodes", true }, true, false},
		{"no document", func(tr *Tree) { tr.Doc.ID, tr.Whole = "", true }, false, false},
		{"no application", func(tr *Tree) { tr.Doc.App, tr.Whole = "", true }, false, false},
	} {
		tree := textTree()
		tree.Doc.App, tree.Doc.ID = ":1.0", "/doc/7"
		c.change(tree)
		sock := cdptest.Serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.RequestURI() != "/tree?verify=1" {
				t.Errorf("%s asked for %s", c.name, r.URL)
			}
			_ = json.NewEncoder(w).Encode(tree)
		}))
		got, err := Find(context.Background(), sock, []string{"YOU   still here", "gone", "￼", "field-value"})
		if (err == nil) != c.ok || got.Complete != c.complete {
			t.Errorf("%s: %+v, %v", c.name, got, err)
		}
		if c.ok && (got.Doc != ":1.0 /doc/7" || !slices.Equal(got.Texts, []bool{true, false, false, false})) {
			t.Errorf("%s: %+v", c.name, got)
		}
	}
	sock := cdptest.Serve(t, http.NotFoundHandler())
	if got, err := Find(context.Background(), sock, []string{"x"}); err == nil || got.Complete {
		t.Errorf("no tree: %+v, %v", got, err)
	}
}

// A snapshot reads the tree as it always has: only Find asks the reader
// to verify its read.
func TestSnapshotsDoNotAskForAVerifiedRead(t *testing.T) {
	var asked []string
	sock := cdptest.Serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.RequestURI())
		_ = json.NewEncoder(w).Encode(textTree())
	}))
	if _, err := (reader{sock}).read(context.Background()); err != nil || !slices.Equal(asked, []string{"/tree"}) {
		t.Errorf("asked for %v, %v", asked, err)
	}
}

// Text that looks like markup is found as the page shows it, whole or in
// part, though a "<!", "<?" or "</" is written otherwise for agents to
// read (fence.DefuseMarkup): Find only compares the text.
func TestFindsTextThatLooksLikeMarkup(t *testing.T) {
	const seen = 1<<stateVisible | 1<<stateShowing
	tree := &Tree{Whole: true, Doc: Doc{App: ":1.0", ID: "/doc/7"}, Nodes: []Node{
		{Parent: -1, Role: roleParagraph, States: seen, Kids: 2, Display: "block"},
		{Parent: 0, Role: roleStatic, States: seen, Name: "Wait <"},
		{Parent: 0, Role: roleStatic, States: seen, Name: "!-- now --> <\u200b?go?> </b>"},
	}}
	sock := cdptest.Serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(tree)
	}))
	texts := []string{"Wait <!-- now", "!-- now -->", "<!", "<?go", "?go?>", "</b>", "/b>", "<\u200b/b>"}
	got, err := Find(context.Background(), sock, texts)
	if err != nil || len(got.Texts) != len(texts) || !got.Complete {
		t.Fatalf("%+v, %v", got, err)
	}
	for i, text := range texts {
		if !got.Texts[i] {
			t.Errorf("%q wasn't found", text)
		}
	}
}
