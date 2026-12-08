// Command browserpier is the BrowserPier orchestrator: it serves the API,
// the web UI and the MCP endpoint, and starts and stops browser containers.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Oni-giri/browser-pier/internal/api"
	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/blocklist"
	"github.com/Oni-giri/browser-pier/internal/capture"
	"github.com/Oni-giri/browser-pier/internal/config"
	"github.com/Oni-giri/browser-pier/internal/db"
	"github.com/Oni-giri/browser-pier/internal/docker"
	"github.com/Oni-giri/browser-pier/internal/files"
	"github.com/Oni-giri/browser-pier/internal/handoff"
	"github.com/Oni-giri/browser-pier/internal/mcp"
	"github.com/Oni-giri/browser-pier/internal/notify"
	"github.com/Oni-giri/browser-pier/internal/picker"
	"github.com/Oni-giri/browser-pier/internal/recording"
	"github.com/Oni-giri/browser-pier/internal/sessions"
	"github.com/Oni-giri/browser-pier/internal/settings"
	"github.com/Oni-giri/browser-pier/internal/ui"
	"github.com/Oni-giri/browser-pier/internal/vault"
	"github.com/Oni-giri/browser-pier/internal/webrtc"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const shutdownTimeout = 10 * time.Second

func main() {
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	if flag.Arg(0) == "pin" {
		if err := pinCommand(os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "browserpier pin:", err)
			os.Exit(1)
		}
		return
	}
	if flag.Arg(0) == "2fa" {
		if err := twoFACommand(flag.Args()[1:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "browserpier 2fa:", err)
			os.Exit(1)
		}
		return
	}
	if flag.Arg(0) == "token" {
		if err := tokenCommand(flag.Args()[1:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "browserpier token:", err)
			os.Exit(1)
		}
		return
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("exiting", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dataDir, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	privateDir(log, dataDir)
	database, err := db.Open(ctx, filepath.Join(dataDir, "browserpier.db"))
	if err != nil {
		return err
	}
	defer func() { _ = database.Close() }()

	image := cfg.BrowserImage
	if image == "" {
		image = defaultBrowserImage(version)
	}
	instance, err := instanceID(dataDir)
	if err != nil {
		return err
	}
	uid, gid := browserUser(os.Getuid(), os.Getgid())
	dc, err := docker.New(docker.Options{Image: image, UsernsMode: cfg.UsernsMode, Instance: instance,
		AppArmor: cfg.BrowserAppArmor, User: docker.User(uid, gid), Log: log})
	if err != nil {
		return err
	}
	defer func() { _ = dc.Close() }()
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err = dc.Ping(pingCtx)
	cancel()
	if err != nil {
		return fmt.Errorf("can't reach Docker, which BrowserPier needs to start browsers: %w", err)
	}
	hostDataDir, err := dc.HostDataDir(ctx, dataDir, cfg.HostDataDir)
	if err != nil {
		return err
	}
	// It may check the AppArmor profile with the browser image, if it's
	// here already: about a second per profile tried, 30 s at most each,
	// and never a pull (the first browser start does that).
	if err := dc.UseDataDir(ctx, dataDir, hostDataDir); err != nil {
		return err
	}
	mgr, err := sessions.NewManager(database, dc, sessions.Layout{DataDir: dataDir, HostDataDir: hostDataDir, UID: uid, GID: gid}, log)
	if err != nil {
		return err
	}
	defer mgr.Close()
	mgr.SetGeoURL(cfg.GeoIPURL)
	// The ad and tracker lists: what was downloaded before is read now,
	// so browsers block from the first start; downloads happen in the
	// background and never hold a start up.
	lists, err := blocklist.New(filepath.Join(dataDir, "blocklists"), cfg.BlocklistURLs, log)
	if err != nil {
		return err
	}
	if err := lists.Load(); err != nil {
		log.Warn("reading the ad and tracker lists", "err", err)
	}
	go lists.Run(ctx, 10*time.Minute)
	mgr.SetBlocklist(lists.File)
	// The addresses live viewers reach the host at are the host's own.
	mgr.SetHostIPs(cfg.WebRTCIPs)
	prefs := settings.New(database)
	saved, err := prefs.Get(ctx)
	if err != nil {
		return fmt.Errorf("reading settings: %w", err)
	}
	// The environment wins over the web UI's setting, as for the admin password.
	ramPercent := cfg.RAMLimitPercent
	if !cfg.RAMLimitFromEnv && saved.RAMLimitPercent > 0 {
		ramPercent = saved.RAMLimitPercent
	}
	total, memErr := hostMemory()
	if ramPercent > 0 && memErr != nil {
		return fmt.Errorf("reading the host's memory for the memory limit: %w", memErr)
	}
	// With no limit (0), a new browser must still fit in what the host has free.
	mgr.SetMemoryLimit(total*int64(ramPercent)/100, perBrowser)
	if !docker.RemoteDaemon() {
		mgr.SetHostFree(func() (int64, error) { return meminfo("MemAvailable") })
	}
	// Session recordings (PROJ-23): beside profiles/, never inside it,
	// which is mounted into browser containers. The folder appears with
	// the first segment.
	recStore := recording.NewStore(filepath.Join(dataDir, "recordings"), log)
	recStore.SetLimits(saved.RecordingLimits())
	defer recStore.Close()
	recorder := recording.NewRecorder(recStore, mgr.RecordStream, log)
	// Deferred after mgr.Close, so it runs first: segments under way are
	// closed whole before the manager lets go.
	defer recorder.Close()
	mgr.SetRecorder(recorder, recStore)
	go recStore.Run(ctx, time.Hour)
	// Agent sound captures: beside profiles/ and recordings/, never inside
	// profiles/. The folder appears with the first capture.
	capStore := capture.NewStore(filepath.Join(dataDir, "captures"), log)
	capLimits := saved.CaptureLimits()
	capStore.SetLimits(capture.Limits{
		MaxBytes:  capLimits.Cap,
		MinFree:   capLimits.KeepFree,
		Retention: capLimits.Retention,
	})
	defer capStore.Close()
	capturer := capture.NewCapturer(capStore, mgr.CaptureStream, log)
	capturer.SetVideoDialer(mgr.CaptureVideoStream)
	// Deferred after mgr.Close, so it runs first: segments under way are
	// finalized before the manager lets go.
	defer capturer.Close()
	mgr.SetCapturer(capturer, capStore)
	go capStore.Run(ctx, time.Hour)
	go mgr.WatchIdle(ctx, 30*time.Second)
	// The admin's webhook (Settings → Notifications). Its links are built
	// on the public URL or the admin's address for links, never on the
	// address a request used. It sends nothing until a URL is set.
	notifier, err := notify.New(ctx, database, log, notify.Options{PublicURL: cfg.PublicURL, Version: version})
	if err != nil {
		return err
	}
	go notifier.Run(ctx)
	mgr.OnFailed(func(s sessions.Session, how sessions.EndReason) { notifier.BrowserFailed(s.Profile, string(how)) })
	mgr.SetWatchDoorbell(notifier) // watch.fired, for watches set with webhook
	if err := mgr.Reconcile(ctx); err != nil {
		return fmt.Errorf("checking browsers left running: %w", err)
	}

	admin, err := auth.NewAdmin(ctx, database, cfg.AdminPassword, log)
	if err != nil {
		return err
	}
	web := auth.NewWeb(admin, auth.NewTokens(database), log, auth.WebOptions{
		TrustedProxies: cfg.TrustedProxies,
		CookieSecure:   cfg.CookieSecure,
		PublicURL:      cfg.PublicURL,
	})

	fileStore := files.New(mgr.Layout().FilesDir, int64(cfg.FilesLimitMB)<<20, uid, gid)
	go fileStore.Sweep(ctx, func() []string {
		// Every profile, not only running ones: a cap lowered in the
		// settings applies to stopped profiles too.
		all, err := mgr.Profiles().List(ctx)
		if err != nil {
			log.Warn("listing profiles for the files cap", "err", err)
			return nil
		}
		names := make([]string, 0, len(all))
		for _, p := range all {
			names = append(names, p.Name)
		}
		return names
	}, time.Minute, func(profile string, err error) {
		log.Warn("enforcing the files cap", "profile", profile, "err", err)
	})

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	log.Info("starting", "version", version, "listen", ln.Addr().String(), "data_dir", dataDir,
		"host_data_dir", hostDataDir, "browser_image", image)
	agentAPI := api.New(mgr, web, fileStore, log, cfg.PublicURL)
	agentAPI.SetSettings(prefs)
	turn := webrtc.TURN{URLs: cfg.TURNURLs, Secret: cfg.TURNSecret, Username: cfg.TURNUsername, Password: cfg.TURNPassword, PeerIPs: cfg.TURNPeerIPs}
	relay, err := webrtc.New(webrtc.Options{Port: cfg.WebRTCPort, IPs: cfg.WebRTCIPs, TURN: turn}, mgr.LiveStream, log)
	if err != nil {
		return err
	}
	if turn.Enabled() {
		// The URLs only: never the secret or the password.
		log.Info("live views may relay through TURN", "urls", turn.URLs, "expiring_credentials", turn.Secret != "")
	}
	defer func() { _ = relay.Close() }()
	live := webrtc.NewHandler(relay, mgr, web, log)
	handoffs := handoff.New(database, mgr, log)
	handoffs.SetNotifier(notifier)
	// Deferred after mgr.Close and the database's, so it runs before
	// them: its until_url watches (the next start's sweep resumes them),
	// its sweep and the ends under way stop, and are waited for, while
	// the database is still open.
	defer handoffs.Close()
	go handoffs.Sweep(ctx, 15*time.Second)
	agentAPI.SetHandoffs(handoffs)
	// The admin's vault (Settings → Vault): BROWSERPIER_VAULT_* over
	// what Settings saved. It signs in only when first used. Credential
	// approvals fill from it, for tokens whose vault fills are on, looked
	// up again before each fill.
	vaults := vault.NewService(prefs, cfg.Vault, nil, vault.Options{})
	handoffs.SetCredentials(vaults, func(ctx context.Context, id string) (bool, error) {
		t, err := web.Tokens().Get(ctx, id)
		if errors.Is(err, auth.ErrTokenNotFound) {
			return false, nil
		}
		return t.VaultFills, err
	})
	agentAPI.SetVault(vaults)
	// Only now: the watch reads the handoffs the API was just given.
	go agentAPI.WatchRevocations(ctx, 10*time.Second)
	// The person's answer to a page's file chooser, in the live view and
	// on a handoff link (PROJ-181).
	people := picker.New(mgr, fileStore, log)
	app := ui.New(mgr, web, handoffs, prefs, log, ui.Options{
		Vault:           vaults,
		Picker:          people,
		PublicURL:       cfg.PublicURL,
		HostMemory:      total,
		HostFree:        localFree(),
		RAMLimitFromEnv: cfg.RAMLimitFromEnv,
		Version:         version,
		Recordings:      recStore,
		Recorder:        recorder,
		Notify:          notifier,
		SetRAMLimit: func(percent int) {
			if total > 0 {
				mgr.SetMemoryLimit(total*int64(percent)/100, perBrowser)
				log.Info("memory limit changed", "percent", percent)
			}
		},
	})
	handoffWeb := handoff.NewWeb(handoffs, web, live, mgr, log)
	handoffWeb.SetPicker(people)
	err = serve(ctx, ln, newHandler(web, agentAPI, live, handoffWeb, app, log), func() {
		handoffs.Close()
		mgr.CloseWatches()
	}, log)
	if cfg.StopBrowsersOnExit {
		// After serve: no request can start another browser meanwhile.
		stopBrowsers(mgr, log)
	} else {
		stopImports(mgr, log)
	}
	return err
}

// stopImports stops offline cookie import browsers on shutdown even when
// normal browsers are left running across restarts (#127).
func stopImports(mgr *sessions.Manager, log *slog.Logger) {
	n := mgr.ImportingCount()
	if n == 0 {
		return
	}
	log.Info("stopping import browsers before exiting", "browsers", n)
	ctx, cancel := context.WithTimeout(context.Background(), docker.StopTimeout+15*time.Second)
	defer cancel()
	if err := mgr.StopImports(ctx); err != nil {
		log.Error("stopping import browsers", "err", err)
	}
}

// stopBrowsers stops every browser on the way out; each closes gracefully
// within its container's stop timeout, all at once.
func stopBrowsers(mgr *sessions.Manager, log *slog.Logger) {
	n := len(mgr.List()) + mgr.ImportingCount()
	if n == 0 {
		return
	}
	log.Info("stopping every browser before exiting", "browsers", n)
	ctx, cancel := context.WithTimeout(context.Background(), docker.StopTimeout+15*time.Second)
	defer cancel()
	if err := mgr.StopAll(ctx); err != nil {
		log.Error("stopping the browsers", "err", err)
	}
}

// perBrowser is the memory a new browser is expected to need when
// checking it fits under the limit (SPEC §3 plans 1–2 GB each).
const perBrowser = 1 << 30

// hostMemory reads the host's total memory. In a container,
// /proc/meminfo still shows the host's.
func hostMemory() (int64, error) { return meminfo("MemTotal") }

// localFree is hostFree when the browsers run on this kernel. A daemon behind
// DOCKER_HOST may run elsewhere, and this host's free memory says nothing of
// its own.
func localFree() func() int64 {
	if docker.RemoteDaemon() {
		return nil
	}
	return hostFree
}

// hostFree is how much memory the host could give a new process now, other
// apps included; 0 if unknown.
func hostFree() int64 {
	n, _ := meminfo("MemAvailable")
	return n
}

func meminfo(field string) (int64, error) {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, err
	}
	return parseMeminfo(string(b), field)
}

