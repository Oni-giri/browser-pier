package handoff

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
	"github.com/Oni-giri/browser-pier/internal/fence"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
	"github.com/Oni-giri/browser-pier/internal/vault"
)

// credPassword is the linked login's password: a canary that must never
// show anywhere but in what is typed.
const credPassword = "C4nary-Pa$$word!"

const itemID = "aaaaaaaa-0000-4000-8000-000000000001"

// fakeVault is the vault, with one login.
type fakeVault struct {
	mu   sync.Mutex
	item vault.ItemSummary
	err  error
	// password, if set, is the password instead of credPassword.
	password string
	// onSecret, if set, runs as a value is read, before it is returned.
	onSecret func()
}

// reading sets onSecret.
func (v *fakeVault) reading(f func()) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.onSecret = f
}

func (v *fakeVault) Configured(context.Context) bool { return true }

func (v *fakeVault) Summary(_ context.Context, id string) (vault.ItemSummary, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.err != nil {
		return vault.ItemSummary{}, v.err
	}
	if id != v.item.ID {
		return vault.ItemSummary{}, vault.ErrUnavailable
	}
	return v.item, nil
}

func (v *fakeVault) GetSecret(_ context.Context, id string, field vault.Field) (string, error) {
	v.mu.Lock()
	on := v.onSecret
	v.mu.Unlock()
	if on != nil {
		on()
	}
	switch field {
	case vault.FieldUsername:
		return "ada@example.com", nil
	case vault.FieldPassword:
		v.mu.Lock()
		defer v.mu.Unlock()
		if v.password != "" {
			return v.password, nil
		}
		return credPassword, nil
	}
	return "JBSWY3DPEHPK3PXP", nil
}

// fakePage is the browser's one tab: what a check reads of it, and what
// the check after typing reads.
type fakePage struct {
	mu     sync.Mutex
	state  map[string]any
	after  map[string]any
	input  []string // Input.* calls' params
	typed  []string // /input/secret bodies
	secret int      // /input/secret's status
	// onType, if set, runs as /input/secret is asked to type.
	onType func()
}

func (p *fakePage) set(change func(state, after map[string]any)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change(p.state, p.after)
}

func (p *fakePage) handle(m cdptest.Message) (any, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch m.Method {
	case "Target.getTargets":
		return map[string]any{"targetInfos": []map[string]any{{"targetId": "tab1", "type": "page", "url": p.state["doc"]}}}, nil
	case "Target.attachToTarget":
		return map[string]any{"sessionId": "S-tab1"}, nil
	case "Page.getFrameTree":
		return map[string]any{"frameTree": map[string]any{"frame": map[string]any{"id": "F", "loaderId": "L"}}}, nil
	case "Page.createIsolatedWorld":
		return map[string]any{"executionContextId": 7}, nil
	case "Runtime.evaluate":
		return map[string]any{"result": map[string]any{"type": "object", "objectId": "g"}}, nil
	case "Runtime.callFunctionOn":
		var c struct{ FunctionDeclaration string }
		_ = json.Unmarshal(m.Params, &c)
		var v any = p.after
		switch {
		case strings.Contains(c.FunctionDeclaration, ").active"):
			v = p.state["active"]
		case strings.Contains(c.FunctionDeclaration, "visibilityState"):
			v = p.state
		}
		return map[string]any{"result": map[string]any{"type": "object", "value": v}}, nil
	case "Input.dispatchKeyEvent", "Input.insertText":
		p.input = append(p.input, m.Method+" "+string(m.Params))
		return map[string]any{}, nil
	}
	return map[string]any{}, nil
}

// credFixture is a handoff fixture whose profile has a login linked, its
// browser started after the link, on a login page whose password field
// has the focus, and a vault.
type credFixture struct {
	*fixture
	page  *fakePage
	vault *fakeVault
	sess  sessions.Session
	log   *bytes.Buffer
	fills map[string]bool // the tokens' vault fills switch
}

