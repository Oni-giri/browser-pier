package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Sound watches: GET /audio/level?ms=N listens to the browser's sound for
// N milliseconds and answers its loudest peak, in dBFS. It runs a pipeline
// of its own only while the request lasts (the orchestrator asks only
// under a watch's probe, so never while a person has the browser), and
// ends it as the window ends or the request is cancelled. Nothing is
// encoded or kept: GStreamer's level element measures the null sink's
// monitor, and the answer is one number.

const (
	// levelDefault, levelMin and levelMax bound the listening window.
	levelDefault = time.Second
	levelMin     = 200 * time.Millisecond
	levelMax     = 5 * time.Second
	// levelKill is how long the pipeline's processes get to end after
	// SIGTERM.
	levelKill = 2 * time.Second
	// silentDB is what a window without one level message reads as.
	silentDB = -200.0
)

// levelArgs is the pipeline: the sink's monitor as mono, measured every
// 200 ms, each measurement posted as a message gst-launch prints (-m).
func levelArgs() []string {
	return []string{
		"-m",
		"pulsesrc", "device=" + audioSinkName + ".monitor", "!",
		"audio/x-raw,rate=48000,channels=1", "!",
		"level", "interval=200000000", "post-messages=true", "!",
		"fakesink", "sync=false",
	}
}

func levelCommand(audio *audioServer) *exec.Cmd {
	cmd := exec.Command("gst-launch-1.0", levelArgs()...)
	cmd.Env = audioStreamEnv(os.Environ(), audio)
	return cmd
}

// peakRE finds a level message's peak, as gst-launch prints it: a list
// ({ -12.3 }) or an array (< -12.3 >) of one value for one channel.
var peakRE = regexp.MustCompile(`\bpeak=\([a-zA-Z]+\)[{<]\s*(-?(?:[0-9.]+(?:e[-+]?[0-9]+)?|inf))`)

// peakOf reads the peak of one line of gst-launch's output, if it is a
// level message's.
func peakOf(line string) (float64, bool) {
	m := peakRE.FindStringSubmatch(line)
	if m == nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil || math.IsNaN(v) {
		return 0, false
	}
	return max(v, silentDB), true
}

// leveler serves GET /audio/level, one window at a time.
type leveler struct {
	command func() *exec.Cmd // prints level messages on stdout
	busy    atomic.Bool
}

// levelAnswer is what a window heard: its loudest peak, how many
// measurements it made, and whether the pipeline was playing, with the
// sound server's clock. The null sink's monitor gives no samples while
// nothing plays, so a pipeline that played and measured nothing heard
// silence; one that never played heard nothing it can vouch for.
type levelAnswer struct {
	PeakDB  float64 `json:"peak_db"`
	Levels  int     `json:"levels"`
	Playing bool    `json:"playing"`
}

// playingLine is what gst-launch prints once the pipeline plays on
// pulsesrc's clock: it reached the sound server and its monitor.
const playingLine = "New clock: GstPulseSrcClock"

func (l *leveler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	window := levelDefault
	if v := r.URL.Query().Get("ms"); v != "" {
		ms, err := strconv.Atoi(v)
		if err != nil || time.Duration(ms)*time.Millisecond < levelMin || time.Duration(ms)*time.Millisecond > levelMax {
			http.Error(w, "ms: want 200 to 5000", http.StatusBadRequest)
			return
		}
		window = time.Duration(ms) * time.Millisecond
	}
	if !l.busy.CompareAndSwap(false, true) {
		http.Error(w, "the sound level is already being read", http.StatusConflict)
		return
	}
	defer l.busy.Store(false)
	ans, err := l.listen(r.Context(), window)
	if err != nil {
		http.Error(w, "the sound level couldn't be read", http.StatusInternalServerError)
		return
	}
	if r.Context().Err() != nil {
		return // cancelled: no answer
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(ans)
}

// listen runs the pipeline for window, or until ctx ends, and reads the
// peaks it prints. The pipeline runs in a process group of its own, as
// the video stream's does, and the whole group is ended and its leader
// reaped before it returns: a child left holding stdout can't keep it
// waiting.
func (l *leveler) listen(ctx context.Context, window time.Duration) (levelAnswer, error) {
	ans := levelAnswer{PeakDB: silentDB}
	pr, pw, err := os.Pipe()
	if err != nil {
		return ans, err
	}
	closePR := sync.OnceFunc(func() { _ = pr.Close() })
	defer closePR()
	cmd := l.command()
	cmd.Stdout = pw
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	exited, pid, err := procs.startPid(cmd)
	_ = pw.Close()
	if err != nil {
		return ans, err
	}
	ctx, cancel := context.WithTimeout(ctx, window)
	defer cancel()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case <-exited:
			exited = nil // the leader is reaped
		case <-ctx.Done():
		}
		endGroup(pid, exited)
	}()
	sc := bufio.NewScanner(pr)
	sc.Buffer(make([]byte, 4096), 64<<10)
	for sc.Scan() {
		line := sc.Text()
		if v, ok := peakOf(line); ok {
			ans.PeakDB, ans.Levels = max(ans.PeakDB, v), ans.Levels+1
		} else if strings.HasPrefix(line, playingLine) {
			ans.Playing = true
		}
	}
	// The pipe ended, or a line was too long: the group is ended now, and
	// the pipe closed, so nothing left in it blocks on a write.
	cancel()
	closePR()
	<-stopped
	return ans, nil
}

// endGroup ends process group pid, whose leader's exit exited reports
// (nil once it has): SIGTERM, then SIGKILL to whatever is left after
// levelKill. It returns once the leader has exited and the group is
// empty.
func endGroup(pid int, exited <-chan syscall.WaitStatus) {
	groupAlive := func() bool {
		err := syscall.Kill(-pid, 0)
		return err == nil || errors.Is(err, syscall.EPERM)
	}
	if exited == nil && !groupAlive() {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	kill := time.NewTimer(levelKill)
	defer kill.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for exited != nil || groupAlive() {
		select {
		case <-exited:
			exited = nil
		case <-tick.C:
		case <-kill.C:
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	}
}
