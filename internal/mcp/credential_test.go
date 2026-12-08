package mcp

import (
	"context"
	"strings"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/vault"
)

// mcpVault is the vault for MCP's tests: one login.
type mcpVault struct{}

const mcpItem = "aaaaaaaa-0000-4000-8000-000000000001"

func (mcpVault) Configured(context.Context) bool { return true }
func (mcpVault) Summary(_ context.Context, id string) (vault.ItemSummary, error) {
	return vault.ItemSummary{ID: id, Name: "Bank (private)", URIs: []vault.URI{{Value: "https://bank.example"}}, HasUsername: true, HasPassword: true}, nil
}
func (mcpVault) GetSecret(context.Context, string, vault.Field) (string, error) {
	return "never-asked", nil
}

func TestFillCredentialTool(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.api.SetVault(mcpVault{})
	f.handoffs.SetCredentials(mcpVault{}, func(ctx context.Context, id string) (bool, error) {
		tok, err := f.tokens.Get(ctx, id)
		return err == nil && tok.VaultFills, nil
	})
	if err := f.m.Profiles().SetLogin(ctx, "google", profiles.Login{ItemID: mcpItem, Label: "work"}); err != nil {
		t.Fatal(err)
	}
	_, filler, err := f.tokens.CreateToken(ctx, auth.NewToken{Name: "filler", All: true, VaultFills: true})
	if err != nil {
		t.Fatal(err)
	}
	plain := f.connect(f.all, versions[0], nil)
	cs := f.connect(filler, versions[0], nil)

	_, out := call(t, plain, "list_profiles", nil)
	if strings.Contains(out, "vault") || strings.Contains(out, "work") {
		t.Errorf("a token without vault fills: %s", out)
	}
	_, out = call(t, cs, "list_profiles", nil)
	if !strings.Contains(out, `login "work" from the vault (fill_credential fields: username, password)`) || !strings.Contains(out, "no login from the vault") {
		t.Errorf("a token with vault fills: %s", out)
	}
	for _, leak := range []string{mcpItem, "Bank", "bank.example"} {
		if strings.Contains(out, leak) {
			t.Errorf("%q in list_profiles: %s", leak, out)
		}
	}

	_, out = call(t, cs, "start_browser", map[string]any{"profile": "google"})
	s, ok := f.m.Live("google")
	if !ok {
		t.Fatalf("start_browser: %s", out)
	}
	res, out := call(t, plain, "fill_credential", map[string]any{"session_id": s.ID, "field": "password"})
	if !res.IsError || !strings.Contains(out, "may not request logins") {
		t.Errorf("without vault fills: %s", out)
	}
	// The fake browser can't be read: the check refuses, and says why.
	res, out = call(t, cs, "fill_credential", map[string]any{"session_id": s.ID, "field": "password"})
	if !res.IsError || !strings.Contains(out, "didn't answer") || strings.Contains(out, "never-asked") {
		t.Errorf("a refused check: %s", out)
	}
}

// wait_for_handoff gives the person's note only for their own answer:
// a fill's note is BrowserPier's, already in the message.
func TestHandoffEndedSaysTheNoteOnce(t *testing.T) {
	for _, c := range []struct {
		h          handoffOut
		personNote bool
	}{
		{handoffOut{Status: "fill_failed", Note: "typing the password failed", Message: "The fill failed (typing the password failed). Re-read the page."}, false},
		{handoffOut{Status: "refused", Note: "the person said no", Message: "The person said no: nothing was filled."}, false},
		{handoffOut{Status: "cancelled", Note: "five wrong PINs", Message: "The handoff was cancelled (five wrong PINs)."}, false},
		{handoffOut{Status: "done", Note: "the page reached a matching address", Reached: true, Message: "The tab reached the address."}, false},
		{handoffOut{Status: "done", Note: "signed in", Message: "The person handed back."}, true},
		{handoffOut{Status: "cant", Note: "no SMS came", Message: "The person couldn't do it."}, true},
	} {
		out := handoffEnded(c.h)
		if got := strings.Contains(out, "The person's note: "+c.h.Note); got != c.personNote {
			t.Errorf("%s: %q", c.h.Status, out)
		}
		if n := strings.Count(out, c.h.Note); !c.personNote && c.h.Note != "" && strings.Contains(c.h.Message, c.h.Note) && n != 1 {
			t.Errorf("%s: the note %d times: %q", c.h.Status, n, out)
		}
	}
}
