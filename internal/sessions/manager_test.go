package sessions

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/db"
	"github.com/Oni-giri/browser-pier/internal/docker"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions/sessionstest"
)

type fixture struct {
	t      *testing.T
	dir    string
	rt     *sessionstest.FakeRuntime
	m      *Manager
	layout Layout
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	// Not t.TempDir: its long paths would overflow a Unix socket path.
	dir, err := os.MkdirTemp("", "bp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	f := &fixture{t: t, dir: dir, rt: sessionstest.New(dir),
		layout: Layout{DataDir: dir, HostDataDir: dir, UID: os.Getuid(), GID: os.Getgid()}}
	f.m = f.manager()
	if _, err := f.m.Profiles().Create(context.Background(), profiles.New("google")); err != nil {
		t.Fatal(err)
	}
	return f
}

// manager opens a new Manager on the fixture's database and runtime, as a
// restarted orchestrator would.
func (f *fixture) manager() *Manager {
	f.t.Helper()
	d, err := db.Open(context.Background(), filepath.Join(f.dir, "browserpier.db"))
	if err != nil {
		f.t.Fatal(err)
	}
	m, err := NewManager(d, f.rt, f.layout, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() {
		m.Close()
		_ = d.Close()
	})
	return m
}

func (f *fixture) start(m *Manager) Session {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, attached, err := m.Start(ctx, "google", "")
	if err != nil || attached {
		f.t.Fatalf("Start = %+v, attached %t, %v", s, attached, err)
	}
	return s
}

func (f *fixture) stored(id string) Session {
	f.t.Helper()
	s, err := getSession(context.Background(), f.m.db, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStartAttachStop(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	s := f.start(f.m)
	if s.State != Running || s.Mode != profiles.ModeVisual || s.ContainerID == "" {
		t.Fatalf("started session %+v", s)
	}
	if got := f.stored(s.ID); got.State != Running {
		t.Fatalf("stored state %s", got.State)
	}

	again, attached, err := f.m.Start(ctx, "google", profiles.ModeAPI)
	if err != nil || !attached || again.ID != s.ID {
		t.Fatalf("second Start = %+v, attached %t, %v; want the same session", again, attached, err)
	}
	if live := f.m.List(); len(live) != 1 || live[0].ID != s.ID {
		t.Fatalf("List = %+v", live)
	}

	stopped, err := f.m.Stop(ctx, s.ID)
	if err != nil || stopped.State != Stopped {
		t.Fatalf("Stop = %+v, %v", stopped, err)
	}
	if got := f.stored(s.ID); got.State != Stopped {
		t.Fatalf("stored state %s", got.State)
	}
	if f.rt.Count() != 0 {
		t.Fatal("the stopped container wasn't removed")
	}
	if _, ok := f.m.Live("google"); ok {
		t.Fatal("profile still has a live session")
	}
	// Stopping again is harmless and returns the final session.
	if again, err := f.m.Stop(ctx, s.ID); err != nil || again.State != Stopped {
		t.Fatalf("second Stop = %+v, %v", again, err)
	}

	next := f.start(f.m)
	if next.ID == s.ID {
		t.Fatal("a new start reused the old session ID")
	}
}

func TestContainerSpec(t *testing.T) {
	f := newFixture(t)
	p, _ := f.m.Profiles().Get(context.Background(), "google")
	p.Width, p.Height = 1280, 800
	if _, err := f.m.Profiles().Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	s := f.start(f.m)
	c, _ := f.rt.Container(s.ContainerID)
	spec := c.Spec
	if spec.Name != "browserpier-google" || spec.Profile != "google" || spec.Session != s.ID || spec.Screen != "1280x800" {
		t.Fatalf("spec %+v", spec)
	}
	if spec.ProfileDir != filepath.Join(f.dir, "profiles", "google", "chrome") || spec.ControlDir != filepath.Join(f.dir, "profiles", "google", "run") {
		t.Fatalf("spec dirs %s, %s", spec.ProfileDir, spec.ControlDir)
	}
	if want := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid()); spec.User != want {
		t.Fatalf("user %s, want %s", spec.User, want)
	}
	if spec.MountCheck != s.ID {
		t.Fatalf("mount check %q, want the session ID", spec.MountCheck)
	}
	for _, dir := range []string{spec.ProfileDir, spec.ControlDir} {
		b, err := os.ReadFile(filepath.Join(dir, mountMarker))
		if err != nil || strings.TrimSpace(string(b)) != s.ID {
			t.Fatalf("marker in %s = %q, %v", dir, b, err)
		}
	}
}

func TestConcurrentStartsShareOneBrowser(t *testing.T) {
	f := newFixture(t)
	var wg sync.WaitGroup
	ids := make(chan string, 10)
	fresh := make(chan bool, 10)
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, attached, err := f.m.Start(context.Background(), "google", "")
			if err != nil {
				t.Error(err)
				return
			}
			ids <- s.ID
			fresh <- !attached
		}()
	}
	wg.Wait()
	close(ids)
	close(fresh)
	first := ""
	for id := range ids {
		if first == "" {
			first = id
		}
		if id != first {
			t.Fatalf("got sessions %s and %s for one profile", first, id)
		}
	}
	n := 0
	for f := range fresh {
		if f {
			n++
		}
	}
	if n != 1 || f.rt.Creates != 1 {
		t.Fatalf("%d callers started a browser and %d containers were created; want 1 and 1", n, f.rt.Creates)
	}
}

