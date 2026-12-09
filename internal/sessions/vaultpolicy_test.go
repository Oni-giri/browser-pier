package sessions

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/docker"
	"github.com/Oni-giri/browser-pier/internal/profiles"
)

func TestAProfileWithALoginStartsWithThePasswordManagerOff(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	policy := filepath.Join(f.dir, "policies", "browserpier-vault.json")

	// No login: no policy, and the session says so.
	s := f.start(f.m)
	c, _ := f.rt.Container(s.ContainerID)
	if c.Spec.VaultPolicy != "" || s.PasswordManagerDisabled {
		t.Fatalf("an unlinked profile: policy %q, session %+v", c.Spec.VaultPolicy, s)
	}
	if _, err := os.Stat(policy); !os.IsNotExist(err) {
		t.Fatalf("the policy was written for an unlinked profile: %v", err)
	}
	// A login linked while it runs doesn't change the running session:
	// it was started without the policy.
	if err := f.m.Profiles().SetLogin(ctx, "google", profiles.Login{ItemID: "aaaaaaaa-0000-4000-8000-000000000001", Label: profiles.DefaultLoginLabel}); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.m.Live("google"); got.PasswordManagerDisabled {
		t.Fatal("linking changed the running session")
	}
	if _, err := f.m.Stop(ctx, s.ID); err != nil {
		t.Fatal(err)
	}

	// The next start mounts the policy, read-only, from BrowserPier's own
	// folder.
	s = f.start(f.m)
	c, _ = f.rt.Container(s.ContainerID)
	if !s.PasswordManagerDisabled || c.Spec.VaultPolicy != filepath.Join(f.layout.HostDataDir, docker.VaultPolicyPath) {
		t.Fatalf("a linked profile: policy %q, session %+v", c.Spec.VaultPolicy, s)
	}
	b, err := os.ReadFile(policy)
	if err != nil || !bytes.Equal(b, docker.VaultPolicyJSON) {
		t.Fatalf("the policy file: %q, %v", b, err)
	}
	if st, _ := os.Stat(policy); st.Mode().Perm() != 0o644 {
		t.Fatalf("the policy's mode is %v", st.Mode().Perm())
	}
	// It is kept: a restarted orchestrator reads it back.
	m2 := f.manager()
	if got, err := m2.Get(ctx, s.ID); err != nil || !got.PasswordManagerDisabled {
		t.Fatalf("after a restart: %+v, %v", got, err)
	}
	if _, err := f.m.Stop(ctx, s.ID); err != nil {
		t.Fatal(err)
	}

	// A policy file changed on disk is put right at the next start.
	if err := os.WriteFile(policy, []byte(`{"PasswordManagerEnabled": true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	s = f.start(f.m)
	if b, _ := os.ReadFile(policy); !bytes.Equal(b, docker.VaultPolicyJSON) {
		t.Fatalf("not rewritten: %s", b)
	}
	if _, err := f.m.Stop(ctx, s.ID); err != nil {
		t.Fatal(err)
	}

	// Unlinked again, the next start has no policy.
	if err := f.m.Profiles().Unlink(ctx, "google"); err != nil {
		t.Fatal(err)
	}
	s = f.start(f.m)
	if c, _ := f.rt.Container(s.ContainerID); c.Spec.VaultPolicy != "" || s.PasswordManagerDisabled {
		t.Fatalf("after unlinking: policy %q, session %+v", c.Spec.VaultPolicy, s)
	}
}
