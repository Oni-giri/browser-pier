//go:build docker

package chromium

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/browsertest"
)

// confined is `docker run` with the browsers' exact confinement.
func confined(t *testing.T, image string) []string {
	t.Helper()
	seccomp, err := filepath.Abs("seccomp.json")
	if err != nil {
		t.Fatal(err)
	}
	return append([]string{"run", "--rm",
		"--security-opt", "seccomp=" + seccomp, "--security-opt", "no-new-privileges",
		"--cap-drop", "ALL", "--cap-add", "SYS_CHROOT"}, appArmor(t, image, seccomp)...)
}

// TestNetnsCheck runs the image's network namespace check
// (entrypoint/netnscheck.go) under the browsers' exact confinement: the
// namespace builds, a process inside, acting as a compromised browser
// would, reaches nothing but the forwarder, and the helper ends as its
// command did and takes it with it when killed.
func TestNetnsCheck(t *testing.T) {
	image := testImage(t)
	out, err := exec.Command("docker", append(confined(t, image), image, "netns-check")...).CombinedOutput() //nolint:gosec // test arguments
	t.Logf("netns-check:\n%s", out)
	if err != nil || !strings.Contains(string(out), "netns-check: ok") {
		t.Fatalf("netns-check failed: %v", err)
	}
}

// TestSandboxCheckNested: under the browsers' confinement, the sandbox
// check runs Chromium's sandbox nested in Chromium's own network
// namespace, not on the container's network as a host that can't make
// one would.
func TestSandboxCheckNested(t *testing.T) {
	image := testImage(t)
	out, err := exec.Command("docker", append(confined(t, image), image, "sandbox-check")...).CombinedOutput() //nolint:gosec // test arguments
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if last := lines[len(lines)-1]; err != nil || last != "sandbox-check: ok" {
		t.Fatalf("sandbox-check: %v\n%s", err, out)
	}
}

// netnsFacts is what a page and the container's /proc show of one browser.
type netnsFacts struct {
	Sandbox                       string
	OnLine                        any
	Connection                    map[string]any
	ICE                           []any
	NavErrors                     []string
	Entrypoint, Browser, Renderer map[string]string
	Helper                        map[string]string
	ProxyStats                    map[string]any
	NetChanges                    any
	Network                       map[string]any
}

