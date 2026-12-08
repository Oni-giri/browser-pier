//go:build docker

package api

import (
	"context"
	"errors"
	"fmt"
	"image/png"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/browsertest"
	"github.com/Oni-giri/browser-pier/internal/sessions"
	"github.com/Oni-giri/browser-pier/internal/watch"
)

// PROJ-214: watches on a real browser.

var watchModes = []string{"visual", "api"}

// startWatched starts a browser in mode, at url.
func (a agent) startWatched(t *testing.T, mode, url string) sessionJSON {
	t.Helper()
	if mode == "visual" {
		s := a.startVisualBrowser(t, "w")
		a.openVisually(t, s.ID, url)
		return s
	}
	s := a.startAPIBrowser(t, "w")
	a.mustTool(s.ID, "navigate", map[string]any{"url": url})
	return s
}

func (a agent) setWatch(t *testing.T, id, body string) watchJSON {
	t.Helper()
	var w watchJSON
	if code := a.do(http.MethodPost, "/api/sessions/"+id+"/watches", body, &w); code != http.StatusCreated {
		t.Fatalf("watch %s: %d", body, code)
	}
	return w
}

// poll reads the next events, waiting up to wait seconds for one.
func (a agent) poll(t *testing.T, id string, after uint64, wait int) eventsJSON {
	t.Helper()
	var out eventsJSON
	if code := a.do(http.MethodGet, fmt.Sprintf("/api/sessions/%s/events?after=%d&wait=%d", id, after, wait), "", &out); code != http.StatusOK {
		t.Fatalf("events: %d %+v", code, out)
	}
	return out
}

// theWatch is the token's one watch, as it is listed.
func (a agent) theWatch(t *testing.T, id string) watchJSON {
	t.Helper()
	var out struct{ Watches []watchJSON }
	if code := a.do(http.MethodGet, "/api/sessions/"+id+"/watches", "", &out); code != http.StatusOK || len(out.Watches) != 1 {
		t.Fatalf("watches: %d %+v", code, out)
	}
	return out.Watches[0]
}

// shotSize is the size of an event's screenshot.
func (a agent) shotSize(t *testing.T, id string, cursor uint64) (int, int) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/api/sessions/%s/events/%d/screenshot", a.base, id, cursor), nil)
	req.Header = a.header()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	cfg, err := png.DecodeConfig(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("the screenshot: %d, %v", resp.StatusCode, err)
	}
	return cfg.Width, cfg.Height
}

// clickContinue clicks the pop-up's button, as an agent in mode would.
func (a agent) clickContinue(t *testing.T, mode, id string) {
	t.Helper()
	if mode == "visual" {
		ref := vref(t, a.vsnap(id, nil), `button "Continue"`)
		if code, msg := a.tool(id, "click", map[string]any{"ref": ref}); code != http.StatusOK {
			t.Fatalf("click: %d %s", code, msg)
		}
		return
	}
	a.mustTool(id, "act", map[string]any{"steps": []map[string]any{{"action": "click", "target": `role=button[name="Continue"]`}}})
}

