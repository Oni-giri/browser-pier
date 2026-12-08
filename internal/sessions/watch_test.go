package sessions

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/profiles"
)

// fakeSources are a browser for watches to look at.
type fakeSources struct {
	mu       sync.Mutex
	grid     []byte
	gridErr  error
	tabs     []Tab
	tabsErr  error
	page     string // its text, in lower case
	complete bool
	doc      string // which document it is
	textErr  error
	shot     []byte
	shotErr  error
	// Phase 2's sources (watch_phase2_test.go).
	peak         float64
	soundErr     error
	window       time.Duration
	choosers     []string
	chooserErr   error
	downloads    []DownloadFile
	downloadErr  error
	visible      map[string]bool // by target
	elemComplete bool
	elemErr      error
	snap         string
	snapErr      error
	snapGen      uint64
	reads        map[string]int
	// during, if set, runs as each read is made, with its context.
	during func(what string, ctx context.Context)
}

func newFakeSources() *fakeSources {
	return &fakeSources{grid: gridOf(100), tabs: []Tab{{ID: "a", URL: "https://x.example/", Title: "X"}},
		complete: true, doc: "doc-1", shot: []byte("png"), reads: map[string]int{},
		peak: -90, visible: map[string]bool{}, elemComplete: true, snap: "snap"}
}

func (f *fakeSources) read(ctx context.Context, what string) {
	f.mu.Lock()
	f.reads[what]++
	during := f.during
	f.mu.Unlock()
	if during != nil {
		during(what, ctx)
	}
}

func (f *fakeSources) set(change func(f *fakeSources)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

func (f *fakeSources) count(what string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads[what]
}

func (f *fakeSources) Grid(ctx context.Context, _ Session, _ *Region) ([]byte, error) {
	f.read(ctx, "grid")
	f.mu.Lock()
	defer f.mu.Unlock()
	return bytes.Clone(f.grid), f.gridErr
}

func (f *fakeSources) Tabs(ctx context.Context, _ Session) ([]Tab, error) {
	f.read(ctx, "tabs")
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.tabs), f.tabsErr
}

func (f *fakeSources) Text(ctx context.Context, _ Session, texts []string) (TextSeen, error) {
	f.read(ctx, "text")
	f.mu.Lock()
	defer f.mu.Unlock()
	out := TextSeen{Complete: f.complete, Doc: f.doc}
	for _, t := range texts {
		out.Found = append(out.Found, strings.Contains(f.page, strings.ToLower(t)))
	}
	return out, f.textErr
}

func (f *fakeSources) Screenshot(ctx context.Context, _ Session, _ *Region, _ int) ([]byte, error) {
	f.read(ctx, "shot")
	f.mu.Lock()
	defer f.mu.Unlock()
	return bytes.Clone(f.shot), f.shotErr
}

// gridOf is a grid of one brightness.
func gridOf(luma byte) []byte { return bytes.Repeat([]byte{luma}, GridSize) }

// gridWith is gridOf(100) with percent of its cells different.
func gridWith(percent int) []byte {
	g := gridOf(100)
	for i := range GridSize * percent / 100 {
		g[i] = 200
	}
	return g
}

// watchFixture is a running session whose watches the test looks for.
type watchFixture struct {
	*fixture
	src     *fakeSources
	s       Session
	advance func(time.Duration)
}

func newWatchFixture(t *testing.T) *watchFixture {
	t.Helper()
	return newWatchFixtureIn(t, profiles.ModeVisual)
}

func newWatchFixtureIn(t *testing.T, mode profiles.Mode) *watchFixture {
	t.Helper()
	f := &watchFixture{fixture: newFixture(t), src: newFakeSources()}
	f.m.SetWatchSources(f.src)
	f.m.watchByHand = true
	f.advance = f.clock()
	var err error
	if f.s, _, err = f.m.Start(context.Background(), "google", mode); err != nil {
		t.Fatal(err)
	}
	f.advance(agentQuiet + time.Second)
	return f
}

// newWatchFixtureFor is a session that takes spec: Visual mode refuses a
// text that goes.
func newWatchFixtureFor(t *testing.T, spec WatchSpec) *watchFixture {
	t.Helper()
	if spec.Gone {
		return newWatchFixtureIn(t, profiles.ModeAPI)
	}
	return newWatchFixture(t)
}

func (f *watchFixture) live() *live {
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	return f.m.live["google"]
}

func (f *watchFixture) set(token string, spec WatchSpec) WatchInfo {
	f.t.Helper()
	w, err := f.m.SetWatch(context.Background(), f.s.ID, token, "agent-"+token, spec)
	if err != nil {
		f.t.Fatal(err)
	}
	return w
}

