package browsertest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// Signals are what a bot-detection script reads from a page: the checks
// public test pages (sannysoft, CreepJS, BotD) make, reported back by the
// page itself so a test needn't touch it over CDP.
type Signals struct {
	// Webdriver is navigator.webdriver.
	Webdriver bool `json:"webdriver"`
	// CDPRuntime: a CDP client has the Runtime domain enabled on the page,
	// seen by console.debug reading an Error's stack for the inspector.
	// Chromium has since closed that leak (it stays false in 156 even with
	// Runtime enabled); kept for older browsers.
	CDPRuntime bool `json:"cdpRuntime"`
	// AutomationGlobals are window properties drivers leave (cdc_…,
	// __playwright…, __puppeteer…).
	AutomationGlobals []string `json:"automationGlobals"`
	UserAgent         string   `json:"userAgent"`
	Brands            []string `json:"brands"`
	Plugins           int      `json:"plugins"`
	Languages         []string `json:"languages"`
	// IntlLocale is Intl's default locale: Chromium's interface language.
	// A person's browser agrees with Languages[0].
	IntlLocale string `json:"intlLocale"`
	Chrome     bool   `json:"chrome"` // window.chrome exists
	// OuterWidth and OuterHeight are read as the page's first script runs,
	// when headless (and pages opened over CDP) report 0; AfterLoad once
	// it has loaded.
	OuterWidth           int  `json:"outerWidth"`
	OuterHeight          int  `json:"outerHeight"`
	OuterWidthAfterLoad  int  `json:"outerWidthAfterLoad"`
	OuterHeightAfterLoad int  `json:"outerHeightAfterLoad"`
	HasFocus             bool `json:"hasFocus"`
	ScreenWidth          int  `json:"screenWidth"`
	ScreenHeight         int  `json:"screenHeight"`
	// AvailWidth and AvailHeight are the screen less what a taskbar
	// reserves; a desktop with no panel (headless, bare Xvfb) has them
	// equal to the screen.
	AvailWidth    int    `json:"availWidth"`
	AvailHeight   int    `json:"availHeight"`
	WebGLVendor   string `json:"webglVendor"`
	WebGLRenderer string `json:"webglRenderer"`
	// WebGL2Renderer is the same read from a webgl2 context, empty if
	// there's none.
	WebGL2Renderer string `json:"webgl2Renderer"`
	// NotificationPermission and PermissionQuery disagree (denied and
	// prompt) in headless Chrome.
	NotificationPermission string `json:"notificationPermission"`
	PermissionQuery        string `json:"permissionQuery"`
	HardwareConcurrency    int    `json:"hardwareConcurrency"`
	DeviceMemory           int    `json:"deviceMemory"`
	TimeZone               string `json:"timeZone"`
	Voices                 int    `json:"voices"`
}

// Detector serves a page that collects Signals and posts them back, one
// (InputURL) that records the input events a page sees, and a continuous
// CDP detector (CDPURL).
type Detector struct {
	URL     string
	reports chan Signals

	mu     sync.Mutex
	events []InputEvent
	// value is the input recorder's textarea's text as the page last
	// reported it, and valueSeq that report's number: reports can arrive
	// out of order.
	value    string
	valueSeq int
	// cdpHits is what the CDP detector page found since ResetCDP, and
	// cdpTicks how many checks each of its threads ran ("main", "worker").
	cdpHits  []Hit
	cdpTicks map[string]int
}

// InputEvent is a mouse or key event as a page's own script records it.
type InputEvent struct {
	N    int     `json:"n"`    // the order the page saw it in
	Type string  `json:"type"` // mousemove, mousedown, mouseup, keydown or keyup
	T    float64 `json:"t"`    // its timeStamp, in milliseconds
	X    float64 `json:"x"`    // clientX and clientY, for mouse events
	Y    float64 `json:"y"`
	Key  string  `json:"key"`
	// Code and KeyCode are a key event's code and keyCode: which key the
	// page thinks it was.
	Code    string `json:"code"`
	KeyCode int    `json:"keyCode"`
	// Target is the id of the element under it, if it has one.
	Target  string `json:"target"`
	Trusted bool   `json:"trusted"` // isTrusted
}

