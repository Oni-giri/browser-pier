package sessions

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/Oni-giri/browser-pier/internal/docker"
	"github.com/Oni-giri/browser-pier/internal/profiles"
)

// reconcileStop is a picked-up running/needs-help session that Reconcile must
// stop before returning (outdated spec, lost filled secrets, or unfenced).
type reconcileStop struct {
	id, why string
	level   slog.Level
	reason  StopReason
}

// reconcileStarting is a persisted Starting session with an outdated container.
type reconcileStarting struct {
	l   *live
	cid string
}

// reconcilePickedUp is a picked-up Running or NeedsHelp session whose takeover
// fence and clipboard must be cleared before agents use it again.
type reconcilePickedUp struct {
	l           *live
	id, profile string
	gen         uint64
	ctx         context.Context
}

// reconcilePlan holds the follow-up work collected while matching persisted
// live sessions against Docker containers.
type reconcilePlan struct {
	outdatedStopping []string
	outdated         []reconcileStop
	outdatedStarting []reconcileStarting
	running          []reconcilePickedUp
}

// Reconcile matches the database against the containers Docker has, once,
// before the manager is used. Browsers that kept running while the
// orchestrator was down are picked up where they were, unless an older
// BrowserPier started them (docker.Spec) or BrowserPier had typed a secret
// into their page (Session.HadFills: the values were in memory only, so
// answers would no longer hide them), in which case they are stopped the
// usual way, logins kept; sessions whose container is gone are failed;
// containers with no live session are stopped.
func (m *Manager) Reconcile(ctx context.Context) error {
	if err := m.reconcileStorage(ctx); err != nil {
		return err
	}
	containers, err := m.rt.List(ctx)
	if err != nil {
		return err
	}
	rows, err := liveSessions(ctx, m.db)
	if err != nil {
		return err
	}
	byID := make(map[string]docker.Container, len(containers))
	for _, c := range containers {
		byID[c.ID] = c
	}

	plan := m.reconcilePersisted(ctx, rows, byID)
	unfenced := m.fencePickedUp(plan.running)
	plan.outdated = append(plan.outdated, unfenced...)
	if err := m.stopReconcileTargets(plan); err != nil {
		return err
	}
	m.stopStrayContainers(byID)
	m.cleanupInterruptedImports(ctx)
	return nil
}

// reconcileStorage cleans up on-disk leftovers and reconciles recording and
// capture folders against existing profiles.
func (m *Manager) reconcileStorage(ctx context.Context) error {
	m.removeTombstones()
	m.removeLocalStorageCopies()
	if m.recStore != nil || m.capStore != nil {
		// Recordings and captures of profiles that are gone go, with
		// half-written segments and those past retention.
		ps, err := m.profiles.List(ctx)
		if err != nil {
			return err
		}
		names := make([]string, len(ps))
		liveProfiles := make(map[string]bool, len(ps))
		for i, p := range ps {
			names[i] = p.Name
			liveProfiles[p.Name] = true
		}
		if m.recStore != nil {
			if err := m.recStore.Reconcile(names); err != nil {
				m.log.Warn("checking the recordings folder", "err", err)
			}
		}
		if m.capStore != nil {
			if err := m.capStore.Reconcile(liveProfiles); err != nil {
				m.log.Warn("checking the captures folder", "err", err)
			}
		}
	}
	m.removeProxyTestDir()
	return nil
}

