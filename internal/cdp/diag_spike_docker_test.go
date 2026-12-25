//go:build docker

// Agent diagnostics research spike: what Chromium can report after a failed
// action, with the page tools' current CDP use and with an experimental
// observer that exists only in this test. Nothing here changes what
// BrowserPier does. Run it with BROWSERPIER_DIAG_SPIKE=1; the decision record
// is docs/decisions/agent-diagnostics.md.
package cdp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Oni-giri/browser-pier/internal/browsertest"
	"github.com/Oni-giri/browser-pier/internal/cdp"
)

// diagList is the page tools' kind of access: reads, isolated worlds and
// CDP input, never an enable. It is what "a read after the action using
// currently permitted methods" may use.
var diagList = cdp.NewAllowList("diag-spike",
	"Target.getTargets", "Target.attachToTarget", "Target.detachFromTarget",
	"Page.getFrameTree", "Page.createIsolatedWorld", "Page.navigate", "Page.reload", "Page.getNavigationHistory",
	"Runtime.evaluate", "Runtime.callFunctionOn", "Runtime.releaseObject",
	"DOM.resolveNode", "DOM.describeNode", "DOM.getContentQuads",
	"Accessibility.getFullAXTree", "DOMSnapshot.captureSnapshot",
	"Input.dispatchMouseEvent")

// ---------------------------------------------------------------- fixture

type hit struct {
	At     time.Time
	Method string
	Path   string
	Status int
}

// diagSite is the synthetic fixture: a page whose Download button fails in
// every way an agent can't see on screen, with every request counted on
// the server.
type diagSite struct {
	mu     sync.Mutex
	hits   []hit
	url    string // same origin as the page
	cross  string // another origin (another port)
	closed string // an origin that refuses connections
}

func (d *diagSite) record(r *http.Request, status int) {
	d.mu.Lock()
	d.hits = append(d.hits, hit{time.Now(), r.Method, r.URL.Path, status})
	d.mu.Unlock()
}

func (d *diagSite) count(method, path string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, h := range d.hits {
		if h.Method == method && h.Path == path {
			n++
		}
	}
	return n
}

func (d *diagSite) firstAt(method, path string, after time.Time) time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, h := range d.hits {
		if h.Method == method && h.Path == path && h.At.After(after) {
			return h.At
		}
	}
	return time.Time{}
}

const diagPage = `<!doctype html><title>Diagnostics fixture</title>
<style>body{font:16px sans-serif;margin:0} button{position:fixed;width:300px;height:100px;font-size:24px}
#download{left:20px;top:20px} #human{left:20px;top:300px} #burst{left:400px;top:20px} #submit{left:400px;top:300px}</style>
<button id="download">Download</button><button id="human">Human</button><button id="burst">Burst</button>
<form method="post" action="/api/order-form"><input type="hidden" name="item" value="1"><button id="submit">Place order</button></form>
<img id="logo" src="/cached.png" width="10" height="10" alt="">
<script>
const CROSS = %q, CLOSED = %q;
// Before anything is attached: a log, a warning, a failed request and an
// uncaught exception from the page's own load.
console.log('PRE-log ' + Date.now());
console.warn('PRE-warn');
fetch('/api/preload').then(r => console.error('PRE-status ' + r.status));
setTimeout(() => { throw new Error('PRE-exception'); }, 0);

document.getElementById('download').addEventListener('click', () => {
  console.warn('CLICK-warn ' + Date.now());
  fetch('/api/order', {method: 'POST', body: 'item=1'}).then(r => console.error('CLICK-order-failed ' + r.status));
  fetch(CLOSED + '/x').catch(e => console.error('CLICK-transport ' + e));
  fetch(CROSS + '/api/xo').catch(e => console.error('CLICK-cors ' + e));
  const xi = new Image(); xi.src = CROSS + '/xo/pixel.png?click=' + Date.now(); document.body.append(xi);
  const ti = new Image(); ti.src = CROSS + '/xo/tao.png?click=' + Date.now(); document.body.append(ti);
  fetch('/r').then(r => console.error('CLICK-redirected ' + r.status + ' ' + r.url));
  const ci = new Image(); ci.src = '/cached.png'; document.body.append(ci);
  fetch('/cached.png').then(r => r.blob());
  Promise.reject(new Error('CLICK-unhandled-rejection'));
  setTimeout(() => {
    fetch('/api/late').then(r => console.error('CLICK-late-status ' + r.status));
    throw new Error('CLICK-late-exception');
  }, 1500);
});
document.getElementById('human').addEventListener('click', () => {
  console.log('HUMAN-turn ' + Date.now());
  fetch('/api/human', {method: 'POST', body: 'human'});
  fetch('/api/human-missing');
  if (location.search === '?delayed=1') setTimeout(() => fetch('/api/human-late'), 1500);
  setTimeout(() => { throw new Error('HUMAN-exception'); }, 0);
});
document.getElementById('burst').addEventListener('click', async () => {
  const n = +new URLSearchParams(location.search).get('n') || 300;
  const path = location.search.includes('fail=1') ? '/api/burst-fail' : '/api/burst';
  const t0 = performance.now();
  const big = {a: 'x'.repeat(200), b: [1, 2, 3], c: {d: {e: 'f'}}};
  const ps = [];
  for (let i = 0; i < n; i++) { console.log('BURST', i, big); ps.push(fetch(path + '?i=' + i).then(r => r.text())); }
  await Promise.all(ps);
  const ms = performance.now() - t0;
  fetch('/api/result', {method: 'POST', body: JSON.stringify({ms})});
});
</script>`