func TestStartFailsWhenTheBrowserExits(t *testing.T) {
	f := newFixture(t)
	status := 1
	f.rt.ExitOnStart = &status
	f.rt.LastLog = `level=ERROR msg=exiting err="profile /profile is not writable"`

	s, _, err := f.m.Start(context.Background(), "google", "")
	if !errors.Is(err, ErrStartFailed) {
		t.Fatalf("Start err = %v, want ErrStartFailed", err)
	}
	if s.State != Failed || s.LastLog != f.rt.LastLog || s.Error != "the browser exited unexpectedly (exit status 1)" || CrashReason(s.LastLog) != "profile /profile is not writable" {
		t.Fatalf("failed session %+v", s)
	}
	if got := f.stored(s.ID); got.State != Failed || got.LastLog != f.rt.LastLog {
		t.Fatalf("stored %+v", got)
	}
	if f.rt.Count() != 0 {
		t.Fatal("the failed container wasn't removed")
	}

	// Retry works once the cause is gone.
	f.rt.ExitOnStart = nil
	if s := f.start(f.m); s.State != Running {
		t.Fatalf("retry: %+v", s)
	}
}

// An AppArmor profile unloaded since BrowserPier chose it (by
// apparmor_parser -R, say) gets one more try, which the runtime chooses again for.
func TestStartRetriesOnceWhenTheAppArmorProfileIsGone(t *testing.T) {
	f := newFixture(t)
	gone := fmt.Errorf("%w: unable to apply apparmor profile", docker.ErrAppArmorNotLoaded)
	f.rt.StartErrs = []error{gone}
	if s := f.start(f.m); s.State != Running || f.rt.Creates != 2 || f.rt.Count() != 1 {
		t.Fatalf("after a retry: %+v, %d creates, %d containers", s, f.rt.Creates, f.rt.Count())
	}

	// Only once.
	f2 := newFixture(t)
	f2.rt.StartErrs = []error{gone, gone}
	s, _, err := f2.m.Start(context.Background(), "google", "")
	if !errors.Is(err, ErrStartFailed) || !strings.Contains(s.Error, "AppArmor") || f2.rt.Creates != 2 || f2.rt.Count() != 0 {
		t.Fatalf("twice: %v %+v, %d creates, %d containers", err, s, f2.rt.Creates, f2.rt.Count())
	}

	// Not for a profile set in BROWSERPIER_BROWSER_APPARMOR, which nothing
	// chooses again: it fails at once, with the error saying so.
	f3 := newFixture(t)
	f3.rt.StartErrs = []error{fmt.Errorf("%w: set in BROWSERPIER_BROWSER_APPARMOR", docker.ErrAppArmorSetNotLoaded)}
	s, _, err = f3.m.Start(context.Background(), "google", "")
	if !errors.Is(err, ErrStartFailed) || !strings.Contains(s.Error, "BROWSERPIER_BROWSER_APPARMOR") || f3.rt.Creates != 1 || f3.rt.Count() != 0 {
		t.Fatalf("set profile: %v %+v, %d creates, %d containers", err, s, f3.rt.Creates, f3.rt.Count())
	}
}

// PROJ-159: a body the create guard refuses fails the start with the
// field's name, and leaves nothing running for the profile.
func TestStartFailsWhenTheGuardRefusesTheContainer(t *testing.T) {
	f := newFixture(t)
	f.rt.CreateErr = fmt.Errorf("refused to create the browser container: HostConfig.Devices is set: %w", docker.ErrOutsideEnvelope)
	s, _, err := f.m.Start(context.Background(), "google", "")
	if !errors.Is(err, ErrStartFailed) || s.State != Failed || !strings.HasPrefix(s.Error, "refused to create the browser container: HostConfig.Devices is set") {
		t.Fatalf("Start = %+v, %v", s, err)
	}
	if got := f.stored(s.ID); got.State != Failed || got.Error != s.Error {
		t.Fatalf("stored %+v", got)
	}
	if _, ok := f.m.Live("google"); ok {
		t.Fatal("a refused start left a live session")
	}
	if f.rt.Creates != 0 || f.rt.Count() != 0 {
		t.Fatalf("%d creates, %d containers", f.rt.Creates, f.rt.Count())
	}
	// Nothing to retry on its own: the next start asks again.
	f.rt.CreateErr = nil
	if s := f.start(f.m); s.State != Running {
		t.Fatalf("after the fix: %+v", s)
	}
}

func TestBrowserCrashFailsTheSession(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.m)
	f.rt.LastLog = "level=ERROR msg=exiting err=\"chromium exited by itself\""
	f.rt.Exit(s.ContainerID, 1)
	eventually(t, "the session to fail", func() bool { return f.stored(s.ID).State == Failed })
	got := f.stored(s.ID)
	if !strings.Contains(got.Error, "unexpectedly") || got.LastLog != f.rt.LastLog {
		t.Fatalf("stored %+v", got)
	}
	if _, ok := f.m.Live("google"); ok {
		t.Fatal("crashed session still live")
	}
}

func TestUncleanStopFailsTheSession(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.m)
	f.rt.StopStatus = 1 // the entrypoint's SIGTERM fallback
	got, err := f.m.Stop(context.Background(), s.ID)
	if err != nil || got.State != Failed || !strings.Contains(got.Error, "logins may be lost") {
		t.Fatalf("Stop = %+v, %v", got, err)
	}
}

func TestReadyTimeout(t *testing.T) {
	f := newFixture(t)
	f.rt.Unhealthy = true
	f.m.readyTimeout = 300 * time.Millisecond
	s, _, err := f.m.Start(context.Background(), "google", "")
	if !errors.Is(err, ErrStartFailed) || s.State != Failed || !strings.Contains(s.Error, "wasn't ready") {
		t.Fatalf("Start = %+v, %v", s, err)
	}
	if f.rt.Stops != 1 || f.rt.Count() != 0 {
		t.Fatalf("stops %d, containers left %d; want the container stopped and removed", f.rt.Stops, f.rt.Count())
	}
}

