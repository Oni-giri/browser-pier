package handoff

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/Oni-giri/browser-pier/internal/fence"
	"github.com/Oni-giri/browser-pier/internal/fillcheck"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
	"github.com/Oni-giri/browser-pier/internal/vault"
)

// Credential fills: an agent whose token may request logins asks for one
// field of its profile's linked login (username, password or TOTP code)
// to be filled into the field that has the focus. BrowserPier checks the
// page, then opens a credential approval: a handoff whose page asks the
// person first, Allow once, Always, No, or I'll do it myself, which turns
// it into an ordinary handoff. Allowed, BrowserPier reads the value,
// checks the page again, types the value at once, and checks what it
// typed; Always also makes a standing approval (standing.go), under which
// later requests for the same page fill at once, the same way, without
// asking. The agent never sees the value: it is registered as the
// session's secret before the first keystroke, so everything the agent
// reads hides it (internal/scrub).
//
// The session is held (sessions.FillHold) only while BrowserPier checks
// or types, never across the approval, which pauses the agent as any
// handoff does.

// Vault is the vault as credential approvals read it (vault.Service).
type Vault interface {
	Configured(ctx context.Context) bool
	Summary(ctx context.Context, id string) (vault.ItemSummary, error)
	GetSecret(ctx context.Context, id string, field vault.Field) (string, error)
}

// SetCredentials enables credential approvals: v reads the logins, and
// tokenFills says whether a token may still request them (its vault
// fills switch), checked again before anything is filled. Call it before
// the service is used.
func (s *Service) SetCredentials(v Vault, tokenFills func(ctx context.Context, tokenID string) (bool, error)) {
	s.vault, s.tokenFills = v, tokenFills
}

// Choice is the person's answer on a credential approval's page.
type Choice string

const (
	ChoiceAllow Choice = "allow" // Allow once
	// ChoiceAlways: Always. Filled as Allow once is; a fill that works
	// then makes a standing approval for the page (standing.go).
	ChoiceAlways Choice = "always"
	ChoiceNo     Choice = "no"
	// ChoiceSelf: I'll do it myself. The approval is an ordinary handoff
	// from then on: the person takes control and hands back.
	ChoiceSelf Choice = "self"
	// choiceRevoked: the token may no longer request logins
	// (CancelCredentials).
	choiceRevoked Choice = "revoked"
)

// At most fillLimit fill requests per profile in fillWindow, refused ones
// included, so an agent can't use refusals to probe the page or the vault.
const (
	fillLimit  = 10
	fillWindow = 10 * time.Minute
)

// fillWait bounds an allowed fill, from reading the value to the check
// of what it typed: a TOTP code may wait 5 s for the next step, and
// typing is bounded at 40 s.
const fillWait = 90 * time.Second

// FillError is a credential fill refused or failed, in words an agent may
// read: they may name an origin, never quote the page, and never hold a
// value. Status is what the API answers with.
type FillError struct {
	Status int
	Msg    string
}

func (e *FillError) Error() string { return e.Msg }

func refuse(status int, format string, a ...any) *FillError {
	return &FillError{Status: status, Msg: fmt.Sprintf(format, a...)}
}

var (
	// ErrBadField: a field other than username, password or totp.
	ErrBadField = errors.New("field: want username, password or totp")
	// ErrChosen: the person has answered the approval already.
	ErrChosen = errors.New("this request has been answered already")
	// ErrNoAlways: Always isn't offered for this approval: its profile's
	// handoff policy is Full sign-in, or its vault item asks for the
	// master password again, or the vault can't say which.
	ErrNoAlways = errors.New("always isn't offered for this login: allow it once instead")
	// ErrConfirm: Always for a 2FA code takes a second, explicit
	// confirmation (AllowAlways).
	ErrConfirm = errors.New("always for a 2FA code needs confirming")
)

// fieldWords are the fields in words.
var fieldWords = map[fence.CredentialKind]string{
	fence.CredentialUsername: "username", fence.CredentialPassword: "password", fence.CredentialTOTP: "2FA code",
}

// FieldWords is a credential field in words.
func FieldWords(k fence.CredentialKind) string { return fieldWords[k] }

// vaultField is the item's field a kind is filled from.
var vaultField = map[fence.CredentialKind]vault.Field{
	fence.CredentialUsername: vault.FieldUsername, fence.CredentialPassword: vault.FieldPassword, fence.CredentialTOTP: vault.FieldTOTP,
}

// CredentialRequest is an agent's request for a field of its profile's
// login to be filled.
type CredentialRequest struct {
	SessionID, TokenID string
	Agent              string // the token's name
	Field              fence.CredentialKind
	// Require raises the approval's policy, as a handoff's.
	Require profiles.HandoffPolicy
	// PINSet: the admin has set a handoff PIN. Without one, an approval
	// asks for the admin's sign-in: it is never link-only.
	PINSet bool
}

