package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Oni-giri/browser-pier/internal/api"
	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/db"
	"github.com/Oni-giri/browser-pier/internal/files"
	"github.com/Oni-giri/browser-pier/internal/handoff"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
	"github.com/Oni-giri/browser-pier/internal/sessions/sessionstest"
	"github.com/Oni-giri/browser-pier/internal/settings"
	"github.com/Oni-giri/browser-pier/internal/ui"
)

func testHandler(t *testing.T) http.Handler {
	t.Helper()
	h, _, _ := testServer(t)
	return h
}

// testServer is the whole handler, with its admin account and tokens.
func testServer(t *testing.T) (http.Handler, *auth.Admin, *auth.Tokens) {
	t.Helper()
	d, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	log := slog.New(slog.DiscardHandler)
	admin, err := auth.NewAdmin(context.Background(), d, "the-admin-password", log)
	if err != nil {
		t.Fatal(err)
	}
	tokens := auth.NewTokens(d)
	web := auth.NewWeb(admin, tokens, log, auth.WebOptions{CookieSecure: "auto"})
	dir, err := os.MkdirTemp("", "bp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	mgr, err := sessions.NewManager(d, sessionstest.New(dir), sessions.Layout{DataDir: dir, HostDataDir: dir, UID: os.Getuid(), GID: os.Getgid()}, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	app := ui.New(mgr, web, handoff.New(d, mgr, log), settings.New(d), log, ui.Options{})
	return newHandler(web, api.New(mgr, web, files.New(mgr.Layout().FilesDir, 0, os.Getuid(), os.Getgid()), log, ""), nil, nil, app, log), admin, tokens
}

func TestHealthz(t *testing.T) {
	h := testHandler(t)
	for _, tc := range []struct {
		method, path string
		code         int
	}{
		{http.MethodGet, "/healthz", http.StatusOK},
		{http.MethodHead, "/healthz", http.StatusOK},
		{http.MethodPost, "/healthz", http.StatusMethodNotAllowed},
		{http.MethodGet, "/nope", http.StatusNotFound},
		{http.MethodGet, "/", http.StatusSeeOther}, // to the sign-in page
		{http.MethodGet, "/login", http.StatusOK},
		{http.MethodGet, "/api/profiles", http.StatusUnauthorized}, // no token
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != tc.code {
			t.Errorf("%s %s = %d, want %d", tc.method, tc.path, rec.Code, tc.code)
		}
	}
}

// Over plain HTTP on any address but localhost (a LAN or Tailscale IP),
// browsers send no Sec-Fetch-Site, so the cross-origin check compares Origin
// with Host. The sign-in page must let its form post carry its origin.
func TestSignInOverPlainHTTP(t *testing.T) {
	h := testHandler(t)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://100.64.0.7:7436/login", nil))
	if p := rec.Header().Get("Referrer-Policy"); p != "same-origin" {
		t.Errorf("Referrer-Policy = %q, want same-origin", p)
	}
	if strings.Contains(rec.Body.String(), "no-referrer") {
		t.Error("the sign-in page sets no-referrer, under which its form posts Origin: null")
	}

	for _, tc := range []struct {
		origin string
		code   int
	}{
		{"http://100.64.0.7:7436", http.StatusSeeOther},
		{"null", http.StatusForbidden},
		{"http://elsewhere.example", http.StatusForbidden},
	} {
		form := url.Values{"password": {"the-admin-password"}}.Encode()
		req := httptest.NewRequest(http.MethodPost, "http://100.64.0.7:7436/login", strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", tc.origin)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.code {
			t.Errorf("sign-in with Origin %s = %d, want %d", tc.origin, rec.Code, tc.code)
		}
	}
}

func TestServeStopsOnCancel(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, ln, testHandler(t), nil, slog.New(slog.DiscardHandler)) }()

	resp, err := http.Get("http://" + ln.Addr().String() + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "ok\n" {
		t.Fatalf("healthz = %d %q", resp.StatusCode, body)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return after cancel")
	}
}