// reconcilePersisted matches each persisted live session row against byID,
// removing matched containers from byID, adopting live browsers under m.mu,
// failing missing/unstarted ones, and returning follow-up fencing and stop work.
func (m *Manager) reconcilePersisted(ctx context.Context, rows []Session, byID map[string]docker.Container) reconcilePlan {
	// Browsers an older BrowserPier started (docker.Spec) are stopped
	// before anything attaches to them: running ones by session, starting
	// and already stopping ones by container.
	// Browsers picked up running: a person may have had control as the
	// orchestrator went, with text on the clipboard.
	var plan reconcilePlan
	m.mu.Lock()
	for _, s := range rows {
		c, ok := byID[s.ContainerID]
		if ok {
			delete(byID, c.ID)
		}
		l := newLive(m.ctx, s)
		// Takeovers go on from the highest one handed out, saved before
		// it was (PROJ-196): the browser may have seen any of them.
		l.generation = s.takeoverGen
		l.diagnosticsSince = m.now()
		if s.State == NeedsHelp {
			m.reconcileHelpEpochLocked(ctx, l)
		}
		if p, err := m.profiles.Get(ctx, s.Profile); err == nil {
			// Recorded again by the same rules: a Needs help session
			// isn't, and a running one only from the agent's next action.
			l.record = p.Record
			l.allowCapture = p.AllowSoundCapture
			// Its last log line and error hide its proxy, as a start
			// of this BrowserPier's would (PROJ-205): an older image's
			// can quote it.
			l.proxyHide = proxyHideFor(p)
		}
		// The run's log was in the BrowserPier before (PROJ-158).
		l.noteLocked(m.now(), KindSession, restartedNote)
		switch {
		case !ok:
			m.mu.Unlock()
			m.end(l, "", func(s *Session) StopReason {
				s.State, s.Error = Failed, "the browser container was gone when BrowserPier restarted"
				return endLost
			})
			m.mu.Lock()
			continue
		case c.State == "created":
			m.mu.Unlock()
			m.abort(l, c.ID, "BrowserPier restarted before the browser started")
			m.mu.Lock()
			continue
		case m.rt.Outdated(c.Spec) && s.State == Starting:
			plan.outdatedStarting = append(plan.outdatedStarting, reconcileStarting{l, c.ID})
			continue
		case m.rt.Outdated(c.Spec) && (s.State == Running || s.State == NeedsHelp):
			plan.outdated = append(plan.outdated, reconcileStop{s.ID, "an older BrowserPier started", slog.LevelInfo, stopOutdated})
		case s.HadFills && (s.State == Running || s.State == NeedsHelp):
			plan.outdated = append(plan.outdated, reconcileStop{s.ID, "had secrets typed into it, which went with the restart", slog.LevelWarn, stopSecrets})
		case s.State == Running || s.State == NeedsHelp:
			// Admitted for this browser alone (sockOpLocked): if it
			// ended meanwhile, the call can't reach the next one.
			if opCtx, ok := m.sockOpLocked(l); ok {
				plan.running = append(plan.running, reconcilePickedUp{l, s.ID, s.Profile, l.generation, opCtx})
			}
		}
		l.lastActivity = m.now() // idle time restarts with the orchestrator
		m.live[s.Profile] = l
		m.log.Info("picked up a running browser", "session", s.ID, "profile", s.Profile, "state", s.State)
		m.watch(l, c.ID)
		switch s.State {
		case Starting:
			cid := c.ID
			m.spawn(func() { m.awaitReady(l, cid) })
		case Stopping:
			l.markReady()
			if m.rt.Outdated(c.Spec) {
				// Waited for below; the watcher ends the session.
				plan.outdatedStopping = append(plan.outdatedStopping, c.ID)
			} else {
				m.stopContainer(c.ID)
			}
		default:
			l.markReady()
		}
	}
	m.mu.Unlock()
	return plan
}

// reconcileHelpEpochLocked backfills helpEpoch for NeedsHelp sessions predating
// saved help epochs and syncs the pending handoff row to that epoch.
func (m *Manager) reconcileHelpEpochLocked(ctx context.Context, l *live) {
	if l.sess.helpEpoch == 0 {
		// Waiting for help since before help epochs were saved:
		// one of its own, never 0 (HelpEpoch), saved.
		l.sess.helpEpoch = 1
		if err := updateSession(ctx, m.db, l.sess); err != nil {
			m.log.Error("saving session state", "session", l.sess.ID, "err", err)
		}
	}
	// The open handoff names this help, so its end ends it.
	if _, err := m.db.ExecContext(ctx, `UPDATE handoffs SET help_epoch = ? WHERE session_id = ? AND status = 'pending'`, l.sess.helpEpoch, l.sess.ID); err != nil {
		m.log.Error("saving the open handoff's help epoch", "session", l.sess.ID, "err", err)
	}
}