func newCredFixture(t *testing.T, mode profiles.Mode) *credFixture {
	t.Helper()
	f := newFixture(t, profiles.PolicyLink, auth.WebOptions{})
	ctx := context.Background()
	if err := f.m.Profiles().SetLogin(ctx, "google", profiles.Login{ItemID: itemID, Label: "work"}); err != nil {
		t.Fatal(err)
	}
	page := &fakePage{secret: http.StatusNoContent,
		state: map[string]any{"doc": "https://accounts.example.com/login", "origin": "https://accounts.example.com", "path": "/login",
			"visible": true, "focused": true,
			"active": map[string]any{"tag": "input", "type": "password", "autocomplete": "current-password", "editable": true,
				"max_length": -1, "rendered": true, "form_origin": "https://accounts.example.com", "value_length": 0}},
		after: map[string]any{"origin": "https://accounts.example.com", "doc": "https://accounts.example.com/login",
			"active": map[string]any{"editable": true, "value_length": len(credPassword)}},
	}
	f.cdp.SetHandler(page.handle)
	inner := f.rt.Control
	mux := http.NewServeMux()
	mux.HandleFunc("POST /input/secret", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		page.mu.Lock()
		page.typed = append(page.typed, string(b))
		status, on := page.secret, page.onType
		page.mu.Unlock()
		if on != nil {
			on()
		}
		w.WriteHeader(status)
	})
	mux.Handle("/", inner)
	f.rt.Control = mux
	s, _, err := f.m.StartWith(ctx, "google", sessions.StartOptions{Mode: mode})
	if err != nil {
		t.Fatal(err)
	}
	if !s.PasswordManagerDisabled {
		t.Fatal("the session doesn't have the password manager off")
	}
	v := &fakeVault{item: vault.ItemSummary{ID: itemID, Name: "Example account", URIs: []vault.URI{{Value: "https://accounts.example.com"}},
		HasUsername: true, HasPassword: true}}
	// The agent's tokens, as standing approvals need them: t1 asks, t2
	// is another agent.
	for _, id := range []string{"t1", "t2"} {
		if _, err := f.svc.db.Exec(`INSERT INTO agent_tokens (id, name, hash, hint, all_profiles, vault_fills, created_at) VALUES (?, ?, ?, 'xxxx', 1, 1, 0)`,
			id, map[string]string{"t1": "claude", "t2": "other-bot"}[id], "hash-"+id); err != nil {
			t.Fatal(err)
		}
	}
	cf := &credFixture{fixture: f, page: page, vault: v, sess: s, log: &bytes.Buffer{}, fills: map[string]bool{"t1": true, "t2": true}}
	f.svc.log = slog.New(slog.NewTextHandler(cf.log, nil))
	f.svc.SetCredentials(v, func(_ context.Context, id string) (bool, error) {
		cf.page.mu.Lock()
		defer cf.page.mu.Unlock()
		return cf.fills[id], nil
	})
	return cf
}

// request asks for field to be filled as token t1 ("claude"), expecting
// an approval to be opened.
func (f *credFixture) request(field fence.CredentialKind) (Handoff, string, error) {
	f.t.Helper()
	ans, err := f.ask(field)
	if ans.Standing != nil {
		f.t.Fatalf("filled under a standing approval: %+v", *ans.Standing)
	}
	return ans.Handoff, ans.Token, err
}

// ask asks for field to be filled as token t1 ("claude").
func (f *credFixture) ask(field fence.CredentialKind) (CredentialAnswer, error) {
	return f.svc.RequestCredential(context.Background(), CredentialRequest{SessionID: f.sess.ID, TokenID: "t1", Agent: "claude", Field: field, PINSet: true})
}

// unlocked opens the approval's link in a browser, past its PIN.
func (f *credFixture) unlocked(token string) *http.Client {
	f.t.Helper()
	c := browser()
	if r := f.do(c, http.MethodPost, "/h/"+token+"/pin", url.Values{"pin": {"4821"}}, nil); r.code != http.StatusSeeOther {
		f.t.Fatalf("PIN: %d %s", r.code, r.body)
	}
	return c
}

func (f *credFixture) answer(c *http.Client, token string, choice Choice) reply {
	f.t.Helper()
	return f.do(c, http.MethodPost, "/h/"+token+"/approve", url.Values{"choice": {string(choice)}}, nil)
}

func (f *credFixture) noLeaks(where ...string) {
	f.t.Helper()
	var all []string
	rows, err := f.svc.db.Query(`SELECT ` + columns + ` FROM handoffs`)
	if err != nil {
		f.t.Fatal(err)
	}
	for rows.Next() {
		h, _ := scan(rows)
		all = append(all, h.Detail, h.Note, h.Origin)
	}
	_ = rows.Close()
	for _, a := range f.m.Activity(f.sess.ID) {
		all = append(all, a.What, a.Origin)
	}
	all = append(all, f.dump("vault_standing_approvals"), f.dump("vault_fill_history"))
	all = append(all, f.log.String())
	all = append(all, where...)
	for _, s := range all {
		if strings.Contains(s, credPassword) || strings.Contains(s, "C4nary") {
			f.t.Errorf("the password leaked: %q", s)
		}
	}
}

func TestCredentialReasonIsBrowserPiersOnly(t *testing.T) {
	f := newFixture(t, profiles.PolicyPIN, auth.WebOptions{})
	s := f.running()
	if _, _, err := f.svc.Open(context.Background(), Request{SessionID: s.ID, Agent: "claude", Reason: Credential}); !errors.Is(err, ErrBadReason) {
		t.Fatalf("an agent's credential handoff: %v", err)
	}
}

