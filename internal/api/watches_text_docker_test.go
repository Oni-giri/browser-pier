//go:build docker

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/browsertest"
	"github.com/Oni-giri/browser-pier/internal/sessions"
	"github.com/Oni-giri/browser-pier/internal/watch"
)

// TestTextRunsOnAsThePageShowsIt: text watches look for a text in each mode
// as the page shows it, through inline elements and never across what
// stands apart, with no field's value, nor what is in a control but its
// name. The cases are one page, # being each one's own word. Visual mode
// reads the accessibility tree, and API mode innerText: where they differ,
// the case says why.
func TestTextRunsOnAsThePageShowsIt(t *testing.T) {
	const inline, apart = "# are you still here?", "# left right"
	const frames = "API mode doesn't see text in frames"
	cases := []struct {
		html, text  string
		visual, api bool
		differ      string
	}{
		{`<p># Are you still here?</p>`, inline, true, true, ""},
		{`<p># Are you <b>still</b> here?</p>`, inline, true, true, ""},
		{`<p># Are you <span>still</span> here?</p>`, inline, true, true, ""},
		{`<p># Are you <span id="i1">still</span> here?</p>`, inline, true, true, ""},
		{`<p># Are you <span aria-live="polite">still</span> here?</p>`, inline, true, true, ""},
		{`<p># Are you <span role="note" aria-label="x">still</span> here?</p>`, inline, true, true, ""},
		{`<p># Are you <a href="#z">still</a> here?</p>`, inline, true, true, ""},
		{`<p># Are you <a href="#z"><b>still</b></a> here?</p>`, inline, true, true, ""},
		{`<p># Are you <em>still</em> here?</p>`, inline, true, true, ""},
		{`<p># Are you <mark>still</mark> here?</p>`, inline, true, true, ""},
		{`<p># Are you <code>still</code> here?</p>`, inline, true, true, ""},
		{`<p># Are you <mark><code>still</code></mark> here?</p>`, inline, true, true, ""},
		{`<p># Are <em>you <b>still</b></em> here?</p>`, inline, true, true, ""},
		{`<p># Are <em id="i2">you <strong>still <span id="i3">here?</span></strong></em></p>`, inline, true, true, ""},
		{`<p># Are you <del>still</del> <ins>here?</ins></p>`, inline, true, true, ""},
		{`<p># Are you <span id="i4" style="display:inline-block">still</span> here?</p>`, inline, true, true, ""},
		{`<p># Are you <button>still</button> here?</p>`, inline, true, true, ""},
		{`<h2># Are you <em>still</em> here?</h2>`, inline, true, true, ""},
		{`<ul><li># Are you <em>still</em> here?</li></ul>`, inline, true, true, ""},
		{`<table><tr><td># Are you <em>still</em> here?</td></tr></table>`, inline, true, true, ""},
		{`<p style="width:60px"># Are you <em>still</em> here?</p>`, inline, true, true, ""},
		{`<p>` + strings.Repeat("ordinary words ", 400) + `# at the end</p>`, "# at the end", true, true, ""},

		// No space where two texts meet.
		{`<p># Are <b>you <i>sti</i>ll</b> here?</p>`, inline, true, true, ""},
		{`<p># Are you still <em>here</em>?</p>`, inline, true, true, ""},

		{`<div># left</div><div>right</div>`, apart, false, false, ""},
		{`<div># left <div>right</div></div>`, apart, false, false, ""},
		{`<div><div># left </div>right</div>`, apart, false, false, ""},
		{`<div># left <div></div>right</div>`, apart, false, false, ""},
		{`<div># left <hr>right</div>`, apart, false, false, ""},
		{`<div># left <a href="#z" style="display:block">right</a></div>`, apart, false, false, ""},
		{`<div># left <em style="display:block">right</em></div>`, apart, false, false, ""},
		{`<div># left <span style="display:block">right</span></div>`, apart, false, false, ""},
		{`<div style="display:flex"><span># left</span> <span>right</span></div>`, apart, false, false, ""},
		{`<ul><li># left </li><li>right</li></ul>`, apart, false, false, ""},
		{`<ul role="presentation"><li># left </li><li>right</li></ul>`, apart, false, false, ""},
		{`<table><tr><td># left </td><td>right</td></tr></table>`, apart, false, false, ""},
		{`<table><tr><th># left </th></tr><tr><td>right</td></tr></table>`, apart, false, false, ""},
		{`<dl><dt># left </dt><dd>right</dd></dl>`, apart, false, false, ""},
		{`<div># <iframe srcdoc="left right"></iframe></div>`, apart, false, false, ""},

		{`<input value="# left right">`, apart, false, false, ""},
		{`<input type="password" value="# left right">`, apart, false, false, ""},
		{`<textarea># left right</textarea>`, apart, false, false, ""},
		{`<abbr title="# left right">x</abbr>`, apart, false, false, ""},
		{`<p style="display:none"># left right</p>`, apart, false, false, ""},
		{`<iframe srcdoc="<p># left <b>right</b></p>"></iframe>`, apart, true, false, frames},

		// visibility: hidden, which what is in it can undo for itself, with an
		// element of its own in the tree, or with none (a b).
		{`<div style="visibility:hidden">x<p style="visibility:visible"># left <b>right</b></p></div>`, apart, true, true, ""},
		{`<div style="visibility:hidden"><div><div role="dialog" aria-label="x" style="visibility:visible"><p># left right</p></div></div></div>`, apart, true, true, ""},
		{`<div style="visibility:hidden">x <b style="visibility:visible"># left right</b></div>`, apart, true, true, ""},
		{`<div style="visibility:hidden"><button style="visibility:visible"># left right</button></div>`, apart, true, true, ""},
		{`<p style="visibility:hidden"># left right</p>`, apart, false, false, ""},
		{`<div style="visibility:hidden"><p># left <b>right</b></p></div>`, apart, false, false, ""},
		{`<div style="visibility:hidden"><p style="visibility:visible">x <span id="i5" style="visibility:hidden"># left right</span></p></div>`, apart, false, false, ""},
		{`<div style="display:none"><p style="visibility:visible"># left right</p></div>`, apart, false, false, ""},
		{`<div style="visibility:hidden"><input style="visibility:visible" value="# left right"></div>`, apart, false, false, ""},

		{`<button aria-label="x"># left right</button>`, apart, false, true, "of a control, only its name"},
		{`<button aria-label="# left right">x</button>`, apart, true, false, "a control's name"},
		{`<p aria-hidden="true"># left right</p>`, apart, false, true, "what a page hides from accessibility isn't in the tree"},
		{`<p># left<br>right</p>`, apart, true, false, "a line break is a space"},
		{`<p># left <iframe srcdoc="x"></iframe>right</p>`, apart, false, true, "text never runs on past a frame"},
		{`<ul style="padding:0"><li style="display:inline"># left </li><li style="display:inline">right</li></ul>`, apart, false, true, "nor out of a list item"},
		// Blocks with no element of their own, wrongly run on.
		{`<div><span style="display:block"># left </span><span style="display:block">right</span></div>`, "# leftright", true, false, "what may run on"},
		{`<div style="white-space:pre-wrap"><span style="display:block"># left </span><span style="display:block">right</span></div>`, apart, true, false,
			"a kept space"},
		{`<div># left <span style="position:absolute;right:0">right</span> more</div>`, apart, true, false, "out of the flow"},
	}
	var page strings.Builder
	var texts []string
	inFrame := 0
	page.WriteString(`<!doctype html><meta charset="utf-8"><title>Cases</title><body>`)
	for i, c := range cases {
		word := fmt.Sprintf("case%03d", i)
		page.WriteString("<section>" + strings.ReplaceAll(c.html, "#z", "@z@") + "</section>\n")
		body := strings.ReplaceAll(strings.ReplaceAll(page.String(), "#", word), "@z@", "#z")
		page.Reset()
		page.WriteString(body)
		texts = append(texts, strings.ReplaceAll(c.text, "#", word))
		if c.differ == frames {
			inFrame = i
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, page.String())
	})
	url := serveSite(t, mux) + "/"
	for _, mode := range watchModes {
		t.Run(mode, func(t *testing.T) {
			a := newRealAPI(t)
			s := a.startWatched(t, mode, url)
			sess, err := a.m.Get(context.Background(), s.ID)
			if err != nil {
				t.Fatal(err)
			}
			src := watch.New(a.m)
			var got sessions.TextSeen
			// A frame's text comes last, and API mode doesn't see it.
			for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(500 * time.Millisecond) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				got, err = src.Text(ctx, sess, texts)
				cancel()
				if err == nil && got.Complete && got.Found[inFrame] == (mode == "visual") && got.Found[0] {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the page never was as it should be: %+v, %v", got, err)
				}
			}
			for i, c := range cases {
				want := c.visual
				if mode == "api" {
					want = c.api
				}
				if got.Found[i] != want {
					t.Errorf("%s: %q: found %v, want %v", c.html[:min(len(c.html), 120)], texts[i], got.Found[i], want)
				}
				if same := c.visual == c.api; same != (c.differ == "") {
					t.Errorf("%s: the modes differ: %v, but it says %q", c.html[:min(len(c.html), 120)], !same, c.differ)
				}
			}
		})
	}
}

