package api

import (
	"bytes"
	"context"
	"encoding/json"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// request makes an agent request, with its answer's status and body.
func (f *fixture) request(token, method, path, body string) (int, http.Header, string) {
	f.t.Helper()
	req, _ := http.NewRequest(method, f.srv.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, string(raw)
}

// setWatch sets a watch, which must work.
func (f *fixture) setWatch(token, id, body string) watchJSON {
	f.t.Helper()
	var w watchJSON
	code, _, raw := f.request(token, http.MethodPost, "/api/sessions/"+id+"/watches", body)
	if code != http.StatusCreated || json.Unmarshal([]byte(raw), &w) != nil {
		f.t.Fatalf("%s: %d %s", body, code, raw)
	}
	return w
}

// events polls for a token's events.
func (f *fixture) events(token, id string, after uint64, wait int) eventsJSON {
	f.t.Helper()
	var out eventsJSON
	code, _, raw := f.request(token, http.MethodGet, "/api/sessions/"+id+"/events?after="+strconv.FormatUint(after, 10)+"&wait="+strconv.Itoa(wait), "")
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &out) != nil {
		f.t.Fatalf("events: %d %s", code, raw)
	}
	return out
}

// A watch through the API: set, listed, its event and screenshot read,
// renewed and cancelled, with its own entries in the log.
func TestWatchRoutes(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.all, "google", "visual")
	f.setTree(loginTree(onScreen), nil)
	watches := "/api/sessions/" + s.ID + "/watches"
	w := f.setWatch(f.all, s.ID, `{"kind": "text", "text": "sign IN", "screenshot": true, "region": {"x": 10, "y": 10, "w": 64, "h": 48}, "cooldown_s": 0}`)
	if w.ID == "" || w.Kind != "text" || w.IntervalS != 10 || w.CooldownS == nil || *w.CooldownS != 0 || w.LifetimeS != 6*3600 ||
		w.Region == nil || *w.Region != (regionJSON{10, 10, 64, 48}) || w.ExpiresAt.Sub(w.CreatedAt) != 6*time.Hour {
		t.Errorf("set: %+v", w)
	}
	got := f.events(f.all, s.ID, 0, 10)
	if len(got.Events) != 1 || got.SessionEnded {
		t.Fatalf("%+v", got)
	}
	e := got.Events[0]
	if e.ScreenshotRegion == nil || *e.ScreenshotRegion != (regionJSON{10, 10, 64, 48}) {
		t.Errorf("the event's region: %+v", e.ScreenshotRegion)
	}
	if e.WatchID != w.ID || e.Kind != "text" || e.What != `text "sign IN" is on the page` || !e.Initial || !e.HasScreenshot || e.ScreenshotBytes == 0 || e.Cursor != got.Cursor {
		t.Errorf("the event: %+v", e)
	}
	shot := "/api/sessions/" + s.ID + "/events/" + strconv.FormatUint(e.Cursor, 10) + "/screenshot"
	code, h, body := f.request(f.all, http.MethodGet, shot, "")
	img, err := png.Decode(strings.NewReader(body))
	if code != http.StatusOK || h.Get("Content-Type") != "image/png" || err != nil || len(body) != e.ScreenshotBytes {
		t.Fatalf("the screenshot: %d %s, %d bytes, %v", code, h.Get("Content-Type"), len(body), err)
	}
	if b := img.Bounds(); b.Dx() != 64 || b.Dy() != 48 {
		t.Errorf("the screenshot is %v, not the region", b)
	}
	if again := f.events(f.all, s.ID, 0, 0); len(again.Events) != 1 || again.Cursor != got.Cursor {
		t.Errorf("read again: %+v", again)
	}
	if none := f.events(f.all, s.ID, got.Cursor, 0); none.Events == nil || len(none.Events) != 0 || none.Cursor != got.Cursor {
		t.Errorf("read on: %+v", none)
	}
	for path, want := range map[string]int{shot: http.StatusGone,
		"/api/sessions/" + s.ID + "/events/1/screenshot":                     http.StatusNotFound,
		"/api/sessions/" + s.ID + "/events/x/screenshot":                     http.StatusNotFound,
		"/api/sessions/" + s.ID + "/events?after=x":                          http.StatusBadRequest,
		"/api/sessions/" + s.ID + "/events?wait=-1":                          http.StatusBadRequest,
		"/api/sessions/" + s.ID + "/events?after=" + strings.Repeat("9", 19): http.StatusBadRequest,
	} {
		if code, _, body := f.request(f.all, http.MethodGet, path, ""); code != want {
			t.Errorf("%s: %d %s, want %d", path, code, body, want)
		}
	}

	var list struct{ Watches []watchJSON }
	if code := f.call(f.all, http.MethodGet, watches, "", &list); code != http.StatusOK || len(list.Watches) != 1 || list.Watches[0].Fired != 1 || list.Watches[0].LastFiredAt == nil {
		t.Errorf("listed: %d %+v", code, list)
	}
	for body, want := range map[string]int{`{"lifetime_s": 60}`: http.StatusOK, "": http.StatusOK, `{"lifetime_s": 60000}`: http.StatusBadRequest, `{"x": 1}`: http.StatusBadRequest} {
		if code, _, raw := f.request(f.all, http.MethodPost, watches+"/"+w.ID+"/renew", body); code != want {
			t.Errorf("renewing with %q: %d %s", body, code, raw)
		}
	}
	if code, _, body := f.request(f.all, http.MethodDelete, watches+"/"+w.ID, ""); code != http.StatusNoContent || body != "" {
		t.Errorf("cancelled: %d %s", code, body)
	}
	if code, _, _ := f.request(f.all, http.MethodDelete, watches+"/"+w.ID, ""); code != http.StatusNotFound {
		t.Errorf("cancelled again: %d", code)
	}
	var log []string
	for _, a := range f.m.Activity(s.ID) {
		log = append(log, string(a.Kind)+": "+a.What)
	}
	for _, want := range []string{"action: Watch set (text)", "trigger: Watch fired", "action: Watch cancelled"} {
		if !slices.Contains(log, want) {
			t.Errorf("the log has no %q: %q", want, log)
		}
	}
	var status sessionStatusJSON
	f.call(f.all, http.MethodGet, "/api/sessions/"+s.ID, "", &status)
	var calls []string
	for _, c := range status.RecentCalls {
		calls = append(calls, c.What)
	}
	if !slices.Contains(calls, "Watch set (text)") || !slices.Contains(calls, "Watch cancelled") || slices.Contains(calls, "Watch fired") {
		t.Errorf("recent_calls: %q", calls)
	}
}