// watchAttached looks every 50 ms, until stop, for pages a CDP client is
// attached to; seen then lists those it saw. An attachment shorter than
// that can be missed: TestVisualLooksNeverSpeakCDP (internal/watch) shows
// none is ever opened.
func watchAttached(t *testing.T, sock string) (stop func(), seen func() []string) {
	t.Helper()
	quit, done := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var found []string
	look := attachedPages(t, sock)
	go func() {
		defer close(done)
		for {
			got := look()
			mu.Lock()
			found = append(found, got...)
			mu.Unlock()
			select {
			case <-quit:
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	}()
	stopOnce := sync.OnceFunc(func() { close(quit); <-done })
	t.Cleanup(stopOnce)
	return stopOnce, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return found
	}
}

// TestWatchPausedVideo is a video that a pop-up pauses: each time one stops
// the picture, the watch gives one event with a screenshot, the agent answers
// the pop-up, the picture moves again and the watch is armed again. In
// Visual mode, by still on the picture, with nothing attached to the page
// throughout; in API mode, by text.
func TestWatchPausedVideo(t *testing.T) {
	for _, mode := range watchModes {
		t.Run(mode, func(t *testing.T) {
			a := newRealAPI(t)
			v := browsertest.NewVideo(t, browsertest.SiteHost(t))
			s := a.startWatched(t, mode, v.URL+"/video")
			body, w, h := `{"kind": "still", "for_s": 3, "cooldown_s": 0, "screenshot": true, "keep_alive": true,
"region": {"x": 200, "y": 200, "w": 640, "h": 400}}`, 640, 400
			if mode == "api" {
				body = `{"kind": "text", "text": "STILL here?", "cooldown_s": 0, "screenshot": true, "keep_alive": true}`
				w, h = a.screenSize(t, s.ID)
			}
			stop, attached := func() {}, func() []string { return nil }
			if mode == "visual" {
				stop, attached = watchAttached(t, a.m.Layout().ControlSocket(s.Profile))
			}
			set := a.setWatch(t, s.ID, body)
			var after uint64
			did := ""
			for round := range 2 {
				got := a.poll(t, s.ID, after, 40)
				did += "paused"
				if len(got.Events) != 1 || v.Did() != did {
					t.Fatalf("round %d: %+v; the page did %q", round, got, v.Did())
				}
				if e := got.Events[0]; e.WatchID != set.ID || e.Initial || !e.HasScreenshot {
					t.Errorf("round %d: %+v", round, e)
				} else if sw, sh := a.shotSize(t, s.ID, e.Cursor); sw != w || sh != h {
					t.Errorf("round %d: its screenshot is %dx%d, want %dx%d", round, sw, sh, w, h)
				}
				after = got.Cursor
				if again := a.poll(t, s.ID, after, 4); len(again.Events) != 0 {
					t.Errorf("round %d: told again while the pop-up shows: %+v", round, again)
				}
				a.clickContinue(t, mode, s.ID)
				did += " resumed"
				v.WaitDid(t, did)
				did += " "
			}
			stop()
			if got := attached(); len(got) != 0 {
				t.Errorf("in Visual mode, a CDP client was attached to %v", got)
			}
		})
	}
}

// TestWatchTellsOfTheSecondPopUp: text appears is told of a second
// pop-up, though the click that closed the first opened the page that
// shows it: at once, with no look in between, or a while later.
func TestWatchTellsOfTheSecondPopUp(t *testing.T) {
	for _, mode := range watchModes {
		for _, wait := range []int{0, 12000} {
			t.Run(fmt.Sprintf("%s/after %d ms", mode, wait), func(t *testing.T) {
				a := newRealAPI(t)
				v := browsertest.NewVideo(t, browsertest.SiteHost(t))
				s := a.startWatched(t, mode, fmt.Sprintf("%s/steps?n=1&wait=%d", v.URL, wait))
				v.WaitDid(t, "asked1")
				a.setWatch(t, s.ID, `{"kind": "text", "text": "`+browsertest.VideoPopUp+`", "cooldown_s": 0}`)
				first := a.poll(t, s.ID, 0, 30)
				if len(first.Events) != 1 {
					t.Fatalf("the first: %+v", first)
				}
				a.clickContinue(t, mode, s.ID)
				second := a.poll(t, s.ID, first.Cursor, 60)
				if len(second.Events) != 1 || v.Did() != "asked1 answered1 asked2" {
					t.Fatalf("the second: %+v; the pages did %q", second, v.Did())
				}
				if more := a.poll(t, s.ID, second.Cursor, 12); len(more.Events) != 0 {
					t.Errorf("told again: %+v", more)
				}
			})
		}
	}
}

// cart is a site whose pages may show a text: as they load (now), held
// back (late), from a script after they have loaded (js), or never
// (none). Every page runs what do is given, so a test needs nothing
// attached to it.
type cart struct {
	url  string // http://host:port
	port string
	mu   sync.Mutex
	cmd  string
	load int
	held time.Duration // how long late is held back
}

const cartText = "Three items in the cart"

func newCart(t *testing.T, held time.Duration) *cart {
	t.Helper()
	return newCartWithFiller(t, held, 1500)
}

func newCartWithFiller(t *testing.T, held time.Duration, filler int) *cart {
	t.Helper()
	c := &cart{held: held}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /page", func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.load++
		n := c.load
		c.mu.Unlock()
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = fmt.Fprintf(w, `<!doctype html><title>Page %d</title><body><h1>Shop</h1>
`+askForCommands+`
<div id="big">%s</div>`, n, strings.Repeat("<p>filler words</p>", filler))
		_ = http.NewResponseController(w).Flush()
		const text = `<p id="cart">` + cartText + `</p>`
		switch r.FormValue("kind") {
		case "late":
			time.Sleep(c.held)
			_, _ = io.WriteString(w, text)
		case "js":
			_, _ = io.WriteString(w, `<script>addEventListener('load', () => setTimeout(() => document.body.insertAdjacentHTML('beforeend', '`+text+`'), `+
				fmt.Sprint(c.held.Milliseconds())+`))</script>`)
		case "none":
		default:
			_, _ = io.WriteString(w, text)
		}
	})
	c.serve(t, mux)
	return c
}

// askForCommands is a page's script that asks for what do has it run.
const askForCommands = `<script>setInterval(async () => { try { const c = await (await fetch('/cmd')).text(); if (c) (new Function(c))() } catch (e) {} }, 120)</script>`

// serve serves mux, and the commands do gives its pages.
func (c *cart) serve(t *testing.T, mux *http.ServeMux) {
	t.Helper()
	mux.HandleFunc("GET /cmd", func(w http.ResponseWriter, _ *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		_, _ = io.WriteString(w, c.cmd)
		c.cmd = ""
	})
	c.url = serveSite(t, mux)
	_, c.port, _ = net.SplitHostPort(strings.TrimPrefix(c.url, "http://"))
}

// serveSite serves mux where browser containers reach it, and returns its
// address.
func serveSite(t *testing.T, mux http.Handler) string {
	t.Helper()
	ln, err := net.Listen("tcp", ":0") //nolint:gosec // the browser container reaches it over the bridge
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return fmt.Sprintf("http://%s:%d", browsertest.SiteHost(t), ln.Addr().(*net.TCPAddr).Port)
}

// do has the page in front run js, and waits for it to have asked for it.
func (c *cart) do(t *testing.T, js string) {
	t.Helper()
	c.mu.Lock()
	c.cmd = js
	c.mu.Unlock()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		c.mu.Lock()
		done := c.cmd == ""
		c.mu.Unlock()
		if done {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no page ran %s", js)
		}
	}
}