// TestTextInFrames: in Visual mode, text appearing sees text in a frame, of
// the same site or another, and again as the frame comes back to it. API
// mode doesn't see it: whatever a frame does, text appearing and text
// going fire for the page's own text alone.
func TestTextInFrames(t *testing.T) {
	for _, mode := range watchModes {
		t.Run(mode, func(t *testing.T) {
			interval := 1
			if mode == "visual" {
				interval = 5
			}
			held := time.Duration(2*interval+2) * time.Second
			c := &cart{}
			mux := http.NewServeMux()
			page := func(path, body string, hold time.Duration) {
				mux.HandleFunc("GET "+path, func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "text/html")
					w.Header().Set("Cache-Control", "no-store")
					_, _ = io.WriteString(w, "<!doctype html><body><h1>A player</h1>")
					_ = http.NewResponseController(w).Flush()
					time.Sleep(hold)
					_, _ = io.WriteString(w, body)
				})
			}
			const text = `<p>Are you <b>still</b> here?</p>`
			page("/top", `<div id="own"></div><div id="h"></div>`+askForCommands, 0)
			page("/frame", text, 0)
			page("/late", text, held)
			page("/without", "", 0)
			c.serve(t, mux)
			a := newRealAPI(t)
			s := a.startWatched(t, mode, c.url+"/top")
			set := func(gone bool) string {
				return a.setWatch(t, s.ID, fmt.Sprintf(`{"kind": "text", "text": "still here", "gone": %v, "cooldown_s": 0, "interval_s": %d}`, gone, interval)).ID
			}
			goes, watches := "", 1 // Visual mode refuses it
			if mode == "api" {
				goes, watches = set(true), 2
			}
			appears := set(false)
			var after uint64
			state := func() (gone, seen, came int) {
				t.Helper()
				after = a.poll(t, s.ID, after, 1).Cursor
				var out struct {
					Watches []watchJSON `json:"watches"`
				}
				if code := a.do(http.MethodGet, "/api/sessions/"+s.ID+"/watches", "", &out); code != http.StatusOK || len(out.Watches) != watches {
					t.Fatalf("watches: %d %+v", code, out)
				}
				for _, w := range out.Watches {
					switch w.ID {
					case goes:
						gone = w.Fired
						if w.TextSeen != nil && *w.TextSeen {
							seen = 1
						}
					case appears:
						came = w.Fired
					}
				}
				return gone, seen, came
			}
			wantGone, wantSeen := 0, 0
			check := func(what string) (came int) {
				t.Helper()
				gone, seen, came := state()
				if gone != wantGone || seen != wantSeen {
					t.Fatalf("%s: text goes fired %d times, want %d; seen %d, want %d", what, gone, wantGone, seen, wantSeen)
				}
				return came
			}
			quiet := func(what string, d time.Duration) {
				t.Helper()
				for end := time.Now().Add(d); time.Now().Before(end); {
					check(what)
				}
			}
			looks := time.Duration(2*interval+2) * time.Second
			// comes waits for text appearing to fire in Visual mode, and
			// sees that it doesn't in API mode.
			comes := func(what string, from int) {
				t.Helper()
				if mode == "api" {
					quiet(what, looks)
					if came := check(what); came != from {
						t.Errorf("%s: API mode saw a frame's text", what)
					}
					return
				}
				for deadline := time.Now().Add(held + looks + 10*time.Second); check(what) <= from; {
					if time.Now().After(deadline) {
						t.Fatalf("%s: text appearing didn't fire", what)
					}
				}
			}
			frames := func(with string) {
				t.Helper()
				for _, site := range []string{c.url, c.other(t, s.Profile)} {
					js := func(what, js string) (string, int) {
						t.Helper()
						from := check(what)
						c.do(t, js)
						return fmt.Sprintf("%s, %s, %s", with, site, what), from
					}
					what, from := js("a frame comes", fmt.Sprintf(`h.innerHTML = '<iframe id="f" src="%s/frame"></iframe>'`, site))
					if with == "only in frames" {
						comes(what, from)
					} else {
						quiet(what, looks)
					}
					if goes != "" { // else there is nothing to be quiet
						what, _ = js("it reloads, its text late", fmt.Sprintf(`f.src = '%s/late'`, site))
						quiet(what, held+looks)
					}
					what, _ = js("it moves to a page without it", fmt.Sprintf(`f.src = '%s/without'`, site))
					quiet(what, looks)
					what, from = js("and back", fmt.Sprintf(`f.src = '%s/frame'`, site))
					if with == "only in frames" {
						comes(what, from)
					} else {
						quiet(what, looks)
					}
					if site == c.url && goes != "" {
						what, _ = js("it reloads itself", `f.contentWindow.location.reload()`)
						quiet(what, looks)
					}
					what, _ = js("it goes", `f.remove()`)
					quiet(what, looks)
				}
			}
			frames("only in frames")

			// The page's own text, which both modes see.
			from := check("before its own")
			c.do(t, "own.innerHTML = '"+text+"'")
			for deadline := time.Now().Add(looks + 10*time.Second); ; {
				if _, seen, came := state(); (seen == 1 || goes == "") && came > from {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the page's own text was never seen")
				}
			}
			if goes == "" {
				return
			}
			// It stays seen, whatever the frames do, and is gone as it goes,
			// though a frame still has the same.
			wantSeen = 1
			frames("in the page too")
			c.do(t, fmt.Sprintf(`h.innerHTML = '<iframe id="f" src="%s/frame"></iframe>'`, c.url))
			quiet("a frame comes again", looks)
			c.do(t, "own.innerHTML = ''")
			for deadline := time.Now().Add(looks + 10*time.Second); ; {
				if gone, _, _ := state(); gone == 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the page's own text went, and text goes didn't fire")
				}
			}
			wantGone = 1
			c.do(t, "f.remove()")
			quiet("the frame goes last", looks)
		})
	}
}

