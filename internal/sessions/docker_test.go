//go:build docker

// These tests start real browser containers through the session manager.
// They need Docker (or Podman's Docker API) and BROWSERPIER_TEST_IMAGE; see
// `make test-docker`. BROWSERPIER_TEST_SITE_HOST is how a browser container
// reaches this machine (default: the Docker bridge's gateway), and
// BROWSERPIER_USERNS_MODE is passed through ("keep-id" under rootless Podman).
package sessions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Oni-giri/browser-pier/internal/archive"
	"github.com/Oni-giri/browser-pier/internal/browsertest"
	"github.com/Oni-giri/browser-pier/internal/db"
	"github.com/Oni-giri/browser-pier/internal/docker"
	"github.com/Oni-giri/browser-pier/internal/profiles"
)

type realFixture struct {
	t      *testing.T
	dir    string
	layout Layout
	rt     *docker.Client
}

func newRealFixture(t *testing.T) *realFixture {
	t.Helper()
	image := os.Getenv("BROWSERPIER_TEST_IMAGE")
	if image == "" {
		t.Skip("BROWSERPIER_TEST_IMAGE not set; run `make test-docker`")
	}
	// Each test is its own BrowserPier: tests running in parallel must not
	// take each other's containers for strays.
	rt, err := docker.New(docker.Options{Image: image, UsernsMode: os.Getenv("BROWSERPIER_USERNS_MODE"), User: docker.User(os.Getuid(), os.Getgid()), Instance: fmt.Sprintf("test%d", time.Now().UnixNano())})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	dir, err := os.MkdirTemp("", "bp") // short, for socket paths
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := rt.UseDataDir(context.Background(), dir, dir); err != nil {
		t.Fatal(err)
	}
	return &realFixture{t: t, dir: dir, rt: rt,
		layout: Layout{DataDir: dir, HostDataDir: dir, UID: os.Getuid(), GID: os.Getgid()}}
}

// manager opens a Manager as a freshly started orchestrator would.
func (f *realFixture) manager(layout Layout) *Manager {
	f.t.Helper()
	d, err := db.Open(context.Background(), filepath.Join(f.dir, "browserpier.db"))
	if err != nil {
		f.t.Fatal(err)
	}
	m, err := NewManager(d, f.rt, layout, slog.New(slog.NewTextHandler(testWriter{f.t}, nil)))
	if err != nil {
		f.t.Fatal(err)
	}
	if err := m.Reconcile(context.Background()); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() {
		// Leave nothing running, even if the test failed half way.
		for _, s := range m.List() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			_, _ = m.Stop(ctx, s.ID)
			cancel()
		}
		m.Close()
		_ = d.Close()
	})
	return m
}

