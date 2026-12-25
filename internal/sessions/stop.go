package sessions

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Oni-giri/browser-pier/internal/fence"
	"github.com/Oni-giri/browser-pier/internal/scrub"
)

type stopAttempt struct {
	done chan struct{}
	err  error // set before done closes
}

// watch finishes the session when its container exits.
func (m *Manager) watch(l *live, cid string) {
	m.spawn(func() {
		code, err := m.rt.Wait(m.ctx, cid)
		if m.ctx.Err() != nil {
			return // closing: leave the browser running for the next Reconcile
		}
		m.finish(l, cid, code, err)
	})
}

// finish records how the session ended and removes its container.
func (m *Manager) finish(l *live, cid string, code int, waitErr error) {
	lastLog := m.cleanup(cid)
	// A browser that closed cleanly has written and let go of its
	// databases: read its icon now, while the session is still Stopping,
	// so nothing can start it again or export it meanwhile.
	m.mu.Lock()
	graceful := l.failure == "" && waitErr == nil && code == 0 && l.sess.State == Stopping
	profile := l.sess.Profile
	m.mu.Unlock()
	if graceful {
		m.refreshIcon(profile)
	}
	m.end(l, lastLog, func(s *Session) StopReason {
		switch {
		case l.failure != "":
			// Set while it was starting: it never got to Running.
			s.State, s.Error = Failed, l.failure
			return endStartFailed
		case waitErr != nil:
			s.State, s.Error = Failed, fmt.Sprintf("lost track of the browser container: %v", waitErr)
			return endLost
		case s.State == Stopping && code == 0:
			s.State = Stopped
			if l.stopWhy.end == "" {
				return endUnknown // a stop the BrowserPier before a restart began
			}
			return l.stopWhy
		case s.State == Stopping:
			s.State, s.Error = Failed, fmt.Sprintf("the browser didn't close cleanly (exit status %d), so recent logins may be lost", code)
			return endUnclean
		case s.State == Starting:
			s.State, s.Error = Failed, fmt.Sprintf("the browser exited unexpectedly (exit status %d)", code)
			return endStartFailed
		default:
			s.State, s.Error = Failed, fmt.Sprintf("the browser exited unexpectedly (exit status %d)", code)
			return endCrashed
		}
	})
}

// CrashReason is why the browser's entrypoint says it exited, from the
// container's last log line: Chromium's FATAL line, if there was one
// (PROJ-36), cleaned and capped. A compromised page could have written it,
// so it is never part of Session.Error: show it next to the error, and
// fence it for agents.
func CrashReason(lastLog string) string {
	why := entrypointError(lastLog)
	if why == "" {
		return ""
	}
	return capRunes(fence.Clean(why), 400)
}

// entrypointError is the err of the browser container's last log line,
// when the entrypoint ended on one: `level=ERROR msg=exiting err="..."`.
// It carries Chromium's FATAL line if there was one (PROJ-36).
func entrypointError(lastLog string) string {
	head := lastLog
	if strings.HasPrefix(head, "time=") {
		_, head, _ = strings.Cut(head, " ")
	}
	if !strings.HasPrefix(head, "level=ERROR ") {
		return ""
	}
	_, v, ok := strings.Cut(lastLog, " err=")
	if !ok {
		return ""
	}
	if !strings.HasPrefix(v, `"`) {
		v, _, _ = strings.Cut(v, " ")
		return v
	}
	q, err := strconv.QuotedPrefix(v)
	if err != nil {
		// Cut short by the log line cap: keep what there is.
		return strings.TrimSuffix(v[1:], "…")
	}
	v, err = strconv.Unquote(q)
	if err != nil {
		return ""
	}
	return v
}

func capRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// abort fails a session whose container never got going. With
// BrowserPier shutting down, which cancels whatever the start was
// waiting on, it is no failure to tell anyone of.
func (m *Manager) abort(l *live, cid, reason string) {
	lastLog := ""
	if cid != "" {
		lastLog = m.cleanup(cid)
	}
	closing := m.ctx.Err() != nil
	m.end(l, lastLog, func(s *Session) StopReason {
		if closing {
			// Ended with BrowserPier, not a failure: no webhook is told.
			s.State, s.Error = Failed, "BrowserPier was shutting down: "+reason
			return stopShutdown
		}
		s.State, s.Error = Failed, reason
		return endStartFailed
	})
}

// cleanup reads a stopped container's last log line and removes it.
func (m *Manager) cleanup(cid string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	lastLog, err := m.rt.LastLogLine(ctx, cid)
	if err != nil {
		m.log.Warn("reading the browser container's logs", "container", cid, "err", err)
	}
	if err := m.rt.Remove(ctx, cid); err != nil {
		m.log.Warn("removing the browser container", "container", cid, "err", err)
	}
	return lastLog
}

// end makes the session final and releases its profile, and makes sure no
// proxy credentials are left in its control folder. final sets the final
// state and says how the run ended, which ends its activity log before
// the log is kept (Runs). If the final state can't be saved after a few
// tries, the profile is released anyway: the next Start for it, or the
// next Reconcile, clears the stale row.
func (m *Manager) end(l *live, lastLog string, final func(*Session) StopReason) {
	// The container's words are kept and shown after the session, when
	// its secrets are gone: scrubbed now (PROJ-125), and its proxy's
	// parts hidden from them too (PROJ-205).
	sc := scrub.Union(m.lockScrubber(l.sess.ID), l.proxyHide)
	// A handoff was open (one still opening is refused): it is cancelled
	// once the session has ended.
	inHelp := !l.helpOpening && (l.sess.State == NeedsHelp || (l.sess.State == Stopping && l.stop != nil && l.stopPrev == NeedsHelp))
	why := final(&l.sess)
	l.sess.LastLog = scrubLogLine(sc, lastLog)
	l.sess.Error = sc.String(l.sess.Error)
	l.sess.UpdatedAt = m.now()
	m.regateLocked(l)
	m.recapGateLocked(l)
	debugDone := m.debugEndLocked(l.sess.ID)
	// No more calls on the control socket for this session: those under
	// way break off (and are waited for below), and HumanInput and a
	// hand-back admit no more, the session being final.
	l.opCancel()
	s := l.sess
	m.mu.Unlock()
	waitDebugDone(debugDone)
	if m.cap != nil {
		m.cap.WaitSession(s.ID)
	}
	m.removeProxyFile(s.Profile)
	for i, backoff := range []time.Duration{0, 200 * time.Millisecond, time.Second} {
		time.Sleep(backoff)
		err := updateSession(context.Background(), m.db, s)
		if err == nil {
			break
		}
		m.log.Error("saving the final session state", "session", s.ID, "state", s.State, "try", i+1, "err", err)
	}
	m.mu.Lock()
	// The profile's next browser listens on the same socket: nothing
	// admitted for this one may still be on its way there.
	m.waitSockOpsLocked(l)
	m.mu.Unlock()
	// The session's final secrets: one registered while the state was
	// saved is in them.
	sc = m.lockScrubber(s.ID)
	if m.live[s.Profile] == l {
		delete(m.live, s.Profile)
	}
	m.inputsDone.Broadcast() // a hand-back waiting on this session's input
	// Scrubbed with them before they are forgotten: after that, nothing
	// could hide them in the kept log (PROJ-158).
	m.keepRunLocked(l, s, why, inHelp, sc)
	// Nothing a watch queued outlives the session's secrets, but its
	// final event, which has nothing to scrub.
	m.endWatchesLocked(l, s, why)
	m.secrets.Forget(s.ID)
	l.calls = nil
	l.disconnectLocked()
	l.cancelAllLocked(ErrStopping) // the person's input broke off with opCtx, above
	hooks := slices.Clone(m.onEnd)
	if l.recTimer != nil {
		l.recTimer.Stop()
		l.recTimer = nil
	}
	failed := slices.Clone(m.onFailed)
	m.mu.Unlock()
	if m.rec != nil {
		m.rec.End(s.ID)
	}
	for _, f := range hooks {
		f(s.ID)
	}
	if s.State == Failed && why.Reason().Failed() {
		for _, f := range failed {
			f(s, why.Reason())
		}
	}
	if s.State == Failed {
		m.log.Warn("session failed", "session", s.ID, "profile", s.Profile, "err", s.Error, "last_log", s.LastLog)
	} else {
		m.log.Info("session stopped", "session", s.ID, "profile", s.Profile)
	}
	l.markReady()
	close(l.done)
}

