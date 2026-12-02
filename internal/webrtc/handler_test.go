package webrtc

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	pion "github.com/pion/webrtc/v4"

	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/db"
	"github.com/Oni-giri/browser-pier/internal/keyplan"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
	"github.com/Oni-giri/browser-pier/internal/sessions/sessionstest"
)

// offerFixture is a running fake browser and a Handler for it.
func offerFixture(t *testing.T) (*Handler, *sessions.Manager, sessions.Session) {
	t.Helper()
	r := newOfferRig(t, nil, slog.New(slog.DiscardHandler))
	return r.h, r.m, r.s
}

// offerFixtureWith is offerFixture with routes of its own on the fake
// container's control socket, and log as the logger.
func offerFixtureWith(t *testing.T, routes func(*http.ServeMux), log *slog.Logger) (*Handler, *sessions.Manager, sessions.Session) {
	t.Helper()
	r := newOfferRig(t, routes, log)
	return r.h, r.m, r.s
}

// offerFixtureRuntime is offerFixtureWith, with the fake container
// runtime, for its knobs.
func offerFixtureRuntime(t *testing.T, routes func(*http.ServeMux), log *slog.Logger) (*Handler, *sessions.Manager, sessions.Session, *sessionstest.FakeRuntime) {
	t.Helper()
	r := newOfferRig(t, routes, log)
	return r.h, r.m, r.s, r.rt
}

// offerRig is offerFixture's parts; register adds routes to the fake
// browser's control socket, and log is the logger.
type offerRig struct {
	h     *Handler
	m     *sessions.Manager
	s     sessions.Session
	d     *sql.DB
	relay *Relay
	rt    *sessionstest.FakeRuntime
}

