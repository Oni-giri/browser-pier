package capture

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type dialCall struct {
	profile  string
	handover bool
	w        *io.PipeWriter
	ctx      context.Context
}

type fakeAudioBrowser struct {
	ch chan dialCall
}

func newFakeAudioBrowser() *fakeAudioBrowser {
	return &fakeAudioBrowser{ch: make(chan dialCall, 16)}
}

func (fb *fakeAudioBrowser) dial(ctx context.Context, profile string, handover bool) (io.ReadCloser, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	pr, pw := io.Pipe()
	fb.ch <- dialCall{profile: profile, handover: handover, w: pw, ctx: ctx}
	return pr, nil
}

func (fb *fakeAudioBrowser) next(t *testing.T) dialCall {
	t.Helper()
	select {
	case c := <-fb.ch:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for capturer dial")
		return dialCall{}
	}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func readCapSegment(t *testing.T, st *Store, prof, sess, cid, file string) []byte {
	t.Helper()
	f, _, err := st.OpenSegment(prof, sess, cid, file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func newTestCapturer(t *testing.T) (*Capturer, *Store, *fakeAudioBrowser) {
	t.Helper()
	st, _ := newTestStore(t)
	fb := newFakeAudioBrowser()
	c := NewCapturer(st, fb.dial, slog.New(slog.DiscardHandler))
	c.retryAfter = 30 * time.Millisecond
	t.Cleanup(c.Close)
	return c, st, fb
}

func TestCapturerStartValidationAndSingleActivePerSession(t *testing.T) {
	c, _, fb := newTestCapturer(t)

	if _, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, MaxMinutes: 121, GateAllow: true}); !errors.Is(err, ErrInvalidMaxMinutes) {
		t.Fatalf("MaxMinutes=121: err=%v, want ErrInvalidMaxMinutes", err)
	}
	if _, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, MaxMinutes: -1, GateAllow: true}); !errors.Is(err, ErrInvalidMaxMinutes) {
		t.Fatalf("MaxMinutes=-1: err=%v, want ErrInvalidMaxMinutes", err)
	}
	if _, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, GateAllow: false, GateReason: Off}); !errors.Is(err, ErrDisabled) {
		t.Fatalf("GateReason=Off: err=%v, want ErrDisabled", err)
	}

	info, err := c.Start(StartRequest{
		SessionID: testSess,
		Profile:   testProf,
		TokenID:   "tok-1",
		TokenName: "agent-one",
		GateAllow: true,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if info.MaxMinutes != DefaultMaxMinutes || info.State != StateRunning || info.TokenID != "tok-1" {
		t.Fatalf("unexpected start info: %+v", info)
	}

	// Second start on same session gets ErrCaptureActive.
	if _, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, GateAllow: true}); !errors.Is(err, ErrCaptureActive) {
		t.Fatalf("2nd Start = %v, want ErrCaptureActive", err)
	}

	d := fb.next(t)
	if d.handover {
		t.Fatal("initial dial should not have handover=true")
	}

	var ended atomic.Pointer[CaptureInfo]
	c.OnEnd = func(ci CaptureInfo) {
		cp := ci
		ended.Store(&cp)
	}

	stopped, err := c.Stop(testSess, "stopped")
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if stopped.State != StateEnded || stopped.StopReason != "stopped" || stopped.EndedAt == nil {
		t.Fatalf("stopped info = %+v", stopped)
	}
	if _, ok := c.Status(testSess); ok {
		t.Fatal("Status still active after Stop")
	}
	if ended.Load() == nil || ended.Load().ID != info.ID {
		t.Fatalf("OnEnd was not invoked with capture %s", info.ID)
	}
	_ = d.w.Close()
}

func TestCapturerGateDropsPostCloseBytesAndStartsFreshSegmentOnReopen(t *testing.T) {
	c, st, fb := newTestCapturer(t)
	info, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, TokenID: "tok1", GateAllow: true})
	if err != nil {
		t.Fatal(err)
	}

	d1 := fb.next(t)
	if d1.handover {
		t.Fatal("d1 should be normal dial")
	}
	hdr1 := testOggHeaders(10)
	if _, err := d1.w.Write(hdr1); err != nil {
		t.Fatal(err)
	}
	beforeBytes := len(hdr1)
	for seq := uint32(2); seq <= 5; seq++ {
		p := testAudioPage(10, seq, 'B', 120)
		if _, err := d1.w.Write(p); err != nil {
			t.Fatal(err)
		}
		beforeBytes += len(p)
		want := int64(beforeBytes)
		waitUntil(t, "page written to part", func() bool {
			live, ok := c.Status(testSess)
			return ok && live.TotalBytes == want
		})
	}

	// Person takes control: gate closes immediately!
	c.SetGate(testSess, false, Person)

	// Browser keeps sending "secret person audio" pages after SetGate(false).
	go func() {
		for seq := uint32(6); seq <= 25; seq++ {
			if _, err := d1.w.Write(testAudioPage(10, seq, 'P', 150)); err != nil {
				return
			}
		}
	}()

	// Segment 1 finalizes cleanly with ONLY pre-gate bytes.
	waitUntil(t, "segment 1 finalized", func() bool {
		ci, err := st.Get(info.ID)
		return err == nil && len(ci.Segments) == 1
	})
	live, ok := c.Status(testSess)
	if !ok || live.State != StatePaused {
		t.Fatalf("expected StatePaused, got ok=%v state=%q", ok, live.State)
	}

	seg1Bytes := readCapSegment(t, st, testProf, testSess, info.ID, "0001.ogg")
	if bytes.Contains(seg1Bytes, bytes.Repeat([]byte{'P'}, 16)) {
		t.Fatal("segment 1 leaked bytes sent after SetGate(false)")
	}
	if len(seg1Bytes) != beforeBytes {
		t.Fatalf("segment 1 len = %d, want %d", len(seg1Bytes), beforeBytes)
	}

	// Transition pause reason while paused (Person -> Handoff -> Held -> Paused)
	// before reopening!
	time.Sleep(15 * time.Millisecond)
	c.SetGate(testSess, false, Handoff)
	time.Sleep(15 * time.Millisecond)
	c.SetGate(testSess, false, Held)
	time.Sleep(15 * time.Millisecond)
	c.SetGate(testSess, false, Paused)
	time.Sleep(15 * time.Millisecond)

	// Reopen gate: MUST start a fresh pipeline (handover=false) and a NEW segment 0002.ogg!
	c.SetGate(testSess, true, "")
	d2 := fb.next(t)
	if d2.handover {
		t.Fatal("reopen after pause must NOT use handover=true")
	}
	hdr2 := testOggHeaders(20)
	p2 := testAudioPage(20, 2, 'R', 100)
	if _, err := d2.w.Write(append(hdr2, p2...)); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "segment 2 bytes received", func() bool {
		live, ok := c.Status(testSess)
		return ok && live.State == StateRunning && live.TotalBytes == int64(beforeBytes+len(hdr2)+len(p2))
	})

	stopped, err := c.Stop(testSess, "stopped")
	if err != nil {
		t.Fatal(err)
	}
	_ = d1.w.Close()
	_ = d2.w.Close()

	if len(stopped.Segments) != 2 {
		t.Fatalf("segments = %+v, want 2", stopped.Segments)
	}
	if stopped.Segments[0].File != "0001.ogg" || stopped.Segments[1].File != "0002.ogg" {
		t.Fatalf("unexpected segment filenames: %+v", stopped.Segments)
	}
	if stopped.Segments[1].Start.Before(stopped.Segments[0].End) {
		t.Fatalf("pause resume must NOT overlap: seg0.End=%v seg1.Start=%v", stopped.Segments[0].End, stopped.Segments[1].Start)
	}
	// Verify all 4 pause gap reasons were recorded in order.
	wantGaps := []Reason{Person, Handoff, Held, Paused}
	if len(stopped.Gaps) != len(wantGaps) {
		t.Fatalf("gaps = %+v, want %v", stopped.Gaps, wantGaps)
	}
	for i, w := range wantGaps {
		if stopped.Gaps[i].Reason != w {
			t.Errorf("gap[%d].Reason = %q, want %q", i, stopped.Gaps[i].Reason, w)
		}
	}
	// Segment 2 starts with its own standalone Ogg headers.
	seg2Bytes := readCapSegment(t, st, testProf, testSess, info.ID, "0002.ogg")
	if !bytes.HasPrefix(seg2Bytes, hdr2) {
		t.Fatal("segment 2 does not start with standalone OpusHead+OpusTags headers")
	}
}

