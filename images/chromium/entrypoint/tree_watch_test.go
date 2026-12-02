package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/db"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
	"github.com/Oni-giri/browser-pier/internal/sessions/sessionstest"
	"github.com/Oni-giri/browser-pier/internal/watch"
)

// livePage is a page on the fake bus that changes as it is read, the
// browser of a session whose watch looks for its pop-up. This is the
// reader, its control socket, what reads it and the session's watch.
type livePage struct {
	f *fakeA11yBus
	// parts are the ids of what changes, by name: they change too.
	parts map[string]string
	next  int // the last id given
	held  bool
	// asked is how many children of the long list a read has asked for by
	// their index.
	asked   int
	changed bool // since the read began
	changes int  // the reads it changed in

	mu     sync.Mutex
	began  int
	closed int      // how many had begun as the pop-up closed
	ended  chan int // the reads that ended, by when they began

	m         *sessions.Manager
	id, watch string
	after     uint64
}

// longList is how many the page's long list has, read by their index.
const longList = 3 * fewKids

const livePopUp = p + "90"

// put adds an element to parent, at an index (-1: last).
func (g *livePage) put(parent string, at int, role uint32, states uint64, name string) string {
	g.next++
	id := fmt.Sprintf("%s%d", p, 10000+g.next)
	g.f.objs[id] = &fakeObj{role: role, states: states, name: name, parent: parent}
	o := g.f.objs[parent]
	if at < 0 {
		at = len(o.kids)
	}
	o.kids = slices.Insert(slices.Clone(o.kids), at, id)
	return id
}

// list adds a list of items, each with its text in it, to the page.
func (g *livePage) list(part string, at, items int, states uint64) {
	id := g.put(p+"30", at, 31, states, "")
	g.parts[part] = id
	for i := range items {
		g.put(g.put(id, -1, 32, states, ""), -1, roleStatic, states, fmt.Sprint(part, " ", i))
	}
}

// kid is one of the elements in a part of the page.
func (g *livePage) kid(part string, at int) string { return g.f.objs[g.parts[part]].kids[at] }

// swap replaces one of the elements in a part with another like it.
func (g *livePage) swap(part string, at int, states uint64) {
	parent := g.parts[part]
	g.f.drop(g.kid(part, at), g.held)
	g.put(g.put(parent, at, 32, states, ""), -1, roleStatic, states, "another")
}

// shows opens or closes the page's pop-up.
func (g *livePage) shows(it bool) {
	g.f.mu.Lock()
	defer g.f.mu.Unlock()
	doc := g.f.objs[p+"30"]
	doc.kids = slices.DeleteFunc(slices.Clone(doc.kids), func(id string) bool { return id == livePopUp })
	if it {
		doc.kids = append(doc.kids, livePopUp)
		return
	}
	g.mu.Lock()
	g.closed = g.began
	g.mu.Unlock()
}

