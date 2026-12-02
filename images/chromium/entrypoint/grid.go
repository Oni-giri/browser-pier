package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

// The pixel grid (PROJ-214): GET /grid reads a region of the X display as
// a grid of brightness, for the orchestrator's screen watches. It is core
// X11's GetImage over the display's own socket, in pure Go: no CDP, no
// X extension (the entrypoint is built without cgo, so no MIT-SHM), no
// command run. It only reads, and only what the screen shows, as
// screenshots do: nothing of it can reach the page. It runs only when
// asked, so a browser without a screen watch spends nothing on it.
//
// It answers gridCols x gridRows bytes, row by row, whatever the region:
// each is the average brightness (0 to 255) of the part of it the cell
// covers. Never the pixels themselves. Without a region it reads all but
// the taskbar, whose clock would otherwise change it every minute.
const (
	gridCols = 160
	gridRows = 100
	// maxStrip caps one GetImage reply, in bytes: a region is read in
	// strips of whole rows this size at most, into one buffer, as every
	// reply of xconn's is capped (xconn.request).
	maxStrip = 1 << 20
	// gridTimeout bounds one grab, its wait for another included.
	gridTimeout = 3 * time.Second
	// maxPixel is the largest coordinate taken: X11's are 16-bit.
	maxPixel = 1 << 15
)

// gridReader serves GET /grid, one grab at a time, into buffers it keeps:
// grabs come every second or two.
type gridReader struct {
	busy chan struct{} // held by the grab under way
	dial func(ctx context.Context) (*xconn, error)
	// What is below is the grab's that holds busy.
	strip      []byte
	sum, count []uint32
	line       []uint32 // one row of pixels' sum in each column
	out        []byte
}

func newGridReader() *gridReader {
	return &gridReader{busy: make(chan struct{}, 1),
		dial: func(ctx context.Context) (*xconn, error) { return dialX(ctx, display) }}
}

func (g *gridReader) register(mux *http.ServeMux) { mux.HandleFunc("GET /grid", g.serve) }

// gridRegion is a request's region: x, y, w and h, all of them or none
// (ok is false).
func gridRegion(r *http.Request) (reg rect, ok bool, err error) {
	q := r.URL.Query()
	var v [4]int
	set := 0
	for i, name := range []string{"x", "y", "w", "h"} {
		s := q.Get(name)
		if s == "" {
			continue
		}
		set++
		if v[i], err = strconv.Atoi(s); err != nil || v[i] < 0 || v[i] >= maxPixel || (i > 1 && v[i] == 0) {
			return rect{}, false, errors.New(name + ": want a number of pixels")
		}
	}
	switch set {
	case 0:
		return rect{}, false, nil
	case 4:
		return rect{v[0], v[1], v[2], v[3]}, true, nil
	}
	return rect{}, false, errors.New("want x, y, w and h, or none of them")
}

