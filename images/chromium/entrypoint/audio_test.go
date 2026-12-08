package main

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestAudioConfigLockedDown(t *testing.T) {
	dir := "/tmp/browserpier-pulse-1000"
	pa := audioDefaultPA(dir)
	for _, want := range []string{
		"load-module module-null-sink sink_name=browserpier_sink",
		`sink_properties="device.description='Built-in Audio Analog Stereo'"`,
		"format=s16le rate=48000 channels=2",
		"load-module module-native-protocol-unix socket=" + dir + "/native auth-anonymous=0 auth-cookie-enabled=0",
		"set-default-sink browserpier_sink",
	} {
		if !strings.Contains(pa, want) {
			t.Errorf("default.pa missing %q:\n%s", want, pa)
		}
	}
	for _, bad := range []string{
		"module-native-protocol-tcp",
		"module-dbus-protocol",
		"module-x11-",
		"module-suspend-on-idle",
		"module-udev-detect",
		"module-alsa-",
		"auth-anonymous=1",
	} {
		if strings.Contains(pa, bad) {
			t.Errorf("default.pa must not include %q:\n%s", bad, pa)
		}
	}

	dc := audioDaemonConfig()
	for _, want := range []string{
		"default-sample-format = s16le",
		"default-sample-rate = 48000",
		"default-sample-channels = 2",
		"flat-volumes = no",
		"enable-shm = yes",
		"enable-memfd = yes",
	} {
		if !strings.Contains(dc, want) {
			t.Errorf("daemon.conf missing %q:\n%s", want, dc)
		}
	}

	cc := audioClientConfig(dir)
	for _, want := range []string{
		"autospawn = no",
		"default-server = unix:" + dir + "/native",
		"enable-shm = yes",
		"enable-memfd = yes",
	} {
		if !strings.Contains(cc, want) {
			t.Errorf("client.conf missing %q:\n%s", want, cc)
		}
	}

	args := audioArgs(dir)
	for _, want := range []string{
		"-n", "-F", dir + "/default.pa",
		"--daemonize=no",
		"--exit-idle-time=-1",
		"--disallow-exit",
		"--disallow-module-loading",
		"--high-priority=no",
		"--realtime=no",
		"--use-pid-file=no",
	} {
		if !slices.Contains(args, want) {
			t.Errorf("audioArgs missing %q: %v", want, args)
		}
	}

	for _, forbidden := range []string{"/run/browserpier", "/files", "/profile"} {
		if strings.HasPrefix(audioDir(1000), forbidden) {
			t.Errorf("audioDir(1000) = %s is inside %s", audioDir(1000), forbidden)
		}
	}
}

func TestAudioDaemonEnvStripsDisplayAndDBus(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"HOME=/tmp/home",
		"DISPLAY=:99",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/tmp/browserpier-bus-1000/bus",
		"DBUS_SYSTEM_BUS_ADDRESS=unix:path=/run/dbus/system_bus_socket",
		"XDG_RUNTIME_DIR=/run/user/1000",
		"PULSE_SERVER=tcp:1.2.3.4",
		"PULSE_CLIENTCONFIG=/etc/other.conf",
		"PULSE_RUNTIME_PATH=/elsewhere",
	}
	dir := "/tmp/browserpier-pulse-1000"
	got := audioDaemonEnv(base, dir)
	for _, forbidden := range []string{
		"DISPLAY=",
		"DBUS_SESSION_BUS_ADDRESS=",
		"DBUS_SYSTEM_BUS_ADDRESS=",
		"XDG_RUNTIME_DIR=",
		"PULSE_SERVER=",
		"PULSE_CLIENTCONFIG=",
	} {
		if slices.ContainsFunc(got, func(e string) bool { return strings.HasPrefix(e, forbidden) }) {
			t.Errorf("audioDaemonEnv leaked %s: %v", forbidden, got)
		}
	}
	for _, want := range []string{
		"PATH=/usr/bin",
		"HOME=/tmp/home",
		"PULSE_RUNTIME_PATH=" + dir,
		"PULSE_STATE_PATH=" + dir,
		"PULSE_CONFIG_PATH=" + dir,
	} {
		if !slices.Contains(got, want) {
			t.Errorf("audioDaemonEnv missing %q: %v", want, got)
		}
	}
}