func TestCapturerPlannedRolloverOverlapAndMidOverlapGateClose(t *testing.T) {
	t.Run("planned rollover creates overlapping segments with zero gaps", func(t *testing.T) {
		c, st, fb := newTestCapturer(t)
		c.SetSegmentTiming(240*time.Millisecond, 100*time.Millisecond)

		info, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, TokenID: "tok1", GateAllow: true})
		if err != nil {
			t.Fatal(err)
		}

		// Stream 1: feeds pages every 20ms until closed by capturer.
		d1 := fb.next(t)
		if d1.handover {
			t.Fatal("stream 1 should not be handover")
		}
		go func() {
			defer func() { _ = d1.w.Close() }()
			if _, err := d1.w.Write(testOggHeaders(101)); err != nil {
				return
			}
			for seq := uint32(2); ; seq++ {
				if _, err := d1.w.Write(testAudioPage(101, seq, '1', 80)); err != nil {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()

		// Stream 2 MUST arrive with handover=true while Stream 1 is STILL open!
		d2 := fb.next(t)
		if !d2.handover {
			t.Fatal("planned rollover stream 2 must dial with handover=true")
		}
		if d1.ctx.Err() != nil {
			t.Fatal("stream 1 was already cancelled before handover stream 2 started")
		}

		go func() {
			defer func() { _ = d2.w.Close() }()
			if _, err := d2.w.Write(testOggHeaders(102)); err != nil {
				return
			}
			for seq := uint32(2); ; seq++ {
				if _, err := d2.w.Write(testAudioPage(102, seq, '2', 80)); err != nil {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()

		// Wait for segment 1 to finalize while stream 2 is still running!
		waitUntil(t, "segment 1 finalized while running", func() bool {
			live, ok := c.Status(testSess)
			return ok && live.State == StateRunning && len(live.Segments) == 1
		})

		// Verify 0001.ogg is downloadable right now while capture is still running!
		seg1Data := readCapSegment(t, st, testProf, testSess, info.ID, "0001.ogg")
		if !bytes.HasPrefix(seg1Data, testOggHeaders(101)) {
			t.Fatal("0001.ogg missing valid headers")
		}

		// Let stream 2 collect a couple more pages, then stop.
		time.Sleep(60 * time.Millisecond)
		stopped, err := c.Stop(testSess, "stopped")
		if err != nil {
			t.Fatal(err)
		}

		if len(stopped.Segments) < 2 {
			t.Fatalf("want at least 2 segments, got %+v", stopped.Segments)
		}
		if len(stopped.Gaps) != 0 {
			t.Fatalf("planned rollover must produce 0 gaps, got %+v", stopped.Gaps)
		}
		// Verify real overlap: seg[1].Start < seg[0].End!
		if !stopped.Segments[1].Start.Before(stopped.Segments[0].End) {
			t.Fatalf("expected overlap (seg1.Start < seg0.End), got seg0=[%v,%v] seg1=[%v,%v]",
				stopped.Segments[0].Start, stopped.Segments[0].End,
				stopped.Segments[1].Start, stopped.Segments[1].End)
		}
	})

	t.Run("gate close during overlap cancels both streams and drops post-close bytes", func(t *testing.T) {
		c, st, fb := newTestCapturer(t)
		c.SetSegmentTiming(200*time.Millisecond, 120*time.Millisecond)

		info, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, TokenID: "tok1", GateAllow: true})
		if err != nil {
			t.Fatal(err)
		}

		d1 := fb.next(t)
		var mu sync.Mutex
		var closedGate bool
		go func() {
			defer func() { _ = d1.w.Close() }()
			_, _ = d1.w.Write(testOggHeaders(201))
			for seq := uint32(2); ; seq++ {
				mu.Lock()
				after := closedGate
				mu.Unlock()
				mark := byte('1')
				if after {
					mark = 'X'
				}
				if _, err := d1.w.Write(testAudioPage(201, seq, mark, 80)); err != nil {
					return
				}
				time.Sleep(15 * time.Millisecond)
			}
		}()

		d2 := fb.next(t)
		if !d2.handover {
			t.Fatal("expected handover=true")
		}
		// Write headers + 1 page on d2 so both drafts are actively open simultaneously.
		if _, err := d2.w.Write(append(testOggHeaders(202), testAudioPage(202, 2, '2', 80)...)); err != nil {
			t.Fatal(err)
		}
		// Give stream 2 a moment to register its draft.
		time.Sleep(30 * time.Millisecond)

		// Gate closes MID-OVERLAP!
		mu.Lock()
		closedGate = true
		mu.Unlock()
		c.SetGate(testSess, false, Person)

		// Blast post-gate-close pages on d2 as well.
		go func() {
			defer func() { _ = d2.w.Close() }()
			for seq := uint32(3); seq <= 20; seq++ {
				if _, err := d2.w.Write(testAudioPage(202, seq, 'X', 100)); err != nil {
					return
				}
			}
		}()

		// Both stream contexts must be cancelled immediately.
		waitUntil(t, "both streams cancelled", func() bool {
			return d1.ctx.Err() != nil && d2.ctx.Err() != nil
		})

		stopped, err := c.Stop(testSess, "stopped")
		if err != nil {
			t.Fatal(err)
		}
		for _, seg := range stopped.Segments {
			b := readCapSegment(t, st, testProf, testSess, info.ID, seg.File)
			if bytes.Contains(b, bytes.Repeat([]byte{'X'}, 16)) {
				t.Fatalf("segment %s leaked bytes sent after mid-overlap gate close", seg.File)
			}
		}
	})
}

// fakeClock drives Capturer's injected now + afterFunc deterministically.
type fakeTimer struct {
	mu       *sync.Mutex
	deadline time.Time
	fn       func()
	active   bool
}

func (ft *fakeTimer) Stop() bool {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	was := ft.active
	ft.active = false
	return was
}

type fakeClock struct {
	mu     sync.Mutex
	cur    time.Time
	timers []*fakeTimer
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{cur: start}
}

func (fc *fakeClock) now() time.Time {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return fc.cur
}

func (fc *fakeClock) afterFunc(d time.Duration, fn func()) Timer {
	fc.mu.Lock()
	ft := &fakeTimer{mu: &fc.mu, deadline: fc.cur.Add(d), fn: fn, active: true}
	fc.timers = append(fc.timers, ft)
	fc.mu.Unlock()
	return ft
}

func (fc *fakeClock) advance(d time.Duration) {
	fc.mu.Lock()
	fc.cur = fc.cur.Add(d)
	var due []*fakeTimer
	kept := fc.timers[:0]
	for _, ft := range fc.timers {
		if !ft.active {
			continue
		}
		if !ft.deadline.After(fc.cur) {
			ft.active = false
			due = append(due, ft)
		} else {
			kept = append(kept, ft)
		}
	}
	fc.timers = kept
	fc.mu.Unlock()
	for _, ft := range due {
		ft.fn()
	}
}

func TestCapturerMaxMinutesWithFakeClock(t *testing.T) {
	st, _ := newTestStore(t)
	fc := newFakeClock(time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC))
	st.SetClock(fc.now)

	fb := newFakeAudioBrowser()
	c := NewCapturer(st, fb.dial, slog.New(slog.DiscardHandler))
	c.SetClock(fc.now, fc.afterFunc)
	// Long segment length so rollover doesn't complicate this max_minutes test.
	c.SetSegmentTiming(2*time.Hour, 0)
	t.Cleanup(c.Close)

	endedCh := make(chan CaptureInfo, 1)
	c.OnEnd = func(ci CaptureInfo) { endedCh <- ci }

	info, err := c.Start(StartRequest{
		SessionID:  testSess,
		Profile:    testProf,
		TokenID:    "tok1",
		MaxMinutes: 45,
		GateAllow:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	d1 := fb.next(t)
	defer func() { _ = d1.w.Close() }()

	if _, err := d1.w.Write(append(testOggHeaders(301), testAudioPage(301, 2, 'A', 100)...)); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "initial audio written", func() bool {
		live, ok := c.Status(testSess)
		return ok && live.TotalBytes > 0
	})

	// Advance 40 minutes: capture outlasts typical 15-min idle and keeps running!
	fc.advance(40 * time.Minute)
	live, ok := c.Status(testSess)
	if !ok || live.State != StateRunning {
		t.Fatalf("at 40 min expected still running, got ok=%v state=%q", ok, live.State)
	}
	if live.DurationSeconds < 2399 {
		t.Fatalf("at 40 min duration = %v, want ~2400", live.DurationSeconds)
	}

	// Advance remaining 5 minutes -> hits max_minutes=45 and stops cleanly!
	fc.advance(5 * time.Minute)

	select {
	case ended := <-endedCh:
		if ended.ID != info.ID || ended.State != StateEnded || ended.StopReason != "max_minutes" {
			t.Fatalf("unexpected OnEnd info: %+v", ended)
		}
		if ended.DurationSeconds != 2700 {
			t.Fatalf("DurationSeconds = %v, want 2700", ended.DurationSeconds)
		}
		if len(ended.Segments) != 1 {
			t.Fatalf("expected 1 finalized segment, got %+v", ended.Segments)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for max_minutes OnEnd")
	}

	if _, ok := c.Status(testSess); ok {
		t.Fatal("Status still active after max_minutes")
	}
}

func TestCapturerSwitchOffAndEndSession(t *testing.T) {
	t.Run("switch off stops capture immediately", func(t *testing.T) {
		c, _, fb := newTestCapturer(t)
		endedCh := make(chan CaptureInfo, 1)
		c.OnEnd = func(ci CaptureInfo) { endedCh <- ci }

		if _, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, TokenID: "tok1", GateAllow: true}); err != nil {
			t.Fatal(err)
		}
		d := fb.next(t)
		defer func() { _ = d.w.Close() }()
		_, _ = d.w.Write(append(testOggHeaders(401), testAudioPage(401, 2, 'S', 60)...))
		waitUntil(t, "audio received", func() bool {
			live, ok := c.Status(testSess)
			return ok && live.TotalBytes > 0
		})

		c.SetGate(testSess, false, Off)

		select {
		case ended := <-endedCh:
			if ended.StopReason != "off" || ended.State != StateEnded {
				t.Fatalf("got %+v, want ended/off", ended)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for OnEnd on Off")
		}
	})

	t.Run("EndSession ends capture cleanly", func(t *testing.T) {
		c, _, fb := newTestCapturer(t)
		endedCh := make(chan CaptureInfo, 1)
		c.OnEnd = func(ci CaptureInfo) { endedCh <- ci }

		if _, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, TokenID: "tok1", GateAllow: true}); err != nil {
			t.Fatal(err)
		}
		d := fb.next(t)
		defer func() { _ = d.w.Close() }()

		c.EndSession(testSess)

		select {
		case ended := <-endedCh:
			if ended.StopReason != "session_ended" || ended.State != StateEnded {
				t.Fatalf("got %+v, want ended/session_ended", ended)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for OnEnd on EndSession")
		}
	})
}

func TestCapturerBadStreamNoRoomAndLimits(t *testing.T) {
	t.Run("malformed stream records lost gap and recovers", func(t *testing.T) {
		c, st, fb := newTestCapturer(t)
		info, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, TokenID: "tok1", GateAllow: true})
		if err != nil {
			t.Fatal(err)
		}

		// Stream 1: valid page, then garbage framing.
		d1 := fb.next(t)
		go func() {
			_, _ = d1.w.Write(testOggHeaders(501))
			_, _ = d1.w.Write(testAudioPage(501, 2, 'G', 64))
			time.Sleep(15 * time.Millisecond)
			_, _ = d1.w.Write([]byte("NOT_AN_OGG_PAGE_AT_ALL_1234567890"))
			_ = d1.w.Close()
		}()

		// Stream 2: valid recovery stream.
		d2 := fb.next(t)
		defer func() { _ = d2.w.Close() }()
		time.Sleep(15 * time.Millisecond)
		_, _ = d2.w.Write(append(testOggHeaders(502), testAudioPage(502, 2, 'O', 64)...))
		waitUntil(t, "recovered segment 2", func() bool {
			ci, err := st.Get(info.ID)
			return err == nil && len(ci.Segments) >= 1 && len(ci.Gaps) == 0
		})
		waitUntil(t, "stream 2 wrote bytes", func() bool {
			live, ok := c.Status(testSess)
			return ok && live.TotalBytes > int64(len(testOggHeaders(501))+len(testAudioPage(501, 2, 'G', 64)))
		})

		stopped, err := c.Stop(testSess, "stopped")
		if err != nil {
			t.Fatal(err)
		}
		if len(stopped.Segments) != 2 {
			t.Fatalf("want 2 segments, got %+v", stopped.Segments)
		}
		if len(stopped.Gaps) == 0 || stopped.Gaps[0].Reason != Lost {
			t.Fatalf("want Lost gap after malformed stream, got %+v", stopped.Gaps)
		}
	})

	t.Run("ErrNoRoom stops capture cleanly and fires OnEnd", func(t *testing.T) {
		c, st, fb := newTestCapturer(t)
		st.SetLimits(Limits{MaxBytes: 10, MinFree: 0, Retention: 24 * time.Hour})

		endedCh := make(chan CaptureInfo, 1)
		c.OnEnd = func(ci CaptureInfo) { endedCh <- ci }

		if _, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, TokenID: "tok1", GateAllow: true}); err != nil {
			t.Fatal(err)
		}
		d := fb.next(t)
		defer func() { _ = d.w.Close() }()
		go func() {
			_, _ = d.w.Write(append(testOggHeaders(601), testAudioPage(601, 2, 'N', 200)...))
		}()

		select {
		case ended := <-endedCh:
			if ended.StopReason != "no_room" || ended.State != StateEnded {
				t.Fatalf("got %+v, want ended/no_room", ended)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for OnEnd on ErrNoRoom")
		}
	})

	t.Run("persistent bad stream stops capture with stream_error", func(t *testing.T) {
		c, _, fb := newTestCapturer(t)
		c.maxStreamErrors = 2
		c.retryAfter = 10 * time.Millisecond

		endedCh := make(chan CaptureInfo, 1)
		c.OnEnd = func(ci CaptureInfo) { endedCh <- ci }

		if _, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, TokenID: "tok1", GateAllow: true}); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			d := fb.next(t)
			go func(w *io.PipeWriter) {
				_, _ = w.Write([]byte("BAD_STREAM_HEADER_12345678901234567890"))
				_ = w.Close()
			}(d.w)
		}

		select {
		case ended := <-endedCh:
			if ended.StopReason != "stream_error" || ended.State != StateEnded {
				t.Fatalf("got %+v, want ended/stream_error", ended)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for OnEnd on persistent bad stream")
		}
	})

	t.Run("maxCaptureBytes stops capture with limit", func(t *testing.T) {
		c, _, fb := newTestCapturer(t)
		c.maxCaptureBytes = 400

		endedCh := make(chan CaptureInfo, 1)
		c.OnEnd = func(ci CaptureInfo) { endedCh <- ci }

		if _, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, TokenID: "tok1", GateAllow: true}); err != nil {
			t.Fatal(err)
		}
		d := fb.next(t)
		defer func() { _ = d.w.Close() }()
		go func() {
			_, _ = d.w.Write(testOggHeaders(701))
			for seq := uint32(2); seq <= 10; seq++ {
				if _, err := d.w.Write(testAudioPage(701, seq, 'L', 150)); err != nil {
					return
				}
			}
		}()

		select {
		case ended := <-endedCh:
			if ended.StopReason != "limit" || ended.State != StateEnded {
				t.Fatalf("got %+v, want ended/limit", ended)
			}
			if ended.TotalBytes > 400 {
				t.Fatalf("TotalBytes %d exceeded cap 400", ended.TotalBytes)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for OnEnd on maxCaptureBytes")
		}
	})

	t.Run("captures folder stays completely separate from recordings", func(t *testing.T) {
		base := t.TempDir()
		recFile := filepath.Join(base, "recordings", testProf, testSess, "000001.mp4")
		if err := os.MkdirAll(filepath.Dir(recFile), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(recFile, []byte("audit-recording"), 0o600); err != nil {
			t.Fatal(err)
		}

		st := NewStore(filepath.Join(base, "captures"), slog.New(slog.DiscardHandler))
		st.Free = func() (int64, error) { return 1 << 40, nil }
		defer st.Close()

		now := time.Now()
		seedCapture(t, st, testProf, testSess, testCap1, StateEnded, now.Add(-time.Hour), &now, 50)
		st.SetLimits(Limits{MaxBytes: 100, MinFree: 0, Retention: time.Nanosecond})
		st.Sweep()

		// Admin recording MUST remain untouched.
		b, err := os.ReadFile(recFile)
		if err != nil || string(b) != "audit-recording" {
			t.Fatalf("recording file was affected: %q, %v", b, err)
		}
	})
}

