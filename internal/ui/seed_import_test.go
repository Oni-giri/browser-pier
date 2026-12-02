package ui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/seedimport"
)

func (f *fixture) uploadCookieFile(filename, content string, header ...string) reply {
	f.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := io.WriteString(fw, content); err != nil {
		f.t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		f.t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, f.srv.URL+"/profiles/import-cookies/upload", &buf)
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := f.client.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return reply{resp.StatusCode, resp.Header.Get("Location"), string(b), resp.Header}
}

type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func TestCookieImportUploadReviewAndConfirmNewProfile(t *testing.T) {
	f := newFixture(t)
	var logBuf syncBuf
	f.app.log = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	// Ensure upload streaming creates zero temporary files.
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)

	const (
		canaryName = "CANARY_COOKIE_NAME_9281"
		canaryVal  = "CANARY_COOKIE_VALUE_7731"
		canaryLS   = "CANARY_LOCALSTORAGE_SECRET_4419"
	)

	var gotCookies []seedimport.Cookie
	var gotStorage []seedimport.OriginStorage
	f.app.applyCookies = func(_ context.Context, _ string, cookies []seedimport.Cookie, storage []seedimport.OriginStorage, _ *slog.Logger) (seedimport.ApplyResult, error) {
		gotCookies = cookies
		gotStorage = storage
		keys := 0
		for _, o := range storage {
			keys += len(o.Entries)
		}
		return seedimport.ApplyResult{
			CookiesWritten:     len(cookies),
			StorageKeysWritten: keys,
			ImportedDomains:    []string{"example.com"},
		}, nil
	}

	// Profiles page shows both Import profile and Import cookies.
	want(t, f.get("/profiles"), http.StatusOK, "Import profile", "Import cookies", "/profiles/import-cookies")
	want(t, f.get("/profiles/import-cookies"), http.StatusOK, "Import cookies", "/profiles/import-cookies/upload")
	want(t, f.get("/profiles/import-cookies", "HX-Request", "true"), http.StatusOK, "<dialog data-open", "Import cookies")

	exp := time.Now().Add(48 * time.Hour).Unix()
	payload := fmt.Sprintf(`{
		"cookies": [
			{"name":%q,"value":%q,"domain":".example.com","path":"/","expires":%d,"httpOnly":true,"secure":true,"sameSite":"Lax"},
			{"name":"sess_only","value":"sval","domain":"example.com","path":"/","expires":-1,"httpOnly":true,"secure":true,"sameSite":"Lax"},
			{"name":"other","value":"oval","domain":"other.org","path":"/","expires":%d,"httpOnly":false,"secure":true,"sameSite":"Strict"}
		],
		"origins": [
			{"origin":"https://app.example.com","localStorage":[{"name":"token","value":%q}]}
		]
	}`, canaryName, canaryVal, exp, exp, canaryLS)

	r := f.uploadCookieFile("state.json", payload, "HX-Request", "true")
	want(t, r, http.StatusOK,
		"Playwright storageState",
		html.EscapeString(cookieImportWarning),
		"example.com",
		"other.org",
		"1 session cookie dropped",
		"localStorage (1 key)",
	)
	// Every domain checkbox must start unticked by default.
	if strings.Contains(r.body, `name="domain" value="example.com" checked`) ||
		strings.Contains(r.body, `name="domain" value="other.org" checked`) {
		t.Fatalf("domains must be unticked by default: %s", r.body)
	}
	// Temp directory must remain completely empty (streaming MultipartReader).
	if entries, err := os.ReadDir(tmpDir); err != nil || len(entries) != 0 {
		t.Fatalf("upload wrote temp files: entries=%v err=%v", entries, err)
	}
	// Canary secrets must not appear in the review body or logs.
	for _, secret := range []string{canaryName, canaryVal, canaryLS} {
		if strings.Contains(r.body, secret) {
			t.Fatalf("canary %q leaked into review HTML", secret)
		}
		if strings.Contains(logBuf.String(), secret) {
			t.Fatalf("canary %q leaked into logs", secret)
		}
	}

	// Confirm with no domains selected is refused.
	r = f.post("/profiles/import-cookies/confirm", url.Values{
		"target":   {"new"},
		"new_name": {"seeded"},
	})
	want(t, r, http.StatusUnprocessableEntity, "Select at least one domain")

	// Confirm only example.com into a new profile.
	r = f.post("/profiles/import-cookies/confirm", url.Values{
		"domain":   {"example.com"},
		"target":   {"new"},
		"new_name": {"seeded"},
	})
	if r.code != http.StatusSeeOther || r.location != "/profiles/seeded" {
		t.Fatalf("confirm = %d %q, want 303 /profiles/seeded: %s", r.code, r.location, r.body)
	}
	if len(gotCookies) != 1 || gotCookies[0].RegDomain != "example.com" {
		t.Fatalf("applied cookies = %+v, want only example.com", gotCookies)
	}
	if len(gotStorage) != 1 || gotStorage[0].Origin != "https://app.example.com" {
		t.Fatalf("applied storage = %+v", gotStorage)
	}
	p, err := f.m.Profiles().Get(context.Background(), "seeded")
	if err != nil {
		t.Fatalf("seeded profile missing: %v", err)
	}
	if p.ImportState != profiles.ImportNone {
		t.Fatalf("seeded import_state = %q, want empty", p.ImportState)
	}
	// Flash message and logs must not leak any canary secret.
	page := f.get("/profiles/seeded")
	want(t, page, http.StatusOK, "Imported 1 cookie and 1 localStorage key across 1 domain into seeded")
	for _, secret := range []string{canaryName, canaryVal, canaryLS} {
		if strings.Contains(page.body, secret) || strings.Contains(logBuf.String(), secret) {
			t.Fatalf("canary %q leaked after confirm", secret)
		}
	}

	// Draft was dropped after success: replaying confirm fails as expired.
	r = f.post("/profiles/import-cookies/confirm", url.Values{
		"domain":   {"example.com"},
		"target":   {"new"},
		"new_name": {"seeded-again"},
	})
	want(t, r, http.StatusUnprocessableEntity, "expired")
}