// Shutting down ends every request's context: a long-poll answers then,
// rather than hold the shutdown past its time and run on while the
// handoffs and the database close.
func TestServeEndsRequestsAsItShutsDown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	ended := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
			close(ended)
		case <-time.After(time.Minute):
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, ln, h, nil, slog.New(slog.DiscardHandler)) }()
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String() + "/api/handoffs/x?wait=900")
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-started
	cancel()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the long-poll's context didn't end as shutdown began")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return")
	}
}

func TestDefaultBrowserImage(t *testing.T) {
	for version, want := range map[string]string{
		"v1.2.3":              "ghcr.io/oni-giri/browser-pier-chromium:1.2.3",
		"v1.2.3-4-gabcdef0":   "ghcr.io/oni-giri/browser-pier-chromium:edge",
		"dev":                 "ghcr.io/oni-giri/browser-pier-chromium:edge",
		"abcdef0-dirty":       "ghcr.io/oni-giri/browser-pier-chromium:edge",
		"v1.2.3\nevil:latest": "ghcr.io/oni-giri/browser-pier-chromium:edge",
	} {
		if got := defaultBrowserImage(version); got != want {
			t.Errorf("defaultBrowserImage(%q) = %q, want %q", version, got, want)
		}
	}
}

func TestBrowserUser(t *testing.T) {
	if u, g := browserUser(1001, 1002); u != 1001 || g != 1002 {
		t.Errorf("browserUser(1001, 1002) = %d, %d", u, g)
	}
	if u, g := browserUser(0, 0); u != 1000 || g != 1000 {
		t.Errorf("browserUser(0, 0) = %d, %d; Chromium can't run as root", u, g)
	}
}

func TestInstanceIDIsKept(t *testing.T) {
	dir := t.TempDir()
	a, err := instanceID(dir)
	if err != nil || len(a) != 16 {
		t.Fatalf("instanceID = %q, %v", a, err)
	}
	if b, _ := instanceID(dir); b != a {
		t.Fatalf("second call gave %q, want %q", b, a)
	}
	if c, _ := instanceID(t.TempDir()); c == a {
		t.Fatal("two data dirs share an instance ID")
	}
}

func TestParseMeminfo(t *testing.T) {
	n, err := parseMeminfo("MemTotal:       16303512 kB\nMemFree:  1 kB\n", "MemTotal")
	if err != nil || n != 16303512*1024 {
		t.Fatalf("parseMeminfo = %d, %v", n, err)
	}
	if n, err := parseMeminfo("MemTotal: 1 kB\nMemAvailable:  2048 kB\n", "MemAvailable"); n != 2<<20 || err != nil {
		t.Fatalf("MemAvailable = %d, %v", n, err)
	}
	if _, err := parseMeminfo("nothing", "MemTotal"); err == nil {
		t.Fatal("want an error")
	}
	if n, err := hostMemory(); err != nil || n <= 0 {
		t.Fatalf("hostMemory = %d, %v", n, err)
	}
}

func TestPrivateDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	privateDir(slog.New(slog.DiscardHandler), dir)
	if info, _ := os.Stat(dir); info.Mode().Perm() != 0o700 {
		t.Fatalf("mode %v", info.Mode().Perm())
	}
}

func TestLocalFree(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	if localFree() == nil {
		t.Fatal("no free memory for a local daemon")
	}
	t.Setenv("DOCKER_HOST", "tcp://elsewhere:2375")
	if localFree() != nil {
		t.Fatal("this host's free memory used for a remote daemon")
	}
}