// move is do for js that loads a page, and waits for its load to be
// counted (loads) too: text_seen, which may be of the page before until the
// next look, doesn't wait for that.
func (c *cart) move(t *testing.T, js string) {
	t.Helper()
	from := c.loads()
	c.do(t, js)
	for deadline := time.Now().Add(20 * time.Second); c.loads() == from; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s loaded no page", js)
		}
	}
}

func (c *cart) loads() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.load
}

// other is the site's address as another site.
func (c *cart) other(t *testing.T, profile string) string {
	t.Helper()
	return "http://" + net.JoinHostPort(browsertest.OtherAddress(t, "browserpier-"+profile, browsertest.SiteHost(t), c.port), c.port)
}

// TestTextGoesOnlyWithinADocument is the Done-when of text goes, in API
// mode: however often a page reloads, its text held back or added by a
// script once it has loaded, and whatever page or tab comes to the front,
// the watch doesn't fire; when its text goes from the page it is on, it
// does, after a pushState and a second time too. Its one waiting event
// comes when the text isn't there at first. Visual mode refuses it.
func TestTextGoesOnlyWithinADocument(t *testing.T) {
	for _, mode := range watchModes {
		t.Run(mode, func(t *testing.T) {
			// Longer than two looks, so that looks see each page without
			// its text, loaded or not.
			const interval, held = 1, 4 * time.Second
			a := newRealAPI(t)
			c := newCart(t, held)
			s := a.startWatched(t, mode, c.url+"/page?kind=none")
			if mode == "visual" {
				code, msg := a.tool(s.ID, "watches", map[string]any{"kind": "text", "text": cartText, "gone": true})
				if code != http.StatusBadRequest || !strings.Contains(msg, "Visual mode can't tell when text has gone") {
					t.Errorf("%d %s", code, msg)
				}
				var out struct{ Watches []watchJSON }
				if code := a.do(http.MethodGet, "/api/sessions/"+s.ID+"/watches", "", &out); code != http.StatusOK || len(out.Watches) != 0 {
					t.Errorf("it left %d %+v", code, out)
				}
				return
			}
			a.setWatch(t, s.ID, fmt.Sprintf(`{"kind": "text", "text": %q, "gone": true, "cooldown_s": 0, "interval_s": %d}`, cartText, interval))
			got := a.poll(t, s.ID, 0, 30)
			if len(got.Events) != 1 || !got.Events[0].Waiting {
				t.Fatalf("with no text at first: %+v", got)
			}
			after := got.Cursor
			quiet := func(what string, d time.Duration) {
				t.Helper()
				for end := time.Now().Add(d); time.Now().Before(end); {
					got := a.poll(t, s.ID, after, max(1, int(time.Until(end)/time.Second)))
					if len(got.Events) != 0 {
						t.Fatalf("%s: %+v", what, got)
					}
				}
			}
			seen := func(what string, want bool) {
				t.Helper()
				for deadline := time.Now().Add(held + 25*time.Second); ; {
					if w := a.theWatch(t, s.ID); w.TextSeen != nil && *w.TextSeen == want {
						return
					}
					if time.Now().After(deadline) {
						t.Fatalf("%s: text_seen never became %v", what, want)
					}
					quiet(what, time.Second)
				}
			}
			fires := func(what string) {
				t.Helper()
				got := a.poll(t, s.ID, after, 30)
				if len(got.Events) != 1 || got.Events[0].Waiting || got.Events[0].Initial || !strings.Contains(got.Events[0].What, "is gone from the page") {
					t.Fatalf("%s: %+v", what, got)
				}
				after = got.Cursor
			}

			for _, kind := range []string{"late", "js"} {
				c.move(t, "location.href='/page?kind="+kind+"'")
				seen(kind, true)
				from := c.loads()
				for i := range 5 {
					c.move(t, "location.reload()")
					seen(fmt.Sprintf("%s, reload %d: the page without its text", kind, i+1), false)
					seen(fmt.Sprintf("%s, reload %d: its text", kind, i+1), true)
				}
				if n := c.loads() - from; n != 5 {
					t.Errorf("%s: %d reloads, want 5", kind, n)
				}
			}
			// In a row, none waited for.
			for range 6 {
				c.do(t, "location.reload()")
				time.Sleep(time.Duration(200+rand.IntN(1500)) * time.Millisecond) //nolint:gosec // a test's own
			}
			seen("after reloads in a row", true)
			for _, to := range []string{"/page?kind=none", c.other(t, s.Profile) + "/page?kind=none"} {
				c.move(t, "location.href='"+c.url+"/page?kind=now'")
				seen("before "+to, true)
				c.move(t, "location.href='"+to+"'")
				seen(to, false)
				quiet("at "+to, 2*time.Duration(interval)*time.Second)
			}

			// Another tab, and back.
			c.move(t, "location.href='"+c.url+"/page?kind=now'")
			seen("before another tab", true)
			a.computer(s.ID, `{"action": "key", "keys": "ctrl+t", "pace": "instant"}`)
			quiet("in a new tab", 2*time.Duration(interval+1)*time.Second)
			a.computer(s.ID, `{"action": "key", "keys": "ctrl+1", "pace": "instant"}`)
			seen("back in the first tab", true)

			// Within a document.
			const add = `document.body.insertAdjacentHTML('beforeend', '<p id="cart">` + cartText + `</p>')`
			c.do(t, "history.pushState({}, '', '/pushed'); location.hash = 'x'")
			quiet("after a pushState", 2*time.Duration(interval)*time.Second)
			if w := a.theWatch(t, s.ID); w.TextSeen == nil || !*w.TextSeen {
				t.Error("a pushState started it over")
			}
			c.do(t, "document.getElementById('cart').remove()")
			fires("removed after a pushState")
			c.do(t, add)
			quiet("it comes back", 2*time.Duration(interval+1)*time.Second)
			c.do(t, "document.getElementById('cart').remove()")
			fires("gone again")
			if w := a.theWatch(t, s.ID); w.Fired != 2 {
				t.Errorf("fired %d times, want 2", w.Fired)
			}
		})
	}
}

