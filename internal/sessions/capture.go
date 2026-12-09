package sessions

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/Oni-giri/browser-pier/internal/capture"
)

// ErrCaptureDisabled is returned when sound capture is off for the profile
// or no capturer is configured.
var ErrCaptureDisabled = capture.ErrDisabled

const captureStopWait = 5 * time.Second

// SetCapturer gives the manager its sound capturer and the store captures
// are kept in (for DeleteProfile and Reconcile). Call it before Reconcile.
func (m *Manager) SetCapturer(cap *capture.Capturer, store *capture.Store) {
	m.cap, m.capStore = cap, store
	if cap != nil {
		prev := cap.OnEnd
		cap.OnEnd = func(info capture.CaptureInfo) {
			m.onCaptureEnd(info)
			if prev != nil {
				prev(info)
			}
		}
	}
}

// CaptureStore returns the store where agent sound captures are kept, or nil.
func (m *Manager) CaptureStore() *capture.Store { return m.capStore }

// Capturer returns the sound capturer wired to the manager, or nil.
func (m *Manager) Capturer() *capture.Capturer { return m.cap }

// CaptureStream opens the profile's browser's sound capture stream
// (GET /audio, or GET /audio?handover=1 during planned segment rollover,
// on its control socket), for the capturer.
func (m *Manager) CaptureStream(ctx context.Context, profile string, handover bool) (io.ReadCloser, error) {
	u := "http://control/audio"
	if handover {
		u += "?handover=1"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	// The host is the profile's Unix socket; the path is fixed.
	resp, err := controlClient(m.layout.ControlSocket(profile)).Do(req) //nolint:gosec // Unix socket and fixed path
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		// The status alone: the container's words don't go to the log.
		_ = resp.Body.Close()
		return nil, fmt.Errorf("capture stream: %d", resp.StatusCode)
	}
	return resp.Body, nil
}

// CaptureVideoStream opens the profile's browser's video+audio capture stream
// (GET /video on its control socket) for the capturer, with optional region
// coordinates (screen pixels) and ?handover=1 during planned segment rollover.
func (m *Manager) CaptureVideoStream(ctx context.Context, profile string, region *capture.Region, handover bool) (io.ReadCloser, error) {
	u := "http://control/video"
	q := url.Values{}
	if handover {
		q.Set("handover", "1")
	}
	if region != nil {
		q.Set("x", strconv.Itoa(region.X))
		q.Set("y", strconv.Itoa(region.Y))
		q.Set("w", strconv.Itoa(region.W))
		q.Set("h", strconv.Itoa(region.H))
	}
	if enc := q.Encode(); enc != "" {
		u += "?" + enc
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	// The host is the profile's Unix socket; the path is fixed.
	resp, err := controlClient(m.layout.ControlSocket(profile)).Do(req) //nolint:gosec // Unix socket and fixed path
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		// The status alone: the container's words don't go to the log.
		_ = resp.Body.Close()
		return nil, fmt.Errorf("capture video stream: %d", resp.StatusCode)
	}
	return resp.Body, nil
}

// captureGateLocked builds the sound-capture gate inputs from l's state.
// m.mu must be held.
func (l *live) captureGateLocked() capture.Gate {
	return capture.Gate{
		Enabled:   l.allowCapture,
		Running:   l.sess.State == Running,
		NeedsHelp: l.sess.State == NeedsHelp,
		Human:     l.human,
		Paused:    l.recPauses > 0,
		Held:      l.holds > 0,
	}
}

// recapGateLocked evaluates the dedicated sound-capture gate and notifies
// the capturer whenever (allow, why) changes. It must run under m.mu before
// TakeControl, NeedsHelp, HoldSession, PauseRecording, session state changes,
// or RefreshCapture return, and only reopens once hand-back has fenced the
// takeover and emptied both clipboards.
func (m *Manager) recapGateLocked(l *live) {
	if m.cap == nil || l.capID == "" {
		return
	}
	if l.sess.State == Stopping || !l.sess.State.Live() {
		if l.capAllow || l.capWhy != capture.Off {
			l.capAllow, l.capWhy = false, capture.Off
			if m.capGateHook != nil {
				m.capGateHook(l.sess.ID, false, capture.Off)
			}
		}
		m.cap.EndSession(l.sess.ID)
		return
	}
	allow, why := l.captureGateLocked().Decide()
	if allow != l.capAllow || why != l.capWhy {
		l.capAllow, l.capWhy = allow, why
		if m.capGateHook != nil {
			m.capGateHook(l.sess.ID, allow, why)
		}
		m.cap.SetGate(l.sess.ID, allow, why)
	}
}

