package sessions

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/capture"
	"github.com/Oni-giri/browser-pier/internal/sessions/sessionstest"
)

// fakeCapClock is a thread-safe controllable clock and timer driver shared
// between sessions.Manager, capture.Store, and capture.Capturer in tests.
type fakeCapClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeCapTimer
}

type fakeCapTimer struct {
	clk     *fakeCapClock
	when    time.Time
	fn      func()
	stopped bool
	fired   bool
}

func (t *fakeCapTimer) Stop() bool {
	t.clk.mu.Lock()
	defer t.clk.mu.Unlock()
	wasActive := !t.stopped && !t.fired
	t.stopped = true
	return wasActive
}

func newFakeCapClock(start time.Time) *fakeCapClock {
	return &fakeCapClock{now: start}
}

func (c *fakeCapClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeCapClock) AfterFunc(d time.Duration, fn func()) capture.Timer {
	c.mu.Lock()
	t := &fakeCapTimer{clk: c, when: c.now.Add(d), fn: fn}
	c.timers = append(c.timers, t)
	c.mu.Unlock()
	return t
}

func (c *fakeCapClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []*fakeCapTimer
	for _, t := range c.timers {
		if !t.stopped && !t.fired && !t.when.After(c.now) {
			t.fired = true
			due = append(due, t)
		}
	}
	c.mu.Unlock()
	for _, t := range due {
		t.fn()
	}
}

// buildTestOggPage builds a minimal valid Ogg page for unit tests.
func buildTestOggPage(headerType byte, granule uint64, serial, seq uint32, payload []byte) []byte {
	var segs []byte
	rem := len(payload)
	for rem >= 255 {
		segs = append(segs, 255)
		rem -= 255
	}
	segs = append(segs, byte(rem))
	var buf bytes.Buffer
	buf.WriteString("OggS")
	buf.WriteByte(0)
	buf.WriteByte(headerType)
	var b8 [8]byte
	binary.LittleEndian.PutUint64(b8[:], granule)
	buf.Write(b8[:])
	var b4 [4]byte
	binary.LittleEndian.PutUint32(b4[:], serial)
	buf.Write(b4[:])
	binary.LittleEndian.PutUint32(b4[:], seq)
	buf.Write(b4[:])
	buf.Write([]byte{0, 0, 0, 0}) // CRC placeholder (framing check doesn't need CRC)
	buf.WriteByte(byte(len(segs)))
	buf.Write(segs)
	buf.Write(payload)
	return buf.Bytes()
}

// buildTestOpusStream returns valid OpusHead + OpusTags + one audio data page.
func buildTestOpusStream(serial uint32, payload []byte) []byte {
	opusHead := make([]byte, 19)
	copy(opusHead[0:8], "OpusHead")
	opusHead[8] = 1
	opusHead[9] = 1 // mono
	binary.LittleEndian.PutUint32(opusHead[12:16], 48000)

	opusTags := make([]byte, 16)
	copy(opusTags[0:8], "OpusTags")
	binary.LittleEndian.PutUint32(opusTags[8:12], 0)
	binary.LittleEndian.PutUint32(opusTags[12:16], 0)

	var out bytes.Buffer
	out.Write(buildTestOggPage(0x02, 0, serial, 0, opusHead))
	out.Write(buildTestOggPage(0x00, 0, serial, 1, opusTags))
	out.Write(buildTestOggPage(0x00, 960, serial, 2, payload))
	return out.Bytes()
}

type fakeCapDialer struct {
	mu    sync.Mutex
	dials int
	ch    chan *io.PipeWriter
}

func newFakeCapDialer() *fakeCapDialer {
	return &fakeCapDialer{ch: make(chan *io.PipeWriter, 32)}
}

func (d *fakeCapDialer) dial(ctx context.Context, _ string, _ bool) (io.ReadCloser, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	pr, pw := io.Pipe()
	d.mu.Lock()
	d.dials++
	d.mu.Unlock()
	select {
	case d.ch <- pw:
	default:
	}
	go func() {
		<-ctx.Done()
		_ = pw.Close()
	}()
	return pr, nil
}

func captureFixture(t *testing.T, enabled bool) (*fixture, *capture.Capturer, *capture.Store, *fakeCapDialer, *fakeCapClock) {
	t.Helper()
	f := newFixture(t)
	clk := newFakeCapClock(time.Unix(1_800_000_000, 0))
	f.m.now = clk.Now

	st := capture.NewStore(filepath.Join(f.dir, "captures"), slog.New(slog.DiscardHandler))
	st.Free = func() (int64, error) { return 1 << 40, nil }
	st.SetClock(clk.Now)
	t.Cleanup(st.Close)

	dialer := newFakeCapDialer()
	cap := capture.NewCapturer(st, dialer.dial, slog.New(slog.DiscardHandler))
	cap.SetClock(clk.Now, clk.AfterFunc)
	t.Cleanup(cap.Close)

	f.m.SetCapturer(cap, st)

	p, err := f.m.Profiles().Get(context.Background(), "google")
	if err != nil {
		t.Fatal(err)
	}
	p.AllowSoundCapture = enabled
	p.AutoStop = 15 * time.Minute
	if _, err := f.m.Profiles().Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	return f, cap, st, dialer, clk
}

func TestCaptureOutlastsAutoStopAndReleasesAtMaxMinutes(t *testing.T) {
	f, _, st, _, clk := captureFixture(t, true)
	ctx := context.Background()
	s := f.start(f.m)

	// Invalid max_minutes bounds.
	if _, err := f.m.StartCapture(ctx, s.ID, "tok-a", "whisper-bot", -1, nil); !errors.Is(err, capture.ErrInvalidMaxMinutes) {
		t.Fatalf("maxMinutes=-1: err=%v, want ErrInvalidMaxMinutes", err)
	}
	if _, err := f.m.StartCapture(ctx, s.ID, "tok-a", "whisper-bot", 121, nil); !errors.Is(err, capture.ErrInvalidMaxMinutes) {
		t.Fatalf("maxMinutes=121: err=%v, want ErrInvalidMaxMinutes", err)
	}

	// Default max_minutes (45m) outlasts 15m auto-stop.
	info, err := f.m.StartCapture(ctx, s.ID, "tok-a", "whisper-bot", 0, nil)
	if err != nil {
		t.Fatalf("StartCapture: %v", err)
	}
	if info.MaxMinutes != capture.DefaultMaxMinutes {
		t.Fatalf("MaxMinutes = %d, want %d", info.MaxMinutes, capture.DefaultMaxMinutes)
	}
	snap, ok := f.m.Live("google")
	if !ok || snap.CapturingBy != "whisper-bot" || len(snap.InUseBy) != 0 {
		t.Fatalf("Live = %+v, want CapturingBy=whisper-bot and empty InUseBy", snap)
	}

	// Advance 40 minutes (> 15m AutoStop): browser must stay running.
	for _, step := range []time.Duration{15 * time.Minute, 15 * time.Minute, 10 * time.Minute} {
		clk.Advance(step)
		f.m.stopIdle(ctx)
		if _, ok := f.m.Live("google"); !ok {
			t.Fatalf("browser stopped while capturing (elapsed step %v)", step)
		}
	}

	// Advance remaining 5 minutes to 45m: abandoned capture stops at max_minutes.
	clk.Advance(5 * time.Minute)
	eventually(t, "capture to end at default max_minutes", func() bool {
		_, active := f.m.CaptureStatus(s.ID)
		snap, ok := f.m.Live("google")
		return ok && !active && snap.CapturingBy == ""
	})
	got, err := st.GetInSession("google", s.ID, info.ID)
	if err != nil || got.State != capture.StateEnded || got.StopReason != "max_minutes" {
		t.Fatalf("stored capture = %+v, err=%v; want ended/max_minutes", got, err)
	}

	// Auto-stop countdown starts fresh from when the capture ended (15m).
	clk.Advance(14 * time.Minute)
	f.m.stopIdle(ctx)
	if _, ok := f.m.Live("google"); !ok {
		t.Fatal("browser stopped before auto-stop elapsed after capture ended")
	}
	clk.Advance(2 * time.Minute)
	f.m.stopIdle(ctx)
	if _, ok := f.m.Live("google"); ok {
		t.Fatal("browser was not released for idle stop after max_minutes")
	}

	// Custom max_minutes up to 120m.
	s2 := f.start(f.m)
	info2, err := f.m.StartCapture(ctx, s2.ID, "tok-a", "whisper-bot", 120, nil)
	if err != nil {
		t.Fatalf("StartCapture(120): %v", err)
	}
	if info2.MaxMinutes != 120 {
		t.Fatalf("MaxMinutes = %d, want 120", info2.MaxMinutes)
	}
	clk.Advance(119 * time.Minute)
	f.m.stopIdle(ctx)
	if _, ok := f.m.Live("google"); !ok {
		t.Fatal("browser stopped at 119m during 120m capture")
	}
	if _, active := f.m.CaptureStatus(s2.ID); !active {
		t.Fatal("120m capture ended early at 119m")
	}
	clk.Advance(1 * time.Minute)
	eventually(t, "120m capture to end at max_minutes", func() bool {
		_, active := f.m.CaptureStatus(s2.ID)
		return !active
	})
	clk.Advance(16 * time.Minute)
	f.m.stopIdle(ctx)
	if _, ok := f.m.Live("google"); ok {
		t.Fatal("browser still running after 120m capture released it")
	}
}

