package pagetools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"

	"github.com/Oni-giri/browser-pier/internal/db"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
	"github.com/Oni-giri/browser-pier/internal/sessions/sessionstest"
)

// fakeDebugClock provides deterministic time and timers for expiry and flood tests.
type fakeDebugClock struct {
	mu     sync.Mutex
	cur    time.Time
	timers []*fakeTimer
}

type fakeTimer struct {
	clock   *fakeDebugClock
	due     time.Time
	fn      func()
	stopped bool
	fired   bool
}

func newFakeDebugClock(start time.Time) *fakeDebugClock {
	return &fakeDebugClock{cur: start}
}

func (c *fakeDebugClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}

func (c *fakeDebugClock) AfterFunc(d time.Duration, fn func()) DebugTimer {
	c.mu.Lock()
	t := &fakeTimer{clock: c, due: c.cur.Add(d), fn: fn}
	c.timers = append(c.timers, t)
	c.mu.Unlock()
	return t
}

func (t *fakeTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	if t.stopped || t.fired {
		return false
	}
	t.stopped = true
	return true
}

func (c *fakeDebugClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.cur = c.cur.Add(d)
	now := c.cur
	var due []*fakeTimer
	for _, t := range c.timers {
		if !t.stopped && !t.fired && !t.due.After(now) {
			t.fired = true
			due = append(due, t)
		}
	}
	c.mu.Unlock()
	for _, t := range due {
		t.fn()
	}
}

// wireFakeBrowser serves a controllable CDP WebSocket control socket that can
// push arbitrary CDP events and track cache toggles, open sockets and calls.
type wireFakeBrowser struct {
	mu          sync.Mutex
	wmu         sync.Mutex
	activeWS    *websocket.Conn
	openConns   int
	dials       int
	methods     []string
	cacheStates []bool
	closedCh    chan struct{}
	tabURL      string
	onEnable    func()
	ignoreReply string // leave this CDP call pending while accepting other requests
}

func newWireFakeBrowser() *wireFakeBrowser {
	return &wireFakeBrowser{
		closedCh: make(chan struct{}, 32),
		tabURL:   "https://app.example/start",
	}
}

func (b *wireFakeBrowser) handler() http.Handler {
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

func (b *wireFakeBrowser) serveWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(2 << 20)
	b.mu.Lock()
	b.openConns++
	b.dials++
	b.activeWS = conn
	b.mu.Unlock()

	defer func() {
		_ = conn.CloseNow()
		b.mu.Lock()
		b.openConns--
		if b.activeWS == conn {
			b.activeWS = nil
		}
		b.mu.Unlock()
		select {
		case b.closedCh <- struct{}{}:
		default:
		}
	}()

	write := func(raw []byte) {
		b.wmu.Lock()
		defer b.wmu.Unlock()
		_ = conn.Write(r.Context(), websocket.MessageText, raw)
	}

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
		tabURL := b.tabURL
		ignoreReply := b.ignoreReply == req.Method
		onEnable := b.onEnable
		if req.Method == "Network.setCacheDisabled" {
			var p struct {
				CacheDisabled bool `json:"cacheDisabled"`
			}
			if json.Unmarshal(req.Params, &p) == nil {
				b.cacheStates = append(b.cacheStates, p.CacheDisabled)
			}
		}
		b.mu.Unlock()

		if req.Method == "Network.enable" && onEnable != nil {
			onEnable()
		}
		if ignoreReply {
			continue
		}

		var res any = map[string]any{}
		switch req.Method {
		case "Target.getTargets":
			res = map[string]any{"targetInfos": []map[string]any{
				{"targetId": "T1", "type": "page", "url": tabURL, "title": "App"},
			}}
		case "Target.attachToTarget":
			res = map[string]any{"sessionId": "S1"}
		case "Page.getFrameTree":
			res = map[string]any{"frameTree": map[string]any{
				"frame": map[string]any{"id": "F1", "loaderId": "L1", "url": tabURL},
			}}
		case "Page.getNavigationHistory":
			res = map[string]any{
				"currentIndex": 0,
				"entries":      []map[string]any{{"id": 1}},
			}
		case "Page.createIsolatedWorld":
			res = map[string]any{"executionContextId": 101}
		case "Runtime.evaluate":
			res = map[string]any{"result": map[string]any{"type": "object", "objectId": "obj-global"}}
		case "Runtime.callFunctionOn":
			res = map[string]any{"result": map[string]any{"type": "string", "value": "visible"}}
		}
		out := map[string]any{"id": req.ID, "result": res}
		if req.SessionID != "" {
			out["sessionId"] = req.SessionID
		}
		raw, _ := json.Marshal(out)
		write(raw)
	}
}

func (b *wireFakeBrowser) pushEvent(raw string) bool {
	b.mu.Lock()
	conn := b.activeWS
	b.mu.Unlock()
	if conn == nil {
		return false
	}
	b.wmu.Lock()
	defer b.wmu.Unlock()
	return conn.Write(context.Background(), websocket.MessageText, []byte(raw)) == nil
}

func (b *wireFakeBrowser) dropConn() {
	b.mu.Lock()
	conn := b.activeWS
	b.mu.Unlock()
	if conn != nil {
		_ = conn.CloseNow()
	}
}

func (b *wireFakeBrowser) stats() (open, dials int, cache []bool, methods []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.openConns, b.dials, slices.Clone(b.cacheStates), slices.Clone(b.methods)
}

type debugFixture struct {
	t     *testing.T
	m     *sessions.Manager
	tools *Tools
	wb    *wireFakeBrowser
	clock *fakeDebugClock
	sess  sessions.Session
	whoA  Caller
	whoB  Caller
}

