package sessions

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/recording"
)

// An agent input's token is looked up again once the input is registered
// (PROJ-212), as a page call's is. Until it passes, the input isn't the
// agent acting: refused, it leaves no stamp, recording or receipt, and
// the next input gets its turn.
func TestAnInputRefusedByTheTokenCheckIsNoActivity(t *testing.T) {
	f, rec := recordingFixture(t, true)
	advance := f.clock()
	s := f.start(f.m)
	advance(agentQuiet + time.Second)
	stamps := func() [3]time.Time {
		f.m.mu.Lock()
		defer f.m.mu.Unlock()
		l := f.m.findLocked(s.ID)
		return [3]time.Time{l.lastActivity, l.lastAgentInput, l.agentAt}
	}
	regate := func() {
		f.m.mu.Lock()
		defer f.m.mu.Unlock()
		f.m.regateLocked(f.m.findLocked(s.ID))
	}
	before := stamps()
	var answer error
	f.m.SetTokenCheck(func(_ context.Context, tokenID string) error {
		// Called without the lock, once the input is registered: a
		// revocation now would cancel it.
		if got := f.m.ConnectedTokens(); len(got) != 1 || got[0] != tokenID {
			t.Errorf("checked before the input was registered: ConnectedTokens = %v", got)
		}
		if _, _, err := f.m.AgentInput(context.Background(), s.ID, "other"); !errors.Is(err, ErrInputBusy) {
			t.Errorf("another input during the check = %v", err)
		}
		// Something else asks the recording's gate meanwhile.
		regate()
		wantRecording(t, rec, s.ID, false, "")
		advance(time.Second) // the lookup takes a while
		return answer
	})
	gen := uint64(0)
	f.m.mu.Lock()
	gen = f.m.findLocked(s.ID).generation
	f.m.mu.Unlock()
	input := map[string]func(context.Context) (context.Context, func(), error){
		"AgentInput": func(ctx context.Context) (context.Context, func(), error) { return f.m.AgentInput(ctx, s.ID, "tok") },
		"AgentInputAt": func(ctx context.Context) (context.Context, func(), error) {
			return f.m.AgentInputAt(ctx, s.ID, "tok", gen)
		},
	}
	fp := FingerprintOf("computer", []byte(`{}`))
	for name, begin := range input {
		for _, answer = range []error{ErrRevoked, errors.New("the database is locked")} {
			c := take(t, f.m, s.ID, "tok", "x", fp)
			if _, _, err := begin(WithCall(context.Background(), c)); !errors.Is(err, answer) {
				t.Fatalf("%s, the check answering %v: %v", name, answer, err)
			}
			c.End(false)
			if r, ok := f.m.CallReceipt(s.ID, "tok", "x"); ok {
				t.Fatalf("%s: a refused input kept its receipt: %+v", name, r)
			}
			if got := f.m.ConnectedTokens(); len(got) != 0 {
				t.Fatalf("%s: a refused input is still held by %v", name, got)
			}
		}
	}
	if after := stamps(); after != before {
		t.Fatalf("a refused input stamped activity: %v, was %v", after, before)
	}
	wantRecording(t, rec, s.ID, false, "")
	if err := f.m.TakeControl(s.ID, "person"); err != nil {
		t.Fatalf("take control just after a refused input = %v", err)
	}
	f.m.ReleaseControl(s.ID)

	// A live token's input is the agent acting from then on.
	answer = nil
	c := take(t, f.m, s.ID, "tok", "x", fp)
	_, done, err := f.m.AgentInput(WithCall(context.Background(), c), s.ID, "tok")
	if err != nil {
		t.Fatal(err)
	}
	wantRecording(t, rec, s.ID, true, recording.Reason(""))
	if r, _ := f.m.CallReceipt(s.ID, "tok", "x"); r.State != CallRunning {
		t.Fatalf("an admitted input's receipt: %+v", r)
	}
	done()
	if err := f.m.TakeControl(s.ID, "person"); !errors.Is(err, ErrAgentDriving) {
		t.Fatalf("take control just after an input = %v", err)
	}
}