func newOfferRig(t *testing.T, register func(*http.ServeMux), log *slog.Logger) *offerRig {
	t.Helper()
	ctx := context.Background()
	dir, err := os.MkdirTemp("", "of")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	d, err := db.Open(ctx, filepath.Join(dir, "browserpier.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	rt := sessionstest.New(dir)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	if register != nil {
		register(mux)
	}
	rt.Control = mux
	m, err := sessions.NewManager(d, rt, sessions.Layout{DataDir: dir, HostDataDir: dir, UID: os.Getuid(), GID: os.Getgid()}, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	if _, err := m.Profiles().Create(ctx, profiles.New("google")); err != nil {
		t.Fatal(err)
	}
	s, _, err := m.Start(ctx, "google", "")
	if err != nil {
		t.Fatal(err)
	}
	relay, err := New(Options{Port: 0, IPs: []string{"127.0.0.1"}}, m.LiveStream, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = relay.Close() })
	return &offerRig{h: NewHandler(relay, m, nil, log), m: m, s: s, d: d, relay: relay, rt: rt}
}

func offer(h *Handler, o OfferOptions, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.Offer(rec, httptest.NewRequest(http.MethodPost, "/offer", strings.NewReader(body)), "google", o)
	return rec
}

func TestOfferWithControlThatFailsToConnectGivesControlBack(t *testing.T) {
	h, m, _ := offerFixture(t)
	if rec := offer(h, OfferOptions{Control: true, Holder: "viewer"}, `{"sdp": "not an offer"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad SDP: %d %s", rec.Code, rec.Body)
	}
	awaitHuman(t, m, false, 5*time.Second) // a viewer that never connected keeps no control
}

func TestOfferWithControlIsRefusedWhileSomeoneElseHasIt(t *testing.T) {
	h, m, s := offerFixture(t)
	if err := m.TakeControl(s.ID, "person"); err != nil {
		t.Fatal(err)
	}
	if rec := offer(h, OfferOptions{Control: true, Holder: "viewer"}, `{"sdp": "not an offer"}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Someone else") {
		t.Fatalf("control while someone else has it: %d %s", rec.Code, rec.Body)
	}
	if s, _ := m.Live("google"); !s.HumanControl || s.Viewers != 0 {
		t.Fatalf("the refused viewer changed control or still watches: %+v", s)
	}
}

// The Type button's call has time for the longest text the container
// takes (2,000 characters), however many of them the keyboard map lacks.
func TestTypeWaitFitsTheText(t *testing.T) {
	if got := typeWait(""); got != controlWait {
		t.Fatalf("no text: %s", got)
	}
	if got := typeWait(strings.Repeat("字", 2000)); got != 130*time.Second {
		t.Fatalf("2,000 characters: %s", got)
	}
	// Against the browser's own plan (keyplan.Estimate), the worst texts
	// still leave 9 s for the rest: every stretch's 13 characters all new
	// (2,000 different CJK characters, 154 stretches), or 14 letters
	// over and over (153).
	var cjk strings.Builder
	for i := range 2000 {
		cjk.WriteRune(rune(0x4e00 + i))
	}
	for _, text := range []string{cjk.String(), strings.Repeat("абвгдежзийклмн", 142) + "абвгдежзийкл", "é", strings.Repeat("a", 2000)} {
		est, n := keyplan.Estimate(text, false)
		if got := typeWait(text); got < est+9*time.Second {
			t.Errorf("%d characters, %d stretches: %s for an estimate of %s", len([]rune(text)), n, got, est)
		}
	}
}

// TestViewerTakesControlAsItsHolder (PROJ-184): Take control from a live
// view records that view's holder (the signed-in admin's, or the
// handoff link's), so the file chooser routes answer it and no other.
func TestViewerTakesControlAsItsHolder(t *testing.T) {
	h, m, s := offerFixture(t)
	admin := sessions.AdminHolder
	v := &viewer{h: h, session: s.ID, holder: admin, sock: m.Layout().ControlSocket("google")}
	var said []string
	v.message([]byte(`{"type":"take"}`), func(m string) { said = append(said, m) })
	if len(said) != 1 || !strings.Contains(said[0], `"on":true`) {
		t.Fatalf("take: %q", said)
	}
	if !m.ControlledBy(s.ID, admin) || m.ControlledBy(s.ID, sessions.HandoffHolder("h1")) {
		t.Fatal("control isn't the viewer's holder's alone")
	}
	v.message([]byte(`{"type":"release"}`), func(string) {})
	if m.ControlledBy(s.ID, admin) {
		t.Fatal("still in control after release")
	}
}

// inputLog records what reached the fake browser's /input routes.
type inputLog struct {
	mu   sync.Mutex
	hits []string
}

func (l *inputLog) register(mux *http.ServeMux) {
	mux.HandleFunc("POST /input/{what}", func(w http.ResponseWriter, r *http.Request) {
		l.mu.Lock()
		l.hits = append(l.hits, r.PathValue("what"))
		l.mu.Unlock()
		if r.PathValue("what") == "release" {
			sessionstest.AnswerLift(w, r) // a hand-back's lift fences the takeover
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func (l *inputLog) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.hits
	l.hits = nil
	return out
}

// TestStaleViewerLeavesTheNextHolderAlone (PROJ-184, review S1 and N1): a
// live view whose control ended behind its back (a handoff finished, or
// Hand back from another page) and someone else took it, whether the
// handoff link or another admin view: that view's input, lift, release,
// take and closing neither reach the browser nor end the new holder's
// control.
func TestStaleViewerLeavesTheNextHolderAlone(t *testing.T) {
	var in inputLog
	r := newOfferRig(t, in.register, slog.New(slog.DiscardHandler))
	for _, next := range []string{sessions.HandoffHolder("h1"), sessions.AdminHolder} {
		a := &viewer{h: r.h, session: r.s.ID, holder: sessions.AdminHolder, sock: r.m.Layout().ControlSocket("google")}
		var said []string
		send := func(msg string) {
			a.message([]byte(msg), func(m string) { said = append(said, m) })
		}
		send(`{"type":"take"}`)
		if !r.m.ControlledBy(r.s.ID, sessions.AdminHolder) {
			t.Fatalf("take: %q", said)
		}
		stale := a.turn
		r.m.ReleaseControl(r.s.ID) // the handoff finished, say
		if err := r.m.TakeControl(r.s.ID, next); err != nil {
			t.Fatal(err)
		}
		in.take()
		said = nil

		// Each on its own: the first that notices the view is stale
		// makes it forget its control.
		for _, msg := range []string{`{"type":"lift"}`, `{"type":"release"}`, "close", `{"type":"input","events":[{"t":"key","k":"a"}]}`, `{"type":"text","text":"hello"}`, `{"type":"take"}`} {
			a.control, a.turn = true, stale
			if msg == "close" {
				a.handBack()
			} else {
				send(msg)
			}
		}
		if got := in.take(); len(got) != 0 {
			t.Fatalf("next holder %q: the stale view reached the browser: %q", next, got)
		}
		if !r.m.ControlledBy(r.s.ID, next) {
			t.Fatalf("next holder %q lost control to the stale view", next)
		}
		if all := strings.Join(said, " "); !strings.Contains(all, `"on":false`) || !strings.Contains(all, "Someone else has control") || strings.Contains(all, `"on":true`) {
			t.Fatalf("the stale view was told %q", said)
		}
		r.m.ReleaseControl(r.s.ID)
		in.take() // that hand-back's own lift
	}

	// Its own control it still releases, keys lifted (by the hand-back).
	a := &viewer{h: r.h, session: r.s.ID, holder: sessions.AdminHolder, sock: r.m.Layout().ControlSocket("google")}
	a.message([]byte(`{"type":"take"}`), func(string) {})
	a.handBack()
	if r.m.ControlledBy(r.s.ID, sessions.AdminHolder) {
		t.Fatal("its own control kept after closing")
	}
	if got := in.take(); len(got) != 1 || got[0] != "release" {
		t.Fatalf("closing with control: %q", got)
	}
}

// TestViewerWithNoHolderSaysSo (review N3): a wiring mistake that offers
// control with no holder answers what went wrong, not "isn't running".
func TestViewerWithNoHolderSaysSo(t *testing.T) {
	h, _, s := offerFixture(t)
	if rec := offer(h, OfferOptions{Control: true}, `{"sdp": "not an offer"}`); rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "nobody") {
		t.Fatalf("offer with no holder: %d %s", rec.Code, rec.Body)
	}
	v := &viewer{h: h, session: s.ID}
	var said string
	v.message([]byte(`{"type":"take"}`), func(m string) { said = m })
	if !strings.Contains(said, "nobody") {
		t.Fatalf("take with no holder: %s", said)
	}
}

// TestAdminOfferTakesControlAsTheAdmin (review N1): the signed-in admin's
// /live/{profile}/offer, through a real WebRTC connection: Take control
// over its data channel holds control as AdminHolder, the holder the
// admin's file chooser routes ask for.
func TestAdminOfferTakesControlAsTheAdmin(t *testing.T) {
	r := newOfferRig(t, nil, slog.New(slog.DiscardHandler))
	ctx := context.Background()
	log := slog.New(slog.DiscardHandler)
	admin, err := auth.NewAdmin(ctx, r.d, "the-admin-password", log)
	if err != nil {
		t.Fatal(err)
	}
	web := auth.NewWeb(admin, auth.NewTokens(r.d), log, auth.WebOptions{CookieSecure: "auto"})
	mux := http.NewServeMux()
	NewHandler(r.relay, r.m, web, log).Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cookie, _, err := admin.NewSession(ctx, false, "test")
	if err != nil {
		t.Fatal(err)
	}

	pc, err := pion.NewPeerConnection(pion.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	if _, err := pc.AddTransceiverFromKind(pion.RTPCodecTypeVideo, pion.RTPTransceiverInit{Direction: pion.RTPTransceiverDirectionRecvonly}); err != nil {
		t.Fatal(err)
	}
	dc, err := pc.CreateDataChannel("input", nil)
	if err != nil {
		t.Fatal(err)
	}
	replies := make(chan string, 8)
	dc.OnMessage(func(m pion.DataChannelMessage) { replies <- string(m.Data) })
	opened := make(chan struct{})
	dc.OnOpen(func() { close(opened) })
	o, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered := pion.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(o); err != nil {
		t.Fatal(err)
	}
	<-gathered
	body, _ := json.Marshal(map[string]string{"sdp": pc.LocalDescription().SDP})
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/live/google/offer", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: auth.CookieName, Value: cookie})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var ans struct {
		SDP     string `json:"sdp"`
		Control bool   `json:"control"`
	}
	err = json.NewDecoder(resp.Body).Decode(&ans)
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || ans.Control {
		t.Fatalf("offer: %d %+v %v", resp.StatusCode, ans, err)
	}
	if err := pc.SetRemoteDescription(pion.SessionDescription{Type: pion.SDPTypeAnswer, SDP: ans.SDP}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-opened:
	case <-time.After(10 * time.Second):
		t.Fatal("data channel never opened")
	}
	if err := dc.SendText(`{"type":"take"}`); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-replies:
		if !strings.Contains(m, `"on":true`) {
			t.Fatalf("take: %s", m)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no answer to take")
	}
	if !r.m.ControlledBy(r.s.ID, sessions.AdminHolder) {
		t.Fatal("the admin's live view doesn't hold control as AdminHolder")
	}
}

// TestLiveJSRechecksHandingBackBeforeReload (#278): when the server closes
// the live view as a handoff begins ending, the 3 s reload timer must
// re-check handingBack / status.ending inside its callback so it doesn't
// reload a page that has transitioned to "Handing back…" meanwhile.
func TestLiveJSRechecksHandingBackBeforeReload(t *testing.T) {
	src := string(liveJS)
	idx := strings.Index(src, "pc.onconnectionstatechange =")
	if idx < 0 {
		t.Fatal("pc.onconnectionstatechange missing in live.js")
	}
	block := src[idx:]
	if end := strings.Index(block, "await pc.setLocalDescription"); end > 0 {
		block = block[:end]
	}
	tIdx := strings.Index(block, "setTimeout(")
	if tIdx < 0 {
		t.Fatal("setTimeout missing in pc.onconnectionstatechange")
	}
	cb := block[tIdx:]
	if !strings.Contains(cb, `"handingBack" in document.body.dataset`) || !strings.Contains(cb, "status.ending") {
		t.Fatalf("reload timer callback doesn't re-check handingBack and status.ending:\n%s", cb)
	}
}

// TestLiveJSControlAndHandoffDisconnectGuards verifies three live.js invariants:
//   - Ambiguous disconnects on handoff pages require an explicit user reload
//     ("Connection lost") rather than auto-reloading and stealing control back,
//     while explicit "replaced" messages still show "Opened in another tab".
//   - Status polls capture a monotonic controlSeq before fetch, discard stale
//     responses, and call lift() before clearing local control on an open dc.
//   - Late control grants are ignored once window.__bpHandingBack is set.
func TestLiveJSControlAndHandoffDisconnectGuards(t *testing.T) {
	src := string(liveJS)

	// 1. Handoff ambiguous disconnect calls failed("Connection lost") without reload.
	pcIdx := strings.Index(src, "pc.onconnectionstatechange =")
	if pcIdx < 0 {
		t.Fatal("pc.onconnectionstatechange missing in live.js")
	}
	pcBlock := src[pcIdx:]
	if end := strings.Index(pcBlock, "await pc.setLocalDescription"); end > 0 {
		pcBlock = pcBlock[:end]
	}
	handoffIdx := strings.Index(pcBlock, "if (isHandoff)")
	if handoffIdx < 0 {
		t.Fatal("handoff disconnect branch missing in pc.onconnectionstatechange")
	}
	timeoutIdx := strings.Index(pcBlock, "setTimeout(")
	if timeoutIdx < 0 || handoffIdx > timeoutIdx {
		t.Fatal("handoff disconnect branch must precede admin auto-reload timer")
	}
	handoffBranch := pcBlock[handoffIdx:timeoutIdx]
	if !strings.Contains(handoffBranch, `failed("Connection lost")`) || !strings.Contains(handoffBranch, "return;") {
		t.Fatalf("handoff disconnect branch does not fail without auto-reload:\n%s", handoffBranch)
	}
	if strings.Contains(handoffBranch, "location.reload") {
		t.Fatalf("handoff disconnect branch must never auto-reload:\n%s", handoffBranch)
	}
	if !strings.Contains(src, `failed("Opened in another tab")`) {
		t.Fatal(`missing "Opened in another tab" message for replaced handoff tab`)
	}

	// 2. Out-of-order status poll guard + lift before clearing control.
	pollIdx := strings.Index(src, "async function poll()")
	if pollIdx < 0 {
		t.Fatal("poll() missing in live.js")
	}
	pollEnd := strings.Index(src[pollIdx:], "async function iceServers()")
	if pollEnd < 0 {
		t.Fatal("iceServers() missing after poll() in live.js")
	}
	pollBlock := src[pollIdx : pollIdx+pollEnd]
	for _, want := range []string{"const seq = controlSeq;", "seq !== controlSeq", "lift()"} {
		if !strings.Contains(pollBlock, want) {
			t.Fatalf("poll() missing %q:\n%s", want, pollBlock)
		}
	}
	if strings.Index(pollBlock, "lift()") > strings.Index(pollBlock, "control = false;") {
		t.Fatalf("poll() must call lift() before clearing control:\n%s", pollBlock)
	}

	// 3. Late control grant guard for window.__bpHandingBack.
	if !strings.Contains(src, "window.__bpHandingBack") {
		t.Fatal("live.js does not check window.__bpHandingBack")
	}
	if !strings.Contains(src, "if (answer.control && !isHandingBack())") {
		t.Fatal("connect() does not guard answer.control against isHandingBack()")
	}
}