func newDebugFixture(t *testing.T, enableDevTools bool) *debugFixture {
	t.Helper()
	dir, err := os.MkdirTemp("", "dbg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	d, err := db.Open(context.Background(), filepath.Join(dir, "browserpier.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })

	wb := newWireFakeBrowser()
	rt := sessionstest.New(dir)
	rt.Control = wb.handler()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	m, err := sessions.NewManager(d, rt, sessions.Layout{DataDir: dir, HostDataDir: dir, UID: os.Getuid(), GID: os.Getgid()}, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)

	p := profiles.New("web")
	p.DefaultMode = profiles.ModeAPI
	p.DevTools = enableDevTools
	if _, err := m.Profiles().Create(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	vp := profiles.New("shot")
	vp.DefaultMode = profiles.ModeVisual
	vp.DevTools = true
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
	return &debugFixture{
		t:     t,
		m:     m,
		tools: tools,
		wb:    wb,
		clock: clock,
		sess:  s,
		whoA:  Caller{TokenID: "tok-a", Agent: "agent-a"},
		whoB:  Caller{TokenID: "tok-b", Agent: "agent-b"},
	}
}

func (f *debugFixture) session() sessions.Session {
	s, ok := f.m.Live("web")
	if !ok {
		return f.sess
	}
	return s
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type testRecordHook struct {
	mu      sync.Mutex
	records []DebugRecord
	resets  []string
}

func (h *testRecordHook) OnRecord(_, _ string, rec DebugRecord) {
	h.mu.Lock()
	h.records = append(h.records, rec)
	h.mu.Unlock()
}

func (h *testRecordHook) OnReset(_, _, reason string) {
	h.mu.Lock()
	h.resets = append(h.resets, reason)
	h.mu.Unlock()
}

func (h *testRecordHook) snapshot() ([]DebugRecord, []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.records), slices.Clone(h.resets)
}

func TestDebugSessionInputValidation(t *testing.T) {
	f := newDebugFixture(t, true)
	ctx := context.Background()
	zero, tooBig, okTTL := 0, int(MaxDebugTTL/time.Second)+1, 60
	yes := true
	empty, spaces, ctrl, longLabel := "", "   ", "bad\nlabel", strings.Repeat("x", maxDebugLabelRunes+1)
	badLimit, bigLimit := 0, maxDebugStatusLimit+1

	cases := []DebugIn{
		{Action: ""},
		{Action: "pause"},
		{Action: "start", TTLSeconds: &zero},
		{Action: "start", TTLSeconds: &tooBig},
		{Action: "start", TabID: "badtab"},
		{Action: "start", Label: &empty},
		{Action: "start", After: "abcd-g1-e1"},
		{Action: "start", Limit: &okTTL},
		{Action: "status", TTLSeconds: &okTTL},
		{Action: "status", DisableCache: &yes},
		{Action: "status", TabID: "t1"},
		{Action: "status", Label: &empty},
		{Action: "status", After: "not-a-valid-id"},
		{Action: "status", Limit: &badLimit},
		{Action: "status", Limit: &bigLimit},
		{Action: "mark", Label: &empty},
		{Action: "mark", Label: &spaces},
		{Action: "mark", Label: &ctrl},
		{Action: "mark", Label: &longLabel},
		{Action: "mark", After: "abcd-g1-e1"},
		{Action: "clear", DisableCache: &yes},
		{Action: "stop", Limit: &okTTL},
	}
	for i, tc := range cases {
		if _, err := f.tools.Debug(ctx, f.session(), f.whoA, tc); !isStatus(err, http.StatusBadRequest) {
			t.Errorf("case %d (%+v): got %v, want 400", i, tc, err)
		}
	}
	_, dials, _, _ := f.wb.stats()
	if dials != 0 {
		t.Fatalf("invalid inputs dialed browser %d times", dials)
	}
}

func TestDebugSessionDisabledAndVisualSendNoCommands(t *testing.T) {
	// Disabled DevTools API profile refuses every action with 403 and sends no commands.
	f := newDebugFixture(t, false)
	ctx := context.Background()
	for _, action := range []string{"start", "status", "mark", "clear", "stop"} {
		if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: action}); !isStatus(err, http.StatusForbidden) {
			t.Errorf("disabled %s: got %v, want 403", action, err)
		}
	}
	_, dials, _, methods := f.wb.stats()
	if dials != 0 || len(methods) != 0 {
		t.Fatalf("disabled profile touched browser: dials=%d methods=%v", dials, methods)
	}

	// Visual mode refuses every action with 409 even when DevTools is enabled on profile.
	vis, _, err := f.m.Start(ctx, "shot", profiles.ModeVisual)
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"start", "status", "mark", "clear", "stop"} {
		if _, err := f.tools.Debug(ctx, vis, f.whoA, DebugIn{Action: action}); !isStatus(err, http.StatusConflict) {
			t.Errorf("visual %s: got %v, want 409", action, err)
		}
	}
	_, dials, _, methods = f.wb.stats()
	if dials != 0 || len(methods) != 0 {
		t.Fatalf("visual session touched browser: dials=%d methods=%v", dials, methods)
	}
}

