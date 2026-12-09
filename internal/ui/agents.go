package ui

import (
	"cmp"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/profiles"
)

type agentsData struct {
	Tokens   []auth.Token
	Profiles []string
	PINSet   bool
	Base     string
	// The new-token dialog, when it has something to say.
	Form tokenForm
}

type tokenForm struct {
	Name     string
	All      bool
	Profiles []string
	Chosen   map[string]bool
	// VaultFills: the token may request logins from the vault.
	VaultFills bool
	Error      string
	// Secret is the new token, shown once.
	Secret string
}

func (u *UI) agentsData(r *http.Request) (agentsData, error) {
	d := agentsData{Base: u.baseURL(r)}
	toks, err := u.web.Tokens().List(r.Context())
	if err != nil {
		return d, err
	}
	slices.SortFunc(toks, func(a, b auth.Token) int { return cmp.Compare(a.Name, b.Name) })
	d.Tokens = toks
	all, err := u.m.Profiles().List(r.Context())
	if err != nil {
		return d, err
	}
	for _, p := range all {
		if p.ImportState == profiles.ImportNew {
			continue
		}
		d.Profiles = append(d.Profiles, p.Name)
	}
	changed, err := u.web.Admin().PINChangedAt(r.Context())
	d.PINSet = err == nil && !changed.IsZero()
	d.Form = tokenForm{All: true, Profiles: d.Profiles}
	return d, nil
}

// AgentMessage is what to paste into an agent's chat: it points the agent
// to the setup guide, which works for any client. The token stays in
// PIER_TOKEN, out of the chat.
func (d agentsData) AgentMessage() string {
	return "Connect yourself to my BrowserPier: read " + d.Base + "/mcp/setup (with curl if you can) and follow it. My agent token is in the PIER_TOKEN environment variable."
}

func (u *UI) agentsPage(w http.ResponseWriter, r *http.Request) {
	d, err := u.agentsData(r)
	if err != nil {
		u.log.Error("listing tokens", "err", err)
		http.Error(w, "something went wrong", http.StatusInternalServerError)
		return
	}
	u.render(w, r, http.StatusOK, "agents", "Agents", "agents", d)
}

// createToken makes an agent token and shows it once, in the dialog.
func (u *UI) createToken(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	d, err := u.agentsData(r)
	if err != nil {
		u.log.Error("listing tokens", "err", err)
		http.Error(w, "something went wrong", http.StatusInternalServerError)
		return
	}
	f := tokenForm{Name: strings.TrimSpace(r.PostFormValue("name")), All: r.PostFormValue("scope") != "some",
		Profiles: d.Profiles, Chosen: map[string]bool{}, VaultFills: r.PostFormValue("vault_fills") == "on"}
	var chosen []string
	for _, p := range r.PostForm["profile"] {
		if slices.Contains(d.Profiles, p) && !f.Chosen[p] {
			f.Chosen[p] = true
			chosen = append(chosen, p)
		}
	}
	switch {
	case f.Name == "":
		f.Error = "Give the token a name, such as the agent's."
	case len(f.Name) > 64:
		f.Error = "Keep the name under 64 characters."
	case !f.All && len(chosen) == 0:
		f.Error = "Choose at least one profile, or allow all of them."
	}
	if f.Error == "" {
		if f.All {
			chosen = nil
		}
		_, secret, err := u.web.Tokens().CreateToken(r.Context(), auth.NewToken{Name: f.Name, All: f.All, Profiles: chosen, VaultFills: f.VaultFills})
		if err != nil {
			u.log.Error("creating a token", "err", err)
			f.Error = "Couldn't create the token."
		} else {
			u.log.Info("agent token created from the UI", "name", f.Name, "all_profiles", f.All, "vault_fills", f.VaultFills)
			f.Secret = secret
		}
	}
	status := http.StatusOK
	if f.Error != "" {
		status = http.StatusUnprocessableEntity
	}
	u.fragment(w, status, "agents", "token-dialog", f)
}

func (u *UI) revokeToken(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	tok, err := u.web.Tokens().Get(r.Context(), id)
	if err != nil {
		done(w, r, "/agents", "That token is already gone", false)
		return
	}
	if err := u.web.Tokens().Revoke(r.Context(), id); err != nil {
		u.log.Error("revoking a token", "err", err)
		done(w, r, "/agents", "Couldn't revoke "+tok.Name, true)
		return
	}
	// Its open CDP connections close, and its page calls and input
	// actions under way break off, at once; so do its credential
	// approvals no one has answered.
	u.m.DisconnectToken(id)
	u.cancelCredentials(r, id)
	u.log.Info("agent token revoked from the UI", "name", tok.Name)
	done(w, r, "/agents", tok.Name+" revoked", false)
}

// editToken changes what a token may do: for now, whether it may request
// logins from the vault. Turning that off cancels its credential
// approvals no one has answered.
func (u *UI) editToken(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	id := r.PathValue("id")
	tok, err := u.web.Tokens().Get(r.Context(), id)
	if err != nil {
		done(w, r, "/agents", "That token is gone", true)
		return
	}
	on := r.PostFormValue("vault_fills") == "on"
	if err := u.web.Tokens().SetVaultFills(r.Context(), id, on); err != nil {
		u.log.Error("changing a token", "err", err)
		done(w, r, "/agents", "Couldn't change "+tok.Name, true)
		return
	}
	if !on {
		u.cancelCredentials(r, id)
	}
	u.log.Info("agent token changed from the UI", "name", tok.Name, "vault_fills", on)
	msg := tok.Name + " may no longer request logins"
	if on {
		msg = tok.Name + " may request logins from the vault"
	}
	done(w, r, "/agents", msg, false)
}

// cancelCredentials cancels the token's unanswered credential approvals.
func (u *UI) cancelCredentials(r *http.Request, tokenID string) {
	if u.handoffs == nil {
		return
	}
	if err := u.handoffs.CancelCredentials(r.Context(), tokenID); err != nil {
		u.log.Warn("cancelling a token's credential approvals", "err", err)
	}
}

// lastUsed says when a token was last used.
func lastUsed(t time.Time) string {
	if t.IsZero() {
		return "Never"
	}
	s := ago(t)
	return strings.ToUpper(s[:1]) + s[1:]
}
