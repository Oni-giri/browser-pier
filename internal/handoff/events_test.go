package handoff

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// watchSession has an agent told of what happens in session id.
func (f *fixture) watchSession(id string) {
	f.t.Helper()
	if _, err := f.m.SetWatch(context.Background(), id, "tok", "research-bot", sessions.WatchSpec{Kind: sessions.WatchSession}); err != nil {
		f.t.Fatal(err)
	}
}

// events are all it was told, without waiting.
func (f *fixture) events(id string) []sessions.SessionEvent {
	f.t.Helper()
	out, err := f.m.WatchEvents(context.Background(), id, "tok", "research-bot", 0, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	got := make([]sessions.SessionEvent, len(out.Events))
	for i, e := range out.Events {
		got[i] = e.Event
	}
	return got
}

// wantEvents fails unless all it was told is want.
func (f *fixture) wantEvents(id, when string, want ...sessions.SessionEvent) {
	f.t.Helper()
	if got := f.events(id); !slices.Equal(got, want) {
		f.t.Errorf("%s: told %v, want %v", when, got, want)
	}
}

// awaitEvent polls until it is told of what.
func (f *fixture) awaitEvent(id string, what sessions.SessionEvent) {
	f.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !slices.Contains(f.events(id), what); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			f.t.Fatalf("never told of %s, only of %v", what, f.events(id))
		}
	}
}

// stored is a handoff's status as stored: unlike Get, it ends nothing.
func (f *fixture) stored(id string) Status {
	f.t.Helper()
	var status Status
	if err := f.svc.db.QueryRow(`SELECT status FROM handoffs WHERE id = ?`, id).Scan(&status); err != nil {
		f.t.Fatal(err)
	}
	return status
}

// agentActs fails unless an agent's input is accepted.
func (f *fixture) agentActs(id, when string) {
	f.t.Helper()
	_, done, err := f.m.AgentInput(context.Background(), id, "tok")
	if err != nil {
		f.t.Errorf("%s: agent input = %v", when, err)
		return
	}
	done()
}

// holdSave makes an end wait just before it saves its status, until the
// returned function is called (or the test ends). Until then, read the
// status with stored: Get would wait too.
func holdSave(t *testing.T, f *fixture) (letGo func()) {
	t.Helper()
	gate := make(chan struct{})
	letGo = sync.OnceFunc(func() { close(gate) })
	t.Cleanup(letGo)
	f.svc.now = func() time.Time { <-gate; return time.Now() }
	return letGo
}

// handoff.ended is told only once the handoff's status is final and
// agents can act, after control.returned, however long the hand-back
// and the save take.
func TestHandoffEndedIsToldOnceAgentsCanAct(t *testing.T) {
	for _, person := range []bool{false, true} {
		t.Run(map[bool]string{false: "no one in control", true: "a person in control"}[person], func(t *testing.T) {
			f := newFixture(t, profiles.PolicyLink, auth.WebOptions{})
			s := f.running()
			f.watchSession(s.ID)
			h, _ := f.open("")
			want := []sessions.SessionEvent{sessions.HandoffOpened}
			f.wantEvents(s.ID, "opened", want...)
			handBack := func() {}
			if person {
				if err := f.m.TakeControl(s.ID, "person"); err != nil {
					t.Fatal(err)
				}
				want = append(want, sessions.ControlTaken)
				handBack = holdLifts(t, f)
			}
			save := holdSave(t, f)
			ended := make(chan error, 1)
			go func() {
				_, err := f.svc.Finish(context.Background(), h, Done, "")
				ended <- err
			}()
			eventually(t, "the help to end", func() bool { _, waiting := f.m.HelpEpoch(s.ID); return !waiting })
			f.wantEvents(s.ID, "as the hand-back begins", want...)
			if person {
				handBack()
				f.awaitEvent(s.ID, sessions.ControlReturned)
				want = append(want, sessions.ControlReturned)
			}
			f.wantEvents(s.ID, "handed back, its status not saved", want...)
			if got := f.stored(h.ID); got != Pending {
				t.Fatalf("not saved yet, but %s", got)
			}
			save()
			f.awaitEvent(s.ID, sessions.HandoffEnded)
			if got := f.stored(h.ID); got != Done {
				t.Errorf("told it ended while %s", got)
			}
			f.agentActs(s.ID, "told it ended")
			if err := <-ended; err != nil {
				t.Fatal(err)
			}
			f.wantEvents(s.ID, "over", append(want, sessions.HandoffEnded)...)
		})
	}
}

