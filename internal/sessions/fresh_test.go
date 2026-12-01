package sessions

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestStartFreshForgetsTabsAndKeepsCookies(t *testing.T) {
	f := newFixture(t)
	chrome := f.layout.dir("google", "chrome")
	outside := t.TempDir()
	write := func(name string) {
		t.Helper()
		p := filepath.Join(chrome, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	exists := func(name string) bool {
		_, err := os.Lstat(filepath.Join(chrome, name))
		return err == nil
	}
	tabs := []string{"Default/Sessions/Session_1", "Default/Sessions/Tabs_1", "Default/Current Session", "Default/Last Tabs"}
	kept := []string{"Default/Cookies", "Default/Session Storage/000003.log", "Default/Preferences", "Local State"}
	for _, n := range append(tabs, kept...) {
		write(n)
	}

	// Normal start keeps saved tabs.
	s, attached, err := f.m.StartWith(context.Background(), "google", StartOptions{})
	if err != nil || attached {
		t.Fatalf("normal start = %+v, attached %t, %v", s, attached, err)
	}
	if !exists(tabs[0]) {
		t.Fatal("normal start removed saved tabs")
	}

	// Fresh start while already running attaches and leaves the running session alone.
	again, attached, err := f.m.StartWith(context.Background(), "google", StartOptions{Fresh: true})
	if err != nil || !attached || again.ID != s.ID {
		t.Fatalf("fresh start while running = %+v, attached %t, %v", again, attached, err)
	}
	if !exists(tabs[0]) {
		t.Fatal("fresh start while running touched the running profile's saved tabs")
	}
	f.stop(s.ID)

	// Fresh start from stopped removes saved tabs and keeps cookies/storage.
	s, attached, err = f.m.StartWith(context.Background(), "google", StartOptions{FromApp: true, Fresh: true})
	if err != nil || attached {
		t.Fatalf("fresh start = %+v, attached %t, %v", s, attached, err)
	}
	for _, n := range tabs {
		if exists(n) {
			t.Errorf("%s is still there after a fresh start", n)
		}
	}
	for _, n := range kept {
		if !exists(n) {
			t.Errorf("%s was removed by a fresh start", n)
		}
	}
	act := f.m.Activity(s.ID)
	if len(act) == 0 || act[0].What != startedCleanFromApp {
		t.Errorf("activity = %+v, want %q first", act, startedCleanFromApp)
	}
	f.stop(s.ID)

	// A symlink left in Default/Sessions is removed without following it.
	if err := os.WriteFile(filepath.Join(outside, "keep"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(chrome, "Default", "Sessions")); err != nil {
		t.Fatal(err)
	}
	s, attached, err = f.m.StartWith(context.Background(), "google", StartOptions{Fresh: true})
	if err != nil || attached {
		t.Fatalf("fresh start with symlink = %+v, attached %t, %v", s, attached, err)
	}
	if exists("Default/Sessions") {
		t.Error("the symlink in Default/Sessions is still there")
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Errorf("a file outside the profile was removed through the symlink: %v", err)
	}
	f.stop(s.ID)
}

func TestStartFreshWaitsForStoppingSession(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.m)
	chrome := f.layout.dir("google", "chrome")
	tabFile := filepath.Join(chrome, "Default", "Sessions", "Session_1")
	if err := os.MkdirAll(filepath.Dir(tabFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tabFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	stopStarted := make(chan struct{})
	releaseStop := make(chan struct{})
	f.rt.Mu.Lock()
	f.rt.BeforeStop = func(string) {
		close(stopStarted)
		<-releaseStop
	}
	f.rt.Mu.Unlock()

	stopDone := make(chan error, 1)
	go func() {
		_, err := f.m.Stop(context.Background(), s.ID)
		stopDone <- err
	}()
	<-stopStarted

	startDone := make(chan struct {
		s        Session
		attached bool
		err      error
	}, 1)
	go func() {
		ns, att, err := f.m.StartWith(context.Background(), "google", StartOptions{Fresh: true})
		startDone <- struct {
			s        Session
			attached bool
			err      error
		}{ns, att, err}
	}()

	close(releaseStop)
	if err := <-stopDone; err != nil {
		t.Fatal(err)
	}
	res := <-startDone
	if res.err != nil || res.attached || res.s.ID == s.ID {
		t.Fatalf("fresh start after stopping = %+v", res)
	}
	if _, err := os.Stat(tabFile); !os.IsNotExist(err) {
		t.Fatalf("saved tab file survived fresh start after stopping: %v", err)
	}
	f.rt.Mu.Lock()
	f.rt.BeforeStop = nil
	f.rt.Mu.Unlock()
	f.stop(res.s.ID)
}
