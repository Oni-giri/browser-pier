package sessions

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
)

// What an agent's input does about its token (PROJ-212) and about watches'
// probes (PROJ-214), together: it is registered, its token is checked, it
// waits until no probe is under way, and it is admitted.

// pendingInput is an agent's input that is registered and not admitted.
type pendingInput struct {
	f      *fixture
	l      *live
	call   *Call
	cancel func() // its caller goes away
	// checking is closed once its token is being checked, and answer ends
	// the check.
	checking chan struct{}
	answer   func(error)
	// probe was under way as it was registered.
	probe *slowProbe
	// epoch is the session's watchEpoch before it was registered.
	epoch uint64
	got   chan admission
}

// admission is how an input's start ended, with the probes under way then.
type admission struct {
	done   func()
	err    error
	probes int
}

// startInput starts an input of tok while a probe is under way, as far as
// its token's check, which waits for its answer, or for its caller to go.
func startInput(t *testing.T, f *fixture, id string) *pendingInput {
	t.Helper()
	in := &pendingInput{f: f, checking: make(chan struct{}), got: make(chan admission, 1)}
	f.m.mu.Lock()
	in.l = f.m.findLocked(id)
	in.epoch = in.l.watchEpoch
	f.m.mu.Unlock()
	answers := make(chan error, 1)
	var once sync.Once
	in.answer = func(err error) { once.Do(func() { answers <- err }) }
	f.m.SetTokenCheck(func(ctx context.Context, tokenID string) error {
		if tokenID != "tok" {
			return nil
		}
		unlocked := make(chan struct{})
		go func() {
			f.m.ConnectedTokens() // takes the lock
			close(unlocked)
		}()
		select {
		case <-unlocked:
		case <-time.After(5 * time.Second):
			t.Error("the token is checked with the lock held")
		}
		close(in.checking)
		select {
		case err := <-answers:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	in.probe = f.slowProbe(id)
	in.call = take(t, f.m, id, "tok", "c", FingerprintOf("click", []byte(`{}`)))
	ctx, cancel := context.WithCancel(WithCall(context.Background(), in.call))
	in.cancel = cancel
	t.Cleanup(func() {
		in.answer(errors.New("the test is over"))
		cancel()
	})
	go func() {
		_, done, err := f.m.AgentInput(ctx, id, "tok")
		f.m.mu.Lock()
		n := len(in.l.probes)
		f.m.mu.Unlock()
		in.got <- admission{done, err, n}
	}()
	within(t, "the input cancels the probe", in.probe.cancelled)
	within(t, "its token is checked", in.checking)
	return in
}

// blocked checks what holds from its registration on: no probe starts, and
// another input is busy.
func (in *pendingInput) blocked(t *testing.T, when string) {
	t.Helper()
	id := in.l.sess.ID
	if p, err := in.f.m.ProbeLease(context.Background(), id); !errors.Is(err, ErrProbeYields) {
		t.Errorf("%s: a probe = %v", when, err)
		if err == nil {
			p.Release()
		}
	}
	if _, done, err := in.f.m.AgentInput(context.Background(), id, "tok2"); !errors.Is(err, ErrInputBusy) {
		t.Errorf("%s: a second input = %v", when, err)
		if err == nil {
			done()
		}
	}
}

// acted is when the agent last acted, as Take control and recording see it.
func (in *pendingInput) acted() [2]time.Time {
	in.f.m.mu.Lock()
	defer in.f.m.mu.Unlock()
	return [2]time.Time{in.l.lastAgentInput, in.l.agentAt}
}

// leftNothing checks that a refused input counted as nothing.
func (in *pendingInput) leftNothing(t *testing.T, before [2]time.Time) {
	t.Helper()
	// A person who takes the browser forgets when the agent last acted.
	if now := in.acted(); now[0] != before[0] || (now[1] != before[1] && !now[1].IsZero()) {
		t.Errorf("it counted as the agent acting: %v, was %v", now, before)
	}
	in.f.m.mu.Lock()
	inputs := len(in.l.inputs)
	in.f.m.mu.Unlock()
	if inputs != 0 || slices.Contains(in.f.m.ConnectedTokens(), "tok") {
		t.Errorf("%d inputs left, or its token is held: %v", inputs, in.f.m.ConnectedTokens())
	}
	in.call.End(false)
	if r, ok := in.f.m.CallReceipt(in.l.sess.ID, "tok", "c"); ok {
		t.Errorf("it kept its receipt: %+v", r)
	}
}

// From its registration until it ends, no probe starts and another input is
// busy: while its token is checked, while it waits for the probe it
// cancelled to let go, and while it acts. It is admitted, and counts as the
// agent acting, only once that has let go, however long ago its token was
// checked.
func TestAnInputKeepsProbesOffFromItsTokenCheckToItsEnd(t *testing.T) {
	f, rec := recordingFixture(t, true)
	advance := f.clock()
	s := f.start(f.m)
	advance(agentQuiet + time.Second)
	in := startInput(t, f, s.ID)
	before := in.acted()
	notActing := func(when string) {
		t.Helper()
		if err := f.m.RefreshRecording(context.Background(), "google"); err != nil {
			t.Fatal(err)
		}
		if on, _ := rec.state(s.ID); on || in.acted() != before {
			t.Errorf("%s: it counts as the agent acting (recording %v)", when, on)
		}
	}
	in.blocked(t, "while its token is checked")
	notActing("while its token is checked")
	in.answer(nil)
	notYet(t, "admitted with the probe still under way", in.got)
	in.blocked(t, "while it waits for the probe")
	notActing("while it waits for the probe")
	in.probe.letGo()
	r := within(t, "the input", in.got)
	if r.err != nil || r.probes != 0 {
		t.Fatalf("%v, with %d probes under way", r.err, r.probes)
	}
	in.blocked(t, "while it acts")
	wantRecording(t, rec, s.ID, true, "")
	r.done()
	p, err := f.m.ProbeLease(context.Background(), s.ID)
	if err != nil {
		t.Fatalf("a probe once it has ended = %v", err)
	}
	p.Release()
}

// The probe may let go first: the input still waits for its token.
func TestAnInputWaitsForItsTokenOnceProbesHaveLetGo(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.m)
	in := startInput(t, f, s.ID)
	in.probe.letGo()
	eventually(t, "the probe to let go", func() bool { return f.probes(s.ID) == 0 })
	notYet(t, "admitted before its token was checked", in.got)
	in.blocked(t, "with no probe left")
	in.answer(nil)
	r := within(t, "the input", in.got)
	if r.err != nil {
		t.Fatal(r.err)
	}
	r.done()
}

// An input that its token's check refuses, or that panics there, waits for
// no probe and leaves nothing: probes can start at once, and the watches'
// looks don't begin afresh, though the one it cancelled is lost.
func TestAnInputItsTokenCheckRefusesLetsProbesRunAgain(t *testing.T) {
	for name, answer := range map[string]error{"revoked": ErrRevoked, "a failed lookup": errors.New("the database is locked")} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			s := f.start(f.m)
			in := startInput(t, f, s.ID)
			before := in.acted()
			in.answer(answer)
			r := within(t, "the input", in.got)
			if !errors.Is(r.err, answer) || r.probes != 1 {
				t.Fatalf("%v, with %d probes under way; want %v and the one that hasn't let go", r.err, r.probes, answer)
			}
			in.leftNothing(t, before)
			p, err := f.m.ProbeLease(context.Background(), s.ID)
			if err != nil || p.epoch != in.epoch {
				t.Fatalf("a probe afterwards = %v; looks interrupted %v", err, err == nil)
			}
			if !p.Commit(func() {}) {
				t.Error("what it reads is dropped")
			}
			p.Release()
			in.probe.letGo()
		})
	}
	t.Run("a panic", func(t *testing.T) {
		f := newFixture(t)
		s := f.start(f.m)
		f.m.SetTokenCheck(func(context.Context, string) error { panic("boom") })
		func() {
			defer func() { _ = recover() }()
			_, _, _ = f.m.AgentInput(context.Background(), s.ID, "tok")
		}()
		p, err := f.m.ProbeLease(context.Background(), s.ID)
		if err != nil {
			t.Fatalf("a probe afterwards = %v", err)
		}
		p.Release()
	})
}