// Two-step sign-in changes nothing for agents: a token still works on the
// API, CDP and MCP, and the admin cookie still doesn't (PROJ-162).
func TestAgentsUnaffectedByTwoStep(t *testing.T) {
	h, admin, tokens := testServer(t)
	ctx := context.Background()
	secret := auth.NewTOTPSecret()
	if _, _, err := admin.EnableTwoStep(ctx, secret, auth.TOTPCode(secret, time.Now()), ""); err != nil {
		t.Fatal(err)
	}
	_, token, err := tokens.Create(ctx, "agent", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	cookie, _, err := admin.NewSession(ctx, false, "")
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string, header ...string) int {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		for i := 0; i+1 < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	mcpInit := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	mcpHeaders := []string{"Content-Type", "application/json", "Accept", "application/json, text/event-stream"}
	if code := call(http.MethodGet, "/api/profiles", "", "Authorization", "Bearer "+token); code != http.StatusOK {
		t.Fatalf("API with a token: %d", code)
	}
	if code := call(http.MethodPost, "/mcp", mcpInit, append(mcpHeaders, "Authorization", "Bearer "+token)...); code != http.StatusOK {
		t.Fatalf("MCP with a token: %d", code)
	}
	// CDP for a profile that doesn't exist: the token is accepted (404), not refused (401).
	if code := call(http.MethodGet, "/cdp/nope/json/version", "", "Authorization", "Bearer "+token); code == http.StatusUnauthorized {
		t.Fatalf("CDP with a token: %d", code)
	}
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/profiles", ""}, {http.MethodGet, "/cdp/nope/json/version", ""}, {http.MethodPost, "/mcp", mcpInit},
	} {
		if code := call(c.method, c.path, c.body, append(mcpHeaders, "Cookie", auth.CookieName+"="+cookie)...); code != http.StatusUnauthorized {
			t.Errorf("%s with the admin cookie: %d, want 401", c.path, code)
		}
	}
}

func TestShutdownStopsImportBrowsers(t *testing.T) {
	for _, stopAll := range []bool{false, true} {
		name := "stopImports"
		if stopAll {
			name = "stopBrowsers"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			d, err := db.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = d.Close() })
			dir, err := os.MkdirTemp("", "bp")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			log := slog.New(slog.DiscardHandler)
			mgr, err := sessions.NewManager(d, sessionstest.New(dir), sessions.Layout{DataDir: dir, HostDataDir: dir, UID: os.Getuid(), GID: os.Getgid()}, log)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(mgr.Close)

			inImport := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				p := profiles.New("seeded")
				done <- mgr.RunImport(ctx, p.Name, &p, func(ictx context.Context, _ string) error {
					close(inImport)
					<-ictx.Done()
					return ictx.Err()
				})
			}()
			<-inImport
			if len(mgr.List()) != 0 || mgr.ImportingCount() != 1 {
				t.Fatalf("List=%d, ImportingCount=%d; want 0, 1", len(mgr.List()), mgr.ImportingCount())
			}
			if stopAll {
				stopBrowsers(mgr, log)
			} else {
				stopImports(mgr, log)
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("expected canceled import error")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("import did not stop on shutdown")
			}
			if mgr.ImportingCount() != 0 {
				t.Fatalf("ImportingCount = %d after shutdown, want 0", mgr.ImportingCount())
			}
		})
	}
}

func TestNoAgentOrMCPRouteImportsCookies(t *testing.T) {
	h, _, tokens := testServer(t)
	ctx := context.Background()
	_, token, err := tokens.Create(ctx, "agent", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/api/profiles/import-cookies"},
		{http.MethodPost, "/api/profiles/import"},
		{http.MethodPost, "/api/cookies"},
		{http.MethodPost, "/api/profiles/google/cookies"},
		{http.MethodPost, "/api/profiles/google/import-cookies"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s = %d, want 404/405", tc.method, tc.path, rec.Code)
		}
	}

	// Verify no MCP tool imports cookies.
	mcpInit := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(mcpInit))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("MCP initialize = %d: %s", rec.Code, rec.Body.String())
	}
	sid := rec.Header().Get("Mcp-Session-Id")
	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("MCP tools/list = %d: %s", rec.Code, rec.Body.String())
	}
	low := strings.ToLower(rec.Body.String())
	if strings.Contains(low, "import_cookie") || strings.Contains(low, "import-cookie") || strings.Contains(low, "seed_profile") {
		t.Fatalf("unexpected MCP cookie import tool in tools/list: %s", rec.Body.String())
	}
}

type bearerTransport struct {
	token string
}

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