// RefreshCapture applies the profile's AllowSoundCapture setting to its
// running session at once, after the admin changed it. Turning the switch
// off stops any running capture immediately.
func (m *Manager) RefreshCapture(ctx context.Context, profile string) error {
	m.mu.Lock()
	// The save has happened: a request cancelled while it waited for the
	// lock must not leave the browser on the old setting.
	p, err := m.profiles.Get(context.WithoutCancel(ctx), profile)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	var done <-chan struct{}
	if l, ok := m.live[profile]; ok {
		l.allowCapture = p.AllowSoundCapture
		if !l.allowCapture && l.capID != "" && m.cap != nil {
			l.capAllow, l.capWhy = false, capture.Off
			if m.capGateHook != nil {
				m.capGateHook(l.sess.ID, false, capture.Off)
			}
			done = m.cap.Cancel(l.sess.ID, l.capID, "off", capture.Off)
		} else {
			m.recapGateLocked(l)
		}
	}
	m.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-time.After(captureStopWait):
		}
	}
	return nil
}

// StartCaptureOptions configures an agent sound or video+sound capture.
type StartCaptureOptions struct {
	MaxMinutes int
	Video      bool
	Region     *capture.Region
}

// StartCapture starts a sound capture on a running session for tokenID.
// maxMinutes defaults to 45 when 0 and is capped at 120. After registering
// the capture under m.mu, checkToken (when non-nil; otherwise the manager's
// SetTokenCheck callback) is called without the lock so a token revoked
// concurrently during the start request can never leave a capture running.
func (m *Manager) StartCapture(ctx context.Context, sessionID, tokenID, tokenName string, maxMinutes int, checkToken func() bool) (capture.CaptureInfo, error) {
	return m.StartCaptureWithOptions(ctx, sessionID, tokenID, tokenName, StartCaptureOptions{MaxMinutes: maxMinutes}, checkToken)
}

// StartCaptureWithOptions starts a sound or video+sound capture on a running
// session for tokenID. When opts.Region is set, it is clamped against the
// running session's screen dimensions and rounded down to even >= 2 pixels.
func (m *Manager) StartCaptureWithOptions(ctx context.Context, sessionID, tokenID, tokenName string, opts StartCaptureOptions, checkToken func() bool) (capture.CaptureInfo, error) {
	if opts.MaxMinutes < 0 || opts.MaxMinutes > capture.LimitMaxMinutes {
		return capture.CaptureInfo{}, capture.ErrInvalidMaxMinutes
	}
	m.mu.Lock()
	if m.cap == nil {
		m.mu.Unlock()
		return capture.CaptureInfo{}, ErrCaptureDisabled
	}
	l := m.findLocked(sessionID)
	if err := leaseRefusal(l); err != nil {
		m.mu.Unlock()
		return capture.CaptureInfo{}, err
	}
	if !l.allowCapture {
		m.mu.Unlock()
		return capture.CaptureInfo{}, ErrCaptureDisabled
	}
	if l.capID != "" || l.capStarting {
		m.mu.Unlock()
		return capture.CaptureInfo{}, capture.ErrCaptureActive
	}
	var clampedRegion *capture.Region
	if opts.Region != nil {
		clamped, err := capture.ClampRegion(*opts.Region, l.sess.Width, l.sess.Height)
		if err != nil {
			m.mu.Unlock()
			return capture.CaptureInfo{}, err
		}
		if opts.Video {
			clampedRegion = &clamped
		}
	}
	// Register the pending capture under m.mu so ConnectedTokens and
	// DisconnectToken see this token before the post-registration check runs.
	l.capStarting = true
	l.capTokenID = tokenID
	l.capTokenName = tokenName
	l.capRevoked = false
	m.mu.Unlock()

	started := false
	defer func() {
		if !started {
			m.mu.Lock()
			if l.capStarting && l.capID == "" {
				l.capStarting = false
				l.capTokenID = ""
				l.capTokenName = ""
				l.capRevoked = false
			}
			m.mu.Unlock()
		}
	}()

	if checkToken != nil {
		if !checkToken() {
			return capture.CaptureInfo{}, ErrRevoked
		}
	} else if err := m.checkToken(ctx, tokenID); err != nil {
		if errors.Is(err, ErrRevoked) {
			m.DisconnectToken(tokenID)
		}
		return capture.CaptureInfo{}, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if l.capRevoked {
		return capture.CaptureInfo{}, ErrRevoked
	}
	if m.findLocked(sessionID) != l {
		return capture.CaptureInfo{}, ErrNotRunning
	}
	if err := leaseRefusal(l); err != nil {
		return capture.CaptureInfo{}, err
	}
	if !l.allowCapture {
		return capture.CaptureInfo{}, ErrCaptureDisabled
	}
	allow, why := l.captureGateLocked().Decide()
	info, err := m.cap.Start(capture.StartRequest{
		SessionID:  sessionID,
		Profile:    l.sess.Profile,
		TokenID:    tokenID,
		TokenName:  tokenName,
		MaxMinutes: opts.MaxMinutes,
		Video:      opts.Video,
		Region:     clampedRegion,
		GateAllow:  allow,
		GateReason: why,
	})
	if err != nil {
		return capture.CaptureInfo{}, err
	}
	now := m.now()
	l.capStarting = false
	l.capID = info.ID
	l.capAllow = allow
	l.capWhy = why
	l.sess.CapturingBy = tokenName
	l.lastActivity = now
	started = true

	a := byCall(ctx, Activity{
		At:      now,
		Kind:    KindAction,
		Agent:   tokenName,
		What:    "Started a capture",
		TokenID: tokenID,
		Tool:    "start_capture",
	})
	if a.TokenID == "" {
		a.TokenID = tokenID
	}
	l.appendLocked(a)
	return info, nil
}

// CaptureStatus returns the live status of sessionID's active capture, if any.
func (m *Manager) CaptureStatus(sessionID string) (capture.CaptureInfo, bool) {
	if m.cap == nil {
		return capture.CaptureInfo{}, false
	}
	return m.cap.Status(sessionID)
}

// CaptureState reports whether sessionID currently has an active capture,
// whether its gate is paused, and the owning token's name.
func (m *Manager) CaptureState(sessionID string) (active bool, paused bool, tokenName string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.findLocked(sessionID)
	if l == nil || l.capID == "" {
		return false, false, ""
	}
	return true, !l.capAllow, l.capTokenName
}

// StopCapture stops the active capture on sessionID, keeping its files.
// When admin is false, only the owning token may stop it; another token
// receives capture.ErrNotFound so ownership is never leaked.
func (m *Manager) StopCapture(sessionID, actorTokenID, reason string, admin bool) (capture.CaptureInfo, error) {
	if m.cap == nil {
		return capture.CaptureInfo{}, capture.ErrNotFound
	}
	m.mu.Lock()
	l := m.findLocked(sessionID)
	if l == nil || l.capID == "" {
		m.mu.Unlock()
		return capture.CaptureInfo{}, capture.ErrNotFound
	}
	if !admin && l.capTokenID != actorTokenID {
		m.mu.Unlock()
		return capture.CaptureInfo{}, capture.ErrNotFound
	}
	capID := l.capID
	tokenName := l.capTokenName
	m.mu.Unlock()

	stopReason := reason
	if admin {
		if stopReason == "" || stopReason == "stopped" {
			stopReason = "admin"
		}
	} else {
		if stopReason == "" {
			stopReason = "stopped"
		}
	}

	info, err := m.cap.StopCapture(sessionID, capID, stopReason)
	if err != nil {
		return capture.CaptureInfo{}, err
	}

	if !admin && info.StopReason == stopReason {
		m.mu.Lock()
		if cur := m.findLocked(sessionID); cur == l {
			l.appendLocked(Activity{
				At:      m.now(),
				Kind:    KindAction,
				Agent:   tokenName,
				What:    formatCaptureStopped(info),
				TokenID: actorTokenID,
				Tool:    "stop_capture",
			})
		}
		m.mu.Unlock()
	}
	return info, nil
}

// onCaptureEnd is wired to capture.Capturer.OnEnd. It clears live capture
// fields, refreshes lastActivity so idle countdown starts from capture end,
// and logs a fixed-word activity entry outside recent_calls when the capture
// ended on its own or by the admin (rather than via the agent's StopCapture).
func (m *Manager) onCaptureEnd(info capture.CaptureInfo) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.findLocked(info.SessionID)
	if l == nil {
		return
	}
	now := m.now()
	if l.capID == info.ID {
		l.capID = ""
		l.capTokenID = ""
		l.capTokenName = ""
		l.capAllow = false
		l.capWhy = ""
		l.sess.CapturingBy = ""
		l.lastActivity = now
	}
	if msg := captureEndNote(info.StopReason); msg != "" {
		l.noteLocked(now, KindCapture, msg)
	}
}

