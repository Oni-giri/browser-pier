package sessions

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/docker"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/recording"
	"github.com/Oni-giri/browser-pier/internal/sessions/sessionstest"
)

func TestReconcileMissingContainerAcrossLiveStates(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	cases := []struct {
		profile string
		state   State
	}{
		{"google", Running},
		{"p-starting", Starting},
		{"p-help", NeedsHelp},
		{"p-stopping", Stopping},
	}
	ids := make(map[string]string, len(cases))
	for _, tc := range cases {
		if tc.profile != "google" {
			if _, err := f.m.Profiles().Create(ctx, profiles.New(tc.profile)); err != nil {
				t.Fatal(err)
			}
		}
		s, _, err := f.m.Start(ctx, tc.profile, "")
		if err != nil {
			t.Fatal(err)
		}
		ids[tc.profile] = s.ID
	}
	f.m.Close()

	for _, tc := range cases {
		s := f.stored(ids[tc.profile])
		if tc.state != Running {
			if _, err := f.m.db.ExecContext(ctx, `UPDATE sessions SET state = ? WHERE id = ?`, tc.state, s.ID); err != nil {
				t.Fatal(err)
			}
		}
		f.rt.Exit(s.ContainerID, 0)
		if err := f.rt.Remove(ctx, s.ContainerID); err != nil {
			t.Fatal(err)
		}
	}

	m := f.manager()
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		if live, ok := m.Live(tc.profile); ok {
			t.Errorf("%s (%s): still live after reconcile: %+v", tc.profile, tc.state, live)
		}
		got := f.stored(ids[tc.profile])
		if got.State != Failed || !strings.Contains(got.Error, "gone") {
			t.Errorf("%s (%s): stored = %+v, want Failed with gone error", tc.profile, tc.state, got)
		}
	}
}

func TestReconcileCreatedContainerAbortsSession(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	s := f.start(f.m)
	f.m.Close()

	if _, err := f.m.db.ExecContext(ctx, `UPDATE sessions SET state = ? WHERE id = ?`, Starting, s.ID); err != nil {
		t.Fatal(err)
	}
	f.rt.Exit(s.ContainerID, 0)
	f.rt.Mu.Lock()
	f.rt.Containers[s.ContainerID].State = "created"
	f.rt.Mu.Unlock()

	m := f.manager()
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if live, ok := m.Live("google"); ok {
		t.Fatalf("created container stayed live: %+v", live)
	}
	got := f.stored(s.ID)
	if got.State != Failed || !strings.Contains(got.Error, "before the browser started") {
		t.Fatalf("stored = %+v, want Failed before the browser started", got)
	}
	if _, ok := f.rt.Container(s.ContainerID); ok {
		t.Fatal("created container was not removed")
	}
}

