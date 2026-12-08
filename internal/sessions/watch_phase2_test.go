package sessions

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/profiles"
)

func (f *fakeSources) Sound(ctx context.Context, _ Session, window time.Duration) (float64, error) {
	f.read(ctx, "sound")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.window = window
	return f.peak, f.soundErr
}

func (f *fakeSources) Choosers(ctx context.Context, _ Session) ([]string, error) {
	f.read(ctx, "choosers")
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.choosers), f.chooserErr
}

func (f *fakeSources) Downloads(ctx context.Context, _ Session) ([]DownloadFile, error) {
	f.read(ctx, "downloads")
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.downloads), f.downloadErr
}

func (f *fakeSources) Elements(ctx context.Context, _ Session, targets []string) (ElementsSeen, error) {
	f.read(ctx, "elements")
	f.mu.Lock()
	defer f.mu.Unlock()
	out := ElementsSeen{Complete: f.elemComplete}
	for _, t := range targets {
		out.Found = append(out.Found, f.visible[t])
	}
	return out, f.elemErr
}

func (f *fakeSources) Snapshot(ctx context.Context, _ Session, gen uint64) (string, error) {
	f.read(ctx, "snapshot")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snapGen = gen
	return f.snap, f.snapErr
}

func (f *fakeSources) CheckElement(mode profiles.Mode, target string) error {
	if mode == profiles.ModeVisual && strings.HasPrefix(target, "role=generic") {
		return errors.New("role=generic: not in Visual mode")
	}
	return nil
}

func TestPhase2WatchSpecs(t *testing.T) {
	for _, c := range []struct {
		name string
		spec WatchSpec
		ok   bool
		mode profiles.Mode
	}{
		{"sound", WatchSpec{Kind: WatchSound}, true, ""},
		{"sound with for", WatchSpec{Kind: WatchSound, For: seconds(3)}, false, ""},
		{"silent", WatchSpec{Kind: WatchSilent, For: seconds(30), Screenshot: true}, true, ""},
		{"silent without for", WatchSpec{Kind: WatchSilent}, false, ""},
		{"a chooser", WatchSpec{Kind: WatchChooser, Once: true}, true, ""},
		{"a chooser with text", WatchSpec{Kind: WatchChooser, Text: "x"}, false, ""},
		{"a download", WatchSpec{Kind: WatchDownload, Interval: seconds(1)}, true, ""},
		{"an element", WatchSpec{Kind: WatchElement, Target: `role=button[name="Save"]`}, true, ""},
		{"an element going, in Visual mode", WatchSpec{Kind: WatchElement, Target: "role=dialog", Gone: true}, true, profiles.ModeVisual},
		{"an element without a target", WatchSpec{Kind: WatchElement}, false, ""},
		{"a target on text", WatchSpec{Kind: WatchText, Text: "x", Target: "role=button"}, false, ""},
		{"a long target", WatchSpec{Kind: WatchElement, Target: strings.Repeat("x", MaxWatchTarget+1)}, false, ""},
		{"a blank target", WatchSpec{Kind: WatchElement, Target: "  "}, false, ""},
		{"an element every 4 s", WatchSpec{Kind: WatchElement, Target: "role=link", Interval: seconds(4)}, false, ""},
		{"gone on a chooser", WatchSpec{Kind: WatchChooser, Gone: true}, false, ""},
		{"a snapshot", WatchSpec{Kind: WatchURL, Snapshot: true, Webhook: true}, true, ""},
		{"a session snapshot", WatchSpec{Kind: WatchSession, Snapshot: true}, false, ""},
		{"a fast timer with a snapshot", WatchSpec{Kind: WatchTimer, Every: seconds(2), Snapshot: true}, false, ""},
		{"a session doorbell", WatchSpec{Kind: WatchSession, Webhook: true}, true, ""},
	} {
		if c.mode == "" {
			c.mode = profiles.ModeAPI
		}
		got, err := c.spec.normalize(c.mode, 1280, 800)
		var we *WatchError
		if (err == nil) != c.ok || (err != nil && !errors.As(err, &we)) {
			t.Errorf("%s: %v", c.name, err)
		}
		if err == nil && c.spec.Kind == WatchElement && got.Interval != seconds(10) {
			t.Errorf("%s: interval %v, want 10 s", c.name, got.Interval)
		}
	}
	// The sources check a target, against the session's mode.
	f := newWatchFixture(t)
	_, err := f.m.SetWatch(context.Background(), f.s.ID, "tok", "agent", WatchSpec{Kind: WatchElement, Target: "role=generic"})
	var we *WatchError
	if !errors.As(err, &we) || !strings.Contains(err.Error(), "Visual mode") {
		t.Fatalf("role=generic in Visual mode: %v", err)
	}
	if ws := f.m.Watches(f.s.ID, "tok"); len(ws) != 0 {
		t.Fatalf("a refused watch was left: %+v", ws)
	}
}

