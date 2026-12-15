package capture

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type logRecord struct {
	level slog.Level
	msg   string
}

type captureLogHandler struct {
	mu      sync.Mutex
	records []logRecord
}

func (h *captureLogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *captureLogHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.records = append(h.records, logRecord{level: r.Level, msg: r.Message})
	h.mu.Unlock()
	return nil
}
func (h *captureLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureLogHandler) WithGroup(string) slog.Handler      { return h }

// syncHookHandler invokes onRecord synchronously on the logging goroutine.
type syncHookHandler struct {
	onRecord func(slog.Record)
}

func (h *syncHookHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *syncHookHandler) Handle(_ context.Context, r slog.Record) error {
	h.onRecord(r)
	return nil
}
func (h *syncHookHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *syncHookHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureLogHandler) messages() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, len(h.records))
	for i, r := range h.records {
		out[i] = r.msg
	}
	return out
}

func (h *captureLogHandler) hasMessage(msg string) bool {
	return slices.Contains(h.messages(), msg)
}

func (h *captureLogHandler) countMessage(msg string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range h.records {
		if r.msg == msg {
			n++
		}
	}
	return n
}

// recordingClock wraps fakeClock and records scheduled durations and active timers.
type recordingClock struct {
	*fakeClock
	recMu     sync.Mutex
	durations []time.Duration
}

func newRecordingClock(start time.Time) *recordingClock {
	return &recordingClock{fakeClock: newFakeClock(start)}
}

// afterFunc registers the timer with the fake clock and records d while
// holding recMu for both steps. Tests wait on scheduled() and then call
// advance(); if d were visible before the timer was registered, advance could
// run first and the timer would miss its deadline, stalling the test. Holding
// recMu across both steps means scheduled() only reports timers that advance
// can already fire.
//
// Lock order is recMu -> fakeClock.mu. Nothing acquires recMu while holding
// fakeClock.mu: fakeClock.afterFunc releases mu before returning, and advance
// runs callbacks (which may re-enter afterFunc) after releasing mu.
func (rc *recordingClock) afterFunc(d time.Duration, fn func()) Timer {
	rc.recMu.Lock()
	defer rc.recMu.Unlock()
	timer := rc.fakeClock.afterFunc(d, fn)
	rc.durations = append(rc.durations, d)
	return timer
}

func (rc *recordingClock) scheduled() []time.Duration {
	rc.recMu.Lock()
	defer rc.recMu.Unlock()
	return slices.Clone(rc.durations)
}

func (rc *recordingClock) activeTimerCount() int {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	n := 0
	for _, ft := range rc.timers {
		if ft.active {
			n++
		}
	}
	return n
}

func assertStoreReservationsClean(t *testing.T, st *Store, captureID string) {
	t.Helper()
	st.mu.Lock()
	defer st.mu.Unlock()
	if got := st.pending[captureID]; got != 0 {
		t.Errorf("store pending[%s] = %d, want 0", captureID, got)
	}
	if got := st.writing[captureID]; got != 0 {
		t.Errorf("store writing[%s] = %d, want 0", captureID, got)
	}
}

func newDirectActiveCapture(t *testing.T, st *Store, capID string, video bool, now time.Time) *activeCapture {
	t.Helper()
	info := CaptureInfo{
		ID:         capID,
		SessionID:  testSess,
		Profile:    testProf,
		State:      StateRunning,
		Video:      video,
		StartedAt:  now,
		MaxMinutes: DefaultMaxMinutes,
		Segments:   []Segment{},
	}
	if err := st.createCapture(info); err != nil {
		t.Fatalf("createCapture: %v", err)
	}
	return &activeCapture{
		id:         capID,
		sessionID:  testSess,
		profile:    testProf,
		startedAt:  now,
		maxMinutes: DefaultMaxMinutes,
		video:      video,
		kick:       make(chan struct{}, 1),
		events:     make(chan streamEvent, 16),
		done:       make(chan struct{}),
		allow:      true,
		epoch:      1,
		state:      StateRunning,
		cancels:    map[uint64]context.CancelFunc{},
		warned:     map[string]bool{},
	}
}

type onCloseReadCloser struct {
	io.ReadCloser
	onClose func()
}

func (o *onCloseReadCloser) Close() error {
	if o.onClose != nil {
		o.onClose()
	}
	return o.ReadCloser.Close()
}

