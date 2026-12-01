package sessions

import (
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Oni-giri/browser-pier/internal/scrub"
)

// GridCols and GridRows are the size of the grid of brightness a region
// of the screen is read as, whatever its size: GridSize bytes, row by row.
const (
	GridCols = 160
	GridRows = 100
	GridSize = GridCols * GridRows
)

const (
	// gridNoise is how much a cell's brightness (0 to 255) may differ
	// and still be the same.
	gridNoise = 12
	// stillPercent of a region's cells may differ while it is still the
	// same: a blinking cursor is no movement. It is how a still watch
	// compares, and a changed one too while what it fired on settles.
	stillPercent = 1
	// refusedWait is how soon a look that was refused is tried again
	// (it read nothing), if that comes before its interval.
	refusedWait = 500 * time.Millisecond
	// textBackoff is how many times its own length a read of the page's
	// text waits before the next, up to maxTextBackoff.
	textBackoff    = 10
	maxTextBackoff = time.Minute
)

// lookTimeouts bound one look, whatever the browser does.
var lookTimeouts = map[watchSource]time.Duration{
	screenSource: 5 * time.Second,
	tabsSource:   3 * time.Second,
	textSource:   5 * time.Second,
}

// shotTimeout bounds one screenshot.
const shotTimeout = 10 * time.Second

// Tab is a tab, as a watch reads it.
type Tab struct{ ID, URL, Title string }

// TextSeen is what a look at the page's text found.
type TextSeen struct {
	// Found says of each text asked for, in order, whether the page has
	// it: its frames' text counts in Visual mode, and isn't read in API
	// mode.
	Found []bool
	// Complete: all of one document was read, so a text not found isn't
	// in its text now (API mode) or its accessibility tree (Visual mode),
	// from which a page can hide what is on the screen. Otherwise it may
	// be all the same. It may still come: nothing says a page has finished
	// making its text.
	Complete bool
	// Doc names the document looked at, read with its text: a reload or a
	// navigation makes another, and nothing a page does within one
	// changes it. It is only ever compared, as a hash: it is in no
	// event, answer, error or log line. A look without one isn't complete.
	Doc string
}

// WatchSources read a session's browser for its watches. Each read holds
// a probe (ProbeLease), whose context it is given: it must return, with
// everything it opened closed, as soon as that ends. It must not go
// through a lease, count as use of the browser, or log what it read.
type WatchSources interface {
	// Grid reads a region of the screen (nil: all but the taskbar) as
	// GridSize cells of brightness.
	Grid(ctx context.Context, s Session, r *Region) ([]byte, error)
	// Tabs lists the open tabs, the one in front first.
	Tabs(ctx context.Context, s Session) ([]Tab, error)
	// Text looks for texts, ignoring case, in the page in front.
	Text(ctx context.Context, s Session, texts []string) (TextSeen, error)
	// Screenshot is the screen, or a region of it at full size, as a PNG,
	// scaled to width if it is over 0.
	Screenshot(ctx context.Context, s Session, r *Region, width int) ([]byte, error)
}

// SetWatchSources sets how watches read the browser. Call it before any
// watch is set; without it, none is looked at.
func (m *Manager) SetWatchSources(src WatchSources) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.watchSources = src
}

// judgment is what a watch knows between looks. It is forgotten when its
// session's looks are interrupted (watchEpoch) or its token hibernates:
// a change or a length of time is never measured across what it didn't
// see, such as what a person did.
type judgment struct {
	// epoch is the watchEpoch of the baseline.
	epoch uint64
	// looked: a look has said whether the condition held.
	looked bool
	// armed: the condition has been seen false since it last fired.
	armed bool

	// grid is what a screen watch compares with and seenGrid what its
	// last look saw, since when a still watch's has been unchanged, and
	// lookedAt when it was last read.
	grid, seenGrid  []byte
	since, lookedAt time.Time

	// have: value is what a tabs watch compares with, and seen what its
	// last look found. They are hashes: the page's strings aren't kept.
	have        bool
	value, seen [sha256.Size]byte

	// doc, once inDoc, is a hash of a document's name. For a text watch
	// that fires as its text appears, it is the one the text was last
	// found in. For one that fires as it goes (Gone), it is the one last
	// looked at, with whether that has had the text, and whether it has
	// since the watch last fired: another document starts both over.
	inDoc           bool
	doc             [sha256.Size]byte
	hadText, toGone bool
}