// TestNetnsBrowser: by default Chromium runs in its own network
// namespace, with no capability and no_new_privs, sandboxed, online to
// its pages, with nothing failing at start; and a login survives a
// graceful stop and start.
func TestNetnsBrowser(t *testing.T) {
	image := testImage(t)
	s := browsertest.NewSite(t, browsertest.SiteHost(t))
	vol := newVolume(t)
	b := startBrowser(t, image, vol)
	if !strings.Contains(b.logs(), "Chromium is in its own network namespace") {
		t.Fatalf("Chromium isn't in its own network namespace\n%s", b.logs())
	}
	f := readNetnsFacts(t, b, s)
	j, _ := json.MarshalIndent(f, "", "  ")
	t.Logf("facts:\n%s", j)

	if f.Network["own_namespace"] != true {
		t.Errorf("GET /network = %v", f.Network)
	}
	if !strings.Contains(f.Sandbox, "You are adequately sandboxed") {
		t.Errorf("chrome://sandbox in the namespace:\n%s", f.Sandbox)
	}
	for name, st := range map[string]map[string]string{"browser": f.Browser, "renderer": f.Renderer, "helper": f.Helper} {
		for _, k := range []string{"CapInh", "CapPrm", "CapEff", "CapAmb"} {
			if st[k] != "0000000000000000" {
				t.Errorf("%s process %s = %q, want none", name, k, st[k])
			}
		}
		if st["Uid"] != f.Entrypoint["Uid"] || st["Gid"] != f.Entrypoint["Gid"] {
			t.Errorf("%s process Uid %q Gid %q, want the entrypoint's %q %q", name, st["Uid"], st["Gid"], f.Entrypoint["Uid"], f.Entrypoint["Gid"])
		}
		if st["NoNewPrivs"] != "1" {
			t.Errorf("%s process NoNewPrivs = %q", name, st["NoNewPrivs"])
		}
	}
	for name, st := range map[string]map[string]string{"browser": f.Browser, "helper": f.Helper} {
		if st["CapBnd"] != "0000000000000000" {
			t.Errorf("%s process CapBnd = %q, want none", name, st["CapBnd"])
		}
	}
	if f.Browser["net"] == "" || f.Browser["net"] == f.Entrypoint["net"] {
		t.Errorf("the browser is in the container's network namespace (%s)", f.Browser["net"])
	}
	if f.OnLine != true {
		t.Errorf("navigator.onLine = %v in the namespace", f.OnLine)
	}
	// What a desktop Chromium on a wired network says: no type on Linux,
	// a fast connection.
	if c := f.Connection; c["effectiveType"] != "4g" || c["saveData"] != false || num(c["rtt"]) <= 0 || num(c["downlink"]) <= 0 {
		t.Errorf("navigator.connection = %v", c)
	}
	if len(f.ICE) != 0 {
		t.Errorf("ICE candidates: %v, want none", f.ICE)
	}
	if len(f.NavErrors) != 0 {
		t.Errorf("page loads failed at start in the namespace: %v", f.NavErrors)
	}
	if num(f.NetChanges) != 0 {
		t.Errorf("%v network change events", f.NetChanges)
	}
	if strings.Contains(b.logs(), "ERR_NETWORK_CHANGED") {
		t.Errorf("Chromium saw the network change:\n%s", b.logs())
	}
	if sent := num(f.ProxyStats["bytes_sent"]); sent == 0 {
		t.Errorf("nothing went through the forwarder: %v", f.ProxyStats)
	}

	token := s.Login(t, b.page())
	if code := b.stop(); code != "0" {
		t.Fatalf("exit code after stop = %s, want 0\n%s", code, b.logs())
	}
	logs := b.logs()
	if !strings.Contains(logs, "Chromium closed") || strings.Contains(logs, "SIGTERM instead") {
		t.Fatalf("Chromium wasn't closed through CDP\n%s", logs)
	}
	b = startBrowser(t, image, vol)
	if got := s.Account(t, b.page()); got != token {
		t.Fatalf("after restart the site saw session %q, want %q", got, token)
	}
	b.stop()
}

func num(v any) float64 {
	f, _ := v.(float64)
	return f
}

// proc is the status and network namespace of the first process in b
// whose command line matches a shell case pattern and not skip (nor the
// shell looking, whose script names them all), read in the same pass
// that finds it (renderers come and go).
func proc(b *browser, match, skip string) map[string]string {
	out, _ := exec.Command("docker", "exec", b.name, "sh", "-c", `for d in /proc/[0-9]*; do
		c=$(tr '\0' ' ' < $d/cmdline 2>/dev/null)
		case "$c" in "sh -c "*|`+skip+`) continue;; esac
		case "$c" in `+match+`) echo "pid:${d#/proc/}"; echo "net:$(readlink $d/ns/net)"; cat $d/status && break;; esac
	done; true`).CombinedOutput() //nolint:gosec // test arguments
	m := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok {
			switch k {
			case "pid", "net", "PPid", "State", "Uid", "Gid", "CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb", "NoNewPrivs", "Seccomp", "Seccomp_filters", "VmRSS":
				m[k] = strings.TrimSpace(v)
			}
		}
	}
	return m
}

