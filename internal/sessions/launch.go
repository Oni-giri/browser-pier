package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Oni-giri/browser-pier/internal/docker"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/scrub"
)

func containerName(profile string) string { return "browserpier-" + profile }

// StartOptions are what a start may ask beyond the profile's settings.
type StartOptions struct {
	// Mode is the session's mode; "" means the profile's default.
	Mode profiles.Mode
	// AllowAds turns the profile's ad and tracker blocking off for this
	// session, a running one included. Blocking can only be turned off
	// this way, never on, and the profile's setting doesn't change.
	AllowAds bool
	// Fresh starts with no restored tabs from the last run (removing
	// Chromium's saved session files before launch while keeping cookies
	// and logins). If a session is already running for the profile,
	// StartWith attaches to it as usual and leaves its open tabs alone.
	Fresh bool
	// By is the name of the agent's token starting it, if an agent is.
	By string
	// FromApp: the admin starts it from the web UI. The run's log then
	// starts with "Started from the app" (or "Started clean from the app"
	// when Fresh is set).
	FromApp bool
}

// Start starts the profile's browser, or attaches to it if it is already
// starting or running (attached is then true). It returns once the browser
// is ready or has failed. mode "" means the profile's default.
func (m *Manager) Start(ctx context.Context, profile string, mode profiles.Mode) (s Session, attached bool, err error) {
	return m.StartWith(ctx, profile, StartOptions{Mode: mode})
}

// StartWith is Start with options.
func (m *Manager) StartWith(ctx context.Context, profile string, opts StartOptions) (s Session, attached bool, err error) {
	for {
		if m.ctx.Err() != nil {
			return Session{}, false, ErrClosed
		}
		m.mu.Lock()
		l, ok := m.live[profile]
		var st State
		if ok {
			st = l.sess.State
		}
		m.mu.Unlock()
		if ok {
			if st == Stopping || !st.Live() {
				if err := m.waitEnding(ctx, l); err != nil {
					return Session{}, false, err
				}
				continue
			}
			s, attached, err := m.awaitStart(ctx, l, true)
			if err == nil && s.State != Stopping && s.State.Live() && opts.AllowAds {
				if s.BlockAds {
					s = m.allowAds(ctx, l)
				} else if s.AdListMissing {
					// Nothing to turn off, but it is off now by the agent's
					// choice, not for want of a list.
					_ = m.updateLive(l, func(s *Session) { s.AdListMissing = false })
					s = m.snapshot(l)
				}
			}
			if (err == nil || (st != Starting && errors.Is(err, ErrStartFailed))) && (s.State == Stopping || !s.State.Live()) {
				// The browser we tried to attach to had already started
				// and ended (stopped or crashed) as we attached: wait
				// for it to finish releasing the profile and start fresh.
				if err := m.waitEnding(ctx, l); err != nil {
					return Session{}, false, err
				}
				continue
			}
			return s, attached, err
		}
		l, p, again, err := m.admitAndBegin(ctx, profile, opts)
		if err != nil {
			return Session{}, false, err
		}
		if again {
			continue // another start got there first: attach to it
		}
		if !m.spawn(func() { m.launch(l, p) }) {
			m.end(l, "", func(s *Session) StopReason {
				s.State, s.Error = Failed, "BrowserPier was shutting down"
				return stopShutdown // not a failure: no webhook is told
			})
			return Session{}, false, ErrClosed
		}
		s, attached, err = m.awaitStart(ctx, l, false)
		if err == nil && (s.State == Stopping || !s.State.Live()) {
			m.mu.Lock()
			draining := m.draining
			m.mu.Unlock()
			if draining {
				return Session{}, false, ErrClosed
			}
			const why = "the browser was stopped as it started"
			if s.Error == "" {
				s.Error = why
			}
			return s, attached, fmt.Errorf("%w: %s", ErrStartFailed, why)
		}
		return s, attached, err
	}
}

