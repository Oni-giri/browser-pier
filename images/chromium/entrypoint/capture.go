package main

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// audioStreamArgs is the GStreamer pipeline for GET /audio: it captures the
// container's private PulseAudio null-sink monitor as mono Opus in Ogg at
// speech-friendly bitrate and writes the byte stream to fd 3.
func audioStreamArgs() []string {
	return []string{
		"-q",
		"pulsesrc", "device=" + audioSinkName + ".monitor", "!",
		"audio/x-raw,rate=48000,channels=1", "!",
		"audioconvert", "!",
		"audioresample", "!",
		"opusenc", "bitrate=32000", "audio-type=voice", "!",
		"oggmux", "max-delay=200000000", "max-page-delay=200000000", "!",
		"fdsink", "fd=3",
	}
}

// audioStreamEnv builds the environment for the audio capture pipeline:
// it strips X11, D-Bus, XDG_RUNTIME_DIR and any inherited PulseAudio
// variables from base, then adds only the private audio server's
// PULSE_SERVER and PULSE_CLIENTCONFIG.
func audioStreamEnv(base []string, audio *audioServer) []string {
	env := make([]string, 0, len(base)+2)
	for _, kv := range base {
		name, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if name == "DISPLAY" || name == "XDG_RUNTIME_DIR" ||
			strings.HasPrefix(name, "DBUS_") || strings.HasPrefix(name, "PULSE_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, audio.env()...)
}

func audioStreamCommand(audio *audioServer) *exec.Cmd {
	cmd := exec.Command("gst-launch-1.0", audioStreamArgs()...)
	cmd.Env = audioStreamEnv(os.Environ(), audio)
	return cmd
}

const (
	audioStreamMaxReaders   = 2
	audioStreamDefaultWait  = 2 * time.Second
	audioStreamKillFallback = 5 * time.Second
)

// audioStreamer serves GET /audio on the control socket. Normal requests
// allow one reader at a time (waiting briefly for a closing reader, as
// /record does). Requests with ?handover=1 allow a second concurrent
// pipeline during planned segment rollover, up to a hard cap of two.
type audioStreamer struct {
	command     func() *exec.Cmd // writes Ogg/Opus to fd 3
	wait        time.Duration
	killTimeout time.Duration

	mu     sync.Mutex
	active int
}

func newAudioStreamer(audio *audioServer) *audioStreamer {
	return &audioStreamer{
		command:     func() *exec.Cmd { return audioStreamCommand(audio) },
		wait:        audioStreamDefaultWait,
		killTimeout: audioStreamKillFallback,
	}
}

func (s *audioStreamer) inUse() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active
}

func (s *audioStreamer) claim(r *http.Request, handover bool) bool {
	if handover {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.active >= audioStreamMaxReaders {
			return false
		}
		s.active++
		return true
	}

	deadline := time.Now().Add(s.wait)
	for {
		s.mu.Lock()
		if s.active == 0 {
			s.active++
			s.mu.Unlock()
			return true
		}
		if s.active >= audioStreamMaxReaders {
			s.mu.Unlock()
			return false
		}
		s.mu.Unlock()

		if !time.Now().Before(deadline) || r.Context().Err() != nil {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (s *audioStreamer) release() {
	s.mu.Lock()
	s.active--
	s.mu.Unlock()
}

func (s *audioStreamer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	handover := r.URL.Query().Get("handover") == "1"
	if !s.claim(r, handover) {
		http.Error(w, "audio stream already in use", http.StatusConflict)
		return
	}
	defer s.release()

	pr, pw, err := os.Pipe()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	closePR := sync.OnceFunc(func() { _ = pr.Close() })
	defer closePR()

	cmd := s.command()
	cmd.ExtraFiles = []*os.File{pw}
	cmd.Stderr = os.Stderr
	exited, err := procs.start(cmd)
	_ = pw.Close()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	killAfter := s.killTimeout
	if killAfter <= 0 {
		killAfter = audioStreamKillFallback
	}
	done := make(chan struct{})
	go func() {
		<-exited
		close(done)
		if r.Context().Err() != nil {
			closePR()
		}
	}()

	var stopOnce sync.Once
	stopCmd := func() {
		stopOnce.Do(func() {
			select {
			case <-done:
				return
			default:
			}
			_ = cmd.Process.Signal(syscall.SIGTERM)
			go func() {
				select {
				case <-done:
				case <-time.After(killAfter):
					select {
					case <-done:
					default:
						_ = cmd.Process.Kill()
					}
				}
			}()
		})
	}
	defer context.AfterFunc(r.Context(), stopCmd)()

	w.Header().Set("Content-Type", "audio/ogg")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	_ = rc.Flush()

	buf := make([]byte, 32<<10)
	for {
		n, err := pr.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				break
			}
			_ = rc.Flush()
		}
		if err != nil {
			break
		}
	}

	stopCmd()
	<-done
}