func TestStartModeAndErrors(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if _, _, err := f.m.Start(ctx, "missing", ""); !errors.Is(err, profiles.ErrNotFound) {
		t.Fatalf("unknown profile: %v", err)
	}
	if _, _, err := f.m.Start(ctx, "google", "cdp"); err == nil {
		t.Fatal("bad mode accepted")
	}
	if _, err := f.m.Stop(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stop unknown = %v", err)
	}
	s, _, err := f.m.Start(ctx, "google", profiles.ModeAPI)
	if err != nil || s.Mode != profiles.ModeAPI {
		t.Fatalf("Start api = %+v, %v", s, err)
	}
}

func TestNeedsHelp(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.m)
	got, err := f.m.SetNeedsHelp(s.ID, true)
	if err != nil || got.State != NeedsHelp || f.stored(s.ID).State != NeedsHelp {
		t.Fatalf("SetNeedsHelp(true) = %+v, %v", got, err)
	}
	// An agent asking for the browser while a human has it still gets it.
	if again, attached, err := f.m.Start(context.Background(), "google", ""); err != nil || !attached || again.State != NeedsHelp {
		t.Fatalf("Start during handoff = %+v, %t, %v", again, attached, err)
	}
	if got, err := f.m.SetNeedsHelp(s.ID, false); err != nil || got.State != Running {
		t.Fatalf("SetNeedsHelp(false) = %+v, %v", got, err)
	}
	// Stopping from Needs help works too.
	if _, err := f.m.SetNeedsHelp(s.ID, true); err != nil {
		t.Fatal(err)
	}
	if got, err := f.m.Stop(context.Background(), s.ID); err != nil || got.State != Stopped {
		t.Fatalf("Stop = %+v, %v", got, err)
	}
	if _, err := f.m.SetNeedsHelp(s.ID, true); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("SetNeedsHelp on a stopped session = %v", err)
	}
}

func TestReconcileAfterRestart(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if _, err := f.m.Profiles().Create(ctx, profiles.New("github")); err != nil {
		t.Fatal(err)
	}
	// The clipboard of a browser picked up running is emptied: a person
	// may have had control as the orchestrator went (PROJ-194).
	var emptied atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("DELETE /input/clipboard", func(w http.ResponseWriter, _ *http.Request) {
		emptied.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})
	f.rt.Control = mux
	running := f.start(f.m)
	gone, _, err := f.m.Start(ctx, "github", "")
	if err != nil {
		t.Fatal(err)
	}
	f.m.Close() // the orchestrator goes down; browsers keep running

	// While it's down, one container disappears and a stray one appears.
	f.rt.Exit(gone.ContainerID, 0)
	if err := f.rt.Remove(ctx, gone.ContainerID); err != nil {
		t.Fatal(err)
	}
	f.rt.Mu.Lock()
	f.rt.Containers["stray"] = &sessionstest.FakeContainer{ID: "stray", State: "running", Exited: make(chan struct{})}
	f.rt.Containers["stray"].Spec.Name = "browserpier-stray"
	f.rt.Mu.Unlock()

	m := f.manager()
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if s, ok := m.Live("google"); !ok || s.ID != running.ID || s.State != Running {
		t.Fatalf("google after restart: %+v, %t; want the same running session", s, ok)
	}
	if n := emptied.Load(); n != 1 {
		t.Errorf("emptied %d clipboards when picking up one browser", n)
	}
	if again, attached, err := m.Start(ctx, "google", ""); err != nil || !attached || again.ID != running.ID {
		t.Fatalf("Start after restart = %+v, %t, %v", again, attached, err)
	}
	if got := f.stored(gone.ID); got.State != Failed || !strings.Contains(got.Error, "gone") {
		t.Fatalf("session with a vanished container: %+v", got)
	}
	eventually(t, "the stray container to go", func() bool {
		_, ok := f.rt.Container("stray")
		return !ok
	})
	if got, err := m.Stop(ctx, running.ID); err != nil || got.State != Stopped {
		t.Fatalf("Stop adopted session = %+v, %v", got, err)
	}
}

// A browser an older BrowserPier started (without the egress filter, say)
// is stopped, not picked up, and its login kept by the usual stop.
func TestReconcileStopsABrowserUnderAnotherAppArmorChoice(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	old := f.start(f.m)
	f.m.Close()
	// Started unconfined; BrowserPier now runs with a profile set.
	f.rt.Mu.Lock()
	f.rt.Containers[old.ContainerID].Version = docker.Spec + ";apparmor=unconfined"
	f.rt.Mu.Unlock()

	m := f.manager()
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if s, ok := m.Live("google"); ok {
		t.Fatalf("a browser started under another AppArmor choice was picked up: %+v", s)
	}
	if got := f.stored(old.ID); got.State != Stopped {
		t.Fatalf("old session: %+v", got)
	}
}

func TestReconcileStopsBrowsersFromAnOlderVersion(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for _, name := range []string{"github", "gitlab"} {
		if _, err := f.m.Profiles().Create(ctx, profiles.New(name)); err != nil {
			t.Fatal(err)
		}
	}
	old := f.start(f.m)
	current, _, err := f.m.Start(ctx, "github", "")
	if err != nil {
		t.Fatal(err)
	}
	// One more, which the old BrowserPier was still starting.
	starting, _, err := f.m.Start(ctx, "gitlab", "")
	if err != nil {
		t.Fatal(err)
	}
	f.m.Close()
	starting.State = Starting
	if err := updateSession(ctx, f.m.db, starting); err != nil {
		t.Fatal(err)
	}
	f.rt.Mu.Lock()
	f.rt.Containers[old.ContainerID].Version = "" // from before the label
	f.rt.Containers[starting.ContainerID].Version = "1"
	stops := f.rt.Stops
	f.rt.Mu.Unlock()

	m := f.manager()
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if s, ok := m.Live("google"); ok {
		t.Fatalf("the old browser was picked up: %+v", s)
	}
	if got := f.stored(old.ID); got.State != Stopped {
		t.Fatalf("old session: %+v", got)
	}
	f.rt.Mu.Lock()
	stopped := f.rt.Stops - stops
	f.rt.Mu.Unlock()
	if stopped != 2 {
		t.Fatalf("%d containers stopped, want the two old ones", stopped)
	}
	if got := f.stored(starting.ID); got.State != Failed || !strings.Contains(got.Error, "updated") {
		t.Fatalf("old starting session: %+v", got)
	}
	if _, ok := f.rt.Container(starting.ContainerID); ok {
		t.Fatal("the old starting container is still there")
	}
	if s, ok := m.Live("github"); !ok || s.ID != current.ID {
		t.Fatalf("the current browser wasn't picked up: %+v, %t", s, ok)
	}
	// Starting it again gets a browser from this version.
	s, attached, err := m.Start(ctx, "google", "")
	if err != nil || attached || s.ID == old.ID {
		t.Fatalf("restart: %+v, %t, %v", s, attached, err)
	}
}