func readNetnsFacts(t *testing.T, b *browser, s *browsertest.Site) netnsFacts {
	t.Helper()
	var f netnsFacts
	p := b.page()
	defer p.Close()
	// Page loads right at start: Chromium fails the ones in flight when it
	// sees the network change (ERR_NETWORK_CHANGED).
	for i := range 10 {
		raw, err := p.Try("Page.navigate", map[string]any{"url": fmt.Sprintf("%s/account?n=%d", s.URL, i)})
		var r struct{ ErrorText string }
		_ = json.Unmarshal(raw, &r)
		if err != nil || r.ErrorText != "" {
			f.NavErrors = append(f.NavErrors, fmt.Sprintf("%d: %v %s", i, err, r.ErrorText))
		}
		time.Sleep(300 * time.Millisecond)
	}
	p.Navigate(s.URL + "/account")
	p.Eval(`window.__changes = 0; navigator.connection.addEventListener('change', () => window.__changes++);
		addEventListener('online', () => window.__changes++); addEventListener('offline', () => window.__changes++); true`)
	f.OnLine = p.Eval("navigator.onLine")
	f.Connection, _ = p.Eval(`(() => { const c = navigator.connection; return {type: String(c.type), effectiveType: c.effectiveType, rtt: c.rtt, downlink: c.downlink, saveData: c.saveData}; })()`).(map[string]any)
	if v, ok := p.Eval(`new Promise(resolve => {
		const pc = new RTCPeerConnection({iceServers: [{urls: 'stun:stun.l.google.com:19302'}]});
		const found = [];
		pc.onicecandidate = e => { if (e.candidate) found.push(e.candidate.candidate); else resolve(found); };
		pc.createDataChannel('x');
		pc.createOffer().then(o => pc.setLocalDescription(o));
		setTimeout(() => resolve(found), 5000);
	})`).([]any); ok {
		f.ICE = v
	}
	time.Sleep(3 * time.Second)
	f.NetChanges = p.Eval("window.__changes")

	f.Entrypoint = proc(b, `*browserpier-entrypoint*`, `*netns-exec*`)
	f.Browser = proc(b, `"/usr/lib/chromium/chromium "*`, `*--type=*`)
	f.Renderer = proc(b, `*--type=renderer*`, `*--extension-process*`)
	f.Helper = proc(b, `*" netns-exec "*`, `NONE`)
	p.Navigate("chrome://sandbox/")
	for deadline := time.Now().Add(10 * time.Second); ; {
		f.Sandbox, _ = p.Eval("document.body.innerText").(string)
		if strings.Contains(f.Sandbox, "You are adequately sandboxed") || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	f.ProxyStats = controlJSON(t, b, "/proxy/stats")
	f.Network = controlJSON(t, b, "/network")
	return f
}

func controlJSON(t *testing.T, b *browser, path string) map[string]any {
	t.Helper()
	resp, err := b.http.Get("http://control" + path)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	var m map[string]any
	_ = json.Unmarshal(body, &m)
	return m
}

// waitExit waits for b's container to exit by itself and returns its
// exit code.
func waitExit(t *testing.T, b *browser) string {
	t.Helper()
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
		if docker(t, "inspect", "-f", "{{.State.Running}}", b.name) == "false" {
			return docker(t, "inspect", "-f", "{{.State.ExitCode}}", b.name)
		}
	}
	t.Fatalf("the container didn't exit\n%s", b.logs())
	return ""
}

// TestNetnsChromiumCrash: Chromium dying by a signal is reported as that
// signal, with no stack trace of the helper's (Go's runtime would print
// one for SIGABRT and exit 2), and nothing is left behind.
func TestNetnsChromiumCrash(t *testing.T) {
	image := testImage(t)
	for _, c := range []struct{ signal, want string }{
		{"ABRT", "killed by aborted"},
		{"KILL", "killed by killed"},
	} {
		t.Run(c.signal, func(t *testing.T) {
			b := startBrowser(t, image, newVolume(t))
			browserPid := proc(b, `"/usr/lib/chromium/chromium "*`, `*--type=*`)["pid"]
			if browserPid == "" {
				t.Fatalf("no browser process\n%s", b.logs())
			}
			docker(t, "exec", b.name, "kill", "-"+c.signal, browserPid)
			if code := waitExit(t, b); code != "1" {
				t.Errorf("exit code %s, want 1", code)
			}
			logs := b.logs()
			if !strings.Contains(logs, "chromium exited on its own: "+c.want) {
				t.Errorf("logs don't say %q\n%s", c.want, logs)
			}
			for _, trace := range []string{"goroutine ", "SIGABRT: abort", "runtime."} {
				if strings.Contains(logs, trace) {
					t.Errorf("a Go stack trace (%q) in the logs\n%s", trace, logs)
				}
			}
		})
	}
}