func TestSoundWatchFiresAsSoundStarts(t *testing.T) {
	f := newWatchFixture(t)
	f.src.peak = -20 // already playing
	f.set("tok", WatchSpec{Kind: WatchSound})
	f.look(soundSource, 0)
	f.wantFired("sound already playing at the first look", 0)
	if f.src.window != seconds(2) {
		t.Errorf("listened for %v, want the interval", f.src.window)
	}
	f.look(soundSource, seconds(2))
	f.wantFired("sound still playing", 0)
	f.src.set(func(s *fakeSources) { s.peak = SoundThresholdDB }) // silence, just
	f.look(soundSource, seconds(2))
	f.wantFired("silence", 0)
	f.src.set(func(s *fakeSources) { s.peak = -30 })
	f.look(soundSource, seconds(2))
	f.wantFired("sound starts", 1)
	if e := f.poll("tok", 0).Events[0]; e.What != "the browser started playing sound" || e.Initial {
		t.Errorf("%+v", e)
	}
	// A look that failed says nothing.
	f.src.set(func(s *fakeSources) { s.peak, s.soundErr = -90, errors.New("timed out") })
	f.look(soundSource, seconds(20))
	f.src.set(func(s *fakeSources) { s.peak, s.soundErr = -30, nil })
	f.look(soundSource, seconds(2))
	f.wantFired("a failed look isn't silence", 1)
}

// Sound playing as the watches resume after a person had the browser is
// a new baseline, not a start: nothing a person did is told.
func TestSoundWatchesBeginAfreshAfterAnInterruption(t *testing.T) {
	for name, interrupt := range (&watchFixture{fixture: &fixture{}}).interruptions() {
		t.Run(name, func(t *testing.T) {
			f := newWatchFixture(t)
			f.set("tok", WatchSpec{Kind: WatchSound})
			f.set("tok", WatchSpec{Kind: WatchSilent, For: seconds(4)})
			f.look(soundSource, 0)
			f.look(soundSource, seconds(2))
			f.src.set(func(s *fakeSources) { s.peak = -10 })
			f.interruptions()[name]()
			_ = interrupt
			f.look(soundSource, seconds(2))
			f.look(soundSource, seconds(2))
			for _, w := range f.m.Watches(f.s.ID, "tok") {
				if w.Fired != 0 {
					t.Errorf("%s fired across the interruption", w.Kind)
				}
			}
		})
	}
}

