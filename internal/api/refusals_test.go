package api

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// refusalHints are the words the profile page uses for a browser's
// refused connections, and an address only its refusals hold: none may
// reach an agent.
var refusalHints = []string{"Local network access", "local network access", "Let pages reach the local network", "Edit →", "Edit settings →", "restart the browser to apply", "proxy's network", "always blocked", "applies at the next start", "192.168.77.77"}

// noRefusalHints fails if raw holds any of refusalHints, or a field about
// the local network other than the profile's local_network.
func noRefusalHints(t *testing.T, where string, raw []byte) {
	t.Helper()
	for _, h := range refusalHints {
		if strings.Contains(string(raw), h) {
			t.Errorf("%s holds %q: %s", where, h, raw)
		}
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("%s: %v: %s", where, err, raw)
	}
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, x := range v {
				if l := strings.ToLower(k); (strings.Contains(l, "local") || strings.Contains(l, "refus")) && k != "local_network" {
					t.Errorf("%s has a %q field: %s", where, k, raw)
				}
				walk(x)
			}
		case []any:
			for _, x := range v {
				walk(x)
			}
		}
	}
	walk(v)
}

// TestAgentsGetNoRefusals: what a running browser refused, and what
// would allow it, is the admin's: no agent reply holds it, the
// container's fenced last line included, and the agent API never asks
// the browser for it.
func TestAgentsGetNoRefusals(t *testing.T) {
	f := newFixture(t)
	var asked atomic.Int32
	next := f.rt.Control
	f.rt.Control = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/proxy/refusals" {
			asked.Add(1)
			_, _ = io.WriteString(w, `{"local_network":false,"upstream":false,"entries":[{"first_seen":"2026-12-01T10:00:00Z","last_seen":"2026-12-01T10:00:00Z","count":4,"ip":"192.168.77.77","name":"printer.lan","ports":[80]}],"local_evicted":0,"always":{"count":2,"last":"127.0.0.1"}}`)
			return
		}
		next.ServeHTTP(w, r)
	})
	// The container's last log line is a refusal, as the forwarder writes it.
	f.rt.LastLog = `{"level":"INFO","msg":"refused a connection","class":"local","to":"10.1.2.3","name":"printer.lan"}`

	get := func(path string) {
		t.Helper()
		var raw json.RawMessage
		if code := f.call(f.all, http.MethodGet, path, "", &raw); code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, code, raw)
		}
		noRefusalHints(t, "GET "+path, raw)
	}
	s := f.start(f.all, "google", "api")
	get("/api/profiles")
	get("/api/sessions")
	get("/api/sessions/" + s.ID)
	var raw json.RawMessage
	f.call(f.all, http.MethodPost, "/api/sessions", `{"profile": "google"}`, &raw)
	noRefusalHints(t, "POST /api/sessions (attach)", raw)

	raw = nil
	if code := f.call(f.all, http.MethodDelete, "/api/sessions/"+s.ID, "", &raw); code != http.StatusOK {
		t.Fatalf("stop: %d %s", code, raw)
	}
	noRefusalHints(t, "DELETE /api/sessions/{id}", raw)
	var stopped sessionJSON
	f.call(f.all, http.MethodGet, "/api/sessions/"+s.ID, "", &stopped)
	if !strings.HasPrefix(stopped.LastLog, "<untrusted-content-") || !strings.Contains(stopped.LastLog, "refused a connection") {
		t.Fatalf("last_log %q: want the refusal line, fenced", stopped.LastLog)
	}
	get("/api/sessions/" + s.ID)
	if n := asked.Load(); n != 0 {
		t.Errorf("the agent API asked the browser for its refusals %d times", n)
	}
}
