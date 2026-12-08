package ui

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Oni-giri/browser-pier/internal/archive"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/vault"
)

// lockedBuffer is a log the handlers write to and tests read.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// fakeBackend is a vault the tests control.
type fakeBackend struct {
	mu     sync.Mutex
	items  []vault.ItemSummary
	test   vault.TestResult
	err    error // every call fails with it
	closed int   // how many times the service closed it
}

func (b *fakeBackend) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed++
}

func (b *fakeBackend) closes() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

func (b *fakeBackend) set(f func(b *fakeBackend)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f(b)
}

func (b *fakeBackend) Test(context.Context) (vault.TestResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.test, b.err
}

func (b *fakeBackend) ListItems(context.Context) ([]vault.ItemSummary, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]vault.ItemSummary(nil), b.items...), b.err
}

func (b *fakeBackend) Summary(_ context.Context, id string) (vault.ItemSummary, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return vault.ItemSummary{}, b.err
	}
	for _, it := range b.items {
		if it.ID == id {
			return it, nil
		}
	}
	return vault.ItemSummary{}, fmt.Errorf("%w: it is in the trash", vault.ErrUnavailable)
}

func (b *fakeBackend) GetSecret(context.Context, string, vault.Field) (string, error) {
	return "", fmt.Errorf("the UI never asks for a value")
}

// The canaries: typed into Settings, they must never come back.
const (
	canarySecret   = "canary-client-SECRET-31f0"
	canaryPassword = "canary-master-PW-8e2d"
)

const (
	mailID = "aaaaaaaa-0000-4000-8000-000000000001"
	bankID = "aaaaaaaa-0000-4000-8000-000000000002"
)

func vaultItems() []vault.ItemSummary {
	regex := vault.MatchRegex
	return []vault.ItemSummary{
		{ID: mailID, Name: "Work mail", URIs: []vault.URI{{Value: "https://mail.example.com"}}, HasUsername: true, HasPassword: true, HasTOTP: true},
		{ID: bankID, Name: "Bank", URIs: []vault.URI{{Value: `^https://bank\.example/.*`, Match: &regex}}, HasPassword: true, Reprompt: true},
	}
}

// setUpVault saves complete settings, with the canaries as secrets.
func (f *fixture) setUpVault() {
	f.t.Helper()
	r := f.post("/settings/vault", url.Values{"url": {"https://vault.example.com"}, "email": {"pier@example.com"},
		"client_id": {"user.22222222-2222-4222-8222-222222222222"}, "client_secret": {canarySecret}, "master_password": {canaryPassword}})
	if r.code != http.StatusSeeOther {
		f.t.Fatalf("saving the vault: %d %.300s", r.code, r.body)
	}
	f.vaultBackend.set(func(b *fakeBackend) { b.items = vaultItems() })
}

// noCanaries checks a page and the logs hold no secret typed in.
func (f *fixture) noCanaries(what, body string) {
	f.t.Helper()
	for _, c := range []string{canarySecret, canaryPassword} {
		if strings.Contains(body, c) {
			f.t.Errorf("%s shows a secret", what)
		}
		if strings.Contains(f.logs.String(), c) {
			f.t.Errorf("a secret was logged (after %s)", what)
		}
	}
}