func TestSilentWatchFiresAfterForOfSilence(t *testing.T) {
	f := newWatchFixture(t)
	f.src.peak = -10
	f.set("tok", WatchSpec{Kind: WatchSilent, For: seconds(6)})
	f.look(soundSource, 0)
	// Sound was heard until the first look: silence begins there.
	f.src.set(func(s *fakeSources) { s.peak = -80 })
	f.look(soundSource, seconds(2))
	f.look(soundSource, seconds(2))
	f.wantFired("4 s of silence", 0)
	f.look(soundSource, seconds(2))
	f.wantFired("6 s of silence", 1)
	f.look(soundSource, seconds(10))
	f.look(soundSource, seconds(10))
	f.wantFired("silence goes on", 1)
	f.src.set(func(s *fakeSources) { s.peak = -10 })
	f.look(soundSource, seconds(2))
	f.src.set(func(s *fakeSources) { s.peak = -80 })
	f.look(soundSource, seconds(2))
	f.look(soundSource, seconds(2))
	f.wantFired("4 s of silence after sound", 1)
	f.look(soundSource, seconds(2))
	f.wantFired("silence again, after sound", 2)
	// Too long without a look (a failed one) starts the time again.
	f.src.set(func(s *fakeSources) { s.peak = -10 })
	f.look(soundSource, seconds(2))
	f.src.set(func(s *fakeSources) { s.peak = -80 })
	f.look(soundSource, seconds(2))
	f.look(soundSource, seconds(7))
	f.wantFired("a gap without looks", 2)
	if e := f.poll("tok", 0).Events[0]; e.What != "the browser has played no sound for 6 s" {
		t.Errorf("%+v", e)
	}
}

func TestChooserWatchIsAState(t *testing.T) {
	f := newWatchFixture(t)
	f.src.choosers = []string{"c3"}
	f.set("tok", WatchSpec{Kind: WatchChooser, Cooldown: cool(0)})
	f.look(chooserSource, 0)
	f.wantFired("open as it was set", 1)
	out := f.poll("tok", 0)
	if e := out.Events[0]; !e.Initial || e.What != "a file chooser is open (c3): choose_files answers or cancels it" {
		t.Errorf("%+v", e)
	}
	f.look(chooserSource, seconds(2))
	f.wantFired("still open", 1)
	f.src.set(func(s *fakeSources) { s.choosers = []string{"c3", "c4"} })
	f.look(chooserSource, seconds(2))
	f.wantFired("another opens", 2)
	f.src.set(func(s *fakeSources) { s.choosers = nil })
	f.look(chooserSource, seconds(2))
	f.src.set(func(s *fakeSources) { s.choosers = []string{"c4"} })
	f.look(chooserSource, seconds(2))
	f.wantFired("closed, then open again", 3)
	f.src.set(func(s *fakeSources) { s.chooserErr = errors.New("no portal") })
	f.look(chooserSource, seconds(2))
	f.wantFired("a failed look", 3)
}

func TestDownloadWatchNamesWhatFinished(t *testing.T) {
	f := newWatchFixture(t)
	at := time.Unix(1700000000, 0)
	f.src.downloads = []DownloadFile{{Name: "old.pdf", Size: 10, Modified: at}}
	f.set("tok", WatchSpec{Kind: WatchDownload})
	f.look(downloadSource, 0)
	f.wantFired("the baseline", 0)
	if err := f.m.RegisterSecret(f.s.ID, "hunter22"); err != nil {
		t.Fatal(err)
	}
	f.src.set(func(s *fakeSources) {
		s.downloads = append(s.downloads, DownloadFile{Name: "report hunter22.csv", Size: 5, Modified: at})
	})
	f.look(downloadSource, seconds(2))
	f.wantFired("a download", 1)
	e := f.poll("tok", 0).Events[0]
	if !slices.Equal(e.Files, []string{"report <hidden>.csv"}) || e.What != "a download finished: list_files has it" {
		t.Fatalf("%+v", e)
	}
	f.wantBytes()
	// During the cooldown nothing is lost: told at its end.
	f.src.set(func(s *fakeSources) {
		s.downloads = append(s.downloads, DownloadFile{Name: "b.zip", Size: 1, Modified: at}, DownloadFile{Name: "a.zip", Size: 1, Modified: at})
	})
	f.look(downloadSource, seconds(2))
	f.wantFired("in the cooldown", 1)
	f.look(downloadSource, seconds(10))
	f.wantFired("at its end", 2)
	if e := f.poll("tok", 0).Events[1]; !slices.Equal(e.Files, []string{"a.zip", "b.zip"}) {
		t.Fatalf("%+v", e)
	}
	// The same name written again is another download; one deleted is
	// forgotten.
	f.src.set(func(s *fakeSources) {
		s.downloads = []DownloadFile{{Name: "a.zip", Size: 2, Modified: at.Add(time.Second)}}
	})
	f.look(downloadSource, seconds(12))
	f.wantFired("written again", 3)
	f.look(downloadSource, seconds(12))
	f.wantFired("nothing new", 3)
	// Many at once: five names, then how many more.
	f.src.set(func(s *fakeSources) {
		for _, n := range []string{"1", "2", "3", "4", "5", "6", "7"} {
			s.downloads = append(s.downloads, DownloadFile{Name: n, Size: 1, Modified: at})
		}
	})
	f.look(downloadSource, seconds(12))
	evs := f.poll("tok", 0).Events
	if e := evs[len(evs)-1]; len(e.Files) != maxEventFiles+1 || e.Files[maxEventFiles] != "and 2 more" {
		t.Fatalf("%+v", e)
	}
}

