// Package watch reads browsers for agents' watches (PROJ-214): it is the
// session manager's WatchSources. Every read is made while the manager
// holds a probe for it, whose context it is given: it lets go of whatever
// it opened as soon as that ends, and before it returns.
//
// Nothing here is the agent acting: no lease, no activity, none of the
// page tools' state, refs, baselines or read slots. In Visual mode nothing
// ever speaks CDP: the page's text comes from the accessibility tree
// (internal/visualtree), the screen from the X display, and /json/list is
// a plain HTTP GET, as a handoff's until_url reads it, which attaches to
// nothing. In API mode only the text is read over CDP, with a connection
// and an allow-list of its own, in an isolated world.
//
// Sound is the container's /audio/level, file choosers its /chooser, and
// downloads the profile's folder, read through os.Root (internal/files).
// Element watches and snapshots in events read the page's whole tree: the
// accessibility bus in Visual mode (internal/visualtree), and in API mode
// the page tools' reads (internal/pagetools), on a connection of their
// own that sends only what a read needs, never waiting for a read slot.
//
// The browser's container isn't trusted: every answer is capped and
// checked, and nothing read is logged or kept beyond what a watch needs.
package watch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Oni-giri/browser-pier/internal/cdp"
	"github.com/Oni-giri/browser-pier/internal/fence"
	"github.com/Oni-giri/browser-pier/internal/files"
	"github.com/Oni-giri/browser-pier/internal/pagetools"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
	"github.com/Oni-giri/browser-pier/internal/visualtree"
)

const (
	// maxList caps /json/list's answer, as elsewhere.
	maxList = 4 << 20
	// maxShot caps a screenshot as it is read, and maxPixels its size once
	// decoded.
	maxShot   = 64 << 20
	maxPixels = 1 << 25
	// maxSmall caps the answers of /audio/level and /chooser.
	maxSmall = 256 << 10
	// maxFileName caps a download's name in an event, in bytes.
	maxFileName = 240
)

// allowList is what a text look may send in API mode: attach to a tab
// and run one read in an isolated world.
var allowList = cdp.NewAllowList("watches", "Page.createIsolatedWorld", "Page.getFrameTree", "Runtime.callFunctionOn",
	"Runtime.evaluate", "Target.attachToTarget")

// AllowedMethods lists the CDP methods a look may send, for docs and tests.
func AllowedMethods() []string { return allowList.Methods() }

// Sources reads browsers through their control sockets.
type Sources struct {
	// sock finds a profile's control socket.
	sock func(profile string) string
	// pages, tree and files read API-mode pages, Visual-mode trees and
	// downloads (With); nil: those watches never fire.
	pages *pagetools.Tools
	tree  *visualtree.Tools
	files *files.Store
}

// New makes the sources for m's browsers; m.SetWatchSources takes them.
func New(m *sessions.Manager) *Sources {
	return &Sources{sock: func(profile string) string { return m.Layout().ControlSocket(profile) }}
}

// With gives the sources what element watches, snapshots and downloads
// read, and returns them.
func (s *Sources) With(pages *pagetools.Tools, tree *visualtree.Tools, fs *files.Store) *Sources {
	s.pages, s.tree, s.files = pages, tree, fs
	return s
}

// errNoReader: the sources weren't given what a watch reads (With).
var errNoReader = errors.New("this watch can't be read here")

var _ sessions.WatchSources = (*Sources)(nil)

// get makes one request to a browser's control socket, and reads its
// answer, at most limit bytes. Its connection is its own, and closes as
// it returns or ctx ends.
func (s *Sources) get(ctx context.Context, profile, target string, limit int64) ([]byte, error) {
	// The host is the profile's Unix socket, and target one of the fixed
	// paths below, with numbers.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://control"+target, nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", s.sock(profile))
		},
		DisableKeepAlives: true,
	}}
	resp, err := client.Do(req) //nolint:gosec // see above
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the browser answered %d", resp.StatusCode) // never its words
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, errors.New("the browser's answer is too long")
	}
	return body, nil
}

