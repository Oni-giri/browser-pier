package pagetools

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Oni-giri/browser-pier/internal/cdp"
	"github.com/Oni-giri/browser-pier/internal/db"
	"github.com/Oni-giri/browser-pier/internal/debugsanitize"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
	"github.com/Oni-giri/browser-pier/internal/sessions/sessionstest"
)

type storageFakeBrowser struct {
	mu             sync.Mutex
	dials          int
	openConns      int
	methods        []string
	swBypassStates []bool

	// Frame state (optionally mutated after Eval to simulate navigation race).
	frameURL       string
	securityOrigin string
	loaderID       string
	unreachableURL string
	visibility     string
	evalSnap       jsStorageSnapshot
	cookies        []map[string]any
	swRegs         []map[string]any
	swVersions     []map[string]any
	onAfterEval    func()
	onAfterCookies func()
}

func newStorageFakeBrowser() *storageFakeBrowser {
	return &storageFakeBrowser{
		frameURL:       "https://alpha.test/app",
		securityOrigin: "https://alpha.test",
		loaderID:       "L1",
		visibility:     "visible",
		evalSnap: jsStorageSnapshot{
			Origin:        "https://alpha.test",
			SelfOrigin:    "https://alpha.test",
			Href:          "https://alpha.test/app",
			SecureContext: true,
			Local:         &jsStorageArea{Available: true},
			Session:       &jsStorageArea{Available: true},
			SWSupported:   true,
			SWChecked:     true,
		},
	}
}

func (b *storageFakeBrowser) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("POST /input/release", func(w http.ResponseWriter, r *http.Request) {
		sessionstest.AnswerLift(w, r)
	})
	mux.HandleFunc("DELETE /input/clipboard", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /cdp/json/version", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"Browser":"Chrome/156","webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/fake"}`)
	})
	mux.HandleFunc("GET /cdp/devtools/browser/fake", b.serveWS)
	return mux
}

func (b *storageFakeBrowser) serveWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(2 << 20)
	b.mu.Lock()
	b.dials++
	b.openConns++
	b.mu.Unlock()
	defer func() {
		_ = conn.CloseNow()
		b.mu.Lock()
		b.openConns--
		b.mu.Unlock()
	}()

	for {
		_, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var req struct {
			ID        int64           `json:"id"`
			SessionID string          `json:"sessionId"`
			Method    string          `json:"method"`
			Params    json.RawMessage `json:"params"`
		}
		if json.Unmarshal(data, &req) != nil {
			continue
		}
		b.mu.Lock()
		b.methods = append(b.methods, req.Method)
		frameURL := b.frameURL
		secOrig := b.securityOrigin
		loaderID := b.loaderID
		unreach := b.unreachableURL
		vis := b.visibility
		evalSnap := b.evalSnap
		cookies := slices.Clone(b.cookies)
		swRegs := slices.Clone(b.swRegs)
		swVers := slices.Clone(b.swVersions)
		onAfterEval := b.onAfterEval
		onAfterCookies := b.onAfterCookies
		b.mu.Unlock()

		var res any = map[string]any{}
		switch req.Method {
		case "Target.getTargets":
			res = map[string]any{"targetInfos": []map[string]any{
				{"targetId": "T1", "type": "page", "url": frameURL, "title": "App"},
			}}
		case "Target.attachToTarget":
			res = map[string]any{"sessionId": "S1"}
		case "Page.getFrameTree":
			res = map[string]any{"frameTree": map[string]any{
				"frame": map[string]any{
					"id":             "F1",
					"loaderId":       loaderID,
					"url":            frameURL,
					"securityOrigin": secOrig,
					"unreachableUrl": unreach,
				},
			}}
		case "Page.createIsolatedWorld":
			res = map[string]any{"executionContextId": 101}
		case "Runtime.evaluate":
			res = map[string]any{"result": map[string]any{"type": "object", "objectId": "obj-global"}}
		case "Runtime.callFunctionOn":
			var p struct {
				FunctionDeclaration string `json:"functionDeclaration"`
			}
			_ = json.Unmarshal(req.Params, &p)
			if strings.Contains(p.FunctionDeclaration, "visibilityState") {
				res = map[string]any{"result": map[string]any{"type": "string", "value": vis}}
			} else {
				res = map[string]any{"result": map[string]any{"type": "object", "value": evalSnap}}
				if onAfterEval != nil {
					onAfterEval()
				}
			}
		case "Network.getCookies":
			res = map[string]any{"cookies": cookies}
			if onAfterCookies != nil {
				onAfterCookies()
			}
		case "Network.setBypassServiceWorker":
			var p struct {
				Bypass bool `json:"bypass"`
			}
			if json.Unmarshal(req.Params, &p) == nil {
				b.mu.Lock()
				b.swBypassStates = append(b.swBypassStates, p.Bypass)
				b.mu.Unlock()
			}
		}

		out := map[string]any{"id": req.ID, "result": res}
		if req.SessionID != "" {
			out["sessionId"] = req.SessionID
		}
		raw, _ := json.Marshal(out)
		_ = conn.Write(r.Context(), websocket.MessageText, raw)

		if req.Method == "ServiceWorker.enable" {
			if len(swRegs) > 0 {
				ev, _ := json.Marshal(map[string]any{
					"sessionId": "S1",
					"method":    "ServiceWorker.workerRegistrationUpdated",
					"params":    map[string]any{"registrations": swRegs},
				})
				_ = conn.Write(r.Context(), websocket.MessageText, ev)
			}
			if len(swVers) > 0 {
				ev, _ := json.Marshal(map[string]any{
					"sessionId": "S1",
					"method":    "ServiceWorker.workerVersionUpdated",
					"params":    map[string]any{"versions": swVers},
				})
				_ = conn.Write(r.Context(), websocket.MessageText, ev)
			}
		}
	}
}