// startLivePage opens the page with its pop-up, and sets a watch for it.
// change, called as each call is made until it has changed the page, with
// the bus's lock held, reports whether it did.
func startLivePage(t *testing.T, held bool, change func(g *livePage, path, method string) bool) *livePage {
	t.Helper()
	g := &livePage{f: browserBus(t), parts: map[string]string{}, held: held, ended: make(chan int, 100)}
	g.list("off screen", -1, 8, 1<<stateVisible)
	g.list("on screen", -1, 8, show())
	g.list("long", -1, longList, show())
	g.parts["timer"] = g.put(p+"30", -1, 73, show(), "")
	g.put(g.parts["timer"], -1, roleStatic, show(), "0:01")
	g.f.objs[livePopUp] = &fakeObj{role: roleStatic, name: "Are you still here?", states: show(), parent: p + "30"}
	g.shows(true)
	g.f.onObject = func(path, method string) {
		switch {
		case path == p+"30" && method == ifAccessible+".GetRole":
			// The document, before anything in it is read, and after.
			g.asked, g.changed = 0, false
		case path == g.parts["long"] && method == ifAccessible+".GetChildAtIndex":
			g.asked++
		}
		if !g.changed && change(g, path, method) {
			g.changed = true
			g.changes++
		}
	}
	tree := http.NewServeMux()
	newTestReader(g.f).register(tree)
	control := http.NewServeMux()
	control.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	control.HandleFunc("GET /tree", func(w http.ResponseWriter, req *http.Request) {
		g.mu.Lock()
		g.began++
		this := g.began
		g.mu.Unlock()
		tree.ServeHTTP(w, req)
		g.ended <- this
	})
	control.HandleFunc("POST /input/release", sessionstest.AnswerLift)
	g.m, g.id = watchedSession(t, control)
	w, err := g.m.SetWatch(context.Background(), g.id, "tok", "tok", sessions.WatchSpec{Kind: sessions.WatchText, Text: "still here",
		Interval: 5 * time.Second, Cooldown: new(time.Duration)})
	if err != nil {
		t.Fatal(err)
	}
	g.watch = w.ID
	return g
}

// told reads the watch's events, waiting for one.
func (g *livePage) told(wait time.Duration) (events int, err error) {
	got, err := g.m.WatchEvents(context.Background(), g.id, "tok", "tok", g.after, wait)
	if err == nil {
		g.after = got.Cursor
	}
	return len(got.Events), err
}

// looked waits for a read that began once the pop-up had closed to end.
func (g *livePage) looked() (last int, ok bool) {
	for deadline := time.After(20 * time.Second); last <= g.closed; {
		select {
		case last = <-g.ended:
		case <-deadline:
			return last, false
		}
	}
	return last, true
}