func TestCapturerCancelAndStopHelpers(t *testing.T) {
	c, st, fb := newTestCapturer(t)

	info, err := c.Start(StartRequest{
		SessionID: testSess,
		Profile:   testProf,
		TokenID:   "tok-1",
		TokenName: "agent",
		GateAllow: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	d1 := fb.next(t)
	defer func() { _ = d1.w.Close() }()

	if !c.HasProfile(testProf) || c.HasProfile("other") {
		t.Fatalf("HasProfile(%q)=%v, HasProfile(other)=%v", testProf, c.HasProfile(testProf), c.HasProfile("other"))
	}
	// Mismatched captureID must not stop the active capture.
	if _, err := c.StopCapture(testSess, "000000000000000000000000", "stopped"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("StopCapture mismatch = %v, want ErrNotFound", err)
	}
	if done := c.Cancel(testSess, "000000000000000000000000", "revoked", ""); done != nil {
		t.Fatal("Cancel with mismatched ID returned non-nil channel")
	}

	// Matching Cancel stops the capture and WaitSession returns once finalized.
	done := c.Cancel(testSess, info.ID, "revoked", "")
	if done == nil {
		t.Fatal("Cancel returned nil for active capture")
	}
	c.WaitSession(testSess)
	<-done
	if c.HasProfile(testProf) {
		t.Fatal("HasProfile still true after Cancel+WaitSession")
	}
	got, err := st.GetInSession(testProf, testSess, info.ID)
	if err != nil || got.State != StateEnded || got.StopReason != "revoked" {
		t.Fatalf("stored = %+v, err=%v; want ended/revoked", got, err)
	}

	// StopProfile stops active captures for that profile.
	info2, err := c.Start(StartRequest{
		SessionID: testSess,
		Profile:   testProf,
		TokenID:   "tok-1",
		TokenName: "agent",
		GateAllow: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	d2 := fb.next(t)
	defer func() { _ = d2.w.Close() }()

	c.StopProfile(testProf)
	if c.HasProfile(testProf) {
		t.Fatal("HasProfile still true after StopProfile")
	}
	got2, err := st.GetInSession(testProf, testSess, info2.ID)
	if err != nil || got2.State != StateEnded || got2.StopReason != "profile_deleted" {
		t.Fatalf("stored2 = %+v, err=%v; want ended/profile_deleted", got2, err)
	}
}

type videoDialCall struct {
	profile  string
	region   *Region
	handover bool
	w        *io.PipeWriter
	ctx      context.Context
}

type fakeVideoBrowser struct {
	ch chan videoDialCall
}

func newFakeVideoBrowser() *fakeVideoBrowser {
	return &fakeVideoBrowser{ch: make(chan videoDialCall, 16)}
}

func (fv *fakeVideoBrowser) dial(ctx context.Context, profile string, region *Region, handover bool) (io.ReadCloser, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	pr, pw := io.Pipe()
	var regCopy *Region
	if region != nil {
		r := *region
		regCopy = &r
	}
	fv.ch <- videoDialCall{profile: profile, region: regCopy, handover: handover, w: pw, ctx: ctx}
	return pr, nil
}

func (fv *fakeVideoBrowser) next(t *testing.T) videoDialCall {
	t.Helper()
	select {
	case c := <-fv.ch:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for video dial")
		return videoDialCall{}
	}
}

func newTestVideoCapturer(t *testing.T) (*Capturer, *Store, *fakeAudioBrowser, *fakeVideoBrowser) {
	t.Helper()
	c, st, fa := newTestCapturer(t)
	fv := newFakeVideoBrowser()
	c.SetVideoDialer(fv.dial)
	return c, st, fa, fv
}

func TestCapturerVideoDualStreamAndRegion(t *testing.T) {
	// Without SetVideoDialer, Video: true must fail with ErrDisabled.
	cNoVid, _, _ := newTestCapturer(t)
	if _, err := cNoVid.Start(StartRequest{SessionID: testSess, Profile: testProf, Video: true, GateAllow: true}); !errors.Is(err, ErrDisabled) {
		t.Fatalf("Start(Video=true) without VideoDialer = %v, want ErrDisabled", err)
	}

	c, st, fa, fv := newTestVideoCapturer(t)
	reg := &Region{X: 100, Y: 50, W: 400, H: 300}
	info, err := c.Start(StartRequest{
		SessionID: testSess,
		Profile:   testProf,
		TokenID:   "tok-v",
		TokenName: "vid-agent",
		Video:     true,
		Region:    reg,
		GateAllow: true,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !info.Video || info.Region == nil || *info.Region != *reg {
		t.Fatalf("Start info = %+v, want Video=true Region=%+v", info, reg)
	}

	ad := fa.next(t)
	vd := fv.next(t)
	if ad.handover || vd.handover {
		t.Fatal("initial dials must not use handover=true")
	}
	if vd.region == nil || *vd.region != *reg {
		t.Fatalf("video dial region = %+v, want %+v", vd.region, reg)
	}

	oggBytes := append(testOggHeaders(1), testAudioPage(1, 2, 'A', 120)...)
	mp4Bytes := append(testMP4Init(), testMP4Fragment(1, 'V', 240)...)
	if _, err := ad.w.Write(oggBytes); err != nil {
		t.Fatal(err)
	}
	if _, err := vd.w.Write(mp4Bytes); err != nil {
		t.Fatal(err)
	}

	wantTotal := int64(len(oggBytes) + len(mp4Bytes))
	waitUntil(t, "both audio and video bytes in flight", func() bool {
		live, ok := c.Status(testSess)
		return ok && live.TotalBytes == wantTotal
	})

	stopped, err := c.Stop(testSess, "stopped")
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	_ = ad.w.Close()
	_ = vd.w.Close()

	if !stopped.Video || stopped.Region == nil || *stopped.Region != *reg || len(stopped.Segments) != 1 {
		t.Fatalf("stopped = %+v", stopped)
	}
	seg := stopped.Segments[0]
	if seg.File != "0001.ogg" || seg.VideoFile != "0001.mp4" || seg.Bytes != int64(len(oggBytes)) || seg.VideoBytes != int64(len(mp4Bytes)) {
		t.Fatalf("segment = %+v", seg)
	}
	if stopped.TotalBytes != wantTotal {
		t.Fatalf("TotalBytes = %d, want %d", stopped.TotalBytes, wantTotal)
	}
	if got := readCapSegment(t, st, testProf, testSess, info.ID, "0001.ogg"); !bytes.Equal(got, oggBytes) {
		t.Fatal("0001.ogg content mismatch")
	}
	if got := readCapSegment(t, st, testProf, testSess, info.ID, "0001.mp4"); !bytes.Equal(got, mp4Bytes) {
		t.Fatal("0001.mp4 content mismatch")
	}
}

func TestCapturerVideoGateCloseDropsPostCloseBytesAndNoPauseOverlap(t *testing.T) {
	c, st, fa, fv := newTestVideoCapturer(t)
	info, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, TokenID: "tok1", Video: true, GateAllow: true})
	if err != nil {
		t.Fatal(err)
	}

	ad1 := fa.next(t)
	vd1 := fv.next(t)
	ogg1 := append(testOggHeaders(10), testAudioPage(10, 2, 'A', 100)...)
	mp41 := append(testMP4Init(), testMP4Fragment(1, 'V', 160)...)
	if _, err := ad1.w.Write(ogg1); err != nil {
		t.Fatal(err)
	}
	if _, err := vd1.w.Write(mp41); err != nil {
		t.Fatal(err)
	}
	want1 := int64(len(ogg1) + len(mp41))
	waitUntil(t, "pre-gate bytes written", func() bool {
		live, ok := c.Status(testSess)
		return ok && live.TotalBytes == want1
	})

	// Person takes control: gate closes immediately.
	c.SetGate(testSess, false, Person)

	// Blast secret post-gate audio and video after SetGate(false).
	go func() {
		for seq := uint32(3); seq <= 20; seq++ {
			if _, err := ad1.w.Write(testAudioPage(10, seq, 'P', 120)); err != nil {
				return
			}
		}
	}()
	go func() {
		for i := 0; i < 20; i++ {
			if _, err := vd1.w.Write(testMP4Fragment(1, 'Q', 200)); err != nil {
				return
			}
		}
	}()

	waitUntil(t, "segment 1 finalized after gate close", func() bool {
		ci, err := st.Get(info.ID)
		return err == nil && len(ci.Segments) == 1
	})

	seg1Ogg := readCapSegment(t, st, testProf, testSess, info.ID, "0001.ogg")
	seg1MP4 := readCapSegment(t, st, testProf, testSess, info.ID, "0001.mp4")
	if bytes.Contains(seg1Ogg, bytes.Repeat([]byte{'P'}, 16)) || len(seg1Ogg) != len(ogg1) {
		t.Fatalf("0001.ogg leaked post-gate bytes: len=%d want=%d", len(seg1Ogg), len(ogg1))
	}
	if bytes.Contains(seg1MP4, bytes.Repeat([]byte{'Q'}, 16)) || len(seg1MP4) != len(mp41) {
		t.Fatalf("0001.mp4 leaked post-gate bytes: len=%d want=%d", len(seg1MP4), len(mp41))
	}

	time.Sleep(15 * time.Millisecond)
	c.SetGate(testSess, true, "")

	ad2 := fa.next(t)
	vd2 := fv.next(t)
	if ad2.handover || vd2.handover {
		t.Fatal("reopen after pause must NOT use handover=true")
	}
	ogg2 := append(testOggHeaders(20), testAudioPage(20, 2, 'R', 80)...)
	mp42 := append(testMP4Init(), testMP4Fragment(1, 'W', 120)...)
	if _, err := ad2.w.Write(ogg2); err != nil {
		t.Fatal(err)
	}
	if _, err := vd2.w.Write(mp42); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "segment 2 bytes written", func() bool {
		live, ok := c.Status(testSess)
		return ok && live.State == StateRunning && live.TotalBytes == want1+int64(len(ogg2)+len(mp42))
	})

	stopped, err := c.Stop(testSess, "stopped")
	if err != nil {
		t.Fatal(err)
	}
	_ = ad1.w.Close()
	_ = vd1.w.Close()
	_ = ad2.w.Close()
	_ = vd2.w.Close()

	if len(stopped.Segments) != 2 {
		t.Fatalf("segments = %+v, want 2", stopped.Segments)
	}
	if stopped.Segments[1].File != "0002.ogg" || stopped.Segments[1].VideoFile != "0002.mp4" {
		t.Fatalf("seg 2 = %+v", stopped.Segments[1])
	}
	if stopped.Segments[1].Start.Before(stopped.Segments[0].End) {
		t.Fatalf("pause resume must not overlap: seg0.End=%v seg1.Start=%v", stopped.Segments[0].End, stopped.Segments[1].Start)
	}
	if len(stopped.Gaps) != 1 || stopped.Gaps[0].Reason != Person {
		t.Fatalf("gaps = %+v, want [Person]", stopped.Gaps)
	}
}

func TestCapturerVideoPlannedRolloverOverlap(t *testing.T) {
	c, _, fa, fv := newTestVideoCapturer(t)
	c.SetSegmentTiming(250*time.Millisecond, 80*time.Millisecond)

	if _, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, TokenID: "tok1", Video: true, GateAllow: true}); err != nil {
		t.Fatal(err)
	}

	ad1 := fa.next(t)
	vd1 := fv.next(t)
	if ad1.handover || vd1.handover {
		t.Fatal("primary dials must not have handover=true")
	}

	// Keep feeding primary audio and video until cancelled.
	go func() {
		defer func() { _ = ad1.w.Close() }()
		if _, err := ad1.w.Write(testOggHeaders(1)); err != nil {
			return
		}
		for seq := uint32(2); ; seq++ {
			if _, err := ad1.w.Write(testAudioPage(1, seq, '1', 60)); err != nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	go func() {
		defer func() { _ = vd1.w.Close() }()
		if _, err := vd1.w.Write(testMP4Init()); err != nil {
			return
		}
		for {
			if _, err := vd1.w.Write(testMP4Fragment(1, '1', 100)); err != nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()

	// Rollover triggers handover=true on BOTH audio and video.
	ad2 := fa.next(t)
	vd2 := fv.next(t)
	if !ad2.handover || !vd2.handover {
		t.Fatalf("rollover dials handover=(%v, %v), want (true, true)", ad2.handover, vd2.handover)
	}
	if _, err := ad2.w.Write(append(testOggHeaders(2), testAudioPage(2, 2, '2', 60)...)); err != nil {
		t.Fatal(err)
	}
	if _, err := vd2.w.Write(append(testMP4Init(), testMP4Fragment(1, '2', 100)...)); err != nil {
		t.Fatal(err)
	}

	// Wait for primary to finish its overlap and commit segment 1.
	waitUntil(t, "primary video segment finalized after overlap", func() bool {
		live, ok := c.Status(testSess)
		return ok && len(live.Segments) >= 1
	})

	stopped, err := c.Stop(testSess, "stopped")
	if err != nil {
		t.Fatal(err)
	}
	_ = ad2.w.Close()
	_ = vd2.w.Close()

	if len(stopped.Segments) < 2 {
		t.Fatalf("segments = %+v, want >= 2", stopped.Segments)
	}
	if stopped.Segments[0].File != "0001.ogg" || stopped.Segments[0].VideoFile != "0001.mp4" ||
		stopped.Segments[1].File != "0002.ogg" || stopped.Segments[1].VideoFile != "0002.mp4" {
		t.Fatalf("unexpected rollover segments: %+v", stopped.Segments)
	}
	if !stopped.Segments[1].Start.Before(stopped.Segments[0].End) {
		t.Fatalf("expected planned rollover overlap: seg0.End=%v seg1.Start=%v", stopped.Segments[0].End, stopped.Segments[1].Start)
	}
	if len(stopped.Gaps) != 0 {
		t.Fatalf("planned rollover should leave no gaps, got %+v", stopped.Gaps)
	}
}

func TestCapturerVideoCorruptMP4MarksLostGapAndRecovers(t *testing.T) {
	c, st, fa, fv := newTestVideoCapturer(t)
	info, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, TokenID: "tok1", Video: true, GateAllow: true})
	if err != nil {
		t.Fatal(err)
	}

	// Attempt 1: audio valid, video sends corrupt MP4 -> aborts unpaired draft, marks Lost gap, and retries.
	ad1 := fa.next(t)
	vd1 := fv.next(t)
	go func() { _, _ = ad1.w.Write(append(testOggHeaders(1), testAudioPage(1, 2, 'A', 64)...)) }()
	_, _ = vd1.w.Write([]byte("not-valid-mp4-data"))
	_ = vd1.w.Close()

	// Attempt 2: both valid -> recovers cleanly with a Lost gap recorded and paired 0001.ogg + 0001.mp4.
	ad2 := fa.next(t)
	vd2 := fv.next(t)
	_ = ad1.w.Close()
	time.Sleep(15 * time.Millisecond)
	ogg2 := append(testOggHeaders(2), testAudioPage(2, 2, 'B', 64)...)
	mp42 := append(testMP4Init(), testMP4Fragment(1, 'V', 100)...)
	if _, err := ad2.w.Write(ogg2); err != nil {
		t.Fatal(err)
	}
	if _, err := vd2.w.Write(mp42); err != nil {
		t.Fatal(err)
	}
	wantBytes := int64(len(ogg2) + len(mp42))
	waitUntil(t, "recovered video segment bytes", func() bool {
		live, ok := c.Status(testSess)
		return ok && live.TotalBytes == wantBytes
	})

	stopped, err := c.Stop(testSess, "stopped")
	if err != nil {
		t.Fatal(err)
	}
	_ = ad2.w.Close()
	_ = vd2.w.Close()

	if len(stopped.Segments) != 1 {
		t.Fatalf("segments = %+v, want exactly 1 paired segment (no unpaired .ogg from attempt 1)", stopped.Segments)
	}
	seg := stopped.Segments[0]
	if seg.File != "0001.ogg" || seg.VideoFile != "0001.mp4" || seg.Bytes != int64(len(ogg2)) || seg.VideoBytes != int64(len(mp42)) {
		t.Fatalf("segment = %+v, want paired 0001.ogg + 0001.mp4", seg)
	}
	if got := readCapSegment(t, st, testProf, testSess, info.ID, "0001.ogg"); !bytes.Equal(got, ogg2) {
		t.Fatal("0001.ogg content mismatch")
	}
	if got := readCapSegment(t, st, testProf, testSess, info.ID, "0001.mp4"); !bytes.Equal(got, mp42) {
		t.Fatal("0001.mp4 content mismatch")
	}

	hasLost := false
	for _, g := range stopped.Gaps {
		if g.Reason == Lost {
			hasLost = true
		}
	}
	if !hasLost {
		t.Fatalf("expected Lost gap after corrupt MP4, got gaps=%+v", stopped.Gaps)
	}
}

func TestCapturerVideoNeverCommitsUnpairedHalfSegments(t *testing.T) {
	assertOnlyIndexOnDisk := func(t *testing.T, st *Store, captureID string) {
		t.Helper()
		entries, err := os.ReadDir(filepath.Join(st.dir, testProf, testSess, captureID))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Name() != "index.json" {
				t.Errorf("unexpected leftover segment file on disk: %s", e.Name())
			}
		}
	}

	t.Run("video opens while audio fails before opening", func(t *testing.T) {
		c, st, fa, fv := newTestVideoCapturer(t)
		info, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, TokenID: "tok1", Video: true, GateAllow: true})
		if err != nil {
			t.Fatal(err)
		}

		ad1 := fa.next(t)
		vd1 := fv.next(t)
		mp41 := append(testMP4Init(), testMP4Fragment(1, 'V', 140)...)
		if _, err := vd1.w.Write(mp41); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, "video track opened in flight", func() bool {
			live, ok := c.Status(testSess)
			return ok && live.TotalBytes == int64(len(mp41))
		})

		// Audio fails header check before opening.
		_, _ = ad1.w.Write([]byte("not-an-ogg-stream"))
		_ = ad1.w.Close()

		// Wait for retry attempt 2 so attempt 1 has fully aborted and rolled back.
		ad2 := fa.next(t)
		vd2 := fv.next(t)
		_ = vd1.w.Close()
		time.Sleep(15 * time.Millisecond)

		waitUntil(t, "in-flight bytes rolled back to 0", func() bool {
			live, ok := c.Status(testSess)
			return ok && live.TotalBytes == 0 && len(live.Segments) == 0
		})

		stopped, err := c.Stop(testSess, "stopped")
		if err != nil {
			t.Fatal(err)
		}
		_ = ad2.w.Close()
		_ = vd2.w.Close()

		if len(stopped.Segments) != 0 || stopped.TotalBytes != 0 {
			t.Fatalf("stopped = %+v, want 0 segments and 0 bytes", stopped)
		}
		assertOnlyIndexOnDisk(t, st, info.ID)
		hasLost := false
		for _, g := range stopped.Gaps {
			if g.Reason == Lost {
				hasLost = true
			}
		}
		if !hasLost {
			t.Fatalf("expected Lost gap when video opened and audio failed, got gaps=%+v", stopped.Gaps)
		}
	})

	t.Run("video opens while audio cancels before opening", func(t *testing.T) {
		c, st, fa, fv := newTestVideoCapturer(t)
		info, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, TokenID: "tok1", Video: true, GateAllow: true})
		if err != nil {
			t.Fatal(err)
		}

		ad := fa.next(t)
		vd := fv.next(t)
		mp41 := append(testMP4Init(), testMP4Fragment(1, 'V', 140)...)
		if _, err := vd.w.Write(mp41); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, "video track opened before stop", func() bool {
			live, ok := c.Status(testSess)
			return ok && live.TotalBytes == int64(len(mp41))
		})

		stopped, err := c.Stop(testSess, "stopped")
		if err != nil {
			t.Fatal(err)
		}
		_ = ad.w.Close()
		_ = vd.w.Close()

		if len(stopped.Segments) != 0 || stopped.TotalBytes != 0 {
			t.Fatalf("stopped = %+v, want 0 segments and 0 bytes", stopped)
		}
		assertOnlyIndexOnDisk(t, st, info.ID)
	})

	t.Run("audio opens while video dial fails then recovers with paired segment", func(t *testing.T) {
		c, st, fa := newTestCapturer(t)
		fv := newFakeVideoBrowser()
		var dialAttempt atomic.Int32
		audioReady := make(chan struct{})
		c.SetVideoDialer(func(ctx context.Context, profile string, region *Region, handover bool) (io.ReadCloser, error) {
			if dialAttempt.Add(1) == 1 {
				select {
				case <-audioReady:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return nil, errors.New("video endpoint unavailable")
			}
			return fv.dial(ctx, profile, region, handover)
		})

		info, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, TokenID: "tok1", Video: true, GateAllow: true})
		if err != nil {
			t.Fatal(err)
		}

		ad1 := fa.next(t)
		ogg1 := append(testOggHeaders(1), testAudioPage(1, 2, 'A', 80)...)
		if _, err := ad1.w.Write(ogg1); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, "audio track opened before video dial fails", func() bool {
			live, ok := c.Status(testSess)
			return ok && live.TotalBytes == int64(len(ogg1))
		})
		close(audioReady)

		// Attempt 2: both audio and video succeed -> should be segment 0001 (seq rolled back).
		ad2 := fa.next(t)
		vd2 := fv.next(t)
		_ = ad1.w.Close()
		time.Sleep(15 * time.Millisecond)

		ogg2 := append(testOggHeaders(2), testAudioPage(2, 2, 'B', 90)...)
		mp42 := append(testMP4Init(), testMP4Fragment(1, 'V', 130)...)
		if _, err := ad2.w.Write(ogg2); err != nil {
			t.Fatal(err)
		}
		if _, err := vd2.w.Write(mp42); err != nil {
			t.Fatal(err)
		}
		wantTotal := int64(len(ogg2) + len(mp42))
		waitUntil(t, "paired segment 2 in flight", func() bool {
			live, ok := c.Status(testSess)
			return ok && live.TotalBytes == wantTotal
		})

		stopped, err := c.Stop(testSess, "stopped")
		if err != nil {
			t.Fatal(err)
		}
		_ = ad2.w.Close()
		_ = vd2.w.Close()

		if len(stopped.Segments) != 1 {
			t.Fatalf("segments = %+v, want 1 paired segment", stopped.Segments)
		}
		seg := stopped.Segments[0]
		if seg.File != "0001.ogg" || seg.VideoFile != "0001.mp4" || seg.Bytes != int64(len(ogg2)) || seg.VideoBytes != int64(len(mp42)) {
			t.Fatalf("segment = %+v, want paired 0001.ogg + 0001.mp4", seg)
		}
		entries, err := os.ReadDir(filepath.Join(st.dir, testProf, testSess, info.ID))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Name() != "index.json" && e.Name() != "0001.ogg" && e.Name() != "0001.mp4" {
				t.Errorf("unexpected file on disk: %s", e.Name())
			}
		}
		hasLost := false
		for _, g := range stopped.Gaps {
			if g.Reason == Lost {
				hasLost = true
			}
		}
		if !hasLost {
			t.Fatalf("expected Lost gap after aborted audio-only attempt, got gaps=%+v", stopped.Gaps)
		}
	})
}