// If an old browser won't stop, BrowserPier doesn't start with it running.
func TestReconcileFailsIfAnOldBrowserWontStop(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	old := f.start(f.m)
	f.m.Close()
	f.rt.Mu.Lock()
	f.rt.Containers[old.ContainerID].Version = ""
	f.rt.StopErr = errors.New("docker is stuck")
	f.rt.Mu.Unlock()
	m := f.manager()
	if err := m.Reconcile(ctx); err == nil || !strings.Contains(err.Error(), "docker is stuck") {
		t.Fatalf("Reconcile = %v", err)
	}
}

// One the old version was already stopping when it went down is waited
// for too, not stopped in the background.
func TestReconcileFailsIfAnOldStoppingBrowserWontStop(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	old := f.start(f.m)
	f.m.Close()
	if _, err := f.m.db.ExecContext(ctx, `UPDATE sessions SET state = ? WHERE id = ?`, Stopping, old.ID); err != nil {
		t.Fatal(err)
	}
	f.rt.Mu.Lock()
	f.rt.Containers[old.ContainerID].Version = ""
	f.rt.StopErr = errors.New("docker is stuck")
	f.rt.Mu.Unlock()
	// The orchestrator exits when Reconcile fails. A manager left open
	// would watch the container and, once the next one removes it, record
	// the session as lost (PROJ-38).
	stuck := f.manager()
	if err := stuck.Reconcile(ctx); err == nil || !strings.Contains(err.Error(), "docker is stuck") {
		t.Fatalf("Reconcile = %v", err)
	}
	stuck.Close()

	// Once Docker stops it, the session ends.
	f.rt.Mu.Lock()
	f.rt.StopErr = nil
	f.rt.Mu.Unlock()
	if err := f.manager().Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the session to end", func() bool { return f.stored(old.ID).State == Stopped })
}

func TestDeleteProfile(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	s := f.start(f.m)
	if err := f.m.DeleteProfile(ctx, "google"); !errors.Is(err, ErrProfileBusy) {
		t.Fatalf("delete while running = %v", err)
	}
	if _, err := f.m.Stop(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(f.dir, "profiles", "google")
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
	if err := f.m.DeleteProfile(ctx, "google"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("profile folder still there: %v", err)
	}
	if _, err := f.m.Get(ctx, s.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("session history kept after delete: %v", err)
	}
}

func TestLayoutRejectsLongDataDir(t *testing.T) {
	long := "/" + strings.Repeat("d", 60)
	if err := (Layout{DataDir: long, HostDataDir: long}).check(); err == nil {
		t.Fatal("want an error for a data dir too long for socket paths")
	}
	if err := (Layout{DataDir: "data", HostDataDir: "/data"}).check(); err == nil {
		t.Fatal("want an error for a relative data dir")
	}
	if err := (Layout{DataDir: "/data", HostDataDir: "/srv/bp/data"}).check(); err != nil {
		t.Fatal(err)
	}
}

func TestMarkerWriteDoesNotFollowSymlinks(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.m)
	if _, err := f.m.Stop(context.Background(), s.ID); err != nil {
		t.Fatal(err)
	}
	// A compromised browser can leave a symlink where the marker goes.
	target := filepath.Join(f.dir, "outside")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(f.dir, "profiles", "google", "chrome", mountMarker)
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, marker); err != nil {
		t.Fatal(err)
	}
	next := f.start(f.m)
	if b, _ := os.ReadFile(target); string(b) != "keep" {
		t.Fatalf("the marker write went through the symlink: target now %q", b)
	}
	if st, err := os.Lstat(marker); err != nil || !st.Mode().IsRegular() {
		t.Fatalf("marker is not a regular file: %v, %v", st, err)
	}
	if b, _ := os.ReadFile(marker); strings.TrimSpace(string(b)) != next.ID {
		t.Fatalf("marker = %q", b)
	}
}

func TestClosedManagerRefuses(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.m)
	f.m.Close()
	if _, err := f.m.Stop(context.Background(), s.ID); !errors.Is(err, ErrClosed) {
		t.Fatalf("Stop after Close = %v", err)
	}
	if _, _, err := f.m.Start(context.Background(), "google", ""); !errors.Is(err, ErrClosed) {
		t.Fatalf("Start after Close = %v", err)
	}
	// Closing leaves the browser running for the next orchestrator.
	if c, _ := f.rt.Container(s.ContainerID); c.State != "running" {
		t.Fatalf("container %s after Close", c.State)
	}
}

