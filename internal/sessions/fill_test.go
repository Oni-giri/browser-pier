package sessions

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions/sessionstest"
)

// secretBrowser serves a Visual-mode browser's control socket whose
// /input/secret answers status, recording each body and how many secrets
// the session had registered as it came.
type secretBrowser struct {
	mu      sync.Mutex
	status  int
	bodies  []string
	secrets []int
}

func (f *fixture) secretBrowser(status int) (*secretBrowser, func(id string)) {
	b := &secretBrowser{status: status}
	var id string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("DELETE /input/clipboard", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("POST /input/release", sessionstest.AnswerLift)
	mux.HandleFunc("POST /input/secret", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		b.mu.Lock()
		b.bodies = append(b.bodies, string(body))
		b.secrets = append(b.secrets, f.m.SecretCount(id))
		status := b.status
		b.mu.Unlock()
		if status == http.StatusNoContent {
			w.WriteHeader(status)
			return
		}
		http.Error(w, "typing failed; the field was cleared", status)
	})
	f.rt.Control = mux
	return b, func(sid string) { id = sid }
}

func (f *fixture) startVisual() Session {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, _, err := f.m.StartWith(ctx, "google", StartOptions{Mode: profiles.ModeVisual})
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func TestFillHoldKeepsEveryoneElseOff(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.m)
	ctx := context.Background()
	cdpCtx, closeCDP, err := f.m.Attach(ctx, s.ID, "t1", "claude")
	if err != nil {
		t.Fatal(err)
	}
	// The connection's handler lets go once its context ends, as the CDP
	// relay does.
	go func() { <-cdpCtx.Done(); closeCDP() }()

	release, err := f.m.FillHold(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cdpCtx.Err() == nil {
		t.Error("an agent's CDP connection stayed open through the hold")
	}
	if live, _ := f.m.Live("google"); len(live.InUseBy) != 0 {
		t.Errorf("still in use by %v", live.InUseBy)
	}
	if _, _, err := f.m.Attach(ctx, s.ID, "t1", "claude"); !errors.Is(err, ErrFillHeld) {
		t.Errorf("Attach: %v", err)
	}
	if _, _, err := f.m.AgentInput(ctx, s.ID, "t1"); !errors.Is(err, ErrFillHeld) {
		t.Errorf("AgentInput: %v", err)
	}
	if _, err := f.m.PageLease(ctx, s.ID, "t1"); !errors.Is(err, ErrSessionHeld) {
		t.Errorf("PageLease: %v", err)
	}
	if err := f.m.TakeControl(s.ID, AdminHolder); !errors.Is(err, ErrFillHeld) {
		t.Errorf("TakeControl: %v", err)
	}
	release()
	release() // twice is fine
	_, done, err := f.m.AgentInput(ctx, s.ID, "t1")
	if err != nil {
		t.Fatalf("AgentInput after the hold: %v", err)
	}
	done()
}

// TestOneFillHoldAtATime: while a fill holds the browser, another fill's
// hold is refused, concurrent or not, until the first is released.
func TestOneFillHoldAtATime(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.m)
	release, err := f.m.FillHold(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	const n = 8
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			r, err := f.m.FillHold(s.ID)
			if err == nil {
				r()
			}
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if !errors.Is(err, ErrFillHeld) {
			t.Errorf("a second FillHold: %v", err)
		}
	}
	release()
	again, err := f.m.FillHold(s.ID)
	if err != nil {
		t.Fatalf("FillHold after the first was released: %v", err)
	}
	again()

	// Racing for a free browser, exactly one wins.
	var won sync.WaitGroup
	got := make(chan func(), n)
	for range n {
		won.Go(func() {
			if r, err := f.m.FillHold(s.ID); err == nil {
				got <- r
			} else if !errors.Is(err, ErrFillHeld) {
				t.Errorf("racing FillHold: %v", err)
			}
		})
	}
	won.Wait()
	close(got)
	held := 0
	for r := range got {
		held++
		r()
	}
	if held != 1 {
		t.Errorf("%d fills held the browser at once", held)
	}
}

func TestFillHoldDuringAHandoffAndNotWithAPerson(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.m)
	epoch, err := f.m.OpenHelp(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Between the two holds (the approval), the person may take the
	// browser over the link…
	release, err := f.m.FillHold(s.ID)
	if err != nil {
		t.Fatalf("FillHold while waiting for help: %v", err)
	}
	if _, err := f.m.TakeControlTurnByLink(s.ID, HandoffHolder("h1"), epoch); !errors.Is(err, ErrFillHeld) {
		t.Errorf("the link took control during a hold: %v", err)
	}
	release()
	if _, err := f.m.TakeControlTurnByLink(s.ID, HandoffHolder("h1"), epoch); err != nil {
		t.Fatalf("the link's take after the hold: %v", err)
	}
	// …and then no fill holds it.
	if _, err := f.m.FillHold(s.ID); !errors.Is(err, ErrHumanDriving) {
		t.Errorf("FillHold with a person in control: %v", err)
	}
}