func TestCaptureGateEdges(t *testing.T) {
	t.Run("TakeControl closes before returning and reopens only after clipboard emptied", func(t *testing.T) {
		f, _, _, _, clk := captureFixture(t, true)
		var (
			mu     sync.Mutex
			events []string
		)
		note := func(e string) {
			mu.Lock()
			events = append(events, e)
			mu.Unlock()
		}
		f.m.capGateHook = func(_ string, allow bool, why capture.Reason) {
			if allow {
				note("gate:open")
			} else {
				note("gate:closed:" + string(why))
			}
		}

		var sessionID string
		mux := http.NewServeMux()
		mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
		mux.HandleFunc("POST /input/release", func(w http.ResponseWriter, r *http.Request) {
			note("fenced")
			sessionstest.AnswerLift(w, r)
		})
		mux.HandleFunc("DELETE /input/clipboard", func(w http.ResponseWriter, _ *http.Request) {
			// Gate must still be closed while clipboard is being emptied, even if
			// PauseRecording or RefreshCapture pokes the gate meanwhile.
			if resume, err := f.m.PauseRecording(sessionID); err == nil {
				resume()
			}
			_ = f.m.RefreshCapture(context.Background(), "google")
			active, paused, _ := f.m.CaptureState(sessionID)
			if !active || !paused {
				t.Errorf("during clipboard empty: active=%v paused=%v, want active=true paused=true", active, paused)
			}
			note("emptied")
			w.WriteHeader(http.StatusNoContent)
		})
		f.rt.Control = mux

		s := f.start(f.m)
		sessionID = s.ID
		if _, err := f.m.StartCapture(context.Background(), s.ID, "tok-a", "agent-a", 45, nil); err != nil {
			t.Fatal(err)
		}

		// Hold a breakable lease so TakeControl waits after locking.
		ls, err := f.m.PageLease(context.Background(), s.ID, "tok-a")
		if err != nil {
			t.Fatal(err)
		}
		ls.Breakable()
		clk.Advance(takeOverAfter + time.Second)
		go func() { <-ls.Ctx.Done(); time.Sleep(20 * time.Millisecond); ls.Release() }()

		stopPoll := make(chan struct{})
		polled := make(chan struct{})
		go func() {
			defer close(polled)
			for {
				select {
				case <-stopPoll:
					return
				default:
				}
				if done, err := humanInput(f.m, s.ID); err == nil {
					done()
					note("person-has-it")
					return
				}
			}
		}()

		if err := f.m.TakeControl(s.ID, "person"); err != nil {
			t.Fatal(err)
		}
		note("take-returned")
		active, paused, tokName := f.m.CaptureState(s.ID)
		if !active || !paused || tokName != "agent-a" {
			t.Fatalf("CaptureState after TakeControl = (%v, %v, %q), want (true, true, agent-a)", active, paused, tokName)
		}
		eventually(t, "poller to see human control", func() bool {
			select {
			case <-polled:
				return true
			default:
				return false
			}
		})
		close(stopPoll)

		f.m.ReleaseControl(s.ID)
		note("release-returned")

		active, paused, _ = f.m.CaptureState(s.ID)
		if !active || paused {
			t.Fatalf("CaptureState after ReleaseControl = (%v, %v), want (true, false)", active, paused)
		}

		mu.Lock()
		got := slices.Clone(events)
		mu.Unlock()

		idx := func(target string) int { return slices.Index(got, target) }
		closedIdx := idx("gate:closed:person")
		personIdx := idx("person-has-it")
		takeIdx := idx("take-returned")
		fencedIdx := idx("fenced")
		emptiedIdx := idx("emptied")
		openIdx := idx("gate:open")

		if closedIdx < 0 || personIdx < 0 || takeIdx < 0 || closedIdx > personIdx || closedIdx > takeIdx {
			t.Fatalf("gate did not close before TakeControl/human input: events=%v", got)
		}
		if fencedIdx < 0 || emptiedIdx < 0 || openIdx < 0 || openIdx < fencedIdx || openIdx < emptiedIdx {
			t.Fatalf("gate reopened before fence and clipboard empty: events=%v", got)
		}
	})

	t.Run("Handoff opening and resolution with and without person takeover", func(t *testing.T) {
		f, _, _, _, _ := captureFixture(t, true)
		var (
			mu     sync.Mutex
			events []string
		)
		note := func(e string) {
			mu.Lock()
			events = append(events, e)
			mu.Unlock()
		}
		f.m.capGateHook = func(_ string, allow bool, why capture.Reason) {
			if allow {
				note("gate:open")
			} else {
				note("gate:closed:" + string(why))
			}
		}

		mux := http.NewServeMux()
		mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
		mux.HandleFunc("POST /input/release", func(w http.ResponseWriter, r *http.Request) {
			note("fenced")
			sessionstest.AnswerLift(w, r)
		})
		mux.HandleFunc("DELETE /input/clipboard", func(w http.ResponseWriter, _ *http.Request) {
			note("emptied")
			w.WriteHeader(http.StatusNoContent)
		})
		f.rt.Control = mux

		s := f.start(f.m)
		if _, err := f.m.StartCapture(context.Background(), s.ID, "tok-a", "agent-a", 45, nil); err != nil {
			t.Fatal(err)
		}

		// Case A: handoff opened, person takes control via link, then EndHandoff.
		epoch, err := f.m.OpenHelp(s.ID)
		if err != nil {
			t.Fatal(err)
		}
		note("open-help-returned")
		if _, err := f.m.TakeControlTurnByLink(s.ID, HandoffHolder("h1"), epoch); err != nil {
			t.Fatal(err)
		}
		done, err := f.m.EndHandoff(s.ID, epoch)
		if err != nil {
			t.Fatal(err)
		}
		if done == nil {
			t.Fatal("EndHandoff returned nil done channel while person had control")
		}
		<-done
		note("handoff-ended")

		mu.Lock()
		got := slices.Clone(events)
		events = nil
		mu.Unlock()

		idx := func(target string) int { return slices.Index(got, target) }
		if idx("gate:closed:handoff") < 0 || idx("gate:closed:handoff") > idx("open-help-returned") {
			t.Fatalf("handoff gate did not close before OpenHelp returned: %v", got)
		}
		if idx("gate:open") < 0 || idx("gate:open") < idx("emptied") || idx("gate:open") < idx("fenced") {
			t.Fatalf("handoff gate reopened before fence & clipboard empty: %v", got)
		}

		// Case B: handoff opened, no person took control, EndHandoff reopens directly.
		epoch2, err := f.m.OpenHelp(s.ID)
		if err != nil {
			t.Fatal(err)
		}
		active, paused, _ := f.m.CaptureState(s.ID)
		if !active || !paused {
			t.Fatalf("during handoff2: active=%v paused=%v", active, paused)
		}
		done2, err := f.m.EndHandoff(s.ID, epoch2)
		if err != nil {
			t.Fatal(err)
		}
		if done2 != nil {
			<-done2
		}
		active, paused, _ = f.m.CaptureState(s.ID)
		if !active || paused {
			t.Fatalf("after handoff2: active=%v paused=%v, want active & unpaused", active, paused)
		}
	})

	t.Run("HoldSession and PauseRecording close before returning and support nesting", func(t *testing.T) {
		f, _, _, _, _ := captureFixture(t, true)
		var (
			mu     sync.Mutex
			events []string
		)
		note := func(e string) {
			mu.Lock()
			events = append(events, e)
			mu.Unlock()
		}
		f.m.capGateHook = func(_ string, allow bool, why capture.Reason) {
			if allow {
				note("gate:open")
			} else {
				note("gate:closed:" + string(why))
			}
		}

		s := f.start(f.m)
		if _, err := f.m.StartCapture(context.Background(), s.ID, "tok-a", "agent-a", 45, nil); err != nil {
			t.Fatal(err)
		}

		// Nested HoldSession.
		rel1, err := f.m.HoldSession(s.ID)
		if err != nil {
			t.Fatal(err)
		}
		note("hold1-returned")
		rel2, err := f.m.HoldSession(s.ID)
		if err != nil {
			t.Fatal(err)
		}
		rel1()
		if _, paused, _ := f.m.CaptureState(s.ID); !paused {
			t.Fatal("gate reopened while nested hold still active")
		}
		rel2()
		note("hold2-released")
		if _, paused, _ := f.m.CaptureState(s.ID); paused {
			t.Fatal("gate stayed closed after all holds released")
		}

		// Nested PauseRecording.
		res1, err := f.m.PauseRecording(s.ID)
		if err != nil {
			t.Fatal(err)
		}
		note("pause1-returned")
		res2, err := f.m.PauseRecording(s.ID)
		if err != nil {
			t.Fatal(err)
		}
		res1()
		if _, paused, _ := f.m.CaptureState(s.ID); !paused {
			t.Fatal("gate reopened while nested pause still active")
		}
		res2()
		note("pause2-resumed")
		if _, paused, _ := f.m.CaptureState(s.ID); paused {
			t.Fatal("gate stayed closed after all pauses resumed")
		}

		mu.Lock()
		got := slices.Clone(events)
		mu.Unlock()
		want := []string{
			"gate:closed:held", "hold1-returned", "gate:open", "hold2-released",
			"gate:closed:paused", "pause1-returned", "gate:open", "pause2-resumed",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("events = %v, want %v", got, want)
		}
	})
}

