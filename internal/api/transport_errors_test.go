package api

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestControlSocketErrorsHideHostPaths(t *testing.T) {
	checkNoLeak := func(t *testing.T, dataDir, s string) {
		t.Helper()
		if strings.Contains(s, "control.sock") || (dataDir != "" && strings.Contains(s, dataDir)) {
			t.Fatalf("response exposed host socket path: %q (dataDir=%q)", s, dataDir)
		}
	}

	visualCases := []struct {
		name, method, path, body string
		wantStatus               int
		shotHeader               bool
	}{
		{"screenshot", http.MethodGet, "/api/sessions/%s/screenshot", "", http.StatusBadGateway, false},
		{"click", http.MethodPost, "/api/sessions/%s/click", `{"x":1,"y":2}`, http.StatusBadGateway, false},
		{"computer_zoom", http.MethodPost, "/api/sessions/%s/computer", `{"action":"zoom","x":0,"y":0,"w":10,"h":10}`, http.StatusBadGateway, false},
		{"computer_wait_screenshot", http.MethodPost, "/api/sessions/%s/computer", `{"action":"wait","ms":0,"screenshot":true}`, http.StatusNoContent, true},
		{"list_choosers", http.MethodGet, "/api/sessions/%s/chooser", "", http.StatusBadGateway, false},
		{"choose", http.MethodPost, "/api/sessions/%s/chooser", `{"id":"c1","cancel":true}`, http.StatusBadGateway, false},
		{"visual_snapshot", http.MethodPost, "/api/sessions/%s/visual-snapshot", `{}`, http.StatusBadGateway, false},
	}
	for _, tc := range visualCases {
		t.Run("visual/"+tc.name, func(t *testing.T) {
			f := newFixture(t)
			s := f.start(f.all, "google", "visual")
			sock := f.m.Layout().ControlSocket(s.Profile)
			if err := os.Remove(sock); err != nil {
				t.Fatal(err)
			}
			var body *strings.Reader
			if tc.body != "" {
				body = strings.NewReader(tc.body)
			} else {
				body = strings.NewReader("")
			}
			req := httptest.NewRequest(tc.method, strings.ReplaceAll(tc.path, "%s", s.ID), body)
			req.Header.Set("Authorization", "Bearer "+f.all)
			rec := httptest.NewRecorder()
			f.srv.Config.Handler.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status %d, want %d (body=%q, header=%q)", rec.Code, tc.wantStatus, rec.Body.String(), rec.Header().Get("X-Screenshot-Error"))
			}
			if tc.shotHeader {
				h := rec.Header().Get("X-Screenshot-Error")
				if h != "couldn't reach the browser" {
					t.Fatalf("X-Screenshot-Error = %q, want %q", h, "couldn't reach the browser")
				}
				checkNoLeak(t, f.m.Layout().DataDir, h)
			} else {
				if !strings.Contains(rec.Body.String(), "couldn't reach the browser") {
					t.Fatalf("body = %q, want \"couldn't reach the browser\"", rec.Body.String())
				}
				checkNoLeak(t, f.m.Layout().DataDir, rec.Body.String())
			}
		})
	}

	apiCases := []struct {
		name, method, path, body string
	}{
		{"page_snapshot", http.MethodPost, "/api/sessions/%s/snapshot", `{}`},
		{"cdp_json_version", http.MethodGet, "/cdp/google/json/version", ""},
	}
	for _, tc := range apiCases {
		t.Run("api/"+tc.name, func(t *testing.T) {
			f := newFixture(t)
			s := f.start(f.all, "google", "api")
			sock := f.m.Layout().ControlSocket(s.Profile)
			if err := os.Remove(sock); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(tc.method, strings.ReplaceAll(tc.path, "%s", s.ID), strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+f.all)
			rec := httptest.NewRecorder()
			f.srv.Config.Handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("status %d, want 502 (body=%q)", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "couldn't reach the browser") {
				t.Fatalf("body = %q, want \"couldn't reach the browser\"", rec.Body.String())
			}
			checkNoLeak(t, f.m.Layout().DataDir, rec.Body.String())
		})
	}
}

func TestControlSocketCallerDisconnectReturnsConflict(t *testing.T) {
	cases := []struct {
		name, method, path, body string
		wantStatus               int
		shotHeader               bool
	}{
		{"actNoted", http.MethodPost, "/api/sessions/%s/click", `{"x":1,"y":2}`, http.StatusConflict, false},
		{"choose", http.MethodPost, "/api/sessions/%s/chooser", `{"id":"c1","cancel":true}`, http.StatusConflict, false},
		{"listChoosers", http.MethodGet, "/api/sessions/%s/chooser", "", http.StatusConflict, false},
		{"sendScreenshot", http.MethodGet, "/api/sessions/%s/screenshot", "", http.StatusConflict, false},
		{"zoom", http.MethodPost, "/api/sessions/%s/computer", `{"action":"zoom","x":0,"y":0,"w":10,"h":10}`, http.StatusConflict, false},
		{"doneWith_screenshot", http.MethodPost, "/api/sessions/%s/computer", `{"action":"wait","ms":0,"screenshot":true}`, http.StatusNoContent, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			s := f.start(f.all, "google", "visual")
			sock := f.m.Layout().ControlSocket(s.Profile)
			if err := os.Remove(sock); err != nil {
				t.Fatal(err)
			}
			reached := make(chan struct{}, 1)
			ln, err := net.Listen("unix", sock)
			if err != nil {
				t.Fatal(err)
			}
			srv := &http.Server{Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				select {
				case reached <- struct{}{}:
				default:
				}
				<-r.Context().Done()
			})}
			go func() { _ = srv.Serve(ln) }()
			t.Cleanup(func() {
				_ = srv.Close()
				_ = ln.Close()
			})

			reqCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req := httptest.NewRequestWithContext(reqCtx, tc.method, strings.ReplaceAll(tc.path, "%s", s.ID), strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+f.all)
			rec := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				defer close(done)
				f.srv.Config.Handler.ServeHTTP(rec, req)
			}()
			<-reached
			cancel()
			<-done

			if rec.Code != tc.wantStatus {
				t.Fatalf("status %d, want %d (body=%q, header=%q)", rec.Code, tc.wantStatus, rec.Body.String(), rec.Header().Get("X-Screenshot-Error"))
			}
			if tc.shotHeader {
				if h := rec.Header().Get("X-Screenshot-Error"); h != "the caller went away" {
					t.Fatalf("X-Screenshot-Error = %q, want %q", h, "the caller went away")
				}
			} else if !strings.Contains(rec.Body.String(), "the caller went away") {
				t.Fatalf("body = %q, want \"the caller went away\"", rec.Body.String())
			}
		})
	}
}
