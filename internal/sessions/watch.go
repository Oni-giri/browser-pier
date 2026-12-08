package sessions

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Oni-giri/browser-pier/internal/profiles"
)

// Watches (PROJ-214): an agent sets a watch on its session, and when the
// watch's trigger fires, an event is queued for that token alone, with a
// screenshot if it asked for one. BrowserPier never acts on an event, and
// an event never carries page text: its only words that aren't
// BrowserPier's are the agent's own condition, quoted and scrubbed.
//
// This file is what agents ask for; watchevents.go keeps what fired, and
// watchrun.go looks at the browser, each look under a probe lease
// (probe.go). All of it is in memory only, guarded by Manager.mu, and ends
// with the session: nothing is kept across a restart.

// WatchKind is what a watch looks for.
type WatchKind string

const (
	WatchTimer   WatchKind = "timer"        // every Every
	WatchChanged WatchKind = "changed"      // more than Percent of Region changed
	WatchStill   WatchKind = "still"        // Region unchanged for For
	WatchURL     WatchKind = "url_change"   // the front tab's address changed
	WatchTitle   WatchKind = "title_change" // the front tab's title changed
	WatchTabs    WatchKind = "tabs"         // a tab opened or closed
	WatchText    WatchKind = "text"         // Text is on the page, or is gone (Gone)
	WatchSession WatchKind = "session"      // control, a handoff or the browser's end
	// Phase 2.
	WatchSound    WatchKind = "sound"             // the browser's sound starts
	WatchSilent   WatchKind = "silent"            // no sound for For
	WatchChooser  WatchKind = "chooser_opened"    // a page's file chooser is open
	WatchDownload WatchKind = "download_finished" // a download finished
	WatchElement  WatchKind = "element"           // Target is visible, or isn't (Gone)
)

// watchSource is what a watch reads: one read answers every watch of a
// session on the same source.
type watchSource int

const (
	noSource watchSource = iota // the manager tells them (WatchSession)
	timerSource
	screenSource
	tabsSource
	textSource
	soundSource
	chooserSource
	downloadSource
	elementSource
)

func (k WatchKind) source() watchSource {
	switch k {
	case WatchTimer:
		return timerSource
	case WatchChanged, WatchStill:
		return screenSource
	case WatchURL, WatchTitle, WatchTabs:
		return tabsSource
	case WatchText:
		return textSource
	case WatchSound, WatchSilent:
		return soundSource
	case WatchChooser:
		return chooserSource
	case WatchDownload:
		return downloadSource
	case WatchElement:
		return elementSource
	}
	return noSource
}

// wholeTree reports whether a look at src reads a page's whole tree: it
// is made less often the longer it takes (nextLook).
func (src watchSource) wholeTree() bool { return src == textSource || src == elementSource }

// label names a kind of watch for the activity log, in fixed words: never
// its condition.
func (k WatchKind) label() string {
	switch k {
	case WatchChanged, WatchStill:
		return "screen " + string(k)
	case WatchURL:
		return "address"
	case WatchTitle:
		return "title"
	case WatchChooser:
		return "file chooser"
	case WatchDownload:
		return "download"
	}
	return string(k)
}

// Bounds of watches.
const (
	// MaxWatches and MaxTokenWatches are how many watches a session has,
	// and how many of them one token.
	MaxWatches      = 8
	MaxTokenWatches = 4
	// MaxWatchLife is how long a watch lasts unless renewed.
	MaxWatchLife = 6 * time.Hour
	// MaxWatchText caps a text watch's text, in characters, and
	// MaxWatchTarget an element watch's target.
	MaxWatchText   = 200
	MaxWatchTarget = 500
	// MaxWatchCooldown caps cooldown, and MaxWatchEvery a timer's period
	// and a still watch's For.
	MaxWatchCooldown = time.Hour
	MaxWatchEvery    = 6 * time.Hour
	MaxWatchStill    = time.Hour
	// SoundThresholdDB is the loudest peak, in dBFS, that is still
	// silence for sound and silent watches.
	SoundThresholdDB = -45.0
	// DefaultWatchCooldown is how long after firing a watch that is
	// neither a timer nor a session watch waits before it may fire again,
	// unless asked.
	DefaultWatchCooldown = 10 * time.Second
	// DefaultWatchPercent is a changed watch's Percent unless asked.
	DefaultWatchPercent = 10
	// MaxWatchInterval caps how seldom a watch may ask to be looked at.
	MaxWatchInterval = 5 * time.Minute

	minTimer     = time.Second
	minShotTimer = 5 * time.Second
	// minRegion is a region's smallest side, in pixels, and maxCoord
	// the largest coordinate taken, beyond any screen.
	minRegion = 8
	maxCoord  = 1 << 14
)

