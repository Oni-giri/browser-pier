package sessions

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/docker"
	"github.com/Oni-giri/browser-pier/internal/profiles"
)

func TestImportStateInvisibleToAgentsAndRefusesOperations(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	inImport := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)

	go func() {
		done <- f.m.RunImport(ctx, "google", nil, func(_ context.Context, _ string) error {
			close(inImport)
			<-release
			return nil
		})
	}()
	<-inImport

	// Invisible to List and Live.
	if _, ok := f.m.Live("google"); ok {
		t.Fatal("importing profile appeared in Live")
	}
	if list := f.m.List(); len(list) != 0 {
		t.Fatalf("importing profile appeared in List: %+v", list)
	}
	if f.m.ImportingCount() != 1 || !f.m.IsImporting("google") {
		t.Fatal("importing count/flag not set")
	}

	// Refused by Start, Hold, DeleteProfile, Screenshot, TakeControl.
	if _, _, err := f.m.Start(ctx, "google", ""); !errors.Is(err, ErrProfileHeld) {
		t.Fatalf("Start while importing = %v, want ErrProfileHeld", err)
	}
	if _, err := f.m.Hold("google"); !errors.Is(err, ErrProfileHeld) {
		t.Fatalf("Hold while importing = %v, want ErrProfileHeld", err)
	}
	if err := f.m.DeleteProfile(ctx, "google"); !errors.Is(err, ErrProfileHeld) {
		t.Fatalf("DeleteProfile while importing = %v, want ErrProfileHeld", err)
	}
	if _, err := f.m.Screenshot(ctx, "google", 640); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Screenshot while importing = %v, want ErrNotRunning", err)
	}

	// Recorded in profiles.import_state before container starts, and container has BROWSERPIER_NO_NETWORK=true.
	p, err := f.m.Profiles().Get(ctx, "google")
	if err != nil || p.ImportState != profiles.ImportExisting {
		t.Fatalf("import_state during import = %q, err=%v", p.ImportState, err)
	}
	f.rt.Mu.Lock()
	var impSpec docker.BrowserSpec
	for _, c := range f.rt.Containers {
		impSpec = c.Spec
	}
	f.rt.Mu.Unlock()
	if !slices.Contains(impSpec.Env, "BROWSERPIER_NO_NETWORK=true") || !slices.Contains(impSpec.Env, "BROWSERPIER_GEOIP_URL=") {
		t.Fatalf("import container env missing offline flags: %v", impSpec.Env)
	}

	// Counted by Memory, never chosen by longestIdle or stopIdle.
	f.m.SetMemoryLimit(2<<30, 1<<30)
	f.rt.Memory = 500 << 20
	rep := f.m.Memory(ctx)
	if len(rep.Browsers) != 1 || rep.Browsers[0].Profile != "google" || rep.Browsers[0].Why != "importing" {
		t.Fatalf("Memory during import = %+v", rep)
	}
	if victim, _ := f.m.longestIdle(); victim != "" {
		t.Fatalf("longestIdle picked importing browser: %q", victim)
	}
	f.m.stopIdle(ctx)
	if !f.m.IsImporting("google") {
		t.Fatal("stopIdle stopped importing browser")
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("RunImport failed: %v", err)
	}
	if f.m.ImportingCount() != 0 {
		t.Fatal("importing count not cleared")
	}
	p, _ = f.m.Profiles().Get(ctx, "google")
	if p.ImportState != profiles.ImportNone {
		t.Fatalf("import_state after success = %q", p.ImportState)
	}
	// Normal start works after import finishes.
	s := f.start(f.m)
	f.stop(s.ID)
}

