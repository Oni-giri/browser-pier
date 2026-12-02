package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// fakeObj is one accessible object on the fake bus.
type fakeObj struct {
	role     uint32
	states   uint64
	name     string
	ext      extents
	kids     []string
	parent   string
	text     string
	attrs    map[string]string
	docAttrs map[string]string
	value    *float64
	// noAttrs: GetAttributes fails.
	noAttrs bool
	// fails is what a method (or property, by its name) answers instead,
	// and badName has Name be no string.
	fails   map[string]error
	badName bool
}

// fakeA11yBus answers the AT-SPI read methods for a tree of fakeObjs, and
// fails the test on any other method: the reader must send nothing else.
type fakeA11yBus struct {
	t        *testing.T
	app      string
	mu       sync.Mutex
	objs     map[string]*fakeObj
	delay    time.Duration
	delayFor func(path dbus.ObjectPath, method string) time.Duration
	// at is what the hit test answers, by point.
	at map[[2]int32]string
	// textReads lists the objects whose text was read.
	textReads []string
	calls     int
	// onCall, if set, sees each call's context.
	onCall func(ctx context.Context)
	// onObject, if set, sees each object read, with the lock held.
	onObject func(path, method string)
	// hits counts hit tests; failHit, if set, fails the one with that
	// number (1 for the first).
	hits, failHit int
}

func show(bits ...int) uint64 {
	var s uint64 = 1<<stateVisible | 1<<stateShowing
	for _, b := range bits {
		s |= 1 << b
	}
	return s
}

func (f *fakeA11yBus) add(path string, o *fakeObj) *fakeObj {
	if f.objs == nil {
		f.objs = map[string]*fakeObj{}
	}
	f.objs[path] = o
	if o.parent != "" {
		p := f.objs[o.parent]
		p.kids = append(p.kids, path)
	}
	return o
}

// busError is an error as the bus answers it.
func busError(name string) error {
	return dbus.Error{Name: "org.freedesktop.DBus.Error." + name, Body: []any{"page words"}}
}

// drop takes an element, and what is in it, out of the tree, as Chromium
// does when a page removes it, with f.mu held: the object is unknown then,
// or, while something still holds it (the bridge holds for a while what
// it names), it is defunct and has nothing left.
func (f *fakeA11yBus) drop(id string, held bool) {
	o := f.objs[id]
	if o == nil {
		return
	}
	for _, k := range o.kids {
		f.drop(k, held)
	}
	if p := f.objs[o.parent]; p != nil {
		p.kids = slices.DeleteFunc(slices.Clone(p.kids), func(k string) bool { return k == id })
	}
	if held {
		*o = fakeObj{states: 1 << stateDefunct}
	} else {
		delete(f.objs, id)
	}
}

func (f *fakeA11yBus) close() {}

func (f *fakeA11yBus) call(ctx context.Context, dest string, path dbus.ObjectPath, method string, args ...any) ([]any, error) {
	if f.onCall != nil {
		f.onCall(ctx)
	}
	d := f.delay
	if f.delayFor != nil {
		d += f.delayFor(path, method)
	}
	if d > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(d):
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if !readMethods[method] {
		f.t.Errorf("the reader sent %s, which isn't a read method", method)
		return nil, errors.New("refused")
	}
	if method == "org.freedesktop.DBus.ListNames" {
		return []any{[]string{"org.freedesktop.DBus", f.app, ":1.99"}}, nil
	}
	if dest != f.app {
		return nil, errors.New("no such name")
	}
	o, ok := f.objs[string(path)]
	if !ok {
		return nil, busError("UnknownObject")
	}
	if f.onObject != nil {
		f.onObject(string(path), method)
	}
	what := method
	if method == ifProperties+".Get" {
		what, _ = args[1].(string)
	}
	if err := o.fails[what]; err != nil {
		return nil, err
	}
	switch method {
	case ifProperties + ".Get":
		iface, prop := args[0].(string), args[1].(string)
		switch {
		case iface == ifAccessible && prop == "Name" && o.badName:
			return []any{dbus.MakeVariant(int32(1))}, nil
		case iface == ifAccessible && prop == "Name":
			return []any{dbus.MakeVariant(o.name)}, nil
		case iface == ifAccessible && prop == "Parent":
			p := o.parent
			if p == "" {
				p = string(nullPath)
			}
			return []any{dbus.MakeVariant([]any{f.app, dbus.ObjectPath(p)})}, nil
		case iface == ifAccessible && prop == "ChildCount":
			return []any{dbus.MakeVariant(int32(len(o.kids)))}, nil
		case iface == ifValue && prop == "CurrentValue" && o.value != nil:
			return []any{dbus.MakeVariant(*o.value)}, nil
		case iface == ifText && prop == "CharacterCount":
			return []any{dbus.MakeVariant(int32(len([]rune(o.text))))}, nil
		}
		f.t.Errorf("the reader asked for %s.%s", iface, prop)
		return nil, errors.New("refused")
	case ifAccessible + ".GetChildAtIndex":
		i := int(args[0].(int32))
		if i < 0 || i >= len(o.kids) {
			return []any{[]any{f.app, nullPath}}, nil
		}
		return []any{[]any{f.app, dbus.ObjectPath(o.kids[i])}}, nil
	case ifAccessible + ".GetChildren":
		if len(o.kids) > fewKids {
			f.t.Errorf("GetChildren on %s, which has %d children: Chromium takes seconds to list that many", path, len(o.kids))
		}
		var kids [][]any
		for _, k := range o.kids {
			kids = append(kids, []any{f.app, dbus.ObjectPath(k)})
		}
		return []any{kids}, nil
	case ifAccessible + ".GetRole":
		return []any{o.role}, nil
	case ifAccessible + ".GetState":
		return []any{[]uint32{uint32(o.states), uint32(o.states >> 32)}}, nil
	case ifAccessible + ".GetAttributes":
		if o.noAttrs {
			return nil, errors.New("no attributes")
		}
		return []any{o.attrs}, nil
	case ifComponent + ".GetExtents":
		return []any{[]any{o.ext.X, o.ext.Y, o.ext.W, o.ext.H}}, nil
	case ifComponent + ".GetAccessibleAtPoint":
		f.hits++
		if f.hits == f.failHit {
			return nil, errors.New("org.freedesktop.DBus.Error.NoReply")
		}
		p := f.at[[2]int32{args[0].(int32), args[1].(int32)}]
		if p == "" {
			p = string(nullPath)
		}
		return []any{[]any{f.app, dbus.ObjectPath(p)}}, nil
	case ifText + ".GetText":
		if o.role == rolePasswordText {
			f.t.Errorf("the reader read a password field's text")
		}
		f.textReads = append(f.textReads, string(path))
		return []any{o.text}, nil
	case ifDocument + ".GetAttributes":
		return []any{o.docAttrs}, nil
	}
	return nil, fmt.Errorf("fake: %s not served", method)
}

const p = "/org/a11y/atspi/accessible/"