func TestBadWatches(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.all, "google", "visual")
	for _, body := range []string{`{}`, `{"kind": "smell"}`, `{"kind": "silent"}`, `{"kind": "sound", "for_s": 3}`, `{"kind": "element"}`,
		`{"kind": "element", "target": "role=generic"}`, `{"kind": "element", "target": "text=Save"}`, `{"kind": "chooser_opened", "gone": true}`,
		`{"kind": "session", "snapshot": true}`, `{"kind": "download_finished", "target": "x"}`, `{"kind": "timer"}`, `{"kind": "timer", "every_s": 1, "screenshot": true}`,
		`{"kind": "timer", "every_s": -5}`, `{"kind": "timer", "every_s": 99999999999999}`, `{"kind": "session", "screenshot": true}`,
		`{"kind": "text", "text": "x", "interval_s": 1}`, `{"kind": "text", "text": "` + strings.Repeat("x", 201) + `"}`,
		`{"kind": "changed", "region": {"x": 9000, "y": 1, "w": 10, "h": 10}}`, `{"kind": "tabs", "url": "http://10.0.0.1/"}`, `{"kind": "tabs"} x`} {
		if code, _, raw := f.request(f.all, http.MethodPost, "/api/sessions/"+s.ID+"/watches", body); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", body, code, raw)
		}
	}
	for i := range sessions.MaxTokenWatches + 1 {
		code, _, raw := f.request(f.all, http.MethodPost, "/api/sessions/"+s.ID+"/watches", `{"kind": "tabs"}`)
		if (i < sessions.MaxTokenWatches) != (code == http.StatusCreated) || (i == sessions.MaxTokenWatches && code != http.StatusTooManyRequests) {
			t.Errorf("watch %d: %d %s", i, code, raw)
		}
	}
}