// TestTextLooksAreOfOneDocument: however pages come and go as they are
// read, no look at one says that a text it has had is gone when it isn't,
// which would fire text goes in API mode, and in Visual mode have text
// appearing fire again for a page that hasn't changed: a look is complete
// only if it read the whole of the document it names. The looks are the
// watches' own, made one after another, so many are cut into.
func TestTextLooksAreOfOneDocument(t *testing.T) {
	for _, mode := range watchModes {
		t.Run(mode, func(t *testing.T) {
			a := newRealAPI(t)
			// 600 paragraphs (~1,200 AT-SPI nodes) keeps a verified Visual look
			// well under tree.go's 2 s cut limit even on slow 2-core runners,
			// while still taking long enough for short navigation gaps to cut
			// into looks mid-read.
			c := newCartWithFiller(t, 300*time.Millisecond, 600)
			s := a.startWatched(t, mode, c.url+"/page")
			other := c.other(t, s.Profile)
			sess, err := a.m.Get(context.Background(), s.ID)
			if err != nil {
				t.Fatal(err)
			}
			src := watch.New(a.m)
			// Measure one whole look on this machine so navigation gaps span
			// both shorter (cutting into looks) and longer (letting whole looks
			// finish after c.held) at any CPU speed.
			var baseline time.Duration
			for deadline := time.Now().Add(15 * time.Second); baseline == 0; {
				t0 := time.Now()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				got, err := src.Text(ctx, sess, []string{cartText})
				cancel()
				if err == nil && got.Complete && got.Found[0] {
					baseline = time.Since(t0)
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("baseline look never finished whole with text (last err=%v, got=%+v)", err, got)
				}
				time.Sleep(100 * time.Millisecond)
			}
			quit, done := make(chan struct{}), make(chan struct{})
			var whole, with, partial, failed, wrong int
			docs := map[string]bool{}
			go func() {
				defer close(done)
				had := map[string]bool{}
				for {
					select {
					case <-quit:
						return
					default:
					}
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					got, err := src.Text(ctx, sess, []string{cartText})
					cancel()
					if err != nil {
						failed++
						continue
					}
					docs[got.Doc] = true
					if got.Found[0] {
						had[got.Doc] = true
						with++
					}
					switch {
					case !got.Complete:
						partial++
					case !got.Found[0] && had[got.Doc]:
						wrong++
					default:
						whole++
					}
				}
			}()
			shortBase := max(50*time.Millisecond, baseline/4)
			shortSpan := max(50*time.Millisecond, baseline/2)
			longBase := c.held + max(300*time.Millisecond, 2*baseline)
			longSpan := max(200*time.Millisecond, baseline)
			for i := range 40 {
				js := []string{"location.reload()", "location.href='" + c.url + "/page?kind=late'", "location.reload()",
					"location.href='" + c.url + "/page?kind=js'", "location.href='" + other + "/page'", "history.back()"}[i%6]
				c.do(t, js)
				var gap time.Duration
				if i%2 == 0 {
					gap = shortBase + time.Duration(rand.Int64N(int64(shortSpan))) //nolint:gosec // a test's own
				} else {
					gap = min(4*time.Second, longBase+time.Duration(rand.Int64N(int64(longSpan)))) //nolint:gosec // a test's own
				}
				time.Sleep(gap)
			}
			close(quit)
			<-done
			t.Logf("baseline %s; %d documents loaded, %d seen; %d whole looks, %d with the text, %d not whole, %d failed; %d said a text had gone that hadn't",
				baseline.Round(time.Millisecond), c.loads(), len(docs), whole, with, partial, failed, wrong)
			if wrong > 0 {
				t.Errorf("%d looks would have fired text goes, or re-armed text appearing", wrong)
			}
			if whole == 0 || with == 0 || len(docs) < 10 {
				t.Error("the looks saw too little to tell")
			}
			if mode == "visual" && partial == 0 {
				t.Error("no look was cut into by a navigation: this shows nothing")
			}
		})
	}
}

// spySources are the watches' real sources, saying when each look at the
// page's text starts and ends.
type spySources struct {
	sessions.WatchSources
	mu      sync.Mutex
	reading int
	ended   []textLookEnd
	started chan time.Time // of each, if anyone is waiting for it
}

type textLookEnd struct {
	began, ended time.Time
	complete     bool
	err          error
}

func (s *spySources) Text(ctx context.Context, sess sessions.Session, texts []string) (sessions.TextSeen, error) {
	began := time.Now()
	s.mu.Lock()
	s.reading++
	s.mu.Unlock()
	select {
	case s.started <- began:
	default:
	}
	seen, err := s.WatchSources.Text(ctx, sess, texts)
	s.mu.Lock()
	s.reading--
	s.ended = append(s.ended, textLookEnd{began, time.Now(), seen.Complete && err == nil, err})
	s.mu.Unlock()
	return seen, err
}

