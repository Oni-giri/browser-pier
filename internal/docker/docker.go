// Package docker wraps the Docker SDK: it starts and stops browser
// containers, only ever from BrowserPier's own browser image.
package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"

	"github.com/Oni-giri/browser-pier/images/chromium"
	"github.com/Oni-giri/browser-pier/internal/docker/memusage"
)

// Labels on every browser container.
const (
	LabelManaged = "io.browserpier.managed"
	LabelProfile = "io.browserpier.profile"
	LabelSession = "io.browserpier.session"
	// LabelInstance names the BrowserPier (one data dir) that started the
	// container, so two of them on one Docker host leave each other's
	// browsers alone.
	LabelInstance = "io.browserpier.instance"
	// LabelSpec is the version of the container definition (Spec) a
	// container was created with.
	LabelSpec = "io.browserpier.spec"
)

// Spec versions browserConfig. It goes up when a browser running under the
// previous definition mustn't be picked up after an update, so the
// orchestrator stops it instead: 2 sends every page connection through the
// egress filter (PROJ-26); 3 starts a window manager with a taskbar and
// sizes Chromium's window above it (PROJ-29); 4 reopens the last tabs and
// keeps session-only cookies (RestoreOnStartup, PROJ-112), moves Visual
// input at a hand's pace (PROJ-113), and blocks the ad and tracker list
// in the egress forwarder, with BROWSERPIER_BLOCK_ADS and /proxy/exempt
// (PROJ-119): the orchestrator relies on all three; 5 adds xclip and the
// entrypoint's /input/clipboard and /input/paste, which the orchestrator
// calls to empty the clipboard when a person's control ends (PROJ-194);
// 6 adds the entrypoint's /record pipeline, which the recorder reads
// (PROJ-23); 7 answers pages' file choosers through the container's
// portal, with no GTK dialog left (PROJ-152, PROJ-181): a browser from
// before it would keep the dialog, which can hand a page any file in the
// container (PROJ-183); 8 adds the entrypoint's /input/live-type, which
// the live view's Type button calls, so a person's typing doesn't wait
// for an agent's shortcut gap (PROJ-151), and /input/open, which the open
// action calls (PROJ-164): a browser from before either answers them 404;
// 9 turns address-bar search suggestions off by managed policy
// (PROJ-191): a browser from an older image would keep sending what is
// typed into the address bar to the search engine; 10 runs Visual-mode
// browsers with Chromium's accessibility on the session bus and the
// entrypoint's /tree reader, and tells the container its mode
// (BROWSERPIER_MODE), which visual_snapshot and click by ref rely on
// (PROJ-150); 11 types characters the keyboard map lacks by binding them
// to spare keys for the whole call, so none is dropped (PROJ-195); 12
// fences a person's takeover as it ends (X-BrowserPier-Takeover,
// X-BrowserPier-Fence): the orchestrator lets agents back in only once
// the browser answers 200 with the fence, having refused whatever of
// that takeover is still on its way and run the live input it had
// queued; each cleanup (the lift, the clipboard's emptying) names its
// takeover, leaving a later one alone (PROJ-196); 13 caps restored tabs at
// graceful stop to the 5 most recently active ones (#210); 14 adds
// BROWSERPIER_NO_NETWORK so offline cookie import containers refuse all
// egress and skip the location lookup (#127); 15 reads the screen as a
// small grid (GET /grid) for an agent's screen watches, and has /tree say,
// when asked, whether it read the whole of one document, for its text
// watches (PROJ-214): an older one answers neither, so those watches would
// never fire; 16 adds a locked-down per-container PulseAudio null sink and
// enables Chromium's AudioServiceSandbox so every browser has sound output
// under Chromium's audio seccomp sandbox; 17 adds the entrypoint's GET /audio
// endpoint for streaming the null sink's monitor as Opus in Ogg; 18 adds the
// entrypoint's GET /video endpoint for streaming H.264 video with mono Opus
// audio in fragmented MP4 (whole screen or cropped region); 19 adds the
// entrypoint's GET /audio/level, which sound and silent watches read: an
// older one answers 404, so those watches would never fire; 20 turns off,
// by managed policy, Chromium's network time query at start and its captive
// portal check on a certificate error: a browser from an older image would
// keep asking Google for both on its own; 21 runs Chromium in a user and
// network namespace of its own with no route out, so a compromised
// browser process can't reach the container's network, and widens the
// sandbox check to that nested shape: a browser from an older image would
// keep Chromium on the container's network; 22 adds the entrypoint's
// POST /input/secret, which types a vault fill's value read from xdotool's
// stdin (Visual mode): an older one answers 404, so no fill could type;
// 23 has POST /input/secret bind the value's characters the keyboard map
// lacks to spare keys before xdotool types them, as /input/type does: an
// older one leaves xdotool to bind each for its press alone, and a busy
// machine dropped some.
const Spec = "23"

