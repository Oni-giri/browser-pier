package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The browser container's private audio server: one locked-down PulseAudio
// daemon with a single null sink (browserpier_sink) and a Unix path socket in
// a 0700 folder of the browser's uid under /tmp, outside /run/browserpier,
// /files and /profile. It has no D-Bus, no X11, no network listener, no host
// audio device and no runtime module loading (--disallow-module-loading).
//
// Chromium is pointed at it through PULSE_SERVER and PULSE_CLIENTCONFIG in
// chromiumEnv only, never globally. Unlike the session bus (which is a
// security boundary for the file chooser portal), PulseAudio exiting at run
// time does not abort Chromium: watchAudio restarts it with bounded backoff
// and signals Chromium's audio.mojom.AudioService child (via pidfd) so
// Chromium respawns a fresh sandboxed audio service connected to the new
// socket without losing tabs or logins.

const (
	audioSinkName        = "browserpier_sink"
	audioSinkDescription = "Built-in Audio Analog Stereo"

	// Linux asm-generic syscall numbers (identical on amd64, arm64 and all
	// Linux architectures since 5.1). Both are allowed by seccomp.json.
	sysPidfdSendSignal = 424
	sysPidfdOpen       = 434
)

// audioRestartBackoffs bounds how many times watchAudio restarts a crashed
// PulseAudio daemon in one session (3 attempts: 250 ms, 1 s, 4 s).
var audioRestartBackoffs = []time.Duration{
	250 * time.Millisecond,
	1 * time.Second,
	4 * time.Second,
}

type audioServer struct {
	dir  string
	mu   sync.Mutex
	proc *process
}

// audioBrowser identifies the Chromium browser process started by the
// entrypoint, paired with its /proc/<pid>/stat start time so PID reuse can
// never match another process.
type audioBrowser struct {
	pid   int
	start uint64
}

func audioDir(uid int) string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("browserpier-pulse-%d", uid))
}

func audioSocket(dir string) string     { return filepath.Join(dir, "native") }
func audioScript(dir string) string     { return filepath.Join(dir, "default.pa") }
func audioDaemonConf(dir string) string { return filepath.Join(dir, "daemon.conf") }
func audioClientConf(dir string) string { return filepath.Join(dir, "client.conf") }

func audioDefaultPA(dir string) string {
	return fmt.Sprintf(
		"load-module module-null-sink sink_name=%s sink_properties=\"device.description='%s'\" format=s16le rate=48000 channels=2\n"+
			"load-module module-native-protocol-unix socket=%s auth-anonymous=0 auth-cookie-enabled=0\n"+
			"set-default-sink %s\n",
		audioSinkName, audioSinkDescription, audioSocket(dir), audioSinkName,
	)
}

func audioDaemonConfig() string {
	return "default-sample-format = s16le\n" +
		"default-sample-rate = 48000\n" +
		"default-sample-channels = 2\n" +
		"flat-volumes = no\n" +
		"enable-shm = yes\n" +
		"enable-memfd = yes\n"
}

func audioClientConfig(dir string) string {
	return fmt.Sprintf(
		"autospawn = no\n"+
			"default-server = unix:%s\n"+
			"enable-shm = yes\n"+
			"enable-memfd = yes\n",
		audioSocket(dir),
	)
}

func audioArgs(dir string) []string {
	return []string{
		"-n",
		"-F", audioScript(dir),
		"--daemonize=no",
		"--exit-idle-time=-1",
		"--disallow-exit",
		"--disallow-module-loading",
		"--high-priority=no",
		"--realtime=no",
		"--use-pid-file=no",
		"--log-target=stderr",
		"--log-level=warning",
	}
}

// audioDaemonEnv is PulseAudio's environment: the entrypoint's base with
// DISPLAY, D-Bus, XDG_RUNTIME_DIR and any inherited PULSE_* variables
// stripped, and PulseAudio's runtime/state/config paths pointed at dir.
func audioDaemonEnv(base []string, dir string) []string {
	env := make([]string, 0, len(base)+3)
	for _, kv := range base {
		name, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch name {
		case "DISPLAY", "DBUS_SESSION_BUS_ADDRESS", "DBUS_SYSTEM_BUS_ADDRESS", "XDG_RUNTIME_DIR",
			"PULSE_SERVER", "PULSE_CLIENTCONFIG", "PULSE_RUNTIME_PATH", "PULSE_STATE_PATH", "PULSE_CONFIG_PATH":
			continue
		}
		env = append(env, kv)
	}
	return append(env,
		"PULSE_RUNTIME_PATH="+dir,
		"PULSE_STATE_PATH="+dir,
		"PULSE_CONFIG_PATH="+dir,
	)
}

// prepareAudioDir creates dir with mode 0700 owned by uid and removes stale
// runtime files. A pre-existing path that is a symlink, wrong owner or wider
// mode is refused so nothing else can reach the socket.
func prepareAudioDir(dir string, uid int) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("audio folder: %w", err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("audio folder: %w", err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.IsDir() || !ok || int(st.Uid) != uid || fi.Mode().Perm() != 0o700 {
		return fmt.Errorf("audio folder %s: want a 0700 folder of uid %d, found %s", dir, uid, fi.Mode())
	}
	for _, name := range []string{"native", "default.pa", "daemon.conf", "client.conf", "pid"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("audio folder: %w", err)
		}
	}
	return nil
}

