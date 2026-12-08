package sessions

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Oni-giri/browser-pier/internal/scrub"
)

// Bounds of what watches queue, all in memory only (PROJ-214).
const (
	// maxEvents is how many unread events a token keeps per session; the
	// oldest go first, and the next read says how many.
	maxEvents = 200
	// maxWatchShots is how many unread screenshots a watch keeps; older
	// events keep their words.
	maxWatchShots = 2
	// maxSessionBytes and maxWatchBytes cap what one session's events and
	// screenshots take, and every session's: the oldest screenshots go
	// first. Events without one are bounded by maxEvents for each of a
	// session's tokens with watches, well within it.
	maxSessionBytes = 16 << 20
	maxWatchBytes   = 64 << 20
	// eventOverhead is what an event counts for beyond its own words and
	// screenshot.
	eventOverhead = 256
	// keptEndFor is how long a session's final event is kept after it.
	keptEndFor = 5 * time.Minute
	// quotedRunes cuts an event's condition as it is read, after the scrub.
	quotedRunes = 80
)

// Words of events and log entries, all BrowserPier's own.
const (
	watchFired      = "Watch fired"
	watchExpired    = "Watch ended (expired)"
	watchEndedOnce  = "Watch ended (once)"
	noShotCancelled = "the screenshot was cut short: an agent's call, a person, a pause or a stop came first"
	noShotFailed    = "the screenshot couldn't be taken"
	noShotTooLarge  = "the screenshot is too large to keep"
	noSnapCancelled = "the snapshot was cut short: an agent's call, a person, a pause or a stop came first"
	noSnapFailed    = "the snapshot couldn't be read"
)

// SessionEvent is what a session watch (WatchSession) is told, in a
// closed set of names, as the activity log has it (SPEC §9).
type SessionEvent string

const (
	ControlTaken    SessionEvent = "control.taken"
	ControlReturned SessionEvent = "control.returned"
	HandoffOpened   SessionEvent = "handoff.opened"
	HandoffEnded    SessionEvent = "handoff.ended"
	BrowserStopping SessionEvent = "browser.stopping"
	// A stop that failed put the browser back: running, or still waiting
	// for a person.
	BrowserRunning   SessionEvent = "browser.running"
	BrowserNeedsHelp SessionEvent = "browser.needs_help"
	BrowserStopped   SessionEvent = "browser.stopped"
	BrowserFailed    SessionEvent = "browser.failed"
)

func (e SessionEvent) words() string {
	switch e {
	case ControlTaken:
		return "A person took control"
	case ControlReturned:
		return "Control handed back"
	case HandoffOpened:
		return "A handoff opened"
	case HandoffEnded:
		return "The handoff ended"
	case BrowserStopping:
		return "The browser is stopping"
	case BrowserRunning:
		return "The browser couldn't be stopped, and is running again"
	case BrowserNeedsHelp:
		return "The browser couldn't be stopped, and still needs a person"
	}
	return ""
}

// WatchEvent is an event as its token reads it.
type WatchEvent struct {
	Cursor  uint64
	At      time.Time
	WatchID string // "" for a session's final event
	Kind    WatchKind
	// Event is what happened, for a session event.
	Event SessionEvent
	// What says it in BrowserPier's words, the agent's own condition
	// quoted and scrubbed: never page text.
	What string
	// Initial: the condition already held at the watch's first look. A
	// text that goes never does.
	Initial bool
	// Waiting: not a firing, but why a watch for a text going hasn't
	// fired: the text wasn't seen at its first look (seeGone).
	Waiting bool
	// HasScreenshot: GET .../screenshot has it, of this many bytes.
	HasScreenshot   bool
	ScreenshotBytes int
	// ScreenshotEvicted: it had one, dropped to bound memory.
	ScreenshotEvicted bool
	// ScreenshotMissing says why one asked for wasn't taken, and
	// ScreenshotRegion is what it shows, nil for the whole screen.
	ScreenshotMissing string
	ScreenshotRegion  *Region
	// Files names the downloads a download watch fired for, at most
	// maxEventFiles: page text, cleaned and scrubbed, fenced where shown.
	Files []string
	// Snapshot is the page's elements as text with refs, fenced, for a
	// watch set with Snapshot; SnapshotMissing says why there is none,
	// and SnapshotSkippedBusy that it was skipped, as the read slots
	// were for agents' calls or the watch had just read one.
	Snapshot            string
	SnapshotMissing     string
	SnapshotSkippedBusy bool
	// Unread is how many events the session's end dropped unread (its
	// final event).
	Unread int
}

