package sessions

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// loopFixture is a session whose watches' own loops look, with a clock the
// test moves.
type loopFixture struct {
	*fixture
	src     *fakeSources
	s       Session
	l       *live
	advance func(time.Duration)
}

func newLoopFixture(t *testing.T) *loopFixture {
	t.Helper()
	f := &loopFixture{fixture: newFixture(t), src: newFakeSources()}
	var mu sync.Mutex
	now := time.Unix(1_800_000_000, 0)
	f.m.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	f.advance = func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(d)
	}
	f.m.SetWatchSources(f.src)
	f.s = f.start(f.m)
	f.m.mu.Lock()
	f.l = f.m.live["google"]
	f.m.mu.Unlock()
	return f
}

func (f *loopFixture) set(spec WatchSpec) WatchInfo {
	f.t.Helper()
	w, err := f.m.SetWatch(context.Background(), f.s.ID, "tok", "tok", spec)
	if err != nil {
		f.t.Fatal(err)
	}
	return w
}

// loop is the one that looks at src, nil for none.
func (f *loopFixture) loop(src watchSource) *watchLoop {
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	return f.l.watchLoops[src]
}

// parked has the loop of src see that all its watches hibernate, so that
// it waits for nothing but to be woken.
func (f *loopFixture) parked(src watchSource) {
	f.t.Helper()
	f.advance(hibernateAfter)
	lp := f.loop(src)
	if lp == nil {
		f.t.Fatal("no loop")
	}
	for range 2 { // it takes the second once it has seen to the first
		select {
		case lp.wake <- struct{}{}:
		case <-time.After(5 * time.Second):
			f.t.Fatal("the loop isn't there to be woken")
		}
		eventually(f.t, "the loop to wake", func() bool { return len(lp.wake) == 0 })
	}
	time.Sleep(20 * time.Millisecond) // and it waits again
	if f.loop(src) != lp {
		f.t.Fatal("the loop of a hibernating watch ended")
	}
}

// However the last watch of a source goes while it hibernates, the source's
// loop, which then waits for nothing but to be woken, ends.
func TestAHibernatingLoopEndsWithItsLastWatch(t *testing.T) {
	for name, remove := range map[string]func(f *loopFixture, w WatchInfo){
		"cancelled": func(f *loopFixture, w WatchInfo) {
			if _, err := f.m.CancelWatch(f.s.ID, "tok", w.ID); err != nil {
				f.t.Error(err)
			}
		},
		"expired": func(f *loopFixture, _ WatchInfo) { // as its timer has it
			f.advance(10 * time.Minute)
			f.m.expireWatches(f.l)
		},
		"revoked": func(f *loopFixture, _ WatchInfo) { f.m.DisconnectToken("tok") },
		"found revoked by a poll": func(f *loopFixture, _ WatchInfo) {
			f.m.SetTokenCheck(func(context.Context, string) error { return ErrRevoked })
			if _, err := f.m.WatchEvents(context.Background(), f.s.ID, "tok", "tok", 0, 0); !errors.Is(err, ErrRevoked) {
				f.t.Errorf("the poll: %v", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLoopFixture(t)
			w := f.set(WatchSpec{Kind: WatchURL, Life: 10 * time.Minute})
			f.parked(tabsSource)
			remove(f, w)
			eventually(t, "the loop to end", func() bool { return f.loop(tabsSource) == nil })
		})
	}
}

// A loop goes on for the watches it has left.
func TestALoopGoesOnForItsOtherWatches(t *testing.T) {
	f := newLoopFixture(t)
	w := f.set(WatchSpec{Kind: WatchURL})
	f.set(WatchSpec{Kind: WatchTitle})
	f.parked(tabsSource)
	lp := f.loop(tabsSource)
	if _, err := f.m.CancelWatch(f.s.ID, "tok", w.ID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the loop to be woken", func() bool { return len(lp.wake) == 0 })
	before := f.src.count("tabs")
	f.advance(time.Minute)
	if _, err := f.m.WatchEvents(context.Background(), f.s.ID, "tok", "tok", 0, 0); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a look for the other", func() bool { return f.src.count("tabs") > before })
	if f.loop(tabsSource) != lp {
		t.Error("the loop isn't the same")
	}
}

// A watch that fires once ends its loop, though its token began to
// hibernate during the look it fired in.
func TestALoopEndsAsItsLastWatchFiresOnce(t *testing.T) {
	f := newLoopFixture(t)
	f.src.set(func(s *fakeSources) {
		s.page = "still here"
		s.during = func(what string, _ context.Context) {
			if what == "text" {
				f.advance(hibernateAfter)
			}
		}
	})
	f.set(WatchSpec{Kind: WatchText, Text: "still here", Once: true})
	eventually(t, "it to fire", func() bool {
		f.m.mu.Lock()
		defer f.m.mu.Unlock()
		return len(f.l.watches) == 0
	})
	eventually(t, "the loop to end", func() bool { return f.loop(textSource) == nil })
}

// A watch whose token is still being looked up starts and wakes no loop,
// though a poll wakes the token's others meanwhile. Refused, or if the
// lookup panics, it leaves nothing: no watch, queue or loop.
func TestAWatchThatIsNotAdmittedHasNoLoop(t *testing.T) {
	errLookup := errors.New("the database is locked")
	for name, answer := range map[string]func() error{
		"refused":  func() error { return errLookup },
		"revoked":  func() error { return ErrRevoked },
		"a panic":  func() error { panic("boom") },
		"admitted": func() error { return nil },
	} {
		for _, others := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				f := newLoopFixture(t)
				if others {
					f.set(WatchSpec{Kind: WatchURL})
					f.parked(tabsSource)
				}
				looking := false
				f.m.SetTokenCheck(func(context.Context, string) error {
					if looking {
						return nil // the poll's
					}
					looking = true
					if _, err := f.m.WatchEvents(context.Background(), f.s.ID, "tok", "tok", 0, 0); err != nil {
						t.Errorf("the poll: %v", err)
					}
					if f.loop(screenSource) != nil {
						t.Error("it has a loop before it is admitted")
					}
					return answer()
				})
				func() {
					defer func() { _ = recover() }()
					_, err := f.m.SetWatch(context.Background(), f.s.ID, "tok", "tok", WatchSpec{Kind: WatchChanged, KeepAlive: true})
					if name == "a panic" || (err == nil) != (name == "admitted") {
						t.Errorf("SetWatch: %v", err)
					}
				}()
				if name == "admitted" {
					eventually(t, "a look", func() bool { return f.src.count("grid") > 0 })
					return
				}
				eventually(t, "no loop for it", func() bool { return f.loop(screenSource) == nil })
				f.m.mu.Lock()
				watches, queues := len(f.l.watches), len(f.l.queues)
				f.m.mu.Unlock()
				want := 0
				if others && name != "revoked" { // which drops them too
					want = 1
				}
				if watches != want || queues != want {
					t.Errorf("%d watches and %d queues left, want %d of each", watches, queues, want)
				}
				// Nothing is left that would count towards its limits.
				f.m.SetTokenCheck(nil)
				for range MaxTokenWatches - want {
					f.set(WatchSpec{Kind: WatchSession})
				}
			})
		}
	}
}
