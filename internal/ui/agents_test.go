package ui

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestTokenVaultFills(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	// Off unless ticked, with its help text in the new-token dialog.
	want(t, f.get("/agents"), http.StatusOK, "May request logins from the vault",
		"Lets this agent ask you to fill passwords and 2FA codes; each use still needs your approval unless you chose Always.")
	f.post("/agents/tokens", url.Values{"name": {"plain"}}, "HX-Request", "true")
	f.post("/agents/tokens", url.Values{"name": {"filler"}, "vault_fills": {"on"}}, "HX-Request", "true")
	toks, _ := f.tokens.List(ctx)
	byName := map[string]bool{}
	ids := map[string]string{}
	for _, tok := range toks {
		byName[tok.Name], ids[tok.Name] = tok.VaultFills, tok.ID
	}
	if byName["plain"] || !byName["filler"] {
		t.Fatalf("vault fills %v", byName)
	}
	// The list shows which tokens have it.
	body := f.get("/agents").body
	if strings.Count(body, ">Vault logins</span>") != 1 {
		t.Errorf("the list should mark one token: %d", strings.Count(body, ">Vault logins</span>"))
	}
	if !strings.Contains(body, `action="/agents/tokens/`+ids["plain"]+`/edit"`) {
		t.Error("no edit form for the token")
	}

	// Edit turns it on and off; never from another site.
	if r := f.post("/agents/tokens/"+ids["plain"]+"/edit", url.Values{"vault_fills": {"on"}}, "Sec-Fetch-Site", "cross-site"); r.code != http.StatusForbidden {
		t.Fatalf("a cross-site edit: %d", r.code)
	}
	if tok, _ := f.tokens.Get(ctx, ids["plain"]); tok.VaultFills {
		t.Fatal("a cross-site edit changed the token")
	}
	if r := f.post("/agents/tokens/"+ids["plain"]+"/edit", url.Values{"vault_fills": {"on"}}); r.code != http.StatusSeeOther {
		t.Fatalf("edit on: %d", r.code)
	}
	if r := f.post("/agents/tokens/"+ids["filler"]+"/edit", url.Values{}); r.code != http.StatusSeeOther {
		t.Fatalf("edit off: %d", r.code)
	}
	if a, _ := f.tokens.Get(ctx, ids["plain"]); !a.VaultFills {
		t.Error("not turned on")
	}
	if b, _ := f.tokens.Get(ctx, ids["filler"]); b.VaultFills {
		t.Error("not turned off")
	}
	if r := f.post("/agents/tokens/t_missing/edit", url.Values{"vault_fills": {"on"}}); r.code != http.StatusSeeOther {
		t.Errorf("a missing token: %d", r.code)
	}
}
