package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"html"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/seedimport"
)

const (
	exportPass       = "a long passphrase"
	canaryCookieName = "CANARY_EXPORT_COOKIE_NAME_5521"
	canaryCookieVal  = "CANARY_EXPORT_COOKIE_VALUE_8830"
)

// exportCookies is what the stubbed export browser answers.
func exportCookies() []seedimport.ExportCookie {
	exp := float64(time.Now().Add(30 * 24 * time.Hour).Unix())
	return []seedimport.ExportCookie{
		{Name: canaryCookieName, Value: canaryCookieVal, Domain: ".example.com", Path: "/", Expires: exp, HTTPOnly: true, Secure: true, SameSite: "Lax"},
		{Name: "pref", Value: "CANARY_PREF_VALUE", Domain: "other.org", Path: "/", Expires: exp, SameSite: "Strict"},
	}
}

// plantLocalStorage puts the seedimport LevelDB fixture in profile's chrome/.
func (f *fixture) plantLocalStorage(profile string) string {
	f.t.Helper()
	dst := filepath.Join(f.m.Layout().ProfileDir(profile), "chrome", "Default", "Local Storage", "leveldb")
	if err := os.MkdirAll(dst, 0o700); err != nil {
		f.t.Fatal(err)
	}
	src := filepath.Join("..", "seedimport", "testdata", "localstorage")
	entries, err := os.ReadDir(src)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(src, e.Name()))
		if err != nil {
			f.t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, e.Name()), b, 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
	return dst
}

// flashOf is the one-time message a reply set, if any.
func flashOf(r reply) string {
	for _, c := range (&http.Response{Header: r.header}).Cookies() {
		if c.Name == flashCookie {
			v, _ := url.QueryUnescape(c.Value)
			return v
		}
	}
	return ""
}

func downloadForm(pass string, domains ...string) url.Values {
	return url.Values{"passphrase": {pass}, "confirm": {pass}, "domain": domains, "back": {"/profiles"}}
}