func TestChromiumEnvAloneHasAudio(t *testing.T) {
	var none *audioServer
	if none.env() != nil {
		t.Fatal("nil audioServer should have nil env")
	}
	base := []string{"PATH=/usr/bin", "HOME=/tmp/home"}
	audio := &audioServer{dir: "/tmp/browserpier-pulse-1000"}
	env := chromiumEnv(base, nil, nil, audio, false)
	for _, want := range []string{
		"PULSE_SERVER=unix:/tmp/browserpier-pulse-1000/native",
		"PULSE_CLIENTCONFIG=/tmp/browserpier-pulse-1000/client.conf",
	} {
		if !slices.Contains(env, want) {
			t.Errorf("chromiumEnv missing %q: %v", want, env)
		}
	}
	if len(base) != 2 || slices.ContainsFunc(base, func(e string) bool { return strings.HasPrefix(e, "PULSE_") }) {
		t.Fatalf("base env mutated: %v", base)
	}
	if slices.ContainsFunc(chromiumEnv(base, nil, nil, nil, false), func(e string) bool { return strings.HasPrefix(e, "PULSE_") }) {
		t.Fatal("PULSE_* set with nil audioServer")
	}
}

func TestPrepareAudioDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pulse")
	if err := prepareAudioDir(dir, os.Getuid()); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("mode %v, err %v", fi, err)
	}
	// Stale runtime files are cleared on reuse.
	stale := filepath.Join(dir, "native")
	if err := os.WriteFile(stale, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := prepareAudioDir(dir, os.Getuid()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale socket file not removed: %v", err)
	}
	// Wider permissions are refused.
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := prepareAudioDir(dir, os.Getuid()); err == nil {
		t.Fatal("accepted a 0755 audio folder")
	}
	// Symlinks are refused.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	if err := prepareAudioDir(link, os.Getuid()); err == nil {
		t.Fatal("accepted a symlink as the audio folder")
	}
}

func TestIsAudioServiceCmdline(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{
			name: "real audio service",
			raw:  "/usr/lib/chromium/chromium\x00--type=utility\x00--utility-sub-type=audio.mojom.AudioService\x00--service-sandbox-type=audio\x00",
			want: true,
		},
		{
			name: "zygote space-delimited audio service",
			raw:  "/usr/lib/chromium/chromium --type=utility --utility-sub-type=audio.mojom.AudioService --service-sandbox-type=audio\x00",
			want: true,
		},
		{
			name: "missing type=utility",
			raw:  "/usr/lib/chromium/chromium\x00--utility-sub-type=audio.mojom.AudioService\x00",
			want: false,
		},
		{
			name: "network service",
			raw:  "/usr/lib/chromium/chromium\x00--type=utility\x00--utility-sub-type=network.mojom.NetworkService\x00",
			want: false,
		},
		{
			name: "substring suffix mismatch",
			raw:  "/usr/lib/chromium/chromium\x00--type=utility\x00--utility-sub-type=audio.mojom.AudioService2\x00",
			want: false,
		},
		{
			name: "substring prefix mismatch",
			raw:  "/usr/lib/chromium/chromium --x--type=utility --utility-sub-type=audio.mojom.AudioService\x00",
			want: false,
		},
		{
			name: "empty",
			raw:  "",
			want: false,
		},
	}
	for _, tc := range cases {
		if got := isAudioServiceCmdline([]byte(tc.raw)); got != tc.want {
			t.Errorf("%s: got %t, want %t", tc.name, got, tc.want)
		}
	}
}

func writeFakeProc(t *testing.T, root string, pid, ppid int, start uint64, ns, cmdline string) {
	t.Helper()
	pdir := filepath.Join(root, strconv.Itoa(pid))
	if err := os.MkdirAll(filepath.Join(pdir, "ns"), 0o755); err != nil {
		t.Fatal(err)
	}
	// /proc/<pid>/stat: pid (comm) state ppid ... field22(start)
	// f[0]=state, f[1]=ppid, ..., f[19]=starttime (18 zeros between ppid and start).
	stat := fmt.Sprintf("%d (chromium) S %d 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 %d 0\n", pid, ppid, start)
	if err := os.WriteFile(filepath.Join(pdir, "stat"), []byte(stat), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pdir, "cmdline"), []byte(cmdline), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ns, filepath.Join(pdir, "ns", "pid")); err != nil {
		t.Fatal(err)
	}
}