func TestElementWatchAppears(t *testing.T) {
	f := newWatchFixture(t)
	const target = `role=button[name="Save"]`
	f.src.visible[target] = true
	f.set("tok", WatchSpec{Kind: WatchElement, Target: target, Cooldown: cool(0)})
	f.look(elementSource, 0)
	f.wantFired("visible as it was set", 1)
	if e := f.poll("tok", 0).Events[0]; !e.Initial || e.What != `element "role=button[name=\"Save\"]" is visible on the page` {
		t.Errorf("%+v", e)
	}
	// A read cut short that doesn't find it says nothing: no re-arming.
	f.src.set(func(s *fakeSources) { s.visible[target], s.elemComplete = false, false })
	f.look(elementSource, seconds(10))
	f.src.set(func(s *fakeSources) { s.visible[target] = true })
	f.look(elementSource, seconds(10))
	f.wantFired("found again after a cut read", 1)
	// A whole read without it re-arms; a cut read that finds it fires.
	f.src.set(func(s *fakeSources) { s.visible[target], s.elemComplete = false, true })
	f.look(elementSource, seconds(10))
	f.src.set(func(s *fakeSources) { s.visible[target], s.elemComplete = true, false })
	f.look(elementSource, seconds(10))
	f.wantFired("found by a cut read after a whole one without it", 2)
	// A busy source skips the look.
	f.src.set(func(s *fakeSources) { s.elemErr = ErrSourceBusy })
	f.look(elementSource, seconds(10))
	f.wantFired("busy", 2)
}

func TestElementWatchGoesOnlyOnWholeReads(t *testing.T) {
	f := newWatchFixture(t)
	const target = "role=dialog"
	f.src.visible[target] = true
	f.set("tok", WatchSpec{Kind: WatchElement, Target: target, Gone: true, Cooldown: cool(0)})
	f.look(elementSource, 0)
	f.wantFired("visible", 0)
	f.src.set(func(s *fakeSources) { s.visible[target], s.elemComplete = false, false })
	f.look(elementSource, seconds(10))
	f.wantFired("not found by a cut read", 0)
	f.src.set(func(s *fakeSources) { s.elemComplete = true })
	f.look(elementSource, seconds(10))
	f.wantFired("gone, by a whole read", 1)
	if e := f.poll("tok", 0).Events[0]; e.What != `element "role=dialog" isn't visible on the page` {
		t.Errorf("%+v", e)
	}
	// A cut read that finds it doesn't re-arm it either.
	f.src.set(func(s *fakeSources) { s.visible[target], s.elemComplete = true, false })
	f.look(elementSource, seconds(10))
	f.src.set(func(s *fakeSources) { s.visible[target], s.elemComplete = false, true })
	f.look(elementSource, seconds(10))
	f.wantFired("re-armed by a cut read", 1)
	f.src.set(func(s *fakeSources) { s.visible[target] = true })
	f.look(elementSource, seconds(10))
	f.src.set(func(s *fakeSources) { s.visible[target] = false })
	f.look(elementSource, seconds(10))
	f.wantFired("seen by a whole read, then gone", 2)
}

