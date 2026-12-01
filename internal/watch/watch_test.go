package watch

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

var apiSession = sessions.Session{ID: "s1", Profile: "google", Mode: profiles.ModeAPI}
var visualSession = sessions.Session{ID: "s2", Profile: "google", Mode: profiles.ModeVisual}

const list = `[{"id":"W","type":"service_worker","url":"https://x.example/sw.js"},
	{"id":"T1","type":"page","url":"https://x.example/front","title":"Front"},
	{"id":"T2","type":"page","url":"https://x.example/back","title":"Back"}]`

// browser is a fake control socket: CDP, and whatever other paths answer.
type browser struct {
	*cdptest.Browser
	src *Sources

	mu    sync.Mutex
	paths []string
}

func newBrowser(t *testing.T, cdpHandler cdptest.Handler, others map[string]http.HandlerFunc) *browser {
	t.Helper()
	b := &browser{Browser: cdptest.New(cdpHandler)}
	cdpMux := b.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := others[r.URL.Path]; h != nil {
			h(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	sock := cdptest.Serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.paths = append(b.paths, r.URL.RequestURI())
		b.mu.Unlock()
		cdpMux.ServeHTTP(w, r)
	}))
	b.src = &Sources{sock: func(string) string { return sock }}
	return b
}

func (b *browser) asked() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.paths)
}

func serves(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }
}

// page answers a text look at a tab with eval's result, or as check says.
func page(eval func() (any, error)) cdptest.Handler {
	return func(m cdptest.Message) (any, error) {
		switch m.Method {
		case "Target.attachToTarget":
			return map[string]any{"sessionId": "S1"}, nil
		case "Page.getFrameTree":
			return map[string]any{"frameTree": map[string]any{"frame": map[string]any{"id": "F1", "loaderId": "L1"}}}, nil
		case "Page.createIsolatedWorld":
			return map[string]any{"executionContextId": 7}, nil
		case "Runtime.evaluate":
			return map[string]any{"result": map[string]any{"type": "object", "objectId": "G1"}}, nil
		case "Runtime.callFunctionOn":
			return eval()
		}
		return nil, cdptest.Error{Message: "unexpected " + m.Method}
	}
}

func value(v any) func() (any, error) {
	return func() (any, error) {
		return map[string]any{"result": map[string]any{"type": "object", "value": v}}, nil
	}
}

// closed waits for the browser to see every CDP connection closed.
func (b *browser) closed(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); b.Open() > 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d CDP connections left open", b.Open())
		}
	}
}

func TestAPIText(t *testing.T) {
	for _, c := range []struct {
		name string
		eval func() (any, error)
		want sessions.TextSeen
		ok   bool
	}{
		{"loaded", value(map[string]any{"origin": 1795955648371.25, "loaded": true, "found": []bool{true, false}}),
			sessions.TextSeen{Found: []bool{true, false}, Complete: true, Doc: "T1 1.79595564837125e+12"}, true},
		{"loading", value(map[string]any{"origin": 2, "loaded": false, "found": []bool{true, false}}), sessions.TextSeen{Found: []bool{true, false}, Doc: "T1 2"}, true},
		{"the wrong size", value(map[string]any{"origin": 2, "loaded": true, "found": []bool{true}}), sessions.TextSeen{}, false},
		{"no document named", value(map[string]any{"loaded": true, "found": []bool{true, false}}), sessions.TextSeen{}, false},
		{"its document gone", func() (any, error) { return nil, cdptest.Error{Message: "Cannot find context with specified id"} }, sessions.TextSeen{}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newBrowser(t, page(c.eval), map[string]http.HandlerFunc{"/cdp/json/list": serves(list)})
			got, err := b.src.Text(context.Background(), apiSession, []string{"still here", `a "quote"`})
			if (err == nil) != c.ok || got.Complete != c.want.Complete || got.Doc != c.want.Doc || !slices.Equal(got.Found, c.want.Found) {
				t.Errorf("%+v, %v", got, err)
			}
			b.closed(t)
			if b.Dials() != 1 {
				t.Errorf("%d connections", b.Dials())
			}
			for _, m := range b.Received() {
				if !slices.Contains(AllowedMethods(), m.Method) {
					t.Errorf("sent %s", m.Method)
				}
				if m.Method == "Target.attachToTarget" && !strings.Contains(string(m.Params), `"T1"`) {
					t.Errorf("attached to %s, not the tab in front", m.Params)
				}
				if m.Method == "Runtime.callFunctionOn" && !strings.Contains(string(m.Params), `[\"still here\",\"a \\\"quote\\\"\"]`) {
					t.Errorf("asked %s", m.Params)
				}
			}
		})
	}
}

