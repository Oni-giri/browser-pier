package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/db"
)

func TestTokenCommand(t *testing.T) {
	t.Setenv("BROWSERPIER_DATA_DIR", t.TempDir())
	var out bytes.Buffer
	if err := tokenCommand([]string{"create", "claude"}, &out); err != nil {
		t.Fatal(err)
	}
	secret := strings.SplitN(out.String(), "\n", 2)[0]
	if !strings.HasPrefix(secret, "bp_live_") || !strings.Contains(out.String(), "all profiles") {
		t.Fatalf("create printed %q", out.String())
	}
	out.Reset()
	if err := tokenCommand([]string{"list"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "claude") || strings.Contains(out.String(), secret) {
		t.Fatalf("list printed %q", out.String())
	}
	id := strings.Fields(out.String())[0]
	if err := tokenCommand([]string{"create", "x", "-profiles", "nope"}, &out); err == nil {
		t.Fatal("a scope with an unknown profile was accepted")
	}
	if err := tokenCommand([]string{"revoke", id}, &out); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]string{nil, {"create"}, {"nope"}, {"revoke"}} {
		if err := tokenCommand(bad, &out); err == nil {
			t.Errorf("%v: want usage", bad)
		}
	}
}

func TestPinCommand(t *testing.T) {
	t.Setenv("BROWSERPIER_DATA_DIR", t.TempDir())
	var out bytes.Buffer
	if err := pinCommand(strings.NewReader("482113\n"), &out); err != nil || !strings.Contains(out.String(), "set") {
		t.Fatalf("pin = %v, %q", err, out.String())
	}
	if err := pinCommand(strings.NewReader("12\n"), &out); err == nil {
		t.Fatal("a 2-digit PIN was accepted")
	}
}

func TestTokenVaultFillsFlags(t *testing.T) {
	t.Setenv("BROWSERPIER_DATA_DIR", t.TempDir())
	var out bytes.Buffer
	if err := tokenCommand([]string{"create", "filler", "-vault-fills"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "vault fills") {
		t.Fatalf("create printed %q", out.String())
	}
	out.Reset()
	if err := tokenCommand([]string{"create", "plain"}, &out); err != nil || strings.Contains(out.String(), "vault fills") {
		t.Fatalf("create printed %q, %v", out.String(), err)
	}
	out.Reset()
	if err := tokenCommand([]string{"list"}, &out); err != nil {
		t.Fatal(err)
	}
	var fillerID, plainID string
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		f := strings.Split(line, "\t")
		switch f[1] {
		case "filler":
			fillerID = f[0]
			if !strings.Contains(line, "vault fills") {
				t.Errorf("list: %q", line)
			}
		case "plain":
			plainID = f[0]
			if strings.Contains(line, "vault fills") {
				t.Errorf("list: %q", line)
			}
		}
	}
	out.Reset()
	if err := tokenCommand([]string{"set", fillerID, "-vault-fills=false"}, &out); err != nil || !strings.Contains(out.String(), "may not request") {
		t.Fatalf("set false: %q, %v", out.String(), err)
	}
	out.Reset()
	if err := tokenCommand([]string{"set", plainID, "-vault-fills=true"}, &out); err != nil || !strings.Contains(out.String(), "may request logins") {
		t.Fatalf("set true: %q, %v", out.String(), err)
	}
	for _, bad := range [][]string{{"set"}, {"set", plainID}, {"set", plainID, "-vault-fills=maybe"}, {"set", plainID, "-vault-fills=true", "extra"}, {"set", "-vault-fills=true"}} {
		if err := tokenCommand(bad, &out); err == nil {
			t.Errorf("%v: want usage", bad)
		}
	}
	if err := tokenCommand([]string{"set", "t_missing", "-vault-fills=true"}, &out); err == nil {
		t.Error("set on a missing token worked")
	}
}

// Turning a token's vault fills off from the command line, or revoking
// it, deletes its standing approvals ("Always"); on again brings none
// back.
func TestTokenCommandsDeleteStandingApprovals(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BROWSERPIER_DATA_DIR", dir)
	var out bytes.Buffer
	if err := tokenCommand([]string{"create", "filler", "-vault-fills"}, &out); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := tokenCommand([]string{"list"}, &out); err != nil {
		t.Fatal(err)
	}
	id := strings.Split(out.String(), "\t")[0]
	ctx := context.Background()
	give := func() {
		d, err := db.Open(ctx, filepath.Join(dir, "browserpier.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = d.Close() }()
		if _, err := d.Exec(`INSERT OR IGNORE INTO profiles (name, default_mode, auto_stop_minutes, screen_width, screen_height, handoff_policy, created_at, updated_at)
			VALUES ('mail', 'visual', 15, 1440, 900, 'pin', 0, 0)`); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec(`INSERT INTO vault_standing_approvals (id, token_id, profile, item_id, origin, path, field, mode, created_at, last_used_at)
			VALUES ('sa_1', ?, 'mail', 'item', 'https://mail.example.com', '/login', 'password', 'visual', 0, 0)`, id); err != nil {
			t.Fatal(err)
		}
	}
	left := func() int {
		d, err := db.Open(ctx, filepath.Join(dir, "browserpier.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = d.Close() }()
		var n int
		if err := d.QueryRow(`SELECT count(*) FROM vault_standing_approvals`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	give()
	if err := tokenCommand([]string{"set", id, "-vault-fills=false"}, &out); err != nil {
		t.Fatal(err)
	}
	if n := left(); n != 0 {
		t.Fatalf("after -vault-fills=false: %d left", n)
	}
	if err := tokenCommand([]string{"set", id, "-vault-fills=true"}, &out); err != nil {
		t.Fatal(err)
	}
	if n := left(); n != 0 {
		t.Fatalf("on again brought %d back", n)
	}
	give()
	if err := tokenCommand([]string{"revoke", id}, &out); err != nil {
		t.Fatal(err)
	}
	if n := left(); n != 0 {
		t.Fatalf("after revoke: %d left", n)
	}
}
