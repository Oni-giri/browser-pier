package handoff

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/fence"
	"github.com/Oni-giri/browser-pier/internal/profiles"
)

// resetLimit sets the profile's fill rate limit aside.
func (f *credFixture) resetLimit() {
	f.svc.fillsMu.Lock()
	f.svc.fills = nil
	f.svc.fillsMu.Unlock()
}

// typing makes typing (/input/secret) wait until the returned func is
// called, and returns a channel closed as the first value starts to be
// typed.
func (f *credFixture) typing() (started <-chan struct{}, letGo func()) {
	in, gate := make(chan struct{}), make(chan struct{})
	var once, done sync.Once
	f.page.mu.Lock()
	f.page.onType = func() {
		once.Do(func() { close(in) })
		<-gate
	}
	f.page.mu.Unlock()
	letGo = func() { done.Do(func() { close(gate) }) }
	f.t.Cleanup(letGo)
	return in, letGo
}

// TestOneStandingFillAtATime: while a standing fill types into a
// browser, another request for the same browser is refused with 409, and
// a standing fill that finds the browser held as its value was read
// types nothing and answers 409 too, recording nothing.
func TestOneStandingFillAtATime(t *testing.T) {
	t.Run("a second request as the first types", func(t *testing.T) {
		f := newCredFixture(t, profiles.ModeVisual)
		f.chooseAlways(fence.CredentialPassword)
		f.resetLimit()
		typed := f.typedCount()
		started, letGo := f.typing()
		first := make(chan error, 1)
		go func() {
			ans, err := f.ask(fence.CredentialPassword)
			if err == nil && (ans.Standing == nil || ans.Standing.Status != Filled) {
				err = errors.New("the first fill didn't fill")
			}
			first <- err
		}()
		<-started
		f.resetLimit()
		_, err := f.ask(fence.CredentialPassword)
		var fe *FillError
		if !errors.As(err, &fe) || fe.Status != http.StatusConflict {
			t.Fatalf("a second fill as the first typed: %v", err)
		}
		letGo()
		if err := <-first; err != nil {
			t.Fatal(err)
		}
		if n := f.typedCount() - typed; n != 1 {
			t.Fatalf("%d values typed, want 1", n)
		}
	})

	t.Run("the browser held as the value was read", func(t *testing.T) {
		f := newCredFixture(t, profiles.ModeVisual)
		f.chooseAlways(fence.CredentialPassword)
		f.resetLimit()
		typed, secrets, hist := f.typedCount(), f.m.SecretCount(f.sess.ID), len(f.history())
		var release func()
		f.vault.reading(func() {
			r, err := f.m.FillHold(f.sess.ID)
			if err != nil {
				t.Errorf("FillHold: %v", err)
				return
			}
			release = r
		})
		_, err := f.ask(fence.CredentialPassword)
		if release != nil {
			release()
		}
		var fe *FillError
		if !errors.As(err, &fe) || fe.Status != http.StatusConflict {
			t.Fatalf("a standing fill into a held browser: %v", err)
		}
		if f.typedCount() != typed || f.m.SecretCount(f.sess.ID) != secrets {
			t.Error("typed or registered a value")
		}
		if len(f.history()) != hist {
			t.Error("a fill that never began is in the history")
		}
		f.noLeaks(err.Error())
	})
}

