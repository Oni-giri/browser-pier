package ui

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// A browser an agent's keep_alive watch holds shows that agent, and
// "Held by a watch", on its card and its profile's page, unless an agent
// is connected or a person has it (PROJ-214). Nothing says the agent is
// using it.
func TestCardOfABrowserHeldByAWatch(t *testing.T) {
	f := newFixture(t)
	f.profile("google")
	ctx := context.Background()
	s, _, err := f.m.Start(ctx, "google", "")
	if err != nil {
		t.Fatal(err)
	}
	card := func(what string, want ...string) {
		t.Helper()
		r := f.get("/profiles")
		if r.code != http.StatusOK {
			t.Fatalf("%s: %d", what, r.code)
		}
		held, named := strings.Contains(r.body, "Held by a watch"), strings.Contains(r.body, "watching-agent")
		if (len(want) > 0) != held || (len(want) > 0) != named {
			t.Errorf("%s: says it is held %v, names its agent %v", what, held, named)
		}
		page := f.get("/profiles/google").body
		held = strings.Contains(page, "<dt>Held by a watch</dt><dd>watching-agent</dd>")
		if (len(want) > 0) != held || strings.Contains(page, "<dt>In use by</dt>") == held {
			t.Errorf("%s: its page says it is held %v, in use %v", what, held, strings.Contains(page, "<dt>In use by</dt>"))
		}
	}
	card("no watch")
	// Setting a watch without keep_alive holds nothing.
	if _, err := f.m.SetWatch(ctx, s.ID, "tok", "watching-agent", sessions.WatchSpec{Kind: sessions.WatchSession}); err != nil {
		t.Fatal(err)
	}
	card("a watch without keep_alive")
	if _, err := f.m.SetWatch(ctx, s.ID, "tok", "watching-agent", sessions.WatchSpec{Kind: sessions.WatchSession, KeepAlive: true}); err != nil {
		t.Fatal(err)
	}
	card("a keep_alive watch", "held")
	_, release, err := f.m.Attach(ctx, s.ID, "other", "other-agent")
	if err != nil {
		t.Fatal(err)
	}
	card("an agent connected")
	release()
	card("the agent gone", "held")
}