func readDoneEvent(t *testing.T, ac *activeCapture) streamEvent {
	t.Helper()
	for {
		select {
		case ev := <-ac.events:
			if ev.kind == evDone {
				return ev
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for evDone")
			return streamEvent{}
		}
	}
}

// TestCharacterizationAudioWorkerOutcomePrecedence verifies outcome precedence,
// backoff, warning logs, and cleanup in runStream across dial, header, and read
// failure scenarios with conflicting cancellation, gate closure, and rollover.
func TestCharacterizationAudioWorkerOutcomePrecedence(t *testing.T) {
	const retryAfter = 77 * time.Millisecond
	baseNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name        string
		stage       string // "dial", "header", "read_err", "read_eof", "post_read"
		gateOpen    bool
		cancelCtx   bool
		rolledOver  bool
		wantOutcome streamOutcome
		wantBackoff time.Duration
		wantWarnMsg string
		wantErr     bool
	}{
		{
			name:        "dial failure with open gate and live ctx",
			stage:       "dial",
			gateOpen:    true,
			wantOutcome: outDialFailed,
			wantBackoff: 0,
			wantErr:     true,
		},
		{
			name:        "dial failure with cancelled ctx yields gate closed",
			stage:       "dial",
			gateOpen:    true,
			cancelCtx:   true,
			wantOutcome: outGateClosed,
			wantBackoff: 0,
		},
		{
			name:        "dial failure with gate closed and live ctx yields dial failed",
			stage:       "dial",
			gateOpen:    false,
			wantOutcome: outDialFailed,
			wantBackoff: 0,
			wantErr:     true,
		},
		{
			name:        "dial failure with rollover and live ctx yields dial failed",
			stage:       "dial",
			gateOpen:    true,
			rolledOver:  true,
			wantOutcome: outDialFailed,
			wantBackoff: 0,
			wantErr:     true,
		},
		{
			name:        "dial failure with cancelled ctx and gate closed yields gate closed",
			stage:       "dial",
			gateOpen:    false,
			cancelCtx:   true,
			wantOutcome: outGateClosed,
			wantBackoff: 0,
		},
		{
			name:        "header failure with open gate warns and backs off",
			stage:       "header",
			gateOpen:    true,
			wantOutcome: outBadStream,
			wantBackoff: retryAfter,
			wantWarnMsg: "browser audio stream failed Ogg/Opus header check",
			wantErr:     true,
		},
		{
			name:        "header failure with gate closed suppresses warning",
			stage:       "header",
			gateOpen:    false,
			wantOutcome: outGateClosed,
			wantBackoff: 0,
		},
		{
			name:        "header failure with cancelled ctx suppresses warning",
			stage:       "header",
			gateOpen:    true,
			cancelCtx:   true,
			wantOutcome: outGateClosed,
			wantBackoff: 0,
		},
		{
			name:        "read error with open gate warns and sets Lost",
			stage:       "read_err",
			gateOpen:    true,
			wantOutcome: outBadStream,
			wantBackoff: retryAfter,
			wantWarnMsg: "browser audio stream framing or cap error",
			wantErr:     true,
		},
		{
			name:        "read EOF with open gate yields outEOF without warning",
			stage:       "read_eof",
			gateOpen:    true,
			wantOutcome: outEOF,
			wantBackoff: retryAfter,
		},
		{
			name:        "read error with rollover and cancelled ctx prefers rollover",
			stage:       "read_err",
			gateOpen:    true,
			cancelCtx:   true,
			rolledOver:  true,
			wantOutcome: outRolledOver,
			wantBackoff: 0,
		},
		{
			name:        "read error with gate closed and rollover prefers gate closed",
			stage:       "read_err",
			gateOpen:    false,
			cancelCtx:   true,
			rolledOver:  true,
			wantOutcome: outGateClosed,
			wantBackoff: 0,
		},
		{
			name:        "read error with cancelled ctx and no rollover yields gate closed",
			stage:       "read_err",
			gateOpen:    true,
			cancelCtx:   true,
			rolledOver:  false,
			wantOutcome: outGateClosed,
			wantBackoff: 0,
		},
		{
			name:        "post-read gate closed drops page and beats rollover",
			stage:       "post_read",
			gateOpen:    false,
			rolledOver:  true,
			wantOutcome: outGateClosed,
			wantBackoff: 0,
		},
		{
			name:        "post-read rollover drops page and yields rolled over",
			stage:       "post_read",
			gateOpen:    true,
			rolledOver:  true,
			wantOutcome: outRolledOver,
			wantBackoff: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st, _ := newTestStore(t)
			lh := &captureLogHandler{}
			ac := newDirectActiveCapture(t, st, testCap1, false, baseNow)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			job := &streamJob{id: 1, epoch: 1, cancel: cancel}
			ac.cancels[1] = cancel

			applySignals := func() {
				if tc.rolledOver {
					job.rolledOver.Store(true)
				}
				if !tc.gateOpen {
					ac.mu.Lock()
					ac.allow = false
					ac.epoch++
					ac.mu.Unlock()
				}
				if tc.cancelCtx {
					cancel()
				}
			}

			dial := func(dctx context.Context, _ string, _ bool) (io.ReadCloser, error) {
				switch tc.stage {
				case "dial":
					applySignals()
					return nil, errors.New("dial boom")
				case "header":
					pr, pw := io.Pipe()
					go func() {
						applySignals()
						_, _ = pw.Write([]byte("NOT_OGG_HEADER_BYTES_1234567890"))
						_ = pw.Close()
					}()
					return pr, nil
				case "read_err":
					pr, pw := io.Pipe()
					go func() {
						_, _ = pw.Write(testOggHeaders(1))
						applySignals()
						_, _ = pw.Write([]byte("BAD_PAGE_FRAMING_1234567890"))
						_ = pw.Close()
					}()
					return pr, nil
				case "read_eof":
					pr, pw := io.Pipe()
					go func() {
						_, _ = pw.Write(testOggHeaders(1))
						applySignals()
						_ = pw.Close()
					}()
					return pr, nil
				case "post_read":
					pr, pw := io.Pipe()
					go func() {
						_, _ = pw.Write(testOggHeaders(1))
						applySignals()
						_, _ = pw.Write(testAudioPage(1, 2, 'X', 64))
						_ = pw.Close()
					}()
					return pr, nil
				default:
					t.Fatalf("unknown stage %q", tc.stage)
					return nil, nil
				}
			}

			c := NewCapturer(st, dial, slog.New(lh))
			c.retryAfter = retryAfter
			c.SetClock(func() time.Time { return baseNow }, func(d time.Duration, fn func()) Timer {
				return time.AfterFunc(d, fn)
			})
			defer c.Close()

			c.runStream(ctx, ac, job)
			ev := readDoneEvent(t, ac)

			if ev.outcome != tc.wantOutcome {
				t.Fatalf("outcome = %v, want %v (err=%v)", ev.outcome, tc.wantOutcome, ev.err)
			}
			if ev.backoff != tc.wantBackoff {
				t.Fatalf("backoff = %v, want %v", ev.backoff, tc.wantBackoff)
			}
			if (ev.err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr=%v", ev.err, tc.wantErr)
			}
			if tc.wantWarnMsg != "" {
				if !lh.hasMessage(tc.wantWarnMsg) {
					t.Fatalf("warnings = %v, want %q", lh.messages(), tc.wantWarnMsg)
				}
			} else if len(lh.messages()) != 0 {
				t.Fatalf("unexpected warnings = %v", lh.messages())
			}

			ac.mu.Lock()
			_, stillCancel := ac.cancels[job.id]
			inFlight := ac.inFlight
			ac.mu.Unlock()
			if stillCancel {
				t.Fatal("job cancel entry leaked in ac.cancels")
			}
			if inFlight != 0 {
				t.Fatalf("inFlight = %d, want 0", inFlight)
			}
			assertStoreReservationsClean(t, st, testCap1)
		})
	}
}