// of is how the look that began then ended, and how many are under way.
func (s *spySources) of(began time.Time) (end textLookEnd, ended bool, reading int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.ended {
		if e.began.Equal(began) {
			return e, true, s.reading
		}
	}
	return textLookEnd{}, false, s.reading
}

// next waits for the next look to start, polling so the watches don't
// hibernate.
func (s *spySources) next(t *testing.T, a agent, id string) time.Time {
	t.Helper()
	for range 60 {
		select {
		case began := <-s.started:
			return began
		case <-time.After(time.Second):
			a.poll(t, id, 0, 0)
		}
	}
	t.Fatal("no look at the page's text in a minute")
	return time.Time{}
}

// slowPage is a page whose text takes seconds to look at: in Visual
// mode, for its thousands of elements; in API mode, for a script that
// keeps it busy for 4 s of every 5, when it can't answer.
func slowPage(t *testing.T, mode string) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /slow", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<!doctype html><title>Slow</title><h1>Slow</h1>")
		if mode == "visual" {
			for i := range 6000 {
				_, _ = fmt.Fprintf(w, "<p>Paragraph %d</p>", i)
			}
			return
		}
		_, _ = io.WriteString(w, `<script>addEventListener('load', () => setTimeout(() => setInterval(() => {
  const end = Date.now() + 4000; while (Date.now() < end);
}, 5000), 5000))</script>`)
	})
	return serveSite(t, mux) + "/slow"
}

// tinyRead is how long the container's tree reader takes to answer a
// read of one element, which waits for any read before it to let go.
func tinyRead(t *testing.T, sock string) time.Duration {
	t.Helper()
	start := time.Now()
	resp, err := browsertest.ControlClient(sock).Get("http://control/tree?nodes=1")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return time.Since(start)
}

// fullLook is how long a look at the page's text in Visual mode takes when
// nothing interrupts it: the quickest of three, so that a limit made from
// it is one for a quick look.
func fullLook(t *testing.T, a agent, id string) time.Duration {
	t.Helper()
	sess, err := a.m.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	src := watch.New(a.m)
	quickest := time.Duration(0)
	for range 3 {
		start := time.Now()
		if _, err := src.Text(context.Background(), sess, []string{"never there"}); err != nil {
			t.Fatalf("a look: %v", err)
		}
		if took := time.Since(start); quickest == 0 || took < quickest {
			quickest = took
		}
	}
	t.Logf("a look takes %s when nothing interrupts it", quickest.Round(time.Millisecond))
	return quickest
}

// lookLimit is how long what interrupts a look that began then may take
// from now, whatever the machine: three quarters of what a full look still
// had to go. What waited for the whole look would take all of it.
func lookLimit(full time.Duration, began, now time.Time) time.Duration {
	return (full - now.Sub(began)) * 3 / 4
}

// minLookLimit is the least that tells a look cut short from a whole one.
const minLookLimit = 100 * time.Millisecond

// TestTakeControlInterruptsALook: Take control during a watch's look at a
// page, which is under way and has longer to go, succeeds at once, and
// once it has, the look has ended, cut short, and nothing is attached to
// the page. One that Take control waited out would have succeeded, and not
// count. In Visual mode, the container's own reader, whose end of the read
// BrowserPier doesn't wait for, lets go too.
//
// The time limits are of what was left of the look, for a loaded machine:
// in Visual mode by how long one takes there (lookLimit). In API mode a
// look that isn't cut short succeeds, or fails at its own 5 s, which is
// over 4 s after Take control began: 2 s is neither.
func TestTakeControlInterruptsALook(t *testing.T) {
	for _, mode := range watchModes {
		t.Run(mode, func(t *testing.T) {
			a := newRealAPI(t)
			spy := &spySources{WatchSources: watch.New(a.m), started: make(chan time.Time)}
			a.m.SetWatchSources(spy)
			s := a.startWatched(t, mode, slowPage(t, mode))
			time.Sleep(5 * time.Second)
			sock := a.m.Layout().ControlSocket(s.Profile)
			attached := attachedPages(t, sock)
			const want = 5
			proven := 0
			var slowest, cut, lag, full time.Duration
			idle := time.Duration(0)
			if mode == "visual" {
				// The reader is free: no watch has been set yet.
				idle = min(tinyRead(t, sock), tinyRead(t, sock), tinyRead(t, sock))
				t.Logf("a tiny read takes %s when the reader is free", idle.Round(time.Microsecond))
				full = fullLook(t, a, s.ID)
			}
			a.setWatch(t, s.ID, `{"kind": "text", "text": "never there", "interval_s": 5}`)
			for try := 0; try < 40 && proven < want; try++ {
				began := spy.next(t, a, s.ID)
				// Well into it. One that is quick (API mode, when the page
				// isn't busy) has ended by now, and proves nothing.
				time.Sleep(500 * time.Millisecond)
				if _, ended, _ := spy.of(began); ended {
					continue
				}
				if mode == "api" && len(attached()) == 0 {
					t.Error("a look under way in API mode isn't attached: what is checked below means nothing")
				}
				start := time.Now()
				limit := 2 * time.Second
				if mode == "visual" {
					if limit = lookLimit(full, began, start); limit < minLookLimit {
						continue // too little of it was left to tell
					}
				}
				if err := a.m.TakeControl(s.ID, sessions.AdminHolder); err != nil {
					if errors.Is(err, sessions.ErrAgentDriving) {
						t.Logf("the agent's quiet time isn't over; trying again")
						time.Sleep(time.Second)
						continue
					}
					t.Fatalf("Take control: %v", err)
				}
				took := time.Since(start)
				extra := time.Duration(0)
				if mode == "visual" {
					extra = tinyRead(t, sock) - idle
				}
				end, ended, reading := spy.of(began)
				if !ended || reading != 0 {
					t.Fatalf("Take control returned with a look under way (ended %v, %d reading)", ended, reading)
				}
				if got := attached(); len(got) != 0 {
					t.Errorf("after Take control, attached to %v", got)
				}
				a.m.ReleaseControl(s.ID)
				if end.err == nil || end.ended.Before(start) {
					t.Logf("that look ended by itself: %v", end.err)
					continue
				}
				proven++
				slowest, cut, lag = max(slowest, took), max(cut, end.ended.Sub(start)), max(lag, extra)
				if took > limit || took+extra > limit {
					t.Errorf("Take control took %s, and the container's reader was free %s late, with a limit of %s", took, extra, limit)
				}
			}
			t.Logf("interrupted %d looks under way; Take control took %s at most; a look let go %s after it began, at most; the container's reader was free %s later than usual, at most",
				proven, slowest.Round(time.Microsecond), cut.Round(time.Microsecond), lag.Round(time.Microsecond))
			if proven < want {
				t.Errorf("only %d of %d looks were interrupted", proven, want)
			}
		})
	}
}