const (
	// StopTimeout is how long a browser container gets to stop before Docker
	// kills it. The entrypoint gives Chromium 20 s of it to close.
	StopTimeout = 30 * time.Second
	// shmSize is /dev/shm in the container; the image falls back to slower
	// shared memory below 512 MiB.
	shmSize = 1 << 30
)

// BrowserSpec is what varies between browser containers. Everything else,
// the image included, is fixed by Client.
type BrowserSpec struct {
	Name    string // container name
	Profile string
	Session string
	// ProfileDir and ControlDir are host paths, as the Docker daemon sees them.
	ProfileDir string // Chromium's user data dir
	ControlDir string // holds the control socket; shared with no other container
	FilesDir   string // downloads and uploads
	User       string // uid:gid to run as
	Screen     string // WIDTHxHEIGHT
	// MountCheck is the value the orchestrator wrote to the marker file in
	// both folders; the entrypoint refuses to start if it doesn't find it.
	MountCheck string
	// Env adds BROWSERPIER_* settings for the entrypoint (location and so on).
	Env []string
	// VaultPolicy is the host path of the policy turning off Chromium's
	// password manager (VaultPolicyPath under the data dir), mounted
	// read-only at VaultPolicyTarget, for a profile with a vault login;
	// "" for none.
	VaultPolicy string
}

// The managed policy a browser gets when its profile has a login in the
// vault: Chromium's password manager off, so it neither offers the
// passwords saved in the profile nor saves the ones BrowserPier fills.
const (
	// VaultPolicyPath is the policy's file, under the data dir: in a
	// folder of BrowserPier's own, never mounted whole into a browser.
	VaultPolicyPath = "policies/browserpier-vault.json"
	// VaultPolicyTarget is where it is mounted, read-only, beside the
	// image's own policies.
	VaultPolicyTarget = "/etc/chromium/policies/managed/browserpier-vault.json"
)

// VaultPolicyJSON is the policy file's content.
var VaultPolicyJSON = []byte(`{"PasswordManagerEnabled": false}` + "\n")

// Container is a browser container as Docker lists it.
type Container struct {
	ID      string
	Name    string
	Profile string
	Session string
	State   string // Docker's state: created, running, exited, ...
	Spec    string // the definition's version (LabelSpec); "" before there was one
}

// Client starts browser containers from one image.
type Client struct {
	api     *client.Client
	image   string
	seccomp string // the profile JSON, compact
	// seccompOpt is the security option that applies it: the JSON itself
	// for Docker, a host path for Podman (see UseDataDir).
	seccompOpt string
	apparmor   string       // the profile asked for (Options.AppArmor)
	plan       appArmorPlan // how to choose one (see planAppArmor)
	// apparmorMu guards the choice, which a browser start may make again
	// while it isn't settled (see selectAppArmor).
	apparmorMu sync.Mutex
	// apparmorOpt sets new containers' AppArmor profile, or is empty for
	// the daemon's default.
	apparmorOpt     string
	apparmorSettled bool
	apparmorNote    AppArmorNote // the last one logged
	userns          string
	user            string // uid:gid browsers run as, and the sandbox check
	instance        string
	// hostDataDir is the data dir as the daemon sees it, set by
	// UseDataDir: the create guard checks browsers' mounts against it.
	hostDataDir string
	log         *slog.Logger
	// proxyTestMu is held by the one proxy test running (TestProxy).
	proxyTestMu sync.Mutex
}

// Options configure a Client.
type Options struct {
	Image string // the browser image every container starts from
	// UsernsMode is the containers' user namespace mode. Rootless Podman
	// needs "keep-id" so the browser's uid matches the orchestrator's on
	// the profile folders; Docker needs nothing.
	UsernsMode string
	// Instance identifies this BrowserPier among others on the same
	// Docker host; it only sees and removes its own containers.
	Instance string
	// AppArmor names the containers' AppArmor profile. Empty means one is
	// chosen to suit the host (see planAppArmor).
	AppArmor string
	// User is the uid:gid browsers run as; the sandbox check runs as it
	// too. Required, numeric, and not root: the create guard refuses any
	// other.
	User string
	// Log gets what's worth saying about the AppArmor choice, and what
	// the daemon reports that isn't an error for the caller (see Stop).
	// Nil discards it.
	Log *slog.Logger
}