// intervals are how often a kind of watch is looked at unless asked, and
// the least it may ask.
func (k WatchKind) intervals(mode profiles.Mode) (def, least time.Duration) {
	// Reads of a page's whole tree: in either mode for an element.
	if k == WatchText && mode == profiles.ModeVisual || k == WatchElement {
		return 10 * time.Second, 5 * time.Second
	}
	return 2 * time.Second, time.Second
}

// Region is a part of the screen, in screen pixels; it starts on screen
// and is cut off at the screen's edges.
type Region struct{ X, Y, W, H int }

// WatchSpec is a watch as an agent asks for it. Zero fields take their
// kind's defaults.
type WatchSpec struct {
	Kind WatchKind
	// Every is a timer's period.
	Every time.Duration
	// Interval is how often the watch is looked at. Watches of a session
	// on the same source share its looks, so a faster one is looked at
	// for all of them.
	Interval time.Duration
	// Region is what a screen watch looks at (nil: the screen but its
	// taskbar), and what a screenshot shows (nil: the screen).
	Region  *Region
	Percent int           // changed: more than this much of it
	For     time.Duration // still: unchanged, and silent: no sound, for this long
	Text    string
	// Target is what an element watch looks for: role=…[name="…"] in
	// either mode, and text=… or >> nth=N in API mode too (the page
	// tools' targets). The sources check it (WatchSources.CheckElement).
	Target string
	// Gone: text fires when the text goes, in API mode only (normalize),
	// and element when no visible element matches its target.
	Gone bool
	// Once ends the watch after its first event; Cooldown is how long
	// after one the next may come.
	Once     bool
	Cooldown *time.Duration
	// Screenshot attaches the screen, or Region, as the watch fires,
	// scaled to Width if set.
	Screenshot bool
	Width      int
	// Snapshot attaches the page's elements as text with refs, as
	// snapshot or visual_snapshot reads them, as the watch fires.
	Snapshot bool
	// Webhook rings the admin's webhook (watch.fired) as it fires, if
	// the admin turned that on (SetWatchDoorbell).
	Webhook bool
	// KeepAlive keeps the browser from idling while the token polls.
	KeepAlive bool
	// Life is how long the watch lasts; 0 is MaxWatchLife.
	Life time.Duration
}

// WatchError is why a watch can't be set, for the agent: its words are
// BrowserPier's.
type WatchError struct{ msg string }

func (e *WatchError) Error() string { return e.msg }

func badWatch(format string, args ...any) error {
	return &WatchError{fmt.Sprintf(format, args...)}
}

var (
	// ErrNoWatch: the token has no such watch on the session. It is the
	// same for another token's watch and for one that never was.
	ErrNoWatch = errors.New("no such watch")
	// ErrTooManyWatches: the session or the token is at its cap.
	ErrTooManyWatches = errors.New("too many watches")
)