func TestReconcileStartingCurrentContainerAwaitsReady(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	var healthzGate atomic.Bool
	var fenceCalls atomic.Int32
	var clipCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		if !healthzGate.Load() {
			http.Error(w, "starting", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("POST /input/release", func(w http.ResponseWriter, r *http.Request) {
		fenceCalls.Add(1)
		sessionstest.AnswerLift(w, r)
	})
	mux.HandleFunc("DELETE /input/clipboard", func(w http.ResponseWriter, _ *http.Request) {
		clipCalls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})
	healthzGate.Store(true)
	f.rt.Control = mux
	s := f.start(f.m)
	f.m.Close()

	if _, err := f.m.db.ExecContext(ctx, `UPDATE sessions SET state = ? WHERE id = ?`, Starting, s.ID); err != nil {
		t.Fatal(err)
	}
	healthzGate.Store(false)

	m := f.manager()
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if live, ok := m.Live("google"); !ok || live.ID != s.ID || live.State != Starting {
		t.Fatalf("live after reconcile = %+v, %t; want Starting", live, ok)
	}
	if fenceCalls.Load() != 0 || clipCalls.Load() != 0 {
		t.Errorf("Starting session triggered fence=%d clipboard=%d", fenceCalls.Load(), clipCalls.Load())
	}

	healthzGate.Store(true)
	eventually(t, "starting session to become running", func() bool {
		live, ok := m.Live("google")
		return ok && live.State == Running
	})
	if got := f.stored(s.ID); got.State != Running {
		t.Fatalf("stored state = %s, want Running", got.State)
	}
}

func TestReconcileStoppingCurrentVsOutdatedSyncBoundary(t *testing.T) {
	t.Run("current_async", func(t *testing.T) {
		f := newFixture(t)
		ctx := context.Background()
		s := f.start(f.m)
		f.m.Close()
		if _, err := f.m.db.ExecContext(ctx, `UPDATE sessions SET state = ? WHERE id = ?`, Stopping, s.ID); err != nil {
			t.Fatal(err)
		}

		stopStarted := make(chan struct{})
		allowStop := make(chan struct{})
		unblockStop := sync.OnceFunc(func() { close(allowStop) })
		var once sync.Once
		f.rt.BeforeStop = func(id string) {
			if id == s.ContainerID {
				once.Do(func() { close(stopStarted) })
				<-allowStop
			}
		}

		m := f.manager()
		done := make(chan error, 1)
		go func() {
			defer close(done)
			done <- m.Reconcile(ctx)
		}()
		t.Cleanup(func() {
			unblockStop()
			for range done {
			}
		})

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Reconcile = %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Reconcile blocked on a current Stopping container; want async stopContainer")
		}
		select {
		case <-stopStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("async stopContainer never called rt.Stop")
		}
		unblockStop()
		eventually(t, "current stopping session to end", func() bool {
			return f.stored(s.ID).State == Stopped
		})
	})

	t.Run("outdated_sync", func(t *testing.T) {
		f := newFixture(t)
		ctx := context.Background()
		s := f.start(f.m)
		f.m.Close()
		if _, err := f.m.db.ExecContext(ctx, `UPDATE sessions SET state = ? WHERE id = ?`, Stopping, s.ID); err != nil {
			t.Fatal(err)
		}
		f.rt.Mu.Lock()
		f.rt.Containers[s.ContainerID].Version = "old-spec"
		f.rt.Mu.Unlock()

		stopStarted := make(chan struct{})
		allowStop := make(chan struct{})
		unblockStop := sync.OnceFunc(func() { close(allowStop) })
		var once sync.Once
		f.rt.BeforeStop = func(id string) {
			if id == s.ContainerID {
				once.Do(func() { close(stopStarted) })
				<-allowStop
			}
		}

		m := f.manager()
		done := make(chan error, 1)
		go func() {
			defer close(done)
			done <- m.Reconcile(ctx)
		}()
		t.Cleanup(func() {
			unblockStop()
			for range done {
			}
		})

		select {
		case <-stopStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("outdated Stopping container did not invoke rt.Stop")
		}
		select {
		case err := <-done:
			t.Fatalf("Reconcile returned (%v) before outdated Stopping container finished stopping", err)
		case <-time.After(150 * time.Millisecond):
		}

		unblockStop()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Reconcile = %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Reconcile did not return after outdated Stopping container stopped")
		}
		eventually(t, "outdated stopping session to end", func() bool {
			return f.stored(s.ID).State == Stopped
		})
	})
}