// fencePickedUp fences prior takeovers, empties clipboards, and resolves ended
// handoffs for picked-up running browsers concurrently, returning any that
// failed to fence and must be stopped.
func (m *Manager) fencePickedUp(running []reconcilePickedUp) []reconcileStop {
	// A person's control ended with the restart: whatever key or button
	// they held is let go, and their clipboard emptied, before agents use
	// the browser again, as at any hand-back (PROJ-194). Recording
	// (PROJ-23) waits for an agent's next action, which can't come before
	// Reconcile has returned.
	var emptied sync.WaitGroup
	var unfencedMu sync.Mutex
	var unfenced []reconcileStop
	for _, p := range running {
		emptied.Go(func() {
			if stop, mustStop := m.fencePickedUpOne(p); mustStop {
				unfencedMu.Lock()
				unfenced = append(unfenced, stop)
				unfencedMu.Unlock()
			}
		})
	}
	emptied.Wait()
	return unfenced
}

func (m *Manager) fencePickedUpOne(p reconcilePickedUp) (reconcileStop, bool) {
	defer func() {
		m.mu.Lock()
		m.sockOpDoneLocked(p.l)
		m.mu.Unlock()
	}()
	// Every takeover the BrowserPier before this one handed out is
	// fenced, up to the highest it saved (before handing it out),
	// whatever it left under way in the browser, still in its
	// control socket or queued in xdotool; held keys are let go.
	// This BrowserPier numbers its takeovers above it. A browser
	// that doesn't fence it within reconcileFenceWait is stopped
	// below rather than handed to agents unfenced.
	fctx, cancel := context.WithTimeout(p.ctx, reconcileFenceWait)
	_, ok := m.fenceTakeover(fctx, p.id, p.profile, p.gen)
	cancel()
	if !ok {
		return reconcileStop{p.id, "didn't answer as BrowserPier restarted, so what a person's control may have left under way in it couldn't be fenced", slog.LevelWarn, stopUnfenced}, true
	}
	// As ReleaseControl does: a copy pressed just before the
	// restart lands first, and is emptied too.
	if settle(p.ctx) {
		m.emptyClipboard(p.ctx, p.id, p.profile, p.gen)
	}
	// A browser left waiting for help whose handoff has ended (the
	// restart came between the two) is the agents' again, now
	// that it is fenced.
	m.mu.Lock()
	defer m.mu.Unlock()
	// A person's takeover the restart ended (one was ever taken:
	// it is fenced above) or help that ended: a file chooser open
	// passes back to the agent with its whole time limit, as at
	// any hand-back (PROJ-181).
	restart := p.gen > 0
	if p.l.sess.State == NeedsHelp {
		if open, err := pendingHandoff(context.Background(), m.db, p.id); err == nil && !open {
			p.l.sess.State = Running
			p.l.sess.UpdatedAt = m.now()
			if err := updateSession(context.Background(), m.db, p.l.sess); err != nil {
				m.log.Error("saving session state", "session", p.id, "err", err)
			}
			m.log.Info("a browser left waiting for a handoff that had ended is the agents' again", "session", p.id)
			restart = true
		}
	}
	if restart {
		m.restartChoosersLocked(p.l)
	}
	return reconcileStop{}, false
}

