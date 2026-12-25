package api

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

func TestDiagnoseTimelineContract(t *testing.T) {
	f := newFixture(t)
	f.installDebugBrowser()
	for _, name := range []string{"google", "github"} {
		p, err := f.profiles.Get(t.Context(), name)
		if err != nil {
			t.Fatal(err)
		}
		p.DevTools = true
		if _, err := f.profiles.Update(t.Context(), p); err != nil {
			t.Fatal(err)
		}
	}
	s := f.start(f.all, "google", "api")
	other := f.start(f.all, "github", "api")
	path := "/api/sessions/" + s.ID + "/diagnose"
	debug := "/api/sessions/" + s.ID + "/debug"
	otherPath := "/api/sessions/" + other.ID + "/diagnose"
	for _, body := range []string{`{"kinds":["unknown"]}`, `{"limit":0}`, `{"limit":51}`, `{"after":"abcd-g1-r2"}`, `{"failures_only":1}`, `{"extra":true}`} {
		if code := f.call(f.all, http.MethodPost, path, body, nil); code != 400 {
			t.Fatalf("%s: %d", body, code)
		}
	}
	if code := f.call(f.all, http.MethodPost, path, `{"kinds":["console"]}`, nil); code != 409 {
		t.Fatalf("filter without a recording: %d", code)
	}
	var out map[string]string
	for _, body := range []string{`{"action":"start"}`, `{"action":"mark","label":"First"}`, `{"action":"mark","label":"Second"}`} {
		if code := f.call(f.all, http.MethodPost, debug, body, &out); code != 200 {
			t.Fatalf("%s: %d %v", body, code, out)
		}
	}
	if code := f.call(f.all, http.MethodPost, path, `{"kinds":["mark"],"limit":1}`, &out); code != 200 || !strings.HasPrefix(out["text"], "<untrusted-content-") || !strings.Contains(out["text"], "mark First") || strings.Contains(out["text"], "Second") {
		t.Fatalf("%d: %s", code, out)
	}
	id := regexp.MustCompile(`next_after: ([a-z0-9]+-g1-e1)`).FindStringSubmatch(out["text"])
	if id == nil {
		t.Fatal(out)
	}
	body := `{"after":"` + id[1] + `"}`
	if code := f.call(f.all, http.MethodPost, path, body, &out); code != 200 || strings.Contains(out["text"], "mark First") || !strings.Contains(out["text"], "mark Second") {
		t.Fatalf("%d: %s", code, out)
	}
	for _, tc := range []struct {
		token, route string
		want         int
	}{{f.scoped, path, 409}, {f.scoped, otherPath, 404}, {f.all, otherPath, 409}} {
		if code := f.call(tc.token, http.MethodPost, tc.route, body, nil); code != tc.want {
			t.Errorf("%s: %d want %d", tc.route, code, tc.want)
		}
	}
	if code := f.call(f.all, http.MethodPost, debug, `{"action":"stop"}`, nil); code != 200 {
		t.Fatal(code)
	}
}
