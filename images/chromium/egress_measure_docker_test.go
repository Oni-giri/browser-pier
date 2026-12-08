//go:build docker && measure

package chromium

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestMeasureBackgroundRequests records every host Chromium asks for on
// its own, with the request that asked. It's a measurement, not a check,
// so it only runs with the measure tag:
//
//	go test -tags 'docker measure' -run TestMeasureBackgroundRequests -v ./images/chromium/
//
// It wraps BROWSERPIER_TEST_IMAGE in an image whose Chromium writes a net
// log (--log-net-log), which names each request's URL, and runs it in
// newSuggestRig's isolated proxy, which refuses, and records, every host
// but the test's own: so nothing reaches the internet, and a request
// refused at its first connection shows only its first attempt, never
// what an answer would have led to. Three phases: a new profile left idle
// (after the rig's first addresses have opened), two addresses and a
// word typed into the address bar, and an https address whose certificate
// fails. For each it logs the hosts refused and the requests the net log
// saw start, with the time since the first. BROWSERPIER_MEASURE_IDLE sets
// how long it idles (150s by default), and BROWSERPIER_TEST_ARTIFACTS a
// directory to keep the net log in.
func TestMeasureBackgroundRequests(t *testing.T) {
	idle := 150 * time.Second
	if s := os.Getenv("BROWSERPIER_MEASURE_IDLE"); s != "" {
		d, err := time.ParseDuration(s)
		if err != nil {
			t.Fatal(err)
		}
		idle = d
	}
	image := netLogImage(t, testImage(t))
	r := newSuggestRig(t, image, true)

	// Each phase lists what the proxy refused from its start to the next.
	type phase struct {
		name     string
		from, to time.Time
		refused  []string
	}
	var phases []phase
	n, from := 0, time.Time{}
	mark := func(name string) {
		refused, now := r.up.Refused(), time.Now()
		phases = append(phases, phase{name, from, now, refused[n:]})
		n, from = len(refused), now
	}
	mark("start, the rig's first addresses included")

	time.Sleep(idle)
	mark("idle")

	for _, text := range []string{"pierword", "http://site.test/typed/one", "site.test/typed/two"} {
		r.open(t, text, "human")
	}
	time.Sleep(20 * time.Second)
	mark("typing")

	// site.test:443 is the rig's TLS server, whose certificate fails.
	r.open(t, "https://site.test/cert", "instant")
	time.Sleep(30 * time.Second)
	mark("certificate error")

	// Chromium closes the net log as it stops.
	if code := r.b.stop(); code != "0" {
		t.Fatalf("the browser exited with %s, so its net log may be cut short\n%s", code, r.b.logs())
	}
	dir := os.Getenv("BROWSERPIER_TEST_ARTIFACTS")
	if dir == "" {
		dir = t.TempDir()
	} else if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // a directory for the test's artifacts
		t.Fatal(err)
	}
	file := filepath.Join(dir, "netlog.json")
	docker(t, "cp", r.b.name+":"+netLogPath, file)
	reqs := readNetLog(t, file)
	if len(reqs) == 0 {
		t.Fatal("the net log has no request")
	}
	start := reqs[0].at
	for _, p := range phases {
		counts := map[string]int{}
		var order []string
		for _, tg := range p.refused {
			if counts[tg] == 0 {
				order = append(order, tg)
			}
			counts[tg]++
		}
		var hosts []string
		for _, tg := range order {
			hosts = append(hosts, fmt.Sprintf("%s ×%d", tg, counts[tg]))
		}
		t.Logf("== %s: refused %s", p.name, strings.Join(hosts, ", "))
		for _, q := range reqs {
			if q.at.Before(p.from) || !q.at.Before(p.to) {
				continue
			}
			t.Logf("  %7.1fs %-4s %s", q.at.Sub(start).Seconds(), q.method, q.url)
		}
	}
}

// netLogPath is where netLogImage's Chromium writes its net log.
const netLogPath = "/tmp/netlog.json"

// netLogImage builds image with a Chromium that writes a net log to
// netLogPath, and removes it when the test ends. The entrypoint starts
// /usr/lib/chromium/chromium as it always does; here that's a script that
// starts the real binary with the switch first.
func netLogImage(t *testing.T, image string) string {
	t.Helper()
	dir := t.TempDir()
	wrapper := "#!/bin/sh\nexec /usr/lib/chromium/chromium.real --log-net-log=" + netLogPath + " \"$@\"\n"
	dockerfile := "FROM " + image + "\nUSER root\n" +
		"RUN mv /usr/lib/chromium/chromium /usr/lib/chromium/chromium.real\n" +
		"COPY --chmod=755 chromium /usr/lib/chromium/chromium\nUSER pier\n"
	for name, body := range map[string]string{"chromium": wrapper, "Dockerfile": dockerfile} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil { //nolint:gosec // a build context
			t.Fatal(err)
		}
	}
	name := fmt.Sprintf("localhost/bp-test-netlog:%d", time.Now().UnixNano())
	docker(t, "build", "-q", "-t", name, dir)
	t.Cleanup(func() { _ = exec.Command("docker", "rmi", "-f", name).Run() })
	return name
}

// netRequest is one request a net log saw start.
type netRequest struct {
	at     time.Time
	method string
	url    string // without its query, which is only keys and hashes here
}

// readNetLog lists the URL requests in a net log, in order.
func readNetLog(t *testing.T, file string) []netRequest {
	t.Helper()
	b, err := os.ReadFile(file) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	var log struct {
		Constants struct {
			LogEventTypes  map[string]int `json:"logEventTypes"`
			TimeTickOffset json.Number    `json:"timeTickOffset"`
		} `json:"constants"`
		Events []struct {
			Type   int    `json:"type"`
			Time   string `json:"time"`
			Phase  int    `json:"phase"`
			Params struct {
				Method string `json:"method"`
				URL    string `json:"url"`
			} `json:"params"`
		} `json:"events"`
	}
	if err := json.Unmarshal(b, &log); err != nil {
		t.Fatalf("the net log: %v", err)
	}
	offset, err := log.Constants.TimeTickOffset.Int64()
	if err != nil {
		t.Fatalf("the net log's timeTickOffset: %v", err)
	}
	startJob, ok := log.Constants.LogEventTypes["URL_REQUEST_START_JOB"]
	if !ok {
		t.Fatal("the net log has no URL_REQUEST_START_JOB event type")
	}
	var out []netRequest
	for _, e := range log.Events {
		if e.Type != startJob || e.Phase != 1 { // 1: the event's beginning
			continue
		}
		ms, err := strconv.ParseInt(e.Time, 10, 64)
		if err != nil {
			t.Fatalf("a net log event's time %q: %v", e.Time, err)
		}
		u := e.Params.URL
		if p, err := url.Parse(u); err == nil {
			p.RawQuery = ""
			u = p.String()
		}
		out = append(out, netRequest{time.UnixMilli(ms + offset), e.Params.Method, u})
	}
	return out
}
