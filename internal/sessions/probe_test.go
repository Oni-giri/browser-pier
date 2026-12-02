package sessions

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/recording"
)

// slowProbe is a probe that lets go only when the test says so, after it
// was cancelled: a connection that takes a moment to close.
type slowProbe struct {
	*Probe
	cancelled chan struct{} // closed once it was cancelled
	letGo     func()
}

func (f *fixture) slowProbe(id string) *slowProbe {
	f.t.Helper()
	p, err := f.m.ProbeLease(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	sp := &slowProbe{Probe: p, cancelled: make(chan struct{})}
	letGo := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-p.Ctx.Done()
		close(sp.cancelled)
		<-letGo
		p.Release()
	}()
	released := false
	sp.letGo = func() {
		if !released {
			released = true
			close(letGo)
		}
	}
	f.t.Cleanup(func() {
		sp.letGo()
		p.Release() // a test that failed before it was cancelled
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	})
	return sp
}

// within fails the test unless ch is closed or sends in time.
func within[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out: %s", what)
		panic("unreachable")
	}
}

// notYet fails the test if ch sends within a moment.
func notYet[T any](t *testing.T, what string, ch <-chan T) {
	t.Helper()
	select {
	case <-ch:
		t.Fatalf("too soon: %s", what)
	case <-time.After(50 * time.Millisecond):
	}
}

// stamps are what says when the agent or anyone used the browser.
func (f *fixture) stamps(id string) [3]time.Time {
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	l := f.m.findLocked(id)
	return [3]time.Time{l.lastActivity, l.lastAgentInput, l.agentAt}
}

func (f *fixture) probes(id string) int {
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	l := f.m.findLocked(id)
	if l == nil {
		return 0
	}
	return len(l.probes)
}

// A probe isn't the agent acting (PROJ-214): it stamps nothing, doesn't
// open the recording's gate, lets the browser idle, isn't a connection,
// takes no turn, and a person can take control at once.
func TestAProbeIsNotTheAgentActing(t *testing.T) {
	f, rec := recordingFixture(t, true)
	advance := f.clock()
	s := f.start(f.m)
	advance(recording.Tail + time.Minute)
	before := f.stamps(s.ID)
	p, err := f.m.ProbeLease(context.Background(), s.ID)
	if err != nil {
		t.Fatal(err)
	}
	advance(time.Second)
	if err := f.m.RefreshRecording(context.Background(), "google"); err != nil { // asks the gate
		t.Fatal(err)
	}
	if on, _ := rec.state(s.ID); on || f.m.Recording(s.ID) {
		t.Error("a probe opened the recording's gate")
	}
	f.m.mu.Lock()
	idle, turn := f.m.findLocked(s.ID).idleLocked(f.m.now()), f.m.findLocked(s.ID).turn
	f.m.mu.Unlock()
	if idle <= recording.Tail {
		t.Errorf("idle for %v with a probe under way", idle)
	}
	if turn != nil {
		t.Error("a probe made or took the turn")
	}
	if got := f.m.ConnectedTokens(); len(got) != 0 {
		t.Errorf("ConnectedTokens = %v", got)
	}
	if got, _ := f.m.Live("google"); len(got.InUseBy) != 0 {
		t.Errorf("InUseBy = %v", got.InUseBy)
	}
	p.Release()
	p.Release() // twice is fine
	if after := f.stamps(s.ID); after != before {
		t.Errorf("a probe stamped activity: %v, was %v", after, before)
	}
	if err := f.m.TakeControl(s.ID, "person"); err != nil {
		t.Errorf("take control just after a probe = %v", err)
	}
}

// Probes are refused whenever a page call would be, while recording is
// paused, and while any agent's call is registered, admitted or not.
func TestProbesAreRefused(t *testing.T) {
	f := newFixture(t)
	advance := f.clock()
	s := f.start(f.m)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name string
		want error
		in   func() (out func())
	}{
		{"a person in control", ErrHumanDriving, func() func() {
			advance(agentQuiet + time.Second)
			must(f.m.TakeControl(s.ID, "person"))
			return func() { f.m.ReleaseControl(s.ID) }
		}},
		{"a handoff", ErrHandedOver, func() func() {
			_, err := f.m.SetNeedsHelp(s.ID, true)
			must(err)
			return func() { _, _ = f.m.SetNeedsHelp(s.ID, false) }
		}},
		{"a hold", ErrSessionHeld, func() func() {
			release, err := f.m.HoldSession(s.ID)
			must(err)
			return release
		}},
		{"a pause", ErrProbePaused, func() func() {
			resume, err := f.m.PauseRecording(s.ID)
			must(err)
			return resume
		}},
		{"a page call", ErrProbeYields, func() func() {
			ls, err := f.m.PageLease(ctx, s.ID, "tok")
			must(err)
			return ls.Release
		}},
		{"a read", ErrProbeYields, func() func() {
			ls, err := f.m.ReadLease(ctx, s.ID, "tok")
			must(err)
			return ls.Release
		}},
		{"an input", ErrProbeYields, func() func() {
			_, done, err := f.m.AgentInput(ctx, s.ID, "tok")
			must(err)
			return done
		}},
	} {
		out := c.in()
		if p, err := f.m.ProbeLease(ctx, s.ID); !errors.Is(err, c.want) {
			t.Errorf("%s: %v", c.name, err)
			if p != nil {
				p.Release()
			}
		}
		out()
		p, err := f.m.ProbeLease(ctx, s.ID)
		if err != nil {
			t.Fatalf("after %s: %v", c.name, err)
		}
		p.Release()
	}
	if _, err := f.m.ProbeLease(ctx, "nobody"); !errors.Is(err, ErrNotRunning) {
		t.Errorf("an unknown session: %v", err)
	}
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := f.m.ProbeLease(gone, s.ID); !errors.Is(err, context.Canceled) {
		t.Errorf("a caller gone: %v", err)
	}
	if n := f.probes(s.ID); n != 0 {
		t.Errorf("%d probes left", n)
	}
}