// normalize checks a spec for a session in mode, with a screen of
// width x height, and fills in its defaults.
func (w WatchSpec) normalize(mode profiles.Mode, width, height int) (WatchSpec, error) {
	source := w.Kind.source()
	switch w.Kind {
	case WatchTimer, WatchChanged, WatchStill, WatchURL, WatchTitle, WatchTabs, WatchText, WatchSession,
		WatchSound, WatchSilent, WatchChooser, WatchDownload, WatchElement:
	default:
		return w, badWatch("kind: want timer, changed, still, url_change, title_change, tabs, text, session, sound, silent, chooser_opened, download_finished or element")
	}
	// What each kind takes; anything else is refused rather than ignored,
	// so an agent never believes it watches for something it doesn't.
	if (w.Kind == WatchTimer) != (w.Every != 0) {
		return w, badWatch("every goes with a timer watch, which needs it")
	}
	if w.Percent != 0 && w.Kind != WatchChanged {
		return w, badWatch("percent goes with a changed watch")
	}
	if (w.Kind == WatchStill || w.Kind == WatchSilent) != (w.For != 0) {
		return w, badWatch("for goes with a still or silent watch, which needs it")
	}
	if (w.Kind == WatchText) != (w.Text != "") {
		return w, badWatch("text goes with a text watch, which needs it")
	}
	if (w.Kind == WatchElement) != (w.Target != "") {
		return w, badWatch("target goes with an element watch, which needs it")
	}
	if w.Gone && w.Kind != WatchText && w.Kind != WatchElement {
		return w, badWatch("gone goes with a text or element watch")
	}
	if w.Gone && w.Kind == WatchText && mode != profiles.ModeAPI {
		return w, badWatch("gone: Visual mode can't tell when text has gone, because pages can hide text from the accessibility tree while it's still on the screen. Instead, use text without gone for text that should appear, or use still, changed or url_change")
	}
	if w.Interval != 0 && (source == noSource || source == timerSource) {
		return w, badWatch("interval is for watches that look at the browser (all but timer and session)")
	}
	if source == noSource && (w.Screenshot || w.Snapshot || w.Region != nil || w.Width != 0) {
		return w, badWatch("a session watch takes no screenshot or snapshot: a person has the browser, or it is stopping, when it fires")
	}
	if w.Cooldown != nil && (source == noSource || source == timerSource) {
		return w, badWatch("cooldown is for watches on a condition, not a timer or session watch")
	}
	if w.Region != nil && source != screenSource && !w.Screenshot {
		return w, badWatch("region goes with a screen watch or a screenshot")
	}
	if w.Width != 0 && (!w.Screenshot || w.Width < 16 || w.Width > maxCoord) {
		return w, badWatch("width: want a screenshot's width in pixels, at least 16")
	}

	switch {
	case w.Kind == WatchTimer && (w.Every < minTimer || w.Every > MaxWatchEvery):
		return w, badWatch("every: want 1 to %d seconds", int(MaxWatchEvery/time.Second))
	case w.Kind == WatchTimer && (w.Screenshot || w.Snapshot) && w.Every < minShotTimer:
		return w, badWatch("every: at least %d seconds with a screenshot or a snapshot", int(minShotTimer/time.Second))
	case w.For < 0 || w.For > MaxWatchStill || w.For%time.Second != 0:
		return w, badWatch("for: want 1 to %d seconds", int(MaxWatchStill/time.Second))
	case w.Percent < 0 || w.Percent >= 100:
		return w, badWatch("percent: want 1 to 99")
	case w.Life < 0 || w.Life > MaxWatchLife:
		return w, badWatch("lifetime: at most %d seconds", int(MaxWatchLife/time.Second))
	}
	if w.Kind == WatchChanged && w.Percent == 0 {
		w.Percent = DefaultWatchPercent
	}
	if source != noSource && source != timerSource {
		def, least := w.Kind.intervals(mode)
		if w.Interval == 0 {
			w.Interval = def
		}
		if w.Interval < least || w.Interval > MaxWatchInterval {
			return w, badWatch("interval: want %d to %d seconds here", int(least/time.Second), int(MaxWatchInterval/time.Second))
		}
		cooldown := DefaultWatchCooldown
		if w.Cooldown != nil {
			cooldown = *w.Cooldown
		}
		if cooldown < 0 || cooldown > MaxWatchCooldown {
			return w, badWatch("cooldown: want 0 to %d seconds", int(MaxWatchCooldown/time.Second))
		}
		w.Cooldown = &cooldown
	}
	if w.Life == 0 {
		w.Life = MaxWatchLife
	}
	if w.Kind == WatchText {
		if !utf8.ValidString(w.Text) || strings.TrimSpace(w.Text) == "" || utf8.RuneCountInString(w.Text) > MaxWatchText {
			return w, badWatch("text: want 1 to %d characters", MaxWatchText)
		}
	}
	if w.Kind == WatchElement {
		if !utf8.ValidString(w.Target) || strings.TrimSpace(w.Target) == "" || utf8.RuneCountInString(w.Target) > MaxWatchTarget {
			return w, badWatch("target: want 1 to %d characters", MaxWatchTarget)
		}
	}
	if r := w.Region; r != nil {
		switch {
		case r.X < 0 || r.Y < 0 || r.X > maxCoord || r.Y > maxCoord || r.W > maxCoord || r.H > maxCoord:
			return w, badWatch("region: want x, y, w, h in screen pixels")
		case r.W < minRegion || r.H < minRegion:
			return w, badWatch("region: at least %dx%d pixels", minRegion, minRegion)
		case width > 0 && height > 0 && (r.X >= width || r.Y >= height):
			return w, badWatch("region: (%d, %d) is outside the %dx%d screen", r.X, r.Y, width, height)
		}
		c := *r // the caller's stays theirs
		w.Region = &c
	}
	return w, nil
}