// TestCharacterizationVideoWorkerOutcomePrecedenceAndPeerCancel verifies
// outcome precedence, peer track cancellation, warning messages, backoff, and
// reservation/slot cleanup across runVideoStream dial, header, read, and
// conflicting signal combinations.
func TestCharacterizationVideoWorkerOutcomePrecedenceAndPeerCancel(t *testing.T) {
	const retryAfter = 83 * time.Millisecond
	baseNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name               string
		audioMode          string // "hang", "dial_err", "bad_header", "open_then_hang", "open_then_eof", "open_then_bad_page"
		videoMode          string // "hang", "dial_err", "bad_header", "open_then_hang", "open_then_eof", "open_then_bad_frag"
		closeGateAfter     bool
		setRolloverAfter   bool
		signalOnPeerCancel bool // apply gate/rollover signal when peer observes segCtx cancellation (exercises post-join precedence)
		wantOutcome        streamOutcome
		wantBackoff        time.Duration
		wantWarnMsg        string
		wantPeerCanceled   bool
		wantCommitted      bool
		wantLostGap        bool
	}{
		{
			name:             "audio dial fails cancels hanging video peer",
			audioMode:        "dial_err",
			videoMode:        "hang",
			wantOutcome:      outDialFailed,
			wantBackoff:      0,
			wantPeerCanceled: true,
		},
		{
			name:             "video dial fails cancels hanging audio peer",
			audioMode:        "hang",
			videoMode:        "dial_err",
			wantOutcome:      outDialFailed,
			wantBackoff:      0,
			wantPeerCanceled: true,
		},
		{
			name:             "audio bad header cancels hanging video peer and warns",
			audioMode:        "bad_header",
			videoMode:        "hang",
			wantOutcome:      outBadStream,
			wantBackoff:      retryAfter,
			wantWarnMsg:      "browser audio stream failed Ogg/Opus header check",
			wantPeerCanceled: true,
		},
		{
			name:             "video bad fMP4 init cancels hanging audio peer and warns",
			audioMode:        "hang",
			videoMode:        "bad_header",
			wantOutcome:      outBadStream,
			wantBackoff:      retryAfter,
			wantWarnMsg:      "browser video stream failed fMP4 init check",
			wantPeerCanceled: true,
		},
		{
			name:             "both open then audio EOF commits paired segment with Lost gap and cancels video",
			audioMode:        "open_then_eof",
			videoMode:        "open_then_hang",
			wantOutcome:      outEOF,
			wantBackoff:      retryAfter,
			wantPeerCanceled: true,
			wantCommitted:    true,
			wantLostGap:      true,
		},
		{
			name:             "both open then video framing error commits paired segment with Lost gap and warns",
			audioMode:        "open_then_hang",
			videoMode:        "open_then_bad_frag",
			wantOutcome:      outBadStream,
			wantBackoff:      retryAfter,
			wantWarnMsg:      "browser video stream framing or cap error",
			wantPeerCanceled: true,
			wantCommitted:    true,
			wantLostGap:      true,
		},
		{
			name:             "both open then audio framing error commits paired segment with Lost gap and warns",
			audioMode:        "open_then_bad_page",
			videoMode:        "open_then_hang",
			wantOutcome:      outBadStream,
			wantBackoff:      retryAfter,
			wantWarnMsg:      "browser audio stream framing or cap error",
			wantPeerCanceled: true,
			wantCommitted:    true,
			wantLostGap:      true,
		},
		{
			name:             "both open then gate closes while rolledOver also set prefers gate closed",
			audioMode:        "open_then_hang",
			videoMode:        "open_then_hang",
			closeGateAfter:   true,
			setRolloverAfter: true,
			wantOutcome:      outGateClosed,
			wantBackoff:      0,
			wantCommitted:    true,
		},
		{
			name:             "both open then planned rollover cancels both and commits cleanly without Lost gap",
			audioMode:        "open_then_hang",
			videoMode:        "open_then_hang",
			setRolloverAfter: true,
			wantOutcome:      outRolledOver,
			wantBackoff:      0,
			wantCommitted:    true,
		},
		{
			name:               "both open then video EOF + rollover prefers rollover over EOF",
			audioMode:          "open_then_hang",
			videoMode:          "open_then_eof",
			setRolloverAfter:   true,
			signalOnPeerCancel: true,
			wantOutcome:        outRolledOver,
			wantBackoff:        0,
			wantPeerCanceled:   true,
			wantCommitted:      true,
		},
		{
			name:               "both open then video framing error + rollover preserves outBadStream over rollover",
			audioMode:          "open_then_hang",
			videoMode:          "open_then_bad_frag",
			setRolloverAfter:   true,
			signalOnPeerCancel: true,
			wantOutcome:        outBadStream,
			wantBackoff:        retryAfter,
			wantWarnMsg:        "browser video stream framing or cap error",
			wantPeerCanceled:   true,
			wantCommitted:      true,
			wantLostGap:        true,
		},
		{
			name:               "both open then video framing error + gate close prefers gate closed over outBadStream",
			audioMode:          "open_then_hang",
			videoMode:          "open_then_bad_frag",
			closeGateAfter:     true,
			signalOnPeerCancel: true,
			wantOutcome:        outGateClosed,
			wantBackoff:        0,
			wantWarnMsg:        "browser video stream framing or cap error",
			wantPeerCanceled:   true,
			wantCommitted:      true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st, _ := newTestStore(t)
			lh := &captureLogHandler{}
			ac := newDirectActiveCapture(t, st, testCap1, true, baseNow)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			job := &streamJob{id: 1, epoch: 1, cancel: cancel}
			ac.cancels[1] = cancel

			var (
				audioPeerCanceled atomic.Bool
				videoPeerCanceled atomic.Bool
				audioOpenedCh     = make(chan struct{})
				videoOpenedCh     = make(chan struct{})
				actionReady       = make(chan struct{})
				signalsApplied    sync.Once
			)

			applySignals := func() {
				signalsApplied.Do(func() {
					if tc.setRolloverAfter {
						job.rolledOver.Store(true)
					}
					if tc.closeGateAfter {
						ac.mu.Lock()
						ac.allow = false
						ac.epoch++
						ac.mu.Unlock()
					}
				})
			}

			// Wait for evOpened when both tracks are expected to open before triggering post-open faults/signals.
			var helperWG sync.WaitGroup
			needsBothOpen := tc.audioMode[:4] == "open" && tc.videoMode[:4] == "open"
			if needsBothOpen {
				helperWG.Add(1)
				go func() {
					defer helperWG.Done()
					defer close(actionReady)
					select {
					case <-audioOpenedCh:
					case <-ctx.Done():
						return
					}
					select {
					case <-videoOpenedCh:
					case <-ctx.Done():
						return
					}
					// Wait until evOpened is emitted so recordOpen has completed for both tracks.
					select {
					case ev := <-ac.events:
						if ev.kind != evOpened {
							t.Errorf("expected evOpened, got %v", ev.kind)
						}
					case <-ctx.Done():
						return
					case <-time.After(3 * time.Second):
						return
					}
					if !tc.signalOnPeerCancel {
						applySignals()
					}
					if tc.audioMode == "open_then_hang" && tc.videoMode == "open_then_hang" && (tc.closeGateAfter || tc.setRolloverAfter) {
						cancel()
					}
				}()
			} else {
				close(actionReady)
			}

			audioDial := func(dctx context.Context, _ string, _ bool) (io.ReadCloser, error) {
				switch tc.audioMode {
				case "hang":
					<-dctx.Done()
					audioPeerCanceled.Store(true)
					return nil, dctx.Err()
				case "dial_err":
					return nil, errors.New("audio dial error")
				case "bad_header":
					pr, pw := io.Pipe()
					helperWG.Add(1)
					go func() {
						defer helperWG.Done()
						_, _ = pw.Write([]byte("BAD_OGG_HEADER_DATA_1234567890"))
						_ = pw.Close()
					}()
					return pr, nil
				case "open_then_hang":
					pr, pw := io.Pipe()
					helperWG.Add(1)
					go func() {
						defer helperWG.Done()
						defer func() { _ = pw.Close() }()
						_, _ = pw.Write(append(testOggHeaders(1), testAudioPage(1, 2, 'A', 64)...))
						close(audioOpenedCh)
						<-dctx.Done()
					}()
					return &onCloseReadCloser{ReadCloser: pr, onClose: func() {
						if dctx.Err() != nil {
							audioPeerCanceled.Store(true)
						}
						if tc.signalOnPeerCancel {
							applySignals()
						}
					}}, nil
				case "open_then_eof":
					pr, pw := io.Pipe()
					helperWG.Add(1)
					go func() {
						defer helperWG.Done()
						defer func() { _ = pw.Close() }()
						_, _ = pw.Write(append(testOggHeaders(1), testAudioPage(1, 2, 'A', 64)...))
						close(audioOpenedCh)
						select {
						case <-actionReady:
						case <-dctx.Done():
						}
					}()
					return pr, nil
				case "open_then_bad_page":
					pr, pw := io.Pipe()
					helperWG.Add(1)
					go func() {
						defer helperWG.Done()
						defer func() { _ = pw.Close() }()
						_, _ = pw.Write(append(testOggHeaders(1), testAudioPage(1, 2, 'A', 64)...))
						close(audioOpenedCh)
						select {
						case <-actionReady:
							_, _ = pw.Write([]byte("CORRUPT_OGG_PAGE_1234567890"))
						case <-dctx.Done():
						}
					}()
					return pr, nil
				default:
					t.Fatalf("unknown audioMode %q", tc.audioMode)
					return nil, nil
				}
			}

			videoDial := func(dctx context.Context, _ string, _ *Region, _ bool) (io.ReadCloser, error) {
				switch tc.videoMode {
				case "hang":
					<-dctx.Done()
					videoPeerCanceled.Store(true)
					return nil, dctx.Err()
				case "dial_err":
					return nil, errors.New("video dial error")
				case "bad_header":
					pr, pw := io.Pipe()
					helperWG.Add(1)
					go func() {
						defer helperWG.Done()
						_, _ = pw.Write([]byte("BAD_MP4_INIT_DATA_1234567890"))
						_ = pw.Close()
					}()
					return pr, nil
				case "open_then_hang":
					pr, pw := io.Pipe()
					helperWG.Add(1)
					go func() {
						defer helperWG.Done()
						defer func() { _ = pw.Close() }()
						_, _ = pw.Write(append(testMP4Init(), testMP4Fragment(1, 'V', 100)...))
						close(videoOpenedCh)
						<-dctx.Done()
					}()
					return &onCloseReadCloser{ReadCloser: pr, onClose: func() {
						if dctx.Err() != nil {
							videoPeerCanceled.Store(true)
						}
					}}, nil
				case "open_then_eof":
					pr, pw := io.Pipe()
					helperWG.Add(1)
					go func() {
						defer helperWG.Done()
						defer func() { _ = pw.Close() }()
						_, _ = pw.Write(append(testMP4Init(), testMP4Fragment(1, 'V', 100)...))
						close(videoOpenedCh)
						select {
						case <-actionReady:
						case <-dctx.Done():
						}
					}()
					return pr, nil
				case "open_then_bad_frag":
					pr, pw := io.Pipe()
					helperWG.Add(1)
					go func() {
						defer helperWG.Done()
						defer func() { _ = pw.Close() }()
						_, _ = pw.Write(append(testMP4Init(), testMP4Fragment(1, 'V', 100)...))
						close(videoOpenedCh)
						select {
						case <-actionReady:
							_, _ = pw.Write([]byte("CORRUPT_MP4_FRAG_1234567890"))
						case <-dctx.Done():
						}
					}()
					return pr, nil
				default:
					t.Fatalf("unknown videoMode %q", tc.videoMode)
					return nil, nil
				}
			}

			c := NewCapturer(st, audioDial, slog.New(lh))
			c.SetVideoDialer(videoDial)
			c.retryAfter = retryAfter
			c.SetClock(func() time.Time { return baseNow }, func(d time.Duration, fn func()) Timer {
				return time.AfterFunc(d, fn)
			})
			c.SetSegmentTiming(time.Hour, 0)
			defer c.Close()

			c.runVideoStream(ctx, ac, job)
			helperWG.Wait()
			ev := readDoneEvent(t, ac)

			if ev.outcome != tc.wantOutcome {
				t.Fatalf("outcome = %v, want %v (err=%v)", ev.outcome, tc.wantOutcome, ev.err)
			}
			if ev.backoff != tc.wantBackoff {
				t.Fatalf("backoff = %v, want %v", ev.backoff, tc.wantBackoff)
			}
			if tc.wantWarnMsg != "" && !lh.hasMessage(tc.wantWarnMsg) {
				t.Fatalf("warnings = %v, want %q", lh.messages(), tc.wantWarnMsg)
			}
			if tc.wantPeerCanceled && !audioPeerCanceled.Load() && !videoPeerCanceled.Load() {
				t.Fatal("expected peer track context to be cancelled")
			}

			gotInfo, err := st.GetInSession(testProf, testSess, testCap1)
			if err != nil {
				t.Fatalf("GetInSession: %v", err)
			}
			if tc.wantCommitted {
				if len(gotInfo.Segments) != 1 || gotInfo.Segments[0].File != "0001.ogg" || gotInfo.Segments[0].VideoFile != "0001.mp4" {
					t.Fatalf("segments = %+v, want 1 paired segment", gotInfo.Segments)
				}
			} else if len(gotInfo.Segments) != 0 {
				t.Fatalf("segments = %+v, want 0", gotInfo.Segments)
			}

			ac.mu.Lock()
			inFlight := ac.inFlight
			videoInFlight := ac.videoInFlight
			draftsOpen := ac.draftsOpen
			segs := ac.segments
			gapWhy := ac.gapWhy
			_, stillCancel := ac.cancels[job.id]
			ac.mu.Unlock()

			if stillCancel {
				t.Fatal("job cancel entry leaked in ac.cancels")
			}
			if inFlight != 0 || videoInFlight != 0 || draftsOpen != 0 {
				t.Fatalf("inFlight=%d videoInFlight=%d draftsOpen=%d, want all 0", inFlight, videoInFlight, draftsOpen)
			}
			wantSegs := 0
			if tc.wantCommitted {
				wantSegs = 1
			}
			if segs != wantSegs {
				t.Fatalf("ac.segments = %d, want %d", segs, wantSegs)
			}
			if tc.wantLostGap && gapWhy != Lost {
				t.Fatalf("ac.gapWhy = %q, want %q", gapWhy, Lost)
			}
			if !tc.wantLostGap && gapWhy == Lost {
				t.Fatalf("unexpected Lost gapWhy on outcome %v", tc.wantOutcome)
			}
			assertStoreReservationsClean(t, st, testCap1)
		})
	}
}

