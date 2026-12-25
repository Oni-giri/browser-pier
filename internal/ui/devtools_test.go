package ui

import (
	"context"
	"net/http"
	"net/url"
	"testing"
)

func TestDevToolsProfileSetting(t *testing.T) {
	f := newFixture(t)
	f.profile("other")
	ctx := context.Background()
	check := func(name string, want bool) {
		t.Helper()
		p, err := f.m.Profiles().Get(ctx, name)
		if err != nil || p.DevTools != want {
			t.Fatalf("%s DevTools = %v, want %v (%v)", name, p.DevTools, want, err)
		}
	}
	check("other", false)
	want(t, f.get("/profiles/new"), 200, `name="devtools"`, "Sites can detect")
	form := url.Values{"name": {"debug"}, "mode": {"api"}, "policy": {"pin"}, "screen": {"1440x900"}, "auto_stop": {"15"}, "devtools_field": {"1"}, "devtools": {"1"}}
	save := func(path string) {
		t.Helper()
		if r := f.post(path, form); r.code != http.StatusSeeOther {
			t.Fatalf("save: %d %.400s", r.code, r.body)
		}
	}
	save("/profiles")
	check("debug", true)
	check("other", false)
	const edit = "/profiles/debug/edit"
	form.Del("name")
	form.Del("devtools")
	save(edit)
	check("debug", false)
	form.Set("devtools", "1")
	save(edit)
	check("debug", true)
	if _, _, err := f.m.Start(ctx, "debug", ""); err != nil {
		t.Fatal(err)
	}
	want(t, f.get(edit), 200, `name="devtools" value="1" checked disabled`)
	form.Del("devtools")
	if f.post(edit, form).code == http.StatusSeeOther {
		t.Fatal("changed while running")
	}
	check("debug", true)
}