func TestDebugSessionLifecycleBoundariesSanitizationAndExpiry(t *testing.T) {
	f := newDebugFixture(t, true)
	ctx := context.Background()

	const secret = "VaultTopSecret42"
	if err := f.m.RegisterSecret(f.sess.ID, secret); err != nil {
		t.Fatal(err)
	}

	hook := &testRecordHook{}
	unsub := f.tools.AddDebugHook(hook)
	defer unsub()

	disableCache := true
	ttl := 120
	startOut, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{
		Action:       "start",
		TTLSeconds:   &ttl,
		DisableCache: &disableCache,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(startOut, "<untrusted-content-") || !strings.Contains(startOut, "state: active") || !strings.Contains(startOut, "cache_disabled: true") {
		t.Fatalf("unexpected start output:\n%s", startOut)
	}

	open, dials, cacheStates, _ := f.wb.stats()
	if open != 1 || dials != 1 || !slices.Equal(cacheStates, []bool{true}) {
		t.Fatalf("after start: open=%d dials=%d cache=%v", open, dials, cacheStates)
	}

	// Mark boundary.
	f.clock.Advance(100 * time.Millisecond)
	lbl := "before submit " + secret
	markOut, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "mark", Label: &lbl})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(markOut, secret) || !strings.Contains(markOut, "mark before submit") {
		t.Fatalf("mark output:\n%s", markOut)
	}
	idRE := regexp.MustCompile(`([a-z][a-z0-9]{3}-g\d+-e\d+)`)
	firstID := idRE.FindString(markOut)
	if firstID == "" {
		t.Fatalf("missing generation-scoped ID in:\n%s", markOut)
	}

	// Explicit action boundary + delayed CDP console, network, navigation, popup + wrong-session event.
	f.clock.Advance(50 * time.Millisecond)
	f.tools.noteDebugAction(f.sess.ID, f.whoA.TokenID, "T1", "start", "1 step (click)")
	f.tools.noteDebugAction(f.sess.ID, f.whoA.TokenID, "T1", "end", "ok (1/1 steps)")
	f.tools.noteDebugAction(f.sess.ID, f.whoB.TokenID, "T1", "start", "other agent action")
	f.tools.noteDebugAction(f.sess.ID, f.whoA.TokenID, "T2", "start", "other target action")

	f.clock.Advance(50 * time.Millisecond)
	f.wb.pushEvent(`{"sessionId":"OTHER","method":"Runtime.consoleAPICalled","params":{"type":"error","args":[{"type":"string","value":"cross target leak"}]}}`)
	f.wb.pushEvent(`{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"r1","timestamp":10.0,"request":{"method":"POST","url":"https://api.example/orders?secret=` + secret + `"}}}`)
	f.wb.pushEvent(`{"sessionId":"S1","method":"Network.responseReceived","params":{"requestId":"r1","timestamp":10.05,"response":{"url":"https://api.example/orders?secret=` + secret + `","status":500}}}`)
	f.wb.pushEvent(`{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"r1","timestamp":10.10}}`)
	f.wb.pushEvent(`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"type":"error","args":[{"type":"string","value":"delayed error ` + secret + `"}]}}`)
	f.wb.pushEvent(`{"sessionId":"S1","method":"Page.frameNavigated","params":{"frame":{"id":"F1","loaderId":"L2","url":"https://app.example/result?token=abc"}}}`)
	f.wb.pushEvent(`{"sessionId":"S1","method":"Page.windowOpen","params":{"url":"https://auth.example/popup?code=123","userGesture":true}}`)

	waitUntil(t, "all 7 events recorded", func() bool {
		recs, _ := hook.snapshot()
		return len(recs) >= 7
	})

	// Full status check.
	statusOut, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "status"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(statusOut, "<untrusted-content-") {
		t.Fatalf("status not fenced:\n%s", statusOut)
	}
	for _, want := range []string{
		"mark before submit",
		"action:start 1 step (click)",
		"action:end ok (1/1 steps)",
		"network:completed POST status 500 100ms [URL withheld]",
		"console:error delayed error <hidden>",
		"navigation:document https://app.example/result",
		"popup:window_open user_gesture https://auth.example/popup",
	} {
		if !strings.Contains(statusOut, want) {
			t.Errorf("status missing %q:\n%s", want, statusOut)
		}
	}
	for _, bad := range []string{secret, "token=abc", "code=123", "cross target leak", "other agent action", "other target action"} {
		if strings.Contains(statusOut, bad) {
			t.Errorf("status leaked %q:\n%s", bad, statusOut)
		}
	}

	// Cursor read after firstID skips the mark and preserves monotonic order.
	afterOut, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "status", After: firstID})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(afterOut, "mark before submit") || !strings.Contains(afterOut, "action:start") {
		t.Fatalf("after cursor did not filter:\n%s", afterOut)
	}

	// Clear invalidates prior generation IDs.
	clearOut, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "clear"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(clearOut, "generation: 2") {
		t.Fatalf("clear did not bump generation:\n%s", clearOut)
	}
	if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "status", After: firstID}); !isStatus(err, http.StatusConflict) {
		t.Fatalf("stale pre-clear ID: got %v, want 409", err)
	}

	// New mark after clear gets generation 2 ID and strictly larger monotonic seq.
	postLbl := "after clear"
	postMark, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "mark", Label: &postLbl})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(postMark, "-g2-e") {
		t.Fatalf("post-clear mark missing g2 ID:\n%s", postMark)
	}

	// Stop detaches, reverses disableCache, and retains readable history until expiry.
	stopOut, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "stop"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stopOut, "state: stopped") || !strings.Contains(stopOut, "after clear") {
		t.Fatalf("stop output:\n%s", stopOut)
	}
	waitUntil(t, "server observes closed debug conn after stop", func() bool {
		open, _, _, _ := f.wb.stats()
		return open == 0
	})
	open, dials, cacheStates, _ = f.wb.stats()
	if open != 0 || dials != 1 || !slices.Equal(cacheStates, []bool{true, false}) {
		t.Fatalf("after stop: open=%d dials=%d cache=%v", open, dials, cacheStates)
	}
	// Late event after stop must not be written.
	f.wb.pushEvent(`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"type":"error","args":[{"type":"string","value":"late after stop"}]}}`)
	stoppedStatus, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "status"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stoppedStatus, "state: stopped") || !strings.Contains(stoppedStatus, "after clear") || strings.Contains(stoppedStatus, "late after stop") {
		t.Fatalf("stopped history:\n%s", stoppedStatus)
	}

	// Advance fake clock past TTL: retained history is purged on expiry.
	f.clock.Advance(130 * time.Second)
	expiredStatus, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "status"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(expiredStatus, "state: none") || strings.Contains(expiredStatus, "after clear") {
		t.Fatalf("expected expired status=none:\n%s", expiredStatus)
	}
	if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "status", After: firstID}); !isStatus(err, http.StatusConflict) {
		t.Fatalf("stale ID after expiry: got %v, want 409", err)
	}
}