// TestFillsAreStoppedBeforeTheHoldIsLetGo: when a fill stops fills into
// the browser (the page moved to another site as it typed), the stop is
// on before its hold is let go, so no other fill can take the browser
// in between.
func TestFillsAreStoppedBeforeTheHoldIsLetGo(t *testing.T) {
	moved := func(f *credFixture) {
		f.page.set(func(_, after map[string]any) {
			clear(after)
			after["origin"], after["doc"] = "https://evil.example", "https://evil.example/"
			after["active"] = map[string]any{"editable": true, "value_length": 3}
		})
	}
	// next reports whether fills were stopped as the fill that typed
	// let its hold go: the last hold let go.
	next := func(f *credFixture) func() bool {
		var mu sync.Mutex
		var typed, locked bool
		f.page.mu.Lock()
		f.page.onType = func() {
			mu.Lock()
			typed = true
			mu.Unlock()
		}
		f.page.mu.Unlock()
		f.svc.onLetGo = func(id string) {
			mu.Lock()
			defer mu.Unlock()
			if typed {
				locked = f.m.FillsLocked(id)
			}
		}
		return func() bool {
			mu.Lock()
			defer mu.Unlock()
			return typed && locked
		}
	}

	t.Run("allowed once", func(t *testing.T) {
		f := newCredFixture(t, profiles.ModeVisual)
		h, token, err := f.request(fence.CredentialPassword)
		if err != nil {
			t.Fatal(err)
		}
		moved(f)
		locked := next(f)
		f.answer(f.unlocked(token), token, ChoiceAllow)
		if got, _ := f.settled(h.ID); got.Status != FillFailed {
			t.Fatalf("status %s", got.Status)
		}
		if !locked() {
			t.Fatal("fills were still on as the hold was let go")
		}
	})

	t.Run("standing approval", func(t *testing.T) {
		f := newCredFixture(t, profiles.ModeVisual)
		f.chooseAlways(fence.CredentialPassword)
		f.resetLimit()
		moved(f)
		locked := next(f)
		ans, err := f.ask(fence.CredentialPassword)
		if err != nil || ans.Standing == nil || ans.Standing.Status != FillFailed {
			t.Fatalf("%+v, %v", ans, err)
		}
		if !locked() {
			t.Fatal("fills were still on as the hold was let go")
		}
	})
}

// TestAlwaysSavesNothingTheAdminEndedAsItFilled: Always makes its
// standing approval only if, as it is saved, the token's vault fills are
// still on, the profile's login is still the item and its policy isn't
// Full sign-in. Any of them changed as BrowserPier typed leaves no
// standing approval (one saved after the change's own deletion would
// outlive it), and the fill is recorded as allowed once.
func TestAlwaysSavesNothingTheAdminEndedAsItFilled(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name   string
		change func(f *credFixture) error
	}{
		{"the token's vault fills turned off", func(f *credFixture) error {
			return auth.NewTokens(f.svc.db).SetVaultFills(ctx, "t1", false)
		}},
		{"the login unlinked", func(f *credFixture) error {
			return f.m.Profiles().Unlink(ctx, "google")
		}},
		{"another item linked", func(f *credFixture) error {
			return f.m.Profiles().SetLogin(ctx, "google", profiles.Login{ItemID: "another-item", Label: "work"})
		}},
		{"the profile raised to Full sign-in", func(f *credFixture) error {
			prof, err := f.m.Profiles().Get(ctx, "google")
			if err != nil {
				return err
			}
			prof.HandoffPolicy = profiles.PolicySignIn
			_, err = f.m.Profiles().Update(ctx, prof)
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newCredFixture(t, profiles.ModeVisual)
			f.page.mu.Lock()
			f.page.onType = func() {
				if err := c.change(f); err != nil {
					t.Error(err)
				}
			}
			f.page.mu.Unlock()
			h, r := f.chooseAlways(fence.CredentialPassword)
			if h.Status != Filled {
				t.Fatalf("status %s: %s", h.Status, r.body)
			}
			if list := f.standing(); len(list) != 0 {
				t.Fatalf("a standing approval saved after the change: %+v", list)
			}
			if n := strings.Count(f.dump("vault_standing_approvals"), "\n"); n != 0 {
				t.Fatalf("%d standing approvals in the database", n)
			}
			if hist := f.history(); len(hist) != 1 || hist[0].Approval != ApprovalOnce || hist[0].Outcome != Filled {
				t.Fatalf("history: %+v", hist)
			}
			var logged bool
			for _, a := range f.m.Activity(f.sess.ID) {
				logged = logged || a.What == "Filled the password (allowed once)"
			}
			if !logged {
				t.Errorf("activity: %+v", f.m.Activity(f.sess.ID))
			}
			f.noLeaks(r.body)
		})
	}

	// saveStanding itself, each of the three missing in turn.
	t.Run("saveStanding", func(t *testing.T) {
		for _, c := range []struct {
			name string
			sc   func(sc scope) scope
			prep func(f *credFixture)
		}{
			{"all there", nil, nil},
			{"vault fills off", nil, func(f *credFixture) {
				if _, err := f.svc.db.Exec(`UPDATE agent_tokens SET vault_fills = 0 WHERE id = 't1'`); err != nil {
					t.Fatal(err)
				}
			}},
			{"no such token", func(sc scope) scope { sc.tokenID = "t9"; return sc }, nil},
			{"another item", func(sc scope) scope { sc.itemID = "another-item"; return sc }, nil},
			{"Full sign-in", nil, func(f *credFixture) {
				if _, err := f.svc.db.Exec(`UPDATE profiles SET handoff_policy = ? WHERE name = 'google'`, profiles.PolicySignIn); err != nil {
					t.Fatal(err)
				}
			}},
		} {
			t.Run(c.name, func(t *testing.T) {
				f := newCredFixture(t, profiles.ModeVisual)
				sc := scope{tokenID: "t1", profile: "google", itemID: itemID, origin: "https://accounts.example.com",
					path: "/login", field: fence.CredentialPassword, mode: profiles.ModeVisual}
				if c.sc != nil {
					sc = c.sc(sc)
				}
				if c.prep != nil {
					c.prep(f)
				}
				saved, err := f.svc.saveStanding(ctx, sc)
				if err != nil {
					t.Fatal(err)
				}
				want := c.sc == nil && c.prep == nil
				n := strings.Count(f.dump("vault_standing_approvals"), "\n")
				if saved != want || (n == 1) != want {
					t.Fatalf("saved %t, %d rows; want %t", saved, n, want)
				}
			})
		}
	})
}