func (b *storageFakeBrowser) snapshotStats() (dials, open int, methods []string, swStates []bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dials, b.openConns, slices.Clone(b.methods), slices.Clone(b.swBypassStates)
}

type storageFixture struct {
	t     *testing.T
	m     *sessions.Manager
	tools *Tools
	fb    *storageFakeBrowser
	clock *fakeDebugClock
	sess  sessions.Session
	who   Caller
}

func newStorageFixture(t *testing.T, devTools bool, origins []string, allOrigins bool) *storageFixture {
	t.Helper()
	dir, err := os.MkdirTemp("", "storage")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	d, err := db.Open(context.Background(), filepath.Join(dir, "browserpier.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })

	fb := newStorageFakeBrowser()
	rt := sessionstest.New(dir)
	rt.Control = fb.handler()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	m, err := sessions.NewManager(d, rt, sessions.Layout{DataDir: dir, HostDataDir: dir, UID: os.Getuid(), GID: os.Getgid()}, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)

	p := profiles.New("web")
	p.DefaultMode = profiles.ModeAPI
	p.DevTools = devTools
	p.DevToolsOrigins = strings.Join(origins, "\n")
	p.DevToolsAllOrigins = allOrigins
	if _, err := m.Profiles().Create(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	vp := profiles.New("shot")
	vp.DefaultMode = profiles.ModeVisual
	vp.DevTools = true
	vp.DevToolsOrigins = strings.Join(origins, "\n")
	vp.DevToolsAllOrigins = allOrigins
	if _, err := m.Profiles().Create(context.Background(), vp); err != nil {
		t.Fatal(err)
	}

	s, _, err := m.Start(context.Background(), "web", profiles.ModeAPI)
	if err != nil {
		t.Fatal(err)
	}
	tools := New(m, log)
	clock := newFakeDebugClock(time.Unix(1700000000, 0))
	tools.SetDebugClock(clock.Now, clock.AfterFunc)
	return &storageFixture{
		t:     t,
		m:     m,
		tools: tools,
		fb:    fb,
		clock: clock,
		sess:  s,
		who:   Caller{TokenID: "tok-a", Agent: "agent-a"},
	}
}

func (f *storageFixture) session() sessions.Session {
	if s, ok := f.m.Live("web"); ok {
		return s
	}
	return f.sess
}

func TestStorageInputValidation(t *testing.T) {
	f := newStorageFixture(t, true, []string{"https://alpha.test"}, false)
	ctx := context.Background()
	zero, over := 0, maxStorageLimit+1

	cases := []struct {
		name string
		in   StorageIn
	}{
		{"unknown_area", StorageIn{Areas: []string{"indexeddb"}}},
		{"duplicate_area", StorageIn{Areas: []string{"cookies", "cookies"}}},
		{"empty_area", StorageIn{Areas: []string{""}}},
		{"prefix_too_long", StorageIn{Prefix: strings.Repeat("a", maxStoragePrefixBytes+1)}},
		{"prefix_control_char", StorageIn{Prefix: "ok\nbad"}},
		{"prefix_invalid_utf8", StorageIn{Prefix: string([]byte{0xff, 0xfe})}},
		{"limit_zero", StorageIn{Limit: &zero}},
		{"limit_over", StorageIn{Limit: &over}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := f.tools.Storage(ctx, f.session(), f.who, tc.in); !isStatus(err, http.StatusBadRequest) {
				t.Fatalf("%s: got %v, want 400", tc.name, err)
			}
		})
	}
	if dials, _, _, _ := f.fb.snapshotStats(); dials != 0 {
		t.Fatalf("validation dialed browser %d times", dials)
	}
}

func TestStorageAccessGates(t *testing.T) {
	ctx := context.Background()

	t.Run("visual_mode_refused_without_cdp", func(t *testing.T) {
		f := newStorageFixture(t, true, []string{"https://alpha.test"}, false)
		vs, _, err := f.m.Start(ctx, "shot", profiles.ModeVisual)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.tools.Storage(ctx, vs, f.who, StorageIn{}); !isStatus(err, http.StatusConflict) {
			t.Fatalf("Visual mode Storage: got %v, want 409", err)
		}
		if dials, _, _, _ := f.fb.snapshotStats(); dials != 0 {
			t.Fatalf("Visual mode dialed CDP %d times", dials)
		}
	})

	t.Run("devtools_disabled_ordinary_profile_refused", func(t *testing.T) {
		f := newStorageFixture(t, false, nil, false)
		if _, err := f.tools.Storage(ctx, f.session(), f.who, StorageIn{}); !isStatus(err, http.StatusForbidden) {
			t.Fatalf("disabled DevTools Storage: got %v, want 403", err)
		}
		if dials, _, _, _ := f.fb.snapshotStats(); dials != 0 {
			t.Fatalf("disabled profile dialed CDP %d times", dials)
		}
	})

	t.Run("metadata_only_profile_refused_without_cdp", func(t *testing.T) {
		f := newStorageFixture(t, true, nil, false)
		if _, err := f.tools.Storage(ctx, f.session(), f.who, StorageIn{}); !isStatus(err, http.StatusForbidden) {
			t.Fatalf("metadata-only DevTools Storage: got %v, want 403", err)
		}
		if dials, _, _, _ := f.fb.snapshotStats(); dials != 0 {
			t.Fatalf("metadata-only profile dialed CDP %d times", dials)
		}
	})

	t.Run("blocked_origin_returns_no_values_and_reads_nothing", func(t *testing.T) {
		f := newStorageFixture(t, true, []string{"https://alpha.test"}, false)
		f.fb.mu.Lock()
		f.fb.frameURL = "https://beta.test/secret"
		f.fb.securityOrigin = "https://beta.test"
		f.fb.evalSnap.Origin = "https://beta.test"
		f.fb.evalSnap.SelfOrigin = "https://beta.test"
		f.fb.evalSnap.Href = "https://beta.test/secret"
		f.fb.evalSnap.Local = &jsStorageArea{
			Available: true,
			Total:     1,
			Matched:   1,
			Entries:   []jsStorageEntry{{Key: "shared_pref", Value: "beta-secret-val"}},
		}
		f.fb.mu.Unlock()

		out, err := f.tools.Storage(ctx, f.session(), f.who, StorageIn{})
		if !isStatus(err, http.StatusForbidden) {
			t.Fatalf("blocked origin Storage: got err=%v out=%q, want 403", err, out)
		}
		if strings.Contains(out, "beta-secret-val") || strings.Contains(err.Error(), "beta-secret-val") {
			t.Fatal("blocked origin leaked value")
		}
		_, _, methods, _ := f.fb.snapshotStats()
		for _, forbidden := range []string{"Network.getCookies", "ServiceWorker.enable"} {
			if slices.Contains(methods, forbidden) {
				t.Fatalf("blocked origin called %s: %v", forbidden, methods)
			}
		}
	})

	t.Run("opaque_and_null_security_origin_blocked_even_with_all_origins", func(t *testing.T) {
		f := newStorageFixture(t, true, nil, true)
		for _, tc := range []struct {
			name, url, sec string
		}{
			{"about_blank", "about:blank", "null"},
			{"data_url", "data:text/html,hi", "null"},
			{"sandboxed_null_origin", "https://alpha.test/sandbox", "null"},
		} {
			f.fb.mu.Lock()
			f.fb.frameURL = tc.url
			f.fb.securityOrigin = tc.sec
			f.fb.mu.Unlock()
			if _, err := f.tools.Storage(ctx, f.session(), f.who, StorageIn{}); !isStatus(err, http.StatusForbidden) {
				t.Errorf("%s: got %v, want 403", tc.name, err)
			}
		}
	})
}

func TestStorageTwoOriginsSanitizationCookiesAndServiceWorkers(t *testing.T) {
	f := newStorageFixture(t, true, []string{"https://alpha.test"}, false)
	ctx := context.Background()

	const (
		vaultSecret = "VaultStorageSecret77"
		cookieVal   = "HTTPONLY-COOKIE-SECRET-888"
		jwtVal      = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ1c2VyMSJ9.signaturepart"
		longTok     = "ghp_1234567890abcdefghijklmnop"
	)
	if err := f.m.RegisterSecret(f.sess.ID, vaultSecret); err != nil {
		t.Fatal(err)
	}

	// Origin A (approved): has shared_pref=alpha-val, token-like entries, JSON
	// with nested secret, vault secret, oversized value, HttpOnly cookie,
	// cross-domain cookie (must be filtered), cross-site partitioned cookie
	// (must be filtered), same-origin SW + foreign SW (must be filtered).
	f.fb.mu.Lock()
	f.fb.frameURL = "https://alpha.test/dashboard"
	f.fb.securityOrigin = "https://alpha.test"
	f.fb.evalSnap = jsStorageSnapshot{
		Origin:        "https://alpha.test",
		SelfOrigin:    "https://alpha.test",
		Href:          "https://alpha.test/dashboard",
		SecureContext: true,
		Local: &jsStorageArea{
			Available: true,
			Total:     7,
			Matched:   7,
			Entries: []jsStorageEntry{
				{Key: "auth_token", Value: "short-tok-val"},
				{Key: "big_blob", Oversized: true},
				{Key: "cache_blob", Value: jwtVal},
				{Key: "marker_val", Value: longTok},
				{Key: "prefs", Value: `{"theme":"dark","access_token":"nested-secret-xyz"}`},
				{Key: "shared_pref", Value: "alpha-val"},
				{Key: "vault_note", Value: "prefix " + vaultSecret + " suffix"},
			},
		},
		Session: &jsStorageArea{
			Available: true,
			Total:     1,
			Matched:   1,
			Entries:   []jsStorageEntry{{Key: "step", Value: "checkout"}},
		},
		SWSupported: true,
		SWChecked:   true,
		SWController: &jsSWWorker{
			ScriptURL: "https://alpha.test/sw.js?token=query-secret",
			State:     "activated",
		},
		SWRegs: []jsSWReg{
			{
				Scope:          "https://alpha.test/",
				UpdateViaCache: "imports",
				Active:         &jsSWWorker{ScriptURL: "https://alpha.test/sw.js?token=query-secret", State: "activated"},
			},
			// Foreign origin SW must be dropped.
			{
				Scope:  "https://beta.test/",
				Active: &jsSWWorker{ScriptURL: "https://beta.test/sw.js", State: "activated"},
			},
		},
	}
	f.fb.cookies = []map[string]any{
		{
			"name":     "session_cookie",
			"value":    cookieVal,
			"domain":   "alpha.test",
			"path":     "/",
			"httpOnly": true,
			"secure":   true,
			"session":  true,
			"sameSite": "Strict",
		},
		// Foreign domain cookie must be filtered out.
		{
			"name":     "foreign_cookie",
			"value":    "foreign-val",
			"domain":   "beta.test",
			"path":     "/",
			"httpOnly": true,
			"secure":   true,
			"session":  true,
		},
		// Cross-site partitioned cookie must be filtered out.
		{
			"name":     "third_party_part",
			"value":    "part-val",
			"domain":   "alpha.test",
			"path":     "/",
			"httpOnly": false,
			"secure":   true,
			"session":  true,
			"partitionKey": map[string]any{
				"topLevelSite":         "https://embedder.test",
				"hasCrossSiteAncestor": true,
			},
		},
	}
	f.fb.swRegs = []map[string]any{
		{"registrationId": "r1", "scopeURL": "https://alpha.test/", "isDeleted": false},
		{"registrationId": "r2", "scopeURL": "https://beta.test/", "isDeleted": false},
	}
	f.fb.swVersions = []map[string]any{
		{"versionId": "v1", "registrationId": "r1", "scriptURL": "https://alpha.test/sw.js?token=query-secret", "runningStatus": "running", "status": "activated", "controlledClients": []string{"c1"}},
		{"versionId": "v2", "registrationId": "r2", "scriptURL": "https://beta.test/sw.js", "runningStatus": "running", "status": "activated"},
	}
	f.fb.mu.Unlock()

	out, err := f.tools.Storage(ctx, f.session(), f.who, StorageIn{})
	if err != nil {
		t.Fatalf("approved origin Storage failed: %v", err)
	}
	if !strings.HasPrefix(out, "<untrusted-content-") {
		t.Fatalf("output not fenced:\n%s", out)
	}
	for _, want := range []string{
		"origin: https://alpha.test",
		"read_only: true",
		"shared_pref = alpha-val",
		"auth_token = [redacted]",
		"big_blob = [withheld: oversized]",
		"cache_blob = [redacted]",
		"marker_val = [redacted]",
		`prefs = {"theme":"dark","access_token":"[redacted]"}`,
		"vault_note = [redacted]",
		"step = checkout",
		"name=session_cookie domain=alpha.test path=/ httpOnly=true secure=true sameSite=Strict expires=session",
		"controller: https://alpha.test/sw.js state=activated",
		"scope=https://alpha.test/",
		"active:https://alpha.test/sw.js status=activated running=running clients=1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in output:\n%s", want, out)
		}
	}
	for _, leaked := range []string{
		vaultSecret, cookieVal, jwtVal, longTok,
		"short-tok-val", "nested-secret-xyz", "query-secret",
		"foreign_cookie", "third_party_part", "beta.test",
	} {
		if strings.Contains(out, leaked) {
			t.Errorf("output leaked %q:\n%s", leaked, out)
		}
	}

	// Activity log records only fixed text, never origin/keys/values.
	acts := f.m.Activity(f.sess.ID)
	foundNote := false
	for _, a := range acts {
		if a.What == "Inspected site storage" {
			foundNote = true
		}
		for _, leaked := range []string{"alpha.test", "alpha-val", vaultSecret, cookieVal, "session_cookie"} {
			if strings.Contains(a.What, leaked) {
				t.Errorf("activity log leaked %q: %s", leaked, a.What)
			}
		}
	}
	if !foundNote {
		t.Fatalf("missing activity log note: %+v", acts)
	}

	// Now approve beta.test too, switch to beta.test with same key & distinct value.
	p, err := f.m.Profiles().Get(ctx, "web")
	if err != nil {
		t.Fatal(err)
	}
	p.DevToolsOrigins = "https://alpha.test\nhttps://beta.test"
	if _, err := f.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	f.fb.mu.Lock()
	f.fb.frameURL = "https://beta.test/home"
	f.fb.securityOrigin = "https://beta.test"
	f.fb.loaderID = "L2"
	f.fb.evalSnap = jsStorageSnapshot{
		Origin:        "https://beta.test",
		SelfOrigin:    "https://beta.test",
		Href:          "https://beta.test/home",
		SecureContext: true,
		Local: &jsStorageArea{
			Available: true,
			Total:     1,
			Matched:   1,
			Entries:   []jsStorageEntry{{Key: "shared_pref", Value: "beta-val"}},
		},
		Session: &jsStorageArea{Available: true},
	}
	f.fb.cookies = nil
	f.fb.swRegs = nil
	f.fb.swVersions = nil
	f.fb.mu.Unlock()

	betaOut, err := f.tools.Storage(ctx, f.session(), f.who, StorageIn{Areas: []string{"local_storage"}})
	if err != nil {
		t.Fatalf("beta origin Storage failed: %v", err)
	}
	if !strings.Contains(betaOut, "shared_pref = beta-val") || strings.Contains(betaOut, "alpha-val") {
		t.Fatalf("beta origin unexpected output:\n%s", betaOut)
	}
}