func TestDebugSessionCrossAgentIsolation(t *testing.T) {
	f := newDebugFixture(t, true)
	ctx := context.Background()

	if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "start"}); err != nil {
		t.Fatal(err)
	}
	lbl := "agent-a-only"
	markOut, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "mark", Label: &lbl})
	if err != nil {
		t.Fatal(err)
	}
	idA := regexp.MustCompile(`([a-z][a-z0-9]{3}-g\d+-e\d+)`).FindString(markOut)

	// Agent B cannot see Agent A's recording, marks, or IDs.
	bStatus, err := f.tools.Debug(ctx, f.session(), f.whoB, DebugIn{Action: "status"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(bStatus, "state: none") || strings.Contains(bStatus, "agent-a-only") {
		t.Fatalf("agent B saw agent A recording:\n%s", bStatus)
	}
	if _, err := f.tools.Debug(ctx, f.session(), f.whoB, DebugIn{Action: "status", After: idA}); !isStatus(err, http.StatusConflict) {
		t.Fatalf("agent B using agent A ID: got %v, want 409", err)
	}
	for _, action := range []string{"mark", "clear", "stop", "start"} {
		if _, err := f.tools.Debug(ctx, f.session(), f.whoB, DebugIn{Action: action}); !isStatus(err, http.StatusConflict) {
			t.Fatalf("agent B %s while A active: got %v, want 409", action, err)
		}
	}

	// After A stops, A keeps its history and B can start its own isolated recording.
	if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "stop"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.tools.Debug(ctx, f.session(), f.whoB, DebugIn{Action: "start"}); err != nil {
		t.Fatalf("agent B start after A stopped: %v", err)
	}
	bStatus, err = f.tools.Debug(ctx, f.session(), f.whoB, DebugIn{Action: "status"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(bStatus, "state: active") || strings.Contains(bStatus, "agent-a-only") {
		t.Fatalf("agent B recording contaminated:\n%s", bStatus)
	}
	if _, err := f.tools.Debug(ctx, f.session(), f.whoB, DebugIn{Action: "stop"}); err != nil {
		t.Fatal(err)
	}
}

func TestDebugSessionHumanTakeoverAndHandoffPurge(t *testing.T) {
	for _, mode := range []string{"take_control", "handoff"} {
		t.Run(mode, func(t *testing.T) {
			f := newDebugFixture(t, true)
			ctx := context.Background()

			disableCache := true
			if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "start", DisableCache: &disableCache}); err != nil {
				t.Fatal(err)
			}
			lbl := "pre-takeover-mark"
			markOut, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "mark", Label: &lbl})
			if err != nil {
				t.Fatal(err)
			}
			preID := regexp.MustCompile(`([a-z][a-z0-9]{3}-g\d+-e\d+)`).FindString(markOut)

			var epoch uint64
			if mode == "take_control" {
				if err := f.m.TakeControl(f.sess.ID, sessions.AdminHolder); err != nil {
					t.Fatal(err)
				}
			} else {
				epoch, err = f.m.OpenHelp(f.sess.ID)
				if err != nil {
					t.Fatal(err)
				}
			}

			// Immediately on takeover return: CDP connection must be detached/closed and cache restored.
			waitUntil(t, "server observes closed debug conn on "+mode, func() bool {
				open, _, _, _ := f.wb.stats()
				return open == 0
			})
			open, dials, cacheStates, _ := f.wb.stats()
			if open != 0 {
				t.Fatalf("%s returned with %d open CDP connections", mode, open)
			}
			if !slices.Equal(cacheStates, []bool{true, false}) {
				t.Fatalf("%s did not restore cache: %v", mode, cacheStates)
			}
			// Debug calls refused while human has control or handoff is open.
			if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "status"}); !isStatus(err, http.StatusConflict) {
				t.Fatalf("status during %s: got %v, want 409", mode, err)
			}

			// Hand control back.
			if mode == "take_control" {
				f.m.ReleaseControl(f.sess.ID)
			} else {
				done, err := f.m.EndHandoff(f.sess.ID, epoch)
				if err != nil {
					t.Fatal(err)
				}
				if done != nil {
					<-done
				}
			}

			// Must never auto-resume, must have purged all prior events, and leave only intervention marker.
			open2, dials2, _, _ := f.wb.stats()
			if open2 != 0 || dials2 != dials {
				t.Fatalf("auto-resumed after %s: open=%d dials=%d (was %d)", mode, open2, dials2, dials)
			}
			statusOut, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "status"})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(statusOut, "state: intervened") || !strings.Contains(statusOut, "intervention:") {
				t.Fatalf("missing intervention marker:\n%s", statusOut)
			}
			if strings.Contains(statusOut, "pre-takeover-mark") {
				t.Fatalf("pre-takeover event was not purged:\n%s", statusOut)
			}
			if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "status", After: preID}); !isStatus(err, http.StatusConflict) {
				t.Fatalf("pre-takeover ID still accepted: %v", err)
			}
			if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "mark"}); !isStatus(err, http.StatusConflict) {
				t.Fatalf("mark accepted while intervened: %v", err)
			}

			// Explicit restart works cleanly.
			if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "start"}); err != nil {
				t.Fatalf("explicit restart after %s failed: %v", mode, err)
			}
			if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "stop"}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDebugSessionDisconnectRevocationDeletionAndShutdown(t *testing.T) {
	t.Run("disconnect", func(t *testing.T) {
		f := newDebugFixture(t, true)
		ctx := context.Background()
		if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "start"}); err != nil {
			t.Fatal(err)
		}
		lbl := "before-drop"
		if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "mark", Label: &lbl}); err != nil {
			t.Fatal(err)
		}
		f.wb.dropConn()
		waitUntil(t, "recording transitions to disconnected", func() bool {
			out, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "status"})
			return err == nil && strings.Contains(out, "stop_reason: disconnected")
		})
		out, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "status"})
		if err != nil || !strings.Contains(out, "before-drop") {
			t.Fatalf("disconnected history: %v\n%s", err, out)
		}
		open, dials, _, _ := f.wb.stats()
		if open != 0 || dials != 1 {
			t.Fatalf("disconnect leaked or auto-reconnected: open=%d dials=%d", open, dials)
		}
	})

	t.Run("token_revocation", func(t *testing.T) {
		f := newDebugFixture(t, true)
		ctx := context.Background()
		disableCache := true
		if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "start", DisableCache: &disableCache}); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(f.m.ConnectedTokens(), f.whoA.TokenID) {
			t.Fatalf("ConnectedTokens missing active debug token: %v", f.m.ConnectedTokens())
		}
		f.m.DisconnectToken(f.whoA.TokenID)
		waitUntil(t, "server observes closed debug conn on revoke", func() bool {
			open, _, _, _ := f.wb.stats()
			return open == 0
		})
		open, _, cacheStates, _ := f.wb.stats()
		if open != 0 || !slices.Equal(cacheStates, []bool{true, false}) {
			t.Fatalf("after revoke: open=%d cache=%v", open, cacheStates)
		}
		out, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "status"})
		if err != nil || !strings.Contains(out, "state: none") {
			t.Fatalf("recording survived token revocation: %v\n%s", err, out)
		}
	})

	t.Run("stop_session_and_delete_profile", func(t *testing.T) {
		f := newDebugFixture(t, true)
		ctx := context.Background()
		if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "start"}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.Stop(ctx, f.sess.ID); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, "server observes closed debug conn on session stop", func() bool {
			open, _, _, _ := f.wb.stats()
			return open == 0
		})
		open, _, _, _ := f.wb.stats()
		if open != 0 {
			t.Fatalf("session stop left %d open debug connections", open)
		}
		if err := f.m.DeleteProfile(ctx, "web"); err != nil {
			t.Fatal(err)
		}
		f.tools.debug.mu.Lock()
		rem := len(f.tools.debug.records)
		total := f.tools.debug.totalBytes
		f.tools.debug.mu.Unlock()
		if rem != 0 || total != 0 {
			t.Fatalf("records/bytes left after stop+delete: rem=%d total=%d", rem, total)
		}
	})

	t.Run("target_detach_and_oversize_recovery", func(t *testing.T) {
		f := newDebugFixture(t, true)
		ctx := context.Background()
		if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "start"}); err != nil {
			t.Fatal(err)
		}
		// Tab closes while browser-level WebSocket stays open.
		f.wb.pushEvent(`{"method":"Target.detachedFromTarget","params":{"sessionId":"S1"}}`)
		waitUntil(t, "recording transitions to disconnected on target detach", func() bool {
			out, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "status"})
			return err == nil && strings.Contains(out, "stop_reason: disconnected")
		})
		waitUntil(t, "browser-level debug conn closed on target detach", func() bool {
			open, _, _, _ := f.wb.stats()
			return open == 0
		})
		// A new start must succeed immediately without waiting for TTL expiry.
		if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "start"}); err != nil {
			t.Fatalf("start after target detach failed: %v", err)
		}
		// Exercise the real WebSocket reader above the recorder message cap.
		for _, value := range []string{strings.Repeat("x", 2<<20), "after overflow"} {
			if !f.wb.pushEvent(`{"method":"Runtime.consoleAPICalled","params":{"type":"error","args":[{"type":"string","value":"` + value + `"}]},"sessionId":"S1"}`) {
				t.Fatal("recorder connection closed")
			}
		}
		waitUntil(t, "oversize dropped and following event captured", func() bool {
			out, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "status"})
			return err == nil && strings.Contains(out, "state: active") && strings.Contains(out, "oversize=1,") && strings.Contains(out, "console:error after overflow")
		})
	})

	t.Run("token_check_revoked", func(t *testing.T) {
		f := newDebugFixture(t, true)
		ctx := context.Background()
		if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "start"}); err != nil {
			t.Fatal(err)
		}
		defer func() { _, _ = f.tools.Debug(ctx, f.session(), f.whoB, DebugIn{Action: "stop"}) }()
		f.m.SetTokenCheck(func(_ context.Context, tokenID string) error {
			if tokenID == f.whoA.TokenID {
				return sessions.ErrRevoked
			}
			return nil
		})
		for _, action := range []string{"status", "mark", "clear", "stop", "start"} {
			if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: action}); !isStatus(err, http.StatusUnauthorized) {
				t.Errorf("revoked token %s: got %v, want 401", action, err)
			}
		}
		f.m.DisconnectToken(f.whoA.TokenID)
		waitUntil(t, "conn closed after token revoke", func() bool {
			open, _, _, _ := f.wb.stats()
			return open == 0
		})
	})

	t.Run("shutdown", func(t *testing.T) {
		f := newDebugFixture(t, true)
		ctx := context.Background()
		disableCache := true
		if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "start", DisableCache: &disableCache}); err != nil {
			t.Fatal(err)
		}
		f.m.Close()
		waitUntil(t, "server observes closed debug conn on shutdown", func() bool {
			open, _, _, _ := f.wb.stats()
			return open == 0
		})
		open, _, cacheStates, _ := f.wb.stats()
		if open != 0 || !slices.Equal(cacheStates, []bool{true, false}) {
			t.Fatalf("shutdown did not detach/restore cache: open=%d cache=%v", open, cacheStates)
		}
	})
}

