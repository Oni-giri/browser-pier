package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/fence"
	"github.com/Oni-giri/browser-pier/internal/handoff"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/vault"
)

// apiVault is the vault for the API's tests: one login.
type apiVault struct {
	mu  sync.Mutex
	err error
}

const apiItem = "aaaaaaaa-0000-4000-8000-000000000001"

func (v *apiVault) Configured(context.Context) bool { return true }

func (v *apiVault) Summary(_ context.Context, id string) (vault.ItemSummary, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.err != nil {
		return vault.ItemSummary{}, v.err
	}
	if id != apiItem {
		return vault.ItemSummary{}, vault.ErrUnavailable
	}
	return vault.ItemSummary{ID: id, Name: "Example account (secret name)", URIs: []vault.URI{{Value: "https://login.example"}},
		HasUsername: true, HasPassword: true}, nil
}

func (v *apiVault) GetSecret(context.Context, string, vault.Field) (string, error) {
	return "never-asked", nil
}

// fillsToken makes a token whose vault fills are on.
func (f *fixture) fillsToken(scope ...string) string {
	f.t.Helper()
	_, secret, err := f.tokens.CreateToken(context.Background(), auth.NewToken{Name: "filler", All: len(scope) == 0, Profiles: scope, VaultFills: true})
	if err != nil {
		f.t.Fatal(err)
	}
	return secret
}

func (f *fixture) withVault() *apiVault {
	f.t.Helper()
	v := &apiVault{}
	f.api.SetVault(v)
	f.handoffs.SetCredentials(v, func(ctx context.Context, id string) (bool, error) {
		t, err := f.tokens.Get(ctx, id)
		return err == nil && t.VaultFills, nil
	})
	return v
}