// TestVisualSnapshotInterruptsALook: a visual_snapshot during a watch's
// look at a large page waits for the look to be cut short, not to end. Each
// look lets go within a part of what it had left (lookLimit). The snapshot
// then reads the page itself, which takes about as long as the look: if the
// container's reader finished the look first, every snapshot would take
// that much longer, so it is the quickest that is held to it.
func TestVisualSnapshotInterruptsALook(t *testing.T) {
	a := newRealAPI(t)
	spy := &spySources{WatchSources: watch.New(a.m), started: make(chan time.Time)}
	a.m.SetWatchSources(spy)
	s := a.startWatched(t, "visual", slowPage(t, "visual"))
	time.Sleep(5 * time.Second)
	snap := func() time.Duration {
		start := time.Now()
		a.vsnap(s.ID, nil)
		return time.Since(start)
	}
	snap()
	usual := min(snap(), snap(), snap())
	full := fullLook(t, a, s.ID)
	a.setWatch(t, s.ID, `{"kind": "text", "text": "never there", "interval_s": 5}`)
	const want = 3
	proven := 0
	var worst, cut, quickest, limits time.Duration
	for try := 0; try < 20 && proven < want; try++ {
		began := spy.next(t, a, s.ID)
		time.Sleep(500 * time.Millisecond)
		if _, ended, _ := spy.of(began); ended {
			continue
		}
		start := time.Now()
		limit := lookLimit(full, began, start)
		if limit < minLookLimit {
			continue // too little of it was left to tell
		}
		took := snap()
		end, ended, _ := spy.of(began)
		if !ended || end.err == nil || end.ended.Before(start) {
			t.Logf("that look wasn't interrupted: ended %v, %v", ended, end.err)
			continue
		}
		proven++
		worst, cut = max(worst, took), max(cut, end.ended.Sub(start))
		if let := end.ended.Sub(start); let > limit {
			t.Errorf("a look let go after %s, with a limit of %s", let, limit)
		}
		if proven == 1 || took < quickest {
			quickest, limits = took, limit
		}
	}
	t.Logf("a snapshot takes %s alone; %d interrupted a look: %s at most, the look letting go within %s",
		usual.Round(time.Millisecond), proven, worst.Round(time.Millisecond), cut.Round(time.Microsecond))
	if proven < want {
		t.Errorf("only %d of %d snapshots interrupted a look", proven, want)
	}
	if quickest > usual+limits {
		t.Errorf("the quickest snapshot took %s, with %s usual and a limit of %s more", quickest, usual, limits)
	}
}