// emptyPage is a page that has none of the texts looked for, in an
// API-mode browser, which the fixture's can't be asked for its text.
type emptyPage struct{ sessions.WatchSources }

const emptyPageDoc = "p1 1795955648371.25"

func (emptyPage) Text(_ context.Context, _ sessions.Session, texts []string) (sessions.TextSeen, error) {
	return sessions.TextSeen{Found: make([]bool, len(texts)), Complete: true, Doc: emptyPageDoc}, nil
}

// goneRefused is what Visual mode answers to a watch for a text going.
const goneRefused = "gone: Visual mode can't tell when text has gone, because pages can hide text from the accessibility tree while it's still on the screen. " +
	"Instead, use text without gone for text that should appear, or use still, changed or url_change"

// A Visual-mode session refuses a watch for a text going, whatever else it
// asks, with why and what to use instead, and keeps nothing of it. It takes
// the same watch without gone, and an API-mode one takes it with. A token
// that can't use a session learns nothing of its mode.
func TestVisualModeRefusesATextGoing(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.all, "google", "visual")
	inAPI := f.start(f.all, "github", "api")
	f.setTree(loginTree(onScreen), nil)
	logged := len(f.m.Activity(s.ID))
	for _, more := range []string{"", `, "once": true`, `, "screenshot": true`, `, "keep_alive": true`,
		`, "once": true, "screenshot": true, "keep_alive": true`, `, "interval_s": 1`} {
		body := `{"kind": "text", "text": "Sign out", "gone": true` + more + `}`
		var out map[string]string
		code, _, raw := f.request(f.all, http.MethodPost, "/api/sessions/"+s.ID+"/watches", body)
		if code != http.StatusBadRequest || json.Unmarshal([]byte(raw), &out) != nil || out["error"] != goneRefused {
			t.Errorf("%s: %d %s", body, code, raw)
		}
		w := f.setWatch(f.all, inAPI.ID, body)
		if !w.Gone || w.TextSeen == nil {
			t.Errorf("in API mode: %+v", w)
		}
		if code, _, raw := f.request(f.all, http.MethodDelete, "/api/sessions/"+inAPI.ID+"/watches/"+w.ID, ""); code != http.StatusNoContent {
			t.Fatalf("cancelling: %d %s", code, raw)
		}
	}
	if code, _, raw := f.request(f.all, http.MethodGet, "/api/sessions/"+s.ID+"/watches", ""); code != http.StatusOK || raw != `{"watches":[]}`+"\n" {
		t.Errorf("its watches: %d %s", code, raw)
	}
	if log := f.m.Activity(s.ID); len(log) != logged {
		t.Errorf("logged %+v", log)
	}
	var status sessionStatusJSON
	if f.call(f.all, http.MethodGet, "/api/sessions/"+s.ID, "", &status); len(status.HeldByWatch) != 0 {
		t.Errorf("held by %v", status.HeldByWatch)
	}
	for _, c := range status.RecentCalls {
		if strings.Contains(c.What, "Watch") {
			t.Errorf("recent_calls has %q", c.What)
		}
	}
	if out := f.events(f.all, s.ID, 0, 0); len(out.Events) != 0 || out.Cursor != 0 {
		t.Errorf("its events: %+v", out)
	}
	f.setWatch(f.all, s.ID, `{"kind": "text", "text": "Sign out", "once": true, "screenshot": true, "keep_alive": true}`)

	// The scoped token can't use github's profile, whatever mode it is in.
	var answers []string
	ask := func(id, gone string) {
		code, _, raw := f.request(f.scoped, http.MethodPost, "/api/sessions/"+id+"/watches", `{"kind": "text", "text": "x"`+gone+`}`)
		answers = append(answers, strconv.Itoa(code)+" "+raw)
	}
	for _, mode := range []string{"api", "visual"} {
		id := inAPI.ID
		if mode == "visual" {
			if code := f.call(f.all, http.MethodDelete, "/api/sessions/"+id, "", nil); code != http.StatusOK {
				t.Fatalf("stopping: %d", code)
			}
			id = f.start(f.all, "github", mode).ID
		}
		ask(id, `, "gone": true`)
		ask(id, "")
	}
	ask("never", `, "gone": true`)
	for _, a := range answers {
		if a != answers[0] || !strings.HasPrefix(a, "404 ") {
			t.Errorf("another profile's token is told %q, and %q", a, answers[0])
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/api/sessions/"+s.ID+"/watches", strings.NewReader(`{"kind": "text", "text": "x", "gone": true}`))
	rec := httptest.NewRecorder()
	if f.srv.Config.Handler.ServeHTTP(rec, req); rec.Code != http.StatusUnauthorized {
		t.Errorf("with no token: %d %s", rec.Code, rec.Body)
	}
}

// In API mode, a watch for a text going says whether it has been seen, and
// tells once that it wasn't there at first, which is no firing; nothing
// names the document it looked at.
func TestTextGoesThroughTheAPI(t *testing.T) {
	f := newFixture(t)
	f.m.SetWatchSources(emptyPage{})
	s := f.start(f.all, "google", "api")
	w := f.setWatch(f.all, s.ID, `{"kind": "text", "text": "Sign out", "gone": true, "once": true, "screenshot": true}`)
	if w.TextSeen == nil || *w.TextSeen {
		t.Errorf("as it is set: %+v", w)
	}
	got := f.events(f.all, s.ID, 0, 10)
	if len(got.Events) != 1 || !got.Events[0].Waiting || got.Events[0].Initial || got.Events[0].HasScreenshot || !strings.Contains(got.Events[0].What, `text "Sign out" wasn't seen in the page's own text, outside its frames, at the first look`) {
		t.Fatalf("%+v", got)
	}
	code, _, body := f.request(f.all, http.MethodGet, "/api/sessions/"+s.ID+"/watches", "")
	if code != http.StatusOK || !strings.Contains(body, `"text_seen":false`) || !strings.Contains(body, `"fired":0`) {
		t.Errorf("listed: %d %s", code, body)
	}
	_, _, events := f.request(f.all, http.MethodGet, "/api/sessions/"+s.ID+"/events", "")
	if !strings.Contains(events, `"waiting":true`) {
		t.Errorf("events: %s", events)
	}
	for _, all := range []string{body, events} {
		if strings.Contains(all, emptyPageDoc) || strings.Contains(all, "1795955648371") {
			t.Errorf("it names the document: %s", all)
		}
	}
	if w := f.setWatch(f.all, s.ID, `{"kind": "text", "text": "x"}`); w.TextSeen != nil {
		t.Errorf("text_seen on a watch for a text appearing: %+v", w)
	}
}

// The session says the screen its browser was started with, whatever its
// profile says since.
func TestTheSessionSaysItsScreen(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.all, "google", "visual")
	p, err := f.m.Profiles().Get(context.Background(), "google")
	if err != nil {
		t.Fatal(err)
	}
	want := screenJSON{p.Width, p.Height}
	p.Width, p.Height = 800, 600
	if _, err := f.m.Profiles().Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	var got sessionJSON
	if code := f.call(f.all, http.MethodGet, "/api/sessions/"+s.ID, "", &got); code != http.StatusOK || got.Screen == nil || *got.Screen != want || want == (screenJSON{800, 600}) {
		t.Errorf("%d, %+v, want %+v", code, got.Screen, want)
	}
}