func spawnAudioDaemon(ctx context.Context, dir string) (*process, error) {
	if err := os.Remove(audioSocket(dir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("remove stale audio socket: %w", err)
	}
	cmd := exec.Command("pulseaudio", audioArgs(dir)...)
	cmd.Env = audioDaemonEnv(os.Environ(), dir)
	p, err := spawn(cmd)
	if err != nil {
		return nil, fmt.Errorf("start PulseAudio: %w", err)
	}
	if err := waitFor(ctx, p, 10*time.Second, func() bool {
		fi, err := os.Stat(audioSocket(dir))
		return err == nil && fi.Mode()&os.ModeSocket != 0
	}); err != nil {
		p.stop(syscall.SIGTERM, 5*time.Second)
		return nil, fmt.Errorf("PulseAudio: %w", err)
	}
	return p, nil
}

// startAudio prepares the private PulseAudio folder, writes its locked-down
// configs, starts the daemon and waits until its Unix socket accepts clients.
func startAudio(ctx context.Context, uid int) (*audioServer, error) {
	dir := audioDir(uid)
	if err := prepareAudioDir(dir, uid); err != nil {
		return nil, err
	}
	files := []struct {
		path    string
		content string
	}{
		{audioScript(dir), audioDefaultPA(dir)},
		{audioDaemonConf(dir), audioDaemonConfig()},
		{audioClientConf(dir), audioClientConfig(dir)},
	}
	for _, f := range files {
		if err := os.WriteFile(f.path, []byte(f.content), 0o600); err != nil {
			return nil, fmt.Errorf("audio config %s: %w", filepath.Base(f.path), err)
		}
	}
	p, err := spawnAudioDaemon(ctx, dir)
	if err != nil {
		return nil, err
	}
	return &audioServer{dir: dir, proc: p}, nil
}

// env returns the PulseAudio client environment variables for Chromium (and
// nothing else), or nil if no audio server is running.
func (a *audioServer) env() []string {
	if a == nil {
		return nil
	}
	return []string{
		"PULSE_SERVER=unix:" + audioSocket(a.dir),
		"PULSE_CLIENTCONFIG=" + audioClientConf(a.dir),
	}
}

func (a *audioServer) current() *process {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.proc
}

func (a *audioServer) setProc(p *process) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.proc = p
}

// stop stops the running PulseAudio daemon; safe to call more than once and on
// a nil server.
func (a *audioServer) stop() {
	p := a.current()
	if p == nil {
		return
	}
	select {
	case <-p.done:
		return
	default:
	}
	p.stop(syscall.SIGTERM, 5*time.Second)
}

// watchAudio supervises PulseAudio while Chromium runs. If PulseAudio exits
// unexpectedly before stopping is closed, it restarts PulseAudio with bounded
// backoff and signals Chromium's audio.mojom.AudioService child so Chromium
// respawns a fresh sandboxed audio service connected to the new socket. If
// PulseAudio exhausts its restart budget, Chromium keeps running without sound
// so logins and tabs are preserved. The returned channel closes when the
// supervisor has exited; close stopping and wait on it before stopBrowser.
func watchAudio(ctx context.Context, log *slog.Logger, a *audioServer, browser audioBrowser, stopping <-chan struct{}) <-chan struct{} {
	restart := func() (*process, error) {
		rctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stopDone := make(chan struct{})
		go func() {
			select {
			case <-stopping:
				cancel()
			case <-stopDone:
			}
		}()
		defer close(stopDone)
		return spawnAudioDaemon(rctx, a.dir)
	}
	signal := func() {
		if n := signalAudioService(procTree{root: "/proc"}, browser, os.Getpid(), defaultAudioSignalOps()); n > 0 {
			log.Info("signalled Chromium AudioService to reconnect after PulseAudio restart", "count", n)
		}
	}
	return watchAudioWith(log, a, restart, signal, audioRestartBackoffs, stopping)
}

func watchAudioWith(log *slog.Logger, a *audioServer, restart func() (*process, error), signal func(), backoffs []time.Duration, stopping <-chan struct{}) <-chan struct{} {
	over := make(chan struct{})
	go func() {
		defer close(over)
		if a == nil {
			return
		}
		restarts := 0
		for {
			p := a.current()
			if p == nil {
				return
			}
			select {
			case <-stopping:
				return
			case <-p.done:
			}
			select {
			case <-stopping:
				return
			default:
			}
			if restarts >= len(backoffs) {
				log.Warn("PulseAudio exited; restart limit reached, browser carries on without sound", "status", describe(p.status), "restarts", restarts)
				return
			}
			delay := backoffs[restarts]
			restarts++
			log.Warn("PulseAudio exited; restarting", "status", describe(p.status), "attempt", restarts, "backoff", delay)
			timer := time.NewTimer(delay)
			select {
			case <-stopping:
				timer.Stop()
				return
			case <-timer.C:
			}
			next, err := restart()
			if err != nil {
				select {
				case <-stopping:
					return
				default:
				}
				log.Warn("PulseAudio restart failed", "attempt", restarts, "err", err)
				if restarts >= len(backoffs) {
					log.Warn("PulseAudio restart limit reached; browser carries on without sound", "restarts", restarts)
					return
				}
				continue
			}
			select {
			case <-stopping:
				next.stop(syscall.SIGTERM, 5*time.Second)
				return
			default:
			}
			a.setProc(next)
			if signal != nil {
				signal()
			}
		}
	}()
	return over
}