func (f *realFixture) profile(m *Manager) string {
	f.t.Helper()
	p := profiles.New(fmt.Sprintf("t%d", time.Now().UnixNano()%1e9))
	p.Width, p.Height = 1280, 800
	// The test sites are on the Docker host: the local network.
	p.LocalNetwork = true
	if _, err := m.Profiles().Create(context.Background(), p); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", containerName(p.Name)).Run() })
	return p.Name
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(b []byte) (int, error) {
	w.t.Log(strings.TrimSpace(string(b)))
	return len(b), nil
}

func startRunning(t *testing.T, m *Manager, profile string) Session {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	s, attached, err := m.Start(ctx, profile, "")
	if err != nil || attached || s.State != Running {
		t.Fatalf("Start = %+v, attached %t, %v", s, attached, err)
	}
	return s
}

func stopCleanly(t *testing.T, m *Manager, id string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	s, err := m.Stop(ctx, id)
	if err != nil || s.State != Stopped {
		t.Fatalf("Stop = %+v, %v", s, err)
	}
}

// TestLoginSurvivesStopAndStart is PROJ-5's done-when, end to end through
// the orchestrator: log in, stop, start again, still logged in.
func TestLoginSurvivesStopAndStart(t *testing.T) {
	f := newRealFixture(t)
	m := f.manager(f.layout)
	name := f.profile(m)
	site := browsertest.NewSite(t, browsertest.SiteHost(t))

	s := startRunning(t, m, name)
	control := browsertest.ControlClient(f.layout.ControlSocket(name))
	p := browsertest.Page(t, control)
	token := site.Login(t, p)
	p.Close()

	again, attached, err := m.Start(context.Background(), name, profiles.ModeAPI)
	if err != nil || !attached || again.ID != s.ID {
		t.Fatalf("second Start = %+v, attached %t, %v; want the running session", again, attached, err)
	}
	stopCleanly(t, m, s.ID)

	// The profile's files belong to the orchestrator's user, so it can
	// export them and read downloads.
	st, err := os.Stat(filepath.Join(f.dir, "profiles", name, "chrome", "Default", "Cookies"))
	if err != nil {
		t.Fatal(err)
	}
	if uid := st.Sys().(*syscall.Stat_t).Uid; int(uid) != os.Getuid() {
		t.Fatalf("Cookies is owned by uid %d, want %d", uid, os.Getuid())
	}

	next := startRunning(t, m, name)
	if next.ID == s.ID {
		t.Fatal("a new start reused the old session")
	}
	if got := site.Account(t, browsertest.Page(t, control)); got != token {
		t.Fatalf("after stop and start the site saw session %q, want %q", got, token)
	}
	stopCleanly(t, m, next.ID)
}

// TestSessionCookieLoginSurvivesIdleAutoStop is PROJ-112 through the
// orchestrator: a login kept in a session-only cookie survives the idle
// auto-stop, not only a stop someone asked for.
func TestSessionCookieLoginSurvivesIdleAutoStop(t *testing.T) {
	f := newRealFixture(t)
	m := f.manager(f.layout)
	// The idle check reads the manager's clock; this test moves it on.
	var ahead atomic.Int64
	m.now = func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }
	name := f.profile(m)
	site := browsertest.NewSite(t, browsertest.SiteHost(t))
	site.SessionCookie()

	s := startRunning(t, m, name)
	control := browsertest.ControlClient(f.layout.ControlSocket(name))
	p := browsertest.Page(t, control)
	token := site.Login(t, p)
	p.Close()

	ahead.Store(int64(time.Hour)) // past the profile's 15-minute auto-stop
	m.stopIdle(context.Background())
	if got, err := m.Get(context.Background(), s.ID); err != nil || got.State != Stopped {
		t.Fatalf("after the idle check the session is %+v (%v), want it stopped", got, err)
	}
	ahead.Store(0)

	next := startRunning(t, m, name)
	if got := site.Account(t, browsertest.Page(t, control)); got != token {
		t.Fatalf("after the idle auto-stop the site saw session %q, want %q: the session-only cookie was lost", got, token)
	}
	stopCleanly(t, m, next.ID)
}

// TestTabsWithASecretArentReopened is PROJ-125's guard on PROJ-112: a
// tab that showed a secret typed into the last session isn't reopened by
// the next start (its scrubber wouldn't know the value), while the login,
// a session-only cookie, survives. It also checks that this Chromium
// keeps its tabs where forgetTabs looks (Default/Sessions).
func TestTabsWithASecretArentReopened(t *testing.T) {
	f := newRealFixture(t)
	m := f.manager(f.layout)
	name := f.profile(m)
	site := browsertest.NewSite(t, browsertest.SiteHost(t))
	site.SessionCookie()

	s := startRunning(t, m, name)
	control := browsertest.ControlClient(f.layout.ControlSocket(name))
	p := browsertest.Page(t, control)
	token := site.Login(t, p)
	const secret = "s3cret-Fill-77"
	p.Navigate(site.URL + "/login?code=" + secret)
	p.Close()
	if err := m.RegisterSecret(s.ID, secret); err != nil {
		t.Fatal(err)
	}
	stopCleanly(t, m, s.ID)
	saved, err := os.ReadDir(filepath.Join(f.dir, "profiles", name, "chrome", "Default", "Sessions"))
	if err != nil || len(saved) == 0 {
		t.Fatalf("Chromium kept its tabs somewhere else than Default/Sessions (%d files, %v)", len(saved), err)
	}

	next := startRunning(t, m, name)
	// Chromium would have reopened the tab by now.
	time.Sleep(3 * time.Second)
	resp, err := control.Get("http://control/cdp/json/list")
	if err != nil {
		t.Fatal(err)
	}
	var targets []struct{ Type, URL string }
	err = json.NewDecoder(resp.Body).Decode(&targets)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	for _, tg := range targets {
		if strings.Contains(tg.URL, secret) {
			t.Fatalf("the tab with the secret was reopened: %+v", targets)
		}
	}
	if got := site.Account(t, browsertest.Page(t, control)); got != token {
		t.Fatalf("after the start the site saw session %q, want %q: the session-only login was lost", got, token)
	}
	stopCleanly(t, m, next.ID)
}

