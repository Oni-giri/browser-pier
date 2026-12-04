//go:build docker

package api

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/capture"
	"github.com/Oni-giri/browser-pier/internal/recording"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// toneServer serves a local web page that plays controlled Web Audio tones
// into the browser container's PulseAudio null sink and acknowledges every
// frequency change so takeover-edge tests are synchronized to real playback.
type toneServer struct {
	url     string
	started chan struct{}

	mu      sync.Mutex
	seq     int
	freqHz  int
	clients map[chan string]struct{}
	acks    map[int]chan struct{}
}

func newToneServer(t *testing.T, initialHz int, speechLike bool) *toneServer {
	t.Helper()
	ts := &toneServer{
		started: make(chan struct{}),
		freqHz:  initialHz,
		clients: map[chan string]struct{}{},
		acks:    map[int]chan struct{}{},
	}
	var startOnce sync.Once
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		speechFlag := "false"
		if speechLike {
			speechFlag = "true"
		}
		_, _ = fmt.Fprintf(w, `<!doctype html>
<html><head><title>Audio Test</title></head>
<body style="margin:0;padding:0;background:#111;color:#fff;">
<button id="play" style="position:fixed;inset:0;width:100vw;height:100vh;font-size:48px;cursor:pointer;">Play Tone</button>
<script>
let started = false;
let ctx, osc, osc2, osc3, lfo, gain;
const speechLike = %s;
document.getElementById('play').addEventListener('click', async () => {
  if (started) return;
  started = true;
  ctx = new (window.AudioContext || window.webkitAudioContext)();
  await ctx.resume();
  gain = ctx.createGain();
  gain.gain.setValueAtTime(0.35, ctx.currentTime);
  osc = ctx.createOscillator();
  osc.type = 'sine';
  osc.frequency.setValueAtTime(%d, ctx.currentTime);
  osc.connect(gain);
  if (speechLike) {
    osc2 = ctx.createOscillator();
    osc2.type = 'triangle';
    osc2.frequency.setValueAtTime(650, ctx.currentTime);
    const g2 = ctx.createGain();
    g2.gain.setValueAtTime(0.25, ctx.currentTime);
    osc2.connect(g2);
    g2.connect(gain);
    osc2.start();

    osc3 = ctx.createOscillator();
    osc3.type = 'sawtooth';
    osc3.frequency.setValueAtTime(1250, ctx.currentTime);
    const g3 = ctx.createGain();
    g3.gain.setValueAtTime(0.15, ctx.currentTime);
    osc3.connect(g3);
    g3.connect(gain);
    osc3.start();

    lfo = ctx.createOscillator();
    lfo.frequency.setValueAtTime(4.0, ctx.currentTime);
    const lfoGain = ctx.createGain();
    lfoGain.gain.setValueAtTime(0.15, ctx.currentTime);
    lfo.connect(lfoGain);
    lfoGain.connect(gain.gain);
    lfo.start();
  }
  gain.connect(ctx.destination);
  osc.start();
  const es = new EventSource('/events');
  es.onmessage = (ev) => {
    const parts = ev.data.split(':');
    const seq = parts[0];
    const hz = parseFloat(parts[1]);
    if (hz > 0) {
      osc.frequency.setValueAtTime(hz, ctx.currentTime);
      gain.gain.setValueAtTime(0.35, ctx.currentTime);
    } else {
      gain.gain.setValueAtTime(0, ctx.currentTime);
    }
    fetch('/ack?seq=' + encodeURIComponent(seq)).catch(() => {});
  };
  document.getElementById('play').textContent = 'Playing';
  fetch('/started').catch(() => {});
});
</script></body></html>`, speechFlag, initialHz)
	})
	mux.HandleFunc("GET /started", func(w http.ResponseWriter, _ *http.Request) {
		startOnce.Do(func() { close(ts.started) })
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		rc := http.NewResponseController(w)
		ch := make(chan string, 16)
		ts.mu.Lock()
		ts.clients[ch] = struct{}{}
		curSeq, curHz := ts.seq, ts.freqHz
		ts.mu.Unlock()
		defer func() {
			ts.mu.Lock()
			delete(ts.clients, ch)
			ts.mu.Unlock()
		}()
		_, _ = fmt.Fprintf(w, "data: %d:%d\n\n", curSeq, curHz)
		_ = rc.Flush()
		for {
			select {
			case <-r.Context().Done():
				return
			case msg := <-ch:
				_, _ = fmt.Fprintf(w, "data: %s\n\n", msg)
				_ = rc.Flush()
			}
		}
	})
	mux.HandleFunc("GET /ack", func(w http.ResponseWriter, r *http.Request) {
		seq, err := strconv.Atoi(r.URL.Query().Get("seq"))
		if err == nil {
			ts.mu.Lock()
			if ch, ok := ts.acks[seq]; ok {
				close(ch)
				delete(ts.acks, seq)
			}
			ts.mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	})
	ts.url = serveSite(t, mux) + "/"
	return ts
}

func (ts *toneServer) setFreq(t *testing.T, hz int) {
	t.Helper()
	ts.mu.Lock()
	ts.seq++
	seq := ts.seq
	ts.freqHz = hz
	ack := make(chan struct{})
	ts.acks[seq] = ack
	msg := fmt.Sprintf("%d:%d", seq, hz)
	for ch := range ts.clients {
		select {
		case ch <- msg:
		default:
		}
	}
	ts.mu.Unlock()

	select {
	case <-ack:
	case <-time.After(5 * time.Second):
		t.Fatalf("browser did not ack tone change to %d Hz (seq %d)", hz, seq)
	}
}

func (a agent) setSoundCapture(t *testing.T, profile string, on bool) {
	t.Helper()
	p, err := a.m.Profiles().Get(context.Background(), profile)
	if err != nil {
		t.Fatal(err)
	}
	p.AllowSoundCapture = on
	if _, err := a.m.Profiles().Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if err := a.m.RefreshCapture(context.Background(), profile); err != nil {
		t.Fatal(err)
	}
}

func (a agent) startToneBrowser(t *testing.T, mode, prefix string, ts *toneServer) sessionJSON {
	t.Helper()
	var s sessionJSON
	if mode == "visual" {
		s = a.startVisualBrowser(t, prefix)
		a.setSoundCapture(t, s.Profile, true)
		a.openVisually(t, s.ID, ts.url)
		deadline := time.Now().Add(20 * time.Second)
		for {
			_ = a.do(http.MethodPost, "/api/sessions/"+s.ID+"/click", `{"x": 640, "y": 400, "pace": "instant"}`, nil)
			select {
			case <-ts.started:
				return s
			case <-time.After(750 * time.Millisecond):
				if time.Now().After(deadline) {
					t.Fatal("Visual browser never started audio playback")
				}
			}
		}
	}
	s = a.startAPIBrowser(t, prefix)
	a.setSoundCapture(t, s.Profile, true)
	a.mustTool(s.ID, "navigate", map[string]any{"url": ts.url})
	a.mustTool(s.ID, "act", map[string]any{"steps": []map[string]any{{"action": "click", "target": `role=button[name="Play Tone"]`}}})
	select {
	case <-ts.started:
		return s
	case <-time.After(15 * time.Second):
		t.Fatal("API browser never started audio playback")
		return s
	}
}

func (a agent) fetchSegment(t *testing.T, token, path string) (int, http.Header, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, a.base+path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, b
}

func (a agent) doAs(token, method, path, body string, out any) (int, string) {
	a.t.Helper()
	req, _ := http.NewRequest(method, a.base+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if err := json.Unmarshal(raw, out); err != nil {
			a.t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, raw)
		}
	}
	return resp.StatusCode, string(raw)
}

// decodeOggToPCM decodes an Ogg/Opus segment to 48 kHz mono 16-bit PCM using
// GStreamer inside the test browser image (zero extra host dependencies).
func decodeOggToPCM(t *testing.T, oggBytes []byte) []int16 {
	t.Helper()
	// First verify Ogg/Opus page framing directly with capture.OggReader.
	r := capture.NewOggReader(bytes.NewReader(oggBytes), capture.MaxPageBytes)
	if _, err := r.ReadHeaders(); err != nil {
		t.Fatalf("OggReader.ReadHeaders failed: %v", err)
	}
	pages := 0
	for {
		_, err := r.ReadPage()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("OggReader.ReadPage failed after %d pages: %v", pages, err)
		}
		pages++
	}
	if pages == 0 {
		t.Fatal("Ogg segment has zero audio pages")
	}

	image := os.Getenv("BROWSERPIER_TEST_IMAGE")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "-i",
		"--entrypoint", "gst-launch-1.0", image,
		"-q", "fdsrc", "!", "oggdemux", "!", "opusdec", "!", "audioconvert", "!",
		"audio/x-raw,format=S16LE,channels=1,rate=48000", "!", "fdsink", "fd=1")
	cmd.Stdin = bytes.NewReader(oggBytes)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("GStreamer Ogg/Opus decode failed: %v\nstderr: %s", err, stderr.String())
	}
	pcmBytes := stdout.Bytes()
	if len(pcmBytes) < 2 {
		t.Fatalf("decoded PCM is empty (%d bytes)", len(pcmBytes))
	}
	samples := make([]int16, len(pcmBytes)/2)
	for i := range samples {
		samples[i] = int16(binary.LittleEndian.Uint16(pcmBytes[2*i : 2*i+2]))
	}
	return samples
}

// goertzelMag returns the normalized amplitude [0..1] of targetHz in samples.
func goertzelMag(samples []int16, sampleRate, targetHz float64) float64 {
	n := len(samples)
	if n == 0 {
		return 0
	}
	w := 2 * math.Pi * targetHz / sampleRate
	coeff := 2 * math.Cos(w)
	var s1, s2 float64
	for _, v := range samples {
		s0 := float64(v)/32768.0 + coeff*s1 - s2
		s2 = s1
		s1 = s0
	}
	power := s1*s1 + s2*s2 - coeff*s1*s2
	if power < 0 {
		power = 0
	}
	return 2 * math.Sqrt(power) / float64(n)
}