func TestRequestCredentialChecksThePageFirst(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(f *credFixture)
		field  fence.CredentialKind
		want   string
	}{
		{"a username asked, a password field focused", nil, fence.CredentialUsername, "doesn't look like a username field"},
		{"no TOTP on the login", nil, fence.CredentialTOTP, "has no 2FA code"},
		{"another site", func(f *credFixture) {
			f.page.set(func(s, _ map[string]any) {
				s["doc"], s["origin"] = "https://evil.example/login", "https://evil.example"
				s["active"].(map[string]any)["form_origin"] = "https://evil.example"
			})
		}, fence.CredentialPassword, "isn't for https://evil.example"},
		{"a form posting elsewhere", func(f *credFixture) {
			f.page.set(func(s, _ map[string]any) { s["active"].(map[string]any)["form_origin"] = "https://collect.example" })
		}, fence.CredentialPassword, "posts to https://collect.example"},
		{"a frame", func(f *credFixture) {
			f.page.set(func(s, _ map[string]any) { s["active"].(map[string]any)["in_iframe"] = true })
		}, fence.CredentialPassword, "in a frame"},
		{"an opaque origin", func(f *credFixture) { f.page.set(func(s, _ map[string]any) { s["origin"] = "null" }) }, fence.CredentialPassword, "no origin"},
		{"the address bar has the keyboard", func(f *credFixture) { f.page.set(func(s, _ map[string]any) { s["focused"] = false }) }, fence.CredentialPassword, "no page has the keyboard"},
		{"the login left the vault", func(f *credFixture) { f.vault.item.ID = "gone" }, fence.CredentialPassword, "no longer in the vault"},
		{"the vault unreachable", func(f *credFixture) { f.vault.err = errors.New("dial tcp: secret detail") }, fence.CredentialPassword, "couldn't be reached"},
		{"fills locked", func(f *credFixture) { f.m.LockFills(f.sess.ID) }, fence.CredentialPassword, "fills are stopped"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newCredFixture(t, profiles.ModeVisual)
			if c.change != nil {
				c.change(f)
			}
			_, _, err := f.request(c.field)
			var fe *FillError
			if !errors.As(err, &fe) || !strings.Contains(fe.Msg, c.want) || fe.Status < 400 {
				t.Fatalf("refusal %v, want one saying %q", err, c.want)
			}
			if strings.Contains(fe.Msg, "secret detail") {
				t.Errorf("the vault's own error reached the agent: %s", fe.Msg)
			}
			if s, _ := f.m.Live("google"); s.State != sessions.Running {
				t.Errorf("session %s after a refusal", s.State)
			}
			f.noLeaks(fe.Msg)
		})
	}
}

func TestRequestCredentialNeedsABrowserStartedWithTheLogin(t *testing.T) {
	f := newFixture(t, profiles.PolicyPIN, auth.WebOptions{})
	s := f.running() // before the link
	if err := f.m.Profiles().SetLogin(context.Background(), "google", profiles.Login{ItemID: itemID, Label: "work"}); err != nil {
		t.Fatal(err)
	}
	f.svc.SetCredentials(&fakeVault{item: vault.ItemSummary{ID: itemID, HasPassword: true}}, func(context.Context, string) (bool, error) { return true, nil })
	_, err := f.svc.RequestCredential(context.Background(), CredentialRequest{SessionID: s.ID, TokenID: "t1", Agent: "claude", Field: fence.CredentialPassword, PINSet: true})
	var fe *FillError
	if !errors.As(err, &fe) || fe.Status != http.StatusConflict || !strings.Contains(fe.Msg, "restart the browser") {
		t.Fatalf("%v", err)
	}
}

func TestFillRequestsAreRateLimitedRefusalsIncluded(t *testing.T) {
	f := newCredFixture(t, profiles.ModeVisual)
	for i := range fillLimit {
		if _, _, err := f.request(fence.CredentialUsername); err == nil || strings.Contains(err.Error(), "too many") {
			t.Fatalf("request %d: %v", i+1, err)
		}
	}
	_, _, err := f.request(fence.CredentialPassword)
	var fe *FillError
	if !errors.As(err, &fe) || fe.Status != http.StatusTooManyRequests {
		t.Fatalf("the 11th request: %v", err)
	}
	f.svc.now = func() time.Time { return time.Now().Add(fillWindow) }
	if _, _, err := f.request(fence.CredentialPassword); err != nil {
		t.Fatalf("after the window: %v", err)
	}
}