// Another token, on the same profile, sees nothing of a token's watches,
// and a token for other profiles doesn't see the session at all.
func TestWatchesAreTheirTokensAlone(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.all, "google", "visual")
	f.setTree(loginTree(onScreen), nil)
	w := f.setWatch(f.all, s.ID, `{"kind": "text", "text": "Sign in", "screenshot": true}`)
	got := f.events(f.all, s.ID, 0, 10)
	if len(got.Events) != 1 {
		t.Fatalf("%+v", got)
	}
	ctx := context.Background()
	_, other, err := f.tokens.Create(ctx, "other", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, scoped, err := f.tokens.Create(ctx, "scoped", false, []string{"github"})
	if err != nil {
		t.Fatal(err)
	}
	base := "/api/sessions/" + s.ID
	cursor := strconv.FormatUint(got.Cursor, 10)
	for _, r := range [][2]string{{http.MethodDelete, "/watches/"}, {http.MethodPost, "/watches/"}} {
		suffix := ""
		if r[0] == http.MethodPost {
			suffix = "/renew"
		}
		code, _, theirs := f.request(other, r[0], base+r[1]+w.ID+suffix, "")
		none, _, never := f.request(other, r[0], base+r[1]+"w_0000"+suffix, "")
		if code != http.StatusNotFound || none != code || theirs != never {
			t.Errorf("%s: another's %d %s, none's %d %s", r[0], code, theirs, none, never)
		}
	}
	code, _, theirs := f.request(other, http.MethodGet, base+"/events/"+cursor+"/screenshot", "")
	none, _, never := f.request(other, http.MethodGet, base+"/events/7/screenshot", "")
	if code != http.StatusNotFound || none != code || theirs != never {
		t.Errorf("the screenshot: another's %d %s, none's %d %s", code, theirs, none, never)
	}
	if out := f.events(other, s.ID, 0, 0); len(out.Events) != 0 || out.Cursor != 0 {
		t.Errorf("another token's events: %+v", out)
	}
	if code, _, body := f.request(other, http.MethodGet, base+"/watches", ""); code != http.StatusOK || body != `{"watches":[]}`+"\n" {
		t.Errorf("another token lists: %d %s", code, body)
	}
	for _, r := range [][2]string{{http.MethodGet, "/watches"}, {http.MethodPost, "/watches"}, {http.MethodDelete, "/watches/" + w.ID},
		{http.MethodPost, "/watches/" + w.ID + "/renew"}, {http.MethodGet, "/events"}, {http.MethodGet, "/events/" + cursor + "/screenshot"}} {
		if code, _, body := f.request(scoped, r[0], base+r[1], `{"kind": "tabs"}`); code != http.StatusNotFound || !strings.Contains(body, "no such session") {
			t.Errorf("%s %s for another profile's token: %d %s", r[0], r[1], code, body)
		}
	}
	if out := f.events(f.all, s.ID, 0, 0); len(out.Events) != 1 {
		t.Errorf("the owner's, after all that: %+v", out)
	}
}

