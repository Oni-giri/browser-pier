package sessions

import (
	"context"
	"errors"
	"time"
)

// ErrHelpOpen: the browser already waits for help (another handoff).
var ErrHelpOpen = errors.New("the browser already waits for help")

// OpenHelp moves a running session to Needs help for a handoff, and
// returns which time it went there (its help epoch), which the handoff
// keeps to end only its own help (EndHandoff). A session that already
// waits for help refuses, with ErrHelpOpen: two handoffs never share one.
// A session a person already drives refuses with ErrHumanDriving.
func (m *Manager) OpenHelp(id string) (epoch uint64, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.findLocked(id)
	switch {
	case l == nil:
		return 0, ErrNotRunning
	case l.sess.State == NeedsHelp:
		return 0, ErrHelpOpen
	case l.sess.State != Running:
		return 0, ErrNotRunning
	case l.human:
		return 0, ErrHumanDriving
	}
	if _, err := m.setNeedsHelpLocked(l, true); err != nil {
		return 0, err
	}
	// It may have waited without the lock, but checked after that the
	// epoch is still its own.
	return l.sess.helpEpoch, nil
}

// SetNeedsHelp moves a running session to Needs help and back. A handoff
// opens with OpenHelp and ends with EndHandoff, which also ends its
// person's control.
func (m *Manager) SetNeedsHelp(id string, needsHelp bool) (Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.findLocked(id)
	if l == nil {
		return Session{}, ErrNotRunning
	}
	return m.setNeedsHelpLocked(l, needsHelp)
}

// EndHandoff ends the handoff that opened Needs help as epoch (OpenHelp),
// in one step under m.mu: the browser stops waiting for that help, and
// the control of whoever has it then, the person helping, begins to end.
// It doesn't wait for that itself: done is closed once agents have the
// browser (nil if no one had control), and the handoff waits for it
// before it tells anyone the handoff has ended, so that is only ever said
// once true (internal/handoff). Whoever takes control after it is someone
// else, whose control this never ends; nor does an end for another
// handoff's epoch, which changes nothing and returns ErrHandoffEnded
// (PROJ-196).
//
// The browser stops waiting for help even if that can't be saved (it is
// logged, and a restart finds no open handoff and puts it back Running):
// a handoff that has ended never leaves its agent paused.
func (m *Manager) EndHandoff(id string, epoch uint64) (done <-chan struct{}, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.findLocked(id)
	if l == nil {
		return nil, ErrNotRunning
	}
	if epoch == 0 || l.sess.helpEpoch != epoch {
		return nil, ErrHandoffEnded
	}
	switch {
	case l.sess.State == NeedsHelp:
		l.sess.State = Running
		l.sess.UpdatedAt = m.now()
		if err := updateSession(context.Background(), m.db, l.sess); err != nil {
			m.log.Error("saving session state", "session", id, "err", err)
		}
		m.personTookLocked(l)
		// A file chooser open passes back to the agent with its whole
		// time limit (PROJ-181), unless a person keeps direct control.
		if !l.human || l.humanHelpEpoch == epoch {
			m.restartChoosersLocked(l)
		}
	case l.sess.State == Stopping && l.stop != nil && l.stopPrev == NeedsHelp:
		// Should the stop fail, it is put back Running.
		l.stopPrev = Running
	default:
		return nil, ErrHandoffEnded
	}
	l.lastActivity = m.now() // idle time starts at hand-back
	l.diagnosticsSince = l.lastActivity
	if l.hadHelpEpoch == epoch {
		// A person had the browser for this handoff, still or before
		// they handed it back: they have seen where it is, so fills may
		// go on (LockFills).
		l.fillsLocked = false
	}
	if l.human && l.humanHelpEpoch == epoch {
		done = m.beginReleaseLocked(l, id)
	}
	return done, nil
}

// setNeedsHelpLocked is SetNeedsHelp, with m.mu held.
func (m *Manager) setNeedsHelpLocked(l *live, needsHelp bool) (Session, error) {
	from, to := Running, NeedsHelp
	if !needsHelp {
		from, to = NeedsHelp, Running
	}
	switch l.sess.State {
	case to:
	case Stopping:
		if needsHelp || l.stop == nil || l.stopPrev != from {
			return l.sess, ErrNotRunning
		}
		// A handoff ending while the browser stops: should the stop
		// fail, it is put back Running, not waiting for help that is
		// over (and with no one left to hand back).
		l.stopPrev = to
		l.lastActivity = m.now() // idle time starts at hand-back
		l.diagnosticsSince = l.lastActivity
	case from:
		before := l.sess
		l.sess.State = to
		if to == NeedsHelp {
			l.sess.helpEpoch++ // saved with the state
		}
		l.sess.UpdatedAt = m.now()
		if err := updateSession(context.Background(), m.db, l.sess); err != nil {
			l.sess = before
			return before, err
		}
		// Recording stops before anything else, and before the handoff
		// can open: the person's input mustn't be kept.
		m.personTookLocked(l)
		if to == NeedsHelp {
			l.wantControl, l.wantControlSeen = time.Time{}, time.Time{}
			// The agent is paused while a person has the browser: its
			// connections close, and new ones are refused until hand-back.
			l.disconnectLocked()
			l.generation++
			// Page calls and agent input under way are cancelled (a long
			// human-paced type breaks off at once); they finish before
			// the person gets the browser. New ones are refused from now
			// on.
			l.cancelAllLocked(ErrHandedOver)
			debugDone := m.debugTakeoverLocked(l.sess.ID, "handoff")
			stops := l.stops
			epoch := l.sess.helpEpoch
			l.helpOpening = true
			m.waitLeasesLocked(l)
			m.waitDebugTeardownLocked(debugDone)
			l.helpOpening = false
			// The wait let go of the lock, so everything is checked again.
			if m.findLocked(l.sess.ID) != l || l.sess.State != NeedsHelp || l.sess.helpEpoch != epoch || l.stops != stops {
				// The session ended, or is ending, its final state set but
				// not yet out of the map (end), which is left as it is. Or
				// a stop began meanwhile (even one that failed and put the
				// browser back before this woke), or this help was ended:
				// refuse so no handoff opens on a stopping browser (#270).
				if m.findLocked(l.sess.ID) == l && l.sess.helpEpoch == epoch {
					switch {
					case l.sess.State == NeedsHelp:
						l.sess.State = Running
						l.sess.UpdatedAt = m.now()
						l.lastActivity = l.sess.UpdatedAt
						if err := updateSession(context.Background(), m.db, l.sess); err != nil {
							m.log.Error("saving session state", "session", l.sess.ID, "err", err)
						}
						m.regateLocked(l)
						m.recapGateLocked(l)
						// The stop failed, and left this to say so (runStop).
						m.tellLocked(l, BrowserRunning)
					case l.sess.State == Stopping && l.stop != nil && l.stopPrev == NeedsHelp:
						l.stopPrev = Running // runStop says so, if it fails
					}
				}
				return l.sess, ErrNotRunning
			}
		}
		if to == Running {
			l.lastActivity = m.now() // idle time starts at hand-back
			l.diagnosticsSince = l.lastActivity
		}
		// A file chooser open at either end passes to the person, or back
		// to the agent, with its whole time limit (PROJ-181).
		m.restartChoosersLocked(l)
	default:
		return l.sess, ErrNotRunning
	}
	return l.sess, nil
}