// inputPage records every mouse and key event, in the capture phase, and
// posts them back in batches, and reports its textarea's text whenever it
// changes (Value). Its textarea (#text) fills the top 40% of the
// viewport; buttons #a and #b sit 400 px apart, below it.
const inputPage = `<!doctype html><title>Input recorder</title>
<style>html, body { margin: 0; height: 100%; } #text { position: fixed; left: 0; top: 0; width: 100%; height: 40%; box-sizing: border-box; font-size: 16px; }
button { position: fixed; top: 70%; width: 120px; height: 40px; } #a { left: 200px; } #b { left: 600px; }</style>
<textarea id="text" aria-label="Text"></textarea><button id="a">Button A</button><button id="b">Button B</button>
<script>
let n = 0, batch = [];
for (const type of ['mousemove', 'mousedown', 'mouseup', 'keydown', 'keyup']) {
  addEventListener(type, e => batch.push({n: n++, type, t: e.timeStamp, x: e.clientX || 0, y: e.clientY || 0,
    key: e.key || '', code: e.code || '', keyCode: e.keyCode || 0, target: (e.target && e.target.id) || '', trusted: e.isTrusted}), true);
}
setInterval(() => {
  if (!batch.length) return;
  const b = batch; batch = [];
  fetch('/events', {method: 'POST', body: JSON.stringify(b), keepalive: true});
}, 100);
const text = document.getElementById('text');
let seq = 0, last = '';
setInterval(() => {
  if (text.value === last) return;
  last = text.value;
  fetch('/value', {method: 'POST', body: JSON.stringify({seq: ++seq, value: last}), keepalive: true});
}, 50);
</script>`

// detectPage runs its checks on load, waits for the console check to be
// read, then reports; it also shows the results, for screenshots.
const detectPage = `<!doctype html><title>Detector</title><pre id="out">checking…</pre><script>
(async () => {
  const s = {};
  s.webdriver = navigator.webdriver === true;
  // Only a CDP client with Runtime enabled serializes console arguments,
  // which reads the error's stack.
  let cdp = false;
  const e = new Error();
  Object.defineProperty(e, 'stack', { get() { cdp = true; return ''; } });
  console.debug(e);
  s.automationGlobals = Object.getOwnPropertyNames(window).filter(k => /^(cdc_|\$cdc_|__playwright|__pw|__puppeteer|__selenium|__webdriver|domAutomation)/.test(k));
  s.userAgent = navigator.userAgent;
  s.brands = (navigator.userAgentData?.brands || []).map(b => b.brand);
  s.plugins = navigator.plugins.length;
  s.languages = [...navigator.languages];
  s.intlLocale = Intl.DateTimeFormat().resolvedOptions().locale;
  s.chrome = typeof window.chrome === 'object' && window.chrome !== null;
  s.outerWidth = outerWidth; s.outerHeight = outerHeight;
  s.screenWidth = screen.width; s.screenHeight = screen.height;
  s.availWidth = screen.availWidth; s.availHeight = screen.availHeight;
  try {
    const gl = document.createElement('canvas').getContext('webgl');
    const ext = gl.getExtension('WEBGL_debug_renderer_info');
    s.webglVendor = gl.getParameter(ext.UNMASKED_VENDOR_WEBGL);
    s.webglRenderer = gl.getParameter(ext.UNMASKED_RENDERER_WEBGL);
  } catch (err) { s.webglVendor = 'none: ' + err; }
  try {
    const gl2 = document.createElement('canvas').getContext('webgl2');
    const ext2 = gl2.getExtension('WEBGL_debug_renderer_info');
    s.webgl2Renderer = gl2.getParameter(ext2.UNMASKED_RENDERER_WEBGL);
  } catch (err) { s.webgl2Renderer = ''; }
  s.notificationPermission = Notification.permission;
  s.permissionQuery = (await navigator.permissions.query({ name: 'notifications' })).state;
  s.hardwareConcurrency = navigator.hardwareConcurrency || 0;
  s.deviceMemory = navigator.deviceMemory || 0;
  s.timeZone = Intl.DateTimeFormat().resolvedOptions().timeZone;
  await new Promise(r => { speechSynthesis.onvoiceschanged = r; setTimeout(r, 1000); });
  if (document.readyState !== 'complete') await new Promise(r => addEventListener('load', r));
  s.outerWidthAfterLoad = outerWidth; s.outerHeightAfterLoad = outerHeight;
  s.hasFocus = document.hasFocus();
  s.voices = speechSynthesis.getVoices().length;
  s.cdpRuntime = cdp;
  document.getElementById('out').textContent = JSON.stringify(s, null, 2);
  await fetch('/report', { method: 'POST', body: JSON.stringify(s) });
})();
</script>`