func TestDebugSessionFloodBackpressureAccountingAndRaces(t *testing.T) {
	f := newDebugFixture(t, true)
	ctx := context.Background()
	f.tools.SetDebugConfig(DebugConfig{
		DefaultTTL:    10 * time.Second,
		MaxTTL:        60 * time.Second,
		MaxEvents:     15,
		MaxBytes:      4096,
		GlobalBytes:   8192,
		MaxRecordings: 4,
		MaxWireBytes:  1024,
		RateBurst:     40,
		RatePerSec:    10,
	})

	// 1. Flood + oversize + malformed accounting check.
	if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "start"}); err != nil {
		t.Fatal(err)
	}
	for i := range 80 {
		f.wb.pushEvent(fmt.Sprintf(`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"type":"error","args":[{"type":"string","value":"flood message %d"}]}}`, i))
	}
	// Oversize frame (>1024 bytes) and malformed params.
	f.wb.pushEvent(`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"type":"error","args":[{"type":"string","value":"` + strings.Repeat("z", 1200) + `"}]}}`)
	f.wb.pushEvent(`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":"not-an-object"}`)

	waitUntil(t, "flood drops accounted", func() bool {
		f.tools.debug.mu.Lock()
		defer f.tools.debug.mu.Unlock()
		rec := f.tools.debug.records[debugKey{sessionID: f.sess.ID, tokenID: f.whoA.TokenID}]
		return rec != nil && rec.drops.Evicted > 0 && rec.drops.Backpressure > 0 && rec.drops.Oversize > 0 && rec.drops.Malformed > 0
	})

	// Verify exact memory and event caps.
	f.tools.debug.mu.Lock()
	rec := f.tools.debug.records[debugKey{sessionID: f.sess.ID, tokenID: f.whoA.TokenID}]
	gotEvents := len(rec.events)
	gotBytes := rec.bytes
	sumBytes := 0
	for _, ev := range rec.events {
		sumBytes += recordSize(ev)
	}
	totalBytes := f.tools.debug.totalBytes
	drops := rec.drops
	f.tools.debug.mu.Unlock()

	if gotEvents > 15 || gotBytes > 4096 || gotBytes != sumBytes || totalBytes != gotBytes {
		t.Fatalf("accounting invariant broken: events=%d bytes=%d sum=%d total=%d", gotEvents, gotBytes, sumBytes, totalBytes)
	}
	statusOut, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "status"})
	if err != nil {
		t.Fatal(err)
	}
	wantDrops := fmt.Sprintf("dropped: %d (evicted=%d, oversize=%d, backpressure=%d, malformed=%d)",
		drops.Total(), drops.Evicted, drops.Oversize, drops.Backpressure, drops.Malformed)
	if !strings.Contains(statusOut, wantDrops) {
		t.Fatalf("status drop counts mismatch, want %q in:\n%s", wantDrops, statusOut)
	}
	if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "stop"}); err != nil {
		t.Fatal(err)
	}

	// 2. Concurrent race: start / mark / clear / status / stop / flood / expire / takeover / cross-agent read.
	if err := f.m.RegisterSecret(f.sess.ID, "RaceSecret99"); err != nil {
		t.Fatal(err)
	}
	disableCache := true
	var wg sync.WaitGroup
	stopFlood := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stopFlood:
				return
			default:
				if i%3 == 0 {
					f.wb.pushEvent(fmt.Sprintf(`{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"r-%d","timestamp":%d.0,"request":{"method":"GET","url":"https://api.example/r/%d"}}}`, i, i+1, i))
					f.wb.pushEvent(fmt.Sprintf(`{"sessionId":"S1","method":"Network.loadingFinished","params":{"requestId":"r-%d","timestamp":%d.1}}`, i, i+1))
				} else {
					f.wb.pushEvent(fmt.Sprintf(`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"type":"warning","args":[{"type":"string","value":"race %d RaceSecret99"}]}}`, i))
				}
			}
		}
	}()

	var opWG sync.WaitGroup
	for g := range 4 {
		opWG.Add(1)
		go func(worker int) {
			defer opWG.Done()
			for i := range 15 {
				switch (worker + i) % 7 {
				case 0:
					_, _ = f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "start", DisableCache: &disableCache})
				case 1:
					lbl := fmt.Sprintf("m-%d-%d", worker, i)
					_, _ = f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "mark", Label: &lbl})
				case 2:
					_, _ = f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "clear"})
				case 3:
					_, _ = f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "status"})
				case 4:
					_, _ = f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "stop"})
				case 5:
					if out, err := f.tools.Debug(ctx, f.session(), f.whoB, DebugIn{Action: "status"}); err == nil {
						if strings.Contains(out, "race ") || strings.Contains(out, "m-") || strings.Contains(out, "RaceSecret99") {
							t.Errorf("cross-agent read leaked whoA data:\n%s", out)
						}
					}
				case 6:
					if err := f.m.TakeControl(f.sess.ID, sessions.AdminHolder); err == nil {
						f.m.ReleaseControl(f.sess.ID)
					}
				}
				if i%4 == 0 {
					f.clock.Advance(3 * time.Second)
				}
			}
		}(g)
	}
	opWG.Wait()
	f.m.ReleaseControl(f.sess.ID)
	close(stopFlood)
	wg.Wait()

	// Advance past any remaining TTL and wait for teardowns.
	f.clock.Advance(30 * time.Second)
	f.tools.debug.teardownWG.Wait()

	waitUntil(t, "server observes all debug conns closed after race", func() bool {
		open, _, _, _ := f.wb.stats()
		return open == 0
	})
	open, _, cacheStates, _ := f.wb.stats()
	if open != 0 {
		t.Fatalf("leaked %d open CDP connections after race", open)
	}
	trues, falses := 0, 0
	for _, v := range cacheStates {
		if v {
			trues++
		} else {
			falses++
		}
	}
	if trues > falses || (len(cacheStates) > 0 && cacheStates[len(cacheStates)-1]) {
		t.Fatalf("cache left disabled after race: true=%d false=%d (%v)", trues, falses, cacheStates)
	}
	f.tools.debug.mu.Lock()
	remRecs := len(f.tools.debug.records)
	remBytes := f.tools.debug.totalBytes
	f.tools.debug.mu.Unlock()
	if remRecs != 0 || remBytes != 0 {
		t.Fatalf("leaked memory after race+expire: recs=%d bytes=%d", remRecs, remBytes)
	}
}