// browserBus is a browser window with the page's document, another tab's
// (hidden), and the omnibox's suggestions in a popup window of their own.
func browserBus(t *testing.T) *fakeA11yBus {
	f := &fakeA11yBus{t: t, app: ":1.0"}
	f.add(string(appRoot), &fakeObj{role: 75, name: "Chromium", states: show()})
	f.add(p+"1", &fakeObj{role: roleFrame, name: "Sign in - Chromium", states: show(), ext: extents{0, 0, 1440, 868}, parent: string(appRoot)})
	f.add(p+"2", &fakeObj{role: roleFrame, states: show(), ext: extents{99, 25, 1278, 88}, parent: string(appRoot)})
	f.add(p+"3", &fakeObj{role: roleFrame, ext: extents{99, 25, 1278, 178}, parent: string(appRoot)}) // hidden
	f.add(p+"10", &fakeObj{role: 39, states: show(), ext: extents{0, 0, 1440, 868}, parent: p + "1"})
	f.add(p+"11", &fakeObj{role: 63, states: show(), ext: extents{0, 40, 1440, 46}, parent: p + "10"})
	f.add(p+"12", &fakeObj{role: 79, name: "Address and search bar", states: show(), ext: extents{236, 51, 1075, 24}, parent: p + "11", text: "example.com/login"})
	f.add(p+"20", &fakeObj{role: 39, states: show(), ext: extents{0, 87, 1440, 781}, parent: p + "10"})
	f.add(p+"21", &fakeObj{role: 39, ext: extents{0, 87, 1440, 781}, parent: p + "20"}) // another tab
	f.add(p+"22", &fakeObj{role: roleDocumentWeb, name: "Old tab", states: 1 << stateVisible, ext: extents{0, 87, 1440, 781}, parent: p + "21"})
	f.add(p+"30", &fakeObj{role: roleDocumentWeb, name: "Sign in", states: show(12), ext: extents{0, 87, 1440, 781}, parent: p + "20",
		docAttrs: map[string]string{"URI": "https://example.com/login", "Title": "Sign in"}})
	f.add(p+"31", &fakeObj{role: roleLandmark, states: show(), ext: extents{8, 108, 1424, 81}, parent: p + "30", attrs: map[string]string{"xml-roles": "main", "tag": "main"}})
	f.add(p+"32", &fakeObj{role: 83, name: "Sign in", states: show(), ext: extents{8, 108, 1424, 38}, parent: p + "31"})
	f.add(p+"33", &fakeObj{role: roleEntry, name: "Email", states: show(7), ext: extents{50, 167, 186, 22}, parent: p + "31", text: "me@example.com",
		attrs: map[string]string{"html-input-name": "email", "id": "email", "text-input-type": "text", "tag": "input", "display": "inline-block"}})
	f.add(p+"34", &fakeObj{role: rolePasswordText, name: "Password", states: show(7), ext: extents{304, 167, 186, 22}, parent: p + "31", text: "hunter2",
		attrs: map[string]string{"html-input-name": "password", "text-input-type": "password"}})
	f.add(p+"35", &fakeObj{role: 43, name: "Sign in", states: show(), ext: extents{615, 167, 58, 22}, parent: p + "31"})
	f.add(p+"36", &fakeObj{role: 43, name: "Below the fold", states: 1 << stateVisible, ext: extents{8, 1200, 100, 22}, parent: p + "31"})
	// The omnibox's suggestions: a document in a popup window.
	f.add(p+"40", &fakeObj{role: roleDocumentWeb, name: "Omnibox Popup", states: show(), ext: extents{115, 41, 1246, 63}, parent: p + "2"})
	return f
}

func newTestReader(f *fakeA11yBus) *treeReader {
	r := newTreeReader("unix:path=/nowhere", 1440, 900)
	r.dial = func(string) (busConn, error) { return f, nil }
	r.hitPause = time.Millisecond
	return r
}

func getTree(t *testing.T, r *treeReader, query string) (treeRead, int) {
	t.Helper()
	mux := http.NewServeMux()
	r.register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tree"+query, nil))
	var out treeRead
	if rec.Code == http.StatusOK {
		if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type %q", ct)
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%v: %s", err, rec.Body)
		}
	}
	return out, rec.Code
}

func TestTreeReadsTheShowingDocumentOfTheBrowserWindow(t *testing.T) {
	f := browserBus(t)
	out, code := getTree(t, newTestReader(f), "")
	if code != http.StatusOK {
		t.Fatalf("GET /tree: %d", code)
	}
	if out.Doc.ID != p+"30" || out.Doc.URL != "https://example.com/login" || out.Doc.Title != "Sign in" || out.Doc.App != ":1.0" || out.Doc.Y != 87 {
		t.Fatalf("doc %+v: want the page's, not another tab's or the omnibox's", out.Doc)
	}
	if out.Cut != "" || out.ScreenWidth != 1440 || out.ScreenHeight != 900 {
		t.Fatalf("cut %q, screen %dx%d", out.Cut, out.ScreenWidth, out.ScreenHeight)
	}
	var ids []string
	for _, n := range out.Nodes {
		ids = append(ids, strings.TrimPrefix(n.ID, p))
	}
	// Document order, with each node's parent.
	if got := strings.Join(ids, " "); got != "31 32 33 34 35 36" {
		t.Fatalf("nodes %s", got)
	}
	if out.Nodes[0].Parent != -1 || out.Nodes[1].Parent != 0 || out.Nodes[0].Depth != 1 || out.Nodes[1].Depth != 2 {
		t.Fatalf("parents %+v", out.Nodes[:2])
	}
	email, pw := out.Nodes[2], out.Nodes[3]
	if email.Text != "me@example.com" || email.Attrs["html-input-name"] != "email" || email.Attrs["tag"] != "" || email.Attrs["display"] != "" {
		t.Fatalf("email %+v: want its text and only the attributes kept", email)
	}
	if pw.Text != "" || pw.Filled == nil || !*pw.Filled || pw.Attrs["text-input-type"] != "password" {
		t.Fatalf("password %+v: want filled, and no text", pw)
	}
	for _, id := range f.textReads {
		if id == p+"34" {
			t.Fatal("read the password field's text")
		}
	}
	if out.Nodes[0].Attrs["xml-roles"] != "main" || out.Nodes[4].X != 615 || out.Nodes[4].W != 58 {
		t.Fatalf("landmark %+v, button %+v", out.Nodes[0], out.Nodes[4])
	}
}

func TestTreeNeverSendsAMethodOutsideTheReadList(t *testing.T) {
	r := newTestReader(browserBus(t))
	r.conn = &fakeA11yBus{t: t}
	for _, m := range []string{"org.a11y.atspi.Action.DoAction", "org.a11y.atspi.EditableText.SetTextContents",
		"org.a11y.atspi.Component.GrabFocus", "org.a11y.atspi.Component.ScrollTo", "org.a11y.atspi.Selection.SelectChild",
		"org.a11y.atspi.Value.SetCurrentValue", "org.freedesktop.DBus.Properties.Set"} {
		if err := r.call(context.Background(), ":1.0", p+"1", m, nil); !errors.Is(err, errNotRead) {
			t.Errorf("%s: %v, want it refused before the bus", m, err)
		}
	}
	if err := r.call(context.Background(), ":1.0", p+"1", ifProperties+".Get", []any{ifValue, "MinimumIncrement"}); !errors.Is(err, errNotRead) {
		t.Errorf("a property outside the list: %v", err)
	}
	for _, m := range ReadMethods() {
		for _, bad := range []string{"DoAction", "EditableText", "SetText", "GrabFocus", "ScrollTo", "SetCurrentValue", "Select"} {
			if strings.Contains(m, bad) {
				t.Errorf("the read list has %s", m)
			}
		}
	}
}