// stopReconcileTargets synchronously stops outdated, secret-holding, and
// unfenced browsers before Reconcile returns, aggregating any stop errors.
func (m *Manager) stopReconcileTargets(plan reconcilePlan) error {
	// They lack what BrowserPier has added since, such as the egress
	// filter, so they don't run on under this one. If one won't stop,
	// BrowserPier doesn't start either; the next start tries again.
	errs := make([]error, len(plan.outdated)+len(plan.outdatedStarting)+len(plan.outdatedStopping))
	var old sync.WaitGroup
	// A browser with secrets typed into it is stopped for the same reason:
	// its answers can no longer hide them (PROJ-125).
	for i, o := range plan.outdated {
		m.log.Log(m.ctx, o.level, "stopping a browser that "+o.why+"; its logins are kept", "session", o.id)
		old.Go(func() {
			ctx, cancel := context.WithTimeout(m.ctx, stopTimeout+30*time.Second)
			defer cancel()
			if _, err := m.StopFor(ctx, o.id, o.reason); err != nil {
				errs[i] = fmt.Errorf("stopping session %s, which %s: %w", o.id, o.why, err)
			}
		})
	}
	for i, o := range plan.outdatedStarting {
		m.log.Info("stopping a browser an older BrowserPier was starting", "session", o.l.sess.ID)
		old.Go(func() {
			ctx, cancel := context.WithTimeout(m.ctx, stopTimeout+30*time.Second)
			defer cancel()
			// Stopped first: removing a running container fails.
			if err := m.rt.Stop(ctx, o.cid); err != nil {
				errs[len(plan.outdated)+i] = fmt.Errorf("stopping container %s, which an older BrowserPier started: %w", o.cid, err)
				return
			}
			m.abort(o.l, o.cid, "BrowserPier was updated before the browser started")
		})
	}
	for i, cid := range plan.outdatedStopping {
		old.Go(func() {
			ctx, cancel := context.WithTimeout(m.ctx, stopTimeout+30*time.Second)
			defer cancel()
			if err := m.rt.Stop(ctx, cid); err != nil {
				errs[len(plan.outdated)+len(plan.outdatedStarting)+i] = fmt.Errorf("stopping container %s, which an older BrowserPier started: %w", cid, err)
			}
		})
	}
	old.Wait()
	return errors.Join(errs...)
}

// stopStrayContainers stops and removes containers with no matching live
// session before Reconcile returns so their names are free for future starts.
func (m *Manager) stopStrayContainers(byID map[string]docker.Container) {
	// Strays are stopped before Reconcile returns, so their names are free
	// by the time the first Start comes in. A failure is logged, not fatal:
	// it only blocks the one profile whose name the stray holds.
	var strays sync.WaitGroup
	for _, c := range byID {
		m.log.Warn("stopping a browser container with no session", "container", c.Name)
		strays.Add(1)
		go func(c docker.Container) {
			defer strays.Done()
			ctx, cancel := context.WithTimeout(m.ctx, stopTimeout+30*time.Second)
			defer cancel()
			if c.State == "running" {
				if err := m.rt.Stop(ctx, c.ID); err != nil {
					m.log.Warn("stopping an orphaned browser container", "container", c.Name, "err", err)
					return
				}
			}
			if err := m.rt.Remove(ctx, c.ID); err != nil {
				m.log.Warn("removing an orphaned browser container", "container", c.Name, "err", err)
			}
		}(c)
	}
	strays.Wait()
}

// cleanupInterruptedImports removes profiles whose initial cookie import was
// interrupted by a restart and marks interrupted imports into existing profiles.
func (m *Manager) cleanupInterruptedImports(ctx context.Context) {
	// Clean up any offline cookie imports interrupted by a restart (#127).
	// Their containers had no sessions row, so the stray sweep above has
	// already stopped and removed them.
	ps, err := m.profiles.List(ctx)
	if err != nil {
		m.log.Warn("checking interrupted imports", "err", err)
		return
	}
	for _, p := range ps {
		switch p.ImportState {
		case profiles.ImportNew:
			m.log.Warn("removing a profile whose cookie import was interrupted by a restart", "profile", p.Name)
			if err := m.DeleteProfile(ctx, p.Name); err != nil {
				m.log.Warn("removing interrupted import profile", "profile", p.Name, "err", err)
			}
		case profiles.ImportExisting:
			m.log.Warn("marking a profile whose cookie import was interrupted by a restart", "profile", p.Name)
			if err := m.profiles.SetImportState(ctx, p.Name, profiles.ImportInterrupted); err != nil {
				m.log.Warn("marking interrupted import profile", "profile", p.Name, "err", err)
			}
		}
	}
}

// reconcileFenceWait bounds Reconcile's fencing of each browser it picks
// up (fenceTakeover). Tests shorten it.
var reconcileFenceWait = 10 * time.Second
