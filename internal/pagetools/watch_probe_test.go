package pagetools

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// probe is a watch's probe on the fixture's session.
func (f *fixture) probe() *sessions.Probe {
	f.t.Helper()
	p, err := f.m.ProbeLease(context.Background(), f.sess.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(p.Release)
	return p
}

// checkWatchSent checks a watch's read sent only what its allow-list has.
func checkWatchSent(t *testing.T, fb *fakeBrowser) {
	t.Helper()
	allowed := WatchAllowedMethods()
	for _, m := range fb.Received() {
		if !slices.Contains(allowed, m.Method) || strings.HasSuffix(m.Method, ".enable") {
			t.Errorf("a watch's read sent %s", m.Method)
		}
	}
	for _, m := range []string{"Input.dispatchMouseEvent", "Page.navigate", "DOM.setFileInputFiles", "Target.activateTarget"} {
		if slices.Contains(allowed, m) {
			t.Errorf("a watch's read may send %s", m)
		}
	}
}

func TestWatchElements(t *testing.T) {
	f := newFixture(t)
	p := newTargetPage(f.fb)
	f.fb.addTab("https://example.com/", p.doc, true)
	targets := []string{`role=button[name="save"]`, `role=button[name="Delete"] >> nth=1`, `role=button[name="Delete"] >> nth=2`,
		`role=button[name="Publish"]`, `text=Save all changes`, `role=textbox[name="Email"]`}
	got, err := f.tools.WatchElements(f.probe().Ctx, f.sess, targets)
	if err != nil {
		t.Fatal(err)
	}
	if want := []bool{true, true, false, false, true, true}; !slices.Equal(got.Found, want) || !got.Complete {
		t.Fatalf("found %v (complete %v), want %v", got.Found, got.Complete, want)
	}
	f.closedAfter()
	checkWatchSent(t, f.fb)
	// A hidden copy isn't a visible match: hide the visible one.
	f.fb.mu.Lock()
	p.save.display = "none"
	f.fb.mu.Unlock()
	if got, err = f.tools.WatchElements(f.probe().Ctx, f.sess, targets[:1]); err != nil || got.Found[0] {
		t.Fatalf("with only hidden copies: %+v, %v", got, err)
	}
}

func TestWatchReadsLeaveTheToolsAlone(t *testing.T) {
	f := newFixture(t)
	p := newTargetPage(f.fb)
	f.fb.addTab("https://example.com/", p.doc, true)
	probe := f.probe()
	if _, err := f.tools.WatchElements(probe.Ctx, f.sess, []string{"role=button"}); err != nil {
		t.Fatal(err)
	}
	out, err := f.tools.WatchSnapshot(probe.Ctx, f.sess, probe.Generation)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `button "Save"`) || !strings.Contains(out, "https://example.com/") {
		t.Fatalf("snapshot:\n%s", out)
	}
	f.tools.mu.Lock()
	bases, st := len(f.tools.bases), f.tools.pages[f.sess.ID]
	f.tools.mu.Unlock()
	if bases != 0 {
		t.Errorf("%d diff baselines kept by a watch's reads", bases)
	}
	if st == nil || st.listed || st.tabsSaid != 0 || len(st.tabs) != 0 {
		t.Errorf("a watch's reads listed the tabs, spending their notices: %+v", st)
	}
	for _, a := range f.m.Activity(f.sess.ID) {
		if strings.Contains(a.What, "Read the page") {
			t.Errorf("logged %q", a.What)
		}
	}
	probe.Release()
	// The snapshot's refs work in the agent's next call, as a snapshot's.
	ref := regexp.MustCompile(`([a-z][a-z0-9]e[0-9]+) button "Save"`).FindStringSubmatch(out)
	if ref == nil {
		t.Fatalf("no ref for Save:\n%s", out)
	}
	if _, err := f.act(Step{Action: "click", Ref: ref[1]}); err != nil {
		t.Fatal(err)
	}
	if got := p.clicked(); len(got) != 1 || got[0] != "save" {
		t.Errorf("clicks %v", got)
	}
}

func TestWatchReadsNeverWaitForAReadSlot(t *testing.T) {
	f := newFixture(t)
	f.fb.addTab("https://example.com/", newTargetPage(f.fb).doc, true)
	// An agent's call holds one slot: the watch skips, leaving the other.
	f.tools.reads <- struct{}{}
	probe := f.probe()
	if _, err := f.tools.WatchElements(probe.Ctx, f.sess, []string{"role=button"}); !errors.Is(err, sessions.ErrSourceBusy) {
		t.Fatalf("with a slot held: %v", err)
	}
	if _, err := f.tools.WatchSnapshot(probe.Ctx, f.sess, probe.Generation); !errors.Is(err, sessions.ErrSourceBusy) {
		t.Fatalf("a snapshot with a slot held: %v", err)
	}
	<-f.tools.reads
	// One watch read at a time holds a slot.
	release, ok := f.tools.watchSlot()
	if !ok {
		t.Fatal("no slot with none taken")
	}
	if _, ok := f.tools.watchSlot(); ok {
		t.Fatal("a second watch read may take a slot")
	}
	release()
	if _, err := f.tools.WatchElements(probe.Ctx, f.sess, []string{"role=button"}); err != nil {
		t.Fatal(err)
	}
	if len(f.tools.reads) != 0 || len(watchReads) != 0 {
		t.Fatal("a slot is still held after the read")
	}
}

func TestCheckWatchTarget(t *testing.T) {
	for target, ok := range map[string]bool{
		`role=button[name="Save"]`: true, `text=Save`: true, `role=link >> nth=-1`: true,
		`role=`: false, `button`: false, `role=nonsense`: false,
	} {
		if err := CheckWatchTarget(target); (err == nil) != ok {
			t.Errorf("%q: %v", target, err)
		}
	}
	if _, err := newFixture(t).tools.WatchElements(context.Background(), sessions.Session{Mode: "visual"}, []string{"role=button"}); err == nil {
		t.Error("a Visual-mode session read over CDP")
	}
}