func TestTreeStopsAtItsLimits(t *testing.T) {
	big := func() *fakeA11yBus {
		f := browserBus(t)
		// A list of 500 items below the main landmark, 3 deep each.
		f.add(p+"500", &fakeObj{role: 31, states: show(), ext: extents{8, 200, 100, 22}, parent: p + "31"})
		for i := range 500 {
			li := fmt.Sprintf("%s%d", p, 1000+i)
			f.add(li, &fakeObj{role: 32, states: show(), parent: p + "500"})
			f.add(li+"1", &fakeObj{role: 88, name: strings.Repeat("long name ", 300), states: show(), parent: li})
		}
		return f
	}
	for _, c := range []struct {
		query, cut string
		wantNodes  int
	}{
		{"?nodes=1", "nodes", 1},
		{"?nodes=50", "nodes", 50},
		{"?depth=2", "depth", 0},
	} {
		out, code := getTree(t, newTestReader(big()), c.query)
		if code != http.StatusOK || out.Cut != c.cut {
			t.Fatalf("%s: %d, cut %q, want %q", c.query, code, out.Cut, c.cut)
		}
		if c.cut == "nodes" && len(out.Nodes) != c.wantNodes {
			t.Fatalf("%s: %d nodes, want %d", c.query, len(out.Nodes), c.wantNodes)
		}
		for _, n := range out.Nodes {
			if c.cut == "depth" && n.Depth > 2 {
				t.Fatalf("a node at depth %d past a limit of 2", n.Depth)
			}
		}
	}
	out, _ := getTree(t, newTestReader(big()), "?string=40")
	for _, n := range out.Nodes {
		if len(n.Name) > 40 {
			t.Fatalf("a name of %d bytes past a limit of 40", len(n.Name))
		}
	}
	// Time: each call takes a while; the read answers what it has.
	f := big()
	f.delay = 2 * time.Millisecond
	start := time.Now()
	out, code := getTree(t, newTestReader(f), "?ms=300")
	if took := time.Since(start); code != http.StatusOK || out.Cut != "time" || took > 2*time.Second {
		t.Fatalf("%d, cut %q, %d nodes, took %s", code, out.Cut, len(out.Nodes), took)
	}
	if len(out.Nodes) == 0 || len(out.Nodes) > 1000 {
		t.Fatalf("%d nodes within 300 ms", len(out.Nodes))
	}
	// What is showing is read before what isn't: the button below the
	// fold, a sibling of the list, may be cut, the fields may not.
	ids := map[string]bool{}
	for _, n := range out.Nodes {
		ids[n.ID] = true
	}
	if !ids[p+"33"] || !ids[p+"35"] {
		t.Fatalf("the showing fields weren't read first: %v", ids)
	}
	// No limits at all: the whole list.
	out, _ = getTree(t, newTestReader(big()), "")
	if out.Cut != "" || len(out.Nodes) != 6+1+1000 {
		t.Fatalf("unlimited: cut %q, %d nodes", out.Cut, len(out.Nodes))
	}
}

func TestTreeTimesOutWithNothing(t *testing.T) {
	f := browserBus(t)
	f.delay = 50 * time.Millisecond
	if _, code := getTree(t, newTestReader(f), "?ms=20"); code != http.StatusGatewayTimeout {
		t.Fatalf("GET /tree: %d, want 504", code)
	}
}

func TestTreeRefusesBadLimits(t *testing.T) {
	for _, q := range []string{"?nodes=0", "?nodes=999999", "?ms=60000", "?depth=x"} {
		if _, code := getTree(t, newTestReader(browserBus(t)), q); code != http.StatusBadRequest {
			t.Errorf("%s: %d", q, code)
		}
	}
}

func TestTreeWithNoPage(t *testing.T) {
	f := &fakeA11yBus{t: t, app: ":1.0"}
	f.add(string(appRoot), &fakeObj{role: 75, name: "Chromium"})
	if _, code := getTree(t, newTestReader(f), ""); code != http.StatusNotFound {
		t.Fatalf("GET /tree: %d, want 404", code)
	}
}

func TestTreeBusErrorIsBadGateway(t *testing.T) {
	r := newTreeReader("unix:path=/nowhere", 1440, 900)
	r.dial = func(string) (busConn, error) { return nil, errors.New("connection refused") }
	if _, code := getTree(t, r, ""); code != http.StatusBadGateway {
		t.Fatalf("GET /tree: %d, want 502", code)
	}
}

type readKey struct{}

func TestTreeReadsOneAtATime(t *testing.T) {
	f := browserBus(t)
	f.delay = time.Millisecond
	var mu sync.Mutex
	active := map[any]bool{}
	var seen []any
	overlap := false
	f.onCall = func(ctx context.Context) {
		mu.Lock()
		defer mu.Unlock()
		id := ctx.Value(readKey{})
		if len(seen) == 0 || seen[len(seen)-1] != id {
			seen = append(seen, id)
			if active[id] {
				overlap = true // came back to a read after another's calls
			}
		}
		active[id] = true
	}
	r := newTestReader(f)
	mux := http.NewServeMux()
	r.register(mux)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/tree", nil)
			req = req.WithContext(context.WithValue(req.Context(), readKey{}, i))
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("read %d: %d", i, rec.Code)
			}
		}()
	}
	wg.Wait()
	if overlap || len(seen) != 2 {
		t.Fatalf("the reads interleaved: %v", seen)
	}
}

func getNode(t *testing.T, r *treeReader, doc, id string) nodeRead {
	t.Helper()
	mux := http.NewServeMux()
	r.register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tree/node?app=:1.0&doc="+doc+"&id="+id, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /tree/node: %d %s", rec.Code, rec.Body)
	}
	var out nodeRead
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestTreeNodeReadsTheElementAgain(t *testing.T) {
	f := browserBus(t)
	r := newTestReader(f)
	f.at = map[[2]int32]string{{644, 178}: p + "35", {397, 178}: p + "31"}
	n := getNode(t, r, p+"30", p+"35")
	if n.Stale || n.Role != 43 || n.Name != "Sign in" || n.X != 615 || n.W != 58 || n.At != nil || n.Doc.Y != 87 {
		t.Fatalf("button: %+v", n)
	}
	// It moved since: the answer is where it is now.
	f.objs[p+"35"].ext = extents{700, 300, 58, 22}
	f.at[[2]int32{729, 311}] = p + "35"
	if n := getNode(t, r, p+"30", p+"35"); n.X != 700 || n.Y != 300 {
		t.Fatalf("moved button: %+v", n)
	}
	// Something else at its centre: the cookie banner.
	f.add(p+"37", &fakeObj{role: roleDialog, name: "Cookies", states: show(), parent: p + "30"})
	f.at[[2]int32{729, 311}] = p + "37"
	if n := getNode(t, r, p+"30", p+"35"); n.At == nil || n.At.ID != p+"37" || n.At.Name != "Cookies" || n.At.Role != roleDialog || n.At.Contains {
		t.Fatalf("covered: %+v", n.At)
	}
	// What is hit is its own ancestor: the test can't tell.
	if n := getNode(t, r, p+"30", p+"34"); n.At == nil || !n.At.Contains {
		t.Fatalf("password, hit its landmark: %+v", n.At)
	}
	// Gone, defunct, or from another document: stale.
	f.objs[p+"36"].states |= 1 << stateDefunct
	for _, c := range [][2]string{{p + "30", p + "99"}, {p + "30", p + "36"}, {p + "22", p + "35"}, {p + "30", p + "12"}} {
		if n := getNode(t, r, c[0], c[1]); !n.Stale {
			t.Errorf("%v: %+v, want stale", c, n)
		}
	}
}

