package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/fence"
	"github.com/Oni-giri/browser-pier/internal/handoff"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// SetVault lets the API say which fields a profile's login has, for the
// tokens that may request logins (GET /api/profiles).
func (a *API) SetVault(v handoff.Vault) { a.vault = v }

// loginJSON is what an agent knows of its profile's login: the label the
// admin gave it and which fields it has. Never a value, an address, the
// vault item's ID or name.
type loginJSON struct {
	Label    string `json:"label"`
	Username bool   `json:"username"`
	Password bool   `json:"password"`
	TOTP     bool   `json:"totp"`
}

// loginsWait bounds the vault's answers to one profile listing: a vault
// that doesn't answer leaves the fields false, and the list comes.
const loginsWait = 3 * time.Second

// logins is the profile's linked logins as loginJSON, [] for none. A
// vault that can't say leaves a login's fields false: its error is the
// admin's, never the agent's.
func (a *API) logins(ctx context.Context, profile string) *[]loginJSON {
	out := []loginJSON{}
	links, err := a.m.Profiles().Logins(ctx, profile)
	if err != nil {
		return &out
	}
	for _, l := range links {
		j := loginJSON{Label: l.Label}
		if a.vault != nil && ctx.Err() == nil {
			if item, err := a.vault.Summary(ctx, l.ItemID); err == nil {
				j.Username, j.Password, j.TOTP = item.HasUsername, item.HasPassword, item.HasTOTP
			}
		}
		out = append(out, j)
	}
	return &out
}

type credentialRequestJSON struct {
	Field   string `json:"field"`
	Require string `json:"require"`
}

// standingFillJSON answers a request a standing approval filled at once:
// filled or fill_failed, with why it failed (BrowserPier's words, which
// may name an origin, never quote the page or hold a value).
type standingFillJSON struct {
	Status   string `json:"status"`
	Standing bool   `json:"standing"`
	Field    string `json:"field"`
	Origin   string `json:"origin"`
	Note     string `json:"note,omitempty"`
	Message  string `json:"message"`
}

// fillCredential asks for a field of the session's profile's login to be
// filled into the field that has the focus: the token's scope first (404),
// then its vault fills switch (403, counting against nothing), then the
// checks of the page, which fill it at once under a standing approval
// (200), open a credential approval for a person (202) or say why not.
func (a *API) fillCredential(w http.ResponseWriter, r *http.Request) {
	s, ok := a.session(w, r)
	if !ok {
		return
	}
	tok, _ := auth.TokenFromContext(r.Context())
	if !tok.VaultFills {
		writeError(w, http.StatusForbidden, "this agent may not request logins; the admin can allow it in Agents")
		return
	}
	var in credentialRequestJSON
	if !readJSON(w, r, &in) {
		return
	}
	pin, err := a.web.Admin().PINChangedAt(r.Context())
	if err != nil {
		a.internal(w, "reading the handoff PIN", err)
		return
	}
	ans, err := a.handoffs.RequestCredential(r.Context(), handoff.CredentialRequest{SessionID: s.ID, TokenID: tok.ID, Agent: tok.Name,
		Field: fence.CredentialKind(in.Field), Require: profiles.HandoffPolicy(in.Require), PINSet: !pin.IsZero()})
	var fe *handoff.FillError
	switch {
	case errors.As(err, &fe):
		writeError(w, fe.Status, fe.Msg)
		return
	case errors.Is(err, handoff.ErrBadField), errors.Is(err, handoff.ErrBadRequire):
		writeError(w, http.StatusBadRequest, err.Error())
		return
	case errors.Is(err, handoff.ErrOpen):
		writeError(w, http.StatusConflict, "a handoff is already open for this browser; wait for it to end")
		return
	case errors.Is(err, handoff.ErrNotRunning), errors.Is(err, sessions.ErrNotRunning):
		writeError(w, http.StatusConflict, "the session isn't running")
		return
	case errors.Is(err, sessions.ErrHumanDriving):
		writeError(w, http.StatusConflict, "a person has this browser; wait until they hand it back")
		return
	case err != nil:
		a.handoffError(w, r, "opening a credential approval", err)
		return
	}
	if f := ans.Standing; f != nil {
		writeJSON(w, http.StatusOK, standingOut(*f))
		return
	}
	h := ans.Handoff
	out := handoffOut(h)
	out.URL = a.baseURL(r) + "/h/" + ans.Token
	out.ExpiresIn = int(handoff.Lifetime / time.Second)
	writeJSON(w, http.StatusAccepted, map[string]any{"handoff": out, "prompt": h.Detail})
}

// standingOut is a standing approval's fill as the agent reads it.
func standingOut(f handoff.StandingFill) standingFillJSON {
	field := handoff.FieldWords(f.Field)
	out := standingFillJSON{Status: string(f.Status), Standing: true, Field: string(f.Field), Origin: f.Origin}
	if f.Status == handoff.Filled {
		out.Message = "BrowserPier filled the " + field + " for " + f.Origin + " at once: the person chose Always for this page. You can't read it, and it is hidden from what you read. The page may have changed: re-read it before acting."
		return out
	}
	out.Note = f.Note
	out.Message = "The fill failed (" + f.Note + "). The page may have changed: re-read it before acting."
	return out
}