// admitAndBegin makes room for a new browser and records its session, one
// start at a time: the admission lock is held from the memory check until
// the session counts towards memory. again is true if a session for the
// profile appeared meanwhile, to attach to instead.
func (m *Manager) admitAndBegin(ctx context.Context, profile string, opts StartOptions) (l *live, p profiles.Profile, again bool, err error) {
	mode := opts.Mode
	// Check committed visibility before stopping anyone's browser or
	// revealing an uncommitted new import as held (#127).
	p, err = m.profiles.Get(ctx, profile)
	if err != nil {
		return nil, p, false, err
	}
	if p.ImportState == profiles.ImportNew {
		return nil, profiles.Profile{}, false, profiles.ErrNotFound
	}
	if mode != "" && mode != profiles.ModeAPI && mode != profiles.ModeVisual {
		return nil, p, false, fmt.Errorf("mode %q: want %q or %q", mode, profiles.ModeAPI, profiles.ModeVisual)
	}
	m.admit.Lock()
	defer m.admit.Unlock()
	if m.hasLive(profile) {
		return nil, p, true, nil
	}
	if p, err = m.profiles.Get(ctx, profile); err != nil {
		return nil, p, false, err
	}
	if p.ImportState == profiles.ImportNew {
		return nil, profiles.Profile{}, false, profiles.ErrNotFound
	}
	if m.isHeld(profile) {
		return nil, p, false, ErrProfileHeld
	}
	if err := m.makeRoom(ctx); err != nil {
		return nil, p, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.live[profile]; ok {
		return nil, p, true, nil
	}
	l, p, err = m.begin(ctx, profile, opts)
	return l, p, false, err
}

func (m *Manager) hasLive(profile string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.live[profile]
	return ok
}

func (m *Manager) isHeld(profile string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.held[profile] || m.importing[profile] != nil
}

// begin records a new Starting session. m.mu must be held.
func (m *Manager) begin(ctx context.Context, profile string, opts StartOptions) (*live, profiles.Profile, error) {
	mode := opts.Mode
	if m.draining {
		return nil, profiles.Profile{}, ErrClosed
	}
	p, err := m.profiles.Get(ctx, profile)
	if err != nil {
		return nil, p, err
	}
	if p.ImportState == profiles.ImportNew {
		return nil, profiles.Profile{}, profiles.ErrNotFound
	}
	if m.held[profile] || m.importing[profile] != nil {
		return nil, profiles.Profile{}, ErrProfileHeld
	}
	if mode == "" {
		mode = p.DefaultMode
	}
	if mode != profiles.ModeAPI && mode != profiles.ModeVisual {
		return nil, p, fmt.Errorf("mode %q: want %q or %q", mode, profiles.ModeAPI, profiles.ModeVisual)
	}
	now := m.now()
	// With no live session in memory, any live row for this profile is
	// stale, left by a save that failed; clear it so the profile isn't stuck.
	if _, err := m.db.ExecContext(ctx, `UPDATE sessions SET state = 'failed', error = 'its final state was never saved', updated_at = ?
		WHERE profile = ? AND state IN ('starting', 'running', 'needs_help', 'stopping')`, now.UnixMilli(), profile); err != nil {
		return nil, p, err
	}
	// A profile with a vault login starts with Chromium's password manager
	// off, and the session says so.
	linked, err := m.profiles.HasLogin(ctx, profile)
	if err != nil {
		return nil, p, err
	}
	s := Session{ID: newID(), Profile: profile, Mode: mode, State: Starting, CreatedAt: now, UpdatedAt: now, BlockAds: p.BlockAds && !opts.AllowAds,
		Width: p.Width, Height: p.Height, // the profile launch starts it with
		PasswordManagerDisabled: linked}
	if err := insertSession(ctx, m.db, s); err != nil {
		return nil, p, err
	}
	l := newLive(m.ctx, s)
	l.lastActivity = now
	l.record = p.Record
	l.allowCapture = p.AllowSoundCapture
	l.startedBy, l.fromApp, l.fresh = opts.By, opts.FromApp, opts.Fresh
	if opts.FromApp {
		what := startedFromApp
		if opts.Fresh {
			what = startedCleanFromApp
		}
		l.noteLocked(now, KindSession, what)
	}
	m.live[profile] = l
	return l, p, nil
}

func (m *Manager) awaitStart(ctx context.Context, l *live, attached bool) (Session, bool, error) {
	if err := m.wait(ctx, l.ready); err != nil {
		return Session{}, attached, err
	}
	s := m.snapshot(l)
	if s.State == Failed {
		return s, attached, fmt.Errorf("%w: %s", ErrStartFailed, s.Error)
	}
	return s, attached, nil
}

// waitEnding waits for a stopping or ended session to release the profile.
// If a concurrent Stop fails and puts the browser back Running or NeedsHelp,
// waitEnding returns nil once that stop attempt ends so StartWith can
// re-check and attach to the live session instead of waiting on l.done.
func (m *Manager) waitEnding(ctx context.Context, l *live) error {
	m.mu.Lock()
	attempt := l.stop
	st := l.sess.State
	m.mu.Unlock()
	if st != Stopping && st.Live() {
		return nil
	}
	if attempt != nil {
		select {
		case <-attempt.done:
			if m.ctx.Err() != nil {
				return ErrClosed
			}
			if attempt.err != nil {
				return nil
			}
		case <-l.done:
			if m.ctx.Err() != nil {
				return ErrClosed
			}
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-m.ctx.Done():
			return ErrClosed
		}
	}
	return m.wait(ctx, l.done)
}

// launch creates and starts the container, then waits for it to be ready.
func (m *Manager) launch(l *live, p profiles.Profile) {
	id := m.snapshot(l).ID
	ctx, cancel := context.WithTimeout(m.ctx, createTimeout)
	defer cancel()

	if err := m.prepare(p.Name, id); err != nil {
		m.abort(l, "", fmt.Sprintf("preparing the profile folder: %v", err))
		return
	}
	if l.fresh {
		if err := forgetTabs(m.layout.dir(p.Name, "chrome")); err != nil {
			m.abort(l, "", fmt.Sprintf("forgetting the profile's saved tabs: %v", err))
			return
		}
		m.log.Info("starting clean: not reopening the profile's saved tabs", "profile", p.Name, "session", id)
	} else if err := m.forgetTabsIfFilled(ctx, p.Name, id); err != nil {
		m.abort(l, "", fmt.Sprintf("closing the tabs of a session a secret was typed into: %v", err))
		return
	}
	proxy, err := m.writeProxyFile(ctx, p)
	if err != nil {
		m.abort(l, "", fmt.Sprintf("handing over the proxy: %v", err))
		return
	}
	if hide := scrub.New(proxySecrets(proxy)); hide != nil {
		m.mu.Lock()
		l.proxyHide = hide
		m.mu.Unlock()
	}
	wantBlocking := m.snapshot(l).BlockAds
	blocking, err := m.writeBlockFile(p.Name, wantBlocking)
	if err != nil {
		m.abort(l, "", fmt.Sprintf("handing over the ad and tracker list: %v", err))
		return
	}
	if wantBlocking && !blocking {
		// No list yet: the session says what the browser does, which is
		// block nothing, and why.
		if err := m.update(l, func(s *Session) { s.BlockAds, s.AdListMissing = false, true }); err != nil {
			m.abort(l, "", fmt.Sprintf("saving the session: %v", err))
			return
		}
	}
	// A container left behind by a crash would hold the name.
	if err := m.rt.RemoveStale(ctx, containerName(p.Name), p.Name); err != nil {
		m.abort(l, "", err.Error())
		return
	}
	spec := docker.BrowserSpec{
		Name:       containerName(p.Name),
		Profile:    p.Name,
		Session:    id,
		ProfileDir: m.layout.hostDir(p.Name, "chrome"),
		ControlDir: m.layout.hostDir(p.Name, "run"),
		FilesDir:   m.layout.hostDir(p.Name, "files"),
		User:       docker.User(m.layout.UID, m.layout.GID),
		Screen:     p.Screen(),
		MountCheck: id,
		Env: []string{
			"BROWSERPIER_GEOIP_URL=" + m.geoURL,
			"BROWSERPIER_GEO_COUNTRY=" + p.Location.Country,
			"BROWSERPIER_GEO_TZ=" + p.Location.TimeZone,
			"BROWSERPIER_TZ_OVERRIDE=" + p.TimeZone,
			"BROWSERPIER_LOCALE_OVERRIDE=" + p.Locale,
			"BROWSERPIER_LOCAL_NETWORK=" + strconv.FormatBool(p.LocalNetwork),
			"BROWSERPIER_HOST_IPS=" + m.hostIPs,
			"BROWSERPIER_BLOCK_ADS=" + strconv.FormatBool(blocking),
			// Visual mode turns on Chromium's accessibility, for its
			// element tree (PROJ-150); fixed for the session, as its
			// mode is. The guard allows it (internal/docker/guard.go).
			"BROWSERPIER_MODE=" + string(m.snapshot(l).Mode),
		},
	}
	if m.snapshot(l).PasswordManagerDisabled {
		if err := m.writeVaultPolicy(); err != nil {
			m.abort(l, "", fmt.Sprintf("writing the password manager policy: %v", err))
			return
		}
		spec.VaultPolicy = filepath.Join(m.layout.HostDataDir, docker.VaultPolicyPath)
	}
	var cid string
	for retried := false; ; retried = true {
		var err error
		cid, err = m.rt.Create(ctx, spec)
		if errors.Is(err, docker.ErrOutsideEnvelope) {
			// It says which container it refused, and why.
			m.abort(l, "", err.Error())
			return
		}
		if err != nil {
			m.abort(l, "", fmt.Sprintf("creating the browser container: %v", err))
			return
		}
		if err := m.update(l, func(s *Session) { s.ContainerID = cid }); err != nil {
			// Unrecorded, the container would be stopped as a stray after a restart.
			m.abort(l, cid, fmt.Sprintf("saving the session: %v", err))
			return
		}
		err = m.rt.Start(ctx, cid)
		if err == nil {
			break
		}
		// The AppArmor profile BrowserPier chose was unloaded since, say with
		// apparmor_parser -R: the runtime checks again at the next Create.
		if !retried && errors.Is(err, docker.ErrAppArmorNotLoaded) {
			m.log.Warn("the browser's AppArmor profile isn't loaded any more; choosing again", "profile", p.Name, "err", err)
			if rmErr := m.rt.Remove(ctx, cid); rmErr == nil {
				continue
			}
		}
		m.abort(l, cid, fmt.Sprintf("starting the browser container: %v", err))
		return
	}
	m.watch(l, cid)
	m.awaitReady(l, cid)
}

// awaitReady polls the control socket until the browser answers, the
// container exits, or ReadyTimeout passes.
func (m *Manager) awaitReady(l *live, cid string) {
	sock := m.layout.ControlSocket(m.snapshot(l).Profile)
	deadline := time.NewTimer(m.readyTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		if healthy(m.ctx, sock) {
			m.recordLocation(sock, m.snapshot(l).Profile)
			m.logNetwork(sock, m.snapshot(l).Profile)
			select {
			case <-l.done:
				return
			default:
			}
			err := m.update(l, func(s *Session) {
				if s.State == Starting {
					s.State = Running
				}
			})
			if err != nil {
				m.mu.Lock()
				l.failure = fmt.Sprintf("saving the session: %v", err)
				m.mu.Unlock()
				m.stopContainer(cid)
				return
			}
			l.markReady()
			return
		}
		select {
		case <-l.done:
			return
		case <-m.ctx.Done():
			return
		case <-deadline.C:
			m.mu.Lock()
			l.failure = fmt.Sprintf("the browser wasn't ready after %s", m.readyTimeout)
			m.mu.Unlock()
			m.stopContainer(cid)
			return
		case <-tick.C:
		}
	}
}

func healthy(ctx context.Context, sock string) bool {
	c := controlClient(sock)
	c.Timeout = time.Second
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://control/healthz", nil)
	if err != nil {
		return false
	}
	resp, err := c.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// proxyFile is where the proxy URL waits for the entrypoint, which reads
// and deletes it before Chromium starts (images/chromium/entrypoint).
const proxyFile = "proxy.json"

// writeProxyFile hands the profile's proxy, credentials included, to the
// browser container through its control folder, never its environment.
// A template's {sticky} is filled in here, and only here, with the
// profile's own token: what is stored and shown to the admin stays the
// template. It returns the URL it wrote, filled in, or "" for none.
func (m *Manager) writeProxyFile(ctx context.Context, p profiles.Profile) (string, error) {
	root, err := os.OpenRoot(m.layout.dir(p.Name, "run"))
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	if err := root.Remove(proxyFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if p.Proxy == "" {
		return "", nil
	}
	proxy := p.Proxy
	if profiles.HasSticky(proxy) {
		// Read again rather than taken from p: a profile from before
		// tokens gets its own here, once.
		tok, err := m.profiles.StickyToken(ctx, p.Name)
		if err != nil {
			return "", err
		}
		proxy = profiles.FillSticky(proxy, tok)
	}
	b, err := json.Marshal(map[string]string{"url": proxy})
	if err != nil {
		return "", err
	}
	f, err := root.OpenFile(proxyFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if os.Getuid() == 0 {
		if err := f.Chown(m.layout.UID, m.layout.GID); err != nil {
			_ = f.Close()
			return "", err
		}
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return proxy, err
}

// proxySecrets are the parts of a proxy URL that name the proxy or its
// account, in the forms a log could quote them: the URL as given and as
// net/url writes it (with the password masked too), its user info raw,
// escaped and decoded, and its host with and without the port, lowercased
// (as a resolver or TLS error writes a name) and, for an IP, in its
// canonical form. A browser's log can quote them (an older image's dial
// or TLS error, PROJ-205), and its last line reaches agents (a session's
// last_log and error), so they are hidden there. A bare host name with no
// dot (a container's name, "proxy") is left out: it would hide ordinary
// words; with its port it is hidden all the same.
func proxySecrets(raw string) []string {
	if raw == "" {
		return nil
	}
	out := []string{raw}
	if _, rest, ok := strings.Cut(raw, "://"); ok {
		authority, _, _ := strings.Cut(rest, "/")
		if at := strings.LastIndex(authority, "@"); at >= 0 {
			user, pass, hasPass := strings.Cut(authority[:at], ":")
			out = append(out, authority[:at], user)
			if hasPass {
				out = append(out, pass)
			}
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return out
	}
	out = append(out, u.String(), u.Redacted())
	host := u.Hostname()
	hosts := []string{host, strings.ToLower(host)}
	if ip, err := netip.ParseAddr(host); err == nil {
		hosts = append(hosts, ip.String(), ip.Unmap().String())
	}
	for _, h := range hosts {
		out = append(out, net.JoinHostPort(h, u.Port()))
		if strings.Contains(h, ".") || strings.Contains(h, ":") {
			out = append(out, h)
		}
	}
	if u.User != nil {
		name := u.User.Username()
		out = append(out, u.User.String(), name, url.User(name).String())
		if pw, ok := u.User.Password(); ok {
			out = append(out, pw, strings.TrimPrefix(url.UserPassword("", pw).String(), ":"))
		}
	}
	return out
}

// proxyHideFor hides the parts of p's proxy, its {sticky} filled in with
// the profile's token, as a start gave it to the browser. For a browser
// picked up after a restart (Reconcile), whose start this BrowserPier
// didn't see.
func proxyHideFor(p profiles.Profile) *scrub.Scrubber {
	proxy := p.Proxy
	if profiles.HasSticky(proxy) && p.StickyToken != "" {
		proxy = profiles.FillSticky(proxy, p.StickyToken)
	}
	return scrub.New(proxySecrets(proxy))
}

// scrubLogLine hides sc's secrets in a container's log line, but not in
// its leading time= and level= fields: a secret that happens to be a
// word such as ERROR must not hide what the line is (entrypointError).
func scrubLogLine(sc *scrub.Scrubber, line string) string {
	head, rest := "", line
	for _, field := range []string{"time=", "level="} {
		if !strings.HasPrefix(rest, field) {
			continue
		}
		f, after, ok := strings.Cut(rest, " ")
		if !ok {
			break
		}
		head, rest = head+f+" ", after
	}
	return head + sc.String(rest)
}

// removeProxyFile deletes the credentials if the browser never read them.
func (m *Manager) removeProxyFile(profile string) {
	root, err := os.OpenRoot(m.layout.dir(profile, "run"))
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()
	_ = root.Remove(proxyFile)
}

// recordLocation saves where the browser found itself, so the next start
// can keep the same time zone (see the entrypoint's decideGeo).
func (m *Manager) recordLocation(sock, profile string) {
	ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://control/geo", nil)
	resp, err := controlClient(sock).Do(req)
	if err != nil {
		return
	}
	defer func() { _ = resp.Body.Close() }()
	var g struct {
		IP       string `json:"ip"`
		Country  string `json:"country"`
		TimeZone string `json:"time_zone"`
		Source   string `json:"source"`
		Warning  string `json:"warning"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&g) != nil {
		return
	}
	if g.Warning != "" {
		m.log.Warn("browser location", "profile", profile, "warning", g.Warning)
	}
	if g.Source != "lookup" {
		return
	}
	loc := profiles.Location{Country: g.Country, TimeZone: g.TimeZone, IP: g.IP, CheckedAt: m.now()}
	if err := m.profiles.SetLocation(ctx, profile, loc); err != nil {
		m.log.Warn("saving the browser's location", "profile", profile, "err", err)
	}
}

// logNetwork logs why the browser's Chromium has no network namespace of
// its own, if it hasn't (see the entrypoint's startChromium). An image
// from before answers 404, and says nothing.
func (m *Manager) logNetwork(sock, profile string) {
	ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://control/network", nil)
	resp, err := controlClient(sock).Do(req)
	if err != nil {
		return
	}
	defer func() { _ = resp.Body.Close() }()
	var n struct {
		Warning string `json:"warning"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&n) != nil {
		return
	}
	if n.Warning != "" {
		m.log.Warn("browser network", "profile", profile, "warning", n.Warning)
	}
}