// pageSays is what a page says of itself: the state of its pop-up, and
// how many elements it has replaced, with when that came.
type pageSays struct {
	mu    sync.Mutex
	state string
	times []time.Time
	count []int
}

func (p *pageSays) serve(mux *http.ServeMux) {
	mux.HandleFunc("POST /is", func(_ http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		state, replaced, _ := strings.Cut(r.URL.RawQuery, "&")
		p.state = state
		if n, err := strconv.Atoi(replaced); err == nil {
			p.times, p.count = append(p.times, time.Now()), append(p.count, n)
		}
	})
}

func (p *pageSays) now() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state
}

// replaced is how many elements the page last said it had replaced.
func (p *pageSays) replaced() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.count) == 0 {
		return 0
	}
	return p.count[len(p.count)-1]
}

func (p *pageSays) waitFor(t *testing.T, want string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); p.now() != want; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the pop-up is %q, not %q", p.now(), want)
		}
	}
}

// during is how many elements the page replaced between two times, at
// least: what it had by the last it said then, less by the first.
func (p *pageSays) during(from, to time.Time) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	first, last := -1, -1
	for i, at := range p.times {
		if at.Before(from) || at.After(to) {
			continue
		}
		if first < 0 {
			first = i
		}
		last = i
	}
	if first < 0 {
		return 0
	}
	return p.count[last] - p.count[first]
}