// Each way a handoff ends tells of it once, after its person's control.
func TestEachEndIsToldOnce(t *testing.T) {
	ctx := context.Background()
	later := func(f *fixture) {
		at := time.Now().Add(Lifetime + time.Second)
		f.svc.now = func() time.Time { return at }
	}
	for name, c := range map[string]struct {
		want Status
		end  func(f *fixture, h Handoff) error
	}{
		"done":      {Done, func(f *fixture, h Handoff) error { _, err := f.svc.Finish(ctx, h, Done, ""); return err }},
		"can't":     {Cant, func(f *fixture, h Handoff) error { _, err := f.svc.Finish(ctx, h, Cant, ""); return err }},
		"withdrawn": {Cancelled, func(f *fixture, h Handoff) error { _, err := f.svc.Withdraw(ctx, h, ""); return err }},
		"expired, as it is read": {Expired, func(f *fixture, h Handoff) error {
			later(f)
			_, err := f.svc.Get(ctx, h.ID)
			return err
		}},
		"expired, as it is swept": {Expired, func(f *fixture, _ Handoff) error {
			later(f)
			f.svc.sweep(ctx)
			return nil
		}},
		"wrong PINs": {Cancelled, func(f *fixture, h Handoff) error {
			for range MaxPINFailures {
				if ok, err := f.svc.ReservePINTry(ctx, h); !ok || err != nil {
					return errors.Join(errors.New("no PIN try"), err)
				}
				if _, err := f.svc.PINWrong(ctx, h); err != nil {
					return err
				}
			}
			return nil
		}},
		"its address": {Done, func(f *fixture, h Handoff) error {
			_, err := f.svc.endWith(ctx, h, Done, AutoNote, endAuto, "", "")
			return err
		}},
		"another help epoch": {Done, func(f *fixture, h Handoff) error {
			if _, err := f.svc.db.Exec(`UPDATE handoffs SET help_epoch = 99 WHERE id = ?`, h.ID); err != nil {
				return err
			}
			_, err := f.svc.Finish(ctx, h, Done, "")
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, profiles.PolicyPIN, auth.WebOptions{})
			s := f.running()
			f.watchSession(s.ID)
			h, _ := f.open("")
			if err := f.m.TakeControl(s.ID, "person"); err != nil {
				t.Fatal(err)
			}
			if err := c.end(f, h); err != nil {
				t.Fatal(err)
			}
			f.awaitEvent(s.ID, sessions.HandoffEnded)
			if got := f.stored(h.ID); got != c.want {
				t.Errorf("told it ended while %s, want %s", got, c.want)
			}
			f.agentActs(s.ID, "told it ended")
			// Ended again, it tells nothing more.
			if _, err := f.settled(h.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := f.svc.Finish(ctx, h, Done, ""); err != nil {
				t.Fatal(err)
			}
			f.svc.sweep(ctx)
			f.wantEvents(s.ID, "over", sessions.HandoffOpened, sessions.ControlTaken, sessions.ControlReturned, sessions.HandoffEnded)
		})
	}
}