// WatchInfo is one of a token's own watches.
type WatchInfo struct {
	ID string
	WatchSpec
	Created, Expires time.Time
	// Fired counts its events, and LastFired is when the last was.
	Fired     int
	LastFired time.Time
	// Hibernating: its token hasn't polled for hibernateAfter, so it
	// isn't looked at until the token does.
	Hibernating bool
	// TextSeen, for a text watch that fires as its text goes (Gone), says
	// whether the document it last looked at has had the text: until
	// then it can't fire.
	TextSeen bool
	// WebhookActive, for a watch set with Webhook, says whether the
	// admin turned watch.fired on: whether a webhook is set isn't said.
	WebhookActive bool
}

// watch is one watch, guarded by Manager.mu.
type watch struct {
	id      string
	tokenID string
	// admitted: its token was looked up again once it was registered
	// (SetWatch). Until then a revocation finds it, but it isn't looked
	// at, can't fire and holds nothing.
	admitted bool
	spec     WatchSpec
	// Its lifetime, and a timer's first period, begin as it is admitted.
	created time.Time
	expires time.Time
	expiry  *time.Timer // ends it on time, whatever else looks at it; nil until admitted
	fired   int
	firedAt time.Time // zero until it first fires
	next    time.Time // a timer's next event
	// toldWaiting: its one waiting event was queued (seeGone). Nothing
	// resets it.
	toldWaiting bool
	// snapNext is when its next snapshot may be read: they are whole
	// reads of the page, at most one each minSnapGap, and less often the
	// longer one takes (takeSnap).
	snapNext time.Time
	judgment // what it knows between looks (watchrun.go)
}

func (w *watch) info(now time.Time, q *watchQueue) WatchInfo {
	spec := w.spec
	if spec.Region != nil {
		r := *spec.Region
		spec.Region = &r
	}
	if spec.Cooldown != nil {
		c := *spec.Cooldown
		spec.Cooldown = &c
	}
	return WatchInfo{ID: w.id, WatchSpec: spec, Created: w.created, Expires: w.expires,
		Fired: w.fired, LastFired: w.firedAt, Hibernating: q.hibernating(now), TextSeen: w.hadText}
}