// CredentialAnswer is how RequestCredential answered: an approval opened
// for a person (Handoff, and Token, its link's), or, when a standing
// approval matched, the fill done at once (Standing).
type CredentialAnswer struct {
	Handoff  Handoff
	Token    string
	Standing *StandingFill
}

// StandingFill is a fill under a standing approval: Filled or FillFailed,
// with the note an agent may read (why it failed: never a value, nor the
// page's words), the origin and the field.
type StandingFill struct {
	Status Status
	Note   string
	Origin string
	Field  fence.CredentialKind
}

// RequestCredential checks the page as the request asks. If a standing
// approval of the token's is for that page (standingFor) and the request
// raises no check (Require), it fills the field at once (fillStanding);
// otherwise it opens a credential approval
// for it, returning it and the link's token. The caller has checked the
// token's scope and its vault fills switch; every request from there on
// counts against the profile's limit, refused ones too. Refusals are
// *FillError, or what Open answers (ErrOpen...).
//
// The approval's prompt is BrowserPier's own words ("Fill the password
// for https://accounts.example.com"), never the agent's. Its policy is
// the profile's, raised to the PIN at least (the admin's sign-in without
// a PIN) and by Require.
func (s *Service) RequestCredential(ctx context.Context, r CredentialRequest) (CredentialAnswer, error) {
	if _, ok := fieldWords[r.Field]; !ok {
		return CredentialAnswer{}, ErrBadField
	}
	if r.Require != "" {
		if _, ok := rank[r.Require]; !ok {
			return CredentialAnswer{}, ErrBadRequire
		}
	}
	sess, err := s.m.Get(ctx, r.SessionID)
	if err != nil {
		return CredentialAnswer{}, err
	}
	if !s.countFill(sess.Profile) {
		return CredentialAnswer{}, refuse(http.StatusTooManyRequests, "too many fill requests for this profile: at most %d in %d minutes", fillLimit, int(fillWindow/time.Minute))
	}
	if s.vault == nil || !s.vault.Configured(ctx) {
		return CredentialAnswer{}, refuse(http.StatusConflict, "no vault is set up: the admin sets one in Settings → Vault")
	}
	login, item, err := s.login(ctx, sess.Profile)
	if err != nil {
		return CredentialAnswer{}, err
	}
	if err := s.ready(sess, false); err != nil {
		return CredentialAnswer{}, err
	}
	if !has(item, r.Field) {
		return CredentialAnswer{}, refuse(http.StatusConflict, "the profile's login has no %s", fieldWords[r.Field])
	}
	t, err := s.heldCheck(ctx, sess, item, r.Field)
	if err != nil {
		s.m.NoteFill(sess.ID, r.Agent, "Refused a "+fieldWords[r.Field]+" fill before asking you: the page didn't pass the check", t.origin, false)
		return CredentialAnswer{}, err
	}
	// A standing approval answers only a request that raises no check: an
	// agent that asks for the PIN or the admin's sign-in (require) is
	// answered by a person, as it asked.
	raised := r.Require == profiles.PolicyPIN || r.Require == profiles.PolicySignIn
	sc := scope{tokenID: r.TokenID, profile: sess.Profile, itemID: login.ItemID, origin: t.origin, path: t.path, field: r.Field, mode: sess.Mode}
	if id := s.standingFor(ctx, sc, item); id != "" && !raised {
		out, err := s.fillStanding(sess, item, id, sc, r.Agent)
		if err != nil {
			return CredentialAnswer{}, err
		}
		return CredentialAnswer{Standing: &out}, nil
	}
	least := profiles.PolicyPIN
	if !r.PINSet {
		least = profiles.PolicySignIn
	}
	h, token, err := s.open(ctx, Request{SessionID: sess.ID, Agent: r.Agent, Reason: Credential,
		Detail: "Fill the " + fieldWords[r.Field] + " for " + t.origin, Require: Stricter(least, r.Require)},
		&credentialOpen{tokenID: r.TokenID, field: r.Field, itemID: login.ItemID, itemName: item.Name, origin: t.origin})
	return CredentialAnswer{Handoff: h, Token: token}, err
}

// countFill counts a fill request for profile, and reports whether it is
// within the limit.
func (s *Service) countFill(profile string) bool {
	s.fillsMu.Lock()
	defer s.fillsMu.Unlock()
	if s.fills == nil {
		s.fills = map[string][]time.Time{}
	}
	now := s.now()
	recent := s.fills[profile][:0]
	for _, at := range s.fills[profile] {
		if now.Sub(at) < fillWindow {
			recent = append(recent, at)
		}
	}
	if len(recent) >= fillLimit {
		s.fills[profile] = recent
		return false
	}
	s.fills[profile] = append(recent, now)
	return true
}

