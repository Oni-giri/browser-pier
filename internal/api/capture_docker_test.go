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
	"math"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/capture"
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
