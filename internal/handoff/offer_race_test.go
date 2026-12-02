package handoff

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/profiles"
)

// TestConcurrentHandoffOffersSerializeCleanly verifies that reloading a
// handoff page (such as opening /h/{token} and immediately navigating to
// /h/{token}?ice=relay) while the earlier /offer is still inside relay.Connect
// never fails with 409 "Someone else has control.".
func TestConcurrentHandoffOffersSerializeCleanly(t *testing.T) {
	f := newFixture(t, profiles.PolicyLink, auth.WebOptions{})
	_, token := f.open("")
	phone := browser()
	if p := f.do(phone, http.MethodGet, "/h/"+token, nil, nil); p.code != http.StatusSeeOther {
		t.Fatalf("unlock link: %d %s", p.code, p.body)
	}

	const n = 4
	offers := make([]string, n)
	for i := range offers {
		offers[i] = pionOffer(t)
	}
	results := make([]reply, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			req, _ := http.NewRequest(http.MethodPost, f.srv.URL+"/h/"+token+"/offer", strings.NewReader(offers[idx]))
			req.Header.Set("Content-Type", "application/json")
			resp, err := phone.Do(req)
			if err != nil {
				results[idx] = reply{body: err.Error()}
				return
			}
			defer func() { _ = resp.Body.Close() }()
			b, _ := io.ReadAll(resp.Body)
			results[idx] = reply{code: resp.StatusCode, body: string(b)}
		}(i)
	}
	close(start)
	wg.Wait()

	for i, r := range results {
		if r.code != http.StatusOK || !strings.Contains(r.body, `"control":true`) {
			t.Errorf("concurrent offer %d: %d %s, want 200 with control:true", i, r.code, r.body)
		}
	}
}

// TestCancelledHandoffOfferReleasesBeforeReplacement verifies that when a
// page reload aborts an in-flight /offer after it took control (e.g. invalid
// SDP or cancelled request while releasing), a replacement /offer waits for
// the aborted offer's hand-back rather than failing with 409.
func TestCancelledHandoffOfferReleasesBeforeReplacement(t *testing.T) {
	f := newFixture(t, profiles.PolicyLink, auth.WebOptions{})
	_, token := f.open("")
	phone := browser()
	if p := f.do(phone, http.MethodGet, "/h/"+token, nil, nil); p.code != http.StatusSeeOther {
		t.Fatalf("unlock link: %d %s", p.code, p.body)
	}

	// Pause the aborted offer's ReleaseTurn lift briefly so its hand-back is
	// guaranteed to still be in flight when the replacement offer arrives.
	liftStarted, releaseLift := make(chan struct{}), make(chan struct{})
	var liftOnce sync.Once
	hold := func() {
		liftOnce.Do(func() {
			close(liftStarted)
			<-releaseLift
		})
	}
	f.onLift.Store(&hold)

	// Offer 1 takes control, then fails relay.Connect because its SDP is
	// invalid, and its request context is cancelled while ReleaseTurn runs.
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		req, _ := http.NewRequestWithContext(ctx1, http.MethodPost, f.srv.URL+"/h/"+token+"/offer", strings.NewReader(`{"sdp":"not-an-sdp"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := phone.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
	}()

	select {
	case <-liftStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("aborted offer never started releasing control")
	}
	cancel1()
	select {
	case <-done1:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled offer handler did not return promptly")
	}

	// Offer 2 arrives while Offer 1's background ReleaseTurn is still blocked
	// on releaseLift; once releaseLift closes, Offer 2 must succeed cleanly.
	offer2 := pionOffer(t)
	res2 := make(chan reply, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, f.srv.URL+"/h/"+token+"/offer", strings.NewReader(offer2))
		req.Header.Set("Content-Type", "application/json")
		resp, err := phone.Do(req)
		if err != nil {
			res2 <- reply{body: err.Error()}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		res2 <- reply{code: resp.StatusCode, body: string(b)}
	}()

	// Give Offer 2 a moment to queue behind Offer 1's release, then unblock.
	time.Sleep(50 * time.Millisecond)
	close(releaseLift)

	select {
	case r := <-res2:
		if r.code != http.StatusOK || !strings.Contains(r.body, `"control":true`) {
			t.Fatalf("replacement offer: %d %s, want 200 with control:true", r.code, r.body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("replacement offer timed out")
	}
}