// NewDetector serves the detection page on every interface; host is how
// the browser container reaches this machine.
func NewDetector(t *testing.T, host string) *Detector {
	t.Helper()
	d := &Detector{reports: make(chan Signals, 4), cdpTicks: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, detectPage)
	})
	mux.HandleFunc("GET /input", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, inputPage)
	})
	mux.HandleFunc("POST /events", func(w http.ResponseWriter, r *http.Request) {
		var batch []InputEvent
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&batch); err != nil {
			t.Errorf("input events: %v", err)
			return
		}
		d.mu.Lock()
		d.events = append(d.events, batch...)
		d.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /value", func(w http.ResponseWriter, r *http.Request) {
		var v struct {
			Seq   int    `json:"seq"`
			Value string `json:"value"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&v); err != nil {
			t.Errorf("textarea value: %v", err)
			return
		}
		d.mu.Lock()
		if v.Seq > d.valueSeq {
			d.value, d.valueSeq = v.Value, v.Seq
		}
		d.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /cdp", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, cdpPage)
	})
	mux.HandleFunc("POST /cdp/report", func(w http.ResponseWriter, r *http.Request) {
		var rep struct {
			Where string `json:"where"`
			Ticks int    `json:"ticks"`
			Found map[string]struct {
				N int    `json:"n"`
				D string `json:"d"`
			} `json:"found"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&rep); err != nil {
			t.Errorf("CDP detector report: %v", err)
			return
		}
		d.mu.Lock()
		d.cdpTicks[rep.Where] += rep.Ticks
		for _, kind := range slices.Sorted(maps.Keys(rep.Found)) {
			f := rep.Found[kind]
			d.cdpHits = append(d.cdpHits, Hit{Kind: kind, Where: rep.Where, Detail: fmt.Sprintf("%d of %d checks %s", f.N, rep.Ticks, f.D)})
		}
		d.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /report", func(w http.ResponseWriter, r *http.Request) {
		var s Signals
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&s); err != nil {
			t.Errorf("detector report: %v", err)
			return
		}
		select {
		case d.reports <- s:
		default:
		}
		w.WriteHeader(http.StatusNoContent)
	})
	ln, err := net.Listen("tcp", ":0") //nolint:gosec // the browser container reaches it over the bridge
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	d.URL = fmt.Sprintf("http://%s:%d/", host, ln.Addr().(*net.TCPAddr).Port)
	return d
}

// InputURL is the input recorder's page.
func (d *Detector) InputURL() string { return d.URL + "input" }

// Events returns the input events recorded so far, in the order the page
// saw them.
func (d *Detector) Events() []InputEvent {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := slices.Clone(d.events)
	slices.SortFunc(out, func(a, b InputEvent) int { return a.N - b.N })
	return out
}

// ResetEvents forgets the events recorded so far.
func (d *Detector) ResetEvents() {
	d.mu.Lock()
	d.events = nil
	d.mu.Unlock()
}

// Value is the input recorder's textarea's text, as the page last
// reported it (within about 50 ms of a change).
func (d *Detector) Value() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.value
}

