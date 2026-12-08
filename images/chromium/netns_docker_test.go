//go:build docker

package chromium

import (
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/browsertest"
)

// TestNetnsCheck runs the image's network namespace check (spike,
// entrypoint/netnscheck.go) under the browsers' exact confinement: the
// namespace builds, and a process inside, acting as a compromised
// browser would, reaches nothing but the forwarder.
func TestNetnsCheck(t *testing.T) {
	image := testImage(t)
	seccomp, err := filepath.Abs("seccomp.json")
	if err != nil {
		t.Fatal(err)
	}
	args := append([]string{"run", "--rm",
		"--security-opt", "seccomp=" + seccomp, "--security-opt", "no-new-privileges",
		"--cap-drop", "ALL", "--cap-add", "SYS_CHROOT"}, appArmor(t, image, seccomp)...)
	out, err := exec.Command("docker", append(args, image, "netns-check")...).CombinedOutput() //nolint:gosec // test arguments
	t.Logf("netns-check:\n%s", out)
	if err != nil || !strings.Contains(string(out), "netns-check: ok") {
		t.Fatalf("netns-check failed: %v", err)
	}
}

// netnsFacts is what a page and the container's /proc show of one browser.
type netnsFacts struct {
	Sandbox                 string
	OnLine                  any
	Connection              any
	ICE                     []any
	NavErrors               []string
	Browser, Renderer       map[string]string
	HelperRSS               string
	ProxyStats              map[string]any
	NetChanges              any
	BrowserNet, RendererNet string
}

// TestNetnsBrowser starts the browser with and without Chromium in its own
// network namespace (BROWSERPIER_NETNS) and compares what pages and /proc
// see; with it, a login survives a graceful stop and start.
func TestNetnsBrowser(t *testing.T) {
	image := testImage(t)
	s := browsertest.NewSite(t, browsertest.SiteHost(t))
	facts := map[string]netnsFacts{}
	for _, mode := range []string{"baseline", "netns"} {
		var env []string
		if mode == "netns" {
			env = append(env, "BROWSERPIER_NETNS=true")
		}
		vol := newVolume(t)
		b := startBrowser(t, image, vol, env...)
		facts[mode] = readNetnsFacts(t, b, s)
		if mode != "netns" {
			b.stop()
			continue
		}
		token := s.Login(t, b.page())
		if code := b.stop(); code != "0" {
			t.Fatalf("exit code after stop = %s, want 0\n%s", code, b.logs())
		}
		logs := b.logs()
		if !strings.Contains(logs, "Chromium closed") || strings.Contains(logs, "SIGTERM instead") {
			t.Fatalf("Chromium wasn't closed through CDP\n%s", logs)
		}
		b = startBrowser(t, image, vol, env...)
		if got := s.Account(t, b.page()); got != token {
			t.Fatalf("after restart the site saw session %q, want %q", got, token)
		}
		b.stop()
	}
	for mode, f := range facts {
		j, _ := json.MarshalIndent(f, "", "  ")
		t.Logf("%s:\n%s", mode, j)
	}

	n, base := facts["netns"], facts["baseline"]
	if !strings.Contains(n.Sandbox, "You are adequately sandboxed") {
		t.Errorf("chrome://sandbox in the namespace:\n%s", n.Sandbox)
	}
	for name, st := range map[string]map[string]string{"browser": n.Browser, "renderer": n.Renderer} {
		for _, k := range []string{"CapInh", "CapPrm", "CapEff", "CapAmb"} {
			if st[k] != "0000000000000000" {
				t.Errorf("%s process %s = %q, want none", name, k, st[k])
			}
		}
		if st["Uid"] != base.Browser["Uid"] || st["Gid"] != base.Browser["Gid"] {
			t.Errorf("%s process Uid %q Gid %q, want the baseline's %q %q", name, st["Uid"], st["Gid"], base.Browser["Uid"], base.Browser["Gid"])
		}
	}
	if n.BrowserNet == base.BrowserNet {
		t.Errorf("the browser is in the container's network namespace (%s)", n.BrowserNet)
	}
	if n.OnLine != true {
		t.Errorf("navigator.onLine = %v in the namespace", n.OnLine)
	}
	// Chromium adds noise to each estimate (up to 10%, per session), so
	// downlink is compared within that; the rest must match.
	nc, _ := n.Connection.(map[string]any)
	bc, _ := base.Connection.(map[string]any)
	for _, k := range []string{"type", "effectiveType", "rtt", "saveData"} {
		if nc[k] != bc[k] {
			t.Errorf("navigator.connection.%s = %v in the namespace, %v without", k, nc[k], bc[k])
		}
	}
	if nd, bd := nc["downlink"].(float64), bc["downlink"].(float64); nd < bd*0.8 || nd > bd*1.25 {
		t.Errorf("navigator.connection.downlink = %v in the namespace, %v without", nd, bd)
	}
	for _, c := range n.ICE {
		if strings.Contains(fmt.Sprint(c), "192.168.1.100") {
			t.Errorf("an ICE candidate carries the veth's address: %v", c)
		}
	}
	if len(n.NavErrors) != 0 {
		t.Errorf("page loads failed at start in the namespace: %v", n.NavErrors)
	}
	if sent, _ := n.ProxyStats["bytes_sent"].(float64); sent == 0 {
		t.Errorf("nothing went through the forwarder: %v", n.ProxyStats)
	}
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
	f.Connection = p.Eval(`(() => { const c = navigator.connection; return {type: String(c.type), effectiveType: c.effectiveType, rtt: c.rtt, downlink: c.downlink, saveData: c.saveData}; })()`)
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

	// proc is the status and network namespace of the first process whose
	// command line matches a shell case pattern and not skip, read in the
	// same pass that finds it (renderers come and go).
	proc := func(match, skip string) map[string]string {
		out, _ := exec.Command("docker", "exec", b.name, "sh", "-c", `for d in /proc/[0-9]*; do
			c=$(tr '\0' ' ' < $d/cmdline 2>/dev/null)
			case "$c" in `+skip+`) continue;; esac
			case "$c" in `+match+`) echo "pid:${d#/proc/}"; echo "net:$(readlink $d/ns/net)"; cat $d/status && break;; esac
		done; true`).CombinedOutput() //nolint:gosec // test arguments
		m := map[string]string{}
		for _, line := range strings.Split(string(out), "\n") {
			if k, v, ok := strings.Cut(line, ":"); ok {
				switch k {
				case "pid", "net", "Uid", "Gid", "CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb", "NoNewPrivs", "Seccomp", "Seccomp_filters", "VmRSS":
					m[k] = strings.TrimSpace(v)
				}
			}
		}
		return m
	}
	f.Browser = proc(`"/usr/lib/chromium/chromium "*`, `*--type=*`)
	f.Renderer = proc(`*--type=renderer*`, `*--extension-process*`)
	f.BrowserNet, f.RendererNet = f.Browser["net"], f.Renderer["net"]
	f.HelperRSS = proc(`*" netns-exec "*`, `NONE`)["VmRSS"]
	p.Navigate("chrome://sandbox/")
	for deadline := time.Now().Add(10 * time.Second); ; {
		f.Sandbox, _ = p.Eval("document.body.innerText").(string)
		if strings.Contains(f.Sandbox, "You are adequately sandboxed") || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	resp, err := b.http.Get("http://control/proxy/stats")
	if err == nil {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		_ = json.Unmarshal(body, &f.ProxyStats)
	}
	return f
}