// Only what an isolated-world read needs is allowed: never an enable.
func TestAllowedMethods(t *testing.T) {
	want := []string{"Page.createIsolatedWorld", "Page.getFrameTree", "Runtime.callFunctionOn", "Runtime.evaluate", "Target.attachToTarget"}
	if got := AllowedMethods(); !slices.Equal(got, want) {
		t.Errorf("%v", got)
	}
}

// A look cut short closes its connection, so it is detached from the tab,
// before it returns, though the page never answers.
func TestACancelledTextLookDetachesBeforeItReturns(t *testing.T) {
	asked := make(chan struct{}, 1)
	b := newBrowser(t, page(func() (any, error) {
		asked <- struct{}{}
		return nil, cdptest.NoReply
	}), map[string]http.HandlerFunc{"/cdp/json/list": serves(list)})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan error, 1)
	go func() {
		_, err := b.src.Text(ctx, apiSession, []string{"x"})
		got <- err
	}()
	select {
	case <-asked:
	case <-time.After(5 * time.Second):
		t.Fatal("the page wasn't asked")
	}
	if b.Open() != 1 {
		t.Fatalf("%d connections open", b.Open())
	}
	start := time.Now()
	cancel()
	select {
	case err := <-got:
		if err == nil {
			t.Error("a cancelled look succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a cancelled look went on")
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("let go after %v", took)
	}
	b.closed(t)
}

// Whatever a Visual-mode watch reads, nothing speaks CDP: no connection,
// not even the request that would find where to open one.
func TestVisualLooksNeverSpeakCDP(t *testing.T) {
	var shot bytes.Buffer
	if err := png.Encode(&shot, image.NewGray(image.Rect(0, 0, 64, 64))); err != nil {
		t.Fatal(err)
	}
	b := newBrowser(t, func(m cdptest.Message) (any, error) { return nil, cdptest.Error{Message: m.Method} }, map[string]http.HandlerFunc{
		"/cdp/json/list": serves(list),
		"/tree":          serves(`{"doc":{"app":":1.0","id":"/d"},"whole":true,"nodes":[{"parent":-1,"role":116,"states":1073741824,"name":"Still here"}]}`),
		"/grid":          serves(strings.Repeat("x", sessions.GridSize)),
		"/screenshot":    serves(shot.String()),
	})
	ctx := context.Background()
	seen, err := b.src.Text(ctx, visualSession, []string{"STILL HERE", "gone"})
	if err != nil || !seen.Complete || seen.Doc == "" || !slices.Equal(seen.Found, []bool{true, false}) {
		t.Errorf("text: %+v, %v", seen, err)
	}
	if tabs, err := b.src.Tabs(ctx, visualSession); err != nil || len(tabs) != 2 {
		t.Errorf("tabs: %+v, %v", tabs, err)
	}
	if _, err := b.src.Grid(ctx, visualSession, nil); err != nil {
		t.Error(err)
	}
	if _, err := b.src.Screenshot(ctx, visualSession, &sessions.Region{X: 1, Y: 1, W: 10, H: 10}, 0); err != nil {
		t.Error(err)
	}
	if b.Dials() != 0 || len(b.Received()) != 0 {
		t.Errorf("%d CDP connections, %v sent", b.Dials(), b.Methods())
	}
	for _, p := range b.asked() {
		if strings.HasPrefix(p, "/cdp/") && p != "/cdp/json/list" {
			t.Errorf("asked for %s", p)
		}
	}
}

