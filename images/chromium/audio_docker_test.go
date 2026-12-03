//go:build docker

package chromium

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/browsertest"
)

// TestAudioNullSinkAndSandbox verifies the browser container's locked-down
// PulseAudio null sink, Chromium's AudioServiceSandbox, device isolation
// (audiooutput without leaking .monitor as audioinput), real 440 Hz capture
// via GStreamer Opus, and automatic recovery + login survival after a
// PulseAudio crash.
func TestAudioNullSinkAndSandbox(t *testing.T) {
	image := testImage(t)
	s := browsertest.NewSite(t, browsertest.SiteHost(t))
	vol := newVolume(t)

	parentT := t
	b := startBrowser(parentT, image, vol)
	p := b.page()

	// Create a local HTML page so Chromium opens it in a real secure context
	// (file:// has window.isSecureContext === true, exposing mediaDevices).
	docker(t, "exec", b.name, "sh", "-c", `cat > /tmp/bp-audio-test.html << 'EOF'
<!doctype html><html><body>
<script>
window._ctx = null;
window.startTone = async (freq) => {
  if (window._ctx) { try { await window._ctx.close(); } catch {} }
  const ctx = new AudioContext();
  await ctx.resume();
  const osc = ctx.createOscillator();
  const gain = ctx.createGain();
  osc.type = 'sine';
  osc.frequency.value = freq;
  gain.gain.value = 0.5;
  osc.connect(gain);
  gain.connect(ctx.destination);
  osc.start();
  window._ctx = ctx;
  await new Promise(r => setTimeout(r, 250));
  return { state: ctx.state, sampleRate: ctx.sampleRate, baseLatency: ctx.baseLatency };
};
window.stopTone = async () => {
  if (window._ctx) { await window._ctx.close(); window._ctx = null; }
  return true;
};
</script>
</body></html>`)

	evalGesture := func(t *testing.T, expr string) any {
		t.Helper()
		raw := p.Call("Runtime.evaluate", map[string]any{
			"expression":    expr,
			"returnByValue": true,
			"awaitPromise":  true,
			"userGesture":   true,
		})
		var r struct {
			Result           struct{ Value any }
			ExceptionDetails any
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			t.Fatalf("unmarshal Runtime.evaluate: %v", err)
		}
		if r.ExceptionDetails != nil {
			t.Fatalf("Runtime.evaluate(%q) threw: %v", expr, r.ExceptionDetails)
		}
		return r.Result.Value
	}

	pulseDir := strings.TrimSpace(docker(t, "exec", b.name, "sh", "-c", `printf '/tmp/browserpier-pulse-%s' "$(id -u)"`))

	t.Run("pulseaudio daemon isolation", func(t *testing.T) {
		mode := strings.TrimSpace(docker(t, "exec", b.name, "stat", "-c", "%a", pulseDir))
		if mode != "700" {
			t.Fatalf("pulse dir %s mode = %q, want 700", pulseDir, mode)
		}
		envOut := docker(t, "exec", b.name, "sh", "-c", `
			for p in /proc/[0-9]*/comm; do
				if [ "$(cat "$p" 2>/dev/null)" = "pulseaudio" ]; then
					tr '\0' '\n' < "$(dirname "$p")/environ"
					exit 0
				fi
			done
			exit 1
		`)
		for _, forbidden := range []string{"DISPLAY=", "DBUS_SESSION_BUS_ADDRESS=", "DBUS_SYSTEM_BUS_ADDRESS=", "XDG_RUNTIME_DIR="} {
			if strings.Contains(envOut, forbidden) {
				t.Errorf("pulseaudio inherited %s:\n%s", forbidden, envOut)
			}
		}
		// Verify SO_PEERCRED auth works for the browser UID before checking
		// that runtime module loading is blocked (--disallow-module-loading).
		infoOut, err := exec.Command("docker", "exec",
			"-e", "PULSE_SERVER=unix:"+pulseDir+"/native",
			"-e", "PULSE_CLIENTCONFIG="+pulseDir+"/client.conf",
			b.name, "pactl", "info").CombinedOutput()
		if err != nil {
			t.Fatalf("pactl info failed: %v\n%s", err, infoOut)
		}
		out, err := exec.Command("docker", "exec",
			"-e", "PULSE_SERVER=unix:"+pulseDir+"/native",
			"-e", "PULSE_CLIENTCONFIG="+pulseDir+"/client.conf",
			b.name, "pactl", "load-module", "module-null-sink").CombinedOutput()
		if err == nil || !strings.Contains(string(out), "Module initialization failed") {
			t.Fatalf("pactl load-module: err=%v out=%q; want Module initialization failed", err, out)
		}
	})

	p.Navigate("file:///tmp/bp-audio-test.html")

	t.Run("enumerateDevices and getUserMedia isolation", func(t *testing.T) {
		raw := evalGesture(t, `(async () => {
			const devs = await navigator.mediaDevices.enumerateDevices();
			let gumErr = "";
			try {
				const s = await navigator.mediaDevices.getUserMedia({ audio: true });
				s.getTracks().forEach(t => t.stop());
			} catch (e) {
				gumErr = e.name || String(e);
			}
			const ctx = new AudioContext();
			const rate = ctx.sampleRate;
			await ctx.close();
			return JSON.stringify({
				secure: window.isSecureContext,
				kinds: devs.map(d => d.kind),
				gumErr,
				rate,
			});
		})()`)
		s, ok := raw.(string)
		if !ok {
			t.Fatalf("expected JSON string, got %T (%v)", raw, raw)
		}
		var info struct {
			Secure bool     `json:"secure"`
			Kinds  []string `json:"kinds"`
			GumErr string   `json:"gumErr"`
			Rate   int      `json:"rate"`
		}
		if err := json.Unmarshal([]byte(s), &info); err != nil {
			t.Fatal(err)
		}
		if !info.Secure {
			t.Fatal("test page is not a secure context")
		}
		var outputs, inputs int
		for _, k := range info.Kinds {
			switch k {
			case "audiooutput":
				outputs++
			case "audioinput":
				inputs++
			}
		}
		if outputs < 1 {
			t.Errorf("enumerateDevices kinds = %v, want at least one audiooutput", info.Kinds)
		}
		if inputs != 0 {
			t.Errorf("enumerateDevices kinds = %v, monitor source leaked as audioinput", info.Kinds)
		}
		if info.GumErr != "NotFoundError" {
			t.Errorf("getUserMedia({audio: true}) error = %q, want NotFoundError", info.GumErr)
		}
		if info.Rate != 48000 {
			t.Errorf("AudioContext.sampleRate = %d, want 48000", info.Rate)
		}
	})

	captureMonitor := func(t *testing.T, secs int) (oggSize int, rms float64, peak int, freq float64) {
		t.Helper()
		script := fmt.Sprintf(`
			set -e
			rm -f /tmp/cap.ogg /tmp/cap.pcm
			timeout -s INT %d env PULSE_SERVER=unix:%s/native PULSE_CLIENTCONFIG=%s/client.conf \
				gst-launch-1.0 -q -e pulsesrc device=browserpier_sink.monitor ! \
				audio/x-raw,rate=48000,channels=2 ! opusenc ! oggmux ! filesink location=/tmp/cap.ogg || true
			sz=$(stat -c%%s /tmp/cap.ogg)
			echo "OGG_SIZE=$sz"
			gst-launch-1.0 -q filesrc location=/tmp/cap.ogg ! oggdemux ! opusdec ! \
				audio/x-raw,format=S16LE,rate=48000,channels=2 ! filesink location=/tmp/cap.pcm
		`, secs, pulseDir, pulseDir)
		out := docker(t, "exec", b.name, "sh", "-c", script)
		for _, line := range strings.Split(out, "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(line), "OGG_SIZE="); ok {
				oggSize, _ = strconv.Atoi(v)
			}
		}
		pcm, err := exec.Command("docker", "exec", b.name, "cat", "/tmp/cap.pcm").Output()
		if err != nil {
			t.Fatalf("read captured PCM: %v", err)
		}
		rms, peak, freq = analyzeStereoPCM48k(pcm)
		return oggSize, rms, peak, freq
	}

	t.Run("idle capture then 440Hz playback and AudioServiceSandbox", func(t *testing.T) {
		idleSize, idleRMS, idlePeak, _ := captureMonitor(t, 3)
		if idleSize == 0 {
			t.Fatal("idle pulsesrc capture produced 0 bytes")
		}
		if idlePeak != 0 || idleRMS != 0 {
			t.Errorf("idle capture not silent: peak=%d rms=%f", idlePeak, idleRMS)
		}

		toneState := evalGesture(t, `window.startTone(440)`)
		t.Logf("startTone(440) => %v", toneState)

		// Inspect audio.mojom.AudioService while playing. Chromium's zygote
		// rewrites child cmdlines with spaces, so split on both NUL and space.
		procInfo, err := exec.Command("docker", "exec", b.name, "sh", "-c", `
			for p in /proc/[0-9]*/cmdline; do
				if tr '\0 ' '\n\n' < "$p" 2>/dev/null | grep -qx -- '--utility-sub-type=audio.mojom.AudioService'; then
					dir=$(dirname "$p")
					echo "PID=$(basename "$dir")"
					echo "CMDLINE=$(tr '\0' ' ' < "$p")"
					grep -E '^(Seccomp|Seccomp_filters|NoNewPrivs|CapEff):' "$dir/status"
					exit 0
				fi
			done
			exit 1
		`).CombinedOutput()
		if err != nil {
			t.Fatalf("AudioService lookup failed: %v\n%s\ncontainer logs:\n%s", err, procInfo, b.logs())
		}
		procInfoStr := string(procInfo)
		if !strings.Contains(procInfoStr, "--service-sandbox-type=audio") {
			t.Errorf("AudioService is not using audio sandbox:\n%s", procInfoStr)
		}
		if !strings.Contains(procInfoStr, "Seccomp:\t2") {
			t.Errorf("AudioService Seccomp != 2:\n%s", procInfoStr)
		}
		if !strings.Contains(procInfoStr, "NoNewPrivs:\t1") {
			t.Errorf("AudioService NoNewPrivs != 1:\n%s", procInfoStr)
		}
		if !strings.Contains(procInfoStr, "CapEff:\t0000000000000000") {
			t.Errorf("AudioService still holds capabilities:\n%s", procInfoStr)
		}
		var filters int
		for _, line := range strings.Split(procInfoStr, "\n") {
			if v, ok := strings.CutPrefix(line, "Seccomp_filters:"); ok {
				filters, _ = strconv.Atoi(strings.TrimSpace(v))
			}
		}
		if filters < 2 {
			t.Errorf("AudioService Seccomp_filters = %d, want >= 2:\n%s", filters, procInfoStr)
		}

		toneSize, toneRMS, tonePeak, toneFreq := captureMonitor(t, 3)
		t.Logf("idle=%dB tone=%dB peak=%d rms=%.4f freq=%.1fHz", idleSize, toneSize, tonePeak, toneRMS, toneFreq)
		if toneSize <= idleSize {
			t.Errorf("tone Ogg/Opus size %d <= idle size %d", toneSize, idleSize)
		}
		if tonePeak < 5000 || toneRMS < 0.1 {
			t.Errorf("captured 440Hz tone too quiet: peak=%d rms=%.4f", tonePeak, toneRMS)
		}
		if toneFreq < 380 || toneFreq > 500 {
			t.Errorf("captured frequency = %.1f Hz, want ~440 Hz", toneFreq)
		}
		evalGesture(t, `window.stopTone()`)
	})

	t.Run("pulseaudio crash recovery and login survival", func(t *testing.T) {
		token := s.Login(t, p)

		// Ensure AudioService is live before killing PulseAudio so watchAudio's
		// pidfd signal + respawn path is exercised deterministically.
		p.Navigate("file:///tmp/bp-audio-test.html")
		evalGesture(t, `window.startTone(440)`)

		audioPID := func() string {
			out, err := exec.Command("docker", "exec", b.name, "sh", "-c", `
				for p in /proc/[0-9]*/cmdline; do
					if tr '\0 ' '\n\n' < "$p" 2>/dev/null | grep -qx -- '--utility-sub-type=audio.mojom.AudioService'; then
						basename "$(dirname "$p")"
						exit 0
					fi
				done
				exit 1
			`).Output()
			if err != nil {
				return ""
			}
			return strings.TrimSpace(string(out))
		}
		oldAudio := audioPID()
		if oldAudio == "" {
			t.Fatal("AudioService not running before PulseAudio crash test")
		}

		paPID := func() string {
			out, err := exec.Command("docker", "exec", b.name, "sh", "-c", `
				for p in /proc/[0-9]*/comm; do
					if [ "$(cat "$p" 2>/dev/null)" = "pulseaudio" ]; then
						basename "$(dirname "$p")"
						exit 0
					fi
				done
				exit 1
			`).Output()
			if err != nil {
				return ""
			}
			return strings.TrimSpace(string(out))
		}
		oldPA := paPID()
		if oldPA == "" {
			t.Fatal("pulseaudio not running before crash test")
		}
		docker(t, "exec", b.name, "kill", "-9", oldPA)

		// Wait until watchAudio has both restarted PulseAudio (accepting pactl
		// info on the new socket) AND signalled/terminated the stale
		// AudioService, avoiding any race with waitFor's 100ms poll window.
		deadline := time.Now().Add(10 * time.Second)
		var newPA string
		for {
			newPA = paPID()
			if newPA != "" && newPA != oldPA && strings.Contains(b.logs(), "signalled Chromium AudioService") {
				_, pactlErr := exec.Command("docker", "exec",
					"-e", "PULSE_SERVER=unix:"+pulseDir+"/native",
					"-e", "PULSE_CLIENTCONFIG="+pulseDir+"/client.conf",
					b.name, "pactl", "info").CombinedOutput()
				_, oldAlive := exec.Command("docker", "exec", b.name, "test", "-d", "/proc/"+oldAudio).CombinedOutput()
				if pactlErr == nil && oldAlive != nil {
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("PulseAudio / AudioService did not recover after SIGKILL (oldPA=%s newPA=%s oldAudio=%s)\n%s", oldPA, newPA, oldAudio, b.logs())
			}
			time.Sleep(150 * time.Millisecond)
		}

		// Chromium stayed alive and still holds the login.
		if got := s.Account(t, p); got != token {
			t.Fatalf("after PA crash site saw session %q, want %q", got, token)
		}

		// After recovery, a fresh tone captures cleanly on the monitor.
		p.Navigate("file:///tmp/bp-audio-test.html")
		recState := evalGesture(t, `window.startTone(880)`)
		t.Logf("post-recovery startTone(880) => %v", recState)
		_, rms, peak, freq := captureMonitor(t, 3)
		t.Logf("post-recovery 880Hz: peak=%d rms=%.4f freq=%.1fHz", peak, rms, freq)
		if peak < 5000 || rms < 0.1 || freq < 800 || freq > 960 {
			t.Errorf("post-recovery 880Hz capture failed: peak=%d rms=%.4f freq=%.1fHz\nlogs:\n%s", peak, rms, freq, b.logs())
		}
		evalGesture(t, `window.stopTone()`)
		p.Close()

		// Graceful stop preserves the login across restart.
		if code := b.stop(); code != "0" {
			t.Fatalf("exit code after stop = %s, want 0\n%s", code, b.logs())
		}
		if logs := b.logs(); !strings.Contains(logs, "Chromium closed") || strings.Contains(logs, "SIGTERM instead") {
			t.Fatalf("Chromium wasn't closed gracefully through CDP\n%s", logs)
		}
		b2 := startBrowser(parentT, image, vol)
		if got := s.Account(t, b2.page()); got != token {
			t.Fatalf("after restart site saw session %q, want %q", got, token)
		}
		b2.stop()
	})
}

func analyzeStereoPCM48k(pcm []byte) (rms float64, peak int, estFreq float64) {
	frames := len(pcm) / 4
	if frames == 0 {
		return 0, 0, 0
	}
	var sumSq float64
	var crossings int
	var prev int16
	for i := range frames {
		l := int16(binary.LittleEndian.Uint16(pcm[i*4 : i*4+2]))
		r := int16(binary.LittleEndian.Uint16(pcm[i*4+2 : i*4+4]))
		al := int(l)
		if al < 0 {
			al = -al
		}
		if al > peak {
			peak = al
		}
		fl := float64(l) / 32768.0
		fr := float64(r) / 32768.0
		sumSq += (fl*fl + fr*fr) / 2.0
		if i > 0 && ((prev < 0 && l >= 0) || (prev >= 0 && l < 0)) {
			crossings++
		}
		prev = l
	}
	rms = math.Sqrt(sumSq / float64(frames))
	dur := float64(frames) / 48000.0
	estFreq = float64(crossings) / (2.0 * dur)
	return rms, peak, estFreq
}