// SetWatch sets a watch on a live session for a token, named agent. It
// never reads the browser: the watch's first look waits for its turn like
// any other. Once registered, its token is looked up again
// (SetTokenCheck), as a page call's is (PageLease): its request was let
// in before its body was read, and a revocation since either shows here
// (checkWatchToken), or found the watch and dropped it (DisconnectToken),
// so no watch outlives its token. Only then is it admitted, if its
// session is still live: its lifetime begins, and it wakes the token's
// other watches as a poll does. One refused leaves nothing.
func (m *Manager) SetWatch(ctx context.Context, sessionID, tokenID, agent string, spec WatchSpec) (WatchInfo, error) {
	m.mu.Lock()
	l := m.findLocked(sessionID)
	if l == nil || !l.sess.State.Live() {
		m.mu.Unlock()
		return WatchInfo{}, ErrNotRunning
	}
	mode, width, height := l.sess.Mode, l.sess.Width, l.sess.Height
	sources := m.watchSources
	m.mu.Unlock()
	var err error
	if spec, err = spec.normalize(mode, width, height); err != nil {
		return WatchInfo{}, err
	}
	if spec.Kind == WatchElement && sources != nil {
		if err := sources.CheckElement(mode, spec.Target); err != nil {
			return WatchInfo{}, &WatchError{err.Error()}
		}
	}

	m.mu.Lock()
	now := m.now()
	if m.findLocked(sessionID) != l || !l.sess.State.Live() {
		m.mu.Unlock()
		return WatchInfo{}, ErrNotRunning
	}
	m.expireWatchesLocked(l, now)
	mine := 0
	for _, w := range l.watches {
		if w.tokenID == tokenID {
			mine++
		}
	}
	if mine >= MaxTokenWatches || len(l.watches) >= MaxWatches {
		m.mu.Unlock()
		return WatchInfo{}, ErrTooManyWatches
	}
	q := m.queueLocked(l, tokenID, agent)
	w := &watch{id: "w_" + newID(), tokenID: tokenID, spec: spec}
	w.epoch = l.watchEpoch - 1 // its first look takes its baseline
	l.watches = append(l.watches, w)
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if !w.admitted { // refused, or the check panicked
			m.dropWatchLocked(l, w)
			m.pruneQueueLocked(l, tokenID)
		}
	}()

	if err := m.checkWatchToken(ctx, tokenID); err != nil {
		return WatchInfo{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.findLocked(sessionID) != l || !l.sess.State.Live() {
		return WatchInfo{}, ErrNotRunning // it ended, or is ending, meanwhile
	}
	if !slices.Contains(l.watches, w) {
		// Only a revocation takes one that isn't admitted out of a live
		// session: it can't fire or expire, and no one knows its id.
		return WatchInfo{}, ErrRevoked
	}
	now = m.now()
	m.wakeWatchesLocked(l, tokenID, q, now)
	q.setAt = now
	w.admitted = true
	w.created, w.expires, w.next = now, now.Add(spec.Life), now.Add(spec.Every)
	w.expiry = time.AfterFunc(spec.Life, func() { m.expireWatches(l) })
	m.runWatchesLocked(l, w.spec.Kind.source())
	return m.withDoorbell(w.info(now, q)), nil
}

// withDoorbell says, of a watch set with Webhook, whether the admin's
// switch for it is on.
func (m *Manager) withDoorbell(i WatchInfo) WatchInfo {
	i.WebhookActive = i.Webhook && m.doorbell != nil && m.doorbell.WatchFiredOn()
	return i
}

// WatchLabel names a watch's kind in fixed words, for the activity log.
func (i WatchInfo) WatchLabel() string { return i.Kind.label() }

// Watches lists a token's own watches on a session, oldest first; none
// once the session has ended.
func (m *Manager) Watches(sessionID, tokenID string) []WatchInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.findLocked(sessionID)
	if l == nil || !l.sess.State.Live() {
		return nil
	}
	now := m.now()
	m.expireWatchesLocked(l, now)
	var out []WatchInfo
	for _, w := range l.watches {
		if w.tokenID == tokenID && w.admitted {
			out = append(out, m.withDoorbell(w.info(now, l.queues[tokenID])))
		}
	}
	return out
}

