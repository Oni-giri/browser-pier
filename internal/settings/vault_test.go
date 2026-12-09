package settings

import (
	"context"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/db"
	"github.com/Oni-giri/browser-pier/internal/vault"
)

func TestVaultSettings(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if c, err := s.VaultConfig(ctx); err != nil || c != (vault.Config{}) {
		t.Fatalf("before any save: %+v, %v", c, err)
	}
	want := vault.Config{URL: "https://vault.example.com", Email: "pier@example.com", ClientID: "user.22222222-2222-4222-8222-222222222222",
		ClientSecret: "secret-1", MasterPassword: "master-1"}
	if err := s.SaveVault(ctx, want); err != nil {
		t.Fatal(err)
	}
	if got, err := s.VaultConfig(ctx); err != nil || got != want {
		t.Fatalf("saved %+v, %v", got, err)
	}
	// Saving checks, and never echoes what was typed.
	bad := want
	bad.URL = "https://user:hunter2@vault.example.com"
	if err := s.SaveVault(ctx, bad); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("a URL with a password: %v", err)
	}
	if got, _ := s.VaultConfig(ctx); got != want {
		t.Fatal("a refused save changed the settings")
	}
	// The last error is kept until the settings change.
	at := time.Date(2026, 12, 8, 9, 30, 0, 0, time.UTC)
	if err := s.SetVaultLastError(ctx, vault.LastError{At: at, Message: "the vault answered 500"}); err != nil {
		t.Fatal(err)
	}
	if e, err := s.VaultLastError(ctx); err != nil || e.Message != "the vault answered 500" || !e.At.Equal(at) {
		t.Fatalf("last error %+v, %v", e, err)
	}
	if err := s.SaveVault(ctx, vault.Config{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.VaultConfig(ctx); got != (vault.Config{}) {
		t.Fatalf("an empty save left %+v", got)
	}
	if e, _ := s.VaultLastError(ctx); e != (vault.LastError{}) {
		t.Fatalf("new settings kept the old error %+v", e)
	}
	_ = s.SetVaultLastError(ctx, vault.LastError{At: at, Message: "x"})
	if err := s.SetVaultLastError(ctx, vault.LastError{}); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.VaultLastError(ctx); e != (vault.LastError{}) {
		t.Fatalf("not cleared: %+v", e)
	}
}

func TestVaultDeviceIDIsMadeOnceAndKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "browserpier.db")
	ctx := context.Background()
	d, err := db.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	s := New(d)
	id, err := s.VaultDeviceID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(id) {
		t.Fatalf("device ID %q isn't a v4 UUID", id)
	}
	if again, _ := s.VaultDeviceID(ctx); again != id {
		t.Fatalf("a second call made %q", again)
	}
	// Removing the settings keeps it: setting the vault up again is the
	// same device.
	if err := s.SaveVault(ctx, vault.Config{}); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
	d, err = db.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	if again, _ := New(d).VaultDeviceID(ctx); again != id {
		t.Fatalf("after a restart: %q, want %q", again, id)
	}
}
