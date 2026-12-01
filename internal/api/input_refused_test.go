package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/sessions"
)

const notRunning = `{"error":"the session isn't running"}` + "\n"

// An input whose session stops or fails while its body is being read says
// so, and not that a person has the browser: waiting wouldn't help
// (PROJ-212). A file chooser's answer reads its body before it looks at
// the session, which says it first.
func TestAnInputOnASessionThatEndedSaysSo(t *testing.T) {
	for _, rt := range []struct{ route, body, stopped, failed string }{
		{"type", `{"text": "hi"}`, notRunning, notRunning},
		{"click", `{"x": 1, "y": 2}`, notRunning, notRunning},
		{"chooser", `{"id": "c1", "cancel": true}`, `{"error":"the session is stopped, not running"}` + "\n", `{"error":"the session is failed, not running"}` + "\n"},
	} {
		for how, want := range map[string]string{"stopped": rt.stopped, "failed": rt.failed} {
			t.Run(rt.route+"/"+how, func(t *testing.T) {
				f := newFixture(t)
				s := f.start(f.all, "google", "visual")
				g := &gatedBody{r: strings.NewReader(rt.body), reading: make(chan struct{}), release: make(chan struct{})}
				req := httptest.NewRequest(http.MethodPost, "/api/sessions/"+s.ID+"/"+rt.route, g)
				req.Header.Set("Authorization", "Bearer "+f.all)
				rec := httptest.NewRecorder()
				done := make(chan struct{})
				go func() {
					defer close(done)
					f.srv.Config.Handler.ServeHTTP(rec, req)
				}()
				<-g.reading
				if how == "stopped" {
					if _, err := f.m.Stop(context.Background(), s.ID); err != nil {
						t.Error(err)
					}
				} else {
					live, _ := f.m.Live("google")
					f.rt.Exit(live.ContainerID, 1)
				}
				waitFor(t, func() bool { _, live := f.m.Live("google"); return !live })
				close(g.release)
				<-done
				if rec.Code != http.StatusConflict || rec.Body.String() != want {
					t.Fatalf("answered %d %s, want %s", rec.Code, rec.Body, want)
				}
				if f.lastInput() != "" || len(f.chosen()) != 0 {
					t.Fatalf("the browser got %q, %q", f.lastInput(), f.chosen())
				}
			})
		}
	}
}

// The same for a session that fails while the input's token is checked,
// before the failure has cancelled the input: a file chooser's answer
// gets there too.
func TestAnInputOnASessionThatFailsDuringTheTokenCheckSaysSo(t *testing.T) {
	for route, body := range map[string]string{
		"type":    `{"text": "hi"}`,
		"chooser": `{"id": "c1", "cancel": true}`,
	} {
		t.Run(route, func(t *testing.T) {
			f := newFixture(t)
			s := f.start(f.all, "google", "visual")
			live, _ := f.m.Live("google")
			letGo := func() {}
			defer func() { letGo() }()
			f.m.SetTokenCheck(func(ctx context.Context, tokenID string) error {
				if err := f.api.checkToken(ctx, tokenID); err != nil {
					return err
				}
				// The failure is saved before it cancels anything, over
				// the database's one connection: held here, it stays in
				// between.
				conn, err := f.db.Conn(context.Background())
				if err != nil {
					return err
				}
				letGo = func() { _ = conn.Close() }
				f.rt.Exit(live.ContainerID, 1)
				waitFor(t, func() bool { l, _ := f.m.Live("google"); return l.State == sessions.Failed })
				return nil
			})
			req := httptest.NewRequest(http.MethodPost, "/api/sessions/"+s.ID+"/"+route, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+f.all)
			rec := httptest.NewRecorder()
			f.srv.Config.Handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusConflict || rec.Body.String() != notRunning {
				t.Fatalf("answered %d %s", rec.Code, rec.Body)
			}
			if f.lastInput() != "" || len(f.chosen()) != 0 {
				t.Fatalf("the browser got %q, %q", f.lastInput(), f.chosen())
			}
		})
	}
}