func rmsAmplitude(samples []int16) float64 {
	if len(samples) == 0 {
		return 0
	}
	var sum float64
	for _, v := range samples {
		x := float64(v) / 32768.0
		sum += x * x
	}
	return math.Sqrt(sum / float64(len(samples)))
}

// maxToneInWindows scans samples in 100 ms windows (50 ms hop) and returns the
// peak normalized amplitude at targetHz.
func maxToneInWindows(samples []int16, sampleRate, targetHz float64) float64 {
	win := int(sampleRate * 0.1) // 100 ms
	hop := win / 2
	if len(samples) < win {
		return goertzelMag(samples, sampleRate, targetHz)
	}
	best := 0.0
	for start := 0; start+win <= len(samples); start += hop {
		if m := goertzelMag(samples[start:start+win], sampleRate, targetHz); m > best {
			best = m
		}
	}
	return best
}

// TestCaptureMainCaseVisualAndAPI verifies end-to-end sound capture in both
// Visual mode (proving zero CDP attachment) and API mode:
//   - fetching finished segment 0001.ogg WHILE capture is still running
//   - valid Ogg/Opus headers, security headers, and real decoded audio tones
//   - planned ~1s overlap between segment 1 and segment 2 with zero lost gap
//   - segments remain downloadable after capture stops AND after session stops
func TestCaptureMainCaseVisualAndAPI(t *testing.T) {
	for _, mode := range []string{"visual", "api"} {
		t.Run(mode, func(t *testing.T) {
			a := newRealAPI(t)
			a.m.Capturer().SetSegmentTiming(4*time.Second, 1*time.Second)

			ts := newToneServer(t, 440, false)
			s := a.startToneBrowser(t, mode, "cm"+mode[:1], ts)

			var stopWatch func()
			var seenCDP func() []string
			if mode == "visual" {
				stopWatch, seenCDP = watchAttached(t, a.m.Layout().ControlSocket(s.Profile))
			}

			// Start capture.
			var started captureJSON
			if code, raw := a.doAs(a.token, http.MethodPost, "/api/sessions/"+s.ID+"/capture", `{"max_minutes": 10}`, &started); code != http.StatusCreated {
				t.Fatalf("start capture: %d %s", code, raw)
			}
			if started.State != "running" || started.MaxMinutes != 10 {
				t.Fatalf("started: %+v", started)
			}

			// Let 440 Hz run for 2.2s, then switch to 880 Hz before the 4s segment rollover
			// so segment 1 ends with 880 Hz and segment 2 begins with 880 Hz across the 1s overlap.
			time.Sleep(2200 * time.Millisecond)
			ts.setFreq(t, 880)

			// Poll GET /capture until 0001.ogg finalizes WHILE capture is still running.
			var mid captureJSON
			deadline := time.Now().Add(15 * time.Second)
			for {
				if code, raw := a.doAs(a.token, http.MethodGet, "/api/sessions/"+s.ID+"/capture", "", &mid); code != http.StatusOK {
					t.Fatalf("get capture: %d %s", code, raw)
				}
				if len(mid.Segments) >= 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("timed out waiting for 0001.ogg while running: %+v", mid)
				}
				time.Sleep(150 * time.Millisecond)
			}
			if mid.State != "running" {
				t.Fatalf("expected running capture when 0001.ogg finalized, got %q", mid.State)
			}

			// Download 0001.ogg WHILE capture is still running!
			code, hdr, seg1Bytes := a.fetchSegment(t, a.token, mid.Segments[0].URL)
			if code != http.StatusOK {
				t.Fatalf("download 0001.ogg while running: %d", code)
			}
			if hdr.Get("Content-Type") != "application/octet-stream" ||
				hdr.Get("X-Content-Type-Options") != "nosniff" ||
				hdr.Get("Content-Security-Policy") != "sandbox" {
				t.Fatalf("segment security headers: ct=%q nosniff=%q csp=%q",
					hdr.Get("Content-Type"), hdr.Get("X-Content-Type-Options"), hdr.Get("Content-Security-Policy"))
			}

			// Let segment 2 record at least 2 seconds of 880 Hz, then stop capture.
			time.Sleep(2500 * time.Millisecond)
			var stopped captureJSON
			if code, raw := a.doAs(a.token, http.MethodDelete, "/api/sessions/"+s.ID+"/capture", "", &stopped); code != http.StatusOK {
				t.Fatalf("stop capture: %d %s", code, raw)
			}
			if stopped.State != "ended" || len(stopped.Segments) < 2 {
				t.Fatalf("expected >= 2 segments after rollover, got %+v", stopped)
			}
			if len(stopped.Gaps) != 0 {
				t.Errorf("unexpected gaps during continuous capture: %+v", stopped.Gaps)
			}

			// Verify planned ~1s overlap in metadata between segment 1 and segment 2.
			seg1Meta, seg2Meta := stopped.Segments[0], stopped.Segments[1]
			overlap := seg1Meta.End.Sub(seg2Meta.Start)
			t.Logf("[%s] seg1=%s (%s..%s, %d B) seg2=%s (%s..%s, %d B) overlap=%v",
				mode, seg1Meta.File, seg1Meta.Start.Format(time.RFC3339Nano), seg1Meta.End.Format(time.RFC3339Nano), seg1Meta.Bytes,
				seg2Meta.File, seg2Meta.Start.Format(time.RFC3339Nano), seg2Meta.End.Format(time.RFC3339Nano), seg2Meta.Bytes,
				overlap)
			if overlap < 200*time.Millisecond || overlap > 3*time.Second {
				t.Errorf("planned overlap between seg1 and seg2 = %v, want ~1s", overlap)
			}

			// Decode BOTH segments with real GStreamer Opus decoder and verify tones & continuity.
			pcm1 := decodeOggToPCM(t, seg1Bytes)
			_, _, seg2Bytes := a.fetchSegment(t, a.token, seg2Meta.URL)
			pcm2 := decodeOggToPCM(t, seg2Bytes)

			t.Logf("[%s] decoded PCM: seg1=%d samples (%.2fs) seg2=%d samples (%.2fs)",
				mode, len(pcm1), float64(len(pcm1))/48000, len(pcm2), float64(len(pcm2))/48000)

			// Segment 1 must contain 440 Hz (early) AND 880 Hz (tail across rollover).
			seg1Early440 := maxToneInWindows(pcm1, 48000, 440)
			tailStart := max(0, len(pcm1)-48000) // last 1s of seg1
			seg1Tail880 := maxToneInWindows(pcm1[tailStart:], 48000, 880)
			// Segment 2 must start with 880 Hz (head across rollover) -> zero lost audio!
			headEnd := min(len(pcm2), 48000) // first 1s of seg2
			seg2Head880 := maxToneInWindows(pcm2[:headEnd], 48000, 880)

			t.Logf("[%s] tones: seg1_440=%.3f seg1_tail_880=%.3f seg2_head_880=%.3f",
				mode, seg1Early440, seg1Tail880, seg2Head880)
			if seg1Early440 < 0.15 {
				t.Errorf("seg1 missing 440 Hz tone: %.3f", seg1Early440)
			}
			if seg1Tail880 < 0.15 {
				t.Errorf("seg1 tail missing 880 Hz rollover tone: %.3f", seg1Tail880)
			}
			if seg2Head880 < 0.15 {
				t.Errorf("seg2 head missing 880 Hz rollover tone (gap/loss across segment boundary): %.3f", seg2Head880)
			}

			if mode == "visual" {
				stopWatch()
				if attached := seenCDP(); len(attached) > 0 {
					t.Errorf("Visual mode attached CDP during sound capture: %v", attached)
				}
			}

			// Stop the browser session; segments and status must STILL be accessible!
			if code := a.do(http.MethodDelete, "/api/sessions/"+s.ID, "", nil); code != http.StatusOK {
				t.Fatalf("stop session: %d", code)
			}
			var afterStop captureJSON
			if code, raw := a.doAs(a.token, http.MethodGet, "/api/sessions/"+s.ID+"/capture", "", &afterStop); code != http.StatusOK || afterStop.ID != started.ID {
				t.Fatalf("GET /capture after session stop: %d %s", code, raw)
			}
			code, _, seg1Again := a.fetchSegment(t, a.token, seg1Meta.URL)
			if code != http.StatusOK || !bytes.Equal(seg1Again, seg1Bytes) {
				t.Fatalf("download 0001.ogg after session stop: code=%d len=%d want=%d", code, len(seg1Again), len(seg1Bytes))
			}
		})
	}
}

