package sessions

import (
	"context"
	"time"
)

// debugTeardownWait bounds how long a lifecycle transition (human takeover,
// handoff, stop, revocation, hold) waits for an active debug CDP connection
// to finish detaching and closing.
const debugTeardownWait = 3 * time.Second

// DebugHook lets the debugging session store react synchronously to session
// lifecycle transitions without cyclic package dependencies.
// Methods ending in Locked are called with Manager.mu held and must NEVER
// block, perform I/O, or call back into Manager.
type DebugHook interface {
	// OnHumanTakeoverLocked purges any debug recording on sessionID, leaves
	// only an intervention marker, detaches in memory, and returns a channel
	// closed once CDP teardown and connection close finish (or nil).
	OnHumanTakeoverLocked(sessionID, reason string) <-chan struct{}
	// OnSessionHoldLocked detaches and stops any active debug recording on
	// sessionID before a credential fill or session hold proceeds.
	OnSessionHoldLocked(sessionID string, fill bool) <-chan struct{}
	// OnSessionEndLocked detaches and purges any debug recording on sessionID
	// when the session stops or ends.
	OnSessionEndLocked(sessionID string) <-chan struct{}
	// OnTokenRevokedLocked detaches and purges any debug recordings owned by
	// tokenID, returning teardown completion channels for active connections.
	OnTokenRevokedLocked(tokenID string) []<-chan struct{}
	// OnProfileDeletedLocked purges any retained debug recordings for profile.
	OnProfileDeletedLocked(profile string)
	// DebugTokensLocked lists token IDs owning active or retained debug
	// recordings so revocation watches reach them.
	DebugTokensLocked() []string
	// Close tears down all active debug recordings during manager shutdown.
	Close()
}

// SetDebugHook registers the debugging session lifecycle hook on m.
func (m *Manager) SetDebugHook(h DebugHook) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.debugHook = h
}

// CommitDebugStart atomically verifies under Manager.mu that sessionID is
// still Running without human control, holds, or a newer takeover generation,
// and invokes commit while Manager.mu is held (lock order: Manager.mu ->
// debug store lock). commit must not block or call back into Manager.
func (m *Manager) CommitDebugStart(sessionID string, gen uint64, commit func() error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.findLocked(sessionID)
	if err := leaseRefusal(l); err != nil {
		return err
	}
	if l.generation != gen {
		return ErrHandedOver
	}
	return commit()
}

// SessionCanDebug reports whether sessionID currently permits debugging
// operations (Running, no human control, no handoff, no hold).
func (m *Manager) SessionCanDebug(sessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return leaseRefusal(m.findLocked(sessionID))
}

// CheckToken verifies that tokenID has not been revoked (via SetTokenCheck).
func (m *Manager) CheckToken(ctx context.Context, tokenID string) error {
	return m.checkToken(ctx, tokenID)
}

func (m *Manager) debugTakeoverLocked(sessionID, reason string) <-chan struct{} {
	if m.debugHook == nil {
		return nil
	}
	return m.debugHook.OnHumanTakeoverLocked(sessionID, reason)
}

func (m *Manager) debugHoldLocked(sessionID string, fill bool) <-chan struct{} {
	if m.debugHook == nil {
		return nil
	}
	return m.debugHook.OnSessionHoldLocked(sessionID, fill)
}

func (m *Manager) debugEndLocked(sessionID string) <-chan struct{} {
	if m.debugHook == nil {
		return nil
	}
	return m.debugHook.OnSessionEndLocked(sessionID)
}

func (m *Manager) debugTokenRevokedLocked(tokenID string) []<-chan struct{} {
	if m.debugHook == nil {
		return nil
	}
	return m.debugHook.OnTokenRevokedLocked(tokenID)
}

func (m *Manager) debugProfileDeletedLocked(profile string) {
	if m.debugHook != nil {
		m.debugHook.OnProfileDeletedLocked(profile)
	}
}

func (m *Manager) debugTokensLocked() []string {
	if m.debugHook == nil {
		return nil
	}
	return m.debugHook.DebugTokensLocked()
}

// waitDebugTeardownLocked waits for done (if non-nil) with m.mu released,
// then re-acquires m.mu before returning.
func (m *Manager) waitDebugTeardownLocked(done <-chan struct{}) {
	if done == nil {
		return
	}
	m.mu.Unlock()
	waitDebugDone(done)
	m.mu.Lock()
}

func waitDebugDone(done <-chan struct{}) {
	if done == nil {
		return
	}
	t := time.NewTimer(debugTeardownWait)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
	}
}