func TestTabs(t *testing.T) {
	b := newBrowser(t, nil, map[string]http.HandlerFunc{"/cdp/json/list": serves(list)})
	tabs, err := b.src.Tabs(context.Background(), apiSession)
	want := []sessions.Tab{{ID: "T1", URL: "https://x.example/front", Title: "Front"}, {ID: "T2", URL: "https://x.example/back", Title: "Back"}}
	if err != nil || !slices.Equal(tabs, want) {
		t.Errorf("%+v, %v", tabs, err)
	}
	for name, body := range map[string]string{"not JSON": "page text", "too long": "[" + strings.Repeat(" ", maxList) + "]"} {
		b := newBrowser(t, nil, map[string]http.HandlerFunc{"/cdp/json/list": serves(body)})
		if _, err := b.src.Tabs(context.Background(), apiSession); err == nil || strings.Contains(err.Error(), "page text") {
			t.Errorf("%s: %v", name, err)
		}
	}
	b = newBrowser(t, nil, map[string]http.HandlerFunc{"/cdp/json/list": func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "page text", http.StatusBadGateway)
	}})
	if _, err := b.src.Tabs(context.Background(), apiSession); err == nil || strings.Contains(err.Error(), "page text") {
		t.Errorf("an error with the container's words: %v", err)
	}
}

func TestGridIsCheckedForSize(t *testing.T) {
	for body, ok := range map[string]bool{
		strings.Repeat("a", sessions.GridSize):   true,
		strings.Repeat("a", sessions.GridSize-1): false,
		strings.Repeat("a", sessions.GridSize+1): false,
		strings.Repeat("a", 1<<20):               false,
		"":                                       false,
	} {
		b := newBrowser(t, nil, map[string]http.HandlerFunc{"/grid": serves(body)})
		got, err := b.src.Grid(context.Background(), apiSession, &sessions.Region{X: 1, Y: 2, W: 30, H: 40})
		if (err == nil) != ok || (ok && len(got) != sessions.GridSize) {
			t.Errorf("%d bytes: %d, %v", len(body), len(got), err)
		}
		if asked := b.asked(); !slices.Equal(asked, []string{"/grid?h=40&w=30&x=1&y=2"}) {
			t.Errorf("asked for %v", asked)
		}
	}
}

