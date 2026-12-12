package api

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func padBodyTo(t *testing.T, prefix string, size int) string {
	t.Helper()
	if len(prefix) > size {
		t.Fatalf("prefix length %d exceeds target size %d", len(prefix), size)
	}
	return prefix + strings.Repeat(" ", size-len(prefix))
}

func strPtr(s string) *string { return &s }

func (f *fixture) postOptional(token, path string, body *string) (int, map[string]string) {
	f.t.Helper()
	var rd io.Reader
	if body != nil {
		rd = strings.NewReader(*body)
	}
	req, err := http.NewRequest(http.MethodPost, f.srv.URL+path, rd)
	if err != nil {
		f.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	var out map[string]string
	if err := json.Unmarshal(raw, &out); err != nil {
		f.t.Fatalf("POST %s: %d %s", path, resp.StatusCode, raw)
	}
	return resp.StatusCode, out
}

func (f *fixture) methodCount() int {
	f.b.mu.Lock()
	defer f.b.mu.Unlock()
	return len(f.b.methods)
}

func (f *fixture) treeGetCount() int {
	f.b.mu.Lock()
	defer f.b.mu.Unlock()
	return f.b.treeGets
}

func TestOptionalJSONDecodingPageTools(t *testing.T) {
	f := newFixture(t)
	apiSess := f.start(f.all, "google", "api")

	t.Run("snapshot", func(t *testing.T) {
		path := "/api/sessions/" + apiSess.ID + "/snapshot"
		cases := []struct {
			name            string
			path            string
			body            *string
			wantStatus      int
			wantErr         string
			wantErrPrefix   string
			wantErrContains string
			wantRanCDP      bool
		}{
			{
				name:            "absent body",
				path:            path,
				body:            nil,
				wantStatus:      http.StatusBadGateway,
				wantErrPrefix:   "the browser refused: <untrusted-content-",
				wantErrContains: "No target with given id found",
				wantRanCDP:      true,
			},
			{
				name:            "empty body",
				path:            path,
				body:            strPtr(""),
				wantStatus:      http.StatusBadGateway,
				wantErrPrefix:   "the browser refused: <untrusted-content-",
				wantErrContains: "No target with given id found",
				wantRanCDP:      true,
			},
			{
				name:            "whitespace-only body",
				path:            path,
				body:            strPtr(" \t\r\n "),
				wantStatus:      http.StatusBadGateway,
				wantErrPrefix:   "the browser refused: <untrusted-content-",
				wantErrContains: "No target with given id found",
				wantRanCDP:      true,
			},
			{
				name:            "valid JSON",
				path:            path,
				body:            strPtr(`{"max_chars": 0}`),
				wantStatus:      http.StatusBadGateway,
				wantErrPrefix:   "the browser refused: <untrusted-content-",
				wantErrContains: "No target with given id found",
				wantRanCDP:      true,
			},
			{
				name:       "valid JSON reaches tool validation",
				path:       path,
				body:       strPtr(`{"max_chars": -1}`),
				wantStatus: http.StatusBadRequest,
				wantErr:    "max_chars: want 0 to 20000",
				wantRanCDP: false,
			},
			{
				name:       "malformed JSON",
				path:       path,
				body:       strPtr(`{`),
				wantStatus: http.StatusBadRequest,
				wantErr:    "bad JSON: unexpected EOF",
				wantRanCDP: false,
			},
			{
				name:       "unknown field",
				path:       path,
				body:       strPtr(`{"unknown": 1}`),
				wantStatus: http.StatusBadRequest,
				wantErr:    `bad JSON: json: unknown field "unknown"`,
				wantRanCDP: false,
			},
			{
				name:       "trailing value after valid JSON",
				path:       path,
				body:       strPtr(`{}{}`),
				wantStatus: http.StatusBadRequest,
				wantErr:    "bad JSON: more after the JSON value",
				wantRanCDP: false,
			},
			{
				name:            "exact 64 KiB",
				path:            path,
				body:            strPtr(padBodyTo(t, `{"max_chars": 0}`, 64<<10)),
				wantStatus:      http.StatusBadGateway,
				wantErrPrefix:   "the browser refused: <untrusted-content-",
				wantErrContains: "No target with given id found",
				wantRanCDP:      true,
			},
			{
				name:       "exact 64 KiB reaches tool validation",
				path:       path,
				body:       strPtr(padBodyTo(t, `{"max_chars": -1}`, 64<<10)),
				wantStatus: http.StatusBadRequest,
				wantErr:    "max_chars: want 0 to 20000",
				wantRanCDP: false,
			},
			{
				name:       "one byte over 64 KiB",
				path:       path,
				body:       strPtr(padBodyTo(t, `{"max_chars": 0}`, (64<<10)+1)),
				wantStatus: http.StatusBadRequest,
				wantErr:    "body too large",
				wantRanCDP: false,
			},
			{
				name:       "one byte over 64 KiB whitespace only",
				path:       path,
				body:       strPtr(strings.Repeat(" ", (64<<10)+1)),
				wantStatus: http.StatusBadRequest,
				wantErr:    "body too large",
				wantRanCDP: false,
			},
			{
				name:       "missing session checked before malformed body",
				path:       "/api/sessions/nope/snapshot",
				body:       strPtr(`{`),
				wantStatus: http.StatusNotFound,
				wantErr:    "no such session",
				wantRanCDP: false,
			},
			{
				name:       "missing session checked before oversized body",
				path:       "/api/sessions/nope/snapshot",
				body:       strPtr(padBodyTo(t, `{}`, (64<<10)+1)),
				wantStatus: http.StatusNotFound,
				wantErr:    "no such session",
				wantRanCDP: false,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				before := f.methodCount()
				status, out := f.postOptional(f.all, tc.path, tc.body)
				ranCDP := f.methodCount() > before
				if status != tc.wantStatus {
					t.Fatalf("status = %d, want %d (body %v)", status, tc.wantStatus, out)
				}
				if tc.wantErr != "" && out["error"] != tc.wantErr {
					t.Errorf("error = %q, want %q", out["error"], tc.wantErr)
				}
				if tc.wantErrPrefix != "" && !strings.HasPrefix(out["error"], tc.wantErrPrefix) {
					t.Errorf("error = %q, want prefix %q", out["error"], tc.wantErrPrefix)
				}
				if tc.wantErrContains != "" && !strings.Contains(out["error"], tc.wantErrContains) {
					t.Errorf("error = %q, want substring %q", out["error"], tc.wantErrContains)
				}
				if ranCDP != tc.wantRanCDP {
					t.Errorf("ranCDP = %v, want %v", ranCDP, tc.wantRanCDP)
				}
			})
		}
	})

	t.Run("act", func(t *testing.T) {
		path := "/api/sessions/" + apiSess.ID + "/act"
		validAct := `{"steps": [{"action": "press", "keys": "Enter"}]}`
		cases := []struct {
			name            string
			path            string
			body            *string
			wantStatus      int
			wantErr         string
			wantErrPrefix   string
			wantErrContains string
			wantRanCDP      bool
		}{
			{
				name:       "absent body",
				path:       path,
				body:       nil,
				wantStatus: http.StatusBadRequest,
				wantErr:    "steps: want 1 to 20",
				wantRanCDP: false,
			},
			{
				name:       "empty body",
				path:       path,
				body:       strPtr(""),
				wantStatus: http.StatusBadRequest,
				wantErr:    "steps: want 1 to 20",
				wantRanCDP: false,
			},
			{
				name:       "whitespace-only body",
				path:       path,
				body:       strPtr(" \t\r\n "),
				wantStatus: http.StatusBadRequest,
				wantErr:    "steps: want 1 to 20",
				wantRanCDP: false,
			},
			{
				name:            "valid JSON",
				path:            path,
				body:            strPtr(validAct),
				wantStatus:      http.StatusBadGateway,
				wantErrPrefix:   "the browser refused: <untrusted-content-",
				wantErrContains: "No target with given id found",
				wantRanCDP:      true,
			},
			{
				name:       "malformed JSON",
				path:       path,
				body:       strPtr(`{`),
				wantStatus: http.StatusBadRequest,
				wantErr:    "bad JSON: unexpected EOF",
				wantRanCDP: false,
			},
			{
				name:       "unknown field",
				path:       path,
				body:       strPtr(`{"unknown": 1}`),
				wantStatus: http.StatusBadRequest,
				wantErr:    `bad JSON: json: unknown field "unknown"`,
				wantRanCDP: false,
			},
			{
				name:       "trailing value after valid JSON",
				path:       path,
				body:       strPtr(`{}{}`),
				wantStatus: http.StatusBadRequest,
				wantErr:    "bad JSON: more after the JSON value",
				wantRanCDP: false,
			},
			{
				name:            "exact 64 KiB",
				path:            path,
				body:            strPtr(padBodyTo(t, validAct, 64<<10)),
				wantStatus:      http.StatusBadGateway,
				wantErrPrefix:   "the browser refused: <untrusted-content-",
				wantErrContains: "No target with given id found",
				wantRanCDP:      true,
			},
			{
				name:       "one byte over 64 KiB",
				path:       path,
				body:       strPtr(padBodyTo(t, validAct, (64<<10)+1)),
				wantStatus: http.StatusBadRequest,
				wantErr:    "body too large",
				wantRanCDP: false,
			},
			{
				name:       "missing session checked before oversized body",
				path:       "/api/sessions/nope/act",
				body:       strPtr(padBodyTo(t, validAct, (64<<10)+1)),
				wantStatus: http.StatusNotFound,
				wantErr:    "no such session",
				wantRanCDP: false,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				before := f.methodCount()
				status, out := f.postOptional(f.all, tc.path, tc.body)
				ranCDP := f.methodCount() > before
				if status != tc.wantStatus {
					t.Fatalf("status = %d, want %d (body %v)", status, tc.wantStatus, out)
				}
				if tc.wantErr != "" && out["error"] != tc.wantErr {
					t.Errorf("error = %q, want %q", out["error"], tc.wantErr)
				}
				if tc.wantErrPrefix != "" && !strings.HasPrefix(out["error"], tc.wantErrPrefix) {
					t.Errorf("error = %q, want prefix %q", out["error"], tc.wantErrPrefix)
				}
				if tc.wantErrContains != "" && !strings.Contains(out["error"], tc.wantErrContains) {
					t.Errorf("error = %q, want substring %q", out["error"], tc.wantErrContains)
				}
				if ranCDP != tc.wantRanCDP {
					t.Errorf("ranCDP = %v, want %v", ranCDP, tc.wantRanCDP)
				}
			})
		}
	})
}

