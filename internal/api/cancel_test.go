package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCancelledRequestsWriteConflict(t *testing.T) {
	cases := []struct {
		name, method, route, body, mode string
	}{
		{"visual_snapshot", http.MethodPost, "visual-snapshot", `{}`, "visual"},
		{"page_snapshot", http.MethodPost, "snapshot", `{}`, "api"},
		{"content_markdown", http.MethodPost, "content", `{"format":"markdown"}`, "api"},
		{"content_pdf", http.MethodPost, "content", `{"format":"pdf"}`, "api"},
		{"content_screenshot_token_check", http.MethodPost, "content", `{"format":"screenshot"}`, "visual"},
		{"computer_zoom_token_check", http.MethodPost, "computer", `{"action":"zoom","x":0,"y":0,"w":10,"h":10}`, "visual"},
		{"computer_wait_token_check", http.MethodPost, "computer", `{"action":"wait","ms":0}`, "visual"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			s := f.start(f.all, "google", tc.mode)
			g := &gatedBody{r: strings.NewReader(tc.body), reading: make(chan struct{}), release: make(chan struct{})}
			reqCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req := httptest.NewRequestWithContext(reqCtx, tc.method, "/api/sessions/"+s.ID+"/"+tc.route, g)
			req.Header.Set("Authorization", "Bearer "+f.all)
			rec := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				defer close(done)
				f.srv.Config.Handler.ServeHTTP(rec, req)
			}()
			<-g.reading
			cancel()
			close(g.release)
			<-done
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "the caller went away") {
				t.Fatalf("answered %d %q, want 409 with \"the caller went away\"", rec.Code, rec.Body.String())
			}
		})
	}

	t.Run("computer_wait_cancelled_during_pause", func(t *testing.T) {
		f := newFixture(t)
		s := f.start(f.all, "google", "visual")
		reqCtx, cancel := context.WithCancel(context.Background())
		req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, "/api/sessions/"+s.ID+"/computer",
			strings.NewReader(`{"action":"wait","ms":5000}`))
		req.Header.Set("Authorization", "Bearer "+f.all)
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			f.srv.Config.Handler.ServeHTTP(rec, req)
		}()
		time.AfterFunc(25*time.Millisecond, cancel)
		<-done
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "the caller went away") {
			t.Fatalf("answered %d %q, want 409 with \"the caller went away\"", rec.Code, rec.Body.String())
		}
	})
}