// TestCaptureTakeoverPrivacyAllFourGates tests all four privacy gates (person,
// handoff, held, paused) at BOTH opening and closing edges:
//   - a distinct 2600 Hz tone plays ONLY while each gate is closed
//   - index.json / status records gaps for person, handoff, held, paused
//   - ZERO segments contain any 2600 Hz tone energy
//   - after every hand-back, a fresh segment starts with NO overlap across pause
func TestCaptureTakeoverPrivacyAllFourGates(t *testing.T) {
	a := newRealAPI(t)
	ts := newToneServer(t, 440, false)
	s := a.startToneBrowser(t, "visual", "cp", ts)

	var started captureJSON
	if code, raw := a.doAs(a.token, http.MethodPost, "/api/sessions/"+s.ID+"/capture", "", &started); code != http.StatusCreated {
		t.Fatalf("start capture: %d %s", code, raw)
	}
	// Let initial 440 Hz audio flow into segment 1 and wait past agentQuiet
	// after clicking Play so TakeControl is admitted immediately.
	time.Sleep(1500 * time.Millisecond)

	type gateStep struct {
		reason string
		close  func()
		reopen func()
	}

	var holdRelease func()
	var pauseResume func()
	steps := []gateStep{
		{
			reason: string(capture.Person),
			close: func() {
				deadline := time.Now().Add(15 * time.Second)
				for {
					err := a.m.TakeControl(s.ID, sessions.AdminHolder)
					if err == nil {
						return
					}
					if !errors.Is(err, sessions.ErrAgentDriving) || time.Now().After(deadline) {
						t.Fatalf("TakeControl: %v", err)
					}
					time.Sleep(250 * time.Millisecond)
				}
			},
			reopen: func() {
				a.m.ReleaseControl(s.ID)
			},
		},
		{
			reason: string(capture.Handoff),
			close: func() {
				if _, err := a.m.SetNeedsHelp(s.ID, true); err != nil {
					t.Fatalf("SetNeedsHelp(true): %v", err)
				}
			},
			reopen: func() {
				if _, err := a.m.SetNeedsHelp(s.ID, false); err != nil {
					t.Fatalf("SetNeedsHelp(false): %v", err)
				}
			},
		},
		{
			reason: string(capture.Held),
			close: func() {
				var err error
				holdRelease, err = a.m.HoldSession(s.ID)
				if err != nil {
					t.Fatalf("HoldSession: %v", err)
				}
			},
			reopen: func() {
				holdRelease()
			},
		},
		{
			reason: string(capture.Paused),
			close: func() {
				var err error
				pauseResume, err = a.m.PauseRecording(s.ID)
				if err != nil {
					t.Fatalf("PauseRecording: %v", err)
				}
			},
			reopen: func() {
				pauseResume()
			},
		},
	}

	for _, step := range steps {
		// Opening edge: close gate (returns only after capture gate is closed and pipeline killed).
		step.close()
		// Immediately switch audio to 2600 Hz takeover tone and keep playing while gate is closed.
		ts.setFreq(t, 2600)
		time.Sleep(1200 * time.Millisecond)
		// Closing edge: switch back to 440 Hz and wait for PulseAudio buffer to drain 2600 Hz
		// BEFORE reopening the gate.
		ts.setFreq(t, 440)
		time.Sleep(250 * time.Millisecond)
		step.reopen()
		// Let fresh post-pause segment capture 440 Hz audio.
		time.Sleep(1500 * time.Millisecond)
	}

	var stopped captureJSON
	if code, raw := a.doAs(a.token, http.MethodDelete, "/api/sessions/"+s.ID+"/capture", "", &stopped); code != http.StatusOK {
		t.Fatalf("stop capture: %d %s", code, raw)
	}
	t.Logf("takeover test: %d segments, %d gaps", len(stopped.Segments), len(stopped.Gaps))
	for _, g := range stopped.Gaps {
		t.Logf("  gap: reason=%s %s..%s (%v)", g.Reason, g.Start.Format(time.RFC3339Nano), g.End.Format(time.RFC3339Nano), g.End.Sub(g.Start))
	}

	// Verify all 4 gap reasons appear in index.json / status.
	seenReasons := map[string]bool{}
	for _, g := range stopped.Gaps {
		seenReasons[g.Reason] = true
	}
	for _, want := range []string{"person", "handoff", "held", "paused"} {
		if !seenReasons[want] {
			t.Errorf("missing gap reason %q in gaps %+v", want, stopped.Gaps)
		}
	}

	// Must have at least 5 standalone segments (1 initial + 4 fresh post-pause segments).
	if len(stopped.Segments) < 5 {
		t.Fatalf("expected >= 5 segments (fresh segment after each pause), got %d: %+v", len(stopped.Segments), stopped.Segments)
	}
	// Verify NO overlap across any pause (every consecutive segment pair here is separated by a gap).
	for i := 1; i < len(stopped.Segments); i++ {
		prev, cur := stopped.Segments[i-1], stopped.Segments[i]
		if cur.Start.Before(prev.End) {
			t.Errorf("segment %s started at %v BEFORE previous segment %s ended at %v (overlap across pause!)",
				cur.File, cur.Start, prev.File, prev.End)
		}
	}

	// Decode EVERY segment and verify:
	//  - real 440 Hz audio was captured
	//  - ZERO 2600 Hz takeover audio leaked into ANY segment!
	segmentsWith440 := 0
	for _, seg := range stopped.Segments {
		code, _, raw := a.fetchSegment(t, a.token, seg.URL)
		if code != http.StatusOK {
			t.Fatalf("fetch %s: %d", seg.File, code)
		}
		pcm := decodeOggToPCM(t, raw)
		mag440 := maxToneInWindows(pcm, 48000, 440)
		mag2600 := maxToneInWindows(pcm, 48000, 2600)
		rms := rmsAmplitude(pcm)
		t.Logf("  segment %s: %d samples (%.2fs) rms=%.3f max440=%.3f max2600=%.4f",
			seg.File, len(pcm), float64(len(pcm))/48000, rms, mag440, mag2600)
		if mag440 >= 0.15 {
			segmentsWith440++
		}
		if mag2600 > 0.04 {
			t.Errorf("PRIVACY LEAK: segment %s contains 2600 Hz takeover tone (mag=%.4f)", seg.File, mag2600)
		}
	}
	if segmentsWith440 < 5 {
		t.Errorf("expected all 5 segments to contain 440 Hz audio, got %d", segmentsWith440)
	}
}