// stopContainer asks Docker to stop a container without waiting for it; the
// watcher records the outcome.
func (m *Manager) stopContainer(cid string) {
	m.spawn(func() {
		ctx, cancel := context.WithTimeout(m.ctx, stopTimeout)
		defer cancel()
		if err := m.rt.Stop(ctx, cid); err != nil && m.ctx.Err() == nil {
			m.log.Warn("stopping the browser container", "container", cid, "err", err)
		}
	})
}

// Stop is StopFor with StopFromApp, the admin's reason.
func (m *Manager) Stop(ctx context.Context, id string) (Session, error) {
	return m.StopFor(ctx, id, StopFromApp)
}

// StopFor closes the session's browser gracefully and waits until its
// container is gone; why says who asked, in the run's log and its kept
// run (the first stop's reason, when several ask at once). Stopping a
// session that has already ended returns it. If Docker fails to stop
// the container, the session goes back to the state it was in and every
// caller gets the error.
func (m *Manager) StopFor(ctx context.Context, id string, why StopReason) (Session, error) {
	return m.stopIf(ctx, id, nil, why)
}

// errStillInUse: stopIf found the session no longer met its condition.
var errStillInUse = errors.New("the browser is in use again")

// stopIf is Stop, but only if cond (checked under the lock, in the same
// step that moves the session to Stopping) holds; otherwise it returns
// errStillInUse. It closes the race between picking an idle browser and
// an agent attaching to it.
func (m *Manager) stopIf(ctx context.Context, id string, cond func(*live) bool, why StopReason) (Session, error) {
	if m.ctx.Err() != nil {
		return Session{}, ErrClosed
	}
	l := m.find(id)
	if l == nil {
		return getSession(ctx, m.db, id)
	}
	if err := m.wait(ctx, l.ready); err != nil {
		return Session{}, err
	}
	m.mu.Lock()
	attempt := l.stop
	if attempt == nil && (l.sess.State == Running || l.sess.State == NeedsHelp) {
		if cond != nil && !cond(l) {
			snap := l.snapshotLocked(m.now())
			m.mu.Unlock()
			return snap, errStillInUse
		}
		l.stopPrev = l.sess.State
		l.sess.State = Stopping
		l.stops++
		l.sess.UpdatedAt = m.now()
		m.regateLocked(l)
		m.recapGateLocked(l)
		m.tellLocked(l, BrowserStopping)
		if err := updateSession(context.Background(), m.db, l.sess); err != nil {
			// Stopping anyway beats refusing; the final state is saved with retries.
			m.log.Error("saving session state", "session", id, "err", err)
		}
		attempt = &stopAttempt{done: make(chan struct{})}
		l.stop = attempt
		l.stopWhy = why
		// Page calls under way stop first (an act lets go of what it
		// pressed), then the browser closes.
		l.cancelAllLocked(ErrStopping)
		debugDone := m.debugEndLocked(id)
		// The person's input under way breaks off too (a long Type,
		// PROJ-195), and new input is refused while stopping; should the
		// stop fail, runStop gives their takeover a new context.
		if l.human && !l.releasing {
			l.takeCancel()
		}
		for len(l.leases) > 0 || len(l.probes) > 0 {
			m.inputsDone.Wait()
		}
		m.waitDebugTeardownLocked(debugDone)
		// The wait let go of the lock: the browser may have exited and
		// the session ended meanwhile, with nothing left to stop.
		if m.findLocked(id) != l || l.sess.State != Stopping {
			close(attempt.done)
			m.mu.Unlock()
			return m.waitStopped(ctx, l)
		}
		cid := l.sess.ContainerID
		if !m.spawn(func() { m.runStop(l, attempt, cid) }) {
			m.mu.Unlock()
			return Session{}, ErrClosed
		}
	}
	m.mu.Unlock()
	if attempt != nil {
		if err := m.wait(ctx, attempt.done); err != nil {
			return m.snapshot(l), err
		}
		if attempt.err != nil {
			return m.snapshot(l), fmt.Errorf("stopping the browser: %w", attempt.err)
		}
	}
	if err := m.wait(ctx, l.done); err != nil {
		return m.snapshot(l), err
	}
	return m.snapshot(l), nil
}

