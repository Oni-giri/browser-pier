package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/seedimport"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// cookieImportTTL is how long a parsed cookie upload stays in memory for one
// admin session before being dropped (#127).
const cookieImportTTL = 10 * time.Minute

// cookieImportWarning is shown verbatim on the Review step before anything
// is written into a profile (#127).
const cookieImportWarning = "Only import a file you exported yourself. A file from someone else signs this profile into their account. Cookies moved from another device and network can trigger a new sign-in, a security alert or a locked account, and sessions bound to the device they were made on won't work here. This profile's location and language follow its proxy or your server, not your computer."

type cookieImportDraft struct {
	parsed *seedimport.Parsed
	made   time.Time
}

type cookieImportForm struct {
	// Stage is "upload" or "review".
	Stage        string
	Modal        bool
	Error        string
	Warning      string
	FormatLabel  string
	Domains      []seedimport.DomainSummary
	Dropped      []seedimport.DroppedCount
	TotalDropped int
	// Selected remembers checked domains on validation errors; empty by default
	// so every domain starts unticked (#127).
	Selected map[string]bool
	// Target is "new" (default, recommended) or "existing".
	Target       string
	NewName      string
	ExistingName string
	Stopped      []string
}

func (u *UI) keepCookieImport(r *http.Request, p *seedimport.Parsed) bool {
	id := u.sessionID(r)
	if id == "" {
		return false
	}
	u.cookieImportMu.Lock()
	defer u.cookieImportMu.Unlock()
	now := u.now()
	for k, v := range u.cookieImports {
		if now.Sub(v.made) >= cookieImportTTL {
			delete(u.cookieImports, k)
		}
	}
	u.cookieImports[id] = cookieImportDraft{parsed: p, made: now}
	return true
}

func (u *UI) getCookieImport(r *http.Request) (cookieImportDraft, bool) {
	id := u.sessionID(r)
	if id == "" {
		return cookieImportDraft{}, false
	}
	u.cookieImportMu.Lock()
	defer u.cookieImportMu.Unlock()
	d, ok := u.cookieImports[id]
	if !ok {
		return cookieImportDraft{}, false
	}
	if u.now().Sub(d.made) >= cookieImportTTL {
		delete(u.cookieImports, id)
		return cookieImportDraft{}, false
	}
	return d, true
}

func (u *UI) dropCookieImport(r *http.Request) {
	id := u.sessionID(r)
	if id == "" {
		return
	}
	u.cookieImportMu.Lock()
	defer u.cookieImportMu.Unlock()
	delete(u.cookieImports, id)
}

func (u *UI) stoppedProfiles(ctx context.Context) []string {
	all, err := u.m.Profiles().List(ctx)
	if err != nil {
		return nil
	}
	var out []string
	for _, p := range all {
		if p.ImportState == profiles.ImportNew {
			continue
		}
		if _, live := u.m.Live(p.Name); live {
			continue
		}
		if u.m.IsImporting(p.Name) {
			continue
		}
		out = append(out, p.Name)
	}
	slices.Sort(out)
	return out
}

func (u *UI) renderCookieImport(w http.ResponseWriter, r *http.Request, status int, f cookieImportForm) {
	f.Warning = cookieImportWarning
	if f.Modal {
		u.fragment(w, status, "import-cookies", "form", f)
		return
	}
	u.render(w, r, status, "import-cookies", "Import cookies", "profiles", f)
}

func (u *UI) importCookiesPage(w http.ResponseWriter, r *http.Request) {
	f := cookieImportForm{
		Stage: "upload",
		Modal: r.Header.Get("HX-Request") == "true",
	}
	u.renderCookieImport(w, r, http.StatusOK, f)
}