// A page call registered but not admitted, its token still being looked
// up, already keeps probes off.
func TestAnUnadmittedCallKeepsProbesOff(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.m)
	checked := 0
	f.m.SetTokenCheck(func(ctx context.Context, _ string) error {
		checked++
		if _, err := f.m.ProbeLease(ctx, s.ID); !errors.Is(err, ErrProbeYields) {
			t.Errorf("a probe during the token check: %v", err)
		}
		return nil
	})
	ls, err := f.m.PageLease(context.Background(), s.ID, "tok")
	if err != nil {
		t.Fatal(err)
	}
	ls.Release()
	if checked != 1 {
		t.Fatalf("checked %d times", checked)
	}
}

// A page call whose token check panics leaves nothing that keeps looks
// off, nor the next page call or input: not its lease, nor its turn. The
// looks go on where they were.
func TestAPanickingTokenCheckOfAPageCallLetsLooksGoOn(t *testing.T) {
	for _, name := range []string{"PageLease", "ReadLease"} {
		f := newFixture(t)
		s := f.start(f.m)
		p := f.slowProbe(s.ID)
		before := f.stamps(s.ID)
		f.m.SetTokenCheck(func(context.Context, string) error { panic("boom") })
		panicked := make(chan any, 1)
		go func() {
			defer func() { panicked <- recover() }()
			_, _ = f.foreground(s.ID)[name](context.Background())
		}()
		within(t, name+" cancels the probe", p.cancelled)
		p.letGo()
		if why := within(t, name, panicked); why == nil {
			t.Fatalf("%s: its token check didn't panic", name)
		}
		next, err := f.m.ProbeLease(context.Background(), s.ID)
		if err != nil {
			t.Fatalf("a probe after %s = %v", name, err)
		}
		if next.epoch != p.epoch || !next.Commit(func() {}) {
			t.Errorf("%s interrupted the looks", name)
		}
		next.Release()
		if f.stamps(s.ID) != before {
			t.Errorf("%s stamped activity", name)
		}
		f.m.SetTokenCheck(nil)
		for after, call := range f.foreground(s.ID) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			done, err := call(ctx)
			cancel()
			if err != nil {
				t.Fatalf("%s after %s = %v", after, name, err)
			}
			done()
		}
	}
}

// foreground are the agent's calls, each returning once it has the
// browser, with what ends it.
func (f *fixture) foreground(id string) map[string]func(ctx context.Context) (func(), error) {
	lease := func(get func(context.Context, string, string) (*Lease, error)) func(context.Context) (func(), error) {
		return func(ctx context.Context) (func(), error) {
			ls, err := get(ctx, id, "tok")
			if err != nil {
				return nil, err
			}
			return ls.Release, nil
		}
	}
	return map[string]func(context.Context) (func(), error){
		"PageLease": lease(f.m.PageLease),
		"ReadLease": lease(f.m.ReadLease),
		"AgentInput": func(ctx context.Context) (func(), error) {
			_, done, err := f.m.AgentInput(ctx, id, "tok")
			return done, err
		},
	}
}

type started struct {
	done func()
	err  error
}

// An agent's call cancels the probes under way and gets the browser only
// once they have let go; until then, no new probe starts.
func TestAgentCallsGoBeforeProbes(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.m)
	for name, call := range f.foreground(s.ID) {
		a, b := f.slowProbe(s.ID), f.slowProbe(s.ID)
		got := make(chan started, 1)
		go func() {
			done, err := call(context.Background())
			got <- started{done, err}
		}()
		for _, p := range []*slowProbe{a, b} {
			within(t, name+" cancels the probes", p.cancelled)
			if cause := context.Cause(p.Ctx); !errors.Is(cause, ErrProbeYields) {
				t.Errorf("%s: cause %v", name, cause)
			}
		}
		if _, err := f.m.ProbeLease(context.Background(), s.ID); !errors.Is(err, ErrProbeYields) {
			t.Errorf("%s: a probe while it waits: %v", name, err)
		}
		a.letGo()
		notYet(t, name+" had the browser with a probe still there", got)
		b.letGo()
		r := within(t, name+" gets the browser", got)
		if r.err != nil {
			t.Fatalf("%s: %v", name, r.err)
		}
		r.done()
	}
}