func newDiagSite(t *testing.T, host string) *diagSite {
	t.Helper()
	d := &diagSite{}
	listen := func() net.Listener {
		ln, err := net.Listen("tcp", ":0") //nolint:gosec // the browser container reaches it over the bridge
		if err != nil {
			t.Fatal(err)
		}
		return ln
	}
	main, cross, closed := listen(), listen(), listen()
	origin := func(ln net.Listener) string { return fmt.Sprintf("http://%s:%d", host, ln.Addr().(*net.TCPAddr).Port) }
	d.url, d.cross, d.closed = origin(main), origin(cross), origin(closed)
	_ = closed.Close() // connections to it are refused

	png := browsertest.Icon()
	mux := http.NewServeMux()
	reply := func(status int, ctype, body string, hdr ...string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			d.record(r, status)
			for i := 0; i+1 < len(hdr); i += 2 {
				w.Header().Set(hdr[i], hdr[i+1])
			}
			w.Header().Set("Content-Type", ctype)
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	mux.HandleFunc("GET /diag", func(w http.ResponseWriter, r *http.Request) {
		d.record(r, 200)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, diagPage, d.cross, d.closed)
	})
	mux.HandleFunc("GET /go", func(w http.ResponseWriter, r *http.Request) {
		d.record(r, 302)
		http.Redirect(w, r, "/diag?redirected=1", http.StatusFound)
	})
	mux.HandleFunc("GET /api/preload", reply(503, "text/plain", "unavailable"))
	mux.HandleFunc("POST /api/order", reply(500, "application/json", `{"error":"order failed"}`))
	mux.HandleFunc("GET /api/late", reply(404, "text/plain", "late"))
	mux.HandleFunc("GET /r", func(w http.ResponseWriter, r *http.Request) {
		d.record(r, 302)
		http.Redirect(w, r, "/api/after-redirect", http.StatusFound)
	})
	mux.HandleFunc("GET /api/after-redirect", reply(404, "text/plain", "gone"))
	mux.HandleFunc("POST /api/human", reply(200, "text/plain", "ok"))
	mux.HandleFunc("GET /api/human-late", reply(404, "text/plain", "late"))
	mux.HandleFunc("GET /api/human-missing", reply(404, "text/plain", "no"))
	mux.HandleFunc("POST /api/order-form", reply(500, "text/html; charset=utf-8",
		`<!doctype html><title>Server error</title><p>Something went wrong.</p><img src="/missing.png" alt=""><script>console.error('FORM-error-page')</script>`))
	mux.HandleFunc("GET /api/burst-fail", reply(500, "text/plain", strings.Repeat("b", 2048)))
	mux.HandleFunc("GET /api/burst", reply(200, "text/plain", strings.Repeat("b", 2048)))
	mux.HandleFunc("POST /api/result", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		d.mu.Lock()
		d.hits = append(d.hits, hit{time.Now(), "RESULT", string(b), 200})
		d.mu.Unlock()
	})
	mux.HandleFunc("GET /cached.png", func(w http.ResponseWriter, r *http.Request) {
		d.record(r, 200)
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "max-age=3600")
		_, _ = w.Write(png)
	})
	xmux := http.NewServeMux()
	xmux.HandleFunc("GET /api/xo", reply(200, "application/json", `{"cross":true}`)) // no CORS header: the page can't read it
	xmux.HandleFunc("GET /xo/pixel.png", func(w http.ResponseWriter, r *http.Request) {
		d.record(r, 404)
		w.WriteHeader(404) // a cross-origin image that fails, without Timing-Allow-Origin
	})
	xmux.HandleFunc("GET /xo/tao.png", func(w http.ResponseWriter, r *http.Request) {
		d.record(r, 404)
		w.Header().Set("Timing-Allow-Origin", "*")
		w.WriteHeader(404) // the same, with Timing-Allow-Origin
	})
	for _, s := range []struct {
		ln net.Listener
		h  http.Handler
	}{{main, mux}, {cross, xmux}} {
		srv := &http.Server{Handler: s.h, ReadHeaderTimeout: 5 * time.Second}
		go func() { _ = srv.Serve(s.ln) }()
		t.Cleanup(func() { _ = srv.Close() })
	}
	return d
}

func (d *diagSite) burstResults() []float64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []float64
	for _, h := range d.hits {
		if h.Method == "RESULT" {
			var r struct{ MS float64 }
			_ = json.Unmarshal([]byte(h.Path), &r)
			out = append(out, r.MS)
		}
	}
	return out
}

// ---------------------------------------------------------------- observer

// observer is the experimental capture, confined to this test: a raw CDP
// client on the page target that may enable domains. Production code
// can't build one (NewAllowList panics on an enable).
type observer struct {
	t       *testing.T
	conn    *websocket.Conn
	mu      sync.Mutex
	id      int64
	seq     int64
	bytes   int64
	events  []obsEvent
	waiting map[int64]chan obsReply
	done    chan struct{}
}

type obsEvent struct {
	Method string
	Params json.RawMessage
	At     time.Time
	Seq    int64
}

type obsReply struct {
	Result json.RawMessage
	Err    string
	Seq    int64
}

func (s *spike) observe() *observer {
	s.t.Helper()
	resp, err := s.control.Get("http://control/cdp/json/list")
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var list []struct{ Type, WebSocketDebuggerURL string }
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		s.t.Fatal(err)
	}
	for _, tg := range list {
		if tg.Type != "page" {
			continue
		}
		path := tg.WebSocketDebuggerURL[strings.Index(tg.WebSocketDebuggerURL, "/devtools/"):]
		//nolint:bodyclose // after an upgrade the connection owns the body
		conn, _, err := websocket.Dial(ctx(10), "ws://control/cdp"+path, &websocket.DialOptions{HTTPClient: s.control})
		if err != nil {
			s.t.Fatal(err)
		}
		conn.SetReadLimit(256 << 20)
		o := &observer{t: s.t, conn: conn, waiting: map[int64]chan obsReply{}, done: make(chan struct{})}
		go o.read()
		s.t.Cleanup(o.close)
		return o
	}
	s.t.Fatal("no page target")
	return nil
}