// event is a WatchEvent as it is queued. Its words are made as it is
// read, with the secrets as they are then.
type event struct {
	WatchEvent
	// cond is the agent's condition as queued, scrubbed whole and not yet
	// cut; before says what comes before it, and after what comes after.
	before, cond, after string
	// pending: its screenshot or snapshot is being taken, waits of them.
	// It and every event after it wait to be read until both are done,
	// so a token reads in order.
	pending bool
	waits   int
	// ring: its watch was set with webhook (ringLocked).
	ring bool
	shot []byte
	// files are the downloads' names, and snap the snapshot, each
	// scrubbed as it is queued and again as it is read.
	files []string
	snap  string
}

func (e *event) size() int {
	n := eventOverhead + len(e.before) + len(e.cond) + len(e.after) + len(e.shot) + len(e.snap)
	for _, f := range e.files {
		n += len(f)
	}
	return n
}

// read is e as its token reads it, scrubbed and cut.
func (e *event) read(sc *scrub.Scrubber) WatchEvent {
	out := e.WatchEvent
	out.HasScreenshot, out.ScreenshotBytes = e.shot != nil, len(e.shot)
	for _, f := range e.files {
		out.Files = append(out.Files, sc.String(f))
	}
	if e.snap != "" {
		out.Snapshot = sc.String(e.snap)
	}
	if e.cond != "" {
		out.What = e.before + strconv.Quote(cutRunes(strings.Join(strings.Fields(sc.String(e.cond)), " "), quotedRunes)) + e.after
	}
	return out
}

// watchQueue is what a token's watches on one session queued, guarded by
// Manager.mu. It belongs to that token alone: another can't read it, nor
// tell that it is there.
type watchQueue struct {
	agent string // the token's name
	// events are unread, oldest first. Cursors are the queue's own and
	// rise by one: they start at the time the queue was made, in
	// milliseconds, so a cursor from before a restart of BrowserPier is
	// older than every one after it, and reads what is there.
	events []*event
	base   uint64 // the first cursor is base+1
	last   uint64 // the last one given
	// received is the highest cursor the token has read past: it said it
	// had received everything up to it. What is missing between it and
	// the oldest event kept was dropped unread (droppedAfter).
	received uint64
	// polledAt is when the token last polled, setAt when it last set a
	// watch, and polls how many polls are under way. Only those whose
	// token has been looked up again (awake) end a hibernation.
	polledAt, setAt time.Time
	polls, awake    int
	// rang is the cursor of the last event that rang the doorbell: until
	// the token reads past it, no other does.
	rang uint64
	// changed is closed, and replaced, when there is something to read
	// or the queue is gone.
	changed chan struct{}
	// gone says why the queue is gone: ErrRevoked, or ErrNotRunning as
	// its session ended.
	gone error
}

// hibernating reports whether the token has stopped polling: its watches
// aren't looked at until it polls again, or sets another.
func (q *watchQueue) hibernating(now time.Time) bool {
	return q == nil || q.awake == 0 && now.Sub(q.polledAt) >= hibernateAfter && now.Sub(q.setAt) >= hibernateAfter
}