// While an input waits for a probe, a second one is refused, not queued,
// and neither counts as the agent acting yet.
func TestASecondInputIsBusyWhileTheFirstWaitsForAProbe(t *testing.T) {
	f, rec := recordingFixture(t, true)
	advance := f.clock()
	s := f.start(f.m)
	advance(time.Minute)
	before := f.stamps(s.ID)
	p := f.slowProbe(s.ID)
	got := make(chan started, 1)
	go func() {
		_, done, err := f.m.AgentInput(context.Background(), s.ID, "tok")
		got <- started{done, err}
	}()
	within(t, "the first input cancels the probe", p.cancelled)
	if _, _, err := f.m.AgentInput(context.Background(), s.ID, "tok2"); !errors.Is(err, ErrInputBusy) {
		t.Errorf("a second input = %v", err)
	}
	if after := f.stamps(s.ID); after != before {
		t.Errorf("an input waiting stamped activity: %v, was %v", after, before)
	}
	if err := f.m.RefreshRecording(context.Background(), "google"); err != nil {
		t.Fatal(err)
	}
	if on, _ := rec.state(s.ID); on {
		t.Error("an input waiting opened the recording's gate")
	}
	p.letGo()
	r := within(t, "the first input", got)
	if r.err != nil {
		t.Fatal(r.err)
	}
	wantRecording(t, rec, s.ID, true, "")
	r.done()
}

// A call waiting for a probe wakes when its caller goes away or its
// token is revoked, though the probe hasn't let go; it isn't admitted,
// stamps nothing and gives its receipt back.
func TestACallWaitingForAProbeWakes(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.m)
	for name := range f.foreground(s.ID) {
		for _, how := range []string{"gone", "revoked"} {
			p := f.slowProbe(s.ID)
			before := f.stamps(s.ID)
			id := name + "-" + how
			c := take(t, f.m, s.ID, "tok", id, FingerprintOf("act", []byte(id)))
			ctx, cancel := context.WithCancel(WithCall(context.Background(), c))
			got := make(chan error, 1)
			go func() {
				done, err := f.foreground(s.ID)[name](ctx)
				if err == nil {
					done()
				}
				got <- err
			}()
			within(t, id+" cancels the probe", p.cancelled)
			notYet(t, id+" didn't wait", got)
			want := context.Canceled
			if how == "gone" {
				cancel()
			} else {
				want = ErrRevoked
				if got := f.m.ConnectedTokens(); len(got) != 1 || got[0] != "tok" {
					t.Errorf("%s: ConnectedTokens = %v", id, got)
				}
				f.m.DisconnectToken("tok")
			}
			if err := within(t, id+" wakes", got); !errors.Is(err, want) {
				t.Errorf("%s: %v, want %v", id, err, want)
			}
			cancel()
			if n := f.probes(s.ID); n != 1 {
				t.Errorf("%s: %d probes: the test's should still be there", id, n)
			}
			if after := f.stamps(s.ID); after != before {
				t.Errorf("%s stamped activity", id)
			}
			c.End(false)
			if r, ok := f.m.CallReceipt(s.ID, "tok", id); ok {
				t.Errorf("%s kept its receipt: %+v", id, r)
			}
			if got := f.m.ConnectedTokens(); len(got) != 0 {
				t.Errorf("%s: still held by %v", id, got)
			}
			p.letGo()
			eventually(t, "the probe to let go", func() bool { return f.probes(s.ID) == 0 })
		}
	}
}