func TestDebugSessionPendingRequestsOnStopAndNotOnTakeover(t *testing.T) {
	f := newDebugFixture(t, true)
	ctx := context.Background()
	if err := f.m.RegisterSecret(f.sess.ID, "PendingSecret"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "start"}); err != nil {
		t.Fatal(err)
	}
	f.wb.pushEvent(`{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"hung1","timestamp":10.0,"request":{"method":"POST","url":"https://api.example/hung?token=PendingSecret"}}}`)
	waitUntil(t, "in-flight request tracked", func() bool {
		out, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "status"})
		return err == nil && strings.Contains(out, "in_flight_requests: 1")
	})

	stopOut, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "stop"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stopOut, "network:pending POST in-flight") || !strings.Contains(stopOut, "[URL withheld]") || strings.Contains(stopOut, "PendingSecret") {
		t.Fatalf("expected scrubbed pending request in stop output:\n%s", stopOut)
	}

	// Human takeover must NOT retain pending requests.
	if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "start"}); err != nil {
		t.Fatal(err)
	}
	f.wb.pushEvent(`{"sessionId":"S1","method":"Network.requestWillBeSent","params":{"requestId":"hung2","timestamp":20.0,"request":{"method":"GET","url":"https://api.example/pre-takeover"}}}`)
	waitUntil(t, "second in-flight request tracked", func() bool {
		out, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "status"})
		return err == nil && strings.Contains(out, "in_flight_requests: 1")
	})
	if err := f.m.TakeControl(f.sess.ID, sessions.AdminHolder); err != nil {
		t.Fatal(err)
	}
	f.m.ReleaseControl(f.sess.ID)
	statusOut, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "status"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(statusOut, "state: intervened") || strings.Contains(statusOut, "network:pending") || strings.Contains(statusOut, "pre-takeover") {
		t.Fatalf("takeover retained pending request:\n%s", statusOut)
	}
}

