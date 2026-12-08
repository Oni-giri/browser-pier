package main

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLevelArgsMeasureTheSinkMonitorOnly(t *testing.T) {
	got := strings.Join(levelArgs(), " ")
	for _, want := range []string{"-m", "pulsesrc device=browserpier_sink.monitor", "level interval=200000000 post-messages=true", "fakesink"} {
		if !strings.Contains(got, want) {
			t.Errorf("levelArgs = %q, missing %q", got, want)
		}
	}
	for _, bad := range []string{"ximagesrc", "fdsink", "filesink", "opusenc"} {
		if strings.Contains(got, bad) {
			t.Errorf("levelArgs = %q: it must neither read the screen nor write anything (%q)", got, bad)
		}
	}
	cmd := levelCommand(&audioServer{dir: "/tmp/browserpier-pulse-1000"})
	for _, kv := range cmd.Env {
		if strings.HasPrefix(kv, "DISPLAY=") || strings.HasPrefix(kv, "DBUS_") {
			t.Errorf("levelCommand's environment has %q: only the private audio server is for it", kv)
		}
	}
	if !slices.Contains(cmd.Env, "PULSE_SERVER=unix:/tmp/browserpier-pulse-1000/native") {
		t.Errorf("levelCommand's environment lacks the private audio server: %v", cmd.Env)
	}
}

func TestPeakOf(t *testing.T) {
	for _, c := range []struct {
		line string
		want float64
		ok   bool
	}{
		{`Got message #12 from element "level0" (element): level, endtime=(guint64)400000000, rms=(double){ -53.2 }, peak=(double){ -40.25 }, decay=(double){ -40.25 };`, -40.25, true},
		{`Got message #3 from element "level0" (element): level, rms=(GValueArray)< -60 >, peak=(GValueArray)< -12.5 >, decay=(GValueArray)< -12.5 >;`, -12.5, true},
		{`Got message #4 from element "level0" (element): level, rms=(double){ -inf }, peak=(double){ -inf }, decay=(double){ -inf };`, silentDB, true},
		{`Got message #5 from element "level0" (element): level, peak=(double){ 1.5e-01 };`, 0.15, true},
		{`Setting pipeline to PLAYING ...`, 0, false},
		{`peak=(double){ nan }`, 0, false},
	} {
		got, ok := peakOf(c.line)
		if ok != c.ok || (ok && math.Abs(got-c.want) > 1e-9) {
			t.Errorf("peakOf(%q) = %v, %v; want %v, %v", c.line, got, ok, c.want, c.ok)
		}
	}
}

// fakeLevels prints level messages as gst-launch would, once it plays on
// the sound server's clock, then waits to be ended.
func fakeLevels(peaks ...string) func() *exec.Cmd {
	var script strings.Builder
	script.WriteString("echo 'Setting pipeline to PLAYING ...'; echo 'New clock: GstPulseSrcClock'; ")
	for _, p := range peaks {
		script.WriteString(`echo 'Got message #1 from element "level0" (element): level, peak=(double){ ` + p + ` };'; `)
	}
	script.WriteString("exec sleep 30")
	return func() *exec.Cmd { return exec.Command("sh", "-c", script.String()) }
}

func TestLevelerAnswersTheLoudestPeakAndEndsItsPipeline(t *testing.T) {
	l := &leveler{command: fakeLevels("-70", "-20.5", "-inf")}
	srv := httptest.NewServer(l)
	defer srv.Close()
	began := time.Now()
	resp, err := http.Get(srv.URL + "/audio/level?ms=300")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	var got levelAnswer
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.PeakDB != -20.5 || got.Levels != 3 || !got.Playing {
		t.Fatalf("answer %+v, want peak -20.5 over 3 levels", got)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("the window took %v: its pipeline wasn't ended", took)
	}
	if l.busy.Load() {
		t.Fatal("the leveler is still busy after answering")
	}
}

// The idle null sink's monitor gives no samples: a pipeline that played
// and measured nothing heard silence. One that never played (no sound
// server, no element) says so.
func TestLevelerHeardNothingIsSilent(t *testing.T) {
	l := &leveler{command: fakeLevels()}
	ans, err := l.listen(context.Background(), 250*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if ans.Levels != 0 || ans.PeakDB != silentDB || !ans.Playing {
		t.Fatalf("answer %+v, want silence with no levels, playing", ans)
	}
	l = &leveler{command: func() *exec.Cmd {
		return exec.Command("sh", "-c", "echo 'ERROR: pipeline could not be constructed: no element \"level\".'; exit 1")
	}}
	if ans, err = l.listen(context.Background(), time.Second); err != nil || ans.Playing || ans.Levels != 0 {
		t.Fatalf("a pipeline that never played: %+v, %v", ans, err)
	}
}

func TestLevelerRefusesBadWindowsAndASecondReader(t *testing.T) {
	l := &leveler{command: fakeLevels("-30")}
	for _, q := range []string{"ms=10", "ms=20000", "ms=x"} {
		rec := httptest.NewRecorder()
		l.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/audio/level?"+q, nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", q, rec.Code)
		}
	}
	l.busy.Store(true)
	rec := httptest.NewRecorder()
	l.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/audio/level", nil))
	if rec.Code != http.StatusConflict {
		t.Errorf("a second reader: status %d, want 409", rec.Code)
	}
}

func TestLevelerCancelledEndsAtOnce(t *testing.T) {
	l := &leveler{command: fakeLevels("-30")}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	began := time.Now()
	if _, err := l.listen(ctx, levelMax); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > 3*time.Second {
		t.Fatalf("a cancelled window took %v", took)
	}
}

func TestControlHandlerServesAudioLevel(t *testing.T) {
	l := &leveler{command: fakeLevels("-10")}
	ctl := httptest.NewServer(newControlHandler("127.0.0.1:1", http.NotFoundHandler(), http.NotFoundHandler(), http.NotFoundHandler(), http.NotFoundHandler(), l, nil, nil, geo{}, nil, "off"))
	defer ctl.Close()
	resp, err := http.Get(ctl.URL + "/audio/level?ms=200")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /audio/level: status %d", resp.StatusCode)
	}
}
