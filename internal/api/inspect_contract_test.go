package api

import (
	"net/http"
	"strings"
	"testing"
)

func TestInspectPropertiesContract(t *testing.T) {
	f := newFixture(t)
	visual := f.start(f.all, "google", "visual")
	apiSess := f.start(f.all, "github", "api")

	var e map[string]string
	// Invalid properties values are rejected with 400 before touching session mode or DevTools.
	for _, body := range []string{
		`{"ref":"a7e1","properties":[""]}`,
		`{"ref":"a7e1","properties":["color; evil"]}`,
		`{"ref":"a7e1","properties":["123bad"]}`,
		`{"ref":"a7e1","properties":["a","b","c","d","e","f","g","h","i","j","k","l","m","n","o","p","q","r","s","t","u"]}`,
		`{"target":"#css-selector","properties":["color"]}`,
		`{"ref":"a7e1","target":"text=Save","properties":["color"]}`,
		`{"ref":"a7e1","unknown_field":true}`,
	} {
		if code := f.call(f.all, http.MethodPost, "/api/sessions/"+apiSess.ID+"/inspect", body, &e); code != http.StatusBadRequest {
			t.Errorf("invalid inspect %s: got %d %v, want 400", body, code, e)
		}
	}

	// Valid properties on an ordinary API profile (DevTools disabled) returns 403.
	if code := f.call(f.all, http.MethodPost, "/api/sessions/"+apiSess.ID+"/inspect", `{"ref":"a7e1","properties":["color","--accent"]}`, &e); code != http.StatusForbidden || !strings.Contains(e["error"], "DevTools are disabled") {
		t.Errorf("disabled profile with properties: got %d %v, want 403", code, e)
	}

	// Valid properties on a Visual-mode session returns 409 Visual mode.
	if code := f.call(f.all, http.MethodPost, "/api/sessions/"+visual.ID+"/inspect", `{"ref":"a7e1","properties":["color"]}`, &e); code != http.StatusConflict || !strings.Contains(e["error"], "Visual mode") {
		t.Errorf("visual mode with properties: got %d %v, want 409 Visual mode", code, e)
	}

	// Out-of-scope token receives 404.
	if code := f.call(f.scoped, http.MethodPost, "/api/sessions/"+apiSess.ID+"/inspect", `{"ref":"a7e1","properties":["color"]}`, &e); code != http.StatusNotFound {
		t.Errorf("out-of-scope token: got %d %v, want 404", code, e)
	}
}