func TestCookieImportSessionIsolationAndExpiry(t *testing.T) {
	f := newFixture(t)
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	f.app.now = func() time.Time { return now }
	f.app.applyCookies = func(_ context.Context, _ string, c []seedimport.Cookie, _ []seedimport.OriginStorage, _ *slog.Logger) (seedimport.ApplyResult, error) {
		return seedimport.ApplyResult{CookiesWritten: len(c), ImportedDomains: []string{"example.com"}}, nil
	}

	exp := now.Add(48 * time.Hour).Unix()
	payload := fmt.Sprintf(`[{"domain":".example.com","name":"a","value":"b","path":"/","secure":true,"httpOnly":true,"sameSite":"lax","expirationDate":%d}]`, exp)
	want(t, f.uploadCookieFile("cookies.json", payload), http.StatusOK, "example.com")

	// A second admin session cannot read or confirm the first session's pending upload.
	cookie2, _, err := f.admin.NewSession(context.Background(), false, "other-browser")
	if err != nil {
		t.Fatal(err)
	}
	jar2, _ := cookiejar.New(nil)
	u, _ := url.Parse(f.srv.URL)
	jar2.SetCookies(u, []*http.Cookie{{Name: auth.CookieName, Value: cookie2, Path: "/"}})
	client2 := &http.Client{Jar: jar2, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	form := url.Values{"domain": {"example.com"}, "target": {"new"}, "new_name": {"stolen"}}.Encode()
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+"/profiles/import-cookies/confirm", strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client2.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body2, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(body2), "expired") {
		t.Fatalf("second admin session confirm = %d %s, want 422 expired", resp.StatusCode, body2)
	}

	// Advance clock past the 10-minute TTL: original session's upload expires.
	now = now.Add(cookieImportTTL)
	r := f.post("/profiles/import-cookies/confirm", url.Values{
		"domain":   {"example.com"},
		"target":   {"new"},
		"new_name": {"late"},
	})
	want(t, r, http.StatusUnprocessableEntity, "expired")
}

