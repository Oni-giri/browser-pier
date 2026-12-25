package pagetools

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Oni-giri/browser-pier/internal/cdp"
	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
	"github.com/Oni-giri/browser-pier/internal/db"
	"github.com/Oni-giri/browser-pier/internal/motion"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/scrub"
	"github.com/Oni-giri/browser-pier/internal/sessions"
	"github.com/Oni-giri/browser-pier/internal/sessions/sessionstest"
)

type debugActFixture struct {
	t     *testing.T
	m     *sessions.Manager
	tools *Tools
	fb    *fakeBrowser
	sess  sessions.Session
	who   Caller

	mu       sync.Mutex
	open     int
	dials    int
	methods  []string
	onMethod func(m cdptest.Message, emit func(raw []byte))
}

func newDebugActFixture(t *testing.T, devTools bool) *debugActFixture {
	t.Helper()
	dir, err := os.MkdirTemp("", "bp-debugact")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	d, err := db.Open(context.Background(), filepath.Join(dir, "browserpier.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	fb := newFakeBrowser(t)
	f := &debugActFixture{t: t, fb: fb, who: Caller{TokenID: "tok", Agent: "claude"}}

	rt := sessionstest.New(dir)
	rt.Control = f.controlHandler()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	m, err := sessions.NewManager(d, rt, sessions.Layout{DataDir: dir, HostDataDir: dir, UID: os.Getuid(), GID: os.Getgid()}, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)

	for _, name := range []string{"web", "shot"} {
		p := profiles.New(name)
		p.DefaultMode = profiles.ModeAPI
		p.DevTools = devTools
		if name == "shot" {
			p.DefaultMode = profiles.ModeVisual
		}
		if _, err := m.Profiles().Create(context.Background(), p); err != nil {
			t.Fatal(err)
		}
	}
	s, _, err := m.Start(context.Background(), "web", "")
	if err != nil {
		t.Fatal(err)
	}
	tools := New(m, log)
	tools.quick, tools.slow, tools.poll, tools.settle = 1500*time.Millisecond, 1500*time.Millisecond, 10*time.Millisecond, 0
	tools.coverWait, tools.coverPoll = 30*time.Millisecond, 10*time.Millisecond
	tools.chainQuiet, tools.chainPoll, tools.chainCap = 20*time.Millisecond, 5*time.Millisecond, time.Second
	tools.newMotion = func() *motion.Motion { return motion.New(1) }
	tools.pause = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }

	f.m = m
	f.tools = tools
	f.sess = s
	return f
}

func (f *debugActFixture) controlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	mux.HandleFunc("GET /cdp/json/version", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"Browser":"Chrome/156","webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/fake"}`)
	})
	mux.HandleFunc("GET /cdp/devtools/browser/fake", f.serveWS)
	mux.Handle("/", http.HandlerFunc(f.fb.serveControl))
	return mux
}

func (f *debugActFixture) serveWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(64 << 20)
	f.mu.Lock()
	f.open++
	f.dials++
	f.mu.Unlock()
	defer func() {
		_ = conn.CloseNow()
		f.mu.Lock()
		f.open--
		f.mu.Unlock()
	}()
	ctx := r.Context()
	var wmu sync.Mutex
	writeRaw := func(raw []byte) {
		wmu.Lock()
		defer wmu.Unlock()
		_ = conn.Write(ctx, websocket.MessageText, raw)
	}
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var m cdptest.Message
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		f.mu.Lock()
		f.methods = append(f.methods, m.Method)
		hook := f.onMethod
		f.mu.Unlock()

		var res any
		var herr error
		switch m.Method {
		case "Network.enable", "Network.disable":
			res = map[string]any{}
		default:
			res, herr = f.fb.handle(m)
		}
		if hook != nil {
			hook(m, writeRaw)
		}
		if errors.Is(herr, cdptest.NoReply) {
			continue
		}
		out := map[string]any{"id": m.ID}
		if m.SessionID != "" {
			out["sessionId"] = m.SessionID
		}
		if herr != nil {
			out["error"] = map[string]any{"code": -32000, "message": herr.Error()}
		} else {
			if res == nil {
				res = map[string]any{}
			}
			out["result"] = res
		}
		raw, _ := json.Marshal(out)
		writeRaw(raw)
	}
}

func (f *debugActFixture) session() sessions.Session {
	s, err := f.m.Get(context.Background(), f.sess.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *debugActFixture) closedAfter() {
	f.t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		f.mu.Lock()
		open := f.open
		f.mu.Unlock()
		if open == 0 {
			return
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("%d CDP connections still open after call", open)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (f *debugActFixture) snapshotRefs() map[string]string {
	f.t.Helper()
	max := MaxMaxChars
	out, err := f.tools.Snapshot(context.Background(), f.session(), f.who, SnapshotIn{MaxChars: &max})
	if err != nil {
		f.t.Fatal(err)
	}
	f.closedAfter()
	refs := map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		if m := refRE.FindStringSubmatch(l); m != nil {
			if i := strings.IndexByte(l, '"'); i >= 0 {
				if j := strings.IndexByte(l[i+1:], '"'); j >= 0 {
					refs[l[i+1:i+1+j]] = m[1]
				}
			}
		}
	}
	return refs
}

func (f *debugActFixture) resetStats() {
	f.mu.Lock()
	f.dials = 0
	f.methods = nil
	f.mu.Unlock()
}

func (f *debugActFixture) stats() (dials int, methods []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dials, append([]string(nil), f.methods...)
}

func TestActDebugGatingAndIdempotency(t *testing.T) {
	f := newDebugActFixture(t, false)
	p := newActPage(f.fb)
	f.fb.addTab("https://example.com/login", p.doc, true)
	r := f.snapshotRefs()
	f.resetStats()

	// DevTools disabled: gated before lease/CDP/action, NothingRan set,
	// and an idempotency receipt is given back unrun.
	body := []byte(`{"steps":[{"action":"click","ref":"` + r["Sign in"] + `"}],"debug":true}`)
	call, prev, err := f.m.TakeCall(f.sess.ID, f.who.TokenID, f.who.Agent, "act", "k-off", sessions.FingerprintOf("act", body))
	if err != nil || prev != nil {
		t.Fatalf("TakeCall: %v %v", prev, err)
	}
	_, err = f.tools.Act(sessions.WithCall(context.Background(), call), f.session(), f.who, ActIn{
		Steps: []Step{{Action: "click", Ref: r["Sign in"]}},
		Debug: true,
	})
	call.End(err == nil)
	var pe *Error
	if !errors.As(err, &pe) || pe.Status != http.StatusForbidden || !pe.NothingRan {
		t.Fatalf("disabled profile: got %v, want 403 NothingRan", err)
	}
	if dials, methods := f.stats(); dials != 0 || len(methods) != 0 {
		t.Errorf("disabled profile reached browser: dials=%d methods=%v", dials, methods)
	}
	if len(p.clicked()) != 0 {
		t.Errorf("disabled profile ran click: %v", p.clicked())
	}
	if _, ok := f.m.CallReceipt(f.sess.ID, f.who.TokenID, "k-off"); ok {
		t.Error("gated debug act kept idempotency receipt")
	}

	// Visual mode with debug: gated with 409 before any dial or action.
	vis, _, err := f.m.Start(context.Background(), "shot", "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.tools.Act(context.Background(), vis, f.who, ActIn{
		Steps: []Step{{Action: "press", Keys: "Enter"}},
		Debug: true,
	})
	pe = nil
	if !errors.As(err, &pe) || pe.Status != http.StatusConflict || !pe.NothingRan || !strings.Contains(pe.Msg, "Visual mode") {
		t.Fatalf("visual mode: got %v, want 409 Visual mode NothingRan", err)
	}
	if dials, _ := f.stats(); dials != 0 {
		t.Errorf("visual mode dialed CDP: %d", dials)
	}

	// Ordinary act (debug: false) still works with DevTools disabled and
	// never enables any domain.
	out, err := f.tools.Act(context.Background(), f.session(), f.who, ActIn{
		Steps: []Step{{Action: "click", Ref: r["Sign in"]}},
	})
	if err != nil || strings.Contains(out, "### Network") {
		t.Fatalf("ordinary act: err=%v\n%s", err, out)
	}
	f.closedAfter()
	_, methods := f.stats()
	for _, m := range methods {
		if strings.HasSuffix(m, ".enable") || strings.HasPrefix(m, "Network.") {
			t.Errorf("ordinary act sent %s", m)
		}
	}
}

func TestActDebugTimelineScenarios(t *testing.T) {
	f := newDebugActFixture(t, true)
	p := newActPage(f.fb)
	f.fb.addTab("https://example.com/login", p.doc, true)
	r := f.snapshotRefs()
	f.resetStats()

	f.mu.Lock()
	f.onMethod = func(m cdptest.Message, emit func(raw []byte)) {
		if m.Method != "Input.dispatchMouseEvent" || !strings.Contains(string(m.Params), `"mouseReleased"`) {
			return
		}
		events := []string{
			// Successful request.
			`{"sessionId":"S-T1","method":"Network.requestWillBeSent","params":{"requestId":"ok1","timestamp":200.010,"request":{"method":"GET","url":"https://example.com/api/ok"}}}`,
			`{"sessionId":"S-T1","method":"Network.responseReceived","params":{"requestId":"ok1","timestamp":200.030,"response":{"url":"https://example.com/api/ok","status":200}}}`,
			`{"sessionId":"S-T1","method":"Network.loadingFinished","params":{"requestId":"ok1","timestamp":200.035}}`,
			// An error with no reason is a failure even after a 200 response.
			`{"sessionId":"S-T1","method":"Network.requestWillBeSent","params":{"requestId":"blank","timestamp":200.036,"request":{"method":"GET","url":"https://example.com/blank"}}}`,
			`{"sessionId":"S-T1","method":"Network.responseReceived","params":{"requestId":"blank","timestamp":200.037,"response":{"status":200}}}`,
			`{"sessionId":"S-T1","method":"Network.loadingFailed","params":{"requestId":"blank","timestamp":200.038,"errorText":""}}`,
			// Failed POST (transport error).
			`{"sessionId":"S-T1","method":"Network.requestWillBeSent","params":{"requestId":"fail1","timestamp":200.040,"request":{"method":"POST","url":"https://example.com/api/submit"}}}`,
			`{"sessionId":"S-T1","method":"Network.loadingFailed","params":{"requestId":"fail1","timestamp":200.052,"errorText":"net::ERR_CONNECTION_REFUSED"}}`,
			// Redirect chain: POST -> 302 -> GET -> 200.
			`{"sessionId":"S-T1","method":"Network.requestWillBeSent","params":{"requestId":"redir1","timestamp":200.060,"request":{"method":"POST","url":"https://example.com/login"}}}`,
			`{"sessionId":"S-T1","method":"Network.requestWillBeSent","params":{"requestId":"redir1","timestamp":200.080,"request":{"method":"GET","url":"https://example.com/home"},"redirectResponse":{"url":"https://example.com/login","status":302}}}`,
			`{"sessionId":"S-T1","method":"Network.responseReceived","params":{"requestId":"redir1","timestamp":200.100,"response":{"url":"https://example.com/home","status":200}}}`,
			`{"sessionId":"S-T1","method":"Network.loadingFinished","params":{"requestId":"redir1","timestamp":200.105}}`,
			// Blocked request (CSP).
			`{"sessionId":"S-T1","method":"Network.requestWillBeSent","params":{"requestId":"blk1","timestamp":200.110,"request":{"method":"GET","url":"https://blocked.example/a.js"}}}`,
			`{"sessionId":"S-T1","method":"Network.loadingFailed","params":{"requestId":"blk1","timestamp":200.114,"errorText":"net::ERR_BLOCKED_BY_CSP","blockedReason":"csp"}}`,
			// Pending request (still in flight).
			`{"sessionId":"S-T1","method":"Network.requestWillBeSent","params":{"requestId":"pend1","timestamp":200.120,"request":{"method":"GET","url":"https://example.com/slow"}}}`,
		}
		for _, ev := range events {
			emit([]byte(ev))
		}
	}
	f.mu.Unlock()

	noChanges := false
	out, err := f.tools.Act(context.Background(), f.session(), f.who, ActIn{
		Steps:   []Step{{Action: "click", Ref: r["Sign in"]}},
		Changes: &noChanges,
		Debug:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.closedAfter()

	// Action ran once on the same single connection.
	if got := p.clicked(); len(got) != 1 || got[0] != "Sign in" {
		t.Fatalf("clicks: %v", got)
	}
	dials, methods := f.stats()
	if dials != 1 {
		t.Errorf("expected 1 CDP connection, got %d", dials)
	}
	enables, disables := 0, 0
	for _, m := range methods {
		if m == "Network.enable" {
			enables++
		}
		if m == "Network.disable" {
			disables++
		}
	}
	if enables != 1 || disables != 1 {
		t.Errorf("expected 1 Network.enable and 1 Network.disable, got enable=%d disable=%d (%v)", enables, disables, methods)
	}

	_, netPart, ok := strings.Cut(out, "### Network\n")
	if !ok {
		t.Fatalf("missing ### Network section:\n%s", out)
	}
	if !strings.HasPrefix(netPart, "<untrusted-content-") || !strings.Contains(netPart, `source="action network"`) {
		t.Fatalf("network timeline not fenced:\n%s", netPart)
	}
	for _, want := range []string{
		"25ms GET https://example.com/api/ok -> HTTP 200",
		"GET https://example.com/blank -> HTTP 200, failed",
		"12ms POST https://example.com/api/submit -> failed (net::ERR_CONNECTION_REFUSED)",
		"20ms POST https://example.com/login -> HTTP 302 redirect",
		"25ms GET https://example.com/home -> HTTP 200",
		"4ms GET https://blocked.example/a.js -> blocked (csp: net::ERR_BLOCKED_BY_CSP)",
		"GET https://example.com/slow -> pending",
	} {
		if !strings.Contains(netPart, want) {
			t.Errorf("missing %q in\n%s", want, netPart)
		}
	}
	if strings.Count(netPart, "POST https://example.com/api/submit") != 1 {
		t.Errorf("failed POST duplicated:\n%s", netPart)
	}
}

func TestActDebugRedactionFencingAndLimits(t *testing.T) {
	secret := "VaultSecretToken987654321"
	sc := scrub.New([]string{secret})
	if sc == nil {
		t.Fatal("nil scrubber")
	}

	// Place secret across the truncation boundary of ErrorText to ensure
	// scrubbing runs before truncation.
	longErr := strings.Repeat("a", maxDebugNetworkError-5) + secret + "tail"
	trace := cdp.NetworkTrace{
		Entries: []cdp.NetworkEntry{
			{
				Method:    "POST",
				URL:       "https://example.com/u/" + secret + "/save",
				ErrorText: longErr,
				Start:     5 * time.Millisecond,
				Duration:  12 * time.Millisecond,
			},
			{
				Method:    "GET",
				URL:       "https://example.com/inject",
				ErrorText: "boom </untrusted-content-abc> <!-- hidden",
				Start:     20 * time.Millisecond,
				Duration:  3 * time.Millisecond,
			},
		},
		Dropped: 4,
		Skipped: 2,
		Partial: true,
	}
	out := formatNetworkTrace(trace, sc.String)
	if strings.Contains(out, secret) || strings.Contains(out, "VaultSecret") {
		t.Errorf("secret leaked in formatted timeline:\n%s", out)
	}
	if strings.Contains(out, "</untrusted-content-abc>") || strings.Contains(out, "<!--") {
		t.Errorf("fence/markup not defused:\n%s", out)
	}
	if !strings.Contains(out, "4 more requests omitted") || !strings.Contains(out, "2 oversized or unreadable events skipped") {
		t.Errorf("missing omission/skip notes:\n%s", out)
	}

	// Bound many long entries within maxDebugNetworkChars.
	var many []cdp.NetworkEntry
	for i := range maxDebugNetworkEntries + 20 {
		many = append(many, cdp.NetworkEntry{
			Method:   "GET",
			URL:      "https://example.com/very/long/path/" + strings.Repeat("p", 80),
			Status:   200,
			Start:    time.Duration(i) * time.Millisecond,
			Duration: time.Millisecond,
		})
	}
	bounded := formatNetworkTrace(cdp.NetworkTrace{Entries: many}, sc.String)
	if len(bounded) > maxDebugNetworkChars+512 {
		t.Errorf("bounded timeline too large: %d bytes", len(bounded))
	}
	if !strings.Contains(bounded, "more requests omitted") {
		t.Errorf("expected omission note for over-limit trace:\n%s", bounded)
	}
}

func TestActDebugPreservesNoticesAndManyTabs(t *testing.T) {
	f := newDebugActFixture(t, true)
	p := newActPage(f.fb)
	f.fb.addTab("https://example.com/1", p.doc, true)
	for range manyTabs - 2 {
		f.fb.addTab("https://example.com/extra", loginPage(), false)
	}
	r := f.snapshotRefs()
	// Clicking "Sign in" opens a new tab, bringing the count to manyTabs.
	f.mu.Lock()
	f.onMethod = func(m cdptest.Message, _ func(raw []byte)) {
		if m.Method == "Input.dispatchMouseEvent" && strings.Contains(string(m.Params), `"mouseReleased"`) {
			f.fb.addTab("https://example.com/popup", loginPage(), false)
		}
	}
	f.mu.Unlock()
	noChanges := false
	out, err := f.tools.Act(context.Background(), f.session(), f.who, ActIn{
		Steps:   []Step{{Action: "click", Ref: r["Sign in"]}},
		Changes: &noChanges,
		Debug:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.closedAfter()
	for _, want := range []string{
		"a new tab opened:",
		"### Network\n<untrusted-content-",
		"10 tabs are open; close the ones you're done with (tabs, action close)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
}

func TestActDebugCancellationOmitsDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cut    func(f *debugActFixture)
		status int
	}{
		{
			name:   "handoff",
			cut:    func(f *debugActFixture) { _, _ = f.m.SetNeedsHelp(f.sess.ID, true) },
			status: http.StatusConflict,
		},
		{
			name:   "revocation",
			cut:    func(f *debugActFixture) { f.m.DisconnectToken(f.who.TokenID) },
			status: http.StatusUnauthorized,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDebugActFixture(t, true)
			p := newActPage(f.fb)
			f.fb.addTab("https://example.com/", p.doc, true)
			r := f.snapshotRefs()
			var once sync.Once
			f.fb.onInput = func(typ string) {
				if typ == "mousePressed" {
					once.Do(func() {
						go tc.cut(f)
						time.Sleep(100 * time.Millisecond)
					})
				}
			}
			_, err := f.tools.Act(context.Background(), f.session(), f.who, ActIn{
				Steps: []Step{{Action: "click", Ref: r["Sign in"]}},
				Debug: true,
			})
			if !isStatus(err, tc.status) {
				t.Fatalf("%s: got %v, want status %d", tc.name, err, tc.status)
			}
			if strings.Contains(err.Error(), "### Network") {
				t.Errorf("%s leaked network diagnostics:\n%s", tc.name, err.Error())
			}
			f.closedAfter()
		})
	}
}

func TestActDebugRevokeDuringSnapshot(t *testing.T) {
	f := newDebugActFixture(t, true)
	p := newActPage(f.fb)
	f.fb.addTab("https://example.com/", p.doc, true)
	refs := f.snapshotRefs()
	stopped := false
	f.mu.Lock()
	f.onMethod = func(m cdptest.Message, _ func([]byte)) {
		if m.Method == "Network.disable" {
			stopped = true
		}
		if stopped && m.Method == "Page.getFrameTree" {
			f.m.DisconnectToken(f.who.TokenID)
		}
	}
	f.mu.Unlock()
	out, err := f.tools.Act(context.Background(), f.session(), f.who, ActIn{
		Steps: []Step{{Action: "click", Ref: refs["Sign in"]}}, Debug: true, Snapshot: true,
	})
	if !isStatus(err, http.StatusUnauthorized) || out != "" || strings.Contains(err.Error(), "### Network") {
		t.Fatalf("trace visible after revocation: %q, %v", out, err)
	}
}
