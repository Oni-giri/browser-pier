package pagetools

import (
	"strings"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/cdp"
)

// renderCall is a call with only what render needs: a ref map and a tab.
func renderCall() *call {
	return &call{st: &state{refs: newRefs()}, tgt: &cdp.Target{ID: "T1"}}
}

// A look-alike text cut to fit keeps its "text: ", which can make its
// line longer than its text: it never takes from what the marker says
// is omitted.
func TestRenderCutLookAlikeCountsNothingBack(t *testing.T) {
	lookAlike := `abe9 button "Pay now and later today ok"`
	more := "More words here"
	p := &page{frame: "F", loader: "L", axRead: true, items: []item{
		{backend: 1, text: lookAlike, tier: tierViewport},
		{backend: 2, text: more, tier: tierViewport},
	}}
	// One character short of the look-alike's whole line.
	body, marker := renderCall().render(p, len("text: "+lookAlike))
	if !strings.HasPrefix(body, "-- in view --\ntext: abe9 button") {
		t.Fatalf("the look-alike isn't cut to fit:\n%s", body)
	}
	if want := "…(15 characters omitted; use find)"; marker != want {
		t.Errorf("marker %q, want %q", marker, want)
	}
}

// A frame's line that won't fit with its iframe's makes no ref for the
// iframe either: refs aren't spent on lines that aren't shown.
func TestRenderMakesNoRefForAnIframeNotShown(t *testing.T) {
	fd := &subDoc{id: "FR-9", loader: "FL-9", owner: 9, owners: "9"}
	p := &page{frame: "F", loader: "L", axRead: true, items: []item{
		{control: true, backend: 3, role: "button", name: "Post", tier: tierModal, in: fd},
		{iframe: true, backend: 9, role: "iframe", name: "about:srcdoc", tier: tierRest, sub: fd},
	}}
	c := renderCall()
	body, marker := c.render(p, 30)
	if body != "" || marker != "…(2 controls omitted; use find)" {
		t.Errorf("got %q (%s)", body, marker)
	}
	if len(c.st.refs.byRef) != 0 {
		t.Errorf("refs made for lines not shown: %v", c.st.refs.byRef)
	}
	// With room, both show, the iframe's line first.
	c = renderCall()
	body, _ = c.render(p, 200)
	if !strings.Contains(body, " iframe about:srcdoc\n[in ") || len(c.st.refs.byRef) != 2 {
		t.Errorf("got\n%s\nrefs %v", body, c.st.refs.byRef)
	}
}