func TestCookieImportErrorsAndMergeGuards(t *testing.T) {
	f := newFixture(t)
	f.profile("existing")
	f.profile("running-prof")
	ctx := context.Background()

	// Over 5 MiB refused.
	big := strings.Repeat("a", seedimport.MaxUploadBytes+100)
	want(t, f.uploadCookieFile("big.json", big), http.StatusUnprocessableEntity, "5 MiB")

	// Obscura refused, naming accepted formats.
	obscura := `{"cookies":[{"name":"a","value":"b","domain":"example.com","http_only":true,"same_site":"Lax"}]}`
	want(t, f.uploadCookieFile("obscura.json", obscura), http.StatusUnprocessableEntity, "Obscura", "Playwright", "Cookie-Editor", "cookies.txt")

	// Valid upload with 2 domains.
	exp := time.Now().Add(48 * time.Hour).Unix()
	payload := fmt.Sprintf(`{
		"cookies":[
			{"name":"c1","value":"v1","domain":".a.example.com","path":"/","expires":%d,"httpOnly":true,"secure":true,"sameSite":"Lax"},
			{"name":"c2","value":"v2","domain":".b.example.org","path":"/","expires":%d,"httpOnly":true,"secure":true,"sameSite":"Lax"}
		],
		"origins":[]
	}`, exp, exp)
	want(t, f.uploadCookieFile("two.json", payload), http.StatusOK, "example.com", "example.org")

	// Start running-prof AFTER upload and BEFORE confirm -> refused at confirm!
	if _, _, err := f.m.Start(ctx, "running-prof", ""); err != nil {
		t.Fatal(err)
	}
	r := f.post("/profiles/import-cookies/confirm", url.Values{
		"domain":        {"example.com"},
		"target":        {"existing"},
		"existing_name": {"running-prof"},
	})
	want(t, r, http.StatusUnprocessableEntity, "Stop running-prof")

	// Forced failure into a new profile deletes the new profile.
	f.app.applyCookies = func(_ context.Context, _ string, _ []seedimport.Cookie, _ []seedimport.OriginStorage, _ *slog.Logger) (seedimport.ApplyResult, error) {
		return seedimport.ApplyResult{FailedStep: "setting cookies", FailedDomain: "example.org"}, errors.New("setting cookies for example.org failed")
	}
	r = f.post("/profiles/import-cookies/confirm", url.Values{
		"domain":   {"example.com", "example.org"},
		"target":   {"new"},
		"new_name": {"doomed"},
	})
	want(t, r, http.StatusUnprocessableEntity, "example.org", "The new profile was removed")
	if _, err := f.m.Profiles().Get(ctx, "doomed"); !errors.Is(err, profiles.ErrNotFound) {
		t.Fatalf("failed new profile was not deleted: %v", err)
	}

	// Forced partial failure into an existing stopped profile reports partial domains.
	f.app.applyCookies = func(_ context.Context, _ string, _ []seedimport.Cookie, _ []seedimport.OriginStorage, _ *slog.Logger) (seedimport.ApplyResult, error) {
		return seedimport.ApplyResult{
			CookiesWritten:  1,
			ImportedDomains: []string{"example.com"},
			FailedStep:      "setting cookies",
			FailedDomain:    "example.org",
		}, errors.New("setting cookies for example.org failed")
	}
	r = f.post("/profiles/import-cookies/confirm", url.Values{
		"domain":        {"example.com", "example.org"},
		"target":        {"existing"},
		"existing_name": {"existing"},
	})
	want(t, r, http.StatusUnprocessableEntity, "partial", "example.com", "example.org")
}

func TestCookieImportInterruptedBannerAndDismiss(t *testing.T) {
	f := newFixture(t)
	f.profile("interrupted-prof")
	ctx := context.Background()
	if err := f.m.Profiles().SetImportState(ctx, "interrupted-prof", profiles.ImportInterrupted); err != nil {
		t.Fatal(err)
	}

	r := f.get("/profiles/interrupted-prof")
	want(t, r, http.StatusOK, "A previous cookie import was interrupted", "/profiles/interrupted-prof/dismiss-import", "Dismiss")

	r = f.post("/profiles/interrupted-prof/dismiss-import", nil)
	if r.code != http.StatusSeeOther || r.location != "/profiles/interrupted-prof" {
		t.Fatalf("dismiss = %d %q, want 303 /profiles/interrupted-prof", r.code, r.location)
	}
	r = f.get("/profiles/interrupted-prof")
	if strings.Contains(r.body, "A previous cookie import was interrupted") {
		t.Fatal("interrupted notice still shown after dismiss")
	}
}