// TestTreeReadsWhatIsOnScreenFirst: a long list scrolled to its top. In
// the time a read has, it reads the items on screen whole, links and
// all, before the thousands below the fold, which it asks for by index.
func TestTreeReadsWhatIsOnScreenFirst(t *testing.T) {
	f := browserBus(t)
	f.add(p+"500", &fakeObj{role: 31, states: show(), ext: extents{8, 200, 100, 22}, parent: p + "31"})
	for i := range 3000 {
		li := fmt.Sprintf("%s%d", p, 10000+i)
		st := uint64(1 << stateVisible)
		if i < 30 {
			st = show()
		}
		f.add(li, &fakeObj{role: 32, states: st, parent: p + "500"})
		f.add(li+"1", &fakeObj{role: 88, name: fmt.Sprintf("Item %d", i), states: st, parent: li})
		f.add(li+"11", &fakeObj{role: 116, name: fmt.Sprintf("Item %d", i), states: st, parent: li + "1"})
	}
	f.delay = time.Millisecond
	out, code := getTree(t, newTestReader(f), "?ms=500")
	if code != http.StatusOK || out.Cut != "time" {
		t.Fatalf("%d, cut %q, %d nodes", code, out.Cut, len(out.Nodes))
	}
	links := map[string]bool{}
	for _, n := range out.Nodes {
		if n.Role == 88 {
			links[n.Name] = true
		}
	}
	for i := range 30 {
		if !links[fmt.Sprintf("Item %d", i)] {
			t.Fatalf("item %d, on screen, wasn't read whole (%d nodes, %d links)", i, len(out.Nodes), len(links))
		}
	}
	t.Logf("%d nodes, %d links in 500 ms", len(out.Nodes), len(links))

	// A node limit makes the list's items as it reads them, not all at
	// once: the first items come whole.
	f.delay = 0
	out, _ = getTree(t, newTestReader(f), "?nodes=200")
	links = map[string]bool{}
	for _, n := range out.Nodes {
		if n.Role == 88 {
			links[n.Name] = true
		}
	}
	if out.Cut != "nodes" || !links["Item 0"] || !links["Item 29"] {
		t.Fatalf("200 nodes: cut %q, links %v", out.Cut, links)
	}
}

// TestTreeReadsOnScreenWholeBeforeOffScreen: slow on-screen items must
// still be read whole (children included) before off-screen items spend
// the node or time limit.
func TestTreeReadsOnScreenWholeBeforeOffScreen(t *testing.T) {
	listBus := func(total, showFrom, showTo int) *fakeA11yBus {
		f := browserBus(t)
		f.add(p+"500", &fakeObj{role: 31, states: show(), ext: extents{8, 200, 100, 22}, parent: p + "31"})
		for i := range total {
			li := fmt.Sprintf("%s%d", p, 10000+i)
			st := uint64(1 << stateVisible)
			if i >= showFrom && i < showTo {
				st = show()
			}
			f.add(li, &fakeObj{role: 32, states: st, parent: p + "500"})
			f.add(li+"1", &fakeObj{role: 88, name: fmt.Sprintf("Item %d", i), states: st, parent: li})
			f.add(li+"11", &fakeObj{role: 116, name: fmt.Sprintf("Item %d", i), states: st, parent: li + "1"})
		}
		return f
	}
	checkWhole := func(t *testing.T, out treeRead, from, to int) {
		t.Helper()
		links, texts := map[string]bool{}, map[string]bool{}
		for _, n := range out.Nodes {
			if n.Role == 88 {
				links[n.Name] = true
			}
			if n.Role == 116 {
				texts[n.Name] = true
			}
		}
		for i := from; i < to; i++ {
			name := fmt.Sprintf("Item %d", i)
			if !links[name] || !texts[name] {
				t.Fatalf("on-screen %s missing (link=%v, text=%v); total %d nodes, %d links", name, links[name], texts[name], len(out.Nodes), len(links))
			}
		}
	}

	t.Run("slow on-screen items under node limit", func(t *testing.T) {
		f := listBus(3000, 0, 30)
		f.delayFor = func(path dbus.ObjectPath, _ string) time.Duration {
			if path == p+"10000" || path == p+"10029" {
				return 5 * time.Millisecond
			}
			return 0
		}
		out, code := getTree(t, newTestReader(f), "?nodes=200")
		if code != http.StatusOK || out.Cut != "nodes" {
			t.Fatalf("%d, cut %q, %d nodes", code, out.Cut, len(out.Nodes))
		}
		checkWhole(t, out, 0, 30)
	})

	t.Run("all on-screen items slow under node limit", func(t *testing.T) {
		f := listBus(3000, 0, 30)
		f.delayFor = func(path dbus.ObjectPath, _ string) time.Duration {
			s := strings.TrimPrefix(string(path), p)
			if len(s) == 5 && strings.HasPrefix(s, "100") && s < "10030" {
				return 5 * time.Millisecond
			}
			return 0
		}
		out, code := getTree(t, newTestReader(f), "?nodes=200")
		if code != http.StatusOK || out.Cut != "nodes" {
			t.Fatalf("%d, cut %q, %d nodes", code, out.Cut, len(out.Nodes))
		}
		checkWhole(t, out, 0, 30)
	})

	t.Run("off-screen sibling children don't spend node budget", func(t *testing.T) {
		f := browserBus(t)
		// Off-screen container with 50 children (<= fewKids) placed before
		// a slow on-screen container with 20 children.
		f.add(p+"600", &fakeObj{role: 31, states: 1 << stateVisible, parent: p + "31"})
		for i := range 50 {
			f.add(fmt.Sprintf("%s%d", p, 6000+i), &fakeObj{role: 88, name: fmt.Sprintf("Off %d", i), states: 1 << stateVisible, parent: p + "600"})
		}
		f.add(p+"700", &fakeObj{role: 31, states: show(), parent: p + "31"})
		for i := range 20 {
			f.add(fmt.Sprintf("%s%d", p, 7000+i), &fakeObj{role: 88, name: fmt.Sprintf("On %d", i), states: show(), parent: p + "700"})
		}
		f.delayFor = func(path dbus.ObjectPath, _ string) time.Duration {
			if path == p+"700" {
				return 5 * time.Millisecond
			}
			return 0
		}
		out, code := getTree(t, newTestReader(f), "?nodes=60")
		if code != http.StatusOK || out.Cut != "nodes" {
			t.Fatalf("%d, cut %q, %d nodes", code, out.Cut, len(out.Nodes))
		}
		got := map[string]bool{}
		for _, n := range out.Nodes {
			got[n.Name] = true
		}
		for i := range 20 {
			name := fmt.Sprintf("On %d", i)
			if !got[name] {
				t.Fatalf("on-screen %s missing under node limit (%d nodes)", name, len(out.Nodes))
			}
		}
	})

	t.Run("scrolled list out-of-order completion", func(t *testing.T) {
		f := listBus(300, 40, 50)
		// Item 39 (off-screen above) finishes after Item 40 (on screen):
		// must not trigger offAfter and defer Items 41..49 to later.
		f.delayFor = func(path dbus.ObjectPath, _ string) time.Duration {
			if path == p+"10039" {
				return 5 * time.Millisecond
			}
			return 0
		}
		out, code := getTree(t, newTestReader(f), "?nodes=120")
		if code != http.StatusOK || out.Cut != "nodes" {
			t.Fatalf("%d, cut %q, %d nodes", code, out.Cut, len(out.Nodes))
		}
		checkWhole(t, out, 40, 50)
	})

	t.Run("slow on-screen items under time limit", func(t *testing.T) {
		f := listBus(3000, 0, 30)
		var mu sync.Mutex
		onDone := false
		earlyOff := ""
		f.delay = time.Millisecond
		f.delayFor = func(path dbus.ObjectPath, _ string) time.Duration {
			s := string(path)
			mu.Lock()
			if s == p+"1000011" {
				onDone = true
			} else if !onDone && (s == p+"100301" || s == p+"10032") {
				// Item 30's link (in later) or Item 32 (past the 32-item
				// cursor window) must not run before on-screen Item 0 finishes.
				earlyOff = s
			}
			mu.Unlock()
			if path == p+"10000" || path == p+"10029" {
				return 8 * time.Millisecond
			}
			return 0
		}
		out, code := getTree(t, newTestReader(f), "?ms=600")
		if code != http.StatusOK || out.Cut != "time" {
			t.Fatalf("%d, cut %q, %d nodes", code, out.Cut, len(out.Nodes))
		}
		checkWhole(t, out, 0, 30)
		if earlyOff != "" {
			t.Fatalf("off-screen %s was read while on-screen Item 0 was still unfinished", earlyOff)
		}
	})

	t.Run("tight node limit with few on-screen items", func(t *testing.T) {
		f := listBus(3000, 0, 5)
		f.delayFor = func(path dbus.ObjectPath, _ string) time.Duration {
			if path == p+"10000" {
				return 5 * time.Millisecond
			}
			return 0
		}
		// Header (8) + 5 on-screen items * 3 (15) = 23 nodes; 35 leaves little room
		// for speculative off-screen probes.
		out, code := getTree(t, newTestReader(f), "?nodes=35")
		if code != http.StatusOK || out.Cut != "nodes" {
			t.Fatalf("%d, cut %q, %d nodes", code, out.Cut, len(out.Nodes))
		}
		checkWhole(t, out, 0, 5)
	})

	t.Run("failed child does not stall cursor", func(t *testing.T) {
		f := listBus(200, 0, 10)
		// Item 0 fails GetChildAtIndex (nullPath); Item 1 fails readNode (unknown object).
		f.objs[p+"500"].kids[0] = string(nullPath)
		delete(f.objs, p+"10001")
		out, code := getTree(t, newTestReader(f), "?nodes=100")
		if code != http.StatusOK || out.Cut != "nodes" {
			t.Fatalf("%d, cut %q, %d nodes", code, out.Cut, len(out.Nodes))
		}
		checkWhole(t, out, 2, 10)
	})
}

