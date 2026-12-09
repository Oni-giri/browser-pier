package visualtree

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

func TestParseElement(t *testing.T) {
	for _, c := range []struct {
		in   string
		want Element
		err  string
	}{
		{`role=button`, Element{role: "button"}, ""},
		{` role=Button[name="Save  Draft…"] `, Element{role: "button", name: "save draft", hasName: true}, ""},
		{`role=link[name*='Next']`, Element{role: "link", name: "next", hasName: true}, ""},
		{`role=img`, Element{role: "image"}, ""},
		{`role=button[name="Say \"hi\" …"]`, Element{role: "button", name: `say "hi"`, hasName: true}, ""},
		{`role=link[name='it\'s']`, Element{role: "link", name: "it's", hasName: true}, ""},
		{`role=button[name="a\"]`, Element{}, "in Visual mode, want role="},
		{`role=dialog`, Element{role: "dialog"}, ""},
		{`role=generic`, Element{}, "role=generic isn't for Visual mode"},
		{`role=generic[name="x"]`, Element{}, "role=generic isn't for Visual mode"},
		{`text=Save`, Element{}, "in Visual mode, want role="},
		{`role=button >> nth=1`, Element{}, "in Visual mode, want role="},
		{`role=button[name="x"] >> nth=0`, Element{}, "in Visual mode, want role="},
		{`role=button[name=x]`, Element{}, "in Visual mode, want role="},
		{`role=button[name="x"`, Element{}, "in Visual mode, want role="},
		{`role=row`, Element{}, "in Visual mode, want role="},
	} {
		got, err := ParseElement(c.in)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%q: %v, want %q", c.in, err, c.err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%q: %+v, %v; want %+v", c.in, got, err, c.want)
		}
	}
	if err := CheckElement(profiles.ModeAPI, "role=generic"); err != nil {
		t.Errorf("API mode's targets are the page tools' to check: %v", err)
	}
	if err := CheckElement(profiles.ModeVisual, "role=generic"); err == nil {
		t.Error("Visual mode takes role=generic")
	}
}

func elements(t *testing.T, tree *Tree, targets ...string) sessions.ElementsSeen {
	t.Helper()
	var asked []string
	sock := cdptest.Serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.RequestURI())
		_ = json.NewEncoder(w).Encode(tree)
	}))
	got, err := Elements(context.Background(), sock, targets)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(asked, []string{"/tree?verify=1"}) {
		t.Errorf("asked %v, want one verified read", asked)
	}
	return got
}

func TestElements(t *testing.T) {
	save := el{role: rolePushButton, name: "Save draft"}
	gone := el{role: roleLink, name: "Gone", defunct: true}
	hidden := el{role: roleHeading, name: "Hidden", hidden: true}
	tree := treeOf(section(save, tag(roleDialog, "block", txt("x")), gone, hidden))
	got := elements(t, tree, `role=button[name="save"]`, `role=button[name="publish"]`, "role=dialog", `role=link[name="gone"]`, "role=heading")
	if want := []bool{true, false, true, false, false}; !slices.Equal(got.Found, want) || !got.Complete {
		t.Fatalf("%+v, want %v", got, want)
	}
	// What is in something defunct is gone too.
	tree = treeOf(el{role: roleSection, defunct: true, kids: []el{save}})
	if got := elements(t, tree, "role=button"); got.Found[0] {
		t.Error("a button in a defunct section is visible")
	}
	// A read cut short says only what it found.
	tree = treeOf(save)
	tree.Cut = "nodes"
	if got := elements(t, tree, "role=button", "role=link"); !got.Found[0] || got.Complete {
		t.Errorf("a cut read: %+v", got)
	}
	tree = treeOf(save)
	tree.Whole = false
	if got := elements(t, tree, "role=link"); got.Complete {
		t.Errorf("a read that wasn't whole: %+v", got)
	}
	// So does a name cut short, of the role asked for.
	tree = treeOf(el{role: rolePushButton, name: "Save", cut: true})
	if got := elements(t, tree, `role=button[name="save draft"]`); got.Found[0] || got.Complete {
		t.Errorf("a cut name: %+v", got)
	}
	if got := elements(t, tree, `role=link[name="save draft"]`); !got.Complete {
		t.Errorf("a cut name of another role: %+v", got)
	}
}

func TestWatchSnapshotMakesRefsForItsGeneration(t *testing.T) {
	tree := treeOf(section(el{role: rolePushButton, name: "Save"}))
	tree.Nodes[1].ID = "/obj/1"
	tree.Nodes[1].W, tree.Nodes[1].H, tree.Nodes[1].X, tree.Nodes[1].Y = 50, 20, 10, 40
	tree.ScreenWidth, tree.ScreenHeight = 1280, 800
	sock := cdptest.Serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(tree) }))
	tools := New(nil)
	tools.sock = func(string) string { return sock }
	s := sessions.Session{ID: "s1", Profile: "p", Mode: profiles.ModeVisual}
	out, err := tools.WatchSnapshot(context.Background(), s, 3)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `button "Save"`) {
		t.Fatalf("snapshot:\n%s", out)
	}
	tools.mu.Lock()
	st := tools.states["s1"]
	tools.mu.Unlock()
	if st == nil || st.gen != 3 || len(st.refs.byRef) != 1 {
		t.Fatalf("refs %+v", st)
	}
	if _, err := tools.WatchSnapshot(context.Background(), sessions.Session{ID: "s2", Mode: profiles.ModeAPI}, 3); err == nil {
		t.Error("an API-mode session read from the tree")
	}
}