func parseMeminfo(meminfo, field string) (int64, error) {
	for _, line := range strings.Split(meminfo, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == field+":" {
			kb, err := strconv.ParseInt(f[1], 10, 64)
			return kb << 10, err
		}
	}
	return 0, errors.New("no " + field + " in /proc/meminfo")
}

// instanceID is this BrowserPier's ID, made on first start and kept in the
// data dir. Its browser containers carry it, so another BrowserPier on the
// same Docker host never adopts or removes them.
func instanceID(dataDir string) (string, error) {
	path := filepath.Join(dataDir, "instance-id")
	if b, err := os.ReadFile(path); err == nil { //nolint:gosec // our own data dir
		if id := strings.TrimSpace(string(b)); id != "" {
			return id, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	id := hex.EncodeToString(b)
	return id, os.WriteFile(path, []byte(id+"\n"), 0o600)
}

// privateDir makes the data dir its owner's only: it holds the database,
// with proxy credentials, and every profile's logins. A bind mount made
// with a loose umask is tightened; one this user can't chmod is left be.
func privateDir(log *slog.Logger, dir string) {
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm()&0o077 == 0 {
		return
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // a folder: 0700 is its owner only
		log.Warn("the data dir can be read by other users of this machine", "dir", dir, "err", err)
		return
	}
	log.Info("made the data dir private to its owner", "dir", dir)
}

// defaultBrowserImage is the browser image built alongside this version:
// the release's own tag, or edge for anything else.
func defaultBrowserImage(version string) string {
	const repo = "ghcr.io/oni-giri/browser-pier-chromium"
	if releaseRE.MatchString(version) {
		return repo + ":" + strings.TrimPrefix(version, "v")
	}
	return repo + ":edge"
}

var releaseRE = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)

// browserUser is who browser containers run as: the orchestrator's own
// user, so it owns the profile files, except root, as which Chromium won't
// run with its sandbox on.
func browserUser(uid, gid int) (int, int) {
	if uid == 0 {
		return 1000, 1000
	}
	return uid, gid
}

// newHandler is every route. Cross-origin form posts are refused, so a
// page elsewhere can't act with the admin's cookie.
func newHandler(web *auth.Web, agentAPI *api.API, live *webrtc.Handler, handoffs *handoff.Web, app *ui.UI, log *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok\n"))
	})
	web.Register(mux)
	agentAPI.Register(mux)
	// MCP tools call the agent API in-process, through routes of their own.
	apiRoutes := http.NewServeMux()
	agentAPI.Register(apiRoutes)
	mcpServer := mcp.New(apiRoutes, web, log, version)
	mcpServer.SetSecrets(agentAPI.Scrubber) // filled secrets out of tool results (PROJ-125)
	mcpServer.Register(mux)
	if live != nil {
		live.Register(mux)
	}
	if handoffs != nil {
		handoffs.Register(mux)
	}
	if app != nil {
		app.Register(mux)
	}
	return new(http.CrossOriginProtection).Handler(mux)
}