func TestDebugSessionNavigateFailureBoundary(t *testing.T) {
	f := newDebugFixture(t, true)
	ctx := context.Background()
	if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "start"}); err != nil {
		t.Fatal(err)
	}
	// Back with empty history fails with 409 after emitting navigation:start:back.
	if _, err := f.tools.Navigate(ctx, f.session(), f.whoA, NavigateIn{Action: "back"}); !isStatus(err, http.StatusConflict) {
		t.Fatalf("navigate back with no history: got %v, want 409", err)
	}
	out, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "status"})
	if err != nil {
		t.Fatal(err)
	}
	startIdx := strings.Index(out, "navigation:start:back")
	failIdx := strings.Index(out, "navigation:failed:back")
	if startIdx < 0 || failIdx < 0 || failIdx <= startIdx {
		t.Fatalf("expected navigation:start:back followed by navigation:failed:back in:\n%s", out)
	}
	if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "stop"}); err != nil {
		t.Fatal(err)
	}
}

func TestDebugSessionHookDropAndEvictionOrder(t *testing.T) {
	t.Run("dropped_record_skips_hook", func(t *testing.T) {
		f := newDebugFixture(t, true)
		ctx := context.Background()
		f.tools.SetDebugConfig(DebugConfig{
			DefaultTTL:  60 * time.Second,
			MaxTTL:      60 * time.Second,
			MaxEvents:   10,
			MaxBytes:    64, // smaller than debugEventOverheadBytes (128)
			GlobalBytes: 1024,
		})
		hook := &testRecordHook{}
		unsub := f.tools.AddDebugHook(hook)
		defer unsub()

		if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "start"}); err != nil {
			t.Fatal(err)
		}
		lbl := "too-big"
		if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "mark", Label: &lbl}); err != nil {
			t.Fatal(err)
		}
		f.wb.pushEvent(`{"sessionId":"S1","method":"Runtime.consoleAPICalled","params":{"type":"error","args":[{"type":"string","value":"dropped err"}]}}`)
		waitUntil(t, "oversize drops recorded", func() bool {
			f.tools.debug.mu.Lock()
			defer f.tools.debug.mu.Unlock()
			rec := f.tools.debug.records[debugKey{sessionID: f.sess.ID, tokenID: f.whoA.TokenID}]
			return rec != nil && rec.drops.Oversize >= 2
		})
		recs, _ := hook.snapshot()
		if len(recs) != 0 {
			t.Fatalf("OnRecord fired for dropped events: %+v", recs)
		}
		if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "stop"}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("evict_stopped_before_intervened_and_notify_reset", func(t *testing.T) {
		f := newDebugFixture(t, true)
		ctx := context.Background()
		f.tools.SetDebugConfig(DebugConfig{
			DefaultTTL:    60 * time.Second,
			MaxTTL:        120 * time.Second,
			MaxRecordings: 2,
		})
		hook := &testRecordHook{}
		unsub := f.tools.AddDebugHook(hook)
		defer unsub()

		// Recording A becomes debugIntervened with an EARLIER expiresAt.
		if _, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "start"}); err != nil {
			t.Fatal(err)
		}
		if err := f.m.TakeControl(f.sess.ID, sessions.AdminHolder); err != nil {
			t.Fatal(err)
		}
		f.m.ReleaseControl(f.sess.ID)

		// Recording B becomes debugStopped with a LATER expiresAt.
		f.clock.Advance(2 * time.Second)
		if _, err := f.tools.Debug(ctx, f.session(), f.whoB, DebugIn{Action: "start"}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.tools.Debug(ctx, f.session(), f.whoB, DebugIn{Action: "stop"}); err != nil {
			t.Fatal(err)
		}

		// Recording C forces eviction at MaxRecordings=2: stopped (B) must be evicted before intervened (A).
		whoC := Caller{TokenID: "tok-c", Agent: "agent-c"}
		if _, err := f.tools.Debug(ctx, f.session(), whoC, DebugIn{Action: "start"}); err != nil {
			t.Fatal(err)
		}
		f.tools.debug.teardownWG.Wait()

		aOut, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "status"})
		if err != nil || !strings.Contains(aOut, "state: intervened") {
			t.Fatalf("intervened recording A should survive eviction over stopped B:\n%s (err=%v)", aOut, err)
		}
		bOut, err := f.tools.Debug(ctx, f.session(), f.whoB, DebugIn{Action: "status"})
		if err != nil || !strings.Contains(bOut, "state: none") {
			t.Fatalf("stopped recording B should have been evicted:\n%s (err=%v)", bOut, err)
		}
		waitUntil(t, "evicted OnReset hook fired", func() bool {
			_, resets := hook.snapshot()
			return slices.Contains(resets, "evicted")
		})

		// Verify pruneExpiredLocked fires OnReset("expired").
		f.tools.debug.mu.Lock()
		f.tools.debug.pruneExpiredLocked(f.clock.Now().Add(5 * time.Minute))
		f.tools.debug.mu.Unlock()
		f.tools.debug.teardownWG.Wait()
		waitUntil(t, "expired OnReset hook fired", func() bool {
			_, resets := hook.snapshot()
			return slices.Contains(resets, "expired")
		})
	})
}