func openAge(t *testing.T, b []byte) []byte {
	t.Helper()
	id, err := age.NewScryptIdentity(exportPass)
	if err != nil {
		t.Fatal(err)
	}
	r, err := age.Decrypt(bytes.NewReader(b), id)
	if err != nil {
		t.Fatalf("age -d: %v", err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// otherAdmin is a client signed in as another admin session (another device).
func (f *fixture) otherAdmin(device string) *http.Client {
	f.t.Helper()
	cookie, _, err := f.admin.NewSession(context.Background(), false, device)
	if err != nil {
		f.t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	su, _ := url.Parse(f.srv.URL)
	jar.SetCookies(su, []*http.Cookie{{Name: auth.CookieName, Value: cookie, Path: "/"}})
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// cookieExportDrafts are the exports held in memory, for every session.
func (f *fixture) cookieExportDrafts() []cookieExportDraft {
	f.app.cookieExportMu.Lock()
	defer f.app.cookieExportMu.Unlock()
	return slices.Collect(maps.Values(f.app.cookieExports))
}

func noLSCopies(t *testing.T, f *fixture, profile string) {
	t.Helper()
	if left, _ := filepath.Glob(filepath.Join(f.m.Layout().ProfileDir(profile), seedimport.LocalStorageScratchPrefix+"*")); len(left) > 0 {
		t.Fatalf("localStorage copies left behind: %v", left)
	}
}

// TestCookieExportReadChooseAndDownload: the menu item reads the stopped
// profile, the dialog lists its registrable domains unticked, and the
// download is age-encrypted storageState JSON of the ticked ones only.
// No cookie or localStorage value reaches the page or the log.
func TestCookieExportReadChooseAndDownload(t *testing.T) {
	f := newFixture(t)
	var logBuf syncBuf
	f.app.log = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)
	f.profile("github")
	f.plantLocalStorage("github")
	var gotSock string
	f.app.readCookies = func(_ context.Context, sock string) ([]seedimport.ExportCookie, error) {
		gotSock = sock
		if !f.m.IsImporting("github") {
			t.Error("cookies read while the profile wasn't held")
		}
		return exportCookies(), nil
	}

	want(t, f.get("/profiles"), http.StatusOK, "Export cookies (JSON)", `action="/profiles/github/export-cookies"`)
	want(t, f.get("/profiles/github"), http.StatusOK, "Export cookies (JSON)", `value="/profiles/github"`)

	r := f.post("/profiles/github/export-cookies", url.Values{"back": {"/profiles/github"}}, "HX-Request", "true")
	want(t, r, http.StatusOK, "<dialog data-open", "Export cookies from github",
		`name="domain" value="example.com"`, `name="domain" value="localhost"`, `name="domain" value="other.org"`,
		"localStorage (4 keys)", "1 cookie (1 HttpOnly, 1 Secure)",
		html.EscapeString("No session cookies came back after the browser stopped"),
		`name="passphrase"`, `minlength="10"`, "Download encrypted file", `value="/profiles/github"`)
	if strings.Contains(r.body, " checked") {
		t.Fatalf("a domain starts ticked: %s", r.body)
	}
	if strings.Contains(r.body, "left out") {
		t.Fatal("localStorage reported left out though it was read")
	}
	if gotSock != f.m.Layout().ControlSocket("github") {
		t.Fatalf("read cookies from %q", gotSock)
	}
	noLSCopies(t, f, "github")
	if f.m.IsImporting("github") {
		t.Fatal("profile still held after the read")
	}

	// Download example.com and localhost, not other.org.
	d := f.post("/profiles/github/export-cookies/download", downloadForm(exportPass, "example.com", "localhost", "nowhere.test", "example.com"))
	if d.code != http.StatusOK || d.header.Get("Content-Type") != "application/octet-stream" ||
		!strings.Contains(d.header.Get("Content-Disposition"), `attachment; filename="github-cookies-`) ||
		!strings.HasSuffix(d.header.Get("Content-Disposition"), `.json.age"`) ||
		d.header.Get("Cache-Control") != "no-store" || d.header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("download = %d %v", d.code, d.header)
	}
	if strings.Contains(d.body, canaryCookieVal) || strings.Contains(d.body, `"cookies"`) {
		t.Fatal("the download isn't encrypted")
	}
	plain := openAge(t, []byte(d.body))
	var state struct {
		Cookies []struct{ Name, Value, Domain, SameSite string } `json:"cookies"`
		Origins []struct {
			Origin       string `json:"origin"`
			LocalStorage []struct{ Name, Value string }
		} `json:"origins"`
	}
	if err := json.Unmarshal(plain, &state); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, plain)
	}
	if len(state.Cookies) != 1 || state.Cookies[0].Value != canaryCookieVal || state.Cookies[0].SameSite != "Lax" {
		t.Fatalf("cookies = %+v", state.Cookies)
	}
	var origins []string
	for _, o := range state.Origins {
		origins = append(origins, o.Origin)
	}
	if strings.Join(origins, " ") != "https://example.com https://sub.example.com http://localhost:8080" {
		t.Fatalf("origins = %v", origins)
	}
	if strings.Contains(string(plain), "other.org") || strings.Contains(string(plain), "CANARY_PREF_VALUE") {
		t.Fatal("an unticked domain was exported")
	}

	// Downloaded: the export is gone from memory.
	again := f.post("/profiles/github/export-cookies/download", downloadForm(exportPass, "example.com"))
	if again.code != http.StatusSeeOther || !strings.Contains(flashOf(again), "That export expired") {
		t.Fatalf("second download = %d %q", again.code, flashOf(again))
	}

	// Nothing written to disk, nothing secret logged.
	if entries, err := os.ReadDir(tmpDir); err != nil || len(entries) != 0 {
		t.Fatalf("export wrote temp files: %v %v", entries, err)
	}
	logs := logBuf.String()
	for _, secret := range []string{canaryCookieName, canaryCookieVal, "CANARY_PREF_VALUE", "pref", "café", "naïve", "clé", "theme", "navy", "CANARY_PARTITIONED", exportPass} {
		if strings.Contains(logs, secret) {
			t.Fatalf("log holds %q:\n%s", secret, logs)
		}
	}
	if !strings.Contains(logs, "exporting cookies") || !strings.Contains(logs, "domains=2") {
		t.Fatalf("export not logged by counts: %s", logs)
	}
	noLSCopies(t, f, "github")
}

// TestCookieExportDownloadChecks: a short or mismatched passphrase, no
// domain, or no export read refuses the download before any byte of it.
func TestCookieExportDownloadChecks(t *testing.T) {
	f := newFixture(t)
	f.profile("github")
	f.app.readCookies = func(context.Context, string) ([]seedimport.ExportCookie, error) { return exportCookies(), nil }

	r := f.post("/profiles/github/export-cookies/download", downloadForm(exportPass, "example.com"))
	if !strings.Contains(flashOf(r), "That export expired") {
		t.Fatalf("download with nothing read = %d %q", r.code, flashOf(r))
	}
	want(t, f.post("/profiles/github/export-cookies", url.Values{}, "HX-Request", "true"), http.StatusOK, "Export cookies from github")

	mismatch := downloadForm(exportPass, "example.com")
	mismatch.Set("confirm", exportPass+"!")
	for name, tc := range map[string]struct {
		form url.Values
		msg  string
	}{
		"short":     {downloadForm("123456789", "example.com"), "at least 10 characters"},
		"long":      {downloadForm(strings.Repeat("p", 1025), "example.com"), "at most 1024 characters"},
		"mismatch":  {mismatch, "don't match"},
		"no domain": {downloadForm(exportPass), "Select at least one domain"},
		"unknown":   {downloadForm(exportPass, "nowhere.test"), "Select at least one domain"},
	} {
		r := f.post("/profiles/github/export-cookies/download", tc.form)
		if r.code != http.StatusSeeOther || !strings.Contains(flashOf(r), tc.msg) || r.header.Get("Content-Disposition") != "" {
			t.Errorf("%s: %d %q", name, r.code, flashOf(r))
		}
	}
	// Refusals keep the export: a right form still downloads.
	d := f.post("/profiles/github/export-cookies/download", downloadForm(exportPass, "other.org"))
	if d.code != http.StatusOK || !strings.Contains(string(openAge(t, []byte(d.body))), "CANARY_PREF_VALUE") {
		t.Fatalf("download after refusals = %d", d.code)
	}
}

// TestCookieExportPendingPerSession: one export per admin session, for 10
// minutes, for the profile it read; another session can't download it, and
// a new read replaces the one before.
func TestCookieExportPendingPerSession(t *testing.T) {
	f := newFixture(t)
	f.profile("github")
	f.profile("gitlab")
	f.app.readCookies = func(context.Context, string) ([]seedimport.ExportCookie, error) { return exportCookies(), nil }
	now := time.Now()
	f.app.now = func() time.Time { return now }

	want(t, f.post("/profiles/github/export-cookies", url.Values{}, "HX-Request", "true"), http.StatusOK, "Export cookies from github")

	// Another admin session (another device) can't download it.
	r := f.doWith(f.otherAdmin("phone"), http.MethodPost, "/profiles/github/export-cookies/download", downloadForm(exportPass, "example.com"))
	if r.code != http.StatusSeeOther || r.header.Get("Content-Disposition") != "" || strings.Contains(r.body, "age-encryption") {
		t.Fatalf("another session downloaded the export: %d", r.code)
	}

	// Not another profile's.
	if r := f.post("/profiles/gitlab/export-cookies/download", downloadForm(exportPass, "example.com")); !strings.Contains(flashOf(r), "expired") {
		t.Fatalf("download for another profile = %d %q", r.code, flashOf(r))
	}

	// A new read replaces it.
	want(t, f.post("/profiles/gitlab/export-cookies", url.Values{}, "HX-Request", "true"), http.StatusOK, "Export cookies from gitlab")
	if r := f.post("/profiles/github/export-cookies/download", downloadForm(exportPass, "example.com")); !strings.Contains(flashOf(r), "expired") {
		t.Fatalf("the replaced export still downloads: %d", r.code)
	}

	// Kept 10 minutes.
	now = now.Add(9 * time.Minute)
	if r := f.post("/profiles/gitlab/export-cookies/download", downloadForm(exportPass, "example.com")); r.code != http.StatusOK {
		t.Fatalf("download at 9 minutes = %d %q", r.code, flashOf(r))
	}
	want(t, f.post("/profiles/gitlab/export-cookies", url.Values{}, "HX-Request", "true"), http.StatusOK, "Export cookies from gitlab")
	now = now.Add(10 * time.Minute)
	if r := f.post("/profiles/gitlab/export-cookies/download", downloadForm(exportPass, "example.com")); !strings.Contains(flashOf(r), "expired") {
		t.Fatalf("download at 10 minutes = %d %q", r.code, flashOf(r))
	}
}

// TestCookieExportEvictedWhenIdle: a kept export's timer drops it from
// memory with no request to ask for it, and the timer of an export that
// was replaced leaves the new one alone.
func TestCookieExportEvictedWhenIdle(t *testing.T) {
	f := newFixture(t)
	f.profile("github")
	f.app.readCookies = func(context.Context, string) ([]seedimport.ExportCookie, error) { return exportCookies(), nil }
	fireNow := func(d cookieExportDraft) {
		f.app.cookieExportMu.Lock()
		defer f.app.cookieExportMu.Unlock()
		d.timer.Reset(time.Nanosecond)
	}

	want(t, f.post("/profiles/github/export-cookies", url.Values{}, "HX-Request", "true"), http.StatusOK, "Export cookies from github")
	first := f.cookieExportDrafts()
	if len(first) != 1 || first[0].timer == nil {
		t.Fatalf("drafts = %+v, want one with a timer", first)
	}
	want(t, f.post("/profiles/github/export-cookies", url.Values{}, "HX-Request", "true"), http.StatusOK, "Export cookies from github")
	fireNow(first[0])
	time.Sleep(50 * time.Millisecond)
	second := f.cookieExportDrafts()
	if len(second) != 1 || second[0].gen == first[0].gen {
		t.Fatalf("the replaced export's timer dropped the new one: %+v", second)
	}

	fireNow(second[0])
	for deadline := time.Now().Add(5 * time.Second); len(f.cookieExportDrafts()) > 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the export stayed in memory after its timer fired")
		}
	}
	if r := f.post("/profiles/github/export-cookies/download", downloadForm(exportPass, "example.com")); !strings.Contains(flashOf(r), "expired") {
		t.Fatalf("download after eviction = %d %q", r.code, flashOf(r))
	}
}