// droppedAfter is how many events a token that has received those up to
// after never can: they were dropped for maxEvents. It is worked out from
// the cursors, which rise by one, and changes only as more are dropped or
// the token reads past them, so a lost answer doesn't lose it.
func (q *watchQueue) droppedAfter(after uint64) int {
	oldest := q.last + 1
	if len(q.events) > 0 {
		oldest = q.events[0].Cursor
	}
	from := max(after, q.received, q.base)
	if oldest <= from+1 {
		return 0
	}
	return int(oldest - from - 1) //nolint:gosec // a count of events
}

func (q *watchQueue) wake() {
	close(q.changed)
	q.changed = make(chan struct{})
}

// keptEnd is a token's final event of a session that ended.
type keptEnd struct {
	profile string
	event   WatchEvent
	until   time.Time
	// received and last are its queue's as the session ended (watchQueue):
	// the events between them were dropped unless their reader says it
	// had them (read).
	received, last uint64
}

// read is the final event for a token that has received everything up to
// after, which is before it: what it counts as unread is only what came
// after that, though events it had were still kept here as the session
// ended.
func (k *keptEnd) read(after uint64) WatchEvent {
	e := k.event
	e.Unread = int(k.last - max(after, k.received)) //nolint:gosec // a count of events
	return e
}

// keptKey is whose kept end event it is.
type keptKey struct{ sessionID, tokenID string }

// queueLocked is a token's queue on l, made if it has none.
func (m *Manager) queueLocked(l *live, tokenID, agent string) *watchQueue {
	q := l.queues[tokenID]
	if q == nil {
		if l.queues == nil {
			l.queues = map[string]*watchQueue{}
		}
		base := uint64(max(m.now().UnixMilli(), 0)) //nolint:gosec // not negative
		q = &watchQueue{base: base, last: base, received: base, changed: make(chan struct{})}
		l.queues[tokenID] = q
	}
	q.agent = agent
	return q
}

// pruneQueueLocked drops a token's queue if nothing needs it: no watch,
// nothing unread, no poll under way.
func (m *Manager) pruneQueueLocked(l *live, tokenID string) {
	q := l.queues[tokenID]
	if q == nil || len(q.events) > 0 || q.polls > 0 || q.last > q.base ||
		slices.ContainsFunc(l.watches, func(w *watch) bool { return w.tokenID == tokenID }) {
		return
	}
	delete(l.queues, tokenID)
}

// checkWatchToken is checkToken for a watch call. One that finds its
// token gone drops all the token has here, as its revocation does
// (DisconnectToken), which may not have come yet: the UI deletes the
// token first, and the CLI only deletes it. A lookup that fails refuses
// the call alone. m.mu must not be held.
func (m *Manager) checkWatchToken(ctx context.Context, tokenID string) error {
	err := m.checkToken(ctx, tokenID)
	if errors.Is(err, ErrRevoked) {
		m.DisconnectToken(tokenID)
	}
	return err
}

// addBytesLocked counts n more bytes (or fewer) held for l's events.
func (m *Manager) addBytesLocked(l *live, n int) {
	l.watchBytes += n
	m.watchBytes += n
}

// queueEventLocked queues e in q, and bounds it. Its screenshot, if it
// has one, comes later (finishShotLocked).
func (m *Manager) queueEventLocked(l *live, q *watchQueue, e *event) {
	q.last++
	e.Cursor = q.last
	q.events = append(q.events, e)
	m.addBytesLocked(l, e.size())
	if n := len(q.events) - maxEvents; n > 0 {
		m.dropEventsLocked(l, q, n)
	}
	m.boundBytesLocked(l)
	q.wake()
}

// dropEventsLocked drops q's n oldest events.
func (m *Manager) dropEventsLocked(l *live, q *watchQueue, n int) {
	for _, e := range q.events[:n] {
		m.addBytesLocked(l, -e.size())
	}
	q.events = slices.Delete(q.events, 0, n)
}

// dropQueueLocked drops a token's queue and its watches on l, and wakes
// its polls, which answer why.
func (m *Manager) dropQueueLocked(l *live, tokenID string, why error) {
	for _, w := range slices.Clone(l.watches) {
		if w.tokenID == tokenID {
			m.dropWatchLocked(l, w)
		}
	}
	q := l.queues[tokenID]
	if q == nil {
		return
	}
	m.dropEventsLocked(l, q, len(q.events))
	q.gone = why
	q.wake()
	delete(l.queues, tokenID)
}