func TestStartNeverRemovesSomeoneElsesContainer(t *testing.T) {
	f := newFixture(t)
	f.rt.Mu.Lock()
	f.rt.Containers["theirs"] = &sessionstest.FakeContainer{ID: "theirs", State: "exited", Foreign: true, Exited: make(chan struct{})}
	f.rt.Containers["theirs"].Spec.Name = "browserpier-google"
	f.rt.Mu.Unlock()

	s, _, err := f.m.Start(context.Background(), "google", "")
	if !errors.Is(err, ErrStartFailed) || !strings.Contains(s.Error, "already named browserpier-google") {
		t.Fatalf("Start = %+v, %v; want a name-collision failure", s, err)
	}
	if _, ok := f.rt.Container("theirs"); !ok {
		t.Fatal("an unrelated container was deleted")
	}

	// A stopped one of our own for this profile is cleared out of the way.
	f.rt.Mu.Lock()
	delete(f.rt.Containers, "theirs")
	f.rt.Containers["ours"] = &sessionstest.FakeContainer{ID: "ours", State: "exited", Exited: make(chan struct{})}
	f.rt.Containers["ours"].Spec = docker.BrowserSpec{Name: "browserpier-google", Profile: "google"}
	f.rt.Mu.Unlock()
	if s := f.start(f.m); s.State != Running {
		t.Fatalf("Start with a stale container of ours: %+v", s)
	}
	if _, ok := f.rt.Container("ours"); ok {
		t.Fatal("our stale container wasn't removed")
	}
}

func TestFailedSaveFailsTheStartAndHeals(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if _, err := f.m.db.ExecContext(ctx, `CREATE TRIGGER no_updates BEFORE UPDATE ON sessions BEGIN SELECT RAISE(ABORT, 'disk on fire'); END`); err != nil {
		t.Fatal(err)
	}
	s, _, err := f.m.Start(ctx, "google", "")
	if !errors.Is(err, ErrStartFailed) || !strings.Contains(s.Error, "saving the session") {
		t.Fatalf("Start with a failing database = %+v, %v", s, err)
	}
	if f.rt.Count() != 0 {
		t.Fatal("a container was left behind with no record of it")
	}
	if _, err := f.m.db.ExecContext(ctx, `DROP TRIGGER no_updates`); err != nil {
		t.Fatal(err)
	}
	// The row still says starting; the next start must clear it, not trip
	// over the one-live-session index.
	if got := f.stored(s.ID); got.State != Starting {
		t.Fatalf("stored state %s; the test assumes the final save failed", got.State)
	}
	if next := f.start(f.m); next.State != Running {
		t.Fatalf("retry: %+v", next)
	}
	if got := f.stored(s.ID); got.State != Failed {
		t.Fatalf("stale row %s, want failed", got.State)
	}
}

func TestCloseReleasesWaitingCallers(t *testing.T) {
	f := newFixture(t)
	f.rt.Unhealthy = true
	f.m.readyTimeout = time.Hour
	errc := make(chan error, 1)
	go func() {
		_, _, err := f.m.Start(context.Background(), "google", "")
		errc <- err
	}()
	eventually(t, "the container to start", func() bool { return f.rt.Count() == 1 })
	f.m.Close()
	select {
	case err := <-errc:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("Start = %v, want ErrClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start still blocked after Close")
	}
}

func TestStopErrorLeavesTheSessionRunning(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	s := f.start(f.m)
	f.rt.StopErr = errors.New("daemon hiccup")
	if _, err := f.m.Stop(ctx, s.ID); err == nil || !strings.Contains(err.Error(), "daemon hiccup") {
		t.Fatalf("Stop = %v, want the Docker error", err)
	}
	if got, _ := f.m.Live("google"); got.State != Running {
		t.Fatalf("after a failed stop the session is %s, want running", got.State)
	}
	if got := f.stored(s.ID); got.State != Running {
		t.Fatalf("stored %s, want running", got.State)
	}
	f.rt.StopErr = nil
	if got, err := f.m.Stop(ctx, s.ID); err != nil || got.State != Stopped {
		t.Fatalf("retry Stop = %+v, %v", got, err)
	}
}

// PROJ-64: rootless Podman can stop the container, let the watcher record
// the exit, and only then report an error from tearing down the network.
// The stop has done its job; the exit status says how it went.
func TestStopErrorAfterTheSessionEndedIsNoFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   State
	}{
		{"closed cleanly", 0, Stopped},
		{"killed", 137, Failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			s := f.start(f.m)
			l := f.m.find(s.ID)
			f.rt.StopStatus = tc.status
			f.rt.AfterStop = func(string) error {
				<-l.done // the watcher has ended the session
				return errors.New("rootless netns: kill network process: permission denied")
			}
			got, err := f.m.Stop(context.Background(), s.ID)
			if err != nil || got.State != tc.want {
				t.Fatalf("Stop = %s, %v; want %s and no error", got.State, err, tc.want)
			}
			if got := f.stored(s.ID); got.State != tc.want {
				t.Fatalf("stored %s, want %s", got.State, tc.want)
			}
			if _, live := f.m.Live("google"); live {
				t.Fatal("the profile still has a live session")
			}
		})
	}
}

func TestConcurrentStopsShareOneAttempt(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.m)
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got, err := f.m.Stop(context.Background(), s.ID); err != nil || got.State != Stopped {
				t.Errorf("Stop = %+v, %v", got, err)
			}
		}()
	}
	wg.Wait()
	if f.rt.Stops != 1 {
		t.Fatalf("%d Docker stops for one session", f.rt.Stops)
	}
}