func TestVaultSettingsKeepSecretsWriteOnly(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	want(t, f.get("/settings"), http.StatusOK, `id="vault"`, "Not set", `name="client_secret"`)
	f.setUpVault()
	r := f.get("/settings")
	want(t, r, http.StatusOK, "https://vault.example.com", "pier@example.com", "user.22222222-2222-4222-8222-222222222222",
		"Saved · type to replace", "Leave empty to keep it.", "Test connection")
	f.noCanaries("Settings", r.body)

	// Saving other fields with the secret fields empty keeps the secrets.
	r = f.post("/settings/vault", url.Values{"url": {"https://vault.example.com"}, "email": {"other@example.com"},
		"client_id": {"user.22222222-2222-4222-8222-222222222222"}, "client_secret": {""}, "master_password": {""}})
	if r.code != http.StatusSeeOther {
		t.Fatalf("second save: %d", r.code)
	}
	cfg, err := f.settings.VaultConfig(ctx)
	if err != nil || cfg.Email != "other@example.com" || cfg.ClientSecret != canarySecret || cfg.MasterPassword != canaryPassword {
		t.Fatalf("after saving with empty secrets: email %q, secrets kept %t %t, %v", cfg.Email, cfg.ClientSecret == canarySecret, cfg.MasterPassword == canaryPassword, err)
	}
	// A typed secret replaces the saved one.
	f.post("/settings/vault", url.Values{"client_secret": {"replaced-secret"}})
	if cfg, _ := f.settings.VaultConfig(ctx); cfg.ClientSecret != "replaced-secret" || cfg.MasterPassword != canaryPassword {
		t.Fatal("a new client secret wasn't saved, or touched the password")
	}
	// A bad value is refused and not echoed.
	r = f.post("/settings/vault", url.Values{"url": {"https://user:" + canaryPassword + "@vault.example.com"}})
	want(t, r, http.StatusUnprocessableEntity, "can&#39;t hold a user name or password")
	f.noCanaries("a refused save", r.body)
	r = f.post("/settings/vault", url.Values{"client_id": {"organization." + canarySecret}})
	want(t, r, http.StatusUnprocessableEntity, "personal API key")
	f.noCanaries("a refused client ID", r.body)

	// Remove forgets them all, and the unlocked vault with them: the
	// backend is closed at once, not on the next call.
	want(t, f.get("/settings"), http.StatusOK, `form="vault-remove">Remove</button>`)
	if _, err := f.vault.ListItems(ctx); err != nil {
		t.Fatal(err)
	}
	closed := f.vaultBackend.closes()
	if r := f.post("/settings/vault/remove", url.Values{}); r.code != http.StatusSeeOther {
		t.Fatalf("remove: %d", r.code)
	}
	if cfg, _ := f.settings.VaultConfig(ctx); cfg != (vault.Config{}) {
		t.Fatalf("after remove: %+v", cfg.URL)
	}
	if n := f.vaultBackend.closes(); n != closed+1 {
		t.Fatalf("remove closed the backend %d times, want once", n-closed)
	}
	if r := f.get("/settings"); strings.Contains(r.body, `form="vault-remove">Remove</button>`) {
		t.Fatal("Remove offered with nothing saved")
	}
}

func TestSavingVaultSettingsDropsTheUnlockedVault(t *testing.T) {
	f := newFixture(t)
	f.setUpVault()
	if _, err := f.vault.ListItems(context.Background()); err != nil {
		t.Fatal(err)
	}
	closed := f.vaultBackend.closes()
	f.post("/settings/vault", url.Values{"email": {"other@example.com"}})
	if n := f.vaultBackend.closes(); n != closed+1 {
		t.Fatalf("saving closed the backend %d times, want once", n-closed)
	}
}

func TestVaultSettingsFromTheEnvironmentAreLocked(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.setUpVault()
	f.app.o.Vault = vault.NewService(f.settings, vault.Config{URL: "https://env-vault.example.com", ClientSecret: "env-" + canarySecret},
		func(vault.Config, string) (vault.Backend, error) { return f.vaultBackend, nil }, vault.Options{})
	r := f.get("/settings")
	want(t, r, http.StatusOK, "https://env-vault.example.com", "Set by <code>BROWSERPIER_VAULT_URL</code>", "Set by <code>BROWSERPIER_VAULT_CLIENT_SECRET</code>",
		`name="email"`, `name="master_password"`)
	cell := r.body[strings.Index(r.body, `id="vault"`):]
	cell = cell[:strings.Index(cell, "</section>")]
	if strings.Contains(cell, `name="url"`) || strings.Contains(cell, `name="client_secret"`) {
		t.Fatal("a setting from the environment can be edited")
	}
	if strings.Contains(r.body, "env-"+canarySecret) {
		t.Fatal("the environment's secret is shown")
	}
	f.noCanaries("Settings", r.body)
	// Remove is offered for what is saved here, never for the
	// environment's settings alone.
	if !strings.Contains(cell, `form="vault-remove">Remove</button>`) {
		t.Fatal("no Remove with settings saved")
	}
	envOnly := newFixture(t)
	envOnly.app.o.Vault = vault.NewService(envOnly.settings, vault.Config{URL: "https://env-vault.example.com", Email: "env@example.com"},
		func(vault.Config, string) (vault.Backend, error) { return envOnly.vaultBackend, nil }, vault.Options{})
	if r := envOnly.get("/settings"); r.code != http.StatusOK || strings.Contains(r.body, `form="vault-remove">Remove</button>`) {
		t.Fatalf("Remove offered for the environment's settings alone: %d", r.code)
	}
	// A form trying to change them anyway leaves the saved ones alone.
	f.post("/settings/vault", url.Values{"url": {"https://evil.example.com"}, "client_secret": {"x"}, "email": {"new@example.com"}})
	cfg, _ := f.settings.VaultConfig(ctx)
	if cfg.URL != "https://vault.example.com" || cfg.ClientSecret != canarySecret || cfg.Email != "new@example.com" {
		t.Fatalf("saved %q, secret kept %t, email %q", cfg.URL, cfg.ClientSecret == canarySecret, cfg.Email)
	}
}