func TestImportNeverEvictsRunningBrowserWhenMemoryFull(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if _, err := f.m.Profiles().Create(ctx, profiles.New("other")); err != nil {
		t.Fatal(err)
	}
	f.m.SetMemoryLimit(1<<30, 1<<30)
	f.rt.Memory = 800 << 20
	s := f.start(f.m) // "google" running and idle

	var noRoom *NoRoomError
	err := f.m.RunImport(ctx, "other", nil, func(context.Context, string) error {
		t.Error("fn should not run when memory is full")
		return nil
	})
	if !errors.As(err, &noRoom) {
		t.Fatalf("RunImport when full = %v, want *NoRoomError", err)
	}
	// "google" must still be running (never evicted).
	if live, ok := f.m.Live("google"); !ok || live.ID != s.ID {
		t.Fatalf("idle browser was evicted for import: %+v, %t", live, ok)
	}
	f.stop(s.ID)
}

func TestImportFailureDeletesNewProfileAndKeepsExisting(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// New profile deleted on failure.
	np := profiles.New("fresh-fail")
	err := f.m.RunImport(ctx, "fresh-fail", &np, func(context.Context, string) error {
		return errors.New("setting cookies for example.com failed")
	})
	if err == nil || !strings.Contains(err.Error(), "example.com") {
		t.Fatalf("err = %v", err)
	}
	if _, gerr := f.m.Profiles().Get(ctx, "fresh-fail"); !errors.Is(gerr, profiles.ErrNotFound) {
		t.Fatalf("failed new profile still exists: %v", gerr)
	}

	// Existing profile kept on failure.
	err = f.m.RunImport(ctx, "google", nil, func(context.Context, string) error {
		return errors.New("setting cookies for bad.example failed")
	})
	if err == nil {
		t.Fatal("expected failure")
	}
	p, gerr := f.m.Profiles().Get(ctx, "google")
	if gerr != nil || p.ImportState != profiles.ImportNone {
		t.Fatalf("existing profile after handled failure = %+v, %v", p, gerr)
	}
}

func TestStopImportsCancelsAndStopsGracefully(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	inImport := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- f.m.RunImport(ctx, "google", nil, func(ictx context.Context, _ string) error {
			close(inImport)
			<-ictx.Done()
			return ictx.Err()
		})
	}()
	<-inImport

	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := f.m.StopImports(sctx); err != nil {
		t.Fatalf("StopImports: %v", err)
	}
	if err := <-done; err == nil {
		t.Fatal("expected cancelled import error")
	}
	if f.m.ImportingCount() != 0 {
		t.Fatal("import still tracked after StopImports")
	}
	p, _ := f.m.Profiles().Get(ctx, "google")
	if p.ImportState != profiles.ImportInterrupted {
		t.Fatalf("import_state after shutdown cancel = %q, want interrupted", p.ImportState)
	}
}

func TestReconcileCleansUpInterruptedImports(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if _, err := f.m.Profiles().Create(ctx, profiles.New("created-mid")); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Profiles().SetImportState(ctx, "created-mid", profiles.ImportNew); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Profiles().SetImportState(ctx, "google", profiles.ImportExisting); err != nil {
		t.Fatal(err)
	}
	// Simulate an orphaned import container left running without a sessions row.
	if err := os.MkdirAll(f.layout.dir("google", "run"), 0o700); err != nil {
		t.Fatal(err)
	}
	cid, err := f.rt.Create(ctx, docker.BrowserSpec{
		Name: containerName("google"), Profile: "google", Session: "import-abc",
		ControlDir: f.layout.dir("google", "run"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.rt.Start(ctx, cid); err != nil {
		t.Fatal(err)
	}

	f.m.Close()
	m2 := f.manager()
	if err := m2.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := m2.Live("google"); ok {
		t.Fatal("reconcile adopted import container as live session")
	}
	if _, err := m2.Profiles().Get(ctx, "created-mid"); !errors.Is(err, profiles.ErrNotFound) {
		t.Fatalf("interrupted new profile not deleted: %v", err)
	}
	p, err := m2.Profiles().Get(ctx, "google")
	if err != nil || p.ImportState != profiles.ImportInterrupted {
		t.Fatalf("existing profile import_state = %q, err=%v; want interrupted", p.ImportState, err)
	}
}
