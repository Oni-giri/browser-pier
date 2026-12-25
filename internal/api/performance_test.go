package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestPerformanceRouteContract(t *testing.T) {
	f := newFixture(t)
	visual := f.start(f.all, "google", "visual")
	apiSess := f.start(f.all, "github", "api")

	path := "/api/sessions/" + apiSess.ID + "/performance"

	// Auth and token scope checks.
	if code := f.call("", http.MethodPost, path, `{}`, nil); code != http.StatusUnauthorized {
		t.Errorf("no token: %d, want 401", code)
	}
	var e map[string]string
	if code := f.call(f.scoped, http.MethodPost, path, `{}`, &e); code != http.StatusNotFound {
		t.Errorf("out-of-scope token: %d %v, want 404", code, e)
	}

	// Ordinary profile (DevTools disabled) returns 403 for both empty body
	// (existing callers) and valid observe_ms, without breaking ordinary routes.
	for _, body := range []string{"", `{}`, `{"observe_ms": 0}`, `{"observe_ms": 250}`} {
		if code := f.call(f.all, http.MethodPost, path, body, &e); code != http.StatusForbidden || !strings.Contains(e["error"], "DevTools") {
			t.Errorf("disabled profile body=%q: %d %v, want 403", body, code, e)
		}
	}

	// Visual mode returns 409 for valid bodies.
	visualPath := "/api/sessions/" + visual.ID + "/performance"
	for _, body := range []string{"", `{}`, `{"observe_ms": 250}`} {
		if code := f.call(f.all, http.MethodPost, visualPath, body, &e); code != http.StatusConflict || !strings.Contains(e["error"], "Visual mode") {
			t.Errorf("visual mode body=%q: %d %v, want 409", body, code, e)
		}
	}

	// Invalid inputs return 400 on both API and Visual sessions before touching the browser.
	for _, targetPath := range []string{path, visualPath} {
		for _, bad := range []string{
			`{"observe_ms": -1}`,
			`{"observe_ms": 5001}`,
			`{"observe_ms": "fast"}`,
			`{"unknown_field": true}`,
		} {
			if code := f.call(f.all, http.MethodPost, targetPath, bad, &e); code != http.StatusBadRequest {
				t.Errorf("%s bad body %s: %d %v, want 400", targetPath, bad, code, e)
			}
		}
	}

	// No Idempotency-Key accepted on read-only diagnostic route.
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+path, strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+f.all)
	req.Header.Set("Idempotency-Key", "perf-call-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("Idempotency-Key on performance: %d, want 400", resp.StatusCode)
	}

	// Enabling DevTools advances past the 403 gate (fake browser has no full
	// page eval, so it reaches the CDP check instead of 403).
	ctx := context.Background()
	p, err := f.m.Profiles().Get(ctx, "github")
	if err != nil {
		t.Fatal(err)
	}
	p.DevTools = true
	if _, err := f.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	if code := f.call(f.all, http.MethodPost, path, `{"observe_ms": 100}`, &e); code == http.StatusForbidden || code == http.StatusBadRequest {
		t.Errorf("enabled profile rejected prematurely: %d %v", code, e)
	}
}
