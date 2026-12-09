package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestVideoStreamArgsWholeScreenAndRegion(t *testing.T) {
	word := regexp.MustCompile(`^[-a-zA-Z0-9=:/,!_.]+$`)

	t.Run("whole screen scales to 3/4 even", func(t *testing.T) {
		args := videoStreamArgs(1440, 900, nil)
		joined := strings.Join(args, " ")
		for _, want := range []string{
			"-q",
			"ximagesrc display-name=:99 use-damage=false show-pointer=true",
			"video/x-raw,framerate=5/1",
			"videoscale ! video/x-raw,width=1080,height=674",
			"x264enc pass=qual quantizer=28 speed-preset=veryfast tune=zerolatency sliced-threads=false threads=1 key-int-max=1000 bframes=0",
			"video/x-h264,stream-format=avc,alignment=au,profile=high ! queue ! mux.",
			"pulsesrc device=browserpier_sink.monitor ! audio/x-raw,rate=48000,channels=1 ! audioconvert ! audioresample ! opusenc bitrate=32000 audio-type=voice ! queue ! mux.",
			"mp4mux name=mux fragment-duration=200 streamable=true ! fdsink fd=3",
		} {
			if !strings.Contains(joined, want) {
				t.Errorf("whole-screen pipeline %q lacks %q", joined, want)
			}
		}
		if strings.Contains(joined, "startx=") || strings.Contains(joined, "endx=") {
			t.Errorf("whole-screen pipeline must not set crop coordinates: %q", joined)
		}
		for _, a := range args {
			if !word.MatchString(a) {
				t.Errorf("argument %q isn't a fixed word", a)
			}
		}
	})

	t.Run("explicit region crops at 1:1 without videoscale", func(t *testing.T) {
		r := &videoRegion{x: 100, y: 50, w: 400, h: 300}
		args := videoStreamArgs(1440, 900, r)
		joined := strings.Join(args, " ")
		for _, want := range []string{
			"ximagesrc display-name=:99 use-damage=false show-pointer=true startx=100 starty=50 endx=499 endy=349",
			"video/x-raw,framerate=5/1",
			"video/x-raw,format=I420 ! x264enc",
			"pulsesrc device=browserpier_sink.monitor",
			"opusenc bitrate=32000 audio-type=voice",
			"mp4mux name=mux fragment-duration=200 streamable=true ! fdsink fd=3",
		} {
			if !strings.Contains(joined, want) {
				t.Errorf("region pipeline %q lacks %q", joined, want)
			}
		}
		if strings.Contains(joined, "videoscale") {
			t.Errorf("region pipeline must stay at 1:1 without videoscale: %q", joined)
		}
		for _, a := range args {
			if !word.MatchString(a) {
				t.Errorf("argument %q isn't a fixed word", a)
			}
		}
	})
}

func TestVideoStreamEnvIsolatesDisplayAndPulseOnly(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"HOME=/tmp/home",
		"DISPLAY=:42",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/tmp/browserpier-bus-1000/bus",
		"DBUS_SYSTEM_BUS_ADDRESS=unix:path=/run/dbus/system_bus_socket",
		"XDG_RUNTIME_DIR=/run/user/1000",
		"PULSE_SERVER=tcp:1.2.3.4",
		"PULSE_CLIENTCONFIG=/etc/other.conf",
		"PULSE_RUNTIME_PATH=/elsewhere",
		"PULSE_COOKIE=/tmp/badcookie",
	}
	audio := &audioServer{dir: "/tmp/browserpier-pulse-1000"}
	got := videoStreamEnv(base, audio)

	for _, forbidden := range []string{
		"DISPLAY=:42",
		"DBUS_",
		"XDG_RUNTIME_DIR=",
		"PULSE_RUNTIME_PATH=",
		"PULSE_COOKIE=",
		"PULSE_SERVER=tcp:1.2.3.4",
		"PULSE_CLIENTCONFIG=/etc/other.conf",
	} {
		for _, kv := range got {
			if strings.HasPrefix(kv, forbidden) {
				t.Errorf("videoStreamEnv leaked %q", kv)
			}
		}
	}

	for _, want := range []string{
		"PATH=/usr/bin",
		"HOME=/tmp/home",
		"DISPLAY=:99",
		"PULSE_SERVER=unix:/tmp/browserpier-pulse-1000/native",
		"PULSE_CLIENTCONFIG=/tmp/browserpier-pulse-1000/client.conf",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("videoStreamEnv missing %q in %v", want, got)
		}
	}
}