// What an input was checked for is checked again once it has waited for
// a probe, before it is admitted.
func TestAnInputIsCheckedAgainAfterItWaitsForAProbe(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.m)
	set := func(change func(l *live)) {
		f.m.mu.Lock()
		defer f.m.mu.Unlock()
		change(f.m.live["google"])
	}
	var gen uint64
	set(func(l *live) { gen = l.generation })
	for _, c := range []struct {
		name     string
		want     error
		in, back func(l *live)
	}{
		{"failed", ErrNotRunning, func(l *live) { l.sess.State = Failed }, func(l *live) { l.sess.State = Running }},
		{"another session", ErrNotRunning, func(l *live) { l.sess.ID += "x" }, func(l *live) { l.sess.ID = s.ID }},
		{"a person", ErrHumanDriving, func(l *live) { l.human = true }, func(l *live) { l.human = false }},
		{"needs help", ErrHumanDriving, func(l *live) { l.sess.State = NeedsHelp }, func(l *live) { l.sess.State = Running }},
		{"a person since", ErrPersonHadIt, func(l *live) { l.generation++ }, func(l *live) { l.generation-- }},
	} {
		before := f.stamps(s.ID)
		p := f.slowProbe(s.ID)
		call := take(t, f.m, s.ID, "tok", "c", FingerprintOf("click", []byte(c.name)))
		got := make(chan error, 1)
		go func() {
			_, done, err := f.m.AgentInputAt(WithCall(context.Background(), call), s.ID, "tok", gen)
			if err == nil {
				done()
			}
			got <- err
		}()
		within(t, c.name+": the probe is cancelled", p.cancelled)
		set(c.in)
		p.letGo()
		if err := within(t, c.name, got); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
		set(c.back)
		if after := f.stamps(s.ID); after != before {
			t.Errorf("%s: it stamped activity", c.name)
		}
		call.End(false)
		if r, ok := f.m.CallReceipt(s.ID, "tok", "c"); ok {
			t.Errorf("%s: it kept its receipt: %+v", c.name, r)
		}
		eventually(t, "the probe to let go", func() bool { return f.probes(s.ID) == 0 })
	}
}

// A page call too, a read or not, has everything checked again, each in
// turn: once it has waited for a probe, before its token is looked up, and
// after that. One refused leaves nothing: no activity, and not its turn.
func TestAPageCallIsCheckedAgainAfterEachWait(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.m)
	set := func(change func(l *live)) {
		f.m.mu.Lock()
		defer f.m.mu.Unlock()
		change(f.m.live["google"])
	}
	nothing := func(*live) {}
	for _, c := range []struct {
		name     string
		want     error
		in, back func(l *live)
		times    int
	}{
		{"failed", ErrNotRunning, func(l *live) { l.sess.State = Failed }, func(l *live) { l.sess.State = Running }, 1},
		{"another session", ErrNotRunning, func(l *live) { l.sess.ID += "x" }, func(l *live) { l.sess.ID = s.ID }, 1},
		{"a person", ErrHumanDriving, func(l *live) { l.human = true }, func(l *live) { l.human = false }, 1},
		{"needs help", ErrHandedOver, func(l *live) { l.sess.State = NeedsHelp }, func(l *live) { l.sess.State = Running }, 1},
		{"a hold", ErrSessionHeld, func(l *live) { l.holds++ }, func(l *live) { l.holds-- }, 1},
		// With its turn free too, it may take it or see that it was
		// cancelled, in no set order.
		{"cancelled", ErrRevoked, func(l *live) {
			for _, calls := range []map[*lease]struct{}{l.queued, l.leases} {
				for ls := range calls {
					ls.cancel(ErrRevoked)
				}
			}
		}, nothing, 20},
	} {
		for range c.times {
			for _, how := range []struct{ read, waits bool }{{false, true}, {false, false}, {true, true}, {true, false}} {
				lease, name := f.m.PageLease, "PageLease, "+c.name
				if how.read {
					lease, name = f.m.ReadLease, "ReadLease, "+c.name
				}
				name += map[bool]string{true: ", as it waits for a probe", false: ", as its token is looked up"}[how.waits]
				before := f.stamps(s.ID)
				var checks atomic.Int32
				f.m.SetTokenCheck(func(context.Context, string) error {
					checks.Add(1)
					set(c.in)
					return nil
				})
				got := make(chan error, 1)
				call := func() {
					ls, err := lease(context.Background(), s.ID, "tok")
					if err == nil {
						ls.Release()
					}
					got <- err
				}
				want := int32(1)
				if how.waits {
					want = 0
					p := f.slowProbe(s.ID)
					go call()
					within(t, name+": the probe is cancelled", p.cancelled)
					set(c.in)
					p.letGo()
				} else {
					go call()
				}
				if err := within(t, name, got); !errors.Is(err, c.want) {
					t.Errorf("%s: %v, want %v", name, err, c.want)
				}
				set(c.back)
				if n := checks.Load(); n != want {
					t.Errorf("%s: its token was looked up %d times, want %d", name, n, want)
				}
				if f.stamps(s.ID) != before {
					t.Errorf("%s: it stamped activity", name)
				}
				eventually(t, "the probe to let go", func() bool { return f.probes(s.ID) == 0 })
				f.m.SetTokenCheck(nil)
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				ls, err := f.m.ReadLease(ctx, s.ID, "tok") // stamps no agent input
				cancel()
				if err != nil {
					t.Fatalf("%s: the next call = %v", name, err)
				}
				ls.Release()
			}
		}
	}
}