// poll reads a token's events after a cursor, without waiting.
func (f *watchFixture) poll(token string, after uint64) WatchEvents {
	f.t.Helper()
	out, err := f.m.WatchEvents(context.Background(), f.s.ID, token, "agent-"+token, after, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

// looks moves the clock on and looks at a source.
func (f *watchFixture) look(src watchSource, after time.Duration) lookDone {
	f.advance(after)
	return f.m.look(f.live(), src)
}

// fired is how many times a token's one watch has fired.
func (f *watchFixture) fired(token string) int {
	f.t.Helper()
	ws := f.m.Watches(f.s.ID, token)
	if len(ws) != 1 {
		f.t.Fatalf("%d watches", len(ws))
	}
	return ws[0].Fired
}

// wantFired checks how many times the token's watch has fired.
func (f *watchFixture) wantFired(what string, n int) {
	f.t.Helper()
	if got := f.fired("tok"); got != n {
		f.t.Fatalf("%s: fired %d times, want %d", what, got, n)
	}
}

// wantBytes checks that what watches are counted to hold is what they do.
func (f *watchFixture) wantBytes() {
	f.t.Helper()
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	total := 0
	for _, l := range f.m.live {
		n := 0
		for _, q := range l.queues {
			for _, e := range q.events {
				n += e.size()
			}
		}
		if n != l.watchBytes {
			f.t.Fatalf("%s: counted %d bytes, holds %d", l.sess.ID, l.watchBytes, n)
		}
		total += n
	}
	if total != f.m.watchBytes {
		f.t.Fatalf("counted %d bytes in all, %d held", f.m.watchBytes, total)
	}
}

func seconds(n int) time.Duration { return time.Duration(n) * time.Second }

func cool(d time.Duration) *time.Duration { return &d }

func TestWatchSpecs(t *testing.T) {
	region := &Region{X: 10, Y: 10, W: 100, H: 100}
	for _, c := range []struct {
		name string
		spec WatchSpec
		ok   bool
		mode profiles.Mode
	}{
		{"a timer", WatchSpec{Kind: WatchTimer, Every: seconds(1)}, true, ""},
		{"a fast timer with a screenshot", WatchSpec{Kind: WatchTimer, Every: seconds(4), Screenshot: true}, false, ""},
		{"a timer with a screenshot", WatchSpec{Kind: WatchTimer, Every: seconds(5), Screenshot: true}, true, ""},
		{"a timer too fast", WatchSpec{Kind: WatchTimer, Every: 500 * time.Millisecond}, false, ""},
		{"a timer without a period", WatchSpec{Kind: WatchTimer}, false, ""},
		{"a timer with a cooldown", WatchSpec{Kind: WatchTimer, Every: seconds(1), Cooldown: cool(0)}, false, ""},
		{"changed", WatchSpec{Kind: WatchChanged}, true, ""},
		{"changed, all of it", WatchSpec{Kind: WatchChanged, Percent: 100}, false, ""},
		{"still", WatchSpec{Kind: WatchStill, For: seconds(10), Region: region, Screenshot: true, Width: 640}, true, ""},
		{"still without for", WatchSpec{Kind: WatchStill}, false, ""},
		{"still, negative", WatchSpec{Kind: WatchStill, For: -seconds(1)}, false, ""},
		{"still, every half second", WatchSpec{Kind: WatchStill, For: seconds(1), Interval: 500 * time.Millisecond}, false, ""},
		{"a region off the screen", WatchSpec{Kind: WatchChanged, Region: &Region{X: 5000, Y: 1, W: 10, H: 10}}, false, ""},
		{"a negative region", WatchSpec{Kind: WatchChanged, Region: &Region{X: -1, Y: 1, W: 10, H: 10}}, false, ""},
		{"a tiny region", WatchSpec{Kind: WatchChanged, Region: &Region{X: 1, Y: 1, W: 2, H: 10}}, false, ""},
		{"a huge region", WatchSpec{Kind: WatchChanged, Region: &Region{X: 1, Y: 1, W: 1 << 40, H: 10}}, false, ""},
		{"a region with nothing to show", WatchSpec{Kind: WatchURL, Region: region}, false, ""},
		{"an address with a shot of a region", WatchSpec{Kind: WatchURL, Region: region, Screenshot: true}, true, ""},
		{"a width without a screenshot", WatchSpec{Kind: WatchURL, Width: 100}, false, ""},
		{"text", WatchSpec{Kind: WatchText, Text: "still here", Gone: true}, true, ""},
		{"text at 2 s in API mode", WatchSpec{Kind: WatchText, Text: "x", Interval: seconds(2)}, true, profiles.ModeAPI},
		{"text at 2 s in Visual mode", WatchSpec{Kind: WatchText, Text: "x", Interval: seconds(2)}, false, profiles.ModeVisual},
		{"text without text", WatchSpec{Kind: WatchText}, false, ""},
		{"blank text", WatchSpec{Kind: WatchText, Text: " \n"}, false, ""},
		{"long text", WatchSpec{Kind: WatchText, Text: strings.Repeat("é", MaxWatchText+1)}, false, ""},
		{"broken text", WatchSpec{Kind: WatchText, Text: "\xff"}, false, ""},
		{"text in Visual mode", WatchSpec{Kind: WatchText, Text: "still here"}, true, profiles.ModeVisual},
		{"text gone in Visual mode", WatchSpec{Kind: WatchText, Text: "still here", Gone: true}, false, profiles.ModeVisual},
		{"text gone in no mode known", WatchSpec{Kind: WatchText, Text: "still here", Gone: true}, false, "other"},
		{"gone without text", WatchSpec{Kind: WatchTitle, Gone: true}, false, ""},
		{"text on a title", WatchSpec{Kind: WatchTitle, Text: "x"}, false, ""},
		{"session", WatchSpec{Kind: WatchSession, Once: true, KeepAlive: true}, true, ""},
		{"session with a screenshot", WatchSpec{Kind: WatchSession, Screenshot: true}, false, ""},
		{"session with an interval", WatchSpec{Kind: WatchSession, Interval: seconds(5)}, false, ""},
		{"too long", WatchSpec{Kind: WatchTabs, Life: MaxWatchLife + 1}, false, ""},
		{"a long cooldown", WatchSpec{Kind: WatchTabs, Cooldown: cool(2 * time.Hour)}, false, ""},
		{"nothing known", WatchSpec{Kind: "smell"}, false, ""},
	} {
		if c.mode == "" {
			c.mode = profiles.ModeAPI
		}
		got, err := c.spec.normalize(c.mode, 1280, 800)
		var we *WatchError
		if (err == nil) != c.ok || (err != nil && !errors.As(err, &we)) {
			t.Errorf("%s: %v", c.name, err)
		}
		if err == nil && got.Life == 0 {
			t.Errorf("%s: it lasts forever", c.name)
		}
	}
	// Every kind's default interval and the floor it has.
	for mode, text := range map[profiles.Mode]time.Duration{profiles.ModeAPI: seconds(2), profiles.ModeVisual: seconds(10)} {
		for spec, want := range map[WatchKind]time.Duration{WatchText: text, WatchURL: seconds(2), WatchChanged: seconds(2)} {
			in := WatchSpec{Kind: spec}
			if spec == WatchText {
				in.Text = "x"
			}
			if got, err := in.normalize(mode, 1280, 800); err != nil || got.Interval != want || *got.Cooldown != DefaultWatchCooldown {
				t.Errorf("%s in %s: every %v, cooldown %v, %v", spec, mode, got.Interval, got.Cooldown, err)
			}
		}
	}
}

// A session has at most 8 watches, and a token 4 of them.
func TestWatchesAreCapped(t *testing.T) {
	f := newWatchFixture(t)
	set := func(token string) error {
		_, err := f.m.SetWatch(context.Background(), f.s.ID, token, token, WatchSpec{Kind: WatchTabs})
		return err
	}
	for _, token := range []string{"a", "b"} {
		for i := range MaxTokenWatches {
			if err := set(token); err != nil {
				t.Fatalf("%s's watch %d: %v", token, i, err)
			}
		}
		if err := set(token); !errors.Is(err, ErrTooManyWatches) {
			t.Fatalf("%s's fifth: %v", token, err)
		}
	}
	if err := set("c"); !errors.Is(err, ErrTooManyWatches) {
		t.Fatalf("the session's ninth: %v", err)
	}
	if _, err := f.m.CancelWatch(f.s.ID, "a", f.m.Watches(f.s.ID, "a")[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := set("c"); err != nil {
		t.Fatalf("once one is cancelled: %v", err)
	}
}

// Setting a watch never reads the browser.
func TestSettingAWatchReadsNothing(t *testing.T) {
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchText, Text: "x", Screenshot: true})
	for _, what := range []string{"grid", "tabs", "text", "shot"} {
		if n := f.src.count(what); n != 0 {
			t.Errorf("setting a watch read %s %d times", what, n)
		}
	}
}

// Text that is there at the first look fires at once, as initial; then it
// fires each time it appears again, having gone, and the second time in a
// cooldown waits for its end.
func TestTextAppears(t *testing.T) {
	f := newWatchFixture(t)
	f.src.page = "are you still here?"
	w := f.set("tok", WatchSpec{Kind: WatchText, Text: "STILL Here", Cooldown: cool(seconds(30))})
	f.look(textSource, 0)
	out := f.poll("tok", 0)
	if len(out.Events) != 1 || out.Events[0].WatchID != w.ID || !out.Events[0].Initial || out.Events[0].What != `text "STILL Here" is on the page` {
		t.Fatalf("at the first look: %+v", out)
	}
	f.look(textSource, seconds(2))
	f.wantFired("still there", 1)
	f.src.set(func(s *fakeSources) { s.page = "" })
	f.look(textSource, seconds(2))
	f.src.set(func(s *fakeSources) { s.page = "still here" })
	f.look(textSource, seconds(2))
	f.wantFired("back in the cooldown", 1)
	f.look(textSource, seconds(26))
	f.wantFired("still there at the cooldown's end", 2)
	if got := f.poll("tok", out.Cursor); len(got.Events) != 1 || got.Events[0].Initial {
		t.Fatalf("the second: %+v", got)
	}
}

// A second appearance that has gone by the cooldown's end is not told.
func TestAnAppearanceGoneByTheCooldownsEndIsNotTold(t *testing.T) {
	f := newWatchFixture(t)
	f.src.page = "x"
	f.set("tok", WatchSpec{Kind: WatchText, Text: "x", Cooldown: cool(seconds(30))})
	f.look(textSource, 0)
	for i, page := range []string{"", "x", "", ""} {
		f.src.set(func(s *fakeSources) { s.page = page })
		f.look(textSource, seconds(9+i))
	}
	f.look(textSource, seconds(30))
	f.wantFired("gone", 1)
}

// What a look can't tell is neither true nor false: an incomplete or
// failed read never fires goes nor re-arms appears, whatever the order,
// but text found in an incomplete one is there.
func TestUnknownIsNotFalse(t *testing.T) {
	f := newWatchFixture(t)
	f.src.page = "x"
	f.src.complete = false
	f.set("tok", WatchSpec{Kind: WatchText, Text: "x", Cooldown: cool(0)})
	f.look(textSource, 0)
	out := f.poll("tok", 0)
	if len(out.Events) != 1 || out.Events[0].Initial {
		t.Fatalf("found on a page still loading: %+v", out) // there, but not on a loaded page
	}
	f.src.set(func(s *fakeSources) { s.page = "" })
	f.look(textSource, seconds(2)) // loading, not there: unknown
	f.src.set(func(s *fakeSources) { s.page = "x" })
	f.look(textSource, seconds(2))
	f.wantFired("seen gone only while loading", 1)
	f.src.set(func(s *fakeSources) { s.page, s.textErr = "", errors.New("timed out") })
	f.look(textSource, seconds(2))
	f.src.set(func(s *fakeSources) { s.page, s.textErr, s.complete = "x", nil, true })
	f.look(textSource, seconds(2))
	f.wantFired("a read that failed", 1)
	f.src.set(func(s *fakeSources) { s.page = "" })
	f.look(textSource, seconds(2))
	f.src.set(func(s *fakeSources) { s.page = "x" })
	f.look(textSource, seconds(2))
	f.wantFired("seen gone from a loaded page", 2)
}

// textLook is what one look at the page's text finds.
type textLook struct {
	doc, page  string
	incomplete bool
	failed     bool
	// fires is how many times the watch has fired after it, and waiting
	// how many waiting events it has queued.
	fires, waiting int
}

// looksAt makes the looks, 2 s apart, checking each.
func (f *watchFixture) looksAt(looks []textLook) {
	f.t.Helper()
	for i, k := range looks {
		f.src.set(func(s *fakeSources) {
			s.doc, s.page, s.complete, s.textErr = k.doc, k.page, !k.incomplete, nil
			if k.failed {
				s.textErr = errors.New("timed out")
			}
		})
		f.look(textSource, seconds(2))
		waiting := 0
		for _, e := range f.poll("tok", 0).Events {
			if e.Waiting {
				waiting++
			}
		}
		if got := f.fired("tok"); got != k.fires || waiting != k.waiting {
			f.t.Fatalf("look %d (%+v): fired %d times, %d waiting events", i, k, got, waiting)
		}
	}
}

// Visual mode refuses a watch for a text going, whatever else it asks, in
// BrowserPier's words, before anything of it is kept: no watch, queue, loop
// or log entry, not even a lookup of its token. It wakes none of the
// token's hibernating watches, and holds nothing. API mode takes it.
func TestVisualModeRefusesATextGoing(t *testing.T) {
	const why = "gone: Visual mode can't tell when text has gone, because pages can hide text from the accessibility tree while it's still on the screen. " +
		"Instead, use text without gone for text that should appear, or use still, changed or url_change"
	gone := WatchSpec{Kind: WatchText, Text: "cart", Gone: true}
	specs := map[string]WatchSpec{"alone": gone}
	for name, with := range map[string]func(*WatchSpec){
		"once":       func(s *WatchSpec) { s.Once = true },
		"screenshot": func(s *WatchSpec) { s.Screenshot, s.Region = true, &Region{X: 1, Y: 1, W: 100, H: 100} },
		"keep_alive": func(s *WatchSpec) { s.KeepAlive = true },
		"all three":  func(s *WatchSpec) { s.Once, s.Screenshot, s.KeepAlive = true, true, true },
	} {
		spec := gone
		with(&spec)
		specs[name] = spec
	}
	for name, spec := range specs {
		for _, token := range []string{"tok", "new"} {
			t.Run(name+"/"+token, func(t *testing.T) {
				f := newWatchFixture(t)
				f.m.watchByHand = false // a loop would start
				old := f.set("tok", WatchSpec{Kind: WatchSession, KeepAlive: true})
				f.advance(hibernateAfter)
				f.m.SetTokenCheck(func(context.Context, string) error {
					t.Error("its token was looked up: it had been registered")
					return nil
				})
				type kept struct {
					watches, queues, loops, bytes, log int
					idle                               time.Duration
					held                               int
					setAt                              time.Time
					tokens                             string
				}
				now := func() kept {
					tokens := f.m.ConnectedTokens()
					log := len(f.m.Activity(f.s.ID))
					s, _ := f.m.Live("google")
					f.m.mu.Lock()
					defer f.m.mu.Unlock()
					l := f.m.live["google"]
					return kept{len(l.watches), len(l.queues), len(l.watchLoops), f.m.watchBytes, log,
						l.idleLocked(f.m.now()), len(s.HeldByWatch), l.queues["tok"].setAt, strings.Join(tokens, " ")}
				}
				before := now()
				if before.watches != 1 || before.loops != 0 || before.idle == 0 || before.held != 0 {
					t.Fatalf("before: %+v", before)
				}
				_, err := f.m.SetWatch(context.Background(), f.s.ID, token, "agent-"+token, spec)
				var bad *WatchError
				if !errors.As(err, &bad) || err.Error() != why {
					t.Errorf("%v", err)
				}
				if after := now(); after != before {
					t.Errorf("it left %+v, from %+v", after, before)
				}
				if ws := f.m.Watches(f.s.ID, "tok"); len(ws) != 1 || ws[0].ID != old.ID || !ws[0].Hibernating {
					t.Errorf("the token's own: %+v", ws)
				}
				if n := f.src.count("text") + f.src.count("shot"); n != 0 {
					t.Errorf("the browser was read %d times", n)
				}
			})
		}
		t.Run(name+"/API mode", func(t *testing.T) {
			if w := newWatchFixtureIn(t, profiles.ModeAPI).set("tok", spec); !w.Gone {
				t.Errorf("%+v", w)
			}
		})
		t.Run(name+"/without gone", func(t *testing.T) {
			spec.Gone = false
			newWatchFixture(t).set("tok", spec)
		})
	}

	// A session that has ended is told of first, in either mode.
	for _, mode := range []profiles.Mode{profiles.ModeVisual, profiles.ModeAPI} {
		f := newWatchFixtureIn(t, mode)
		if _, err := f.m.Stop(context.Background(), f.s.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.SetWatch(context.Background(), f.s.ID, "tok", "tok", gone); !errors.Is(err, ErrNotRunning) {
			t.Errorf("%s, ended: %v", mode, err)
		}
	}
}

// text goes fires only once its text has been seen in a document, and a
// whole look at that same document no longer finds it.
func TestTextGoes(t *testing.T) {
	const a, b = "A", "B"
	for name, looks := range map[string][]textLook{
		"it goes, comes back and goes again": {
			{doc: a, page: "cart"}, {doc: a, page: "cart"},
			{doc: a, fires: 1}, {doc: a, fires: 1},
			{doc: a, page: "cart", fires: 1}, {doc: a, fires: 2},
		},
		"reloads, the text late": {
			{doc: a, page: "cart"}, {doc: b, incomplete: true}, {doc: b, waiting: 1}, {doc: b, page: "cart", waiting: 1},
			{doc: "C", waiting: 1}, {doc: "C", page: "cart", waiting: 1},
			{doc: "D", waiting: 1}, {doc: "E", waiting: 1}, {doc: "F", waiting: 1},
		},
		"another page, and back to one without it": {
			{doc: a, page: "cart"}, {doc: b, waiting: 1}, {doc: a, waiting: 1}, {doc: a, waiting: 1},
		},
		"another page, and back to one that has it": {
			{doc: a, page: "cart"}, {doc: b, waiting: 1}, {doc: a, page: "cart", waiting: 1}, {doc: a, fires: 1, waiting: 1},
		},
		"never there": {
			{doc: a, waiting: 1}, {doc: a, waiting: 1}, {doc: b, waiting: 1},
		},
		"not there at first, then it comes and goes": {
			{doc: a, waiting: 1}, {doc: a, page: "cart", waiting: 1}, {doc: a, fires: 1, waiting: 1},
		},
		"looks that can't tell": {
			{doc: a, page: "cart"},
			{doc: a, incomplete: true}, {doc: a, failed: true}, {page: ""}, {page: "", incomplete: true},
			{doc: a, page: "cart"},
			{doc: a, fires: 1},
		},
		"a look that names no document changes nothing, found or not": {
			{doc: a, page: "cart"}, {page: "cart"}, {page: ""}, {doc: a, fires: 1},
		},
		"one that can't tell is no first look": {
			{doc: a, incomplete: true}, {doc: a, failed: true}, {page: ""},
			{doc: a, page: "cart"}, {doc: a, fires: 1},
		},
		"found in a look cut short, it has been seen": {
			{doc: a, page: "cart", incomplete: true}, {doc: a, incomplete: true}, {doc: a, fires: 1},
		},
		"a look cut short at another document starts over": {
			{doc: a, page: "cart"}, {doc: b, incomplete: true}, {doc: a, waiting: 1},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWatchFixtureIn(t, profiles.ModeAPI)
			f.set("tok", WatchSpec{Kind: WatchText, Text: "cart", Gone: true, Cooldown: cool(0)})
			f.looksAt(looks)
			for _, e := range f.poll("tok", 0).Events {
				if e.Initial {
					t.Errorf("text goes is never initial: %+v", e)
				}
			}
		})
	}
}

// A text that goes again during the cooldown, and is still gone at its
// end, fires then; one that has come back by then doesn't.
func TestTextGoesInACooldown(t *testing.T) {
	for _, back := range []bool{false, true} {
		f := newWatchFixtureIn(t, profiles.ModeAPI)
		f.set("tok", WatchSpec{Kind: WatchText, Text: "cart", Gone: true, Cooldown: cool(seconds(30))})
		f.looksAt([]textLook{{doc: "A", page: "cart"}, {doc: "A", fires: 1}, {doc: "A", page: "cart", fires: 1}, {doc: "A", fires: 1}})
		want := 2
		if back {
			want = 1
			f.looksAt([]textLook{{doc: "A", page: "cart", fires: 1}})
		}
		f.look(textSource, seconds(30))
		f.wantFired(fmt.Sprintf("after the cooldown, back %v", back), want)
	}
}

// A watch for a text going that isn't there says so once, whatever comes
// after. That isn't a firing: it ends no once watch, starts no cooldown,
// takes no screenshot and isn't logged, and the watch still fires.
func TestAWaitingEventIsNoFiring(t *testing.T) {
	f := newWatchFixtureIn(t, profiles.ModeAPI)
	w := f.set("tok", WatchSpec{Kind: WatchText, Text: "cart", Gone: true, Once: true, Screenshot: true, Cooldown: cool(time.Hour)})
	f.src.set(func(s *fakeSources) { s.page = "" })
	f.look(textSource, 0)
	out := f.poll("tok", 0)
	if len(out.Events) != 1 {
		t.Fatalf("%+v", out)
	}
	e := out.Events[0]
	if !e.Waiting || e.Initial || e.HasScreenshot || e.ScreenshotMissing != "" || e.WatchID != w.ID || e.Kind != WatchText ||
		!strings.Contains(e.What, `text "cart" wasn't seen in the page's own text, outside its frames, at the first look`) {
		t.Errorf("%+v", e)
	}
	if n := f.src.count("shot"); n != 0 {
		t.Errorf("%d screenshots taken", n)
	}
	for _, a := range f.m.Activity(f.s.ID) {
		if a.Kind == KindTrigger {
			t.Errorf("logged %q", a.What)
		}
	}
	got := f.m.Watches(f.s.ID, "tok")
	if len(got) != 1 || got[0].Fired != 0 || !got[0].LastFired.IsZero() || got[0].TextSeen {
		t.Fatalf("%+v", got)
	}
	// Nothing makes it say so again.
	for name, interrupt := range f.interruptions() {
		interrupt()
		f.look(textSource, seconds(2))
		if out := f.poll("tok", 0); len(out.Events) != 1 {
			t.Errorf("after %s: %+v", name, out)
		}
	}
	f.src.set(func(s *fakeSources) { s.page = "cart" })
	f.look(textSource, seconds(2))
	if got := f.m.Watches(f.s.ID, "tok"); len(got) != 1 || !got[0].TextSeen {
		t.Errorf("once it has been there: %+v", got)
	}
	f.src.set(func(s *fakeSources) { s.page = "" })
	f.look(textSource, seconds(2))
	out = f.poll("tok", out.Cursor)
	if len(out.Events) != 1 || out.Events[0].Waiting || !out.Events[0].HasScreenshot || out.Events[0].What != `text "cart" is gone from the page's own text, outside its frames` {
		t.Errorf("then gone: %+v", out)
	}
	if got := f.m.Watches(f.s.ID, "tok"); len(got) != 0 {
		t.Errorf("a once watch that fired: %+v", got)
	}
}

// After anything that interrupts its looks, text goes starts over, so it
// never tells of what a person did, though the document is the same.
func TestTextGoesStartsOverAfterAnInterruption(t *testing.T) {
	for name := range (&watchFixture{fixture: &fixture{}}).interruptions() {
		t.Run(name, func(t *testing.T) {
			f := newWatchFixtureIn(t, profiles.ModeAPI)
			f.set("tok", WatchSpec{Kind: WatchText, Text: "cart", Gone: true, Cooldown: cool(0)})
			f.looksAt([]textLook{{doc: "A", page: "cart"}})
			f.interruptions()[name]()
			f.looksAt([]textLook{{doc: "A", waiting: 1}, {doc: "A", waiting: 1}, {doc: "A", page: "cart", waiting: 1}, {doc: "A", fires: 1, waiting: 1}})
		})
	}
}

// text appears is re-armed by any whole look without its text, at another
// document too: the second of two pop-ups is told of even when closing
// the first opened the page that shows it. One that can't tell never is.
func TestTextAppearsIsRearmedAcrossDocuments(t *testing.T) {
	for name, looks := range map[string][]textLook{
		"a second pop-up on another page": {
			{doc: "A", page: "pop-up", fires: 1}, {doc: "B", fires: 1}, {doc: "B", page: "pop-up", fires: 2},
		},
		"a reload is told of again": {
			{doc: "A", page: "pop-up", fires: 1}, {doc: "B", incomplete: true, fires: 1}, {doc: "B", fires: 1}, {doc: "B", page: "pop-up", fires: 2},
		},
		"looks that can't tell re-arm nothing": {
			{doc: "A", page: "pop-up", fires: 1}, {doc: "A", incomplete: true, fires: 1}, {doc: "A", failed: true, fires: 1},
			{doc: "B", incomplete: true, fires: 1}, {page: "", fires: 1}, {page: "pop-up", fires: 1}, {doc: "A", page: "pop-up", fires: 1},
		},
		"there on both pages, with no look between": {
			{doc: "A", page: "pop-up", fires: 1}, {doc: "B", page: "pop-up", fires: 2}, {doc: "B", page: "pop-up", fires: 2},
		},
		"on the second page while it loads": {
			{doc: "A", page: "pop-up", fires: 1}, {doc: "B", page: "pop-up", incomplete: true, fires: 2}, {doc: "B", page: "pop-up", fires: 2},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWatchFixture(t)
			f.set("tok", WatchSpec{Kind: WatchText, Text: "pop-up", Cooldown: cool(0)})
			f.looksAt(looks)
		})
	}
}

// A second pop-up on another page during the cooldown is told of at its
// end, if it still shows then.
func TestAnotherDocumentsTextWaitsForTheCooldown(t *testing.T) {
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchText, Text: "pop-up", Cooldown: cool(seconds(30))})
	f.looksAt([]textLook{{doc: "A", page: "pop-up", fires: 1}, {doc: "B", page: "pop-up", fires: 1}, {doc: "B", page: "pop-up", fires: 1}})
	f.look(textSource, seconds(30))
	f.wantFired("at its end", 2)
}