func waitVideoIdle(t *testing.T, s *videoStreamer) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for s.inUse() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("video streamer still has %d active reader(s) after 5s", s.inUse())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestVideoStreamerRegionQueryValidationAndClamping(t *testing.T) {
	var gotRegions []*videoRegion
	vs := &videoStreamer{
		screenW:     1440,
		screenH:     900,
		wait:        100 * time.Millisecond,
		killTimeout: time.Second,
		command: func(r *videoRegion) *exec.Cmd {
			if r != nil {
				cp := *r
				gotRegions = append(gotRegions, &cp)
			} else {
				gotRegions = append(gotRegions, nil)
			}
			return exec.Command("sh", "-c", `printf 'ftyp' >&3`)
		},
	}
	ctl := httptest.NewServer(newControlHandler("127.0.0.1:1", http.DefaultClient, http.NotFoundHandler(), http.NotFoundHandler(), http.NotFoundHandler(), vs, nil, nil, nil, geo{}, netnsStatus{}, nil, "off"))
	defer ctl.Close()

	for _, bad := range []string{
		"/video?x=10",
		"/video?x=10&y=10&w=100",
		"/video?x=abc&y=0&w=100&h=100",
		"/video?x=0&y=0&w=0&h=100",
		"/video?x=0&y=0&w=-10&h=100",
		"/video?x=0&y=0&w=1&h=100",
		"/video?x=1439&y=0&w=50&h=100",
		"/video?x=1440&y=0&w=100&h=100",
		"/video?x=-100&y=0&w=100&h=100",
	} {
		resp, err := http.Get(ctl.URL + bad)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("GET %s = %d, want 400", bad, resp.StatusCode)
		}
	}
	if len(gotRegions) != 0 {
		t.Fatalf("invalid region requests started %d command(s)", len(gotRegions))
	}

	// Whole screen (no region query).
	resp, err := http.Get(ctl.URL + "/video")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "video/mp4" {
		t.Fatalf("GET /video = %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	waitVideoIdle(t, vs)

	// Clamped & even-rounded region: [-10, 91) -> [0, 90), [850, 950) -> [850, 900).
	resp, err = http.Get(ctl.URL + "/video?x=-10&y=850&w=101&h=100")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET clamped region = %d, want 200", resp.StatusCode)
	}
	waitVideoIdle(t, vs)

	if len(gotRegions) != 2 || gotRegions[0] != nil {
		t.Fatalf("gotRegions = %#v", gotRegions)
	}
	want := videoRegion{x: 0, y: 850, w: 90, h: 50}
	if gotRegions[1] == nil || *gotRegions[1] != want {
		t.Fatalf("clamped region = %+v, want %+v", gotRegions[1], want)
	}
}

