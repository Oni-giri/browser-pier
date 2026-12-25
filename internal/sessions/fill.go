package sessions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/net/idna"

	"github.com/Oni-giri/browser-pier/internal/fillcheck"
	"github.com/Oni-giri/browser-pier/internal/profiles"
)

// A credential fill (internal/handoff) types a login from the admin's
// vault into a page. It holds the session twice, briefly: while it checks
// the page as the agent asks, and from its last check before typing until
// it has checked what it typed. Never across the person's approval in
// between, which is an ordinary handoff's pause.

var (
	// ErrFillHeld: a credential fill holds the browser (FillHold).
	ErrFillHeld = errors.New("BrowserPier is filling a login into this browser; try again in a moment")
	// ErrNotHeld: TypeSecret was called without a fill hold.
	ErrNotHeld = errors.New("no credential fill holds this browser")
)

// fillConnWait bounds how long FillHold waits for the agents' CDP
// connections it closed to be gone.
const fillConnWait = 5 * time.Second

// FillHold keeps everyone else off a session's browser for a credential
// fill's check or typing, until release: the agents' input, page calls
// and watches' probes under way are cancelled and waited for, their CDP
// connections closed and waited for (a fill's own checks don't go
// through Attach), and new ones are refused, with ErrFillHeld for input,
// CDP and a person's Take control, and ErrSessionHeld for page calls. It
// works while the browser is Running or waits for help (the approval in
// between), never while a person has control (ErrHumanDriving), and
// fails with ErrNotRunning if the session ends meanwhile.
//
// One fill at a time: while a fill holds the session, another's FillHold
// fails with ErrFillHeld, so two fills never interleave their keys, nor
// one check the page while another types. No fill takes a second hold
// while it has one.
func (m *Manager) FillHold(id string) (release func(), err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.findLocked(id)
	switch {
	case l == nil || (l.sess.State != Running && l.sess.State != NeedsHelp):
		return nil, ErrNotRunning
	case l.human:
		return nil, ErrHumanDriving
	case l.fillHolds > 0:
		return nil, ErrFillHeld
	}
	l.fillHolds++
	l.holds++
	undo := func() {
		l.fillHolds--
		l.holds--
		if m.live[l.sess.Profile] == l {
			m.recapGateLocked(l)
		}
	}
	m.recapGateLocked(l)
	l.disconnectLocked()
	l.cancelAllLocked(ErrFillHeld)
	debugDone := m.debugHoldLocked(id, true)
	if !m.waitBoundedLocked(fillConnWait, func() bool {
		return len(l.conns) > 0 || len(l.inputs) > 0 || len(l.leases) > 0 || len(l.probes) > 0
	}) {
		undo()
		return nil, errors.New("an agent's connection to the browser didn't close")
	}
	m.waitDebugTeardownLocked(debugDone)
	if m.findLocked(id) != l || (l.sess.State != Running && l.sess.State != NeedsHelp) || l.human {
		undo()
		return nil, ErrNotRunning
	}
	return sync.OnceFunc(func() {
		m.mu.Lock()
		undo()
		m.mu.Unlock()
	}), nil
}

// secretWait bounds typing one value: the entrypoint's own run is cut at
// 30 s.
const secretWait = 40 * time.Second

// TypeSecret types value, a login's username, password or TOTP code from
// the vault, into the field that has the keyboard of session id's page
// targetID, for a credential fill a person approved. It is BrowserPier's
// own typing path, not an agent's (AgentInput refuses while a handoff is
// open), and needs the fill's hold (FillHold).
//
// The value is registered first (RegisterSecret), so that from the first
// keystroke on everything an agent reads has it hidden; if that fails,
// nothing is typed. In Visual mode the browser's entrypoint types it
// through X (POST /input/secret), in API mode Input.insertText does
// (fillcheck.Insert). Its errors never hold the value; one from the
// entrypoint may hold up to 512 bytes of its own fixed words
// (typeThroughX), which callers drop all the same.
func (m *Manager) TypeSecret(ctx context.Context, id, targetID, value string) error {
	m.mu.Lock()
	l := m.findLocked(id)
	if l == nil {
		m.mu.Unlock()
		return ErrNotRunning
	}
	if l.fillHolds == 0 {
		m.mu.Unlock()
		return ErrNotHeld
	}
	mode, profile := l.sess.Mode, l.sess.Profile
	m.mu.Unlock()
	if err := m.RegisterSecret(id, value); err != nil {
		return fmt.Errorf("nothing was typed: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, secretWait)
	defer cancel()
	m.mu.Lock()
	var err error
	if !m.unlockedOpLocked(l, func(opCtx context.Context) {
		stop := context.AfterFunc(opCtx, cancel) // the session ends
		defer stop()
		sock := m.layout.ControlSocket(profile)
		if mode == profiles.ModeVisual {
			err = typeThroughX(ctx, sock, value)
		} else {
			err = fillcheck.Insert(ctx, sock, targetID, value)
		}
	}) {
		err = ErrNotRunning
	}
	m.mu.Unlock()
	return err
}

// typeThroughX asks the entrypoint to type value (POST /input/secret).
// On a failure its error holds the status and up to 512 bytes of the
// answer: secret.go's own fixed words, never the value. Callers drop it
// all the same (internal/handoff says only that typing failed).
func typeThroughX(ctx context.Context, sock, value string) error {
	body, err := json.Marshal(map[string]string{"value": value})
	if err != nil {
		return errors.New("the value can't be sent")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://control/input/secret", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	c := controlClient(sock)
	defer c.CloseIdleConnections()
	resp, err := c.Do(req)
	if err != nil {
		return errors.New("the browser couldn't be reached to type")
	}
	defer func() { _ = resp.Body.Close() }()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("the browser couldn't type (%d): %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

// LockFills stops credential fills into a session's browser until a
// person has had it through a handoff: a fill saw the page move to
// another site while it typed, so where its keys went is unknown.
func (m *Manager) LockFills(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l := m.findLocked(id); l != nil {
		l.fillsLocked = true
	}
}

// FillsLocked reports whether LockFills holds for the session.
func (m *Manager) FillsLocked(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.findLocked(id)
	return l != nil && l.fillsLocked
}

// NoteFill adds a credential fill's entry to the session's activity log
// (KindHandoff), in BrowserPier's own fixed words, with the origin it was
// for apart from them (Activity.Origin): never a value, an address's
// path or query, or page text.
func (m *Manager) NoteFill(sessionID, agent, what, origin string, attention bool) {
	m.note(sessionID, Activity{Kind: KindHandoff, Agent: agent, What: what, Origin: ShownOrigin(origin), Attention: attention})
}

// maxOriginRunes cuts an origin shown in the log.
const maxOriginRunes = 100

// ShownOrigin is an origin as the log shows it: ASCII (a host in
// Punycode), printable, cut to maxOriginRunes. "→" may join two.
func ShownOrigin(origin string) string {
	parts := strings.Split(origin, " → ")
	for i, p := range parts {
		if strings.IndexFunc(p, func(r rune) bool { return r > unicode.MaxASCII }) >= 0 {
			if u, err := url.Parse(p); err == nil && u.Host != "" {
				if host, err := idna.Lookup.ToASCII(u.Hostname()); err == nil {
					if port := u.Port(); port != "" {
						host += ":" + port
					}
					p = u.Scheme + "://" + host
				}
			}
		}
		parts[i] = strings.Map(func(r rune) rune {
			if r < 0x21 || r > 0x7e {
				return -1
			}
			return r
		}, p)
	}
	return cutRunes(strings.Join(parts, " → "), maxOriginRunes)
}
