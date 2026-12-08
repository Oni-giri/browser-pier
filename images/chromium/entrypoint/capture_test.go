package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAudioStreamArgsAreFixedSpeechOpusInOgg(t *testing.T) {
	args := audioStreamArgs()
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"-q",
		"pulsesrc device=browserpier_sink.monitor",
		"audio/x-raw,rate=48000,channels=1",
		"audioconvert",
		"audioresample",
		"opusenc bitrate=32000 audio-type=voice",
		"oggmux max-delay=200000000 max-page-delay=200000000",
		"fdsink fd=3",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("audio pipeline %q lacks %q", joined, want)
		}
	}
	word := regexp.MustCompile(`^[-a-zA-Z0-9=:/,!_.]+$`)
	for _, a := range args {
		if !word.MatchString(a) {
			t.Errorf("argument %q isn't a fixed word", a)
		}
	}
}

func TestAudioStreamEnvIsolatesPulseOnly(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"HOME=/tmp/home",
		"DISPLAY=:99",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/tmp/browserpier-bus-1000/bus",
		"DBUS_SYSTEM_BUS_ADDRESS=unix:path=/run/dbus/system_bus_socket",
		"DBUS_STARTER_BUS_TYPE=session",
		"XDG_RUNTIME_DIR=/run/user/1000",
		"PULSE_SERVER=tcp:1.2.3.4",
		"PULSE_CLIENTCONFIG=/etc/other.conf",
		"PULSE_RUNTIME_PATH=/elsewhere",
		"PULSE_COOKIE=/tmp/badcookie",
	}
	audio := &audioServer{dir: "/tmp/browserpier-pulse-1000"}
	got := audioStreamEnv(base, audio)

	for _, forbidden := range []string{
		"DISPLAY=",
		"DBUS_",
		"XDG_RUNTIME_DIR=",
		"PULSE_RUNTIME_PATH=",
		"PULSE_COOKIE=",
		"PULSE_SERVER=tcp:1.2.3.4",
		"PULSE_CLIENTCONFIG=/etc/other.conf",
	} {
		for _, kv := range got {
			if strings.HasPrefix(kv, forbidden) {
				t.Errorf("audioStreamEnv leaked %q", kv)
			}
		}
	}

	for _, want := range []string{
		"PATH=/usr/bin",
		"HOME=/tmp/home",
		"PULSE_SERVER=unix:/tmp/browserpier-pulse-1000/native",
		"PULSE_CLIENTCONFIG=/tmp/browserpier-pulse-1000/client.conf",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("audioStreamEnv missing %q in %v", want, got)
		}
	}
}

func waitAudioIdle(t *testing.T, s *audioStreamer) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for s.inUse() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("audio streamer still has %d active reader(s) after 5s", s.inUse())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAudioStreamerOneReaderAndHandoverCap(t *testing.T) {
	as := &audioStreamer{
		wait:        200 * time.Millisecond,
		killTimeout: time.Second,
		command: func() *exec.Cmd {
			return exec.Command("sh", "-c", `printf 'OggS' >&3; exec sleep 30`)
		},
	}
	ctl := httptest.NewServer(newControlHandler("127.0.0.1:1", http.DefaultClient, http.NotFoundHandler(), http.NotFoundHandler(), as, http.NotFoundHandler(), nil, nil, nil, geo{}, netnsStatus{}, nil, "off"))
	defer ctl.Close()

	// 1st normal reader succeeds with audio/ogg.
	r1, err := http.Get(ctl.URL + "/audio")
	if err != nil {
		t.Fatal(err)
	}
	if r1.StatusCode != http.StatusOK {
		t.Fatalf("r1 status = %d, want 200", r1.StatusCode)
	}
	if ct := r1.Header.Get("Content-Type"); ct != "audio/ogg" {
		t.Errorf("Content-Type = %q, want audio/ogg", ct)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(r1.Body, buf); err != nil || string(buf) != "OggS" {
		t.Fatalf("r1 read %q, %v", buf, err)
	}

	// 2nd normal reader is rejected with 409.
	r2, err := http.Get(ctl.URL + "/audio")
	if err != nil {
		t.Fatal(err)
	}
	_ = r2.Body.Close()
	if r2.StatusCode != http.StatusConflict {
		t.Fatalf("second normal reader got %d, want 409", r2.StatusCode)
	}

	// Handover reader succeeds alongside the 1st reader.
	h1, err := http.Get(ctl.URL + "/audio?handover=1")
	if err != nil {
		t.Fatal(err)
	}
	if h1.StatusCode != http.StatusOK {
		t.Fatalf("handover reader got %d, want 200", h1.StatusCode)
	}
	if _, err := io.ReadFull(h1.Body, buf); err != nil || string(buf) != "OggS" {
		t.Fatalf("h1 read %q, %v", buf, err)
	}
	if got := as.inUse(); got != 2 {
		t.Fatalf("inUse() = %d, want 2", got)
	}

	// 3rd reader (both handover=1 and normal) gets 409 immediately.
	for _, path := range []string{"/audio?handover=1", "/audio"} {
		start := time.Now()
		r3, err := http.Get(ctl.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = r3.Body.Close()
		if r3.StatusCode != http.StatusConflict {
			t.Fatalf("3rd reader (%s) got %d, want 409", path, r3.StatusCode)
		}
		if elapsed := time.Since(start); elapsed >= as.wait {
			t.Errorf("3rd reader (%s) waited %s, want immediate 409", path, elapsed)
		}
	}

	// Close r1: h1 keeps running, so a normal reader is still refused.
	_ = r1.Body.Close()
	deadline := time.Now().Add(5 * time.Second)
	for as.inUse() != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("inUse() = %d after closing r1, want 1", as.inUse())
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Close h1 as a new normal reader arrives: it waits briefly and succeeds.
	_ = h1.Body.Close()
	next, err := http.Get(ctl.URL + "/audio")
	if err != nil {
		t.Fatal(err)
	}
	if next.StatusCode != http.StatusOK {
		t.Fatalf("next reader after close got %d, want 200", next.StatusCode)
	}
	_ = next.Body.Close()
	waitAudioIdle(t, as)
}

func TestAudioStreamerKillsLingeringPipelineOnDisconnect(t *testing.T) {
	as := &audioStreamer{
		wait:        100 * time.Millisecond,
		killTimeout: 150 * time.Millisecond,
		command: func() *exec.Cmd {
			// Trap SIGTERM so SIGKILL fallback must terminate it.
			return exec.Command("sh", "-c", `trap '' TERM; printf 'OggS' >&3; while :; do sleep 1; done`)
		},
	}
	ctl := httptest.NewServer(newControlHandler("127.0.0.1:1", http.DefaultClient, http.NotFoundHandler(), http.NotFoundHandler(), as, http.NotFoundHandler(), nil, nil, nil, geo{}, netnsStatus{}, nil, "off"))
	defer ctl.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ctl.URL+"/audio", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(resp.Body, buf); err != nil || string(buf) != "OggS" {
		t.Fatalf("read %q, %v", buf, err)
	}
	cancel()
	_ = resp.Body.Close()

	waitAudioIdle(t, as)
}