func TestElementReadsBackOff(t *testing.T) {
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchElement, Target: "role=link"})
	f.set("tok", WatchSpec{Kind: WatchElement, Target: "role=button"})
	f.look(elementSource, 0)
	if n := f.src.count("elements"); n != 1 {
		t.Fatalf("%d reads for two targets, want one", n)
	}
	l := f.live()
	wait, _ := f.m.nextLook(l, elementSource, lookDone{at: f.m.now(), took: 3 * time.Second})
	if wait != 30*time.Second {
		t.Errorf("after a 3 s read, the next waits %v, want 30 s", wait)
	}
	wait, _ = f.m.nextLook(l, elementSource, lookDone{at: f.m.now(), took: 20 * time.Second})
	if wait != time.Minute {
		t.Errorf("after a 20 s read, the next waits %v, want 60 s", wait)
	}
}

func TestSnapshotComesWithItsEvent(t *testing.T) {
	f := newWatchFixture(t)
	f.src.page = "x"
	if err := f.m.RegisterSecret(f.s.ID, "hunter22"); err != nil {
		t.Fatal(err)
	}
	f.src.snap = "vab1n1 textbox \"name\" = hunter22 @10,20"
	f.set("tok", WatchSpec{Kind: WatchText, Text: "x", Snapshot: true, Screenshot: true})
	f.src.set(func(s *fakeSources) {
		s.during = func(what string, _ context.Context) {
			if what == "snapshot" || what == "shot" {
				if out := f.poll("tok", 0); len(out.Events) != 0 {
					t.Errorf("read before its snapshot and screenshot: %+v", out)
				}
			}
		}
	})
	f.look(textSource, 0)
	e := f.poll("tok", 0).Events[0]
	if e.Snapshot != "vab1n1 textbox \"name\" = <hidden> @10,20" || !e.HasScreenshot || e.SnapshotMissing != "" || e.SnapshotSkippedBusy {
		t.Fatalf("%+v", e)
	}
	f.m.mu.Lock()
	gen := f.m.live["google"].generation
	f.m.mu.Unlock()
	if f.src.snapGen != gen {
		t.Errorf("refs made for generation %d, the session's is %d", f.src.snapGen, gen)
	}
	f.wantBytes()
}

func TestSnapshotsAreSkippedWhenBusyOrTooSoon(t *testing.T) {
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchTimer, Every: seconds(5), Snapshot: true})
	f.src.snapErr = ErrSourceBusy
	f.look(timerSource, seconds(5))
	if e := f.poll("tok", 0).Events[0]; !e.SnapshotSkippedBusy || e.Snapshot != "" {
		t.Fatalf("busy: %+v", e)
	}
	f.src.set(func(s *fakeSources) { s.snapErr = nil })
	f.look(timerSource, seconds(5))
	// A read that took long: the next waits ten times as long.
	f.src.set(func(s *fakeSources) {
		s.during = func(what string, _ context.Context) {
			if what == "snapshot" {
				f.advance(seconds(1))
			}
		}
	})
	f.look(timerSource, seconds(5))
	f.src.set(func(s *fakeSources) { s.during = nil })
	f.look(timerSource, seconds(5))
	evs := f.poll("tok", 0).Events
	if len(evs) != 4 || evs[1].Snapshot == "" || evs[2].Snapshot == "" || !evs[3].SnapshotSkippedBusy {
		t.Fatalf("%+v", evs)
	}
	f.look(timerSource, seconds(5))
	if evs := f.poll("tok", 0).Events; evs[len(evs)-1].Snapshot == "" {
		t.Fatalf("10 s after a 1 s read: %+v", evs[len(evs)-1])
	}
}