func TestCapturerVideoMaxSegmentsNoRaceOnFinalSegment(t *testing.T) {
	// Exercise concurrent audio+video opening on the final allowed segment
	// (ac.segments == maxSegments - 1) under -race across repeated trials so
	// neither track can prematurely abort the final segment with outLimit.
	for trial := 0; trial < 5; trial++ {
		c, _, fa, fv := newTestVideoCapturer(t)
		c.maxSegments = 1

		if _, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, TokenID: "tok1", Video: true, GateAllow: true}); err != nil {
			t.Fatalf("trial %d Start: %v", trial, err)
		}

		ad := fa.next(t)
		vd := fv.next(t)
		oggBytes := append(testOggHeaders(1), testAudioPage(1, 2, 'A', 96)...)
		mp4Bytes := append(testMP4Init(), testMP4Fragment(1, 'V', 160)...)

		// Release both writes simultaneously to maximize concurrent race exposure.
		startCh := make(chan struct{})
		var wwg sync.WaitGroup
		wwg.Add(2)
		go func() {
			defer wwg.Done()
			<-startCh
			_, _ = ad.w.Write(oggBytes)
		}()
		go func() {
			defer wwg.Done()
			<-startCh
			_, _ = vd.w.Write(mp4Bytes)
		}()
		close(startCh)
		wwg.Wait()

		wantTotal := int64(len(oggBytes) + len(mp4Bytes))
		waitUntil(t, "final allowed paired segment open", func() bool {
			live, ok := c.Status(testSess)
			return ok && live.TotalBytes == wantTotal
		})

		stopped, err := c.Stop(testSess, "stopped")
		if err != nil {
			t.Fatalf("trial %d Stop: %v", trial, err)
		}
		_ = ad.w.Close()
		_ = vd.w.Close()

		if stopped.StopReason != "stopped" {
			t.Fatalf("trial %d StopReason = %q, want stopped (premature limit race)", trial, stopped.StopReason)
		}
		if len(stopped.Segments) != 1 || stopped.Segments[0].File != "0001.ogg" || stopped.Segments[0].VideoFile != "0001.mp4" {
			t.Fatalf("trial %d segments = %+v, want 1 paired segment", trial, stopped.Segments)
		}
	}
}

