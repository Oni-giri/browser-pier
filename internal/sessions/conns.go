package sessions

import (
	"context"
	"sync"
	"time"
)

// conn is one agent connection to a browser; cancelling it closes it.
type conn struct {
	tokenID, agent string
	cancel         context.CancelFunc
}

// Attach registers an agent's connection to a running session's browser.
// It returns a context that ends when the connection must close: when a
// person takes over (Needs help), when the session ends, or when the
// agent's token is revoked (DisconnectToken). Call release when the
// connection closes. The agent shows as "In use by" meanwhile.
func (m *Manager) Attach(ctx context.Context, id, tokenID, agent string) (context.Context, func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.findLocked(id)
	if l == nil || l.sess.State != Running {
		return nil, nil, ErrNotRunning
	}
	if l.human {
		return nil, nil, ErrHumanDriving
	}
	if l.fillHolds > 0 {
		return nil, nil, ErrFillHeld
	}
	cctx, cancel := context.WithCancel(ctx)
	c := &conn{tokenID: tokenID, agent: agent, cancel: cancel}
	if l.conns == nil {
		l.conns = map[*conn]struct{}{}
	}
	l.conns[c] = struct{}{}
	l.lastActivity = m.now()
	m.agentActedLocked(l)
	var once sync.Once
	return cctx, func() {
		once.Do(func() {
			cancel()
			m.mu.Lock()
			delete(l.conns, c)
			l.lastActivity = m.now()
			if m.live[l.sess.Profile] == l {
				m.agentActedLocked(l)
			}
			m.inputsDone.Broadcast() // FillHold waits for connections to go
			m.mu.Unlock()
		})
	}, nil
}

// disconnectLocked closes every agent connection to the session.
func (l *live) disconnectLocked() {
	for c := range l.conns {
		c.cancel()
	}
}

// DisconnectToken closes every connection opened with a token, for when
// it is revoked, cancels its page calls (PageLease) and input actions
// (AgentInput) under way with ErrRevoked, and drops its watches, what
// they queued and the final events kept for it: its polls (WatchEvents)
// wake with ErrRevoked.
func (m *Manager) DisconnectToken(tokenID string) {
	m.mu.Lock()
	var capDone []<-chan struct{}
	for _, l := range m.live {
		for c := range l.conns {
			if c.tokenID == tokenID {
				c.cancel()
			}
		}
		for ls := range l.leases {
			if ls.tokenID == tokenID {
				ls.cancel(ErrRevoked)
			}
		}
		for q := range l.queued {
			if q.tokenID == tokenID {
				q.cancel(ErrRevoked)
			}
		}
		for in := range l.inputs {
			if in.tokenID == tokenID {
				in.cancel(ErrRevoked)
			}
		}
		if l.capTokenID == tokenID {
			l.capRevoked = true
			if l.capID != "" && m.cap != nil {
				if done := m.cap.Cancel(l.sess.ID, l.capID, "revoked", ""); done != nil {
					capDone = append(capDone, done)
				}
			}
		}
		// Its watches, what they queued and its polls (PROJ-214).
		m.dropQueueLocked(l, tokenID, ErrRevoked)
	}
	m.forgetKeptEndsLocked(func(k keptKey, _ *keptEnd) bool { return k.tokenID == tokenID })
	debugDone := m.debugTokenRevokedLocked(tokenID)
	m.mu.Unlock()

	for _, done := range debugDone {
		waitDebugDone(done)
	}
	for _, done := range capDone {
		select {
		case <-done:
		case <-time.After(captureStopWait):
		}
	}
}

// ConnectedTokens lists the tokens with an open connection to any
// browser, or a page call (PageLease) under way or waiting for its turn,
// or an input action (AgentInput) under way, or anything left of its
// watches (PROJ-214): a watch, a poll, unread events and screenshots, or a
// final event of a session that has ended. Those are what a revocation
// has to reach (DisconnectToken).
func (m *Manager) ConnectedTokens() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := map[string]bool{}
	var out []string
	add := func(id string) {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for _, l := range m.live {
		for c := range l.conns {
			add(c.tokenID)
		}
		for ls := range l.leases {
			add(ls.tokenID)
		}
		for q := range l.queued {
			add(q.tokenID) // waiting for its turn
		}
		for in := range l.inputs {
			add(in.tokenID)
		}
		for id := range l.queues {
			add(id) // each watch's token has one
		}
		if l.capTokenID != "" {
			add(l.capTokenID)
		}
	}
	m.expireKeptEndsLocked(m.now())
	for k := range m.keptEnds {
		add(k.tokenID)
	}
	for _, id := range m.debugTokensLocked() {
		add(id)
	}
	return out
}
