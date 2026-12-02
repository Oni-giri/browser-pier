//go:build docker

package sessions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/browsertest"
	"github.com/Oni-giri/browser-pier/internal/db"
	"github.com/Oni-giri/browser-pier/internal/docker"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/seedimport"
)

func seedProfileName(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano()%1e9)
}

func importFromParsed(t *testing.T, m *Manager, name string, newProf *profiles.Profile, parsed *seedimport.Parsed, beforeStop func(sock string)) (seedimport.ApplyResult, error) {
	t.Helper()
	var cookies []seedimport.Cookie
	var storage []seedimport.OriginStorage
	for _, d := range parsed.Domains {
		cookies = append(cookies, parsed.CookiesByDomain[d.Domain]...)
		storage = append(storage, parsed.StorageByDomain[d.Domain]...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	var res seedimport.ApplyResult
	err := m.RunImport(ctx, name, newProf, func(ictx context.Context, sock string) error {
		var aerr error
		res, aerr = seedimport.Apply(ictx, sock, cookies, storage, m.log)
		if aerr != nil {
			return aerr
		}
		if beforeStop != nil {
			beforeStop(sock)
		}
		return nil
	})
	return res, err
}

// TestSeedImportPlaywrightLocalStorageAndNoNetwork covers Docker scenarios 1 & 2:
// Playwright storageState import into a new profile with a persistent login
// cookie + localStorage, zero network connections during import (/proxy/stats
// bytes_sent == 0 && bytes_received == 0 and site.Requests() == 0), and login
// + localStorage surviving stop and restart.
func TestSeedImportPlaywrightLocalStorageAndNoNetwork(t *testing.T) {
	f := newRealFixture(t)
	m := f.manager(f.layout)
	site := browsertest.NewSite(t, browsertest.SiteHost(t))
	u, err := url.Parse(site.URL)
	if err != nil {
		t.Fatal(err)
	}
	host := u.Hostname()
	exp := time.Now().Add(48 * time.Hour).Unix()
	const token = "tok-seeded-playwright-1"

	payload := fmt.Sprintf(`{
		"cookies": [
			{"name":"session","value":%q,"domain":%q,"path":"/","expires":%d,"httpOnly":true,"secure":false,"sameSite":"Lax"},
			{"name":"__Host-sid","value":"tok-host-only","domain":"app.example.test","path":"/","expires":%d,"httpOnly":true,"secure":true,"sameSite":"Lax"}
		],
		"origins": [
			{"origin":%q,"localStorage":[{"name":"theme","value":"navy"},{"name":"user","value":"pier"}]}
		]
	}`, token, host, exp, exp, site.URL)

	parsed, err := seedimport.Parse(strings.NewReader(payload), time.Now())
	if err != nil {
		t.Fatal(err)
	}

	name := seedProfileName("pw")
	p := profiles.New(name)
	p.LocalNetwork = true
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", containerName(name)).Run() })

	var stats struct {
		BytesSent     int64 `json:"bytes_sent"`
		BytesReceived int64 `json:"bytes_received"`
	}
	res, err := importFromParsed(t, m, name, &p, parsed, func(sock string) {
		resp, gerr := browsertest.ControlClient(sock).Get("http://control/proxy/stats")
		if gerr != nil {
			t.Errorf("GET /proxy/stats: %v", gerr)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		if derr := json.NewDecoder(resp.Body).Decode(&stats); derr != nil {
			t.Errorf("decode /proxy/stats: %v", derr)
		}
	})
	if err != nil {
		t.Fatalf("RunImport: %v", err)
	}
	if res.CookiesWritten != 2 || res.StorageKeysWritten != 2 {
		t.Fatalf("ApplyResult = %+v, want 2 cookies and 2 storage keys", res)
	}
	if site.Requests() != 0 {
		t.Fatalf("site received %d requests during offline import, want 0", site.Requests())
	}
	if stats.BytesSent != 0 || stats.BytesReceived != 0 {
		t.Fatalf("/proxy/stats during import = %+v, want 0 bytes sent and received", stats)
	}

	// Start the seeded profile: signed in and localStorage populated.
	s := startRunning(t, m, name)
	control := browsertest.ControlClient(f.layout.ControlSocket(name))
	page := browsertest.Page(t, control)
	if got := site.Account(t, page); got != token {
		t.Fatalf("first start saw session %q, want %q", got, token)
	}
	if got := page.Eval(`localStorage.getItem("theme") + ":" + localStorage.getItem("user")`); got != "navy:pier" {
		t.Fatalf("localStorage = %v, want navy:pier", got)
	}
	page.Close()
	stopCleanly(t, m, s.ID)

	// Start again: login and localStorage survive stop and start.
	next := startRunning(t, m, name)
	page2 := browsertest.Page(t, control)
	if got := site.Account(t, page2); got != token {
		t.Fatalf("second start saw session %q, want %q", got, token)
	}
	if got := page2.Eval(`localStorage.getItem("theme")`); got != "navy" {
		t.Fatalf("localStorage after restart = %v, want navy", got)
	}
	page2.Close()
	stopCleanly(t, m, next.ID)
}

// TestSeedImportCookieEditorAndNetscape covers Docker scenario 3:
// Cookie-Editor JSON and Netscape cookies.txt both seed a working login.
func TestSeedImportCookieEditorAndNetscape(t *testing.T) {
	f := newRealFixture(t)
	m := f.manager(f.layout)
	site := browsertest.NewSite(t, browsertest.SiteHost(t))
	u, err := url.Parse(site.URL)
	if err != nil {
		t.Fatal(err)
	}
	host := u.Hostname()
	exp := time.Now().Add(48 * time.Hour).Unix()

	cases := []struct {
		label   string
		token   string
		payload string
	}{
		{
			label: "ce",
			token: "tok-cookie-editor-3",
			payload: fmt.Sprintf(`[{"domain":%q,"name":"session","value":"tok-cookie-editor-3","path":"/","secure":false,"httpOnly":true,"sameSite":"lax","hostOnly":true,"expirationDate":%d}]`,
				host, exp),
		},
		{
			label: "ns",
			token: "tok-netscape-3",
			payload: fmt.Sprintf("# Netscape HTTP Cookie File\n#HttpOnly_%s\tFALSE\t/\tFALSE\t%d\tsession\ttok-netscape-3\n",
				host, exp),
		},
	}

	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			parsed, err := seedimport.Parse(strings.NewReader(tc.payload), time.Now())
			if err != nil {
				t.Fatal(err)
			}
			name := seedProfileName(tc.label)
			p := profiles.New(name)
			p.LocalNetwork = true
			t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", containerName(name)).Run() })

			if _, err := importFromParsed(t, m, name, &p, parsed, nil); err != nil {
				t.Fatalf("RunImport: %v", err)
			}
			s := startRunning(t, m, name)
			control := browsertest.ControlClient(f.layout.ControlSocket(name))
			page := browsertest.Page(t, control)
			if got := site.Account(t, page); got != tc.token {
				t.Fatalf("site saw session %q, want %q", got, tc.token)
			}
			page.Close()
			stopCleanly(t, m, s.ID)
		})
	}
}