// TestMCPWaitForHandoffOverHTTPGetsErrorAtShutdown (#278): a real MCP
// client waiting on wait_for_handoff over POST /mcp receives a tool error
// saying BrowserPier is shutting down, rather than an empty 200 flushed
// when the HTTP request context cancels before the tool returns.
func TestMCPWaitForHandoffOverHTTPGetsErrorAtShutdown(t *testing.T) {
	d, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	log := slog.New(slog.DiscardHandler)
	admin, err := auth.NewAdmin(context.Background(), d, "the-admin-password", log)
	if err != nil {
		t.Fatal(err)
	}
	tokens := auth.NewTokens(d)
	_, token, err := tokens.Create(context.Background(), "claude", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	web := auth.NewWeb(admin, tokens, log, auth.WebOptions{CookieSecure: "auto"})
	dir, err := os.MkdirTemp("", "bp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	mgr, err := sessions.NewManager(d, sessionstest.New(dir), sessions.Layout{DataDir: dir, HostDataDir: dir, UID: os.Getuid(), GID: os.Getgid()}, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	if _, err := mgr.Profiles().Create(context.Background(), profiles.New("google")); err != nil {
		t.Fatal(err)
	}
	sess, _, err := mgr.Start(context.Background(), "google", "")
	if err != nil {
		t.Fatal(err)
	}
	handoffs := handoff.New(d, mgr, log)
	t.Cleanup(handoffs.Close)
	h, _, err := handoffs.Create(context.Background(), sess.ID, "claude", handoff.Captcha, "", "")
	if err != nil {
		t.Fatal(err)
	}
	agentAPI := api.New(mgr, web, files.New(mgr.Layout().FilesDir, 0, os.Getuid(), os.Getgid()), log, "")
	agentAPI.SetHandoffs(handoffs)
	baseHandler := newHandler(web, agentAPI, nil, nil, nil, log)
	waitEntered := make(chan struct{})
	var markWait sync.Once
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/mcp" && r.Body != nil {
			body, err := io.ReadAll(r.Body)
			_ = r.Body.Close()
			if err == nil {
				r.Body = io.NopCloser(bytes.NewReader(body))
				if bytes.Contains(body, []byte("wait_for_handoff")) {
					markWait.Do(func() { close(waitEntered) })
				}
			}
		}
		baseHandler.ServeHTTP(w, r)
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srvCtx, stopSrv := context.WithCancel(context.Background())
	srvDone := make(chan error, 1)
	go func() { srvDone <- serve(srvCtx, ln, handler, handoffs.Close, log) }()

	client := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := client.Connect(context.Background(), &sdk.StreamableClientTransport{
		Endpoint:   "http://" + ln.Addr().String() + "/mcp",
		HTTPClient: &http.Client{Transport: bearerTransport{token: token}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.Close() }()

	type callOut struct {
		res *sdk.CallToolResult
		err error
	}
	called := make(chan callOut, 1)
	go func() {
		res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{
			Name:      "wait_for_handoff",
			Arguments: map[string]any{"handoff_id": h.ID},
		})
		called <- callOut{res, err}
	}()

	// Wait deterministically for the wait_for_handoff POST /mcp request to
	// enter the server before triggering shutdown.
	select {
	case <-waitEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("wait_for_handoff request never reached /mcp")
	}
	stopSrv()

	select {
	case out := <-called:
		if out.err != nil {
			t.Fatalf("CallTool over /mcp failed with transport/protocol error: %v", out.err)
		}
		if out.res == nil || !out.res.IsError {
			t.Fatalf("CallTool result = %+v, want IsError=true", out.res)
		}
		var sb strings.Builder
		for _, c := range out.res.Content {
			if tc, ok := c.(*sdk.TextContent); ok {
				sb.WriteString(tc.Text)
			}
		}
		if !strings.Contains(strings.ToLower(sb.String()), "shutting down") {
			t.Fatalf("tool error = %q, want 'shutting down'", sb.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("CallTool hung across shutdown")
	}

	select {
	case err := <-srvDone:
		if err != nil {
			t.Fatalf("serve returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not finish shutdown")
	}
}

// TestMCPWaitForEventOverHTTPGetsErrorAtShutdown (#278, #281): a real MCP
// client waiting on wait_for_event over POST /mcp receives a tool error saying
// BrowserPier is shutting down (preserving its cursor), rather than an empty
// 200 flushed when the HTTP request context cancels before the tool returns.
func TestMCPWaitForEventOverHTTPGetsErrorAtShutdown(t *testing.T) {
	d, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	log := slog.New(slog.DiscardHandler)
	admin, err := auth.NewAdmin(context.Background(), d, "the-admin-password", log)
	if err != nil {
		t.Fatal(err)
	}
	tokens := auth.NewTokens(d)
	_, token, err := tokens.Create(context.Background(), "claude", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	web := auth.NewWeb(admin, tokens, log, auth.WebOptions{CookieSecure: "auto"})
	dir, err := os.MkdirTemp("", "bp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	mgr, err := sessions.NewManager(d, sessionstest.New(dir), sessions.Layout{DataDir: dir, HostDataDir: dir, UID: os.Getuid(), GID: os.Getgid()}, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	if _, err := mgr.Profiles().Create(context.Background(), profiles.New("google")); err != nil {
		t.Fatal(err)
	}
	sess, _, err := mgr.Start(context.Background(), "google", "")
	if err != nil {
		t.Fatal(err)
	}
	handoffs := handoff.New(d, mgr, log)
	t.Cleanup(handoffs.Close)
	agentAPI := api.New(mgr, web, files.New(mgr.Layout().FilesDir, 0, os.Getuid(), os.Getgid()), log, "")
	agentAPI.SetHandoffs(handoffs)
	baseHandler := newHandler(web, agentAPI, nil, nil, nil, log)
	waitEntered := make(chan struct{})
	var markWait sync.Once
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/mcp" && r.Body != nil {
			body, err := io.ReadAll(r.Body)
			_ = r.Body.Close()
			if err == nil {
				r.Body = io.NopCloser(bytes.NewReader(body))
				if bytes.Contains(body, []byte("wait_for_event")) {
					markWait.Do(func() { close(waitEntered) })
				}
			}
		}
		baseHandler.ServeHTTP(w, r)
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srvCtx, stopSrv := context.WithCancel(context.Background())
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- serve(srvCtx, ln, handler, func() {
			handoffs.Close()
			mgr.CloseWatches()
		}, log)
	}()

	client := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := client.Connect(context.Background(), &sdk.StreamableClientTransport{
		Endpoint:   "http://" + ln.Addr().String() + "/mcp",
		HTTPClient: &http.Client{Transport: bearerTransport{token: token}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.Close() }()

	type callOut struct {
		res *sdk.CallToolResult
		err error
	}
	called := make(chan callOut, 1)
	go func() {
		res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{
			Name:      "wait_for_event",
			Arguments: map[string]any{"session_id": sess.ID, "after": 0, "wait_seconds": 60},
		})
		called <- callOut{res, err}
	}()

	select {
	case <-waitEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("wait_for_event request never reached /mcp")
	}
	stopSrv()

	select {
	case out := <-called:
		if out.err != nil {
			t.Fatalf("CallTool over /mcp failed with transport/protocol error: %v", out.err)
		}
		if out.res == nil || !out.res.IsError {
			t.Fatalf("CallTool result = %+v, want IsError=true", out.res)
		}
		var sb strings.Builder
		for _, c := range out.res.Content {
			if tc, ok := c.(*sdk.TextContent); ok {
				sb.WriteString(tc.Text)
			}
		}
		got := sb.String()
		if !strings.Contains(strings.ToLower(got), "shutting down") || !strings.Contains(got, "after=0") {
			t.Fatalf("tool error = %q, want 'shutting down' and 'after=0'", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("CallTool hung across shutdown")
	}

	select {
	case err := <-srvDone:
		if err != nil {
			t.Fatalf("serve returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not finish shutdown")
	}
}