// TestNetnsHelperKilled: the helper killed, Chromium dies with it at
// once, rather than running on orphaned, and the entrypoint reports it.
func TestNetnsHelperKilled(t *testing.T) {
	image := testImage(t)
	b := startBrowser(t, image, newVolume(t))
	browserPid := proc(b, `"/usr/lib/chromium/chromium "*`, `*--type=*`)["pid"]
	helperPid := proc(b, `*" netns-exec "*`, `NONE`)["pid"]
	if browserPid == "" || helperPid == "" {
		t.Fatalf("browser %q, helper %q\n%s", browserPid, helperPid, b.logs())
	}
	// Killed and watched in one go, inside the container, before the
	// entrypoint's own shutdown ends it: Chromium must be gone, or a
	// zombie waiting for the entrypoint to reap it, within 0.5 s.
	out, err := exec.Command("docker", "exec", b.name, "sh", "-c", `kill -KILL `+helperPid+`
		for i in $(seq 50); do
			s=$(grep State /proc/`+browserPid+`/status 2>/dev/null) || { echo gone; exit; }
			case "$s" in *zombie*) echo zombie; exit;; esac
			sleep 0.01
		done
		echo "still running: $s"`).CombinedOutput() //nolint:gosec // test arguments
	t.Logf("Chromium after its helper was killed: %s (%v)", strings.TrimSpace(string(out)), err)
	if got := strings.TrimSpace(string(out)); err != nil || (got != "gone" && got != "zombie") {
		t.Errorf("Chromium outlived its helper, or couldn't be watched: %q, %v", got, err)
	}
	if code := waitExit(t, b); code != "1" {
		t.Errorf("exit code %s, want 1", code)
	}
	if !strings.Contains(b.logs(), "chromium exited on its own: killed by killed") {
		t.Errorf("logs don't say the helper was killed\n%s", b.logs())
	}
}

// TestNetnsStopTimeout: a Chromium that answers nothing, not even
// SIGTERM, is killed once the stop timeout passes, with its helper, and
// the stop ends.
func TestNetnsStopTimeout(t *testing.T) {
	image := testImage(t)
	b := startBrowser(t, image, newVolume(t), "BROWSERPIER_STOP_TIMEOUT=2s")
	browserPid := proc(b, `"/usr/lib/chromium/chromium "*`, `*--type=*`)["pid"]
	if browserPid == "" {
		t.Fatalf("no browser process\n%s", b.logs())
	}
	docker(t, "exec", b.name, "kill", "-STOP", browserPid)
	start := time.Now()
	code := b.stop()
	logs := b.logs()
	t.Logf("stopped in %s, exit code %s", time.Since(start).Round(time.Second), code)
	if code != "1" || !strings.Contains(logs, "SIGTERM instead (exited in time: false)") {
		t.Errorf("exit code %s; the logs should say Chromium was killed\n%s", code, logs)
	}
}