// shutdownGrace gives handlers woken by onShutdown (such as MCP's
// wait_for_handoff over /mcp, whose tool context doesn't follow the HTTP
// request context) a moment to flush their response before remaining
// request contexts are cancelled (#278).
var shutdownGrace = 500 * time.Millisecond

// serve runs the HTTP server on ln until ctx is done, then shuts it down gracefully.
func serve(ctx context.Context, ln net.Listener, h http.Handler, onShutdown func(), log *slog.Logger) error {
	// Every request's context ends as shutdown begins: a long-poll (a
	// handoff's ?wait=, MCP's wait) or an explicit end waiting for a
	// hand-back answers then, rather than outlive the shutdown's time and
	// run on while the handoffs and the database close.
	// The cause tells handlers it is a shutdown, not their client going
	// away, so they still answer it: 503 (handoff.ShuttingDown).
	reqs, endReqs := context.WithCancelCause(context.Background())
	defer endReqs(nil)
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context { return reqs }}
	var shutdownDone chan struct{}
	if onShutdown != nil {
		shutdownDone = make(chan struct{})
		srv.RegisterOnShutdown(func() {
			defer close(shutdownDone)
			onShutdown()
		})
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	// srv.Shutdown closes ln first and starts onShutdown (handoffs.Close)
	// concurrently so long-polling waits (including MCP's wait_for_handoff
	// over /mcp) wake with ErrClosing and flush their error while their
	// HTTP request context is still open for shutdownGrace (#278).
	if onShutdown != nil {
		grace := time.AfterFunc(shutdownGrace, func() { endReqs(handoff.ErrClosing) })
		defer grace.Stop()
	} else {
		endReqs(handoff.ErrClosing)
	}
	sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		return err
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	if shutdownDone != nil {
		<-shutdownDone
	}
	return nil
}