// evictLocked drops e's screenshot, keeping its words.
func (m *Manager) evictLocked(l *live, e *event) {
	m.addBytesLocked(l, -len(e.shot))
	e.shot, e.ScreenshotEvicted = nil, true
}

// waitDone ends one of e's waits, for its screenshot or its
// snapshot.
func (e *event) waitDone() {
	e.waits--
	e.pending = e.waits > 0
}

// finishSnapLocked ends e's wait for its snapshot: text, scrubbed by sc
// now as well as when it is read, or why there is none. It does nothing
// to an event no longer queued: read, dropped, revoked or ended, so
// nothing read outlives the session's secrets (endWatchesLocked).
func (m *Manager) finishSnapLocked(l *live, tokenID string, e *event, sc *scrub.Scrubber, text, missing string, busy bool) {
	q := l.queues[tokenID]
	if q == nil || !e.pending || !slices.Contains(q.events, e) {
		return
	}
	e.waitDone()
	switch {
	case text != "":
		e.snap = sc.String(text)
		m.addBytesLocked(l, len(e.snap))
		m.boundBytesLocked(l)
	case busy:
		e.SnapshotSkippedBusy = true
	default:
		e.SnapshotMissing = missing
	}
	if !e.pending {
		m.ringLocked(l, q)
	}
	q.wake()
}

// finishShotLocked ends e's wait for its screenshot: shot, or why there
// is none (missing). It does nothing to an event no longer queued: read,
// dropped, revoked or ended.
func (m *Manager) finishShotLocked(l *live, tokenID string, e *event, shot []byte, missing string) {
	q := l.queues[tokenID]
	if q == nil || !e.pending || !slices.Contains(q.events, e) {
		return
	}
	e.waitDone()
	if len(shot) > maxSessionBytes/2 {
		shot, missing = nil, noShotTooLarge
	}
	if shot != nil {
		e.shot = slices.Clip(shot)
		m.addBytesLocked(l, len(e.shot))
		// This watch's newest ones are kept.
		kept := 0
		for i := len(q.events) - 1; i >= 0; i-- {
			if o := q.events[i]; o.WatchID == e.WatchID && o.shot != nil {
				if kept++; kept > maxWatchShots {
					m.evictLocked(l, o)
				}
			}
		}
		m.boundBytesLocked(l)
	} else {
		e.ScreenshotMissing = missing
	}
	if !e.pending {
		m.ringLocked(l, q)
	}
	q.wake()
}

// boundBytesLocked evicts the oldest screenshots until l's events, and
// then every session's, are within their caps.
func (m *Manager) boundBytesLocked(l *live) {
	for l.watchBytes > maxSessionBytes && m.evictOldestLocked([]*live{l}) {
	}
	if m.watchBytes <= maxWatchBytes {
		return
	}
	all := make([]*live, 0, len(m.live))
	for _, o := range m.live {
		all = append(all, o)
	}
	for m.watchBytes > maxWatchBytes && m.evictOldestLocked(all) {
	}
}

// evictOldestLocked evicts the oldest screenshot of some sessions,
// reporting whether there was one.
func (m *Manager) evictOldestLocked(among []*live) bool {
	var in *live
	var oldest *event
	for _, l := range among {
		for _, q := range l.queues {
			for _, e := range q.events {
				if e.shot != nil {
					if oldest == nil || e.At.Before(oldest.At) {
						in, oldest = l, e
					}
					break // the queue's oldest
				}
			}
		}
	}
	if oldest == nil {
		return false
	}
	m.evictLocked(in, oldest)
	return true
}

