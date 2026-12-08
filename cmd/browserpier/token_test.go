package main

import (
	"bytes"
	"strings"
	"testing"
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