// Grid reads a region of the screen, or all but its taskbar, as a grid of
// brightness (the entrypoint's GET /grid).
func (s *Sources) Grid(ctx context.Context, sess sessions.Session, r *sessions.Region) ([]byte, error) {
	target := "/grid"
	if r != nil {
		target += "?" + url.Values{"x": {strconv.Itoa(r.X)}, "y": {strconv.Itoa(r.Y)},
			"w": {strconv.Itoa(r.W)}, "h": {strconv.Itoa(r.H)}}.Encode()
	}
	grid, err := s.get(ctx, sess.Profile, target, sessions.GridSize)
	if err == nil && len(grid) != sessions.GridSize {
		return nil, errors.New("the browser's grid has the wrong size")
	}
	return grid, err
}

// Tabs lists the page's tabs, the one in front first: Chromium lists them
// most recently in front first. It attaches to nothing.
func (s *Sources) Tabs(ctx context.Context, sess sessions.Session) ([]sessions.Tab, error) {
	body, err := s.get(ctx, sess.Profile, "/cdp/json/list", maxList)
	if err != nil {
		return nil, err
	}
	var all []struct {
		ID    string `json:"id"`
		Type  string `json:"type"`
		URL   string `json:"url"`
		Title string `json:"title"`
	}
	if err := json.Unmarshal(body, &all); err != nil {
		return nil, errors.New("the browser's list of tabs couldn't be read")
	}
	var tabs []sessions.Tab
	for _, t := range all {
		if t.Type == "page" && t.ID != "" {
			tabs = append(tabs, sessions.Tab{ID: t.ID, URL: t.URL, Title: t.Title})
		}
	}
	return tabs, nil
}

// Text looks for texts in the page in front: from the accessibility tree
// in Visual mode, its frames' text among it, and its top frame's rendered
// text (innerText) in API mode, which has none of its frames'.
func (s *Sources) Text(ctx context.Context, sess sessions.Session, texts []string) (sessions.TextSeen, error) {
	if sess.Mode != profiles.ModeAPI {
		f, err := visualtree.Find(ctx, s.sock(sess.Profile), texts)
		return sessions.TextSeen{Found: f.Texts, Complete: f.Complete, Doc: f.Doc}, err
	}
	tabs, err := s.Tabs(ctx, sess)
	if err != nil {
		return sessions.TextSeen{}, err
	}
	if len(tabs) == 0 {
		return sessions.TextSeen{}, errors.New("no tab is open")
	}
	return s.innerText(ctx, sess, tabs[0].ID, texts)
}

// jsTexts: which texts the page's rendered text has, ignoring case, as
// wait_for's check does (pagetools); whether its document has been parsed
// whole, as one still loading may have them yet, body or not; and when
// its document began (performance.timeOrigin), all in one evaluation, so
// all of one document. A reload or navigation makes a new timeOrigin, and
// nothing a page does within a document changes it: pushState and the
// hash don't, nor can the page's own scripts in this isolated world. It
// only reads: no domain is enabled, and nothing is left in the page.
const jsTexts = `/*bp:watchtexts*/ ((wants) => {
  const b = document.body, text = b ? b.innerText.toLowerCase() : '';
  return {origin: performance.timeOrigin, loaded: !!b && document.readyState !== 'loading', found: wants.map((w) => text.includes(w.toLowerCase()))};
})`

// innerText looks in one tab, over a CDP connection of its own, which is
// closed, detaching from the tab, as ctx ends (a call cancelled by its
// context leaves its connection open) and before this returns.
func (s *Sources) innerText(ctx context.Context, sess sessions.Session, target string, texts []string) (seen sessions.TextSeen, err error) {
	c, err := cdp.Dial(ctx, s.sock(sess.Profile), allowList, cdp.Options{MaxMessage: 1 << 20})
	if err != nil {
		return seen, err
	}
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer func() {
		stop()
		_ = c.Close()
	}()
	tgt, err := c.Attach(ctx, target)
	if err != nil {
		return seen, err
	}
	var tree struct {
		FrameTree struct {
			Frame struct {
				ID string `json:"id"`
			} `json:"frame"`
		} `json:"frameTree"`
	}
	if err := tgt.Call(ctx, "Page.getFrameTree", nil, &tree); err != nil {
		return seen, err
	}
	world, err := tgt.IsolatedWorld(ctx, tree.FrameTree.Frame.ID)
	if err != nil {
		return seen, err
	}
	wants, err := json.Marshal(texts)
	if err != nil {
		return seen, err
	}
	var out struct {
		Origin float64 `json:"origin"`
		Loaded bool    `json:"loaded"`
		Found  []bool  `json:"found"`
	}
	if err := tgt.Eval(ctx, world, jsTexts+"("+string(wants)+")", &out); err != nil {
		return seen, err
	}
	if len(out.Found) != len(texts) {
		return seen, errors.New("the page's answer has the wrong size")
	}
	if out.Origin <= 0 {
		return seen, errors.New("the page didn't say which document it is")
	}
	// The tab too: two could begin at the same moment.
	return sessions.TextSeen{Found: out.Found, Complete: out.Loaded, Doc: target + " " + strconv.FormatFloat(out.Origin, 'g', -1, 64)}, nil
}