// exclusive are what needs the browser to itself.
func (f *fixture) exclusive(id string) map[string]struct {
	cause error
	take  func() error
} {
	type ex = struct {
		cause error
		take  func() error
	}
	return map[string]ex{
		"Take control": {ErrTookControl, func() error { return f.m.TakeControl(id, "person") }},
		"a handoff": {ErrHandedOver, func() error {
			_, err := f.m.OpenHelp(id)
			return err
		}},
		"HoldSession": {ErrSessionHeld, func() error {
			_, err := f.m.HoldSession(id)
			return err
		}},
		"PauseRecording": {ErrProbePaused, func() error {
			_, err := f.m.PauseRecording(id)
			return err
		}},
		"a stop": {ErrStopping, func() error {
			_, err := f.m.Stop(context.Background(), id)
			return err
		}},
	}
}

// With nothing else under way, whatever needs the browser to itself
// cancels the probes and returns only once they have let go. What a
// cancelled probe read isn't kept, and no new one starts meanwhile.
func TestProbesLetGoBeforeAnyoneElseHasTheBrowser(t *testing.T) {
	for name := range (&fixture{}).exclusive("") {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			advance := f.clock()
			s := f.start(f.m)
			advance(agentQuiet + time.Second)
			p := f.slowProbe(s.ID)
			if !p.Commit(func() {}) {
				t.Fatal("a probe under way couldn't keep what it read")
			}
			ex := f.exclusive(s.ID)[name]
			got := make(chan error, 1)
			go func() { got <- ex.take() }()
			within(t, "the probe is cancelled", p.cancelled)
			if cause := context.Cause(p.Ctx); !errors.Is(cause, ex.cause) {
				t.Errorf("cause %v, want %v", cause, ex.cause)
			}
			if p.Commit(func() { t.Error("a cancelled probe kept what it read") }) {
				t.Error("Commit said it ran")
			}
			if np, err := f.m.ProbeLease(context.Background(), s.ID); err == nil {
				np.Release()
				t.Error("a new probe started meanwhile")
			}
			notYet(t, "it had the browser with a probe still there", got)
			p.letGo()
			if err := within(t, "it gets the browser", got); err != nil {
				t.Fatal(err)
			}
			if n := f.probes(s.ID); n != 0 {
				t.Errorf("%d probes left", n)
			}
		})
	}
}

// Take control gives up if a stop began while it waited for a probe, and
// leaves no control set (as PROJ-200, for a wait on a probe alone).
func TestTakeControlIsCheckedAgainAfterItWaitsForAProbe(t *testing.T) {
	f := newFixture(t)
	advance := f.clock()
	s := f.start(f.m)
	advance(agentQuiet + time.Second)
	p := f.slowProbe(s.ID)
	got := make(chan error, 1)
	go func() { got <- f.m.TakeControl(s.ID, "person") }()
	within(t, "the probe is cancelled", p.cancelled)
	f.m.mu.Lock()
	f.m.live["google"].stops++ // a stop began, and failed
	f.m.mu.Unlock()
	p.letGo()
	if err := within(t, "Take control", got); !errors.Is(err, ErrNotRunning) {
		t.Errorf("Take control across a stop = %v", err)
	}
	if snap, _ := f.m.Live("google"); snap.HumanControl {
		t.Error("control was left set")
	}
}

// A session that ends while HoldSession or PauseRecording waits for a
// probe refuses them, and leaves no hold or pause.
func TestAHoldOrPauseOnASessionThatEndedMeanwhileIsRefused(t *testing.T) {
	for _, name := range []string{"HoldSession", "PauseRecording"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			s := f.start(f.m)
			p := f.slowProbe(s.ID)
			f.m.mu.Lock()
			l := f.m.live["google"]
			f.m.mu.Unlock()
			got := make(chan error, 1)
			take := f.exclusive(s.ID)[name].take
			go func() { got <- take() }()
			within(t, "the probe is cancelled", p.cancelled)
			f.m.mu.Lock()
			l.sess.State = Failed
			f.m.mu.Unlock()
			p.letGo()
			if err := within(t, name, got); !errors.Is(err, ErrNotRunning) {
				t.Errorf("%s on a session that ended: %v", name, err)
			}
			f.m.mu.Lock()
			defer f.m.mu.Unlock()
			if l.holds != 0 || l.recPauses != 0 {
				t.Errorf("left %d holds and %d pauses", l.holds, l.recPauses)
			}
			l.sess.State = Running
		})
	}
}

// A pause doesn't wait for a page call, which its caller may hold (a
// secret typed by a page tool), only for probes.
func TestAPauseDoesNotWaitForItsCallersOwnPageCall(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.m)
	ls, err := f.m.PageLease(context.Background(), s.ID, "tok")
	if err != nil {
		t.Fatal(err)
	}
	defer ls.Release()
	got := make(chan func(), 1)
	go func() {
		resume, err := f.m.PauseRecording(s.ID)
		if err != nil {
			t.Error(err)
		}
		got <- resume
	}()
	resume := within(t, "PauseRecording inside a page call", got)
	if err := context.Cause(ls.Ctx); err != nil {
		t.Errorf("it cancelled the page call: %v", err)
	}
	if resume != nil {
		resume()
	}
}