// uploadCookies streams a cookie/localStorage export file in memory using
// MultipartReader (never ParseMultipartForm, never written to disk) and
// renders the domain review checklist.
func (u *UI) uploadCookies(w http.ResponseWriter, r *http.Request) {
	modal := r.Header.Get("HX-Request") == "true"
	r.Body = http.MaxBytesReader(w, r.Body, seedimport.MaxUploadBytes+64<<10)
	mr, err := r.MultipartReader()
	if err != nil {
		u.renderCookieImport(w, r, http.StatusUnprocessableEntity, cookieImportForm{
			Stage: "upload", Modal: modal, Error: "Choose a file to import.",
		})
		return
	}
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			u.renderCookieImport(w, r, http.StatusUnprocessableEntity, cookieImportForm{
				Stage: "upload", Modal: modal, Error: "Choose a file to import.",
			})
			return
		}
		if err != nil {
			msg := "The upload was cut short."
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				msg = "File is over 5 MiB."
			}
			u.renderCookieImport(w, r, http.StatusUnprocessableEntity, cookieImportForm{
				Stage: "upload", Modal: modal, Error: msg,
			})
			return
		}
		if part.FormName() != "file" {
			_ = part.Close()
			continue
		}
		parsed, perr := seedimport.Parse(part, u.now())
		_ = part.Close()
		if perr != nil {
			u.renderCookieImport(w, r, http.StatusUnprocessableEntity, cookieImportForm{
				Stage: "upload", Modal: modal, Error: sentence(perr.Error()),
			})
			return
		}
		if len(parsed.Domains) == 0 {
			u.renderCookieImport(w, r, http.StatusUnprocessableEntity, cookieImportForm{
				Stage:        "upload",
				Modal:        modal,
				Dropped:      parsed.Dropped,
				TotalDropped: parsed.TotalDropped,
				Error:        "No persistent cookies or localStorage were found to import.",
			})
			return
		}
		if !u.keepCookieImport(r, parsed) {
			u.renderCookieImport(w, r, http.StatusForbidden, cookieImportForm{
				Stage: "upload", Modal: modal, Error: "Sign in again to import cookies.",
			})
			return
		}
		u.log.Info("cookie import file parsed",
			"format", string(parsed.Format),
			"domains", len(parsed.Domains),
			"cookies", parsed.TotalCookies,
			"dropped", parsed.TotalDropped,
		)
		u.renderCookieImport(w, r, http.StatusOK, cookieImportForm{
			Stage:        "review",
			Modal:        modal,
			FormatLabel:  parsed.Format.Label(),
			Domains:      parsed.Domains,
			Dropped:      parsed.Dropped,
			TotalDropped: parsed.TotalDropped,
			Selected:     map[string]bool{}, // all domains unticked by default
			Target:       "new",
			Stopped:      u.stoppedProfiles(r.Context()),
		})
		return
	}
}