func TestVaultTestConnection(t *testing.T) {
	f := newFixture(t)
	r := f.post("/settings/vault/test", url.Values{})
	want(t, r, http.StatusUnprocessableEntity, "Fill in every field first.")
	f.setUpVault()
	f.vaultBackend.set(func(b *fakeBackend) {
		b.test = vault.TestResult{Items: 2, Collections: 1, Warnings: []string{"BrowserPier's account can change items in 1 collection.", "This server's clock is 45s off the vault's."}}
	})
	r = f.post("/settings/vault/test", url.Values{})
	want(t, r, http.StatusOK, "Connected.", "2 logins BrowserPier can use, in 1 collection.", "can change items in 1 collection", "clock is 45s off")
	f.noCanaries("a test", r.body)
	// A failure says why, is kept as the last error, and shows on
	// Settings and on a linked profile's pages.
	f.profile("mail")
	if err := f.m.Profiles().SetLogin(context.Background(), "mail", profiles.Login{ItemID: mailID, Label: "login 1"}); err != nil {
		t.Fatal(err)
	}
	f.vaultBackend.set(func(b *fakeBackend) {
		b.err = fmt.Errorf("the vault refused the sign-in (400): check the client ID and client secret")
	})
	r = f.post("/settings/vault/test", url.Values{})
	want(t, r, http.StatusUnprocessableEntity, "The test failed: The vault refused the sign-in (400)")
	want(t, f.get("/settings"), http.StatusOK, "Last vault error", "refused the sign-in")
	want(t, f.get("/profiles/mail"), http.StatusOK, "Last vault error", "refused the sign-in")
	want(t, f.get("/profiles/mail/side"), http.StatusOK, "Last vault error")
	// The edit page's check fails the same way, shown once; when the
	// vault answers again, the old error goes with the next check.
	r = f.get("/profiles/mail/edit")
	want(t, r, http.StatusOK, "refused the sign-in")
	if strings.Contains(r.body, "Last vault error") {
		t.Fatal("the check's error shown twice")
	}
	f.vaultBackend.set(func(b *fakeBackend) { b.err = nil })
	r = f.get("/profiles/mail/edit")
	want(t, r, http.StatusOK, "Work mail")
	if strings.Contains(r.body, "Last vault error") || strings.Contains(r.body, "refused the sign-in") {
		t.Fatal("the edit page showed a vault error its own check had just cleared")
	}
	f.vaultBackend.set(func(b *fakeBackend) {
		b.err = fmt.Errorf("the vault refused the sign-in (400): check the client ID and client secret")
	})
	f.post("/settings/vault/test", url.Values{})
	// A test that works clears it.
	f.vaultBackend.set(func(b *fakeBackend) { b.err = nil })
	f.post("/settings/vault/test", url.Values{})
	if r := f.get("/settings"); strings.Contains(r.body, "Last vault error") {
		t.Fatal("the last error stayed after a working test")
	}
}