func (o *observer) read() {
	defer close(o.done)
	for {
		_, data, err := o.conn.Read(context.Background())
		if err != nil {
			return
		}
		var m struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		o.mu.Lock()
		o.seq++
		o.bytes += int64(len(data))
		if m.ID != 0 {
			if ch, ok := o.waiting[m.ID]; ok {
				r := obsReply{Result: m.Result, Seq: o.seq}
				if m.Error != nil {
					r.Err = m.Error.Message
				}
				ch <- r
				delete(o.waiting, m.ID)
			}
		} else {
			o.events = append(o.events, obsEvent{m.Method, m.Params, time.Now(), o.seq})
		}
		o.mu.Unlock()
	}
}

// call sends a method and returns its result and the arrival number of
// its reply, so events that arrived before it can be told apart.
func (o *observer) call(method string, params any) (json.RawMessage, int64, error) {
	o.mu.Lock()
	o.id++
	id := o.id
	ch := make(chan obsReply, 1)
	o.waiting[id] = ch
	o.mu.Unlock()
	msg, _ := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	if err := o.conn.Write(ctx(10), websocket.MessageText, msg); err != nil {
		return nil, 0, err
	}
	select {
	case r := <-ch:
		if r.Err != "" {
			return nil, r.Seq, fmt.Errorf("%s: %s", method, r.Err)
		}
		return r.Result, r.Seq, nil
	case <-time.After(20 * time.Second):
		return nil, 0, fmt.Errorf("%s: no answer", method)
	}
}

func (o *observer) must(method string, params any) int64 {
	o.t.Helper()
	_, seq, err := o.call(method, params)
	if err != nil {
		o.t.Fatal(err)
	}
	return seq
}

func (o *observer) close() {
	_ = o.conn.Close(websocket.StatusNormalClosure, "")
	<-o.done
}

func (o *observer) snapshot() ([]obsEvent, int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.events), o.bytes
}

// fact is one event as a line an agent could be given: its source, the
// browser's timestamp (ms since the epoch, 0 if it has none) and text.
type fact struct {
	Source string
	TS     float64
	Text   string
	Seq    int64
}

// facts turns events into facts. Network events are joined by request ID.
func facts(evs []obsEvent) []fact {
	var out []fact
	type req struct {
		method, url string
		wall, mono  float64
	}
	reqs := map[string]req{}
	for _, e := range evs {
		var p map[string]any
		_ = json.Unmarshal(e.Params, &p)
		switch e.Method {
		case "Runtime.consoleAPICalled":
			var parts []string
			for _, a := range asList(p["args"]) {
				am, _ := a.(map[string]any)
				if v, ok := am["value"]; ok {
					parts = append(parts, fmt.Sprint(v))
				} else if d, ok := am["description"]; ok {
					parts = append(parts, fmt.Sprint(d))
				}
			}
			out = append(out, fact{"console." + str(p["type"]), num(p["timestamp"]), strings.Join(parts, " "), e.Seq})
		case "Runtime.exceptionThrown":
			ed, _ := p["exceptionDetails"].(map[string]any)
			ex, _ := ed["exception"].(map[string]any)
			text := str(ed["text"])
			if d := str(ex["description"]); d != "" {
				text += " " + strings.SplitN(d, "\n", 2)[0]
			}
			out = append(out, fact{"exception", num(p["timestamp"]), text, e.Seq})
		case "Log.entryAdded":
			en, _ := p["entry"].(map[string]any)
			out = append(out, fact{"log." + str(en["source"]) + "." + str(en["level"]), num(en["timestamp"]), str(en["text"]) + " " + str(en["url"]), e.Seq})
		case "Network.requestWillBeSent":
			rq, _ := p["request"].(map[string]any)
			id := str(p["requestId"])
			if rr, ok := p["redirectResponse"].(map[string]any); ok {
				out = append(out, fact{"net.redirect", num(p["wallTime"]) * 1000, fmt.Sprintf("%v %s", rr["status"], str(rr["url"])), e.Seq})
			}
			reqs[id] = req{str(rq["method"]), str(rq["url"]), num(p["wallTime"]) * 1000, num(p["timestamp"])}
			out = append(out, fact{"net.request", num(p["wallTime"]) * 1000, str(rq["method"]) + " " + str(rq["url"]), e.Seq})
		case "Network.responseReceived":
			rs, _ := p["response"].(map[string]any)
			r := reqs[str(p["requestId"])]
			extra := ""
			if b, _ := rs["fromDiskCache"].(bool); b {
				extra += " fromDiskCache"
			}
			if b, _ := rs["fromServiceWorker"].(bool); b {
				extra += " fromServiceWorker"
			}
			out = append(out, fact{"net.response", r.wall + 1000*(num(p["timestamp"])-r.mono), fmt.Sprintf("%v %s %s%s", rs["status"], r.method, str(rs["url"]), extra), e.Seq})
		case "Network.requestServedFromCache":
			r := reqs[str(p["requestId"])]
			out = append(out, fact{"net.cache", r.wall, r.method + " " + r.url, e.Seq})
		case "Network.loadingFailed":
			r := reqs[str(p["requestId"])]
			text := str(p["errorText"])
			if b := str(p["blockedReason"]); b != "" {
				text += " blocked=" + b
			}
			if c, ok := p["corsErrorStatus"].(map[string]any); ok {
				text += " cors=" + str(c["corsError"])
			}
			out = append(out, fact{"net.failed", r.wall + 1000*(num(p["timestamp"])-r.mono), text + " " + r.method + " " + r.url, e.Seq})
		}
	}
	return out
}

func asList(v any) []any { l, _ := v.([]any); return l }
func str(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}
func num(v any) float64 { f, _ := v.(float64); return f }

// ---------------------------------------------------------------- reads