// TestCharacterizationRetryDelayAndWarnOnce verifies exact retry schedules and
// warnOnce deduplication across dial failures, header failures, and EOFs.
func TestCharacterizationRetryDelayAndWarnOnce(t *testing.T) {
	t.Run("dial failure retry backoff schedule and warnOnce after 10 failures", func(t *testing.T) {
		st, _ := newTestStore(t)
		baseNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		rc := newRecordingClock(baseNow)
		lh := &captureLogHandler{}

		var dialCount atomic.Int32
		dialed := make(chan int32, 32)
		dial := func(ctx context.Context, _ string, _ bool) (io.ReadCloser, error) {
			n := dialCount.Add(1)
			dialed <- n
			return nil, errors.New("connection refused")
		}

		c := NewCapturer(st, dial, slog.New(lh))
		c.SetClock(rc.now, rc.afterFunc)
		c.maxStreamErrors = 5 // stops at 5*3 = 15 dial failures
		defer c.Close()

		endedCh := make(chan CaptureInfo, 1)
		c.OnEnd = func(ci CaptureInfo) { endedCh <- ci }

		if _, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, GateAllow: true}); err != nil {
			t.Fatal(err)
		}

		// Drive all 15 dial failures via the fake clock.
		for attempt := int32(1); attempt <= 15; attempt++ {
			select {
			case got := <-dialed:
				if got != attempt {
					t.Fatalf("dial attempt = %d, want %d", got, attempt)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for dial attempt %d", attempt)
			}
			if attempt < 15 {
				// Wait until the coordinator schedules the retry timer (maxTimer is already 1 active timer).
				waitUntil(t, "retry timer scheduled", func() bool {
					return len(rc.scheduled()) >= int(attempt)+1
				})
				if attempt <= 10 {
					rc.advance(50 * time.Millisecond)
				} else {
					shift := min(int(attempt)-10, 5)
					rc.advance(min(250*time.Millisecond<<shift, 5*time.Second))
				}
			}
		}

		select {
		case ended := <-endedCh:
			if ended.StopReason != "stream_error" {
				t.Fatalf("StopReason = %q, want stream_error", ended.StopReason)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for stream_error OnEnd")
		}

		// Scheduled durations: [0] is maxTimer (45m), [1..10] are 50ms, [11..14] are 500ms, 1s, 2s, 4s.
		gotDurs := rc.scheduled()
		wantRetries := []time.Duration{
			50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond,
			50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond,
			500 * time.Millisecond, 1 * time.Second, 2 * time.Second, 4 * time.Second,
		}
		if len(gotDurs) != 1+len(wantRetries) {
			t.Fatalf("scheduled durations = %v, want maxTimer + %v", gotDurs, wantRetries)
		}
		for i, want := range wantRetries {
			if gotDurs[i+1] != want {
				t.Errorf("retry[%d] = %v, want %v", i+1, gotDurs[i+1], want)
			}
		}
		// Warn once for dial failure despite 4 failures above threshold (11..14).
		if cnt := lh.countMessage("can't open browser audio stream; retrying"); cnt != 1 {
			t.Fatalf("dial warning count = %d, want 1 (logs=%v)", cnt, lh.messages())
		}
		if active := rc.activeTimerCount(); active != 0 {
			t.Fatalf("active timers after stop = %d, want 0", active)
		}
	})

	t.Run("header failure uses retryAfter and warnOnce across retries", func(t *testing.T) {
		st, _ := newTestStore(t)
		baseNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		rc := newRecordingClock(baseNow)
		lh := &captureLogHandler{}

		dialed := make(chan struct{}, 8)
		dial := func(ctx context.Context, _ string, _ bool) (io.ReadCloser, error) {
			dialed <- struct{}{}
			return io.NopCloser(bytes.NewReader([]byte("BAD_HEADER_12345678901234567890"))), nil
		}

		c := NewCapturer(st, dial, slog.New(lh))
		c.SetClock(rc.now, rc.afterFunc)
		c.retryAfter = 321 * time.Millisecond
		c.maxStreamErrors = 3
		defer c.Close()

		endedCh := make(chan CaptureInfo, 1)
		c.OnEnd = func(ci CaptureInfo) { endedCh <- ci }

		if _, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, GateAllow: true}); err != nil {
			t.Fatal(err)
		}

		for i := 1; i <= 3; i++ {
			select {
			case <-dialed:
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out on header attempt %d", i)
			}
			if i < 3 {
				waitUntil(t, "header retry timer scheduled", func() bool {
					return len(rc.scheduled()) >= i+1
				})
				rc.advance(321 * time.Millisecond)
			}
		}

		select {
		case ended := <-endedCh:
			if ended.StopReason != "stream_error" {
				t.Fatalf("StopReason = %q, want stream_error", ended.StopReason)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for stream_error OnEnd")
		}

		gotDurs := rc.scheduled()
		if len(gotDurs) != 3 || gotDurs[1] != 321*time.Millisecond || gotDurs[2] != 321*time.Millisecond {
			t.Fatalf("scheduled durations = %v, want [45m, 321ms, 321ms]", gotDurs)
		}
		if cnt := lh.countMessage("browser audio stream failed Ogg/Opus header check"); cnt != 1 {
			t.Fatalf("header warning count = %d, want 1", cnt)
		}
		if active := rc.activeTimerCount(); active != 0 {
			t.Fatalf("active timers after stop = %d, want 0", active)
		}
	})
}