// A browser that dies cancels its probes, and its profile is let go only
// once they have let go of its control socket, which the profile's next
// browser uses too.
func TestASessionsEndWaitsForItsProbes(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.m)
	p := f.slowProbe(s.ID)
	f.rt.Exit(s.ContainerID, 1)
	within(t, "the probe is cancelled", p.cancelled)
	time.Sleep(50 * time.Millisecond) // the end goes on as far as it can
	if _, ok := f.m.Live("google"); !ok {
		t.Fatal("the profile was let go with a probe still on its socket")
	}
	if p.Commit(func() {}) {
		t.Error("a probe of an ended session kept what it read")
	}
	p.letGo()
	eventually(t, "the profile to be let go", func() bool {
		_, ok := f.m.Live("google")
		return !ok
	})
}

// A stop asks Docker to close the browser only once the probes have let
// go: the wait in stopIf, not only the end's on the socket, which comes
// after the browser has closed.
func TestAStopClosesTheBrowserOnlyOnceProbesHaveLetGo(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.m)
	p := f.slowProbe(s.ID)
	asked := make(chan int, 1)
	f.rt.Mu.Lock()
	f.rt.BeforeStop = func(string) { asked <- f.probes(s.ID) }
	f.rt.Mu.Unlock()
	got := make(chan error, 1)
	go func() {
		_, err := f.m.Stop(context.Background(), s.ID)
		got <- err
	}()
	within(t, "the probe is cancelled", p.cancelled)
	notYet(t, "Docker was asked to stop a browser a probe was still reading", asked)
	p.letGo()
	if n := within(t, "Docker is asked to stop it", asked); n != 0 {
		t.Errorf("%d probes left as the browser closes", n)
	}
	if err := within(t, "Stop", got); err != nil {
		t.Fatal(err)
	}
}

// holdEnd keeps the session's end, once its final state is set, from
// letting go of the session, until release; ending reports that it got
// there.
func (f *fixture) holdEnd() (ending func() bool, release func()) {
	f.m.mu.Lock()
	l := f.m.live["google"]
	if _, ok := f.m.sockOpLocked(l); !ok {
		f.t.Fatal("the session is ending already")
	}
	f.m.mu.Unlock()
	done := false
	return func() bool {
			f.m.mu.Lock()
			defer f.m.mu.Unlock()
			return f.m.live["google"] == l && !l.sess.State.Live()
		}, func() {
			f.m.mu.Lock()
			defer f.m.mu.Unlock()
			if !done {
				done = true
				f.m.sockOpDoneLocked(l)
			}
		}
}

// A session that ends while OpenHelp waits for a probe refuses the help,
// though it is still in the map as its final state is saved; so does
// SetNeedsHelp. One that began to stop refuses it too, though its stop
// fails, and is put back Running.
func TestHelpOnASessionThatIsEndingIsRefused(t *testing.T) {
	for name, ask := range map[string]func(f *fixture, id string) error{
		"OpenHelp":     func(f *fixture, id string) error { _, err := f.m.OpenHelp(id); return err },
		"SetNeedsHelp": func(f *fixture, id string) error { _, err := f.m.SetNeedsHelp(id, true); return err },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			s := f.start(f.m)
			ending, release := f.holdEnd()
			defer release()
			p := f.slowProbe(s.ID)
			got := make(chan error, 1)
			go func() { got <- ask(f, s.ID) }()
			within(t, "the probe is cancelled", p.cancelled)
			f.rt.Exit(s.ContainerID, 1)
			eventually(t, "the session to be ending", ending)
			p.letGo()
			if err := within(t, name, got); !errors.Is(err, ErrNotRunning) {
				t.Errorf("on a session that is ending: %v", err)
			}
		})
	}
	f := newFixture(t)
	s := f.start(f.m)
	p := f.slowProbe(s.ID)
	got := make(chan error, 1)
	go func() {
		_, err := f.m.OpenHelp(s.ID)
		got <- err
	}()
	within(t, "the probe is cancelled", p.cancelled)
	stop := make(chan error, 1)
	f.rt.Mu.Lock()
	f.rt.StopErr = errors.New("docker is down")
	f.rt.Mu.Unlock()
	go func() { _, err := f.m.Stop(context.Background(), s.ID); stop <- err }()
	eventually(t, "the stop to begin", func() bool { got, _ := f.m.Live("google"); return got.State == Stopping })
	p.letGo()
	if err := within(t, "OpenHelp", got); !errors.Is(err, ErrNotRunning) {
		t.Errorf("on a session that is stopping: %v", err)
	}
	if err := within(t, "the stop", stop); err == nil {
		t.Error("the stop worked")
	}
	if got, _ := f.m.Live("google"); got.State != Running {
		t.Errorf("after the stop failed: %s", got.State)
	}
}