func TestCaptureSwitchOffStopsAndRejects(t *testing.T) {
	f, _, st, _, _ := captureFixture(t, false)
	ctx := context.Background()
	s := f.start(f.m)

	// Switch off by default rejects start.
	if _, err := f.m.StartCapture(ctx, s.ID, "tok-a", "agent-a", 45, nil); !errors.Is(err, ErrCaptureDisabled) {
		t.Fatalf("StartCapture with switch off = %v, want ErrCaptureDisabled", err)
	}

	// Admin turns switch on + RefreshCapture.
	p, _ := f.m.Profiles().Get(ctx, "google")
	p.AllowSoundCapture = true
	if _, err := f.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := f.m.RefreshCapture(ctx, "google"); err != nil {
		t.Fatal(err)
	}

	info, err := f.m.StartCapture(ctx, s.ID, "tok-a", "agent-a", 45, nil)
	if err != nil {
		t.Fatalf("StartCapture after switch on: %v", err)
	}

	// Admin turns switch off -> stops running capture immediately (reason "off").
	p.AllowSoundCapture = false
	if _, err := f.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := f.m.RefreshCapture(ctx, "google"); err != nil {
		t.Fatal(err)
	}

	if _, active := f.m.CaptureStatus(s.ID); active {
		t.Fatal("capture still active after turning switch off")
	}
	if snap, _ := f.m.Live("google"); snap.CapturingBy != "" {
		t.Fatalf("CapturingBy = %q after switch off, want empty", snap.CapturingBy)
	}
	got, err := st.GetInSession("google", s.ID, info.ID)
	if err != nil || got.State != capture.StateEnded || got.StopReason != "off" {
		t.Fatalf("stored capture = %+v, err=%v; want ended/off", got, err)
	}

	// New start rejected again.
	if _, err := f.m.StartCapture(ctx, s.ID, "tok-a", "agent-a", 45, nil); !errors.Is(err, ErrCaptureDisabled) {
		t.Fatalf("StartCapture after switch off = %v, want ErrCaptureDisabled", err)
	}
}

