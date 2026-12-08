package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/vault"
)

// standingCanary is the login's password: it must show nowhere but in
// what is typed.
const standingCanary = "Stand1ng-C4nary!"

// standingVault is the vault for standing fills: one login with
// standingCanary as its password.
type standingVault struct{ mcpVault }

func (standingVault) GetSecret(context.Context, string, vault.Field) (string, error) {
	return standingCanary, nil
}

// loginPage is an API-mode browser on bank.example's sign-in page, its
// password field focused: what a fill's checks read of it, and what they
// read after typing. inserted counts Input.insertText calls.
func loginPage(doc string, inserted *atomic.Int32) func(cdptest.Message) (any, error) {
	u, _ := url.Parse(doc)
	return func(m cdptest.Message) (any, error) {
		switch m.Method {
		case "Target.getTargets":
			return map[string]any{"targetInfos": []map[string]any{{"targetId": "p1", "type": "page", "url": doc}}}, nil
		case "Target.attachToTarget":
			return map[string]any{"sessionId": "S-p1"}, nil
		case "Page.getFrameTree":
			return map[string]any{"frameTree": map[string]any{"frame": map[string]any{"id": "F", "loaderId": "L"}}}, nil
		case "Page.createIsolatedWorld":
			return map[string]any{"executionContextId": 7}, nil
		case "Runtime.evaluate":
			return map[string]any{"result": map[string]any{"type": "object", "objectId": "g"}}, nil
		case "Runtime.callFunctionOn":
			var c struct{ FunctionDeclaration string }
			_ = json.Unmarshal(m.Params, &c)
			active := map[string]any{"tag": "input", "type": "password", "autocomplete": "current-password", "editable": true,
				"max_length": -1, "rendered": true, "form_origin": "https://bank.example"}
			v := map[string]any{"origin": "https://bank.example", "doc": doc, "active": map[string]any{"editable": true, "value_length": len(standingCanary)}}
			switch {
			case strings.Contains(c.FunctionDeclaration, ").active"):
				return map[string]any{"result": map[string]any{"type": "object", "value": active}}, nil
			case strings.Contains(c.FunctionDeclaration, "visibilityState"):
				v = map[string]any{"doc": doc, "origin": "https://bank.example", "path": u.Path, "visible": true, "focused": true, "active": active}
			}
			return map[string]any{"result": map[string]any{"type": "object", "value": v}}, nil
		case "Input.insertText":
			inserted.Add(1)
		}
		return map[string]any{}, nil
	}
}

// TestFillCredentialUnderAStandingApproval: with a standing approval for
// the page, fill_credential fills at once and says so, and the API answers
// 200 with the fill's status rather than 202 with a link; another page of
// the site asks a person. The value shows in no answer.
func TestFillCredentialUnderAStandingApproval(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	v := standingVault{}
	f.api.SetVault(v)
	f.handoffs.SetCredentials(v, func(ctx context.Context, id string) (bool, error) {
		tok, err := f.tokens.Get(ctx, id)
		return err == nil && tok.VaultFills, nil
	})
	if err := f.m.Profiles().SetLogin(ctx, "google", profiles.Login{ItemID: mcpItem, Label: "work"}); err != nil {
		t.Fatal(err)
	}
	tok, filler, err := f.tokens.CreateToken(ctx, auth.NewToken{Name: "filler", All: true, VaultFills: true})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	if _, err := f.db.Exec(`INSERT INTO vault_standing_approvals (id, token_id, profile, item_id, origin, path, field, mode, created_at, last_used_at)
		VALUES ('sa_1', ?, 'google', ?, 'https://bank.example', '/login', 'password', 'api', ?, ?)`, tok.ID, mcpItem, now, now); err != nil {
		t.Fatal(err)
	}
	var inserted atomic.Int32
	f.mu.Lock()
	f.cdp = loginPage("https://bank.example/login?next=/home", &inserted)
	f.mu.Unlock()
	cs := f.connect(filler, versions[0], nil)
	_, out := call(t, cs, "start_browser", map[string]any{"profile": "google", "mode": "api"})
	s, ok := f.m.Live("google")
	if !ok {
		t.Fatalf("start_browser: %s", out)
	}

	res, out := call(t, cs, "fill_credential", map[string]any{"session_id": s.ID, "field": "password"})
	if res.IsError || !strings.HasPrefix(out, "filled: BrowserPier filled the password for https://bank.example at once") || strings.Contains(out, "/h/") {
		t.Fatalf("fill_credential: %s", out)
	}

	// The API: 200, the fill's status, no handoff.
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+"/api/sessions/"+s.ID+"/credential", strings.NewReader(`{"field":"password"}`))
	req.Header.Set("Authorization", "Bearer "+filler)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	var got struct {
		Status, Field, Origin string
		Standing              bool
		Handoff               any
	}
	if err := json.Unmarshal(body, &got); err != nil || resp.StatusCode != http.StatusOK || got.Status != "filled" || !got.Standing ||
		got.Field != "password" || got.Origin != "https://bank.example" || got.Handoff != nil {
		t.Fatalf("the API: %d %s", resp.StatusCode, body)
	}
	if n := inserted.Load(); n != 2 {
		t.Errorf("inserted %d times, want 2", n)
	}

	// Another page of the same site: a person is asked.
	f.mu.Lock()
	f.cdp = loginPage("https://bank.example/confirm-password", &inserted)
	f.mu.Unlock()
	res, ask := call(t, cs, "fill_credential", map[string]any{"session_id": s.ID, "field": "password"})
	if res.IsError || !strings.Contains(ask, "/h/") || strings.Contains(ask, "filled:") || inserted.Load() != 2 {
		t.Fatalf("another page: %s", ask)
	}
	for _, where := range []string{out, string(body), ask} {
		if strings.Contains(where, standingCanary) || strings.Contains(where, "C4nary") {
			t.Errorf("the password leaked: %s", where)
		}
	}
}