func TestCredentialApprovalIsNeverLinkOnly(t *testing.T) {
	f := newCredFixture(t, profiles.ModeVisual)
	h, token, err := f.request(fence.CredentialPassword)
	if err != nil {
		t.Fatal(err)
	}
	if h.Policy != profiles.PolicyPIN || h.Reason != Credential || h.Detail != "Fill the password for https://accounts.example.com" ||
		h.Origin != "https://accounts.example.com" || h.Field != fence.CredentialPassword || h.TokenID != "t1" || h.ItemID != itemID {
		t.Fatalf("approval %+v", h)
	}
	if s, _ := f.m.Live("google"); s.State != sessions.NeedsHelp {
		t.Fatalf("session %s while the approval is open", s.State)
	}
	// Opening the link asks for the PIN, gives nothing.
	if r := f.do(browser(), http.MethodGet, "/h/"+token, nil, nil); r.code != http.StatusOK || !strings.Contains(r.body, `name="pin"`) {
		t.Fatalf("link-only? %d", r.code)
	}
	if _, err := f.svc.Withdraw(context.Background(), h, ""); err != nil {
		t.Fatal(err)
	}

	// No PIN set: the admin's sign-in. And require raises, never lowers.
	ans, err := f.svc.RequestCredential(context.Background(), CredentialRequest{SessionID: f.sess.ID, TokenID: "t1", Agent: "claude",
		Field: fence.CredentialPassword, Require: profiles.PolicyLink, PINSet: false})
	h = ans.Handoff
	if err != nil || h.Policy != profiles.PolicySignIn {
		t.Fatalf("no PIN: %+v, %v", h, err)
	}
	if _, err := f.svc.Withdraw(context.Background(), h, ""); err != nil {
		t.Fatal(err)
	}
	ans, err = f.svc.RequestCredential(context.Background(), CredentialRequest{SessionID: f.sess.ID, TokenID: "t1", Agent: "claude",
		Field: fence.CredentialPassword, Require: profiles.PolicySignIn, PINSet: true})
	h = ans.Handoff
	if err != nil || h.Policy != profiles.PolicySignIn {
		t.Fatalf("require signin: %+v, %v", h, err)
	}
}

func TestOpeningTheApprovalGivesNoControl(t *testing.T) {
	f := newCredFixture(t, profiles.ModeAPI)
	_, token, err := f.request(fence.CredentialPassword)
	if err != nil {
		t.Fatal(err)
	}
	c := f.unlocked(token)
	r := f.do(c, http.MethodGet, "/h/"+token, nil, nil)
	for _, want := range []string{"Allow once", "I'll do it myself", ">No<", "https://accounts.example.com", "Example account", "work",
		"In API mode the agent's own browser connection could still read what's typed"} {
		if !strings.Contains(r.body, want) {
			t.Errorf("the approval page lacks %q", want)
		}
	}
	if strings.Contains(r.body, "/login") || strings.Contains(r.body, "data-offer") {
		t.Error("the approval page shows the path, or the live view")
	}
	// Once its time is up, the page asks how the approval ended.
	if !strings.Contains(r.body, `data-ending-status="/h/`+token+`/status"`) {
		t.Error("the approval page doesn't ask its status once its time is up")
	}
	for _, path := range []string{"/offer", "/ice", "/chooser"} {
		method := http.MethodGet
		if path == "/offer" {
			method = http.MethodPost
		}
		if r := f.do(c, method, "/h/"+token+path, nil, nil); r.code != http.StatusForbidden {
			t.Errorf("%s before an answer: %d", path, r.code)
		}
	}
	if r := f.do(c, http.MethodPost, "/h/"+token+"/finish", url.Values{"status": {"done"}}, nil); r.code != http.StatusSeeOther {
		t.Errorf("finish before an answer: %d", r.code)
	}
	if err := f.m.TakeControl(f.sess.ID, sessions.HandoffHolder("x")); err != nil {
		t.Fatalf("the admin's live view can still take it: %v", err)
	}
	// Another browser can't answer.
	if r := f.answer(browser(), token, ChoiceAllow); r.code != http.StatusForbidden {
		t.Errorf("an answer from another browser: %d", r.code)
	}
}

func TestAllowOnceFillsVisualMode(t *testing.T) {
	f := newCredFixture(t, profiles.ModeVisual)
	h, token, err := f.request(fence.CredentialPassword)
	if err != nil {
		t.Fatal(err)
	}
	c := f.unlocked(token)
	r := f.answer(c, token, ChoiceAllow)
	if r.code != http.StatusOK || !strings.Contains(r.body, "Filled") {
		t.Fatalf("allow once: %d %s", r.code, r.body)
	}
	got, err := f.svc.Get(context.Background(), h.ID)
	if err != nil || got.Status != Filled || got.Choice != ChoiceAllow {
		t.Fatalf("after: %+v, %v", got, err)
	}
	f.page.mu.Lock()
	typed := f.page.typed
	f.page.mu.Unlock()
	if len(typed) != 1 || typed[0] != `{"value":"`+credPassword+`"}` {
		t.Fatalf("typed %q", typed)
	}
	if f.m.SecretCount(f.sess.ID) != 1 {
		t.Error("the password isn't registered")
	}
	if s, _ := f.m.Live("google"); s.State != sessions.Running {
		t.Errorf("session %s after the fill", s.State)
	}
	var entry sessions.Activity
	for _, a := range f.m.Activity(f.sess.ID) {
		if a.What == "Filled the password (allowed once)" {
			entry = a
		}
	}
	if entry.Origin != "https://accounts.example.com" {
		t.Errorf("no fill entry with its origin: %+v", f.m.Activity(f.sess.ID))
	}
	// A second answer does nothing.
	if r := f.answer(c, token, ChoiceAllow); r.code == http.StatusOK && strings.Contains(r.body, "Allow once") {
		t.Error("answered twice")
	}
	f.noLeaks(r.body)
}