// pngMagic starts every PNG.
var pngMagic = []byte("\x89PNG\r\n\x1a\n")

// Screenshot is the screen, scaled to width if set, or a region of it,
// cut off at the screen's edges, as a PNG.
func (s *Sources) Screenshot(ctx context.Context, sess sessions.Session, r *sessions.Region, width int) ([]byte, error) {
	target := "/screenshot"
	if r == nil && width > 0 {
		target += "?width=" + strconv.Itoa(width)
	}
	shot, err := s.get(ctx, sess.Profile, target, maxShot)
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(shot, pngMagic) {
		return nil, errors.New("the browser's screenshot isn't a PNG")
	}
	// Sized before anything decodes it, here or where it goes: a small
	// file can be a huge image.
	cfg, err := png.DecodeConfig(bytes.NewReader(shot))
	if err != nil {
		return nil, errors.New("the browser's screenshot couldn't be read")
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxPixels {
		return nil, errors.New("the browser's screenshot is too large")
	}
	if r == nil {
		return shot, nil
	}
	img, err := png.Decode(bytes.NewReader(shot))
	if err != nil {
		return nil, errors.New("the browser's screenshot couldn't be read")
	}
	box := image.Rect(r.X, r.Y, r.X+r.W, r.Y+r.H).Intersect(img.Bounds())
	if box.Empty() {
		return nil, errors.New("the region is outside the screen")
	}
	var out bytes.Buffer
	if err := png.Encode(&out, crop(img, box, width)); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// crop is box of img, scaled down to width (each pixel the average of
// those it covers) if that is smaller.
func crop(img image.Image, box image.Rectangle, width int) image.Image {
	w, h := box.Dx(), box.Dy()
	if width <= 0 || width >= w {
		if sub, ok := img.(interface {
			SubImage(image.Rectangle) image.Image
		}); ok {
			return sub.SubImage(box)
		}
		width = w
	}
	height := max(h*width/w, 1)
	out := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		y0, y1 := box.Min.Y+y*h/height, box.Min.Y+max((y+1)*h/height, y*h/height+1)
		for x := range width {
			x0, x1 := box.Min.X+x*w/width, box.Min.X+max((x+1)*w/width, x*w/width+1)
			var rs, gs, bs, n uint32
			for py := y0; py < y1; py++ {
				for px := x0; px < x1; px++ {
					r, g, b, _ := img.At(px, py).RGBA()
					rs, gs, bs, n = rs+r>>8, gs+g>>8, bs+b>>8, n+1
				}
			}
			out.SetNRGBA(x, y, color.NRGBA{R: uint8(rs / n), G: uint8(gs / n), B: uint8(bs / n), A: 0xff}) //nolint:gosec // averages of bytes
		}
	}
	return out
}

// Sound listens to the browser's sound for window (the entrypoint's GET
// /audio/level) and says its loudest peak, in dBFS. The sound server's
// monitor gives no samples while nothing plays, so a window whose
// pipeline played and measured nothing heard silence; one whose pipeline
// never played heard nothing it can vouch for: an error, not silence.
func (s *Sources) Sound(ctx context.Context, sess sessions.Session, window time.Duration) (float64, error) {
	body, err := s.get(ctx, sess.Profile, "/audio/level?ms="+strconv.FormatInt(window.Milliseconds(), 10), maxSmall)
	if err != nil {
		return 0, err
	}
	var out struct {
		PeakDB  *float64 `json:"peak_db"`
		Levels  int      `json:"levels"`
		Playing bool     `json:"playing"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.PeakDB == nil {
		return 0, errors.New("the browser's sound level couldn't be read")
	}
	switch {
	case out.Levels > 0:
		return *out.PeakDB, nil
	case out.Playing:
		return silentDB, nil
	}
	return 0, errors.New("the browser couldn't listen to its sound")
}

// silentDB is a window that heard no sample: silence.
const silentDB = -200.0

// chooserID is a chooser's id as the browser names them: never page text.
var chooserID = regexp.MustCompile(`^c[0-9]{1,9}$`)

// Choosers lists the ids of the page's open file choosers (the
// entrypoint's GET /chooser), as list_files does. What they accept is
// page text, and isn't read.
func (s *Sources) Choosers(ctx context.Context, sess sessions.Session) ([]string, error) {
	body, err := s.get(ctx, sess.Profile, "/chooser", maxSmall)
	if err != nil {
		return nil, err
	}
	var in struct {
		Choosers []struct {
			ID string `json:"id"`
		} `json:"choosers"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, errors.New("the browser's file choosers couldn't be read")
	}
	ids := []string{}
	for _, c := range in.Choosers {
		if chooserID.MatchString(c.ID) {
			ids = append(ids, c.ID)
		}
	}
	return ids, nil
}

// Downloads lists the profile's finished downloads through os.Root
// (files.Store.List): no download under way, nor a link. Names are page
// text: what a reader wouldn't see is taken out, each is one line, and
// capped.
func (s *Sources) Downloads(_ context.Context, sess sessions.Session) ([]sessions.DownloadFile, error) {
	if s.files == nil {
		return nil, errNoReader
	}
	list, err := s.files.List(sess.Profile)
	if err != nil {
		return nil, err
	}
	out := make([]sessions.DownloadFile, 0, len(list))
	for _, f := range list {
		out = append(out, sessions.DownloadFile{Name: cleanName(f.Name), Size: f.Size, Modified: f.Modified})
	}
	return out, nil
}

// cleanName is a download's name on one line, without what a reader
// wouldn't see, at most maxFileName bytes, a cut one's "…" included.
func cleanName(name string) string {
	name = strings.Join(strings.Fields(fence.Clean(name)), " ")
	if len(name) <= maxFileName {
		return name
	}
	cut := maxFileName - len("…")
	for cut > 0 && !utf8.RuneStart(name[cut]) {
		cut--
	}
	return name[:cut] + "…"
}

// Elements looks for targets in the page in front: in Visual mode from
// the accessibility tree, in API mode as act resolves targets.
func (s *Sources) Elements(ctx context.Context, sess sessions.Session, targets []string) (sessions.ElementsSeen, error) {
	if sess.Mode == profiles.ModeVisual {
		return visualtree.Elements(ctx, s.sock(sess.Profile), targets)
	}
	if s.pages == nil {
		return sessions.ElementsSeen{}, errNoReader
	}
	return s.pages.WatchElements(ctx, sess, targets)
}

// Snapshot reads the page's elements as text with refs for an event, as
// visual_snapshot or snapshot do, the refs made for lease generation gen.
func (s *Sources) Snapshot(ctx context.Context, sess sessions.Session, gen uint64) (string, error) {
	if sess.Mode == profiles.ModeVisual {
		if s.tree == nil {
			return "", errNoReader
		}
		return s.tree.WatchSnapshot(ctx, sess, gen)
	}
	if s.pages == nil {
		return "", errNoReader
	}
	return s.pages.WatchSnapshot(ctx, sess, gen)
}

// CheckElement checks an element watch's target for a session in mode:
// Visual mode reads only roles and names, never role=generic; API mode
// takes act's targets.
func (s *Sources) CheckElement(mode profiles.Mode, target string) error {
	if mode == profiles.ModeVisual {
		return visualtree.CheckElement(mode, target)
	}
	return pagetools.CheckWatchTarget(target)
}