// waitStopped waits for a session to end and returns it.
func (m *Manager) waitStopped(ctx context.Context, l *live) (Session, error) {
	if err := m.wait(ctx, l.done); err != nil {
		return m.snapshot(l), err
	}
	return m.snapshot(l), nil
}

// runStop asks Docker to stop the container. On failure it puts the
// session back as it was, so a later Stop can try again. An error that
// comes back after the container has exited and the session has ended is
// no failure: the session's final state says how the browser stopped
// (PROJ-64).
func (m *Manager) runStop(l *live, attempt *stopAttempt, cid string) {
	ctx, cancel := context.WithTimeout(m.ctx, stopTimeout)
	defer cancel()
	err := m.rt.Stop(ctx, cid)
	if err != nil && m.ctx.Err() == nil {
		select {
		case <-l.done:
			m.log.Warn("the browser container stopped, but Docker reported an error stopping it; check the host's container runtime",
				"container", cid, "err", err)
			err = nil
		default:
			m.log.Warn("stopping the browser container", "container", cid, "err", err)
			m.mu.Lock()
			if l.sess.State == Stopping && l.clipboardLeft {
				// A person's control ended during the stop, with no
				// clipboard emptied: empty it now, while the session is
				// still Stopping and agents are kept out, before the
				// gate or any agent can have the browser (PROJ-194,
				// PROJ-23).
				l.clipboardLeft = false
				id, profile, gen := l.sess.ID, l.sess.Profile, l.clipboardLeftGen
				m.unlockedOpLocked(l, func(ctx context.Context) {
					// As ReleaseControl does: a copy pressed just before
					// the stop lands first, and is emptied too.
					if settle(ctx) {
						m.emptyClipboard(ctx, id, profile, gen)
					}
				})
			}
			if l.sess.State == Stopping && l.human && !l.releasing {
				// The stop broke off the person's input; their control
				// goes on, with a context of its own again.
				l.takeCtx, l.takeCancel = context.WithCancel(l.opCtx)
			}
			if l.sess.State == Stopping {
				l.sess.State = l.stopPrev
				l.sess.UpdatedAt = m.now()
				m.regateLocked(l)
				m.recapGateLocked(l)
				// Session watches were told it was stopping. Help still
				// opening is refused, and tells them it is running again
				// (setNeedsHelpLocked).
				switch {
				case l.sess.State != NeedsHelp:
					m.tellLocked(l, BrowserRunning)
				case !l.helpOpening:
					m.tellLocked(l, BrowserNeedsHelp)
				}
				if err := updateSession(context.Background(), m.db, l.sess); err != nil {
					m.log.Error("saving session state", "session", l.sess.ID, "err", err)
				}
			}
			l.stop = nil
			l.stopWhy = StopReason{}
			m.mu.Unlock()
		}
	}
	attempt.err = err
	close(attempt.done)
}