// TestCookieExportDroppedOnSignOut: signing out drops the session's
// export at once, and signing out the other devices drops theirs.
func TestCookieExportDroppedOnSignOut(t *testing.T) {
	f := newFixture(t)
	f.profile("github")
	f.app.readCookies = func(context.Context, string) ([]seedimport.ExportCookie, error) { return exportCookies(), nil }
	phone := f.otherAdmin("phone")
	want(t, f.doWith(phone, http.MethodPost, "/profiles/github/export-cookies", url.Values{}, "HX-Request", "true"), http.StatusOK, "Export cookies from github")
	want(t, f.post("/profiles/github/export-cookies", url.Values{}, "HX-Request", "true"), http.StatusOK, "Export cookies from github")
	if n := len(f.cookieExportDrafts()); n != 2 {
		t.Fatalf("%d exports held, want 2", n)
	}

	if r := f.post("/settings/sign-out-others", url.Values{}); r.code != http.StatusSeeOther {
		t.Fatalf("sign out others = %d", r.code)
	}
	if n := len(f.cookieExportDrafts()); n != 1 {
		t.Fatalf("%d exports held after signing out the other devices, want 1 (this one's)", n)
	}
	if r := f.post("/profiles/github/export-cookies/download", downloadForm(exportPass, "example.com")); r.code != http.StatusOK {
		t.Fatalf("this device's download = %d %q", r.code, flashOf(r))
	}

	want(t, f.post("/profiles/github/export-cookies", url.Values{}, "HX-Request", "true"), http.StatusOK, "Export cookies from github")
	if r := f.post("/logout", url.Values{}); r.code != http.StatusSeeOther {
		t.Fatalf("sign out = %d", r.code)
	}
	if d := f.cookieExportDrafts(); len(d) != 0 {
		t.Fatalf("the export outlived signing out: %+v", d)
	}
}