// login is the profile's linked login and its item, as the vault has it.
func (s *Service) login(ctx context.Context, profile string) (profiles.Login, vault.ItemSummary, error) {
	logins, err := s.m.Profiles().Logins(ctx, profile)
	if err != nil {
		return profiles.Login{}, vault.ItemSummary{}, err
	}
	if len(logins) == 0 {
		return profiles.Login{}, vault.ItemSummary{}, refuse(http.StatusConflict, "the profile has no login from the vault: the admin links one in its settings")
	}
	item, err := s.vault.Summary(ctx, logins[0].ItemID)
	switch {
	case errors.Is(err, vault.ErrUnavailable):
		return logins[0], item, refuse(http.StatusConflict, "the profile's login is no longer in the vault: the admin can link another")
	case err != nil:
		// The vault's own error is the admin's to read, in Settings.
		return logins[0], item, refuse(http.StatusServiceUnavailable, "the vault couldn't be reached: the admin can see why in Settings → Vault")
	}
	return logins[0], item, nil
}

// ready refuses a session a fill can't use. waiting: the session waits for
// the approval's own help, as it does when the person allows the fill.
func (s *Service) ready(sess sessions.Session, waiting bool) error {
	switch {
	case !waiting && sess.State == sessions.NeedsHelp:
		return ErrOpen
	case sess.State != sessions.Running && (!waiting || sess.State != sessions.NeedsHelp):
		return refuse(http.StatusConflict, "the browser isn't running")
	case sess.HumanControl:
		return refuse(http.StatusConflict, "a person has this browser; wait until they hand it back")
	case !sess.PasswordManagerDisabled:
		return refuse(http.StatusConflict, "restart the browser to use this login: it was started before the login was linked")
	case s.m.FillsLocked(sess.ID):
		return refuse(http.StatusConflict, "fills are stopped in this browser: the page moved to another site while BrowserPier typed. Ask a person to take over with a handoff first")
	}
	return nil
}

// has says whether the item has the field.
func has(item vault.ItemSummary, k fence.CredentialKind) bool {
	switch k {
	case fence.CredentialUsername:
		return item.HasUsername
	case fence.CredentialPassword:
		return item.HasPassword
	case fence.CredentialTOTP:
		return item.HasTOTP
	}
	return false
}

// target is the page and field a check found: the page's target, its
// origin, its path (location.pathname) and its address.
type target struct {
	id, origin, path, url string
}

// heldCheck is checkPage under the session's fill hold.
func (s *Service) heldCheck(ctx context.Context, sess sessions.Session, item vault.ItemSummary, want fence.CredentialKind) (target, error) {
	release, err := s.hold(sess.ID)
	if err != nil {
		return target{}, err
	}
	defer release()
	return s.checkPage(ctx, sess, item, want)
}

// hold is sessions.FillHold, its errors in an agent's words.
func (s *Service) hold(sessionID string) (func(), error) {
	release, err := s.m.FillHold(sessionID)
	switch {
	case errors.Is(err, sessions.ErrHumanDriving):
		return nil, refuse(http.StatusConflict, "a person has this browser; wait until they hand it back")
	case errors.Is(err, sessions.ErrNotRunning):
		return nil, refuse(http.StatusConflict, "the browser isn't running")
	case err != nil:
		return nil, refuse(http.StatusConflict, "the browser is busy: try again in a moment")
	}
	if s.onLetGo == nil {
		return release, nil
	}
	return func() {
		release()
		s.onLetGo(sessionID)
	}, nil
}