// New connects to the Docker daemon named by the usual DOCKER_* variables.
func New(o Options) (*Client, error) {
	image := o.Image
	if image == "" {
		return nil, errors.New("no browser image set")
	}
	if o.Instance == "" {
		return nil, errors.New("no instance ID set")
	}
	// What the create guard would refuse at every browser start, refused
	// now instead.
	if p := userProblem(o.User); p != "" {
		return nil, fmt.Errorf("the browsers' user must be a numeric uid:gid other than root, each part below 2^32; %q %s", o.User, p)
	}
	if !ValidUsernsMode(o.UsernsMode) {
		return nil, fmt.Errorf("the user namespace mode must be unset or keep-id (with uid, gid or size), got %q", o.UsernsMode)
	}
	var seccomp bytes.Buffer
	if err := json.Compact(&seccomp, chromium.SeccompProfile); err != nil {
		return nil, fmt.Errorf("embedded seccomp profile: %w", err)
	}
	api, err := client.New(client.FromEnv)
	if err != nil {
		return nil, err
	}
	log := o.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Client{api: api, image: image, seccomp: seccomp.String(), seccompOpt: "seccomp=" + seccomp.String(),
		apparmor: o.AppArmor, userns: o.UsernsMode, user: o.User, instance: o.Instance, log: log}, nil
}

// UseDataDir finishes setting up against the daemon, given the data dir as
// this process and as the daemon see it. Podman's Docker API takes the
// seccomp profile as a path rather than inline, so for Podman the profile
// is written into the data dir and passed by its host path. It then picks
// the browser containers' AppArmor profile, which may take starting a
// short-lived container to check (see planAppArmor). It doesn't pull the
// browser image for that: without it, the first browser start chooses.
func (c *Client) UseDataDir(ctx context.Context, dataDir, hostDataDir string) error {
	if !filepath.IsAbs(hostDataDir) {
		return fmt.Errorf("the data dir's path on the Docker host must be absolute, got %q", hostDataDir)
	}
	c.hostDataDir = filepath.Clean(hostDataDir)
	info, err := c.api.Info(ctx, client.InfoOptions{})
	if err != nil {
		return err
	}
	v, err := c.api.ServerVersion(ctx, client.ServerVersionOptions{})
	if err != nil {
		return err
	}
	if isPodman(v.Components) {
		if err := c.writeSeccomp(dataDir, hostDataDir); err != nil {
			return err
		}
	}
	// A proxy test cut short by a killed orchestrator left its container.
	if err := c.RemoveProxyTest(ctx); err != nil {
		c.log.Warn("removing a proxy test's leftover container", "err", err)
	}
	c.apparmorMu.Lock()
	defer c.apparmorMu.Unlock()
	c.plan = planAppArmor(info.Info.SecurityOptions, c.apparmor, ubuntuUsernsRestriction())
	c.selectAppArmor(ctx, false)
	return nil
}

func (c *Client) writeSeccomp(dataDir, hostDataDir string) error {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := root.WriteFile("seccomp.json.tmp", []byte(c.seccomp), 0o644); err != nil {
		return err
	}
	if err := root.Rename("seccomp.json.tmp", "seccomp.json"); err != nil {
		return err
	}
	c.seccompOpt = "seccomp=" + filepath.Join(hostDataDir, "seccomp.json")
	return nil
}

func isPodman(components []system.ComponentVersion) bool {
	for _, comp := range components {
		if strings.Contains(comp.Name, "Podman") {
			return true
		}
	}
	return false
}

func (c *Client) Close() error { return c.api.Close() }

// Image is the browser image every container starts from.
func (c *Client) Image() string { return c.image }

// Ping checks the daemon answers.
func (c *Client) Ping(ctx context.Context) error {
	_, err := c.api.Ping(ctx, client.PingOptions{})
	return err
}

// Create creates a browser container, pulling the image first if Docker
// doesn't have it.
func (c *Client) Create(ctx context.Context, spec BrowserSpec) (string, error) {
	// The body under the current AppArmor option goes through the guard
	// first: choosing the option may pull the image, while the choice
	// isn't settled, and a body the guard refuses mustn't get that far.
	// The option chosen next is one the plan allows too, so a refusal here
	// is about the body, not the option.
	c.apparmorMu.Lock()
	current := c.apparmorOpt
	c.apparmorMu.Unlock()
	if err := c.guardCreate(kindBrowser, c.browserCreateOptions(current, spec)); err != nil {
		return "", err
	}
	opts := c.browserCreateOptions(c.appArmorForCreate(ctx), spec)
	// Both attempts go through the guard; a refusal isn't NotFound, so it
	// never leads to a pull.
	res, err := c.create(ctx, kindBrowser, opts)
	if cerrdefs.IsNotFound(err) {
		if err := c.pull(ctx); err != nil {
			return "", err
		}
		res, err = c.create(ctx, kindBrowser, opts)
	}
	if err != nil {
		return "", err
	}
	return res.ID, nil
}

