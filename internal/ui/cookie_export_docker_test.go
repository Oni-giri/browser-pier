//go:build docker

// The cookie export end to end, against real browser containers; see
// internal/sessions/docker_test.go for the environment it needs.
package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/publicsuffix"

	"github.com/Oni-giri/browser-pier/internal/api"
	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/browsertest"
	"github.com/Oni-giri/browser-pier/internal/db"
	"github.com/Oni-giri/browser-pier/internal/docker"
	"github.com/Oni-giri/browser-pier/internal/files"
	"github.com/Oni-giri/browser-pier/internal/handoff"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/seedimport"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// exportRig is BrowserPier with real browsers: the web UI and the agent
// API on one server, an admin signed in, an agent token, and every log
// line kept for the canary sweep.
type exportRig struct {
	t      *testing.T
	dir    string
	rt     *docker.Client
	layout sessions.Layout
	m      *sessions.Manager
	app    *UI
	admin  *auth.Admin
	srv    *httptest.Server
	client *http.Client
	token  string
	logs   *syncBuf
}

func newExportRig(t *testing.T) *exportRig {
	t.Helper()
	image := os.Getenv("BROWSERPIER_TEST_IMAGE")
	if image == "" {
		t.Skip("BROWSERPIER_TEST_IMAGE not set; run `make test-docker`")
	}
	ctx := context.Background()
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
	if err := rt.UseDataDir(ctx, dir, dir); err != nil {
		t.Fatal(err)
	}
	r := &exportRig{t: t, dir: dir, rt: rt, logs: &syncBuf{},
		layout: sessions.Layout{DataDir: dir, HostDataDir: dir, UID: os.Getuid(), GID: os.Getgid()}}
	log := slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r.m = r.manager(log)

	d, err := db.Open(ctx, filepath.Join(dir, "browserpier.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	r.admin, err = auth.NewAdmin(ctx, d, "the-admin-password", log)
	if err != nil {
		t.Fatal(err)
	}
	tokens := auth.NewTokens(d)
	if _, r.token, err = tokens.Create(ctx, "research-bot", true, nil); err != nil {
		t.Fatal(err)
	}
	web := auth.NewWeb(r.admin, tokens, log, auth.WebOptions{CookieSecure: "auto"})
	// The profile page reads open handoffs (TestActivityPanelRefusalsInABrowser).
	ho := handoff.New(d, r.m, log)
	t.Cleanup(ho.Close)
	r.app = New(r.m, web, ho, nil, log, Options{HostMemory: 16 << 30})
	mux := http.NewServeMux()
	web.Register(mux)
	api.New(r.m, web, files.New(r.m.Layout().FilesDir, 1<<20, os.Getuid(), os.Getgid()), log, "").Register(mux)
	r.app.Register(mux)
	r.srv = httptest.NewServer(new(http.CrossOriginProtection).Handler(mux))
	t.Cleanup(r.srv.Close)
	r.client = r.signedIn("laptop")
	return r
}

// manager opens a Manager on the rig's database, as a started
// orchestrator would (Reconcile included).
func (r *exportRig) manager(log *slog.Logger) *sessions.Manager {
	r.t.Helper()
	d, err := db.Open(context.Background(), filepath.Join(r.dir, "browserpier.db"))
	if err != nil {
		r.t.Fatal(err)
	}
	m, err := sessions.NewManager(d, r.rt, r.layout, log)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := m.Reconcile(context.Background()); err != nil {
		r.t.Fatal(err)
	}
	m.SetMemoryLimit(8<<30, 1<<30)
	r.t.Cleanup(func() {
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

// signedIn is a client with an admin session of its own (a device).
func (r *exportRig) signedIn(device string) *http.Client {
	r.t.Helper()
	cookie, _, err := r.admin.NewSession(context.Background(), false, device)
	if err != nil {
		r.t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	u, _ := url.Parse(r.srv.URL)
	jar.SetCookies(u, []*http.Cookie{{Name: auth.CookieName, Value: cookie, Path: "/"}})
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (r *exportRig) post(c *http.Client, path string, form url.Values, header ...string) reply {
	r.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, r.srv.URL+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := c.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return reply{resp.StatusCode, resp.Header.Get("Location"), string(b), resp.Header}
}

// profile makes a profile that reaches the test site on the Docker host.
func (r *exportRig) profile(name string) {
	r.t.Helper()
	p := profiles.New(name)
	p.Width, p.Height = 1280, 800
	p.LocalNetwork = true
	if _, err := r.m.Profiles().Create(context.Background(), p); err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "browserpier-"+name).Run() })
}

// run starts profile, does fn in its page, and stops it gracefully.
func (r *exportRig) run(profile string, fn func(page *browsertest.CDP)) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	s, _, err := r.m.Start(ctx, profile, "")
	if err != nil || s.State != sessions.Running {
		r.t.Fatalf("Start %s = %+v, %v", profile, s, err)
	}
	page := browsertest.Page(r.t, browsertest.ControlClient(r.layout.ControlSocket(profile)))
	fn(page)
	page.Close()
	if s, err := r.m.Stop(ctx, s.ID); err != nil || s.State != sessions.Stopped {
		r.t.Fatalf("Stop %s = %+v, %v", profile, s, err)
	}
}

// siteDomain is the test site's registrable domain, as the export groups
// it: the address itself, or the host's eTLD+1.
func siteDomain(t *testing.T, siteURL string) string {
	t.Helper()
	u, err := url.Parse(siteURL)
	if err != nil {
		t.Fatal(err)
	}
	host := u.Hostname()
	if net.ParseIP(host) != nil {
		return host
	}
	if reg, err := publicsuffix.EffectiveTLDPlusOne(host); err == nil {
		return reg
	}
	return host
}

func (r *exportRig) noCopiesLeft(profile string) {
	r.t.Helper()
	if left, _ := filepath.Glob(filepath.Join(r.layout.ProfileDir(profile), seedimport.LocalStorageScratchPrefix+"*")); len(left) > 0 {
		r.t.Fatalf("localStorage copies left behind: %v", left)
	}
}

func (r *exportRig) noSecretsLogged(secrets ...string) {
	r.t.Helper()
	logs := r.logs.String()
	for _, s := range secrets {
		if strings.Contains(logs, s) {
			r.t.Fatalf("a log line holds %q", s)
		}
	}
}

// TestCookieExportRoundTripDocker: sign in and store localStorage, stop,
// export, age -d, import into a new profile: it is signed in with the
// same localStorage. During the read the export browser has no network
// and the agent API's start_browser gets 409; nothing secret is logged
// and no copy is left behind.
func TestCookieExportRoundTripDocker(t *testing.T) {
	r := newExportRig(t)
	site := browsertest.NewSite(t, browsertest.SiteHost(t))
	host := siteDomain(t, site.URL)
	const canaryLS = "CANARY_LS_VALUE_EXPORT_6612"

	src := fmt.Sprintf("src-%d", time.Now().UnixNano()%1e6)
	r.profile(src)
	var token string
	r.run(src, func(page *browsertest.CDP) {
		token = site.Login(t, page)
		page.Eval(fmt.Sprintf(`localStorage.setItem("theme", "navy"); localStorage.setItem("CANARY_LS_KEY", %q); localStorage.length`, canaryLS))
	})

	// The read: start_browser is refused while it holds the profile, and
	// the export browser sends and receives nothing.
	var startCode int
	var startBody string
	var stats struct {
		BytesSent     int64 `json:"bytes_sent"`
		BytesReceived int64 `json:"bytes_received"`
	}
	r.app.readCookies = func(ctx context.Context, sock string) ([]seedimport.ExportCookie, error) {
		req, _ := http.NewRequest(http.MethodPost, r.srv.URL+"/api/sessions", strings.NewReader(fmt.Sprintf(`{"profile": %q}`, src)))
		req.Header.Set("Authorization", "Bearer "+r.token)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			startCode, startBody = resp.StatusCode, string(b)
		}
		cookies, err := seedimport.ReadCookies(ctx, sock)
		if resp, gerr := browsertest.ControlClient(sock).Get("http://control/proxy/stats"); gerr == nil {
			_ = json.NewDecoder(resp.Body).Decode(&stats)
			_ = resp.Body.Close()
		} else {
			t.Errorf("GET /proxy/stats: %v", gerr)
		}
		return cookies, err
	}
	before := site.Requests()
	d := r.post(r.client, "/profiles/"+src+"/export-cookies", url.Values{"back": {"/profiles"}}, "HX-Request", "true")
	want(t, d, http.StatusOK, "Export cookies from "+src, `name="domain" value="`+host+`"`, "localStorage (2 keys)")
	if strings.Contains(d.body, "left out") || strings.Contains(d.body, " checked") {
		t.Fatalf("dialog: %s", d.body)
	}
	if startCode != http.StatusConflict || !strings.Contains(startBody, "exported or imported") {
		t.Fatalf("start_browser during the export = %d %s, want 409 held", startCode, startBody)
	}
	if site.Requests() != before || stats.BytesSent != 0 || stats.BytesReceived != 0 {
		t.Fatalf("the export browser used the network: %d site requests, %+v", site.Requests()-before, stats)
	}
	r.noCopiesLeft(src)
	if r.m.IsImporting(src) {
		t.Fatal("still held after the read")
	}

	// Download, then age -d.
	dl := r.post(r.client, "/profiles/"+src+"/export-cookies/download", downloadForm(exportPass, host))
	if dl.code != http.StatusOK {
		t.Fatalf("download = %d %q", dl.code, flashOf(dl))
	}
	if strings.Contains(dl.body, token) || strings.Contains(dl.body, canaryLS) {
		t.Fatal("the download isn't encrypted")
	}
	plain := openAge(t, []byte(dl.body))
	if !strings.Contains(string(plain), token) || !strings.Contains(string(plain), canaryLS) {
		t.Fatalf("the export lacks the login or localStorage: %s", plain)
	}

	// Import it into a new profile, as Import cookies does.
	parsed, err := seedimport.Parse(strings.NewReader(string(plain)), time.Now())
	if err != nil {
		t.Fatalf("import refuses the export: %v", err)
	}
	cookies, storage := parsed.FilterDomains([]string{host})
	dst := fmt.Sprintf("dst-%d", time.Now().UnixNano()%1e6)
	np := profiles.New(dst)
	np.Width, np.Height, np.LocalNetwork = 1280, 800, true
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "browserpier-"+dst).Run() })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if err := r.m.RunImport(ctx, dst, &np, func(ictx context.Context, sock string) error {
		_, aerr := seedimport.Apply(ictx, sock, cookies, storage, nil)
		return aerr
	}); err != nil {
		t.Fatalf("import: %v", err)
	}
	r.run(dst, func(page *browsertest.CDP) {
		if got := site.Account(t, page); got != token {
			t.Errorf("imported profile signed in as %q, want %q", got, token)
		}
		if got := page.Eval(`localStorage.getItem("theme") + ":" + localStorage.getItem("CANARY_LS_KEY")`); got != "navy:"+canaryLS {
			t.Errorf("imported localStorage = %v", got)
		}
	})

	r.noSecretsLogged(token, canaryLS, "CANARY_LS_KEY", exportPass)
	r.noCopiesLeft(src)
}

