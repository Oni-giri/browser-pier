package sessions

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeBlocker stands in for the forwarder's controls on the control socket.
type fakeBlocker struct {
	mu     sync.Mutex
	off    int
	exempt []string
	full   bool // answer exemptions as past the cap
}

func (b *fakeBlocker) mux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("POST /proxy/blocking/off", func(w http.ResponseWriter, _ *http.Request) {
		b.mu.Lock()
		b.off++
		b.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /proxy/exempt", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Host string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.full {
			http.Error(w, "the session exempts no more hosts from the ad and tracker list", http.StatusConflict)
			return
		}
		b.exempt = append(b.exempt, in.Host)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /proxy/stats", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"blocked": 7, "refused": 1}`))
	})
	return mux
}

func TestBlockListHandover(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	list := []byte("# browserpier domain set 1\nads.example.com\n")
	var have []byte
	f.m.SetBlocklist(func() []byte { return have })
	fb := &fakeBlocker{}
	f.rt.Control = fb.mux()
	path := filepath.Join(f.dir, "profiles", "google", "run", blockFile)
	env := func(s Session) string {
		c, _ := f.rt.Container(s.ContainerID)
		return strings.Join(c.Spec.Env, "\n")
	}
	stop := func(s Session) {
		t.Helper()
		if _, err := f.m.Stop(ctx, s.ID); err != nil {
			t.Fatal(err)
		}
	}

	// No list downloaded yet: the browser starts without one, and the
	// session says it blocks nothing, and why (PROJ-119 review).
	s := f.start(f.m)
	if s.BlockAds || !s.AdListMissing || !strings.Contains(env(s), "BROWSERPIER_BLOCK_ADS=false") {
		t.Fatalf("without a list: block_ads %v, list missing %v, env %s", s.BlockAds, s.AdListMissing, env(s))
	}
	if f.stored(s.ID).BlockAds {
		t.Fatal("stored as blocking without a list")
	}
	// An agent attaching with AllowAds: off by its choice now.
	if s2, _, err := f.m.StartWith(ctx, "google", StartOptions{AllowAds: true}); err != nil || s2.BlockAds || s2.AdListMissing || fb.off != 0 {
		t.Fatalf("attach with AllowAds without a list: %+v, %v, off called %d times", s2, err, fb.off)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("a list file without a list")
	}
	stop(s)

	// With one: the file waits in the control folder, read-only, and stays.
	have = list
	s = f.start(f.m)
	if !s.BlockAds || s.AdListMissing || !strings.Contains(env(s), "BROWSERPIER_BLOCK_ADS=true") {
		t.Fatalf("block_ads %v, env %s", s.BlockAds, env(s))
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o444 {
		t.Fatalf("list file: %v, %v", st, err)
	}
	if b, _ := os.ReadFile(path); string(b) != string(list) {
		t.Fatalf("list file holds %q", b)
	}
	if n, ok := f.m.Blocked(ctx, "google"); !ok || n != 7 {
		t.Errorf("Blocked = %d, %v", n, ok)
	}
	if err := f.m.ExemptHost(ctx, s.ID, "ads.example.com"); err != nil {
		t.Fatal(err)
	}
	// An address's host, in its ASCII form; one with no host is passed over.
	if err := f.m.ExemptURL(ctx, s.ID, "https://Bücher.example:8443/x?q=1"); err != nil {
		t.Fatal(err)
	}
	if err := f.m.ExemptURL(ctx, s.ID, "about:blank"); err != nil || !slices.Equal(fb.exempt, []string{"ads.example.com", "xn--bcher-kva.example"}) {
		t.Fatalf("exempt: %v, %v", fb.exempt, err)
	}
	fb.exempt = fb.exempt[:1]

	// An agent turns it off for the running session: the browser is told,
	// the session says so, the profile doesn't change.
	s2, attached, err := f.m.StartWith(ctx, "google", StartOptions{AllowAds: true})
	if err != nil || !attached || s2.ID != s.ID || s2.BlockAds {
		t.Fatalf("attach with AllowAds: %+v, %v, %v", s2, attached, err)
	}
	if fb.off != 1 || f.stored(s.ID).BlockAds {
		t.Fatalf("off called %d times; stored %+v", fb.off, f.stored(s.ID))
	}
	if p, _ := f.m.Profiles().Get(ctx, "google"); !p.BlockAds {
		t.Fatal("turning it off for a session changed the profile")
	}
	// It can't be turned back on, and an exemption is no longer needed.
	if s3, _, _ := f.m.Start(ctx, "google", ""); s3.BlockAds {
		t.Fatal("blocking came back on")
	}
	if err := f.m.ExemptHost(ctx, s.ID, "other.example.com"); err != nil || !slices.Equal(fb.exempt, []string{"ads.example.com"}) {
		t.Fatalf("exempt: %v, %v", fb.exempt, err)
	}
	stop(s)

	// A new session started with AllowAds: no file, nothing blocked.
	s, _, err = f.m.StartWith(ctx, "google", StartOptions{AllowAds: true})
	if err != nil || s.BlockAds || !strings.Contains(env(s), "BROWSERPIER_BLOCK_ADS=false") {
		t.Fatalf("new session with AllowAds: %+v, %v, env %s", s, err, env(s))
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("the last list was left for a session that doesn't block")
	}
	stop(s)

	// A profile with blocking off never gets one.
	p, _ := f.m.Profiles().Get(ctx, "google")
	p.BlockAds = false
	if _, err := f.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	s = f.start(f.m)
	if s.BlockAds || !strings.Contains(env(s), "BROWSERPIER_BLOCK_ADS=false") {
		t.Fatalf("profile off: %+v, env %s", s, env(s))
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("a list for a profile that doesn't block")
	}
}

// ExemptHost never asks the browser to exempt a public suffix, which
// would let every site under it through, and logs a warning, once, when
// the browser's exemptions are full.
func TestExemptHostRefusesPublicSuffixesAndWarnsWhenFull(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	f.m.SetBlocklist(func() []byte { return []byte("# browserpier domain set 1\nads.example.com\n") })
	fb := &fakeBlocker{}
	f.rt.Control = fb.mux()
	var logs bytes.Buffer
	f.m.log = slog.New(slog.NewTextHandler(&logs, nil))
	s := f.start(f.m)
	for _, host := range []string{"co.uk", "github.io", "localhost", "1.2.3.4"} {
		if err := f.m.ExemptHost(ctx, s.ID, host); err == nil {
			t.Errorf("%s exempted", host)
		}
	}
	if err := f.m.ExemptHost(ctx, s.ID, "Ads.Example.COM."); err != nil {
		t.Fatal(err)
	}
	fb.mu.Lock()
	got := slices.Clone(fb.exempt)
	fb.full = true
	fb.mu.Unlock()
	if !slices.Equal(got, []string{"ads.example.com"}) {
		t.Fatalf("the browser was asked to exempt %q", got)
	}
	for range 3 {
		if err := f.m.ExemptHost(ctx, s.ID, "more.example.com"); err == nil {
			t.Error("an exemption past the cap succeeded")
		}
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 || !strings.Contains(logs.String(), "exempts no more hosts") {
		t.Errorf("%d warnings, want 1:\n%s", n, logs.String())
	}
}

// TestBlockingWarningsNeverLogContainerText (#270): control socket
// warnings in blocking.go log only the failure category/numeric status,
// never text from the container's HTTP response body.
func TestBlockingWarningsNeverLogContainerText(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	f.m.SetBlocklist(func() []byte { return []byte("# browserpier domain set 1\nads.example.com\n") })
	const marker = "CONTAINER-INJECTED-MARKER-270"
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("POST /proxy/exempt", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "refused: "+marker, http.StatusConflict)
	})
	mux.HandleFunc("POST /proxy/blocking/off", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom: "+marker, http.StatusInternalServerError)
	})
	f.rt.Control = mux
	var logs bytes.Buffer
	f.m.log = slog.New(slog.NewTextHandler(&logs, nil))
	s := f.start(f.m)

	err := f.m.ExemptHost(ctx, s.ID, "ads.example.com")
	if err == nil {
		t.Fatal("expected 409 error from ExemptHost")
	}
	if strings.Contains(err.Error(), marker) {
		t.Fatalf("container body marker leaked into returned error: %q", err.Error())
	}
	if _, _, err := f.m.StartWith(ctx, "google", StartOptions{AllowAds: true}); err != nil {
		t.Fatalf("StartWith AllowAds: %v", err)
	}
	out := logs.String()
	if strings.Contains(out, marker) {
		t.Fatalf("container body marker leaked into orchestrator log:\n%s", out)
	}
	if !strings.Contains(out, "status 409") || !strings.Contains(out, "status 500") {
		t.Fatalf("expected numeric statuses in warnings:\n%s", out)
	}
}

