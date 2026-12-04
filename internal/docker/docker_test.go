package docker

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/system"
)

func TestBrowserConfigLocksDownTheContainer(t *testing.T) {
	spec := BrowserSpec{
		Name: "browserpier-google", Profile: "google", Session: "s1",
		ProfileDir: "/srv/bp/profiles/google/chrome", ControlDir: "/srv/bp/profiles/google/run", FilesDir: "/srv/bp/profiles/google/files",
		User: "1000:1000", Screen: "1440x900", MountCheck: "s1",
	}
	cfg, host := browserConfig("ghcr.io/oni-giri/browser-pier-chromium:1.0.0", `seccomp={"defaultAction":"SCMP_ACT_ERRNO"}`, "", spec)

	if cfg.Image != "ghcr.io/oni-giri/browser-pier-chromium:1.0.0" || cfg.User != "1000:1000" {
		t.Fatalf("image %q, user %q", cfg.Image, cfg.User)
	}
	if len(cfg.ExposedPorts) != 0 || len(host.PortBindings) != 0 || host.PublishAllPorts {
		t.Fatal("a browser container must publish no ports")
	}
	if host.NetworkMode.IsHost() || host.Privileged || host.PidMode.IsHost() || host.IpcMode.IsHost() {
		t.Fatal("the browser container must not share host namespaces or run privileged")
	}
	if len(host.CapAdd) != 1 || host.CapAdd[0] != "SYS_CHROOT" || len(host.CapDrop) != 1 || host.CapDrop[0] != "ALL" {
		t.Fatalf("caps add %v drop %v; want ALL dropped and only SYS_CHROOT (for the sandbox) back", host.CapAdd, host.CapDrop)
	}
	opts := strings.Join(host.SecurityOpt, " ")
	if !strings.Contains(opts, `seccomp={"defaultAction":"SCMP_ACT_ERRNO"}`) || !strings.Contains(opts, "no-new-privileges:true") {
		t.Fatalf("security opts %v", host.SecurityOpt)
	}
	if strings.Contains(opts, "unconfined") {
		t.Fatalf("security opts %v loosen a default", host.SecurityOpt)
	}
	if cfg.StopTimeout == nil || *cfg.StopTimeout < 30 {
		t.Fatalf("stop timeout %v; the entrypoint needs at least 30 s", cfg.StopTimeout)
	}
	if host.ShmSize < 512<<20 {
		t.Fatalf("shm %d", host.ShmSize)
	}
	if host.Init == nil || *host.Init {
		t.Fatal("the image's entrypoint must be PID 1")
	}

	wantMounts := map[string]string{"/profile": spec.ProfileDir, "/run/browserpier": spec.ControlDir, "/files": spec.FilesDir}
	if len(host.Mounts) != len(wantMounts) || len(host.Binds) != 0 {
		t.Fatalf("mounts %+v binds %v", host.Mounts, host.Binds)
	}
	for _, m := range host.Mounts {
		if m.Type != mount.TypeBind || wantMounts[m.Target] != m.Source {
			t.Fatalf("mount %+v", m)
		}
	}

	env := strings.Join(cfg.Env, "\n")
	for _, want := range []string{"BROWSERPIER_SCREEN=1440x900", "BROWSERPIER_MOUNT_CHECK=s1"} {
		if !strings.Contains(env, want) {
			t.Fatalf("env %v lacks %s", cfg.Env, want)
		}
	}
	if cfg.Labels[LabelManaged] != "true" || cfg.Labels[LabelProfile] != "google" || cfg.Labels[LabelSession] != "s1" || cfg.Labels[LabelSpec] != Spec {
		t.Fatalf("labels %v", cfg.Labels)
	}
}