// browserCreateOptions is the body Create sends for spec, under the
// AppArmor option opt.
func (c *Client) browserCreateOptions(opt string, spec BrowserSpec) client.ContainerCreateOptions {
	cfg, host := browserConfig(c.image, c.seccompOpt, opt, spec)
	cfg.Labels[LabelInstance] = c.instance
	cfg.Labels[LabelSpec] = specLabel(opt)
	host.UsernsMode = container.UsernsMode(c.userns)
	return client.ContainerCreateOptions{Name: spec.Name, Config: cfg, HostConfig: host}
}

func (c *Client) pull(ctx context.Context) error {
	resp, err := c.api.ImagePull(ctx, c.image, client.ImagePullOptions{})
	if err != nil {
		return fmt.Errorf("pulling %s: %w", c.image, err)
	}
	defer func() { _ = resp.Close() }()
	if err := resp.Wait(ctx); err != nil {
		return fmt.Errorf("pulling %s: %w", c.image, err)
	}
	return nil
}

// browserConfig is the whole container definition. It publishes no ports.
// apparmorOpt may be empty, for the daemon's default profile.
func browserConfig(image, seccompOpt, apparmorOpt string, spec BrowserSpec) (*container.Config, *container.HostConfig) {
	stop := int(StopTimeout / time.Second)
	initProc := false // the image's entrypoint is PID 1 and reaps
	cfg := &container.Config{
		Image: image,
		User:  spec.User,
		Env: append([]string{
			"BROWSERPIER_SCREEN=" + spec.Screen,
			"BROWSERPIER_MOUNT_CHECK=" + spec.MountCheck,
		}, spec.Env...),
		Labels: map[string]string{
			LabelManaged: "true",
			LabelProfile: spec.Profile,
			LabelSession: spec.Session,
			LabelSpec:    Spec,
		},
		StopTimeout: &stop,
	}
	host := &container.HostConfig{
		Mounts: []mount.Mount{
			{Type: mount.TypeBind, Source: spec.ProfileDir, Target: "/profile"},
			{Type: mount.TypeBind, Source: spec.ControlDir, Target: "/run/browserpier"},
			{Type: mount.TypeBind, Source: spec.FilesDir, Target: "/files"},
		},
		// Chromium's sandbox needs the seccomp profile (see images/chromium)
		// and no setuid. The browser's user has no effective capabilities,
		// but the sandbox chroots inside its own user namespace, which needs
		// SYS_CHROOT left in the bounding set; nothing else is.
		SecurityOpt: []string{seccompOpt, "no-new-privileges:true"},
		CapDrop:     []string{"ALL"},
		CapAdd:      []string{"SYS_CHROOT"},
		ShmSize:     shmSize,
		Init:        &initProc,
	}
	if spec.VaultPolicy != "" {
		host.Mounts = append(host.Mounts, mount.Mount{Type: mount.TypeBind, Source: spec.VaultPolicy, Target: VaultPolicyTarget, ReadOnly: true})
	}
	if apparmorOpt != "" {
		host.SecurityOpt = append(host.SecurityOpt, apparmorOpt)
	}
	return cfg, host
}

func (c *Client) Start(ctx context.Context, id string) error {
	_, err := c.api.ContainerStart(ctx, id, client.ContainerStartOptions{})
	if !isAppArmorError(err) {
		return err
	}
	c.apparmorMu.Lock()
	defer c.apparmorMu.Unlock()
	profile, auto := strings.TrimPrefix(c.apparmorOpt, "apparmor="), c.plan.try != nil
	if auto {
		// Unloaded since the check, say with apparmor_parser -R: check
		// again before the next start.
		c.apparmorSettled = false
	}
	return appArmorStartError(err, profile, auto)
}