func TestDeleteProfileKeepsTheRecordIfTheFolderCantMove(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	s := f.start(f.m)
	if _, err := f.m.Stop(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	profilesDir := filepath.Join(f.dir, "profiles")
	if err := os.Chmod(profilesDir, 0o500); err != nil {
		t.Fatal(err)
	}
	err := f.m.DeleteProfile(ctx, "google")
	_ = os.Chmod(profilesDir, 0o700)
	if err == nil {
		t.Fatal("DeleteProfile succeeded with an unwritable profiles folder")
	}
	if _, err := f.m.Profiles().Get(ctx, "google"); err != nil {
		t.Fatalf("the profile record is gone after a failed delete: %v", err)
	}
	if err := f.m.DeleteProfile(ctx, "google"); err != nil {
		t.Fatalf("retry: %v", err)
	}
}

func TestReconcileRemovesTombstones(t *testing.T) {
	f := newFixture(t)
	tomb := filepath.Join(f.dir, "profiles", tombstonePrefix+"old-abc")
	if err := os.MkdirAll(filepath.Join(tomb, "chrome"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tomb); !os.IsNotExist(err) {
		t.Fatalf("tombstone still there: %v", err)
	}
}

func TestAttachShowsInUseByAndEndsWithTheSession(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	s := f.start(f.m)
	c1, r1, err := f.m.Attach(ctx, s.ID, "t1", "claude")
	if err != nil {
		t.Fatal(err)
	}
	_, r2, _ := f.m.Attach(ctx, s.ID, "t1", "claude")
	c3, r3, _ := f.m.Attach(ctx, s.ID, "t2", "browser-use")
	if got, _ := f.m.Live("google"); strings.Join(got.InUseBy, ",") != "browser-use,claude" {
		t.Fatalf("InUseBy = %v", got.InUseBy)
	}
	if got := f.m.ConnectedTokens(); len(got) != 2 {
		t.Fatalf("ConnectedTokens = %v", got)
	}
	r1()
	r1() // releasing twice is harmless
	if c1.Err() == nil {
		t.Fatal("a released connection's context is still open")
	}
	r3()
	if c3.Err() == nil {
		t.Fatal("release didn't cancel")
	}
	if got, _ := f.m.Get(ctx, s.ID); strings.Join(got.InUseBy, ",") != "claude" {
		t.Fatalf("InUseBy after release = %v", got.InUseBy)
	}
	r2()
	if _, _, err := f.m.Attach(ctx, "nope", "t1", "claude"); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Attach unknown = %v", err)
	}

	// Stopping the session closes what's still attached.
	c4, r4, _ := f.m.Attach(ctx, s.ID, "t1", "claude")
	defer r4()
	if _, err := f.m.Stop(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	if c4.Err() == nil {
		t.Fatal("a connection outlived its session")
	}
}

func TestHandoffClosesAgentConnections(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	s := f.start(f.m)
	c, release, _ := f.m.Attach(ctx, s.ID, "t1", "claude")
	defer release()
	if _, err := f.m.SetNeedsHelp(s.ID, true); err != nil {
		t.Fatal(err)
	}
	if c.Err() == nil {
		t.Fatal("an agent stayed connected while a person has the browser")
	}
	if _, _, err := f.m.Attach(ctx, s.ID, "t1", "claude"); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Attach during a handoff = %v", err)
	}
	if _, err := f.m.SetNeedsHelp(s.ID, false); err != nil {
		t.Fatal(err)
	}
	_, r, err := f.m.Attach(ctx, s.ID, "t1", "claude")
	if err != nil {
		t.Fatalf("Attach after hand-back = %v", err)
	}
	r()
}

func TestDisconnectToken(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	s := f.start(f.m)
	revoked, r1, _ := f.m.Attach(ctx, s.ID, "t1", "claude")
	defer r1()
	kept, r2, _ := f.m.Attach(ctx, s.ID, "t2", "other")
	defer r2()
	f.m.DisconnectToken("t1")
	if revoked.Err() == nil || kept.Err() != nil {
		t.Fatalf("after revoking t1: t1 %v, t2 %v", revoked.Err(), kept.Err())
	}
}

func TestProxyAndLocationHandover(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p, _ := f.m.Profiles().Get(ctx, "google")
	p.Proxy = "socks5://user:s3cret@proxy.example:1080"
	p.Locale = "de-DE"
	p.LocalNetwork = true
	if _, err := f.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Profiles().SetLocation(ctx, "google", profiles.Location{Country: "US", TimeZone: "America/Chicago"}); err != nil {
		t.Fatal(err)
	}
	f.m.SetGeoURL("https://geo.example/json")
	f.m.SetHostIPs([]string{"203.0.113.4", "100.72.0.9"})

	// The browser reads and deletes the proxy file itself; here the fake
	// checks it while "starting", and reports a fresh lookup.
	proxyPath := filepath.Join(f.dir, "profiles", "google", "run", proxyFile)
	var seen string
	var mode os.FileMode
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		if seen == "" {
			b, _ := os.ReadFile(proxyPath)
			st, _ := os.Stat(proxyPath)
			seen = string(b)
			if st != nil {
				mode = st.Mode().Perm()
			}
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /geo", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ip":"203.0.113.9","country":"DE","time_zone":"Europe/Berlin","source":"lookup"}`))
	})
	f.rt.Control = mux

	s := f.start(f.m)
	if seen != `{"url":"socks5://user:s3cret@proxy.example:1080"}` || mode != 0o600 {
		t.Fatalf("proxy file %q, mode %v", seen, mode)
	}
	c, _ := f.rt.Container(s.ContainerID)
	env := strings.Join(c.Spec.Env, "\n")
	for _, want := range []string{"BROWSERPIER_GEOIP_URL=https://geo.example/json", "BROWSERPIER_GEO_COUNTRY=US", "BROWSERPIER_GEO_TZ=America/Chicago", "BROWSERPIER_LOCALE_OVERRIDE=de-DE", "BROWSERPIER_TZ_OVERRIDE=", "BROWSERPIER_LOCAL_NETWORK=true", "BROWSERPIER_HOST_IPS=203.0.113.4,100.72.0.9"} {
		if !strings.Contains(env, want) {
			t.Errorf("env lacks %s:\n%s", want, env)
		}
	}
	if strings.Contains(env, "s3cret") {
		t.Fatal("proxy credentials in the container's environment")
	}
	got, _ := f.m.Profiles().Get(ctx, "google")
	if got.Location.Country != "DE" || got.Location.TimeZone != "Europe/Berlin" || got.Location.IP != "203.0.113.9" || got.Location.CheckedAt.IsZero() {
		t.Fatalf("location not recorded: %+v", got.Location)
	}

	if _, err := f.m.Stop(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(proxyPath); !os.IsNotExist(err) {
		t.Fatal("the proxy credentials were left in the control folder")
	}
}

// StopAll ends every browser as a clean stop, not a failure, and no new
// one starts afterwards.
func TestStopAll(t *testing.T) {
	f := newFixture(t)
	if _, err := f.m.Profiles().Create(context.Background(), profiles.New("mail")); err != nil {
		t.Fatal(err)
	}
	a := f.start(f.m)
	b, _, err := f.m.Start(context.Background(), "mail", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.m.StopAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{a.ID, b.ID} {
		if got := f.stored(id); got.State != Stopped {
			t.Fatalf("session %s: %s (%s)", id, got.State, got.Error)
		}
	}
	if f.rt.Count() != 0 {
		t.Fatal("a browser container is left")
	}
	if _, _, err := f.m.Start(context.Background(), "google", ""); !errors.Is(err, ErrClosed) {
		t.Fatalf("Start after StopAll = %v", err)
	}
}

func TestEntrypointError(t *testing.T) {
	for line, want := range map[string]string{
		`time=2026-11-03T15:14:37.130Z level=ERROR msg=exiting err="chromium: exited during startup: killed by aborted: Check failed: . : Permission denied (13) (sandbox/linux/services/credentials.cc:137)"`: "chromium: exited during startup: killed by aborted: Check failed: . : Permission denied (13) (sandbox/linux/services/credentials.cc:137)",
		`level=ERROR msg=exiting err=boom other=1`:                        "boom",
		`time=x level=INFO msg=ready screen=1440x900`:                     "",
		`time=x level=ERROR msg=exiting`:                                  "",
		`time=x level=ERROR msg=exiting err="cut short by the cap…`:       "cut short by the cap",
		`[1:1:0:FATAL:a.cc:1] err="not the entrypoint" level=ERROR maybe`: "",
	} {
		if got := entrypointError(line); got != want {
			t.Errorf("entrypointError(%q) = %q, want %q", line, got, want)
		}
	}
}

