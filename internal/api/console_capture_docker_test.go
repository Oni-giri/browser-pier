//go:build docker

package api

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Oni-giri/browser-pier/internal/browsertest"
	"github.com/Oni-giri/browser-pier/internal/handoff"
	"github.com/Oni-giri/browser-pier/internal/profiles"
)

// TestConsoleCaptureRealChromium exercises full capture-mode console
// diagnostics and dedicated worker failures against a real Chromium container:
// disabled and Visual refusals, fallback compatibility without a recording,
// replay cutoff (no pre-start page or worker history), all levels, timestamps,
// repeat counts, cyclic objects and throwing/side-effect getters without
// invoking getters, deeper generated stacks with 1-based indices, Unicode,
// vault secret scrubbing without filter oracle, dedicated worker failures,
// navigation across pages, unrelated tab and worker isolation, human handoff
// purge with no post-handoff data, and clean target detachment.
func TestConsoleCaptureRealChromium(t *testing.T) {
	a := newRealAPI(t)

	const vaultSecret = "VaultRealDockerSecret42"

	mux := http.NewServeMux()
	mux.HandleFunc("GET /page1", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><head><title>Console Page 1</title></head><body>
<h1>Console Page 1</h1>
<button id="emitBtn" type="button">Emit live console</button>
<p id="getterStatus">getters=unchecked</p>
<script>
// Pre-start console and pre-existing worker activity must NOT replay into a later capture.
console.error('old page message');
try { new Worker('/preworker.js'); } catch (e) {}

window.__getterRan = 0;

function stackLevel1() { stackLevel2(); }
function stackLevel2() { stackLevel3(); }
function stackLevel3() { stackLevel4(); }
function stackLevel4() { stackLevel5(); }
function stackLevel5() { console.error('deep-stack-err'); }

document.getElementById('emitBtn').addEventListener('click', () => {
  console.log('live-log-entry');
  console.info('live-info-entry 漢字 🚀');

  const obj = { label: 'cyclic-ok', password: 'secret-field-val', nested: { depth1: 'ok' } };
  obj.self = obj;
  Object.defineProperty(obj, 'sideEffect', {
    enumerable: true,
    get() { window.__getterRan++; return 'SHOULD_NEVER_RUN'; }
  });
  Object.defineProperty(obj, 'boom', {
    enumerable: true,
    get() { window.__getterRan++; throw new Error('getter-threw'); }
  });
  console.debug('preview-check', obj);
  document.getElementById('getterStatus').textContent = 'getters=' + window.__getterRan;

  for (let i=0; i<3; i++) console.warn('repeat-tick');

  stackLevel1();
  console.log('vault-msg `+vaultSecret+`');
  Promise.reject(new Error('rejected-live-promise'));
  new Worker('/worker.js');

  setTimeout(() => {
    document.getElementById('getterStatus').textContent = 'getters=' + window.__getterRan;
  }, 50);
});
</script>
</body></html>`)
	})
	mux.HandleFunc("GET /preworker.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		_, _ = io.WriteString(w, `console.error('prestart-worker-should-not-replay');`)
	})
	mux.HandleFunc("GET /worker.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		_, _ = io.WriteString(w, `
console.warn('worker-live-warn');
setTimeout(() => { throw new Error('worker-live-crash'); }, 50);
`)
	})
	mux.HandleFunc("GET /page2", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><head><title>Console Page 2</title></head><body>
<h1>Console Page 2</h1>
<script>
console.log('page2-nav-log');
new Worker('/worker2.js');
</script>
</body></html>`)
	})
	mux.HandleFunc("GET /worker2.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		_, _ = io.WriteString(w, `setTimeout(() => { throw new Error('worker2-after-nav-crash'); }, 50);`)
	})
	mux.HandleFunc("GET /unrelated", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><head><title>Unrelated Tab</title></head><body>
<h1>Unrelated Tab</h1>
<script>
console.error('unrelated-tab-secret');
new Worker('/unrelated-worker.js');
</script>
</body></html>`)
	})
	mux.HandleFunc("GET /unrelated-worker.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		_, _ = io.WriteString(w, `setTimeout(() => { throw new Error('unrelated-worker-crash'); }, 30);`)
	})

	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	baseURL := "http://" + net.JoinHostPort(browsertest.SiteHost(t), strconv.Itoa(ln.Addr().(*net.TCPAddr).Port))

	name := fmt.Sprintf("con%d", time.Now().UnixNano()%1e9)
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "browserpier-"+name).Run() })

	if code := a.do(http.MethodPost, "/api/profiles", fmt.Sprintf(`{"name": %q, "default_mode": "api", "screen": {"width": 1280, "height": 800}}`, name), nil); code != http.StatusCreated {
		t.Fatalf("create profile: %d", code)
	}
	a.allowLocalNetwork(t, name)

	// 1. Disabled DevTools profile refuses console with 403.
	var s sessionJSON
	if code := a.do(http.MethodPost, "/api/sessions", fmt.Sprintf(`{"profile": %q}`, name), &s); code != http.StatusCreated {
		t.Fatalf("start (devtools off): %d", code)
	}
	var errOut map[string]string
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/console", `{}`, &errOut); code != http.StatusForbidden {
		t.Fatalf("disabled devtools console: %d %+v, want 403", code, errOut)
	}
	if code := a.do(http.MethodDelete, "/api/sessions/"+s.ID, "", nil); code != http.StatusOK {
		t.Fatalf("stop before enabling devtools: %d", code)
	}

	// Enable DevTools and link handoff policy, then start API session.
	p, err := a.m.Profiles().Get(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	p.DevTools = true
	p.HandoffPolicy = profiles.PolicyLink
	if _, err := a.m.Profiles().Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if code := a.do(http.MethodPost, "/api/sessions", fmt.Sprintf(`{"profile": %q}`, name), &s); code != http.StatusCreated {
		t.Fatalf("start (devtools on): %d", code)
	}
	if err := a.m.RegisterSecret(s.ID, vaultSecret); err != nil {
		t.Fatal(err)
	}

	debugPath := "/api/sessions/" + s.ID + "/debug"
	consolePath := "/api/sessions/" + s.ID + "/console"
	var out map[string]string

	// 2. Navigate to /page1 so pre-start console + pre-existing worker emit BEFORE capture starts.
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/navigate", fmt.Sprintf(`{"url": %q}`, baseURL+"/page1"), &out); code != http.StatusOK {
		t.Fatalf("navigate page1: %d %+v", code, out)
	}
	// Fallback console without a recording still works and sees prestart error.
	if code := a.do(http.MethodPost, consolePath, `{}`, &out); code != http.StatusOK || !strings.Contains(out["text"], "Retained tab events only.") || !strings.Contains(out["text"], "old page message") {
		t.Fatalf("fallback console before debug start: %d\n%s", code, out["text"])
	}

	// 3. Start bounded debug capture on t1; pre-start history must NOT replay.
	if code := a.do(http.MethodPost, debugPath, `{"action":"start","ttl_seconds":300}`, &out); code != http.StatusOK || !strings.Contains(out["text"], "state: active") {
		t.Fatalf("debug start: %d %+v", code, out)
	}

	// 4. Trigger live page console, previews, cyclic/getter objects, repeats, deep stack, rejection, and dedicated worker.
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/act", `{"steps":[{"action":"click","target":"role=button[name=\"Emit live console\"]","pace":"instant"}]}`, &out); code != http.StatusOK {
		t.Fatalf("click emit button: %d %+v", code, out)
	}

	// Open an unrelated second tab t2 with its own console error and dedicated worker.
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/tabs", fmt.Sprintf(`{"action":"new","url":%q}`, baseURL+"/unrelated"), &out); code != http.StatusOK {
		t.Fatalf("open unrelated tab: %d %+v", code, out)
	}
	// Switch back to t1 so subsequent commands target t1.
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/tabs", `{"action":"switch","id":"t1"}`, &out); code != http.StatusOK {
		t.Fatalf("switch back to t1: %d %+v", code, out)
	}

	// Wait until both page rejection and dedicated worker crash appear in browser_console.
	deadline := time.Now().Add(10 * time.Second)
	var consoleText string
	for {
		if code := a.do(http.MethodPost, consolePath, `{"limit":100}`, &out); code != http.StatusOK {
			t.Fatalf("console during capture: %d %+v", code, out)
		}
		consoleText = out["text"]
		if strings.Contains(consoleText, "worker-live-crash") && strings.Contains(consoleText, "rejected-live-promise") && strings.Contains(consoleText, "deep-stack-err") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for live console + worker events:\n%s", consoleText)
		}
		time.Sleep(150 * time.Millisecond)
	}

	if !strings.HasPrefix(consoleText, "<untrusted-content-") || !utf8.ValidString(consoleText) {
		t.Fatalf("console output unfenced or invalid UTF-8:\n%s", consoleText)
	}
	for _, want := range []string{
		"source: debug recording ",
		"[page] log live-log-entry",
		"[page] info live-info-entry 漢字 🚀",
		"[page] debug preview-check ",
		"label: \"cyclic-ok\"",
		"password: [redacted]",
		"[page] warning repeat-tick (x3",
		"[page] error deep-stack-err",
		"stackLevel5 (",
		"stackLevel1 (",
		"[page] log vault-msg <hidden>",
		"[page] rejection Error: rejected-live-promise",
		"[worker ",
		"/worker.js] warning worker-live-warn",
		"worker-live-crash",
	} {
		if !strings.Contains(consoleText, want) {
			t.Errorf("console capture missing %q:\n%s", want, consoleText)
		}
	}
	for _, forbidden := range []string{
		"old page message",
		"prestart-worker-should-not-replay",
		"unrelated-tab-secret",
		"unrelated-worker-crash",
		"SHOULD_NEVER_RUN",
		"getter-threw",
		"secret-field-val",
		vaultSecret,
	} {
		if strings.Contains(consoleText, forbidden) {
			t.Errorf("console capture leaked %q:\n%s", forbidden, consoleText)
		}
	}

	// Confirm via page DOM that neither throwing nor side-effect getters ever ran.
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/extract", `{"schema":{"status":"#getterStatus"}}`, &out); code != http.StatusOK || !strings.Contains(out["text"], "getters=0") {
		t.Fatalf("page getters unexpectedly executed: code=%d out=%s", code, out["text"])
	}

	// Verify REST filters (context=worker, levels, text, and no secret oracle).
	if code := a.do(http.MethodPost, consolePath, `{"context":"worker"}`, &out); code != http.StatusOK || !strings.Contains(out["text"], "worker-live-crash") || strings.Contains(out["text"], "live-log-entry") {
		t.Fatalf("context=worker filter failed: %d\n%s", code, out["text"])
	}
	if code := a.do(http.MethodPost, consolePath, `{"levels":["rejection"],"text":"rejected-live"}`, &out); code != http.StatusOK || !strings.Contains(out["text"], "rejected-live-promise") || strings.Contains(out["text"], "repeat-tick") {
		t.Fatalf("level+text filter failed: %d\n%s", code, out["text"])
	}
	if code := a.do(http.MethodPost, consolePath, fmt.Sprintf(`{"text":%q}`, vaultSecret), &out); code != http.StatusOK || !strings.Contains(out["text"], "(no matching console events)") {
		t.Fatalf("text filter acted as secret oracle: %d\n%s", code, out["text"])
	}

	// 5. Navigate t1 to /page2 and confirm capture continues across navigation and new dedicated worker.
	cursorRE := regexp.MustCompile(`last_event_id: ([a-z][a-z0-9]{3}-g\d+-e\d+)`)
	cm := cursorRE.FindStringSubmatch(consoleText)
	if len(cm) < 2 {
		t.Fatalf("missing last_event_id in:\n%s", consoleText)
	}
	cursorBeforeNav := cm[1]

	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/navigate", fmt.Sprintf(`{"url": %q}`, baseURL+"/page2"), &out); code != http.StatusOK {
		t.Fatalf("navigate page2: %d %+v", code, out)
	}
	deadline = time.Now().Add(10 * time.Second)
	for {
		if code := a.do(http.MethodPost, consolePath, fmt.Sprintf(`{"after":%q,"limit":100}`, cursorBeforeNav), &out); code != http.StatusOK {
			t.Fatalf("console after nav: %d %+v", code, out)
		}
		if strings.Contains(out["text"], "page2-nav-log") && strings.Contains(out["text"], "worker2-after-nav-crash") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for post-nav console + worker2:\n%s", out["text"])
		}
		time.Sleep(150 * time.Millisecond)
	}
	if strings.Contains(out["text"], "live-log-entry") {
		t.Fatalf("after cursor included pre-nav entry:\n%s", out["text"])
	}

	// 6. Human handoff purge & no post-handoff data.
	var ho struct {
		ID string `json:"id"`
	}
	if code := a.do(http.MethodPost, "/api/sessions/"+s.ID+"/handoff", `{"reason":"manual_step","detail":"console handoff purge"}`, &ho); code != http.StatusCreated || ho.ID == "" {
		t.Fatalf("open handoff: %d %+v", code, ho)
	}
	const holder = "test person"
	h, err := a.ho.Get(context.Background(), ho.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.ho.Unlock(context.Background(), h, holder); err != nil {
		t.Fatal(err)
	}
	epoch, ok := a.m.HelpEpoch(s.ID)
	if !ok {
		t.Fatal("no open handoff")
	}
	if _, err := a.m.TakeControlTurnByLink(s.ID, holder, epoch); err != nil {
		t.Fatal(err)
	}
	sock := a.m.Layout().ControlSocket(s.Profile)
	for _, target := range targets(t, sock) {
		if (target.Type == "page" || target.Type == "worker" || target.Type == "service_worker") && target.Attached {
			t.Fatalf("target (%s) remained attached during human control", target.Type)
		}
	}
	if code := a.do(http.MethodPost, consolePath, `{}`, &errOut); code != http.StatusConflict {
		t.Fatalf("console during human control: %d %+v, want 409", code, errOut)
	}
	if _, err := a.ho.Finish(context.Background(), h, handoff.Done, "returned"); err != nil {
		t.Fatal(err)
	}
	a.m.ReleaseControl(s.ID)

	// After handback: purged, intervened, zero pre-handoff console entries, stale cursor 409.
	if code := a.do(http.MethodPost, consolePath, `{}`, &out); code != http.StatusOK || !strings.Contains(out["text"], "state: intervened") || strings.Contains(out["text"], "page2-nav-log") || strings.Contains(out["text"], "worker2-after-nav-crash") {
		t.Fatalf("console after handback: %d\n%s", code, out["text"])
	}
	if code := a.do(http.MethodPost, consolePath, fmt.Sprintf(`{"after":%q}`, cursorBeforeNav), &errOut); code != http.StatusConflict {
		t.Fatalf("stale cursor after handoff: %d %+v, want 409", code, errOut)
	}

	// Explicit restart after handoff does not replay pre-handoff page2 console history.
	if code := a.do(http.MethodPost, debugPath, `{"action":"start"}`, &out); code != http.StatusOK {
		t.Fatalf("restart after handoff: %d %+v", code, out)
	}
	if code := a.do(http.MethodPost, consolePath, `{}`, &out); code != http.StatusOK || strings.Contains(out["text"], "page2-nav-log") {
		t.Fatalf("post-handoff capture replayed pre-handoff console: %d\n%s", code, out["text"])
	}
	if code := a.do(http.MethodPost, debugPath, `{"action":"stop"}`, &out); code != http.StatusOK {
		t.Fatalf("stop final capture: %d %+v", code, out)
	}
	for _, target := range targets(t, sock) {
		if (target.Type == "page" || target.Type == "worker" || target.Type == "service_worker") && target.Attached {
			t.Fatalf("target (%s) remained attached after debug stop", target.Type)
		}
	}
	if code := a.do(http.MethodDelete, "/api/sessions/"+s.ID, "", nil); code != http.StatusOK {
		t.Fatalf("stop API session: %d", code)
	}

	// 7. Visual mode refuses console even on a DevTools-enabled profile.
	var vis sessionJSON
	if code := a.do(http.MethodPost, "/api/sessions", fmt.Sprintf(`{"profile": %q, "mode": "visual"}`, name), &vis); code != http.StatusCreated {
		t.Fatalf("start visual session: %d %+v", code, vis)
	}
	if code := a.do(http.MethodPost, "/api/sessions/"+vis.ID+"/console", `{}`, &errOut); code != http.StatusConflict || !strings.Contains(errOut["error"], "Visual mode") {
		t.Fatalf("console in Visual mode: %d %+v", code, errOut)
	}
	if code := a.do(http.MethodDelete, "/api/sessions/"+vis.ID, "", nil); code != http.StatusOK {
		t.Fatalf("stop visual session: %d", code)
	}
}
