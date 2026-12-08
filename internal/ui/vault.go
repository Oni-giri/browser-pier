package ui

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/vault"
)

// The vault in the web UI: Settings → Vault, and a profile's login. All
// of it is the signed-in admin's alone; no agent route or MCP tool reads
// or sets any of it. A vault's credentials and an item's values never
// reach a page, a log or an error: the client secret and master password
// are write-only fields, and items show their names, addresses and which
// fields are set.

// vaultTimeout bounds a call to the vault from a page: a first call signs
// in and derives the master key, which Argon2id may take a few seconds
// over.
const vaultTimeout = 60 * time.Second

// vaultView is Settings → Vault as shown: never a secret, only whether
// each is set.
type vaultView struct {
	URL, Email, ClientID   string
	SecretSet, PasswordSet bool
	Locked                 vault.Locked
	Complete               bool
	Saved                  bool // some setting is saved here, for Remove to forget
	LastError              vault.LastError
	Test                   *vault.TestResult // a test just run
	TestErr                string
}

func (u *UI) vaultView(ctx context.Context) (*vaultView, error) {
	if u.o.Vault == nil {
		return nil, nil
	}
	cfg, locked, err := u.o.Vault.Settings(ctx)
	if err != nil {
		return nil, err
	}
	saved, err := u.settings.VaultConfig(ctx)
	if err != nil {
		return nil, err
	}
	v := &vaultView{URL: cfg.URL, Email: cfg.Email, ClientID: cfg.ClientID, SecretSet: cfg.ClientSecret != "", PasswordSet: cfg.MasterPassword != "",
		Locked: locked, Complete: cfg.Complete(), Saved: saved != (vault.Config{})}
	if v.LastError, err = u.o.Vault.LastError(ctx); err != nil {
		u.log.Warn("reading the last vault error", "err", err)
	}
	return v, nil
}

// saveVault saves Settings → Vault. A setting from the environment is
// left as it is; an empty secret field keeps the saved secret. Nothing
// typed is logged or echoed.
func (u *UI) saveVault(w http.ResponseWriter, r *http.Request) {
	if u.o.Vault == nil {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	saved, err := u.settings.VaultConfig(r.Context())
	if err != nil {
		u.log.Error("reading the vault settings", "err", err)
		http.Error(w, "something went wrong", http.StatusInternalServerError)
		return
	}
	_, locked, err := u.o.Vault.Settings(r.Context())
	if err != nil {
		u.log.Error("reading the vault settings", "err", err)
		http.Error(w, "something went wrong", http.StatusInternalServerError)
		return
	}
	next := saved
	field := func(name string, locked bool, to *string) {
		if _, ok := r.PostForm[name]; ok && !locked {
			*to = strings.TrimSpace(r.PostFormValue(name))
		}
	}
	field("url", locked.URL, &next.URL)
	field("email", locked.Email, &next.Email)
	field("client_id", locked.ClientID, &next.ClientID)
	if v := r.PostFormValue("client_secret"); v != "" && !locked.ClientSecret {
		next.ClientSecret = v
	}
	if v := r.PostFormValue("master_password"); v != "" && !locked.MasterPassword {
		next.MasterPassword = v
	}
	if err := u.settings.SaveVault(r.Context(), next); err != nil {
		u.settingsError(w, r, "vault", sentence(err.Error()))
		return
	}
	u.o.Vault.Reset() // the old settings' token and keys go now
	u.log.Info("vault settings saved from the UI", "complete", u.o.Vault.Configured(r.Context()))
	done(w, r, "/settings#vault", "Vault settings saved", false)
}

// removeVault forgets the vault settings saved here; those from the
// environment stay. Profiles keep their links, broken until a vault is
// set up again.
func (u *UI) removeVault(w http.ResponseWriter, r *http.Request) {
	if u.o.Vault == nil {
		http.NotFound(w, r)
		return
	}
	if err := u.settings.SaveVault(r.Context(), vault.Config{}); err != nil {
		u.log.Error("removing the vault settings", "err", err)
		done(w, r, "/settings#vault", "Couldn't remove the vault settings", true)
		return
	}
	u.o.Vault.Reset() // the token and unlocked keys go with them
	u.log.Info("vault settings removed from the UI")
	done(w, r, "/settings#vault", "Vault settings removed", false)
}

// testVault signs in, unlocks the vault and counts what BrowserPier can
// use, and shows what it found on Settings.
func (u *UI) testVault(w http.ResponseWriter, r *http.Request) {
	if u.o.Vault == nil {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), vaultTimeout)
	defer cancel()
	res, testErr := u.o.Vault.Test(ctx)
	d, err := u.settingsData(r)
	if err != nil {
		u.log.Error("reading settings", "err", err)
		http.Error(w, "something went wrong", http.StatusInternalServerError)
		return
	}
	status := http.StatusOK
	switch {
	case errors.Is(testErr, vault.ErrNotConfigured):
		d.Vault.TestErr, status = "Fill in every field first.", http.StatusUnprocessableEntity
	case testErr != nil:
		u.log.Warn("vault test from the UI failed", "err", testErr)
		d.Vault.TestErr, status = sentence(testErr.Error()), http.StatusUnprocessableEntity
	default:
		u.log.Info("vault tested from the UI", "items", res.Items, "collections", res.Collections, "warnings", len(res.Warnings))
		d.Vault.Test = &res
		// The last error, cleared by the test, isn't shown beside it.
		d.Vault.LastError = vault.LastError{}
	}
	u.render(w, r, status, "settings", "Settings", "settings", d)
}