// fireLocked has w fire: an event for its token, the activity log's
// entry, and its end if it fires once. The event is pending while its
// screenshot or snapshot, if it wants one, is taken.
func (m *Manager) fireLocked(l *live, w *watch, now time.Time, e *event) {
	q := l.queues[w.tokenID]
	if q == nil {
		return
	}
	w.fired++
	w.firedAt = now
	e.ring = w.spec.Webhook
	if w.spec.Screenshot {
		e.waits++
		e.ScreenshotRegion = w.spec.Region // never changed once set
	}
	if w.spec.Snapshot {
		e.waits++
	}
	e.pending = e.waits > 0
	sc := m.secrets.For(l.sess.ID)
	for i, f := range e.files {
		e.files[i] = sc.String(f)
	}
	m.queueForLocked(l, w, now, e)
	if !e.pending {
		m.ringLocked(l, q)
	}
	l.noteFiredLocked(now)
	if w.spec.Once {
		m.dropWatchLocked(l, w)
		l.noteLocked(now, KindTrigger, watchEndedOnce)
	}
}

// ringLocked rings the admin's webhook for the first of q's events a
// token can read that was queued by a watch set with webhook: once for
// the token's unread events, so not again until it has read past the one
// that rang. An event still waiting for its screenshot or snapshot can't
// be read yet, nor can those after it, so it rings only once they can.
func (m *Manager) ringLocked(l *live, q *watchQueue) {
	if m.doorbell == nil || q.rang > q.received {
		return
	}
	for _, e := range q.events {
		if e.pending {
			return
		}
		if e.ring {
			if m.doorbell.WatchFired(l.sess.Profile, e.WatchID, e.Cursor) {
				q.rang = e.Cursor
			}
			return
		}
	}
}

// queueForLocked queues e for w's token, as w's.
func (m *Manager) queueForLocked(l *live, w *watch, now time.Time, e *event) {
	if q := l.queues[w.tokenID]; q != nil {
		e.At, e.WatchID, e.Kind = now, w.id, w.spec.Kind
		m.queueEventLocked(l, q, e)
	}
}

// noteFiredLocked notes that a watch fired. Firings with nothing between
// them are one entry with a count, so a timer can't push what agents did
// out of the log.
func (l *live) noteFiredLocked(now time.Time) {
	if n := len(l.activity); n > 0 && l.firedRun > 0 && l.activity[n-1].Kind == KindTrigger && strings.HasPrefix(l.activity[n-1].What, watchFired) {
		l.firedRun++
		l.removeLocked(n - 1)
		l.noteLocked(now, KindTrigger, watchFired+" (×"+strconv.Itoa(l.firedRun)+")")
		return
	}
	l.firedRun = 1
	l.noteLocked(now, KindTrigger, watchFired)
}

// tellLocked tells l's session watches what happened.
func (m *Manager) tellLocked(l *live, what SessionEvent) {
	now := m.now()
	m.expireWatchesLocked(l, now)
	for _, w := range slices.Clone(l.watches) {
		if w.spec.Kind == WatchSession && w.admitted {
			m.fireLocked(l, w, now, &event{WatchEvent: WatchEvent{Event: what, What: what.words()}})
		}
	}
}

// TellHandoff tells a live session's watches that its handoff opened or
// ended. internal/handoff calls it once that is stored, and an ended
// one's browser handed back.
func (m *Manager) TellHandoff(sessionID string, what SessionEvent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l := m.findLocked(sessionID); l != nil && l.sess.State.Live() {
		m.tellLocked(l, what)
	}
}

// endWords is how a session ended, in fixed words: StopReason's, but for
// the agent's name one carries, which another token mustn't learn.
func endWords(why StopReason) string {
	if why.end == EndAgent {
		return "Stopped by an agent"
	}
	return why.String()
}