func TestOptionalJSONDecodingVisualSnapshot(t *testing.T) {
	f := newFixture(t)
	visSess := f.start(f.all, "google", "visual")
	f.setTree(loginTree(onScreen), nil)
	path := "/api/sessions/" + visSess.ID + "/visual-snapshot"

	cases := []struct {
		name               string
		path               string
		body               *string
		wantStatus         int
		wantErr            string
		wantTextContains   string
		wantTextNotContain string
		wantRanTree        bool
	}{
		{
			name:             "absent body",
			path:             path,
			body:             nil,
			wantStatus:       http.StatusOK,
			wantTextContains: `textbox "Email"`,
			wantRanTree:      true,
		},
		{
			name:             "empty body",
			path:             path,
			body:             strPtr(""),
			wantStatus:       http.StatusOK,
			wantTextContains: `textbox "Email"`,
			wantRanTree:      true,
		},
		{
			name:             "whitespace-only body",
			path:             path,
			body:             strPtr(" \t\r\n "),
			wantStatus:       http.StatusOK,
			wantTextContains: `textbox "Email"`,
			wantRanTree:      true,
		},
		{
			name:               "valid JSON",
			path:               path,
			body:               strPtr(`{"max_chars": 0}`),
			wantStatus:         http.StatusOK,
			wantTextContains:   "URL: https://example.com/login",
			wantTextNotContain: "textbox",
			wantRanTree:        true,
		},
		{
			name:        "valid JSON reaches tool validation",
			path:        path,
			body:        strPtr(`{"max_chars": -1}`),
			wantStatus:  http.StatusBadRequest,
			wantErr:     "max_chars: want 0 to 20000",
			wantRanTree: false,
		},
		{
			name:        "malformed JSON",
			path:        path,
			body:        strPtr(`{`),
			wantStatus:  http.StatusBadRequest,
			wantErr:     "bad JSON: unexpected EOF",
			wantRanTree: false,
		},
		{
			name:        "unknown field",
			path:        path,
			body:        strPtr(`{"unknown": 1}`),
			wantStatus:  http.StatusBadRequest,
			wantErr:     `bad JSON: json: unknown field "unknown"`,
			wantRanTree: false,
		},
		{
			name:        "trailing value after valid JSON",
			path:        path,
			body:        strPtr(`{}{}`),
			wantStatus:  http.StatusBadRequest,
			wantErr:     "bad JSON: more after the JSON value",
			wantRanTree: false,
		},
		{
			name:               "exact 64 KiB",
			path:               path,
			body:               strPtr(padBodyTo(t, `{"max_chars": 0}`, 64<<10)),
			wantStatus:         http.StatusOK,
			wantTextContains:   "URL: https://example.com/login",
			wantTextNotContain: "textbox",
			wantRanTree:        true,
		},
		{
			name:        "one byte over 64 KiB",
			path:        path,
			body:        strPtr(padBodyTo(t, `{"max_chars": 0}`, (64<<10)+1)),
			wantStatus:  http.StatusBadRequest,
			wantErr:     "body too large",
			wantRanTree: false,
		},
		{
			name:        "one byte over 64 KiB whitespace only",
			path:        path,
			body:        strPtr(strings.Repeat(" ", (64<<10)+1)),
			wantStatus:  http.StatusBadRequest,
			wantErr:     "body too large",
			wantRanTree: false,
		},
		{
			name:        "missing session checked before malformed body",
			path:        "/api/sessions/nope/visual-snapshot",
			body:        strPtr(`{`),
			wantStatus:  http.StatusNotFound,
			wantErr:     "no such session",
			wantRanTree: false,
		},
		{
			name:        "missing session checked before oversized body",
			path:        "/api/sessions/nope/visual-snapshot",
			body:        strPtr(padBodyTo(t, `{}`, (64<<10)+1)),
			wantStatus:  http.StatusNotFound,
			wantErr:     "no such session",
			wantRanTree: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := f.treeGetCount()
			status, out := f.postOptional(f.all, tc.path, tc.body)
			ranTree := f.treeGetCount() > before
			if status != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body %v)", status, tc.wantStatus, out)
			}
			if tc.wantErr != "" && out["error"] != tc.wantErr {
				t.Errorf("error = %q, want %q", out["error"], tc.wantErr)
			}
			if tc.wantTextContains != "" && !strings.Contains(out["text"], tc.wantTextContains) {
				t.Errorf("text = %q, want substring %q", out["text"], tc.wantTextContains)
			}
			if tc.wantTextNotContain != "" && strings.Contains(out["text"], tc.wantTextNotContain) {
				t.Errorf("text = %q, must not contain %q", out["text"], tc.wantTextNotContain)
			}
			if ranTree != tc.wantRanTree {
				t.Errorf("ranTree = %v, want %v", ranTree, tc.wantRanTree)
			}
		})
	}
}