// loginStatus is a profile's login as its pages show it.
type loginStatus struct {
	// Link is the login linked, nil for none.
	Link *profiles.Login
	// Configured: the vault is set up.
	Configured bool
	// Item is the linked item as the vault has it, when checked and
	// found; Broken says why the link is broken; CheckErr that the vault
	// couldn't be asked.
	Item     *vault.ItemSummary
	Broken   string
	CheckErr string
	// LastError is the last vault error, for a profile with a link.
	LastError vault.LastError
	// Restart: the browser runs, started before the link was made.
	Restart bool
}

// loginStatus reads a profile's link; check also asks the vault for the
// item, to tell a broken link.
func (u *UI) loginStatus(ctx context.Context, name string, check bool) *loginStatus {
	if u.o.Vault == nil {
		return nil
	}
	st := &loginStatus{Configured: u.o.Vault.Configured(ctx)}
	links, err := u.m.Profiles().Logins(ctx, name)
	if err != nil {
		u.log.Warn("reading a profile's vault login", "profile", name, "err", err)
		st.CheckErr = "Couldn't read the profile's login."
		return st
	}
	if len(links) == 0 {
		return st
	}
	st.Link = &links[0]
	if s, ok := u.m.Live(name); ok && !s.PasswordManagerDisabled {
		st.Restart = true
	}
	st.LastError, _ = u.o.Vault.LastError(ctx)
	if !check || !st.Configured {
		return st
	}
	ctx, cancel := context.WithTimeout(ctx, vaultTimeout)
	defer cancel()
	item, err := u.o.Vault.Summary(ctx, st.Link.ItemID)
	switch {
	case errors.Is(err, vault.ErrUnavailable):
		st.Broken = brokenWhy(err)
	case err != nil:
		st.CheckErr = sentence(err.Error())
		st.LastError = vault.LastError{} // the same error, shown once
	default:
		st.Item = &item
		st.LastError = vault.LastError{} // read before the check, which cleared it
	}
	return st
}

// brokenWhy is why an unavailable item is, in the vault package's words
// after its "isn't available" prefix.
func brokenWhy(err error) string {
	msg := err.Error()
	if _, why, ok := strings.Cut(msg, ": "); ok {
		return sentence(why)
	}
	return sentence(msg)
}

// loginPage is the data of /profiles/{name}/login: the picker.
type loginPage struct {
	Name     string
	Running  bool
	Status   *loginStatus
	Items    []vault.ItemSummary
	ItemsErr string
	Selected string // the item chosen
	Label    string
	Error    string
}

// LabelHint is the help under the label field.
func (loginPage) LabelHint() string { return "Agents see this label." }

