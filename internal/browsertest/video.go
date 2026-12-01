package browsertest

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// Video is the site PROJ-214's watches are tried on. /video is a
// picture that moves all over the page until a pop-up, at a random time,
// stops it; the pop-up's Continue button sets it going again, until the
// next. /steps?n=1 shows a pop-up whose Continue opens /steps?n=2, which
// shows another: at once, or after wait milliseconds. Each page tells the
// site what it did, so a test needn't touch it to know.
type Video struct {
	URL string // http://host:port

	mu  sync.Mutex
	did []string
}

// VideoPopUp is the pop-ups' text.
const VideoPopUp = "Are you still here?"

const videoPage = `<!doctype html><title>Video</title>
<style>body{margin:0}canvas{position:fixed;inset:0;width:100vw;height:100vh}dialog{font:20px sans-serif}</style>
<canvas id="c" width="640" height="400"></canvas>
<dialog id="d" aria-label="Notice"><p>` + VideoPopUp + `</p><button id="b">Continue</button></dialog>
<script>
const c = document.getElementById('c').getContext('2d'), d = document.getElementById('d');
let moving = true, t = 0;
const say = (what) => fetch('/did?' + what, {method: 'POST'});
(function draw() {
  if (moving) {
    t++;
    for (let i = 0; i < 40; i++) {
      c.fillStyle = 'hsl(' + ((t * 3 + i * 9) % 360) + ',70%,50%)';
      c.fillRect((i * 53 + t * 7) % 640, (i * 31 + t * 5) % 400, 80, 60);
    }
  }
  requestAnimationFrame(draw);
})();
function later() { setTimeout(() => { moving = false; d.showModal(); say('paused'); }, 5000 + Math.random() * 5000); }
document.getElementById('b').onclick = () => { d.close(); moving = true; say('resumed'); later(); };
later();
</script>`

const videoStep = `<!doctype html><title>Step %[1]s</title><h1>Step %[1]s</h1>
<dialog id="d"><p>` + VideoPopUp + `</p><button id="b">Continue</button></dialog>
<script>
const d = document.getElementById('d');
const say = (what) => fetch('/did?' + what, {method: 'POST', keepalive: true});
setTimeout(() => { d.showModal(); say('asked%[1]s'); }, %[2]s);
document.getElementById('b').onclick = () => {
  say('answered%[1]s'); d.close();
  if ('%[1]s' === '1') location.href = '/steps?n=2&wait=%[3]s';
};
</script>`

// NewVideo serves the site on every interface; host is how the browser
// container reaches this machine, from SiteHost.
func NewVideo(t *testing.T, host string) *Video {
	t.Helper()
	v := &Video{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /video", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, videoPage)
	})
	mux.HandleFunc("GET /steps", func(w http.ResponseWriter, r *http.Request) {
		digits := func(k string) string {
			if v := r.FormValue(k); v != "" && strings.Trim(v, "0123456789") == "" {
				return v
			}
			return "0"
		}
		n, wait := digits("n"), digits("wait")
		first := wait // how long this page waits before its pop-up
		if n == "1" {
			first = "0"
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, videoStep, n, first, wait)
	})
	mux.HandleFunc("POST /did", func(_ http.ResponseWriter, r *http.Request) {
		v.mu.Lock()
		defer v.mu.Unlock()
		v.did = append(v.did, r.URL.RawQuery)
	})
	ln, err := net.Listen("tcp", ":0") //nolint:gosec // the browser container reaches it over the bridge
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	v.URL = "http://" + net.JoinHostPort(host, port)
	return v
}

// Did is what the pages have done so far, in order.
func (v *Video) Did() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return strings.Join(v.did, " ")
}

// WaitDid waits for the pages to have done exactly want.
func (v *Video) WaitDid(t *testing.T, want string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); v.Did() != want; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the pages did %q, not %q", v.Did(), want)
		}
	}
}