func TestLinkAProfilesLogin(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.profile("mail")
	// No vault yet: the edit page says to set one up; the picker too.
	want(t, f.get("/profiles/mail/edit"), http.StatusOK, `id="login"`, "Set up a vault in")
	want(t, f.get("/profiles/mail/login"), http.StatusOK, "No vault is set up")
	f.setUpVault()
	want(t, f.get("/profiles/mail/edit"), http.StatusOK, "Link a login…", "Linking a login hides passwords saved in this profile’s Chromium.")

	// The picker: names, addresses and which fields are set; never a
	// value; the label defaults to login 1, never the item's name.
	r := f.get("/profiles/mail/login")
	want(t, r, http.StatusOK, "Work mail", "https://mail.example.com", ">username<", ">password<", ">TOTP<", "master password re-prompt",
		"never match in BrowserPier", "· never matches", `name="label" value="login 1"`, "Agents see this label.",
		"Linking a login hides passwords saved in this profile’s Chromium.")
	f.noCanaries("the picker", r.body)

	r = f.post("/profiles/mail/login", url.Values{"item_id": {mailID}, "label": {"login 1"}})
	if r.code != http.StatusSeeOther || r.location != "/profiles/mail/edit#login" {
		t.Fatalf("link: %d %s %.300s", r.code, r.location, r.body)
	}
	if got, _ := f.m.Profiles().Logins(ctx, "mail"); len(got) != 1 || got[0] != (profiles.Login{ItemID: mailID, Label: "login 1"}) {
		t.Fatalf("linked %+v", got)
	}
	want(t, f.get("/profiles/mail/edit"), http.StatusOK, "Linked", "login 1", "Work mail", "Change…", "Unlink")
	want(t, f.get("/profiles/mail"), http.StatusOK, "<dt>Login</dt>", ">login 1</a>")

	// Relinking replaces it, with a label of the admin's.
	f.post("/profiles/mail/login", url.Values{"item_id": {bankID}, "label": {"  Bank_2.x  "}})
	if got, _ := f.m.Profiles().Logins(ctx, "mail"); len(got) != 1 || got[0] != (profiles.Login{ItemID: bankID, Label: "Bank_2.x"}) {
		t.Fatalf("relinked %+v", got)
	}
	// Bad labels, no item and an item the vault doesn't have are refused.
	for _, c := range []struct {
		form url.Values
		msg  string
	}{
		{url.Values{"item_id": {mailID}, "label": {""}}, "Give it a label"},
		{url.Values{"item_id": {mailID}, "label": {"mail@example.com"}}, "Give it a label"},
		{url.Values{"item_id": {mailID}, "label": {strings.Repeat("x", 33)}}, "Give it a label"},
		{url.Values{"label": {"login 1"}}, "Choose a login."},
		{url.Values{"item_id": {"aaaaaaaa-0000-4000-8000-0000000000ff"}, "label": {"login 1"}}, "isn&#39;t available in the vault"},
	} {
		want(t, f.post("/profiles/mail/login", c.form), http.StatusUnprocessableEntity, c.msg)
	}
	if got, _ := f.m.Profiles().Logins(ctx, "mail"); len(got) != 1 || got[0].ItemID != bankID {
		t.Fatalf("a refused link changed it: %+v", got)
	}

	// The item leaves the vault: the link shows broken, to relink or unlink.
	f.vaultBackend.set(func(b *fakeBackend) { b.items = b.items[:1] })
	want(t, f.get("/profiles/mail/edit"), http.StatusOK, "Broken", "isn’t in the vault any more: It is in the trash.", "Change…", "Unlink")
	if r := f.post("/profiles/mail/login/unlink", url.Values{}); r.code != http.StatusSeeOther {
		t.Fatalf("unlink: %d", r.code)
	}
	if has, _ := f.m.Profiles().HasLogin(ctx, "mail"); has {
		t.Fatal("still linked")
	}
	want(t, f.get("/profiles/mail"), http.StatusOK, "<dt>Login</dt><dd>None</dd>")
	if r := f.get("/profiles/nobody/login"); r.code != http.StatusNotFound {
		t.Fatalf("an unknown profile's picker: %d", r.code)
	}
}