func (u *UI) loginPageData(r *http.Request, name string) (loginPage, bool) {
	p, err := u.getProfile(r.Context(), name)
	if err != nil {
		return loginPage{}, false
	}
	_, running := u.m.Live(p.Name)
	d := loginPage{Name: p.Name, Running: running, Status: u.loginStatus(r.Context(), p.Name, false), Label: profiles.DefaultLoginLabel}
	if l := d.Status.Link; l != nil {
		d.Selected, d.Label = l.ItemID, l.Label
	}
	if !d.Status.Configured {
		return d, true
	}
	ctx, cancel := context.WithTimeout(r.Context(), vaultTimeout)
	defer cancel()
	items, err := u.o.Vault.ListItems(ctx)
	if err != nil {
		d.ItemsErr = sentence(err.Error())
		return d, true
	}
	slices.SortStableFunc(items, func(a, b vault.ItemSummary) int {
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	d.Items = items
	return d, true
}

// profileLogin shows the picker.
func (u *UI) profileLogin(w http.ResponseWriter, r *http.Request) {
	if u.o.Vault == nil {
		http.NotFound(w, r)
		return
	}
	d, ok := u.loginPageData(r, r.PathValue("name"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	u.render(w, r, http.StatusOK, "profile-login", "Login for "+d.Name, "profiles", d)
}

// linkLogin links the chosen item, checked in the vault first, under the
// label given, in place of any login linked before.
func (u *UI) linkLogin(w http.ResponseWriter, r *http.Request) {
	if u.o.Vault == nil {
		http.NotFound(w, r)
		return
	}
	name := r.PathValue("name")
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	itemID, rawLabel := strings.TrimSpace(r.PostFormValue("item_id")), r.PostFormValue("label")
	fail := func(msg string) {
		d, ok := u.loginPageData(r, name)
		if !ok {
			http.NotFound(w, r)
			return
		}
		d.Selected, d.Label, d.Error = itemID, rawLabel, msg
		u.render(w, r, http.StatusUnprocessableEntity, "profile-login", "Login for "+d.Name, "profiles", d)
	}
	if _, err := u.getProfile(r.Context(), name); err != nil {
		http.NotFound(w, r)
		return
	}
	label, err := profiles.CleanLoginLabel(rawLabel)
	if err != nil {
		fail("Give it a label of 1 to 32 letters, digits, spaces, dashes, underscores or dots.")
		return
	}
	if itemID == "" {
		fail("Choose a login.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), vaultTimeout)
	defer cancel()
	if _, err := u.o.Vault.Summary(ctx, itemID); err != nil {
		fail(sentence(err.Error()))
		return
	}
	if err := u.m.Profiles().SetLogin(r.Context(), name, profiles.Login{ItemID: itemID, Label: label}); err != nil {
		if errors.Is(err, profiles.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		u.log.Error("linking a vault login", "profile", name, "err", err)
		fail("Couldn't link the login.")
		return
	}
	u.log.Info("vault login linked from the UI", "profile", name)
	msg := "Login linked to " + name
	if _, running := u.m.Live(name); running {
		msg += ". Restart the browser to use it"
	}
	done(w, r, "/profiles/"+url.PathEscape(name)+"/edit#login", msg, false)
}

// unlinkLogin removes a profile's login.
func (u *UI) unlinkLogin(w http.ResponseWriter, r *http.Request) {
	if u.o.Vault == nil {
		http.NotFound(w, r)
		return
	}
	name := r.PathValue("name")
	if _, err := u.getProfile(r.Context(), name); err != nil {
		http.NotFound(w, r)
		return
	}
	if err := u.m.Profiles().Unlink(r.Context(), name); err != nil {
		u.log.Error("unlinking a vault login", "profile", name, "err", err)
		done(w, r, "/profiles/"+url.PathEscape(name)+"/edit#login", "Couldn't unlink the login", true)
		return
	}
	u.log.Info("vault login unlinked from the UI", "profile", name)
	done(w, r, "/profiles/"+url.PathEscape(name)+"/edit#login", "Login unlinked from "+name, false)
}