// A person who has the browser between the event and its snapshot leaves
// the event without it: the refs would be from before them.
func TestSnapshotDroppedAcrossAPerson(t *testing.T) {
	f := newWatchFixture(t)
	f.set("tok", WatchSpec{Kind: WatchTimer, Every: seconds(5), Snapshot: true})
	f.src.set(func(s *fakeSources) {
		s.during = func(what string, _ context.Context) {
			if what == "snapshot" {
				go func() {
					_ = f.m.TakeControl(f.s.ID, "person")
				}()
				eventually(t, "control taken", func() bool {
					f.m.mu.Lock()
					defer f.m.mu.Unlock()
					return f.m.live["google"].watchEpoch > 0
				})
			}
		}
	})
	f.look(timerSource, seconds(5))
	e := f.poll("tok", 0).Events[0]
	if e.Snapshot != "" || e.SnapshotMissing != noSnapCancelled {
		t.Fatalf("%+v", e)
	}
}

// What a snapshot held goes with the session, before its secrets do.
func TestSnapshotsEndWithTheSession(t *testing.T) {
	f := newWatchFixture(t)
	f.src.snap = "secret: hunter22"
	if err := f.m.RegisterSecret(f.s.ID, "hunter22"); err != nil {
		t.Fatal(err)
	}
	f.set("tok", WatchSpec{Kind: WatchTimer, Every: seconds(5), Snapshot: true})
	f.look(timerSource, seconds(5))
	f.stop(f.s.ID)
	out := f.poll("tok", 0)
	for _, e := range out.Events {
		if e.Snapshot != "" || strings.Contains(e.What, "hunter22") {
			t.Fatalf("after the end: %+v", e)
		}
	}
}

// fakeDoorbell is the admin's webhook.
type fakeDoorbell struct {
	mu    sync.Mutex
	on    bool
	rings []string
}

func (d *fakeDoorbell) WatchFiredOn() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.on
}

func (d *fakeDoorbell) WatchFired(profile, watchID string, cursor uint64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.on {
		return false
	}
	d.rings = append(d.rings, profile+" "+watchID)
	return true
}

func (d *fakeDoorbell) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.rings)
}

func TestTheDoorbellRingsOnceWhileUnread(t *testing.T) {
	f := newWatchFixture(t)
	bell := &fakeDoorbell{}
	f.m.SetWatchDoorbell(bell)
	w := f.set("tok", WatchSpec{Kind: WatchTimer, Every: seconds(1), Webhook: true})
	if !w.Webhook || w.WebhookActive {
		t.Fatalf("with the switch off: %+v", w)
	}
	f.look(timerSource, seconds(1))
	if bell.count() != 0 {
		t.Fatal("rang with the switch off")
	}
	bell.on = true
	if ws := f.m.Watches(f.s.ID, "tok"); !ws[0].WebhookActive {
		t.Fatalf("with the switch on: %+v", ws[0])
	}
	f.set("tok", WatchSpec{Kind: WatchTimer, Every: seconds(1)}) // no webhook
	f.look(timerSource, seconds(1))
	f.look(timerSource, seconds(1))
	if bell.count() != 1 || bell.rings[0] != "google "+w.ID {
		t.Fatalf("rings %v, want one for the watch set with webhook, while unread", bell.rings)
	}
	out := f.poll("tok", 0)
	f.look(timerSource, seconds(1))
	if bell.count() != 1 {
		t.Fatal("rang again before the token read past the event that rang")
	}
	f.poll("tok", out.Cursor)
	f.look(timerSource, seconds(1))
	if bell.count() != 2 {
		t.Fatalf("rings %v: once read, the next event rings", bell.rings)
	}
}