// WaitEvents waits up to 20 s until the events recorded satisfy done, and
// returns them.
func (d *Detector) WaitEvents(t *testing.T, what string, done func([]InputEvent) bool) []InputEvent {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		ev := d.Events()
		if done(ev) {
			return ev
		}
		if time.Now().After(deadline) {
			t.Fatalf("the input recorder never saw %s; it has %d events", what, len(ev))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Report waits for the page's next report.
func (d *Detector) Report(t *testing.T) Signals {
	t.Helper()
	select {
	case s := <-d.reports:
		return s
	case <-time.After(45 * time.Second):
		t.Fatal("the detection page never reported")
		return Signals{}
	}
}

// cdpPage is the continuous CDP detector: every 20 ms, on its main
// thread and in a dedicated worker, it runs the checks pages use to spot
// an attached CDP client, and reports every 250 ms how many checks each
// thread ran and what they found. Its text field (#user, focused on load)
// gives a checker something to read.
//
// The checks:
//   - prepare-stack: a fresh Error logged with console.debug, with an
//     Error.prepareStackTrace hook in place for that one call. The page
//     never reads the error's stack, so nothing formats it unless a
//     client has the Runtime domain enabled on that thread: the
//     inspector then describes the logged error, which formats its stack
//     and calls the hook. Measured on Chromium 156 (2026-12-08): every
//     check while Runtime is enabled, none otherwise. It is what still
//     catches Runtime.enable since the stack getter below stopped.
//   - stack-getter: a getter on a logged Error's own stack, the classic
//     Runtime.enable leak; Chromium 156 no longer calls it. Kept for
//     other browsers.
//   - debugger-pause: a debugger statement that takes over 500 ms, which
//     it only does while a client has the Debugger domain enabled (the
//     page stays paused there until the client resumes it). The margin
//     keeps a busy host's scheduling stalls out.
//   - webdriver: navigator.webdriver.
//
// On the main thread it also lists automation globals (cdc_…,
// __playwright…, __puppeteer…), as automation-globals. Getters on an
// Error's message or name, a Symbol.toStringTag getter, a function's own
// toString and an array element's getter aren't checked: Chromium's
// console reads them on every call, attached or not.
const cdpPage = `<!doctype html><title>CDP detector</title>
<style>body{font:16px sans-serif;margin:20px}input{display:block;margin:10px 0;font-size:18px;padding:6px;width:400px}</style>
<label for="user">User</label><input id="user" name="user" autocomplete="username" autofocus>
<script>
const probe = String.raw` + "`" + `
function cdpProbe(where, send) {
  let ticks = 0, found = {};
  const hit = (k, d) => { found[k] = found[k] || {n: 0, d: ''}; found[k].n++; if (d) found[k].d = String(d); };
  setInterval(() => {
    ticks++;
    let formatted = false;
    const saved = Error.prepareStackTrace;
    Error.prepareStackTrace = () => { formatted = true; return ''; };
    try { console.debug(new Error('probe')); } finally { Error.prepareStackTrace = saved; }
    if (formatted) hit('prepare-stack');
    const e = new Error('probe');
    let read = false;
    Object.defineProperty(e, 'stack', {configurable: true, get() { read = true; return ''; }});
    console.debug(e);
    if (read) hit('stack-getter');
    const t0 = performance.now();
    debugger;
    const paused = performance.now() - t0;
    if (paused > 500) hit('debugger-pause', paused.toFixed(0) + ' ms');
    if (navigator.webdriver) hit('webdriver');
    if (typeof window !== 'undefined') {
      const g = Object.getOwnPropertyNames(window).filter(k => /^(cdc_|\$cdc_|__playwright|__pw|__puppeteer|__selenium|__webdriver|domAutomation)/.test(k));
      if (g.length) hit('automation-globals', g.join(','));
    }
  }, 20);
  setInterval(() => { send({where, ticks, found}); ticks = 0; found = {}; }, 250);
}
` + "`" + `;
const post = r => fetch('/cdp/report', {method: 'POST', body: JSON.stringify(r)}).catch(() => {});
new Function(probe + ' return cdpProbe;')()('main', post);
const worker = new Worker(URL.createObjectURL(new Blob([probe + ' cdpProbe("worker", r => postMessage(r));'], {type: 'text/javascript'})));
worker.onmessage = e => post(e.data);
</script>`

// CDPURL is the continuous CDP detector's page (cdpPage).
func (d *Detector) CDPURL() string { return d.URL + "cdp" }

// CDPHits returns what the CDP detector found since ResetCDP, one hit per
// kind, thread and report (its detail counts the checks that found it).
func (d *Detector) CDPHits() []Hit {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.cdpHits)
}

// CDPKinds returns the distinct kinds the CDP detector found, as
// "kind@where", in order of first sight.
func (d *Detector) CDPKinds() []string { return kinds(d.CDPHits()) }

// CDPTicks counts the checks each of the CDP detector's threads ran since
// ResetCDP.
func (d *Detector) CDPTicks() (main, worker int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cdpTicks["main"], d.cdpTicks["worker"]
}

// ResetCDP forgets the CDP detector's hits and checks so far.
func (d *Detector) ResetCDP() {
	d.mu.Lock()
	d.cdpHits, d.cdpTicks = nil, map[string]int{}
	d.mu.Unlock()
}

// WaitCDPTicks waits until both of the CDP detector's threads have run at
// least n checks since ResetCDP, so what was done has been looked at.
func (d *Detector) WaitCDPTicks(t testing.TB, n int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		m, w := d.CDPTicks()
		if m >= n && w >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the CDP detector ran %d checks on its main thread and %d in its worker in 30 s, want %d each", m, w, n)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// AttachLikePlaywright is the CDP detector's positive control: it does
// what Playwright does to a page when it connects, over a browser-level
// connection through the control socket. It attaches to the first page
// whose URL contains urlPart (flat session) and enables Runtime and Page
// there; with workers, it also auto-attaches to the page's workers and
// enables Runtime in each, as Playwright does to report their console.
// It stays attached until the returned func is called.
func AttachLikePlaywright(t testing.TB, control *http.Client, urlPart string, workers bool) (detach func()) {
	t.Helper()
	resp, err := control.Get("http://control/cdp/json/version")
	if err != nil {
		t.Fatal(err)
	}
	var v struct{ WebSocketDebuggerURL string }
	err = json.NewDecoder(resp.Body).Decode(&v)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	i := strings.Index(v.WebSocketDebuggerURL, "/devtools/")
	if i < 0 {
		t.Fatalf("webSocketDebuggerUrl %q has no /devtools/ path", v.WebSocketDebuggerURL)
	}
	path := v.WebSocketDebuggerURL[i:]
	ctx, cancel := context.WithCancel(context.Background())
	//nolint:bodyclose // after an upgrade the connection owns the body
	conn, _, err := websocket.Dial(ctx, "ws://control/cdp"+path, &websocket.DialOptions{HTTPClient: control})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	conn.SetReadLimit(64 << 20)
	pw := &playwrightLike{conn: conn, ctx: ctx, waiting: map[int]chan json.RawMessage{}}
	go pw.read()
	stop := func() {
		cancel()
		_ = conn.CloseNow()
	}
	var targets struct {
		TargetInfos []struct{ TargetID, Type, URL string }
	}
	if err := pw.call("", "Target.getTargets", nil, &targets); err != nil {
		stop()
		t.Fatal(err)
	}
	id := ""
	for _, ti := range targets.TargetInfos {
		if ti.Type == "page" && strings.Contains(ti.URL, urlPart) {
			id = ti.TargetID
			break
		}
	}
	if id == "" {
		stop()
		t.Fatalf("no page matching %q", urlPart)
	}
	var att struct{ SessionID string }
	if err := pw.call("", "Target.attachToTarget", map[string]any{"targetId": id, "flatten": true}, &att); err != nil {
		stop()
		t.Fatalf("attach to the page at %q: %v", urlPart, err)
	}
	for _, m := range []string{"Runtime.enable", "Page.enable"} {
		if err := pw.call(att.SessionID, m, nil, nil); err != nil {
			stop()
			t.Fatalf("%s: %v", m, err)
		}
	}
	if workers {
		pw.workers.Store(true)
		if err := pw.call(att.SessionID, "Target.setAutoAttach", map[string]any{"autoAttach": true, "waitForDebuggerOnStart": false, "flatten": true}, nil); err != nil {
			stop()
			t.Fatalf("Target.setAutoAttach: %v", err)
		}
	}
	return stop
}

// playwrightLike is AttachLikePlaywright's connection: calls wait for
// their answer, and a worker attached on its own gets Runtime enabled.
type playwrightLike struct {
	conn    *websocket.Conn
	ctx     context.Context
	workers atomic.Bool

	mu      sync.Mutex
	id      int
	waiting map[int]chan json.RawMessage
}

func (p *playwrightLike) call(session, method string, params, out any) error {
	p.mu.Lock()
	p.id++
	id := p.id
	ch := make(chan json.RawMessage, 1)
	p.waiting[id] = ch
	p.mu.Unlock()
	msg := map[string]any{"id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	if session != "" {
		msg["sessionId"] = session
	}
	b, _ := json.Marshal(msg)
	ctx, cancel := context.WithTimeout(p.ctx, 10*time.Second)
	defer cancel()
	defer func() {
		p.mu.Lock()
		delete(p.waiting, id) // gone already if answered; otherwise nothing waits any more
		p.mu.Unlock()
	}()
	if err := p.conn.Write(ctx, websocket.MessageText, b); err != nil {
		return err
	}
	select {
	case r := <-ch:
		var resp struct {
			Result json.RawMessage
			Error  *struct{ Message string }
		}
		_ = json.Unmarshal(r, &resp)
		if resp.Error != nil {
			return fmt.Errorf("%s", resp.Error.Message)
		}
		if out != nil {
			return json.Unmarshal(resp.Result, out)
		}
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%s: %w", method, ctx.Err())
	}
}

func (p *playwrightLike) read() {
	for {
		_, data, err := p.conn.Read(p.ctx)
		if err != nil {
			return
		}
		var m struct {
			ID     int
			Method string
			Params struct {
				SessionID  string
				TargetInfo struct{ Type string }
			}
		}
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		if m.ID != 0 {
			p.mu.Lock()
			ch := p.waiting[m.ID]
			delete(p.waiting, m.ID)
			p.mu.Unlock()
			if ch != nil {
				ch <- data
			}
			continue
		}
		if m.Method == "Target.attachedToTarget" && m.Params.TargetInfo.Type == "worker" && p.workers.Load() {
			go func() { _ = p.call(m.Params.SessionID, "Runtime.enable", nil, nil) }()
		}
	}
}