// A stop that begins while OpenHelp waits for a look to let go refuses the
// help, whether the stop works or fails, and whichever of the two goes on
// first once it has. Help that never opened is in no event and not in the
// log. A browser put back is the agents' and their watches' again, as
// after any stop that fails.
func TestAStopRefusesHelpThatWaitsForALook(t *testing.T) {
	for _, c := range []struct {
		name             string
		fails, stopFirst bool
	}{
		{"the stop works", false, false},
		{"the stop works, over before OpenHelp wakes", false, true},
		{"the stop fails", true, false},
		{"the stop fails, over before OpenHelp wakes", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newWatchFixture(t)
			ctx := context.Background()
			f.set("sess", WatchSpec{Kind: WatchSession})
			f.set("tok", WatchSpec{Kind: WatchTabs, Cooldown: cool(0)})
			f.look(tabsSource, seconds(2)) // its baseline
			told := func(when string, want ...SessionEvent) {
				t.Helper()
				var got []SessionEvent
				for _, e := range f.poll("sess", 0).Events {
					got = append(got, e.Event)
				}
				if !slices.Equal(got, want) {
					t.Errorf("%s: told %v, want %v", when, got, want)
				}
			}
			inState := func(want State) func() bool {
				return func() bool { got, _ := f.m.Live("google"); return got.State == want }
			}
			p := f.slowProbe(f.s.ID)

			// OpenHelp waits for inputs too, and a stop doesn't: one held in
			// its token check has the stop go first.
			checked := make(chan struct{})
			endCheck := sync.OnceFunc(func() { close(checked) })
			defer endCheck()
			input := make(chan error, 1)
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
					_, done, err := f.m.AgentInput(ctx, f.s.ID, "held")
					if err == nil {
						done()
					}
					input <- err
				}()
				within(t, "the input's token check", checking)
			}

			help := make(chan error, 1)
			go func() { _, err := f.m.OpenHelp(f.s.ID); help <- err }()
			// Each holds the lock from its change of state until it waits.
			eventually(t, "OpenHelp to wait", inState(NeedsHelp))
			within(t, "the look is cancelled", p.cancelled)

			asked, answer := make(chan int, 1), make(chan struct{})
			letStop := sync.OnceFunc(func() { close(answer) })
			defer letStop()
			f.rt.Mu.Lock()
			if c.fails {
				f.rt.StopErr = errors.New("docker is down")
			}
			f.rt.BeforeStop = func(string) { asked <- f.probes(f.s.ID); <-answer }
			f.rt.Mu.Unlock()
			stopped := make(chan error, 1)
			go func() { _, err := f.m.Stop(ctx, f.s.ID); stopped <- err }()
			eventually(t, "the stop to wait", inState(Stopping))
			told("as both wait", BrowserStopping)
			if np, err := f.m.ProbeLease(ctx, f.s.ID); err == nil {
				np.Release()
				t.Error("a look started as both wait")
			}
			if _, done, err := f.m.AgentInput(ctx, f.s.ID, "tok"); err == nil {
				done()
				t.Error("an input started as both wait")
			}
			select {
			case <-asked:
				t.Error("Docker was asked to stop a browser that a look was reading")
			case err := <-help:
				t.Fatalf("OpenHelp returned with a look still there: %v", err)
			default:
			}

			p.letGo()
			if n := within(t, "Docker is asked to stop it", asked); n != 0 {
				t.Errorf("%d looks left as the browser closes", n)
			}
			refused := func() {
				t.Helper()
				if err := within(t, "OpenHelp", help); !errors.Is(err, ErrNotRunning) {
					t.Errorf("OpenHelp = %v, want ErrNotRunning", err)
				}
			}
			stopOver := func() {
				t.Helper()
				letStop()
				if err := within(t, "the stop", stopped); (err != nil) != c.fails {
					t.Errorf("the stop = %v", err)
				}
			}
			if c.stopFirst {
				stopOver()
				if c.fails {
					told("put back, OpenHelp still waiting", BrowserStopping)
					if np, err := f.m.ProbeLease(ctx, f.s.ID); err == nil {
						np.Release()
						t.Error("a look started before OpenHelp gave up")
					}
				}
				select {
				case err := <-help:
					t.Fatalf("OpenHelp returned with an input still there: %v", err)
				default:
				}
				endCheck()
				if err := within(t, "the input", input); err == nil {
					t.Error("the input that was cancelled went ahead")
				}
				refused()
			} else {
				refused()
				told("refused, still stopping", BrowserStopping)
				if !inState(Stopping)() {
					t.Error("OpenHelp's refusal ended the stop")
				}
				stopOver()
			}
			f.rt.Mu.Lock()
			f.rt.StopErr, f.rt.BeforeStop = nil, nil
			f.rt.Mu.Unlock()

			if !c.fails {
				out := f.poll("sess", 0)
				if !out.Ended || len(out.Events) != 1 || out.Events[0].Event != BrowserStopped || out.Events[0].Unread != 1 {
					t.Errorf("once stopped: %+v", out)
				}
				for _, e := range f.m.Runs("google")[0].Entries {
					if e.Kind == KindHandoff {
						t.Errorf("the log tells of help that never opened: %q", e.What)
					}
				}
				// The profile's next browser takes looks and inputs.
				if f.s, _, _ = f.m.Start(ctx, "google", profiles.ModeVisual); f.s.State != Running {
					t.Fatalf("started again: %s", f.s.State)
				}
				f.advance(agentQuiet + time.Second)
				f.set("tok", WatchSpec{Kind: WatchTabs, Cooldown: cool(0)})
			} else {
				told("running again", BrowserStopping, BrowserRunning)
				if got, _ := f.m.Live("google"); got.State != Running || f.stored(f.s.ID).State != Running {
					t.Errorf("after the stop failed: %s, stored %s", got.State, f.stored(f.s.ID).State)
				}
			}

			// Its watches begin afresh, then tell of the next change.
			f.src.set(func(s *fakeSources) { s.tabs = append(s.tabs, Tab{ID: "b"}) })
			if f.look(tabsSource, seconds(2)).refused {
				t.Error("the first look afterwards was refused")
			}
			f.wantFired("what changed meanwhile", 0)
			f.src.set(func(s *fakeSources) { s.tabs = s.tabs[:1] })
			f.look(tabsSource, seconds(2))
			f.wantFired("a change afterwards", 1)
			if _, done, err := f.m.AgentInput(ctx, f.s.ID, "tok"); err != nil {
				t.Errorf("an input afterwards: %v", err)
			} else {
				done()
			}
			if c.fails {
				// Help that has opened is told of as before.
				if _, err := f.m.OpenHelp(f.s.ID); err != nil {
					t.Fatalf("help afterwards: %v", err)
				}
				f.rt.Mu.Lock()
				f.rt.StopErr = errors.New("docker is down")
				f.rt.Mu.Unlock()
				if _, err := f.m.Stop(ctx, f.s.ID); err == nil {
					t.Fatal("the second stop worked")
				}
				told("with help open", BrowserStopping, BrowserRunning, BrowserStopping, BrowserNeedsHelp)
				f.rt.Mu.Lock()
				f.rt.StopErr = nil
				f.rt.Mu.Unlock()
			}
		})
	}
}