// TestSeedImportHostOnlyVsDomain covers Docker scenario 4:
// Network.getCookies {urls} returns domain cookies for both a.example.test and
// b.example.test, and host-only cookies only for a.example.test.
func TestSeedImportHostOnlyVsDomain(t *testing.T) {
	f := newRealFixture(t)
	m := f.manager(f.layout)
	exp := time.Now().Add(48 * time.Hour).Unix()
	payload := fmt.Sprintf(`{
		"cookies": [
			{"name":"host_only","value":"h1","domain":"a.example.test","path":"/","expires":%d,"httpOnly":true,"secure":false,"sameSite":"Lax"},
			{"name":"dom_wide","value":"d1","domain":".example.test","path":"/","expires":%d,"httpOnly":true,"secure":false,"sameSite":"Lax"}
		],
		"origins": []
	}`, exp, exp)
	parsed, err := seedimport.Parse(strings.NewReader(payload), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	name := seedProfileName("hostonly")
	p := profiles.New(name)
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", containerName(name)).Run() })
	if _, err := importFromParsed(t, m, name, &p, parsed, nil); err != nil {
		t.Fatalf("RunImport: %v", err)
	}

	s := startRunning(t, m, name)
	control := browsertest.ControlClient(f.layout.ControlSocket(name))
	page := browsertest.Page(t, control)

	getNames := func(rawURL string) map[string]bool {
		raw := page.Call("Network.getCookies", map[string]any{"urls": []string{rawURL}})
		var resp struct {
			Cookies []struct{ Name string } `json:"cookies"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, c := range resp.Cookies {
			out[c.Name] = true
		}
		return out
	}
	aGot := getNames("http://a.example.test/")
	bGot := getNames("http://b.example.test/")
	if !aGot["host_only"] || !aGot["dom_wide"] {
		t.Fatalf("a.example.test cookies = %v, want host_only and dom_wide", aGot)
	}
	if bGot["host_only"] || !bGot["dom_wide"] {
		t.Fatalf("b.example.test cookies = %v, want only dom_wide (host_only must not widen)", bGot)
	}
	page.Close()
	stopCleanly(t, m, s.ID)
}

// TestSeedImportMergeAndRunningRefusal covers Docker scenario 5:
// merging into a stopped profile preserves unrelated cookies and updates
// replaced ones; importing into a running profile is refused.
func TestSeedImportMergeAndRunningRefusal(t *testing.T) {
	f := newRealFixture(t)
	m := f.manager(f.layout)
	name := f.profile(m)
	exp := time.Now().Add(48 * time.Hour).Unix()

	first, err := seedimport.Parse(strings.NewReader(fmt.Sprintf(`{
		"cookies":[
			{"name":"keep","value":"orig","domain":".example.test","path":"/","expires":%d,"httpOnly":false,"secure":false,"sameSite":"Lax"},
			{"name":"replace","value":"v1","domain":".example.test","path":"/","expires":%d,"httpOnly":false,"secure":false,"sameSite":"Lax"}
		],"origins":[]
	}`, exp, exp)), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := importFromParsed(t, m, name, nil, first, nil); err != nil {
		t.Fatalf("first merge: %v", err)
	}

	second, err := seedimport.Parse(strings.NewReader(fmt.Sprintf(`{
		"cookies":[
			{"name":"replace","value":"v2","domain":".example.test","path":"/","expires":%d,"httpOnly":false,"secure":false,"sameSite":"Lax"},
			{"name":"added","value":"v3","domain":".example.test","path":"/","expires":%d,"httpOnly":false,"secure":false,"sameSite":"Lax"}
		],"origins":[]
	}`, exp, exp)), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := importFromParsed(t, m, name, nil, second, nil); err != nil {
		t.Fatalf("second merge: %v", err)
	}

	s := startRunning(t, m, name)
	// Running profile must be refused.
	if _, err := importFromParsed(t, m, name, nil, second, nil); !errors.Is(err, ErrProfileBusy) {
		t.Fatalf("RunImport on running profile = %v, want ErrProfileBusy", err)
	}

	control := browsertest.ControlClient(f.layout.ControlSocket(name))
	page := browsertest.Page(t, control)
	raw := page.Call("Network.getCookies", map[string]any{"urls": []string{"http://a.example.test/"}})
	var resp struct {
		Cookies []struct{ Name, Value string } `json:"cookies"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, c := range resp.Cookies {
		got[c.Name] = c.Value
	}
	if got["keep"] != "orig" || got["replace"] != "v2" || got["added"] != "v3" {
		t.Fatalf("merged cookies = %v, want keep=orig replace=v2 added=v3", got)
	}
	page.Close()
	stopCleanly(t, m, s.ID)
}

// TestSeedImportIsolationRestartShutdownNoRoomGeoFailureAndCanary covers Docker
// scenarios 6, 7, 8, 9, 10, 11, and 12.
func TestSeedImportIsolationAndLifecycle(t *testing.T) {
	t.Run("agents-refused-during-import", func(t *testing.T) {
		f := newRealFixture(t)
		m := f.manager(f.layout)
		name := f.profile(m)

		started := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			done <- m.RunImport(ctx, name, nil, func(_ context.Context, _ string) error {
				close(started)
				<-release
				return nil
			})
		}()
		<-started

		if len(m.List()) != 0 {
			t.Fatalf("List() = %+v during import, want empty", m.List())
		}
		if _, ok := m.Live(name); ok {
			t.Fatal("Live() returned true during import")
		}
		if _, _, err := m.Start(context.Background(), name, profiles.ModeAPI); !errors.Is(err, ErrProfileHeld) {
			t.Fatalf("Start during import = %v, want ErrProfileHeld", err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("RunImport: %v", err)
		}
		// Works again after import finishes.
		s := startRunning(t, m, name)
		stopCleanly(t, m, s.ID)
	})

	t.Run("shutdown-stops-import-without-stopping-normal-browsers", func(t *testing.T) {
		f := newRealFixture(t)
		m := f.manager(f.layout)
		keep := f.profile(m)
		imp := f.profile(m)
		s := startRunning(t, m, keep)

		inImport := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- m.RunImport(context.Background(), imp, nil, func(ictx context.Context, _ string) error {
				close(inImport)
				<-ictx.Done()
				return ictx.Err()
			})
		}()
		<-inImport

		sctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := m.StopImports(sctx); err != nil {
			t.Fatalf("StopImports: %v", err)
		}
		if err := <-done; err == nil {
			t.Fatal("expected canceled import error")
		}
		if _, ok := m.Live(keep); !ok {
			t.Fatal("StopImports stopped a normal running browser")
		}
		stopCleanly(t, m, s.ID)
	})

	t.Run("no-room-refuses-without-eviction", func(t *testing.T) {
		f := newRealFixture(t)
		m := f.manager(f.layout)
		busy := f.profile(m)
		target := f.profile(m)
		s := startRunning(t, m, busy)
		// Set memory limit below a single browser so there is no room.
		m.SetMemoryLimit(64<<20, 1<<30)

		err := m.RunImport(context.Background(), target, nil, func(_ context.Context, _ string) error {
			t.Error("import callback ran despite no room")
			return nil
		})
		var noRoom *NoRoomError
		if !errors.As(err, &noRoom) {
			t.Fatalf("RunImport with full memory = %v, want *NoRoomError", err)
		}
		if _, ok := m.Live(busy); !ok {
			t.Fatal("import evicted an existing browser")
		}
		stopCleanly(t, m, s.ID)
	})

	t.Run("proxied-profile-skips-geo-lookup", func(t *testing.T) {
		f := newRealFixture(t)
		m := f.manager(f.layout)
		var geoHits atomic.Int32
		geoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			geoHits.Add(1)
			_, _ = io.WriteString(w, `{"country_iso":"US","time_zone":"America/New_York"}`)
		}))
		t.Cleanup(geoSrv.Close)
		m.SetGeoURL(geoSrv.URL)

		name := seedProfileName("proxied")
		p := profiles.New(name)
		p.Proxy = "http://127.0.0.1:1"
		t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", containerName(name)).Run() })
		if _, err := m.Profiles().Create(context.Background(), p); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := m.RunImport(ctx, name, nil, func(_ context.Context, _ string) error { return nil }); err != nil {
			t.Fatalf("RunImport on proxied profile without stored location failed: %v", err)
		}
		if geoHits.Load() != 0 {
			t.Fatalf("geo lookup URL hit %d times during offline import, want 0", geoHits.Load())
		}
		got, err := m.Profiles().Get(context.Background(), name)
		if err != nil {
			t.Fatal(err)
		}
		if got.Location.Country != "" || got.Location.TimeZone != "" {
			t.Fatalf("import recorded location %+v, want empty", got.Location)
		}
	})

	t.Run("restart-mid-import-reconciles", func(t *testing.T) {
		f := newRealFixture(t)
		ctx := context.Background()
		d1, err := db.Open(ctx, filepath.Join(f.dir, "browserpier.db"))
		if err != nil {
			t.Fatal(err)
		}
		m1, err := NewManager(d1, f.rt, f.layout, slog.New(slog.NewTextHandler(testWriter{t}, nil)))
		if err != nil {
			t.Fatal(err)
		}
		existing := f.profile(m1)
		created := seedProfileName("midnew")
		pNew := profiles.New(created)
		t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", containerName(created)).Run() })
		if _, err := m1.Profiles().Create(ctx, pNew); err != nil {
			t.Fatal(err)
		}
		if err := m1.Profiles().SetImportState(ctx, created, profiles.ImportNew); err != nil {
			t.Fatal(err)
		}
		if err := m1.Profiles().SetImportState(ctx, existing, profiles.ImportExisting); err != nil {
			t.Fatal(err)
		}

		// Spawn a real offline import container with no sessions row and leave
		// it running when m1 closes (simulating an orchestrator crash/restart).
		const orphanID = "import-orphan1"
		if err := m1.prepare(existing, orphanID); err != nil {
			t.Fatal(err)
		}
		pExist, err := m1.Profiles().Get(ctx, existing)
		if err != nil {
			t.Fatal(err)
		}
		cid, err := f.rt.Create(ctx, docker.BrowserSpec{
			Name:       containerName(existing),
			Profile:    existing,
			Session:    orphanID,
			ProfileDir: f.layout.hostDir(existing, "chrome"),
			ControlDir: f.layout.hostDir(existing, "run"),
			FilesDir:   f.layout.hostDir(existing, "files"),
			User:       docker.User(f.layout.UID, f.layout.GID),
			Screen:     pExist.Screen(),
			MountCheck: orphanID,
			Env: []string{
				"BROWSERPIER_NO_NETWORK=true",
				"BROWSERPIER_GEOIP_URL=",
				"BROWSERPIER_MODE=api",
				"BROWSERPIER_BLOCK_ADS=false",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.rt.Start(ctx, cid); err != nil {
			t.Fatal(err)
		}
		// Wait until the offline import browser is up before simulating restart.
		readyDeadline := time.Now().Add(time.Minute)
		for !healthy(ctx, f.layout.ControlSocket(existing)) {
			if time.Now().After(readyDeadline) {
				t.Fatal("orphaned import browser never became healthy")
			}
			time.Sleep(100 * time.Millisecond)
		}

		m1.Close()
		_ = d1.Close()

		// Fresh manager runs Reconcile: stops & removes the stray import
		// container without adopting it, deletes ImportNew, flags ImportExisting.
		m2 := f.manager(f.layout)
		if len(m2.List()) != 0 {
			t.Fatalf("m2.List() = %+v after reconcile, want empty (import container must not be adopted)", m2.List())
		}
		if _, ok := m2.Live(existing); ok {
			t.Fatal("reconcile adopted orphaned import container as a live session")
		}
		leftover, err := f.rt.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(leftover) != 0 {
			t.Fatalf("orphaned import container not removed by reconcile: %+v", leftover)
		}
		if _, err := m2.Profiles().Get(ctx, created); !errors.Is(err, profiles.ErrNotFound) {
			t.Fatalf("interrupted new profile still exists: %v", err)
		}
		got, err := m2.Profiles().Get(ctx, existing)
		if err != nil || got.ImportState != profiles.ImportInterrupted {
			t.Fatalf("existing profile import_state = %q (err=%v), want interrupted", got.ImportState, err)
		}
	})

	t.Run("forced-failure-and-canary-sweep", func(t *testing.T) {
		f := newRealFixture(t)
		var logMu sync.Mutex
		var logBuf bytes.Buffer
		d, err := db.Open(context.Background(), filepath.Join(f.dir, "browserpier.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.Close() })
		m, err := NewManager(d, f.rt, f.layout, slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, buf: &logBuf}, &slog.HandlerOptions{Level: slog.LevelDebug})))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.Close)

		// Forced failure on a new profile deletes it.
		failName := seedProfileName("failnew")
		fp := profiles.New(failName)
		t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", containerName(failName)).Run() })
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		err = m.RunImport(ctx, failName, &fp, func(_ context.Context, _ string) error {
			return errors.New("setting cookies for bad.example failed")
		})
		if err == nil || !strings.Contains(err.Error(), "bad.example") {
			t.Fatalf("forced failure err = %v, want bad.example", err)
		}
		if _, gerr := m.Profiles().Get(context.Background(), failName); !errors.Is(gerr, profiles.ErrNotFound) {
			t.Fatalf("failed new profile not deleted: %v", gerr)
		}

		// Canary sweep: import a canary cookie and verify it never appears in
		// orchestrator logs or files outside chrome/.
		const canaryVal = "CANARY_DOCKER_VAL_998123"
		const canaryName = "CANARY_DOCKER_NAME_4412"
		exp := time.Now().Add(48 * time.Hour).Unix()
		parsed, err := seedimport.Parse(strings.NewReader(fmt.Sprintf(`{
			"cookies":[{"name":%q,"value":%q,"domain":".example.test","path":"/","expires":%d,"httpOnly":true,"secure":false,"sameSite":"Lax"}],
			"origins":[]
		}`, canaryName, canaryVal, exp)), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		cname := seedProfileName("canary")
		cp := profiles.New(cname)
		t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", containerName(cname)).Run() })
		if _, err := importFromParsed(t, m, cname, &cp, parsed, nil); err != nil {
			t.Fatalf("canary RunImport: %v", err)
		}

		logMu.Lock()
		logs := logBuf.String()
		logMu.Unlock()
		for _, secret := range []string{canaryName, canaryVal} {
			if strings.Contains(logs, secret) {
				t.Fatalf("canary %q leaked into orchestrator logs", secret)
			}
		}

		chromeDir := filepath.Join(f.dir, "profiles", cname, "chrome")
		err = filepath.Walk(f.dir, func(path string, info os.FileInfo, werr error) error {
			if werr != nil {
				return nil
			}
			if info.IsDir() {
				if path == chromeDir {
					return filepath.SkipDir
				}
				return nil
			}
			b, rerr := os.ReadFile(path) //nolint:gosec // test dir walk
			if rerr != nil {
				return nil
			}
			for _, secret := range []string{canaryName, canaryVal} {
				if bytes.Contains(b, []byte(secret)) {
					t.Errorf("canary %q leaked outside chrome/ in %s", secret, path)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}
