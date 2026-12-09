package sessions

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// TestRefusals: the browser's refusals are read on demand, within
// refusalsWait, without the manager's lock, and never reach the
// activity log.
func TestRefusals(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	// What the browser answers, switched as the test goes on.
	var answer atomic.Value
	answer.Store(func(w http.ResponseWriter) {
		_, _ = w.Write([]byte(`{"local_network":false,"upstream":true,"entries":[{"first_seen":"2026-12-01T10:00:00Z","last_seen":"2026-12-01T10:00:05Z","count":3,"ip":"192.168.1.20","name":"printer.lan","ports":[443,80]}],"local_evicted":2,"always":{"count":4,"last":"127.0.0.1"}}`))
	})
	mux := (&fakeBlocker{}).mux()
	var asked atomic.Int32
	mux.HandleFunc("GET /proxy/refusals", func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		answer.Load().(func(http.ResponseWriter))(w)
	})
	f.rt.Control = mux

	if _, ok := f.m.Refusals(ctx, "google"); ok {
		t.Fatal("refusals read with no browser running")
	}
	s := f.start(f.m)
	f.m.Note(s.ID, "research-bot", "Clicked at 1, 2")
	before, _ := f.m.RecentActivity(s.ID, 50)

	r, ok := f.m.Refusals(ctx, "google")
	if !ok || r.LocalNetwork || !r.Upstream || r.LocalEvicted != 2 || r.Always.Count != 4 || r.Always.Last != "127.0.0.1" || len(r.Local) != 1 {
		t.Fatalf("Refusals = %+v, %t", r, ok)
	}
	if e := r.Local[0]; e.IP != "192.168.1.20" || e.Name != "printer.lan" || e.Count != 3 || len(e.Ports) != 2 || !e.LastSeen.Equal(time.Date(2026, 12, 1, 10, 0, 5, 0, time.UTC)) {
		t.Errorf("entry %+v", e)
	}
	if after, _ := f.m.RecentActivity(s.ID, 50); len(after) != len(before) {
		t.Errorf("reading refusals wrote to the activity log: %v", after)
	}

	// The manager's lock held elsewhere doesn't hold it up.
	f.m.mu.Lock()
	done := make(chan bool)
	go func() {
		_, ok := f.m.Refusals(ctx, "google")
		done <- ok
	}()
	select {
	case ok := <-done:
		if !ok {
			t.Error("not read while the manager's lock was held")
		}
	case <-time.After(5 * time.Second):
		t.Error("Refusals waited for the manager's lock")
	}
	f.m.mu.Unlock()

	// An older image (404) or a browser too slow: none, in about refusalsWait.
	answer.Store(func(w http.ResponseWriter) { http.NotFound(w, nil) })
	if _, ok := f.m.Refusals(ctx, "google"); ok {
		t.Error("read from a browser that answered 404")
	}
	answer.Store(func(w http.ResponseWriter) {
		time.Sleep(3 * time.Second)
		_, _ = w.Write([]byte(`{}`))
	})
	start := time.Now()
	if _, ok := f.m.Refusals(ctx, "google"); ok || time.Since(start) > 2*time.Second {
		t.Errorf("a slow browser: ok %t after %v", ok, time.Since(start))
	}
	answer.Store(func(w http.ResponseWriter) { _, _ = w.Write([]byte(`not json`)) })
	if _, ok := f.m.Refusals(ctx, "google"); ok {
		t.Error("read a garbled answer")
	}
	if asked.Load() != 5 {
		t.Errorf("asked %d times, want 5", asked.Load())
	}
}