// TestCharacterizationVideoGateCloseDuringOverlap verifies that closing the
// gate during a planned video+audio rollover overlap cancels all 4 streams
// (primary audio/video + handover audio/video), drops all post-close bytes,
// leaves zero leaked reservations/part files, and terminates cleanly.
func TestCharacterizationVideoGateCloseDuringOverlap(t *testing.T) {
	c, st, fa, fv := newTestVideoCapturer(t)
	c.SetSegmentTiming(220*time.Millisecond, 120*time.Millisecond)

	info, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, TokenID: "tok1", Video: true, GateAllow: true})
	if err != nil {
		t.Fatal(err)
	}

	ad1 := fa.next(t)
	vd1 := fv.next(t)
	var gateMu sync.Mutex
	gateClosed := false

	go func() {
		defer func() { _ = ad1.w.Close() }()
		_, _ = ad1.w.Write(testOggHeaders(1))
		for seq := uint32(2); ; seq++ {
			gateMu.Lock()
			closed := gateClosed
			gateMu.Unlock()
			mark := byte('1')
			if closed {
				mark = 'Z'
			}
			if _, err := ad1.w.Write(testAudioPage(1, seq, mark, 80)); err != nil {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
	}()
	go func() {
		defer func() { _ = vd1.w.Close() }()
		_, _ = vd1.w.Write(testMP4Init())
		for {
			gateMu.Lock()
			closed := gateClosed
			gateMu.Unlock()
			mark := byte('1')
			if closed {
				mark = 'Z'
			}
			if _, err := vd1.w.Write(testMP4Fragment(1, mark, 120)); err != nil {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
	}()

	// Wait for rollover handover dials on both audio and video.
	ad2 := fa.next(t)
	vd2 := fv.next(t)
	if !ad2.handover || !vd2.handover {
		t.Fatalf("expected handover dials, got audio=%v video=%v", ad2.handover, vd2.handover)
	}
	// Open both tracks on handover stream so both primary and handover drafts are open simultaneously.
	if _, err := ad2.w.Write(append(testOggHeaders(2), testAudioPage(2, 2, '2', 80)...)); err != nil {
		t.Fatal(err)
	}
	if _, err := vd2.w.Write(append(testMP4Init(), testMP4Fragment(1, '2', 120)...)); err != nil {
		t.Fatal(err)
	}
	// Wait briefly for handover evOpened to register overlap.
	time.Sleep(25 * time.Millisecond)

	// Close gate mid-overlap! Call SetGate before flipping gateClosed so
	// writer goroutines cannot emit 'Z' sentinel bytes while the gate is open.
	c.SetGate(testSess, false, Person)
	gateMu.Lock()
	gateClosed = true
	gateMu.Unlock()

	// Blast post-close data on handover pipes too.
	go func() {
		defer func() { _ = ad2.w.Close() }()
		for seq := uint32(3); seq <= 25; seq++ {
			if _, err := ad2.w.Write(testAudioPage(2, seq, 'Z', 100)); err != nil {
				return
			}
		}
	}()
	go func() {
		defer func() { _ = vd2.w.Close() }()
		for i := 0; i < 25; i++ {
			if _, err := vd2.w.Write(testMP4Fragment(1, 'Z', 160)); err != nil {
				return
			}
		}
	}()

	waitUntil(t, "all 4 paired stream contexts cancelled", func() bool {
		return ad1.ctx.Err() != nil && vd1.ctx.Err() != nil && ad2.ctx.Err() != nil && vd2.ctx.Err() != nil
	})

	stopped, err := c.Stop(testSess, "stopped")
	if err != nil {
		t.Fatal(err)
	}
	if len(stopped.Segments) == 0 {
		t.Fatal("expected at least 1 committed paired segment before gate close")
	}
	for _, seg := range stopped.Segments {
		if seg.File == "" || seg.VideoFile == "" {
			t.Fatalf("unpaired segment committed: %+v", seg)
		}
		ogg := readCapSegment(t, st, testProf, testSess, info.ID, seg.File)
		if bytes.Contains(ogg, bytes.Repeat([]byte{'Z'}, 16)) {
			t.Fatalf("%s leaked bytes written after mid-overlap gate close", seg.File)
		}
		mp4 := readCapSegment(t, st, testProf, testSess, info.ID, seg.VideoFile)
		if bytes.Contains(mp4, bytes.Repeat([]byte{'Z'}, 16)) {
			t.Fatalf("%s leaked bytes written after mid-overlap gate close", seg.VideoFile)
		}
	}

	// Verify no leftover .part files and zero store reservations.
	entries, err := os.ReadDir(filepath.Join(st.dir, testProf, testSess, info.ID))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".part" {
			t.Errorf("leftover .part file after overlap gate close: %s", e.Name())
		}
	}
	assertStoreReservationsClean(t, st, info.ID)
}

// TestCharacterizationCapsNoRoomAndCommitFailure verifies segment/minute/capture
// caps, ErrNoRoom during subsequent writes, and commit failure rollback across
// audio and video workers.
func TestCharacterizationCapsNoRoomAndCommitFailure(t *testing.T) {
	t.Run("audio segment byte cap commits existing draft with Lost gap and warns", func(t *testing.T) {
		st, _ := newTestStore(t)
		lh := &captureLogHandler{}
		fb := newFakeAudioBrowser()
		c := NewCapturer(st, fb.dial, slog.New(lh))
		c.maxSegmentBytes = 250
		c.maxStreamErrors = 1
		c.retryAfter = 10 * time.Millisecond
		defer c.Close()

		endedCh := make(chan CaptureInfo, 1)
		c.OnEnd = func(ci CaptureInfo) { endedCh <- ci }

		if _, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, GateAllow: true}); err != nil {
			t.Fatal(err)
		}
		d := fb.next(t)
		defer func() { _ = d.w.Close() }()
		go func() {
			_, _ = d.w.Write(testOggHeaders(1))
			_, _ = d.w.Write(testAudioPage(1, 2, 'A', 40))
			time.Sleep(15 * time.Millisecond)
			_, _ = d.w.Write(testAudioPage(1, 3, 'B', 200)) // exceeds maxSegmentBytes=250
		}()

		select {
		case ended := <-endedCh:
			if ended.StopReason != "stream_error" {
				t.Fatalf("StopReason = %q, want stream_error", ended.StopReason)
			}
			if len(ended.Segments) != 1 {
				t.Fatalf("segments = %+v, want 1 committed segment", ended.Segments)
			}
			if !lh.hasMessage("capture segment reached max byte cap") {
				t.Fatalf("warnings = %v, want segment cap warning", lh.messages())
			}
			assertStoreReservationsClean(t, st, ended.ID)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for segment cap stop")
		}
	})

	t.Run("audio minute rate cap commits draft and warns", func(t *testing.T) {
		st, _ := newTestStore(t)
		lh := &captureLogHandler{}
		fb := newFakeAudioBrowser()
		c := NewCapturer(st, fb.dial, slog.New(lh))
		c.maxPerMinute = 250
		c.maxStreamErrors = 1
		c.retryAfter = 10 * time.Millisecond
		defer c.Close()

		endedCh := make(chan CaptureInfo, 1)
		c.OnEnd = func(ci CaptureInfo) { endedCh <- ci }

		if _, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, GateAllow: true}); err != nil {
			t.Fatal(err)
		}
		d := fb.next(t)
		defer func() { _ = d.w.Close() }()
		go func() {
			_, _ = d.w.Write(testOggHeaders(1))
			_, _ = d.w.Write(testAudioPage(1, 2, 'A', 40))
			time.Sleep(15 * time.Millisecond)
			_, _ = d.w.Write(testAudioPage(1, 3, 'B', 200))
		}()

		select {
		case ended := <-endedCh:
			if ended.StopReason != "stream_error" {
				t.Fatalf("StopReason = %q, want stream_error", ended.StopReason)
			}
			if !lh.hasMessage("capture stream exceeded per-minute rate cap") {
				t.Fatalf("warnings = %v, want minute cap warning", lh.messages())
			}
			assertStoreReservationsClean(t, st, ended.ID)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for minute cap stop")
		}
	})

	t.Run("video subsequent write ErrNoRoom commits opened paired segment and stops no_room", func(t *testing.T) {
		c, st, fa, fv := newTestVideoCapturer(t)
		ogg1 := append(testOggHeaders(1), testAudioPage(1, 2, 'A', 64)...)
		mp41 := append(testMP4Init(), testMP4Fragment(1, 'V', 100)...)
		// Allow opening both tracks, then reject the 2nd video fragment with ErrNoRoom.
		st.SetLimits(Limits{MaxBytes: int64(len(ogg1) + len(mp41) + 400), MinFree: 0, Retention: 24 * time.Hour})

		endedCh := make(chan CaptureInfo, 1)
		c.OnEnd = func(ci CaptureInfo) { endedCh <- ci }

		if _, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, Video: true, GateAllow: true}); err != nil {
			t.Fatal(err)
		}
		ad := fa.next(t)
		vd := fv.next(t)
		defer func() {
			_ = ad.w.Close()
			_ = vd.w.Close()
		}()

		if _, err := ad.w.Write(ogg1); err != nil {
			t.Fatal(err)
		}
		if _, err := vd.w.Write(mp41); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, "both tracks opened", func() bool {
			live, ok := c.Status(testSess)
			return ok && live.TotalBytes == int64(len(ogg1)+len(mp41))
		})

		// Second video fragment exceeds remaining quota -> ErrNoRoom.
		go func() { _, _ = vd.w.Write(testMP4Fragment(2, 'X', 1000)) }()

		select {
		case ended := <-endedCh:
			if ended.StopReason != "no_room" {
				t.Fatalf("StopReason = %q, want no_room", ended.StopReason)
			}
			if len(ended.Segments) != 1 || ended.Segments[0].File != "0001.ogg" || ended.Segments[0].VideoFile != "0001.mp4" {
				t.Fatalf("segments = %+v, want 1 committed paired segment", ended.Segments)
			}
			assertStoreReservationsClean(t, st, ended.ID)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for no_room OnEnd")
		}
	})

	t.Run("video segment byte cap and minute cap emit exact warnings and cancel audio peer", func(t *testing.T) {
		for _, mode := range []string{"seg-cap", "minute-cap"} {
			t.Run(mode, func(t *testing.T) {
				st, _ := newTestStore(t)
				lh := &captureLogHandler{}
				fa := newFakeAudioBrowser()
				fv := newFakeVideoBrowser()
				c := NewCapturer(st, fa.dial, slog.New(lh))
				c.SetVideoDialer(fv.dial)
				c.maxStreamErrors = 1
				c.retryAfter = 10 * time.Millisecond
				if mode == "seg-cap" {
					c.maxMP4SegmentBytes = 260
				} else {
					c.maxMP4PerMinute = 260
				}
				defer c.Close()

				endedCh := make(chan CaptureInfo, 1)
				c.OnEnd = func(ci CaptureInfo) { endedCh <- ci }

				if _, err := c.Start(StartRequest{SessionID: testSess, Profile: testProf, Video: true, GateAllow: true}); err != nil {
					t.Fatal(err)
				}
				ad := fa.next(t)
				vd := fv.next(t)
				defer func() {
					_ = ad.w.Close()
					_ = vd.w.Close()
				}()

				ogg1 := append(testOggHeaders(1), testAudioPage(1, 2, 'A', 64)...)
				mp41 := append(testMP4Init(), testMP4Fragment(1, 'V', 40)...)
				_, _ = ad.w.Write(ogg1)
				_, _ = vd.w.Write(mp41)
				waitUntil(t, "initial paired open", func() bool {
					live, ok := c.Status(testSess)
					return ok && live.TotalBytes == int64(len(ogg1)+len(mp41))
				})
				// Second fragment pushes past 260 bytes.
				go func() { _, _ = vd.w.Write(testMP4Fragment(2, 'V', 200)) }()

				select {
				case ended := <-endedCh:
					if ended.StopReason != "stream_error" {
						t.Fatalf("StopReason = %q, want stream_error", ended.StopReason)
					}
					wantMsg := "video capture segment reached max byte cap"
					if mode == "minute-cap" {
						wantMsg = "video stream exceeded per-minute rate cap"
					}
					if !lh.hasMessage(wantMsg) {
						t.Fatalf("warnings = %v, want %q", lh.messages(), wantMsg)
					}
					if ad.ctx.Err() == nil {
						t.Fatal("audio peer ctx was not cancelled after video cap error")
					}
					assertStoreReservationsClean(t, st, ended.ID)
				case <-time.After(3 * time.Second):
					t.Fatal("timed out waiting for video cap stop")
				}
			})
		}
	})

	t.Run("paired segment commit failure rolls back accounting and warns", func(t *testing.T) {
		st, _ := newTestStore(t)
		lh := &captureLogHandler{}
		baseNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		ac := newDirectActiveCapture(t, st, testCap1, true, baseNow)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		job := &streamJob{id: 1, epoch: 1, cancel: cancel}
		ac.cancels[1] = cancel

		audioDial := func(dctx context.Context, _ string, _ bool) (io.ReadCloser, error) {
			pr, pw := io.Pipe()
			go func() {
				defer func() { _ = pw.Close() }()
				_, _ = pw.Write(append(testOggHeaders(1), testAudioPage(1, 2, 'A', 64)...))
				<-dctx.Done()
			}()
			return pr, nil
		}
		videoDial := func(dctx context.Context, _ string, _ *Region, _ bool) (io.ReadCloser, error) {
			pr, pw := io.Pipe()
			go func() {
				defer func() { _ = pw.Close() }()
				_, _ = pw.Write(append(testMP4Init(), testMP4Fragment(1, 'V', 100)...))
				<-dctx.Done()
			}()
			return pr, nil
		}

		c := NewCapturer(st, audioDial, slog.New(lh))
		c.SetVideoDialer(videoDial)
		c.SetClock(func() time.Time { return baseNow }, func(d time.Duration, fn func()) Timer {
			return time.AfterFunc(d, fn)
		})
		c.SetSegmentTiming(time.Hour, 0)
		defer c.Close()

		done := make(chan struct{})
		go func() {
			c.runVideoStream(ctx, ac, job)
			close(done)
		}()

		// Wait until both tracks have opened the paired draft.
		select {
		case ev := <-ac.events:
			if ev.kind != evOpened {
				t.Fatalf("got event %v, want evOpened", ev.kind)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for evOpened")
		}

		// Close store root so draft.commit fails with ErrNotFound, then cancel stream.
		st.Close()
		ac.mu.Lock()
		ac.allow = false
		ac.epoch++
		ac.mu.Unlock()
		cancel()

		<-done
		ev := readDoneEvent(t, ac)
		if ev.outcome != outGateClosed {
			t.Fatalf("outcome = %v, want outGateClosed", ev.outcome)
		}
		if !lh.hasMessage("saving capture segment") {
			t.Fatalf("warnings = %v, want commit warning", lh.messages())
		}

		ac.mu.Lock()
		inFlight := ac.inFlight
		videoInFlight := ac.videoInFlight
		draftsOpen := ac.draftsOpen
		segs := ac.segments
		ac.mu.Unlock()
		if inFlight != 0 || videoInFlight != 0 || draftsOpen != 0 || segs != 0 {
			t.Fatalf("after commit error rollback: inFlight=%d videoInFlight=%d draftsOpen=%d segs=%d, want all 0",
				inFlight, videoInFlight, draftsOpen, segs)
		}
		assertStoreReservationsClean(t, st, testCap1)
	})
}