// However a page changes during every read of it, a text appearing is told
// of again when its pop-up opens a second time: what goes as it is read is
// gone, so each read is whole, and one without the pop-up re-arms the
// watch. Whatever goes does so twice, once so that the bus no longer knows
// it, and once so that it is still held there, defunct. On a page that
// doesn't change, a pop-up that stays open is told of once.
//
// The pages go through this together, as each takes two of a watch's
// intervals.
func TestAPageThatChangesInEveryReadDoesNotHideASecondPopUp(t *testing.T) {
	const role, byIndex = ifAccessible + ".GetRole", ifAccessible + ".GetChildAtIndex"
	half := func(g *livePage, path, method string) bool {
		return path == g.parts["long"] && method == byIndex && g.asked == longList/2
	}
	leaves := map[string]func(g *livePage, path, method string) bool{
		"a listed child on screen goes as it is read": func(g *livePage, path, method string) bool {
			if path != g.kid("on screen", 7) || method != role {
				return false
			}
			g.swap("on screen", 7, show())
			return true
		},
		// Its list's attributes are read once its children are listed, by
		// the same worker, which queues them after that, to wait for all
		// that is on screen. So it goes between the two in every read,
		// whatever the others do.
		"a listed child off screen goes as it waits": func(g *livePage, path, method string) bool {
			if path != g.parts["off screen"] || method != ifAccessible+".GetAttributes" {
				return false
			}
			g.swap("off screen", 7, 1<<stateVisible)
			return true
		},
		"a child read by its index goes as it is read": func(g *livePage, path, method string) bool {
			if path != g.kid("long", longList/2) || method != role {
				return false
			}
			g.swap("long", longList/2, show())
			return true
		},
		"a child read by its index goes before it is asked for": func(g *livePage, path, method string) bool {
			if !half(g, path, method) {
				return false
			}
			g.f.drop(g.kid("long", len(g.f.objs[path].kids)-10), g.held)
			return true
		},
		"a part of the page goes, with what is in it": func(g *livePage, path, method string) bool {
			if path != g.f.objs[g.kid("on screen", 3)].kids[0] || method != role {
				return false
			}
			g.f.drop(g.parts["on screen"], g.held)
			g.list("on screen", -1, 8, show())
			return true
		},
		"a long list goes as its children are read": func(g *livePage, path, method string) bool {
			if !half(g, path, method) {
				return false
			}
			g.f.drop(path, g.held)
			g.list("long", -1, longList, show())
			return true
		},
		"a text is replaced, as a timer's is": func(g *livePage, path, method string) bool {
			if path != g.kid("timer", 0) || method != role {
				return false
			}
			g.f.drop(path, g.held)
			g.put(g.parts["timer"], -1, roleStatic, show(), "0:02")
			return true
		},
	}
	stays := map[string]func(g *livePage, path, method string) bool{
		"one is added first": func(g *livePage, path, method string) bool {
			return half(g, path, method) && g.put(path, 0, 32, show(), "") != ""
		},
		"one is added last": func(g *livePage, path, method string) bool {
			return half(g, path, method) && g.put(path, -1, 32, show(), "") != ""
		},
	}
	nothing := func(*livePage, string, string) bool { return false }
	open := startLivePage(t, false, nothing)
	pages := map[string]*livePage{}
	for name, change := range leaves {
		pages[name+", unknown"] = startLivePage(t, false, change)
		pages[name+", held"] = startLivePage(t, true, change)
	}
	for name, change := range stays {
		pages[name] = startLivePage(t, false, change)
	}
	pages["nothing changes"] = startLivePage(t, false, nothing)

	for name, g := range pages {
		if n, err := g.told(20 * time.Second); n != 1 || err != nil {
			t.Fatalf("%s: the first pop-up: %d events, %v", name, n, err)
		}
		g.shows(false)
	}
	for name, g := range pages {
		last, ok := g.looked()
		g.f.mu.Lock()
		changes := g.changes
		g.f.mu.Unlock()
		if !ok || (name != "nothing changes" && changes < last) {
			t.Fatalf("%s: %d changes in %d reads, with one without the pop-up %v", name, changes, last, ok)
		}
	}
	// What was told of since the pop-up closed would be of the first.
	for name, g := range pages {
		if n, err := g.told(0); n != 0 || err != nil {
			t.Errorf("%s: told of %d, with no pop-up, %v", name, n, err)
		}
		g.shows(true)
	}
	deadline := time.Now().Add(20 * time.Second) // theirs together
	for name, g := range pages {
		if n, err := g.told(max(0, time.Until(deadline))); n != 1 || err != nil {
			t.Errorf("%s: the second pop-up: %d events, %v", name, n, err)
		}
	}
	open.closed = 2 // it waits for the third
	if _, ok := open.looked(); !ok {
		t.Error("a pop-up that stays open wasn't looked at three times")
	}
	if n, err := open.told(0); n != 1 || err != nil {
		t.Errorf("a pop-up that stays open was told of %d times, %v", n, err)
	}
}

// watchedSession is a Visual-mode session of the real manager, with the
// real sources of its watches, whose browser is control.
func watchedSession(t *testing.T, control http.Handler) (*sessions.Manager, string) {
	t.Helper()
	ctx := context.Background()
	dir, err := os.MkdirTemp("", "tw") // short: it holds a Unix socket
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	d, err := db.Open(ctx, filepath.Join(dir, "browserpier.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	rt := sessionstest.New(dir)
	rt.Control = control
	m, err := sessions.NewManager(d, rt, sessions.Layout{DataDir: dir, HostDataDir: dir, UID: os.Getuid(), GID: os.Getgid()}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	m.SetWatchSources(watch.New(m))
	if _, err := m.Profiles().Create(ctx, profiles.New("w")); err != nil {
		t.Fatal(err)
	}
	s, _, err := m.Start(ctx, "w", profiles.ModeVisual)
	if err != nil || strings.TrimSpace(s.ID) == "" {
		t.Fatalf("%+v, %v", s, err)
	}
	return m, s.ID
}
