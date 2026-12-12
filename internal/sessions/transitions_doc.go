/*
Session Lifecycle, Orthogonal Control Flags, Locks, and Side Effects

# 1. Lifecycle State Enum vs. Orthogonal Control State

A session's coarse lifecycle is represented by State (sessions.go):

  - Starting   ("starting")   Live() == true   Container is being prepared, created, started, or polled on /healthz.
  - Running    ("running")    Live() == true   Browser is ready; agents may act unless blocked by orthogonal control flags.
  - NeedsHelp  ("needs_help") Live() == true   A handoff is open; agents are paused until EndHandoff or SetNeedsHelp(false).
  - Stopping   ("stopping")   Live() == true   Graceful stop is in flight; reverts to stopPrev if runtime Stop fails.
  - Stopped    ("stopped")    Live() == false  Terminal: container exited with status 0 during a graceful stop.
  - Failed     ("failed")     Live() == false  Terminal: start failure, ready timeout, crash, unclean stop, or lost container.

At most one *live session exists per profile in Manager.live[profile].

Many control, fencing, hold, recording, and capture invariants are orthogonal to
State and live in separate fields on live (guarded by Manager.mu unless noted):

Persisted in SQLite (survive orchestrator restart; restored by Reconcile):
  - sess.State, sess.ContainerID, sess.LastLog, sess.Error, sess.BlockAds,
    sess.UpdatedAt, sess.helpEpoch: written by updateSession.
  - sess.takeoverGen: monotonically advanced via saveTakeoverGen (SQL max)
    BEFORE handing out a takeover turn so Reconcile always fences at least
    the highest takeover the browser may have seen.
  - sess.HadFills: set once via markHadFills under m.markMu on the first
    RegisterSecret; never cleared by updateSession.

In-memory human control & takeover fencing (control.go, manager.go):
  - human, holder: a person holds control (or hand-back is still finishing).
    holder is AdminHolder ("admin") or HandoffHolder(id).
  - generation: monotonically increasing counter (initialized from
    sess.takeoverGen in Reconcile; never decremented). Incremented on
    TakeControlTurn (persisted first) and on Running -> NeedsHelp.
    Exposed on Lease.Generation and Probe.Generation; checked by AgentInputAt
    (ErrPersonHadIt).
  - humanGen: the generation assigned to the active takeover turn; checked by
    HumanInputTurn, HoldsTurn, ReleaseTurn, and untakeLocked so stale live
    views cannot act in or release a later turn.
  - humanHelpEpoch: helpEpoch under which the current takeover began when taken
    during NeedsHelp, or 0 for direct takeover during Running. EndHandoff only
    releases control when humanHelpEpoch == epoch.
  - hadHelpEpoch: last helpEpoch during which a person held control (kept after
    hand-back); EndHandoff clears fillsLocked when hadHelpEpoch == epoch.
  - releasing, released, releaseStarted: hand-back is in flight
    (beginReleaseLocked -> runRelease -> endReleaseLocked). While releasing is
    true, human stays true (keeping agents and new takeovers out), human input
    and HoldsTurn/ControlledBy return refused/false, and idleLocked counts idle
    time from releaseStarted so a stuck hand-back can still be stopped.
  - humanInputs: count of admitted HumanInput / HumanInputTurn operations;
    awaited in runRelease (bounded by inputWait once fenced) and end.
  - clipboardLeft, clipboardLeftGen: set when runRelease finished while
    State == Stopping (deferring clipboard clear); if runStop fails, runStop
    empties the clipboard for clipboardLeftGen while still Stopping before
    restoring stopPrev.
  - takeCtx, takeCancel: child of opCtx for the active takeover's inputs;
    cancelled immediately by beginReleaseLocked, untakeLocked, or stopIf
    (recreated by runStop if a stop fails while human && !releasing).
  - wantControl, wantControlSeen: starvation-prevention claim timestamps
    (takeOverYield, takeOverClaim) for repeated refused TakeControl attempts.

In-memory handoff, stop, and socket-lifetime coordination (manager.go, control.go):
  - helpOpening: true while setNeedsHelpLocked waits (without m.mu) for active
    leases/inputs/probes to drain on Running -> NeedsHelp. If a stop starts
    during this wait, the handoff aborts with ErrNotRunning and rolls back or
    rewrites stopPrev = Running.
  - stop, stopPrev, stopWhy, stops: active graceful *stopAttempt, state to
    restore on failure, stop reason, and monotonic counter of stop attempts
    (including failed ones) used by TakeControlTurn and setNeedsHelpLocked to
    detect any stop that began while they waited.
  - failure: startup failure reason set in awaitReady before stopping container.
  - opCtx, opCancel, sockOps: per-session control-socket operation lifetime
    (sockOpLocked / unlockedOpLocked / LiveStream / ProbeLease / allowAds /
    restartChoosersLocked / TypeSecret). end cancels opCtx and waits via
    waitSockOpsLocked (bounded by sockOpWait) before deleting m.live[profile]
    so no socket call can reach a later session on the same profile.

In-memory agent leases, connections, probes, and holds (lease.go, control.go,
probe.go, fill.go):
  - conns: open agent CDP connections (Attach).
  - leases, queued, turn: serialized API-mode page calls (PageLease, ReadLease);
    at most one holds turn (cap-1 channel), others wait in queued.
  - inputs: active agent input lease (AgentInput / AgentInputAt); at most 1.
  - probes, watchEpoch: watch read leases (ProbeLease). cancelProbesLocked
    increments watchEpoch for every non-ErrProbeYields cancellation; Probe.Commit
    rejects commits if Ctx ended, generation/watchEpoch changed, or probeRefusal
    is non-nil.
  - holds: nested count from HoldSession and FillHold. Refuses PageLease,
    ReadLease, ProbeLease, and StartCaptureWithOptions (ErrSessionHeld), and
    closes capture.Gate (capture.Held). Does NOT close recording.Gate and does
    NOT block Attach or AgentInput on its own.
  - fillHolds: subset of holds from FillHold (at most 1). Additionally closes
    CDP connections, cancels agent inputs, and refuses Attach, AgentInput,
    TakeControl, and concurrent FillHold (ErrFillHeld).
  - fillsLocked: set by LockFills after a cross-origin move during Visual-mode
    secret typing; cleared only by EndHandoff when hadHelpEpoch == epoch.

In-memory recording, capture, viewer, and manager flags (record.go, capture.go,
capacity.go, hold.go, shutdown.go):
  - record, recPauses, agentAt, recAllow, recWhy, recEver, recTimer:
    recording.Gate inputs and last emitted decision (regateLocked).
  - allowCapture, capStarting, capRevoked, capID, capTokenID, capTokenName,
    capAllow, capWhy: capture.Gate inputs and active/pending sound or video
    capture state (recapGateLocked).
  - viewers, unwatchedAt, lastActivity, lastAgentInput: live-view and idle
    tracking.
  - Manager-level: held (profile export/import Hold), importing (offline import
    browsers), draining (StopAll / StopImports), closed (Close, guarded by goMu).

# 2. Lock Ownership and Acquisition Order

Mutexes and channels in package sessions follow a strict lock order:

	m.admit -> m.mu -> m.goMu
	m.markMu -> m.mu
	l.turn is acquired WITHOUT holding m.mu (released outside m.mu in
	Lease.Release; grantLease's error path drains it non-blockingly under m.mu).

Rules:
  - m.admit serializes start admission (makeRoom -> begin) and offline imports
    so two starts cannot both pass memory checks simultaneously.
  - m.markMu serializes RegisterSecret's first-secret markHadFills DB write.
  - m.mu guards Manager maps and all mutable fields of *live, paired with
    m.inputsDone (*sync.Cond).
  - m.goMu guards m.closed and m.wg.Add inside m.spawn (called under m.mu).
    Close acquires m.goMu without m.mu, cancels m.ctx, and waits on m.wg.
  - Gate and capturer callbacks called WITH m.mu held:
    m.rec.Set (recording.Recorder), m.cap.SetGate / m.cap.EndSession /
    m.cap.Cancel (capture.Capturer), and m.secrets updates (all non-blocking);
    m.cap.Start also runs under m.mu with local store creation (no network I/O
    or synchronous Manager callback). None may call back into Manager
    synchronously.
  - Operations that MUST run WITHOUT m.mu:
    Docker Runtime calls, m.checkToken, control-socket HTTP calls (via
    unlockedOpLocked or sockOpLocked), m.cap.StopCapture, m.cap.WaitSession,
    m.cap.StopProfile, m.rec.End, and m.onEnd / m.onFailed callbacks.
  - DB writes: begin, updateLocked, saveTakeoverGen, setNeedsHelpLocked,
    EndHandoff, stopIf, runStop, and Reconcile execute SQLite statements while
    holding m.mu; end retries its final updateSession without m.mu, and
    RegisterSecret writes markHadFills under m.markMu without m.mu.
  - Every m.inputsDone.Wait() (waitLeasesLocked, waitProbesLocked,
    waitBoundedLocked, HoldSession, stopIf, runRelease) and unlockedOpLocked
    temporarily releases m.mu; callers MUST re-verify m.findLocked(id) == l,
    l.sess.State, l.stops, and control/epoch identity after reacquiring m.mu.

# 3. Lifecycle State Transition Matrix

	(none) -> Starting
	  Trigger:      Start / StartWith -> admitAndBegin -> begin
	  Locks:        m.admit -> m.mu (DB: clear stale live rows, HasLogin, insertSession)
	  Side effects: Creates *live with opCtx, seeds record/allowCapture from
	                profile, registers m.live[profile], spawns launch goroutine.
	                If m.spawn fails (Close in progress), immediately calls end
	                with Failed/stopShutdown and returns ErrClosed.

	Starting -> Running
	  Trigger:      awaitReady (after /healthz 200) -> update
	  Locks:        m.mu via updateLocked (DB: updateSession; rollback on DB err)
	  Side effects: Records geo location and network warning before state update.
	                updateLocked calls regateLocked + recapGateLocked; then
	                l.markReady() unblocks waiting Start callers. On DB error,
	                sets l.failure and calls stopContainer(cid) (finish -> Failed).

	Starting -> Failed
	  Trigger:      (a) launch setup/Create/Start error -> abort -> end
	                (b) awaitReady timeout or DB save error -> l.failure +
	                    stopContainer -> watch/finish -> end
	                (c) container exits before /healthz -> watch/finish -> end
	                (d) Reconcile finds container missing, Docker state "created",
	                    or an outdated container spec in Starting
	  Locks:        m.mu (and unlocked DB retry loop in end)
	  Side effects: See terminal end() side effects below. l.markReady() unblocks
	                Start callers with ErrStartFailed (or ErrClosed if shutting down).

	Running -> NeedsHelp
	  Trigger:      OpenHelp (production handoffs; refuses NeedsHelp with
	                ErrHelpOpen and human with ErrHumanDriving) or
	                SetNeedsHelp(id, true) -> setNeedsHelpLocked
	  Locks:        m.mu (DB: updateSession with helpEpoch++; rollback on DB err;
	                temporarily released during waitLeasesLocked)
	  Side effects: Calls personTookLocked (zeroes agentAt, regateLocked ->
	                recording.Handoff, recapGateLocked -> capture.Handoff),
	                clears wantControl, closes agent CDP connections
	                (disconnectLocked), increments generation, cancels all leases,
	                inputs, and probes with ErrHandedOver (bumps watchEpoch),
	                sets helpOpening=true and waits in waitLeasesLocked.
	                On wake, if session ended, state/epoch changed, or l.stops
	                changed (a stop started, even if it already failed), aborts
	                with ErrNotRunning: if back in NeedsHelp reverts to Running
	                (DB update, regateLocked, recapGateLocked, BrowserRunning);
	                if still Stopping with stopPrev==NeedsHelp rewrites
	                stopPrev=Running. Otherwise restarts file choosers.
	                (Caller internal/handoff emits HandoffOpened after DB row.)

	NeedsHelp -> Running
	  Trigger:      (a) EndHandoff(id, epoch) [production path; validates epoch]
	                (b) SetNeedsHelp(id, false) -> setNeedsHelpLocked
	                (c) Reconcile (when pendingHandoff in DB is false after fence)
	  Locks:        m.mu (DB: updateSession; EndHandoff logs DB error without
	                rollback so an ended handoff never leaves agents paused)
	  Side effects: (a) EndHandoff: updates State=Running, calls personTookLocked
	                (keeps recording/capture closed if human is still true, else
	                reopens capture gate if unblocked while recording waits for
	                next agent action), updates lastActivity, clears fillsLocked
	                if hadHelpEpoch==epoch, restarts choosers if !human or
	                humanHelpEpoch==epoch; if human && humanHelpEpoch==epoch,
	                calls beginReleaseLocked and returns done channel (does NOT
	                release an admin's direct takeover whose humanHelpEpoch==0).
	                (b) SetNeedsHelp(false): updates State=Running (rolls back on
	                DB err), personTookLocked, lastActivity, restartChoosersLocked.
	                (c) Reconcile: after fenceTakeover + settle + emptyClipboard,
	                updates State=Running and restarts choosers.

	Running | NeedsHelp -> Stopping
	  Trigger:      Stop / StopFor / StopAll / stopIdle / makeRoom -> stopIf
	  Locks:        m.mu (DB: updateSession, logged on err; temporarily released
	                while waiting for leases and probes)
	  Side effects: Saves stopPrev = old state, sets State=Stopping, increments
	                l.stops, creates *stopAttempt, records stopWhy.
	                Calls regateLocked (recording.Stopped), recapGateLocked
	                (sets capAllow=false/Off and calls m.cap.EndSession, which
	                permanently ends any active capture with session_ended),
	                tellLocked(BrowserStopping).
	                Cancels all leases, inputs, and probes with ErrStopping
	                (bumps watchEpoch). If human && !releasing, cancels takeCancel
	                so in-flight human inputs abort. Waits for leases and probes
	                to drain, then spawns runStop(l, attempt, cid).

	Stopping -> Running | NeedsHelp  (Failed Stop Rollback)
	  Trigger:      runStop when m.rt.Stop returns error and container has NOT
	                exited (l.done not closed) and m.ctx.Err() == nil
	  Locks:        m.mu (temporarily released during unlockedOpLocked if
	                clipboardLeft; DB: updateSession)
	  Side effects: If clipboardLeft is set (a hand-back completed during
	                Stopping), clears clipboardLeft and runs settle +
	                emptyClipboard(clipboardLeftGen) while STILL Stopping so no
	                agent can observe the clipboard.
	                If human && !releasing, creates a fresh takeCtx/takeCancel so
	                the person's takeover resumes cleanly.
	                Restores State = stopPrev (which may have been changed from
	                NeedsHelp to Running by EndHandoff, SetNeedsHelp(false), or
	                aborted setNeedsHelpLocked during the stop).
	                Calls regateLocked (recording returns to Idle/Person/Handoff/
	                Paused and remains resumable) and recapGateLocked (any capture
	                active before the stop was already ended by cap.EndSession).
	                Emits BrowserRunning (or BrowserNeedsHelp if NeedsHelp and
	                !helpOpening). Clears l.stop and l.stopWhy, closes
	                attempt.done with attempt.err.
	                (Note: if l.done IS closed despite m.rt.Stop error, runStop
	                treats it as non-error; exit status in finish decides final
	                state.)

	Stopping -> Stopped
	  Trigger:      watch (m.rt.Wait returns code == 0, waitErr == nil,
	                l.failure == "") -> finish -> end
	  Locks:        m.mu inside end (with unlocked DB retry and waitSockOpsLocked)
	  Side effects: Reads profile favicon (refreshIcon) while still Stopping
	                before end(). Then executes terminal end() sequence below.

	Stopping | Running | NeedsHelp -> Failed
	  Trigger:      watch (non-zero exit during Stopping -> endUnclean; any exit
	                during Running/NeedsHelp -> endCrashed; waitErr != nil ->
	                endLost) -> finish -> end
	  Locks:        m.mu inside end
	  Side effects: Executes terminal end() sequence below.

	Terminal end() sequence (all transitions to Stopped or Failed):
	  1. Acquires m.mu via lockScrubber(id) and builds union scrubber with proxyHide.
	  2. Computes inHelp (!helpOpening && (NeedsHelp || Stopping from NeedsHelp)),
	     runs final(&l.sess), scrubs LastLog and Error, sets UpdatedAt.
	  3. Calls regateLocked (recording.Stopped) and recapGateLocked (cap.EndSession).
	  4. Cancels l.opCancel() (aborts all in-flight socket ops, live streams,
	     human inputs, and probes), releases m.mu.
	  5. Without m.mu: m.cap.WaitSession(id), removeProxyFile, retries
	     updateSession up to 3 times (0, 200ms, 1s).
	  6. Reacquires m.mu: waits in waitSockOpsLocked (bounded by sockOpWait) so
	     no control-socket call can outlive the session onto a new browser, then
	     releases m.mu.
	  7. Calls lockScrubber(id) (rebuilds final scrubber without m.mu and
	     reacquires m.mu), deletes m.live[profile], broadcasts m.inputsDone,
	     archives scrubbed activity via keepRunLocked, emits final watch event
	     via endWatchesLocked, calls m.secrets.Forget(id), clears l.calls,
	     closes CDP connections (disconnectLocked), cancels remaining
	     leases/inputs/probes (ErrStopping), stops recTimer, snapshots onEnd and
	     onFailed hooks, releases m.mu.
	  8. Without m.mu: calls m.rec.End(id), invokes onEnd hooks, invokes onFailed
	     hooks if State == Failed && why.Reason().Failed(), calls l.markReady(),
	     and closes l.done.

# 4. Orthogonal Control Transitions (Within Running / NeedsHelp)

	TakeControl / TakeControlTurn / TakeControlTurnByLink -> takeControlTurn
	  Locks:        m.mu (DB: saveTakeoverGen before mutating memory; waitLeasesLocked
	                temporarily releases m.mu)
	  Checks:       Non-empty holder; Running or NeedsHelp; byLink checks
	                epoch != 0 && NeedsHelp && helpEpoch == epoch; !human;
	                fillHolds == 0. When Running, enforces agent driving rules
	                (always refuses conns and non-breakable leases; refuses young
	                breakable leases/inputs and agentQuiet unless takeOverYield
	                has elapsed within an active takeOverClaim window).
	  Side effects: Persists saveTakeoverGen(generation+1), increments generation,
	                sets human=true, holder, humanGen=generation, humanHelpEpoch
	                (helpEpoch if NeedsHelp else 0), hadHelpEpoch (if NeedsHelp),
	                clears wantControl, calls personTookLocked (zeroes agentAt,
	                regateLocked -> Person/Handoff, recapGateLocked -> Person/
	                Handoff), creates takeCtx, restarts choosers, notes activity,
	                emits ControlTaken, breaks off eligible inputs/leases and all
	                probes (ErrTookControl).
	                If it waits in waitLeasesLocked and wakes to find the session
	                ended, state invalid, l.stops changed, or handoffOver(),
	                calls untakeLocked(l, turn) (clears human/holder/humanHelpEpoch,
	                cancels takeCtx, restarts choosers, notes & emits
	                ControlReturned, calls regateLocked + recapGateLocked; keeps
	                bumped generation) and returns ErrNotRunning / ErrHandoffEnded.
	                If handed back meanwhile (!human || humanGen != turn ||
	                releasing), returns ErrControlEnded without handing out turn.

	ReleaseControl / HandBack / ReleaseTurn -> beginReleaseLocked -> runRelease -> endReleaseLocked
	  Locks:        m.mu (runRelease uses unlockedOpLocked for socket I/O and
	                waitBoundedLocked for humanInputs)
	  Side effects: beginReleaseLocked sets releasing=true, releaseStarted=now,
	                allocates released chan, cancels takeCancel immediately, and
	                spawns runRelease (if Close is active, runs endReleaseLocked
	                synchronously; next Reconcile fences).
	                runRelease: (1) while Running/NeedsHelp/Stopping, retries
	                POST /input/release with FenceHeader=gen until browser answers
	                200 with fence >= gen (or opCtx ends); (2) waits for in-flight
	                humanInputs (bounded by inputWait once fenced); (3) if
	                Running/NeedsHelp and fenced, waits clipboardSettle (100ms)
	                and sends DELETE /input/clipboard with FenceHeader=gen; if
	                Stopping, records clipboardLeft=true, clipboardLeftGen=gen.
	                endReleaseLocked: clears human, holder, humanHelpEpoch,
	                releasing; updates lastActivity; restarts choosers; notes
	                activity & emits ControlReturned; calls regateLocked and
	                recapGateLocked (gates may reopen ONLY here, strictly after
	                fence + clipboard cleanup and only if all other blockers are
	                clear); closes released and broadcasts inputsDone.
	                Caller ctx expiry in HandBack/ReleaseTurn returns
	                ErrHandingBack while runRelease continues to completion.

	HoldSession / FillHold / PauseRecording
	  - HoldSession: live states; holds++; recapGateLocked (Held); cancels and
	    waits for leases + probes (ErrSessionHeld). Release decrements holds and
	    re-evaluates recapGateLocked. Does not touch recording.Gate.
	  - FillHold: Running or NeedsHelp, !human, fillHolds == 0; increments both
	    fillHolds and holds; recapGateLocked (Held); closes CDP conns
	    (disconnectLocked) and cancels all leases/inputs/probes (ErrFillHeld);
	    waits bounded by fillConnWait (rolls back on timeout or state change).
	    Release decrements both and calls recapGateLocked.
	  - PauseRecording: live states; recPauses++; regateLocked (Paused) +
	    recapGateLocked (Paused); cancels and waits for probes (ErrProbePaused).
	    Release decrements recPauses and calls regateLocked + recapGateLocked.

	RefreshRecording / RefreshCapture
	  - RefreshRecording: under m.mu, reads profile with context.WithoutCancel,
	    updates l.record, calls regateLocked.
	  - RefreshCapture: under m.mu, reads profile with context.WithoutCancel,
	    updates l.allowCapture; if turning off with active capID, cancels capture
	    with capture.Off and waits (without m.mu, bounded by captureStopWait);
	    otherwise calls recapGateLocked.

	DisconnectToken
	  - Under m.mu, cancels matching token's CDP conns, active/queued leases,
	    inputs (ErrRevoked), active/starting capture (capRevoked=true, cap.Cancel
	    with "revoked"), and watch queues/kept final events; waits without m.mu
	    for cancelled captures (bounded by captureStopWait).

# 5. Gate Precedence Summary

	recording.Gate.Decide (internal/recording/gate.go):
	  !Enabled -> Off | NeedsHelp -> Handoff | Human -> Person |
	  !Running -> Stopped | Paused -> Paused | !AgentActive -> Idle | else allow.
	  Note: does NOT read holds; closes on personTookLocked (clears agentAt so
	  resumption after hand-back waits for the next agent action, no Tail carry).

	capture.Gate.Decide (internal/capture/gate.go):
	  !Enabled -> Off | NeedsHelp -> Handoff | Human -> Person |
	  Held -> Held | Paused -> Paused | !Running -> Off | else allow.
	  Note: recapGateLocked short-circuits Stopping and terminal states to
	  (false, Off) + m.cap.EndSession before calling Decide().

# 6. Orchestrator Restart (Reconcile) and Shutdown Paths

	Reconcile (reconcile.go; runs once at startup before serving):
	  - Cleans tombstones, localStorage copies, proxy test dir, recording/capture
	    stores (reconciling against existing profiles).
	  - Matches DB liveSessions against Docker Runtime.List:
	    * Container missing: end() -> Failed (endLost).
	    * Container in Docker state "created": abort() -> Failed.
	    * Outdated container spec & Starting: Runtime.Stop then abort() -> Failed.
	    * Outdated container spec & Running/NeedsHelp: picked up then StopFor
	      (stopOutdated -> Stopped, logins kept).
	    * HadFills & Running/NeedsHelp: picked up then StopFor (stopSecrets ->
	      Stopped, logins kept, because in-memory scrub secrets were lost).
	    * Stopping: marks ready, watches exit, and re-issues Runtime.Stop
	      (asynchronously via stopContainer if current; synchronously awaited
	      via old.Wait() before Reconcile returns if outdated).
	    * Starting (current spec): watches exit and spawns awaitReady.
	    * Running / NeedsHelp (current spec, !HadFills): initializes
	      l.generation = s.takeoverGen (and backfills helpEpoch=1 + open handoff's
	      help_epoch if NeedsHelp && helpEpoch==0), watches exit, marks ready,
	      then concurrently fences up to l.generation (bounded by
	      reconcileFenceWait): if fencing fails, stops the browser (stopUnfenced);
	      if fencing succeeds, settles 100ms, empties clipboard, transitions
	      NeedsHelp -> Running when pendingHandoff is false, and restarts choosers
	      if p.gen > 0 or NeedsHelp resolved.
	  - Stops and removes stray containers with no live DB session, and cleans up
	    or marks interrupted offline cookie imports.

	Shutdown & cancellation (shutdown.go, manager.go):
	  - StopAll: sets m.draining=true (refusing new starts with ErrClosed) and
	    stops every live session (stopShutdown) and offline import browser.
	  - StopImports: sets m.draining=true and stops offline import browsers.
	  - CloseWatches: closes m.watchClosed so long-polling WatchEvents flush
	    ErrClosed before Close cancels m.ctx.
	  - Close: closes watches, sets m.closed=true under m.goMu, cancels m.ctx
	    (leaving running browser containers alive for the next Reconcile), and
	    waits for m.wg.
*/
package sessions