// resourceRead is everything the isolated world can read about requests:
// the document's Resource and Navigation Timing entries.
const resourceRead = `JSON.stringify({
  origin: performance.timeOrigin, now: performance.now(), url: location.href,
  nav: performance.getEntriesByType('navigation').map(e => ({type: e.type, status: e.responseStatus, redirects: e.redirectCount, transfer: e.transferSize, delivery: e.deliveryType})),
  res: performance.getEntriesByType('resource').map(e => ({name: e.name, init: e.initiatorType, start: Math.round(e.startTime), end: Math.round(e.responseEnd),
    status: e.responseStatus, transfer: e.transferSize, body: e.encodedBodySize, delivery: e.deliveryType, proto: e.nextHopProtocol, redir: e.redirectEnd > 0}))
})`

type resEntry struct {
	Name     string  `json:"name"`
	Init     string  `json:"init"`
	Start    float64 `json:"start"`
	End      float64 `json:"end"`
	Status   int     `json:"status"`
	Transfer int     `json:"transfer"`
	Body     int     `json:"body"`
	Delivery string  `json:"delivery"`
	Proto    string  `json:"proto"`
	Redir    bool    `json:"redir"`
}

type timingRead struct {
	Origin float64 `json:"origin"`
	Now    float64 `json:"now"`
	URL    string  `json:"url"`
	Nav    []struct {
		Type      string `json:"type"`
		Status    int    `json:"status"`
		Redirects int    `json:"redirects"`
		Transfer  int    `json:"transfer"`
		Delivery  string `json:"delivery"`
	} `json:"nav"`
	Res []resEntry `json:"res"`
}

func (tb tab) timing() timingRead {
	tb.t.Helper()
	var raw string
	if err := tb.Eval(ctx(5), tb.world(), resourceRead, &raw); err != nil {
		tb.t.Fatal(err)
	}
	var r timingRead
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		tb.t.Fatal(err)
	}
	return r
}

func (r timingRead) lines(since float64) []string {
	var out []string
	for _, e := range r.Res {
		if e.Start < since {
			continue
		}
		out = append(out, fmt.Sprintf("%-6s status=%-3d transfer=%-5d body=%-5d delivery=%-6q redirect=%-5v t=%v→%v %s", e.Init, e.Status, e.Transfer, e.Body, e.Delivery, e.Redir, e.Start, e.End, e.Name))
	}
	return out
}

// pageText is what an ordinary snapshot would show: the rendered text.
func (tb tab) pageText() string {
	var s string
	if err := tb.Eval(ctx(5), tb.world(), "document.body.innerText", &s); err != nil {
		tb.t.Fatal(err)
	}
	return strings.Join(strings.Fields(s), " ")
}

// browserNow is the browser's clock, in ms since the epoch.
func (tb tab) browserNow() float64 {
	var f float64
	if err := tb.Eval(ctx(5), tb.world(), "Date.now()", &f); err != nil {
		tb.t.Fatal(err)
	}
	return f
}

// humanClick clicks an element as a person in a handoff does: xdotool on
// the display, through the control socket, never CDP.
func (s *spike) humanClick(tb tab, selector string) {
	s.t.Helper()
	var raw string
	if err := tb.Eval(ctx(5), tb.world(), `(() => { const b = document.querySelector(`+strconv.Quote(selector)+`).getBoundingClientRect();
	  const top = outerHeight - innerHeight * devicePixelRatio;
	  return JSON.stringify({x: Math.round((b.x + b.width / 2) * devicePixelRatio), y: Math.round((b.y + b.height / 2) * devicePixelRatio + top)}); })()`, &raw); err != nil {
		s.t.Fatal(err)
	}
	resp, err := s.control.Post("http://control/input/click", "application/json", strings.NewReader(strings.Replace(raw, "}", `,"pace":"instant"}`, 1)))
	if err != nil {
		s.t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		s.t.Fatalf("human click: %d %s", resp.StatusCode, b)
	}
}