// Which document a look was of is only compared: it is in nothing a
// token, the admin or the log reads.
func TestWhichDocumentIsNeverTold(t *testing.T) {
	f := newWatchFixtureIn(t, profiles.ModeAPI)
	const doc = "SECRET-DOCUMENT-NAME"
	f.set("tok", WatchSpec{Kind: WatchText, Text: "cart", Gone: true, Cooldown: cool(0)})
	f.set("tok", WatchSpec{Kind: WatchText, Text: "cart", Cooldown: cool(0)})
	for _, page := range []string{"", "cart", "", "cart"} {
		f.src.set(func(s *fakeSources) { s.doc, s.page = doc, page })
		f.look(textSource, seconds(2))
	}
	out := f.poll("tok", 0)
	if len(out.Events) < 4 {
		t.Fatalf("%+v", out)
	}
	f.m.mu.Lock()
	watches := f.m.live["google"].watches
	kept := fmt.Sprintf("%+v", *watches[0])
	for _, w := range watches {
		if !w.inDoc || bytes.Contains(w.doc[:], []byte(doc[:6])) {
			t.Errorf("%s keeps its document as it is: in one %v, %q", w.id, w.inDoc, w.doc)
		}
	}
	f.m.mu.Unlock()
	for what, all := range map[string]string{"events": fmt.Sprintf("%+v", out), "watches": fmt.Sprintf("%+v", f.m.Watches(f.s.ID, "tok")),
		"the log": fmt.Sprintf("%+v", f.m.Activity(f.s.ID)), "what a watch keeps": kept} {
		if strings.Contains(all, doc) {
			t.Errorf("%s: %s", what, all)
		}
	}
}

// still fires only once its region has stayed the same a whole For from
// its baseline, never at once; any movement, and any stretch it didn't
// look through, starts the time again; it fires again only after moving.
func TestStillWaitsItsWholeTime(t *testing.T) {
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchStill, For: seconds(10), Cooldown: cool(0)})
	step := func(grid []byte, n int, what string, want int) {
		t.Helper()
		for range n {
			f.src.set(func(s *fakeSources) { s.grid = grid })
			f.poll("tok", 0) // its token polls on
			f.look(screenSource, seconds(2))
		}
		f.wantFired(what, want)
	}
	step(gridOf(100), 5, "8 s after the baseline", 0)
	step(gridOf(100), 1, "10 s after the baseline", 1)
	step(gridOf(100), 10, "still the same", 1)
	step(gridOf(105), 3, "a change within the noise", 1)
	step(gridWith(1), 3, "a change of 1%", 1)
	step(gridWith(20), 5, "8 s after it moved", 1)
	step(gridWith(20), 1, "10 s after it moved", 2)
	step(gridOf(100), 1, "it moved", 2)
	step(gridOf(100), 3, "6 s after it moved", 2)
	f.advance(time.Minute)
	step(gridOf(100), 5, "8 s after a minute without a look", 2)
	step(gridOf(100), 1, "10 s after a minute without a look", 3)
	f.src.set(func(s *fakeSources) { s.gridErr = errors.New("no display") })
	f.look(screenSource, seconds(2))
	f.wantFired("a read that failed", 3)
}

// A slow change adds up: still compares with its baseline, not the last
// look.
func TestStillSeesASlowChange(t *testing.T) {
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchStill, For: seconds(10), Cooldown: cool(0)})
	for i := range 20 {
		f.src.set(func(s *fakeSources) { s.grid = gridOf(byte(100 + 5*i)) })
		f.look(screenSource, seconds(2))
	}
	f.wantFired("a screen fading slowly", 0)
}

// changed takes its baseline at its first look; a video that plays fires
// once, and what it settles on is the next baseline.
func TestChanged(t *testing.T) {
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchChanged, Percent: 10, Cooldown: cool(0)})
	see := func(grid []byte, what string, want int) {
		t.Helper()
		f.src.set(func(s *fakeSources) { s.grid = grid })
		f.look(screenSource, seconds(2))
		f.wantFired(what, want)
	}
	see(gridOf(100), "the baseline", 0)
	see(gridWith(10), "10%", 0)
	see(gridWith(11), "11%", 1)
	for i := range 10 {
		see(gridWith(20+50*(i%2)), "a video playing", 1)
	}
	see(gridWith(70), "it settles", 1)
	see(gridWith(70), "settled", 1)
	see(gridOf(100), "the next change", 2)
	f.src.set(func(s *fakeSources) { s.grid = s.grid[:100] })
	f.look(screenSource, seconds(2))
	f.wantFired("a grid of the wrong size", 2)
}

// The address, title and tabs each fire at their next change, take it as
// their baseline, and ignore the rest.
func TestTabsWatches(t *testing.T) {
	for _, c := range []struct {
		kind  WatchKind
		fires int // of the five changes below
	}{{WatchURL, 2}, {WatchTitle, 1}, {WatchTabs, 2}} {
		t.Run(string(c.kind), func(t *testing.T) {
			f := newWatchFixture(t)
			f.set("tok", WatchSpec{Kind: c.kind, Cooldown: cool(0)})
			f.look(tabsSource, 0)
			f.look(tabsSource, seconds(2))
			f.wantFired("nothing changed", 0)
			for _, change := range []func(s *fakeSources){
				func(s *fakeSources) { // navigating: a title that is the address
					s.tabs = []Tab{{ID: "a", URL: "https://y.example/page", Title: "y.example/page"}}
				},
				func(s *fakeSources) { s.tabs[0].Title = "" },
				func(s *fakeSources) { s.tabs[0].Title = "Y" },
				func(s *fakeSources) { // a tab opens, in front
					s.tabs = append([]Tab{{ID: "b", URL: "https://z.example/", Title: "Y"}}, s.tabs...)
				},
				func(s *fakeSources) { // it closes, its address kept by the first
					s.tabs = []Tab{{ID: "a", URL: "https://z.example/", Title: "Y"}}
				},
			} {
				f.src.set(change)
				f.look(tabsSource, seconds(2))
			}
			f.wantFired("after the changes", c.fires)
			f.src.set(func(s *fakeSources) { s.tabs, s.tabsErr = nil, errors.New("busy") })
			f.look(tabsSource, seconds(2))
			f.src.set(func(s *fakeSources) { s.tabsErr = nil })
			f.look(tabsSource, seconds(2))
			f.wantFired("failed and empty reads", c.fires)
			out := f.poll("tok", 0)
			for _, e := range out.Events {
				if strings.Contains(e.What, "example") || strings.Contains(e.What, "Y") {
					t.Errorf("an event holds the page's text: %q", e.What)
				}
			}
		})
	}
}

// A timer fires each period, with nothing read, and never makes up for
// periods it missed.
func TestTimers(t *testing.T) {
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchTimer, Every: seconds(30)})
	f.look(timerSource, seconds(29))
	f.wantFired("before its period", 0)
	f.look(timerSource, seconds(1))
	f.wantFired("at its period", 1)
	if err := f.m.TakeControl(f.s.ID, "person"); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		f.poll("tok", 0) // its token polls on
		f.look(timerSource, seconds(30))
	}
	f.wantFired("with a person in control", 1)
	f.m.ReleaseControl(f.s.ID)
	f.poll("tok", 0)
	f.look(timerSource, seconds(1))
	f.wantFired("just after", 1)
	f.look(timerSource, seconds(29))
	f.wantFired("at the next period", 2)
	f.poll("tok", 0)
	f.look(timerSource, seconds(100)) // three periods and 10 s later
	f.wantFired("after a long gap", 3)
	f.look(timerSource, seconds(1))
	f.look(timerSource, seconds(1))
	f.wantFired("the periods missed aren't made up for", 3)
	f.poll("tok", 0) // before it hibernates
	f.look(timerSource, seconds(18))
	f.wantFired("at its own next period", 4)
}

// Watches on one source share each look.
func TestWatchesShareEachRead(t *testing.T) {
	f := newWatchFixture(t)
	region := &Region{X: 1, Y: 1, W: 100, H: 100}
	for _, token := range []string{"a", "b"} {
		f.set(token, WatchSpec{Kind: WatchText, Text: "x"})
		f.set(token, WatchSpec{Kind: WatchText, Text: "y"})
		f.set(token, WatchSpec{Kind: WatchChanged, Region: region})
		f.set(token, WatchSpec{Kind: WatchStill, For: seconds(3), Region: &Region{X: 1, Y: 1, W: 100, H: 100}})
	}
	f.look(textSource, 0)
	f.look(screenSource, 0)
	if n, g := f.src.count("text"), f.src.count("grid"); n != 1 || g != 1 {
		t.Errorf("%d reads of the text and %d of the same region, want one each", n, g)
	}
}

// interruptions are what interrupts watches' looks, and how it ends.
func (f *watchFixture) interruptions() map[string]func() {
	must := func(err error) {
		f.t.Helper()
		if err != nil {
			f.t.Fatal(err)
		}
	}
	return map[string]func(){
		"Take control": func() {
			must(f.m.TakeControl(f.s.ID, "person"))
			f.m.ReleaseControl(f.s.ID)
		},
		"a handoff": func() {
			_, err := f.m.SetNeedsHelp(f.s.ID, true)
			must(err)
			_, err = f.m.SetNeedsHelp(f.s.ID, false)
			must(err)
		},
		"a hold": func() {
			release, err := f.m.HoldSession(f.s.ID)
			must(err)
			release()
		},
		"a pause": func() {
			resume, err := f.m.PauseRecording(f.s.ID)
			must(err)
			resume()
		},
		"hibernating": func() {
			f.advance(hibernateAfter)
			f.poll("tok", 0)
		},
	}
}

// After an interruption, even one that began and ended between two looks,
// a change or a length of time is measured afresh, never across it, and
// text is judged by what is there now.
func TestWatchesBeginAfreshAfterAnInterruption(t *testing.T) {
	for name := range (&watchFixture{fixture: &fixture{}}).interruptions() {
		for _, c := range []struct {
			spec  WatchSpec
			fires int // just after, with the page changed meanwhile
		}{
			{WatchSpec{Kind: WatchChanged}, 0},
			{WatchSpec{Kind: WatchStill, For: seconds(4)}, 0},
			{WatchSpec{Kind: WatchURL}, 0},
			{WatchSpec{Kind: WatchTitle}, 0},
			{WatchSpec{Kind: WatchTabs}, 0},
			{WatchSpec{Kind: WatchText, Text: "pop-up"}, 1},
			{WatchSpec{Kind: WatchText, Text: "page", Gone: true}, 0},
		} {
			t.Run(name+"/"+string(c.spec.Kind), func(t *testing.T) {
				f := newWatchFixtureFor(t, c.spec)
				f.src.page = "page"
				c.spec.Cooldown = cool(0)
				f.set("tok", c.spec)
				src := c.spec.Kind.source()
				f.look(src, 0)
				f.look(src, seconds(2))
				f.wantFired("before", 0)
				f.interruptions()[name]()
				f.src.set(func(s *fakeSources) {
					s.page = "a pop-up"
					s.tabs = []Tab{{ID: "b", URL: "https://person.example/", Title: "Person"}, {ID: "c"}}
					if c.spec.Kind == WatchChanged {
						s.grid = gridWith(90)
					}
				})
				f.look(src, seconds(2))
				f.wantFired("just after", c.fires)
				f.look(src, seconds(2))
				f.wantFired("and the next look", c.fires)
				if c.spec.Kind == WatchStill {
					f.look(src, seconds(2))
					f.wantFired("a whole For after it", 1)
				}
			})
		}
	}
}

// Text that fired before an interruption, and is still there, is judged
// afresh; and so is an interruption of watches that aren't looked at.
func TestTextIsJudgedAfreshAfterAnInterruption(t *testing.T) {
	f := newWatchFixture(t)
	f.src.page = "pop-up"
	f.set("tok", WatchSpec{Kind: WatchText, Text: "pop-up", Cooldown: cool(0)})
	f.look(textSource, 0)
	f.look(textSource, seconds(2))
	f.wantFired("there at first", 1)
	f.interruptions()["Take control"]()
	f.look(textSource, seconds(2))
	f.look(textSource, seconds(2))
	f.wantFired("still there after the person", 2)
	if out := f.poll("tok", 0); len(out.Events) != 2 || out.Events[1].Initial {
		t.Errorf("only a watch's first look is initial: %+v", out)
	}
}

// An agent's own calls don't start a watch's time again: only skip looks.
func TestAnAgentsCallIsNoInterruption(t *testing.T) {
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchStill, For: seconds(10), Cooldown: cool(0)})
	f.look(screenSource, 0)
	for range 5 {
		_, done, err := f.m.AgentInput(context.Background(), f.s.ID, "tok")
		if err != nil {
			t.Fatal(err)
		}
		if got := f.look(screenSource, 0); !got.refused {
			t.Error("a look during an agent's input")
		}
		done()
		f.look(screenSource, seconds(2))
	}
	f.wantFired("10 s with the agent acting", 1)
}

// Nothing a look read is kept if it was cancelled first: no event, no
// baseline, whatever cancelled it, even when its read succeeds.
func TestACancelledLookKeepsNothing(t *testing.T) {
	for _, c := range []struct {
		spec WatchSpec
		do   string
	}{
		{WatchSpec{Kind: WatchText, Text: "secret"}, "Take control"},
		{WatchSpec{Kind: WatchText, Text: "secret"}, "AgentInput"},
		{WatchSpec{Kind: WatchURL}, "Take control"},
		{WatchSpec{Kind: WatchURL}, "AgentInput"},
		{WatchSpec{Kind: WatchChanged}, "Take control"},
		{WatchSpec{Kind: WatchChanged}, "AgentInput"},
	} {
		t.Run(string(c.spec.Kind)+"/"+c.do, func(t *testing.T) {
			f := newWatchFixture(t)
			f.src.page = "secret"
			f.set("tok", c.spec)
			did := make(chan error, 1)
			f.src.set(func(s *fakeSources) {
				s.during = func(_ string, ctx context.Context) {
					go func() {
						if c.do == "Take control" {
							did <- f.m.TakeControl(f.s.ID, "person")
							return
						}
						_, done, err := f.m.AgentInput(context.Background(), f.s.ID, "tok")
						if err == nil {
							done()
						}
						did <- err
					}()
					select {
					case <-ctx.Done(): // and the read succeeds all the same
					case <-time.After(5 * time.Second):
						t.Error("the look wasn't cancelled")
					}
				}
			})
			f.look(c.spec.Kind.source(), 0)
			if err := within(t, c.do, did); err != nil {
				t.Fatal(err)
			}
			f.wantFired("a cancelled look", 0)
			l := f.live()
			f.m.mu.Lock()
			defer f.m.mu.Unlock()
			if w := l.watches[0]; w.looked || w.grid != nil || w.have {
				t.Errorf("it kept what it read: looked %v, grid %v, value %v", w.looked, w.grid != nil, w.have)
			}
			if n := len(l.queues["tok"].events); n != 0 {
				t.Errorf("%d events queued", n)
			}
		})
	}
}

