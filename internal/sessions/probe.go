package sessions

import (
	"context"
	"errors"
	"sync"
)

// ErrProbeYields is why a watch's probe (ProbeLease) is refused or
// cancelled while an agent's call has the browser or waits for it: the
// call goes first, and the probe's tick is skipped.
var ErrProbeYields = errors.New("an agent's call goes before a watch's look")

// ErrProbePaused is why a probe is refused or cancelled while
// PauseRecording holds: the screen mustn't be kept, so it isn't read.
var ErrProbePaused = errors.New("the screen isn't read while recording is paused")

// Probe is one look at a session's browser for its watches (PROJ-214): a
// read of the page's text or pixels, of /json/list, or a screenshot. It
// is held from ProbeLease until Release.
//
// A probe isn't the agent acting: it stamps no activity, so it neither
// keeps a person from taking control, nor opens the recording's gate, nor
// keeps the browser awake, and it never takes the calls' turn. Everything
// else goes first: an agent's call (PageLease, ReadLease, AgentInput),
// Take control, a handoff's opening, HoldSession, PauseRecording and a
// stop cancel the session's probes and wait until none is left.
//
// So whoever holds one must let go at once when Ctx ends: close what it
// opened (a CDP connection outlives its call's context, so it is closed,
// not just cancelled), then Release.
type Probe struct {
	// Ctx ends, with a cause from the sessions errors, when the probe must
	// let go.
	Ctx context.Context
	// Generation is the session's when the probe began (Lease.Generation).
	Generation uint64

	// epoch is the session's watchEpoch when the probe began: what was
	// learnt in another is out of date (judgment).
	epoch uint64

	m       *Manager
	l       *live
	release func()
}

// Release ends the probe; it is safe to call more than once. Nothing it
// opened on the control socket may still be open.
func (p *Probe) Release() { p.release() }

// Commit runs f with the manager's lock held, if the probe is still good,
// and reports whether it ran. Whoever gets the browser next cancels its
// probes under the same lock first, so what f keeps (an event, a
// baseline) was read before that, under rules that allowed it: a probe
// cancelled by then keeps nothing. f must not block, nor call the
// manager's methods.
func (p *Probe) Commit(f func()) bool {
	p.m.mu.Lock()
	defer p.m.mu.Unlock()
	if !p.goodLocked() {
		return false
	}
	f()
	return true
}

func (p *Probe) goodLocked() bool {
	return p.Ctx.Err() == nil && p.l.generation == p.Generation && p.l.watchEpoch == p.epoch && p.m.findLocked(p.l.sess.ID) == p.l && probeRefusal(p.l) == nil
}

// ProbeLease starts one probe of a running session's browser, or says why
// its tick must be skipped: whatever refuses a page call (leaseRefusal), a
// PauseRecording, or an agent's call under way or waiting. It never waits.
// The check and the registration are one step under m.mu, so whatever
// bars probes from then on finds this one and cancels it.
//
// It counts as a call on the session's control socket (sockOpLocked): the
// session's end cancels it and waits for it before the profile's next
// browser can have the socket.
func (m *Manager) ProbeLease(ctx context.Context, id string) (*Probe, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.findLocked(id)
	if err := probeRefusal(l); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	opCtx, ok := m.sockOpLocked(l)
	if !ok {
		return nil, ErrNotRunning
	}
	pctx, cancel := context.WithCancelCause(opCtx)
	stop := context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)) })
	ls := &lease{cancel: cancel}
	if l.probes == nil {
		l.probes = map[*lease]struct{}{}
	}
	l.probes[ls] = struct{}{}
	return &Probe{Ctx: pctx, Generation: l.generation, epoch: l.watchEpoch, m: m, l: l, release: sync.OnceFunc(func() {
		stop()
		cancel(context.Canceled)
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(l.probes, ls)
		m.sockOpDoneLocked(l) // wakes whoever waits for the probes too
	})}, nil
}

// probeRefusal says why no probe may start now, if one may not. m.mu must
// be held.
func probeRefusal(l *live) error {
	if err := leaseRefusal(l); err != nil {
		return err
	}
	switch {
	case l.recPauses > 0:
		return ErrProbePaused
	case len(l.queued) > 0 || len(l.leases) > 0 || len(l.inputs) > 0:
		// Registered but not admitted counts too: an agent's call keeps
		// probes off from the moment it asks for the browser.
		return ErrProbeYields
	}
	return nil
}

// cancelProbesLocked cancels every probe under way, for why. The caller
// has already made probeRefusal refuse new ones, in the same step.
//
// Anything but an agent's call interrupts the watches' looks, whether or
// not one is under way: when they resume, they begin afresh (watchEpoch),
// and measure nothing across it, however short it was.
func (l *live) cancelProbesLocked(why error) {
	if !errors.Is(why, ErrProbeYields) {
		l.watchEpoch++
	}
	for p := range l.probes {
		p.cancel(why)
	}
}

// waitProbesLocked waits, with m.mu held (Wait lets go of it meanwhile),
// until no probe is under way, or ctx ends: the caller gone, or whatever
// cancelled its call (a revocation, a handoff, a stop). Everything the
// caller checked before must be checked again after.
func (m *Manager) waitProbesLocked(ctx context.Context, l *live) {
	if len(l.probes) == 0 {
		return
	}
	// inputsDone knows nothing of ctx.
	stop := context.AfterFunc(ctx, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.inputsDone.Broadcast()
	})
	defer stop()
	for len(l.probes) > 0 && ctx.Err() == nil {
		m.inputsDone.Wait()
	}
}
