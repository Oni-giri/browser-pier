package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// An input or a file chooser's answer that waits for a watch's look to let
// go (PROJ-214) sends the browser nothing meanwhile. Once the look has, it
// is sent. One that is ended while it waits never is, and says why.
func TestAnInputWaitsForALookToLetGo(t *testing.T) {
	const person = "a person has this browser (live view or a handoff); wait until they hand it back"
	for route, body := range map[string]string{"type": `{"text": "hi"}`, "chooser": `{"id": "c1", "cancel": true}`} {
		for how, want := range map[string]struct {
			code  int
			words string // "" for what it answers when it is sent
		}{
			"nothing":         {http.StatusNoContent, ""},
			"revoked":         {http.StatusUnauthorized, sessions.ErrRevoked.Error()},
			"a handoff":       {http.StatusConflict, person},
			"a stop":          {http.StatusConflict, sessions.ErrStopping.Error()},
			"the caller goes": {http.StatusConflict, "the caller went away before the input began"},
		} {
			t.Run(route+"/"+how, func(t *testing.T) {
				f := newFixture(t)
				ctx := context.Background()
				s := f.start(f.all, "google", "visual")
				tok, secret, err := f.tokens.Create(ctx, "agent", true, nil)
				if err != nil {
					t.Fatal(err)
				}
				p, err := f.m.ProbeLease(ctx, s.ID)
				if err != nil {
					t.Fatal(err)
				}
				defer p.Release()
				rctx, cancel := context.WithCancel(ctx)
				defer cancel()
				req := httptest.NewRequest(http.MethodPost, "/api/sessions/"+s.ID+"/"+route, strings.NewReader(body)).WithContext(rctx)
				req.Header.Set("Authorization", "Bearer "+secret)
				rec := httptest.NewRecorder()
				answered := make(chan struct{})
				go func() {
					defer close(answered)
					f.srv.Config.Handler.ServeHTTP(rec, req)
				}()
				select {
				case <-p.Ctx.Done():
				case <-time.After(5 * time.Second):
					t.Fatal("it didn't cancel the look")
				}
				select {
				case <-answered:
					t.Fatalf("it didn't wait: %d %s", rec.Code, rec.Body)
				case <-time.After(50 * time.Millisecond):
				}
				if f.lastInput() != "" || len(f.chosen()) != 0 {
					t.Fatalf("with the look under way, the browser got %q, %q", f.lastInput(), f.chosen())
				}
				over := make(chan error, 1)
				switch how {
				case "nothing":
					p.Release()
				case "revoked":
					if err := f.tokens.Revoke(ctx, tok.ID); err != nil {
						t.Fatal(err)
					}
					f.m.DisconnectToken(tok.ID)
				case "a handoff":
					go func() { _, err := f.m.SetNeedsHelp(s.ID, true); over <- err }()
				case "a stop":
					go func() { _, err := f.m.Stop(ctx, s.ID); over <- err }()
				case "the caller goes":
					cancel()
				}
				select {
				case <-answered:
				case <-time.After(5 * time.Second):
					t.Fatal("it goes on")
				}
				if want.words != "" && rec.Body.String() != `{"error":"`+want.words+`"}`+"\n" || rec.Code/100 != want.code/100 || (want.words != "" && rec.Code != want.code) {
					t.Errorf("answered %d %s, want %d %s", rec.Code, rec.Body, want.code, want.words)
				}
				if sent := f.lastInput() != "" || len(f.chosen()) != 0; sent != (how == "nothing") {
					t.Errorf("the browser got %q, %q", f.lastInput(), f.chosen())
				}
				if how != "nothing" {
					for _, a := range f.m.Activity(s.ID) {
						if a.Agent == "agent" {
							t.Errorf("logged %+v", a)
						}
					}
				}
				p.Release()
				if how == "a handoff" || how == "a stop" {
					select {
					case err := <-over:
						if err != nil {
							t.Error(err)
						}
					case <-time.After(5 * time.Second):
						t.Fatalf("%s goes on", how)
					}
				}
			})
		}
	}
}

// What each reason that an input couldn't start answers.
func TestWhatARefusedInputAnswers(t *testing.T) {
	const person = "a person has this browser (live view or a handoff); wait until they hand it back"
	f := newHandlerFixture(t)
	for _, c := range []struct {
		err   error
		code  int
		words string
	}{
		{sessions.ErrRevoked, http.StatusUnauthorized, sessions.ErrRevoked.Error()},
		{sessions.ErrNotRunning, http.StatusConflict, "the session isn't running"},
		{sessions.ErrStopping, http.StatusConflict, "the browser is stopping"},
		{sessions.ErrHumanDriving, http.StatusConflict, person},
		{sessions.ErrHandedOver, http.StatusConflict, person},
		{sessions.ErrTookControl, http.StatusConflict, person},
		{sessions.ErrPersonHadIt, http.StatusConflict, sessions.ErrPersonHadIt.Error()},
		{sessions.ErrInputBusy, http.StatusConflict, "another input is still running in this browser; wait for it to finish, then send this one"},
		{errors.New("the database is locked"), http.StatusInternalServerError, ""},
	} {
		rec := httptest.NewRecorder()
		f.api.inputRefused(rec, httptest.NewRequest(http.MethodPost, "/", nil), c.err)
		if rec.Code != c.code || (c.words != "" && rec.Body.String() != `{"error":"`+c.words+`"}`+"\n") || strings.Contains(rec.Body.String(), "database") {
			t.Errorf("%v: %d %s", c.err, rec.Code, rec.Body)
		}
	}
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	rec := httptest.NewRecorder()
	f.api.inputRefused(rec, httptest.NewRequest(http.MethodPost, "/", nil).WithContext(gone), gone.Err())
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "the caller went away before the input began") {
		t.Errorf("the caller gone: %d %s", rec.Code, rec.Body)
	}
}