func TestCaptureTokenIsolationAndRevocation(t *testing.T) {
	f, _, st, _, _ := captureFixture(t, true)
	ctx := context.Background()
	s := f.start(f.m)

	info, err := f.m.StartCapture(ctx, s.ID, "tok-a", "secret-agent-name", 45, nil)
	if err != nil {
		t.Fatal(err)
	}

	// ConnectedTokens includes capturing token.
	if !slices.Contains(f.m.ConnectedTokens(), "tok-a") {
		t.Fatalf("ConnectedTokens = %v, want tok-a included", f.m.ConnectedTokens())
	}

	// Second token gets ErrCaptureActive without leaking owner name or ID.
	_, err = f.m.StartCapture(ctx, s.ID, "tok-b", "other-agent", 45, nil)
	if !errors.Is(err, capture.ErrCaptureActive) {
		t.Fatalf("2nd token StartCapture = %v, want ErrCaptureActive", err)
	}
	if strings.Contains(err.Error(), "secret-agent-name") || strings.Contains(err.Error(), "tok-a") {
		t.Fatalf("ErrCaptureActive leaked owner: %q", err.Error())
	}

	// Second token cannot stop Token A's capture (gets ErrNotFound).
	if _, err := f.m.StopCapture(s.ID, "tok-b", "", false); !errors.Is(err, capture.ErrNotFound) {
		t.Fatalf("other token StopCapture = %v, want ErrNotFound", err)
	}
	if _, active := f.m.CaptureStatus(s.ID); !active {
		t.Fatal("other token's failed StopCapture stopped the capture")
	}

	// Admin can stop any capture.
	stopped, err := f.m.StopCapture(s.ID, "", "", true)
	if err != nil || stopped.ID != info.ID || stopped.StopReason != "admin" {
		t.Fatalf("admin StopCapture = %+v, err=%v; want admin stop", stopped, err)
	}
	if slices.Contains(f.m.ConnectedTokens(), "tok-a") {
		t.Fatalf("ConnectedTokens still has tok-a after stop: %v", f.m.ConnectedTokens())
	}

	// DisconnectToken stops an active capture owned by that token immediately.
	info2, err := f.m.StartCapture(ctx, s.ID, "tok-a", "secret-agent-name", 45, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.m.DisconnectToken("tok-b") // other token: must not affect tok-a
	if _, active := f.m.CaptureStatus(s.ID); !active {
		t.Fatal("revoking tok-b stopped tok-a's capture")
	}
	f.m.DisconnectToken("tok-a")
	if _, active := f.m.CaptureStatus(s.ID); active {
		t.Fatal("capture still active after DisconnectToken")
	}
	if snap, _ := f.m.Live("google"); snap.CapturingBy != "" {
		t.Fatalf("CapturingBy = %q after revoke", snap.CapturingBy)
	}
	if slices.Contains(f.m.ConnectedTokens(), "tok-a") {
		t.Fatalf("ConnectedTokens still contains revoked tok-a: %v", f.m.ConnectedTokens())
	}
	got2, err := st.GetInSession("google", s.ID, info2.ID)
	if err != nil || got2.State != capture.StateEnded || got2.StopReason != "revoked" {
		t.Fatalf("stored after revoke = %+v, err=%v; want ended/revoked", got2, err)
	}

	// Concurrent revocation during StartCapture via checkToken returning false.
	seenInConnected := false
	_, err = f.m.StartCapture(ctx, s.ID, "tok-revoked", "doomed", 45, func() bool {
		seenInConnected = slices.Contains(f.m.ConnectedTokens(), "tok-revoked")
		return false
	})
	if !errors.Is(err, ErrRevoked) {
		t.Fatalf("StartCapture with checkToken=false: err=%v, want ErrRevoked", err)
	}
	if !seenInConnected {
		t.Fatal("token was not visible in ConnectedTokens during checkToken")
	}
	if _, active := f.m.CaptureStatus(s.ID); active {
		t.Fatal("revoked StartCapture left a capture active")
	}
	if snap, _ := f.m.Live("google"); snap.CapturingBy != "" {
		t.Fatalf("CapturingBy = %q after revoked StartCapture", snap.CapturingBy)
	}
	if slices.Contains(f.m.ConnectedTokens(), "tok-revoked") {
		t.Fatalf("ConnectedTokens leaked tok-revoked: %v", f.m.ConnectedTokens())
	}

	// Concurrent DisconnectToken racing inside checkToken (even if checkToken returns true).
	_, err = f.m.StartCapture(ctx, s.ID, "tok-race", "raced", 45, func() bool {
		f.m.DisconnectToken("tok-race")
		return true
	})
	if !errors.Is(err, ErrRevoked) {
		t.Fatalf("StartCapture with DisconnectToken during checkToken: err=%v, want ErrRevoked", err)
	}
	if _, active := f.m.CaptureStatus(s.ID); active {
		t.Fatal("raced StartCapture left a capture active")
	}

	// SetTokenCheck fallback when checkToken is nil.
	f.m.SetTokenCheck(func(context.Context, string) error { return ErrRevoked })
	_, err = f.m.StartCapture(ctx, s.ID, "tok-check", "checked", 45, nil)
	f.m.SetTokenCheck(nil)
	if !errors.Is(err, ErrRevoked) {
		t.Fatalf("StartCapture with SetTokenCheck returning ErrRevoked: err=%v, want ErrRevoked", err)
	}
}

func TestCaptureCapacityAndNoRoomError(t *testing.T) {
	f, _, _, _, clk := captureFixture(t, true)
	ctx := context.Background()
	f.profile("github", 15*time.Minute)

	const oneBrowser = 1 << 30
	f.rt.Memory = oneBrowser
	f.m.SetMemoryLimit(oneBrowser, oneBrowser)

	s := f.start(f.m)
	if _, err := f.m.StartCapture(ctx, s.ID, "tok-a", "whisper-bot", 45, nil); err != nil {
		t.Fatal(err)
	}

	// Advance time so the browser would be evictable if it weren't capturing.
	clk.Advance(10 * time.Minute)

	// Starting another browser must fail with NoRoomError reporting "capturing (whisper-bot)".
	_, _, err := f.m.Start(ctx, "github", "")
	var nr *NoRoomError
	if !errors.As(err, &nr) {
		t.Fatalf("Start(github) = %v, want *NoRoomError", err)
	}
	found := false
	for _, u := range nr.Running {
		if u.Profile == "google" {
			found = true
			if u.Why != "capturing (whisper-bot)" {
				t.Fatalf("NoRoomError Running[google].Why = %q, want %q", u.Why, "capturing (whisper-bot)")
			}
		}
	}
	if !found {
		t.Fatalf("NoRoomError.Running missing google: %+v", nr.Running)
	}

	// Stopping the capture releases the browser so eviction can proceed.
	if _, err := f.m.StopCapture(s.ID, "tok-a", "", false); err != nil {
		t.Fatal(err)
	}
	clk.Advance(time.Second)
	if _, _, err := f.m.Start(ctx, "github", ""); err != nil {
		t.Fatalf("Start(github) after capture stopped: %v", err)
	}
	if _, ok := f.m.Live("google"); ok {
		t.Fatal("google was not evicted after capture ended")
	}
}

func TestCaptureActivityLog(t *testing.T) {
	// Direct formatting check matching the spec example.
	gotFmt := formatCaptureStopped(capture.CaptureInfo{
		DurationSeconds: 12 * 60,
		TotalBytes:      3 << 20,
	})
	if gotFmt != "Stopped a capture (12 min, 3 MB)" {
		t.Fatalf("formatCaptureStopped = %q, want %q", gotFmt, "Stopped a capture (12 min, 3 MB)")
	}

	f, _, st, dialer, clk := captureFixture(t, true)
	ctx := context.Background()
	s := f.start(f.m)

	// 1. Agent start and agent stop -> both KindAction AND in RecentCalls.
	callCtx := WithCall(ctx, f.m.NewCall("tok-a", "whisper-bot", "start_capture"))
	if _, err := f.m.StartCapture(callCtx, s.ID, "tok-a", "whisper-bot", 45, nil); err != nil {
		t.Fatal(err)
	}
	pw := <-dialer.ch
	if _, err := pw.Write(buildTestOpusStream(1, bytes.Repeat([]byte{0xab}, 2048))); err != nil {
		t.Fatal(err)
	}
	// The capturer reads what was written in its own goroutine: wait until
	// it has counted some, so a loaded runner never stops it first.
	eventually(t, "capture bytes counted", func() bool {
		info, active := f.m.CaptureStatus(s.ID)
		return active && info.TotalBytes > 0
	})
	clk.Advance(2 * time.Minute)
	stopped, err := f.m.StopCapture(s.ID, "tok-a", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if stopped.TotalBytes == 0 {
		t.Fatal("expected non-zero bytes written before StopCapture")
	}

	rc := f.m.RecentCalls(s.ID, "tok-a", 10)
	if len(rc) != 2 {
		t.Fatalf("RecentCalls = %+v, want 2 entries (start + stop)", rc)
	}
	if !strings.HasPrefix(rc[0].What, "Stopped a capture (2 min, ") {
		t.Fatalf("RecentCalls[0].What = %q, want Stopped a capture (2 min, ...)", rc[0].What)
	}
	if rc[1].What != "Started a capture" {
		t.Fatalf("RecentCalls[1].What = %q, want Started a capture", rc[1].What)
	}

	// 2. Non-agent endings (max_minutes, revoked, off, admin, no_room, session_ended)
	// must be KindCapture in fixed words and NEVER appear in RecentCalls.
	checkNonAgentEnd := func(name string, trigger func(id string), wantSub string) {
		t.Helper()
		info, err := f.m.StartCapture(ctx, s.ID, "tok-b", "bot-b", 45, nil)
		if err != nil {
			t.Fatalf("%s StartCapture: %v", name, err)
		}
		trigger(info.ID)
		eventually(t, name+" capture end", func() bool {
			_, active := f.m.CaptureStatus(s.ID)
			return !active
		})
		// Ensure tok-b's RecentCalls only has "Started a capture", never the fixed-word end.
		for _, c := range f.m.RecentCalls(s.ID, "tok-b", 20) {
			if strings.Contains(c.What, wantSub) {
				t.Fatalf("%s: non-agent end %q leaked into RecentCalls", name, c.What)
			}
		}
		acts := f.m.Activity(s.ID)
		found := false
		for _, a := range acts {
			if a.Kind == KindCapture && strings.Contains(a.What, wantSub) && a.Agent == "" && a.TokenID == "" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("%s: Activity missing KindCapture entry containing %q; got %+v", name, wantSub, acts)
		}
	}

	checkNonAgentEnd("max_minutes", func(string) { clk.Advance(45 * time.Minute) }, "time limit")
	checkNonAgentEnd("revoked", func(string) { f.m.DisconnectToken("tok-b") }, "token revoked")
	checkNonAgentEnd("admin", func(string) {
		if _, err := f.m.StopCapture(s.ID, "", "", true); err != nil {
			t.Errorf("admin stop: %v", err)
		}
	}, "from the app")
	checkNonAgentEnd("off", func(string) {
		p, _ := f.m.Profiles().Get(ctx, "google")
		p.AllowSoundCapture = false
		_, _ = f.m.Profiles().Update(ctx, p)
		_ = f.m.RefreshCapture(ctx, "google")
		// Turn back on for subsequent checks.
		p.AllowSoundCapture = true
		_, _ = f.m.Profiles().Update(ctx, p)
		_ = f.m.RefreshCapture(ctx, "google")
	}, "turned off")

	// no_room ending: drain any earlier dialed pipes before starting.
	for len(dialer.ch) > 0 {
		<-dialer.ch
	}
	st.SetLimits(capture.Limits{MaxBytes: 10, MinFree: 0, Retention: 24 * time.Hour})
	checkNonAgentEnd("no_room", func(string) {
		pw := <-dialer.ch
		_, _ = pw.Write(buildTestOpusStream(2, bytes.Repeat([]byte{0xcd}, 512)))
	}, "no room")
	st.SetLimits(capture.DefaultLimits)

	// session_ended ending -> archived into kept Runs!
	if _, err := f.m.StartCapture(ctx, s.ID, "tok-b", "bot-b", 45, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Stop(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	runs := f.m.Runs("google")
	if len(runs) == 0 {
		t.Fatal("expected kept run after Stop")
	}
	foundEnded := false
	for _, e := range runs[0].Entries {
		if e.Kind == KindCapture && strings.Contains(e.What, "browser stopped") {
			foundEnded = true
			break
		}
	}
	if !foundEnded {
		t.Fatalf("kept run missing session_ended KindCapture entry: %+v", runs[0].Entries)
	}
}

func TestCaptureStreamAndDeleteProfileAndReconcile(t *testing.T) {
	f, _, st, _, _ := captureFixture(t, true)
	ctx := context.Background()

	var (
		mu       sync.Mutex
		gotPaths []string
	)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /audio", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotPaths = append(gotPaths, r.URL.RequestURI())
		mu.Unlock()
		if r.URL.Query().Get("fail") == "1" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ogg-bytes"))
	})
	f.rt.Control = mux

	s := f.start(f.m)

	// CaptureStream dials /audio and /audio?handover=1.
	for _, handover := range []bool{false, true} {
		rc, err := f.m.CaptureStream(ctx, "google", handover)
		if err != nil {
			t.Fatalf("CaptureStream(handover=%v): %v", handover, err)
		}
		b, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || string(b) != "ogg-bytes" {
			t.Fatalf("CaptureStream body = %q, err=%v", b, err)
		}
	}
	mu.Lock()
	paths := slices.Clone(gotPaths)
	mu.Unlock()
	if !slices.Equal(paths, []string{"/audio", "/audio?handover=1"}) {
		t.Fatalf("CaptureStream requested %v, want [/audio /audio?handover=1]", paths)
	}

	// Start and stop a capture so files exist on disk under captures/google/.
	info, err := f.m.StartCapture(ctx, s.ID, "tok-a", "agent-a", 45, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.StopCapture(s.ID, "tok-a", "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Stop(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	if got := st.ListProfile("google"); len(got) != 1 || got[0].ID != info.ID {
		t.Fatalf("ListProfile(google) = %+v", got)
	}

	// Reconcile removes captures of deleted profiles and loads AllowSoundCapture.
	ghostDir := filepath.Join(f.dir, "captures", "ghost", "aaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbb")
	if err := os.MkdirAll(ghostDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ixBytes, _ := json.Marshal(capture.CaptureInfo{
		ID:        "bbbbbbbbbbbbbbbbbbbbbbbb",
		SessionID: "aaaaaaaaaaaaaaaaaaaaaaaa",
		Profile:   "ghost",
		State:     capture.StateRunning,
	})
	if err := os.WriteFile(filepath.Join(ghostDir, "index.json"), ixBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Start a browser, close manager (simulating restart), then Reconcile in a new Manager.
	s2 := f.start(f.m)
	f.m.Close()

	m2 := f.manager()
	st2 := capture.NewStore(filepath.Join(f.dir, "captures"), slog.New(slog.DiscardHandler))
	st2.Free = func() (int64, error) { return 1 << 40, nil }
	t.Cleanup(st2.Close)
	cap2 := capture.NewCapturer(st2, newFakeCapDialer().dial, slog.New(slog.DiscardHandler))
	t.Cleanup(cap2.Close)
	m2.SetCapturer(cap2, st2)
	if m2.CaptureStore() != st2 {
		t.Fatal("CaptureStore() mismatch")
	}

	var fenceCount atomic.Int32
	mux.HandleFunc("POST /input/release", func(w http.ResponseWriter, r *http.Request) {
		fenceCount.Add(1)
		sessionstest.AnswerLift(w, r)
	})
	mux.HandleFunc("DELETE /input/clipboard", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	if err := m2.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "captures", "ghost")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted profile's captures survived Reconcile: %v", err)
	}
	// Picked up session has AllowSoundCapture loaded, so StartCapture works.
	if _, err := m2.StartCapture(ctx, s2.ID, "tok-a", "agent-a", 45, nil); err != nil {
		t.Fatalf("StartCapture after Reconcile: %v", err)
	}
	if _, err := m2.Stop(ctx, s2.ID); err != nil {
		t.Fatal(err)
	}

	// DeleteProfile: failure moving captures aside leaves profile and captures intact.
	capDir := filepath.Join(f.dir, "captures")
	if err := os.Chmod(capDir, 0o500); err != nil {
		t.Fatal(err)
	}
	delErr := m2.DeleteProfile(ctx, "google")
	_ = os.Chmod(capDir, 0o700)
	if delErr == nil {
		t.Fatal("DeleteProfile succeeded with unwritable captures folder")
	}
	if _, err := m2.Profiles().Get(ctx, "google"); err != nil {
		t.Fatalf("profile lost after failed DeleteProfile: %v", err)
	}
	if len(st2.ListProfile("google")) == 0 {
		t.Fatal("captures lost after failed DeleteProfile")
	}

	// DeleteProfile succeeds and removes captures.
	if err := m2.DeleteProfile(ctx, "google"); err != nil {
		t.Fatalf("DeleteProfile: %v", err)
	}
	if got := st2.ListProfile("google"); len(got) != 0 {
		t.Fatalf("captures survived DeleteProfile: %+v", got)
	}
	if entries, _ := os.ReadDir(capDir); len(entries) != 0 {
		t.Fatalf("leftover entries in captures/: %v", entries)
	}
}

func TestCaptureStartRefusedDuringHumanControlAndHold(t *testing.T) {
	f, _, _, _, clk := captureFixture(t, true)
	ctx := context.Background()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("POST /input/release", func(w http.ResponseWriter, r *http.Request) {
		sessionstest.AnswerLift(w, r)
	})
	mux.HandleFunc("DELETE /input/clipboard", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	f.rt.Control = mux

	s := f.start(f.m)

	// 1. Direct refusal while a person has control in live view (l.human == true).
	if err := f.m.TakeControl(s.ID, AdminHolder); err != nil {
		t.Fatalf("TakeControl: %v", err)
	}
	f.m.mu.Lock()
	beforeAct := f.m.findLocked(s.ID).lastActivity
	f.m.mu.Unlock()
	clk.Advance(30 * time.Second)
	actsBefore := len(f.m.Activity(s.ID))

	if _, err := f.m.StartCapture(ctx, s.ID, "tok-a", "agent-a", 45, nil); !errors.Is(err, ErrHumanDriving) {
		t.Fatalf("StartCapture during TakeControl = %v, want ErrHumanDriving", err)
	}
	if _, active := f.m.CaptureStatus(s.ID); active {
		t.Fatal("capture started while human had control")
	}
	f.m.mu.Lock()
	afterAct := f.m.findLocked(s.ID).lastActivity
	f.m.mu.Unlock()
	if !afterAct.Equal(beforeAct) {
		t.Fatalf("lastActivity changed during refused StartCapture: %v -> %v", beforeAct, afterAct)
	}
	if got := len(f.m.Activity(s.ID)); got != actsBefore {
		t.Fatalf("activity count changed during refused StartCapture: %d -> %d", actsBefore, got)
	}
	f.m.ReleaseControl(s.ID)

	// 2. Direct refusal while session is held (l.holds > 0).
	relHold, err := f.m.HoldSession(s.ID)
	if err != nil {
		t.Fatalf("HoldSession: %v", err)
	}
	if _, err := f.m.StartCapture(ctx, s.ID, "tok-a", "agent-a", 45, nil); !errors.Is(err, ErrSessionHeld) {
		t.Fatalf("StartCapture during HoldSession = %v, want ErrSessionHeld", err)
	}
	if _, active := f.m.CaptureStatus(s.ID); active {
		t.Fatal("capture started while session held")
	}
	relHold()

	// 3. Recheck after re-locking m.mu: TakeControl races inside checkToken.
	_, err = f.m.StartCapture(ctx, s.ID, "tok-a", "agent-a", 45, func() bool {
		if err := f.m.TakeControl(s.ID, AdminHolder); err != nil {
			t.Errorf("TakeControl in checkToken: %v", err)
		}
		return true
	})
	if !errors.Is(err, ErrHumanDriving) {
		t.Fatalf("StartCapture raced with TakeControl = %v, want ErrHumanDriving", err)
	}
	if _, active := f.m.CaptureStatus(s.ID); active {
		t.Fatal("capture started despite TakeControl racing during checkToken")
	}
	f.m.ReleaseControl(s.ID)

	// 4. Recheck after re-locking m.mu: HoldSession races inside checkToken.
	var relRaceHold func()
	_, err = f.m.StartCapture(ctx, s.ID, "tok-a", "agent-a", 45, func() bool {
		var herr error
		relRaceHold, herr = f.m.HoldSession(s.ID)
		if herr != nil {
			t.Errorf("HoldSession in checkToken: %v", herr)
		}
		return true
	})
	if !errors.Is(err, ErrSessionHeld) {
		t.Fatalf("StartCapture raced with HoldSession = %v, want ErrSessionHeld", err)
	}
	if _, active := f.m.CaptureStatus(s.ID); active {
		t.Fatal("capture started despite HoldSession racing during checkToken")
	}
	if relRaceHold != nil {
		relRaceHold()
	}

	// 5. Recheck after re-locking m.mu: OpenHelp races inside checkToken.
	var epoch uint64
	_, err = f.m.StartCapture(ctx, s.ID, "tok-a", "agent-a", 45, func() bool {
		var herr error
		epoch, herr = f.m.OpenHelp(s.ID)
		if herr != nil {
			t.Errorf("OpenHelp in checkToken: %v", herr)
		}
		return true
	})
	if !errors.Is(err, ErrHandedOver) {
		t.Fatalf("StartCapture raced with OpenHelp = %v, want ErrHandedOver", err)
	}
	if _, active := f.m.CaptureStatus(s.ID); active {
		t.Fatal("capture started despite OpenHelp racing during checkToken")
	}
	if done, err := f.m.EndHandoff(s.ID, epoch); err != nil {
		t.Fatalf("EndHandoff: %v", err)
	} else if done != nil {
		<-done
	}

	// 6. After hand-back and hold release, StartCapture succeeds cleanly.
	if _, err := f.m.StartCapture(ctx, s.ID, "tok-a", "agent-a", 45, nil); err != nil {
		t.Fatalf("StartCapture after release: %v", err)
	}
}

func TestCaptureStartingProtectsIdleAndRecapEndsUnconditionally(t *testing.T) {
	f, _, st, _, clk := captureFixture(t, true)
	ctx := context.Background()
	s := f.start(f.m)

	// Advance past AutoStop (15m) so the browser would be evicted if idleLocked > 0.
	clk.Advance(20 * time.Minute)

	// While StartCapture is in its unlocked checkToken window (l.capStarting == true),
	// idleLocked must be 0 and stopIdle must NOT stop the browser.
	inCheck := make(chan struct{})
	proceed := make(chan struct{})
	startDone := make(chan error, 1)
	var capID string
	go func() {
		info, err := f.m.StartCapture(ctx, s.ID, "tok-a", "agent-a", 45, func() bool {
			close(inCheck)
			<-proceed
			return true
		})
		capID = info.ID
		startDone <- err
	}()

	<-inCheck
	f.m.mu.Lock()
	l := f.m.findLocked(s.ID)
	idle := l.idleLocked(clk.Now())
	starting := l.capStarting
	f.m.mu.Unlock()
	if !starting || idle != 0 {
		close(proceed)
		t.Fatalf("during checkToken: capStarting=%v idle=%v, want true and 0", starting, idle)
	}
	f.m.stopIdle(ctx)
	if _, ok := f.m.Live("google"); !ok {
		close(proceed)
		t.Fatal("stopIdle evicted browser while StartCapture was in checkToken (capStarting)")
	}
	close(proceed)
	if err := <-startDone; err != nil {
		t.Fatalf("StartCapture: %v", err)
	}

	// Verify recapGateLocked calls EndSession unconditionally on Stopping/non-live
	// even if l.capAllow is already false and l.capWhy is already capture.Off.
	f.m.mu.Lock()
	l = f.m.findLocked(s.ID)
	l.capAllow = false
	l.capWhy = capture.Off
	f.m.mu.Unlock()

	if _, err := f.m.Stop(ctx, s.ID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, active := f.m.CaptureStatus(s.ID); active {
		t.Fatal("capture stayed active after Stop despite recapGateLocked")
	}
	got, err := st.GetInSession("google", s.ID, capID)
	if err != nil || got.State != capture.StateEnded || got.StopReason != "session_ended" {
		t.Fatalf("stored capture after Stop = %+v, err=%v; want ended/session_ended", got, err)
	}
}

type fakeVideoCapDialer struct {
	mu      sync.Mutex
	dials   int
	regions []*capture.Region
	ch      chan *io.PipeWriter
}

func newFakeVideoCapDialer() *fakeVideoCapDialer {
	return &fakeVideoCapDialer{ch: make(chan *io.PipeWriter, 32)}
}

func (d *fakeVideoCapDialer) dial(ctx context.Context, _ string, region *capture.Region, _ bool) (io.ReadCloser, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	pr, pw := io.Pipe()
	d.mu.Lock()
	d.dials++
	if region != nil {
		r := *region
		d.regions = append(d.regions, &r)
	} else {
		d.regions = append(d.regions, nil)
	}
	d.mu.Unlock()
	select {
	case d.ch <- pw:
	default:
	}
	go func() {
		<-ctx.Done()
		_ = pw.Close()
	}()
	return pr, nil
}

func TestVideoCaptureRegionClampingAndLifecycle(t *testing.T) {
	f, cap, st, _, _ := captureFixture(t, true)
	vidDialer := newFakeVideoCapDialer()
	cap.SetVideoDialer(vidDialer.dial)

	ctx := context.Background()
	s := f.start(f.m)
	if s.Width < 100 || s.Height < 100 {
		t.Fatalf("unexpected test session screen size %dx%d", s.Width, s.Height)
	}

	// 1. Invalid regions are rejected with capture.ErrInvalidRegion.
	for _, bad := range []capture.Region{
		{X: 0, Y: 0, W: 0, H: 100},
		{X: 0, Y: 0, W: 1, H: 100},
		{X: s.Width, Y: 0, W: 100, H: 100},
		{X: s.Width - 1, Y: 0, W: 50, H: 50},
		{X: -100, Y: 0, W: 100, H: 100},
	} {
		r := bad
		if _, err := f.m.StartCaptureWithOptions(ctx, s.ID, "tok-a", "agent-a", StartCaptureOptions{
			Video:  true,
			Region: &r,
		}, nil); !errors.Is(err, capture.ErrInvalidRegion) {
			t.Fatalf("StartCaptureWithOptions(%+v) = %v, want ErrInvalidRegion", bad, err)
		}
	}

	// 2. Valid region gets clamped to session screen and rounded down to even.
	reqReg := capture.Region{X: -10, Y: 50, W: 301, H: 201}
	info, err := f.m.StartCaptureWithOptions(ctx, s.ID, "tok-a", "agent-a", StartCaptureOptions{
		MaxMinutes: 30,
		Video:      true,
		Region:     &reqReg,
	}, nil)
	if err != nil {
		t.Fatalf("StartCaptureWithOptions: %v", err)
	}
	wantReg := capture.Region{X: 0, Y: 50, W: 290, H: 200}
	if !info.Video || info.Region == nil || *info.Region != wantReg {
		t.Fatalf("info = %+v, want Video=true Region=%+v", info, wantReg)
	}
	// Wait for video dialer to receive the clamped region.
	select {
	case <-vidDialer.ch:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for video dial")
	}
	vidDialer.mu.Lock()
	gotReg := vidDialer.regions[0]
	vidDialer.mu.Unlock()
	if gotReg == nil || *gotReg != wantReg {
		t.Fatalf("video dialer region = %+v, want %+v", gotReg, wantReg)
	}

	// 3. TakeControl pauses video capture; ReleaseControl reopens it.
	if err := f.m.TakeControl(s.ID, "person"); err != nil {
		t.Fatal(err)
	}
	if active, paused, _ := f.m.CaptureState(s.ID); !active || !paused {
		t.Fatalf("during takeover: active=%v paused=%v, want true/true", active, paused)
	}
	f.m.ReleaseControl(s.ID)
	if active, paused, _ := f.m.CaptureState(s.ID); !active || paused {
		t.Fatalf("after release: active=%v paused=%v, want true/false", active, paused)
	}

	// 4. Token revocation stops video capture immediately.
	f.m.DisconnectToken("tok-a")
	if _, active := f.m.CaptureStatus(s.ID); active {
		t.Fatal("video capture still active after DisconnectToken")
	}
	got, err := st.GetInSession("google", s.ID, info.ID)
	if err != nil || got.State != capture.StateEnded || got.StopReason != "revoked" || !got.Video {
		t.Fatalf("after revoke: got=%+v err=%v", got, err)
	}

	// 5. Turning AllowSoundCapture off stops an active video capture.
	info2, err := f.m.StartCaptureWithOptions(ctx, s.ID, "tok-b", "agent-b", StartCaptureOptions{Video: true}, nil)
	if err != nil {
		t.Fatalf("StartCaptureWithOptions(whole screen): %v", err)
	}
	if !info2.Video || info2.Region != nil {
		t.Fatalf("whole-screen video info = %+v", info2)
	}
	p, _ := f.m.Profiles().Get(ctx, "google")
	p.AllowSoundCapture = false
	if _, err := f.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := f.m.RefreshCapture(ctx, "google"); err != nil {
		t.Fatal(err)
	}
	if _, active := f.m.CaptureStatus(s.ID); active {
		t.Fatal("video capture still active after switch off")
	}
	got2, err := st.GetInSession("google", s.ID, info2.ID)
	if err != nil || got2.State != capture.StateEnded || got2.StopReason != "off" {
		t.Fatalf("after switch off: got=%+v err=%v", got2, err)
	}
}

func TestCaptureVideoStreamQueryParams(t *testing.T) {
	f, _, _, _, _ := captureFixture(t, true)
	var gotQuery string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /video", func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write([]byte("ftyp"))
	})
	f.rt.Control = mux
	_ = f.start(f.m)

	rc, err := f.m.CaptureVideoStream(context.Background(), "google", &capture.Region{X: 10, Y: 20, W: 300, H: 200}, true)
	if err != nil {
		t.Fatalf("CaptureVideoStream: %v", err)
	}
	body, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(body) != "ftyp" {
		t.Fatalf("body = %q, err = %v", body, err)
	}
	if gotQuery != "h=200&handover=1&w=300&x=10&y=20" {
		t.Fatalf("GET /video query = %q, want %q", gotQuery, "h=200&handover=1&w=300&x=10&y=20")
	}

	rc2, err := f.m.CaptureVideoStream(context.Background(), "google", nil, false)
	if err != nil {
		t.Fatalf("CaptureVideoStream(whole): %v", err)
	}
	_, _ = io.ReadAll(rc2)
	_ = rc2.Close()
	if gotQuery != "" {
		t.Fatalf("whole-screen GET /video query = %q, want empty", gotQuery)
	}
}

func TestCaptureControlStreamLifecycle(t *testing.T) {
	type streamOp struct {
		name      string
		errPrefix string
		open      func(ctx context.Context, m *Manager, profile string) (io.ReadCloser, error)
	}
	signal := func(ch chan struct{}) {
		if ch != nil {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}

	t.Run("success streams payload and caller close terminates server stream", func(t *testing.T) {
		f, _, _, _, _ := captureFixture(t, true)

		var (
			mu          sync.Mutex
			gotMethod   string
			gotURI      string
			closedCh    chan struct{}
			sendPayload []byte
		)
		mux := http.NewServeMux()
		mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
		streamHandler := func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			gotMethod = r.Method
			gotURI = r.URL.RequestURI()
			doneCh := closedCh
			payload := sendPayload
			mu.Unlock()

			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			// Hold the stream open until the client closes its ReadCloser.
			<-r.Context().Done()
			signal(doneCh)
		}
		mux.HandleFunc("GET /audio", streamHandler)
		mux.HandleFunc("GET /video", streamHandler)
		f.rt.Control = mux
		s := f.start(f.m)
		t.Cleanup(func() { _, _ = f.m.Stop(context.Background(), s.ID) })

		cases := []struct {
			name    string
			payload string
			wantURI string
			open    func(ctx context.Context) (io.ReadCloser, error)
		}{
			{
				name:    "audio handover=false",
				payload: "audio-chunk-1",
				wantURI: "/audio",
				open: func(ctx context.Context) (io.ReadCloser, error) {
					return f.m.CaptureStream(ctx, "google", false)
				},
			},
			{
				name:    "audio handover=true",
				payload: "audio-chunk-2",
				wantURI: "/audio?handover=1",
				open: func(ctx context.Context) (io.ReadCloser, error) {
					return f.m.CaptureStream(ctx, "google", true)
				},
			},
			{
				name:    "video handover=false region=nil",
				payload: "video-chunk-1",
				wantURI: "/video",
				open: func(ctx context.Context) (io.ReadCloser, error) {
					return f.m.CaptureVideoStream(ctx, "google", nil, false)
				},
			},
			{
				name:    "video handover=true region=nil",
				payload: "video-chunk-2",
				wantURI: "/video?handover=1",
				open: func(ctx context.Context) (io.ReadCloser, error) {
					return f.m.CaptureVideoStream(ctx, "google", nil, true)
				},
			},
			{
				name:    "video handover=false with region",
				payload: "video-chunk-3",
				wantURI: "/video?h=200&w=300&x=10&y=20",
				open: func(ctx context.Context) (io.ReadCloser, error) {
					return f.m.CaptureVideoStream(ctx, "google", &capture.Region{X: 10, Y: 20, W: 300, H: 200}, false)
				},
			},
			{
				name:    "video handover=true with region",
				payload: "video-chunk-4",
				wantURI: "/video?h=200&handover=1&w=300&x=10&y=20",
				open: func(ctx context.Context) (io.ReadCloser, error) {
					return f.m.CaptureVideoStream(ctx, "google", &capture.Region{X: 10, Y: 20, W: 300, H: 200}, true)
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				doneCh := make(chan struct{}, 1)
				mu.Lock()
				closedCh = doneCh
				sendPayload = []byte(tc.payload)
				gotMethod = ""
				gotURI = ""
				mu.Unlock()
				defer func() {
					mu.Lock()
					closedCh = nil
					mu.Unlock()
				}()

				rc, err := tc.open(context.Background())
				if err != nil {
					t.Fatalf("open: %v", err)
				}
				if rc == nil {
					t.Fatal("open returned nil ReadCloser on 200")
				}

				buf := make([]byte, len(tc.payload))
				if _, err := io.ReadFull(rc, buf); err != nil {
					_ = rc.Close()
					t.Fatalf("ReadFull: %v", err)
				}
				if string(buf) != tc.payload {
					_ = rc.Close()
					t.Fatalf("payload = %q, want %q", buf, tc.payload)
				}

				if err := rc.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}

				select {
				case <-doneCh:
				case <-time.After(3 * time.Second):
					t.Fatal("server did not observe stream close after caller closed ReadCloser")
				}

				mu.Lock()
				method, uri := gotMethod, gotURI
				mu.Unlock()
				if method != http.MethodGet {
					t.Fatalf("method = %q, want GET", method)
				}
				if uri != tc.wantURI {
					t.Fatalf("request URI = %q, want %q", uri, tc.wantURI)
				}
			})
		}
	})

	t.Run("non-200 returns status-only error without leaking body and closes body promptly", func(t *testing.T) {
		f, _, _, _, _ := captureFixture(t, true)

		const secretBody = "container-internal-secret-error-payload"

		var (
			mu         sync.Mutex
			statusCode int
			closedCh   chan struct{}
		)
		mux := http.NewServeMux()
		mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
		errHandler := func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			code := statusCode
			doneCh := closedCh
			mu.Unlock()

			w.WriteHeader(code)
			_, _ = w.Write([]byte(secretBody))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			// Wait for the client to close the failed response body (and socket).
			<-r.Context().Done()
			signal(doneCh)
		}
		mux.HandleFunc("GET /audio", errHandler)
		mux.HandleFunc("GET /video", errHandler)
		f.rt.Control = mux
		s := f.start(f.m)
		t.Cleanup(func() { _, _ = f.m.Stop(context.Background(), s.ID) })

		ops := []streamOp{
			{
				name:      "audio",
				errPrefix: "capture stream",
				open: func(ctx context.Context, m *Manager, profile string) (io.ReadCloser, error) {
					return m.CaptureStream(ctx, profile, false)
				},
			},
			{
				name:      "video",
				errPrefix: "capture video stream",
				open: func(ctx context.Context, m *Manager, profile string) (io.ReadCloser, error) {
					return m.CaptureVideoStream(ctx, profile, &capture.Region{X: 0, Y: 0, W: 100, H: 100}, true)
				},
			},
		}

		for _, op := range ops {
			for _, code := range []int{http.StatusNotFound, http.StatusInternalServerError, http.StatusServiceUnavailable} {
				t.Run(fmt.Sprintf("%s/%d", op.name, code), func(t *testing.T) {
					doneCh := make(chan struct{}, 1)
					mu.Lock()
					statusCode = code
					closedCh = doneCh
					mu.Unlock()
					defer func() {
						mu.Lock()
						closedCh = nil
						mu.Unlock()
					}()

					rc, err := op.open(context.Background(), f.m, "google")
					if rc != nil {
						_ = rc.Close()
						t.Fatalf("expected nil ReadCloser on status %d", code)
					}
					wantErr := fmt.Sprintf("%s: %d", op.errPrefix, code)
					if err == nil || err.Error() != wantErr {
						t.Fatalf("err = %v, want %q", err, wantErr)
					}
					if strings.Contains(err.Error(), secretBody) {
						t.Fatalf("error leaked container response body: %q", err.Error())
					}

					select {
					case <-doneCh:
					case <-time.After(3 * time.Second):
						t.Fatalf("server did not observe response body closure on status %d", code)
					}
				})
			}
		}
	})

	t.Run("transport failure on missing or closed control socket", func(t *testing.T) {
		f, _, _, _, _ := captureFixture(t, true)

		ops := []streamOp{
			{
				name: "audio",
				open: func(ctx context.Context, m *Manager, profile string) (io.ReadCloser, error) {
					return m.CaptureStream(ctx, profile, false)
				},
			},
			{
				name: "video",
				open: func(ctx context.Context, m *Manager, profile string) (io.ReadCloser, error) {
					return m.CaptureVideoStream(ctx, profile, nil, false)
				},
			},
		}

		// Missing socket (session never started).
		for _, op := range ops {
			rc, err := op.open(context.Background(), f.m, "google")
			if rc != nil {
				_ = rc.Close()
				t.Fatalf("%s missing socket: expected nil ReadCloser", op.name)
			}
			if err == nil {
				t.Fatalf("%s missing socket: expected transport error", op.name)
			}
		}

		// Closed socket after session stops.
		s := f.start(f.m)
		if _, err := f.m.Stop(context.Background(), s.ID); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		for _, op := range ops {
			rc, err := op.open(context.Background(), f.m, "google")
			if rc != nil {
				_ = rc.Close()
				t.Fatalf("%s closed socket: expected nil ReadCloser", op.name)
			}
			if err == nil {
				t.Fatalf("%s closed socket: expected transport error", op.name)
			}
		}
	})

	t.Run("context cancellation before dial and while waiting for headers", func(t *testing.T) {
		f, _, _, _, _ := captureFixture(t, true)

		var (
			mu        sync.Mutex
			enteredCh chan struct{}
			leftCh    chan struct{}
			hits      atomic.Int32
		)
		mux := http.NewServeMux()
		mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
		blockHandler := func(_ http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			mu.Lock()
			entered := enteredCh
			left := leftCh
			mu.Unlock()
			signal(entered)
			<-r.Context().Done()
			signal(left)
		}
		mux.HandleFunc("GET /audio", blockHandler)
		mux.HandleFunc("GET /video", blockHandler)
		f.rt.Control = mux
		s := f.start(f.m)
		t.Cleanup(func() { _, _ = f.m.Stop(context.Background(), s.ID) })

		ops := []streamOp{
			{
				name: "audio",
				open: func(ctx context.Context, m *Manager, profile string) (io.ReadCloser, error) {
					return m.CaptureStream(ctx, profile, false)
				},
			},
			{
				name: "video",
				open: func(ctx context.Context, m *Manager, profile string) (io.ReadCloser, error) {
					return m.CaptureVideoStream(ctx, profile, nil, true)
				},
			},
		}

		for _, op := range ops {
			t.Run(op.name+"/pre-cancelled", func(t *testing.T) {
				hits.Store(0)
				mu.Lock()
				enteredCh = nil
				leftCh = nil
				mu.Unlock()

				ctx, cancel := context.WithCancel(context.Background())
				cancel()

				rc, err := op.open(ctx, f.m, "google")
				if rc != nil {
					_ = rc.Close()
					t.Fatal("expected nil ReadCloser for pre-cancelled context")
				}
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("err = %v, want context.Canceled", err)
				}
				if got := hits.Load(); got != 0 {
					t.Fatalf("handler hits = %d for pre-cancelled context, want 0", got)
				}
			})

			t.Run(op.name+"/cancelled-waiting-for-headers", func(t *testing.T) {
				entered := make(chan struct{}, 1)
				left := make(chan struct{}, 1)
				mu.Lock()
				enteredCh = entered
				leftCh = left
				mu.Unlock()
				defer func() {
					mu.Lock()
					enteredCh = nil
					leftCh = nil
					mu.Unlock()
				}()

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				type result struct {
					rc  io.ReadCloser
					err error
				}
				resCh := make(chan result, 1)
				go func() {
					rc, err := op.open(ctx, f.m, "google")
					resCh <- result{rc: rc, err: err}
				}()

				select {
				case <-entered:
				case <-time.After(3 * time.Second):
					t.Fatal("handler was not entered")
				}

				cancel()

				select {
				case res := <-resCh:
					if res.rc != nil {
						_ = res.rc.Close()
						t.Fatal("expected nil ReadCloser after cancellation")
					}
					if !errors.Is(res.err, context.Canceled) {
						t.Fatalf("err = %v, want context.Canceled", res.err)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("call did not return promptly after context cancellation")
				}

				select {
				case <-left:
				case <-time.After(3 * time.Second):
					t.Fatal("server handler did not observe request cancellation")
				}
			})
		}
	})
}