// restart begins a judgment afresh, for looks in epoch.
func (j *judgment) restart(epoch uint64) {
	*j = judgment{epoch: epoch, looked: j.looked, armed: true}
}

// forget lets go of what a judgment holds.
func (j *judgment) forget() { *j = judgment{} }

// gridDiff is how much of two grids differs, in percent.
func gridDiff(a, b []byte) float64 {
	n := 0
	for i := range min(len(a), len(b)) {
		if d := int(a[i]) - int(b[i]); d > gridNoise || d < -gridNoise {
			n++
		}
	}
	return float64(n) * 100 / GridSize
}

// seeGrid is a screen watch's look: whether its condition holds.
func (w *watch) seeGrid(now time.Time, grid []byte) (known, met bool) {
	unseen := now.Sub(w.lookedAt) // since its last look, if it had one
	w.lookedAt, w.seenGrid = now, grid
	if w.grid == nil {
		w.grid, w.since = grid, now
		return true, false // the baseline
	}
	diff := gridDiff(w.grid, grid)
	if w.spec.Kind == WatchStill {
		// It is compared with one grid, not the last look's, so a slow
		// change adds up. Time it didn't look through doesn't count.
		if diff > stillPercent || unseen > max(5*time.Second, 3*w.spec.Interval) {
			w.grid, w.since = grid, now
			return true, false
		}
		return true, now.Sub(w.since) >= w.spec.For
	}
	if !w.armed {
		// It fired, on the grid it now compares with (judge): each look is
		// compared with the last until two in a row agree, so a playing
		// video fires once, and what it settles on is the next baseline.
		// They agree as a still watch's do, whatever its Percent is: a
		// video that changes by less than that is still playing.
		w.grid = grid
		return true, diff > stillPercent
	}
	return true, diff > float64(w.spec.Percent)
}

// seeTabs is a tabs watch's look.
func (w *watch) seeTabs(tabs []Tab) (known, met bool) {
	if len(tabs) == 0 {
		return false, false // between tabs, or a list not to trust
	}
	h := sha256.New()
	switch front := tabs[0]; w.spec.Kind {
	case WatchURL:
		h.Write([]byte(front.URL))
	case WatchTitle:
		// A page still loading has no title, or its address in its
		// place: not a change of title.
		if t := strings.TrimSpace(front.Title); t == "" || strings.HasSuffix(front.URL, t) {
			return false, false
		}
		h.Write([]byte(front.Title))
	default:
		ids := make([]string, len(tabs))
		for i, t := range tabs {
			ids[i] = t.ID
		}
		slices.Sort(ids)
		for _, id := range ids {
			h.Write([]byte(id))
			h.Write([]byte{0})
		}
	}
	h.Sum(w.seen[:0])
	if !w.have {
		w.have, w.value = true, w.seen
		return true, false // the baseline
	}
	return true, w.seen != w.value
}

// seeText is a look of a text watch that fires as its text appears: a
// text found is there, however it was read, but one not found is missing
// only from a document read whole, which re-arms the watch, whichever
// document it is. So does finding the text in another document than the
// last one it was found in: it is another appearance, though no look came
// between them, as when the click that closes a pop-up opens a page that
// shows the next. Missing a pop-up is worse than telling of it twice, so
// a page, or a frame in it, that reloads is told of again, and so is a text
// that a page hid from its accessibility tree for a while.
func (w *watch) seeText(seen TextSeen, found bool) (known, met bool) {
	if found && seen.Doc != "" {
		doc := sha256.Sum256([]byte(seen.Doc))
		w.armed = w.armed || (w.inDoc && w.doc != doc)
		w.inDoc, w.doc = true, doc
	}
	return found || seen.Complete, found
}