// A firing's screenshot is attached to its event, which waits for it, as
// do the events after it.
func TestAnEventWaitsForItsScreenshot(t *testing.T) {
	f := newWatchFixture(t)
	f.src.page = "x"
	f.set("tok", WatchSpec{Kind: WatchText, Text: "x", Screenshot: true})
	f.set("tok", WatchSpec{Kind: WatchTimer, Every: seconds(1)})
	f.src.set(func(s *fakeSources) {
		s.during = func(what string, _ context.Context) {
			if what != "shot" {
				return
			}
			if out := f.poll("tok", 0); len(out.Events) != 0 {
				t.Errorf("read before its screenshot was taken: %+v", out)
			}
			f.look(timerSource, seconds(1)) // fires behind it
			if out := f.poll("tok", 0); len(out.Events) != 0 {
				t.Errorf("read out of order: %+v", out)
			}
		}
	})
	f.look(textSource, 0)
	out := f.poll("tok", 0)
	if len(out.Events) != 2 || out.Events[0].Kind != WatchText || out.Events[1].Kind != WatchTimer || out.Cursor != out.Events[1].Cursor {
		t.Fatalf("%+v", out)
	}
	if e := out.Events[0]; !e.HasScreenshot || e.ScreenshotBytes != 3 || e.ScreenshotMissing != "" {
		t.Errorf("%+v", e)
	}
	png, err := f.m.WatchScreenshot(context.Background(), f.s.ID, "tok", out.Events[0].Cursor)
	if err != nil || string(png) != "png" {
		t.Errorf("the screenshot: %q, %v", png, err)
	}
	if _, err := f.m.WatchScreenshot(context.Background(), f.s.ID, "tok", out.Events[1].Cursor); !errors.Is(err, ErrNoScreenshot) {
		t.Errorf("an event without one: %v", err)
	}
	f.wantBytes()
}

// A screenshot refused, cancelled or failed leaves its event without it,
// saying so, and is never taken again: above all not once a person has
// had the browser, even if they handed it back before it began.
func TestAScreenshotIsNeverTakenAfterAPerson(t *testing.T) {
	for name, c := range map[string]struct {
		during func(f *watchFixture, what string, ctx context.Context)
		shots  int
		want   string
	}{
		"an agent's call": {func(f *watchFixture, what string, ctx context.Context) {
			if what == "shot" {
				go func() {
					if _, done, err := f.m.AgentInput(context.Background(), f.s.ID, "tok"); err == nil {
						done()
					}
				}()
				<-ctx.Done()
			}
		}, 1, noShotCancelled},
		"a person": {func(f *watchFixture, what string, ctx context.Context) {
			if what == "shot" {
				go func() { _ = f.m.TakeControl(f.s.ID, "person") }()
				<-ctx.Done()
			}
		}, 1, noShotCancelled},
		"a failure": {func(f *watchFixture, what string, _ context.Context) {
			if what == "shot" {
				f.src.set(func(s *fakeSources) { s.shotErr = errors.New("gst failed") })
			}
		}, 1, noShotFailed},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWatchFixture(t)
			f.src.page = "x"
			f.set("tok", WatchSpec{Kind: WatchText, Text: "x", Screenshot: true})
			f.src.set(func(s *fakeSources) {
				s.during = func(what string, ctx context.Context) { c.during(f, what, ctx) }
			})
			f.look(textSource, 0)
			out := f.poll("tok", 0)
			if len(out.Events) != 1 {
				t.Fatalf("%+v", out)
			}
			e := out.Events[0]
			if e.ScreenshotMissing != c.want || e.HasScreenshot != (c.want == "") {
				t.Errorf("%+v", e)
			}
			if n := f.src.count("shot"); n != c.shots {
				t.Errorf("%d screenshots taken", n)
			}
			f.wantBytes()
		})
	}

	// A person who had the browser between the firing and its screenshot.
	f := newWatchFixture(t)
	f.src.page = "x"
	f.set("tok", WatchSpec{Kind: WatchText, Text: "x", Screenshot: true})
	l := f.live()
	p, err := f.m.ProbeLease(context.Background(), f.s.ID)
	if err != nil {
		t.Fatal(err)
	}
	var shots []wantedShot
	p.Commit(func() {
		w := l.watches[0]
		e := w.event(nil, false)
		f.m.fireLocked(l, w, f.m.now(), e)
		shots = append(shots, wantedShot{tokenID: "tok", spec: w.spec, e: e})
	})
	p.Release()
	f.interruptions()["Take control"]()
	f.m.takeShots(l, f.s, p.epoch, shots)
	out := f.poll("tok", 0)
	if len(out.Events) != 1 || out.Events[0].ScreenshotMissing != noShotCancelled || f.src.count("shot") != 0 {
		t.Errorf("after a person had the browser: %+v, %d taken", out, f.src.count("shot"))
	}
}

// Events come in order, again until they have been read past, and a
// cursor the token was never given is refused.
func TestEventsAreReadAtLeastOnce(t *testing.T) {
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchTimer, Every: seconds(1)})
	for range 3 {
		f.look(timerSource, seconds(1))
	}
	first := f.poll("tok", 0)
	again := f.poll("tok", 0)
	if len(first.Events) != 3 || len(again.Events) != 3 || again.Cursor != first.Cursor {
		t.Fatalf("%+v, then %+v", first, again)
	}
	for i := 1; i < 3; i++ {
		if first.Events[i].Cursor != first.Events[i-1].Cursor+1 {
			t.Errorf("cursors %+v", first.Events)
		}
	}
	rest := f.poll("tok", first.Events[0].Cursor)
	if len(rest.Events) != 2 || rest.Events[0].Cursor != first.Events[1].Cursor {
		t.Fatalf("after the first: %+v", rest)
	}
	if none := f.poll("tok", first.Cursor); len(none.Events) != 0 || none.Cursor != first.Cursor {
		t.Fatalf("after the last: %+v", none)
	}
	if _, err := f.m.WatchEvents(context.Background(), f.s.ID, "tok", "tok", first.Cursor+1, 0); !errors.Is(err, ErrBadCursor) {
		t.Errorf("a cursor never given: %v", err)
	}
	if _, err := f.m.WatchScreenshot(context.Background(), f.s.ID, "tok", first.Events[0].Cursor); !errors.Is(err, ErrShotGone) {
		t.Errorf("the screenshot of an event read past: %v", err)
	}
	f.wantBytes()
}

// A poll that waits gets what fires meanwhile, and wakes when its caller
// goes.
func TestPollsWait(t *testing.T) {
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchTimer, Every: seconds(1)})
	poll := func(ctx context.Context) <-chan error {
		got := make(chan error, 1)
		go func() {
			out, err := f.m.WatchEvents(ctx, f.s.ID, "tok", "tok", 0, time.Minute)
			if err == nil && len(out.Events) != 1 {
				err = fmt.Errorf("%+v", out)
			}
			got <- err
		}()
		eventually(t, "the poll to wait", func() bool { return f.polling("tok") == 1 })
		return got
	}
	ctx, cancel := context.WithCancel(context.Background())
	got := poll(ctx)
	cancel()
	if err := within(t, "the caller gone", got); !errors.Is(err, context.Canceled) {
		t.Errorf("%v", err)
	}
	eventually(t, "the poll to end", func() bool { return f.polling("tok") == 0 })
	got = poll(context.Background())
	f.look(timerSource, seconds(1))
	if err := within(t, "an event", got); err != nil {
		t.Errorf("%v", err)
	}
}

func (f *watchFixture) polling(token string) int {
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	l := f.m.live["google"]
	if l == nil || l.queues[token] == nil {
		return 0
	}
	return l.queues[token].polls
}

// A token sees nothing of another's watches, events or cursors: whatever
// it asks with another's ids answers as for one that never was.
func TestTokensDoNotSeeEachOthersWatches(t *testing.T) {
	f := newWatchFixture(t)
	w := f.set("tok", WatchSpec{Kind: WatchTimer, Every: seconds(5), Screenshot: true})
	f.look(timerSource, seconds(5))
	mine := f.poll("tok", 0)
	if len(mine.Events) != 1 || !mine.Events[0].HasScreenshot {
		t.Fatalf("%+v", mine)
	}
	ctx := context.Background()
	for what, ask := range map[string]func(id string, cursor uint64) error{
		"cancel": func(id string, _ uint64) error { _, err := f.m.CancelWatch(f.s.ID, "other", id); return err },
		"renew": func(id string, _ uint64) error {
			_, err := f.m.RenewWatch(ctx, f.s.ID, "other", id, 0)
			return err
		},
		"screenshot": func(_ string, cursor uint64) error {
			_, err := f.m.WatchScreenshot(ctx, f.s.ID, "other", cursor)
			return err
		},
		"events": func(_ string, cursor uint64) error {
			out, err := f.m.WatchEvents(ctx, f.s.ID, "other", "other", cursor, 0)
			if len(out.Events) > 0 {
				t.Errorf("another token's events: %+v", out)
			}
			if err != nil && cursor == 0 {
				t.Errorf("a poll of its own: %v", err)
			}
			return err
		},
	} {
		cursor := mine.Events[0].Cursor
		if what == "events" {
			_ = ask("", 0)
			cursor += 1 << 20 // beyond any of the other's own
		}
		theirs, never := ask(w.ID, cursor), ask("w_never", cursor+1)
		if theirs == nil || !errors.Is(theirs, never) {
			t.Errorf("%s: another's says %v, none says %v", what, theirs, never)
		}
	}
	if got := f.m.Watches(f.s.ID, "other"); len(got) != 0 {
		t.Errorf("another token lists %+v", got)
	}
	f.wantFired("the other's calls changed nothing", 1)
	if got := f.poll("tok", 0); len(got.Events) != 1 {
		t.Errorf("the owner's events after another's polls: %+v", got)
	}
}

// Unread events are capped, and the next read says how many went.
func TestUnreadEventsAreCapped(t *testing.T) {
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchTimer, Every: seconds(1)})
	for range maxEvents + 5 {
		f.look(timerSource, seconds(1))
		f.m.mu.Lock()
		f.m.live["google"].queues["tok"].polledAt = f.m.now() // not hibernating
		f.m.mu.Unlock()
	}
	out := f.poll("tok", 0)
	if len(out.Events) != maxEvents || out.Dropped != 5 {
		t.Fatalf("%d events, %d dropped", len(out.Events), out.Dropped)
	}
	// The answer is lost: asked again, it says so again, and what more
	// are dropped meanwhile.
	if again := f.poll("tok", 0); again.Dropped != 5 || len(again.Events) != maxEvents {
		t.Errorf("asked again: %d dropped, %d events", again.Dropped, len(again.Events))
	}
	f.look(timerSource, seconds(1))
	if again := f.poll("tok", 0); again.Dropped != 6 || len(again.Events) != maxEvents {
		t.Errorf("with one more dropped: %d, %d events", again.Dropped, len(again.Events))
	}
	// From a cursor in what was dropped, only what comes after it.
	if part := f.poll("tok", out.Events[0].Cursor-3); part.Dropped != 3 {
		t.Errorf("from inside what was dropped: %d", part.Dropped)
	}
	// A cursor that says it was received ends it, whatever is asked next.
	if again := f.poll("tok", out.Cursor); again.Dropped != 0 || len(again.Events) != 1 {
		t.Errorf("read on: %d dropped, %d events", again.Dropped, len(again.Events))
	}
	if back := f.poll("tok", 0); back.Dropped != 0 || len(back.Events) != 1 {
		t.Errorf("asked from the start after that: %d dropped, %d events", back.Dropped, len(back.Events))
	}
	f.wantBytes()
}

// Events dropped behind one whose screenshot is being taken don't have a
// poll answer, and be asked again, at once: it waits for the event.
func TestDroppedEventsDoNotEndAWait(t *testing.T) {
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchTabs})
	f.m.mu.Lock()
	l := f.m.live["google"]
	q := l.queues["tok"]
	for range maxEvents + 3 {
		f.m.queueEventLocked(l, q, &event{pending: true})
	}
	first := q.events[0]
	f.m.mu.Unlock()
	got := make(chan WatchEvents, 1)
	go func() {
		out, err := f.m.WatchEvents(context.Background(), f.s.ID, "tok", "tok", 0, time.Minute)
		if err != nil {
			t.Error(err)
		}
		got <- out
	}()
	eventually(t, "the poll to wait", func() bool { return f.polling("tok") == 1 })
	notYet(t, "a poll with only a count to tell", got)
	f.m.mu.Lock()
	f.m.finishShotLocked(l, "tok", first, nil, noShotFailed)
	f.m.mu.Unlock()
	if out := within(t, "the event", got); len(out.Events) != 1 || out.Dropped != 3 {
		t.Errorf("%d events, %d dropped", len(out.Events), out.Dropped)
	}
}

// The final event counts what was never received: what is unread and
// what was dropped unread, not what was read past.
func TestTheFinalEventCountsWhatWasNeverReceived(t *testing.T) {
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchTimer, Every: seconds(1)})
	fire := func(n int) {
		for range n {
			f.look(timerSource, seconds(1))
			f.m.mu.Lock()
			f.m.live["google"].queues["tok"].polledAt = f.m.now()
			f.m.mu.Unlock()
		}
	}
	fire(3)
	f.poll("tok", f.poll("tok", 0).Cursor) // received
	fire(maxEvents + 4)
	if _, err := f.m.Stop(context.Background(), f.s.ID); err != nil {
		t.Fatal(err)
	}
	if out := f.poll("tok", 0); len(out.Events) != 1 || out.Events[0].Unread != maxEvents+4 {
		t.Errorf("%+v", out)
	}
}

// Each watch keeps its two newest unread screenshots, and a session's and
// everyone's are capped, the oldest going first; events keep their words.
func TestScreenshotsAreCapped(t *testing.T) {
	f := newWatchFixture(t)
	// A watch's own.
	f.set("tok", WatchSpec{Kind: WatchTimer, Every: seconds(5), Screenshot: true})
	for range 4 {
		f.look(timerSource, seconds(5))
	}
	out := f.poll("tok", 0)
	var has []bool
	for _, e := range out.Events {
		has = append(has, e.HasScreenshot)
		if e.HasScreenshot == e.ScreenshotEvicted || e.What == "" {
			t.Errorf("%+v", e)
		}
	}
	if !slices.Equal(has, []bool{false, false, true, true}) {
		t.Fatalf("screenshots %v", has)
	}
	if _, err := f.m.WatchScreenshot(context.Background(), f.s.ID, "tok", out.Events[0].Cursor); !errors.Is(err, ErrShotGone) {
		t.Errorf("an evicted one: %v", err)
	}
	f.wantBytes()

	// The session's.
	f = newWatchFixture(t)
	f.src.shot = make([]byte, 5<<20)
	for _, token := range []string{"a", "b"} {
		for range 2 {
			f.set(token, WatchSpec{Kind: WatchTimer, Every: seconds(5), Screenshot: true})
		}
	}
	f.look(timerSource, seconds(5))
	held := func(l *live) (n int) {
		f.m.mu.Lock()
		defer f.m.mu.Unlock()
		for _, q := range l.queues {
			for _, e := range q.events {
				if e.shot != nil {
					n++
				}
			}
		}
		return n
	}
	if n := held(f.live()); n != 3 {
		t.Errorf("a session holds %d screenshots of 5 MB, want 3", n)
	}
	f.wantBytes()

	// Everyone's: sessions made by hand, each within its own cap.
	f.m.mu.Lock()
	var lives []*live
	for i := range 6 {
		l := newLive(f.m.ctx, Session{ID: fmt.Sprintf("s%d", i), Profile: fmt.Sprintf("p%d", i), State: Running})
		f.m.live[l.sess.Profile] = l
		lives = append(lives, l)
		q := f.m.queueLocked(l, "tok", "tok")
		for j := range 2 {
			e := &event{WatchEvent: WatchEvent{At: f.m.now().Add(time.Duration(i) * time.Minute), WatchID: fmt.Sprintf("w%d-%d", i, j)}, pending: true}
			f.m.queueEventLocked(l, q, e)
			f.m.finishShotLocked(l, "tok", e, make([]byte, 7<<20), "")
		}
	}
	total := f.m.watchBytes
	f.m.mu.Unlock()
	if total > maxWatchBytes {
		t.Errorf("%d bytes held in all", total)
	}
	f.wantBytes()
	if n := held(lives[5]); n != 2 {
		t.Errorf("the newest session's: %d screenshots, want 2", n)
	}
	if n := held(f.live()); n != 0 {
		t.Errorf("the oldest screenshots: %d left", n)
	}
	f.m.mu.Lock()
	for _, l := range lives {
		delete(f.m.live, l.sess.Profile)
	}
	f.m.mu.Unlock()
}