func TestStorageNavigationRaceAndPolicyRevocationFailClosed(t *testing.T) {
	ctx := context.Background()

	t.Run("mid_read_navigation_fails_closed", func(t *testing.T) {
		f := newStorageFixture(t, true, []string{"https://alpha.test", "https://beta.test"}, false)
		f.fb.mu.Lock()
		f.fb.evalSnap.Local = &jsStorageArea{
			Available: true,
			Total:     1,
			Matched:   1,
			Entries:   []jsStorageEntry{{Key: "shared_pref", Value: "alpha-race-val"}},
		}
		// Simulate navigation to beta.test right after Eval completes.
		f.fb.onAfterEval = func() {
			f.fb.mu.Lock()
			f.fb.frameURL = "https://beta.test/other"
			f.fb.securityOrigin = "https://beta.test"
			f.fb.loaderID = "L2"
			f.fb.mu.Unlock()
		}
		f.fb.mu.Unlock()

		out, err := f.tools.Storage(ctx, f.session(), f.who, StorageIn{})
		if !isStatus(err, http.StatusConflict) {
			t.Fatalf("navigation race Storage: err=%v out=%q, want 409", err, out)
		}
		if strings.Contains(out, "alpha-race-val") || strings.Contains(err.Error(), "alpha-race-val") {
			t.Fatal("navigation race leaked storage values")
		}
	})

	t.Run("isolated_world_origin_mismatch_fails_closed", func(t *testing.T) {
		f := newStorageFixture(t, true, []string{"https://alpha.test", "https://beta.test"}, false)
		f.fb.mu.Lock()
		f.fb.frameURL = "https://alpha.test/app"
		f.fb.securityOrigin = "https://alpha.test"
		// Isolated world reports a different origin (e.g., navigation beat Eval).
		f.fb.evalSnap.Origin = "https://beta.test"
		f.fb.evalSnap.SelfOrigin = "https://beta.test"
		f.fb.evalSnap.Href = "https://beta.test/other"
		f.fb.evalSnap.Local = &jsStorageArea{
			Available: true,
			Total:     1,
			Matched:   1,
			Entries:   []jsStorageEntry{{Key: "shared_pref", Value: "beta-race-val"}},
		}
		f.fb.mu.Unlock()

		out, err := f.tools.Storage(ctx, f.session(), f.who, StorageIn{})
		if !isStatus(err, http.StatusConflict) {
			t.Fatalf("eval origin mismatch: err=%v out=%q, want 409", err, out)
		}
		if strings.Contains(out, "beta-race-val") {
			t.Fatal("eval origin mismatch leaked storage values")
		}
	})

	t.Run("mid_read_origin_revocation_fails_closed", func(t *testing.T) {
		f := newStorageFixture(t, true, []string{"https://alpha.test"}, false)
		f.fb.mu.Lock()
		f.fb.evalSnap.Local = &jsStorageArea{
			Available: true,
			Total:     1,
			Matched:   1,
			Entries:   []jsStorageEntry{{Key: "shared_pref", Value: "revoked-val"}},
		}
		f.fb.onAfterEval = func() {
			p, err := f.m.Profiles().Get(ctx, "web")
			if err == nil {
				p.DevToolsOrigins = ""
				_, _ = f.m.Profiles().Update(ctx, p)
			}
		}
		f.fb.mu.Unlock()

		out, err := f.tools.Storage(ctx, f.session(), f.who, StorageIn{})
		if !isStatus(err, http.StatusForbidden) {
			t.Fatalf("mid-read policy revoke: err=%v out=%q, want 403", err, out)
		}
		if strings.Contains(out, "revoked-val") {
			t.Fatal("mid-read policy revoke leaked storage values")
		}
	})
}

