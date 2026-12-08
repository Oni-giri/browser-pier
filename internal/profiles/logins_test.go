package profiles

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestLoginLabels(t *testing.T) {
	for _, ok := range []string{"login 1", "  Work mail  ", "a", "x.y_z-1", strings.Repeat("a", 32)} {
		if _, err := CleanLoginLabel(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "   ", strings.Repeat("a", 33), "mail@example.com", "é", "a/b", "tab\there", "<b>", "login\n1"} {
		if _, err := CleanLoginLabel(bad); !errors.Is(err, ErrLoginLabel) {
			t.Errorf("%q accepted: %v", bad, err)
		}
	}
	if got, _ := CleanLoginLabel("  Work mail "); got != "Work mail" {
		t.Errorf("not trimmed: %q", got)
	}
	if err := (Login{ItemID: "abc", Label: " untrimmed"}).Check(); err == nil {
		t.Error("an untrimmed label passed Check")
	}
	if err := (Login{ItemID: "../x", Label: "login 1"}).Check(); err == nil {
		t.Error("a bad item ID passed Check")
	}
}

func TestSetLoginKeepsOnePerProfile(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	for _, name := range []string{"google", "github"} {
		if _, err := s.Create(ctx, New(name)); err != nil {
			t.Fatal(err)
		}
	}
	if has, err := s.HasLogin(ctx, "google"); err != nil || has {
		t.Fatalf("a new profile has a login: %v, %v", has, err)
	}
	first := Login{ItemID: "aaaaaaaa-0000-4000-8000-000000000001", Label: DefaultLoginLabel}
	if err := s.SetLogin(ctx, "google", first); err != nil {
		t.Fatal(err)
	}
	second := Login{ItemID: "aaaaaaaa-0000-4000-8000-000000000002", Label: "Work"}
	if err := s.SetLogin(ctx, "google", second); err != nil {
		t.Fatal(err)
	}
	got, err := s.Logins(ctx, "google")
	if err != nil || len(got) != 1 || got[0] != second {
		t.Fatalf("after relinking: %+v, %v; want only the second", got, err)
	}
	if has, _ := s.HasLogin(ctx, "google"); !has {
		t.Fatal("HasLogin after linking")
	}
	if got, _ := s.Logins(ctx, "github"); len(got) != 0 {
		t.Fatalf("another profile got %+v", got)
	}
	if err := s.SetLogin(ctx, "nobody", first); !errors.Is(err, ErrNotFound) {
		t.Fatalf("linking to no profile: %v", err)
	}
	if err := s.SetLogin(ctx, "github", Login{ItemID: "x", Label: ""}); err == nil {
		t.Fatal("an empty label was linked")
	}
	// An update of the profile's settings leaves the link alone.
	p, _ := s.Get(ctx, "google")
	p.AutoStop = 0
	if _, err := s.Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Logins(ctx, "google"); len(got) != 1 {
		t.Fatal("Update dropped the link")
	}
	if err := s.Unlink(ctx, "google"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Logins(ctx, "google"); len(got) != 0 {
		t.Fatalf("after unlinking: %+v", got)
	}
	// A deleted profile's link goes with it; a new profile of the same
	// name starts without one.
	if err := s.SetLogin(ctx, "github", first); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "github"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, New("github")); err != nil {
		t.Fatal(err)
	}
	if has, _ := s.HasLogin(ctx, "github"); has {
		t.Fatal("a new profile inherited a deleted one's login")
	}
}