// checkPage checks the page as a fill needs it: the one page that would
// take the keys (fillcheck.Pick), its document's origin, which the login
// must be for, the focused field, in the page's own document, of the kind
// asked for (fence.ClassifyCredentialField), and the origin its form
// posts to, if any, which the login must be for too. The target it
// returns has the page's origin as soon as it is known, even on a
// refusal.
func (s *Service) checkPage(ctx context.Context, sess sessions.Session, item vault.ItemSummary, want fence.CredentialKind) (target, error) {
	pages, err := fillcheck.Read(ctx, s.m.Layout().ControlSocket(sess.Profile))
	if err != nil {
		return target{}, refuse(http.StatusBadGateway, "the page couldn't be read")
	}
	p, err := fillcheck.Pick(pages, sess.Mode == profiles.ModeVisual)
	switch {
	case errors.Is(err, fillcheck.ErrNoKeyboard):
		return target{}, refuse(http.StatusConflict, "no page has the keyboard: click into the field first (the address bar, a dialog or a permission prompt may have it)")
	case errors.Is(err, fillcheck.ErrNoTab):
		return target{}, refuse(http.StatusConflict, "one tab, and only one, must be in front")
	case errors.Is(err, fillcheck.ErrUnread):
		return target{}, refuse(http.StatusConflict, "a tab didn't answer: a dialog may be open")
	case err != nil:
		return target{}, refuse(http.StatusConflict, "more than one page says it has the keyboard")
	}
	t := target{id: p.TargetID, origin: p.Origin, path: p.Path, url: p.DocURL}
	if p.Origin == "" || p.Origin == "null" || Origin(p.DocURL) != p.Origin || !strings.HasPrefix(p.Path, "/") {
		t.origin = ""
		return t, refuse(http.StatusConflict, "the page has no origin a login can be for (a sandboxed, data: or blank page)")
	}
	a := p.Active
	switch {
	case a.InIframe:
		return t, refuse(http.StatusConflict, "the field is in a frame: BrowserPier fills only the page's own fields")
	case a.InClosedShadow:
		return t, refuse(http.StatusConflict, "the field is inside a closed shadow root, which BrowserPier can't read")
	case fence.ClassifyCredentialField(a.Field()) != want:
		return t, refuse(http.StatusConflict, "the field with the focus doesn't look like a %s field: click into it first", fieldWords[want])
	case !item.MatchesAny(p.Origin + p.Path):
		return t, refuse(http.StatusConflict, "the profile's login isn't for %s", p.Origin)
	case a.FormOrigin != "" && a.FormOrigin != p.Origin && !item.MatchesAny(a.FormOrigin+"/"):
		return t, refuse(http.StatusConflict, "the field's form posts to %s, which the profile's login isn't for", printable(a.FormOrigin))
	}
	return t, nil
}

// printable keeps an origin a page chose to printable ASCII, 200
// characters at most.
func printable(origin string) string {
	origin = strings.Map(func(r rune) rune {
		if r < 0x21 || r > 0x7e {
			return -1
		}
		return r
	}, origin)
	if len(origin) > 200 {
		origin = origin[:200]
	}
	return origin
}

// choose records the person's choice on a credential approval, the first
// one only, under s.mu as Unlock and startEnd check: none is recorded
// once its end is under way. It reports whether this one was.
func (s *Service) choose(ctx context.Context, h Handoff, c Choice) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.chooseLocked(ctx, h, c)
}

