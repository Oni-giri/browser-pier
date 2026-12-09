package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// videoRegion is a validated, clamped, even-sized screen rectangle for GET /video.
type videoRegion struct {
	x, y, w, h int
}

var errInvalidVideoRegion = errors.New("invalid video region")

// parseVideoRegion parses optional x, y, w, h query parameters and clamps the
// rectangle to screenW x screenH with even width and height >= 2. Returns
// (nil, nil) when none of x, y, w, h are present (whole-screen capture).
func parseVideoRegion(q url.Values, screenW, screenH int) (*videoRegion, error) {
	hasAny := q.Has("x") || q.Has("y") || q.Has("w") || q.Has("h")
	if !hasAny {
		return nil, nil
	}
	if !q.Has("x") || !q.Has("y") || !q.Has("w") || !q.Has("h") {
		return nil, errInvalidVideoRegion
	}
	x, err := strconv.Atoi(q.Get("x"))
	if err != nil {
		return nil, errInvalidVideoRegion
	}
	y, err := strconv.Atoi(q.Get("y"))
	if err != nil {
		return nil, errInvalidVideoRegion
	}
	w, err := strconv.Atoi(q.Get("w"))
	if err != nil {
		return nil, errInvalidVideoRegion
	}
	h, err := strconv.Atoi(q.Get("h"))
	if err != nil {
		return nil, errInvalidVideoRegion
	}
	clamped, err := clampVideoRegion(videoRegion{x: x, y: y, w: w, h: h}, screenW, screenH)
	if err != nil {
		return nil, err
	}
	return &clamped, nil
}

func clampVideoRegion(r videoRegion, screenW, screenH int) (videoRegion, error) {
	if r.w <= 0 || r.h <= 0 || screenW < 2 || screenH < 2 {
		return videoRegion{}, errInvalidVideoRegion
	}
	if r.x >= screenW || r.y >= screenH {
		return videoRegion{}, errInvalidVideoRegion
	}
	x1, x2 := clampVideoSpan(r.x, r.w, screenW)
	y1, y2 := clampVideoSpan(r.y, r.h, screenH)
	if x2 <= x1 || y2 <= y1 {
		return videoRegion{}, errInvalidVideoRegion
	}
	w := (x2 - x1) &^ 1
	h := (y2 - y1) &^ 1
	if w < 2 || h < 2 {
		return videoRegion{}, errInvalidVideoRegion
	}
	return videoRegion{x: x1, y: y1, w: w, h: h}, nil
}

func clampVideoSpan(pos, length, limit int) (int, int) {
	if pos < 0 {
		return 0, min(pos+length, limit)
	}
	if length >= limit-pos {
		return pos, limit
	}
	return pos, pos + length
}

// videoStreamArgs builds the GStreamer pipeline for GET /video: H.264 video
// (5 fps, constant quality) muxed with mono 48 kHz Opus audio at 32 kbit/s
// into fragmented MP4 on fd 3.
//
// Whole-screen captures (region == nil) scale to 3/4 of the display like
// /record; explicit regions crop via ximagesrc and keep full 1:1 resolution.
func videoStreamArgs(screenW, screenH int, region *videoRegion) []string {
	args := []string{
		"-q",
		"ximagesrc", "display-name=" + display, "use-damage=false", "show-pointer=true",
	}
	if region != nil {
		args = append(args,
			"startx="+strconv.Itoa(region.x),
			"starty="+strconv.Itoa(region.y),
			"endx="+strconv.Itoa(region.x+region.w-1),
			"endy="+strconv.Itoa(region.y+region.h-1),
		)
	}
	args = append(args,
		"!", "video/x-raw,framerate="+strconv.Itoa(recordFPS)+"/1",
		"!", "videoconvert", "!", "video/x-raw,format=I420",
	)
	if region == nil {
		w, h := recordSize(screenW, screenH)
		args = append(args,
			"!", "videoscale", "!", "video/x-raw,width="+strconv.Itoa(w)+",height="+strconv.Itoa(h),
		)
	}
	args = append(args,
		"!", "x264enc", "pass=qual", "quantizer="+strconv.Itoa(recordQuality),
		"speed-preset=veryfast", "tune=zerolatency",
		"sliced-threads=false", "threads=1", "key-int-max=1000", "bframes=0",
		"!", "video/x-h264,stream-format=avc,alignment=au,profile=high",
		"!", "queue", "!", "mux.",
		"pulsesrc", "device="+audioSinkName+".monitor",
		"!", "audio/x-raw,rate=48000,channels=1",
		"!", "audioconvert", "!", "audioresample",
		"!", "opusenc", "bitrate=32000", "audio-type=voice",
		"!", "queue", "!", "mux.",
		"mp4mux", "name=mux", "fragment-duration=200", "streamable=true",
		"!", "fdsink", "fd=3",
	)
	return args
}