// TestLoginSurvivesExportAndImport: a profile exported and imported under
// another name is still logged in, whether its login is a persistent or a
// session-only cookie.
func TestLoginSurvivesExportAndImport(t *testing.T) {
	t.Run("persistent cookie", func(t *testing.T) { loginSurvivesExportAndImport(t, false) })
	t.Run("session cookie", func(t *testing.T) { loginSurvivesExportAndImport(t, true) })
}

func loginSurvivesExportAndImport(t *testing.T, sessionOnly bool) {
	f := newRealFixture(t)
	m := f.manager(f.layout)
	name := f.profile(m)
	site := browsertest.NewSite(t, browsertest.SiteHost(t))
	if sessionOnly {
		site.SessionCookie()
	}

	s := startRunning(t, m, name)
	p := browsertest.Page(t, browsertest.ControlClient(f.layout.ControlSocket(name)))
	token := site.Login(t, p)
	p.Close()
	stopCleanly(t, m, s.ID)

	release, err := m.Hold(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.Start(context.Background(), name, ""); !errors.Is(err, ErrProfileHeld) {
		t.Fatalf("start during an export: %v", err)
	}
	var buf bytes.Buffer
	const pass = "correct horse battery"
	if err := archive.Export(&buf, f.layout.ProfileDir(name), archive.Manifest{}, pass); err != nil {
		t.Fatal(err)
	}
	release()

	copyName := name + "c"
	if _, err := archive.Import(&buf, pass, f.layout.ProfileDir(copyName), archive.DefaultLimits); err != nil {
		t.Fatal(err)
	}
	cp := profiles.New(copyName)
	cp.Width, cp.Height, cp.LocalNetwork = 1280, 800, true
	if _, err := m.Profiles().Create(context.Background(), cp); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", containerName(copyName)).Run() })

	next := startRunning(t, m, copyName)
	if got := site.Account(t, browsertest.Page(t, browsertest.ControlClient(f.layout.ControlSocket(copyName)))); got != token {
		t.Fatalf("the imported copy is signed in as %q, want %q", got, token)
	}
	stopCleanly(t, m, next.ID)
}

// TestBrowserSurvivesOrchestratorRestart: restarting the orchestrator must
// not stop browsers; the new one picks them up.
func TestBrowserSurvivesOrchestratorRestart(t *testing.T) {
	f := newRealFixture(t)
	m := f.manager(f.layout)
	name := f.profile(m)
	s := startRunning(t, m, name)
	m.Close()

	m2 := f.manager(f.layout)
	got, ok := m2.Live(name)
	if !ok || got.ID != s.ID || got.State != Running {
		t.Fatalf("after restart: %+v, %t; want the same running session", got, ok)
	}
	// The adopted browser still answers, with its sandbox on under the
	// orchestrator's container settings.
	p := browsertest.Page(t, browsertest.ControlClient(f.layout.ControlSocket(name)))
	p.Navigate("chrome://sandbox/")
	deadline := time.Now().Add(10 * time.Second)
	for {
		text, _ := p.Eval("document.body.innerText").(string)
		if strings.Contains(text, "You are adequately sandboxed") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("chrome://sandbox says:\n%s", text)
		}
		time.Sleep(200 * time.Millisecond)
	}
	p.Close()
	stopCleanly(t, m2, s.ID)
}