// An end that joins another tells nothing of its own, and one whose
// handoff was ended some other way meanwhile tells nothing.
func TestEndsTogetherAreToldOnce(t *testing.T) {
	for _, elsewhere := range []bool{false, true} {
		f := newFixture(t, profiles.PolicyLink, auth.WebOptions{})
		ctx := context.Background()
		s := f.running()
		f.watchSession(s.ID)
		h, _ := f.open("")
		if err := f.m.TakeControl(s.ID, "person"); err != nil {
			t.Fatal(err)
		}
		handBack := holdLifts(t, f)
		over := make(chan error, 3)
		go func() { _, err := f.svc.Finish(ctx, h, Done, ""); over <- err }()
		eventually(t, "the end to begin", func() bool { return f.svc.isEnding(h.ID) })
		go func() { _, err := f.svc.Withdraw(ctx, h, ""); over <- err }()
		go func() { _, err := f.svc.Finish(ctx, h, Cant, ""); over <- err }()
		if elsewhere {
			if _, err := f.svc.db.Exec(`UPDATE handoffs SET status = 'cancelled' WHERE id = ?`, h.ID); err != nil {
				t.Fatal(err)
			}
		}
		handBack()
		for range cap(over) {
			if err := <-over; err != nil {
				t.Fatal(err)
			}
		}
		want := []sessions.SessionEvent{sessions.HandoffOpened, sessions.ControlTaken, sessions.ControlReturned}
		if !elsewhere {
			want = append(want, sessions.HandoffEnded)
		}
		f.wantEvents(s.ID, "over", want...)
	}
}