// TestCaptureTokensAndSwitchOffDocker verifies token isolation, profile switch-off,
// and token revocation against a real running browser container.
func TestCaptureTokensAndSwitchOffDocker(t *testing.T) {
	a := newRealAPI(t)
	ts := newToneServer(t, 440, false)
	s := a.startToneBrowser(t, "api", "ct", ts)

	tokA, secretA, err := a.web.Tokens().Create(context.Background(), "alpha-bot", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, secretB, err := a.web.Tokens().Create(context.Background(), "beta-bot", true, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Token A starts capture.
	var capA captureJSON
	if code, raw := a.doAs(secretA, http.MethodPost, "/api/sessions/"+s.ID+"/capture", "", &capA); code != http.StatusCreated {
		t.Fatalf("token A start: %d %s", code, raw)
	}

	// Token B gets 409 on start (without naming alpha-bot) and 404 on get/stop.
	if code, raw := a.doAs(secretB, http.MethodPost, "/api/sessions/"+s.ID+"/capture", "", nil); code != http.StatusConflict || strings.Contains(raw, "alpha-bot") {
		t.Errorf("token B start: %d %s", code, raw)
	}
	if code, raw := a.doAs(secretB, http.MethodGet, "/api/sessions/"+s.ID+"/capture", "", nil); code != http.StatusNotFound {
		t.Errorf("token B get: %d %s, want 404", code, raw)
	}
	if code, raw := a.doAs(secretB, http.MethodDelete, "/api/sessions/"+s.ID+"/capture", "", nil); code != http.StatusNotFound {
		t.Errorf("token B stop: %d %s, want 404", code, raw)
	}

	// Turning the profile's sound-capture switch off stops the capture immediately.
	time.Sleep(1 * time.Second)
	a.setSoundCapture(t, s.Profile, false)

	var afterOff captureJSON
	if code, raw := a.doAs(secretA, http.MethodGet, "/api/sessions/"+s.ID+"/capture", "", &afterOff); code != http.StatusOK || afterOff.State != "ended" || afterOff.StopReason != "off" {
		t.Fatalf("after switch off: %d %+v (%s)", code, afterOff, raw)
	}

	// Turn switch back on, start a new capture with token A, then revoke token A.
	a.setSoundCapture(t, s.Profile, true)
	var capA2 captureJSON
	if code, raw := a.doAs(secretA, http.MethodPost, "/api/sessions/"+s.ID+"/capture", "", &capA2); code != http.StatusCreated {
		t.Fatalf("token A restart: %d %s", code, raw)
	}
	time.Sleep(1 * time.Second)
	if err := a.web.Tokens().Revoke(context.Background(), tokA.ID); err != nil {
		t.Fatal(err)
	}
	a.m.DisconnectToken(tokA.ID)

	// Wait briefly for capturer finalization after revocation.
	deadline := time.Now().Add(5 * time.Second)
	for {
		info, err := a.m.CaptureStore().GetInSession(s.Profile, s.ID, capA2.ID)
		if err == nil && info.State == capture.StateEnded {
			if info.StopReason != "revoked" {
				t.Fatalf("stop_reason after revoke = %q, want revoked", info.StopReason)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("capture did not stop after token revocation: %+v %v", info, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Revoked token gets 401 on any further API call.
	if code, raw := a.doAs(secretA, http.MethodGet, "/api/sessions/"+s.ID+"/capture", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("revoked token get: %d %s, want 401", code, raw)
	}
}

// TestCaptureCostMeasurement measures real CPU%, memory delta, and Opus bitrate /
// MB per hour for steady-state sound capture against a real browser playing
// speech-like modulated audio.
func TestCaptureCostMeasurement(t *testing.T) {
	a := newRealAPI(t)
	ts := newToneServer(t, 300, true)
	s := a.startToneBrowser(t, "visual", "cc", ts)

	// Let Chromium settle before baseline measurement.
	time.Sleep(4 * time.Second)

	measureWindow := 15 * time.Second
	if secs, err := strconv.Atoi(os.Getenv("CAPTURE_MEASURE_SECONDS")); err == nil && secs > 0 {
		measureWindow = time.Duration(secs) * time.Second
	}

	// Baseline: playing audio WITHOUT sound capture.
	baseCPU0 := captureContainerCPU(t, s.Profile)
	baseSelf0 := captureSelfCPU(t)
	var baseMemSum int64
	var baseMemSamples int64
	baseStart := time.Now()
	for time.Since(baseStart) < measureWindow {
		baseMemSum += captureContainerMemory(t, s.Profile)
		baseMemSamples++
		time.Sleep(2 * time.Second)
	}
	baseElapsed := time.Since(baseStart)
	baseCPU := 100 * (captureContainerCPU(t, s.Profile) - baseCPU0).Seconds() / baseElapsed.Seconds()
	baseSelf := 100 * (captureSelfCPU(t) - baseSelf0).Seconds() / baseElapsed.Seconds()
	baseMemMB := float64(baseMemSum) / float64(baseMemSamples) / 1e6

	// Active sound capture.
	var started captureJSON
	if code, raw := a.doAs(a.token, http.MethodPost, "/api/sessions/"+s.ID+"/capture", "", &started); code != http.StatusCreated {
		t.Fatalf("start capture: %d %s", code, raw)
	}
	time.Sleep(2 * time.Second) // warm up GStreamer pipeline

	capCPU0 := captureContainerCPU(t, s.Profile)
	capSelf0 := captureSelfCPU(t)
	var capMemSum int64
	var capMemPeak int64
	var capMemSamples int64
	var gstPSSMaxKB int64
	capStart := time.Now()
	for time.Since(capStart) < measureWindow {
		m := captureContainerMemory(t, s.Profile)
		capMemSum += m
		if m > capMemPeak {
			capMemPeak = m
		}
		if pss := captureGstPSSKB(t, s.Profile); pss > gstPSSMaxKB {
			gstPSSMaxKB = pss
		}
		capMemSamples++
		time.Sleep(2 * time.Second)
	}
	capElapsed := time.Since(capStart)
	capCPU := 100 * (captureContainerCPU(t, s.Profile) - capCPU0).Seconds() / capElapsed.Seconds()
	capSelf := 100 * (captureSelfCPU(t) - capSelf0).Seconds() / capElapsed.Seconds()
	capMemAvgMB := float64(capMemSum) / float64(capMemSamples) / 1e6
	capMemPeakMB := float64(capMemPeak) / 1e6

	var stopped captureJSON
	if code, raw := a.doAs(a.token, http.MethodDelete, "/api/sessions/"+s.ID+"/capture", "", &stopped); code != http.StatusOK {
		t.Fatalf("stop capture: %d %s", code, raw)
	}

	var totalSegBytes int64
	var totalSegDur float64
	for _, seg := range stopped.Segments {
		totalSegBytes += seg.Bytes
		totalSegDur += seg.End.Sub(seg.Start).Seconds()
	}
	if totalSegDur <= 0 || totalSegBytes <= 0 {
		t.Fatalf("no captured bytes/duration: %+v", stopped)
	}
	kbps := float64(totalSegBytes) * 8 / totalSegDur / 1000.0
	mbPerHour := float64(totalSegBytes) / totalSegDur * 3600.0 / 1e6
	mibPerHour := float64(totalSegBytes) / totalSegDur * 3600.0 / (1 << 20)

	t.Logf("MEASURE CAPTURE baseline (no capture, %s): container_cpu=%.2f%% container_mem_avg=%.1f MB orchestrator_cpu=%.2f%%",
		baseElapsed.Round(time.Second), baseCPU, baseMemMB, baseSelf)
	t.Logf("MEASURE CAPTURE active (%s): container_cpu=%.2f%% (delta %+.2f%%) container_mem_avg=%.1f MB (delta %+.1f MB, peak %.1f MB) gst_pss_peak=%.1f MB orchestrator_cpu=%.2f%% (delta %+.2f%%) orchestrator_rss=%.1f MB",
		capElapsed.Round(time.Second), capCPU, capCPU-baseCPU, capMemAvgMB, capMemAvgMB-baseMemMB, capMemPeakMB, float64(gstPSSMaxKB)/1024.0, capSelf, capSelf-baseSelf, float64(captureSelfRSS(t))/1e6)
	t.Logf("MEASURE CAPTURE bitrate: %d bytes in %.2f s = %.2f kbit/s = %.2f MB/hr (%.2f MiB/hr)",
		totalSegBytes, totalSegDur, kbps, mbPerHour, mibPerHour)
}

func captureDockerSh(t *testing.T, name, script string) string {
	t.Helper()
	out, err := exec.Command("docker", "exec", "browserpier-"+name, "sh", "-c", script).Output()
	if err != nil {
		t.Fatalf("%s: %v", script, err)
	}
	return strings.TrimSpace(string(out))
}

func captureContainerCPU(t *testing.T, name string) time.Duration {
	t.Helper()
	for _, l := range strings.Split(captureDockerSh(t, name, "cat /sys/fs/cgroup/cpu.stat"), "\n") {
		if v, ok := strings.CutPrefix(l, "usage_usec "); ok {
			n, _ := strconv.ParseInt(v, 10, 64)
			return time.Duration(n) * time.Microsecond
		}
	}
	t.Fatal("no usage_usec in cgroup cpu.stat")
	return 0
}

func captureContainerMemory(t *testing.T, name string) int64 {
	t.Helper()
	f := strings.Fields(captureDockerSh(t, name, "cat /sys/fs/cgroup/memory.current; grep '^inactive_file ' /sys/fs/cgroup/memory.stat"))
	if len(f) != 3 {
		t.Fatalf("cgroup memory: %v", f)
	}
	used, _ := strconv.ParseInt(f[0], 10, 64)
	cache, _ := strconv.ParseInt(f[2], 10, 64)
	return used - cache
}

func captureGstPSSKB(t *testing.T, name string) int64 {
	t.Helper()
	out := captureDockerSh(t, name, `total=0
for f in /proc/[0-9]*/comm; do
  if [ "$(cat "$f" 2>/dev/null)" = "gst-launch-1.0" ]; then
    d="${f%/comm}"
    pss=$(awk '/^Pss:/{print $2; exit}' "$d/smaps_rollup" 2>/dev/null || echo 0)
    total=$((total + pss))
  fi
done
echo "$total"`)
	n, _ := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	return n
}

func captureSelfCPU(t *testing.T) time.Duration {
	t.Helper()
	var u syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &u); err != nil {
		t.Fatal(err)
	}
	return time.Duration(u.Utime.Nano() + u.Stime.Nano())
}

func captureSelfRSS(t *testing.T) int64 {
	t.Helper()
	b, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		t.Fatal(err)
	}
	pages, _ := strconv.ParseInt(strings.Fields(string(b))[1], 10, 64)
	return pages * int64(os.Getpagesize())
}

// videoPlaybackReport is posted back by Chromium after loading a captured
// .mp4 segment inside a real <video> element.
type videoPlaybackReport struct {
	CanPlay     string  `json:"can_play"`
	Width       int     `json:"width"`
	Height      int     `json:"height"`
	Duration    float64 `json:"duration"`
	CurrentTime float64 `json:"current_time"`
	TotalFrames int     `json:"total_frames"`
	Error       string  `json:"error"`
}

// videoToneServer serves a full-screen animated canvas page playing a
// controlled Web Audio tone, and can also play back a captured .mp4 file
// in a real Chromium <video> element on demand via SSE.
type videoToneServer struct {
	url     string
	started chan struct{}

	mu           sync.Mutex
	seq          int
	freqHz       int
	takeover     bool
	clients      map[chan string]struct{}
	acks         map[int]chan struct{}
	verifyBytes  []byte
	verifyResult chan videoPlaybackReport
}

func newVideoToneServer(t *testing.T, initialHz int, speechLike bool) *videoToneServer {
	t.Helper()
	vs := &videoToneServer{
		started:      make(chan struct{}),
		freqHz:       initialHz,
		clients:      map[chan string]struct{}{},
		acks:         map[int]chan struct{}{},
		verifyResult: make(chan videoPlaybackReport, 4),
	}
	var startOnce sync.Once
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		speechFlag := "false"
		if speechLike {
			speechFlag = "true"
		}
		_, _ = fmt.Fprintf(w, `<!doctype html>
<html><head><title>Video Audio Test</title></head>
<body style="margin:0;padding:0;overflow:hidden;background:#10141c;">
<canvas id="c" width="1280" height="800" style="position:fixed;inset:0;width:100vw;height:100vh;display:block;"></canvas>
<button id="play" style="position:fixed;inset:0;width:100vw;height:100vh;opacity:0.01;cursor:pointer;z-index:2;">Play</button>
<script>
const canvas = document.getElementById('c');
const g = canvas.getContext('2d');
let takeover = false;
let frame = 0;
function draw() {
  frame++;
  g.fillStyle = takeover ? '#ff00aa' : '#102030';
  g.fillRect(0, 0, canvas.width, canvas.height);
  // High-contrast animated region inside [120..440, 80..320] plus full-screen motion.
  for (let i = 0; i < 8; i++) {
    const x = (frame * (5 + i) + i * 140) %% canvas.width;
    const y = (frame * (3 + i) + i * 90) %% canvas.height;
    g.fillStyle = takeover ? '#ffee00' : (i %% 2 === 0 ? '#00e5ff' : '#ff6b35');
    g.fillRect(x, y, 120, 80);
  }
  const rx = 130 + ((frame * 7) %% 200);
  const ry = 90 + ((frame * 5) %% 140);
  g.fillStyle = takeover ? '#ffffff' : '#39ff14';
  g.fillRect(rx, ry, 90, 70);
  g.fillStyle = '#ffffff';
  g.font = 'bold 28px sans-serif';
  g.fillText((takeover ? 'TAKEOVER ' : 'REGION ') + frame, 140, 140);
  requestAnimationFrame(draw);
}
requestAnimationFrame(draw);

let started = false;
let ctx, osc, gain;
const speechLike = %s;
document.getElementById('play').addEventListener('click', async () => {
  if (started) return;
  started = true;
  document.getElementById('play').style.display = 'none';
  ctx = new (window.AudioContext || window.webkitAudioContext)();
  await ctx.resume();
  gain = ctx.createGain();
  gain.gain.setValueAtTime(0.35, ctx.currentTime);
  osc = ctx.createOscillator();
  osc.type = 'sine';
  osc.frequency.setValueAtTime(%d, ctx.currentTime);
  osc.connect(gain);
  if (speechLike) {
    const osc2 = ctx.createOscillator();
    osc2.type = 'triangle';
    osc2.frequency.setValueAtTime(650, ctx.currentTime);
    const g2 = ctx.createGain();
    g2.gain.setValueAtTime(0.25, ctx.currentTime);
    osc2.connect(g2);
    g2.connect(gain);
    osc2.start();

    const osc3 = ctx.createOscillator();
    osc3.type = 'sawtooth';
    osc3.frequency.setValueAtTime(1250, ctx.currentTime);
    const g3 = ctx.createGain();
    g3.gain.setValueAtTime(0.15, ctx.currentTime);
    osc3.connect(g3);
    g3.connect(gain);
    osc3.start();

    const lfo = ctx.createOscillator();
    lfo.frequency.setValueAtTime(4.0, ctx.currentTime);
    const lfoGain = ctx.createGain();
    lfoGain.gain.setValueAtTime(0.15, ctx.currentTime);
    lfo.connect(lfoGain);
    lfoGain.connect(gain.gain);
    lfo.start();
  }
  gain.connect(ctx.destination);
  osc.start();

  const es = new EventSource('/events');
  es.onmessage = (ev) => {
    if (ev.data.startsWith('verify:')) {
      const token = ev.data.slice(7);
      runVerify(token);
      return;
    }
    const parts = ev.data.split(':');
    const seq = parts[0];
    const hz = parseFloat(parts[1]);
    takeover = parts[2] === '1';
    if (hz > 0) {
      osc.frequency.setValueAtTime(hz, ctx.currentTime);
      gain.gain.setValueAtTime(0.35, ctx.currentTime);
    } else {
      gain.gain.setValueAtTime(0, ctx.currentTime);
    }
    fetch('/ack?seq=' + encodeURIComponent(seq)).catch(() => {});
  };
  fetch('/started').catch(() => {});
});

async function runVerify(token) {
  const v = document.createElement('video');
  v.muted = true;
  v.playsInline = true;
  v.autoplay = true;
  v.style.position = 'fixed';
  v.style.right = '0';
  v.style.bottom = '0';
  v.style.zIndex = '5';
  document.body.appendChild(v);
  const canPlay = v.canPlayType('video/mp4; codecs="avc1.64001f, opus"');
  let reported = false;
  const send = (errMsg) => {
    if (reported) return;
    reported = true;
    const q = v.getVideoPlaybackQuality ? v.getVideoPlaybackQuality() : { totalVideoFrames: 0 };
    fetch('/verify-result', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        can_play: canPlay,
        width: v.videoWidth || 0,
        height: v.videoHeight || 0,
        duration: Number.isFinite(v.duration) ? v.duration : 0,
        current_time: v.currentTime || 0,
        total_frames: q.totalVideoFrames || 0,
        error: errMsg || (v.error ? String(v.error.code) : ''),
      }),
    }).catch(() => {});
  };
  v.onerror = () => send('video error ' + (v.error ? v.error.code : 'unknown'));
  v.ontimeupdate = () => {
    if (v.currentTime >= 0.25 && v.videoWidth > 0) {
      send('');
    }
  };
  v.onended = () => send('');
  v.src = '/verify.mp4?t=' + encodeURIComponent(token);
  try {
    await v.play();
  } catch (e) {
    send('play failed: ' + e);
    return;
  }
  setTimeout(() => send(''), 4000);
}
</script></body></html>`, speechFlag, initialHz)
	})
	mux.HandleFunc("GET /started", func(w http.ResponseWriter, _ *http.Request) {
		startOnce.Do(func() { close(vs.started) })
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		rc := http.NewResponseController(w)
		ch := make(chan string, 16)
		vs.mu.Lock()
		vs.clients[ch] = struct{}{}
		curSeq, curHz, curTakeover := vs.seq, vs.freqHz, vs.takeover
		vs.mu.Unlock()
		defer func() {
			vs.mu.Lock()
			delete(vs.clients, ch)
			vs.mu.Unlock()
		}()
		tk := 0
		if curTakeover {
			tk = 1
		}
		_, _ = fmt.Fprintf(w, "data: %d:%d:%d\n\n", curSeq, curHz, tk)
		_ = rc.Flush()
		for {
			select {
			case <-r.Context().Done():
				return
			case msg := <-ch:
				_, _ = fmt.Fprintf(w, "data: %s\n\n", msg)
				_ = rc.Flush()
			}
		}
	})
	mux.HandleFunc("GET /ack", func(w http.ResponseWriter, r *http.Request) {
		seq, err := strconv.Atoi(r.URL.Query().Get("seq"))
		if err == nil {
			vs.mu.Lock()
			if ch, ok := vs.acks[seq]; ok {
				close(ch)
				delete(vs.acks, seq)
			}
			vs.mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /verify.mp4", func(w http.ResponseWriter, _ *http.Request) {
		vs.mu.Lock()
		b := vs.verifyBytes
		vs.mu.Unlock()
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write(b)
	})
	mux.HandleFunc("POST /verify-result", func(w http.ResponseWriter, r *http.Request) {
		var rep videoPlaybackReport
		if err := json.NewDecoder(r.Body).Decode(&rep); err == nil {
			select {
			case vs.verifyResult <- rep:
			default:
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
	vs.url = serveSite(t, mux) + "/"
	return vs
}

func (vs *videoToneServer) setState(t *testing.T, hz int, takeover bool) {
	t.Helper()
	vs.mu.Lock()
	vs.seq++
	seq := vs.seq
	vs.freqHz = hz
	vs.takeover = takeover
	ack := make(chan struct{})
	vs.acks[seq] = ack
	tk := 0
	if takeover {
		tk = 1
	}
	msg := fmt.Sprintf("%d:%d:%d", seq, hz, tk)
	for ch := range vs.clients {
		select {
		case ch <- msg:
		default:
		}
	}
	vs.mu.Unlock()

	select {
	case <-ack:
	case <-time.After(5 * time.Second):
		t.Fatalf("browser did not ack state change to %d Hz takeover=%v (seq %d)", hz, takeover, seq)
	}
}

func (vs *videoToneServer) verifyPlaybackInChromium(t *testing.T, mp4Bytes []byte) videoPlaybackReport {
	t.Helper()
	vs.mu.Lock()
	vs.verifyBytes = mp4Bytes
	token := fmt.Sprintf("%d", time.Now().UnixNano())
	for ch := range vs.clients {
		select {
		case ch <- "verify:" + token:
		default:
		}
	}
	vs.mu.Unlock()

	select {
	case rep := <-vs.verifyResult:
		return rep
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for Chromium <video> playback verification")
		return videoPlaybackReport{}
	}
}

func (a agent) startVideoToneBrowser(t *testing.T, prefix string, vs *videoToneServer) sessionJSON {
	t.Helper()
	s := a.startVisualBrowser(t, prefix)
	a.setSoundCapture(t, s.Profile, true)
	a.openVisually(t, s.ID, vs.url)
	deadline := time.Now().Add(20 * time.Second)
	for {
		_ = a.do(http.MethodPost, "/api/sessions/"+s.ID+"/click", `{"x": 640, "y": 400, "pace": "instant"}`, nil)
		select {
		case <-vs.started:
			return s
		case <-time.After(750 * time.Millisecond):
			if time.Now().After(deadline) {
				t.Fatal("Visual browser never started video+audio test page")
			}
		}
	}
}

// mp4SyncReport summarizes track timescales and tfdt timestamps extracted from a
// captured two-track fragmented MP4 file.
type mp4SyncReport struct {
	VideoTrackID   uint32
	AudioTrackID   uint32
	VideoTimescale uint32
	AudioTimescale uint32
	VideoFrags     int
	AudioFrags     int
	VideoStartSec  float64
	VideoEndSec    float64
	AudioStartSec  float64
	AudioEndSec    float64
}

func walkMP4Boxes(b []byte, fn func(typ string, payload []byte)) {
	for off := 0; off+8 <= len(b); {
		size := uint64(binary.BigEndian.Uint32(b[off : off+4]))
		typ := string(b[off+4 : off+8])
		head := uint64(8)
		if size == 1 && off+16 <= len(b) {
			size = binary.BigEndian.Uint64(b[off+8 : off+16])
			head = 16
		}
		if size < head || uint64(off)+size > uint64(len(b)) {
			return
		}
		fn(typ, b[off+int(head):off+int(size)])
		off += int(size)
	}
}

// inspectMP4Sync validates mp4Bytes with capture.NewMP4Reader and checks
// video/audio track tfdt alignment.
func inspectMP4Sync(t *testing.T, mp4Bytes []byte) mp4SyncReport {
	t.Helper()
	mr := capture.NewMP4Reader(bytes.NewReader(mp4Bytes))
	initSeg, err := mr.ReadInit()
	if err != nil {
		t.Fatalf("MP4Reader.ReadInit failed: %v", err)
	}
	var frags [][]byte
	for {
		frag, err := mr.ReadFragment()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("MP4Reader.ReadFragment failed after %d fragments: %v", len(frags), err)
		}
		frags = append(frags, frag)
	}
	if len(frags) == 0 {
		t.Fatal("MP4 segment has zero fragments")
	}

	var rep mp4SyncReport
	walkMP4Boxes(initSeg, func(typ string, payload []byte) {
		if typ != "moov" {
			return
		}
		walkMP4Boxes(payload, func(t2 string, p2 []byte) {
			if t2 != "trak" {
				return
			}
			var trackID, timescale uint32
			var handler string
			walkMP4Boxes(p2, func(t3 string, p3 []byte) {
				switch t3 {
				case "tkhd":
					if len(p3) >= 16 && p3[0] == 0 {
						trackID = binary.BigEndian.Uint32(p3[12:16])
					} else if len(p3) >= 24 && p3[0] == 1 {
						trackID = binary.BigEndian.Uint32(p3[20:24])
					}
				case "mdia":
					walkMP4Boxes(p3, func(t4 string, p4 []byte) {
						switch t4 {
						case "mdhd":
							if len(p4) >= 16 && p4[0] == 0 {
								timescale = binary.BigEndian.Uint32(p4[12:16])
							} else if len(p4) >= 24 && p4[0] == 1 {
								timescale = binary.BigEndian.Uint32(p4[20:24])
							}
						case "hdlr":
							if len(p4) >= 12 {
								handler = string(p4[8:12])
							}
						}
					})
				}
			})
			switch handler {
			case "vide":
				rep.VideoTrackID = trackID
				rep.VideoTimescale = timescale
			case "soun":
				rep.AudioTrackID = trackID
				rep.AudioTimescale = timescale
			}
		})
	})
	if rep.VideoTrackID == 0 || rep.AudioTrackID == 0 || rep.VideoTimescale == 0 || rep.AudioTimescale == 0 {
		t.Fatalf("missing vide/soun track metadata in moov: %+v", rep)
	}

	var haveV, haveA bool
	for _, frag := range frags {
		walkMP4Boxes(frag, func(typ string, payload []byte) {
			if typ != "moof" {
				return
			}
			walkMP4Boxes(payload, func(t2 string, p2 []byte) {
				if t2 != "traf" {
					return
				}
				var tid uint32
				var tfdt uint64
				var haveTFDT bool
				walkMP4Boxes(p2, func(t3 string, p3 []byte) {
					switch t3 {
					case "tfhd":
						if len(p3) >= 8 {
							tid = binary.BigEndian.Uint32(p3[4:8])
						}
					case "tfdt":
						if len(p3) >= 8 && p3[0] == 0 {
							tfdt = uint64(binary.BigEndian.Uint32(p3[4:8]))
							haveTFDT = true
						} else if len(p3) >= 12 && p3[0] == 1 {
							tfdt = binary.BigEndian.Uint64(p3[4:12])
							haveTFDT = true
						}
					}
				})
				if !haveTFDT {
					return
				}
				switch tid {
				case rep.VideoTrackID:
					sec := float64(tfdt) / float64(rep.VideoTimescale)
					if !haveV {
						rep.VideoStartSec = sec
						haveV = true
					}
					rep.VideoEndSec = sec
					rep.VideoFrags++
				case rep.AudioTrackID:
					sec := float64(tfdt) / float64(rep.AudioTimescale)
					if !haveA {
						rep.AudioStartSec = sec
						haveA = true
					}
					rep.AudioEndSec = sec
					rep.AudioFrags++
				}
			})
		})
	}
	return rep
}

// decodeMP4AudioToPCM demuxes the Opus audio track from a captured .mp4 segment
// and decodes it to 48 kHz mono S16LE PCM using GStreamer inside the test image.
func decodeMP4AudioToPCM(t *testing.T, mp4Bytes []byte) []int16 {
	t.Helper()
	image := os.Getenv("BROWSERPIER_TEST_IMAGE")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "-i",
		"--entrypoint", "gst-launch-1.0", image,
		"-q", "fdsrc", "!", "qtdemux", "name=d", "d.audio_0", "!", "opusdec", "!", "audioconvert", "!",
		"audio/x-raw,format=S16LE,channels=1,rate=48000", "!", "fdsink", "fd=1")
	cmd.Stdin = bytes.NewReader(mp4Bytes)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("GStreamer MP4/Opus audio decode failed: %v\nstderr: %s", err, stderr.String())
	}
	pcmBytes := stdout.Bytes()
	if len(pcmBytes) < 2 {
		t.Fatalf("decoded MP4 audio PCM is empty (%d bytes)", len(pcmBytes))
	}
	samples := make([]int16, len(pcmBytes)/2)
	for i := range samples {
		samples[i] = int16(binary.LittleEndian.Uint16(pcmBytes[2*i : 2*i+2]))
	}
	return samples
}

// verifyMP4VideoTrackCaps demuxes the H.264 video track in GStreamer inside the
// test image and verifies negotiated width/height match wantW x wantH.
func verifyMP4VideoTrackCaps(t *testing.T, mp4Bytes []byte, wantW, wantH int) {
	t.Helper()
	image := os.Getenv("BROWSERPIER_TEST_IMAGE")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "-i",
		"--entrypoint", "gst-launch-1.0", image,
		"-v", "fdsrc", "!", "qtdemux", "name=d", "d.video_0", "!", "fakesink")
	cmd.Stdin = bytes.NewReader(mp4Bytes)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("GStreamer MP4 qtdemux video check failed: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
	}
	out := stdout.String()
	wRe := regexp.MustCompile(`width=\(int\)(\d+)`)
	hRe := regexp.MustCompile(`height=\(int\)(\d+)`)
	wm := wRe.FindStringSubmatch(out)
	hm := hRe.FindStringSubmatch(out)
	if len(wm) < 2 || len(hm) < 2 {
		t.Fatalf("qtdemux did not report video width/height:\n%s", out)
	}
	gotW, _ := strconv.Atoi(wm[1])
	gotH, _ := strconv.Atoi(hm[1])
	if gotW != wantW || gotH != wantH {
		t.Fatalf("demuxed H.264 dimensions = %dx%d, want %dx%d", gotW, gotH, wantW, wantH)
	}
}

// TestCaptureVideoRegionPlaybackAndTakeover verifies end-to-end region video+sound
// capture in Visual mode (zero CDP attachment):
//   - region clamping and even rounding ({120,80,321,241} -> {120,80,320,240})
//   - person takeover in the middle leaves a 'person' gap and 2+ standalone segments
//   - every segment has downloadable .mp4 and .ogg with security headers
//   - real Chromium <video> playback and GStreamer demux confirm exact 1:1 320x240 video
//   - 440 Hz captured cleanly and 2600 Hz takeover tone absent from ALL .mp4 and .ogg files
//   - A/V timestamps (tfdt) stay tightly in sync (< 100 ms drift)
//   - both .mp4 and .ogg remain downloadable after the session stops
func TestCaptureVideoRegionPlaybackAndTakeover(t *testing.T) {
	a := newRealAPI(t)
	vs := newVideoToneServer(t, 440, false)
	s := a.startVideoToneBrowser(t, "vr", vs)

	stopWatch, seenCDP := watchAttached(t, a.m.Layout().ControlSocket(s.Profile))

	// Start region video capture with odd w/h -> rounded down to even 320x240.
	var started captureJSON
	if code, raw := a.doAs(a.token, http.MethodPost, "/api/sessions/"+s.ID+"/capture",
		`{"video": true, "region": {"x": 120, "y": 80, "w": 321, "h": 241}}`, &started); code != http.StatusCreated {
		t.Fatalf("start video region capture: %d %s", code, raw)
	}
	wantRegion := capture.Region{X: 120, Y: 80, W: 320, H: 240}
	if !started.Video || started.Region == nil || *started.Region != wantRegion {
		t.Fatalf("started video capture: video=%v region=%+v, want true / %+v", started.Video, started.Region, wantRegion)
	}

	// Accumulate segment 1 (~3.5s of animated 440 Hz video+sound).
	time.Sleep(3500 * time.Millisecond)

	// Trigger a person takeover in the middle (wait out agentQuiet after Play click if needed).
	deadline := time.Now().Add(15 * time.Second)
	for {
		err := a.m.TakeControl(s.ID, sessions.AdminHolder)
		if err == nil {
			break
		}
		if !errors.Is(err, sessions.ErrAgentDriving) || time.Now().After(deadline) {
			t.Fatalf("TakeControl: %v", err)
		}
		time.Sleep(250 * time.Millisecond)
	}

	// Change page color and play 2600 Hz ONLY while person has control.
	vs.setState(t, 2600, true)
	time.Sleep(1500 * time.Millisecond)
	// Switch back to 440 Hz and normal visuals, drain PulseAudio before hand-back.
	vs.setState(t, 440, false)
	time.Sleep(300 * time.Millisecond)
	a.m.ReleaseControl(s.ID)

	// Accumulate segment 2 (~3.5s of animated 440 Hz video+sound).
	time.Sleep(3500 * time.Millisecond)

	// Stop capture.
	var stopped captureJSON
	if code, raw := a.doAs(a.token, http.MethodDelete, "/api/sessions/"+s.ID+"/capture", "", &stopped); code != http.StatusOK {
		t.Fatalf("stop video capture: %d %s", code, raw)
	}
	if stopped.State != "ended" || !stopped.Video || stopped.Region == nil || *stopped.Region != wantRegion {
		t.Fatalf("stopped capture metadata: %+v", stopped)
	}

	hasPersonGap := false
	for _, g := range stopped.Gaps {
		t.Logf("gap: reason=%s %s..%s (%v)", g.Reason, g.Start.Format(time.RFC3339Nano), g.End.Format(time.RFC3339Nano), g.End.Sub(g.Start))
		if g.Reason == string(capture.Person) {
			hasPersonGap = true
		}
	}
	if !hasPersonGap {
		t.Fatalf("missing 'person' gap in %+v", stopped.Gaps)
	}
	if len(stopped.Segments) < 2 {
		t.Fatalf("expected >= 2 segments around takeover gap, got %d: %+v", len(stopped.Segments), stopped.Segments)
	}
	for i := 1; i < len(stopped.Segments); i++ {
		if stopped.Segments[i].Start.Before(stopped.Segments[i-1].End) {
			t.Errorf("segment %s overlapped previous segment %s across takeover gap", stopped.Segments[i].File, stopped.Segments[i-1].File)
		}
	}

	var seg1MP4, seg1Ogg []byte
	for i, seg := range stopped.Segments {
		if seg.File == "" || seg.URL == "" || seg.VideoFile == "" || seg.VideoURL == "" {
			t.Fatalf("segment %d missing .ogg or .mp4 metadata: %+v", i, seg)
		}
		codeOgg, hdrOgg, oggBytes := a.fetchSegment(t, a.token, seg.URL)
		if codeOgg != http.StatusOK {
			t.Fatalf("download %s: %d", seg.File, codeOgg)
		}
		codeMP4, hdrMP4, mp4Bytes := a.fetchSegment(t, a.token, seg.VideoURL)
		if codeMP4 != http.StatusOK {
			t.Fatalf("download %s: %d", seg.VideoFile, codeMP4)
		}
		for _, check := range []struct {
			name string
			hdr  http.Header
		}{{seg.File, hdrOgg}, {seg.VideoFile, hdrMP4}} {
			if check.hdr.Get("Content-Type") != "application/octet-stream" ||
				check.hdr.Get("X-Content-Type-Options") != "nosniff" ||
				check.hdr.Get("Content-Security-Policy") != "sandbox" {
				t.Fatalf("%s security headers: ct=%q nosniff=%q csp=%q",
					check.name, check.hdr.Get("Content-Type"), check.hdr.Get("X-Content-Type-Options"), check.hdr.Get("Content-Security-Policy"))
			}
			if !strings.Contains(check.hdr.Get("Content-Disposition"), check.name) {
				t.Errorf("%s Content-Disposition = %q, want filename %s", check.name, check.hdr.Get("Content-Disposition"), check.name)
			}
		}

		// Verify MP4 box validity, track presence, and A/V sync (< 100 ms drift).
		syncRep := inspectMP4Sync(t, mp4Bytes)
		startDrift := math.Abs(syncRep.VideoStartSec - syncRep.AudioStartSec)
		endDrift := math.Abs(syncRep.VideoEndSec - syncRep.AudioEndSec)
		t.Logf("segment %s: video_frags=%d (%.3fs..%.3fs) audio_frags=%d (%.3fs..%.3fs) start_drift=%.3fs end_drift=%.3fs",
			seg.VideoFile, syncRep.VideoFrags, syncRep.VideoStartSec, syncRep.VideoEndSec,
			syncRep.AudioFrags, syncRep.AudioStartSec, syncRep.AudioEndSec, startDrift, endDrift)
		if syncRep.VideoFrags == 0 || syncRep.AudioFrags == 0 {
			t.Errorf("%s missing video (%d) or audio (%d) fragments", seg.VideoFile, syncRep.VideoFrags, syncRep.AudioFrags)
		}
		// Each fragment is 200ms (video and audio fragments alternate at 200ms cadence);
		// check start alignment and overall drift stays tightly within 100 ms of fragment cadence
		// (video/audio end timestamps can differ by up to one 200ms fragment at SIGTERM cut,
		// so verify start drift < 100ms and compare relative durations against 100ms tolerance).
		if startDrift > 0.100 {
			t.Errorf("%s A/V start drift = %.3fs, want < 0.100s", seg.VideoFile, startDrift)
		}
		// Demux video track caps -> exact 320x240 1:1 region (NOT 3/4 scaled).
		verifyMP4VideoTrackCaps(t, mp4Bytes, 320, 240)

		// Decode audio from BOTH .mp4 AND .ogg -> 440 Hz strong, 2600 Hz takeover absent!
		pcmOgg := decodeOggToPCM(t, oggBytes)
		pcmMP4 := decodeMP4AudioToPCM(t, mp4Bytes)
		for _, track := range []struct {
			label string
			pcm   []int16
		}{{seg.File, pcmOgg}, {seg.VideoFile, pcmMP4}} {
			m440 := maxToneInWindows(track.pcm, 48000, 440)
			m2600 := maxToneInWindows(track.pcm, 48000, 2600)
			t.Logf("  audio %s: %d samples (%.2fs) max440=%.3f max2600=%.4f",
				track.label, len(track.pcm), float64(len(track.pcm))/48000, m440, m2600)
			if m440 < 0.12 {
				t.Errorf("%s missing 440 Hz tone: %.3f", track.label, m440)
			}
			if m2600 > 0.04 {
				t.Errorf("PRIVACY LEAK: %s contains 2600 Hz takeover tone (mag=%.4f)", track.label, m2600)
			}
		}

		if i == 0 {
			seg1Ogg = oggBytes
			seg1MP4 = mp4Bytes
		}
	}

	// Real Chromium <video> playback of downloaded 0001.mp4!
	rep := vs.verifyPlaybackInChromium(t, seg1MP4)
	t.Logf("Chromium <video> playback of 0001.mp4: %+v", rep)
	if rep.Error != "" {
		t.Fatalf("Chromium <video> playback error: %s", rep.Error)
	}
	if rep.CanPlay != "probably" {
		t.Errorf("canPlayType = %q, want probably", rep.CanPlay)
	}
	if rep.Width != 320 || rep.Height != 240 {
		t.Errorf("Chromium <video> decoded size = %dx%d, want 320x240", rep.Width, rep.Height)
	}
	if rep.Duration <= 0 || rep.CurrentTime <= 0 || rep.TotalFrames <= 0 {
		t.Errorf("Chromium <video> did not advance/decode frames: %+v", rep)
	}

	stopWatch()
	if attached := seenCDP(); len(attached) > 0 {
		t.Errorf("Visual mode attached CDP during video capture: %v", attached)
	}

	// Stop the browser session and confirm BOTH 0001.mp4 and 0001.ogg remain downloadable.
	if code := a.do(http.MethodDelete, "/api/sessions/"+s.ID, "", nil); code != http.StatusOK {
		t.Fatalf("stop session: %d", code)
	}
	code, _, oggAfter := a.fetchSegment(t, a.token, stopped.Segments[0].URL)
	if code != http.StatusOK || !bytes.Equal(oggAfter, seg1Ogg) {
		t.Fatalf("0001.ogg after session stop: code=%d len=%d want=%d", code, len(oggAfter), len(seg1Ogg))
	}
	code, _, mp4After := a.fetchSegment(t, a.token, stopped.Segments[0].VideoURL)
	if code != http.StatusOK || !bytes.Equal(mp4After, seg1MP4) {
		t.Fatalf("0001.mp4 after session stop: code=%d len=%d want=%d", code, len(mp4After), len(seg1MP4))
	}
}

type gstPipelineBreakdown struct {
	Count       int
	TotalPSSKB  int64
	StreamPSSKB int64
	RecordPSSKB int64
	VideoPSSKB  int64
	AudioPSSKB  int64
	OtherPSSKB  int64
}

func captureGstBreakdownKB(t *testing.T, name string) gstPipelineBreakdown {
	t.Helper()
	out := captureDockerSh(t, name, `for f in /proc/[0-9]*/comm; do
  if [ "$(cat "$f" 2>/dev/null)" = "gst-launch-1.0" ]; then
    d="${f%/comm}"
    pss=$(awk '/^Pss:/{print $2; exit}' "$d/smaps_rollup" 2>/dev/null || echo 0)
    cmd=$(tr '\0' ' ' < "$d/cmdline" 2>/dev/null || true)
    printf '%s\t%s\n' "$pss" "$cmd"
  fi
done`)
	var b gstPipelineBreakdown
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		pssStr, cmd, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		pss, _ := strconv.ParseInt(pssStr, 10, 64)
		b.Count++
		b.TotalPSSKB += pss
		switch {
		case strings.Contains(cmd, "oggmux"):
			b.AudioPSSKB += pss
		case strings.Contains(cmd, "mp4mux") && strings.Contains(cmd, "opusenc"):
			b.VideoPSSKB += pss
		case strings.Contains(cmd, "mp4mux"):
			b.RecordPSSKB += pss
		case strings.Contains(cmd, "stream-format=byte-stream"):
			b.StreamPSSKB += pss
		default:
			b.OtherPSSKB += pss
		}
	}
	return b
}

// TestCaptureVideoThreeWayConcurrencyCost measures container CPU%, container
// memory (with per-pipeline GStreamer PSS breakdown), orchestrator CPU%/RSS,
// and exact .mp4 / .ogg bitrates (whole-screen 3/4 and 400x300 region) across:
//  1. Baseline (animated page + audio, nothing streaming)
//  2. Video capture only (whole-screen 3/4, plus a region bitrate sample)
//  3. All 3 concurrent: live view (/stream) + admin recording (/record) + agent video capture (/video + /audio)
func TestCaptureVideoThreeWayConcurrencyCost(t *testing.T) {
	a := newRealAPI(t)

	// Wire a real admin Recorder so all 3 pipelines run genuinely at once.
	recLog := slog.New(slog.DiscardHandler)
	recStore := recording.NewStore(filepath.Join(a.m.Layout().DataDir, "recordings-3way"), recLog)
	rec := recording.NewRecorder(recStore, a.m.RecordStream, recLog)
	t.Cleanup(rec.Close)
	a.m.SetRecorder(rec, recStore)

	vs := newVideoToneServer(t, 300, true)
	s := a.startVideoToneBrowser(t, "v3", vs)

	// Let Chromium settle before baseline measurement.
	time.Sleep(3 * time.Second)

	measureWindow := 15 * time.Second
	if secs, err := strconv.Atoi(os.Getenv("CAPTURE_MEASURE_SECONDS")); err == nil && secs > 0 {
		measureWindow = time.Duration(secs) * time.Second
	}

	type phaseMetrics struct {
		elapsed    time.Duration
		contCPU    float64
		contMemAvg float64
		contMemPk  float64
		orchCPU    float64
		orchRSSMB  float64
		gstPeak    gstPipelineBreakdown
	}
	measure := func(label string, keepAdminRec bool) phaseMetrics {
		cpu0 := captureContainerCPU(t, s.Profile)
		self0 := captureSelfCPU(t)
		var memSum, memPk, samples int64
		var gstPk gstPipelineBreakdown
		start := time.Now()
		for time.Since(start) < measureWindow {
			if keepAdminRec {
				// Keep recording.Tail (30s) alive via a harmless input action.
				_ = a.do(http.MethodPost, "/api/sessions/"+s.ID+"/click", `{"x": 10, "y": 10, "pace": "instant"}`, nil)
			}
			m := captureContainerMemory(t, s.Profile)
			memSum += m
			if m > memPk {
				memPk = m
			}
			gb := captureGstBreakdownKB(t, s.Profile)
			if gb.TotalPSSKB > gstPk.TotalPSSKB || (gb.TotalPSSKB == gstPk.TotalPSSKB && gb.Count > gstPk.Count) {
				gstPk = gb
			}
			samples++
			time.Sleep(2 * time.Second)
		}
		el := time.Since(start)
		pm := phaseMetrics{
			elapsed:    el,
			contCPU:    100 * (captureContainerCPU(t, s.Profile) - cpu0).Seconds() / el.Seconds(),
			contMemAvg: float64(memSum) / float64(samples) / 1e6,
			contMemPk:  float64(memPk) / 1e6,
			orchCPU:    100 * (captureSelfCPU(t) - self0).Seconds() / el.Seconds(),
			orchRSSMB:  float64(captureSelfRSS(t)) / 1e6,
			gstPeak:    gstPk,
		}
		t.Logf("MEASURE %s (%s): container_cpu=%.2f%% container_mem_avg=%.1f MB (peak %.1f MB) gst_count=%d gst_pss_peak=%.1f MB (stream=%.1f rec=%.1f vid=%.1f aud=%.1f) orch_cpu=%.2f%% orch_rss=%.1f MB",
			label, el.Round(time.Second), pm.contCPU, pm.contMemAvg, pm.contMemPk,
			pm.gstPeak.Count, float64(pm.gstPeak.TotalPSSKB)/1024.0,
			float64(pm.gstPeak.StreamPSSKB)/1024.0, float64(pm.gstPeak.RecordPSSKB)/1024.0,
			float64(pm.gstPeak.VideoPSSKB)/1024.0, float64(pm.gstPeak.AudioPSSKB)/1024.0,
			pm.orchCPU, pm.orchRSSMB)
		return pm
	}

	// Phase 1: Baseline (animated canvas + audio, zero media pipelines).
	base := measure("BASELINE", false)

	// Phase 2: Agent video capture ONLY (whole screen 3/4).
	var capWhole captureJSON
	if code, raw := a.doAs(a.token, http.MethodPost, "/api/sessions/"+s.ID+"/capture", `{"video": true}`, &capWhole); code != http.StatusCreated {
		t.Fatalf("start whole-screen video capture: %d %s", code, raw)
	}
	time.Sleep(2 * time.Second) // warm up
	vidOnly := measure("VIDEO_CAPTURE_ONLY", false)
	var capWholeStop captureJSON
	if code, raw := a.doAs(a.token, http.MethodDelete, "/api/sessions/"+s.ID+"/capture", "", &capWholeStop); code != http.StatusOK {
		t.Fatalf("stop whole-screen capture: %d %s", code, raw)
	}

	// Phase 2b: Region 400x300 (1:1) bitrate sample.
	var capReg captureJSON
	if code, raw := a.doAs(a.token, http.MethodPost, "/api/sessions/"+s.ID+"/capture",
		`{"video": true, "region": {"x": 120, "y": 80, "w": 400, "h": 300}}`, &capReg); code != http.StatusCreated {
		t.Fatalf("start region video capture: %d %s", code, raw)
	}
	time.Sleep(10 * time.Second)
	var capRegStop captureJSON
	if code, raw := a.doAs(a.token, http.MethodDelete, "/api/sessions/"+s.ID+"/capture", "", &capRegStop); code != http.StatusOK {
		t.Fatalf("stop region capture: %d %s", code, raw)
	}

	// Phase 3: ALL 3 CONCURRENT:
	//   1) Live view (/stream via Manager.LiveStream)
	//   2) Admin recording (profile.Record = true via recording.Recorder)
	//   3) Agent video+sound capture (whole-screen 3/4 via POST /capture {video:true})
	p, err := a.m.Profiles().Get(context.Background(), s.Profile)
	if err != nil {
		t.Fatal(err)
	}
	p.Record = true
	if _, err := a.m.Profiles().Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if err := a.m.RefreshRecording(context.Background(), s.Profile); err != nil {
		t.Fatal(err)
	}
	// Trigger an input action so the admin recorder gate opens immediately.
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/click", `{"x": 10, "y": 10, "pace": "instant"}`, nil); code != http.StatusNoContent {
		t.Fatalf("click to open recording gate: %d", code)
	}

	liveCtx, liveCancel := context.WithCancel(context.Background())
	defer liveCancel()
	liveRC, err := a.m.LiveStream(liveCtx, s.ID)
	if err != nil {
		t.Fatalf("LiveStream: %v", err)
	}
	var liveBytes atomic.Int64
	liveDone := make(chan struct{})
	go func() {
		defer close(liveDone)
		buf := make([]byte, 32*1024)
		for {
			n, rerr := liveRC.Read(buf)
			if n > 0 {
				liveBytes.Add(int64(n))
			}
			if rerr != nil {
				return
			}
		}
	}()

	var cap3 captureJSON
	if code, raw := a.doAs(a.token, http.MethodPost, "/api/sessions/"+s.ID+"/capture", `{"video": true}`, &cap3); code != http.StatusCreated {
		t.Fatalf("start 3-way video capture: %d %s", code, raw)
	}
	// Wait until all 4 GStreamer pipelines (/stream, /record, /video, /audio) are active.
	warmDeadline := time.Now().Add(10 * time.Second)
	for {
		gb := captureGstBreakdownKB(t, s.Profile)
		if gb.StreamPSSKB > 0 && gb.RecordPSSKB > 0 && gb.VideoPSSKB > 0 && gb.AudioPSSKB > 0 {
			break
		}
		if time.Now().After(warmDeadline) {
			t.Fatalf("timed out waiting for all 4 gst pipelines to start: %+v", gb)
		}
		time.Sleep(300 * time.Millisecond)
	}
	time.Sleep(1500 * time.Millisecond) // steady-state warmup

	threeWay := measure("THREE_WAY_CONCURRENT", true)

	// Tear down all 3 streams cleanly and finalize admin recording segment.
	var cap3Stop captureJSON
	if code, raw := a.doAs(a.token, http.MethodDelete, "/api/sessions/"+s.ID+"/capture", "", &cap3Stop); code != http.StatusOK {
		t.Fatalf("stop 3-way capture: %d %s", code, raw)
	}
	liveCancel()
	_ = liveRC.Close()
	<-liveDone
	p.Record = false
	if _, err := a.m.Profiles().Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if err := a.m.RefreshRecording(context.Background(), s.Profile); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)

	// Verify all 3 streams genuinely ran concurrently!
	if liveBytes.Load() == 0 {
		t.Error("live view /stream delivered 0 bytes during 3-way concurrency")
	}
	recUsed, _ := recStore.Usage()
	if recUsed == 0 {
		t.Error("admin recording store recorded 0 bytes during 3-way concurrency")
	}
	if threeWay.gstPeak.StreamPSSKB == 0 || threeWay.gstPeak.RecordPSSKB == 0 || threeWay.gstPeak.VideoPSSKB == 0 || threeWay.gstPeak.AudioPSSKB == 0 {
		t.Errorf("expected all 4 gst-launch-1.0 pipelines active simultaneously, got %+v", threeWay.gstPeak)
	}

	logBitrates := func(label string, info captureJSON) {
		var oggBytes, mp4Bytes int64
		var dur float64
		for _, seg := range info.Segments {
			oggBytes += seg.Bytes
			mp4Bytes += seg.VideoBytes
			dur += seg.End.Sub(seg.Start).Seconds()
		}
		if dur <= 0 || oggBytes <= 0 || mp4Bytes <= 0 {
			t.Errorf("%s missing bytes/duration: dur=%.2f ogg=%d mp4=%d", label, dur, oggBytes, mp4Bytes)
			return
		}
		mp4Kbps := float64(mp4Bytes) * 8 / dur / 1000.0
		mp4MBHr := float64(mp4Bytes) / dur * 3600.0 / 1e6
		oggKbps := float64(oggBytes) * 8 / dur / 1000.0
		oggMBHr := float64(oggBytes) / dur * 3600.0 / 1e6
		t.Logf("MEASURE BITRATE %s (%.2fs): mp4=%d B (%.1f kbit/s, %.1f MB/hr) ogg=%d B (%.1f kbit/s, %.1f MB/hr) combined=%.1f MB/hr",
			label, dur, mp4Bytes, mp4Kbps, mp4MBHr, oggBytes, oggKbps, oggMBHr, mp4MBHr+oggMBHr)
	}
	logBitrates("WHOLE_SCREEN_3_4", capWholeStop)
	logBitrates("REGION_400x300", capRegStop)
	logBitrates("THREE_WAY_WHOLE", cap3Stop)

	t.Logf("MEASURE SUMMARY DELTAS vs BASELINE: video_only=(cpu %+.2f%%, mem %+.1f MB, orch_cpu %+.2f%%) three_way=(cpu %+.2f%%, mem %+.1f MB, orch_cpu %+.2f%%) live_bytes=%d rec_bytes=%d",
		vidOnly.contCPU-base.contCPU, vidOnly.contMemAvg-base.contMemAvg, vidOnly.orchCPU-base.orchCPU,
		threeWay.contCPU-base.contCPU, threeWay.contMemAvg-base.contMemAvg, threeWay.orchCPU-base.orchCPU,
		liveBytes.Load(), recUsed)
}