func TestVideoStreamerOneReaderAndHandoverCap(t *testing.T) {
	vs := &videoStreamer{
		screenW:     1440,
		screenH:     900,
		wait:        200 * time.Millisecond,
		killTimeout: time.Second,
		command: func(_ *videoRegion) *exec.Cmd {
			return exec.Command("sh", "-c", `printf 'ftyp' >&3; exec sleep 30`)
		},
	}
	ctl := httptest.NewServer(newControlHandler("127.0.0.1:1", http.DefaultClient, http.NotFoundHandler(), http.NotFoundHandler(), http.NotFoundHandler(), vs, nil, nil, nil, geo{}, netnsStatus{}, nil, "off"))
	defer ctl.Close()

	// 1st normal reader succeeds with video/mp4.
	r1, err := http.Get(ctl.URL + "/video")
	if err != nil {
		t.Fatal(err)
	}
	if r1.StatusCode != http.StatusOK || r1.Header.Get("Content-Type") != "video/mp4" {
		t.Fatalf("r1 = %d %q", r1.StatusCode, r1.Header.Get("Content-Type"))
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(r1.Body, buf); err != nil || string(buf) != "ftyp" {
		t.Fatalf("r1 read %q, %v", buf, err)
	}

	// 2nd normal reader rejected with 409.
	r2, err := http.Get(ctl.URL + "/video")
	if err != nil {
		t.Fatal(err)
	}
	_ = r2.Body.Close()
	if r2.StatusCode != http.StatusConflict {
		t.Fatalf("2nd normal reader got %d, want 409", r2.StatusCode)
	}

	// Handover reader succeeds alongside 1st reader.
	h1, err := http.Get(ctl.URL + "/video?handover=1")
	if err != nil {
		t.Fatal(err)
	}
	if h1.StatusCode != http.StatusOK {
		t.Fatalf("handover reader got %d, want 200", h1.StatusCode)
	}
	if _, err := io.ReadFull(h1.Body, buf); err != nil || string(buf) != "ftyp" {
		t.Fatalf("h1 read %q, %v", buf, err)
	}
	if got := vs.inUse(); got != 2 {
		t.Fatalf("inUse() = %d, want 2", got)
	}

	// 3rd reader gets immediate 409.
	for _, path := range []string{"/video?handover=1", "/video"} {
		start := time.Now()
		r3, err := http.Get(ctl.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = r3.Body.Close()
		if r3.StatusCode != http.StatusConflict {
			t.Fatalf("3rd reader (%s) got %d, want 409", path, r3.StatusCode)
		}
		if elapsed := time.Since(start); elapsed >= vs.wait {
			t.Errorf("3rd reader (%s) waited %s, want immediate 409", path, elapsed)
		}
	}

	_ = r1.Body.Close()
	deadline := time.Now().Add(5 * time.Second)
	for vs.inUse() != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("inUse() = %d after closing r1, want 1", vs.inUse())
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Closing h1 allows a new normal reader to wait briefly and succeed.
	_ = h1.Body.Close()
	next, err := http.Get(ctl.URL + "/video")
	if err != nil {
		t.Fatal(err)
	}
	if next.StatusCode != http.StatusOK {
		t.Fatalf("next reader got %d, want 200", next.StatusCode)
	}
	_ = next.Body.Close()
	waitVideoIdle(t, vs)
}

func TestVideoStreamerKillsProcessGroupOnDisconnect(t *testing.T) {
	vs := &videoStreamer{
		screenW:     1440,
		screenH:     900,
		wait:        100 * time.Millisecond,
		killTimeout: 150 * time.Millisecond,
		command: func(_ *videoRegion) *exec.Cmd {
			// Trap SIGTERM and spawn a background child that also holds fd 3 open
			// so only process-group SIGKILL frees both the parent and child.
			return exec.Command("sh", "-c", `trap '' TERM; printf 'ftyp' >&3; sleep 30 & while :; do sleep 1; done`)
		},
	}
	ctl := httptest.NewServer(newControlHandler("127.0.0.1:1", http.DefaultClient, http.NotFoundHandler(), http.NotFoundHandler(), http.NotFoundHandler(), vs, nil, nil, nil, geo{}, netnsStatus{}, nil, "off"))
	defer ctl.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ctl.URL+"/video", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(resp.Body, buf); err != nil || string(buf) != "ftyp" {
		t.Fatalf("read %q, %v", buf, err)
	}
	cancel()
	_ = resp.Body.Close()

	waitVideoIdle(t, vs)
}

func TestVideoStreamerLeaderExitChildHoldingFD3(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	vs := &videoStreamer{
		screenW:     1440,
		screenH:     900,
		wait:        100 * time.Millisecond,
		killTimeout: 150 * time.Millisecond,
		command: func(_ *videoRegion) *exec.Cmd {
			// Group leader writes initial bytes, spawns a background child that
			// ignores SIGTERM and keeps fd 3 open, then exits immediately.
			return exec.Command("sh", "-c",
				`printf 'ftyp' >&3; sh -c 'trap "" TERM; echo $$ > "$1"; exec sleep 30' _ "$1" & exit 0`,
				"_", pidFile)
		},
	}
	ctl := httptest.NewServer(newControlHandler("127.0.0.1:1", http.DefaultClient, http.NotFoundHandler(), http.NotFoundHandler(), http.NotFoundHandler(), vs, nil, nil, nil, geo{}, netnsStatus{}, nil, "off"))
	defer ctl.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ctl.URL+"/video", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(resp.Body, buf); err != nil || string(buf) != "ftyp" {
		t.Fatalf("read %q, %v", buf, err)
	}

	// Wait for the child to write its PID and for the leader to have exited.
	var childPID int
	deadline := time.Now().Add(3 * time.Second)
	for {
		if b, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
				childPID = pid
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for background child PID")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Let the group leader finish exiting while the client is still connected.
	time.Sleep(50 * time.Millisecond)

	// Disconnect client: ServeHTTP must unblock, free the active reader slot,
	// and SIGKILL the SIGTERM-trapping background child in the process group.
	cancel()
	_ = resp.Body.Close()

	waitVideoIdle(t, vs)

	killDeadline := time.Now().Add(3 * time.Second)
	for {
		err := syscall.Kill(childPID, 0)
		if errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(killDeadline) {
			_ = syscall.Kill(childPID, syscall.SIGKILL)
			t.Fatalf("background child %d still alive after client disconnect", childPID)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