// seeGone is a look of a text watch that fires as its text goes, which
// only API mode has (normalize). It fires only once its text has been seen
// in the same document, and a look at all of it no longer finds it: a page
// that reloads or moves on, or another tab in front, starts over, as its
// text may only be late, or have been another page's. Whatever can't be
// told changes nothing, but a text found has been seen. API mode reads only
// the top document's own text, so a frame that reloads, moves on or goes is
// no sign that its text went.
//
// When a whole look at a document that hasn't had the text doesn't find
// it, waiting says so, for the agent to be told, once for each watch
// (look), so at the first such look: the text may be late, or have gone
// already.
func (w *watch) seeGone(now time.Time, seen TextSeen, found bool) (fires, waiting bool) {
	if seen.Doc == "" {
		return false, false
	}
	if doc := sha256.Sum256([]byte(seen.Doc)); !w.inDoc || w.doc != doc {
		w.inDoc, w.doc = true, doc
		w.hadText, w.toGone = false, false
	}
	switch {
	case found:
		w.hadText, w.toGone = true, true
		return false, false
	case !seen.Complete:
		return false, false
	case !w.hadText:
		return false, true
	case !w.toGone || (!w.firedAt.IsZero() && now.Sub(w.firedAt) < *w.spec.Cooldown):
		return false, false
	}
	w.toGone = false
	return true, false
}

// judge takes a look's answer and reports whether the watch fires: its
// condition holds, it has been seen false since the last time, and the
// cooldown has passed. A condition that came back during the cooldown and
// still holds at its end fires then. An answer not known changes nothing:
// unknown is never false. loaded: the page was read whole.
func (w *watch) judge(now time.Time, known, met, loaded bool) (fires, initial bool) {
	if !known {
		return false, false
	}
	first := !w.looked
	w.looked = true
	if !met {
		w.armed = true
		return false, false
	}
	if !w.armed || (!w.firedAt.IsZero() && now.Sub(w.firedAt) < *w.spec.Cooldown) {
		return false, false
	}
	switch {
	case w.spec.Kind.source() == tabsSource:
		// A new address, title or set of tabs is what the next is
		// compared with, so the condition is false again at once.
		w.value = w.seen
	case w.spec.Kind == WatchChanged:
		// What fired it is what the next look is compared with.
		w.grid, w.armed = w.seenGrid, false
	default:
		w.armed = false
	}
	return true, first && loaded && w.spec.Kind == WatchText
}

// event is what the watch says as it fires, its condition scrubbed whole.
func (w *watch) event(sc *scrub.Scrubber, initial bool) *event {
	e := &event{WatchEvent: WatchEvent{Initial: initial}}
	where := "the screen"
	if w.spec.Region != nil {
		where = "the region"
	}
	switch w.spec.Kind {
	case WatchTimer:
		e.What = "every " + strconv.Itoa(int(w.spec.Every/time.Second)) + " s"
	case WatchChanged:
		e.What = "more than " + strconv.Itoa(w.spec.Percent) + "% of " + where + " changed"
	case WatchStill:
		e.What = where + " hasn't changed for " + strconv.Itoa(int(w.spec.For/time.Second)) + " s"
	case WatchURL:
		e.What = "the address changed"
	case WatchTitle:
		e.What = "the title changed"
	case WatchTabs:
		e.What = "a tab opened or closed"
	case WatchText:
		e.before, e.cond, e.after = "text ", sc.String(w.spec.Text), " is on the page"
		if w.spec.Gone {
			e.after = " is gone from the page's own text, outside its frames"
		}
	}
	return e
}

// waitingEvent is what a watch for a text going says, once, when it hasn't
// seen its text there to go. It may be there, in a frame say.
func (w *watch) waitingEvent(sc *scrub.Scrubber) *event {
	return &event{WatchEvent: WatchEvent{Waiting: true}, before: "text ", cond: sc.String(w.spec.Text),
		after: " wasn't seen in the page's own text, outside its frames, at the first look: this watch fires once it has been seen there, in the same document, and then goes"}
}

