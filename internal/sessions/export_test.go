package sessions

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/docker"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/seedimport"
)

// TestExportHoldsProfileOfflineAndInvisible: while a cookie export reads a
// profile, its browser has no network, agents can't see or start it, it
// can't be held, deleted or evicted, and it marks no import_state; the
// offline step runs after the browser has stopped, still held.
func TestExportHoldsProfileOfflineAndInvisible(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	inOnline := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	var offlineDir string
	var heldOffline, containersOffline bool
	go func() {
		done <- f.m.RunExport(ctx, "google", func(_ context.Context, sock string) error {
			if sock != f.layout.ControlSocket("google") {
				t.Errorf("control socket = %q", sock)
			}
			close(inOnline)
			<-release
			return nil
		}, func(_ context.Context, dir string) error {
			offlineDir = dir
			_, err := f.m.Hold("google")
			heldOffline = errors.Is(err, ErrProfileHeld)
			f.rt.Mu.Lock()
			containersOffline = len(f.rt.Containers) == 0
			f.rt.Mu.Unlock()
			return nil
		})
	}()
	<-inOnline

	if _, ok := f.m.Live("google"); ok || len(f.m.List()) != 0 {
		t.Fatal("exporting profile visible to agents")
	}
	if _, _, err := f.m.Start(ctx, "google", ""); !errors.Is(err, ErrProfileHeld) {
		t.Fatalf("Start while exporting = %v, want ErrProfileHeld", err)
	}
	if _, err := f.m.Hold("google"); !errors.Is(err, ErrProfileHeld) {
		t.Fatalf("Hold while exporting = %v, want ErrProfileHeld", err)
	}
	if err := f.m.DeleteProfile(ctx, "google"); !errors.Is(err, ErrProfileHeld) {
		t.Fatalf("DeleteProfile while exporting = %v, want ErrProfileHeld", err)
	}
	if err := f.m.RunImport(ctx, "google", nil, func(context.Context, string) error { return nil }); !errors.Is(err, ErrProfileHeld) {
		t.Fatalf("RunImport while exporting = %v, want ErrProfileHeld", err)
	}
	if p, err := f.m.Profiles().Get(ctx, "google"); err != nil || p.ImportState != profiles.ImportNone {
		t.Fatalf("import_state during export = %q, %v", p.ImportState, err)
	}
	f.rt.Mu.Lock()
	var spec docker.BrowserSpec
	for _, c := range f.rt.Containers {
		spec = c.Spec
	}
	f.rt.Mu.Unlock()
	if !slices.Contains(spec.Env, "BROWSERPIER_NO_NETWORK=true") || !slices.Contains(spec.Env, "BROWSERPIER_GEOIP_URL=") {
		t.Fatalf("export container env missing offline flags: %v", spec.Env)
	}
	f.m.SetMemoryLimit(2<<30, 1<<30)
	f.rt.Memory = 500 << 20
	if rep := f.m.Memory(ctx); len(rep.Browsers) != 1 || rep.Browsers[0].Why != "exporting" {
		t.Fatalf("Memory during export = %+v", rep)
	}
	f.m.stopIdle(ctx)
	if !f.m.IsImporting("google") {
		t.Fatal("stopIdle stopped the export browser")
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("RunExport: %v", err)
	}
	if offlineDir != f.layout.dir("google") {
		t.Fatalf("offline step got %q", offlineDir)
	}
	if !heldOffline {
		t.Fatal("the profile wasn't held during the offline step")
	}
	if !containersOffline {
		t.Fatal("the offline step ran before the browser's container was gone")
	}
	if f.m.IsImporting("google") {
		t.Fatal("still held after the export")
	}
	s := f.start(f.m)
	f.stop(s.ID)
}

func TestExportRefusesRunningAndHeldProfiles(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	never := func(context.Context, string) error {
		t.Error("ran against a profile that isn't free")
		return nil
	}
	s := f.start(f.m)
	if err := f.m.RunExport(ctx, "google", never, never); !errors.Is(err, ErrProfileBusy) {
		t.Fatalf("RunExport of a running profile = %v, want ErrProfileBusy", err)
	}
	f.stop(s.ID)
	release, err := f.m.Hold("google")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.m.RunExport(ctx, "google", never, never); !errors.Is(err, ErrProfileHeld) {
		t.Fatalf("RunExport of a held profile = %v, want ErrProfileHeld", err)
	}
	release()
	if err := f.m.RunExport(ctx, "nobody", never, never); !errors.Is(err, profiles.ErrNotFound) {
		t.Fatalf("RunExport of a missing profile = %v, want ErrNotFound", err)
	}
}

func TestExportOnlineFailureSkipsOffline(t *testing.T) {
	f := newFixture(t)
	boom := errors.New("couldn't read the profile's cookies")
	err := f.m.RunExport(context.Background(), "google", func(context.Context, string) error { return boom },
		func(context.Context, string) error {
			t.Error("offline step ran after the online step failed")
			return nil
		})
	if !errors.Is(err, boom) {
		t.Fatalf("RunExport = %v, want %v", err, boom)
	}
	if f.m.IsImporting("google") {
		t.Fatal("still held after a failed export")
	}
}

func TestStopImportsStopsExport(t *testing.T) {
	f := newFixture(t)
	in := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- f.m.RunExport(context.Background(), "google", func(ctx context.Context, _ string) error {
			close(in)
			<-ctx.Done()
			return ctx.Err()
		}, func(context.Context, string) error {
			t.Error("offline step ran after shutdown")
			return nil
		})
	}()
	<-in
	if err := f.m.StopImports(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("an export stopped by shutdown reported success")
	}
}

// TestReconcileSweepsLocalStorageCopies: copies a crash left in profile
// folders go at startup; nothing else in them does.
func TestReconcileSweepsLocalStorageCopies(t *testing.T) {
	f := newFixture(t)
	left := filepath.Join(f.layout.dir("google"), seedimport.LocalStorageScratchPrefix+"123", "000003.log")
	keep := filepath.Join(f.layout.dir("google"), "chrome", "Default", "Local Storage", "leveldb", "CURRENT")
	for _, p := range []string{left, keep} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m2 := f.manager()
	if err := m2.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(left)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("leftover copy survived Reconcile: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("Reconcile removed the profile's own localStorage: %v", err)
	}
}