func TestReconcileNeedsHelpAndHadFillsVariants(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for _, name := range []string{"help-old", "help-filled"} {
		if _, err := f.m.Profiles().Create(ctx, profiles.New(name)); err != nil {
			t.Fatal(err)
		}
	}

	var fenceCalls, clipCalls, chooserCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("POST /input/release", func(w http.ResponseWriter, r *http.Request) {
		fenceCalls.Add(1)
		sessionstest.AnswerLift(w, r)
	})
	mux.HandleFunc("DELETE /input/clipboard", func(w http.ResponseWriter, _ *http.Request) {
		clipCalls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /chooser/restart", func(w http.ResponseWriter, _ *http.Request) {
		chooserCalls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})
	f.rt.Control = mux

	// 1) NeedsHelp with open handoff, current spec, no prior takeover (gen=0)
	helpOpen := f.start(f.m)
	epochOpen, err := f.m.OpenHelp(helpOpen.ID)
	if err != nil {
		t.Fatal(err)
	}
	openHandoffRow(t, f.m, helpOpen, epochOpen)

	// 2) NeedsHelp with outdated spec
	helpOld, _, err := f.m.Start(ctx, "help-old", "")
	if err != nil {
		t.Fatal(err)
	}
	epochOld, err := f.m.OpenHelp(helpOld.ID)
	if err != nil {
		t.Fatal(err)
	}
	openHandoffRow(t, f.m, helpOld, epochOld)

	// 3) NeedsHelp with HadFills
	helpFilled, _, err := f.m.Start(ctx, "help-filled", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.m.RegisterSecret(helpFilled.ID, "secret-value-xyz"); err != nil {
		t.Fatal(err)
	}
	epochFilled, err := f.m.OpenHelp(helpFilled.ID)
	if err != nil {
		t.Fatal(err)
	}
	openHandoffRow(t, f.m, helpFilled, epochFilled)

	f.m.Close()

	// Wait briefly so OpenHelp's own chooser restart goroutine settles, then zero counters.
	time.Sleep(100 * time.Millisecond)
	fenceCalls.Store(0)
	clipCalls.Store(0)
	chooserCalls.Store(0)

	f.rt.Mu.Lock()
	f.rt.Containers[helpOld.ContainerID].Version = "old"
	f.rt.Mu.Unlock()

	m := f.manager()
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}

	// Open handoff stays NeedsHelp, fenced + clipboard emptied, no chooser restart (gen==0).
	if live, ok := m.Live("google"); !ok || live.State != NeedsHelp {
		t.Fatalf("helpOpen after reconcile = %+v, %t; want NeedsHelp", live, ok)
	}
	if fenceCalls.Load() != 1 || clipCalls.Load() != 1 {
		t.Errorf("helpOpen fence=%d clip=%d, want 1, 1", fenceCalls.Load(), clipCalls.Load())
	}
	time.Sleep(100 * time.Millisecond)
	if chooserCalls.Load() != 0 {
		t.Errorf("helpOpen with gen=0 and open handoff restarted choosers %d times, want 0", chooserCalls.Load())
	}
	if _, _, err := m.AgentInput(ctx, helpOpen.ID, "tok"); err == nil {
		t.Error("AgentInput succeeded while NeedsHelp remained open")
	}

	// Outdated NeedsHelp and HadFills NeedsHelp are stopped cleanly.
	for _, tc := range []struct {
		name, profile, id string
	}{
		{"help-old", "help-old", helpOld.ID},
		{"help-filled", "help-filled", helpFilled.ID},
	} {
		if live, ok := m.Live(tc.profile); ok {
			t.Errorf("%s stayed live: %+v", tc.name, live)
		}
		if got := f.stored(tc.id); got.State != Stopped {
			t.Errorf("%s stored state = %s, want Stopped", tc.name, got.State)
		}
	}
}

func TestReconcileOrphanedContainersByStateAndTiming(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.m.Close()

	f.rt.Mu.Lock()
	f.rt.Containers["stray-running"] = &sessionstest.FakeContainer{
		ID: "stray-running", State: "running", Exited: make(chan struct{}),
		Spec: docker.BrowserSpec{Name: "browserpier-stray-running"},
	}
	f.rt.Containers["stray-created"] = &sessionstest.FakeContainer{
		ID: "stray-created", State: "created", Exited: make(chan struct{}),
		Spec: docker.BrowserSpec{Name: "browserpier-stray-created"},
	}
	f.rt.Containers["stray-exited"] = &sessionstest.FakeContainer{
		ID: "stray-exited", State: "exited", Exited: make(chan struct{}),
		Spec: docker.BrowserSpec{Name: "browserpier-stray-exited"},
	}
	f.rt.Mu.Unlock()

	var stoppedMu sync.Mutex
	var stopped []string
	f.rt.BeforeStop = func(id string) {
		stoppedMu.Lock()
		stopped = append(stopped, id)
		stoppedMu.Unlock()
	}

	m := f.manager()
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	// Strays are removed synchronously before Reconcile returns.
	for _, id := range []string{"stray-running", "stray-created", "stray-exited"} {
		if _, ok := f.rt.Container(id); ok {
			t.Errorf("stray %s still present when Reconcile returned", id)
		}
	}
	stoppedMu.Lock()
	defer stoppedMu.Unlock()
	if len(stopped) != 1 || stopped[0] != "stray-running" {
		t.Errorf("rt.Stop called on %v, want only [stray-running]", stopped)
	}

	// A running stray whose Stop fails is not fatal, logs a warning, and is not removed.
	f.rt.Mu.Lock()
	f.rt.Containers["stray-stuck"] = &sessionstest.FakeContainer{
		ID: "stray-stuck", State: "running", Exited: make(chan struct{}),
		Spec: docker.BrowserSpec{Name: "browserpier-stray-stuck"},
	}
	f.rt.StopErr = errors.New("cannot stop stray")
	f.rt.BeforeStop = nil
	f.rt.Mu.Unlock()

	var logs bytes.Buffer
	m2 := f.manager()
	m2.log = slog.New(slog.NewTextHandler(&logs, nil))
	if err := m2.Reconcile(ctx); err != nil {
		t.Fatalf("stray stop failure should not be fatal: %v", err)
	}
	if _, ok := f.rt.Container("stray-stuck"); !ok {
		t.Error("stray container was removed despite Stop failing")
	}
	if !strings.Contains(logs.String(), "cannot stop stray") {
		t.Errorf("expected warning about stray stop failure, got:\n%s", logs.String())
	}
}