func captureEndNote(stopReason string) string {
	switch stopReason {
	case "stopped":
		return ""
	case "admin":
		return "Sound capture stopped from the app"
	case "max_minutes":
		return "Sound capture ended: reached its time limit"
	case "revoked":
		return "Sound capture stopped: token revoked"
	case "off":
		return "Sound capture stopped: sound capture turned off"
	case "no_room":
		return "Sound capture stopped: no room left for captures"
	case "limit":
		return "Sound capture stopped: reached the capture size limit"
	case "stream_error":
		return "Sound capture stopped: audio stream lost"
	case "session_ended":
		return "Sound capture stopped: the browser stopped"
	default:
		return "Sound capture stopped"
	}
}

func formatCaptureStopped(info capture.CaptureInfo) string {
	return fmt.Sprintf("Stopped a capture (%s, %s)", formatCaptureDuration(info.DurationSeconds), formatCaptureBytes(info.TotalBytes))
}

func formatCaptureDuration(seconds float64) string {
	if seconds < 0 {
		seconds = 0
	}
	d := time.Duration(math.Round(seconds)) * time.Second
	return idleFor(d)
}

func formatCaptureBytes(n int64) string {
	if n < 0 {
		n = 0
	}
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1<<20:
		kb := (n + 512) / 1024
		if kb < 1 {
			kb = 1
		}
		return fmt.Sprintf("%d KB", kb)
	case n < 1<<30:
		mb := (n + (1 << 19)) >> 20
		if mb < 1 {
			mb = 1
		}
		return fmt.Sprintf("%d MB", mb)
	default:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	}
}
