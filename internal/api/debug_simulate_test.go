package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSimulateRoutesContract(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.all, "github", "api")
	path := "/api/sessions/" + s.ID + "/simulate"
	routes := routeRecorder{}
	f.api.Register(routes)
	for method, body := range map[string]string{http.MethodPost: `{"offline":true}`, http.MethodGet: ""} {
		if _, ok := routes[method+" /api/sessions/{id}/simulate"].(agentRoute); !ok {
			t.Errorf("%s must be a scrubbed agent route", method)
		}
		for token, want := range map[string]int{"": http.StatusUnauthorized, f.scoped: http.StatusNotFound, f.all: http.StatusForbidden} {
			if code := f.call(token, method, path, body, nil); code != want {
				t.Errorf("%s /simulate: got %d, want %d", method, code, want)
			}
		}
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+f.all)
		req.Header.Set("Idempotency-Key", "simulate-key")
		rec := httptest.NewRecorder()
		f.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s with Idempotency-Key = %d, want 400", method, rec.Code)
		}
	}
	for _, body := range []string{
		`{}`, `{"reset":true,"offline":false}`, `{"viewport":{"width":320}}`,
		`{"viewport":{"width":199,"height":700}}`, `{"viewport":{"width":3841,"height":700}}`,
		`{"viewport":{"width":375,"height":199}}`, `{"viewport":{"width":375,"height":2161}}`,
		`{"viewport":{"width":375,"height":700,"mobile":true}}`, `{"offline":true,"user_agent":"other"}`,
		`{"viewport":{"width":375,"height":700},"reset_viewport":true}`, `{"reset_network":true,"latency_ms":0}`,
		`{"latency_ms":-1}`, `{"latency_ms":30001}`, `{"download_kbps":-1}`, `{"download_kbps":1000001}`,
		`{"upload_kbps":-1}`, `{"upload_kbps":1000001}`, `{"upload_kbps":1.5}`,
	} {
		if code := f.call(f.all, http.MethodPost, path, body, nil); code != http.StatusBadRequest {
			t.Errorf("POST %s = %d, want 400", body, code)
		}
	}
	if code := f.call(f.all, http.MethodGet, path+"?offline=true", "", nil); code != http.StatusBadRequest {
		t.Errorf("GET with parameters = %d, want 400", code)
	}
}

func TestSimulateRouteActiveRecordingOnly(t *testing.T) {
	f := newFixture(t)
	f.installDebugBrowser()
	p, err := f.profiles.Get(t.Context(), "google")
	if err != nil {
		t.Fatal(err)
	}
	p.DevTools = true
	if _, err := f.profiles.Update(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	s := f.start(f.all, "google", "api")
	prefix := "/api/sessions/" + s.ID
	const marker = "317729"
	if err := f.m.RegisterSecret(s.ID, marker); err != nil {
		t.Fatal(err)
	}
	check := func(token, method, route, body string, want int, fields ...string) {
		t.Helper()
		var result map[string]string
		code := f.call(token, method, prefix+route, body, &result)
		if code != want {
			t.Fatalf("%s %s = %d, want %d", method, route, code, want)
		}
		out := result["text"]
		if strings.Contains(out, marker) || (code == http.StatusOK && !strings.HasPrefix(out, "<untrusted-content-")) {
			t.Fatal("simulation output leaked a registered secret or lacked a fence")
		}
		for _, field := range fields {
			if !strings.Contains(out, field) {
				t.Errorf("%s %s missing %q in %s", method, route, field, out)
			}
		}
	}
	check(f.all, "POST", "/simulate", `{"reset":true}`, 409)
	check(f.all, "POST", "/debug", `{"action":"start","disable_cache":true}`, 200)
	check(f.scoped, "POST", "/simulate", `{"offline":true}`, 409)
	check(f.scoped, "GET", "/simulate", "", 200, "state: none")
	check(f.all, "POST", "/simulate", `{"viewport":{"width":3840,"height":2160},"offline":true,"latency_ms":30000,"download_kbps":317729,"upload_kbps":1000000,"disable_cache":false,"bypass_service_worker":true}`, 200, "viewport: 3840x2160", "cache_disabled: false", "simulate:apply", "event_id:")
	check(f.all, "GET", "/simulate", "", 200, "offline: true", "latency_ms: 30000", "upload_kbps: 1000000kbps", "service_worker_bypass: true")
	check(f.all, "POST", "/simulate", `{"reset_network":true}`, 200, "offline: false", "latency_ms: 0", "download_kbps: unlimited", "viewport: 3840x2160")
	check(f.all, "POST", "/simulate", `{"reset":true}`, 200, "viewport: original", "cache_disabled: true", "service_worker_bypass: false", "simulate:reset")
	check(f.all, "GET", "/debug", "", 200, "simulate:apply", "simulate:reset")
	check(f.all, "POST", "/debug", `{"action":"stop"}`, 200, "state: stopped")
	check(f.all, "POST", "/simulate", `{"offline":true}`, 409)
	check(f.all, "GET", "/simulate", "", 200, "state: stopped", "cache_disabled: false (restored: true)")
}