// Whatever takes the browser from an agent's input, or ends it, does so
// while its token is checked as while it waits for a probe: it is refused
// with the cause, and leaves nothing. A revocation, a handoff, a stop, Take
// control and the caller's going wake it without the probe letting go.
// What doesn't end an input (a hold or a pause, which keep only page calls
// or probes off, and Take control too soon) leaves it to be admitted.
func TestWhatEndsAnInputBeforeItIsAdmitted(t *testing.T) {
	type outcome struct {
		// done is what it answers, once it ends.
		done chan error
		// undo puts the browser back; nil once it has ended.
		undo func()
	}
	later := func(f func() error) outcome {
		o := outcome{done: make(chan error, 1)}
		go func() { o.done <- f() }()
		return o
	}
	for name, c := range map[string]struct {
		old   bool // the input has run for takeOverAfter
		begin func(in *pendingInput, id string) outcome
		began func(l *live) bool // with m.mu held; nil: at once
		want  []error            // any of these; none: it is admitted
		op    error
		// afterProbe: in the wait, it ends only once the probe has let go.
		afterProbe bool
	}{
		"the caller goes": {begin: func(in *pendingInput, _ string) outcome {
			in.cancel()
			return outcome{undo: func() {}}
		}, want: []error{context.Canceled}},
		"revoked": {begin: func(in *pendingInput, _ string) outcome {
			in.f.m.DisconnectToken("tok")
			return outcome{undo: func() {}}
		}, want: []error{ErrRevoked}},
		"Take control": {old: true, begin: func(in *pendingInput, id string) outcome {
			o := later(func() error { return in.f.m.TakeControl(id, "person") })
			o.undo = func() { in.f.m.ReleaseControl(id) }
			return o
		}, began: func(l *live) bool { return l.human }, want: []error{ErrTookControl}},
		"Take control, too soon": {begin: func(in *pendingInput, id string) outcome {
			o := later(func() error { return in.f.m.TakeControl(id, "person") })
			o.undo = func() {}
			return o
		}, op: ErrAgentDriving},
		"a handoff": {begin: func(in *pendingInput, id string) outcome {
			o := later(func() error { _, err := in.f.m.SetNeedsHelp(id, true); return err })
			o.undo = func() { _, _ = in.f.m.SetNeedsHelp(id, false) }
			return o
		}, began: func(l *live) bool { return l.sess.State == NeedsHelp }, want: []error{ErrHandedOver}},
		"a hold": {begin: func(in *pendingInput, id string) outcome {
			release := make(chan func(), 1)
			o := later(func() error {
				r, err := in.f.m.HoldSession(id)
				release <- r
				return err
			})
			o.undo = func() { (<-release)() }
			return o
		}, began: func(l *live) bool { return l.holds > 0 }},
		"a pause": {begin: func(in *pendingInput, id string) outcome {
			resume := make(chan func(), 1)
			o := later(func() error {
				r, err := in.f.m.PauseRecording(id)
				resume <- r
				return err
			})
			o.undo = func() { (<-resume)() }
			return o
		}, began: func(l *live) bool { return l.recPauses > 0 }},
		"a stop": {begin: func(in *pendingInput, id string) outcome {
			return later(func() error { _, err := in.f.m.Stop(context.Background(), id); return err })
		}, began: func(l *live) bool { return l.sess.State != Running }, want: []error{ErrStopping}},
		"the session ends": {begin: func(in *pendingInput, _ string) outcome {
			in.f.rt.Exit(in.l.sess.ContainerID, 1)
			return outcome{}
		}, began: func(l *live) bool { return l.sess.State == Failed },
			// As it is found: ending, or ended and so cancelled.
			want: []error{ErrNotRunning, ErrStopping}, afterProbe: true},
	} {
		for _, phase := range []string{"checking", "waiting"} {
			t.Run(name+"/"+phase, func(t *testing.T) {
				f, rec := recordingFixture(t, true)
				advance := f.clock()
				s := f.start(f.m)
				advance(agentQuiet + time.Second)
				in := startInput(t, f, s.ID)
				before := in.acted()
				in.blocked(t, "at first")
				if phase == "waiting" {
					in.answer(nil)
					notYet(t, "admitted with the probe still under way", in.got)
				} else {
					in.probe.letGo()
					eventually(t, "the probe to let go", func() bool { return f.probes(s.ID) == 0 })
				}
				if c.old {
					advance(takeOverAfter)
				}
				o := c.begin(in, s.ID)
				if c.began != nil {
					eventually(t, "it to begin", func() bool {
						f.m.mu.Lock()
						defer f.m.mu.Unlock()
						return c.began(in.l)
					})
				}
				if phase == "checking" {
					if name != "the caller goes" {
						notYet(t, "admitted or refused before its check ended", in.got)
					}
					in.answer(nil)
				}
				if c.want == nil || c.afterProbe {
					in.probe.letGo()
				}
				r := within(t, "the input", in.got)
				if c.want == nil {
					if r.err != nil || r.probes != 0 {
						t.Fatalf("%v, with %d probes under way", r.err, r.probes)
					}
					if o.done != nil {
						// It doesn't wait for the input either.
						if err := within(t, name, o.done); !errors.Is(err, c.op) {
							t.Errorf("%s = %v, want %v", name, err, c.op)
						}
					}
					r.done()
					o.undo()
				} else {
					if !slices.ContainsFunc(c.want, func(err error) bool { return errors.Is(r.err, err) }) {
						t.Fatalf("%v, want one of %v", r.err, c.want)
					}
					if phase == "waiting" && !c.afterProbe && r.probes != 1 {
						t.Errorf("it woke with %d probes under way, want the one that hasn't let go", r.probes)
					}
					in.leftNothing(t, before)
					if on, _ := rec.state(s.ID); on {
						t.Error("it is recorded")
					}
					in.probe.letGo()
					if o.done != nil {
						if err := within(t, name, o.done); !errors.Is(err, c.op) {
							t.Errorf("%s = %v, want %v", name, err, c.op)
						}
					}
					if o.undo == nil {
						return // the session is over
					}
					o.undo()
				}
				eventually(t, "a probe to start again", func() bool {
					p, err := f.m.ProbeLease(context.Background(), s.ID)
					if err == nil {
						p.Release()
					}
					return err == nil
				})
			})
		}
	}
}