// TestAllowAdsAttachRetriesOnConcurrentStopAndPinsToSession verifies that
// allowAds pins its /proxy/blocking/off call to the original live session via
// sockOpLocked (so Stop cancels it and end waits for it before releasing the
// profile), and that StartWith applies the final live-state check after both
// AllowAds branches so an attach never returns Stopping or Stopped.
func TestAllowAdsAttachRetriesOnConcurrentStopAndPinsToSession(t *testing.T) {
	t.Run("blocking-off call pinned to session and retries after Stop", func(t *testing.T) {
		f := newFixture(t)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		f.m.SetBlocklist(func() []byte { return []byte("# browserpier domain set 1\nads.example.com\n") })

		offEntered := make(chan struct{})
		releaseOff := make(chan struct{})
		offCtxDone := make(chan struct{})
		var offOnce sync.Once
		var offMu sync.Mutex
		offCalls := 0
		mux := http.NewServeMux()
		mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
		mux.HandleFunc("POST /proxy/blocking/off", func(w http.ResponseWriter, r *http.Request) {
			offMu.Lock()
			offCalls++
			offMu.Unlock()
			offOnce.Do(func() { close(offEntered) })
			select {
			case <-r.Context().Done():
				close(offCtxDone)
				return
			case <-releaseOff:
			}
			w.WriteHeader(http.StatusNoContent)
		})
		f.rt.Control = mux

		s1 := f.start(f.m)
		if !s1.BlockAds {
			t.Fatalf("initial session should block ads: %+v", s1)
		}

		type res struct {
			s        Session
			attached bool
			err      error
		}
		startCh := make(chan res, 1)
		go func() {
			s, attached, err := f.m.StartWith(ctx, "google", StartOptions{AllowAds: true})
			startCh <- res{s, attached, err}
		}()

		select {
		case <-offEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("allowAds never called /proxy/blocking/off")
		}

		stopDone := make(chan error, 1)
		go func() {
			_, err := f.m.Stop(ctx, s1.ID)
			stopDone <- err
		}()

		// Stop/end must cancel l.opCtx, aborting the pinned blocking-off call
		// before a replacement session can bind the profile's socket.
		select {
		case <-offCtxDone:
		case <-time.After(5 * time.Second):
			close(releaseOff)
			t.Fatal("allowAds control call was not cancelled when its session ended")
		}
		close(releaseOff)
		if err := <-stopDone; err != nil {
			t.Fatalf("Stop: %v", err)
		}
		got := <-startCh
		if got.err != nil || got.attached || got.s.ID == s1.ID || got.s.State != Running || got.s.BlockAds {
			t.Fatalf("StartWith(AllowAds) racing Stop = (%+v, attached=%v, err=%v), want fresh Running session without BlockAds", got.s, got.attached, got.err)
		}
		offMu.Lock()
		calls := offCalls
		offMu.Unlock()
		if calls != 1 {
			t.Fatalf("/proxy/blocking/off called %d times, want 1 (only on the old session)", calls)
		}
	})

	t.Run("allowAds skips socket call once original session is stopping or ended", func(t *testing.T) {
		f := newFixture(t)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		f.m.SetBlocklist(func() []byte { return []byte("# browserpier domain set 1\nads.example.com\n") })

		fb := &fakeBlocker{}
		f.rt.Control = fb.mux()
		s1 := f.start(f.m)
		f.m.mu.Lock()
		l1 := f.m.live["google"]
		f.m.mu.Unlock()
		if _, err := f.m.Stop(ctx, s1.ID); err != nil {
			t.Fatal(err)
		}
		// Start a brand-new blocking session s2 on the same profile. Calling
		// allowAds with the ended l1 must NOT touch s2's control socket!
		s2 := f.start(f.m)
		got := f.m.allowAds(ctx, l1)
		if got.State != Stopped || got.ID != s1.ID {
			t.Fatalf("allowAds(ended l1) = %+v, want Stopped %s", got, s1.ID)
		}
		fb.mu.Lock()
		off := fb.off
		fb.mu.Unlock()
		if off != 0 {
			t.Fatalf("allowAds(ended l1) reached new session's control socket (off=%d)", off)
		}
		if cur, ok := f.m.Live("google"); !ok || cur.ID != s2.ID || !cur.BlockAds {
			t.Fatalf("new session s2 was affected: %+v, ok=%v", cur, ok)
		}
	})

	t.Run("AdListMissing attach does not return Stopping", func(t *testing.T) {
		f := newFixture(t)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		f.m.SetBlocklist(func() []byte { return nil })

		s1 := f.start(f.m)
		if !s1.AdListMissing {
			t.Fatalf("expected AdListMissing on initial session: %+v", s1)
		}
		// Simulate a concurrent Stop that transitions s1 to Stopping and finishes.
		f.m.mu.Lock()
		l := f.m.live["google"]
		f.m.mu.Unlock()
		// Exercise updateLive on a Stopping session: must leave Stopping intact.
		stopEntered := make(chan struct{})
		releaseStop := make(chan struct{})
		f.rt.BeforeStop = func(string) {
			close(stopEntered)
			<-releaseStop
		}
		stopDone := make(chan error, 1)
		go func() {
			_, err := f.m.Stop(ctx, s1.ID)
			stopDone <- err
		}()
		<-stopEntered

		_ = f.m.updateLive(l, func(s *Session) { s.AdListMissing = false })
		if snap := f.m.snapshot(l); snap.State != Stopping || !snap.AdListMissing {
			close(releaseStop)
			t.Fatalf("updateLive modified Stopping session: %+v", snap)
		}

		type res struct {
			s        Session
			attached bool
			err      error
		}
		startCh := make(chan res, 1)
		go func() {
			s, attached, err := f.m.StartWith(ctx, "google", StartOptions{AllowAds: true})
			startCh <- res{s, attached, err}
		}()
		time.Sleep(30 * time.Millisecond)
		close(releaseStop)

		if err := <-stopDone; err != nil {
			t.Fatalf("Stop: %v", err)
		}
		got := <-startCh
		if got.err != nil || got.attached || got.s.ID == s1.ID || got.s.State != Running || got.s.AdListMissing {
			t.Fatalf("StartWith(AllowAds) on AdListMissing racing Stop = (%+v, attached=%v, err=%v), want fresh Running session", got.s, got.attached, got.err)
		}
	})
}