// Stop asks the container to stop and returns once it has, killing it after
// StopTimeout.
//
// An error from a stop that did leave the container stopped is logged, not
// returned: the container has stopped all the same, and the session's
// outcome comes from its exit status, which tells a clean close from a
// kill. Rootless Podman on Ubuntu reports one when the host's AppArmor
// profile for pasta keeps it from tearing down the network after the
// last container stops (PROJ-64). By the time that error arrives, the
// session's watcher may have seen the container exit and removed it, so a
// container that is gone counts as stopped too, unless the stop itself
// found no container.
func (c *Client) Stop(ctx context.Context, id string) error {
	_, err := c.api.ContainerStop(ctx, id, client.ContainerStopOptions{})
	if err == nil || ctx.Err() != nil || cerrdefs.IsNotFound(err) {
		return err
	}
	state := "removed"
	res, ierr := c.api.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	switch {
	case cerrdefs.IsNotFound(ierr):
	case ierr != nil || res.Container.State == nil || res.Container.State.Running:
		return err
	default:
		state = string(res.Container.State.Status)
	}
	c.log.Warn("the browser container stopped, but Docker reported an error stopping it; check the host's container runtime",
		"container", id, "state", state, "err", err)
	return nil
}

// Wait blocks until the container isn't running and returns its exit code.
func (c *Client) Wait(ctx context.Context, id string) (int, error) {
	res := c.api.ContainerWait(ctx, id, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	select {
	case r := <-res.Result:
		if r.Error != nil && r.Error.Message != "" {
			return -1, errors.New(r.Error.Message)
		}
		return int(r.StatusCode), nil
	case err := <-res.Error:
		return -1, err
	}
}

// LastLogLine returns the container's last non-empty log line, or the
// entrypoint's exiting line if one is near the end: Chromium output still
// draining may follow it, and it says why the browser stopped.
func (c *Client) LastLogLine(ctx context.Context, id string) (string, error) {
	r, err := c.api.ContainerLogs(ctx, id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Tail: "50"})
	if err != nil {
		return "", err
	}
	defer func() { _ = r.Close() }()
	var buf bytes.Buffer
	if _, err := stdcopy.StdCopy(&buf, &buf, r); err != nil {
		return "", err
	}
	return lastLine(buf.Bytes()), nil
}

const maxLogLine = 1000

func lastLine(b []byte) string {
	var last, exiting string
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" {
			last = l
			if strings.Contains(l, " msg=exiting") {
				exiting = l
			}
		}
	}
	if exiting != "" {
		last = exiting
	}
	if len(last) > maxLogLine {
		last = strings.ToValidUTF8(last[:maxLogLine], "") + "…"
	}
	return last
}

// Remove removes a stopped container, by ID or name. A missing one is fine.
func (c *Client) Remove(ctx context.Context, id string) error {
	_, err := c.api.ContainerRemove(ctx, id, client.ContainerRemoveOptions{})
	if cerrdefs.IsNotFound(err) {
		return nil
	}
	return err
}

// RemoveStale removes a leftover container that holds name, but only a
// stopped one BrowserPier made for this profile. Any other container by
// that name is left alone and reported, never deleted.
func (c *Client) RemoveStale(ctx context.Context, name, profile string) error {
	res, err := c.api.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var labels map[string]string
	if res.Container.Config != nil {
		labels = res.Container.Config.Labels
	}
	if labels[LabelManaged] != "true" || labels[LabelInstance] != c.instance || labels[LabelProfile] != profile {
		return fmt.Errorf("another container is already named %s; BrowserPier didn't create it, so rename or remove it yourself", name)
	}
	if res.Container.State != nil && res.Container.State.Running {
		return fmt.Errorf("an earlier browser container for this profile (%s) is still running", name)
	}
	return c.Remove(ctx, res.Container.ID)
}

// List returns every browser container BrowserPier started, running or not.
func (c *Client) List(ctx context.Context) ([]Container, error) {
	res, err := c.api.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", LabelManaged+"=true", LabelInstance+"="+c.instance),
	})
	if err != nil {
		return nil, err
	}
	out := make([]Container, 0, len(res.Items))
	for _, it := range res.Items {
		name := ""
		if len(it.Names) > 0 {
			name = strings.TrimPrefix(it.Names[0], "/")
		}
		out = append(out, Container{
			ID:      it.ID,
			Name:    name,
			Profile: it.Labels[LabelProfile],
			Session: it.Labels[LabelSession],
			State:   string(it.State),
			Spec:    it.Labels[LabelSpec],
		})
	}
	return out, nil
}

// User formats a uid and gid the way Docker takes them.
func User(uid, gid int) string { return strconv.Itoa(uid) + ":" + strconv.Itoa(gid) }

// MemoryUsage is how much memory the container uses now, counted as
// docker stats does: usage less the page cache the kernel can drop.
func (c *Client) MemoryUsage(ctx context.Context, id string) (int64, error) {
	return memusage.Read(ctx, c.api.ContainerStats, id)
}