func TestDebugSessionServiceWorkerBypassLifecycle(t *testing.T) {
	ctx := context.Background()
	bypass := true

	t.Run("validation_rejects_bypass_on_non_start", func(t *testing.T) {
		f := newStorageFixture(t, true, []string{"https://alpha.test"}, false)
		for _, act := range []string{"status", "mark", "clear", "stop"} {
			if _, err := f.tools.Debug(ctx, f.session(), f.who, DebugIn{Action: act, BypassServiceWorker: &bypass}); !isStatus(err, http.StatusBadRequest) {
				t.Errorf("action %s with bypass_service_worker: got %v, want 400", act, err)
			}
		}
	})

	t.Run("restores_on_stop", func(t *testing.T) {
		f := newStorageFixture(t, true, []string{"https://alpha.test"}, false)
		out, err := f.tools.Debug(ctx, f.session(), f.who, DebugIn{Action: "start", BypassServiceWorker: &bypass})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "service_worker_bypass: true") {
			t.Fatalf("start output missing service_worker_bypass:\n%s", out)
		}
		stopOut, err := f.tools.Debug(ctx, f.session(), f.who, DebugIn{Action: "stop"})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(stopOut, "service_worker_bypass: true (restored: true)") {
			t.Fatalf("stop output missing restored marker:\n%s", stopOut)
		}
		_, open, _, swStates := f.fb.snapshotStats()
		if open != 0 || !slices.Equal(swStates, []bool{true, false}) {
			t.Fatalf("after stop: open=%d swStates=%v, want 0 [true false]", open, swStates)
		}
	})

	for _, mode := range []string{"take_control", "handoff"} {
		t.Run("restores_on_"+mode, func(t *testing.T) {
			f := newStorageFixture(t, true, []string{"https://alpha.test"}, false)
			if _, err := f.tools.Debug(ctx, f.session(), f.who, DebugIn{Action: "start", BypassServiceWorker: &bypass}); err != nil {
				t.Fatal(err)
			}
			if mode == "take_control" {
				if err := f.m.TakeControl(f.sess.ID, sessions.AdminHolder); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := f.m.OpenHelp(f.sess.ID); err != nil {
					t.Fatal(err)
				}
			}
			waitUntil(t, "sw bypass restored on "+mode, func() bool {
				_, open, _, swStates := f.fb.snapshotStats()
				return open == 0 && slices.Equal(swStates, []bool{true, false})
			})
		})
	}

	t.Run("restores_on_expiry", func(t *testing.T) {
		f := newStorageFixture(t, true, []string{"https://alpha.test"}, false)
		ttl := 10
		if _, err := f.tools.Debug(ctx, f.session(), f.who, DebugIn{Action: "start", TTLSeconds: &ttl, BypassServiceWorker: &bypass}); err != nil {
			t.Fatal(err)
		}
		f.clock.Advance(11 * time.Second)
		waitUntil(t, "sw bypass restored on expiry", func() bool {
			_, open, _, swStates := f.fb.snapshotStats()
			return open == 0 && slices.Equal(swStates, []bool{true, false})
		})
	})

	t.Run("restores_on_token_revocation", func(t *testing.T) {
		f := newStorageFixture(t, true, []string{"https://alpha.test"}, false)
		if _, err := f.tools.Debug(ctx, f.session(), f.who, DebugIn{Action: "start", BypassServiceWorker: &bypass}); err != nil {
			t.Fatal(err)
		}
		f.m.DisconnectToken(f.who.TokenID)
		waitUntil(t, "sw bypass restored on token revocation", func() bool {
			_, open, _, swStates := f.fb.snapshotStats()
			return open == 0 && slices.Equal(swStates, []bool{true, false})
		})
	})
}