func TestCapturerVideoNoRoomAndCaptureCapStopCleanly(t *testing.T) {
	t.Run("ErrNoRoom stops video capture", func(t *testing.T) {
		c, st, fa, fv := newTestVideoCapturer(t)
		st.SetLimits(Limits{MaxBytes: 1024, MinFree: 0, Retention: 24 * time.Hour})

		info, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, TokenID: "tok1", Video: true, GateAllow: true})
		if err != nil {
			t.Fatal(err)
		}
		ad := fa.next(t)
		vd := fv.next(t)
		defer func() {
			_ = ad.w.Close()
			_ = vd.w.Close()
		}()
		go func() { _, _ = ad.w.Write(append(testOggHeaders(1), testAudioPage(1, 2, 'A', 64)...)) }()
		// Fragment larger than 1024-byte store quota triggers ErrNoRoom.
		go func() { _, _ = vd.w.Write(append(testMP4Init(), testMP4Fragment(1, 'V', 1200)...)) }()

		waitUntil(t, "video capture stops on ErrNoRoom", func() bool {
			_, ok := c.Status(testSess)
			return !ok
		})
		got, err := st.Get(info.ID)
		if err != nil || got.State != StateEnded || got.StopReason != "no_room" || len(got.Segments) != 0 {
			t.Fatalf("stored = %+v, err=%v; want ended/no_room with 0 unpaired segments", got, err)
		}
	})

	t.Run("MaxMP4CaptureBytes stops capture with limit", func(t *testing.T) {
		c, st, fa, fv := newTestVideoCapturer(t)
		c.maxMP4CaptureBytes = 500

		info, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, TokenID: "tok1", Video: true, GateAllow: true})
		if err != nil {
			t.Fatal(err)
		}
		ad := fa.next(t)
		vd := fv.next(t)
		defer func() {
			_ = ad.w.Close()
			_ = vd.w.Close()
		}()
		go func() { _, _ = ad.w.Write(append(testOggHeaders(1), testAudioPage(1, 2, 'A', 64)...)) }()
		go func() { _, _ = vd.w.Write(append(testMP4Init(), testMP4Fragment(1, 'V', 600)...)) }()

		waitUntil(t, "video capture stops on MP4 capture cap", func() bool {
			_, ok := c.Status(testSess)
			return !ok
		})
		got, err := st.Get(info.ID)
		if err != nil || got.State != StateEnded || got.StopReason != "limit" || len(got.Segments) != 0 {
			t.Fatalf("stored = %+v, err=%v; want ended/limit with 0 unpaired segments", got, err)
		}
	})
}
