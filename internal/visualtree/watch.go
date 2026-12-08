package visualtree

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// Watches' reads of the tree: element watches and snapshots in events.
// Their callers hold a probe, not a lease, whose context ends the read:
// nothing here takes a lease, stamps activity or writes the log.

// Element is an element watch's target in Visual mode: a role, and a
// case-insensitive part of the accessible name if hasName.
type Element struct {
	role, name string
	hasName    bool
}

// watchRoles are the roles an element watch may name in Visual mode:
// BrowserPier's own words for AT-SPI's roles (roleWord), but generic,
// which stands for whatever else the tree has. "img" is the page tools'
// word for an image.
var watchRoles = func() []string {
	var out []string
	for _, r := range controlRoles {
		if !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	out = append(out, "dialog", "alert", "image", "heading", "form", "list", "menu", "menubar", "tree", "tablist", "progressbar")
	slices.Sort(out)
	return out
}()

// errGeneric is why Visual mode refuses role=generic.
var errGeneric = errors.New("target: role=generic isn't for Visual mode: the accessibility tree has no CSS cursor to tell which generic elements can be clicked. Name a role, such as button or link, instead")

// ParseElement reads a Visual-mode element target: role=<role>, then
// optionally [name="…"] (or name*=, single quotes too). Visual mode reads
// the accessibility tree, so neither text= nor nth is for it.
func ParseElement(s string) (Element, error) {
	bad := fmt.Errorf(`target: in Visual mode, want role=<role> or role=<role>[name="…"], a role among %s`, strings.Join(watchRoles, ", "))
	rest, ok := strings.CutPrefix(strings.TrimSpace(s), "role=")
	if !ok {
		return Element{}, bad
	}
	role, rest, _ := strings.Cut(rest, "[")
	e := Element{role: strings.ToLower(strings.TrimSpace(role))}
	if e.role == "img" {
		e.role = "image"
	}
	switch {
	case e.role == "generic":
		return Element{}, errGeneric
	case !slices.Contains(watchRoles, e.role):
		return Element{}, bad
	case !strings.Contains(s, "["):
		return e, nil
	}
	rest = strings.TrimSpace(rest)
	if r, ok := strings.CutPrefix(rest, "name*="); ok {
		rest = r
	} else if r, ok := strings.CutPrefix(rest, "name="); ok {
		rest = r
	} else {
		return Element{}, bad
	}
	if rest == "" || (rest[0] != '"' && rest[0] != '\'') {
		return Element{}, bad
	}
	name, rest, ok := unquote(rest)
	if !ok || strings.TrimSpace(rest) != "]" {
		return Element{}, bad
	}
	// As the page tools compare a name: without a trailing "…", a
	// snapshot's mark of a cut one.
	e.name, e.hasName = strings.ToLower(strings.TrimSpace(strings.TrimSuffix(clean(name), "…"))), true
	return e, nil
}

// unquote reads a quoted string at the start of s (its first byte is the
// quote, " or '), where a backslash escapes the next character, as a
// snapshot writes \" in a name, and returns the rest after the closing
// quote: the page tools' reading of a target's name.
func unquote(s string) (v, rest string, ok bool) {
	q := s[0]
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\\' && i+1 < len(s):
			i++
			b.WriteByte(s[i])
		case c == q:
			return b.String(), s[i+1:], true
		default:
			b.WriteByte(c)
		}
	}
	return "", "", false
}

// matches reports whether node n is a visible element e names: visible
// by its own state, as text watches judge text (on the page, whether or
// not it is scrolled into view), as API mode's targets are.
func (e Element) matches(n Node) bool {
	if roleWord(n.Role) != e.role || !has(n.States, stateVisible) {
		return false
	}
	return !e.hasName || strings.Contains(strings.ToLower(clean(n.Name)), e.name)
}

// CheckElement says what is wrong with a target for an element watch in
// mode: Visual mode's own (ParseElement); others are the page tools'.
func CheckElement(mode profiles.Mode, target string) error {
	if mode != profiles.ModeVisual {
		return nil
	}
	_, err := ParseElement(target)
	return err
}

// Elements looks for visible elements matching targets, in one read of
// the page in front of the browser whose control socket is sock. A read
// cut short (by its 20,000 nodes or its time) only says what it found:
// the answer is Complete only for the whole of one document, with no name
// of a role asked for cut. It returns only whether each is there.
func Elements(ctx context.Context, sock string, targets []string) (sessions.ElementsSeen, error) {
	want := make([]Element, len(targets))
	for i, t := range targets {
		var err error
		if want[i], err = ParseElement(t); err != nil {
			return sessions.ElementsSeen{}, err
		}
	}
	t, err := reader{sock}.readVerified(ctx)
	if err != nil {
		return sessions.ElementsSeen{}, err
	}
	out := sessions.ElementsSeen{Found: make([]bool, len(want)), Complete: t.Whole && t.Cut == ""}
	gone := make([]bool, len(t.Nodes)) // defunct, or in something that is
	for i, n := range t.Nodes {
		if p := n.Parent; p >= 0 && p < i {
			gone[i] = gone[p]
		}
		if gone[i] = gone[i] || has(n.States, stateDefunct); gone[i] {
			continue
		}
		for j, e := range want {
			if out.Found[j] {
				continue
			}
			if e.matches(n) {
				out.Found[j] = true
			} else if n.NameCut && e.hasName && roleWord(n.Role) == e.role {
				out.Complete = false // its name may have it
			}
		}
	}
	return out, nil
}

// WatchSnapshot reads the page as visual_snapshot does, with its default
// budget, for a watch's event: its refs are the session's, made for lease
// generation gen, so a click by ref takes them unless a person has had
// the browser since. It writes nothing to the activity log.
func (t *Tools) WatchSnapshot(ctx context.Context, s sessions.Session, gen uint64) (string, error) {
	if s.Mode != profiles.ModeVisual {
		return "", &Error{Status: http.StatusConflict, Msg: "not a Visual-mode session"}
	}
	tree, err := reader{t.sock(s.Profile)}.read(ctx)
	if err != nil {
		return "", err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.state(s.ID, gen)
	st.refs.keepDoc(tree.Doc.App, tree.Doc.ID)
	body, marker := render(build(tree), DefaultMaxChars, "", func(node int) string {
		return st.refs.ref(refKey{app: tree.Doc.App, doc: tree.Doc.ID, id: tree.Nodes[node].ID})
	})
	out := wrap("page elements", body)
	if note := cutNote(tree, len(tree.Nodes)); note != "" {
		out += "\n" + note
	}
	if marker != "" {
		out += "\n" + marker
	}
	return out, nil
}
