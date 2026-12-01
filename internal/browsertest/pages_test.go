package browsertest

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestPageSiteStopLoop(t *testing.T) {
	site := NewPageSite(t, "127.0.0.1")
	get := func(path string) string {
		t.Helper()
		resp, err := http.Get(site.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	if body := get("/loop"); !strings.Contains(body, "location.replace('/loop?n=") {
		t.Fatalf("initial /loop missing redirect script: %q", body)
	}

	done := make(chan error, 1)
	go func() {
		done <- site.stopLoopWait(2 * time.Second)
	}()

	// Wait until StopLoop has flipped the flag and /loop serves the static page.
	deadline := time.Now().Add(2 * time.Second)
	var stoppedBody string
	for {
		stoppedBody = get("/loop?n=1")
		if !strings.Contains(stoppedBody, "location.replace") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("/loop kept redirecting after StopLoop: %q", stoppedBody)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !strings.Contains(stoppedBody, "report('loop-stopped')") {
		t.Fatalf("stopped /loop missing load notification: %q", stoppedBody)
	}

	// StopLoop stays blocked until the stopped page reports load.
	select {
	case err := <-done:
		t.Fatalf("StopLoop returned before loop-stopped event: %v", err)
	default:
	}

	get("/event?e=loop-stopped")
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("StopLoop failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("StopLoop did not return after loop-stopped event")
	}

	// Subsequent calls return immediately.
	site.StopLoop(t)
}