// TestWatchesStayQuiet: every kind of look, at its fastest, with
// screenshots, shows the page nothing, by the continuous detector, which
// sees its positive control. In Visual mode nothing attaches to the page
// meanwhile; in either, nothing is left attached.
func TestWatchesStayQuiet(t *testing.T) {
	for _, mode := range watchModes {
		t.Run(mode, func(t *testing.T) {
			a := newRealAPI(t)
			w := browsertest.NewWatch(t, browsertest.SiteHost(t))
			s := a.startWatched(t, mode, w.URL)
			sock := a.m.Layout().ControlSocket(s.Profile)
			attached := attachedPages(t, sock)
			w.Attached = attached
			w.Ready(t)
			time.Sleep(2 * time.Second)
			if !w.Calm(t, "opened") {
				t.FailNow()
			}
			// Each is told of the first whole look: in API mode as waiting,
			// as Visual mode refuses a text going.
			text, told := `{"kind": "text", "text": "never there", "gone": true, "interval_s": 1}`, "waiting"
			if mode == "visual" {
				text, told = `{"kind": "text", "text": "some text to read", "interval_s": 5}`, "text"
			}
			for _, body := range []string{
				text,
				`{"kind": "still", "for_s": 1, "interval_s": 1, "cooldown_s": 0, "screenshot": true}`,
				`{"kind": "timer", "every_s": 5, "screenshot": true}`,
				`{"kind": "tabs", "interval_s": 1}`,
			} {
				a.setWatch(t, s.ID, body)
			}
			stop, seen := func() {}, func() []string { return nil }
			if mode == "visual" {
				stop, seen = watchAttached(t, sock)
			}
			var after uint64
			kinds := map[string]int{}
			w.Quiet(t, "20 s of watches", 20, func() {
				got := a.poll(t, s.ID, after, 1)
				after = got.Cursor
				for _, e := range got.Events {
					kinds[e.Kind]++
					if e.Waiting {
						kinds["waiting"]++
					}
				}
				time.Sleep(300 * time.Millisecond)
			})
			stop()
			if got := seen(); len(got) != 0 {
				t.Errorf("in Visual mode, a CDP client was attached to %v", got)
			}
			t.Logf("events: %v", kinds)
			if kinds["still"] == 0 || kinds["timer"] == 0 || kinds[told] == 0 {
				t.Errorf("not every kind of look was made: %v", kinds)
			}
			var list struct{ Watches []watchJSON }
			a.do(http.MethodGet, "/api/sessions/"+s.ID+"/watches", "", &list)
			for _, w := range list.Watches {
				a.do(http.MethodDelete, "/api/sessions/"+s.ID+"/watches/"+w.ID, "", nil)
			}
			for deadline := time.Now().Add(10 * time.Second); len(attached()) > 0; time.Sleep(50 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("a watch left a CDP client attached to %v", attached())
				}
			}
			w.Reset()
			p := browsertest.Page(t, browsertest.ControlClient(sock))
			browsertest.WatchPositiveControl(t, p)
			w.Settle()
			p.Close()
			if !w.HasKind("main-world-call") {
				t.Errorf("the detector missed its positive control (%v); its silence above means nothing", w.Kinds())
			}
		})
	}
}

// Phase 2 on a real browser: sound and silence, a file chooser and a
// download, and elements by role and name.

// watchRig is a page with something for each Phase 2 watch: sound to play
// and stop, a file chooser, a download and a dialog to show and close.
const watchRig = `<!doctype html><html><head><title>Watch rig</title></head><body>
<button id="play">Play</button> <button id="stop">Stop</button>
<button id="choose">Choose a file</button><input type="file" id="f" style="display:none">
<a href="/dl" id="dl">Download report</a>
<button id="show">Show</button>
<div id="box"></div>
<script>
let ctx = null;
document.getElementById('play').onclick = async () => {
  ctx = new AudioContext(); await ctx.resume();
  const g = ctx.createGain(); g.gain.value = 0.3;
  const o = ctx.createOscillator(); o.connect(g); g.connect(ctx.destination); o.start();
};
document.getElementById('stop').onclick = () => { if (ctx) { ctx.close(); ctx = null; } };
document.getElementById('choose').onclick = () => document.getElementById('f').click();
document.getElementById('show').onclick = () => {
  const box = document.getElementById('box');
  box.innerHTML = '<div role="dialog" aria-label="Checkout"><button id="pay">Pay now</button> <button id="close">Close</button></div>';
  document.getElementById('close').onclick = () => { box.innerHTML = ''; };
};
</script></body></html>`

func serveWatchRig(t *testing.T) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, watchRig)
	})
	mux.HandleFunc("/dl", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/csv")
		w.Header().Set("Content-Disposition", `attachment; filename="report.csv"`)
		_, _ = io.WriteString(w, "a,b\n1,2\n")
	})
	return serveSite(t, mux)
}

// press clicks one of the rig's controls by role and name, as an agent in
// mode would.
func (a agent) press(t *testing.T, mode, id, role, name string) {
	t.Helper()
	if mode == "visual" {
		ref := vref(t, a.vsnap(id, nil), role+` "`+name+`"`)
		if code, msg := a.tool(id, "click", map[string]any{"ref": ref}); code != http.StatusOK {
			t.Fatalf("click %s: %d %s", name, code, msg)
		}
		return
	}
	a.mustTool(id, "act", map[string]any{"steps": []map[string]any{{"action": "click", "target": "role=" + role + `[name="` + name + `"]`}}})
}

// waitEvent polls from *after until an event of watch wid comes, within
// limit, and returns it; *after moves past what was read.
func (a agent) waitEvent(t *testing.T, id string, after *uint64, wid string, limit time.Duration) eventJSON {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		got := a.poll(t, id, *after, max(1, int(time.Until(deadline)/time.Second)))
		*after = got.Cursor
		for _, e := range got.Events {
			if e.WatchID == wid {
				return e
			}
		}
	}
	t.Fatalf("no event of watch %s within %v", wid, limit)
	return eventJSON{}
}

// noEvent checks that watch wid sends nothing for d.
func (a agent) noEvent(t *testing.T, id string, after *uint64, wid string, d time.Duration) {
	t.Helper()
	got := a.poll(t, id, *after, int(d/time.Second))
	for _, e := range got.Events {
		if e.WatchID == wid {
			t.Fatalf("watch %s fired: %+v", wid, e)
		}
	}
	*after = got.Cursor
}