func TestCookieImportAccessControlAndCrossOrigin(t *testing.T) {
	f := newFixture(t)
	f.profile("target")

	_, token, err := f.tokens.Create(context.Background(), "agent", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	anon := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// Neither unauthenticated callers nor full-scope agent Bearer tokens can reach cookie import routes.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/profiles/import-cookies"},
		{http.MethodPost, "/profiles/import-cookies/upload"},
		{http.MethodPost, "/profiles/import-cookies/confirm"},
		{http.MethodPost, "/profiles/target/dismiss-import"},
	} {
		req, _ := http.NewRequest(tc.method, f.srv.URL+tc.path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := anon.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther && resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s %s with agent token = %d, want redirect/401/403", tc.method, tc.path, resp.StatusCode)
		}
	}

	// Cross-origin POSTs must be refused by http.CrossOriginProtection (403).
	for _, path := range []string{
		"/profiles/import-cookies/upload",
		"/profiles/import-cookies/confirm",
		"/profiles/target/dismiss-import",
	} {
		r := f.post(path, url.Values{}, "Sec-Fetch-Site", "cross-site", "Origin", "https://evil.example")
		if r.code != http.StatusForbidden {
			t.Errorf("cross-origin POST %s = %d, want 403", path, r.code)
		}
	}
}

func TestImportingNewProfileHiddenFromUI(t *testing.T) {
	f := newFixture(t)
	f.profile("committed")
	ctx := context.Background()
	staged := profiles.New("staged-import")
	if _, err := f.m.Profiles().Create(ctx, staged); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Profiles().SetImportState(ctx, "staged-import", profiles.ImportNew); err != nil {
		t.Fatal(err)
	}

	// List views (/profiles, /agents, layout nav) omit importing_new profiles.
	for _, path := range []string{"/profiles", "/agents"} {
		r := f.get(path)
		if r.code != http.StatusOK {
			t.Fatalf("GET %s = %d", path, r.code)
		}
		if strings.Contains(r.body, "staged-import") {
			t.Errorf("GET %s leaked uncommitted importing_new profile", path)
		}
	}

	// Lookup and edit endpoints return 404 for importing_new profiles.
	for _, path := range []string{
		"/profiles/staged-import",
		"/profiles/staged-import/side",
		"/profiles/staged-import/edit",
		"/profiles/staged-import/icon",
	} {
		if r := f.get(path); r.code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, r.code)
		}
	}
	for _, path := range []string{
		"/profiles/staged-import/edit",
		"/profiles/staged-import/start",
		"/profiles/staged-import/delete",
		"/profiles/staged-import/dismiss-import",
	} {
		if r := f.post(path, url.Values{}); r.code != http.StatusNotFound {
			t.Errorf("POST %s = %d, want 404", path, r.code)
		}
	}

	// Raw store still returns the uncommitted row for reconcileImports.
	if got, err := f.m.Profiles().Get(ctx, "staged-import"); err != nil || got.ImportState != profiles.ImportNew {
		t.Fatalf("raw Profiles().Get = (%+v, %v), want ImportNew", got, err)
	}
}

func TestActiveNewImportHiddenFromExportAndOverviewMemory(t *testing.T) {
	f := newFixture(t)
	f.profile("committed")
	ctx := context.Background()

	// Start a committed profile so Overview loads the live memory report.
	f.rt.Memory = 512 << 20
	f.m.SetMemoryLimit(4<<30, 1<<30)
	if _, _, err := f.m.Start(ctx, "committed", ""); err != nil {
		t.Fatal(err)
	}

	inImport := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	np := profiles.New("secret-staged")
	go func() {
		done <- f.m.RunImport(ctx, "secret-staged", &np, func(context.Context, string) error {
			close(inImport)
			<-release
			return nil
		})
	}()
	<-inImport
	defer func() {
		close(release)
		if err := <-done; err != nil {
			t.Errorf("RunImport: %v", err)
		}
	}()

	// Exporting an actively importing new profile must return 404 (not the
	// held-profile message), even with valid matching passphrases.
	const pass = "correct horse battery"
	exp := f.post("/profiles/secret-staged/export", url.Values{"passphrase": {pass}, "confirm": {pass}})
	if exp.code != http.StatusNotFound {
		t.Fatalf("POST /profiles/secret-staged/export = %d (location=%q), want 404", exp.code, exp.location)
	}

	// Overview must count the import's memory anonymously and never expose its
	// uncommitted profile name in the memory legend or elsewhere.
	f.app.forget()
	ov := f.get("/")
	if ov.code != http.StatusOK {
		t.Fatalf("GET / = %d", ov.code)
	}
	if strings.Contains(ov.body, "secret-staged") {
		t.Fatalf("GET / leaked uncommitted importing_new profile name in Overview:\n%s", ov.body)
	}
	if !strings.Contains(ov.body, "committed") || !strings.Contains(ov.body, "Importing") {
		t.Fatalf("GET / memory legend missing committed or anonymous Importing entry:\n%s", ov.body)
	}
}
