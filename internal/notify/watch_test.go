package notify

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWatchFiredIsOffByDefault(t *testing.T) {
	f := newNotifier(t, Options{})
	if f.n.WatchFiredOn() {
		t.Fatal("watch.fired is on before the admin chose")
	}
	if _, err := f.n.Save(context.Background(), Change{URL: "https://hooks.example.com/x", On: defaultOn}); err != nil {
		t.Fatal(err)
	}
	if f.n.WatchFiredOn() || f.n.View().On[WatchFired] {
		t.Fatal("watch.fired is on by default")
	}
	if f.n.WatchFired("google", "w_abc", 3) {
		t.Fatal("watch.fired queued while off")
	}
	var nilN *Notifier
	if nilN.WatchFiredOn() || nilN.WatchFired("google", "w_abc", 3) {
		t.Fatal("no notifier, yet watch.fired is on")
	}
}

func TestWatchFiredOnSaysNothingOfTheURL(t *testing.T) {
	f := newNotifier(t, Options{})
	// On with no webhook set: an agent that asks learns only the switch.
	if _, err := f.n.Save(context.Background(), Change{On: map[Kind]bool{WatchFired: true}}); err != nil {
		t.Fatal(err)
	}
	if !f.n.WatchFiredOn() {
		t.Fatal("the switch is on, yet WatchFiredOn says off")
	}
	if f.n.WatchFired("google", "w_abc", 3) {
		t.Fatal("queued with no webhook set")
	}
}

func TestWatchFiredBody(t *testing.T) {
	var got []string
	f := newNotifier(t, Options{PublicURL: "https://pier.example.com/", OnQueue: func(_ Kind, b []byte) { got = append(got, string(b)) }})
	f.set("https://hooks.example.com/x", WatchFired)
	f.n.newID = func() string { return "0f0f" }
	f.n.now = func() time.Time { return time.Date(2026, 12, 8, 9, 30, 0, 0, time.UTC) }
	if !f.n.WatchFired("google", "w_abc123", 1765186200001) {
		t.Fatal("not queued")
	}
	want := `{"id":"0f0f","event":"watch.fired","time":"2026-12-08T09:30:00Z","profile":"google","watch_id":"w_abc123","cursor":1765186200001,"text":"BrowserPier · google: an agent's watch fired (watch w_abc123, event 1765186200001). Open BrowserPier to see it.","content":"BrowserPier · google: an agent's watch fired (watch w_abc123, event 1765186200001). Open BrowserPier to see it."}`
	if len(got) != 1 || got[0] != want {
		t.Fatalf("body:\n got %v\nwant %s", got, want)
	}
	// Only BrowserPier's own ids: anything else isn't sent.
	for _, id := range []string{"", "w_", "w_ABC", "w_a b", "w_a\nb", "https://x"} {
		if f.n.WatchFired("google", id, 1) {
			t.Errorf("watch id %q queued", id)
		}
	}
	// A profile name that isn't one is left out of the sentence.
	got = nil
	f.n.WatchFired("<b>", "w_abc", 1)
	if len(got) != 1 || strings.Contains(got[0], "<b>") {
		t.Errorf("an odd profile name reached the body: %v", got)
	}
}

func TestWatchFiredFloodCap(t *testing.T) {
	f := newNotifier(t, Options{})
	f.set("https://hooks.example.com/x", WatchFired, HandoffRequested)
	var now atomic.Int64
	now.Store(1700000000)
	f.n.now = func() time.Time { return time.Unix(now.Load(), 0) }
	for i := range FloodLimit {
		if !f.n.WatchFired("google", "w_abc", uint64(i+1)) {
			t.Fatalf("doorbell %d not queued", i+1)
		}
		now.Add(60)
	}
	if f.n.WatchFired("google", "w_abc", 99) {
		t.Error("the 7th watch.fired in 15 minutes is queued")
	}
	if !f.n.WatchFired("bank", "w_abc", 1) {
		t.Error("another profile's doorbell is dropped")
	}
	if !f.n.HandoffRequested(testHandoff, "", nil) {
		t.Error("the doorbells' cap holds back handoffs")
	}
	now.Add(int64(FloodWindow / time.Second))
	if !f.n.WatchFired("google", "w_abc", 100) {
		t.Error("still dropped 15 minutes later")
	}
}

func TestWatchFiredNeverCrowdsOutHandoffs(t *testing.T) {
	f := newNotifier(t, Options{})
	f.set("https://hooks.example.com/x", WatchFired, HandoffExpired)
	// No workers run: the queue fills.
	for i := range QueueSize/2 - 1 {
		if !f.n.HandoffExpired(testHandoff) {
			t.Fatalf("handoff %d not queued", i+1)
		}
	}
	if !f.n.WatchFired("google", "w_abc", 1) {
		t.Fatal("a doorbell below half full isn't queued")
	}
	if f.n.WatchFired("bank", "w_abc", 2) {
		t.Fatal("a doorbell at half full is queued")
	}
	if !strings.Contains(f.logs.String(), "half full") {
		t.Errorf("the drop isn't logged:\n%s", f.logs.String())
	}
	for i := range QueueSize / 2 {
		if !f.n.HandoffExpired(testHandoff) {
			t.Fatalf("handoff %d after the doorbells not queued: they took its room", i+1)
		}
	}
}
