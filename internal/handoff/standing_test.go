package handoff

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/fence"
	"github.com/Oni-giri/browser-pier/internal/profiles"
)

func TestNormalizePath(t *testing.T) {
	for in, want := range map[string]string{
		"": "/", "/": "/", "/login": "/login", "/login?next=/home": "/login", "/login#top": "/login",
		"?x=1": "/", "/settings/security": "/settings/security",
	} {
		if got := NormalizePath(in); got != want {
			t.Errorf("NormalizePath(%q) = %q, want %q", in, got, want)
		}
	}
}

// chooseAlways asks for field, opens the approval's link and answers
// Always (confirmed, for a 2FA code), returning the approval as it ended
// and the page's answer.
func (f *credFixture) chooseAlways(field fence.CredentialKind) (Handoff, reply) {
	f.t.Helper()
	h, token, err := f.request(field)
	if err != nil {
		f.t.Fatal(err)
	}
	form := url.Values{"choice": {string(ChoiceAlways)}}
	if field == fence.CredentialTOTP {
		form.Set("confirm", "yes")
	}
	r := f.do(f.unlocked(token), http.MethodPost, "/h/"+token+"/approve", form, nil)
	got, err := f.settled(h.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return got, r
}

// standing is the profile's standing approvals.
func (f *credFixture) standing() []StandingApproval {
	f.t.Helper()
	list, err := f.svc.StandingApprovals(context.Background(), "google")
	if err != nil {
		f.t.Fatal(err)
	}
	return list
}

// history is the profile's fill history.
func (f *credFixture) history() []FillRecord {
	f.t.Helper()
	list, err := f.svc.FillHistory(context.Background(), "google")
	if err != nil {
		f.t.Fatal(err)
	}
	return list
}

// typedCount is how many values were typed into the page: through
// /input/secret in Visual mode, Input.insertText in API mode.
func (f *credFixture) typedCount() int {
	f.page.mu.Lock()
	defer f.page.mu.Unlock()
	n := len(f.page.typed)
	for _, in := range f.page.input {
		if strings.HasPrefix(in, "Input.insertText") {
			n++
		}
	}
	return n
}

// fillsAtOnce asks for field as token, the rate limit set aside, and
// reports whether a standing approval filled it at once. An approval
// opened instead is withdrawn.
func (f *credFixture) fillsAtOnce(token string, field fence.CredentialKind) bool {
	f.t.Helper()
	f.svc.fillsMu.Lock()
	f.svc.fills = nil
	f.svc.fillsMu.Unlock()
	ans, err := f.svc.RequestCredential(context.Background(), CredentialRequest{SessionID: f.sess.ID, TokenID: token, Agent: "claude", Field: field, PINSet: true})
	if err != nil {
		f.t.Fatal(err)
	}
	if ans.Standing != nil {
		if ans.Standing.Status != Filled {
			f.t.Fatalf("a standing fill: %+v", *ans.Standing)
		}
		return true
	}
	if _, err := f.svc.Withdraw(context.Background(), ans.Handoff, ""); err != nil {
		f.t.Fatal(err)
	}
	return false
}

// TestAlwaysThenFillsAtOnce: Always fills as Allow once does, and makes
// a standing approval under which the same request on the same page
// fills at once, with no approval, recorded in the activity log and the
// fill history.
func TestAlwaysThenFillsAtOnce(t *testing.T) {
	for _, mode := range []profiles.Mode{profiles.ModeVisual, profiles.ModeAPI} {
		t.Run(string(mode), func(t *testing.T) {
			f := newCredFixture(t, mode)
			ctx := context.Background()
			h, token, err := f.request(fence.CredentialPassword)
			if err != nil {
				t.Fatal(err)
			}
			c := f.unlocked(token)
			page := f.do(c, http.MethodGet, "/h/"+token, nil, nil)
			if !strings.Contains(page.body, `value="always"`) || !strings.Contains(page.body, "This agent can fill your password on this page whenever it asks.") {
				t.Fatalf("no Always on the page: %s", page.body)
			}
			if api := strings.Contains(page.body, "In API mode, it can also read it."); api != (mode == profiles.ModeAPI) {
				t.Errorf("the API mode sentence shown: %t", api)
			}
			if r := f.answer(c, token, ChoiceAlways); r.code != http.StatusOK || !strings.Contains(r.body, "Filled") {
				t.Fatalf("always: %d %s", r.code, r.body)
			}
			if got, _ := f.svc.Get(ctx, h.ID); got.Status != Filled || got.Choice != ChoiceAlways {
				t.Fatalf("after: %s %s", got.Status, got.Choice)
			}
			list := f.standing()
			if len(list) != 1 {
				t.Fatalf("standing approvals: %+v", list)
			}
			a := list[0]
			if a.TokenID != "t1" || a.Agent != "claude" || a.ItemID != itemID || a.Origin != "https://accounts.example.com" || a.Path != "/login" ||
				a.Field != fence.CredentialPassword || a.Mode != mode || !a.LastUsedAt.Equal(a.CreatedAt) {
				t.Fatalf("the standing approval: %+v", a)
			}

			// The same page, another query: filled at once, an hour on.
			later := time.Now().Add(time.Hour).Truncate(time.Millisecond)
			f.svc.now = func() time.Time { return later }
			f.page.set(func(s, after map[string]any) {
				s["doc"], after["doc"] = "https://accounts.example.com/login?next=/home", "https://accounts.example.com/login?next=/home"
			})
			ans, err := f.ask(fence.CredentialPassword)
			if err != nil || ans.Standing == nil {
				t.Fatalf("not filled at once: %+v, %v", ans, err)
			}
			if got := *ans.Standing; got.Status != Filled || got.Origin != "https://accounts.example.com" || got.Field != fence.CredentialPassword || got.Note != "" {
				t.Fatalf("the standing fill: %+v", got)
			}
			if n := f.typedCount(); n != 2 {
				t.Errorf("typed %d times, want 2", n)
			}
			if s, _ := f.m.Live("google"); s.State != "running" {
				t.Errorf("state %s: no approval should open", s.State)
			}
			if got := f.standing(); len(got) != 1 || !got[0].LastUsedAt.Equal(later) {
				t.Errorf("last used: %+v, want %v", got, later)
			}
			var always, standing bool
			for _, e := range f.m.Activity(f.sess.ID) {
				always = always || (e.What == "Filled the password (always allowed)" && e.Origin == "https://accounts.example.com")
				standing = standing || (e.What == "Filled the password (standing approval)" && e.Origin == "https://accounts.example.com" && e.Agent == "claude")
			}
			if !always || !standing {
				t.Errorf("activity: %+v", f.m.Activity(f.sess.ID))
			}
			hist := f.history()
			if len(hist) != 2 {
				t.Fatalf("history: %+v", hist)
			}
			for i, want := range []Approval{ApprovalStanding, ApprovalAlways} {
				e := hist[i]
				if e.Approval != want || e.Outcome != Filled || e.Agent != "claude" || e.Item != "Example account" ||
					e.Origin != "https://accounts.example.com" || e.Field != fence.CredentialPassword || e.Mode != mode {
					t.Errorf("history[%d]: %+v", i, e)
				}
			}
			f.noLeaks(page.body)
		})
	}
}

// TestStandingApprovalScope: a standing approval fills for its token,
// item, origin, path, field and mode only; anything else asks again.
func TestStandingApprovalScope(t *testing.T) {
	f := newCredFixture(t, profiles.ModeVisual)
	f.chooseAlways(fence.CredentialPassword)
	id := f.standing()[0].ID
	set := func(col, v string) {
		if _, err := f.svc.db.Exec(`UPDATE vault_standing_approvals SET `+col+` = ? WHERE id = ?`, v, id); err != nil {
			t.Fatal(err)
		}
	}
	page := func(path string) {
		f.page.set(func(s, _ map[string]any) {
			s["doc"], s["path"] = "https://accounts.example.com"+path, NormalizePath(path)
		})
	}
	if !f.fillsAtOnce("t1", fence.CredentialPassword) {
		t.Fatal("the page it was given for asks again")
	}
	page("/login?next=/home")
	if !f.fillsAtOnce("t1", fence.CredentialPassword) {
		t.Error("the same path with a query asks again")
	}
	page("/settings/security")
	if f.fillsAtOnce("t1", fence.CredentialPassword) {
		t.Error("another path of the same origin filled at once")
	}
	page("/login")
	if f.fillsAtOnce("t2", fence.CredentialPassword) {
		t.Error("another token's request filled at once")
	}
	// An agent that raises the check is answered by a person.
	for _, require := range []profiles.HandoffPolicy{profiles.PolicyPIN, profiles.PolicySignIn} {
		f.svc.fills = nil
		ans, err := f.svc.RequestCredential(context.Background(), CredentialRequest{SessionID: f.sess.ID, TokenID: "t1", Agent: "claude",
			Field: fence.CredentialPassword, Require: require, PINSet: true})
		if err != nil || ans.Standing != nil {
			t.Fatalf("require %s: %+v, %v", require, ans, err)
		}
		if _, err := f.svc.Withdraw(context.Background(), ans.Handoff, ""); err != nil {
			t.Fatal(err)
		}
	}
	set("mode", "api")
	if f.fillsAtOnce("t1", fence.CredentialPassword) {
		t.Error("an API mode approval filled in Visual mode")
	}
	set("mode", "visual")
	set("item_id", "another-item")
	if f.fillsAtOnce("t1", fence.CredentialPassword) {
		t.Error("another item's approval filled")
	}
	set("item_id", itemID)
	set("origin", "https://www.accounts.example.com")
	if f.fillsAtOnce("t1", fence.CredentialPassword) {
		t.Error("another origin's approval filled")
	}
	set("origin", "https://accounts.example.com")
	f.page.set(func(s, _ map[string]any) {
		s["active"] = map[string]any{"tag": "input", "type": "email", "autocomplete": "username", "editable": true, "max_length": -1, "rendered": true}
	})
	if f.fillsAtOnce("t1", fence.CredentialUsername) {
		t.Error("another field filled")
	}
	f.page.set(func(s, _ map[string]any) {
		s["active"] = map[string]any{"tag": "input", "type": "password", "autocomplete": "current-password", "editable": true, "max_length": -1, "rendered": true}
	})
	if !f.fillsAtOnce("t1", fence.CredentialPassword) {
		t.Error("the approval no longer fills once put back")
	}
	f.noLeaks()
}

// TestAlwaysIsNeitherOfferedNorHonouredForFullSignInOrReprompt: Always
// isn't offered, nor taken when posted, on a profile whose policy is
// Full sign-in or for an item that reprompts, and a standing approval
// made before either doesn't fill: the request asks.
func TestAlwaysIsNeitherOfferedNorHonouredForFullSignInOrReprompt(t *testing.T) {
	f := newCredFixture(t, profiles.ModeVisual)
	ctx := context.Background()
	policy := func(p profiles.HandoffPolicy) {
		prof, err := f.m.Profiles().Get(ctx, "google")
		if err != nil {
			t.Fatal(err)
		}
		prof.HandoffPolicy = p
		if _, err := f.m.Profiles().Update(ctx, prof); err != nil {
			t.Fatal(err)
		}
	}
	reprompt := func(on bool) {
		f.vault.mu.Lock()
		f.vault.item.Reprompt = on
		f.vault.mu.Unlock()
	}

	// A reprompting item: no Always, and a forged one is refused.
	reprompt(true)
	h, token, err := f.request(fence.CredentialPassword)
	if err != nil {
		t.Fatal(err)
	}
	c := f.unlocked(token)
	if r := f.do(c, http.MethodGet, "/h/"+token, nil, nil); strings.Contains(r.body, `value="always"`) || strings.Contains(r.body, "whenever it asks") {
		t.Fatalf("Always offered for a reprompting item: %s", r.body)
	}
	if r := f.answer(c, token, ChoiceAlways); r.code != http.StatusConflict || !strings.Contains(r.body, "offered for this login") || strings.Contains(r.body, `value="always"`) {
		t.Fatalf("a forged Always: %d %s", r.code, r.body)
	}
	if got, _ := f.svc.Get(ctx, h.ID); got.Choice != "" || got.Status != Pending {
		t.Fatalf("a refused Always was recorded: %s %s", got.Choice, got.Status)
	}
	if f.typedCount() != 0 {
		t.Fatal("typed after a refused Always")
	}
	if r := f.answer(c, token, ChoiceAllow); r.code != http.StatusOK || !strings.Contains(r.body, "Filled") {
		t.Fatalf("allow once after: %d %s", r.code, r.body)
	}
	if len(f.standing()) != 0 {
		t.Fatal("a standing approval for a reprompting item")
	}

	// Full sign-in: never offered (the service's own check; the page asks
	// for the admin's sign-in first).
	reprompt(false)
	policy(profiles.PolicySignIn)
	f.svc.fills = nil
	h, _, err = f.request(fence.CredentialPassword)
	if err != nil {
		t.Fatal(err)
	}
	if f.svc.AlwaysOffered(ctx, h) {
		t.Error("Always offered on a Full sign-in profile")
	}
	if _, err := f.svc.AllowAlways(ctx, h, false); !errors.Is(err, ErrNoAlways) {
		t.Fatalf("Always on Full sign-in: %v", err)
	}
	if _, err := f.svc.Withdraw(ctx, h, ""); err != nil {
		t.Fatal(err)
	}

	// Made under the PIN policy, then not honoured.
	policy(profiles.PolicyPIN)
	f.svc.fills = nil
	f.chooseAlways(fence.CredentialPassword)
	if !f.fillsAtOnce("t1", fence.CredentialPassword) {
		t.Fatal("the standing approval doesn't fill")
	}
	policy(profiles.PolicySignIn)
	if f.fillsAtOnce("t1", fence.CredentialPassword) {
		t.Error("filled at once on a Full sign-in profile")
	}
	policy(profiles.PolicyPIN)
	reprompt(true)
	if f.fillsAtOnce("t1", fence.CredentialPassword) {
		t.Error("filled at once for a reprompting item")
	}
	reprompt(false)
	if !f.fillsAtOnce("t1", fence.CredentialPassword) {
		t.Error("not honoured once allowed again")
	}
}

// TestAlwaysForA2FACodeTakesASecondStep: Always for a 2FA code is taken
// only with an explicit confirmation, which the page asks for: a post
// without it records nothing and fills nothing.
func TestAlwaysForA2FACodeTakesASecondStep(t *testing.T) {
	f := newCredFixture(t, profiles.ModeVisual)
	ctx := context.Background()
	f.vault.item.HasTOTP = true
	f.page.set(func(s, after map[string]any) {
		s["active"] = map[string]any{"tag": "input", "type": "text", "autocomplete": "one-time-code", "editable": true, "max_length": 6, "rendered": true}
		after["active"] = map[string]any{"editable": true, "value_length": 6}
	})
	h, token, err := f.request(fence.CredentialTOTP)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.AllowAlways(ctx, h, false); !errors.Is(err, ErrConfirm) {
		t.Fatalf("unconfirmed: %v", err)
	}
	c := f.unlocked(token)
	r := f.answer(c, token, ChoiceAlways)
	if r.code != http.StatusOK || !strings.Contains(r.body, "This lets the agent finish a login without you.") ||
		!strings.Contains(r.body, `name="confirm" value="yes"`) || strings.Contains(r.body, "Filled") {
		t.Fatalf("the confirmation: %d %s", r.code, r.body)
	}
	if got, _ := f.svc.Get(ctx, h.ID); got.Choice != "" || got.Status != Pending || f.typedCount() != 0 || len(f.standing()) != 0 {
		t.Fatalf("an unconfirmed Always did something: %s %s, typed %d", got.Choice, got.Status, f.typedCount())
	}
	// Back on the approval, it still asks.
	if r := f.do(c, http.MethodGet, "/h/"+token, nil, nil); !strings.Contains(r.body, "Allow once") {
		t.Fatalf("after the confirmation: %s", r.body)
	}
	r = f.do(c, http.MethodPost, "/h/"+token+"/approve", url.Values{"choice": {"always"}, "confirm": {"yes"}}, nil)
	if r.code != http.StatusOK || !strings.Contains(r.body, "Filled") {
		t.Fatalf("confirmed: %d %s", r.code, r.body)
	}
	if list := f.standing(); len(list) != 1 || list[0].Field != fence.CredentialTOTP {
		t.Fatalf("standing approvals: %+v", list)
	}
	if !f.fillsAtOnce("t1", fence.CredentialTOTP) {
		t.Error("the 2FA code's standing approval doesn't fill")
	}
}

// TestAForgedAlwaysNeverGetsTheConfirmation: Always for a 2FA code
// posted without its confirmation where Always isn't offered (Full
// sign-in, an item that reprompts), or on an approval answered already,
// is refused as such, never shown the confirmation step.
func TestAForgedAlwaysNeverGetsTheConfirmation(t *testing.T) {
	ctx := context.Background()
	totp := func(f *credFixture) {
		f.vault.mu.Lock()
		f.vault.item.HasTOTP = true
		f.vault.mu.Unlock()
		f.page.set(func(s, after map[string]any) {
			s["active"] = map[string]any{"tag": "input", "type": "text", "autocomplete": "one-time-code", "editable": true, "max_length": 6, "rendered": true}
			after["active"] = map[string]any{"editable": true, "value_length": 6}
		})
	}
	confirmation := "This lets the agent finish a login without you."

	t.Run("an item that reprompts", func(t *testing.T) {
		f := newCredFixture(t, profiles.ModeVisual)
		totp(f)
		f.vault.mu.Lock()
		f.vault.item.Reprompt = true
		f.vault.mu.Unlock()
		h, token, err := f.request(fence.CredentialTOTP)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.AllowAlways(ctx, h, false); !errors.Is(err, ErrNoAlways) {
			t.Fatalf("unconfirmed: %v", err)
		}
		r := f.answer(f.unlocked(token), token, ChoiceAlways)
		if r.code != http.StatusConflict || strings.Contains(r.body, confirmation) {
			t.Fatalf("a forged Always: %d %s", r.code, r.body)
		}
		if got, _ := f.svc.Get(ctx, h.ID); got.Choice != "" || got.Status != Pending || f.typedCount() != 0 {
			t.Fatalf("after: %s %s, typed %d", got.Choice, got.Status, f.typedCount())
		}
	})

	t.Run("Full sign-in", func(t *testing.T) {
		f := newCredFixture(t, profiles.ModeVisual)
		totp(f)
		prof, err := f.m.Profiles().Get(ctx, "google")
		if err != nil {
			t.Fatal(err)
		}
		prof.HandoffPolicy = profiles.PolicySignIn
		if _, err := f.m.Profiles().Update(ctx, prof); err != nil {
			t.Fatal(err)
		}
		h, _, err := f.request(fence.CredentialTOTP)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.AllowAlways(ctx, h, false); !errors.Is(err, ErrNoAlways) {
			t.Fatalf("unconfirmed: %v", err)
		}
	})

	t.Run("answered already", func(t *testing.T) {
		f := newCredFixture(t, profiles.ModeVisual)
		totp(f)
		h, token, err := f.request(fence.CredentialTOTP)
		if err != nil {
			t.Fatal(err)
		}
		c := f.unlocked(token)
		if r := f.answer(c, token, ChoiceSelf); r.code != http.StatusSeeOther {
			t.Fatalf("I'll do it myself: %d %s", r.code, r.body)
		}
		cur, err := f.svc.Get(ctx, h.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.AllowAlways(ctx, cur, false); !errors.Is(err, ErrChosen) {
			t.Fatalf("unconfirmed, answered already: %v", err)
		}
		if r := f.answer(c, token, ChoiceAlways); r.code != http.StatusSeeOther || strings.Contains(r.body, confirmation) {
			t.Fatalf("a forged Always after I'll do it myself: %d %s", r.code, r.body)
		}
		if got, _ := f.svc.Get(ctx, h.ID); got.Choice != ChoiceSelf || f.typedCount() != 0 || len(f.standing()) != 0 {
			t.Fatalf("after: %s, typed %d", got.Choice, f.typedCount())
		}
	})
}

// TestAStandingFillChecksAgainBeforeTyping: the value is read first, out
// of any hold; then whatever may have changed is checked again, under
// the hold, before anything is typed: a page that moved (another site,
// or another path of the same one), a standing approval revoked or a
// token whose fills went off fill nothing and register nothing. A value
// that is typed is registered before the first key.
func TestAStandingFillChecksAgainBeforeTyping(t *testing.T) {
	for _, c := range []struct {
		name    string
		reading func(f *credFixture)
		note    string
	}{
		{"the page moved to another site", func(f *credFixture) {
			f.page.set(func(s, _ map[string]any) {
				s["doc"], s["origin"] = "https://evil.example/login", "https://evil.example"
				s["active"].(map[string]any)["form_origin"] = "https://evil.example"
			})
		}, "isn't for https://evil.example"},
		{"the page moved to another path", func(f *credFixture) {
			f.page.set(func(s, _ map[string]any) {
				s["doc"], s["path"] = "https://accounts.example.com/settings/security", "/settings/security"
			})
		}, "the page moved as the password was read"},
		{"the approval was revoked", func(f *credFixture) {
			_ = f.svc.RevokeStanding(context.Background(), "google", f.standing()[0].ID)
		}, "the standing approval was revoked"},
		{"the token's fills went off", func(f *credFixture) {
			f.page.mu.Lock()
			f.fills["t1"] = false
			f.page.mu.Unlock()
		}, "may no longer request logins"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newCredFixture(t, profiles.ModeVisual)
			f.chooseAlways(fence.CredentialPassword)
			f.svc.fills = nil
			typed := f.typedCount()
			secrets := f.m.SecretCount(f.sess.ID)
			f.vault.reading(func() { c.reading(f) })
			ans, err := f.ask(fence.CredentialPassword)
			if err != nil || ans.Standing == nil {
				t.Fatalf("%+v, %v", ans, err)
			}
			if got := *ans.Standing; got.Status != FillFailed || !strings.Contains(got.Note, c.note) {
				t.Fatalf("%+v", got)
			}
			if f.typedCount() != typed {
				t.Error("typed")
			}
			if f.m.SecretCount(f.sess.ID) != secrets {
				t.Error("registered a value that wasn't typed")
			}
			if hist := f.history(); hist[0].Approval != ApprovalStanding || hist[0].Outcome != FillFailed {
				t.Errorf("history: %+v", hist[0])
			}
			f.noLeaks(ans.Standing.Note)
		})
	}

	t.Run("registered before the first key", func(t *testing.T) {
		f := newCredFixture(t, profiles.ModeVisual)
		f.chooseAlways(fence.CredentialPassword)
		f.svc.fills = nil
		// A new password, so typing it registers one more secret.
		f.vault.mu.Lock()
		f.vault.password = "Another-Pa$$word-7"
		f.vault.mu.Unlock()
		f.page.set(func(_, after map[string]any) {
			after["active"] = map[string]any{"editable": true, "value_length": len("Another-Pa$$word-7")}
		})
		before := f.m.SecretCount(f.sess.ID)
		registered := -1
		f.page.mu.Lock()
		f.page.onType = func() { registered = f.m.SecretCount(f.sess.ID) }
		f.page.mu.Unlock()
		if ans, err := f.ask(fence.CredentialPassword); err != nil || ans.Standing == nil || ans.Standing.Status != Filled {
			t.Fatalf("%+v, %v", ans, err)
		}
		if registered != before+1 {
			t.Fatalf("%d secrets registered as typing began, %d before", registered, before)
		}
	})
}

// TestAFailedAlwaysFillMakesNoStandingApproval: only a fill that worked
// leaves a standing approval.
func TestAFailedAlwaysFillMakesNoStandingApproval(t *testing.T) {
	f := newCredFixture(t, profiles.ModeVisual)
	f.page.set(func(_, after map[string]any) {
		after["active"] = map[string]any{"editable": true, "value_length": len(credPassword) - 2}
	})
	h, r := f.chooseAlways(fence.CredentialPassword)
	if h.Status != FillFailed {
		t.Fatalf("status %s: %s", h.Status, r.body)
	}
	if list := f.standing(); len(list) != 0 {
		t.Fatalf("standing approvals after a failed fill: %+v", list)
	}
	if hist := f.history(); len(hist) != 1 || hist[0].Approval != ApprovalAlways || hist[0].Outcome != FillFailed {
		t.Fatalf("history: %+v", hist)
	}
	f.noLeaks(r.body)
}

// TestStandingApprovalsGo: a standing approval goes with its token
// (revoked, or its vault fills turned off: on again brings none back),
// its profile (deleted, its login unlinked or replaced), when the admin
// revokes it, and once unused for 90 days.
func TestStandingApprovalsGo(t *testing.T) {
	ctx := context.Background()
	count := func(f *credFixture, token string) int {
		var n int
		if err := f.svc.db.QueryRow(`SELECT count(*) FROM vault_standing_approvals WHERE token_id = ?`, token).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// fixture has a standing approval for t1 and one for t2.
	fixture := func(t *testing.T) *credFixture {
		f := newCredFixture(t, profiles.ModeVisual)
		for _, tok := range []string{"t1", "t2"} {
			if saved, err := f.svc.saveStanding(ctx, scope{tokenID: tok, profile: "google", itemID: itemID, origin: "https://accounts.example.com",
				path: "/login", field: fence.CredentialPassword, mode: profiles.ModeVisual}); err != nil || !saved {
				t.Fatal(saved, err)
			}
		}
		return f
	}
	for _, c := range []struct {
		name   string
		do     func(f *credFixture)
		t1, t2 int
	}{
		{"the token revoked", func(f *credFixture) {
			if err := auth.NewTokens(f.svc.db).Revoke(ctx, "t1"); err != nil {
				t.Fatal(err)
			}
		}, 0, 1},
		{"the token's vault fills off, then on", func(f *credFixture) {
			tokens := auth.NewTokens(f.svc.db)
			if err := tokens.SetVaultFills(ctx, "t1", false); err != nil {
				t.Fatal(err)
			}
			if err := tokens.SetVaultFills(ctx, "t1", true); err != nil {
				t.Fatal(err)
			}
		}, 0, 1},
		{"the token's vault fills left on", func(f *credFixture) {
			if err := auth.NewTokens(f.svc.db).SetVaultFills(ctx, "t1", true); err != nil {
				t.Fatal(err)
			}
		}, 1, 1},
		{"the profile deleted", func(f *credFixture) {
			f.svc.recordFill(ctx, FillRecord{Profile: "google", Agent: "claude", Item: "Example account", Origin: "https://accounts.example.com",
				Field: fence.CredentialPassword, Mode: profiles.ModeVisual, Approval: ApprovalOnce, Outcome: Filled})
			if err := f.m.Profiles().Delete(ctx, "google"); err != nil {
				t.Fatal(err)
			}
			if n := strings.Count(f.dump("vault_fill_history"), "\n"); n != 0 {
				t.Errorf("a deleted profile's fill history: %d entries", n)
			}
		}, 0, 0},
		{"the login unlinked", func(f *credFixture) {
			if err := f.m.Profiles().Unlink(ctx, "google"); err != nil {
				t.Fatal(err)
			}
		}, 0, 0},
		{"another item linked", func(f *credFixture) {
			if err := f.m.Profiles().SetLogin(ctx, "google", profiles.Login{ItemID: "another-item", Label: "work"}); err != nil {
				t.Fatal(err)
			}
		}, 0, 0},
		{"the same item linked again", func(f *credFixture) {
			if err := f.m.Profiles().SetLogin(ctx, "google", profiles.Login{ItemID: itemID, Label: "renamed"}); err != nil {
				t.Fatal(err)
			}
		}, 1, 1},
		{"revoked by the admin", func(f *credFixture) {
			var id string
			for _, a := range f.standing() {
				if a.TokenID == "t1" {
					id = a.ID
				}
			}
			if err := f.svc.RevokeStanding(ctx, "github", id); !errors.Is(err, ErrNotFound) {
				t.Errorf("revoked through another profile: %v", err)
			}
			if err := f.svc.RevokeStanding(ctx, "google", id); err != nil {
				t.Fatal(err)
			}
			if err := f.svc.RevokeStanding(ctx, "google", id); !errors.Is(err, ErrNotFound) {
				t.Errorf("revoked twice: %v", err)
			}
		}, 0, 1},
		{"89 days unused", func(f *credFixture) {
			f.svc.now = func() time.Time { return time.Now().Add(89 * 24 * time.Hour) }
			f.svc.pruneVault(ctx)
		}, 1, 1},
		{"90 days unused, swept", func(f *credFixture) {
			f.svc.now = func() time.Time { return time.Now().Add(StandingLife + time.Minute) }
			if len(f.standing()) != 0 {
				t.Error("listed past its 90 days")
			}
			f.svc.pruneVault(ctx)
		}, 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := fixture(t)
			c.do(f)
			if n1, n2 := count(f, "t1"), count(f, "t2"); n1 != c.t1 || n2 != c.t2 {
				t.Fatalf("left: t1 %d (want %d), t2 %d (want %d)", n1, c.t1, n2, c.t2)
			}
		})
	}

	// One past its 90 days asks, and is deleted as it does.
	t.Run("90 days unused, asked for", func(t *testing.T) {
		f := fixture(t)
		f.svc.now = func() time.Time { return time.Now().Add(StandingLife + time.Minute) }
		if f.fillsAtOnce("t1", fence.CredentialPassword) {
			t.Fatal("filled past its 90 days")
		}
		if count(f, "t1") != 0 {
			t.Error("not deleted as it was asked for")
		}
	})
}

// TestFillHistory: every fill and every answer a person gave is kept 30
// days, never a value; an approval nobody answered isn't.
func TestFillHistory(t *testing.T) {
	f := newCredFixture(t, profiles.ModeAPI)
	ctx := context.Background()
	start := time.Now()
	step := 0
	f.svc.now = func() time.Time { return start.Add(time.Duration(step) * time.Minute) }
	answer := func(c Choice) {
		f.svc.fills = nil
		h, token, err := f.request(fence.CredentialPassword)
		if err != nil {
			t.Fatal(err)
		}
		cl := f.unlocked(token)
		f.answer(cl, token, c)
		if c == ChoiceSelf {
			f.do(cl, http.MethodPost, "/h/"+token+"/finish", url.Values{"status": {"cant"}}, nil)
		}
		if _, err := f.settled(h.ID); err != nil {
			t.Fatal(err)
		}
		step++
	}
	answer(ChoiceAllow)
	answer(ChoiceNo)
	answer(ChoiceSelf)
	f.page.set(func(_, after map[string]any) { after["active"] = map[string]any{"editable": true, "value_length": 3} })
	answer(ChoiceAllow)
	// Withdrawn, and expired: nobody answered.
	h, _, err := f.request(fence.CredentialPassword)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Withdraw(ctx, h, ""); err != nil {
		t.Fatal(err)
	}
	h, _, err = f.request(fence.CredentialPassword)
	if err != nil {
		t.Fatal(err)
	}
	step += 20
	if _, err := f.settled(h.ID); err != nil {
		t.Fatal(err)
	}

	hist := f.history()
	want := []struct {
		a Approval
		o Status
	}{{ApprovalOnce, FillFailed}, {ApprovalSelf, Cant}, {ApprovalRefused, Refused}, {ApprovalOnce, Filled}}
	if len(hist) != len(want) {
		t.Fatalf("history: %+v", hist)
	}
	for i, w := range want {
		e := hist[i]
		if e.Approval != w.a || e.Outcome != w.o || e.Agent != "claude" || e.Item != "Example account" || e.Origin != "https://accounts.example.com" ||
			e.Mode != profiles.ModeAPI || e.Field != fence.CredentialPassword {
			t.Errorf("history[%d]: %+v, want %s %s", i, e, w.a, w.o)
		}
	}
	f.noLeaks()

	// Kept 30 days: the list stops showing them then, and the sweep
	// deletes them.
	f.svc.now = func() time.Time { return start.Add(HistoryLife + 30*time.Second) }
	if hist := f.history(); len(hist) != 3 {
		t.Errorf("after 30 days, the first one's gone: %d left", len(hist))
	}
	f.svc.now = func() time.Time { return start.Add(HistoryLife + time.Hour) }
	f.svc.pruneVault(ctx)
	if n := strings.Count(f.dump("vault_fill_history"), "\n"); n != 0 {
		t.Errorf("%d entries left after the sweep", n)
	}
}