// Nor does the log tell of help that never opened when the browser exits
// as OpenHelp waits for a look.
func TestHelpThatNeverOpenedIsNotLoggedAsCancelled(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.m)
	ending, release := f.holdEnd()
	defer release()
	p := f.slowProbe(s.ID)
	help := make(chan error, 1)
	go func() { _, err := f.m.OpenHelp(s.ID); help <- err }()
	within(t, "the look is cancelled", p.cancelled)
	f.rt.Exit(s.ContainerID, 1)
	eventually(t, "the session to be ending", ending)
	p.letGo()
	if err := within(t, "OpenHelp", help); !errors.Is(err, ErrNotRunning) {
		t.Errorf("OpenHelp = %v, want ErrNotRunning", err)
	}
	release()
	eventually(t, "the session to end", func() bool { _, ok := f.m.Live("google"); return !ok })
	for _, e := range f.m.Runs("google")[0].Entries {
		if e.Kind == KindHandoff {
			t.Errorf("the log tells of it: %q", e.What)
		}
	}
}

// Start called while the previous session has already reached Failed or Stopped
// (still in m.live until its in-flight socket ops finish) must wait for it to
// finish ending and start a fresh browser, never attaching to the dead one or
// failing with the previous browser's exit error.
func TestStartWaitsForSessionThatIsEnding(t *testing.T) {
	for name, endIt := range map[string]func(f *fixture, s Session){
		"crashed": func(f *fixture, s Session) { f.rt.Exit(s.ContainerID, 1) },
		"stopped": func(f *fixture, s Session) {
			go func() { _, _ = f.m.Stop(context.Background(), s.ID) }()
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			s := f.start(f.m)
			ending, release := f.holdEnd()
			defer release()
			endIt(f, s)
			eventually(t, "the session to be ending", ending)

			type res struct {
				s        Session
				attached bool
				err      error
			}
			started := make(chan res, 1)
			go func() {
				next, attached, err := f.m.Start(context.Background(), "google", "")
				started <- res{next, attached, err}
			}()
			select {
			case got := <-started:
				t.Fatalf("Start returned before the ending session released the profile: %+v", got)
			case <-time.After(30 * time.Millisecond):
			}
			release()
			got := within(t, "Start after ending session releases", started)
			if got.err != nil || got.attached || got.s.State != Running || got.s.ID == s.ID {
				t.Fatalf("Start = %+v, want a fresh Running session (prev %s)", got, s.ID)
			}
		})
	}
}