func TestProfilesSayWhichLoginFieldsOnlyToTokensThatMayFill(t *testing.T) {
	f := newFixture(t)
	v := f.withVault()
	if err := f.profiles.SetLogin(context.Background(), "google", profiles.Login{ItemID: apiItem, Label: "work"}); err != nil {
		t.Fatal(err)
	}
	filler := f.fillsToken()
	raw := func(token string) string {
		req, _ := http.NewRequest(http.MethodGet, f.srv.URL+"/api/profiles", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	if body := raw(f.all); strings.Contains(body, `"login"`) {
		t.Fatalf("a token without vault fills sees logins: %s", body)
	}
	var out struct {
		Profiles []struct {
			Name  string       `json:"name"`
			Login *[]loginJSON `json:"login"`
		} `json:"profiles"`
	}
	body := raw(filler)
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	for _, p := range out.Profiles {
		switch {
		case p.Login == nil:
			t.Errorf("%s: no login key", p.Name)
		case p.Name == "google" && (len(*p.Login) != 1 || (*p.Login)[0] != loginJSON{Label: "work", Username: true, Password: true}):
			t.Errorf("google: %+v", *p.Login)
		case p.Name == "github" && len(*p.Login) != 0:
			t.Errorf("github: %+v", *p.Login)
		}
	}
	for _, leak := range []string{apiItem, "secret name", "login.example"} {
		if strings.Contains(body, leak) {
			t.Errorf("%q in the profiles: %s", leak, body)
		}
	}

	// A vault that fails leaves the fields false, and says nothing of why.
	v.mu.Lock()
	v.err = errors.New("dial tcp 10.0.0.9: connection refused")
	v.mu.Unlock()
	body = raw(filler)
	if !strings.Contains(body, `{"label":"work","username":false,"password":false,"totp":false}`) || strings.Contains(body, "10.0.0.9") {
		t.Fatalf("with the vault down: %s", body)
	}
}

func TestFillCredentialChecksScopeThenTheSwitch(t *testing.T) {
	f := newFixture(t)
	f.withVault()
	gh := f.start(f.all, "github", "api")
	// Outside the token's scope: no such session.
	if code := f.call(f.scoped, http.MethodPost, "/api/sessions/"+gh.ID+"/credential", `{"field":"password"}`, nil); code != http.StatusNotFound {
		t.Fatalf("outside the scope: %d", code)
	}
	// Without the switch: 403, and it counts against nothing.
	var e struct{ Error string }
	for range 12 {
		if code := f.call(f.all, http.MethodPost, "/api/sessions/"+gh.ID+"/credential", `{"field":"password"}`, &e); code != http.StatusForbidden ||
			e.Error != "this agent may not request logins; the admin can allow it in Agents" {
			t.Fatalf("without vault fills: %d %q", code, e.Error)
		}
	}
	filler := f.fillsToken()
	if code := f.call(filler, http.MethodPost, "/api/sessions/"+gh.ID+"/credential", `{"field":"pin"}`, &e); code != http.StatusBadRequest {
		t.Fatalf("a bad field: %d %q", code, e.Error)
	}
	// Past the switch, the profile's own checks (no login, so 409), which
	// do count.
	if code := f.call(filler, http.MethodPost, "/api/sessions/"+gh.ID+"/credential", `{"field":"password"}`, &e); code != http.StatusConflict ||
		!strings.Contains(e.Error, "no login from the vault") {
		t.Fatalf("no login: %d %q", code, e.Error)
	}
	for range 9 {
		f.call(filler, http.MethodPost, "/api/sessions/"+gh.ID+"/credential", `{"field":"password"}`, nil)
	}
	if code := f.call(filler, http.MethodPost, "/api/sessions/"+gh.ID+"/credential", `{"field":"password"}`, &e); code != http.StatusTooManyRequests {
		t.Fatalf("the 11th: %d %q", code, e.Error)
	}
}

func TestFillCredentialRefusalsNameNoSecret(t *testing.T) {
	f := newFixture(t)
	f.withVault()
	ctx := context.Background()
	if err := f.profiles.SetLogin(ctx, "google", profiles.Login{ItemID: apiItem, Label: "work"}); err != nil {
		t.Fatal(err)
	}
	filler := f.fillsToken()
	s := f.start(filler, "google", "api")
	// The fake browser can't be attached to: a tab that didn't answer.
	var e struct{ Error string }
	code := f.call(filler, http.MethodPost, "/api/sessions/"+s.ID+"/credential", `{"field":"password"}`, &e)
	if code != http.StatusConflict || !strings.Contains(e.Error, "didn't answer") {
		t.Fatalf("%d %q", code, e.Error)
	}
	if strings.Contains(e.Error, "never-asked") || strings.Contains(e.Error, "secret name") {
		t.Errorf("leaked: %q", e.Error)
	}
	if live, _ := f.m.Live("google"); live.State != "running" {
		t.Errorf("state %s after a refusal", live.State)
	}
}

func TestAgentsCantOpenACredentialHandoff(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.all, "google", "api")
	var e struct{ Error string }
	if code := f.call(f.all, http.MethodPost, "/api/sessions/"+s.ID+"/handoff", `{"reason":"credential","detail":"type my password","require":"signin"}`, &e); code != http.StatusBadRequest {
		t.Fatalf("%d %q", code, e.Error)
	}
}

// A standing approval's fill answers with its status: filled says so,
// fill_failed says why, in BrowserPier's words.
func TestStandingFillAnswers(t *testing.T) {
	ok := standingOut(handoff.StandingFill{Status: handoff.Filled, Origin: "https://login.example", Field: fence.CredentialPassword})
	if ok.Status != "filled" || !ok.Standing || ok.Field != "password" || ok.Note != "" || !strings.Contains(ok.Message, "filled the password for https://login.example at once") {
		t.Errorf("filled: %+v", ok)
	}
	bad := standingOut(handoff.StandingFill{Status: handoff.FillFailed, Note: "the page moved as the 2FA code was read", Origin: "https://login.example", Field: fence.CredentialTOTP})
	if bad.Status != "fill_failed" || bad.Field != "totp" || bad.Note == "" || !strings.Contains(bad.Message, "The fill failed (the page moved as the 2FA code was read)") {
		t.Errorf("failed: %+v", bad)
	}
}