func TestDebugSessionOrdinaryProfileUnchanged(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := newActPage(f.fb)
	f.fb.addTab("https://example.com/login", p.doc, true)
	r := f.refs()
	if _, err := f.act(Step{Action: "click", Ref: r["Sign in"]}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.tools.Navigate(ctx, f.session(), f.who, NavigateIn{URL: "https://example.com/after"}); err != nil {
		t.Fatal(err)
	}
	f.closedAfter()
	checkSent(t, f.fb)
}

func TestDebugTTLRejectsWrappedSeconds(t *testing.T) {
	// On 64-bit platforms these wrap into the allowed duration range.
	for _, raw := range []string{"18446744075", "-18446744072"} {
		n, err := strconv.Atoi(raw)
		if err != nil {
			continue
		}
		if err := (DebugIn{Action: "start", TTLSeconds: &n}).validate(); err == nil {
			t.Errorf("accepted out-of-range ttl_seconds %s", raw)
		}
	}
}

func TestDebugInactiveAppendUnderGlobalPressure(t *testing.T) {
	ds := newDebugStore(nil, nil)
	k := debugKey{sessionID: "session", tokenID: "agent"}
	rec := &debugRecording{key: k, epoch: "abcd", gen: 1, state: debugStopped, startedAt: time.Now()}
	ds.records[k] = rec
	event := DebugRecord{Kind: "network", SubKind: "pending"}
	if _, ok := ds.appendRecordLocked(rec, event, ds.now()); !ok {
		t.Fatal("initial append")
	}
	ds.cfg.GlobalBytes = rec.bytes
	if _, ok := ds.appendRecordLocked(rec, event, ds.now()); !ok || ds.records[k] != rec || len(rec.events) != 1 || rec.events[0].Seq != 2 || rec.bytes != ds.totalBytes {
		t.Fatal("late append evicted its own capture or lost byte accounting")
	}
	ds.removeRecordLocked(k, rec)
	if ds.totalBytes != 0 {
		t.Fatal("orphaned debug bytes")
	}
}

func TestDebugSetupConsumesLifetime(t *testing.T) {
	for _, delay := range []time.Duration{time.Second, 2 * time.Second} {
		t.Run(delay.String(), func(t *testing.T) {
			f := newDebugFixture(t, true)
			f.wb.mu.Lock()
			f.wb.onEnable = func() { f.clock.Advance(delay) }
			f.wb.mu.Unlock()
			ttl := 2
			_, err := f.tools.Debug(t.Context(), f.session(), f.whoA, DebugIn{Action: "start", TTLSeconds: &ttl})
			if delay == 2*time.Second {
				if !isStatus(err, http.StatusConflict) {
					t.Fatalf("expected expired setup refusal, got %v", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				f.clock.Advance(time.Second)
			}
			waitUntil(t, "debug socket closed by original deadline", func() bool {
				f.wb.mu.Lock()
				defer f.wb.mu.Unlock()
				return f.wb.openConns == 0
			})
		})
	}
}

func TestDebugDetachedDuringSetupAllowsImmediateRetry(t *testing.T) {
	f := newDebugFixture(t, true)
	f.wb.mu.Lock()
	f.wb.onEnable = func() {
		if !f.wb.pushEvent(`{"method":"Target.detachedFromTarget","params":{"sessionId":"S1"}}`) {
			t.Error("failed to detach during setup")
		}
	}
	f.wb.mu.Unlock()
	start := DebugIn{Action: "start"}
	if _, err := f.tools.Debug(t.Context(), f.session(), f.whoA, start); err == nil {
		t.Fatal("registered detached target")
	}
	ds := f.tools.debug
	ds.mu.Lock()
	records, active := len(ds.records), len(ds.sessionActive)
	ds.mu.Unlock()
	if records != 0 || active != 0 {
		t.Fatalf("after unsuccessful start: %d records, %d active", records, active)
	}
	f.wb.mu.Lock()
	f.wb.onEnable = nil
	f.wb.mu.Unlock()
	if _, err := f.tools.Debug(t.Context(), f.session(), f.whoA, start); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
}

func TestDebugBoundaryExpiryDoesNotWaitForTeardown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ds := newDebugStore(nil, nil)
		key := debugKey{sessionID: "session", tokenID: "token"}
		// Model a teardown whose completion is held until the action returns.
		done := make(chan struct{})
		defer close(done)
		ds.records[key] = &debugRecording{key: key, epoch: "old", state: debugActive, targetID: "tab", expiresAt: ds.now(), teardownDone: done}
		ds.sessionActive[key.sessionID] = key
		returned := make(chan struct{})
		go func() {
			ds.noteBoundary(key.sessionID, key.tokenID, "tab", "action", "start", "", "")
			close(returned)
		}()
		synctest.Wait()
		select {
		case <-returned:
			if len(ds.records) != 0 || len(ds.sessionActive) != 0 {
				t.Fatal("expired recording still registered")
			}
		default:
			t.Fatal("action blocked on teardown")
		}
	})
}