// noHelperSeccomp is seccomp.json, but refusing the one clone the helper
// makes, a user and network namespace without a PID namespace, while
// letting through every clone Chromium's sandbox makes (a user namespace
// alone, to check it can, then user, PID and network namespaces
// together): a host where Chromium's sandbox works but its own network
// namespace can't be made.
func noHelperSeccomp(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("seccomp.json")
	if err != nil {
		t.Fatal(err)
	}
	var profile map[string]any
	if err := json.Unmarshal(b, &profile); err != nil {
		t.Fatal(err)
	}
	const (
		otherNS  = 0x0E020000 // CLONE_NEWNS, CLONE_NEWCGROUP, CLONE_NEWUTS, CLONE_NEWIPC
		newPID   = 0x20000000
		newNet   = 0x40000000
		sandboxR = "BrowserPier: Chromium's sandbox creates user, PID and network namespaces, and nothing else"
	)
	rule := func(mask, value uint64) map[string]any {
		return map[string]any{"action": "SCMP_ACT_ALLOW", "names": []string{"clone"}, "excludes": map[string]any{"arches": []string{"s390", "s390x"}},
			"args": []map[string]any{{"index": 0, "op": "SCMP_CMP_MASKED_EQ", "value": mask, "valueTwo": value}}}
	}
	var out []any
	replaced := false
	for _, r := range profile["syscalls"].([]any) {
		m := r.(map[string]any)
		if m["comment"] == sandboxR && fmt.Sprint(m["names"]) == "[clone]" && m["excludes"] != nil {
			out = append(out, rule(otherNS|newNet, 0), rule(otherNS|newNet|newPID, newNet|newPID))
			replaced = true
			continue
		}
		out = append(out, r)
	}
	if !replaced {
		t.Fatal("seccomp.json has no rule for the sandbox's clone")
	}
	profile["syscalls"] = out
	b, err = json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "seccomp-no-helper.json")
	if err := os.WriteFile(path, b, 0o644); err != nil { //nolint:gosec // the container engine reads it
		t.Fatal(err)
	}
	return path
}

// TestNetnsFallback: on a host where Chromium's own network namespace
// can't be made, the browser starts as before, on the container's
// network behind the forwarder, sandboxed, says why on GET /network and
// in its log, and keeps a login across a graceful stop.
func TestNetnsFallback(t *testing.T) {
	image := testImage(t)
	s := browsertest.NewSite(t, browsertest.SiteHost(t))
	vol := newVolume(t)
	opt := browserOptions{seccomp: noHelperSeccomp(t)}
	b := startBrowserWith(t, image, vol, opt)
	logs := b.logs()
	if strings.Contains(logs, "Chromium is in its own network namespace") || !strings.Contains(logs, "Chromium couldn't get a network namespace of its own") {
		t.Fatalf("no fallback, or no warning\n%s", logs)
	}
	network := controlJSON(t, b, "/network")
	t.Logf("GET /network: %v", network)
	if w, _ := network["warning"].(string); network["own_namespace"] != false || !strings.Contains(w, "operation not permitted") {
		t.Errorf("GET /network = %v", network)
	}
	entrypoint := proc(b, `*browserpier-entrypoint*`, `*netns-exec*`)
	browserProc := proc(b, `"/usr/lib/chromium/chromium "*`, `*--type=*`)
	if browserProc["net"] == "" || browserProc["net"] != entrypoint["net"] {
		t.Errorf("the browser's network namespace %q, want the container's %q", browserProc["net"], entrypoint["net"])
	}
	p := b.page()
	p.Navigate("chrome://sandbox/")
	var sandbox string
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		sandbox, _ = p.Eval("document.body.innerText").(string)
		if strings.Contains(sandbox, "You are adequately sandboxed") || time.Now().After(deadline) {
			break
		}
	}
	p.Close()
	if !strings.Contains(sandbox, "You are adequately sandboxed") {
		t.Errorf("chrome://sandbox without the namespace:\n%s", sandbox)
	}
	token := s.Login(t, b.page())
	if sent := num(controlJSON(t, b, "/proxy/stats")["bytes_sent"]); sent == 0 {
		t.Error("nothing went through the forwarder")
	}
	if code := b.stop(); code != "0" {
		t.Fatalf("exit code after stop = %s, want 0\n%s", code, b.logs())
	}
	b = startBrowserWith(t, image, vol, opt)
	if got := s.Account(t, b.page()); got != token {
		t.Fatalf("after restart the site saw session %q, want %q", got, token)
	}
	b.stop()
}