// TestCookieExportFallbackPendingAndSweepDocker: a localStorage folder over
// the cap leaves localStorage out and says so, cookies still exported; the
// read export is the reading admin session's only, for 10 minutes; and a
// copy a crash left behind goes at the next start.
func TestCookieExportFallbackPendingAndSweepDocker(t *testing.T) {
	r := newExportRig(t)
	site := browsertest.NewSite(t, browsertest.SiteHost(t))
	host := siteDomain(t, site.URL)

	name := fmt.Sprintf("big-%d", time.Now().UnixNano()%1e6)
	r.profile(name)
	var token string
	r.run(name, func(page *browsertest.CDP) {
		token = site.Login(t, page)
		page.Eval(`localStorage.setItem("theme", "navy")`)
	})
	// 65 MiB in the folder (sparse: only its size matters), in a file
	// LevelDB doesn't recognize and so leaves alone.
	lsDir := filepath.Join(r.layout.ProfileDir(name), "chrome", "Default", "Local Storage", "leveldb")
	pad, err := os.Create(filepath.Join(lsDir, "padding.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if err := pad.Truncate(65 << 20); err != nil {
		t.Fatal(err)
	}
	_ = pad.Close()

	now := time.Now()
	r.app.now = func() time.Time { return now }
	d := r.post(r.client, "/profiles/"+name+"/export-cookies", url.Values{}, "HX-Request", "true")
	want(t, d, http.StatusOK, "localStorage was left out because it", "over the 64 MiB the export reads", "The file holds cookies only.", `value="`+host+`"`)
	if strings.Contains(d.body, "localStorage (") {
		t.Fatal("localStorage listed though it was left out")
	}
	r.noCopiesLeft(name)

	// Another admin session can't download it.
	phone := r.signedIn("phone")
	if o := r.post(phone, "/profiles/"+name+"/export-cookies/download", downloadForm(exportPass, host)); o.code != http.StatusSeeOther || !strings.Contains(flashOf(o), "expired") {
		t.Fatalf("another session's download = %d %q", o.code, flashOf(o))
	}
	// Ten minutes on, nor can the session that read it.
	now = now.Add(10 * time.Minute)
	if o := r.post(r.client, "/profiles/"+name+"/export-cookies/download", downloadForm(exportPass, host)); !strings.Contains(flashOf(o), "expired") {
		t.Fatalf("download after 10 minutes = %d %q", o.code, flashOf(o))
	}
	// Read again: the cookies alone come out.
	want(t, r.post(r.client, "/profiles/"+name+"/export-cookies", url.Values{}, "HX-Request", "true"), http.StatusOK, "left out")
	dl := r.post(r.client, "/profiles/"+name+"/export-cookies/download", downloadForm(exportPass, host))
	if dl.code != http.StatusOK {
		t.Fatalf("download = %d %q", dl.code, flashOf(dl))
	}
	var state struct {
		Cookies []struct{ Value string } `json:"cookies"`
		Origins []json.RawMessage        `json:"origins"`
	}
	if err := json.Unmarshal(openAge(t, []byte(dl.body)), &state); err != nil {
		t.Fatal(err)
	}
	if len(state.Cookies) != 1 || state.Cookies[0].Value != token || len(state.Origins) != 0 {
		t.Fatalf("cookies-only export = %+v", state)
	}
	r.noCopiesLeft(name)

	// A copy a crash left behind goes when BrowserPier starts again.
	left := filepath.Join(r.layout.ProfileDir(name), seedimport.LocalStorageScratchPrefix+"crash")
	if err := os.MkdirAll(left, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(left, "000003.log"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.manager(slog.New(slog.NewTextHandler(r.logs, nil)))
	if _, err := os.Stat(left); !os.IsNotExist(err) {
		t.Fatalf("Reconcile left the copy: %v", err)
	}
	if _, err := os.Stat(filepath.Join(lsDir, "padding.bin")); err != nil {
		t.Fatalf("Reconcile touched the profile's own folder: %v", err)
	}

	r.noSecretsLogged(token, exportPass)
}