// An end whose status can't be saved tells nothing: the one that saves
// it later does, once.
func TestAnEndThatIsntSavedIsToldWhenItIs(t *testing.T) {
	f := newFixture(t, profiles.PolicyLink, auth.WebOptions{})
	ctx := context.Background()
	s := f.running()
	f.watchSession(s.ID)
	h, _ := f.open("")
	if _, err := f.svc.db.Exec(`CREATE TRIGGER no_end BEFORE UPDATE OF status ON handoffs BEGIN SELECT RAISE(ABORT, 'disk on fire'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Finish(ctx, h, Done, ""); err == nil {
		t.Fatal("the end was saved")
	}
	f.wantEvents(s.ID, "not saved", sessions.HandoffOpened)
	if _, err := f.svc.db.Exec(`DROP TRIGGER no_end`); err != nil {
		t.Fatal(err)
	}
	if got, err := f.settled(h.ID); err != nil || got.Status != Cancelled {
		t.Fatalf("read again: %s, %v", got.Status, err)
	}
	if _, err := f.settled(h.ID); err != nil {
		t.Fatal(err)
	}
	f.svc.sweep(ctx)
	f.wantEvents(s.ID, "saved", sessions.HandoffOpened, sessions.HandoffEnded)
	f.agentActs(s.ID, "told it ended")
}

// An end abandoned at shutdown, its handoff left pending, tells nothing.
func TestAnEndLeftToTheNextStartIsntTold(t *testing.T) {
	f := newFixture(t, profiles.PolicyLink, auth.WebOptions{})
	s := f.running()
	f.watchSession(s.ID)
	h, _ := f.open("")
	if err := f.m.TakeControl(s.ID, "person"); err != nil {
		t.Fatal(err)
	}
	handBack := holdLifts(t, f)
	over := make(chan error, 1)
	go func() { _, err := f.svc.Finish(context.Background(), h, Done, ""); over <- err }()
	eventually(t, "the end to begin", func() bool { _, waiting := f.m.HelpEpoch(s.ID); return !waiting })
	f.svc.Close()
	if err := <-over; !errors.Is(err, ErrClosing) {
		t.Fatalf("the end = %v, want ErrClosing", err)
	}
	if got := f.stored(h.ID); got != Pending {
		t.Fatalf("left %s", got)
	}
	f.wantEvents(s.ID, "left pending", sessions.HandoffOpened, sessions.ControlTaken)
	handBack()
	f.awaitEvent(s.ID, sessions.ControlReturned)
	f.wantEvents(s.ID, "handed back all the same", sessions.HandoffOpened, sessions.ControlTaken, sessions.ControlReturned)
}

// opening opens a handoff that waits for a probe, and returns once it
// does, with the probe and what Create will answer.
func (f *fixture) opening(ctx context.Context, id string) (*sessions.Probe, <-chan error) {
	f.t.Helper()
	p, err := f.m.ProbeLease(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(p.Release)
	opened := make(chan error, 1)
	go func() {
		_, _, err := f.svc.Create(ctx, id, "research-bot", SensitiveInput, "", "")
		opened <- err
	}()
	select {
	case <-p.Ctx.Done():
	case <-time.After(5 * time.Second):
		f.t.Fatal("the opening didn't cancel the probe")
	}
	return p, opened
}

// handoff.opened is told only once the handoff is stored, and a handoff
// that never opened is told of neither as it opens nor as it ends.
func TestHandoffOpenedIsToldOnceItIsStored(t *testing.T) {
	handoffs := func(f *fixture) (n int) {
		f.t.Helper()
		if err := f.svc.db.QueryRow(`SELECT count(*) FROM handoffs`).Scan(&n); err != nil {
			f.t.Fatal(err)
		}
		return n
	}
	t.Run("stored", func(t *testing.T) {
		f := newFixture(t, profiles.PolicyLink, auth.WebOptions{})
		s := f.running()
		f.watchSession(s.ID)
		p, opened := f.opening(context.Background(), s.ID)
		f.wantEvents(s.ID, "as it waits")
		p.Release()
		f.awaitEvent(s.ID, sessions.HandoffOpened)
		if n := handoffs(f); n != 1 {
			t.Errorf("told it opened with %d stored", n)
		}
		if err := <-opened; err != nil {
			t.Fatal(err)
		}
		f.wantEvents(s.ID, "opened", sessions.HandoffOpened)
	})
	t.Run("the browser crashes as it waits", func(t *testing.T) {
		f := newFixture(t, profiles.PolicyLink, auth.WebOptions{})
		s := f.running()
		f.watchSession(s.ID)
		p, opened := f.opening(context.Background(), s.ID)
		f.wantEvents(s.ID, "as it waits")
		f.rt.Exit(s.ContainerID, 1)
		eventually(t, "the crash to be seen", func() bool {
			got, err := f.m.Get(context.Background(), s.ID)
			return err == nil && got.State == sessions.Failed
		})
		p.Release()
		if err := <-opened; !errors.Is(err, sessions.ErrNotRunning) {
			t.Fatalf("opened on a browser that crashed: %v", err)
		}
		if n := handoffs(f); n != 0 {
			t.Errorf("%d stored", n)
		}
		eventually(t, "the session to end", func() bool { _, ok := f.m.Live("google"); return !ok })
		out, err := f.m.WatchEvents(context.Background(), s.ID, "tok", "research-bot", 0, 0)
		if err != nil || !out.Ended || len(out.Events) != 1 || out.Events[0].Event != sessions.BrowserFailed || out.Events[0].Unread != 0 {
			t.Errorf("its end: %+v, %v", out, err)
		}
	})
	t.Run("its caller leaves as it waits", func(t *testing.T) {
		f := newFixture(t, profiles.PolicyLink, auth.WebOptions{})
		s := f.running()
		f.watchSession(s.ID)
		ctx, leave := context.WithCancel(context.Background())
		p, opened := f.opening(ctx, s.ID)
		leave()
		p.Release()
		if err := <-opened; !errors.Is(err, context.Canceled) {
			t.Fatalf("opened for a caller that left: %v", err)
		}
		f.svc.sweep(context.Background())
		f.wantEvents(s.ID, "never opened")
		f.agentActs(s.ID, "never opened")
	})
	// FAIL keeps the row, as an insert does whose caller leaves just as
	// it ends: SQLite's driver then answers the caller's error.
	for name, raise := range map[string]string{"it can't be stored": "ABORT", "it is stored, but its insert fails": "FAIL"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, profiles.PolicyLink, auth.WebOptions{})
			s := f.running()
			f.watchSession(s.ID)
			if _, err := f.svc.db.Exec(`CREATE TRIGGER no_open AFTER INSERT ON handoffs BEGIN SELECT RAISE(` + raise + `, 'disk on fire'); END`); err != nil {
				t.Fatal(err)
			}
			if _, _, err := f.svc.Create(context.Background(), s.ID, "research-bot", SensitiveInput, "", ""); err == nil {
				t.Fatal("it opened")
			}
			if n := handoffs(f); n != 0 {
				t.Errorf("%d stored", n)
			}
			f.svc.sweep(context.Background())
			eventually(t, "any end to be over", func() bool {
				f.svc.mu.Lock()
				defer f.svc.mu.Unlock()
				return len(f.svc.ending) == 0
			})
			f.wantEvents(s.ID, "never opened")
			f.agentActs(s.ID, "never opened")
		})
	}
}

// Handoffs that follow one another at once, each ended as soon as it can
// be seen, are told of in order: none opens before the last is told to
// have ended, nor ends before it is told to have opened.
func TestHandoffsInARowAreToldInOrder(t *testing.T) {
	f := newFixture(t, profiles.PolicyLink, auth.WebOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	s := f.running()
	f.watchSession(s.ID)
	const rounds = 40
	opened := make(chan error, 1)
	go func() {
		for n := 0; n < rounds; {
			switch _, _, err := f.svc.Create(ctx, s.ID, "research-bot", Review, "", ""); {
			case err == nil:
				n++
			case !errors.Is(err, ErrOpen):
				opened <- err
				return
			}
		}
		opened <- nil
	}()
	for n := 0; n < rounds; {
		open, err := f.svc.Pending(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range open {
			if _, err := f.svc.Finish(ctx, h, Done, ""); err != nil {
				t.Fatal(err)
			}
			n++
		}
	}
	if err := <-opened; err != nil {
		t.Fatal(err)
	}
	var want []sessions.SessionEvent
	for range rounds {
		want = append(want, sessions.HandoffOpened, sessions.HandoffEnded)
	}
	f.wantEvents(s.ID, "over", want...)
}

// A handoff that ends as its browser stops is told of: should the stop
// fail, its agent knows that it can act again.
func TestAHandoffThatEndsAsItsBrowserStopsIsTold(t *testing.T) {
	f := newFixture(t, profiles.PolicyLink, auth.WebOptions{})
	ctx := context.Background()
	s := f.running()
	f.watchSession(s.ID)
	h, _ := f.open("")
	ended := make(chan error, 1)
	f.rt.Mu.Lock()
	f.rt.StopErr = errors.New("docker is down")
	f.rt.BeforeStop = func(string) {
		_, err := f.svc.Finish(ctx, h, Done, "")
		f.wantEvents(s.ID, "as it stops", sessions.HandoffOpened, sessions.BrowserStopping, sessions.HandoffEnded)
		ended <- err
	}
	f.rt.Mu.Unlock()
	if _, err := f.m.Stop(ctx, s.ID); err == nil {
		t.Fatal("the stop worked")
	}
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
	f.wantEvents(s.ID, "running again", sessions.HandoffOpened, sessions.BrowserStopping, sessions.HandoffEnded, sessions.BrowserRunning)
	f.agentActs(s.ID, "running again")
	f.rt.Mu.Lock()
	f.rt.StopErr, f.rt.BeforeStop = nil, nil
	f.rt.Mu.Unlock()
}

// A handoff that waits for a look as a stop begins never opens, whether
// the stop works or fails, and even one that has failed before the
// handoff's opening goes on. Nothing of it is stored, its agent is told
// nothing of it, and after a stop that fails the agent can act and ask for
// another.
func TestAHandoffThatWaitsAsAStopBeginsNeverOpens(t *testing.T) {
	for _, c := range []struct {
		name             string
		fails, stopFirst bool
	}{
		{"the stop works", false, false},
		{"the stop fails", true, false},
		{"the stop fails, over before the opening goes on", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, profiles.PolicyLink, auth.WebOptions{})
			ctx := context.Background()
			s := f.running()
			f.watchSession(s.ID)
			state := func(want sessions.State) func() bool {
				return func() bool { got, _ := f.m.Live("google"); return got.State == want }
			}
			p, err := f.m.ProbeLease(ctx, s.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Release()

			// The opening waits for inputs too, and a stop doesn't: one
			// held in its token check has the stop go first.
			checked, input := make(chan struct{}), make(chan error, 1)
			endCheck := sync.OnceFunc(func() { close(checked) })
			defer endCheck()
			if c.stopFirst {
				checking := make(chan struct{})
				f.m.SetTokenCheck(func(_ context.Context, tokenID string) error {
					if tokenID == "held" {
						close(checking)
						<-checked
					}
					return nil
				})
				go func() {
					_, done, err := f.m.AgentInput(ctx, s.ID, "held")
					if err == nil {
						done()
					}
					input <- err
				}()
				select {
				case <-checking:
				case <-time.After(5 * time.Second):
					t.Fatal("the input's token was never checked")
				}
			}

			opened := make(chan error, 1)
			go func() {
				_, _, err := f.svc.Create(ctx, s.ID, "research-bot", SensitiveInput, "", "")
				opened <- err
			}()
			// Each holds the lock from its change of state until it waits.
			eventually(t, "the opening to wait", state(sessions.NeedsHelp))
			answer := make(chan struct{})
			letStop := sync.OnceFunc(func() { close(answer) })
			defer letStop()
			f.rt.Mu.Lock()
			if c.fails {
				f.rt.StopErr = errors.New("docker is down")
			}
			f.rt.BeforeStop = func(string) { <-answer }
			f.rt.Mu.Unlock()
			stopped := make(chan error, 1)
			go func() { _, err := f.m.Stop(ctx, s.ID); stopped <- err }()
			eventually(t, "the stop to wait", state(sessions.Stopping))
			p.Release()

			refused := func() {
				t.Helper()
				select {
				case err := <-opened:
					if !errors.Is(err, sessions.ErrNotRunning) {
						t.Errorf("the handoff = %v, want ErrNotRunning", err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("the opening never gave up")
				}
			}
			stopOver := func() {
				t.Helper()
				letStop()
				select {
				case err := <-stopped:
					if (err != nil) != c.fails {
						t.Errorf("the stop = %v", err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("the stop hung")
				}
			}
			if c.stopFirst {
				stopOver()
				f.wantEvents(s.ID, "put back, the opening still waiting", sessions.BrowserStopping)
				endCheck()
				if err := <-input; err == nil {
					t.Error("the input that was cancelled went ahead")
				}
				refused()
			} else {
				refused()
				f.wantEvents(s.ID, "refused, still stopping", sessions.BrowserStopping)
				stopOver()
			}
			f.rt.Mu.Lock()
			f.rt.StopErr, f.rt.BeforeStop = nil, nil
			f.rt.Mu.Unlock()

			f.svc.sweep(ctx)
			var n int
			if err := f.svc.db.QueryRow(`SELECT count(*) FROM handoffs`).Scan(&n); err != nil || n != 0 {
				t.Errorf("%d handoffs stored, %v", n, err)
			}
			if !c.fails {
				out, err := f.m.WatchEvents(ctx, s.ID, "tok", "research-bot", 0, 0)
				if err != nil || !out.Ended || len(out.Events) != 1 || out.Events[0].Event != sessions.BrowserStopped || out.Events[0].Unread != 1 {
					t.Errorf("its end: %+v, %v", out, err)
				}
				return
			}
			f.wantEvents(s.ID, "running again", sessions.BrowserStopping, sessions.BrowserRunning)
			f.agentActs(s.ID, "running again")
			f.open("")
			f.wantEvents(s.ID, "another opened", sessions.BrowserStopping, sessions.BrowserRunning, sessions.HandoffOpened)
		})
	}
}
