package api

import (
	"net/http"
	"sync"
	"testing"
)

func TestDiagnosticsDisabled(t *testing.T) {
	f := newHandlerFixture(t)
	s := f.start(f.all, "github", "api")
	var mu sync.Mutex
	nodes := 0
	before := f.browserCalls(&nodes, &mu)
	for _, tool := range []string{"console", "network", "diagnose", "performance"} {
		if code := f.call(f.all, http.MethodPost, "/api/sessions/"+s.ID+"/"+tool, "{}", nil); code != 403 {
			t.Errorf("%s returned %d", tool, code)
		}
	}
	if f.browserCalls(&nodes, &mu) != before {
		t.Fatal("disabled tool reached the browser")
	}
}