// TestTreeSendsWhatJudgesASliderSecret: a slider's value is printed, so
// the reader sends what the orchestrator's secret check needs, as for a
// text field: its attributes, and whether they could be read at all.
func TestTreeSendsWhatJudgesASliderSecret(t *testing.T) {
	f := browserBus(t)
	pin, vol := 4321.0, 3.0
	f.add(p+"38", &fakeObj{role: roleSlider, name: "Level", states: show(), ext: extents{8, 200, 100, 22}, parent: p + "31", value: &pin,
		attrs: map[string]string{"html-input-name": "pin", "id": "pin-dial", "tag": "input"}})
	f.add(p+"39", &fakeObj{role: roleSlider, name: "Volume", states: show(), ext: extents{8, 230, 100, 22}, parent: p + "31", value: &vol, noAttrs: true})
	r := newTestReader(f)
	mux := http.NewServeMux()
	r.register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tree", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /tree: %d %s", rec.Code, rec.Body)
	}
	var out treeRead
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	var level, volume *treeNode
	for i := range out.Nodes {
		switch out.Nodes[i].ID {
		case p + "38":
			level = &out.Nodes[i]
		case p + "39":
			volume = &out.Nodes[i]
		}
	}
	if level == nil || level.Value == nil || *level.Value != pin || !level.AttrsRead || level.Attrs["html-input-name"] != "pin" || level.Attrs["id"] != "pin-dial" {
		t.Fatalf("slider %+v: want its value, its name and id attributes, and attrs_read", level)
	}
	if volume == nil || volume.AttrsRead || volume.Attrs != nil {
		t.Fatalf("slider whose attributes failed %+v: want attrs_read false", volume)
	}
	// The JSON the orchestrator reads (internal/visualtree reads the same
	// fields: TestReaderSliderJSON).
	if body := rec.Body.String(); !strings.Contains(body, `"attrs":{"html-input-name":"pin","id":"pin-dial"},"attrs_read":true`) {
		t.Fatalf("the slider's JSON: %s", body)
	}
}

// TestTreeNodeRefusesWhenTheHitTestFails: a hit test that fails is no
// confirmed hit: /tree/node answers an error, and nothing is clicked.
func TestTreeNodeRefusesWhenTheHitTestFails(t *testing.T) {
	for _, fail := range []int{1, 2} {
		f := browserBus(t)
		f.at = map[[2]int32]string{{644, 178}: p + "35"}
		f.failHit = fail
		r := newTestReader(f)
		mux := http.NewServeMux()
		r.register(mux)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tree/node?app=:1.0&doc="+p+"30&id="+p+"35", nil))
		if rec.Code == http.StatusOK {
			t.Fatalf("hit test %d failed: %d %s, want an error", fail, rec.Code, rec.Body)
		}
	}
	// The hit test's pause cut short by the deadline: an error too.
	f := browserBus(t)
	f.at = map[[2]int32]string{{644, 178}: p + "35"}
	r := newTestReader(f)
	r.hitPause = time.Hour
	r.limits.Time = 200 * time.Millisecond
	mux := http.NewServeMux()
	r.register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tree/node?app=:1.0&doc="+p+"30&id="+p+"35", nil))
	if rec.Code == http.StatusOK {
		t.Fatalf("the hit test timed out: %d %s, want an error", rec.Code, rec.Body)
	}
}