// TestAFillChecksTheTokenAgainUnderTheHold: a token whose vault fills
// go off as the value is read (a 2FA code's wait for the next step)
// types nothing: the approval is cancelled.
func TestAFillChecksTheTokenAgainUnderTheHold(t *testing.T) {
	f := newCredFixture(t, profiles.ModeVisual)
	f.vault.item.HasTOTP = true
	f.page.set(func(s, after map[string]any) {
		s["active"] = map[string]any{"tag": "input", "type": "text", "autocomplete": "one-time-code", "editable": true, "max_length": 6, "rendered": true}
		after["active"] = map[string]any{"editable": true, "value_length": 6}
	})
	h, token, err := f.request(fence.CredentialTOTP)
	if err != nil {
		t.Fatal(err)
	}
	secrets := f.m.SecretCount(f.sess.ID)
	f.vault.reading(func() {
		f.page.mu.Lock()
		f.fills["t1"] = false
		f.page.mu.Unlock()
	})
	f.answer(f.unlocked(token), token, ChoiceAllow)
	got, err := f.settled(h.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != Cancelled || !strings.Contains(got.Note, "may no longer request logins") {
		t.Fatalf("status %s: %s", got.Status, got.Note)
	}
	if f.typedCount() != 0 || f.m.SecretCount(f.sess.ID) != secrets {
		t.Error("typed or registered the code")
	}
}

// TestCloseWaitsForAStandingFill: a standing fill under way is counted
// as an end is: Close waits for it, and once closing none starts
// (ErrClosing).
func TestCloseWaitsForAStandingFill(t *testing.T) {
	f := newCredFixture(t, profiles.ModeVisual)
	f.chooseAlways(fence.CredentialPassword)
	f.resetLimit()
	in, gate := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.vault.reading(func() {
		once.Do(func() { close(in) })
		<-gate
	})
	asked := make(chan error, 1)
	go func() {
		_, err := f.ask(fence.CredentialPassword)
		asked <- err
	}()
	<-in
	closed := make(chan struct{})
	go func() { f.svc.Close(); close(closed) }()
	select {
	case <-closed:
		t.Fatal("Close returned while a standing fill was under way")
	case <-time.After(200 * time.Millisecond):
	}
	close(gate)
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Close didn't return once the fill ended")
	}
	if err := <-asked; err != nil {
		t.Fatalf("the fill under way: %v", err)
	}
	f.vault.reading(nil)
	f.resetLimit()
	if _, err := f.ask(fence.CredentialPassword); !errors.Is(err, ErrClosing) {
		t.Fatalf("a standing fill once closing: %v", err)
	}
}