// chooseLocked is choose, with s.mu held.
func (s *Service) chooseLocked(ctx context.Context, h Handoff, c Choice) (bool, error) {
	if s.ending[h.ID] != nil {
		return false, nil
	}
	res, err := s.db.ExecContext(ctx, `UPDATE handoffs SET choice = ? WHERE id = ? AND reason = ? AND status = 'pending' AND choice = ''`, c, h.ID, Credential)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// DoItMyself records that the person will do it themselves: the approval
// is an ordinary handoff from then on, whose page gives them control.
func (s *Service) DoItMyself(ctx context.Context, h Handoff) error {
	ok, err := s.choose(ctx, h, ChoiceSelf)
	if err == nil && !ok {
		err = ErrChosen
	}
	if err == nil {
		s.m.NoteFill(h.SessionID, h.Agent, "You chose to fill the "+fieldWords[h.Field]+" yourself", h.Origin, false)
	}
	return err
}

// Decline ends a credential approval as refused: nothing is filled.
func (s *Service) Decline(ctx context.Context, h Handoff) (Handoff, error) {
	ok, err := s.choose(ctx, h, ChoiceNo)
	if err != nil {
		return h, err
	}
	if !ok {
		return h, ErrChosen
	}
	ctx, cancel := context.WithTimeout(ctx, s.handBackWait)
	defer cancel()
	return s.end(ctx, h, endAs{status: Refused, note: "the person said no", how: endAny,
		logLine: "Refused credential fill", origin: h.Origin})
}

// AllowOnce fills the approval's field, once, and ends it as filled or
// fill_failed. The fill is the approval's end (startFill): its expiry,
// Finish or its browser stopping meanwhile join it instead of ending the
// approval under it. It runs on a context of its own, so the person
// closing the page doesn't cut it short; the answer waits for it and for
// the browser's hand-back, no longer than fillWait and handBackWait, and
// is ErrHandingBack if that passes first.
func (s *Service) AllowOnce(ctx context.Context, h Handoff) (Handoff, error) {
	return s.allow(ctx, h, ChoiceAllow)
}

// AlwaysOffered reports whether h's page may offer Always: not on a
// profile whose handoff policy is Full sign-in, nor for a vault item that
// asks for the master password again, nor when the vault can't say.
func (s *Service) AlwaysOffered(ctx context.Context, h Handoff) bool {
	if h.Reason != Credential || s.vault == nil {
		return false
	}
	item, err := s.vault.Summary(ctx, h.ItemID)
	return err == nil && s.alwaysFor(ctx, h.Profile, item)
}

// AllowAlways is Always: the approval is filled as AllowOnce fills it,
// and a fill that works makes a standing approval for the same token,
// profile, item, origin, path, field and mode, under which the same
// request fills at once from then on (standing.go). For a 2FA code,
// which would let the agent finish a login on its own, the person must
// have confirmed it, a second step (ErrConfirm without). An approval
// answered already answers ErrChosen, and one where Always isn't offered
// (AlwaysOffered) ErrNoAlways, both before the confirmation is asked for,
// so a forged Always never gets as far as that step; nothing is recorded.
func (s *Service) AllowAlways(ctx context.Context, h Handoff, confirmed bool) (Handoff, error) {
	if h.Status != Pending || h.Choice != "" {
		return h, ErrChosen
	}
	if !s.AlwaysOffered(ctx, h) {
		return h, ErrNoAlways
	}
	if h.Field == fence.CredentialTOTP && !confirmed {
		return h, ErrConfirm
	}
	return s.allow(ctx, h, ChoiceAlways)
}

// allow is AllowOnce and AllowAlways, as c.
func (s *Service) allow(ctx context.Context, h Handoff, c Choice) (Handoff, error) {
	e, cur, err := s.startFill(ctx, h, c)
	if err != nil {
		return cur, err
	}
	wait := time.NewTimer(fillWait + s.handBackWait)
	defer wait.Stop()
	select {
	case <-e.done:
		return e.h, e.err
	case <-wait.C:
	case <-ctx.Done():
	}
	return cur, ErrHandingBack
}

// startFill records c (Allow once or Always) on h and starts its end,
// the fill first (fillOnce), in one step under s.mu, as startEnd starts
// an end: from then on any other end of h joins this one (startEnd), so
// neither the approval's expiry nor a Finish can end it while BrowserPier
// types. It answers ErrChosen if the approval was answered, or its end
// begun, already.
func (s *Service) startFill(ctx context.Context, h Handoff, c Choice) (*ending, Handoff, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.base.Err() != nil {
		return nil, h, ErrClosing
	}
	cur, err := scan(s.db.QueryRowContext(ctx, `SELECT `+columns+` FROM handoffs WHERE id = ?`, h.ID))
	if err != nil {
		return nil, h, err
	}
	ok, err := s.chooseLocked(ctx, cur, c)
	switch {
	case err != nil:
		return nil, cur, err
	case !ok:
		return nil, cur, ErrChosen
	}
	cur.Choice = c
	e := &ending{done: make(chan struct{})}
	s.ending[h.ID] = e
	s.endWG.Add(1)
	go func() {
		defer s.endWG.Done()
		s.runEnd(e, cur, s.fillOnce(cur))
	}()
	return e, cur, nil
}

// fillOnce is an allowed approval's fill, bounded by fillWait, and how
// it ends the approval.
func (s *Service) fillOnce(h Handoff) endAs {
	ctx, cancel := context.WithTimeout(s.base, fillWait)
	out := s.fill(ctx, h)
	cancel()
	s.log.Info("credential fill", "handoff", h.ID, "profile", h.Profile, "field", h.Field, "approval", out.approval, "status", out.status)
	return endAs{status: out.status, note: out.note, how: endAny, logLine: out.logLine, origin: out.origin, attention: out.attention, approval: out.approval}
}

// lockIf stops fills into a browser when a fill's outcome says so: the
// page moved to another site while BrowserPier typed (judgeAfter). Fills
// call it under their hold, so no other fill takes the browser before
// the lock is on.
func (s *Service) lockIf(out outcome, profile, sessionID string) {
	if out.lock {
		s.m.LockFills(sessionID)
		s.log.Warn("credential fills stopped in a browser: the page moved to another site while BrowserPier typed", "profile", profile, "session", sessionID, "origins", out.origin)
	}
}

// outcome is how a fill ended: the final status, the note the agent
// reads, the log's words and origin, whether fills into the browser stop
// (LockFills), and how it was approved (fill history).
type outcome struct {
	status          Status
	note, logLine   string
	origin          string
	attention, lock bool
	approval        Approval
}

// fill is an allowed approval's fill: the value read from the vault
// first (for a TOTP code, that may wait for the next step); then, under
// the session's fill hold, the checks again, with the origin and the
// field the request was checked with, and the value registered and typed
// at once (sessions.TypeSecret), with nothing to wait for between the
// check and the first key; then a check of what was typed (judgeAfter).
// A value read for a fill that fails its check is dropped, never
// registered. For Always, a fill that works makes a standing approval for
// the page it was typed into, unless Always is no longer offered (the
// profile's policy raised to Full sign-in, the item reprompting): it is
// then a fill allowed once.
func (s *Service) fill(ctx context.Context, h Handoff) outcome {
	words := fieldWords[h.Field]
	approval := ApprovalOnce
	if h.Choice == ChoiceAlways {
		approval = ApprovalAlways
	}
	failed := func(note string) outcome {
		return outcome{status: FillFailed, note: note, logLine: "Fill failed: " + note, origin: h.Origin, attention: true, approval: approval}
	}
	revoked := outcome{status: Cancelled, note: "the agent may no longer request logins", logLine: "Credential request cancelled: the agent may no longer request logins", origin: h.Origin}
	if s.tokenFills == nil || s.vault == nil {
		return failed("vault fills are off")
	}
	if ok, err := s.tokenFills(ctx, h.TokenID); err != nil || !ok {
		return revoked
	}
	sess, err := s.m.Get(ctx, h.SessionID)
	if err != nil || !sess.State.Live() {
		return failed("the browser stopped")
	}
	if err := s.ready(sess, true); err != nil {
		return failed(err.Error())
	}
	login, item, err := s.login(ctx, sess.Profile)
	switch {
	case err != nil:
		return failed(err.Error())
	case login.ItemID != h.ItemID:
		return failed("the profile's login changed since the request")
	case !has(item, h.Field):
		return failed("the profile's login has no " + words)
	}
	if approval == ApprovalAlways && !s.alwaysFor(ctx, sess.Profile, item) {
		approval = ApprovalOnce
	}
	value, err := s.value(ctx, h.ItemID, h.Field)
	if err != nil {
		return failed(err.Error())
	}
	release, err := s.hold(h.SessionID)
	if err != nil {
		return failed(err.Error())
	}
	defer release()
	// Read again under the hold: the token may have lost its right to
	// fills while the value was read (a TOTP code's wait).
	if ok, err := s.tokenFills(ctx, h.TokenID); err != nil || !ok {
		return revoked
	}
	t, err := s.checkPage(ctx, sess, item, h.Field)
	if err != nil {
		var fe *FillError
		if errors.As(err, &fe) {
			return failed(fe.Msg)
		}
		return failed("the page couldn't be checked")
	}
	// The exact origin and kind checked at the request: another host of
	// the login's site isn't the page the person approved.
	if t.origin != h.Origin {
		return failed("the page is on another site than the one you were asked about")
	}
	if err := s.m.TypeSecret(ctx, h.SessionID, t.id, value); err != nil {
		return failed("typing the " + words + " failed")
	}
	how := "allowed once"
	if approval == ApprovalAlways {
		how = "always allowed"
	}
	out := s.judgeAfter(ctx, sess, item, t, value, words, how)
	out.approval = approval
	s.lockIf(out, sess.Profile, h.SessionID)
	if approval == ApprovalAlways && out.status == Filled {
		sc := scope{tokenID: h.TokenID, profile: sess.Profile, itemID: h.ItemID, origin: t.origin, path: t.path, field: h.Field, mode: sess.Mode}
		saved, err := s.saveStanding(ctx, sc)
		if err != nil {
			s.log.Warn("saving a standing approval", "handoff", h.ID, "profile", sess.Profile, "err", err)
		}
		if !saved {
			// The token's fills went off, the login changed or the
			// profile's policy was raised as it filled: no standing
			// approval, a fill allowed once.
			out.approval = ApprovalOnce
			out.logLine = "Filled the " + words + " (allowed once)"
		}
	}
	return out
}

// fillStanding fills sc's field under standing approval id, as an
// allowed approval's fill does (fill), and records it: the activity log,
// the fill history and, if it filled, the approval's last use. It runs
// on the service's context, bounded by fillWait, not the agent's, so the
// agent going away doesn't cut typing short; it is counted as an end is
// (endWG), so Close waits for it, and none starts once the service is
// closing (ErrClosing).
func (s *Service) fillStanding(sess sessions.Session, item vault.ItemSummary, id string, sc scope, agent string) (StandingFill, error) {
	s.mu.Lock()
	if s.base.Err() != nil {
		s.mu.Unlock()
		return StandingFill{}, ErrClosing
	}
	s.endWG.Add(1)
	s.mu.Unlock()
	defer s.endWG.Done()
	ctx, cancel := context.WithTimeout(s.base, fillWait)
	out, err := s.typeStanding(ctx, sess, item, id, sc)
	cancel()
	if err != nil {
		// Another fill has the browser: nothing was typed, and the agent
		// is told to try again, as at the request's own check.
		return StandingFill{}, err
	}
	// Recorded even when Close cut the fill short: it may have typed.
	ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if out.status == Filled {
		s.usedStanding(ctx, id)
	}
	s.log.Info("credential fill", "profile", sc.profile, "field", sc.field, "approval", ApprovalStanding, "status", out.status)
	s.m.NoteFill(sess.ID, agent, out.logLine, out.origin, out.attention)
	s.recordFill(ctx, FillRecord{Profile: sc.profile, Agent: agent, Item: item.Name, Origin: sc.origin, Field: sc.field,
		Mode: sc.mode, Approval: ApprovalStanding, Outcome: out.status})
	return StandingFill{Status: out.status, Note: out.note, Origin: sc.origin, Field: sc.field}, nil
}

// typeStanding is fillStanding's fill: the value read from the vault
// first, out of any hold (a TOTP code may wait for the next step); then,
// under the session's fill hold, what may have changed meanwhile checked
// again (the standing approval itself, which goes with the token's right
// to fills, the login and the profile; the token; the browser) and the
// page, which must be at the exact origin and path checked at the
// request, its field of the kind asked; the value registered and typed at
// once, and what was typed checked (judgeAfter). A hold it can't take
// (another fill has the browser, a person took it) is its error, a
// *FillError: nothing was typed.
func (s *Service) typeStanding(ctx context.Context, sess sessions.Session, item vault.ItemSummary, id string, sc scope) (outcome, error) {
	words := fieldWords[sc.field]
	failed := func(note string) (outcome, error) {
		return outcome{status: FillFailed, note: note, logLine: "Fill failed: " + note, origin: sc.origin, attention: true, approval: ApprovalStanding}, nil
	}
	if s.tokenFills == nil {
		return failed("vault fills are off")
	}
	value, err := s.value(ctx, sc.itemID, sc.field)
	if err != nil {
		return failed(err.Error())
	}
	release, err := s.hold(sess.ID)
	if err != nil {
		return outcome{}, err
	}
	defer release()
	if s.standingFor(ctx, sc, item) != id {
		return failed("the standing approval was revoked as the " + words + " was read")
	}
	if ok, err := s.tokenFills(ctx, sc.tokenID); err != nil || !ok {
		return failed("the agent may no longer request logins")
	}
	cur, err := s.m.Get(ctx, sess.ID)
	if err != nil {
		return failed("the browser stopped")
	}
	if err := s.ready(cur, false); err != nil {
		return failed(err.Error())
	}
	t, err := s.checkPage(ctx, cur, item, sc.field)
	if err != nil {
		var fe *FillError
		if errors.As(err, &fe) {
			return failed(fe.Msg)
		}
		return failed("the page couldn't be checked")
	}
	if t.origin != sc.origin || NormalizePath(t.path) != NormalizePath(sc.path) {
		return failed("the page moved as the " + words + " was read")
	}
	if err := s.m.TypeSecret(ctx, sess.ID, t.id, value); err != nil {
		return failed("typing the " + words + " failed")
	}
	out := s.judgeAfter(ctx, cur, item, t, value, words, "standing approval")
	out.approval = ApprovalStanding
	s.lockIf(out, sc.profile, sess.ID)
	return out, nil
}

// recordAnswer adds a credential approval's end to the fill history: a
// fill allowed (filled or fill_failed), a refusal, or the person's own go
// at it (done or cant). One nobody answered (expired, cancelled) filled
// nothing and isn't recorded.
func (s *Service) recordAnswer(h Handoff, as endAs) {
	approval := as.approval
	switch {
	case approval != "" && (as.status == Filled || as.status == FillFailed):
	case as.status == Refused:
		approval = ApprovalRefused
	case h.Choice == ChoiceSelf && (as.status == Done || as.status == Cant):
		approval = ApprovalSelf
	default:
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := s.m.Get(ctx, h.SessionID)
	if err != nil {
		s.log.Warn("recording a fill in the history: reading its session", "handoff", h.ID, "err", err)
		return
	}
	s.recordFill(ctx, FillRecord{Profile: h.Profile, Agent: h.Agent, Item: h.ItemName, Origin: h.Origin, Field: h.Field,
		Mode: sess.Mode, Approval: approval, Outcome: as.status})
}

// value reads the field's value from the vault: a TOTP's code, at least
// vault.MinCodeLife from expiry. A value that isn't valid UTF-8, has a
// control character (a line break would submit the form, a tab move to
// the next field) or is over 256 characters is refused.
func (s *Service) value(ctx context.Context, itemID string, k fence.CredentialKind) (string, error) {
	raw, err := s.vault.GetSecret(ctx, itemID, vaultField[k])
	if err != nil {
		return "", errors.New("the vault couldn't be read")
	}
	if k == fence.CredentialTOTP {
		t, err := vault.ParseTOTP(raw)
		if err != nil {
			return "", errors.New("the login's TOTP field isn't one BrowserPier can use")
		}
		if raw, err = t.FreshCode(ctx, s.now, vault.Sleep); err != nil {
			return "", errors.New("waiting for a fresh 2FA code was cut short")
		}
	}
	if raw == "" || !utf8.ValidString(raw) || utf8.RuneCountInString(raw) > 256 || strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return "", errors.New("the login's " + fieldWords[k] + " is empty, over 256 characters, not valid text, or has a line break, a tab or another control character")
	}
	return raw, nil
}

// afterRetry is how long judgeAfter waits before reading the page again
// when the first read failed (a navigation under way).
var afterRetry = 300 * time.Millisecond

// judgeAfter reads the page once the value is typed (fillcheck.CheckAfter)
// and decides how the fill went, how saying how it was approved, for the
// log:
//
//   - the same page, the field focused: filled if it holds as many UTF-16
//     code units as the value, else failed (it cut the value: maxlength);
//   - the same origin, another address or the focus elsewhere: the page
//     moved on after the last key (it submitted itself): filled;
//   - another origin the login is for, one the page's address has (not
//     a sandboxed page's "null"): the same, filled;
//   - another origin: failed. In Visual mode keys are typed one by one,
//     and the page may have moved while they were, so where the rest went
//     is unknown: fills into the browser stop until a person has had it
//     (LockFills), and the log names both origins. API mode inserts the
//     value in one step, so the move came after it.
func (s *Service) judgeAfter(ctx context.Context, sess sessions.Session, item vault.ItemSummary, t target, value, words, how string) outcome {
	sock := s.m.Layout().ControlSocket(sess.Profile)
	after, err := fillcheck.CheckAfter(ctx, sock, t.id)
	if err != nil {
		select {
		case <-ctx.Done():
		case <-time.After(afterRetry):
			after, err = fillcheck.CheckAfter(ctx, sock, t.id)
		}
	}
	filled := outcome{status: Filled, logLine: "Filled the " + words + " (" + how + ")", origin: t.origin}
	switch {
	case err != nil:
		note := "the " + words + " was typed, but what the field took couldn't be checked"
		return outcome{status: FillFailed, note: note, logLine: "Fill failed: " + note, origin: t.origin, attention: true}
	case after.Origin == t.origin && after.URL == t.url && after.Editable:
		if after.ValueLength != len(utf16.Encode([]rune(value))) {
			note := "the field didn't take the whole " + words + " (it may limit its length)"
			return outcome{status: FillFailed, note: note, logLine: "Fill failed: " + note, origin: t.origin, attention: true}
		}
		return filled
	case after.Origin == t.origin,
		after.Origin != "" && after.Origin != "null" && Origin(after.URL) == after.Origin && item.MatchesAny(after.URL):
		return filled
	}
	moved := t.origin + " → " + printable(after.Origin)
	if sess.Mode == profiles.ModeVisual {
		note := "the page moved to another site while BrowserPier typed. Fills into this browser are stopped until a person takes over with a handoff"
		return outcome{status: FillFailed, note: note, logLine: "Fill failed: the page moved to another site while typing; fills stopped", origin: moved, attention: true, lock: true}
	}
	note := "the page moved to another site once the " + words + " was filled"
	return outcome{status: FillFailed, note: note, logLine: "Fill failed: the page moved to another site", origin: moved, attention: true}
}

// CancelCredentials cancels the credential approvals a token opened that
// no one has answered yet, for when the token may no longer request
// logins (its vault fills turned off, or it was revoked). One the person
// took over (I'll do it myself) is theirs to hand back; one being filled
// checks the token again first.
func (s *Service) CancelCredentials(ctx context.Context, tokenID string) error {
	rows, err := s.db.QueryContext(ctx, `SELECT `+columns+` FROM handoffs WHERE token_id = ? AND reason = ? AND status = 'pending' AND choice = ''`, tokenID, Credential)
	if err != nil {
		return err
	}
	var open []Handoff
	for rows.Next() {
		if h, err := scan(rows); err == nil {
			open = append(open, h)
		}
	}
	_ = rows.Close()
	for _, h := range open {
		if ok, err := s.choose(ctx, h, choiceRevoked); err != nil || !ok {
			continue
		}
		if _, _, err := s.startEnd(h, endAs{status: Cancelled, note: "the agent may no longer request logins", how: endAny,
			logLine: "Credential request cancelled: the agent may no longer request logins", origin: h.Origin}); err != nil {
			s.log.Warn("cancelling a credential approval", "handoff", h.ID, "err", err)
		}
	}
	return nil
}

// PendingCredentials lists the tokens with an open credential approval,
// for the revocation watch (it cancels those of tokens that may no longer
// request logins).
func (s *Service) PendingCredentials(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT token_id FROM handoffs WHERE reason = ? AND status = 'pending' AND choice = '' AND token_id != ''`, Credential)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
