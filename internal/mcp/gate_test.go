package mcp

import (
	"bytes"
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// gated serves next through a gate, as the token named in X-Token.
func gated(g *largeGate, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.wrap(r.Header.Get("X-Token"), next).ServeHTTP(w, r)
	})
}

// TestLargeRequestsAreServedAFewAtATime: requests over smallBody, or of
// unknown length, are served at most largeAtOnce at a time, while small
// ones and a short chunked one pass by.
func TestLargeRequestsAreServedAFewAtATime(t *testing.T) {
	var inFlight, most atomic.Int32
	var bodies sync.Map
	release := make(chan struct{})
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			m := most.Load()
			if n <= m || most.CompareAndSwap(m, n) {
				break
			}
		}
		b, _ := io.ReadAll(r.Body)
		bodies.Store(r.Header.Get("X-Name"), len(b))
		if r.Header.Get("X-Hold") != "" {
			<-release
		}
	})
	h := gated(newLargeGate(largeAtOnce, time.Minute), next)
	srv := httptest.NewServer(h)
	defer srv.Close()
	var once sync.Once
	letGo := func() { once.Do(func() { close(release) }) }
	defer letGo() // before srv.Close, which waits for the handlers

	big := bytes.Repeat([]byte("x"), smallBody+10)
	send := func(name string, body io.Reader, size int64, hold bool) error {
		req, _ := http.NewRequest("POST", srv.URL, body)
		req.ContentLength = size
		req.Header.Set("X-Name", name)
		req.Header.Set("X-Token", name) // a token each: only the cap of all holds them back
		if hold {
			req.Header.Set("X-Hold", "1")
		}
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}
	var wg sync.WaitGroup
	for i, kind := range []string{"length", "length", "chunked", "length", "chunked"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var body io.Reader = bytes.NewReader(big)
			size := int64(len(big))
			if kind == "chunked" {
				body, size = io.MultiReader(bytes.NewReader(big)), -1 // hides the length: sent chunked
			}
			if err := send(kind+string(rune('0'+i)), body, size, true); err != nil {
				t.Error(err)
			}
		}()
	}
	// Five large requests: two get in and wait; small ones still pass.
	deadline := time.Now().Add(5 * time.Second)
	for inFlight.Load() < largeAtOnce && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	if n := inFlight.Load(); n != largeAtOnce {
		t.Fatalf("%d large requests in at once, want %d", n, largeAtOnce)
	}
	if err := send("small", strings.NewReader("small"), 5, false); err != nil {
		t.Fatal(err)
	}
	if err := send("short chunked", io.MultiReader(strings.NewReader("short")), -1, false); err != nil {
		t.Fatal(err)
	}
	if got, _ := bodies.Load("short chunked"); got != 5 {
		t.Errorf("the short chunked body reached the handler as %v bytes", got)
	}
	letGo()
	wg.Wait()
	if m := most.Load(); m > largeAtOnce+2 {
		t.Errorf("at most %d in flight, want no more than %d large and the 2 small", m, largeAtOnce)
	}
	n := 0
	bodies.Range(func(k, v any) bool {
		if k != "small" && k != "short chunked" {
			n++
			if v != len(big) {
				t.Errorf("%v reached the handler as %v bytes, want %d", k, v, len(big))
			}
		}
		return true
	})
	if n != 5 {
		t.Errorf("%d large requests served, want 5", n)
	}
}

// TestALargeRequestPerToken: a token has one large request in at a time,
// so its slow uploads leave the other places to other tokens.
func TestALargeRequestPerToken(t *testing.T) {
	var mu sync.Mutex
	in := map[string]int{}
	release := make(chan struct{})
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		in[r.Header.Get("X-Token")]++
		mu.Unlock()
		<-release
	})
	srv := httptest.NewServer(gated(newLargeGate(largeAtOnce, time.Minute), next))
	defer srv.Close()
	defer close(release) // before srv.Close, which waits for the handlers
	big := bytes.Repeat([]byte("x"), smallBody+10)
	for _, tok := range []string{"slow", "slow", "other"} {
		go func() {
			req, _ := http.NewRequest("POST", srv.URL, bytes.NewReader(big))
			req.Header.Set("X-Token", tok)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				_ = resp.Body.Close()
			}
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		got := maps.Clone(in)
		mu.Unlock()
		if got["other"] == 1 && got["slow"] >= 1 {
			time.Sleep(200 * time.Millisecond)
			mu.Lock()
			slow := in["slow"]
			mu.Unlock()
			if slow != 1 {
				t.Fatalf("%d large requests of one token in at once, want 1", slow)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("in after 5 s: %v; want the slow token's first and the other token's", got)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestALargeBodyHasAReadDeadline: a large body that trickles in is cut
// off after the gate's read time, letting go of its places.
func TestALargeBodyHasAReadDeadline(t *testing.T) {
	read := make(chan error, 1)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.Copy(io.Discard, r.Body)
		read <- err
	})
	g := newLargeGate(1, 200*time.Millisecond)
	srv := httptest.NewServer(gated(g, next))
	defer srv.Close()
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	go func() {
		req, _ := http.NewRequest("POST", srv.URL, pr)
		req.ContentLength = smallBody + 10
		req.Header.Set("X-Token", "slow")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	_, _ = pw.Write([]byte("a start, then nothing"))
	select {
	case err := <-read:
		if err == nil {
			t.Fatal("the trickling body was read whole")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the trickling body still holds its place after 5 s")
	}
	// Its places are free again.
	for name, sem := range map[string]chan struct{}{"all": g.all, "the token's": g.token("slow")} {
		select {
		case sem <- struct{}{}:
			<-sem
		case <-time.After(time.Second):
			t.Fatalf("the place of %s wasn't let go", name)
		}
	}

	// A body that arrived in time leaves its request be, however long
	// the handler then takes.
	after := make(chan error, 1)
	next2 := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(500 * time.Millisecond)
		after <- r.Context().Err()
	})
	srv2 := httptest.NewServer(gated(g, next2))
	defer srv2.Close()
	req, _ := http.NewRequest("POST", srv2.URL, bytes.NewReader(bytes.Repeat([]byte("x"), smallBody+10)))
	req.Header.Set("X-Token", "quick")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if err := <-after; err != nil {
		t.Fatalf("the request was cancelled after its body arrived: %v", err)
	}
}

// TestACancelWhileWaitingLetsGoOfTheTokensPlace: a large request that
// holds its token's place and waits for one of all, then is cancelled,
// lets go of its token's place, so the token's next one isn't held up.
func TestACancelWhileWaitingLetsGoOfTheTokensPlace(t *testing.T) {
	g := newLargeGate(1, time.Minute)
	g.all <- struct{}{} // all's only place, taken
	served := make(chan struct{}, 1)
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { served <- struct{}{} })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, "POST", "/", bytes.NewReader(bytes.Repeat([]byte("x"), smallBody+10)))
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		g.wrap("t", next).ServeHTTP(httptest.NewRecorder(), req)
	}()
	tok := g.token("t")
	for deadline := time.Now().Add(5 * time.Second); len(tok) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the request didn't take its token's place")
		}
	}
	cancel()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("the cancelled request is still waiting")
	}
	if len(tok) != 0 {
		t.Fatal("the cancelled request kept its token's place")
	}
	select {
	case <-served:
		t.Fatal("the cancelled request was served")
	default:
	}
}