// TestWatchSoundAndSilence: silent fires once the page has been quiet for
// its for_s; sound fires as the page starts playing, not before, and
// silent again once it stops. The level comes from the container's
// /audio/level, the same in either mode.
func TestWatchSoundAndSilence(t *testing.T) {
	a := newRealAPI(t)
	s := a.startWatched(t, "api", serveWatchRig(t)+"/")
	sound := a.setWatch(t, s.ID, `{"kind": "sound", "cooldown_s": 0}`)
	silent := a.setWatch(t, s.ID, `{"kind": "silent", "for_s": 3, "cooldown_s": 0}`)
	var after uint64
	if e := a.waitEvent(t, s.ID, &after, silent.ID, 20*time.Second); e.What != "the browser has played no sound for 3 s" {
		t.Errorf("silent: %+v", e)
	}
	a.noEvent(t, s.ID, &after, sound.ID, 3*time.Second)
	a.press(t, "api", s.ID, "button", "Play")
	if e := a.waitEvent(t, s.ID, &after, sound.ID, 20*time.Second); e.What != "the browser started playing sound" || e.Initial {
		t.Errorf("sound: %+v", e)
	}
	a.press(t, "api", s.ID, "button", "Stop")
	a.waitEvent(t, s.ID, &after, silent.ID, 20*time.Second)
}

// TestWatchChooserAndDownload: a chooser the page opens is told of with
// its id, and a download that finishes with its name.
func TestWatchChooserAndDownload(t *testing.T) {
	a := newRealAPI(t)
	s := a.startWatched(t, "api", serveWatchRig(t)+"/")
	chooser := a.setWatch(t, s.ID, `{"kind": "chooser_opened", "once": true}`)
	download := a.setWatch(t, s.ID, `{"kind": "download_finished"}`)
	var after uint64
	a.noEvent(t, s.ID, &after, download.ID, 3*time.Second) // its baseline
	a.press(t, "api", s.ID, "button", "Choose a file")
	e := a.waitEvent(t, s.ID, &after, chooser.ID, 20*time.Second)
	if !strings.HasPrefix(e.What, "a file chooser is open (c") || !strings.HasSuffix(e.What, "): choose_files answers or cancels it") {
		t.Fatalf("chooser: %+v", e)
	}
	id := strings.TrimSuffix(strings.TrimPrefix(e.What, "a file chooser is open ("), "): choose_files answers or cancels it")
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/chooser", `{"id": "`+id+`", "cancel": true}`, nil); code != http.StatusOK {
		t.Fatalf("cancelling the chooser: %d", code)
	}
	a.press(t, "api", s.ID, "link", "Download report")
	e = a.waitEvent(t, s.ID, &after, download.ID, 30*time.Second)
	if len(e.Files) != 1 || e.Files[0] != "report.csv" || e.What != "a download finished: list_files has it" {
		t.Fatalf("download: %+v", e)
	}
}

// TestWatchElementByRoleAndName: a button that appears is told of with a
// snapshot whose ref the agent can click, and a dialog that goes by a
// watch for it going, in both modes. Visual mode reads the accessibility
// tree, with nothing attached to the page, and refuses role=generic.
func TestWatchElementByRoleAndName(t *testing.T) {
	for _, mode := range watchModes {
		t.Run(mode, func(t *testing.T) {
			a := newRealAPI(t)
			s := a.startWatched(t, mode, serveWatchRig(t)+"/")
			stop, attached := func() {}, func() []string { return nil }
			if mode == "visual" {
				stop, attached = watchAttached(t, a.m.Layout().ControlSocket(s.Profile))
				var out map[string]string
				if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/watches", `{"kind": "element", "target": "role=generic"}`, &out); code != http.StatusBadRequest ||
					!strings.Contains(out["error"], "role=generic isn't for Visual mode") {
					t.Errorf("role=generic: %d %v", code, out)
				}
			}
			pay := a.setWatch(t, s.ID, `{"kind": "element", "target": "role=button[name=\"pay NOW\"]", "interval_s": 5, "cooldown_s": 0, "snapshot": true}`)
			gone := a.setWatch(t, s.ID, `{"kind": "element", "target": "role=dialog", "gone": true, "interval_s": 5, "cooldown_s": 0}`)
			var after uint64
			if e := a.waitEvent(t, s.ID, &after, gone.ID, 20*time.Second); !e.Initial || e.What != `element "role=dialog" isn't visible on the page` {
				t.Errorf("no dialog at first: %+v", e)
			}
			a.press(t, mode, s.ID, "button", "Show")
			e := a.waitEvent(t, s.ID, &after, pay.ID, 30*time.Second)
			if e.Initial || !strings.Contains(e.Snapshot, `button "Pay now"`) || e.SnapshotMissing != "" {
				t.Fatalf("the button appears: %+v", e)
			}
			// The snapshot's ref is the agent's to use.
			ref := ""
			for _, l := range strings.Split(e.Snapshot, "\n") {
				if strings.Contains(l, `button "Close"`) {
					ref = strings.Fields(l)[0]
				}
			}
			if ref == "" {
				t.Fatalf("no ref for Close in:\n%s", e.Snapshot)
			}
			if mode == "visual" {
				if code, msg := a.tool(s.ID, "click", map[string]any{"ref": ref}); code != http.StatusOK {
					t.Fatalf("click %s: %d %s", ref, code, msg)
				}
			} else {
				a.mustTool(s.ID, "act", map[string]any{"steps": []map[string]any{{"action": "click", "ref": ref}}})
			}
			if e := a.waitEvent(t, s.ID, &after, gone.ID, 30*time.Second); e.Initial {
				t.Errorf("the dialog goes: %+v", e)
			}
			stop()
			if got := attached(); len(got) != 0 {
				t.Errorf("in Visual mode, a CDP client was attached to %v", got)
			}
		})
	}
}