// containerMem is the container's cgroup memory, in MB.
func (s *spike) containerMem() string {
	out, err := exec.Command("docker", "exec", "browserpier-"+s.name, "cat", "/sys/fs/cgroup/memory.current").CombinedOutput()
	if err != nil {
		out2, err2 := exec.Command("docker", "stats", "--no-stream", "--format", "{{.MemUsage}}", "browserpier-"+s.name).CombinedOutput()
		if err2 != nil {
			return "? (" + strings.TrimSpace(string(out)) + ")"
		}
		return strings.TrimSpace(string(out2))
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	return fmt.Sprintf("%.0f MB", float64(n)/1e6)
}

// ---------------------------------------------------------------- the spike

func TestDiagnosticsSpike(t *testing.T) {
	if os.Getenv("BROWSERPIER_DIAG_SPIKE") == "" {
		t.Skip("set BROWSERPIER_DIAG_SPIKE=1 to run the agent diagnostics spike")
	}
	s := startBrowser(t)
	site := newDiagSite(t, browsertest.SiteHost(t))
	s.logf("# Agent diagnostics spike, %s", time.Now().UTC().Format(time.RFC3339))
	s.logf("image: %s", os.Getenv("BROWSERPIER_TEST_IMAGE"))
	{
		o := s.observe()
		r, _, err := o.call("Browser.getVersion", nil)
		s.logf("browser: %s %v", r, errOr(err))
		o.close()
	}
	s.coverage(site)
	s.replay(site)
	s.replayCap(site)
	s.coexistence(site)
	s.detection()
	s.resources(site)
	s.recommended(site)
	s.boundary(site)
}

// fresh dials a page-tools connection and loads the fixture.
func (s *spike) fresh(site *diagSite, path string) (*cdp.Conn, tab) {
	c, err := cdp.Dial(ctx(10), s.sock, diagList, cdp.Options{MaxMessage: 256 << 20})
	if err != nil {
		s.t.Fatal(err)
	}
	tb := s.firstTab(c)
	tb.navigate(site.url + path)
	time.Sleep(300 * time.Millisecond) // the page's own load-time requests
	return c, tb
}

// coverage compares, for one click of Download, what each approach sees.
func (s *spike) coverage(site *diagSite) {
	s.logf("\n## 1. Coverage of one failed action")
	c, tb := s.fresh(site, "/diag")
	defer func() { _ = c.Close() }()

	// The observer starts before the action, as a capture armed with it would.
	o := s.observe()
	o.must("Runtime.enable", nil)
	o.must("Log.enable", nil)
	o.must("Network.enable", nil)
	armedSeq := func() int64 { o.mu.Lock(); defer o.mu.Unlock(); return o.seq }()

	before := tb.timing()
	textBefore := tb.pageText()
	orders := site.count("POST", "/api/order")
	cached := site.count("GET", "/cached.png")
	clickWall := tb.browserNow()
	clickAt := time.Now()
	s.click(tb, "#download")
	during := tb.timing()
	duringAfter := time.Since(clickAt)
	time.Sleep(300*time.Millisecond - time.Since(clickAt))
	mid := tb.timing()
	time.Sleep(2500*time.Millisecond - time.Since(clickAt))
	after := tb.timing()
	textAfter := tb.pageText()

	s.logf("server: POST /api/order ran %d time(s) for one click (before: %d)", site.count("POST", "/api/order")-orders, orders)
	s.logf("server: GET /cached.png served %d more time(s) after the click (cache hits don't reach it)", site.count("GET", "/cached.png")-cached)
	s.logf("server: the CORS-blocked GET /api/xo reached the server %d time(s); the refused connection 0 (no listener)", site.count("GET", "/api/xo"))
	if at := site.firstAt("POST", "/api/order", clickAt.Add(-time.Second)); !at.IsZero() {
		s.logf("server: POST /api/order arrived %s after the click was sent", at.Sub(clickAt).Round(time.Millisecond))
	}
	if at := site.firstAt("GET", "/api/late", clickAt); !at.IsZero() {
		s.logf("server: GET /api/late (delayed callback) arrived %s after the click", at.Sub(clickAt).Round(time.Millisecond))
	}

	s.logf("\n### A. Ordinary page calls (rendered text)")
	s.logf("before: %q", textBefore)
	s.logf("after:  %q (changed: %v)", textAfter, textBefore != textAfter)

	clickRel := clickWall - before.Origin
	s.logf("\n### B. Read after the action with permitted methods (Resource/Navigation Timing in the isolated world)")
	s.logf("entries before the click: %d; navigation: %+v", len(before.Res), before.Nav)
	s.logf("read %s after the click (%d entries since the click):", duringAfter.Round(time.Millisecond), len(during.lines(clickRel-5)))
	for _, l := range during.lines(clickRel - 5) {
		s.logf("  %s", l)
	}
	s.logf("read 300 ms after the click (%d entries since the click; the delayed callback hasn't run)", len(mid.lines(clickRel-5)))
	s.logf("read 2.5 s after the click (%d entries since the click):", len(after.lines(clickRel-5)))
	for _, l := range after.lines(clickRel - 5) {
		s.logf("  %s", l)
	}

	evs, bytes := o.snapshot()
	var armed []obsEvent
	for _, e := range evs {
		if e.Seq > armedSeq {
			armed = append(armed, e)
		}
	}
	s.logf("\n### C. Observer armed before the click (Runtime, Log, Network enabled): %d post-arm events, %d bytes including setup", len(armed), bytes)
	for _, f := range facts(armed) {
		if f.TS != 0 && f.TS < clickWall-50 {
			continue
		}
		s.logf("  %-22s %+7.0f ms  %s", f.Source, f.TS-clickWall, trunc(f.Text, 140))
	}
	o.close()

	// A late observer, started 2.5 s after the click: what it gets is only
	// what the browser replays.
	s.logf("\n### D. Observer started 2.5 s after the click")
	late := s.observe()
	for _, m := range []string{"Runtime.enable", "Log.enable", "Network.enable"} {
		late.must(m, nil)
	}
	time.Sleep(300 * time.Millisecond)
	evs, _ = late.snapshot()
	for _, f := range facts(evs) {
		s.logf("  %-22s %+7.0f ms  %s", f.Source, f.TS-clickWall, trunc(f.Text, 140))
	}
	late.close()

	// Reload and redirect: what survives a navigation.
	s.logf("\n### E. After a reload and after a redirect")
	if err := tb.Call(ctx(10), "Page.reload", nil, nil); err != nil {
		s.t.Fatal(err)
	}
	tb.waitLoad(site.url + "/diag")
	r := tb.timing()
	s.logf("timing after reload: %d entries, navigation %+v (the click's entries are gone: %v)", len(r.Res), r.Nav, !hasEntry(r, "/api/order"))
	late = s.observe()
	late.must("Runtime.enable", nil)
	late.must("Log.enable", nil)
	time.Sleep(300 * time.Millisecond)
	evs, _ = late.snapshot()
	var marks []string
	clickMarks := 0
	for _, f := range facts(evs) {
		marks = append(marks, f.Source+": "+trunc(f.Text, 60))
		if strings.Contains(f.Text, "CLICK") || strings.Contains(f.Text, "/api/order") || strings.Contains(f.Text, "/api/late") {
			clickMarks++
		}
	}
	s.logf("observer started after the reload replays %d facts, %d of them from the click's document:", len(marks), clickMarks)
	for _, m := range marks {
		s.logf("  %s", m)
	}
	late.close()
	_ = tb.Call(ctx(10), "Page.navigate", map[string]any{"url": site.url + "/go"}, nil)
	tb.waitLoad(site.url + "/diag?redirected=1")
	r = tb.timing()
	s.logf("navigation through a 302: navigation entry %+v", r.Nav)
	if n := site.count("POST", "/api/order") - orders; n != 1 {
		s.t.Fatalf("one Download click produced %d order requests", n)
	}
	s.logf("server: after every approach, the reload and the redirect, POST /api/order ran %d time(s) in all", site.count("POST", "/api/order"))
}

func hasEntry(r timingRead, path string) bool {
	for _, e := range r.Res {
		if strings.Contains(e.Name, path) {
			return true
		}
	}
	return false
}

func trunc(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// replay checks whether enabling replays messages from before the capture,
// a person's turn above all, and whether either exclusion rule removes
// them.
func (s *spike) replay(site *diagSite) {
	s.logf("\n## 2. Replay of earlier messages, and a person's turn")
	c, tb := s.fresh(site, "/diag")
	defer func() { _ = c.Close() }()
	s.click(tb, "#download") // the agent's turn, before any capture
	time.Sleep(2 * time.Second)
	humanStart := tb.browserNow()
	humans := site.count("POST", "/api/human")
	s.humanClick(tb, "#human") // a person's turn, by xdotool
	time.Sleep(700 * time.Millisecond)
	humanEnd := tb.browserNow()
	s.logf("person's click reached the server: %v", site.count("POST", "/api/human") > humans)

	o := s.observe()
	captureStart := tb.browserNow()
	seqs := map[string]int64{}
	for _, m := range []string{"Runtime.enable", "Log.enable", "Network.enable"} {
		seqs[m] = o.must(m, nil)
	}
	time.Sleep(500 * time.Millisecond)
	evs, _ := o.snapshot()
	all := facts(evs)
	byArrival, byTime := 0, 0
	var replayed []string
	for _, f := range all {
		replayed = append(replayed, fmt.Sprintf("%s %q (ts %+.0f ms vs capture start; arrived before its enable's reply: %v)", f.Source, trunc(f.Text, 50), f.TS-captureStart, f.Seq < enableReply(f.Source, seqs)))
		if f.Seq > enableReply(f.Source, seqs) {
			byArrival++
		}
		if f.TS >= captureStart {
			byTime++
		}
	}
	s.logf("person's turn: %+.0f…%+.0f ms before the capture started", humanStart-captureStart, humanEnd-captureStart)
	s.logf("replayed on enable: %d facts", len(all))
	for _, l := range replayed {
		s.logf("  %s", l)
	}
	s.logf("kept by 'arrived after the enable's reply': %d; kept by 'timestamp ≥ capture start': %d", byArrival, byTime)
	o.close()

	// A person's turn during a capture: the events arrive live, and only
	// the turn's start and end tell them apart; the agent's delayed
	// callback lands inside the window.
	s.logf("\n### A person's turn while a capture is running")
	o = s.observe()
	o.must("Runtime.enable", nil)
	o.must("Network.enable", nil)
	o.must("Log.enable", nil)
	start := tb.browserNow()
	s.click(tb, "#download")
	time.Sleep(1000 * time.Millisecond)
	hs := tb.browserNow()
	s.humanClick(tb, "#human")
	time.Sleep(1500 * time.Millisecond)
	he := tb.browserNow()
	time.Sleep(500 * time.Millisecond)
	evs, _ = o.snapshot()
	inWindow := map[string]int{}
	for _, f := range facts(evs) {
		if f.TS < start {
			continue
		}
		who := "agent"
		if strings.Contains(f.Text, "HUMAN") || strings.Contains(f.Text, "/api/human") {
			who = "person"
		}
		if f.TS >= hs && f.TS <= he {
			inWindow[who]++
		}
	}
	s.logf("facts timestamped inside the person's turn: %v (agent-caused ones are the 1.5 s delayed callback)", inWindow)
	o.close()
}

func enableReply(source string, seqs map[string]int64) int64 {
	switch {
	case strings.HasPrefix(source, "console"), source == "exception":
		return seqs["Runtime.enable"]
	case strings.HasPrefix(source, "log"):
		return seqs["Log.enable"]
	}
	return seqs["Network.enable"]
}

// coexistence: the agent's own CDP client and the page tools at the same
// time as the observer.
func (s *spike) coexistence(site *diagSite) {
	s.logf("\n## 3. Coexistence with another CDP client and the page tools")
	c, tb := s.fresh(site, "/diag")
	defer func() { _ = c.Close() }()
	o := s.observe()
	o.must("Runtime.enable", nil)
	o.must("Network.enable", nil)

	agent := browsertest.Page(s.t, s.control) // an agent's own raw client
	o.must("Log.enable", nil)
	agent.Call("Log.enable", nil)
	agent.Call("Log.disable", nil)
	agent.Call("Runtime.enable", nil)
	agent.Call("Network.enable", nil)
	agent.Call("Runtime.disable", nil)
	agent.Call("Network.disable", nil)
	agent.Close()

	n0, _ := o.snapshot()
	s.click(tb, "#download")
	time.Sleep(2 * time.Second)
	n1, _ := o.snapshot()
	got := facts(n1[len(n0):])
	sources := map[string]int{}
	for _, f := range got {
		sources[f.Source]++
	}
	for _, source := range []string{"log.network.error", "exception", "net.response"} {
		if sources[source] == 0 {
			s.t.Errorf("coexistence: missing %s", source)
		}
	}
	s.logf("after another client enabled and disabled Log, Runtime and Network, then left, the observer still got: %v", sources)

	// Page-tool calls with and without the observer attached.
	measure := func() time.Duration {
		t0 := time.Now()
		for range 10 {
			if err := tb.Call(ctx(10), "Accessibility.getFullAXTree", nil, nil); err != nil {
				s.t.Fatal(err)
			}
			tb.pageText()
		}
		return time.Since(t0) / 10
	}
	with := measure()
	o.close()
	without := measure()
	s.logf("page-tool read (AX tree + isolated-world text), mean of 10: %s with the observer, %s without", with.Round(100*time.Microsecond), without.Round(100*time.Microsecond))
}

// detection: is each domain's enable visible to a page?
func (s *spike) detection() {
	s.logf("\n## 4. Page-visible effects of enabling each domain (continuous detector, a fresh page each time)")
	w := browsertest.NewWatch(s.t, browsertest.SiteHost(s.t))
	load := func() {
		c, err := cdp.Dial(ctx(10), s.sock, diagList, cdp.Options{})
		if err != nil {
			s.t.Fatal(err)
		}
		tb := s.firstTab(c)
		tb.navigate(w.URL + "?" + strconv.FormatInt(time.Now().UnixNano(), 36))
		_ = c.Close()
		w.Ready(s.t)
		time.Sleep(2 * time.Second)
		w.Settle()
		w.Reset()
	}
	load()
	time.Sleep(3 * time.Second)
	w.Settle()
	s.logf("nothing attached: %v", w.Kinds())
	for _, set := range [][]string{{}, {"Log.enable"}, {"Network.enable"}, {"Runtime.enable"}, {"Runtime.enable", "Log.enable", "Network.enable"}} {
		load()
		o := s.observe()
		for _, m := range set {
			o.must(m, nil)
		}
		time.Sleep(3 * time.Second)
		w.Settle()
		evs, bytes := o.snapshot()
		o.close()
		kinds := map[string]int{}
		for _, e := range evs {
			k := e.Method
			if k == "Log.entryAdded" {
				var p struct {
					Entry struct{ Source, Level, Text string }
				}
				_ = json.Unmarshal(e.Params, &p)
				k += "/" + p.Entry.Source + "/" + p.Entry.Level + "/" + trunc(p.Entry.Text, 40)
			}
			kinds[k]++
		}
		s.logf("attached, enabled %v: detector saw %v; observer received %d events, %d bytes in 3 s: %v", set, w.Kinds(), len(evs), bytes, top(kinds, 4))
	}
	load()
	p := browsertest.Page(s.t, s.control)
	browsertest.WatchPositiveControl(s.t, p)
	w.Settle()
	p.Close()
	if len(w.Kinds()) == 0 {
		s.t.Error("positive control produced no signals")
	}
	s.logf("positive control: %v", w.Kinds())
}

func top(m map[string]int, n int) string {
	type kv struct {
		k string
		v int
	}
	var l []kv
	for k, v := range m {
		l = append(l, kv{k, v})
	}
	sort.Slice(l, func(i, j int) bool { return l[i].v > l[j].v })
	var parts []string
	for i, e := range l {
		if i == n {
			parts = append(parts, fmt.Sprintf("+%d more kinds", len(l)-n))
			break
		}
		parts = append(parts, fmt.Sprintf("%s ×%d", e.k, e.v))
	}
	return strings.Join(parts, ", ")
}

// replayCap: how many console messages Runtime.enable replays.
func (s *spike) replayCap(site *diagSite) {
	s.logf("\n### How much Runtime.enable and Log.enable replay")
	c, _ := s.fresh(site, "/diag")
	defer func() { _ = c.Close() }()
	filler := s.observe() // harness only: writes 1,500 messages from the page's main world
	if _, _, err := filler.call("Runtime.evaluate", map[string]any{"expression": "for (let i = 0; i < 1500; i++) console.log('FILL', i); 1"}); err != nil {
		s.t.Fatal(err)
	}
	filler.close()
	o := s.observe()
	o.must("Runtime.enable", nil)
	o.must("Log.enable", nil)
	time.Sleep(500 * time.Millisecond)
	evs, bytes := o.snapshot()
	o.close()
	fills, first := 0, ""
	for _, f := range facts(evs) {
		if strings.HasPrefix(f.Text, "FILL") {
			if fills == 0 {
				first = f.Text
			}
			fills++
		}
	}
	s.logf("after 1,500 console messages (plus the page's own 4), enabling replays %d FILL messages, the first %q, %d bytes in all", fills, first, bytes)
}

// resources: memory and page latency, idle and under a burst, each
// configuration twice, in opposite orders.
func (s *spike) resources(site *diagSite) {
	s.logf("\n## 5. Resource use: idle and a burst of 300 requests and 300 console messages")
	c, tb := s.fresh(site, "/diag?n=300")
	defer func() { _ = c.Close() }()
	burst := func() float64 {
		n := len(site.burstResults())
		s.click(tb, "#burst")
		deadline := time.Now().Add(30 * time.Second)
		for len(site.burstResults()) == n && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		r := site.burstResults()
		if len(r) == n {
			s.t.Fatal("no burst result within 30 seconds")
		}
		return r[len(r)-1]
	}
	type config struct {
		name   string
		enable []string
		params map[string]any
	}
	configs := []config{
		{"nothing attached", nil, nil},
		{"attached, nothing enabled", []string{}, nil},
		{"500s, no observer", nil, nil},
		{"500s, Log.enable", []string{"Log.enable"}, nil},
		{"Network.enable", []string{"Network.enable"}, nil},
		{"Network.enable, no buffers", []string{"Network.enable"}, map[string]any{"maxTotalBufferSize": 0, "maxResourceBufferSize": 0, "maxPostDataSize": 0}},
		{"Log.enable", []string{"Log.enable"}, nil},
		{"Runtime.enable", []string{"Runtime.enable"}, nil},
		{"Runtime+Log+Network", []string{"Runtime.enable", "Log.enable", "Network.enable"}, nil},
	}
	results := map[string][]float64{}
	notes := map[string][]string{}
	run := func(cf config) {
		path := "/api/burst"
		page := "/diag?n=300"
		if strings.HasPrefix(cf.name, "500s") {
			path += "-fail"
			page += "&fail=1"
		}
		tb.navigate(site.url + page)
		time.Sleep(300 * time.Millisecond)
		burst() // identical untimed warmup before each pass
		before := site.count("GET", path)
		var o *observer
		if cf.enable != nil {
			o = s.observe()
			for _, m := range cf.enable {
				o.must(m, cf.params)
			}
		}
		time.Sleep(3 * time.Second)
		idleMem := s.containerMem()
		var evs0 int
		if o != nil {
			e, _ := o.snapshot()
			evs0 = len(e)
		}
		for range 8 {
			results[cf.name] = append(results[cf.name], burst())
			time.Sleep(400 * time.Millisecond)
		}
		if count := site.count("GET", path) - before; count != 2400 {
			s.t.Fatalf("%s: %d requests instead of 2400", cf.name, count)
		}
		note := fmt.Sprintf("container %s idle → %s after 8 bursts, renderers %s", idleMem, s.containerMem(), s.rss())
		if o != nil {
			e, b := o.snapshot()
			note += fmt.Sprintf("; observer: %d events on enable/idle, %d events over the bursts, %.1f MB received in all", evs0, len(e)-evs0, float64(b)/1e6)
			o.close()
		}
		notes[cf.name] = append(notes[cf.name], note)
	}
	for _, cf := range configs {
		run(cf)
	}
	for i := len(configs) - 1; i >= 0; i-- {
		run(configs[i])
	}
	for _, cf := range configs {
		v := slices.Clone(results[cf.name])
		sort.Float64s(v)
		s.logf("%-28s burst ms over 16: median %.0f, p25 %.0f, p75 %.0f, max %.0f", cf.name, (v[7]+v[8])/2, v[len(v)/4], v[3*len(v)/4], v[len(v)-1])
		for _, n := range notes[cf.name] {
			s.logf("    %s", n)
		}
	}
}

// recommended tries the narrowest candidate: Log alone, armed before the
// action, with both exclusion rules, after a person's turn, across a form
// POST that navigates to a 500 page.
func (s *spike) recommended(site *diagSite) {
	s.logf("\n## 6. Candidate: Log only, armed before a form POST that navigates")
	c, tb := s.fresh(site, "/diag")
	defer func() { _ = c.Close() }()
	s.humanClick(tb, "#human") // a person's turn before the capture
	time.Sleep(700 * time.Millisecond)
	o := s.observe()
	armWall := tb.browserNow()
	t0 := time.Now()
	replySeq := o.must("Log.enable", nil)
	enableTook := time.Since(t0)
	posts := site.count("POST", "/api/order-form")
	s.click(tb, "#submit")
	tb.waitLoad(site.url + "/api/order-form")
	time.Sleep(2 * time.Second)
	evs, bytes := o.snapshot()
	o.must("Log.disable", nil)
	o.close()
	var kept, droppedArrival, droppedTime []string
	for _, f := range facts(evs) {
		line := fmt.Sprintf("%-22s %+6.0f ms  %s", f.Source, f.TS-armWall, f.Text)
		switch {
		case f.Seq < replySeq:
			droppedArrival = append(droppedArrival, line)
		case f.TS < armWall:
			droppedTime = append(droppedTime, line)
		default:
			kept = append(kept, line)
		}
	}
	s.logf("Log.enable answered in %s; %d events, %d bytes", enableTook.Round(time.Millisecond), len(evs), bytes)
	s.logf("dropped as replayed (arrived before the enable's reply): %d", len(droppedArrival))
	for _, l := range droppedArrival {
		s.logf("  - %s", l)
	}
	s.logf("dropped by timestamp only: %d", len(droppedTime))
	for _, l := range droppedTime {
		s.logf("  - %s", l)
	}
	if len(kept) == 0 {
		s.t.Error("no live form failure observed")
	}
	for _, line := range kept {
		if strings.Contains(line, "/api/human") {
			s.t.Error("replayed human event passed filters")
		}
	}
	s.logf("kept: %d", len(kept))
	for _, l := range kept {
		s.logf("  + %s", l)
	}
	r := tb.timing()
	s.logf("existing read on the new document: navigation %+v", r.Nav)
	for _, l := range r.lines(0) {
		s.logf("  %s", l)
	}
	if n := site.count("POST", "/api/order-form") - posts; n != 1 {
		s.t.Fatalf("one form submission produced %d requests", n)
	}
	s.logf("server: POST /api/order-form ran %d time(s) for one click", site.count("POST", "/api/order-form")-posts)
}

// boundary checks both sides of the simulated handback. An earlier user
// gesture can schedule new work after the next observer has attached.
func (s *spike) boundary(site *diagSite) {
	s.logf("\n## 7. Timing alone and delayed work across a simulated handback")
	c, tb := s.fresh(site, "/diag?control=1")
	defer func() { _ = c.Close() }()
	n := site.count("POST", "/api/order")
	s.click(tb, "#download")
	time.Sleep(2500 * time.Millisecond)
	r := tb.timing()
	if hits := site.count("POST", "/api/order") - n; hits != 1 {
		s.t.Fatalf("timing control: %d order requests", hits)
	}
	s.logf("without a domain observer: one order POST, %d resource entries", len(r.Res))
	for _, line := range r.lines(0) {
		s.logf("  %s", line)
	}
	tb.navigate(site.url + "/diag?delayed=1")
	time.Sleep(300 * time.Millisecond)
	late := site.count("GET", "/api/human-late")
	s.humanClick(tb, "#human")
	time.Sleep(300 * time.Millisecond)
	prior := hasEntry(tb.timing(), "/api/human-missing")
	if !prior || site.count("GET", "/api/human-late") != late {
		s.t.Fatal("invalid handback fixture timing")
	}
	o := s.observe()
	defer o.close()
	start := tb.browserNow()
	seq := o.must("Log.enable", nil)
	time.Sleep(2 * time.Second)
	o.must("Log.disable", nil)
	events, _ := o.snapshot()
	if site.count("GET", "/api/human-late")-late != 1 {
		s.t.Fatal("expected one delayed human request")
	}
	after := tb.timing()
	s.logf("timing retained earlier human 404: %v; includes delayed human request: %v", hasEntry(after, "/api/human-missing"), hasEntry(after, "/api/human-late"))
	for _, f := range facts(events) {
		if strings.Contains(f.Text, "/api/human-") {
			s.logf("  %+.0f ms, passed both filters=%t: %s", f.TS-start, f.Seq > seq && f.TS >= start, f.Text)
		}
	}
}