// TestCookieExportStopsOnShutdown: a shutdown while localStorage is read
// ends the export, holding nothing, while a read that gives up on its own
// (its time limit, an unreadable file) leaves localStorage out.
func TestCookieExportStopsOnShutdown(t *testing.T) {
	f := newFixture(t)
	f.profile("github")
	f.app.readCookies = func(context.Context, string) ([]seedimport.ExportCookie, error) { return exportCookies(), nil }
	f.app.readLocalStorage = func(context.Context, string, string) ([]seedimport.OriginStorage, error) {
		return nil, seedimport.ErrLocalStorageUnread
	}
	want(t, f.post("/profiles/github/export-cookies", url.Values{}, "HX-Request", "true"), http.StatusOK,
		"localStorage was left out because it couldn", `value="example.com"`)

	stopped := make(chan error, 1)
	f.app.readLocalStorage = func(ctx context.Context, _, _ string) ([]seedimport.OriginStorage, error) {
		go func() { stopped <- f.m.StopImports(context.Background()) }()
		<-ctx.Done()
		return nil, seedimport.ErrLocalStorageUnread
	}
	r := f.post("/profiles/github/export-cookies", url.Values{}, "HX-Request", "true")
	if !strings.Contains(flashOf(r), "Reading github's cookies was stopped.") {
		t.Fatalf("export during shutdown = %d %q", r.code, flashOf(r))
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if d := f.cookieExportDrafts(); len(d) != 0 {
		t.Fatalf("an export was kept though shutdown stopped it: %+v", d)
	}
}

// TestCookieExportRefusals: a running profile, a held one, a missing one,
// and a read that fails each refuse cleanly, holding nothing after.
func TestCookieExportRefusals(t *testing.T) {
	f := newFixture(t)
	f.profile("github")
	f.app.readCookies = func(context.Context, string) ([]seedimport.ExportCookie, error) {
		return nil, errors.New("couldn't read the profile's cookies")
	}

	if r := f.post("/profiles/nobody/export-cookies", url.Values{}, "HX-Request", "true"); r.code != http.StatusNotFound {
		t.Fatalf("missing profile = %d", r.code)
	}

	r := f.post("/profiles/github/export-cookies", url.Values{"back": {"/profiles/github"}}, "HX-Request", "true")
	if r.code != http.StatusNoContent || r.header.Get("HX-Redirect") != "/profiles/github" || !strings.Contains(flashOf(r), "Couldn't read github's cookies: couldn't read the profile's cookies.") {
		t.Fatalf("failed read = %d %v %q", r.code, r.header, flashOf(r))
	}
	if f.m.IsImporting("github") {
		t.Fatal("held after a failed read")
	}

	release, err := f.m.Hold("github")
	if err != nil {
		t.Fatal(err)
	}
	if r := f.post("/profiles/github/export-cookies", url.Values{}, "HX-Request", "true"); !strings.Contains(flashOf(r), "github is busy right now") {
		t.Fatalf("held profile = %d %q", r.code, flashOf(r))
	}
	release()

	f.app.readCookies = func(context.Context, string) ([]seedimport.ExportCookie, error) {
		t.Error("a running profile was read")
		return nil, nil
	}
	if _, _, err := f.m.Start(context.Background(), "github", ""); err != nil {
		t.Fatal(err)
	}
	want(t, f.get("/profiles"), http.StatusOK, `title="Stop the browser first">Export cookies (JSON)`)
	if r := f.post("/profiles/github/export-cookies", url.Values{}, "HX-Request", "true"); !strings.Contains(flashOf(r), "Stop github's browser before exporting its cookies.") {
		t.Fatalf("running profile = %d %q", r.code, flashOf(r))
	}
}

// TestCookieExportLeavesUnreadableLocalStorageOut: a localStorage folder
// that can't be read safely (a planted link) leaves it out, says so, and
// still exports the cookies.
func TestCookieExportLeavesUnreadableLocalStorageOut(t *testing.T) {
	f := newFixture(t)
	f.profile("github")
	dst := f.plantLocalStorage("github")
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("CANARY_OUTSIDE"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(dst, "000010.ldb")); err != nil {
		t.Fatal(err)
	}
	f.app.readCookies = func(context.Context, string) ([]seedimport.ExportCookie, error) { return exportCookies(), nil }
	r := f.post("/profiles/github/export-cookies", url.Values{}, "HX-Request", "true")
	want(t, r, http.StatusOK, "localStorage was left out because it couldn", "The file holds cookies only.", `value="example.com"`)
	if strings.Contains(r.body, `value="localhost"`) || strings.Contains(r.body, "localStorage (") {
		t.Fatal("localStorage listed though it was left out")
	}
	noLSCopies(t, f, "github")
}

func TestCookieExportEmptyProfile(t *testing.T) {
	f := newFixture(t)
	f.profile("github")
	f.app.readCookies = func(context.Context, string) ([]seedimport.ExportCookie, error) { return nil, nil }
	r := f.post("/profiles/github/export-cookies", url.Values{}, "HX-Request", "true")
	want(t, r, http.StatusOK, "github has no cookies or localStorage to export.")
	if strings.Contains(r.body, "Download encrypted file") || strings.Contains(r.body, "No session cookies") {
		t.Fatalf("empty export offers a download: %s", r.body)
	}
	// Without htmx, the same as a page.
	want(t, f.post("/profiles/github/export-cookies", url.Values{}), http.StatusOK, "<h1>Export cookies</h1>", "github has no cookies")
}

// TestCookieExportIsTheAdminsAlone: no agent token, signed-out request or
// cross-site form reaches either route, and neither the agent API nor MCP
// can read cookies out of a profile.
func TestCookieExportIsTheAdminsAlone(t *testing.T) {
	f := newFixture(t)
	f.profile("github")
	f.app.readCookies = func(context.Context, string) ([]seedimport.ExportCookie, error) {
		t.Error("cookies read for a request that isn't the admin's")
		return exportCookies(), nil
	}
	_, token, err := f.tokens.Create(context.Background(), "research-bot", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/profiles/github/export-cookies", "/profiles/github/export-cookies/download"} {
		for who, header := range map[string][]string{"agent token": {"Authorization", "Bearer " + token}, "signed out": nil} {
			req, _ := http.NewRequest(http.MethodPost, f.srv.URL+path, strings.NewReader(downloadForm(exportPass, "example.com").Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			for i := 0; i+1 < len(header); i += 2 {
				req.Header.Set(header[i], header[i+1])
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s %s: %d, want 401", who, path, resp.StatusCode)
			}
			if who == "agent token" && (!bytes.Contains(body, []byte("cookie exports are for the admin")) || bytes.Contains(body, []byte("recordings"))) {
				t.Errorf("%s %s: 401 says %q", who, path, body)
			}
		}
		if r := f.post(path, url.Values{}, "Sec-Fetch-Site", "cross-site"); r.code != http.StatusForbidden {
			t.Errorf("cross-site %s: %d, want 403", path, r.code)
		}
		if r := f.get(path); r.code != http.StatusMethodNotAllowed {
			t.Errorf("GET %s: %d, want 405", path, r.code)
		}
	}
	// The agent-facing packages never reach the export.
	for _, dir := range []string{"../api", "../mcp"} {
		err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") {
				return err
			}
			b, err := os.ReadFile(p) //nolint:gosec // this repo's own source
			if err != nil {
				return err
			}
			for _, banned := range []string{"RunExport", "ReadCookies", "ReadLocalStorage", "seedimport", "export-cookies"} {
				if bytes.Contains(b, []byte(banned)) {
					t.Errorf("%s refers to %s", p, banned)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