// endWatchesLocked ends l's watches and drops what they queued: each
// token with a queue is left only the session's final event, in fixed
// words with how many unread ones went, kept for keptEndFor, so a token
// that polls again learns why it ended. It holds no page text and no
// condition, so nothing in it needs scrubbing once the session's secrets
// are forgotten.
func (m *Manager) endWatchesLocked(l *live, s Session, why StopReason) {
	now := m.now()
	m.expireKeptEndsLocked(now)
	what := BrowserStopped
	if s.State == Failed {
		what = BrowserFailed
	}
	for tokenID, q := range l.queues {
		if m.keptEnds == nil {
			m.keptEnds = map[keptKey]*keptEnd{}
		}
		m.keptEnds[keptKey{s.ID, tokenID}] = &keptEnd{profile: s.Profile, until: now.Add(keptEndFor), received: q.received, last: q.last,
			event: WatchEvent{Cursor: q.last + 1, At: now, Kind: WatchSession, Event: what, What: endWords(why)}}
		m.dropQueueLocked(l, tokenID, ErrNotRunning)
	}
	for _, w := range slices.Clone(l.watches) { // none is left without a queue
		m.dropWatchLocked(l, w)
	}
}

func (m *Manager) expireKeptEndsLocked(now time.Time) {
	for k, e := range m.keptEnds {
		if !now.Before(e.until) {
			delete(m.keptEnds, k)
		}
	}
}

// forgetKeptEndsLocked drops the kept end events drop picks.
func (m *Manager) forgetKeptEndsLocked(drop func(k keptKey, e *keptEnd) bool) {
	for k, e := range m.keptEnds {
		if drop(k, e) {
			delete(m.keptEnds, k)
		}
	}
}

// WatchEvents is what a token reads: its events, and how it reads on.
type WatchEvents struct {
	Events []WatchEvent
	// Cursor is what to read after next time: the last event's, or the
	// one read after when there was none.
	Cursor uint64
	// Dropped is how many events after the cursor read after were dropped
	// unread, for there being too many: the same for each read after it,
	// until more are, so a lost answer doesn't lose it.
	Dropped int
	// Ended: the session is over. Its final event is among Events, unless
	// it was read already, or over keptEndFor ago.
	Ended bool
}

var (
	// ErrBadCursor: the token was never given this cursor.
	ErrBadCursor = errors.New("after: no such cursor here; use the cursor of your last answer, or 0")
	// ErrNoScreenshot: the event has no screenshot, or there is no event.
	ErrNoScreenshot = errors.New("no screenshot for this event")
	// ErrShotGone: the event had a screenshot, or may have had, and it
	// isn't kept any more.
	ErrShotGone = errors.New("the screenshot isn't kept any more: it was dropped to make room, its event was read past, or the session ended")
)

// WatchEvents returns a token's events on a session after a cursor, in
// order, waiting up to wait for the first. Reading after a cursor says
// what came up to it was received: that is dropped. Until then it is read
// again, so a lost answer loses nothing (at least once).
//
// The poll counts as use of the watches (hibernating ends), never of the
// browser. It is registered before its token is looked up again, as
// SetWatch's watch is, so a revocation either shows there or wakes it
// (ErrRevoked): no poll outlives its token. Only then does it wake the
// token's watches, if the session is still live. One that comes as its
// session ends, its final state set but its watches not ended yet, is told
// of the end if that comes within its wait. Otherwise the next is.
func (m *Manager) WatchEvents(ctx context.Context, sessionID, tokenID, agent string, after uint64, wait time.Duration) (WatchEvents, error) {
	select {
	case <-m.watchClosed:
		return WatchEvents{}, ErrClosed
	default:
	}
	m.mu.Lock()
	l := m.findLocked(sessionID)
	if l == nil {
		m.mu.Unlock()
		return m.endedEvents(ctx, sessionID, tokenID, after)
	}
	q := m.queueLocked(l, tokenID, agent)
	q.polls++
	m.mu.Unlock()
	admitted := false
	defer func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		q.polls--
		if admitted {
			q.awake--
			q.polledAt = m.now()
		}
		if l.queues[tokenID] == q {
			m.pruneQueueLocked(l, tokenID)
		}
	}()
	if err := m.checkWatchToken(ctx, tokenID); err != nil {
		return WatchEvents{}, err
	}
	m.mu.Lock()
	// Else its watches have ended, as the loop below says, or are about to.
	if q.gone == nil && l.sess.State.Live() {
		now := m.now()
		m.wakeWatchesLocked(l, tokenID, q, now)
		q.polledAt = now
		q.awake++
		admitted = true
	}
	m.mu.Unlock()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	for over := wait <= 0; ; {
		sc := m.lockScrubber(sessionID)
		if q.gone != nil {
			m.mu.Unlock()
			if errors.Is(q.gone, ErrRevoked) {
				return WatchEvents{}, ErrRevoked
			}
			return m.endedEvents(ctx, sessionID, tokenID, after)
		}
		if after > q.last {
			m.mu.Unlock()
			return WatchEvents{}, ErrBadCursor
		}
		out := m.readEventsLocked(l, q, after, sc)
		changed := q.changed
		m.mu.Unlock()
		// Dropped alone isn't waited for: there are always newer events,
		// which at most wait for a screenshot.
		if len(out.Events) > 0 || over {
			return out, nil
		}
		select {
		case <-changed:
		case <-timer.C:
			over = true
		case <-ctx.Done():
			return WatchEvents{}, ctx.Err()
		case <-m.watchClosed:
			return WatchEvents{}, ErrClosed
		case <-m.ctx.Done():
			return WatchEvents{}, ErrClosed
		}
	}
}