// TestCharacterizationAudioCapCommitsBeforeWarning verifies that when a
// subsequent audio-only page trips the segment or per-minute cap, the open
// draft is committed before the cap warning is logged. runStream runs on the
// test goroutine with an in-memory body and a fixed clock, and the log hook
// runs synchronously, so no sleeps or background assertions are needed.
func TestCharacterizationAudioCapCommitsBeforeWarning(t *testing.T) {
	baseNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name    string
		mode    string
		wantMsg string
	}{
		{name: "segment cap", mode: "seg-cap", wantMsg: "capture segment reached max byte cap"},
		{name: "minute cap", mode: "minute-cap", wantMsg: "capture stream exceeded per-minute rate cap"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, _ := newTestStore(t)
			ac := newDirectActiveCapture(t, st, testCap1, false, baseNow)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			job := &streamJob{id: 1, epoch: 1, cancel: cancel}
			ac.cancels[1] = cancel

			var (
				warned          int
				segsAtWarn      int
				draftsAtWarn    int
				lookupErrAtWarn error
				otherMsgs       []string
			)
			hook := &syncHookHandler{onRecord: func(r slog.Record) {
				if r.Message != tc.wantMsg {
					otherMsgs = append(otherMsgs, r.Message)
					return
				}
				warned++
				info, err := st.GetInSession(testProf, testSess, testCap1)
				lookupErrAtWarn = err
				segsAtWarn = len(info.Segments)
				ac.mu.Lock()
				draftsAtWarn = ac.draftsOpen
				ac.mu.Unlock()
			}}

			var body []byte
			body = append(body, testOggHeaders(1)...)
			body = append(body, testAudioPage(1, 2, 'A', 40)...)
			body = append(body, testAudioPage(1, 3, 'B', 200)...)
			dial := func(context.Context, string, bool) (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(body)), nil
			}

			c := NewCapturer(st, dial, slog.New(hook))
			c.retryAfter = 10 * time.Millisecond
			if tc.mode == "seg-cap" {
				c.maxSegmentBytes = 250
			} else {
				c.maxPerMinute = 250
			}
			c.SetClock(func() time.Time { return baseNow }, nil)
			defer c.Close()

			c.runStream(ctx, ac, job)
			ev := readDoneEvent(t, ac)

			if ev.outcome != outBadStream || !errors.Is(ev.err, ErrOverCap) {
				t.Fatalf("outcome = %v err = %v, want outBadStream ErrOverCap", ev.outcome, ev.err)
			}
			if len(otherMsgs) != 0 {
				t.Fatalf("unexpected warnings = %v", otherMsgs)
			}
			if warned != 1 {
				t.Fatalf("cap warning count = %d, want 1", warned)
			}
			if lookupErrAtWarn != nil {
				t.Fatalf("GetInSession at warning: %v", lookupErrAtWarn)
			}
			if segsAtWarn != 1 || draftsAtWarn != 0 {
				t.Fatalf("at warning: segments=%d draftsOpen=%d, want committed segment (1, 0)", segsAtWarn, draftsAtWarn)
			}

			ac.mu.Lock()
			gapWhy := ac.gapWhy
			inFlight := ac.inFlight
			ac.mu.Unlock()
			if gapWhy != Lost {
				t.Fatalf("ac.gapWhy = %q, want %q", gapWhy, Lost)
			}
			if inFlight != 0 {
				t.Fatalf("inFlight = %d, want 0", inFlight)
			}
			assertStoreReservationsClean(t, st, testCap1)
		})
	}
}