// Asked to verify it, a read says it was whole only if it was: every
// element read, and the same document still showing at the end. One that
// a navigation or a page's own changes cut into, which leaves elements
// out without saying so, isn't whole, though nothing else of its answer
// says so. Unasked, the answer is what it always was, and costs no more.
func TestTreeSaysWhetherItsReadWasWhole(t *testing.T) {
	plain := browserBus(t)
	loaded, _ := getTree(t, newTestReader(plain), "")
	if loaded.Whole {
		t.Error("whole, unasked")
	}
	for name, c := range map[string]struct {
		// during runs as the page's last element is first read.
		during func(f *fakeA11yBus)
		query  string
		want   bool
	}{
		"nothing happens": {nil, "?verify=1", true},
		"the document goes": {func(f *fakeA11yBus) {
			f.objs[p+"30"].states |= 1 << stateDefunct
		}, "?verify=1", false},
		"another takes its place": {func(f *fakeA11yBus) {
			f.objs[p+"30"].states = 1 << stateVisible
			f.objs[p+"22"].states = show()
			f.objs[p+"21"].states = show()
		}, "?verify=1", false},
		"a bigger one comes in front, the old one still showing": {func(f *fakeA11yBus) {
			f.objs[p+"99"] = &fakeObj{role: roleDocumentWeb, states: show(), ext: extents{0, 0, 2000, 2000}, parent: p + "20"}
			f.objs[p+"20"].kids = append(f.objs[p+"20"].kids, p+"99")
		}, "?verify=1", false},
		"an element goes as it is read": {func(f *fakeA11yBus) { delete(f.objs, p+"36") }, "?verify=1", true},
		// As a navigation does, though what is in it goes one by one here.
		"the document goes, with all that is in it": {func(f *fakeA11yBus) {
			f.drop(p+"30", true)
		}, "?verify=1", false},
		"another takes its place, all that was in it gone": {func(f *fakeA11yBus) {
			f.drop(p+"30", false)
			f.objs[p+"22"].states = show()
			f.objs[p+"21"].states = show()
		}, "?verify=1", false},
		"cut by its limits": {nil, "?verify=1&nodes=3", false},
	} {
		t.Run(name, func(t *testing.T) {
			f := browserBus(t)
			done := false
			f.onObject = func(path, _ string) {
				if path == p+"36" && !done {
					done = true
					if c.during != nil {
						c.during(f)
					}
				}
			}
			out, code := getTree(t, newTestReader(f), c.query)
			if code != http.StatusOK || out.Whole != c.want {
				t.Fatalf("%d, whole %v, want %v (cut %q, %d nodes)", code, out.Whole, c.want, out.Cut, len(out.Nodes))
			}
			if out.Doc.ID != loaded.Doc.ID {
				t.Errorf("it read %s", out.Doc.ID)
			}
		})
	}
	f := browserBus(t)
	f.objs[p+"31"].kids = append(f.objs[p+"31"].kids, string(nullPath))
	if out, code := getTree(t, newTestReader(f), "?verify=1"); code != http.StatusOK || !out.Whole {
		t.Errorf("with a child that isn't there: %d, whole %v", code, out.Whole)
	}
	verified := browserBus(t)
	if out, _ := getTree(t, newTestReader(verified), "?verify=1"); !out.Whole {
		t.Error("a verified read isn't whole")
	}
	if plain.calls >= verified.calls {
		t.Errorf("an unverified read made %d calls, a verified one %d", plain.calls, verified.calls)
	}
}

// What makes a read not whole, and what doesn't. What goes as it is read
// doesn't, however the bus says so: it is defunct, unknown, or a child that
// isn't there (the null object), listed or asked for by its index. Nor do
// children that come or change places. What can't be read for any other
// reason does, as it may still be there.
func TestWhatLeavesAReadWhole(t *testing.T) {
	const n = 2 * fewKids
	comes := func(f *fakeA11yBus, at int) {
		o := f.objs[p+"50"]
		f.objs[p+"2000"] = &fakeObj{role: 32, name: "another", states: show(), parent: p + "50"}
		o.kids = slices.Insert(slices.Clone(o.kids), at, p+"2000")
	}
	last := func(f *fakeA11yBus) string { return f.objs[p+"50"].kids[n-1] }
	type change struct {
		// do changes the page once half of its long list is asked for.
		do    func(f *fakeA11yBus)
		whole bool
	}
	changes := map[string]change{
		"nothing happens":   {func(*fakeA11yBus) {}, true},
		"one comes first":   {func(f *fakeA11yBus) { comes(f, 0) }, true},
		"one comes last":    {func(f *fakeA11yBus) { comes(f, n) }, true},
		"one comes between": {func(f *fakeA11yBus) { comes(f, n-1) }, true},
		"two change places": {func(f *fakeA11yBus) {
			k := f.objs[p+"50"].kids
			k[0], k[n-1] = k[n-1], k[0]
		}, true},
		"one isn't there":     {func(f *fakeA11yBus) { f.objs[p+"50"].kids[n-1] = string(nullPath) }, true},
		"one is defunct":      {func(f *fakeA11yBus) { f.objs[last(f)].states |= 1 << stateDefunct }, true},
		"one isn't known":     {func(f *fakeA11yBus) { delete(f.objs, last(f)) }, true},
		"its name isn't text": {func(f *fakeA11yBus) { f.objs[last(f)].badName = true }, false},
		"the next aren't there, for another reason": {func(f *fakeA11yBus) {
			f.objs[p+"50"].fails = map[string]error{ifAccessible + ".GetChildAtIndex": busError("NoReply")}
		}, false},
	}
	for _, held := range []bool{false, true} {
		changes[fmt.Sprintf("the last goes, held %v", held)] = change{func(f *fakeA11yBus) { f.drop(last(f), held) }, true}
		changes[fmt.Sprintf("ten go, held %v", held)] = change{func(f *fakeA11yBus) {
			for range 10 {
				f.drop(f.objs[p+"50"].kids[len(f.objs[p+"50"].kids)-10], held)
			}
		}, true}
		changes[fmt.Sprintf("the list itself goes, held %v", held)] = change{func(f *fakeA11yBus) { f.drop(p+"50", held) }, true}
		// As in a log that keeps its last lines.
		changes[fmt.Sprintf("the first goes, another comes last, held %v", held)] = change{func(f *fakeA11yBus) {
			comes(f, n)
			f.drop(f.objs[p+"50"].kids[0], held)
		}, true}
	}
	// Only the first says that it is gone. The rest are from the bus
	// itself, the bridge, and this end of the connection.
	errs := map[string]error{"unknown object": busError("UnknownObject")}
	for _, name := range []string{"Failed", "NoReply", "Timeout", "TimedOut", "Disconnected", "NoMemory", "LimitsExceeded", "AccessDenied",
		"ServiceUnknown", "NameHasNoOwner", "InvalidArgs", "UnknownMethod", "UnknownInterface", "UnknownProperty", "NoSuchObject"} {
		errs[name] = busError(name)
	}
	errs["another's unknown object"] = dbus.Error{Name: "org.a11y.atspi.Error.UnknownObject"}
	errs["its name alone in an error's words"] = errors.New("org.freedesktop.DBus.Error.UnknownObject")
	errs["closed"] = dbus.ErrClosed
	errs["no more to read"] = io.EOF
	for name, err := range errs {
		for _, method := range []string{ifAccessible + ".GetRole", ifAccessible + ".GetState", "Name", "ChildCount"} {
			changes[name+" from "+method] = change{func(f *fakeA11yBus) {
				f.objs[last(f)].fails = map[string]error{method: err}
			}, name == "unknown object"}
		}
		changes[name+" from GetChildren"] = change{func(f *fakeA11yBus) {
			f.add(p+"3000", &fakeObj{role: 32, states: show(), parent: last(f)})
			f.objs[last(f)].fails = map[string]error{ifAccessible + ".GetChildren": err}
		}, name == "unknown object"}
	}
	for name, c := range changes {
		f := browserBus(t)
		f.add(p+"50", &fakeObj{role: 31, states: show(), parent: p + "30"})
		for i := range n {
			f.add(fmt.Sprintf("%s%d", p, 1000+i), &fakeObj{role: 32, name: fmt.Sprint("line ", i), states: show(), parent: p + "50"})
		}
		asked := 0
		f.onObject = func(_, method string) {
			if method == ifAccessible+".GetChildAtIndex" {
				if asked++; asked == n/2 {
					c.do(f)
				}
			}
		}
		out, code := getTree(t, newTestReader(f), "?verify=1")
		if code != http.StatusOK || out.Whole != c.whole || asked < n/2 {
			t.Errorf("%s: %d, whole %v, want %v (%d nodes, %d asked for by index)", name, code, out.Whole, c.whole, len(out.Nodes), asked)
		}
	}
}