// Whatever happens, in any order, what watches are counted to hold is
// what they do.
func TestWatchBytesAreCounted(t *testing.T) {
	f := newWatchFixture(t)
	rnd := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // a test's own
	f.src.page = "x"
	tokens := []string{"a", "b", "c"}
	last := map[string]uint64{}
	for i := range 600 {
		token := tokens[rnd.IntN(len(tokens))]
		f.src.set(func(s *fakeSources) {
			s.shot = make([]byte, rnd.IntN(3<<20)+1)
			s.page = strings.Repeat("x", rnd.IntN(2))
		})
		switch n := rnd.IntN(20); {
		case n < 4:
			_, _ = f.m.SetWatch(context.Background(), f.s.ID, token, token, WatchSpec{Kind: WatchText, Text: "x", Cooldown: cool(0), Screenshot: rnd.IntN(2) == 0, Once: rnd.IntN(4) == 0})
		case n < 6:
			_, _ = f.m.SetWatch(context.Background(), f.s.ID, token, token, WatchSpec{Kind: WatchTimer, Every: seconds(5), Screenshot: true})
		case n < 8:
			if ws := f.m.Watches(f.s.ID, token); len(ws) > 0 {
				_, _ = f.m.CancelWatch(f.s.ID, token, ws[0].ID)
			}
		case n < 11:
			out := f.poll(token, last[token])
			last[token] = out.Cursor
		case n < 12:
			f.m.DisconnectToken(token)
			last[token] = 0
		case n < 15:
			f.look(timerSource, seconds(5))
		default:
			f.look(textSource, seconds(1))
		}
		f.wantBytes()
		f.m.mu.Lock()
		over := f.m.live["google"].watchBytes > maxSessionBytes
		f.m.mu.Unlock()
		if over {
			t.Fatalf("step %d: over the session's cap", i)
		}
	}
	if _, err := f.m.Stop(context.Background(), f.s.ID); err != nil {
		t.Fatal(err)
	}
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	if f.m.watchBytes != 0 {
		t.Errorf("%d bytes counted once the session has ended", f.m.watchBytes)
	}
}

// Once a token is revoked, whatever the order of the revocation and its
// request, neither a watch nor a poll of it is left (as PROJ-206).
func TestNoWatchOrPollOutlivesItsToken(t *testing.T) {
	errLookup := errors.New("the database is locked")
	for name, check := range map[string]struct {
		check func(f *watchFixture) error // while the token is looked up
		want  error
	}{
		"revoked before":            {func(*watchFixture) error { return ErrRevoked }, ErrRevoked},
		"revoked during the lookup": {func(f *watchFixture) error { f.m.DisconnectToken("tok"); return nil }, ErrRevoked},
		"the lookup fails":          {func(*watchFixture) error { return errLookup }, errLookup},
	} {
		for _, what := range []string{"set", "poll"} {
			t.Run(name+"/"+what, func(t *testing.T) {
				f := newWatchFixture(t)
				checks := 0
				f.m.SetTokenCheck(func(_ context.Context, id string) error {
					checks++
					if got := f.m.ConnectedTokens(); !slices.Contains(got, id) {
						t.Errorf("looked up before it was registered: %v", got)
					}
					return check.check(f)
				})
				var err error
				if what == "set" {
					_, err = f.m.SetWatch(context.Background(), f.s.ID, "tok", "tok", WatchSpec{Kind: WatchTabs})
				} else {
					_, err = f.m.WatchEvents(context.Background(), f.s.ID, "tok", "tok", 0, time.Second)
				}
				if !errors.Is(err, check.want) || checks != 1 {
					t.Fatalf("%v after %d lookups, want %v", err, checks, check.want)
				}
				f.m.SetTokenCheck(nil)
				if got := f.m.ConnectedTokens(); len(got) != 0 {
					t.Errorf("still held by %v", got)
				}
				f.m.mu.Lock()
				defer f.m.mu.Unlock()
				if l := f.m.live["google"]; len(l.watches) != 0 || len(l.queues) != 0 {
					t.Errorf("left %d watches and %d queues", len(l.watches), len(l.queues))
				}
			})
		}
	}
}

// A revocation, as the CLI's is found, reaches a token that only has
// watches or a poll: both go, what it queued too, and its poll wakes.
func TestARevocationReachesWatchesAndPolls(t *testing.T) {
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchTimer, Every: seconds(1)})
	f.set("other", WatchSpec{Kind: WatchTabs})
	if got := f.m.ConnectedTokens(); !slices.Contains(got, "tok") {
		t.Fatalf("a token that only has a watch isn't looked at: %v", got)
	}
	f.look(timerSource, seconds(1))
	f.m.DisconnectToken("tok")
	if got := f.m.Watches(f.s.ID, "tok"); len(got) != 0 {
		t.Errorf("watches left: %+v", got)
	}
	if got := f.m.Watches(f.s.ID, "other"); len(got) != 1 {
		t.Errorf("another token's: %+v", got)
	}
	f.wantBytes()

	got := make(chan error, 1)
	go func() {
		_, err := f.m.WatchEvents(context.Background(), f.s.ID, "poller", "poller", 0, time.Minute)
		got <- err
	}()
	eventually(t, "the poll to wait", func() bool { return slices.Contains(f.m.ConnectedTokens(), "poller") })
	f.m.DisconnectToken("poller")
	if err := within(t, "the revoked poll", got); !errors.Is(err, ErrRevoked) {
		t.Errorf("a poll whose token is revoked: %v", err)
	}
}

// A session's end drops what is unread, leaving each token its final
// event, in fixed words with how many went, for 5 minutes or until the
// profile or the token goes.
func TestASessionsEndKeepsOnlyItsFinalEvent(t *testing.T) {
	for name, c := range map[string]struct {
		end  func(f *watchFixture) error
		want SessionEvent
		what string
	}{
		"stopped by an agent": {func(f *watchFixture) error {
			_, err := f.m.StopFor(context.Background(), f.s.ID, StopByAgent("rival's token"))
			return err
		}, BrowserStopped, "Stopped by an agent"},
		"stopped from the app": {func(f *watchFixture) error {
			_, err := f.m.Stop(context.Background(), f.s.ID)
			return err
		}, BrowserStopped, "Stopped from the app"},
		"crashed": {func(f *watchFixture) error { f.rt.Exit(f.s.ContainerID, 1); return nil },
			BrowserFailed, "The browser exited unexpectedly"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWatchFixture(t)
			const secret = "correct horse battery"
			f.src.page = secret
			f.set("tok", WatchSpec{Kind: WatchText, Text: secret, Screenshot: true})
			f.set("quiet", WatchSpec{Kind: WatchTabs})
			f.look(textSource, 0)
			polled := make(chan WatchEvents, 1)
			if err := f.m.RegisterSecret(f.s.ID, secret); err != nil {
				t.Fatal(err)
			}
			go func() {
				out, err := f.m.WatchEvents(context.Background(), f.s.ID, "waiting", "waiting", 0, time.Minute)
				if err != nil {
					t.Errorf("a poll waiting as the session ended: %v", err)
				}
				polled <- out
			}()
			eventually(t, "the poll to wait", func() bool { return f.polling("waiting") == 1 })
			if err := c.end(f); err != nil {
				t.Fatal(err)
			}
			if out := within(t, "the waiting poll", polled); !out.Ended || len(out.Events) != 1 || out.Events[0].Event != c.want {
				t.Errorf("a poll waiting: %+v", out)
			}
			eventually(t, "the session to end", func() bool { _, ok := f.m.Live("google"); return !ok })
			out := f.poll("tok", 0)
			if !out.Ended || len(out.Events) != 1 {
				t.Fatalf("%+v", out)
			}
			e := out.Events[0]
			unread := 1
			if c.want == BrowserStopped {
				unread = 1 // browser.stopping is told to session watches only
			}
			if e.Event != c.want || e.What != c.what || e.Unread != unread || e.HasScreenshot || e.WatchID != "" {
				t.Errorf("%+v", e)
			}
			if strings.Contains(fmt.Sprintf("%+v", out), secret) || strings.Contains(fmt.Sprintf("%+v", out), "rival") {
				t.Errorf("it holds more than fixed words: %+v", out)
			}
			if again := f.poll("tok", out.Cursor); len(again.Events) != 0 || !again.Ended {
				t.Errorf("read past: %+v", again)
			}
			if got := f.poll("quiet", 0); len(got.Events) != 1 || got.Events[0].Unread != 0 {
				t.Errorf("another token's: %+v", got)
			}
			if got := f.poll("nobody", 0); len(got.Events) != 0 || !got.Ended {
				t.Errorf("a token that never watched: %+v", got)
			}
			if _, err := f.m.WatchScreenshot(context.Background(), f.s.ID, "tok", 1); !errors.Is(err, ErrShotGone) {
				t.Errorf("its screenshot: %v", err)
			}
			f.m.DisconnectToken("quiet")
			if got := f.poll("quiet", 0); len(got.Events) != 0 {
				t.Errorf("a revoked token's: %+v", got)
			}
			f.advance(keptEndFor - time.Second)
			if got := f.poll("tok", 0); len(got.Events) != 1 {
				t.Errorf("before 5 minutes: %+v", got)
			}
			f.advance(time.Second)
			if got := f.poll("tok", 0); len(got.Events) != 0 {
				t.Errorf("after 5 minutes: %+v", got)
			}
		})
	}

	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchTabs})
	if _, err := f.m.Stop(context.Background(), f.s.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.m.DeleteProfile(context.Background(), "google"); err != nil {
		t.Fatal(err)
	}
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	if len(f.m.keptEnds) != 0 {
		t.Errorf("a deleted profile's sessions kept %d final events", len(f.m.keptEnds))
	}
}

// A condition quoted in an event is scrubbed as it is queued, and again
// as it is read, whole, before it is cut: a secret learnt since is hidden
// where it shows, and where the cut would leave its first characters.
func TestAConditionIsScrubbed(t *testing.T) {
	const before, later = "hunter2-hunter2", `later "quoted" secret`
	for name, cond := range map[string]string{
		"in what shows":  later + " and " + before,
		"across the cut": before + " " + strings.Repeat("y", 55) + " " + later,
	} {
		t.Run(name, func(t *testing.T) {
			f := newWatchFixture(t)
			if err := f.m.RegisterSecret(f.s.ID, before); err != nil {
				t.Fatal(err)
			}
			f.src.page = strings.ToLower(cond)
			f.set("tok", WatchSpec{Kind: WatchText, Text: cond})
			f.look(textSource, 0)
			f.m.mu.Lock()
			e := f.m.live["google"].queues["tok"].events[0]
			f.m.mu.Unlock()
			if strings.Contains(e.cond, "hunter2") || !strings.Contains(e.cond, later) {
				t.Errorf("queued as %q", e.cond)
			}
			if shown := f.poll("tok", 0).Events[0].What; !strings.Contains(shown, "later") {
				t.Fatalf("the secret wouldn't show anyway: %q", shown)
			}
			if err := f.m.RegisterSecret(f.s.ID, later); err != nil {
				t.Fatal(err)
			}
			out := f.poll("tok", 0)
			if len(out.Events) != 1 {
				t.Fatalf("%+v", out)
			}
			for _, leak := range []string{"hunter2", "later", "quoted"} {
				if strings.Contains(out.Events[0].What, leak) {
					t.Errorf("%q in %q", leak, out.Events[0].What)
				}
			}
		})
	}
}

// Without keep_alive, neither watches, their looks nor polls keep the
// browser from idling; with it, only while the token polls, and for 2 h
// since the browser was last used, however often they are set again.
func TestWatchesAndIdle(t *testing.T) {
	f := newWatchFixture(t)
	idle := func() time.Duration {
		f.m.mu.Lock()
		defer f.m.mu.Unlock()
		return f.m.live["google"].idleLocked(f.m.now())
	}
	was := idle()
	f.set("tok", WatchSpec{Kind: WatchTimer, Every: seconds(1), Screenshot: false})
	f.look(timerSource, seconds(1))
	f.poll("tok", 0)
	if got := idle(); got != was+time.Second {
		t.Fatalf("idle for %v with a watch, a look and a poll, want %v", got, was+time.Second)
	}

	w := f.set("tok", WatchSpec{Kind: WatchTabs, KeepAlive: true})
	if idle() != 0 {
		t.Fatal("a keep_alive watch just set doesn't hold the browser")
	}
	if s, _ := f.m.Live("google"); !slices.Equal(s.HeldByWatch, []string{"agent-tok"}) || len(s.InUseBy) != 0 {
		t.Errorf("HeldByWatch %v, InUseBy %v", s.HeldByWatch, s.InUseBy)
	}
	_, _, running := f.m.memoryInUse(context.Background(), 1)
	if len(running) != 1 || running[0].Why != "held by a watch (agent-tok)" {
		t.Errorf("the memory report: %+v", running)
	}
	f.advance(hibernateAfter - time.Second)
	if idle() != 0 {
		t.Error("let go before 2 minutes without a poll")
	}
	f.advance(time.Second)
	if idle() == 0 || !f.m.Watches(f.s.ID, "tok")[0].Hibernating {
		t.Error("held by a token that stopped polling")
	}
	if n := f.src.count("tabs"); n != 0 {
		t.Fatalf("looked at the tabs %d times", n)
	}
	f.look(tabsSource, seconds(2))
	if n := f.src.count("tabs"); n != 0 {
		t.Error("looked at the browser for a token that stopped polling")
	}
	f.poll("tok", 0)
	if idle() != 0 {
		t.Error("not held by a token that polls again")
	}

	// A person or a connection has it: neither shows as held by a watch.
	if err := f.m.TakeControl(f.s.ID, "person"); err != nil {
		t.Fatal(err)
	}
	if s, _ := f.m.Live("google"); len(s.HeldByWatch) != 0 {
		t.Errorf("with a person in control: %v", s.HeldByWatch)
	}
	f.m.ReleaseControl(f.s.ID)
	_, release, err := f.m.Attach(context.Background(), f.s.ID, "tok", "agent")
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := f.m.Live("google"); len(s.HeldByWatch) != 0 {
		t.Errorf("with an agent connected: %v", s.HeldByWatch)
	}
	release()

	// Two hours from the last use, whatever is set or polled since.
	f.m.Touch(f.s.ID)
	for range 119 {
		f.advance(time.Minute)
		f.poll("tok", 0)
		if idle() != 0 {
			t.Fatal("let go within 2 h of the last use")
		}
	}
	if _, err := f.m.CancelWatch(f.s.ID, "tok", w.ID); err != nil {
		t.Fatal(err)
	}
	f.advance(time.Minute)
	f.set("tok", WatchSpec{Kind: WatchTabs, KeepAlive: true})
	f.poll("tok", 0)
	if idle() != 2*time.Hour {
		t.Errorf("held more than 2 h after the last use: idle %v", idle())
	}
}