type audioSignalOps struct {
	pidfdOpen func(pid int) (int, error)
	pidfdSend func(fd int, sig syscall.Signal) error
	closeFD   func(fd int) error
	killPID   func(pid int, sig syscall.Signal) error
}

func defaultAudioSignalOps() audioSignalOps {
	return audioSignalOps{
		pidfdOpen: func(pid int) (int, error) {
			r1, _, errno := syscall.Syscall(sysPidfdOpen, uintptr(pid), 0, 0)
			if errno != 0 {
				return -1, errno
			}
			return int(r1), nil
		},
		pidfdSend: func(fd int, sig syscall.Signal) error {
			_, _, errno := syscall.Syscall6(sysPidfdSendSignal, uintptr(fd), uintptr(sig), 0, 0, 0, 0)
			if errno != 0 {
				return errno
			}
			return nil
		},
		closeFD: syscall.Close,
		killPID: syscall.Kill,
	}
}

// isAudioServiceCmdline reports whether a raw /proc/<pid>/cmdline buffer
// carries exact tokens for Chromium's AudioService utility. Chromium's zygote
// rewrites child cmdlines with spaces via SetProcessTitleFromCommandLine, so
// tokens may be separated by either NUL bytes or spaces.
func isAudioServiceCmdline(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	var hasUtility, hasAudio bool
	for _, tok := range bytes.FieldsFunc(raw, func(r rune) bool { return r == 0 || r == ' ' }) {
		switch string(tok) {
		case "--type=utility":
			hasUtility = true
		case "--utility-sub-type=audio.mojom.AudioService":
			hasAudio = true
		}
	}
	return hasUtility && hasAudio
}

// signalAudioService sends SIGTERM to Chromium's audio.mojom.AudioService
// descendant in the same PID namespace as browser so Chromium respawns it
// connected to a restarted PulseAudio daemon. Under AudioServiceSandbox,
// AudioService is forked from Chromium's non-suid zygote (depth 2 under
// browser) in the browser's own PID namespace, whereas renderers run in nested
// PID namespaces and are excluded by the ns/pid check. It opens a pidfd before
// inspecting /proc/<pid> and re-checks the pidfd before signalling so PID
// reuse cannot hit another process; on kernels without pidfd_open (ENOSYS) it
// brackets the check with /proc/<pid>/stat start times instead.
func signalAudioService(t procTree, browser audioBrowser, selfPID int, ops audioSignalOps) int {
	if browser.pid <= 0 {
		return 0
	}
	if _, bStart, err := t.stat(browser.pid); err != nil || bStart != browser.start {
		return 0
	}
	browserNS, err := os.Readlink(filepath.Join(t.root, strconv.Itoa(browser.pid), "ns", "pid"))
	if err != nil {
		return 0
	}
	entries, err := os.ReadDir(t.root)
	if err != nil {
		return 0
	}
	signalled := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 || pid == selfPID || pid == browser.pid {
			continue
		}
		if signalOneAudioService(t, pid, browser, browserNS, ops) {
			signalled++
		}
	}
	return signalled
}

func signalOneAudioService(t procTree, pid int, browser audioBrowser, browserNS string, ops audioSignalOps) bool {
	fd, err := ops.pidfdOpen(pid)
	usePidfd := err == nil
	if usePidfd {
		defer func() { _ = ops.closeFD(fd) }()
	} else if !errors.Is(err, syscall.ENOSYS) {
		return false
	}

	var start0 uint64
	if !usePidfd {
		_, s0, err := t.stat(pid)
		if err != nil {
			return false
		}
		start0 = s0
	}

	cmdb, err := os.ReadFile(filepath.Join(t.root, strconv.Itoa(pid), "cmdline"))
	if err != nil || !isAudioServiceCmdline(cmdb) {
		return false
	}
	ns, err := os.Readlink(filepath.Join(t.root, strconv.Itoa(pid), "ns", "pid"))
	if err != nil || ns != browserNS {
		return false
	}
	ok, err := t.descends(pid, browser.pid)
	if err != nil || !ok {
		return false
	}
	if _, bStart, err := t.stat(browser.pid); err != nil || bStart != browser.start {
		return false
	}

	if usePidfd {
		got, err := t.pidfdPid(fd)
		if err != nil || got != pid {
			return false
		}
		return ops.pidfdSend(fd, syscall.SIGTERM) == nil
	}
	if _, start2, err := t.stat(pid); err != nil || start2 != start0 {
		return false
	}
	return ops.killPID(pid, syscall.SIGTERM) == nil
}