// To tell what has gone, a verified read makes no calls that a read of a
// page with nothing gone doesn't: it asks for each child by its index
// once, and for its parent's properties as often.
func TestAVerifiedReadAsksNothingMoreOfWhatHasGone(t *testing.T) {
	const n = 2 * fewKids
	calls := func(goes bool) (byIndex, props int) {
		f := browserBus(t)
		f.add(p+"50", &fakeObj{role: 31, states: show(), parent: p + "30"})
		for i := range n {
			f.add(fmt.Sprintf("%s%d", p, 1000+i), &fakeObj{role: 32, states: show(), parent: p + "50"})
		}
		f.onObject = func(path, method string) {
			switch {
			case path == p+"50" && method == ifProperties+".Get":
				props++
			case method == ifAccessible+".GetChildAtIndex":
				if byIndex++; byIndex == 1 && goes {
					f.drop(f.objs[p+"50"].kids[n-1], false)
				}
			}
		}
		if out, _ := getTree(t, newTestReader(f), "?verify=1"); !out.Whole {
			t.Errorf("goes %v: not whole", goes)
		}
		return byIndex, props
	}
	byIndex, props := calls(true)
	if i, p := calls(false); byIndex != i || props != p || i != n {
		t.Errorf("%d by index and %d properties, want %d and %d", byIndex, props, i, p)
	}
}

// A small parent's children are listed at once, though read one by one
// later, so none that stays is passed over, whatever goes, comes or
// changes places among them once they are listed.
func TestASmallParentsChildrenAreListedAtOnce(t *testing.T) {
	const n = fewKids - 1
	child := func(i int) string { return fmt.Sprintf("%s%d", p, 1000+i) }
	comes := func(f *fakeA11yBus, o *fakeObj) {
		f.objs[p+"2000"] = &fakeObj{role: 32, states: show(), parent: p + "50"}
		o.kids = slices.Insert(slices.Clone(o.kids), 0, p+"2000")
	}
	for name, change := range map[string]func(f *fakeA11yBus, o *fakeObj){
		"nothing happens":            func(*fakeA11yBus, *fakeObj) {},
		"one goes":                   func(f *fakeA11yBus, _ *fakeObj) { f.drop(child(n-1), false) },
		"one goes, held":             func(f *fakeA11yBus, _ *fakeObj) { f.drop(child(n-1), true) },
		"one is swapped for another": func(f *fakeA11yBus, o *fakeObj) { f.drop(child(n-1), false); comes(f, o) },
		"one comes first":            comes,
		"two change places":          func(_ *fakeA11yBus, o *fakeObj) { o.kids[0], o.kids[n-1] = o.kids[n-1], o.kids[0] },
	} {
		f := browserBus(t)
		list := f.add(p+"50", &fakeObj{role: 31, states: show(), parent: p + "30"})
		for i := range n {
			f.add(child(i), &fakeObj{role: 32, states: show(), parent: p + "50"})
		}
		changed, byIndex := false, 0
		f.onObject = func(path, method string) {
			if strings.HasPrefix(path, p+"10") && len(path) == len(child(0)) && !changed {
				changed = true // the first of them is read: they are listed
				change(f, list)
			}
			if method == ifAccessible+".GetChildAtIndex" {
				byIndex++
			}
		}
		out, code := getTree(t, newTestReader(f), "?verify=1")
		if code != http.StatusOK || !changed || !out.Whole || byIndex != 0 {
			t.Errorf("%s: %d, changed %v, whole %v, %d asked for by index", name, code, changed, out.Whole, byIndex)
		}
		read := map[string]bool{}
		for _, nd := range out.Nodes {
			read[nd.ID] = true
		}
		for i := range n - 1 { // the last may have gone
			if !read[child(i)] {
				t.Errorf("%s: %s was there throughout, and wasn't read", name, child(i))
			}
		}
	}
}

// mixedBus is a page of small parents and two read by index, each kind on
// screen and off, with children of their own.
func mixedBus(t *testing.T) *fakeA11yBus {
	f := browserBus(t)
	for i, states := range []uint64{1 << stateVisible, show(), show(), 1 << stateVisible} {
		parent := fmt.Sprintf("%s%d", p, 50+i)
		f.add(parent, &fakeObj{role: 31, states: states, parent: p + "30"})
		kids := 5
		if i >= 2 {
			kids = fewKids + 3
		}
		for k := range kids {
			li := fmt.Sprintf("%s%d", parent, 100+k)
			f.add(li, &fakeObj{role: 32, states: states, parent: parent})
			f.add(li+"1", &fakeObj{role: roleStatic, states: states, parent: li})
		}
	}
	return f
}

// A read that leaves any child unread at a limit isn't whole, wherever it
// stops: with parents' children begun, waiting or not begun. One that ends
// exactly at the limit with none left is.
func TestAReadStoppedByALimitIsNeverWhole(t *testing.T) {
	all, _ := getTree(t, newTestReader(mixedBus(t)), "?verify=1")
	if !all.Whole || all.Cut != "" {
		t.Fatalf("with no limit: whole %v, cut %q", all.Whole, all.Cut)
	}
	deepest := 0
	for _, n := range all.Nodes {
		deepest = max(deepest, n.Depth)
	}
	for key, most := range map[string]int{"nodes": len(all.Nodes), "depth": deepest} {
		for limit := 1; limit <= most+1; limit++ {
			out, code := getTree(t, newTestReader(mixedBus(t)), fmt.Sprintf("?verify=1&%s=%d", key, limit))
			cut, whole := key, false
			if limit >= most {
				cut, whole = "", true
			}
			if code != http.StatusOK || out.Whole != whole || out.Cut != cut || (key == "nodes" && len(out.Nodes) != min(limit, most)) {
				t.Errorf("%s=%d of %d: %d, whole %v, cut %q, %d nodes", key, limit, most, code, out.Whole, out.Cut, len(out.Nodes))
			}
		}
	}
}

// stoppedWalk reads p30 of f with a verified walk whose time runs out as
// the bus is asked for the call numbered at (0: never).
func stoppedWalk(f *fakeA11yBus, at int) (*treeReader, *walk) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	f.onObject = func(string, string) {
		if calls++; calls == at {
			cancel()
		}
	}
	r := newTestReader(f)
	r.conn = f
	wk := &walk{r: r, ctx: ctx, app: f.app, limits: defaultLimits, verify: true}
	wk.read(p + "30")
	f.onObject = nil
	return r, wk
}