// An event that waits for its snapshot or screenshot can't be read yet:
// the doorbell rings once it can, not before.
func TestTheDoorbellWaitsForTheSnapshotAndScreenshot(t *testing.T) {
	for _, spec := range []WatchSpec{
		{Kind: WatchTimer, Every: seconds(5), Webhook: true, Snapshot: true},
		{Kind: WatchTimer, Every: seconds(5), Webhook: true, Screenshot: true},
		{Kind: WatchTimer, Every: seconds(5), Webhook: true, Snapshot: true, Screenshot: true, Once: true},
	} {
		f := newWatchFixture(t)
		bell := &fakeDoorbell{on: true}
		f.m.SetWatchDoorbell(bell)
		w := f.set("tok", spec)
		f.src.set(func(s *fakeSources) {
			s.during = func(what string, _ context.Context) {
				if what != "snapshot" && what != "shot" {
					return
				}
				if bell.count() != 0 {
					t.Errorf("%+v: rang while the %s was taken", spec, what)
				}
				if out := f.poll("tok", 0); len(out.Events) != 0 {
					t.Errorf("%+v: read before its %s", spec, what)
				}
			}
		})
		f.look(timerSource, seconds(5))
		if bell.count() != 1 || bell.rings[0] != "google "+w.ID {
			t.Fatalf("%+v: rings %v, want one once the event can be read", spec, bell.rings)
		}
		if out := f.poll("tok", 0); len(out.Events) != 1 {
			t.Fatalf("%+v: %+v", spec, out)
		}
	}
}

// A download that finished while a person, a handoff, a hold or a pause
// had the browser is a new baseline, not an event: nothing a person did
// is told. One after the looks resume is.
func TestDownloadWatchBeginsAfreshAfterAnInterruption(t *testing.T) {
	at := time.Unix(1700000000, 0)
	for _, name := range []string{"Take control", "a handoff", "a hold", "a pause"} {
		t.Run(name, func(t *testing.T) {
			f := newWatchFixture(t)
			f.src.downloads = []DownloadFile{{Name: "old.pdf", Size: 10, Modified: at}}
			f.set("tok", WatchSpec{Kind: WatchDownload, Cooldown: cool(0)})
			f.look(downloadSource, 0)
			f.src.set(func(s *fakeSources) {
				s.downloads = append(s.downloads, DownloadFile{Name: "theirs.pdf", Size: 5, Modified: at})
			})
			f.interruptions()[name]()
			f.look(downloadSource, seconds(2))
			f.look(downloadSource, seconds(2))
			f.wantFired("a download from the interruption", 0)
			f.src.set(func(s *fakeSources) {
				s.downloads = append(s.downloads, DownloadFile{Name: "new.csv", Size: 1, Modified: at})
			})
			f.look(downloadSource, seconds(2))
			f.wantFired("a download after it", 1)
			if e := f.poll("tok", 0).Events[0]; !slices.Equal(e.Files, []string{"new.csv"}) {
				t.Fatalf("%+v", e)
			}
		})
	}
}

// While a hold or a pause lasts, the new triggers' looks are refused
// before they read anything: no sound, chooser, download or element is
// read, and nothing fires.
func TestHoldsAndPausesBlockPhase2Looks(t *testing.T) {
	for _, c := range []struct {
		src  watchSource
		read string
		spec WatchSpec
	}{
		{soundSource, "sound", WatchSpec{Kind: WatchSound}},
		{chooserSource, "choosers", WatchSpec{Kind: WatchChooser}},
		{downloadSource, "downloads", WatchSpec{Kind: WatchDownload}},
		{elementSource, "elements", WatchSpec{Kind: WatchElement, Target: "role=dialog"}},
	} {
		for _, block := range []string{"a hold", "a pause"} {
			t.Run(c.read+"/"+block, func(t *testing.T) {
				f := newWatchFixture(t)
				f.src.peak, f.src.choosers, f.src.visible["role=dialog"] = -10, []string{"c1"}, true
				f.set("tok", c.spec)
				var end func()
				var err error
				if block == "a hold" {
					end, err = f.m.HoldSession(f.s.ID)
				} else {
					end, err = f.m.PauseRecording(f.s.ID)
				}
				if err != nil {
					t.Fatal(err)
				}
				if got := f.look(c.src, seconds(10)); !got.refused {
					t.Errorf("a look during %s", block)
				}
				if n := f.src.count(c.read); n != 0 {
					t.Errorf("%d reads during %s", n, block)
				}
				f.wantFired("during "+block, 0)
				end()
				f.look(c.src, seconds(10))
				if n := f.src.count(c.read); n != 1 {
					t.Errorf("%d reads after %s, want one", n, block)
				}
			})
		}
	}
}
