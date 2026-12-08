package ui

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"time"

	"github.com/Oni-giri/browser-pier/internal/archive"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/seedimport"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// Cookie export: a stopped profile's cookies and localStorage, downloaded
// as Playwright storageState JSON encrypted with age. For the signed-in
// admin only: no agent API route or MCP tool reads cookies out of a
// profile, since that is every login it holds.

// cookieExportTTL is how long a read export stays in memory for the admin
// session that read it.
const cookieExportTTL = 10 * time.Minute

// cookieExportDraft is the one read export an admin session holds.
type cookieExportDraft struct {
	profile string
	exp     *seedimport.Export
	made    time.Time
}

type cookieExportForm struct {
	Name  string
	Modal bool
	Back  string
	// Domains are all unticked: nothing is chosen for the admin.
	Domains []seedimport.DomainSummary
	// StorageLeftOut says why localStorage was left out, if it was.
	StorageLeftOut string
	// NoSessionCookies: none came back after the browser stopped.
	NoSessionCookies bool
}

func (u *UI) keepCookieExport(r *http.Request, profile string, exp *seedimport.Export) bool {
	id := u.sessionID(r)
	if id == "" {
		return false
	}
	u.cookieExportMu.Lock()
	defer u.cookieExportMu.Unlock()
	now := u.now()
	for k, v := range u.cookieExports {
		if now.Sub(v.made) >= cookieExportTTL {
			delete(u.cookieExports, k)
		}
	}
	u.cookieExports[id] = cookieExportDraft{profile: profile, exp: exp, made: now}
	return true
}

// getCookieExport returns the admin session's read export of profile,
// if it hasn't expired.
func (u *UI) getCookieExport(r *http.Request, profile string) (*seedimport.Export, bool) {
	id := u.sessionID(r)
	if id == "" {
		return nil, false
	}
	u.cookieExportMu.Lock()
	defer u.cookieExportMu.Unlock()
	d, ok := u.cookieExports[id]
	if !ok {
		return nil, false
	}
	if u.now().Sub(d.made) >= cookieExportTTL {
		delete(u.cookieExports, id)
		return nil, false
	}
	if d.profile != profile {
		return nil, false
	}
	return d.exp, true
}

func (u *UI) dropCookieExport(r *http.Request) {
	id := u.sessionID(r)
	if id == "" {
		return
	}
	u.cookieExportMu.Lock()
	defer u.cookieExportMu.Unlock()
	delete(u.cookieExports, id)
}

// openCookieExport reads a stopped profile's cookies and localStorage,
// holding it meanwhile, and shows the domains to choose from. The read
// runs through an offline browser with no network (sessions.RunExport):
// cookies over CDP while it runs, localStorage from a private copy of its
// LevelDB once it has closed gracefully.
func (u *UI) openCookieExport(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	back := backTo(r, "/profiles")
	if _, err := u.getProfile(r.Context(), name); err != nil {
		http.NotFound(w, r)
		return
	}
	if u.sessionID(r) == "" {
		done(w, r, back, "Sign in again to export cookies.", true)
		return
	}
	// A new read replaces the one before, whatever its profile.
	u.dropCookieExport(r)

	var (
		cookies    []seedimport.ExportCookie
		storage    []seedimport.OriginStorage
		storageErr error
	)
	err := u.m.RunExport(r.Context(), name, func(ctx context.Context, sock string) error {
		var err error
		cookies, err = u.readCookies(ctx, sock)
		return err
	}, func(ctx context.Context, dir string) error {
		storage, storageErr = seedimport.ReadLocalStorage(ctx, filepath.Join(dir, "chrome"), dir)
		return nil
	})
	if err != nil {
		var noRoom *sessions.NoRoomError
		switch {
		case errors.Is(err, profiles.ErrNotFound):
			http.NotFound(w, r)
		case errors.Is(err, sessions.ErrProfileBusy):
			done(w, r, back, "Stop "+name+"'s browser before exporting its cookies.", true)
		case errors.Is(err, sessions.ErrProfileHeld):
			done(w, r, back, name+" is busy right now. Try again in a moment.", true)
		case errors.As(err, &noRoom):
			done(w, r, back, sentence(noRoom.Error()), true)
		default:
			u.log.Error("reading cookies to export", "profile", name, "err", err)
			done(w, r, back, "Couldn't read "+name+"'s cookies: "+err.Error()+".", true)
		}
		return
	}
	if storageErr != nil {
		u.log.Warn("cookie export leaves localStorage out", "profile", name, "reason", storageErr)
	}
	exp := seedimport.NewExport(cookies, storage, storageErr)
	if !u.keepCookieExport(r, name, exp) {
		done(w, r, back, "Sign in again to export cookies.", true)
		return
	}
	u.log.Info("cookies read for export", "profile", name, "domains", len(exp.Domains), "cookies", len(cookies), "session_cookies", exp.SessionCookies, "localStorage_origins", len(storage))
	f := cookieExportForm{
		Name:             name,
		Modal:            r.Header.Get("HX-Request") == "true",
		Back:             back,
		Domains:          exp.Domains,
		NoSessionCookies: len(cookies) > 0 && exp.SessionCookies == 0,
	}
	if storageErr != nil {
		f.StorageLeftOut = storageErr.Error()
	}
	if f.Modal {
		u.fragment(w, http.StatusOK, "export-cookies", "form", f)
		return
	}
	u.render(w, r, http.StatusOK, "export-cookies", "Export cookies", "profiles", f)
}

// downloadCookieExport streams the ticked domains of the admin session's
// read export as age-encrypted Playwright storageState JSON. Nothing is
// written to disk, and there is no unencrypted download.
func (u *UI) downloadCookieExport(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	if err := r.ParseForm(); err != nil {
		done(w, r, "/profiles", "Couldn't read the form.", true)
		return
	}
	back := backTo(r, "/profiles")
	exp, ok := u.getCookieExport(r, name)
	if !ok {
		done(w, r, back, "That export expired (exports are kept for 10 minutes). Choose Export cookies (JSON) again.", true)
		return
	}
	pass := r.PostFormValue("passphrase")
	switch {
	case pass != r.PostFormValue("confirm"):
		done(w, r, back, "The passphrases don't match.", true)
		return
	case len(pass) < archive.MinPassphrase:
		done(w, r, back, "Use a passphrase of at least 10 characters.", true)
		return
	case len(pass) > archive.MaxPassphrase:
		done(w, r, back, "Use a passphrase of at most 1024 characters.", true)
		return
	}
	var selected []string
	for _, d := range r.PostForm["domain"] {
		if exp.Has(d) && !slices.Contains(selected, d) {
			selected = append(selected, d)
		}
	}
	if len(selected) == 0 {
		done(w, r, back, "Select at least one domain to export.", true)
		return
	}
	cookies, keys := exp.Counts(selected)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+"-cookies-"+time.Now().Format("2006-01-02")+`.json.age"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	u.log.Info("exporting cookies", "profile", name, "domains", len(selected), "cookies", cookies, "localStorage_keys", keys)
	if err := exp.Encrypt(deadlineWriter{w, http.NewResponseController(w)}, selected, pass); err != nil {
		u.log.Error("exporting cookies", "profile", name, "err", err)
		// The download has begun: cut it, so it can't pass for a whole one.
		panic(http.ErrAbortHandler)
	}
	// Downloaded: the values leave memory rather than wait out the 10 minutes.
	u.dropCookieExport(r)
}