// Setting a watch wakes a token's hibernating ones as a poll does: they
// begin afresh, and tell of nothing that happened while they weren't
// looked at.
func TestSettingAWatchWakesTheOthersAfresh(t *testing.T) {
	for name, wake := range map[string]func(f *watchFixture){
		"a poll":        func(f *watchFixture) { f.poll("tok", 0) },
		"another watch": func(f *watchFixture) { f.set("tok", WatchSpec{Kind: WatchSession}) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newWatchFixtureIn(t, profiles.ModeAPI)
			url := f.set("tok", WatchSpec{Kind: WatchURL, Cooldown: cool(0)})
			gone := f.set("tok", WatchSpec{Kind: WatchText, Text: "cart", Gone: true, Cooldown: cool(0)})
			f.src.page = "cart"
			f.look(tabsSource, 0)
			f.look(textSource, 0)
			f.advance(hibernateAfter)
			f.src.set(func(s *fakeSources) { s.page, s.tabs[0].URL = "", "https://elsewhere.example/" })
			wake(f)
			f.look(tabsSource, seconds(2))
			f.look(textSource, seconds(2))
			for _, w := range f.m.Watches(f.s.ID, "tok") {
				if (w.ID == url.ID || w.ID == gone.ID) && (w.Fired != 0 || w.Hibernating) {
					t.Errorf("%s told of what it didn't look through, or still sleeps: %+v", w.Kind, w)
				}
			}
		})
	}
}

// The loop of a hibernating watch, which waits for nothing but to be
// woken, is woken by another watch being set on another source.
func TestSettingAWatchWakesTheOthersLoops(t *testing.T) {
	f := newFixture(t)
	var mu sync.Mutex
	now := time.Unix(1_800_000_000, 0)
	f.m.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	src := newFakeSources()
	f.m.SetWatchSources(src)
	s := f.start(f.m)
	set := func(spec WatchSpec) {
		t.Helper()
		if _, err := f.m.SetWatch(context.Background(), s.ID, "tok", "tok", spec); err != nil {
			t.Fatal(err)
		}
	}
	set(WatchSpec{Kind: WatchURL, Interval: time.Second})
	eventually(t, "the first look", func() bool { return src.count("tabs") == 1 })
	mu.Lock()
	now = now.Add(hibernateAfter)
	mu.Unlock()
	time.Sleep(1500 * time.Millisecond) // its next look is due: it finds it hibernates
	if n := src.count("tabs"); n != 1 {
		t.Fatalf("%d looks while it hibernates", n)
	}
	set(WatchSpec{Kind: WatchSession})
	eventually(t, "a look once it is woken", func() bool { return src.count("tabs") > 1 })
}

// An idle stop stops a browser whose watches nobody polls, keep_alive
// ones included.
func TestAnIdleStopStopsABrowserWhoseWatchesNobodyPolls(t *testing.T) {
	f := newWatchFixture(t)
	p, _ := f.m.Profiles().Get(context.Background(), "google")
	p.AutoStop = 5 * time.Minute
	if _, err := f.m.Profiles().Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	f.set("tok", WatchSpec{Kind: WatchTimer, Every: seconds(1), KeepAlive: true})
	f.advance(4 * time.Minute)
	f.poll("tok", 0)
	f.advance(90 * time.Second)
	f.m.stopIdle(context.Background())
	if _, ok := f.m.Live("google"); !ok {
		t.Fatal("stopped while its token polls")
	}
	f.advance(30 * time.Second)
	f.m.stopIdle(context.Background())
	if _, ok := f.m.Live("google"); ok {
		t.Fatal("kept by a token that stopped polling")
	}
}

// Nothing is recorded while only watches run, whatever they do.
func TestWatchesAloneAreNotRecorded(t *testing.T) {
	f, rec := recordingFixture(t, true)
	src := newFakeSources()
	src.page = "x"
	f.m.SetWatchSources(src)
	f.m.watchByHand = true
	advance := f.clock()
	s := f.start(f.m)
	ctx := context.Background()
	for _, spec := range []WatchSpec{
		{Kind: WatchText, Text: "x", Screenshot: true, KeepAlive: true},
		{Kind: WatchTimer, Every: seconds(5), Screenshot: true},
		{Kind: WatchStill, For: seconds(1), Screenshot: true},
	} {
		if _, err := f.m.SetWatch(ctx, s.ID, "tok", "tok", spec); err != nil {
			t.Fatal(err)
		}
	}
	f.m.mu.Lock()
	l := f.m.live["google"]
	f.m.mu.Unlock()
	for range 5 {
		advance(seconds(5))
		for _, from := range []watchSource{textSource, timerSource, screenSource} {
			f.m.look(l, from)
		}
		if out, err := f.m.WatchEvents(ctx, s.ID, "tok", "tok", 0, 0); err != nil || len(out.Events) == 0 {
			t.Fatalf("%+v, %v", out, err)
		}
		if err := f.m.RefreshRecording(ctx, "google"); err != nil {
			t.Fatal(err)
		}
		if f.m.Recording(s.ID) {
			t.Fatal("recording with only watches")
		}
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if slices.Contains(rec.events, "recording") {
		t.Errorf("recorded: %v", rec.events)
	}
}

// Watches expire, end after one event if asked, and can be renewed, and
// the log says so: fixed words, and firings with nothing between them as
// one entry, so a timer never pushes out what agents did.
func TestWatchesInTheActivityLog(t *testing.T) {
	f := newWatchFixture(t)
	f.src.page = "x"
	f.set("tok", WatchSpec{Kind: WatchText, Text: "x", Once: true})
	f.look(textSource, 0)
	if got := f.m.Watches(f.s.ID, "tok"); len(got) != 0 {
		t.Fatalf("a once watch that fired: %+v", got)
	}
	if out := f.poll("tok", 0); len(out.Events) != 1 {
		t.Fatalf("its event went with it: %+v", out)
	}
	w := f.set("tok", WatchSpec{Kind: WatchTimer, Every: seconds(1), Life: time.Hour})
	ctx := WithCall(context.Background(), f.m.NewCall("tok", "agent-tok", "watches"))
	f.m.NoteFor(ctx, f.s.ID, "agent-tok", "Clicked at 1, 2")
	for range maxActivity + 10 {
		f.look(timerSource, seconds(1))
		f.m.mu.Lock()
		f.m.live["google"].queues["tok"].polledAt = f.m.now()
		f.m.mu.Unlock()
	}
	f.m.NoteFor(ctx, f.s.ID, "agent-tok", "Clicked at 3, 4")
	f.look(timerSource, seconds(1))
	f.look(timerSource, seconds(1))

	if _, err := f.m.RenewWatch(context.Background(), f.s.ID, "tok", w.ID, 2*time.Hour); err != nil {
		t.Fatal(err)
	}
	f.advance(time.Hour)
	if got := f.m.Watches(f.s.ID, "tok"); len(got) != 1 {
		t.Fatalf("a renewed watch: %+v", got)
	}
	f.advance(time.Hour)
	if got := f.m.Watches(f.s.ID, "tok"); len(got) != 0 {
		t.Fatalf("an expired watch: %+v", got)
	}

	var log []string
	for _, a := range f.m.Activity(f.s.ID) {
		if strings.HasPrefix(a.What, "Watch") && a.Kind != KindTrigger {
			t.Errorf("%q is %s", a.What, a.Kind)
		}
		log = append([]string{a.What}, log...)
	}
	log = log[len(log)-6:]
	want := []string{"Watch fired", "Watch ended (once)", "Clicked at 1, 2",
		fmt.Sprintf("Watch fired (×%d)", maxActivity+10), "Clicked at 3, 4", "Watch fired (×2)"}
	if !slices.Equal(log[:5], want[1:]) || log[5] != "Watch ended (expired)" {
		t.Errorf("the log ends %q, want %q then the expiry", log, want[1:])
	}
	calls := f.m.RecentCalls(f.s.ID, "tok", 20)
	if len(calls) != 2 || calls[0].What != "Clicked at 3, 4" || calls[1].What != "Clicked at 1, 2" {
		t.Errorf("recent_calls: %+v", calls)
	}
}

// Session watches are told of control, handoffs and the browser's stop,
// once each, in fixed words; browser.stopping as it begins to stop. Help
// that opens and ends tells nothing: internal/handoff does (TellHandoff).
func TestSessionWatches(t *testing.T) {
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchSession})
	f.set("other", WatchSpec{Kind: WatchTabs})
	if err := f.m.TakeControl(f.s.ID, "person"); err != nil {
		t.Fatal(err)
	}
	f.m.ReleaseControl(f.s.ID)
	epoch, err := f.m.OpenHelp(f.s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.EndHandoff(f.s.ID, epoch); err != nil {
		t.Fatal(err)
	}
	for _, help := range []bool{true, false} {
		if _, err := f.m.SetNeedsHelp(f.s.ID, help); err != nil {
			t.Fatal(err)
		}
	}
	f.m.TellHandoff(f.s.ID, HandoffOpened)
	f.m.TellHandoff(f.s.ID, HandoffEnded)
	stopping := make(chan WatchEvents, 1)
	f.rt.Mu.Lock()
	f.rt.BeforeStop = func(string) { stopping <- f.poll("tok", 0) }
	f.rt.Mu.Unlock()
	if _, err := f.m.Stop(context.Background(), f.s.ID); err != nil {
		t.Fatal(err)
	}
	out := within(t, "the stop", stopping)
	var got []SessionEvent
	for _, e := range out.Events {
		got = append(got, e.Event)
		if e.What == "" || e.Kind != WatchSession || e.HasScreenshot {
			t.Errorf("%+v", e)
		}
	}
	want := []SessionEvent{ControlTaken, ControlReturned, HandoffOpened, HandoffEnded, BrowserStopping}
	if !slices.Equal(got, want) {
		t.Errorf("as it stops: %v, want %v", got, want)
	}
	if end := f.poll("tok", 0); len(end.Events) != 1 || end.Events[0].Event != BrowserStopped || end.Events[0].Unread != len(want) {
		t.Errorf("after: %+v", end)
	}
	if end := f.poll("other", 0); len(end.Events) != 1 || end.Events[0].Unread != 0 {
		t.Errorf("a token without a session watch: %+v", end)
	}
}

// control.taken is told as agents are refused, as the activity log says
// it, so a person who never gets the browser is told of with
// control.returned: control was handed back while their take waited for a
// probe, or a stop began, which failed.
func TestATakeThatGivesUpIsToldOfBoth(t *testing.T) {
	f := newWatchFixture(t)
	ctx := context.Background()
	f.set("tok", WatchSpec{Kind: WatchSession})
	told := func(when string, want ...SessionEvent) {
		t.Helper()
		var got []SessionEvent
		for _, e := range f.poll("tok", 0).Events {
			got = append(got, e.Event)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", when, got, want)
		}
	}
	p, err := f.m.ProbeLease(ctx, f.s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Release()
	took := make(chan error, 1)
	go func() { took <- f.m.TakeControl(f.s.ID, "person") }()
	within(t, "the probe's end", p.Ctx.Done())
	told("as it waits", ControlTaken)
	if _, done, err := f.m.AgentInput(ctx, f.s.ID, "tok"); !errors.Is(err, ErrHumanDriving) {
		if err == nil {
			done()
		}
		t.Errorf("agent input as it waits = %v", err)
	}
	f.m.ReleaseControl(f.s.ID)
	p.Release()
	if err := within(t, "the take", took); !errors.Is(err, ErrControlEnded) {
		t.Errorf("the take = %v, want ErrControlEnded", err)
	}
	told("given up", ControlTaken, ControlReturned)
	if _, done, err := f.m.AgentInput(ctx, f.s.ID, "tok"); err != nil {
		t.Errorf("agent input after it = %v", err)
	} else {
		done()
	}

	f = newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchSession})
	f.rt.Mu.Lock()
	f.rt.StopErr = errors.New("docker is down")
	f.rt.Mu.Unlock()
	slow := f.slowProbe(f.s.ID)
	go func() { took <- f.m.TakeControl(f.s.ID, "person") }()
	within(t, "the probe is cancelled", slow.cancelled)
	stopped := make(chan error, 1)
	go func() { _, err := f.m.Stop(ctx, f.s.ID); stopped <- err }()
	eventually(t, "the stop to begin", func() bool { got, _ := f.m.Live("google"); return got.State == Stopping })
	slow.letGo()
	if err := within(t, "the take", took); !errors.Is(err, ErrNotRunning) {
		t.Errorf("the take as a stop begins = %v, want ErrNotRunning", err)
	}
	if err := within(t, "the stop", stopped); err == nil {
		t.Fatal("the stop worked")
	}
	// The take gives up before or after the browser is put back.
	var got []SessionEvent
	for _, e := range f.poll("tok", 0).Events {
		got = append(got, e.Event)
	}
	if !slices.Equal(got, []SessionEvent{ControlTaken, BrowserStopping, ControlReturned, BrowserRunning}) &&
		!slices.Equal(got, []SessionEvent{ControlTaken, BrowserStopping, BrowserRunning, ControlReturned}) {
		t.Errorf("given up as a stop that fails begins: %v", got)
	}
	f.rt.Mu.Lock()
	f.rt.StopErr = nil
	f.rt.Mu.Unlock()
}

// One that gives up as its session ends, its final state set but the
// session not yet out of the map, says so in the log alone: its token is
// told only how the session ended, with nothing unread.
func TestATakeThatGivesUpAsItsSessionEndsIsNotTold(t *testing.T) {
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchSession})
	ending, release := f.holdEnd()
	defer release()
	p := f.slowProbe(f.s.ID)
	took := make(chan error, 1)
	go func() { took <- f.m.TakeControl(f.s.ID, "person") }()
	within(t, "the probe is cancelled", p.cancelled)
	first := f.poll("tok", 0)
	if len(first.Events) != 1 || first.Events[0].Event != ControlTaken {
		t.Fatalf("as it waits: %+v", first)
	}
	f.rt.Exit(f.s.ContainerID, 1)
	eventually(t, "the session to be ending", ending)
	p.letGo()
	if err := within(t, "the take", took); !errors.Is(err, ErrNotRunning) {
		t.Errorf("the take = %v, want ErrNotRunning", err)
	}
	if !ending() {
		t.Fatal("the session ended before the take gave up")
	}
	if out := f.poll("tok", first.Cursor); out.Ended || len(out.Events) != 0 {
		t.Errorf("as the session ends: %+v", out)
	}
	if log := f.m.Activity(f.s.ID); !slices.ContainsFunc(log, func(a Activity) bool { return a.What == controlHandedBack }) {
		t.Errorf("the log doesn't say that control went back: %+v", log)
	}
	release()
	eventually(t, "the session to end", func() bool { _, ok := f.m.Live("google"); return !ok })
	out := f.poll("tok", first.Cursor)
	if !out.Ended || len(out.Events) != 1 || out.Events[0].Event != BrowserFailed || out.Events[0].Unread != 0 || out.Cursor != first.Cursor+1 {
		t.Errorf("once it has ended: %+v", out)
	}
}