// A token revoked, or that can't be looked up, once its request was let
// in and as its body is read leaves no watch, and renews none.
func TestATokenRevokedAsItSetsAWatchLeavesNone(t *testing.T) {
	for _, what := range []string{"set", "renew"} {
		for _, how := range []string{"revoked", "deleted only", "lookup fails"} {
			t.Run(what+"/"+how, func(t *testing.T) {
				f := newFixture(t)
				ctx := context.Background()
				s := f.start(f.all, "google", "visual")
				tok, secret, err := f.tokens.Create(ctx, "doomed", true, nil)
				if err != nil {
					t.Fatal(err)
				}
				path, body := "/api/sessions/"+s.ID+"/watches", `{"kind": "tabs"}`
				if what == "renew" {
					path, body = path+"/"+f.setWatch(secret, s.ID, body).ID+"/renew", `{"lifetime_s": 60}`
				}
				g := &gatedBody{r: strings.NewReader(body), reading: make(chan struct{}), release: make(chan struct{})}
				req := httptest.NewRequest(http.MethodPost, path, g)
				req.Header.Set("Authorization", "Bearer "+secret)
				rec := httptest.NewRecorder()
				done := make(chan struct{})
				go func() {
					defer close(done)
					f.srv.Config.Handler.ServeHTTP(rec, req)
				}()
				<-g.reading
				want := http.StatusUnauthorized
				switch how {
				case "revoked", "deleted only": // the UI deletes it, then disconnects it
					if err := f.tokens.Revoke(ctx, tok.ID); err != nil {
						t.Fatal(err)
					}
					if how == "revoked" {
						f.m.DisconnectToken(tok.ID)
					}
				case "lookup fails":
					want = http.StatusInternalServerError
					if _, err := f.db.ExecContext(ctx, `ALTER TABLE agent_tokens RENAME TO agent_tokens_gone`); err != nil {
						t.Fatal(err)
					}
				}
				close(g.release)
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Fatal("it hangs")
				}
				if rec.Code != want {
					t.Errorf("%d %s, want %d", rec.Code, rec.Body, want)
				}
				if what == "set" {
					if got := f.m.Watches(s.ID, tok.ID); len(got) != 0 {
						t.Errorf("left %+v", got)
					}
					if slices.Contains(f.m.ConnectedTokens(), tok.ID) {
						t.Error("the token is still held")
					}
					for _, a := range f.m.Activity(s.ID) {
						if strings.HasPrefix(a.What, "Watch set") {
							t.Errorf("logged %q", a.What)
						}
					}
				}
			})
		}
	}
}