// wakeWatchesLocked has a token's poll, or its setting another watch, wake
// its watches if they were hibernating: they begin afresh, and their
// loops look again. It is called once the token has been looked up, and
// before either is noted in q, which ends the hibernation.
func (m *Manager) wakeWatchesLocked(l *live, tokenID string, q *watchQueue, now time.Time) {
	if !q.hibernating(now) {
		return
	}
	for _, w := range l.watches {
		if w.tokenID == tokenID && w.admitted {
			w.epoch = l.watchEpoch - 1
			w.next = now.Add(w.spec.Every) // a timer's; none is made up for
			m.runWatchesLocked(l, w.spec.Kind.source())
		}
	}
}

// watchLoop is the one goroutine that looks at one of a session's
// sources, while it has watches.
type watchLoop struct{ wake chan struct{} }

// poke has the loop, if there is one, see what changed.
func (lp *watchLoop) poke() {
	if lp == nil {
		return
	}
	select {
	case lp.wake <- struct{}{}:
	default:
	}
}

// runWatchesLocked has l's source looked at: it starts its loop, or has
// it see what changed.
func (m *Manager) runWatchesLocked(l *live, src watchSource) {
	if src == noSource || m.watchSources == nil || m.watchByHand {
		return
	}
	if lp := l.watchLoops[src]; lp != nil {
		lp.poke()
		return
	}
	lp := &watchLoop{wake: make(chan struct{}, 1)}
	if m.spawn(func() { m.runWatches(l, src, lp) }) {
		if l.watchLoops == nil {
			l.watchLoops = map[watchSource]*watchLoop{}
		}
		l.watchLoops[src] = lp
	}
}

// runWatches looks at one source of a session whenever it is due, one
// look at a time, until it has no watches left or the session ends.
func (m *Manager) runWatches(l *live, src watchSource, lp *watchLoop) {
	var last lookDone
	for {
		wait, more := m.nextLook(l, src, last)
		if !more {
			return
		}
		var due <-chan time.Time
		var t *time.Timer
		if wait >= 0 {
			t = time.NewTimer(wait)
			due = t.C
		}
		select {
		case <-due:
			last = m.look(l, src)
		case <-lp.wake:
		case <-l.opCtx.Done():
		}
		if t != nil {
			t.Stop()
		}
	}
}

// lookDone is when a look was, how long its read took, and whether it
// was refused before it read anything.
type lookDone struct {
	at      time.Time
	took    time.Duration
	refused bool
}

// awakeLocked lists l's watches on src that are looked at now, and
// reports whether there are any, looked at or not.
func (m *Manager) awakeLocked(l *live, src watchSource, now time.Time) (awake []*watch, some bool) {
	for _, w := range l.watches {
		if w.spec.Kind.source() != src {
			continue
		}
		some = true
		if w.admitted && !l.queues[w.tokenID].hibernating(now) {
			awake = append(awake, w)
		}
	}
	return awake, some
}

// nextLook says how long until src is due a look: negative for not until
// something changes (every watch on it hibernates). more is false when it
// has no watches or its session has ended, and its loop must end.
func (m *Manager) nextLook(l *live, src watchSource, last lookDone) (wait time.Duration, more bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if m.live[l.sess.Profile] != l || l.opCtx.Err() != nil {
		delete(l.watchLoops, src)
		return 0, false
	}
	m.expireWatchesLocked(l, now)
	awake, some := m.awakeLocked(l, src, now)
	if !some {
		delete(l.watchLoops, src)
		return 0, false
	}
	if len(awake) == 0 {
		return -1, true
	}
	if src == timerSource {
		next := awake[0].next
		for _, w := range awake[1:] {
			if w.next.Before(next) {
				next = w.next
			}
		}
		return max(next.Sub(now), 0), true
	}
	every, fresh := awake[0].spec.Interval, false
	for _, w := range awake {
		every = min(every, w.spec.Interval)
		fresh = fresh || w.epoch != l.watchEpoch
	}
	if fresh {
		// One not looked at yet needn't wait for the others' interval.
		_, least := awake[0].spec.Kind.intervals(l.sess.Mode)
		every = min(every, least)
	}
	if src == textSource {
		// A read that takes long is made less often, whatever else.
		every = max(every, min(textBackoff*last.took, maxTextBackoff))
	}
	if last.refused {
		every = min(every, refusedWait) // it read nothing
	}
	if last.at.IsZero() {
		return 0, true
	}
	return max(last.at.Add(every).Sub(now), 0), true
}