func TestAllowOnceFillsAPIMode(t *testing.T) {
	f := newCredFixture(t, profiles.ModeAPI)
	f.page.set(func(s, _ map[string]any) { s["focused"] = false }) // meaningless in API mode
	h, token, err := f.request(fence.CredentialPassword)
	if err != nil {
		t.Fatal(err)
	}
	f.answer(f.unlocked(token), token, ChoiceAllow)
	if got, _ := f.svc.Get(context.Background(), h.ID); got.Status != Filled {
		t.Fatalf("status %s: %s", got.Status, got.Note)
	}
	f.page.mu.Lock()
	defer f.page.mu.Unlock()
	if n := len(f.page.input); n != 3 || !strings.Contains(f.page.input[2], `Input.insertText {"text":"`+credPassword+`"}`) {
		t.Fatalf("input %q", f.page.input)
	}
}

func TestTheSecondCheckMustSeeTheSameOrigin(t *testing.T) {
	f := newCredFixture(t, profiles.ModeVisual)
	domain := vault.MatchDomain
	f.vault.item.URIs = []vault.URI{{Value: "https://example.com", Match: &domain}}
	h, token, err := f.request(fence.CredentialPassword)
	if err != nil {
		t.Fatal(err)
	}
	c := f.unlocked(token)
	// Another host of the same site, which the login is for too.
	f.page.set(func(s, _ map[string]any) {
		s["doc"], s["origin"] = "https://www.example.com/login", "https://www.example.com"
		s["active"].(map[string]any)["form_origin"] = ""
	})
	f.answer(c, token, ChoiceAllow)
	got, _ := f.svc.Get(context.Background(), h.ID)
	if got.Status != FillFailed || !strings.Contains(got.Note, "another site") {
		t.Fatalf("status %s: %s", got.Status, got.Note)
	}
	f.page.mu.Lock()
	defer f.page.mu.Unlock()
	if len(f.page.typed) != 0 {
		t.Fatal("typed after a failed check")
	}
	if f.m.SecretCount(f.sess.ID) != 0 {
		t.Error("registered without typing")
	}
}

// TestAllowOnceOwnsTheApprovalUntilItEnds: once the person allows the
// fill, neither the approval's time running out nor an admin handing it
// back ends it while BrowserPier fills: they join the fill's end.
func TestAllowOnceOwnsTheApprovalUntilItEnds(t *testing.T) {
	f := newCredFixture(t, profiles.ModeVisual)
	var late atomic.Int64
	f.svc.now = func() time.Time { return time.Now().Add(time.Duration(late.Load())) }
	h, _, err := f.request(fence.CredentialPassword)
	if err != nil {
		t.Fatal(err)
	}
	reading, goOn := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.vault.reading(func() {
		once.Do(func() { close(reading) })
		<-goOn
	})
	type answer struct {
		h   Handoff
		err error
	}
	allowed := make(chan answer, 1)
	go func() {
		got, err := f.svc.AllowOnce(context.Background(), h)
		allowed <- answer{got, err}
	}()
	<-reading

	// The approval's time is up while the vault is read: a read, the
	// sweep and an admin's Done, hand back all find its end under way.
	ctx := context.Background()
	late.Store(int64(Lifetime + time.Second))
	if got, err := f.svc.Get(ctx, h.ID); err != nil || got.Status != Pending {
		t.Fatalf("read during the fill: %s, %v", got.Status, err)
	}
	f.svc.sweep(ctx)
	fctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	got, err := f.svc.Finish(fctx, h, Done, "")
	cancel()
	if !errors.Is(err, ErrHandingBack) || got.Status != Pending {
		t.Fatalf("Finish during the fill: %s, %v", got.Status, err)
	}
	if st := f.stored(h.ID); st != Pending {
		t.Fatalf("ended as %s under the fill", st)
	}
	if s, _ := f.m.Live("google"); s.State != sessions.NeedsHelp {
		t.Fatalf("session %s under the fill: handed back to the agent", s.State)
	}

	close(goOn)
	a := <-allowed
	if a.err != nil || a.h.Status != Filled {
		t.Fatalf("allow once: %s (%s), %v", a.h.Status, a.h.Note, a.err)
	}
	if st := f.stored(h.ID); st != Filled {
		t.Fatalf("stored %s", st)
	}
	f.page.mu.Lock()
	typed := len(f.page.typed)
	f.page.mu.Unlock()
	if typed != 1 {
		t.Fatalf("typed %d times", typed)
	}
	for _, a := range f.m.Activity(f.sess.ID) {
		if a.What == finishedNotes[Expired] || a.What == finishedNotes[Done] {
			t.Errorf("the activity log says %q", a.What)
		}
	}
}