// TestAPageThatAlwaysChangesTellsOfTheSecondPopUp: in Visual mode, on a
// page that replaces elements and texts many times a second, on screen and
// off, text appearing is told of a pop-up, and again as it opens a second
// time in the same document. The page says itself whether its pop-up is
// open, and how many elements it has replaced: some were in every look
// since the watch was set, and they are other accessibility objects too.
func TestAPageThatAlwaysChangesTellsOfTheSecondPopUp(t *testing.T) {
	var says pageSays
	var loads atomic.Int64
	mux := http.NewServeMux()
	says.serve(mux)
	mux.HandleFunc("GET /live", func(w http.ResponseWriter, _ *http.Request) {
		loads.Add(1)
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<!doctype html><title>Live</title><body><h1>A live page</h1>
<p id="timer">0</p><ul id="on"></ul><dialog id="d"><p>Are you <b>still</b> here?</p><button>Continue</button></dialog>
`+strings.Repeat("<p>Words that <em>stay</em> as they are</p>", 600)+`<ul id="off"></ul>`+askForCommands+`<script>
let replaced = 0;
const line = () => { const li = document.createElement('li'); li.append('tick ' + replaced++); return li; };
for (const list of [on, off]) for (let i = 0; i < 10; i++) list.append(line());
setInterval(() => {
  timer.replaceChildren('tick ' + replaced++);
  for (const list of [on, off]) for (const li of [...list.children]) li.replaceWith(line());
}, 100);
setInterval(() => {
  const box = d.getBoundingClientRect();
  fetch('/is?' + (box.width > 0 && box.height > 0 && d.innerText.includes('still here') ? 'open' : 'shut') + '&' + replaced, {method: 'POST'}).catch(() => {});
}, 50)</script>`)
	})
	c := &cart{}
	c.serve(t, mux)
	a := newRealAPI(t)
	spy := &spySources{WatchSources: watch.New(a.m)}
	a.m.SetWatchSources(spy)
	s := a.startWatched(t, "visual", c.url+"/live")
	says.waitFor(t, "shut")

	// The changes reach the tree: none of the ticks' objects last.
	ticks := func() map[string]bool {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(200 * time.Millisecond) {
			ids := map[string]bool{}
			resp, err := browsertest.ControlClient(a.m.Layout().ControlSocket(s.Profile)).Get("http://control/tree")
			if err == nil {
				var tree struct {
					Nodes []struct{ ID, Name string }
				}
				err = json.NewDecoder(resp.Body).Decode(&tree) // no page, for a moment, isn't JSON
				_ = resp.Body.Close()
				for _, n := range tree.Nodes {
					if strings.HasPrefix(n.Name, "tick ") {
						ids[n.ID] = true
					}
				}
			}
			if len(ids) > 10 { // of both lists
				return ids
			}
			if time.Now().After(deadline) {
				t.Fatalf("the tree has %d of what changes, %v", len(ids), err)
			}
		}
	}
	first, before := ticks(), says.replaced()
	for deadline := time.Now().Add(20 * time.Second); says.replaced() < before+100; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the page doesn't change")
		}
	}
	for id := range ticks() {
		if first[id] {
			t.Errorf("%s is still there, once all were replaced", id)
		}
	}

	a.setWatch(t, s.ID, `{"kind": "text", "text": "still here", "cooldown_s": 0, "interval_s": 5}`)
	var after uint64
	told := func(what string) {
		t.Helper()
		for deadline := time.Now().Add(60 * time.Second); ; {
			got := a.poll(t, s.ID, after, 5)
			after = got.Cursor
			if len(got.Events) > 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: not told of the pop-up, which is %s", what, says.now())
			}
		}
		if now := says.now(); now != "open" {
			t.Errorf("%s: told of the pop-up, which is %s", what, now)
		}
	}
	c.do(t, "d.show()") // which leaves the page around it in the tree
	says.waitFor(t, "open")
	told("the first")
	c.do(t, "d.close()")
	says.waitFor(t, "shut")
	// Two complete looks that begin after that, and what they, or any
	// before, tell of.
	shut := time.Now()
	since := func() (n int) {
		spy.mu.Lock()
		defer spy.mu.Unlock()
		for _, look := range spy.ended {
			if look.began.After(shut) && look.complete {
				n++
			}
		}
		return n
	}
	for deadline := time.Now().Add(90 * time.Second); since() < 2; {
		after = a.poll(t, s.ID, after, 1).Cursor
		if time.Now().After(deadline) {
			t.Fatalf("%d complete looks without the pop-up", since())
		}
	}
	after = a.poll(t, s.ID, after, 0).Cursor
	if now := says.now(); now != "shut" {
		t.Fatalf("the pop-up is %s", now)
	}
	c.do(t, "d.show()")
	says.waitFor(t, "open")
	told("the second")
	if n := loads.Load(); n != 1 {
		t.Errorf("the page was loaded %d times", n)
	}

	spy.mu.Lock()
	looks := slices.Clone(spy.ended)
	spy.mu.Unlock()
	for i, look := range looks {
		n := says.during(look.began, look.ended)
		t.Logf("look %d took %s, as the page replaced at least %d elements: complete %v, %v", i, look.ended.Sub(look.began).Round(time.Millisecond), n, look.complete, look.err)
		if look.err == nil && n == 0 {
			t.Errorf("the page replaced nothing during look %d: this shows nothing", i)
		}
	}
}

// TestAPopUpAppearsEachTimeItOpens: in Visual mode, text appearing is told
// of a pop-up however it opens, though the page behind it leaves the
// accessibility tree, and is told again when it opens a second time after
// closing. It may be told more than once each time. The page says itself
// whether the pop-up is on the screen, so one that never opened fails.
func TestAPopUpAppearsEachTimeItOpens(t *testing.T) {
	const popUp = `<p>Are you <b>still</b> here?</p><button>Continue</button>`
	const dialog = `<dialog id="d">` + popUp + `</dialog>`
	const div = `<div id="d" role="dialog" aria-label="Notice" hidden>` + popUp + `</div>`
	for _, how := range []struct{ name, html, open, shut string }{
		{"showModal", dialog, "d.showModal()", "d.close()"},
		{"aria-hidden", div, "m.setAttribute('aria-hidden', 'true'); d.hidden = false", "d.hidden = true; m.removeAttribute('aria-hidden')"},
		{"inert", div, "m.inert = true; d.hidden = false", "d.hidden = true; m.inert = false"},
		{"in a frame", `<iframe id="f" src="/frame"></iframe>`, "f.contentDocument.getElementById('d').showModal()",
			"f.contentDocument.getElementById('d').close()"},
	} {
		t.Run(how.name, func(t *testing.T) {
			var says pageSays
			mux := http.NewServeMux()
			says.serve(mux)
			page := func(path, body string) {
				mux.HandleFunc("GET "+path, func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "text/html")
					_, _ = io.WriteString(w, "<!doctype html><title>Video</title><body>"+body)
				})
			}
			page("/frame", dialog)
			page("/video", `<main id="m"><h1>A video</h1><p>The page behind the pop-up</p></main>`+how.html+askForCommands+`<script>
setInterval(() => {
  const frame = document.getElementById('f');
  const el = document.getElementById('d') || (frame && frame.contentDocument && frame.contentDocument.getElementById('d'));
  const box = el && el.getBoundingClientRect();
  const open = el && box.width > 0 && box.height > 0 && el.innerText.includes('still here');
  fetch('/is?' + (!el ? 'missing' : open ? 'open' : 'shut'), {method: 'POST'}).catch(() => {});
}, 200)</script>`)
			c := &cart{}
			c.serve(t, mux)
			a := newRealAPI(t)
			s := a.startWatched(t, "visual", c.url+"/video")
			says.waitFor(t, "shut")
			a.setWatch(t, s.ID, `{"kind": "text", "text": "still here", "cooldown_s": 0, "interval_s": 5}`)
			var after uint64
			// looks lets at least two looks see the page without the pop-up,
			// and reads what they, or any before, tell of.
			looks := func() (events int) {
				t.Helper()
				for end := time.Now().Add(12 * time.Second); time.Now().Before(end); {
					got := a.poll(t, s.ID, after, 1)
					after, events = got.Cursor, events+len(got.Events)
				}
				return events
			}
			if n := looks(); n != 0 {
				t.Fatalf("told %d times before the pop-up opened", n)
			}
			for round := range 2 {
				c.do(t, how.open)
				says.waitFor(t, "open")
				for deadline := time.Now().Add(40 * time.Second); ; {
					got := a.poll(t, s.ID, after, 5)
					after = got.Cursor
					if len(got.Events) > 0 {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("round %d: not told of the pop-up, which is %s", round+1, says.now())
					}
				}
				if now := says.now(); now != "open" {
					t.Errorf("round %d: told of the pop-up, which is %s", round+1, now)
				}
				c.do(t, how.shut)
				says.waitFor(t, "shut")
				if round == 0 {
					looks()
				}
			}
		})
	}
}

// TestADialogHidesNoTextInAPIMode: the page behind a modal dialog is still
// in its text, so it doesn't go as one opens, and goes as it is removed,
// the dialog open or not. So does what is in the dialog. The page's text is
// at the end of a long paragraph, which is read whole.
func TestADialogHidesNoTextInAPIMode(t *testing.T) {
	const looks = 4 * time.Second
	c := &cart{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /video", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<!doctype html><body><p id="own">`+strings.Repeat("ordinary words ", 400)+`Part 3</p>
<dialog id="d"><p id="inside">Saving <b>now</b></p><button>OK</button></dialog>`+askForCommands)
	})
	c.serve(t, mux)
	a := newRealAPI(t)
	s := a.startWatched(t, "api", c.url+"/video")
	var ids []string
	for _, text := range []string{"words Part 3", "Saving now"} {
		ids = append(ids, a.setWatch(t, s.ID, fmt.Sprintf(`{"kind": "text", "text": %q, "gone": true, "cooldown_s": 0, "interval_s": 1}`, text)).ID)
	}
	var after uint64
	// state is how often each has fired, and whether each is seen.
	state := func() (fired [2]int, seen [2]bool) {
		t.Helper()
		after = a.poll(t, s.ID, after, 1).Cursor
		var out struct {
			Watches []watchJSON `json:"watches"`
		}
		if code := a.do(http.MethodGet, "/api/sessions/"+s.ID+"/watches", "", &out); code != http.StatusOK || len(out.Watches) != 2 {
			t.Fatalf("watches: %d %+v", code, out)
		}
		for _, w := range out.Watches {
			i := slices.Index(ids, w.ID)
			fired[i], seen[i] = w.Fired, w.TextSeen != nil && *w.TextSeen
		}
		return fired, seen
	}
	var want [2]int
	until := func(what string, is func(fired [2]int, seen [2]bool) bool) {
		t.Helper()
		for deadline := time.Now().Add(looks + 15*time.Second); ; {
			fired, seen := state()
			if is(fired, seen) {
				want = fired
				return
			}
			if fired != want || time.Now().After(deadline) {
				t.Fatalf("%s: fired %v, want %v, seen %v", what, fired, want, seen)
			}
		}
	}
	quiet := func(what string) {
		t.Helper()
		for end := time.Now().Add(looks); time.Now().Before(end); {
			if fired, seen := state(); fired != want {
				t.Fatalf("%s: fired %v, want %v, seen %v", what, fired, want, seen)
			}
		}
	}
	until("the page's text", func(_ [2]int, seen [2]bool) bool { return seen[0] })
	c.do(t, "d.showModal()")
	quiet("a dialog opens")
	until("the dialog's text", func(_ [2]int, seen [2]bool) bool { return seen[1] })
	quiet("it is seen again")
	c.do(t, "inside.remove()")
	until("the dialog's text goes", func(fired [2]int, _ [2]bool) bool { return fired == [2]int{0, 1} })
	c.do(t, "d.close()")
	quiet("the dialog closes")
	c.do(t, "d.showModal(); own.remove()")
	until("the page's text has gone", func(fired [2]int, _ [2]bool) bool { return fired == [2]int{1, 1} })
}