// look makes one look at a source, for all of a session's watches that
// are awake, under a probe, and fires those it should. A look refused or
// cancelled is skipped, and nothing it read is kept: not a baseline, an
// event or a screenshot.
func (m *Manager) look(l *live, src watchSource) (done lookDone) {
	m.mu.Lock()
	now := m.now()
	done.at = now
	sources := m.watchSources
	m.expireWatchesLocked(l, now)
	watches, _ := m.awakeLocked(l, src, now)
	if src == timerSource {
		watches = slices.DeleteFunc(watches, func(w *watch) bool { return now.Before(w.next) })
		for _, w := range watches {
			// Whether or not the look is made: a period missed is
			// missed, never made up for.
			for !w.next.After(now) {
				w.next = w.next.Add(w.spec.Every)
			}
		}
	}
	s := l.sess
	m.mu.Unlock()
	if len(watches) == 0 || sources == nil {
		return done
	}

	p, err := m.ProbeLease(l.opCtx, s.ID)
	if err != nil {
		done.refused = true
		return done
	}
	defer p.Release()
	began := m.now()
	ctx, cancel := context.WithTimeout(p.Ctx, max(lookTimeouts[src], time.Second))
	judge := readFor(ctx, sources, s, src, watches)
	cancel()
	done.took = m.now().Sub(began)
	if judge == nil {
		return done
	}

	// Built before the lock: building one can take a while.
	secrets := m.secrets.Count(s.ID)
	sc := m.secrets.For(s.ID)
	var shots []wantedShot
	p.Commit(func() {
		now := m.now()
		if m.secrets.Count(s.ID) != secrets {
			sc = m.secrets.For(s.ID)
		}
		for _, w := range watches {
			if !slices.Contains(l.watches, w) || !now.Before(w.expires) {
				continue // cancelled, revoked or expired as it was read
			}
			if w.epoch != p.epoch {
				w.restart(p.epoch)
			}
			v := judge(w, now)
			if v.waiting && !w.toldWaiting {
				// Not a firing: it ends nothing, starts no cooldown, takes
				// no screenshot and isn't logged.
				w.toldWaiting = true
				m.queueForLocked(l, w, now, w.waitingEvent(sc))
			}
			if !v.fires {
				continue
			}
			e := w.event(sc, v.initial)
			m.fireLocked(l, w, now, e)
			if e.pending {
				shots = append(shots, wantedShot{tokenID: w.tokenID, spec: w.spec, e: e})
			}
		}
	})
	p.Release() // the screenshots are probes of their own
	m.takeShots(l, s, p.epoch, shots)
	return done
}

// verdict is what a look means for one watch.
type verdict struct{ fires, initial, waiting bool }