func writeFakePidfd(t *testing.T, root string, fd, pid int) {
	t.Helper()
	dir := filepath.Join(root, "self", "fdinfo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf("pos:\t0\nflags:\t02000002\nPid:\t%d\n", pid)
	if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(fd)), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSignalAudioServicePidfd(t *testing.T) {
	root := t.TempDir()
	const (
		selfPID      = 10
		browserPID   = 100
		zygotePID    = 110
		audioPID     = 200
		nestedPID    = 201
		unrelatedPID = 202
		reusedPID    = 203
		otherPID     = 204
	)
	audioCmd := "/usr/lib/chromium/chromium --type=utility --utility-sub-type=audio.mojom.AudioService --service-sandbox-type=audio\x00"
	netCmd := "/usr/lib/chromium/chromium --type=utility --utility-sub-type=network.mojom.NetworkService\x00"

	writeFakeProc(t, root, selfPID, 1, 10, "pid:[4026531836]", "entrypoint\x00")
	writeFakeProc(t, root, browserPID, selfPID, 500, "pid:[4026531836]", "/usr/lib/chromium/chromium\x00")
	// Non-suid zygote (direct child of browser in the browser's PID namespace).
	writeFakeProc(t, root, zygotePID, browserPID, 510, "pid:[4026531836]", "/usr/lib/chromium/chromium --type=zygote --no-zygote-sandbox\x00")
	// Real sandboxed AudioService forked from the non-suid zygote in the same PID namespace.
	writeFakeProc(t, root, audioPID, zygotePID, 600, "pid:[4026531836]", audioCmd)
	// Nested-namespace renderer spoofing argv (must be skipped by ns/pid check).
	writeFakeProc(t, root, nestedPID, zygotePID, 601, "pid:[4026539999]", audioCmd)
	// Unrelated process under PID 1 spoofing argv (must be skipped by lineage check).
	writeFakeProc(t, root, unrelatedPID, 1, 602, "pid:[4026531836]", audioCmd)
	// Descendant whose pidfd reports exited/reused (-1) before signal (must be skipped).
	writeFakeProc(t, root, reusedPID, zygotePID, 603, "pid:[4026531836]", audioCmd)
	// Non-audio utility child (must be skipped).
	writeFakeProc(t, root, otherPID, browserPID, 604, "pid:[4026531836]", netCmd)

	fdForPID := map[int]int{}
	nextFD := 50
	var signalled []int
	ops := audioSignalOps{
		pidfdOpen: func(pid int) (int, error) {
			fd := nextFD
			nextFD++
			fdForPID[fd] = pid
			if pid == reusedPID {
				writeFakePidfd(t, root, fd, -1)
			} else {
				writeFakePidfd(t, root, fd, pid)
			}
			return fd, nil
		},
		pidfdSend: func(fd int, sig syscall.Signal) error {
			if sig != syscall.SIGTERM {
				t.Errorf("got signal %v, want SIGTERM", sig)
			}
			signalled = append(signalled, fdForPID[fd])
			return nil
		},
		closeFD: func(int) error { return nil },
		killPID: func(int, syscall.Signal) error {
			t.Error("killPID called when pidfd_open succeeded")
			return nil
		},
	}

	got := signalAudioService(procTree{root: root}, audioBrowser{pid: browserPID, start: 500}, selfPID, ops)
	if got != 1 || !slices.Equal(signalled, []int{audioPID}) {
		t.Fatalf("signalled count=%d pids=%v, want 1 [%d]", got, signalled, audioPID)
	}

	// Wrong browser start time must signal nothing.
	signalled = nil
	if got := signalAudioService(procTree{root: root}, audioBrowser{pid: browserPID, start: 999}, selfPID, ops); got != 0 || len(signalled) != 0 {
		t.Fatalf("wrong browser start signalled %d (%v)", got, signalled)
	}
}

func TestSignalAudioServiceENOSYSFallback(t *testing.T) {
	root := t.TempDir()
	const (
		selfPID    = 10
		browserPID = 100
		audioPID   = 200
	)
	audioCmd := "/usr/lib/chromium/chromium\x00--type=utility\x00--utility-sub-type=audio.mojom.AudioService\x00"
	writeFakeProc(t, root, browserPID, selfPID, 500, "pid:[4026531836]", "/usr/lib/chromium/chromium\x00")
	writeFakeProc(t, root, audioPID, browserPID, 600, "pid:[4026531836]", audioCmd)

	var killed []int
	ops := audioSignalOps{
		pidfdOpen: func(int) (int, error) { return -1, syscall.ENOSYS },
		pidfdSend: func(int, syscall.Signal) error { t.Error("pidfdSend called on ENOSYS"); return nil },
		closeFD:   func(int) error { return nil },
		killPID: func(pid int, sig syscall.Signal) error {
			if sig != syscall.SIGTERM {
				t.Errorf("got signal %v, want SIGTERM", sig)
			}
			killed = append(killed, pid)
			return nil
		},
	}
	got := signalAudioService(procTree{root: root}, audioBrowser{pid: browserPID, start: 500}, selfPID, ops)
	if got != 1 || !slices.Equal(killed, []int{audioPID}) {
		t.Fatalf("ENOSYS fallback signalled count=%d pids=%v, want 1 [%d]", got, killed, audioPID)
	}
}

func TestWatchAudioBoundedBackoffAndSignal(t *testing.T) {
	p0, err := spawn(exec.Command("true"))
	if err != nil {
		t.Fatal(err)
	}
	audio := &audioServer{dir: t.TempDir(), proc: p0}

	var restarts, signals atomic.Int32
	restart := func() (*process, error) {
		n := restarts.Add(1)
		if n == 2 {
			return nil, errors.New("transient failure")
		}
		return spawn(exec.Command("true"))
	}
	signal := func() { signals.Add(1) }

	stopping := make(chan struct{})
	backoffs := []time.Duration{5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond}
	done := watchAudioWith(slog.New(slog.NewTextHandler(io.Discard, nil)), audio, restart, signal, backoffs, stopping)

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("watchAudioWith did not stop after exhausting bounded backoffs")
	}
	if got := restarts.Load(); got != 3 {
		t.Fatalf("restarts = %d, want 3", got)
	}
	// Attempt 2 failed, so signal should run for attempts 1 and 3 only.
	if got := signals.Load(); got != 2 {
		t.Fatalf("signals = %d, want 2", got)
	}
}