// TestClassifyStreamErrorTruthTable exhaustively verifies the shared stream
// error classification helper across every phase and signal combination.
func TestClassifyStreamErrorTruthTable(t *testing.T) {
	const retryAfter = 123 * time.Millisecond
	boom := errors.New("stream fault")

	t.Run("dial phase exhaustive signals", func(t *testing.T) {
		for _, gateOpen := range []bool{false, true} {
			for _, jobCanceled := range []bool{false, true} {
				for _, rolledOver := range []bool{false, true} {
					for _, peerCanceled := range []bool{false, true} {
						sig := streamSignals{
							gateOpen:     gateOpen,
							jobCanceled:  jobCanceled,
							rolledOver:   rolledOver,
							peerCanceled: peerCanceled,
						}
						got := classifyStreamError(streamPhaseDial, sig, boom, retryAfter)
						var want streamErrAction
						switch {
						case !gateOpen || jobCanceled:
							want = streamErrAction{res: trackResult{outcome: outGateClosed}}
						case rolledOver:
							want = streamErrAction{res: trackResult{outcome: outRolledOver}}
						case peerCanceled:
							want = streamErrAction{res: trackResult{outcome: outGateClosed}}
						default:
							want = streamErrAction{
								res:        trackResult{outcome: outDialFailed, err: boom},
								cancelPeer: true,
							}
						}
						if got != want {
							t.Errorf("dial sig=%+v: got %+v, want %+v", sig, got, want)
						}
					}
				}
			}
		}
	})

	t.Run("header phase exhaustive signals", func(t *testing.T) {
		for _, gateOpen := range []bool{false, true} {
			for _, jobCanceled := range []bool{false, true} {
				for _, rolledOver := range []bool{false, true} {
					for _, peerCanceled := range []bool{false, true} {
						sig := streamSignals{
							gateOpen:     gateOpen,
							jobCanceled:  jobCanceled,
							rolledOver:   rolledOver,
							peerCanceled: peerCanceled,
						}
						got := classifyStreamError(streamPhaseHeader, sig, boom, retryAfter)
						var want streamErrAction
						switch {
						case !gateOpen || jobCanceled:
							want = streamErrAction{res: trackResult{outcome: outGateClosed}}
						case rolledOver:
							want = streamErrAction{res: trackResult{outcome: outRolledOver}}
						case peerCanceled:
							want = streamErrAction{res: trackResult{outcome: outGateClosed}}
						default:
							want = streamErrAction{
								res:        trackResult{outcome: outBadStream, err: boom, backoff: retryAfter},
								cancelPeer: true,
								warn:       true,
							}
						}
						if got != want {
							t.Errorf("header sig=%+v: got %+v, want %+v", sig, got, want)
						}
					}
				}
			}
		}
	})

	t.Run("read phase exhaustive signals for EOF and framing error", func(t *testing.T) {
		for _, errVal := range []error{io.EOF, boom} {
			for _, gateOpen := range []bool{false, true} {
				for _, jobCanceled := range []bool{false, true} {
					for _, rolledOver := range []bool{false, true} {
						for _, peerCanceled := range []bool{false, true} {
							sig := streamSignals{
								gateOpen:     gateOpen,
								jobCanceled:  jobCanceled,
								rolledOver:   rolledOver,
								peerCanceled: peerCanceled,
							}
							got := classifyStreamError(streamPhaseRead, sig, errVal, retryAfter)
							var want streamErrAction
							switch {
							case !gateOpen:
								want = streamErrAction{res: trackResult{outcome: outGateClosed}}
							case rolledOver:
								want = streamErrAction{res: trackResult{outcome: outRolledOver}}
							case jobCanceled || peerCanceled:
								want = streamErrAction{res: trackResult{outcome: outGateClosed}}
							case errors.Is(errVal, io.EOF):
								want = streamErrAction{
									res:        trackResult{outcome: outEOF, backoff: retryAfter},
									cancelPeer: true,
									gapWhy:     Lost,
								}
							default:
								want = streamErrAction{
									res:        trackResult{outcome: outBadStream, err: errVal, backoff: retryAfter},
									cancelPeer: true,
									warn:       true,
									gapWhy:     Lost,
								}
							}
							if got != want {
								t.Errorf("read err=%v sig=%+v: got %+v, want %+v", errVal, sig, got, want)
							}
						}
					}
				}
			}
		}
	})

	t.Run("post-read stop classification", func(t *testing.T) {
		for _, gateOpen := range []bool{false, true} {
			for _, jobCanceled := range []bool{false, true} {
				for _, rolledOver := range []bool{false, true} {
					for _, peerCanceled := range []bool{false, true} {
						sig := streamSignals{
							gateOpen:     gateOpen,
							jobCanceled:  jobCanceled,
							rolledOver:   rolledOver,
							peerCanceled: peerCanceled,
						}
						out, stop := classifyPostReadStop(sig)
						var wantOut streamOutcome
						var wantStop bool
						switch {
						case !gateOpen:
							wantOut, wantStop = outGateClosed, true
						case rolledOver:
							wantOut, wantStop = outRolledOver, true
						case peerCanceled:
							wantOut, wantStop = outGateClosed, true
						}
						if out != wantOut || stop != wantStop {
							t.Errorf("post-read sig=%+v: got (%v,%v), want (%v,%v)", sig, out, stop, wantOut, wantStop)
						}
					}
				}
			}
		}
	})

	t.Run("finalizePairedOutcome reconciliation truth table", func(t *testing.T) {
		audioErr := errors.New("audio err")
		videoErr := errors.New("video err")
		// Equal priority: audio wins tie-break.
		tie := finalizePairedOutcome(
			trackResult{outcome: outBadStream, err: audioErr, backoff: retryAfter},
			trackResult{outcome: outBadStream, err: videoErr, backoff: retryAfter},
			true, false,
		)
		if !errors.Is(tie.err, audioErr) || tie.outcome != outBadStream {
			t.Fatalf("tie-break = %+v, want audioErr", tie)
		}

		// Higher video priority wins.
		vidWins := finalizePairedOutcome(
			trackResult{outcome: outEOF, backoff: retryAfter},
			trackResult{outcome: outNoRoom, err: ErrNoRoom},
			false, true,
		)
		if vidWins.outcome != outNoRoom || !errors.Is(vidWins.err, ErrNoRoom) {
			t.Fatalf("no_room vs gate+rollover = %+v, want outNoRoom", vidWins)
		}

		allOutcomes := []streamOutcome{
			outGateClosed, outRolledOver, outEOF, outDialFailed, outBadStream, outLimit, outNoRoom,
		}
		for _, o := range allOutcomes {
			for _, gateOpen := range []bool{false, true} {
				for _, rolledOver := range []bool{false, true} {
					in := trackResult{outcome: o, err: boom, backoff: retryAfter}
					got := finalizePairedOutcome(in, trackResult{outcome: outGateClosed}, gateOpen, rolledOver)
					want := in
					if !gateOpen && o != outNoRoom && o != outLimit {
						want = trackResult{outcome: outGateClosed}
					} else if rolledOver && o != outNoRoom && o != outLimit && o != outBadStream {
						want = trackResult{outcome: outRolledOver}
					}
					if got != want {
						t.Errorf("finalize(o=%v, gate=%v, roll=%v) = %+v, want %+v", o, gateOpen, rolledOver, got, want)
					}
				}
			}
		}
	})
}