// screen is a 100x60 screenshot: red on the left half, blue on the right.
func screen(t *testing.T) string {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 100, 60))
	for y := range 60 {
		for x := range 100 {
			c := color.NRGBA{R: 200, A: 255}
			if x >= 50 {
				c = color.NRGBA{B: 100, A: 255}
			}
			img.SetNRGBA(x, y, c)
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestScreenshots(t *testing.T) {
	whole := screen(t)
	for _, c := range []struct {
		name   string
		region *sessions.Region
		width  int
		path   string
		w, h   int
		at     image.Point
		want   color.NRGBA
	}{
		{"whole", nil, 0, "/screenshot", 100, 60, image.Pt(10, 10), color.NRGBA{R: 200, A: 255}},
		{"whole, scaled by the browser", nil, 50, "/screenshot?width=50", 100, 60, image.Pt(90, 10), color.NRGBA{B: 100, A: 255}},
		{"a region", &sessions.Region{X: 40, Y: 10, W: 20, H: 30}, 0, "/screenshot", 20, 30, image.Pt(15, 5), color.NRGBA{B: 100, A: 255}},
		{"past the edges", &sessions.Region{X: 90, Y: 50, W: 100, H: 100}, 0, "/screenshot", 10, 10, image.Pt(0, 0), color.NRGBA{B: 100, A: 255}},
		{"a region, scaled", &sessions.Region{X: 0, Y: 0, W: 100, H: 60}, 20, "/screenshot", 20, 12, image.Pt(5, 5), color.NRGBA{R: 200, A: 255}},
		{"a region, scaled up", &sessions.Region{X: 0, Y: 0, W: 10, H: 10}, 20, "/screenshot", 10, 10, image.Pt(5, 5), color.NRGBA{R: 200, A: 255}},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newBrowser(t, nil, map[string]http.HandlerFunc{"/screenshot": serves(whole)})
			got, err := b.src.Screenshot(context.Background(), apiSession, c.region, c.width)
			if err != nil {
				t.Fatal(err)
			}
			img, err := png.Decode(bytes.NewReader(got))
			if err != nil {
				t.Fatal(err)
			}
			if img.Bounds().Dx() != c.w || img.Bounds().Dy() != c.h {
				t.Errorf("%v, want %dx%d", img.Bounds(), c.w, c.h)
			}
			at := c.at.Add(img.Bounds().Min)
			if got := color.NRGBAModel.Convert(img.At(at.X, at.Y)); got != c.want {
				t.Errorf("at %v: %v, want %v", c.at, got, c.want)
			}
			if asked := b.asked(); !slices.Equal(asked, []string{c.path}) {
				t.Errorf("asked for %v", asked)
			}
		})
	}
	// The whole screen's is checked as a region's is, though not decoded.
	region := &sessions.Region{W: 10, H: 10}
	for name, c := range map[string]struct {
		body    string
		regions []*sessions.Region
	}{
		"not a PNG":       {"<html>", []*sessions.Region{nil, region}},
		"a huge image":    {hugePNG(), []*sessions.Region{nil, region}},
		"a broken header": {whole[:20], []*sessions.Region{nil, region}},
		"a broken image":  {whole[:60], []*sessions.Region{region}},
		"off the screen":  {whole, []*sessions.Region{{X: 500, Y: 1, W: 10, H: 10}}},
	} {
		for _, r := range c.regions {
			for _, width := range []int{0, 50} {
				b := newBrowser(t, nil, map[string]http.HandlerFunc{"/screenshot": serves(c.body)})
				if got, err := b.src.Screenshot(context.Background(), apiSession, r, width); err == nil || strings.Contains(err.Error(), "html") {
					t.Errorf("%s, %+v, %d wide: %d bytes, %v", name, r, width, len(got), err)
				}
			}
		}
	}
}

// hugePNG is a few bytes that claim to be a 60,000x60,000 image.
func hugePNG() string {
	hdr := make([]byte, 13)
	binary.BigEndian.PutUint32(hdr, 60000)
	binary.BigEndian.PutUint32(hdr[4:], 60000)
	hdr[8], hdr[9] = 8, 6
	chunk := append([]byte("IHDR"), hdr...)
	out := append([]byte(nil), pngMagic...)
	out = binary.BigEndian.AppendUint32(out, uint32(len(hdr)))
	out = append(out, chunk...)
	out = binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(chunk))
	return string(out)
}

// A request whose caller goes away lets go at once, whatever it reads.
func TestCancelledReadsLetGo(t *testing.T) {
	hang := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}
	b := newBrowser(t, nil, map[string]http.HandlerFunc{"/grid": hang, "/screenshot": hang, "/cdp/json/list": hang, "/tree": hang})
	for name, read := range map[string]func(ctx context.Context) error{
		"grid": func(ctx context.Context) error { _, err := b.src.Grid(ctx, apiSession, nil); return err },
		"shot": func(ctx context.Context) error {
			_, err := b.src.Screenshot(ctx, apiSession, nil, 0)
			return err
		},
		"tabs": func(ctx context.Context) error { _, err := b.src.Tabs(ctx, apiSession); return err },
		"tree": func(ctx context.Context) error { _, err := b.src.Text(ctx, visualSession, []string{"x"}); return err },
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		start := time.Now()
		err := read(ctx)
		cancel()
		if err == nil || !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
			t.Errorf("%s: %v after %v", name, err, time.Since(start))
		}
	}
}