// However far a read got as its time ran out, it isn't whole if it left
// anything unread: not only an element begun, but a parent's children
// waiting or not begun, when all that had begun were read. The checks at
// its end are given time here, so only what the walk left can tell.
func TestAReadOutOfTimeIsNeverWhole(t *testing.T) {
	_, whole := stoppedWalk(mixedBus(t), 0)
	total, onlyWaiting, queued := len(whole.nodes), 0, map[string]int{}
	for at := 1; ; at += 5 {
		f := mixedBus(t)
		r, wk := stoppedWalk(f, at)
		read := true
		for _, n := range wk.nodes {
			read = read && n.read
		}
		if read && len(wk.nodes) == total {
			break // too late to leave anything
		}
		if read {
			onlyWaiting++
		}
		for what, jobs := range map[string][]job{"on screen": wk.inView, "off screen": wk.later} {
			for _, j := range jobs {
				queued[fmt.Sprintf("%s, by index %v, begun %v", what, j.byIndex, j.next > 0)]++
			}
		}
		if wk.cut != "" || r.wholeRead(context.Background(), wk, f.app, p+"30") {
			t.Fatalf("stopped at call %d with %d of %d elements: cut %q, and whole", at, len(wk.nodes), total, wk.cut)
		}
	}
	t.Logf("%d reads left only what hadn't begun; left waiting: %v", onlyWaiting, queued)
	if onlyWaiting == 0 {
		t.Error("no read left only what hadn't begun: this shows nothing")
	}
	for _, what := range []string{"on screen, by index true, begun true", "off screen, by index false, begun false", "off screen, by index true, begun false"} {
		if queued[what] == 0 {
			t.Errorf("no read left children waiting %s: %v", what, queued)
		}
	}
}

// A verified read that is cancelled ends at once, though all its workers
// but one wait for that one: an early child on screen that doesn't answer,
// which its parent's next children wait for, and all that is off screen.
// The cancel itself wakes them: they end even while that one's call goes on.
func TestACancelledVerifiedReadEndsAtOnce(t *testing.T) {
	within := func(what string, done <-chan struct{}) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: it goes on", what)
		}
	}
	workers := func() int {
		buf := make([]byte, 1<<20)
		return strings.Count(string(buf[:runtime.Stack(buf, true)]), ".(*walk).worker(")
	}
	for _, c := range []struct {
		stuck         string // in the lists by index, on screen and off
		ignoresCancel bool   // its call goes on after the cancel, until it is let go
	}{{p + "52100", false}, {p + "53100", false}, {p + "52100", true}, {p + "53100", true}} {
		stuck := c.stuck
		letGo := make(chan struct{})
		f := mixedBus(t)
		f.delayFor = func(path dbus.ObjectPath, _ string) time.Duration {
			switch {
			case string(path) != stuck:
				return 0
			case c.ignoresCancel:
				<-letGo
				return 0
			}
			return time.Hour
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := newTestReader(f)
		r.conn = f
		wk := &walk{r: r, ctx: ctx, app: f.app, limits: defaultLimits, verify: true}
		done := make(chan struct{})
		go func() {
			defer close(done)
			wk.read(p + "30")
		}()
		asked := func() int {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.calls
		}
		// Only the one that is stuck is busy, and nothing more is asked.
		left := 0
		for last, same, deadline := 0, 0, time.Now().Add(10*time.Second); same < 5; time.Sleep(20 * time.Millisecond) {
			n, busy := asked(), 0
			if n > 0 { // it has begun
				wk.mu.Lock()
				busy, left = wk.busy, len(wk.inView)+len(wk.later)
				wk.mu.Unlock()
			}
			if same++; busy != 1 || n != last {
				last, same = n, 0
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: the others never waited: %d busy", stuck, busy)
			}
		}
		if stuck == p+"52100" && left == 0 {
			t.Fatalf("%s: nothing waits for it", stuck)
		}
		before := asked()
		cancel()
		if c.ignoresCancel {
			for deadline := time.Now().Add(5 * time.Second); workers() != 1; time.Sleep(5 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Errorf("%s: %d workers left, want the one that is stuck", stuck, workers())
					break
				}
			}
		}
		close(letGo)
		within(stuck, done)
		if n := asked() - before; n > inFlight {
			t.Errorf("%s: %d more calls once it was cancelled", stuck, n)
		}
		if r.wholeRead(context.Background(), wk, f.app, p+"30") {
			t.Errorf("%s: whole", stuck)
		}
	}
}

// A verified read reads an ordinary long paragraph whole, up to a limit for
// each name and one for all the long ones together, and says which are
// cut. It reads how each element, but no text, is displayed. Any other
// read does neither.
func TestAVerifiedReadSendsWholeTextAndHowItIsDisplayed(t *testing.T) {
	f := browserBus(t)
	long := func(n int) string { return strings.Repeat("a", n-1) + "z" }
	text := func(id string, n int) {
		f.add(p+id, &fakeObj{role: roleStatic, name: long(n), states: show(), parent: p + "60", attrs: map[string]string{"display": "never read"}})
	}
	f.add(p+"60", &fakeObj{role: 73, states: show(), parent: p + "30", attrs: map[string]string{"display": "block", "tag": "p"}})
	text("61", 5000)
	text("62", defaultLimits.Name)
	text("63", defaultLimits.Name+1)
	f.add(p+"64", &fakeObj{role: roleStatic, states: show(), parent: p + "60", attrs: map[string]string{"display": "inline"}}) // an em
	f.add(p+"65", &fakeObj{role: roleStatic, name: "still", states: show(), parent: p + "64"})
	f.add(p+"66", &fakeObj{role: 85, states: show(), parent: p + "60", noAttrs: true})
	read := func(r *treeReader, query string) map[string]treeNode {
		t.Helper()
		out, code := getTree(t, r, query)
		if code != http.StatusOK || out.Whole != (query != "") {
			t.Fatalf("%q: %d, whole %v", query, code, out.Whole)
		}
		byID := map[string]treeNode{}
		for _, n := range out.Nodes {
			byID[strings.TrimPrefix(n.ID, p)] = n
		}
		return byID
	}
	got := read(newTestReader(f), "?verify=1")
	for id, want := range map[string]struct {
		size    int
		cut     bool
		display string
	}{
		"60": {0, false, "block"}, "61": {5000, false, ""}, "62": {defaultLimits.Name, false, ""}, "63": {defaultLimits.Name, true, ""},
		"64": {0, false, "inline"}, "65": {5, false, ""}, "66": {0, false, ""}, "33": {5, false, "inline-block"},
	} {
		if n := got[id]; len(n.Name) != want.size || n.NameCut != want.cut || n.Display != want.display {
			t.Errorf("%s: %d bytes, cut %v, display %q; want %+v", id, len(n.Name), n.NameCut, n.Display, want)
		}
	}
	for id, n := range read(newTestReader(f), "") {
		if len(n.Name) > defaultLimits.String || n.NameCut || n.Display != "" {
			t.Errorf("unasked, %s: %d bytes, cut %v, display %q", id, len(n.Name), n.NameCut, n.Display)
		}
	}
	// All the long names together: those past the limit are cut to what
	// any other read sends.
	r := newTestReader(f)
	r.limits.LongNames = 5000
	cut, whole := 0, 0
	for _, id := range []string{"61", "62", "63"} {
		switch n := read(r, "?verify=1")[id]; {
		case n.NameCut && len(n.Name) == defaultLimits.String:
			cut++
		case !n.NameCut && len(n.Name) == 5000:
			whole++
		}
	}
	if cut < 2 || cut+whole != 3 {
		t.Errorf("past the limit for all: %d cut, %d whole", cut, whole)
	}
}