// A stop that fails tells session watches, once, what the browser was put
// back to: running, or still waiting for a person.
func TestAFailedStopIsTold(t *testing.T) {
	for _, c := range []struct {
		help  bool
		want  SessionEvent
		words string
	}{
		{false, BrowserRunning, "The browser couldn't be stopped, and is running again"},
		{true, BrowserNeedsHelp, "The browser couldn't be stopped, and still needs a person"},
	} {
		t.Run(string(c.want), func(t *testing.T) {
			f := newWatchFixture(t)
			f.set("tok", WatchSpec{Kind: WatchSession})
			f.set("other", WatchSpec{Kind: WatchTabs})
			if c.help {
				if _, err := f.m.OpenHelp(f.s.ID); err != nil {
					t.Fatal(err)
				}
			}
			after := f.poll("tok", 0).Cursor
			f.rt.Mu.Lock()
			f.rt.StopErr = errors.New("docker is down")
			f.rt.Mu.Unlock()
			if _, err := f.m.Stop(context.Background(), f.s.ID); err == nil {
				t.Fatal("the stop worked")
			}
			out := f.poll("tok", after)
			if len(out.Events) != 2 || out.Events[0].Event != BrowserStopping || out.Events[1].Event != c.want || out.Events[1].What != c.words {
				t.Errorf("%+v", out)
			}
			if out := f.poll("other", 0); len(out.Events) != 0 {
				t.Errorf("a token with no session watch: %+v", out)
			}
			f.rt.Mu.Lock()
			f.rt.StopErr = nil
			f.rt.Mu.Unlock()
		})
	}
}

// A session keeps the screen its browser was started with, through a
// change to its profile and a restart, and its watches go by it.
func TestASessionKeepsItsScreen(t *testing.T) {
	f := newWatchFixture(t)
	ctx := context.Background()
	p, err := f.m.Profiles().Get(ctx, "google")
	if err != nil {
		t.Fatal(err)
	}
	w, h := p.Width, p.Height
	p.Width, p.Height = 800, 600
	if _, err := f.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.m.Live("google"); got.Width != w || got.Height != h || w <= 800 {
		t.Fatalf("a running session's screen is %dx%d, was %dx%d", got.Width, got.Height, w, h)
	}
	if got := f.stored(f.s.ID); got.Width != w || got.Height != h {
		t.Errorf("stored as %dx%d", got.Width, got.Height)
	}
	set := func(x int) error {
		_, err := f.m.SetWatch(ctx, f.s.ID, "tok", "tok", WatchSpec{Kind: WatchChanged, Region: &Region{X: x, Y: 1, W: 20, H: 20}})
		return err
	}
	if err := set(w - 30); err != nil {
		t.Errorf("a region on its screen, off the profile's new one: %v", err)
	}
	var we *WatchError
	if err := set(w); !errors.As(err, &we) {
		t.Errorf("a region off its screen: %v", err)
	}
}

// A slow read of the page's text is made less often, however short its
// interval; one refused is tried again soon; one fresh doesn't wait for
// the others' interval, but never beats its floor.
func TestNextLook(t *testing.T) {
	f := newWatchFixture(t)
	l := f.live()
	next := func(src watchSource, last lookDone) time.Duration {
		t.Helper()
		d, more := f.m.nextLook(l, src, last)
		if !more {
			t.Fatal("nothing more to look at")
		}
		return d
	}
	if _, more := f.m.nextLook(l, textSource, lookDone{}); more {
		t.Error("looking with no watches")
	}
	now := f.m.now()
	f.set("tok", WatchSpec{Kind: WatchText, Text: "x", Interval: seconds(30)})
	if d := next(textSource, lookDone{}); d != 0 {
		t.Errorf("the first look in %v", d)
	}
	if d := next(textSource, lookDone{at: now}); d != seconds(5) {
		t.Errorf("one not looked at yet, in Visual mode, in %v", d)
	}
	f.look(textSource, 0)
	for _, c := range []struct {
		last lookDone
		want time.Duration
	}{
		{lookDone{at: now}, seconds(30)},
		{lookDone{at: now, took: time.Second}, seconds(30)},
		{lookDone{at: now, took: seconds(4)}, seconds(40)},
		{lookDone{at: now, took: seconds(20)}, time.Minute},
		{lookDone{at: now, refused: true}, refusedWait},
	} {
		if d := next(textSource, c.last); d != c.want {
			t.Errorf("after %+v: in %v, want %v", c.last, d, c.want)
		}
	}
	f.advance(hibernateAfter)
	if d := next(textSource, lookDone{at: now}); d >= 0 {
		t.Errorf("hibernating, in %v", d)
	}
}

// The real loops look, fire and deliver, and end with their watches and
// their session.
func TestWatchLoops(t *testing.T) {
	f := newFixture(t)
	src := newFakeSources()
	src.page = "still here"
	f.m.SetWatchSources(src)
	s := f.start(f.m)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	loops := func() int {
		f.m.mu.Lock()
		defer f.m.mu.Unlock()
		if l := f.m.live["google"]; l != nil {
			return len(l.watchLoops)
		}
		return 0
	}
	if _, err := f.m.SetWatch(ctx, s.ID, "tok", "tok", WatchSpec{Kind: WatchText, Text: "still here", Screenshot: true}); err != nil {
		t.Fatal(err)
	}
	out, err := f.m.WatchEvents(ctx, s.ID, "tok", "tok", 0, 10*time.Second)
	if err != nil || len(out.Events) != 1 || !out.Events[0].Initial || !out.Events[0].HasScreenshot {
		t.Fatalf("%+v, %v", out, err)
	}
	timer, err := f.m.SetWatch(ctx, s.ID, "tok", "tok", WatchSpec{Kind: WatchTimer, Every: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := f.m.WatchEvents(ctx, s.ID, "tok", "tok", out.Cursor, 10*time.Second); err != nil || len(got.Events) != 1 || got.Events[0].Kind != WatchTimer {
		t.Fatalf("the timer: %+v, %v", got, err)
	}
	if n := loops(); n != 2 {
		t.Errorf("%d loops, want 2", n)
	}
	if _, err := f.m.CancelWatch(s.ID, "tok", timer.ID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the timer's loop to end", func() bool { return loops() == 1 })
	f.m.mu.Lock()
	l := f.m.live["google"]
	f.m.mu.Unlock()
	if _, err := f.m.Stop(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the loops to end with the session", func() bool {
		f.m.mu.Lock()
		defer f.m.mu.Unlock()
		return len(l.watchLoops) == 0
	})
}

// changedSteps feeds a changed watch one grid a look, checking how many
// times it has fired after each.
func (f *watchFixture) changedSteps(steps []gridStep) {
	f.t.Helper()
	for i, st := range steps {
		f.src.set(func(s *fakeSources) { s.grid = st.grid })
		f.poll("tok", 0) // its token polls on
		f.look(screenSource, seconds(2))
		if got := f.fired("tok"); got != st.fired {
			f.t.Fatalf("look %d (%s): fired %d times, want %d", i, st.what, got, st.fired)
		}
	}
}

type gridStep struct {
	what  string
	grid  []byte
	fired int
}

// changed compares what comes after a firing with the picture that fired
// it: one look that agrees re-arms it, and the very next change is told of.
func TestChangedIsArmedByTwoLooksThatAgree(t *testing.T) {
	g0, g1, g2 := gridOf(100), gridOf(150), gridOf(200)
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchChanged, Cooldown: cool(0)})
	f.changedSteps([]gridStep{
		{"the baseline", g0, 0}, {"it changes", g1, 1}, {"it agrees", g1, 1}, {"the next change", g2, 2},
		{"it agrees", g2, 2}, {"back again", g0, 3},
	})
}

// A picture that goes on changing doesn't re-arm it, however little of it
// changes each time against its percentage; once it settles, it does.
func TestAMovingPictureDoesNotRearmChanged(t *testing.T) {
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchChanged, Percent: 50, Cooldown: cool(0)})
	// Each frame differs from the one before by 30% of its cells, and from
	// any baseline further back by more and more.
	frame := func(n int) []byte {
		g := gridOf(100)
		for i := range GridSize * 30 / 100 {
			g[(i+n*GridSize*15/100)%GridSize] = 200
		}
		return g
	}
	steps := []gridStep{{"the baseline", gridOf(20), 0}, {"it starts", frame(0), 1}}
	for n := 1; n < 8; n++ {
		steps = append(steps, gridStep{"it plays", frame(n), 1})
	}
	steps = append(steps, gridStep{"it stops", frame(7), 1}, gridStep{"a new picture", gridOf(20), 2})
	f.changedSteps(steps)
}

// A change that comes during the cooldown, once it is re-armed, and stays
// is told of at the cooldown's end; one that has gone back by then isn't.
func TestAChangeInTheCooldownIsToldOfAtItsEnd(t *testing.T) {
	g0, g1, g2 := gridOf(100), gridOf(150), gridOf(200)
	for _, stays := range []bool{true, false} {
		f := newWatchFixture(t)
		f.set("tok", WatchSpec{Kind: WatchChanged, Cooldown: cool(seconds(20))})
		f.changedSteps([]gridStep{
			{"the baseline", g0, 0}, {"it changes", g1, 1}, {"it agrees", g1, 1},
			{"it changes in the cooldown", g2, 1}, {"and stays", g2, 1}, {"and stays", g2, 1},
		})
		last, want := g2, 2
		if !stays {
			last, want = g1, 1
		}
		f.src.set(func(s *fakeSources) { s.grid = last })
		f.look(screenSource, seconds(20))
		f.wantFired("at the cooldown's end", want)
	}
}

// Every other kind that re-arms keeps the same rule: what comes in the
// cooldown and stays is told of at its end.
func TestEveryKindTellsAtTheCooldownsEnd(t *testing.T) {
	for _, c := range []struct {
		name string
		spec WatchSpec
		// fire makes it fire, rearm has it seen false, and again makes its
		// condition hold again and stay.
		fire, rearm, again func(s *fakeSources)
		before             func(s *fakeSources) // the page as it is set
		looks              int                  // how many a step takes
	}{
		{"url_change", WatchSpec{Kind: WatchURL}, func(s *fakeSources) { s.tabs[0].URL = "https://b.example/" }, nil,
			func(s *fakeSources) { s.tabs[0].URL = "https://c.example/" }, nil, 1},
		{"title_change", WatchSpec{Kind: WatchTitle}, func(s *fakeSources) { s.tabs[0].Title = "B" }, nil,
			func(s *fakeSources) { s.tabs[0].Title = "C" }, nil, 1},
		{"tabs", WatchSpec{Kind: WatchTabs}, func(s *fakeSources) { s.tabs = append(s.tabs, Tab{ID: "b"}) }, nil,
			func(s *fakeSources) { s.tabs = append(s.tabs, Tab{ID: "c"}) }, nil, 1},
		{"text", WatchSpec{Kind: WatchText, Text: "x"}, func(s *fakeSources) { s.page = "x" }, func(s *fakeSources) { s.page = "" },
			func(s *fakeSources) { s.page = "x" }, nil, 1},
		{"text gone", WatchSpec{Kind: WatchText, Text: "x", Gone: true}, func(s *fakeSources) { s.page = "" }, func(s *fakeSources) { s.page = "x" },
			func(s *fakeSources) { s.page = "" }, func(s *fakeSources) { s.page = "x" }, 1},
		{"still", WatchSpec{Kind: WatchStill, For: seconds(2)}, nil, func(s *fakeSources) { s.grid = gridOf(200) },
			nil, nil, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newWatchFixtureFor(t, c.spec)
			c.spec.Cooldown = cool(seconds(60))
			step := func(change func(s *fakeSources)) {
				if change != nil {
					f.src.set(change)
				}
				for range c.looks {
					f.poll("tok", 0)
					f.look(c.spec.Kind.source(), seconds(2))
				}
			}
			if c.before != nil {
				f.src.set(c.before)
			}
			f.set("tok", c.spec)
			step(nil)
			step(c.fire)
			f.wantFired("the first", 1)
			step(c.rearm)
			step(c.again)
			step(nil)
			f.wantFired("in the cooldown", 1)
			f.poll("tok", 0)
			f.advance(seconds(56))
			step(nil)
			step(nil)
			f.wantFired("at its end", 2)
		})
	}
}

// A poll as its session ends, its final state set, wakes none of its
// token's hibernating watches. One that doesn't wait, or not for long
// enough, may come back with nothing, and the next still says how it
// ended, with what its watch had and wasn't read. So does one of a token
// with nothing here, which is told only that it ended.
func TestAPollAsASessionEndsWakesNothingAndLosesNothing(t *testing.T) {
	for _, wait := range []time.Duration{0, 20 * time.Millisecond} {
		f := newWatchFixture(t)
		f.set("tok", WatchSpec{Kind: WatchTimer, Every: seconds(1)})
		f.set("told", WatchSpec{Kind: WatchSession})
		f.look(timerSource, seconds(1))
		first := f.poll("tok", 0)
		f.look(timerSource, seconds(1))
		f.advance(hibernateAfter)
		l := f.live()
		hold, release := f.holdEnd()
		defer release()
		f.rt.Exit(f.s.ContainerID, 1)
		eventually(t, "the session to be ending", hold)
		f.m.mu.Lock()
		epoch, next := l.watches[0].epoch, l.watches[0].next
		f.m.mu.Unlock()
		poll := func(token string, after uint64) WatchEvents {
			out, err := f.m.WatchEvents(context.Background(), f.s.ID, token, token, after, wait)
			if err != nil || out.Ended {
				t.Fatalf("%s, as it ends: %+v, %v", token, out, err)
			}
			return out
		}
		if out := poll("tok", first.Cursor); len(out.Events) != 1 || out.Cursor != first.Cursor+1 {
			t.Errorf("its unread event: %+v", out)
		}
		if out := poll("tok", first.Cursor+1); len(out.Events) != 0 {
			t.Errorf("nothing to read: %+v", out)
		}
		poll("other", 0)
		f.m.TellHandoff(f.s.ID, HandoffEnded)
		if out := poll("told", 0); len(out.Events) != 0 {
			t.Errorf("a handoff's end as it ends: %+v", out)
		}
		f.m.mu.Lock()
		if !l.queues["tok"].hibernating(f.m.now()) || l.watches[0].epoch != epoch || !l.watches[0].next.Equal(next) {
			t.Error("a poll as it ends woke its watches")
		}
		f.m.mu.Unlock()
		release()
		eventually(t, "the session to end", func() bool { _, ok := f.m.Live("google"); return !ok })
		out := f.poll("tok", first.Cursor)
		if !out.Ended || len(out.Events) != 1 || out.Events[0].Event != BrowserFailed || out.Cursor != first.Cursor+2 {
			t.Errorf("the next: %+v", out)
		}
		if out := f.poll("other", 0); !out.Ended || len(out.Events) != 0 {
			t.Errorf("another token's next: %+v", out)
		}
		if out := f.poll("told", 0); len(out.Events) != 1 || out.Events[0].Unread != 0 {
			t.Errorf("a token told of the session: %+v", out)
		}
	}
}