// A revocation by the CLI, which only deletes the token, is found by
// the revocation check and ends a token that only has a watch, or a poll:
// the watch goes, and the poll answers 401.
func TestACLIRevocationEndsWatchesAndPolls(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	s := f.start(f.all, "google", "visual")
	f.setWatch(f.all, s.ID, `{"kind": "tabs"}`)
	watcher, watcherKey, err := f.tokens.Create(ctx, "watcher", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	poller, pollerKey, err := f.tokens.Create(ctx, "poller", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.setWatch(watcherKey, s.ID, `{"kind": "tabs"}`)
	type answer struct {
		code int
		body string
	}
	polled := make(chan answer, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "/api/sessions/"+s.ID+"/events?wait=60", nil)
		req.Header.Set("Authorization", "Bearer "+pollerKey)
		rec := httptest.NewRecorder()
		f.srv.Config.Handler.ServeHTTP(rec, req)
		polled <- answer{rec.Code, rec.Body.String()}
	}()
	for deadline := time.Now().Add(5 * time.Second); !slices.Contains(f.m.ConnectedTokens(), poller.ID); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the poll isn't held for the revocation check")
		}
	}
	for _, id := range []string{watcher.ID, poller.ID} {
		if err := f.tokens.Revoke(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	f.api.checkRevocations(ctx)
	select {
	case got := <-polled:
		if got.code != http.StatusUnauthorized || !strings.Contains(got.body, "revoked") {
			t.Errorf("the poll: %d %s", got.code, got.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the revoked token's poll goes on")
	}
	if got := f.m.Watches(s.ID, watcher.ID); len(got) != 0 {
		t.Errorf("the revoked token's watches: %+v", got)
	}
	if got := f.m.ConnectedTokens(); len(got) != 1 {
		t.Errorf("held: %v, want the other token alone", got)
	}
}

// A watch's condition is the only agent text in an answer, and is
// scrubbed there, as a secret registered since it was set hides it.
func TestWatchAnswersAreScrubbed(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.all, "google", "visual")
	const secret = "Sign in"
	f.setTree(loginTree(onScreen), nil)
	f.setWatch(f.all, s.ID, `{"kind": "text", "text": "`+secret+`"}`)
	if got := f.events(f.all, s.ID, 0, 10); len(got.Events) != 1 || !strings.Contains(got.Events[0].What, secret) {
		t.Fatalf("before: %+v", got)
	}
	if err := f.m.RegisterSecret(s.ID, secret); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/events?after=0", "/watches"} {
		code, _, body := f.request(f.all, http.MethodGet, "/api/sessions/"+s.ID+path, "")
		if code != http.StatusOK || strings.Contains(body, secret) || !strings.Contains(body, "hidden") {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
}

// Once its session has ended, a token reads why, in fixed words, then
// nothing more; its screenshots are gone.
func TestEventsOfAnEndedSession(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.all, "google", "visual")
	f.setTree(loginTree(onScreen), nil)
	f.setWatch(f.all, s.ID, `{"kind": "text", "text": "Sign in", "screenshot": true}`)
	before := f.events(f.all, s.ID, 0, 10)
	if len(before.Events) != 1 {
		t.Fatalf("%+v", before)
	}
	if code := f.call(f.all, http.MethodDelete, "/api/sessions/"+s.ID, "", nil); code != http.StatusOK {
		t.Fatalf("stopping: %d", code)
	}
	got := f.events(f.all, s.ID, 0, 10)
	if !got.SessionEnded || len(got.Events) != 1 {
		t.Fatalf("%+v", got)
	}
	e := got.Events[0]
	if e.Event != "browser.stopped" || e.What != "Stopped by an agent" || e.UnreadDropped != 1 || e.HasScreenshot || e.WatchID != "" || e.Cursor <= before.Cursor {
		t.Errorf("%+v", e)
	}
	if more := f.events(f.all, s.ID, got.Cursor, 30); !more.SessionEnded || len(more.Events) != 0 {
		t.Errorf("read on: %+v", more)
	}
	if code, _, body := f.request(f.all, http.MethodGet, "/api/sessions/"+s.ID+"/events?after="+strconv.FormatUint(got.Cursor+1, 10), ""); code != http.StatusBadRequest || !strings.Contains(body, sessions.ErrBadCursor.Error()) {
		t.Errorf("after a cursor never given: %d %s", code, body)
	}
	if code, _, body := f.request(f.all, http.MethodGet, "/api/sessions/"+s.ID+"/events/"+strconv.FormatUint(before.Cursor, 10)+"/screenshot", ""); code != http.StatusGone {
		t.Errorf("its screenshot: %d %s", code, body)
	}
	if code, _, body := f.request(f.all, http.MethodPost, "/api/sessions/"+s.ID+"/watches", `{"kind": "tabs"}`); code != http.StatusConflict {
		t.Errorf("a watch on it: %d %s", code, body)
	}
	if code, _, body := f.request(f.all, http.MethodGet, "/api/sessions/"+s.ID+"/watches", ""); code != http.StatusOK || body != `{"watches":[]}`+"\n" {
		t.Errorf("its watches: %d %s", code, body)
	}
}

// The session says which tokens' watches hold its browser, apart from
// the agents connected to it.
func TestTheSessionSaysWhoseWatchesHoldIt(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.all, "google", "visual")
	f.setWatch(f.all, s.ID, `{"kind": "tabs", "keep_alive": true}`)
	code, _, body := f.request(f.all, http.MethodGet, "/api/sessions/"+s.ID, "")
	var out map[string]json.RawMessage
	if code != http.StatusOK || json.Unmarshal([]byte(body), &out) != nil {
		t.Fatalf("%d %s", code, body)
	}
	if len(out["held_by_watch"]) == 0 || string(out["held_by_watch"]) == "null" || out["in_use_by"] != nil {
		t.Errorf("held_by_watch %s, in_use_by %s", out["held_by_watch"], out["in_use_by"])
	}
}

// No watch route counts as using the browser: none calls Touch, or takes
// a lease (TestWatchesAndIdle checks what the manager does).
func TestWatchRoutesNeverTouch(t *testing.T) {
	src, err := os.ReadFile("watches.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range []string{".Touch(", "PageLease(", "ReadLease(", "AgentInput(", "a.running(", "a.control("} {
		if bytes.Contains(src, []byte(call)) {
			t.Errorf("watches.go calls %s", call)
		}
	}
}

// fakeBell is the admin's webhook switch for watches.
type fakeBell struct{ on bool }

func (b fakeBell) WatchFiredOn() bool                     { return b.on }
func (b fakeBell) WatchFired(string, string, uint64) bool { return b.on }

// Phase 2 through the API: an element watch with a snapshot in Visual
// mode, a file chooser, and what a webhook watch is told of its switch.
func TestPhase2WatchesThroughTheAPI(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.all, "google", "visual")
	f.setTree(loginTree(onScreen), nil)
	w := f.setWatch(f.all, s.ID, `{"kind": "element", "target": "role=button[name=\"sign IN\"]", "snapshot": true, "webhook": true}`)
	if w.Target != `role=button[name="sign IN"]` || !w.Snapshot || !w.Webhook || w.WebhookActive == nil || *w.WebhookActive || w.IntervalS != 10 {
		t.Fatalf("set: %+v", w)
	}
	got := f.events(f.all, s.ID, 0, 10)
	if len(got.Events) != 1 {
		t.Fatalf("%+v", got)
	}
	e := got.Events[0]
	if e.Kind != "element" || !e.Initial || e.What != `element "role=button[name=\"sign IN\"]" is visible on the page` {
		t.Errorf("the event: %+v", e)
	}
	if !strings.Contains(e.Snapshot, `button "Sign in" @644,178`) || e.SnapshotMissing != "" || e.SnapshotSkippedBusy {
		t.Errorf("its snapshot: %q (%+v)", e.Snapshot, e)
	}
	// Its ref is the session's: visual_snapshot's next refs agree.
	_, snap := f.vsnapshot(f.all, s.ID, `{}`)
	if ref := refNamed(t, snap, `button "Sign in"`); !strings.Contains(e.Snapshot, ref+` button "Sign in"`) {
		t.Errorf("the event's ref isn't the session's %s:\n%s", ref, e.Snapshot)
	}
	// Visual mode refuses role=generic, saying why.
	var out map[string]string
	code, _, raw := f.request(f.all, http.MethodPost, "/api/sessions/"+s.ID+"/watches", `{"kind": "element", "target": "role=generic[name=\"x\"]"}`)
	if code != http.StatusBadRequest || json.Unmarshal([]byte(raw), &out) != nil || !strings.Contains(out["error"], "role=generic isn't for Visual mode") {
		t.Errorf("role=generic: %d %s", code, raw)
	}

	// A chooser open as it is set fires at once; with the switch on, a
	// webhook watch says so.
	f.m.SetWatchDoorbell(fakeBell{on: true})
	f.b.mu.Lock()
	f.b.choosers = `[{"id": "c3", "multiple": false, "accept": ["*.pdf"]}]`
	f.b.mu.Unlock()
	w = f.setWatch(f.all, s.ID, `{"kind": "chooser_opened", "webhook": true}`)
	if w.WebhookActive == nil || !*w.WebhookActive {
		t.Fatalf("with the switch on: %+v", w)
	}
	if w = f.setWatch(f.all, s.ID, `{"kind": "chooser_opened"}`); w.WebhookActive != nil {
		t.Errorf("without webhook, it says of the switch: %+v", w)
	}
	got = f.events(f.all, s.ID, got.Cursor, 10)
	if len(got.Events) == 0 || got.Events[0].What != "a file chooser is open (c3): choose_files answers or cancels it" || strings.Contains(raw, "pdf") {
		t.Errorf("the chooser's event: %+v", got)
	}
}