func (u *UI) confirmImportCookies(w http.ResponseWriter, r *http.Request) {
	modal := r.Header.Get("HX-Request") == "true"
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		u.renderCookieImport(w, r, http.StatusBadRequest, cookieImportForm{
			Stage: "upload", Modal: modal, Error: "Couldn't read the form.",
		})
		return
	}
	draft, ok := u.getCookieImport(r)
	if !ok {
		u.renderCookieImport(w, r, http.StatusUnprocessableEntity, cookieImportForm{
			Stage: "upload", Modal: modal, Error: "That upload expired (uploads are kept for 10 minutes). Upload the file again.",
		})
		return
	}
	parsed := draft.parsed

	target := r.PostFormValue("target")
	if target != "existing" {
		target = "new"
	}
	newName := strings.TrimSpace(r.PostFormValue("new_name"))
	existingName := strings.TrimSpace(r.PostFormValue("existing_name"))

	knownDomains := map[string]bool{}
	for _, d := range parsed.Domains {
		knownDomains[d.Domain] = true
	}
	selected := map[string]bool{}
	var selectedList []string
	for _, d := range r.PostForm["domain"] {
		if knownDomains[d] && !selected[d] {
			selected[d] = true
			selectedList = append(selectedList, d)
		}
	}
	slices.Sort(selectedList)

	reviewErr := func(status int, msg string) {
		if modal {
			status = http.StatusUnprocessableEntity
		}
		u.renderCookieImport(w, r, status, cookieImportForm{
			Stage:        "review",
			Modal:        modal,
			Error:        msg,
			FormatLabel:  parsed.Format.Label(),
			Domains:      parsed.Domains,
			Dropped:      parsed.Dropped,
			TotalDropped: parsed.TotalDropped,
			Selected:     selected,
			Target:       target,
			NewName:      newName,
			ExistingName: existingName,
			Stopped:      u.stoppedProfiles(r.Context()),
		})
	}

	if len(selectedList) == 0 {
		reviewErr(http.StatusUnprocessableEntity, "Select at least one domain to import.")
		return
	}

	var cookies []seedimport.Cookie
	var storage []seedimport.OriginStorage
	for _, dom := range selectedList {
		cookies = append(cookies, parsed.CookiesByDomain[dom]...)
		storage = append(storage, parsed.StorageByDomain[dom]...)
	}

	// Quick pre-check before starting the import container; RunImport also
	// checks against existing cookies inside Chromium before writing anything.
	if err := seedimport.CheckCaps(nil, cookies); err != nil {
		reviewErr(http.StatusUnprocessableEntity, sentence(err.Error()))
		return
	}

	var targetName string
	var newProf *profiles.Profile
	if target == "new" {
		var p profiles.Profile
		if u.settings != nil {
			defaults, err := u.settings.Get(r.Context())
			if err != nil {
				u.log.Error("reading settings for cookie import", "err", err)
				reviewErr(http.StatusInternalServerError, "Couldn't read default profile settings.")
				return
			}
			p = defaults.NewProfile(newName)
		} else {
			p = profiles.New(newName)
		}
		if err := p.Validate(); err != nil {
			reviewErr(http.StatusUnprocessableEntity, sentence(err.Error()))
			return
		}
		targetName = p.Name
		newProf = &p
	} else {
		if existingName == "" {
			reviewErr(http.StatusUnprocessableEntity, "Choose a stopped profile to merge into.")
			return
		}
		if _, err := u.m.Profiles().Get(r.Context(), existingName); err != nil {
			reviewErr(http.StatusUnprocessableEntity, "Profile "+existingName+" was not found.")
			return
		}
		targetName = existingName
	}

	var applyRes seedimport.ApplyResult
	err := u.m.RunImport(r.Context(), targetName, newProf, func(ictx context.Context, sock string) error {
		var aerr error
		applyRes, aerr = u.applyCookies(ictx, sock, cookies, storage, u.log)
		return aerr
	})
	if err != nil {
		var noRoom *sessions.NoRoomError
		switch {
		case errors.Is(err, profiles.ErrExists):
			reviewErr(http.StatusUnprocessableEntity, "There's already a profile called "+targetName+". Choose another name.")
		case errors.Is(err, sessions.ErrProfileBusy):
			reviewErr(http.StatusUnprocessableEntity, "Stop "+targetName+"'s browser before importing cookies into it.")
		case errors.Is(err, sessions.ErrProfileHeld):
			reviewErr(http.StatusConflict, targetName+" is busy right now. Try again in a moment.")
		case errors.As(err, &noRoom):
			reviewErr(http.StatusServiceUnavailable, sentence(noRoom.Error()))
		default:
			u.log.Error("cookie import failed", "profile", targetName, "step", applyRes.FailedStep, "domain", applyRes.FailedDomain, "err", err)
			if newProf != nil {
				reviewErr(http.StatusUnprocessableEntity, fmt.Sprintf("Import failed: %s. The new profile was removed.", err.Error()))
			} else if len(applyRes.ImportedDomains) > 0 {
				reviewErr(http.StatusUnprocessableEntity, fmt.Sprintf("Import was partial: imported %s, then failed (%s).", strings.Join(applyRes.ImportedDomains, ", "), err.Error()))
			} else {
				reviewErr(http.StatusUnprocessableEntity, fmt.Sprintf("Import failed: %s.", err.Error()))
			}
		}
		return
	}

	u.dropCookieImport(r)
	u.forget()
	u.log.Info("cookies imported into profile",
		"profile", targetName,
		"domains", len(selectedList),
		"cookies", applyRes.CookiesWritten,
		"localStorage_keys", applyRes.StorageKeysWritten,
	)
	msg := formatImportFlash(targetName, applyRes.CookiesWritten, applyRes.StorageKeysWritten, len(selectedList))
	done(w, r, "/profiles/"+url.PathEscape(targetName), msg, false)
}

func formatImportFlash(profile string, cookies, storageKeys, domains int) string {
	domWord := "domain"
	if domains != 1 {
		domWord = "domains"
	}
	ckWord := "cookie"
	if cookies != 1 {
		ckWord = "cookies"
	}
	if storageKeys > 0 {
		keyWord := "key"
		if storageKeys != 1 {
			keyWord = "keys"
		}
		return fmt.Sprintf("Imported %d %s and %d localStorage %s across %d %s into %s", cookies, ckWord, storageKeys, keyWord, domains, domWord, profile)
	}
	return fmt.Sprintf("Imported %d %s across %d %s into %s", cookies, ckWord, domains, domWord, profile)
}

// dismissImport clears a profile's "import interrupted" notice (#127).
func (u *UI) dismissImport(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	p, err := u.m.Profiles().Get(r.Context(), name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if p.ImportState == profiles.ImportInterrupted {
		if err := u.m.Profiles().SetImportState(r.Context(), p.Name, profiles.ImportNone); err != nil {
			u.log.Error("clearing import interrupted state", "profile", p.Name, "err", err)
			done(w, r, "/profiles/"+url.PathEscape(p.Name), "Couldn't dismiss the notice.", true)
			return
		}
	}
	done(w, r, "/profiles/"+url.PathEscape(p.Name), "", false)
}