// ownWatchLocked finds one of a token's own watches: ErrNoWatch for
// anyone else's, as for one that isn't there.
func (m *Manager) ownWatchLocked(sessionID, tokenID, id string) (*live, *watch, error) {
	l := m.findLocked(sessionID)
	if l == nil || !l.sess.State.Live() {
		return nil, nil, ErrNoWatch
	}
	m.expireWatchesLocked(l, m.now())
	for _, w := range l.watches {
		if w.id == id && w.tokenID == tokenID && w.admitted {
			return l, w, nil
		}
	}
	return nil, nil, ErrNoWatch
}

// CancelWatch ends one of a token's own watches. Its events stay until
// they are read.
func (m *Manager) CancelWatch(sessionID, tokenID, id string) (WatchInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, w, err := m.ownWatchLocked(sessionID, tokenID, id)
	if err != nil {
		return WatchInfo{}, err
	}
	info := w.info(m.now(), l.queues[tokenID])
	m.dropWatchLocked(l, w)
	return info, nil
}

// RenewWatch has one of a token's own watches last life more from now (0:
// as long as it was set for). Its token is looked up again first
// (checkWatchToken), and a revocation after that drops the watch, renewed
// or not.
func (m *Manager) RenewWatch(ctx context.Context, sessionID, tokenID, id string, life time.Duration) (WatchInfo, error) {
	if life < 0 || life > MaxWatchLife {
		return WatchInfo{}, badWatch("lifetime: at most %d seconds", int(MaxWatchLife/time.Second))
	}
	if err := m.checkWatchToken(ctx, tokenID); err != nil {
		return WatchInfo{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	l, w, err := m.ownWatchLocked(sessionID, tokenID, id)
	if err != nil {
		return WatchInfo{}, err
	}
	if life == 0 {
		life = w.spec.Life
	}
	now := m.now()
	w.expires = now.Add(life)
	w.expiry.Reset(life)
	return m.withDoorbell(w.info(now, l.queues[tokenID])), nil
}

// dropWatchLocked takes a watch out of its session, if it is still
// there. What it had queued stays. Its source's loop sees to it, and ends
// if that was the last, though it may be waiting for nothing else.
func (m *Manager) dropWatchLocked(l *live, w *watch) {
	if w.expiry != nil {
		w.expiry.Stop()
	}
	w.forget()
	l.watches = slices.DeleteFunc(l.watches, func(o *watch) bool { return o == w })
	l.watchLoops[w.spec.Kind.source()].poke()
}

// expireWatches is expireWatchesLocked, for a watch's timer.
func (m *Manager) expireWatches(l *live) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.live[l.sess.Profile] == l {
		m.expireWatchesLocked(l, m.now())
	}
}

// expireWatchesLocked ends the watches whose time is up. It is called
// before anything looks at them, so one that has expired never fires. The
// time of one not admitted hasn't begun.
func (m *Manager) expireWatchesLocked(l *live, now time.Time) {
	for _, w := range slices.Clone(l.watches) {
		if w.admitted && !now.Before(w.expires) {
			m.dropWatchLocked(l, w)
			l.noteLocked(now, KindTrigger, watchExpired)
		}
	}
}

// heldByLocked names the tokens whose keep_alive watches keep the browser
// from idling, sorted: those whose watches aren't hibernating, for at
// most keepAliveFor since the last use of the browser, whichever watches
// there have been since.
func (l *live) heldByLocked(now time.Time) []string {
	if l.sess.State != Running || now.Sub(l.lastActivity) >= keepAliveFor {
		return nil
	}
	var names []string
	for _, w := range l.watches {
		if !w.spec.KeepAlive || !w.admitted || !now.Before(w.expires) {
			continue
		}
		if q := l.queues[w.tokenID]; q != nil && !q.hibernating(now) && !slices.Contains(names, q.agent) {
			names = append(names, q.agent)
		}
	}
	slices.Sort(names)
	return names
}

const (
	// hibernateAfter is how long after a token last polled, or set a
	// watch, its watches go on being looked at.
	hibernateAfter = 2 * time.Minute
	// keepAliveFor bounds how long keep_alive watches keep a browser
	// since it was last used.
	keepAliveFor = 2 * time.Hour
)