func TestStopAudioWatchBeforeStopBrowserBeforeAudioStop(t *testing.T) {
	browser, err := spawn(exec.Command("sleep", "30"))
	if err != nil {
		t.Fatal(err)
	}
	audioProc, err := spawn(exec.Command("sleep", "30"))
	if err != nil {
		t.Fatal(err)
	}
	audio := &audioServer{dir: t.TempDir(), proc: audioProc}

	var mu sync.Mutex
	var order []string
	note := func(s string) { mu.Lock(); order = append(order, s); mu.Unlock() }

	var restarted atomic.Bool
	stopping := make(chan struct{})
	watchDone := watchAudioWith(slog.New(slog.NewTextHandler(io.Discard, nil)), audio,
		func() (*process, error) {
			restarted.Store(true)
			return nil, errors.New("must not restart during shutdown")
		},
		func() { note("signal") },
		[]time.Duration{5 * time.Millisecond},
		stopping,
	)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_, _ = fmt.Fprintf(w, `{"webSocketDebuggerUrl":"ws://%s/devtools/browser/x"}`, srv.Listener.Addr())
		default:
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			_, _, _ = conn.Read(r.Context())
			note("Browser.close")
			go func() {
				time.Sleep(100 * time.Millisecond)
				select {
				case <-audioProc.done:
					note("audio gone before browser")
				default:
				}
				_ = browser.cmd.Process.Kill()
				<-browser.done
				note("browser exited")
			}()
			_ = conn.CloseNow()
		}
	}))
	defer srv.Close()

	go func() { <-audioProc.done; note("audio exited") }()

	// Match main.go's exact shutdown sequence:
	// stopAudioWatch -> stopBrowser -> audio.stop.
	close(stopping)
	<-watchDone
	note("watch stopped")
	_ = stopBrowser(browser, http.DefaultClient, srv.Listener.Addr().String(), 5*time.Second, nil, nil)
	audio.stop()
	time.Sleep(100 * time.Millisecond)

	if restarted.Load() {
		t.Fatal("watchAudio restarted PulseAudio after stopping was closed")
	}
	mu.Lock()
	defer mu.Unlock()
	want := "watch stopped, Browser.close, browser exited, audio exited"
	if got := strings.Join(order, ", "); got != want {
		t.Fatalf("shutdown order = %q, want %q", got, want)
	}
}