// videoStreamEnv builds the environment for the video+audio capture pipeline:
// it strips D-Bus, XDG_RUNTIME_DIR, inherited DISPLAY and PULSE_* variables,
// then sets only DISPLAY=:99 and the private audio server's PULSE_SERVER and
// PULSE_CLIENTCONFIG.
func videoStreamEnv(base []string, audio *audioServer) []string {
	env := make([]string, 0, len(base)+3)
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
	env = append(env, "DISPLAY="+display)
	return append(env, audio.env()...)
}

func videoStreamCommand(screenW, screenH int, region *videoRegion, audio *audioServer) *exec.Cmd {
	cmd := exec.Command("gst-launch-1.0", videoStreamArgs(screenW, screenH, region)...)
	cmd.Env = videoStreamEnv(os.Environ(), audio)
	return cmd
}

const (
	videoStreamMaxReaders   = 2
	videoStreamDefaultWait  = 2 * time.Second
	videoStreamKillFallback = 5 * time.Second
)

// videoStreamer serves GET /video on the control socket. Normal requests allow
// one reader at a time (waiting briefly for a closing reader); ?handover=1
// allows a second concurrent pipeline during planned segment rollover, up to
// a hard cap of two.
type videoStreamer struct {
	screenW     int
	screenH     int
	command     func(region *videoRegion) *exec.Cmd // writes fMP4 to fd 3
	wait        time.Duration
	killTimeout time.Duration

	mu     sync.Mutex
	active int
}

func newVideoStreamer(screenW, screenH int, audio *audioServer) *videoStreamer {
	return &videoStreamer{
		screenW:     screenW,
		screenH:     screenH,
		command:     func(r *videoRegion) *exec.Cmd { return videoStreamCommand(screenW, screenH, r, audio) },
		wait:        videoStreamDefaultWait,
		killTimeout: videoStreamKillFallback,
	}
}

func (s *videoStreamer) inUse() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active
}

func (s *videoStreamer) claim(r *http.Request, handover bool) bool {
	if handover {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.active >= videoStreamMaxReaders {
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
		if s.active >= videoStreamMaxReaders {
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

func (s *videoStreamer) release() {
	s.mu.Lock()
	s.active--
	s.mu.Unlock()
}

func (s *videoStreamer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	region, err := parseVideoRegion(q, s.screenW, s.screenH)
	if err != nil {
		http.Error(w, "invalid region", http.StatusBadRequest)
		return
	}

	handover := q.Get("handover") == "1"
	if !s.claim(r, handover) {
		http.Error(w, "video stream already in use", http.StatusConflict)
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

	cmd := s.command(region)
	cmd.ExtraFiles = []*os.File{pw}
	cmd.Stderr = os.Stderr
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	} else {
		cmd.SysProcAttr.Setpgid = true
	}
	exited, pid, err := procs.startPid(cmd)
	_ = pw.Close()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	killAfter := s.killTimeout
	if killAfter <= 0 {
		killAfter = videoStreamKillFallback
	}
	done := make(chan struct{})
	var pipeEOF atomic.Bool
	go func() {
		<-exited
		close(done)
		if r.Context().Err() != nil {
			closePR()
		}
	}()

	groupAlive := func() bool {
		err := syscall.Kill(-pid, 0)
		return err == nil || errors.Is(err, syscall.EPERM)
	}

	var stopOnce sync.Once
	stopCmd := func() {
		stopOnce.Do(func() {
			leaderDone := false
			select {
			case <-done:
				leaderDone = true
			default:
			}
			if r.Context().Err() != nil {
				closePR()
			}
			// Signal the process group unless the leader has already exited,
			// the pipe reached EOF, and no member remains in -pid. A child
			// holding fd 3 open after the leader exits keeps PGID pid reserved
			// on Linux until every group member exits.
			if leaderDone && pipeEOF.Load() && !groupAlive() {
				return
			}
			if err := syscall.Kill(-pid, syscall.SIGTERM); errors.Is(err, syscall.ESRCH) {
				return
			}
			go func() {
				deadline := time.NewTimer(killAfter)
				defer deadline.Stop()
				tick := time.NewTicker(20 * time.Millisecond)
				defer tick.Stop()
				for {
					select {
					case <-tick.C:
						select {
						case <-done:
							if !groupAlive() {
								return
							}
						default:
						}
					case <-deadline.C:
						select {
						case <-done:
							if !groupAlive() {
								return
							}
						default:
						}
						_ = syscall.Kill(-pid, syscall.SIGKILL)
						return
					}
				}
			}()
		})
	}
	defer context.AfterFunc(r.Context(), stopCmd)()

	w.Header().Set("Content-Type", "video/mp4")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	_ = rc.Flush()

	buf := make([]byte, 64<<10)
	for {
		n, err := pr.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				break
			}
			_ = rc.Flush()
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				pipeEOF.Store(true)
			}
			break
		}
	}

	closePR()
	stopCmd()
	<-done
}