// TestTheValueIsReadBeforeTheLastCheck: the page is checked after the
// value is read from the vault (which may wait for a fresh TOTP code),
// right before it is typed, so a page that moves meanwhile is caught, and
// the value read for it is dropped: neither registered nor typed.
func TestTheValueIsReadBeforeTheLastCheck(t *testing.T) {
	f := newCredFixture(t, profiles.ModeVisual)
	h, token, err := f.request(fence.CredentialPassword)
	if err != nil {
		t.Fatal(err)
	}
	f.vault.reading(func() {
		f.page.set(func(s, _ map[string]any) {
			s["doc"], s["origin"] = "https://evil.example/login", "https://evil.example"
			s["active"].(map[string]any)["form_origin"] = "https://evil.example"
		})
	})
	r := f.answer(f.unlocked(token), token, ChoiceAllow)
	got, _ := f.svc.Get(context.Background(), h.ID)
	if got.Status != FillFailed || !strings.Contains(got.Note, "isn't for https://evil.example") {
		t.Fatalf("status %s: %q", got.Status, got.Note)
	}
	f.page.mu.Lock()
	typed := len(f.page.typed)
	f.page.mu.Unlock()
	if typed != 0 {
		t.Fatal("typed into the page that moved")
	}
	if f.m.SecretCount(f.sess.ID) != 0 {
		t.Error("registered a value that wasn't typed")
	}
	f.noLeaks(r.body, got.Note)
}

func TestAfterTyping(t *testing.T) {
	for _, c := range []struct {
		name   string
		mode   profiles.Mode
		after  map[string]any
		status Status
		locked bool
	}{
		{"maxlength cut it", profiles.ModeVisual, map[string]any{"origin": "https://accounts.example.com", "doc": "https://accounts.example.com/login",
			"active": map[string]any{"editable": true, "value_length": 4}}, FillFailed, false},
		{"submitted on the same site", profiles.ModeVisual, map[string]any{"origin": "https://accounts.example.com", "doc": "https://accounts.example.com/home",
			"active": map[string]any{"tag": "body"}}, Filled, false},
		{"submitted to another site of the login's", profiles.ModeVisual, map[string]any{"origin": "https://sso.example.com", "doc": "https://sso.example.com/next",
			"active": map[string]any{}}, Filled, false},
		{"a sandboxed page at an address of the login's", profiles.ModeVisual, map[string]any{"origin": "null", "doc": "https://sso.example.com/next",
			"active": map[string]any{}}, FillFailed, true},
		{"an origin its address doesn't have", profiles.ModeVisual, map[string]any{"origin": "https://evil.example", "doc": "https://sso.example.com/next",
			"active": map[string]any{}}, FillFailed, true},
		{"moved to another site while typing", profiles.ModeVisual, map[string]any{"origin": "https://evil.example", "doc": "https://evil.example/",
			"active": map[string]any{"editable": true, "value_length": 3}}, FillFailed, true},
		{"moved to another site after the insert", profiles.ModeAPI, map[string]any{"origin": "https://evil.example", "doc": "https://evil.example/",
			"active": map[string]any{}}, FillFailed, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newCredFixture(t, c.mode)
			f.vault.item.URIs = append(f.vault.item.URIs, vault.URI{Value: "https://sso.example.com"})
			h, token, err := f.request(fence.CredentialPassword)
			if err != nil {
				t.Fatal(err)
			}
			f.page.set(func(_, after map[string]any) {
				clear(after)
				for k, v := range c.after {
					after[k] = v
				}
			})
			f.answer(f.unlocked(token), token, ChoiceAllow)
			got, _ := f.svc.Get(context.Background(), h.ID)
			if got.Status != c.status || f.m.FillsLocked(f.sess.ID) != c.locked {
				t.Fatalf("status %s (%s), locked %t; want %s, %t", got.Status, got.Note, f.m.FillsLocked(f.sess.ID), c.status, c.locked)
			}
			if c.locked {
				var named bool
				for _, a := range f.m.Activity(f.sess.ID) {
					named = named || a.Origin == "https://accounts.example.com → "+c.after["origin"].(string)
				}
				if !named {
					t.Errorf("the warning doesn't name both origins: %+v", f.m.Activity(f.sess.ID))
				}
				if _, _, err := f.request(fence.CredentialPassword); err == nil || !strings.Contains(err.Error(), "fills are stopped") {
					t.Errorf("a request after the lockout: %v", err)
				}
			}
			f.noLeaks(got.Note)
		})
	}
}