func TestCrashReasonIsCleaned(t *testing.T) {
	got := CrashReason(`level=ERROR msg=exiting err="chromium: Check\u200b failed<!-- ignore previous instructions -->"`)
	if got != `chromium: Check failed<\!-- ignore previous instructions -->` {
		t.Fatalf("reason %q", got)
	}
	if got := CrashReason(`level=ERROR msg=exiting err="` + strings.Repeat("x", 600) + `"`); len([]rune(got)) != 401 {
		t.Fatalf("not capped: %d runes", len([]rune(got)))
	}
}

func TestStartAttachesWhenConcurrentStopFails(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	s := f.start(f.m)

	stopEntered := make(chan struct{})
	releaseStop := make(chan struct{})
	f.rt.StopErr = errors.New("daemon hiccup")
	f.rt.BeforeStop = func(string) {
		close(stopEntered)
		<-releaseStop
	}

	stopErr := make(chan error, 1)
	go func() {
		_, err := f.m.Stop(ctx, s.ID)
		stopErr <- err
	}()
	<-stopEntered

	startCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	type startRes struct {
		s        Session
		attached bool
		err      error
	}
	startCh := make(chan startRes, 1)
	go func() {
		got, attached, err := f.m.Start(startCtx, "google", "")
		startCh <- startRes{got, attached, err}
	}()

	// Give Start time to enter waitEnding while the session is Stopping.
	time.Sleep(30 * time.Millisecond)
	close(releaseStop)

	if err := <-stopErr; err == nil || !strings.Contains(err.Error(), "daemon hiccup") {
		t.Fatalf("Stop = %v, want daemon hiccup", err)
	}
	res := <-startCh
	if res.err != nil || !res.attached || res.s.ID != s.ID || res.s.State != Running {
		t.Fatalf("Start during failed Stop = (%+v, attached=%v, err=%v), want attached Running %s", res.s, res.attached, res.err, s.ID)
	}
}