func TestNewCompactsTheEmbeddedSeccompProfile(t *testing.T) {
	c, err := New(Options{Image: "img", Instance: "i1", User: "1000:1000"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if c.seccompOpt != "seccomp="+c.seccomp {
		t.Fatalf("Docker takes the profile inline; got %.40s…", c.seccompOpt)
	}
	if strings.ContainsAny(c.seccomp, "\n\t") || !json.Valid([]byte(c.seccomp)) || !strings.Contains(c.seccomp, `"unshare"`) {
		t.Fatalf("seccomp profile not compact valid JSON with the sandbox rules: %.80s…", c.seccomp)
	}
	if _, err := New(Options{Instance: "i1"}); err == nil {
		t.Fatal("New must refuse an empty image")
	}
	if _, err := New(Options{Image: "img", User: "1000:1000"}); err == nil {
		t.Fatal("New must refuse an empty instance ID")
	}
	// What the create guard refuses, New refuses (PROJ-159).
	// Each part a 32-bit number, as the guard has it (item 2 of the Codex
	// review): ten digits fit the pattern but may not fit.
	for _, user := range []string{"", "0:0", "00:1000", "chrome:chrome", "1000",
		"1000:4294967296", "4294967296:1000", "9999999999:1000", "1000:9999999999"} {
		if _, err := New(Options{Image: "img", Instance: "i1", User: user}); err == nil {
			t.Errorf("New took the user %q", user)
		}
	}
	for _, userns := range []string{"host", "private", "keep-id:"} {
		if _, err := New(Options{Image: "img", Instance: "i1", User: "1000:1000", UsernsMode: userns}); err == nil {
			t.Errorf("New took the user namespace mode %q", userns)
		}
	}
	for _, user := range []string{"1000:1000", "4294967295:4294967295", "1:0"} {
		c, err := New(Options{Image: "img", Instance: "i1", User: user})
		if err != nil {
			t.Errorf("%q: %v", user, err)
			continue
		}
		_ = c.Close()
	}
	for _, userns := range []string{"", "keep-id", "keep-id:uid=1000,gid=1000"} {
		c, err := New(Options{Image: "img", Instance: "i1", User: "1000:1000", UsernsMode: userns})
		if err != nil {
			t.Errorf("%q: %v", userns, err)
			continue
		}
		_ = c.Close()
	}
}

func TestHostPath(t *testing.T) {
	mounts := []container.MountPoint{
		{Type: mount.TypeBind, Source: "/home/u/bp", Destination: "/data"},
		{Type: mount.TypeVolume, Source: "/var/lib/docker/volumes/x/_data", Destination: "/data/profiles"},
		{Type: mount.TypeTmpfs, Destination: "/tmp"},
		{Type: mount.TypeBind, Source: "/srv", Destination: "/dat"},
	}
	cases := []struct {
		path, want string
		ok         bool
	}{
		{"/data", "/home/u/bp", true},
		{"/data/db", "/home/u/bp/db", true},
		{"/data/profiles/google", "/var/lib/docker/volumes/x/_data/google", true}, // the deepest mount wins
		{"/database", "", false},                                                  // not under /data despite the prefix
		{"/tmp/x", "", false},                                                     // tmpfs has no host path
		{"/elsewhere", "", false},
	}
	for _, c := range cases {
		got, ok := hostPath(mounts, c.path)
		if got != c.want || ok != c.ok {
			t.Errorf("hostPath(%q) = %q, %t; want %q, %t", c.path, got, ok, c.want, c.ok)
		}
	}
}

func TestContainerIDFromMountinfo(t *testing.T) {
	id := strings.Repeat("ab12", 16)
	docker := "542 520 0:52 / / rw,relatime master:250 - overlay overlay rw\n" +
		"560 542 8:1 /var/lib/docker/containers/" + id + "/resolv.conf /etc/resolv.conf rw,relatime - ext4 /dev/sda1 rw\n" +
		"561 542 8:1 /var/lib/docker/containers/" + id + "/hostname /etc/hostname rw,relatime - ext4 /dev/sda1 rw\n"
	if got := containerIDFromMountinfo(strings.NewReader(docker)); got != id {
		t.Fatalf("docker: got %q", got)
	}
	podman := "700 680 0:40 /containers/storage/overlay-containers/" + id + "/userdata/hostname /etc/hostname rw - tmpfs tmpfs rw\n"
	if got := containerIDFromMountinfo(strings.NewReader(podman)); got != id {
		t.Fatalf("podman: got %q", got)
	}
	host := "22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw\n"
	if got := containerIDFromMountinfo(strings.NewReader(host)); got != "" {
		t.Fatalf("host: got %q", got)
	}
}

func TestLastLine(t *testing.T) {
	if got := lastLine([]byte("one\ntwo\n\n  \n")); got != "two" {
		t.Fatalf("got %q", got)
	}
	if got := lastLine(nil); got != "" {
		t.Fatalf("got %q", got)
	}
	long := strings.Repeat("é", maxLogLine) // twice the cap, in bytes
	if got := lastLine([]byte(long)); len(got) > maxLogLine+len("…") || !strings.HasSuffix(got, "…") {
		t.Fatalf("long line kept %d bytes", len(got))
	}
}

func TestPlanAppArmor(t *testing.T) {
	aa := []string{"name=apparmor", "name=seccomp,profile=builtin", "name=cgroupns"}
	check := []string{"apparmor=browserpier", "", "apparmor=unconfined"}
	for _, c := range []struct {
		daemon      []string
		profile     string
		restriction string
		want        appArmorPlan
	}{
		// Debian 13 and umbrelOS: docker-default may refuse the sandbox, so
		// check; failing that, unconfined, as before the check.
		{aa, "", "absent", appArmorPlan{try: check, fallback: "apparmor=unconfined"}},
		{[]string{"name=apparmor,profile=default", "name=seccomp,profile=builtin"}, "", "absent", appArmorPlan{try: check, fallback: "apparmor=unconfined"}},
		// A remote daemon's kernel can't be read: check; failing that,
		// Docker's default.
		{aa, "", "unknown", appArmorPlan{try: check}},
		// A default profile the admin set for the daemon may allow userns.
		{[]string{"name=seccomp,profile=builtin", "name=apparmor,profile=/etc/docker/apparmor.profile"}, "", "absent", appArmorPlan{}},
		// Ubuntu: unconfined would lose the sandbox, docker-default works.
		{aa, "", "present", appArmorPlan{}},
		// Rootless Podman says AppArmor but applies none.
		{[]string{"name=apparmor", "name=seccomp,profile=default", "name=rootless"}, "", "unknown", appArmorPlan{}},
		// No AppArmor on the daemon: leave the option out.
		{[]string{"name=seccomp,profile=builtin", "name=selinux"}, "", "absent", appArmorPlan{}},
		{nil, "", "absent", appArmorPlan{}},
		// A profile named in BROWSERPIER_BROWSER_APPARMOR wins, unchecked.
		{aa, "browserpier", "absent", appArmorPlan{fixed: "apparmor=browserpier"}},
		{aa, "unconfined", "present", appArmorPlan{fixed: "apparmor=unconfined"}},
		{aa, "docker-default", "unknown", appArmorPlan{fixed: "apparmor=docker-default"}},
	} {
		if got := planAppArmor(c.daemon, c.profile, c.restriction); !reflect.DeepEqual(got, c.want) {
			t.Errorf("planAppArmor(%v, %q, %q) = %+v, want %+v", c.daemon, c.profile, c.restriction, got, c.want)
		}
	}
}

func TestChooseAppArmor(t *testing.T) {
	plan := appArmorPlan{try: []string{"apparmor=browserpier", "", "apparmor=unconfined"}, fallback: "apparmor=unconfined"}
	// verdicts maps options to the check's answer; the others fail.
	choose := func(p appArmorPlan, verdicts map[string]verdict) (appArmorChoice, []string) {
		var tried []string
		ch := chooseAppArmor(p, func(opt string) (verdict, string) {
			tried = append(tried, opt)
			if v, ok := verdicts[opt]; ok {
				return v, "daemon hiccup"
			}
			return fails, "sandbox-check: failed: permission denied"
		})
		return ch, tried
	}

	// Loaded: the first choice, checked once.
	if ch, tried := choose(plan, map[string]verdict{"apparmor=browserpier": works, "": works}); ch.opt != "apparmor=browserpier" || !ch.settled || len(tried) != 1 || ch.note.Level != slog.LevelInfo {
		t.Errorf("profile loaded: %+v after %q", ch, tried)
	}
	// AppArmor 3 (Debian 12): nothing to load, and Docker's profile works.
	// The note says why browserpier didn't do (umbrelOS, where the hook
	// couldn't load it), and only that.
	if ch, _ := choose(plan, map[string]verdict{"": works, "apparmor=unconfined": works}); ch.opt != "" || !ch.settled || ch.note.Level != slog.LevelInfo ||
		!strings.HasSuffix(ch.note.Msg, "works under it here (browserpier: sandbox-check: failed: permission denied)") {
		t.Errorf("Debian 12: %+v", ch)
	}
	// Docker's default checked first (a plan without browserpier): nothing
	// failed, so nothing to add.
	if ch, _ := choose(appArmorPlan{try: []string{"", "apparmor=unconfined"}}, map[string]verdict{"": works}); ch.opt != "" ||
		ch.note.Msg != "browser containers keep Docker's default AppArmor profile: Chromium's sandbox works under it here" {
		t.Errorf("Docker's default first: %+v", ch)
	}
	// AppArmor 4 without the profile loaded: unconfined, settled, with a
	// warning that says what to do and what failed.
	ch, _ := choose(plan, map[string]verdict{"apparmor=unconfined": works})
	if ch.opt != "apparmor=unconfined" || !ch.settled || ch.note.Level != slog.LevelWarn || !strings.Contains(ch.note.Msg, "deploy/README.md") || !strings.Contains(ch.note.Msg, "permission denied") ||
		!strings.Contains(ch.note.Msg, "Tried browserpier: sandbox-check: failed: permission denied; Docker's default: sandbox-check") {
		t.Errorf("not loaded: %+v", ch)
	}
	// Nothing works: an error, and the fallback.
	if ch, tried := choose(plan, nil); ch.opt != "apparmor=unconfined" || !ch.settled || ch.note.Level != slog.LevelError || len(tried) != 3 {
		t.Errorf("nothing works: %+v after %q", ch, tried)
	}
	// A check that can't tell settles nothing, whatever came before, and
	// stops there: the fallback for now, with a warning.
	for _, verdicts := range []map[string]verdict{{"apparmor=browserpier": unknown}, {"": unknown}} {
		ch, tried := choose(plan, verdicts)
		if ch.opt != "apparmor=unconfined" || ch.settled || ch.note.Level != slog.LevelWarn || !strings.Contains(ch.note.Msg, "daemon hiccup") {
			t.Errorf("%v: %+v after %q", verdicts, ch, tried)
		}
	}
	// A remote daemon's fallback is Docker's default.
	if ch, _ := choose(appArmorPlan{try: plan.try}, map[string]verdict{"apparmor=browserpier": unknown}); ch.opt != "" || ch.settled {
		t.Errorf("remote, unknown: %+v", ch)
	}
	// Nothing to check.
	if ch, tried := choose(appArmorPlan{fixed: "apparmor=custom"}, nil); ch.opt != "apparmor=custom" || !ch.settled || ch.note.Msg != "" || tried != nil {
		t.Errorf("fixed: %+v after %q", ch, tried)
	}
}

func TestAppArmorVerdict(t *testing.T) {
	if appArmorVerdict(errors.New("unable to apply apparmor profile: apparmor failed to apply profile: write /proc/thread-self/attr/apparmor/exec: no such file or directory")) != fails {
		t.Error("a profile the daemon can't apply must count as failing")
	}
	for _, err := range []error{errors.New("Cannot connect to the Docker daemon"), context.DeadlineExceeded} {
		if appArmorVerdict(err) != unknown {
			t.Errorf("%v must count as unknown", err)
		}
	}
}

func TestAppArmorStartError(t *testing.T) {
	runc := errors.New("failed to create task for container: OCI runtime create failed: runc create failed: unable to start container process: error during container init: unable to apply apparmor profile: apparmor failed to apply profile: write /proc/thread-self/attr/apparmor/exec: no such file or directory")
	for _, auto := range []bool{true, false} {
		err := appArmorStartError(runc, "browserpier", auto)
		if !errors.Is(err, runc) || !strings.Contains(err.Error(), `"browserpier"`) {
			t.Errorf("auto %t: %v", auto, err)
		}
		// Only a profile BrowserPier chose is worth a second try: it chooses
		// again. One set in BROWSERPIER_BROWSER_APPARMOR would fail again.
		if errors.Is(err, ErrAppArmorNotLoaded) != auto || errors.Is(err, ErrAppArmorSetNotLoaded) == auto {
			t.Errorf("auto %t: wrong sentinel: %v", auto, err)
		}
		if strings.Contains(err.Error(), "BROWSERPIER_BROWSER_APPARMOR") == auto {
			t.Errorf("auto %t names the setting wrongly: %v", auto, err)
		}
	}
	for _, profile := range []string{"", "unconfined"} {
		if err := appArmorStartError(runc, profile, true); err != runc { //nolint:errorlint // must be the very error
			t.Errorf("profile %q: %v", profile, err)
		}
	}
	other := errors.New("no such image")
	if err := appArmorStartError(other, "browserpier", true); err != other { //nolint:errorlint // must be the very error
		t.Errorf("unrelated error reworded: %v", err)
	}
}

func TestBrowserConfigAppArmor(t *testing.T) {
	spec := BrowserSpec{Name: "browserpier-google", Profile: "google", Session: "s1", User: "1000:1000", Screen: "1440x900"}
	_, host := browserConfig("img", "seccomp={}", "apparmor=unconfined", spec)
	if len(host.SecurityOpt) != 3 || host.SecurityOpt[0] != "seccomp={}" || host.SecurityOpt[1] != "no-new-privileges:true" || host.SecurityOpt[2] != "apparmor=unconfined" {
		t.Fatalf("security opts %v; want the seccomp profile and no-new-privileges kept, AppArmor added", host.SecurityOpt)
	}
	if len(host.CapAdd) != 1 || host.CapDrop[0] != "ALL" || host.Privileged {
		t.Fatalf("caps add %v drop %v privileged %t", host.CapAdd, host.CapDrop, host.Privileged)
	}
}

func TestLastLinePrefersTheExitingLine(t *testing.T) {
	logs := "time=1 level=INFO msg=ready\ntime=2 level=ERROR msg=exiting err=\"chromium: boom\"\n[1:1:0:ERROR:dbus.cc:1] draining\n"
	if got := lastLine([]byte(logs)); got != `time=2 level=ERROR msg=exiting err="chromium: boom"` {
		t.Fatalf("lastLine = %q", got)
	}
	if got := lastLine([]byte("a\nb\n")); got != "b" {
		t.Fatalf("without an exiting line: %q", got)
	}
}

func TestRemoteDaemon(t *testing.T) {
	// A unix socket can be forwarded from another machine too.
	for host, want := range map[string]bool{"": false, "unix:///run/user/1001/podman/podman.sock": true, "tcp://10.0.0.5:2376": true, "ssh://me@box": true} {
		t.Setenv("DOCKER_HOST", host)
		if got := RemoteDaemon(); got != want {
			t.Errorf("DOCKER_HOST=%q: remote %t", host, got)
		}
		if want && ubuntuUsernsRestriction() != "unknown" {
			t.Errorf("DOCKER_HOST=%q: a remote kernel can't be read", host)
		}
	}
}

func TestClientSpecCarriesTheAppArmorChoice(t *testing.T) {
	if got := (&Client{}).Spec(); got != Spec {
		t.Fatalf("no AppArmor option: %q", got)
	}
	unconfined, named := (&Client{apparmorOpt: "apparmor=unconfined"}).Spec(), (&Client{apparmorOpt: "apparmor=browserpier"}).Spec()
	if unconfined == Spec || named == Spec || unconfined == named {
		t.Fatalf("specs %q and %q don't tell the AppArmor choices apart", unconfined, named)
	}
}

func TestOutdated(t *testing.T) {
	settled := &Client{apparmorOpt: "apparmor=browserpier", apparmorSettled: true}
	unsettled := &Client{apparmorOpt: "apparmor=unconfined"}
	for _, c := range []struct {
		client *Client
		spec   string
		want   bool
	}{
		{settled, Spec + ";apparmor=browserpier", false},
		{settled, Spec + ";apparmor=unconfined", true}, // another choice
		{settled, Spec, true},
		{settled, "1;apparmor=browserpier", true},  // an older definition
		{settled, "3;apparmor=browserpier", true},  // 0.2.x's, before PROJ-112/113/119
		{settled, "4;apparmor=browserpier", true},  // 0.3.x's, before PROJ-194
		{settled, "5;apparmor=browserpier", true},  // 0.4.x's, before PROJ-23
		{settled, "6;apparmor=browserpier", true},  // 0.5.x's, before PROJ-183
		{settled, "7;apparmor=browserpier", true},  // before PROJ-151/164
		{settled, "8;apparmor=browserpier", true},  // before PROJ-191
		{settled, "9;apparmor=browserpier", true},  // before PROJ-150
		{settled, "10;apparmor=browserpier", true}, // before PROJ-195
		{settled, "11;apparmor=browserpier", true}, // before PROJ-196's takeover fence
		{settled, "12;apparmor=browserpier", true}, // before #210's tab cap at stop
		{settled, "13;apparmor=browserpier", true}, // before #127's offline import mode
		{settled, "14;apparmor=browserpier", true}, // before #281's /grid and /tree?verify=1
		{settled, "17;apparmor=browserpier", true}, // before /video
		{settled, "", true},
		// Until the choice is known, a browser under any choice runs on;
		// not an older definition, though.
		{unsettled, Spec + ";apparmor=browserpier", false},
		{unsettled, Spec, false},
		{unsettled, "1", true},
		{unsettled, "3", true},
		{unsettled, "5", true},
		{unsettled, "6", true},
		{unsettled, "7", true},
		{unsettled, "9", true},
		{unsettled, "10", true},
		{unsettled, "11", true},
		{unsettled, "12", true},
		{unsettled, "13", true},
		{unsettled, "14", true},
		{unsettled, "17", true},
	} {
		if got := c.client.Outdated(c.spec); got != c.want {
			t.Errorf("settled %t, Outdated(%q) = %t", c.client.apparmorSettled, c.spec, got)
		}
	}
}

func TestIsPodman(t *testing.T) {
	if !isPodman([]system.ComponentVersion{{Name: "Podman Engine"}}) {
		t.Fatal("Podman not recognised")
	}
	if isPodman([]system.ComponentVersion{{Name: "Engine"}, {Name: "containerd"}, {Name: "runc"}}) {
		t.Fatal("Docker taken for Podman")
	}
}