func TestStorageMalformedPayload(t *testing.T) {
	for _, raw := range []string{`{"password":"secret"} trailing`, `[{"access_token":"secret"`} {
		if got := sanitizeStorageValue("prefs", raw, debugsanitize.Config{}); got != debugsanitize.Redacted {
			t.Error("malformed JSON escaped storage redaction")
		}
	}
}

func TestStorageCredentialKeysAndUnconfirmedWorkers(t *testing.T) {
	for _, key := range []string{"password=private", "eyJabcdef.abcdefghi.abcdefgh", "ghp_abcdefghij"} {
		if sanitizeStorageKey(key, nil) != debugsanitize.Redacted || sanitizeStorageValue(key, "hello", debugsanitize.Config{}) != debugsanitize.Redacted {
			t.Error("exposed credential-shaped key or its value")
		}
	}
	if sanitizeStorageKey("auth_token", nil) != "auth_token" {
		t.Error("ordinary field label not retained")
	}
	var b strings.Builder
	appendServiceWorkersSection(&b, maxStorageOutputBytes, "https://app.test", 5, jsStorageSnapshot{SecureContext: true, SWSupported: true}, cdp.ServiceWorkerSnapshot{Available: true, Registrations: []cdp.ServiceWorkerRegistration{{ScopeURL: "https://app.test/other-partition"}}}, debugsanitize.Config{})
	if !strings.Contains(b.String(), "unavailable") || strings.Contains(b.String(), "other-partition") {
		t.Fatal("unconfirmed worker scope exposed")
	}
}