func (g *gridReader) serve(w http.ResponseWriter, r *http.Request) {
	reg, some, err := gridRegion(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gridTimeout)
	defer cancel()
	select {
	case g.busy <- struct{}{}:
	case <-ctx.Done():
		http.Error(w, "another grab is under way", http.StatusServiceUnavailable)
		return
	}
	defer func() { <-g.busy }()
	grid, err := g.grab(ctx, reg, some)
	switch {
	case errors.Is(err, errOffScreen):
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	case err != nil:
		http.Error(w, "reading the screen failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(grid)))
	_, _ = w.Write(grid)
}

// errOffScreen: the region has no part on the screen.
var errOffScreen = errors.New("the region is outside the screen")

// grab reads a region (or, without one, the screen but its taskbar), cut
// off at the screen's edges. The grid it returns is g's until the next.
func (g *gridReader) grab(ctx context.Context, reg rect, some bool) ([]byte, error) {
	x, err := g.dial(ctx)
	if err != nil {
		return nil, fmt.Errorf("the X display: %w", err)
	}
	defer x.close()
	sw, sh, err := x.screen()
	if err != nil {
		return nil, err
	}
	if !some {
		reg = rect{0, 0, sw, sh}
		if sh > panelHeight {
			reg.H = sh - panelHeight
		}
	}
	if reg.X >= sw || reg.Y >= sh {
		return nil, errOffScreen
	}
	reg.W, reg.H = min(reg.W, sw-reg.X), min(reg.H, sh-reg.Y)

	if g.out == nil {
		g.sum, g.count = make([]uint32, gridCols*gridRows), make([]uint32, gridCols*gridRows)
		g.line, g.out = make([]uint32, gridCols), make([]byte, gridCols*gridRows)
		g.strip = make([]byte, maxStrip)
	}
	clear(g.sum)
	clear(g.count)
	stride := 4 * reg.W
	rows := len(g.strip) / stride // whole rows; at least one, as a row is at most 4 x 2^15 bytes
	for at := 0; at < reg.H; at += rows {
		n := min(rows, reg.H-at)
		if err := x.image(g.strip[:n*stride], rect{reg.X, reg.Y + at, reg.W, n}); err != nil {
			return nil, err
		}
		for i := range n {
			g.addRow(g.strip[i*stride:(i+1)*stride], at+i, reg.W, reg.H)
		}
	}
	for i := range g.out {
		g.out[i] = byte(g.sum[i] / max(g.count[i], 1)) //nolint:gosec // an average of bytes
	}
	return g.out, nil
}

// span is the part of n pixels that cell i of cells covers: at least one
// pixel, so a region smaller than the grid repeats some.
func span(i, cells, n int) (from, to int) {
	from = i * n / cells
	return from, max((i+1)*n/cells, from+1)
}

// addRow adds row y of the region (w x h), in BGRX, to the cells it is in.
func (g *gridReader) addRow(px []byte, y, w, h int) {
	for c := range gridCols {
		from, to := span(c, gridCols, w)
		sum := uint32(0)
		for p := 4 * from; p < 4*to; p += 4 {
			// Rec. 601 brightness, in whole numbers.
			sum += (29*uint32(px[p]) + 150*uint32(px[p+1]) + 77*uint32(px[p+2])) >> 8
		}
		g.line[c] = sum
	}
	for r := range gridRows {
		from, to := span(r, gridRows, h)
		if y < from || y >= to {
			continue
		}
		for c := range gridCols {
			cf, ct := span(c, gridCols, w)
			g.sum[r*gridCols+c] += g.line[c]
			g.count[r*gridCols+c] += uint32(ct - cf) //nolint:gosec // at most a screen's width
		}
	}
}

// screen is the size of the first screen, from the connection's setup,
// which must give the one pixel format image reads: 24-bit colour in 32
// bits, least significant byte first, as Xvfb has at depth 24.
func (x *xconn) screen() (w, h int, err error) {
	le := binary.LittleEndian
	bad := errors.New("x11 setup: not a 24-bit display in 32-bit pixels")
	s := x.setup
	if len(s) < 32 || s[22] != 0 { // the byte order of images
		return 0, 0, bad
	}
	formats := 32 + pad4(int(le.Uint16(s[16:18])))
	screen := formats + 8*int(s[21])
	if len(s) < screen+40 {
		return 0, 0, errors.New("x11 setup: no screen")
	}
	sc := s[screen:]
	w, h = int(le.Uint16(sc[20:22])), int(le.Uint16(sc[22:24]))
	depth, visual := sc[38], le.Uint32(sc[32:36])
	if depth != 24 || w <= 0 || h <= 0 || w >= maxPixel || h >= maxPixel {
		return 0, 0, bad
	}
	ok := false
	for f := formats; f < screen; f += 8 {
		if s[f] == depth {
			ok = s[f+1] == 32 && s[f+2] == 32 // bits a pixel, and each row's padding
		}
	}
	if !ok {
		return 0, 0, bad
	}
	// The root's visual, among those of the depths the screen allows.
	at := screen + 40
	for range sc[39] {
		if len(s) < at+8 {
			return 0, 0, errors.New("x11 setup: short screen")
		}
		n := int(le.Uint16(s[at+2 : at+4]))
		at += 8
		if len(s) < at+24*n {
			return 0, 0, errors.New("x11 setup: short screen")
		}
		for v := at; v < at+24*n; v += 24 {
			if le.Uint32(s[v:v+4]) == visual {
				if le.Uint32(s[v+8:v+12]) != 0xff0000 || le.Uint32(s[v+12:v+16]) != 0xff00 || le.Uint32(s[v+16:v+20]) != 0xff {
					return 0, 0, bad
				}
				return w, h, nil
			}
		}
		at += 24 * n
	}
	return 0, 0, errors.New("x11 setup: the screen's visual isn't there")
}

// image reads a part of the root window into dst, which must be exactly
// its size, 4 bytes a pixel (BGRX). A reply of any other size is an
// error: none of it is read.
func (x *xconn) image(dst []byte, r rect) error {
	if len(dst) != 4*r.W*r.H || len(dst) > maxStrip {
		return errors.New("x11 GetImage: wrong buffer")
	}
	body := u32(x.root, 0, 0, 0xffffffff) // all planes
	le := binary.LittleEndian
	for i, v := range []int{r.X, r.Y, r.W, r.H} {
		le.PutUint16(body[4+2*i:], uint16(v)) //nolint:gosec // under maxPixel
	}
	if err := x.send(73, 2, body); err != nil { // GetImage, ZPixmap
		return err
	}
	head, more, err := x.reply()
	if err != nil {
		return err
	}
	if head[1] != 24 || int64(more)*4 != int64(len(dst)) {
		return fmt.Errorf("x11 GetImage: %d bytes at depth %d, not the %d asked for at 24", int64(more)*4, head[1], len(dst))
	}
	_, err = io.ReadFull(x.c, dst)
	return err
}