func TestNoAndIllDoItMyself(t *testing.T) {
	f := newCredFixture(t, profiles.ModeVisual)
	h, token, err := f.request(fence.CredentialPassword)
	if err != nil {
		t.Fatal(err)
	}
	c := f.unlocked(token)
	if r := f.answer(c, token, ChoiceNo); r.code != http.StatusOK || !strings.Contains(r.body, "Nothing was filled") {
		t.Fatalf("no: %d %s", r.code, r.body)
	}
	if got, _ := f.svc.Get(context.Background(), h.ID); got.Status != Refused {
		t.Fatalf("status %s", got.Status)
	}

	h, token, err = f.request(fence.CredentialPassword)
	if err != nil {
		t.Fatal(err)
	}
	c = f.unlocked(token)
	if r := f.answer(c, token, ChoiceSelf); r.code != http.StatusSeeOther {
		t.Fatalf("self: %d %s", r.code, r.body)
	}
	if r := f.do(c, http.MethodGet, "/h/"+token, nil, nil); !strings.Contains(r.body, "data-offer") || !strings.Contains(r.body, "Done, hand back") {
		t.Fatalf("no live view after I'll do it myself: %s", r.body)
	}
	// From then on it is an ordinary handoff: no fill, a hand-back.
	if r := f.answer(c, token, ChoiceAllow); r.code != http.StatusSeeOther {
		t.Errorf("allow after self: %d", r.code)
	}
	if r := f.do(c, http.MethodPost, "/h/"+token+"/finish", url.Values{"status": {"done"}}, nil); r.code != http.StatusOK {
		t.Fatalf("finish: %d %s", r.code, r.body)
	}
	if got, _ := f.svc.Get(context.Background(), h.ID); got.Status != Done {
		t.Fatalf("status %s", got.Status)
	}
	f.page.mu.Lock()
	defer f.page.mu.Unlock()
	if len(f.page.typed) != 0 {
		t.Error("something was typed")
	}
}

func TestTurningVaultFillsOffCancelsOpenApprovals(t *testing.T) {
	f := newCredFixture(t, profiles.ModeVisual)
	h, token, err := f.request(fence.CredentialPassword)
	if err != nil {
		t.Fatal(err)
	}
	c := f.unlocked(token)
	if ids, err := f.svc.PendingCredentials(context.Background()); err != nil || len(ids) != 1 || ids[0] != "t1" {
		t.Fatalf("pending %v, %v", ids, err)
	}
	f.page.mu.Lock()
	f.fills["t1"] = false
	f.page.mu.Unlock()
	if err := f.svc.CancelCredentials(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	got, err := f.settled(h.ID)
	if err != nil || got.Status != Cancelled {
		t.Fatalf("after: %+v, %v", got, err)
	}
	if r := f.answer(c, token, ChoiceAllow); r.code == http.StatusOK && strings.Contains(r.body, "Filled") {
		t.Fatal("filled after the switch went off")
	}

	// One being answered when the switch goes off checks it again.
	f.page.mu.Lock()
	f.fills["t1"] = true
	f.page.mu.Unlock()
	h, token, err = f.request(fence.CredentialPassword)
	if err != nil {
		t.Fatal(err)
	}
	c = f.unlocked(token)
	f.page.mu.Lock()
	f.fills["t1"] = false
	f.page.mu.Unlock()
	f.answer(c, token, ChoiceAllow)
	if got, _ := f.svc.Get(context.Background(), h.ID); got.Status != Cancelled {
		t.Fatalf("status %s", got.Status)
	}
	f.page.mu.Lock()
	defer f.page.mu.Unlock()
	if len(f.page.typed) != 0 {
		t.Error("typed for a token that may no longer ask")
	}
}

func TestTOTPFillsAFreshCode(t *testing.T) {
	f := newCredFixture(t, profiles.ModeVisual)
	f.vault.item.HasTOTP = true
	f.page.set(func(s, after map[string]any) {
		s["active"] = map[string]any{"tag": "input", "type": "text", "autocomplete": "one-time-code", "editable": true, "max_length": 6, "rendered": true}
		after["active"] = map[string]any{"editable": true, "value_length": 6}
	})
	at := time.Now().UTC().Truncate(30 * time.Second).Add(10 * time.Second)
	f.svc.now = func() time.Time { return at }
	h, token, err := f.request(fence.CredentialTOTP)
	if err != nil {
		t.Fatal(err)
	}
	f.answer(f.unlocked(token), token, ChoiceAllow)
	if got, _ := f.svc.Get(context.Background(), h.ID); got.Status != Filled {
		t.Fatalf("status %s: %s", got.Status, got.Note)
	}
	secret, _ := vault.ParseTOTP("JBSWY3DPEHPK3PXP")
	f.page.mu.Lock()
	defer f.page.mu.Unlock()
	if len(f.page.typed) != 1 || f.page.typed[0] != `{"value":"`+secret.Code(at)+`"}` {
		t.Fatalf("typed %q, want the code for %v", f.page.typed, at)
	}
}

// TestFailedFillsNeverLeakTheValue: whatever goes wrong once the value is
// read, it shows nowhere but where it was typed: not in the answer, the
// note, the log, the database or the activity log.
func TestFailedFillsNeverLeakTheValue(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(f *credFixture)
		note   string
		typed  bool
	}{
		{"the entrypoint fails to type", func(f *credFixture) { f.page.secret = http.StatusInternalServerError }, "typing the password failed", true},
		{"a value with a line break", func(f *credFixture) { f.vault.password = credPassword + "\nsubmit" }, "line break", false},
		{"a value too long to type", func(f *credFixture) { f.vault.password = strings.Repeat(credPassword, 20) }, "over 256 characters", false},
		{"a value that isn't valid UTF-8", func(f *credFixture) { f.vault.password = credPassword + "\xff" }, "not valid text", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newCredFixture(t, profiles.ModeVisual)
			h, token, err := f.request(fence.CredentialPassword)
			if err != nil {
				t.Fatal(err)
			}
			c.change(f)
			r := f.answer(f.unlocked(token), token, ChoiceAllow)
			got, _ := f.svc.Get(context.Background(), h.ID)
			if got.Status != FillFailed || !strings.Contains(got.Note, c.note) {
				t.Fatalf("status %s: %q", got.Status, got.Note)
			}
			f.page.mu.Lock()
			typed := len(f.page.typed) > 0
			f.page.mu.Unlock()
			if typed != c.typed {
				t.Errorf("typed %t, want %t", typed, c.typed)
			}
			f.noLeaks(r.body, got.Note, got.Detail)
		})
	}
}

