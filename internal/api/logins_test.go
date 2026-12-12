package api

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/profiles"
)

// TestAgentsCantLinkALogin: no agent request sets or changes a profile's
// vault login, and none reads its item: creating a profile with one is
// refused, the profile list doesn't show it to a token without vault
// fills (one with them sees its label and fields, credential_test.go),
// and no route of the agent API or tool of MCP touches the links but
// that listing.
func TestAgentsCantLinkALogin(t *testing.T) {
	f := newHandlerFixture(t)
	ctx := context.Background()
	for _, body := range []string{
		`{"name": "mail", "logins": [{"item_id": "aaaaaaaa-0000-4000-8000-000000000001", "label": "login 1"}]}`,
		`{"name": "mail", "login": {"item_id": "aaaaaaaa-0000-4000-8000-000000000001"}}`,
		`{"name": "mail", "item_id": "aaaaaaaa-0000-4000-8000-000000000001"}`,
	} {
		if code := f.call(f.all, http.MethodPost, "/api/profiles", body, nil); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", body, code)
		}
	}
	if _, err := f.m.Profiles().Get(ctx, "mail"); err == nil {
		t.Fatal("a profile was created from a request with a login")
	}
	// A linked profile's link is invisible to agents and survives what
	// they can do to the profile.
	if err := f.m.Profiles().SetLogin(ctx, "google", profiles.Login{ItemID: "aaaaaaaa-0000-4000-8000-000000000001", Label: "secret-label-7c1"}); err != nil {
		t.Fatal(err)
	}
	var raw any
	f.call(f.all, http.MethodGet, "/api/profiles", "", &raw)
	if b, _ := json.Marshal(raw); len(b) < 10 || strings.Contains(string(b), "aaaaaaaa-0000") || strings.Contains(string(b), "secret-label-7c1") {
		t.Fatalf("the profile list shows the link: %s", b)
	}
	if got, _ := f.m.Profiles().Logins(ctx, "google"); len(got) != 1 {
		t.Fatalf("the link changed: %+v", got)
	}
	// Nothing on the agents' side calls the link's methods.
	for _, dir := range []string{".", "../mcp"} {
		err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			b, err := os.ReadFile(p) //nolint:gosec // the package's own sources
			if err != nil {
				return err
			}
			forbidden := []string{"SetLogin(", "Unlink(", "HasLogin(", "internal/vault"}
			if filepath.Base(p) != "credential.go" || dir != "." {
				forbidden = append(forbidden, "Logins(")
			}
			for _, call := range forbidden {
				if strings.Contains(string(b), call) {
					t.Errorf("%s uses %s", p, call)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