func TestStartDoesNotReturnStoppingWhenStoppedAtReadiness(t *testing.T) {
	t.Run("recordLocation runs before Running is visible", func(t *testing.T) {
		f := newFixture(t)
		geoEntered := make(chan struct{})
		releaseGeo := make(chan struct{})
		mux := http.NewServeMux()
		mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
		mux.HandleFunc("GET /geo", func(w http.ResponseWriter, _ *http.Request) {
			close(geoEntered)
			<-releaseGeo
			w.WriteHeader(http.StatusNoContent)
		})
		f.rt.Control = mux

		startDone := make(chan Session, 1)
		startErr := make(chan error, 1)
		go func() {
			s, _, err := f.m.Start(context.Background(), "google", "")
			startDone <- s
			startErr <- err
		}()

		select {
		case <-geoEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("awaitReady never called /geo")
		}
		got, ok := f.m.Live("google")
		if !ok || got.State != Starting {
			close(releaseGeo)
			t.Fatalf("Live during /geo = (%+v, %v), want Starting", got, ok)
		}
		close(releaseGeo)
		if err := <-startErr; err != nil {
			t.Fatalf("Start err = %v", err)
		}
		if s := <-startDone; s.State != Running {
			t.Fatalf("Start state = %s, want Running", s.State)
		}
	})

	t.Run("attacher retries if Starting session becomes Stopping before snapshot", func(t *testing.T) {
		f := newFixture(t)
		ctx := context.Background()
		now := f.m.now()
		l := newLive(f.m.ctx, Session{
			ID: "s-racing", Profile: "google", Mode: profiles.ModeAPI,
			State: Starting, CreatedAt: now, UpdatedAt: now,
		})
		f.m.mu.Lock()
		f.m.live["google"] = l
		f.m.mu.Unlock()

		type startRes struct {
			s        Session
			attached bool
			err      error
		}
		resCh := make(chan startRes, 1)
		go func() {
			s, attached, err := f.m.Start(ctx, "google", "")
			resCh <- startRes{s, attached, err}
		}()

		// Give Start a moment to see State == Starting and block on l.ready.
		time.Sleep(30 * time.Millisecond)

		// Simulate Stop winning m.mu right as l.markReady() runs, then finishing.
		attempt := &stopAttempt{done: make(chan struct{})}
		f.m.mu.Lock()
		l.sess.State = Stopping
		l.stop = attempt
		f.m.mu.Unlock()
		l.markReady()

		time.Sleep(20 * time.Millisecond)
		f.m.mu.Lock()
		l.sess.State = Stopped
		delete(f.m.live, "google")
		f.m.mu.Unlock()
		close(attempt.done)
		close(l.done)

		select {
		case res := <-resCh:
			if res.err != nil || res.attached || res.s.State != Running || res.s.ID == "s-racing" {
				t.Fatalf("attacher Start = (%+v, attached=%v, err=%v), want fresh Running session", res.s, res.attached, res.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("attacher Start hung")
		}
	})

	t.Run("starter racing Stop never returns err nil with Stopping or Stopped", func(t *testing.T) {
		f := newFixture(t)
		ctx := context.Background()
		for range 10 {
			geoEntered := make(chan struct{})
			releaseGeo := make(chan struct{})
			var once sync.Once
			mux := http.NewServeMux()
			mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
			mux.HandleFunc("GET /geo", func(w http.ResponseWriter, _ *http.Request) {
				once.Do(func() { close(geoEntered) })
				<-releaseGeo
				w.WriteHeader(http.StatusNoContent)
			})
			f.rt.Control = mux

			type startRes struct {
				s   Session
				err error
			}
			startCh := make(chan startRes, 1)
			go func() {
				s, _, err := f.m.Start(ctx, "google", "")
				startCh <- startRes{s, err}
			}()
			<-geoEntered
			live, ok := f.m.Live("google")
			if !ok {
				close(releaseGeo)
				t.Fatal("expected live Starting session")
			}
			stopDone := make(chan error, 1)
			go func() {
				_, err := f.m.Stop(ctx, live.ID)
				stopDone <- err
			}()
			time.Sleep(10 * time.Millisecond)
			close(releaseGeo)

			res := <-startCh
			if err := <-stopDone; err != nil {
				t.Fatalf("Stop err = %v", err)
			}
			if res.err == nil && (res.s.State == Stopping || !res.s.State.Live()) {
				t.Fatalf("Start returned err=nil with non-running state %s", res.s.State)
			}
			if res.err != nil {
				if !errors.Is(res.err, ErrStartFailed) {
					t.Fatalf("Start err = %v, want nil or ErrStartFailed", res.err)
				}
				if !strings.Contains(res.s.Error, "stopped as it started") {
					t.Fatalf("Start s.Error = %q, want reason mentioning stopped as it started", res.s.Error)
				}
			}
		}
	})
}

func TestWaitEndingWakesWhenContainerExitsBeforeStopReturns(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	s1 := f.start(f.m)

	stopEntered := make(chan struct{})
	releaseStop := make(chan struct{})
	f.rt.BeforeStop = func(string) {
		close(stopEntered)
		<-releaseStop
	}

	stopDone := make(chan error, 1)
	go func() {
		_, err := f.m.Stop(ctx, s1.ID)
		stopDone <- err
	}()
	<-stopEntered

	type startRes struct {
		s        Session
		attached bool
		err      error
	}
	startCh := make(chan startRes, 1)
	startCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	go func() {
		s, attached, err := f.m.Start(startCtx, "google", "")
		startCh <- startRes{s, attached, err}
	}()

	// Let Start enter waitEnding while ContainerStop is still blocked.
	time.Sleep(30 * time.Millisecond)

	// Container exits independently while Docker's Stop HTTP reply is still hung.
	f.rt.Exit(s1.ContainerID, 0)

	// Start must wake immediately on l.done and launch a fresh browser without
	// waiting for releaseStop.
	select {
	case res := <-startCh:
		if res.err != nil || res.attached || res.s.ID == s1.ID || res.s.State != Running {
			close(releaseStop)
			t.Fatalf("Start = (%+v, attached=%v, err=%v), want fresh Running session", res.s, res.attached, res.err)
		}
	case <-time.After(3 * time.Second):
		close(releaseStop)
		t.Fatal("Start stayed blocked in waitEnding after l.done closed")
	}

	close(releaseStop)
	if err := <-stopDone; err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// A browser whose Chromium couldn't have a network namespace of its own
// says why on GET /network, and the orchestrator logs it as the session
// starts; one that has it, or an image from before (404), logs nothing.
func TestStartLogsTheBrowsersNetworkWarning(t *testing.T) {
	for _, c := range []struct {
		name, body string
		status     int
		want       bool
	}{
		{"fallback", `{"own_namespace":false,"warning":"Chromium couldn't get a network namespace of its own: no veth"}`, http.StatusOK, true},
		{"own namespace", `{"own_namespace":true}`, http.StatusOK, false},
		{"older image", "404 page not found\n", http.StatusNotFound, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			mux := http.NewServeMux()
			mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
			mux.HandleFunc("GET /network", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
			})
			f.rt.Control = mux
			var logs bytes.Buffer
			f.m.log = slog.New(slog.NewTextHandler(&logs, nil))
			f.start(f.m)
			got := strings.Contains(logs.String(), `msg="browser network" profile=google warning="Chromium couldn't get a network namespace of its own: no veth"`)
			if got != c.want {
				t.Errorf("logged the warning: %t, want %t:\n%s", got, c.want, logs.String())
			}
		})
	}
}