// readFor reads src for watches, and returns how each is judged by what
// was read; nil when the read failed, which says nothing of any.
func readFor(ctx context.Context, sources WatchSources, s Session, src watchSource, watches []*watch) func(w *watch, now time.Time) verdict {
	verdictOf := func(fires, initial bool) verdict { return verdict{fires: fires, initial: initial} }
	switch src {
	case timerSource:
		return func(*watch, time.Time) verdict { return verdict{fires: true} }
	case screenSource:
		// One grab for each region looked at.
		grids := map[Region][]byte{}
		for _, w := range watches {
			k := regionKey(w.spec.Region)
			if _, ok := grids[k]; ok {
				continue
			}
			grid, err := sources.Grid(ctx, s, w.spec.Region)
			if err != nil || len(grid) != GridSize {
				grid = nil
			}
			grids[k] = grid
		}
		return func(w *watch, now time.Time) verdict {
			grid := grids[regionKey(w.spec.Region)]
			if grid == nil {
				return verdict{}
			}
			known, met := w.seeGrid(now, grid)
			return verdictOf(w.judge(now, known, met, true))
		}
	case tabsSource:
		tabs, err := sources.Tabs(ctx, s)
		if err != nil {
			return nil
		}
		return func(w *watch, now time.Time) verdict {
			known, met := w.seeTabs(tabs)
			return verdictOf(w.judge(now, known, met, true))
		}
	case textSource:
		var texts []string
		for _, w := range watches {
			if !slices.Contains(texts, w.spec.Text) {
				texts = append(texts, w.spec.Text)
			}
		}
		seen, err := sources.Text(ctx, s, texts)
		if err != nil || len(seen.Found) != len(texts) {
			return nil
		}
		seen.Complete = seen.Complete && seen.Doc != ""
		return func(w *watch, now time.Time) verdict {
			found := seen.Found[slices.Index(texts, w.spec.Text)]
			if w.spec.Gone {
				fires, waiting := w.seeGone(now, seen, found)
				return verdict{fires: fires, waiting: waiting}
			}
			known, met := w.seeText(seen, found)
			return verdictOf(w.judge(now, known, met, seen.Complete))
		}
	}
	return nil
}

// regionKey is what a region's grid is kept under: no region is the
// whole screen, and no region asked for is empty.
func regionKey(r *Region) Region {
	if r == nil {
		return Region{}
	}
	return *r
}

// wantedShot is a screenshot an event waits for.
type wantedShot struct {
	tokenID string
	spec    WatchSpec
	e       *event
}

// takeShots takes the screenshots of events that fired in epoch, each
// under a probe of its own. One refused, cancelled, or whose looks were
// interrupted since it fired (a person may have had the browser, so the
// screen is theirs), leaves its event without, saying so: it is never
// tried again.
func (m *Manager) takeShots(l *live, s Session, epoch uint64, shots []wantedShot) {
	for _, shot := range shots {
		missing := noShotCancelled
		if png, why := m.takeShot(l, s, epoch, shot); png != nil {
			continue // kept as it was taken
		} else if why != nil && !errors.Is(why, errShotCut) {
			missing = noShotFailed
		}
		m.mu.Lock()
		m.finishShotLocked(l, shot.tokenID, shot.e, nil, missing)
		m.mu.Unlock()
	}
}

// errShotCut: a screenshot's probe was refused or cancelled.
var errShotCut = errors.New("the screenshot was cut short")

// takeShot takes one screenshot and gives it to its event, if its probe
// is still good by then.
func (m *Manager) takeShot(l *live, s Session, epoch uint64, shot wantedShot) ([]byte, error) {
	p, err := m.ProbeLease(l.opCtx, s.ID)
	if err != nil {
		return nil, errShotCut
	}
	defer p.Release()
	if p.epoch != epoch {
		return nil, errShotCut
	}
	ctx, cancel := context.WithTimeout(p.Ctx, shotTimeout)
	defer cancel()
	read, err := m.watchSources.Screenshot(ctx, s, shot.spec.Region, shot.spec.Width)
	if p.Ctx.Err() != nil {
		return nil, errShotCut
	}
	if err != nil || len(read) == 0 {
		return nil, errors.Join(errors.New("no screenshot"), err)
	}
	// Exactly its size, so what is counted is what is held.
	png := make([]byte, len(read))
	copy(png, read)
	if !p.Commit(func() { m.finishShotLocked(l, shot.tokenID, shot.e, png, "") }) {
		return nil, errShotCut
	}
	return png, nil
}