func TestLoginLinkedWhileRunningNeedsARestart(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.profile("mail")
	f.setUpVault()
	if _, _, err := f.m.Start(ctx, "mail", ""); err != nil {
		t.Fatal(err)
	}
	r := f.post("/profiles/mail/login", url.Values{"item_id": {mailID}, "label": {"login 1"}})
	if r.code != http.StatusSeeOther {
		t.Fatalf("link: %d", r.code)
	}
	want(t, f.get("/profiles/mail"), http.StatusOK, "restart the browser to use the login")
	want(t, f.get("/profiles/mail/edit"), http.StatusOK, "Restart it to use the login.")
	s, _ := f.m.Live("mail")
	if _, err := f.m.Stop(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.m.Start(ctx, "mail", ""); err != nil {
		t.Fatal(err)
	}
	if r := f.get("/profiles/mail"); strings.Contains(r.body, "restart the browser to use the login") {
		t.Fatal("still asks for a restart after one")
	}
}

func TestVaultRoutesAreTheAdminsAlone(t *testing.T) {
	f := newFixture(t)
	f.profile("mail")
	f.setUpVault()
	_, token, err := f.tokens.Create(context.Background(), "research-bot", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	anon := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	posts := map[string]url.Values{
		"/settings/vault":             {"url": {"https://evil.example.com"}},
		"/settings/vault/remove":      {},
		"/settings/vault/test":        {},
		"/profiles/mail/login":        {"item_id": {mailID}, "label": {"login 1"}},
		"/profiles/mail/login/unlink": {},
	}
	for path, form := range posts {
		if r := f.doWith(anon, http.MethodPost, path, form, "Authorization", "Bearer "+token); r.code != http.StatusUnauthorized {
			t.Errorf("agent token POST %s: %d, want 401", path, r.code)
		}
		if r := f.doWith(anon, http.MethodPost, path, form); r.code != http.StatusUnauthorized && (r.code != http.StatusSeeOther || !strings.HasPrefix(r.location, "/login")) {
			t.Errorf("signed out POST %s: %d %s, want it refused", path, r.code, r.location)
		}
		if r := f.post(path, form, "Sec-Fetch-Site", "cross-site"); r.code != http.StatusForbidden {
			t.Errorf("cross-site POST %s: %d, want 403", path, r.code)
		}
	}
	if r := f.doWith(anon, http.MethodGet, "/profiles/mail/login", nil, "Authorization", "Bearer "+token); r.code != http.StatusUnauthorized {
		t.Errorf("agent token GET the picker: %d", r.code)
	}
	cfg, _ := f.settings.VaultConfig(context.Background())
	if has, _ := f.m.Profiles().HasLogin(context.Background(), "mail"); has || cfg.URL != "https://vault.example.com" {
		t.Fatalf("a refused request changed something: linked %t, url %q", has, cfg.URL)
	}
}

// TestArchiveCarriesTheLinkNotTheVault: exporting a linked profile writes
// the link's item ID and label, never the vault's credentials; importing
// links it again.
func TestArchiveCarriesTheLinkNotTheVault(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.profile("mail")
	f.setUpVault()
	if err := f.m.Profiles().SetLogin(ctx, "mail", profiles.Login{ItemID: mailID, Label: "Work"}); err != nil {
		t.Fatal(err)
	}
	const pass = "correct horse battery"
	r := f.post("/profiles/mail/export", url.Values{"passphrase": {pass}, "confirm": {pass}})
	if r.code != http.StatusOK {
		t.Fatalf("export: %d %.200s", r.code, r.body)
	}
	id, _ := age.NewScryptIdentity(pass)
	dec, err := age.Decrypt(strings.NewReader(r.body), id)
	if err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(dec)
	if err != nil {
		t.Fatal(err)
	}
	all, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(bytes.NewReader(all))
	if h, err := tr.Next(); err != nil || h.Name != "manifest.json" {
		t.Fatalf("first entry %v, %v", h, err)
	}
	manifest, _ := io.ReadAll(tr)
	var got struct {
		Profile struct {
			Logins []map[string]any `json:"logins"`
		} `json:"profile"`
	}
	if err := json.Unmarshal(manifest, &got); err != nil || len(got.Profile.Logins) != 1 || len(got.Profile.Logins[0]) != 2 ||
		got.Profile.Logins[0]["item_id"] != mailID || got.Profile.Logins[0]["label"] != "Work" {
		t.Fatalf("manifest: %s (%v)", manifest, err)
	}
	for _, s := range []string{canarySecret, canaryPassword, "vault.example.com", "pier@example.com", "user.2222"} {
		if bytes.Contains(all, []byte(s)) {
			t.Errorf("the archive holds %q", s)
		}
	}

	// Importing: the first valid link is kept, the rest left out.
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "chrome"), 0o700); err != nil {
		t.Fatal(err)
	}
	m := archive.Manifest{Version: "1.0.0", ExportedAt: time.Now(), Profile: archive.Profile{
		Name: "moved", DefaultMode: "visual", AutoStopMinutes: 15, Width: 1440, Height: 900, HandoffPolicy: "pin",
		Logins: []archive.Login{{ItemID: "x", Label: "bad/label"}, {ItemID: bankID, Label: " login 1 "}, {ItemID: mailID, Label: "second"}}}}
	var exp bytes.Buffer
	if err := archive.Export(&exp, src, m, pass); err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("passphrase", pass)
	fw, _ := mw.CreateFormFile("archive", "moved.browserpier.age")
	_, _ = fw.Write(exp.Bytes())
	_ = mw.Close()
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+"/profiles/import", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := f.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/profiles/moved" {
		t.Fatalf("import: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if got, _ := f.m.Profiles().Logins(ctx, "moved"); len(got) != 1 || got[0] != (profiles.Login{ItemID: bankID, Label: "login 1"}) {
		t.Fatalf("imported links %+v", got)
	}
	// On an instance whose vault lacks the item, it shows broken.
	f.vaultBackend.set(func(b *fakeBackend) { b.items = nil })
	want(t, f.get("/profiles/moved/edit"), http.StatusOK, "Broken")
}
