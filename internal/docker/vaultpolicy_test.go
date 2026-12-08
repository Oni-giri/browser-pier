package docker

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/mount"
)

func goldenVaultSpec() BrowserSpec {
	s := goldenSpec()
	s.VaultPolicy = "/srv/bp/" + VaultPolicyPath
	return s
}

func TestVaultPolicyIsMountedReadOnlyOnlyForALinkedProfile(t *testing.T) {
	_, host := browserConfig(goldenImage, "seccomp={}", "", goldenVaultSpec())
	if len(host.Mounts) != 4 {
		t.Fatalf("mounts %+v", host.Mounts)
	}
	var policy *mount.Mount
	for i, m := range host.Mounts {
		switch {
		case m.Target == VaultPolicyTarget:
			policy = &host.Mounts[i]
		case m.ReadOnly:
			t.Errorf("%s is read-only", m.Target)
		}
	}
	if policy == nil || policy.Type != mount.TypeBind || !policy.ReadOnly || policy.Source != "/srv/bp/policies/browserpier-vault.json" {
		t.Fatalf("policy mount %+v", policy)
	}
	// A profile without a login gets no policy and its three folders only.
	_, host = browserConfig(goldenImage, "seccomp={}", "", goldenSpec())
	if len(host.Mounts) != 3 {
		t.Fatalf("an unlinked profile's mounts %+v", host.Mounts)
	}
	for _, m := range host.Mounts {
		if m.Target == VaultPolicyTarget || m.ReadOnly {
			t.Fatalf("an unlinked profile got %+v", m)
		}
	}
	var p map[string]any
	if err := json.Unmarshal(VaultPolicyJSON, &p); err != nil || len(p) != 1 || p["PasswordManagerEnabled"] != false {
		t.Fatalf("the policy is %s (%v)", VaultPolicyJSON, err)
	}
}

func TestGuardTakesOnlyTheReadOnlyVaultPolicy(t *testing.T) {
	c := guardClient(t, false, appArmorPlan{try: []string{optBrowserPier, "", optUnconfined}, fallback: optUnconfined})
	if err := c.checkCreate(kindBrowser, c.browserCreateOptions(optBrowserPier, goldenVaultSpec())); err != nil {
		t.Fatalf("the policy mount refused: %v", err)
	}
	for _, w := range []struct {
		name   string
		change func(ms []mount.Mount) []mount.Mount
		field  string
	}{
		{"writable", func(ms []mount.Mount) []mount.Mount { ms[3].ReadOnly = false; return ms }, "HostConfig.Mounts[3].ReadOnly"},
		{"from a profile's folder", func(ms []mount.Mount) []mount.Mount {
			ms[3].Source = "/srv/bp/profiles/google/run/policy.json"
			return ms
		}, "HostConfig.Mounts[3].Source"},
		{"from the data dir's other policies", func(ms []mount.Mount) []mount.Mount {
			ms[3].Source = "/srv/bp/policies/other.json"
			return ms
		}, "HostConfig.Mounts[3].Source"},
		{"over the image's own policies", func(ms []mount.Mount) []mount.Mount {
			ms[3].Target = "/etc/chromium/policies/managed/browserpier.json"
			return ms
		}, "HostConfig.Mounts"}, // a fourth mount that isn't the policy
		{"the whole policies folder", func(ms []mount.Mount) []mount.Mount {
			ms[3].Target, ms[3].Source = "/etc/chromium/policies/managed", "/srv/bp/policies"
			return ms
		}, "HostConfig.Mounts"},
		{"twice", func(ms []mount.Mount) []mount.Mount { return append(ms, ms[3]) }, "HostConfig.Mounts"},
		{"a profile folder read-only", func(ms []mount.Mount) []mount.Mount { ms[0].ReadOnly = true; return ms }, "HostConfig.Mounts[0].ReadOnly"},
		{"with options", func(ms []mount.Mount) []mount.Mount {
			ms[3].BindOptions = &mount.BindOptions{Propagation: mount.PropagationRShared}
			return ms
		}, "HostConfig.Mounts[3].BindOptions"},
	} {
		o := c.browserCreateOptions(optBrowserPier, goldenVaultSpec())
		o.HostConfig.Mounts = w.change(o.HostConfig.Mounts)
		err := c.checkCreate(kindBrowser, o)
		if !errors.Is(err, ErrOutsideEnvelope) || !strings.Contains(err.Error(), w.field+" ") {
			t.Errorf("%s: %v, want %s refused", w.name, err, w.field)
		}
	}
}