// The final event counts what its reader never had: what came after the
// cursor it reads after, though some it had was still kept here as the
// session ended.
func TestTheFinalEventCountsFromItsReadersCursor(t *testing.T) {
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchTimer, Every: seconds(1)})
	for range 5 {
		f.look(timerSource, seconds(1))
	}
	all := f.poll("tok", 0)
	if len(all.Events) != 5 {
		t.Fatalf("%+v", all)
	}
	first, last := all.Events[0].Cursor, all.Cursor
	f.poll("tok", first+1) // the first two were received
	if _, err := f.m.Stop(context.Background(), f.s.ID); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		what   string
		after  uint64
		unread int
	}{
		{"the start", 0, 3}, {"before its queue", first - 1000, 3}, {"the first", first, 3}, {"the last received", first + 1, 3},
		{"one more", first + 2, 2}, {"all but one", last - 1, 1}, {"all of them", last, 0},
	} {
		got := f.poll("tok", c.after)
		if len(got.Events) != 1 || got.Events[0].Unread != c.unread || got.Cursor != last+1 {
			t.Errorf("after %s: %+v, want %d unread", c.what, got, c.unread)
		}
	}
	if got := f.poll("tok", last+1); len(got.Events) != 0 || !got.Ended || got.Cursor != last+1 {
		t.Errorf("after the final event: %+v", got)
	}
	// While it is kept, a cursor past its own is known never to have been
	// given. Afterwards, no one knows which were.
	past := []uint64{last + 2, 1 << 62}
	for _, after := range past {
		if got, err := f.m.WatchEvents(context.Background(), f.s.ID, "tok", "tok", after, 0); !errors.Is(err, ErrBadCursor) {
			t.Errorf("after %d, never given: %+v, %v", after, got, err)
		}
		if got := f.poll("other", after); !got.Ended || got.Cursor != after {
			t.Errorf("another token's, after %d: %+v", after, got)
		}
	}
	f.advance(keptEndFor)
	for _, after := range append(past, 0, last+1) {
		if got := f.poll("tok", after); len(got.Events) != 0 || !got.Ended || got.Cursor != after {
			t.Errorf("after %d, once it isn't kept: %+v", after, got)
		}
	}
}

// A revocation has to find every token that has anything left here, or
// its events and screenshots stay: one whose watches are over and that
// isn't polling, and one that has only a session's final event.
func TestARevocationFindsWhatATokenHasLeft(t *testing.T) {
	f := newWatchFixture(t)
	f.src.page = "x"
	f.set("tok", WatchSpec{Kind: WatchText, Text: "x", Once: true, Screenshot: true})
	f.look(textSource, 0)
	if n := len(f.m.Watches(f.s.ID, "tok")); n != 0 {
		t.Fatalf("%d watches left", n)
	}
	f.m.mu.Lock()
	held := f.m.watchBytes
	f.m.mu.Unlock()
	if held == 0 {
		t.Fatal("nothing is held: this shows nothing")
	}
	if got := f.m.ConnectedTokens(); !slices.Equal(got, []string{"tok"}) {
		t.Fatalf("a token with only unread events: ConnectedTokens = %v", got)
	}
	f.m.DisconnectToken("tok")
	f.m.mu.Lock()
	held = f.m.watchBytes
	f.m.mu.Unlock()
	if held != 0 || len(f.m.ConnectedTokens()) != 0 {
		t.Errorf("after the revocation: %d bytes, %v", held, f.m.ConnectedTokens())
	}

	// And once its session has ended, its final event.
	f.set("late", WatchSpec{Kind: WatchTabs})
	if _, err := f.m.Stop(context.Background(), f.s.ID); err != nil {
		t.Fatal(err)
	}
	if got := f.m.ConnectedTokens(); !slices.Equal(got, []string{"late"}) {
		t.Fatalf("a token with only a final event: ConnectedTokens = %v", got)
	}
	f.advance(keptEndFor)
	if got := f.m.ConnectedTokens(); len(got) != 0 {
		t.Errorf("once that has expired: %v", got)
	}
}

// watchCalls are the calls that look their token up again, each made for
// tok with one of its watches and one of its events.
func (f *watchFixture) watchCalls(id string, cursor uint64) map[string]func() error {
	ctx := context.Background()
	return map[string]func() error{
		"SetWatch": func() error {
			_, err := f.m.SetWatch(ctx, f.s.ID, "tok", "tok", WatchSpec{Kind: WatchTabs})
			return err
		},
		"RenewWatch": func() error { _, err := f.m.RenewWatch(ctx, f.s.ID, "tok", id, time.Minute); return err },
		"WatchEvents": func() error {
			_, err := f.m.WatchEvents(ctx, f.s.ID, "tok", "tok", 0, 0)
			return err
		},
		"WatchScreenshot": func() error { _, err := f.m.WatchScreenshot(ctx, f.s.ID, "tok", cursor); return err },
	}
}

// A watch call that finds its token gone drops all the token has, as the
// revocation does; one whose lookup fails is only refused, and changes
// nothing else: it doesn't even wake the token's other watches.
func TestAWatchCallOfARevokedTokenDropsAllItHas(t *testing.T) {
	errLookup := errors.New("the database is locked")
	for name := range (&watchFixture{fixture: &fixture{}}).watchCalls("", 0) {
		for _, answer := range []error{ErrRevoked, errLookup} {
			t.Run(name+"/"+answer.Error(), func(t *testing.T) {
				f := newWatchFixture(t)
				f.src.page = "x"
				w := f.set("tok", WatchSpec{Kind: WatchText, Text: "x", Screenshot: true, KeepAlive: true})
				f.set("other", WatchSpec{Kind: WatchTabs})
				f.look(textSource, 0)
				cursor := f.poll("tok", 0).Events[0].Cursor
				f.advance(hibernateAfter)
				f.poll("other", 0)
				var epoch uint64
				f.m.mu.Lock()
				epoch = f.m.live["google"].watches[0].epoch
				f.m.mu.Unlock()
				f.m.SetTokenCheck(func(_ context.Context, id string) error {
					if id == "tok" {
						return answer
					}
					return nil
				})
				if err := f.watchCalls(w.ID, cursor)[name](); !errors.Is(err, answer) {
					t.Fatalf("%v, want %v", err, answer)
				}
				f.m.SetTokenCheck(nil)
				ws := f.m.Watches(f.s.ID, "tok")
				f.m.mu.Lock()
				l := f.m.live["google"]
				q := l.queues["tok"]
				f.m.mu.Unlock()
				if errors.Is(answer, ErrRevoked) {
					if len(ws) != 0 || q != nil || slices.Contains(f.m.ConnectedTokens(), "tok") {
						t.Errorf("a revoked token still has %d watches and a queue: %v", len(ws), q != nil)
					}
				} else {
					if len(ws) != 1 || q == nil || len(q.events) != 1 {
						t.Fatalf("a failed lookup took what it has: %+v", ws)
					}
					f.m.mu.Lock()
					now := f.m.live["google"].watches[0].epoch
					f.m.mu.Unlock()
					if !ws[0].Hibernating || now != epoch {
						t.Errorf("a refused call woke its watches: %+v, epoch %d, was %d", ws[0], now, epoch)
					}
					if s, _ := f.m.Live("google"); len(s.HeldByWatch) != 0 {
						t.Errorf("a refused call has the browser held by %v", s.HeldByWatch)
					}
				}
				if got := f.m.Watches(f.s.ID, "other"); len(got) != 1 {
					t.Errorf("another token's watches: %+v", got)
				}
				f.wantBytes()
			})
		}
	}
}

// One revoked as its token is looked up, which still finds it, gets
// nothing either, not even a screenshot, and leaves nothing.
func TestAWatchCallRevokedAsItsTokenIsFoundGetsNothing(t *testing.T) {
	for name := range (&watchFixture{fixture: &fixture{}}).watchCalls("", 0) {
		t.Run(name, func(t *testing.T) {
			f := newWatchFixture(t)
			f.src.page = "x"
			w := f.set("tok", WatchSpec{Kind: WatchText, Text: "x", Screenshot: true})
			f.look(textSource, 0)
			cursor := f.poll("tok", 0).Events[0].Cursor
			call := f.watchCalls(w.ID, cursor)
			if err := call["WatchScreenshot"](); err != nil {
				t.Fatalf("its screenshot, before: %v", err)
			}
			f.m.SetTokenCheck(func(context.Context, string) error {
				f.m.DisconnectToken("tok")
				return nil
			})
			if err := call[name](); err == nil {
				t.Error("it was answered")
			}
			f.m.SetTokenCheck(nil)
			if got := f.m.ConnectedTokens(); len(got) != 0 {
				t.Errorf("still held by %v", got)
			}
			l := f.live()
			f.m.mu.Lock()
			if len(l.watches) != 0 || len(l.queues) != 0 {
				t.Errorf("left %d watches and %d queues", len(l.watches), len(l.queues))
			}
			f.m.mu.Unlock()
			f.wantBytes()
		})
	}
}

// The same for a poll of a session that has ended: the final events of a
// revoked token go, of every session.
func TestAPollOfAnEndedSessionByARevokedTokenDropsItsFinalEvent(t *testing.T) {
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchTabs})
	if _, err := f.m.Stop(context.Background(), f.s.ID); err != nil {
		t.Fatal(err)
	}
	f.m.SetTokenCheck(func(context.Context, string) error { return ErrRevoked })
	if _, err := f.m.WatchEvents(context.Background(), f.s.ID, "tok", "tok", 0, 0); !errors.Is(err, ErrRevoked) {
		t.Fatal(err)
	}
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	if len(f.m.keptEnds) != 0 {
		t.Errorf("%d final events left", len(f.m.keptEnds))
	}
}

// While its token is looked up, a watch being set wakes none of the
// token's others, nor holds the browser; once it is admitted, it does.
func TestAWatchBeingSetWakesNothingUntilItIsAdmitted(t *testing.T) {
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchTabs, KeepAlive: true})
	f.advance(hibernateAfter)
	checked := false
	f.m.SetTokenCheck(func(context.Context, string) error {
		checked = true
		if ws := f.m.Watches(f.s.ID, "tok"); len(ws) != 1 || !ws[0].Hibernating {
			t.Errorf("while the token is looked up: %+v", ws)
		}
		if s, _ := f.m.Live("google"); len(s.HeldByWatch) != 0 {
			t.Errorf("while the token is looked up, held by %v", s.HeldByWatch)
		}
		return nil
	})
	f.set("tok", WatchSpec{Kind: WatchSession})
	if ws := f.m.Watches(f.s.ID, "tok"); !checked || len(ws) != 2 || ws[0].Hibernating {
		t.Errorf("once it is admitted (looked up: %v): %+v", checked, ws)
	}
	if s, _ := f.m.Live("google"); len(s.HeldByWatch) != 1 {
		t.Error("once it is admitted, nothing holds the browser")
	}
}

// A session that is ending, its final state set but still in the map as
// that is saved, refuses a watch whose token was being looked up, and a
// renewal, leaves nothing, and lists none.
func TestAWatchOnASessionThatIsEndingIsRefused(t *testing.T) {
	f := newWatchFixture(t)
	old := f.set("tok", WatchSpec{Kind: WatchTabs})
	setState := func(st State) {
		f.m.mu.Lock()
		f.m.live["google"].sess.State = st
		f.m.mu.Unlock()
	}
	defer setState(Running)
	f.m.SetTokenCheck(func(context.Context, string) error {
		setState(Failed) // end, before it lets go of the session
		return nil
	})
	if _, err := f.m.SetWatch(context.Background(), f.s.ID, "new", "new", WatchSpec{Kind: WatchTabs}); !errors.Is(err, ErrNotRunning) {
		t.Errorf("SetWatch: %v", err)
	}
	f.m.mu.Lock()
	l := f.m.live["google"]
	watches, queue := len(l.watches), l.queues["new"]
	f.m.mu.Unlock()
	if watches != 1 || queue != nil {
		t.Errorf("left %d watches, want the old one, and a queue: %v", watches, queue != nil)
	}
	setState(Running)
	if got, err := f.m.RenewWatch(context.Background(), f.s.ID, "tok", old.ID, time.Hour); !errors.Is(err, ErrNoWatch) {
		t.Errorf("RenewWatch: %+v, %v", got, err)
	}
	if got := f.m.Watches(f.s.ID, "tok"); len(got) != 0 {
		t.Errorf("still listed: %+v", got)
	}
}

// A poll that comes while a session is ending, its final state set but
// its watches not yet ended, waits for that and learns why it ended.
func TestAPollAsASessionEndsLearnsWhy(t *testing.T) {
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchTabs})
	hold, release := f.holdEnd()
	defer release()
	f.rt.Exit(f.s.ContainerID, 1)
	eventually(t, "the session to be ending", hold)
	got := make(chan WatchEvents, 1)
	go func() {
		out, err := f.m.WatchEvents(context.Background(), f.s.ID, "tok", "tok", 0, time.Minute)
		if err != nil {
			t.Error(err)
		}
		got <- out
	}()
	notYet(t, "a poll before the session has ended", got)
	release()
	if out := within(t, "the poll", got); !out.Ended || len(out.Events) != 1 || out.Events[0].Event != BrowserFailed {
		t.Errorf("%+v", out)
	}
}

// A watch's lifetime begins as it is admitted, however long its token
// took to look up: a short one isn't over before it starts, and a watch
// that never was admitted is neither noted nor leaves a queue.
func TestAWatchsLifetimeBeginsAsItIsAdmitted(t *testing.T) {
	expired := func(f *watchFixture) bool {
		return slices.ContainsFunc(f.m.Activity(f.s.ID), func(a Activity) bool { return strings.HasPrefix(a.What, "Watch ended") })
	}
	errLookup := errors.New("the database is locked")
	for _, answer := range []error{nil, errLookup} {
		f := newWatchFixture(t)
		f.m.SetTokenCheck(func(context.Context, string) error {
			f.advance(seconds(5)) // longer than it lasts
			f.m.mu.Lock()
			f.m.expireWatchesLocked(f.m.live["google"], f.m.now())
			f.m.mu.Unlock()
			return answer
		})
		w, err := f.m.SetWatch(context.Background(), f.s.ID, "tok", "tok", WatchSpec{Kind: WatchTimer, Every: seconds(1), Life: seconds(1)})
		if !errors.Is(err, answer) || errors.Is(err, ErrNoWatch) {
			t.Fatalf("looked up with %v: %v", answer, err)
		}
		if expired(f) {
			t.Errorf("looked up with %v: it was noted as expired", answer)
		}
		if answer == nil {
			if got := w.Expires.Sub(f.m.now()); got != time.Second {
				t.Errorf("admitted, it lasts %v more", got)
			}
			if f.look(timerSource, 0); f.fired("tok") != 0 {
				t.Error("its first period began before it was admitted")
			}
			f.advance(seconds(1))
			if got := f.m.Watches(f.s.ID, "tok"); len(got) != 0 || !expired(f) {
				t.Errorf("a second later: %+v", got)
			}
			continue
		}
		f.m.mu.Lock()
		l := f.m.live["google"]
		if len(l.watches) != 0 || len(l.queues) != 0 {
			t.Errorf("left %d watches and %d queues", len(l.watches), len(l.queues))
		}
		f.m.mu.Unlock()
	}
}

// A text appearing is re-armed by a whole look without it at the same
// document, whatever took the text out of what is read, and fires again as
// it comes back.
func TestTextAppearsAgainInTheSameDocument(t *testing.T) {
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchText, Text: "still here", Cooldown: cool(0)})
	f.looksAt([]textLook{{doc: "A"}, {doc: "A", page: "still here", fires: 1}, {doc: "A", page: "still here", fires: 1},
		{doc: "A", fires: 1}, {doc: "A", page: "still here", fires: 2}})
}