func TestReconcileExactPhaseAndRecoveryOrdering(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	for _, name := range []string{"github", "outdated", "import-mid"} {
		if _, err := f.m.Profiles().Create(ctx, profiles.New(name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"google", "github"} {
		p, err := f.m.Profiles().Get(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		p.Record = true
		if _, err := f.m.Profiles().Update(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.m.Profiles().SetImportState(ctx, "import-mid", profiles.ImportExisting); err != nil {
		t.Fatal(err)
	}

	var (
		mu       sync.Mutex
		events   []string
		phaseOn  atomic.Bool
		mRef     atomic.Pointer[Manager]
		recRef   atomic.Pointer[fakeRecorder]
		googleID string
	)
	recordEvent := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	var googleLiftedAt atomic.Pointer[time.Time]
	makeMux := func(profile string) http.Handler {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("ok\n"))
		})
		mux.HandleFunc("POST /input/release", func(w http.ResponseWriter, r *http.Request) {
			if phaseOn.Load() {
				if profile == "google" {
					now := time.Now()
					googleLiftedAt.Store(&now)
					if m := mRef.Load(); m != nil {
						if live, ok := m.Live("google"); !ok || live.State != NeedsHelp {
							t.Errorf("during release, google state = %+v (%t), want NeedsHelp", live, ok)
						}
						if _, done, err := m.AgentInput(ctx, googleID, "tok"); err == nil {
							done()
							t.Error("AgentInput allowed for resolved-handoff session during POST /input/release")
						}
					}
				}
				if rec := recRef.Load(); rec != nil {
					rec.mu.Lock()
					if rec.calls != 0 {
						t.Errorf("recorder called (%d) during POST /input/release for %s", rec.calls, profile)
					}
					rec.mu.Unlock()
				}
				recordEvent("release:" + profile)
			}
			sessionstest.AnswerLift(w, r)
		})
		mux.HandleFunc("DELETE /input/clipboard", func(w http.ResponseWriter, _ *http.Request) {
			if phaseOn.Load() {
				if profile == "google" {
					if lifted := googleLiftedAt.Load(); lifted == nil {
						t.Error("clipboard cleared before release timestamp was recorded")
					} else if waited := time.Since(*lifted); waited < clipboardSettle {
						t.Errorf("clipboard cleared %v after release (< %v)", waited, clipboardSettle)
					}
					if m := mRef.Load(); m != nil {
						if live, ok := m.Live("google"); !ok || live.State != NeedsHelp {
							t.Errorf("during clipboard clear, google state = %+v (%t), want NeedsHelp", live, ok)
						}
						if _, done, err := m.AgentInput(ctx, googleID, "tok"); err == nil {
							done()
							t.Error("AgentInput allowed for resolved-handoff session during DELETE /input/clipboard")
						}
					}
				}
				if rec := recRef.Load(); rec != nil {
					rec.mu.Lock()
					if rec.calls != 0 {
						t.Errorf("recorder called (%d) during DELETE /input/clipboard for %s", rec.calls, profile)
					}
					rec.mu.Unlock()
				}
				recordEvent("clipboard:" + profile)
			}
			w.WriteHeader(http.StatusNoContent)
		})
		mux.HandleFunc("POST /chooser/restart", func(w http.ResponseWriter, _ *http.Request) {
			if phaseOn.Load() {
				recordEvent("chooser:" + profile)
			}
			w.WriteHeader(http.StatusNoContent)
		})
		return mux
	}

	// Start google: NeedsHelp with no pending handoff and a prior takeover (gen > 0).
	f.rt.Control = makeMux("google")
	sGoogle := f.start(f.m)
	googleID = sGoogle.ID
	if _, err := f.m.OpenHelp(sGoogle.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.m.TakeControl(sGoogle.ID, "person"); err != nil {
		t.Fatal(err)
	}

	// Start github: Running, current spec, no prior takeover (gen == 0).
	f.rt.Control = makeMux("github")
	sGithub, _, err := f.m.Start(ctx, "github", "")
	if err != nil {
		t.Fatal(err)
	}

	// Start outdated: Running with outdated spec.
	f.rt.Control = nil
	sOutdated, _, err := f.m.Start(ctx, "outdated", "")
	if err != nil {
		t.Fatal(err)
	}

	f.m.Close()
	time.Sleep(100 * time.Millisecond)

	// Mark outdated container outdated and inject a stray running container.
	f.rt.Mu.Lock()
	f.rt.Containers[sOutdated.ContainerID].Version = "old-spec"
	f.rt.Containers["stray-1"] = &sessionstest.FakeContainer{
		ID: "stray-1", State: "running", Exited: make(chan struct{}),
		Spec: docker.BrowserSpec{Name: "browserpier-stray-1"},
	}
	f.rt.Mu.Unlock()

	f.rt.BeforeStop = func(id string) {
		switch id {
		case sOutdated.ContainerID:
			recordEvent("stop:outdated")
		case "stray-1":
			recordEvent("stop:stray")
		}
	}

	m := f.manager()
	rec := newFakeRecorder()
	m.SetRecorder(rec, recording.NewStore(filepath.Join(f.dir, "recordings"), slog.New(slog.DiscardHandler)))
	mRef.Store(m)
	recRef.Store(rec)
	phaseOn.Store(true)

	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}

	// Immediately after Reconcile returns:
	// - recording still has 0 calls (waits for agent action)
	// - google transitioned NeedsHelp -> Running
	// - github stayed Running
	// - outdated is Stopped
	// - stray-1 is gone
	// - import-mid is ImportInterrupted
	rec.mu.Lock()
	callsAfterReconcile := rec.calls
	rec.mu.Unlock()
	if callsAfterReconcile != 0 {
		t.Fatalf("recorder had %d calls before any agent acted", callsAfterReconcile)
	}
	if live, ok := m.Live("google"); !ok || live.State != Running {
		t.Fatalf("google after reconcile = %+v, %t; want Running", live, ok)
	}
	if live, ok := m.Live("github"); !ok || live.State != Running {
		t.Fatalf("github after reconcile = %+v, %t; want Running", live, ok)
	}
	if got := f.stored(sOutdated.ID); got.State != Stopped {
		t.Fatalf("outdated state = %s, want Stopped", got.State)
	}
	if _, ok := f.rt.Container("stray-1"); ok {
		t.Fatal("stray-1 still exists after Reconcile")
	}
	if p, err := m.Profiles().Get(ctx, "import-mid"); err != nil || p.ImportState != profiles.ImportInterrupted {
		t.Fatalf("import-mid = %+v, %v; want ImportInterrupted", p, err)
	}

	// Wait for google's async chooser restart before triggering agent input.
	eventually(t, "google chooser restart", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, e := range events {
			if e == "chooser:google" {
				return true
			}
		}
		return false
	})

	// Agents may now act, which enables recording.
	for _, tc := range []struct{ profile, id string }{
		{"google", sGoogle.ID},
		{"github", sGithub.ID},
	} {
		_, done, err := m.AgentInput(ctx, tc.id, "tok")
		if err != nil {
			t.Fatalf("AgentInput(%s) = %v", tc.profile, err)
		}
		done()
		wantRecording(t, rec, tc.id, true, "")
		recordEvent("recorded:" + tc.profile)
	}

	mu.Lock()
	gotEvents := append([]string(nil), events...)
	mu.Unlock()

	indexOf := func(ev string) int {
		for i, e := range gotEvents {
			if e == ev {
				return i
			}
		}
		return -1
	}
	assertBefore := func(a, b string) {
		t.Helper()
		ia, ib := indexOf(a), indexOf(b)
		if ia < 0 || ib < 0 || ia >= ib {
			t.Errorf("want %q before %q in %v", a, b, gotEvents)
		}
	}

	// Control fencing -> clipboard cleanup -> outdated stop -> stray stop -> agent recording.
	assertBefore("release:google", "clipboard:google")
	assertBefore("clipboard:google", "chooser:google")
	assertBefore("clipboard:google", "stop:outdated")
	assertBefore("release:github", "clipboard:github")
	assertBefore("clipboard:github", "stop:outdated")
	assertBefore("stop:outdated", "stop:stray")
	assertBefore("stop:stray", "recorded:google")
	assertBefore("stop:stray", "recorded:github")
	if indexOf("chooser:github") != -1 {
		t.Errorf("github (gen=0, Running) unexpectedly restarted choosers: %v", gotEvents)
	}
}

func TestReconcileAggregatesMultipleStopErrors(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for _, name := range []string{"old-starting", "old-stopping", "import-mid"} {
		if _, err := f.m.Profiles().Create(ctx, profiles.New(name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.m.Profiles().SetImportState(ctx, "import-mid", profiles.ImportExisting); err != nil {
		t.Fatal(err)
	}

	sRun := f.start(f.m)
	sStart, _, err := f.m.Start(ctx, "old-starting", "")
	if err != nil {
		t.Fatal(err)
	}
	sStop, _, err := f.m.Start(ctx, "old-stopping", "")
	if err != nil {
		t.Fatal(err)
	}
	f.m.Close()

	if _, err := f.m.db.ExecContext(ctx, `UPDATE sessions SET state = ? WHERE id = ?`, Starting, sStart.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.db.ExecContext(ctx, `UPDATE sessions SET state = ? WHERE id = ?`, Stopping, sStop.ID); err != nil {
		t.Fatal(err)
	}

	f.rt.Mu.Lock()
	f.rt.Containers[sRun.ContainerID].Version = "old"
	f.rt.Containers[sStart.ContainerID].Version = "old"
	f.rt.Containers[sStop.ContainerID].Version = "old"
	f.rt.Containers["stray-after"] = &sessionstest.FakeContainer{
		ID: "stray-after", State: "exited", Exited: make(chan struct{}),
		Spec: docker.BrowserSpec{Name: "browserpier-stray-after"},
	}
	f.rt.StopErr = errors.New("docker stuck")
	f.rt.Mu.Unlock()

	m := f.manager()
	err = m.Reconcile(ctx)
	if err == nil {
		t.Fatal("Reconcile succeeded despite 3 stuck outdated browsers")
	}
	msg := err.Error()
	for _, want := range []string{sRun.ID, sStart.ContainerID, sStop.ContainerID} {
		if !strings.Contains(msg, want) {
			t.Errorf("aggregated error missing %q:\n%s", want, msg)
		}
	}
	// Early return before stray sweep and interrupted-imports cleanup.
	if _, ok := f.rt.Container("stray-after"); !ok {
		t.Error("stray container was removed despite outdated-stop phase failing")
	}
	if p, gerr := m.Profiles().Get(ctx, "import-mid"); gerr != nil || p.ImportState != profiles.ImportExisting {
		t.Errorf("interrupted import was modified despite outdated-stop phase failing: %+v, %v", p, gerr)
	}
}

func TestReconcileContextCancellation(t *testing.T) {
	t.Run("canceled_before_storage_list", func(t *testing.T) {
		f := newFixture(t)
		rec := newFakeRecorder()
		f.m.SetRecorder(rec, recording.NewStore(filepath.Join(f.dir, "recordings"), slog.New(slog.DiscardHandler)))
		marker := filepath.Join(f.dir, proxyTestDir, "marker")
		if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(marker, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := f.m.Reconcile(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Reconcile(canceled) with recStore = %v, want context.Canceled", err)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("proxy test marker should remain after early return: %v", err)
		}
	})

	t.Run("canceled_before_live_sessions", func(t *testing.T) {
		f := newFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := f.m.Reconcile(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Reconcile(canceled) without stores = %v, want context.Canceled", err)
		}
	})
}