func TestTypeSecretRegistersTheValueFirst(t *testing.T) {
	f := newFixture(t)
	b, setID := f.secretBrowser(http.StatusNoContent)
	s := f.startVisual()
	setID(s.ID)
	ctx := context.Background()
	if err := f.m.TypeSecret(ctx, s.ID, "", "hunter2-Abc!"); !errors.Is(err, ErrNotHeld) {
		t.Fatalf("without a hold: %v", err)
	}
	if f.m.SecretCount(s.ID) != 0 {
		t.Fatal("registered without a hold")
	}
	release, err := f.m.FillHold(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := f.m.TypeSecret(ctx, s.ID, "", "hunter2-Abc!"); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.bodies) != 1 || b.bodies[0] != `{"value":"hunter2-Abc!"}` || b.secrets[0] != 1 {
		t.Fatalf("typed %q with %v secrets registered; want the value, registered first", b.bodies, b.secrets)
	}
	if !f.stored(s.ID).HadFills {
		t.Error("the session isn't marked as having had a fill")
	}
}

func TestTypeSecretFailureNeverQuotesTheValue(t *testing.T) {
	f := newFixture(t)
	_, setID := f.secretBrowser(http.StatusInternalServerError)
	s := f.startVisual()
	setID(s.ID)
	release, err := f.m.FillHold(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	err = f.m.TypeSecret(context.Background(), s.ID, "", "hunter2-Abc!")
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("TypeSecret = %v", err)
	}
	// Registered all the same: it may be partly in the page.
	if f.m.SecretCount(s.ID) != 1 {
		t.Error("the value isn't registered")
	}
}

func TestFillsLockedUntilAPersonHadTheBrowser(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.m)
	f.m.LockFills(s.ID)
	if !f.m.FillsLocked(s.ID) {
		t.Fatal("not locked")
	}
	// A handoff nobody took leaves it locked.
	epoch, err := f.m.OpenHelp(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.EndHandoff(s.ID, epoch); err != nil {
		t.Fatal(err)
	}
	if !f.m.FillsLocked(s.ID) {
		t.Fatal("unlocked by a handoff nobody took")
	}
	// One a person took over unlocks it.
	if epoch, err = f.m.OpenHelp(s.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.TakeControlTurnByLink(s.ID, HandoffHolder("h2"), epoch); err != nil {
		t.Fatal(err)
	}
	done, err := f.m.EndHandoff(s.ID, epoch)
	if err != nil {
		t.Fatal(err)
	}
	if done != nil {
		<-done
	}
	if f.m.FillsLocked(s.ID) {
		t.Error("still locked after a person had the browser through a handoff")
	}

	// One a person took over and handed back before it ended unlocks it
	// too.
	f.m.LockFills(s.ID)
	if epoch, err = f.m.OpenHelp(s.ID); err != nil {
		t.Fatal(err)
	}
	gen, err := f.m.TakeControlTurnByLink(s.ID, HandoffHolder("h3"), epoch)
	if err != nil {
		t.Fatal(err)
	}
	if ended, err := f.m.ReleaseTurn(context.Background(), s.ID, gen); err != nil || !ended {
		t.Fatalf("hand-back: %t, %v", ended, err)
	}
	if s, _ := f.m.Get(context.Background(), s.ID); s.HumanControl {
		t.Fatal("still in control after the hand-back")
	}
	if done, err := f.m.EndHandoff(s.ID, epoch); err != nil || done != nil {
		t.Fatalf("end: %v, %v", done, err)
	}
	if f.m.FillsLocked(s.ID) {
		t.Error("still locked after a person had the browser and handed it back before the handoff ended")
	}

	// A person's control before the handoff, not for it, doesn't.
	f.m.LockFills(s.ID)
	if epoch, err = f.m.OpenHelp(s.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.EndHandoff(s.ID, epoch); err != nil {
		t.Fatal(err)
	}
	if !f.m.FillsLocked(s.ID) {
		t.Error("unlocked by a person who had the browser for an earlier handoff")
	}
}

func TestNoteFillKeepsTheOriginApart(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.m)
	if err := f.m.RegisterSecret(s.ID, "hunter2-Abc!"); err != nil {
		t.Fatal(err)
	}
	f.m.NoteFill(s.ID, "claude", "Filled the password (allowed once)", "https://accounts.example.com", false)
	f.m.NoteFill(s.ID, "", "Fill failed: the page changed", "https://bücher.example:8443 → https://evil.example\x00\n", true)
	f.m.NoteFill(s.ID, "", "Refused credential fill", "https://"+strings.Repeat("a", 200)+".example", false)
	got := f.m.Activity(s.ID)
	if len(got) < 3 {
		t.Fatalf("log %+v", got)
	}
	long, changed, filled := got[0], got[1], got[2]
	if filled.Origin != "https://accounts.example.com" || filled.What != "Filled the password (allowed once)" || filled.Kind != KindHandoff || filled.Agent != "claude" {
		t.Errorf("filled: %+v", filled)
	}
	if changed.Origin != "https://xn--bcher-kva.example:8443 → https://evil.example" || !changed.Attention {
		t.Errorf("changed: %+v", changed)
	}
	if n := len([]rune(long.Origin)); n != maxOriginRunes || !strings.HasSuffix(long.Origin, "…") {
		t.Errorf("long origin: %d characters, %q", n, long.Origin)
	}
	for _, a := range got {
		if strings.Contains(a.What, "example") {
			t.Errorf("an origin in What: %+v", a)
		}
	}
}