// readEventsLocked drops q's events up to after, which were received, and
// returns the next ones that are ready, in order.
func (m *Manager) readEventsLocked(l *live, q *watchQueue, after uint64, sc *scrub.Scrubber) WatchEvents {
	n := 0
	for n < len(q.events) && q.events[n].Cursor <= after {
		n++
	}
	out := WatchEvents{Cursor: after, Dropped: q.droppedAfter(after)}
	m.dropEventsLocked(l, q, n)
	q.received = max(q.received, after)
	for _, e := range q.events {
		if e.pending {
			break
		}
		out.Events = append(out.Events, e.read(sc))
		out.Cursor = e.Cursor
	}
	return out
}

// endedEvents is WatchEvents for a session that has ended: its final
// event, for the token it is kept for, until it has been read past.
func (m *Manager) endedEvents(ctx context.Context, sessionID, tokenID string, after uint64) (WatchEvents, error) {
	// No poll is registered here, so nothing outlives the token: it only
	// has to be there now.
	if err := m.checkWatchToken(ctx, tokenID); err != nil {
		return WatchEvents{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expireKeptEndsLocked(m.now())
	out := WatchEvents{Cursor: after, Ended: true}
	switch k := m.keptEnds[keptKey{sessionID, tokenID}]; {
	case k == nil:
	case after > k.event.Cursor:
		return WatchEvents{}, ErrBadCursor
	case after < k.event.Cursor:
		out.Events, out.Cursor = []WatchEvent{k.read(after)}, k.event.Cursor
	}
	return out, nil
}

// WatchScreenshot is the screenshot of one of a token's own unread
// events, as a PNG: ErrNoScreenshot if it has none, ErrShotGone if it
// isn't kept any more.
func (m *Manager) WatchScreenshot(ctx context.Context, sessionID, tokenID string, cursor uint64) ([]byte, error) {
	if err := m.checkWatchToken(ctx, tokenID); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.findLocked(sessionID)
	if l == nil || !l.sess.State.Live() {
		return nil, ErrShotGone // whoever asks, so it tells nothing
	}
	q := l.queues[tokenID]
	if q == nil || cursor <= q.base || cursor > q.last {
		return nil, ErrNoScreenshot
	}
	for _, e := range q.events {
		if e.Cursor != cursor {
			continue
		}
		switch {
		case e.shot != nil:
			return e.shot, nil // never changed once set
		case e.ScreenshotEvicted:
			return nil, ErrShotGone
		}
		return nil, ErrNoScreenshot
	}
	return nil, ErrShotGone // read past, or dropped
}