// TestWrongHostPathFailsLoudly: if the orchestrator's idea of the data
// dir's host path is wrong, the browser must refuse to start rather than
// open an empty profile.
func TestWrongHostPathFailsLoudly(t *testing.T) {
	f := newRealFixture(t)
	elsewhere, err := os.MkdirTemp("", "bpx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(elsewhere) })
	wrong := f.layout
	wrong.HostDataDir = elsewhere
	m := f.manager(wrong)
	name := f.profile(m)
	for _, sub := range []string{"chrome", "run", "files"} { // Docker refuses bind sources that don't exist
		if err := os.MkdirAll(filepath.Join(elsewhere, "profiles", name, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	// The runtime knows the data dir at another host path than the
	// sessions' layout: the create guard refuses the mounts before Docker
	// sees them (PROJ-159).
	s, _, err := m.Start(ctx, name, "")
	if !errors.Is(err, ErrStartFailed) || s.State != Failed || !strings.Contains(s.Error, "refused to create the browser container: HostConfig.Mounts[0].Source") {
		t.Fatalf("Start = %+v, %v; want the guard's refusal", s, err)
	}
	// Both wrong alike, as a wrong BROWSERPIER_HOST_DATA_DIR makes them:
	// the guard can't tell, and the entrypoint's mount check does.
	if err := f.rt.UseDataDir(ctx, elsewhere, elsewhere); err != nil {
		t.Fatal(err)
	}
	s, _, err = m.Start(ctx, name, "")
	if !errors.Is(err, ErrStartFailed) || s.State != Failed {
		t.Fatalf("Start = %+v, %v; want a failure", s, err)
	}
	if !strings.Contains(s.LastLog, "not the folder the orchestrator prepared") {
		t.Fatalf("last log line %q doesn't explain the mount mismatch", s.LastLog)
	}
	if entries, _ := os.ReadDir(filepath.Join(elsewhere, "profiles", name, "chrome")); len(entries) != 0 {
		t.Fatalf("Chromium wrote into the wrong folder: %v", entries)
	}
}

type pageTarget struct {
	Type string `json:"type"`
	URL  string `json:"url"`
}

func listPages(t *testing.T, control *http.Client) []pageTarget {
	t.Helper()
	resp, err := control.Get("http://control/cdp/json/list")
	if err != nil {
		t.Fatal(err)
	}
	var all []pageTarget
	err = json.NewDecoder(resp.Body).Decode(&all)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	var pages []pageTarget
	for _, tg := range all {
		if tg.Type == "page" {
			pages = append(pages, tg)
		}
	}
	return pages
}

func openTabs(t *testing.T, control *http.Client, urls []string) {
	t.Helper()
	resp, err := control.Get("http://control/cdp/json/version")
	if err != nil {
		t.Fatal(err)
	}
	var version struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	err = json.NewDecoder(resp.Body).Decode(&version)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	idx := strings.Index(version.WebSocketDebuggerURL, "/devtools/")
	if idx < 0 {
		t.Fatalf("unexpected webSocketDebuggerUrl %q", version.WebSocketDebuggerURL)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	//nolint:bodyclose // after an upgrade the connection owns the body
	conn, _, err := websocket.Dial(ctx, "ws://control/cdp"+version.WebSocketDebuggerURL[idx:], &websocket.DialOptions{HTTPClient: control})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

	id := 0
	call := func(method string, params map[string]any) json.RawMessage {
		t.Helper()
		id++
		req, err := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.Write(ctx, websocket.MessageText, req); err != nil {
			t.Fatalf("%s write: %v", method, err)
		}
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				t.Fatalf("%s read: %v", method, err)
			}
			var reply struct {
				ID     int             `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  *struct{ Message string }
			}
			if json.Unmarshal(data, &reply) != nil || reply.ID != id {
				continue
			}
			if reply.Error != nil {
				t.Fatalf("%s: %s", method, reply.Error.Message)
			}
			return reply.Result
		}
	}

	for _, u := range urls {
		raw := call("Target.createTarget", map[string]any{"url": u})
		var created struct {
			TargetID string `json:"targetId"`
		}
		if err := json.Unmarshal(raw, &created); err != nil || created.TargetID == "" {
			t.Fatalf("Target.createTarget %s: %s (%v)", u, raw, err)
		}
		call("Target.activateTarget", map[string]any{"targetId": created.TargetID})
		time.Sleep(25 * time.Millisecond)
	}

	// Wait until every newly created tab has committed its navigation before
	// the caller stops the browser, so Chromium records all of them in the
	// saved session.
	deadline := time.Now().Add(15 * time.Second)
	for {
		pages := listPages(t, control)
		seen := make(map[string]bool, len(pages))
		for _, pg := range pages {
			seen[pg.URL] = true
		}
		allCommitted := true
		for _, u := range urls {
			if !seen[u] {
				allCommitted = false
				break
			}
		}
		if allCommitted {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("created tabs did not all commit within 15s: have %+v, want all of %v", pages, urls)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestRestoredTabsCappedAtStop verifies #210: with 12 tabs open at stop, the
// next start restores at most 5 tabs and keeps the login (even a session-only
// cookie).
func TestRestoredTabsCappedAtStop(t *testing.T) {
	const maxRestored = 5
	f := newRealFixture(t)
	m := f.manager(f.layout)
	name := f.profile(m)
	site := browsertest.NewSite(t, browsertest.SiteHost(t))
	site.SessionCookie()

	s := startRunning(t, m, name)
	control := browsertest.ControlClient(f.layout.ControlSocket(name))
	p := browsertest.Page(t, control)
	token := site.Login(t, p)
	p.Close()

	urls := make([]string, 11)
	for i := range urls {
		urls[i] = fmt.Sprintf("%s/login?tab=%d", site.URL, i+1)
	}
	openTabs(t, control, urls)
	if pages := listPages(t, control); len(pages) != 12 {
		t.Fatalf("open tabs before stop = %d, want 12 (%+v)", len(pages), pages)
	}
	stopCleanly(t, m, s.ID)

	next := startRunning(t, m, name)
	// Wait for session restore to reopen the capped tabs.
	var pages []pageTarget
	deadline := time.Now().Add(15 * time.Second)
	for {
		pages = listPages(t, control)
		hasRestored := false
		for _, pg := range pages {
			if strings.Contains(pg.URL, "/login?tab=11") {
				hasRestored = true
				break
			}
		}
		if hasRestored {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("most recent tab (/login?tab=11) did not restore: %+v", pages)
		}
		time.Sleep(250 * time.Millisecond)
	}
	if len(pages) > maxRestored {
		t.Fatalf("restored %d tabs, want at most %d: %+v", len(pages), maxRestored, pages)
	}
	if got := site.Account(t, browsertest.Page(t, control)); got != token {
		t.Fatalf("after capped stop and start the site saw session %q, want %q", got, token)
	}
	if after := listPages(t, control); len(after) > maxRestored {
		t.Fatalf("restored %d tabs after login check, want at most %d: %+v", len(after), maxRestored, after)
	}
	stopCleanly(t, m, next.ID)
}

// TestStartFreshOpensOneTabAndKeepsLogin verifies #210: starting with
// Fresh: true opens one clean tab with none of the previous run's tabs, while
// keeping cookies and logins (including session-only cookies).
func TestStartFreshOpensOneTabAndKeepsLogin(t *testing.T) {
	f := newRealFixture(t)
	m := f.manager(f.layout)
	name := f.profile(m)
	site := browsertest.NewSite(t, browsertest.SiteHost(t))
	site.SessionCookie()

	s := startRunning(t, m, name)
	control := browsertest.ControlClient(f.layout.ControlSocket(name))
	p := browsertest.Page(t, control)
	token := site.Login(t, p)
	p.Navigate(site.URL + "/login?old=1")
	p.Close()
	openTabs(t, control, []string{site.URL + "/login?old=2", site.URL + "/login?old=3", site.URL + "/login?old=4"})
	stopCleanly(t, m, s.ID)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	next, attached, err := m.StartWith(ctx, name, StartOptions{Fresh: true})
	if err != nil || attached || next.State != Running {
		t.Fatalf("StartWith(Fresh) = %+v, attached %t, %v", next, attached, err)
	}
	// Chromium would have reopened saved tabs within this window if any remained.
	time.Sleep(3 * time.Second)
	pages := listPages(t, control)
	if len(pages) != 1 {
		t.Fatalf("fresh start opened %d tabs, want 1: %+v", len(pages), pages)
	}
	if strings.Contains(pages[0].URL, "old=") {
		t.Fatalf("fresh start reopened an old tab: %+v", pages)
	}
	if got := site.Account(t, browsertest.Page(t, control)); got != token {
		t.Fatalf("after fresh start the site saw session %q, want %q: the login was lost", got, token)
	}
	stopCleanly(t, m, next.ID)
}
