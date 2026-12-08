package ui

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/profiles"
)

// standingCount counts a token's standing approvals.
func (f *fixture) standingCount(tokenID string) int {
	f.t.Helper()
	var n int
	if err := f.db.QueryRow(`SELECT count(*) FROM vault_standing_approvals WHERE token_id = ?`, tokenID).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// giveStanding gives tokenID a standing approval on profile, as Always
// would, for a page whose path must never show.
func (f *fixture) giveStanding(id, tokenID, profile string) {
	f.t.Helper()
	now := time.Now().UnixMilli()
	if _, err := f.db.Exec(`INSERT INTO vault_standing_approvals (id, token_id, profile, item_id, origin, path, field, mode, created_at, last_used_at)
		VALUES (?, ?, ?, ?, 'https://mail.example.com', '/private-path-9f2', 'password', 'visual', ?, ?)`, id, tokenID, profile, mailID, now, now); err != nil {
		f.t.Fatal(err)
	}
}

// fillsToken makes a token whose vault fills are on, returning its ID and
// the token itself.
func (f *fixture) fillsToken(name string) (string, string) {
	f.t.Helper()
	tok, secret, err := f.tokens.CreateToken(context.Background(), auth.NewToken{Name: name, All: true, VaultFills: true})
	if err != nil {
		f.t.Fatal(err)
	}
	return tok.ID, secret
}

// TestProfilePageShowsStandingApprovalsAndFillHistory: a profile with a
// login shows its standing approvals (agent, origin in mono and never a
// link nor its path, field, mode, times, Revoke) and its fill history; a
// profile that doesn't use the vault shows neither.
func TestProfilePageShowsStandingApprovalsAndFillHistory(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.profile("mail")
	f.profile("plain")
	f.setUpVault()
	if err := f.m.Profiles().SetLogin(ctx, "mail", profiles.Login{ItemID: mailID, Label: "login 1"}); err != nil {
		t.Fatal(err)
	}
	if r := f.get("/profiles/plain"); strings.Contains(r.body, "Standing approvals") || strings.Contains(r.body, "Fill history") {
		t.Error("a profile without a login shows the vault's cells")
	}
	want(t, f.get("/profiles/mail"), http.StatusOK, "Standing approvals", "None. Choose Always", "Fill history", "No fills in the last 30 days.")

	id, _ := f.fillsToken("research-bot")
	f.giveStanding("sa_one", id, "mail")
	if _, err := f.db.Exec(`INSERT INTO vault_fill_history (created_at, profile, token_name, item_name, origin, field, mode, approval, outcome)
		VALUES (?, 'mail', 'research-bot', 'Work mail', 'https://mail.example.com', 'totp', 'api', 'standing', 'filled'),
		       (?, 'mail', 'old-bot', 'Work mail', 'https://mail.example.com', 'password', 'visual', 'refused', 'refused')`,
		time.Now().UnixMilli(), time.Now().Add(-31*24*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	r := f.get("/profiles/mail")
	want(t, r, http.StatusOK, "research-bot</b> · password · Visual", `<code class="vault-origin">https://mail.example.com</code>`,
		`action="/profiles/mail/vault-approvals/sa_one/revoke"`, ">Revoke</button>", "last used just now",
		"research-bot</b> · 2FA code · Work mail", "API · Standing approval", ">Filled</span>")
	for _, never := range []string{"/private-path-9f2", `href="https://mail.example.com`, "old-bot"} {
		if strings.Contains(r.body, never) {
			t.Errorf("%q on the profile page", never)
		}
	}
	f.noCanaries("the profile page", r.body)

	// Full sign-in: listed, said not to fill.
	p, _ := f.m.Profiles().Get(ctx, "mail")
	p.HandoffPolicy = profiles.PolicySignIn
	if _, err := f.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	want(t, f.get("/profiles/mail"), http.StatusOK, "Not used while the handoff policy is Full sign-in")

	// A profile with standing approvals but no login any more shows none
	// (unlinking deleted them) and still its history.
	if err := f.m.Profiles().Unlink(ctx, "mail"); err != nil {
		t.Fatal(err)
	}
	want(t, f.get("/profiles/mail"), http.StatusOK, "Fill history", "None. Choose Always")
}

// TestRevokingAStandingApproval: the admin alone revokes one, from the
// profile's page: never an agent's token, a signed-out browser or
// another site.
func TestRevokingAStandingApproval(t *testing.T) {
	f := newFixture(t)
	f.profile("mail")
	f.profile("other")
	f.setUpVault()
	id, token := f.fillsToken("research-bot")
	f.giveStanding("sa_one", id, "mail")
	anon := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	path := "/profiles/mail/vault-approvals/sa_one/revoke"
	if r := f.doWith(anon, http.MethodPost, path, url.Values{}, "Authorization", "Bearer "+token); r.code != http.StatusUnauthorized {
		t.Errorf("an agent's token: %d", r.code)
	}
	if r := f.doWith(anon, http.MethodPost, path, url.Values{}); r.code != http.StatusUnauthorized && (r.code != http.StatusSeeOther || !strings.HasPrefix(r.location, "/login")) {
		t.Errorf("signed out: %d %s", r.code, r.location)
	}
	if r := f.post(path, url.Values{}, "Sec-Fetch-Site", "cross-site"); r.code != http.StatusForbidden {
		t.Errorf("cross-site: %d", r.code)
	}
	if r := f.post("/profiles/other/vault-approvals/sa_one/revoke", url.Values{}); r.code != http.StatusSeeOther {
		t.Errorf("through another profile: %d", r.code)
	}
	if f.standingCount(id) != 1 {
		t.Fatal("a refused revoke deleted it")
	}
	if r := f.post(path, url.Values{}); r.code != http.StatusSeeOther || r.location != "/profiles/mail" {
		t.Fatalf("revoke: %d %s", r.code, r.location)
	}
	if f.standingCount(id) != 0 {
		t.Fatal("not revoked")
	}
}

// TestTokenChangesInTheUIDeleteStandingApprovals: turning a token's vault
// fills off in Agents deletes its standing approvals (on again brings
// none back), and so does revoking it; other tokens keep theirs.
func TestTokenChangesInTheUIDeleteStandingApprovals(t *testing.T) {
	f := newFixture(t)
	f.profile("mail")
	a, _ := f.fillsToken("a")
	b, _ := f.fillsToken("b")
	f.giveStanding("sa_a", a, "mail")
	f.giveStanding("sa_b", b, "mail")
	if r := f.post("/agents/tokens/"+a+"/edit", url.Values{}); r.code != http.StatusSeeOther {
		t.Fatalf("vault fills off: %d", r.code)
	}
	if f.standingCount(a) != 0 || f.standingCount(b) != 1 {
		t.Fatalf("after vault fills off: %d, %d", f.standingCount(a), f.standingCount(b))
	}
	f.post("/agents/tokens/"+a+"/edit", url.Values{"vault_fills": {"on"}})
	if f.standingCount(a) != 0 {
		t.Fatal("on again brought one back")
	}
	if r := f.post("/agents/tokens/"+b+"/revoke", url.Values{}); r.code != http.StatusSeeOther {
		t.Fatalf("revoke: %d", r.code)
	}
	if f.standingCount(b) != 0 {
		t.Fatal("a revoked token's standing approval is left")
	}
}