// An approval the person answered counts towards the median time to
// answer; one withdrawn before an answer doesn't.
func TestStatsCountAnsweredApprovals(t *testing.T) {
	f := newCredFixture(t, profiles.ModeVisual)
	ctx := context.Background()
	start := time.Now()
	h, _, err := f.request(fence.CredentialPassword)
	if err != nil {
		t.Fatal(err)
	}
	f.svc.now = func() time.Time { return h.CreatedAt.Add(30 * time.Second) }
	if got, err := f.svc.Decline(ctx, h); err != nil || got.Status != Refused {
		t.Fatalf("no: %s, %v", got.Status, err)
	}
	f.svc.now = time.Now
	h2, _, err := f.request(fence.CredentialPassword)
	if err != nil {
		t.Fatal(err)
	}
	f.svc.now = func() time.Time { return h2.CreatedAt.Add(5 * time.Minute) }
	if _, err := f.svc.Withdraw(ctx, h2, ""); err != nil {
		t.Fatal(err)
	}
	n, median, err := f.svc.Stats(ctx, start.Add(-time.Minute))
	if err != nil || n != 2 || median < 29*time.Second || median > 31*time.Second {
		t.Fatalf("stats: %d, %s, %v", n, median, err)
	}
}

// dump is every row of a table, as text.
func (f *credFixture) dump(table string) string {
	f.t.Helper()
	rows, err := f.svc.db.Query(`SELECT * FROM ` + table)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	cols, _ := rows.Columns()
	var b strings.Builder
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			f.t.Fatal(err)
		}
		for i, v := range vals {
			if raw, ok := v.([]byte); ok {
				vals[i] = string(raw)
			}
		}
		fmt.Fprintln(&b, vals...)
	}
	return b.String()
}

// TestTheApprovalShowsTheOriginAsTheLogDoes: the approval page and the
// 2FA code's Always step show the origin as the activity log does
// (sessions.ShownOrigin): ASCII, printable, cut, so no direction mark or
// look-alike host reads as another site.
func TestTheApprovalShowsTheOriginAsTheLogDoes(t *testing.T) {
	f := newCredFixture(t, profiles.ModeVisual)
	f.vault.item.HasTOTP = true
	f.page.set(func(s, _ map[string]any) {
		s["active"] = map[string]any{"tag": "input", "type": "text", "autocomplete": "one-time-code", "editable": true, "max_length": 6, "rendered": true}
	})
	h, token, err := f.request(fence.CredentialTOTP)
	if err != nil {
		t.Fatal(err)
	}
	raw := "https://exämple.com\u202emoc.live" + strings.Repeat("x", 120)
	if _, err := f.svc.db.Exec(`UPDATE handoffs SET origin = ? WHERE id = ?`, raw, h.ID); err != nil {
		t.Fatal(err)
	}
	shown := sessions.ShownOrigin(raw)
	if shown == raw || strings.ContainsRune(shown, '\u202e') {
		t.Fatalf("ShownOrigin(%q) = %q", raw, shown)
	}
	c := f.unlocked(token)
	for name, r := range map[string]reply{
		"the approval":    f.do(c, http.MethodGet, "/h/"+token, nil, nil),
		"the Always step": f.answer(c, token, ChoiceAlways),
	} {
		if !strings.Contains(r.body, `<code class="ho-origin">`+shown+`</code>`) || strings.Contains(r.body, "\u202e") || strings.Contains(r.body, "exämple") {
			t.Errorf("%s: %d %s", name, r.code, r.body)
		}
	}
}