// What cancels an input while its token is checked refuses it with its
// own cause, and a handoff waits for it to be let go. A session that
// ended without having cancelled it yet refuses it too.
func TestAnInputCutDuringTheTokenCheckIsRefused(t *testing.T) {
	handoff := make(chan error, 1)
	for name, c := range map[string]struct {
		during func(f *fixture, id string)
		want   error
	}{
		"revoked": {func(f *fixture, _ string) { f.m.DisconnectToken("tok") }, ErrRevoked},
		"handoff": {func(f *fixture, id string) {
			go func() {
				_, err := f.m.SetNeedsHelp(id, true)
				handoff <- err
			}()
			// Once it has cancelled the input, it waits for it.
			for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
				if s, _ := f.m.Live("google"); s.State == NeedsHelp {
					return
				}
			}
			t.Error("the handoff never began")
		}, ErrHandedOver},
		"ended": {func(f *fixture, id string) {
			f.m.mu.Lock()
			f.m.findLocked(id).sess.State = Failed
			f.m.mu.Unlock()
		}, ErrNotRunning},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			s := f.start(f.m)
			f.m.SetTokenCheck(func(context.Context, string) error {
				c.during(f, s.ID)
				return nil
			})
			call := take(t, f.m, s.ID, "tok", "x", FingerprintOf("computer", []byte(`{}`)))
			if _, _, err := f.m.AgentInput(WithCall(context.Background(), call), s.ID, "tok"); !errors.Is(err, c.want) {
				t.Fatalf("got %v, want %v", err, c.want)
			}
			call.End(false)
			if r, ok := f.m.CallReceipt(s.ID, "tok", "x"); ok {
				t.Fatalf("a refused input kept its receipt: %+v", r)
			}
			if got := f.m.ConnectedTokens(); len(got) != 0 {
				t.Fatalf("still held by %v", got)
			}
			switch name {
			case "handoff":
				select {
				case err := <-handoff:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("the handoff still waits for the refused input")
				}
			case "ended":
				f.m.mu.Lock()
				f.m.findLocked(s.ID).sess.State = Running // for the fixture's Close
				f.m.mu.Unlock()
			}
		})
	}
}

// A token check that panics (net/http recovers it) doesn't leave its
// input registered, which would refuse every later one.
func TestAPanickingTokenCheckLetsItsInputGo(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.m)
	f.m.SetTokenCheck(func(context.Context, string) error { panic("boom") })
	func() {
		defer func() { _ = recover() }()
		_, _, _ = f.m.AgentInput(context.Background(), s.ID, "tok")
	}()
	f.m.SetTokenCheck(nil)
	_, done, err := f.m.AgentInput(context.Background(), s.ID, "tok")
	if err != nil {
		t.Fatalf("the next input = %v", err)
	}
	done()
}

// A token check that panics during PageLease or ReadLease must still
// release the lease and its turn, so later calls and handoffs aren't
// wedged (PROJ-221).
func TestAPanickingTokenCheckLetsItsPageLeaseGo(t *testing.T) {
	for _, read := range []bool{false, true} {
		name := "PageLease"
		if read {
			name = "ReadLease"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			s := f.start(f.m)
			takeLease := func(ctx context.Context) (*Lease, error) {
				if read {
					return f.m.ReadLease(ctx, s.ID, "tok")
				}
				return f.m.PageLease(ctx, s.ID, "tok")
			}
			f.m.SetTokenCheck(func(context.Context, string) error { panic("boom") })
			func() {
				defer func() { _ = recover() }()
				_, _ = takeLease(context.Background())
			}()
			if got := f.m.ConnectedTokens(); len(got) != 0 {
				t.Fatalf("lease still held after panic: %v", got)
			}
			f.m.SetTokenCheck(nil)
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			ls, err := takeLease(ctx)
			if err != nil {
				t.Fatalf("the next %s after panic = %v", name, err)
			}
			ls.Release()
		})
	}
}
