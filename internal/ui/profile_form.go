package ui

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// screens are the sizes offered; a profile with another keeps its own.
var screens = []string{"1280x800", "1440x900", "1920x1080"}

type profileForm struct {
	New     bool
	Modal   bool // rendered inside the dialog on Profiles
	Profile profiles.Profile
	Proxy   string // as shown: the password masked
	// DevToolsOrigins holds the textarea value (raw on validation error,
	// canonical otherwise) so the admin can fix typos without retyping.
	DevToolsOrigins string
	Start           bool
	Screens         []string
	Error           string
	Running         bool
	// IconURL is the profile's favicon when editing one that has it.
	IconURL string
	// Login is the profile's vault login, when editing one and a vault
	// can be set up.
	Login *loginStatus
}

func (f profileForm) Summary() string {
	proxy := "no proxy"
	if f.Profile.Proxy != "" {
		proxy = "proxy"
	}
	s := fmt.Sprintf("%s · auto-stop %s · %d × %d · %s", modeLabel(f.Profile.DefaultMode),
		strings.TrimSuffix(autoStopLabel(f.Profile.AutoStop), " idle"), f.Profile.Width, f.Profile.Height, proxy)
	if f.Profile.LocalNetwork {
		s += " · local network"
	}
	if !f.Profile.BlockAds {
		s += " · ads not blocked"
	}
	if f.Profile.DevTools {
		switch {
		case f.Profile.DevToolsAllOrigins:
			s += " · DevTools (all origins)"
		case len(f.Profile.DevToolsOriginList()) > 0:
			n := len(f.Profile.DevToolsOriginList())
			unit := "origins"
			if n == 1 {
				unit = "origin"
			}
			s += fmt.Sprintf(" · DevTools (%d trusted %s)", n, unit)
		default:
			s += " · DevTools (metadata only)"
		}
	}
	if f.Profile.AllowSoundCapture {
		s += " · sound capture"
	}
	if f.Profile.Pace == profiles.PaceInstant {
		s += " · instant input"
	}
	return s
}

// Policies are the handoff policies, least strict first.
func (profileForm) Policies() []policyChoice { return policyChoices }

// AutoStopChoices are the idle timeouts offered, in minutes; 0 is never.
func (f profileForm) AutoStopChoices() []int { return profiles.AutoStopChoices }

// Glyphs and Colors are the fallback icon's choices; "" in the form picks
// one from the name (.Profile.Glyph and .Profile.Color resolve it).
func (profileForm) Glyphs() []string { return profiles.Glyphs }
func (profileForm) Colors() []string { return profiles.Colors }

func (u *UI) newProfile(w http.ResponseWriter, r *http.Request) {
	defaults, err := u.settings.Get(r.Context())
	if err != nil {
		u.log.Error("reading settings", "err", err)
		http.Error(w, "something went wrong", http.StatusInternalServerError)
		return
	}
	f := profileForm{New: true, Profile: defaults.NewProfile(""), Start: true, Screens: screens}
	f.Proxy = maskProxy(f.Profile.Proxy)
	f.DevToolsOrigins = f.Profile.DevToolsOrigins
	if r.Header.Get("HX-Request") == "true" {
		f.Modal = true
		u.fragment(w, http.StatusOK, "profile-form", "form", f)
		return
	}
	u.render(w, r, http.StatusOK, "profile-form", "New profile", "profiles", f)
}