func TestStorageReservesEveryArea(t *testing.T) {
	local := &jsStorageArea{Available: true, Matched: 100, Total: 100}
	for range 100 {
		local.Entries = append(local.Entries, jsStorageEntry{Key: "pref", Value: strings.Repeat("blue ", 45)})
	}
	snap := jsStorageSnapshot{Local: local, Session: &jsStorageArea{Available: true, Matched: 1, Total: 1, Entries: []jsStorageEntry{{Key: "theme", Value: "blue"}}}, SWChecked: true, SecureContext: true, SWSupported: true, SWRegs: []jsSWReg{{Scope: "https://app.test/"}}}
	cookies := cdp.CookieMetadataResult{Cookies: []cdp.CookieMetadata{{Name: "theme", Domain: "app.test", Path: "/"}}}
	out := formatStorageReport("https://app.test", []string{"local_storage", "session_storage", "cookies", "service_workers"}, "", 100, snap, cookies, nil, cdp.ServiceWorkerSnapshot{}, profiles.DevToolsOriginPolicy{}, nil)
	for _, want := range []string{"### localStorage (100 matching", "entries omitted", "### sessionStorage (1 matching", "### cookies (metadata only; 1)", "### serviceWorkers (1)"} {
		if len(out) > maxStorageOutputBytes || !strings.Contains(out, want) {
			t.Fatalf("missing %s in %d bytes: %s", want, len(out), out[max(0, len(out)-550):])
		}
	}
}

func TestStorageControllerIsNotARegistration(t *testing.T) {
	const origin = "https://app.test"
	snap := jsStorageSnapshot{SWChecked: true, SecureContext: true, SWSupported: true,
		SWController: &jsSWWorker{ScriptURL: origin + "/" + strings.Repeat("a-long-directory-name/", 9) + "worker.js", State: "activated"},
		SWRegs:       []jsSWReg{{Scope: origin + "/"}}}
	for _, budget := range []int{100, 256, 512} {
		var b strings.Builder
		appendServiceWorkersSection(&b, budget, origin, 5, snap, cdp.ServiceWorkerSnapshot{}, debugsanitize.Config{})
		out := b.String()
		if len(out) > budget || !strings.Contains(out, "serviceWorkers (1)") || strings.Contains(out, "2 more") || (!strings.Contains(out, "scope=") && !strings.Contains(out, "1 more registrations omitted")) {
			t.Errorf("budget %d: %s", budget, out)
		}
		if budget == 512 && (!strings.Contains(out, "controller:") || !strings.Contains(out, "scope=")) {
			t.Errorf("missing worker details: %s", out)
		}
	}
}