func (u *UI) createProfile(w http.ResponseWriter, r *http.Request) {
	defaults, err := u.settings.Get(r.Context())
	if err != nil {
		u.log.Error("reading settings", "err", err)
		http.Error(w, "something went wrong", http.StatusInternalServerError)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	p := defaults.NewProfile(strings.TrimSpace(r.PostFormValue("name")))
	f := profileForm{New: true, Modal: r.Header.Get("HX-Request") == "true", Start: r.PostFormValue("start") == "1", Screens: screens}
	f.Error = readProfileForm(r, &p, defaults.DefaultProxy)
	f.Profile, f.Proxy = p, r.PostFormValue("proxy")
	f.DevToolsOrigins = p.DevToolsOrigins
	if r.PostFormValue("devtools_origins_field") == "1" {
		f.DevToolsOrigins = r.PostFormValue("devtools_origins")
	}
	if f.Error == "" {
		if err := p.Validate(); err != nil {
			f.Error = sentence(err.Error())
		}
	}
	if f.Error == "" {
		_, err := u.m.Profiles().Create(r.Context(), p)
		switch {
		case errors.Is(err, profiles.ErrExists):
			f.Error = "There's already a profile called " + p.Name + "."
		case err != nil:
			u.log.Error("creating a profile", "err", err)
			f.Error = "Couldn't create the profile."
		}
	}
	if f.Error != "" {
		u.formError(w, r, f, "New profile")
		return
	}
	u.log.Info("profile created from the UI", "profile", p.Name)
	if !f.Start {
		done(w, r, "/profiles", p.Name+" created", false)
		return
	}
	// The live view starts the browser and opens the stream.
	done(w, r, "/profiles/"+url.PathEscape(p.Name)+"?start=1", "", false)
}

func (u *UI) editProfile(w http.ResponseWriter, r *http.Request) {
	p, err := u.getProfile(r.Context(), r.PathValue("name"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	_, running := u.m.Live(p.Name)
	f := profileForm{Profile: p, Proxy: maskProxy(p.Proxy), DevToolsOrigins: p.DevToolsOrigins, Screens: withScreen(p), Running: running, IconURL: u.IconURL(p.Name),
		Login: u.loginStatus(r.Context(), p.Name, true)}
	u.render(w, r, http.StatusOK, "profile-form", "Edit "+p.Name, "profiles", f)
}

func (u *UI) saveProfile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	p, err := u.getProfile(r.Context(), name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	_, running := u.m.Live(p.Name)
	f := profileForm{Screens: withScreen(p), Running: running, IconURL: u.IconURL(p.Name), Login: u.loginStatus(r.Context(), p.Name, false)}
	oldDevTools := p.DevTools
	oldDevToolsOrigins := p.DevToolsOrigins
	oldDevToolsAllOrigins := p.DevToolsAllOrigins
	oldSite := p.Site
	f.Error = readProfileForm(r, &p, p.Proxy)
	originsSubmitted := r.PostFormValue("devtools_origins_field") == "1"
	rawOrigins := oldDevToolsOrigins
	if originsSubmitted {
		rawOrigins = r.PostFormValue("devtools_origins")
	}
	originsChanged := false
	if originsSubmitted {
		_, canon, parseErr := profiles.ParseDevToolsOriginsText(rawOrigins)
		originsChanged = parseErr != nil || canon != oldDevToolsOrigins
	}
	devToolsChanged := oldDevTools != p.DevTools || originsChanged || oldDevToolsAllOrigins != p.DevToolsAllOrigins
	var release func()
	if devToolsChanged {
		var holdErr error
		release, holdErr = u.m.Hold(p.Name)
		if holdErr != nil {
			p.DevTools = oldDevTools
			p.DevToolsOrigins = oldDevToolsOrigins
			p.DevToolsAllOrigins = oldDevToolsAllOrigins
			rawOrigins = oldDevToolsOrigins
			if errors.Is(holdErr, sessions.ErrProfileBusy) {
				running = true
				f.Running = true
				f.Error = "Stop the browser before changing DevTools settings."
			} else {
				f.Error = sentence(holdErr.Error())
			}
		} else {
			defer release()
			cur, getErr := u.getProfile(r.Context(), name)
			if getErr != nil {
				http.NotFound(w, r)
				return
			}
			oldSite = cur.Site
			p = cur
			f.Error = readProfileForm(r, &p, p.Proxy)
		}
	}
	p.TimeZone = strings.TrimSpace(r.PostFormValue("time_zone"))
	p.Locale = strings.TrimSpace(r.PostFormValue("locale"))
	f.Profile, f.Proxy, f.DevToolsOrigins = p, r.PostFormValue("proxy"), rawOrigins
	if f.Error == "" {
		if err := p.Validate(); err != nil {
			f.Error = sentence(err.Error())
		}
	}
	if f.Error == "" {
		save := u.m.Profiles().UpdateKeepingDevTools
		if release != nil {
			save = u.m.Profiles().Update
		}
		if _, err := save(r.Context(), p); err != nil {
			u.log.Error("saving a profile", "profile", p.Name, "err", err)
			f.Error = "Couldn't save the profile."
		}
	}
	if release != nil {
		release()
	}
	if f.Error != "" {
		u.formError(w, r, f, "Edit "+p.Name)
		return
	}
	u.log.Info("profile settings changed from the UI", "profile", p.Name, "record_sessions", p.Record, "allow_sound_capture", p.AllowSoundCapture)
	// Recording and sound capture follow the settings at once, a running browser included.
	if err := u.m.RefreshRecording(r.Context(), p.Name); err != nil {
		u.log.Warn("applying the Record sessions setting", "profile", p.Name, "err", err)
	}
	if err := u.m.RefreshCapture(r.Context(), p.Name); err != nil {
		u.log.Warn("applying the Agents may capture sound setting", "profile", p.Name, "err", err)
	}
	// Asked again now that the site is saved: a browser stopping meanwhile
	// reads its icon for the site saved.
	if _, live := u.m.Live(p.Name); p.Site != oldSite && !live {
		// The icon follows the new site now, not at the next stop. A
		// browser starting meanwhile refreshes it when it stops.
		if err := u.m.RefreshIcon(p.Name); err != nil {
			u.log.Debug("refreshing the profile's icon", "profile", p.Name, "err", err)
		}
	}
	msg := p.Name + " saved"
	if running {
		msg += ". Changes apply the next time it starts"
	}
	done(w, r, "/profiles", msg, false)
}

func (u *UI) formError(w http.ResponseWriter, r *http.Request, f profileForm, title string) {
	if f.Modal {
		u.fragment(w, http.StatusUnprocessableEntity, "profile-form", "form", f)
		return
	}
	u.render(w, r, http.StatusUnprocessableEntity, "profile-form", title, "profiles", f)
}

// readProfileForm reads the settings both forms share into p. keepProxy is
// the proxy to keep when the field still shows it masked.
func readProfileForm(r *http.Request, p *profiles.Profile, keepProxy string) string {
	if v := r.PostFormValue("policy"); v != "" {
		p.HandoffPolicy = profiles.HandoffPolicy(v)
	}
	if v := r.PostFormValue("mode"); v != "" {
		p.DefaultMode = profiles.Mode(v)
	}
	if v := r.PostFormValue("pace"); v != "" {
		p.Pace = profiles.Pace(v)
	}
	if v := r.PostFormValue("auto_stop"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return "Choose an auto-stop time."
		}
		p.AutoStop = time.Duration(n) * time.Minute
	}
	if v := r.PostFormValue("screen"); v != "" {
		wd, ht, ok := strings.Cut(v, "x")
		width, err1 := strconv.Atoi(wd)
		height, err2 := strconv.Atoi(ht)
		if !ok || err1 != nil || err2 != nil {
			return "Choose a screen size."
		}
		p.Width, p.Height = width, height
	}
	proxy := strings.TrimSpace(r.PostFormValue("proxy"))
	if proxy != "" && proxy == maskProxy(keepProxy) {
		proxy = keepProxy
	}
	p.Proxy = proxy
	p.LocalNetwork = r.PostFormValue("local_network") == "1"
	// A form without the checkbox leaves it as it is.
	if r.PostFormValue("block_ads_field") == "1" {
		p.BlockAds = r.PostFormValue("block_ads") == "1"
	}
	if r.PostFormValue("record_field") == "1" {
		p.Record = r.PostFormValue("record") == "1"
	}
	if r.PostFormValue("devtools_field") == "1" {
		p.DevTools = r.PostFormValue("devtools") == "1"
	}
	if r.PostFormValue("devtools_origins_field") == "1" {
		p.DevToolsOrigins = r.PostFormValue("devtools_origins")
	}
	if r.PostFormValue("devtools_all_origins_field") == "1" {
		p.DevToolsAllOrigins = r.PostFormValue("devtools_all_origins") == "1"
	}
	if r.PostFormValue("allow_sound_capture_field") == "1" {
		p.AllowSoundCapture = r.PostFormValue("allow_sound_capture") == "1"
	}
	// A form without the icon fields leaves them as they are.
	if _, ok := r.PostForm["site"]; ok {
		p.Site = profiles.NormalizeSite(r.PostFormValue("site"))
	}
	if _, ok := r.PostForm["icon_glyph"]; ok {
		p.IconGlyph = r.PostFormValue("icon_glyph")
	}
	if _, ok := r.PostForm["icon_color"]; ok {
		p.IconColor = r.PostFormValue("icon_color")
	}
	return ""
}

// maskProxy shows a proxy URL with its password hidden; a template is
// shown as one, its {sticky} never filled in. Submitting it unchanged
// keeps the stored URL.
func maskProxy(raw string) string {
	if raw == "" {
		return ""
	}
	out, err := profiles.FormatProxy(raw, func(u *url.URL) string {
		if u.Host == "" {
			return ""
		}
		userinfo := ""
		if u.User != nil {
			// The user name is shown encoded as a URL holds it, so an edit
			// of another part keeps it as it was: a literal brace (the
			// placeholder is stood in by plain letters, see FormatProxy)
			// stays literal, and an encoded colon or @ stays in the user
			// name.
			userinfo = url.User(u.User.Username()).String()
			if _, ok := u.User.Password(); ok {
				userinfo += ":••••"
			}
			userinfo += "@"
		}
		return u.Scheme + "://" + userinfo + u.Host
	})
	if err != nil || out == "" {
		return "(hidden)"
	}
	return out
}

// withScreen offers the profile's own screen size too, if it isn't one of ours.
func withScreen(p profiles.Profile) []string {
	own := p.Screen()
	for _, s := range screens {
		if s == own {
			return screens
		}
	}
	return append([]string{own}, screens...)
}

// sentence makes a validation error read as a sentence.
func sentence(s string) string {
	if s == "" {
		return s
	}
	s = strings.ToUpper(s[:1]) + s[1:]
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}
