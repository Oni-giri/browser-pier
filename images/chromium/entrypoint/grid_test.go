package main

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// fakeScreen is an X server that answers GetImage on a screen of w x h,
// whose pixel at (x, y) has the brightness luma says. No test reaches a
// real display.
type fakeScreen struct {
	w, h int
	luma func(x, y int) byte
	// setup, if set, changes the connection's setup, and answer an
	// image's reply: its first 32 bytes and what follows.
	setup  func(data []byte)
	answer func(head, data []byte) ([]byte, []byte)
	// silent: it never answers GetImage.
	silent bool

	mu     sync.Mutex
	images []rect
}

// setupData is a setup reply past its first 8 bytes: a vendor, two pixmap
// formats, and a screen with two depths, the second with the root's visual.
func (f *fakeScreen) setupData() []byte {
	le := binary.LittleEndian
	data := make([]byte, 32+8+16+40+8+8+2*24)
	le.PutUint16(data[16:18], 5)
	copy(data[32:], "Fake!")
	data[20], data[21] = 1, 2
	formats := data[40:56]
	copy(formats, []byte{1, 1, 32})
	copy(formats[8:], []byte{24, 32, 32})
	sc := data[56:]
	le.PutUint32(sc, 0x100) // the root
	le.PutUint16(sc[20:], uint16(f.w))
	le.PutUint16(sc[22:], uint16(f.h))
	le.PutUint32(sc[32:], 0x22) // its visual
	sc[38], sc[39] = 24, 2
	sc[40] = 1 // a depth with no visuals
	depth := sc[48:]
	depth[0] = 24
	le.PutUint16(depth[2:], 2)
	for i, id := range []uint32{0x21, 0x22} {
		v := depth[8+24*i:]
		le.PutUint32(v, id)
		le.PutUint32(v[8:], 0xff0000)
		le.PutUint32(v[12:], 0xff00)
		le.PutUint32(v[16:], 0xff)
	}
	if f.setup != nil {
		f.setup(data)
	}
	return data
}

func (f *fakeScreen) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	le := binary.LittleEndian
	if _, err := io.ReadFull(c, make([]byte, 12)); err != nil {
		return
	}
	data := f.setupData()
	head := make([]byte, 8)
	head[0], head[2] = 1, 11
	le.PutUint16(head[6:8], uint16(len(data)/4))
	if _, err := c.Write(append(head, data...)); err != nil {
		return
	}
	for {
		req := make([]byte, 20) // GetImage's length; nothing else is sent
		if _, err := io.ReadFull(c, req); err != nil {
			return
		}
		r := rect{int(le.Uint16(req[8:])), int(le.Uint16(req[10:])), int(le.Uint16(req[12:])), int(le.Uint16(req[14:]))}
		f.mu.Lock()
		f.images = append(f.images, r)
		f.mu.Unlock()
		if f.silent {
			continue
		}
		reply := make([]byte, 32)
		if req[0] != 73 || req[1] != 2 || le.Uint32(req[4:]) != 0x100 || le.Uint32(req[16:]) != 0xffffffff ||
			r.X+r.W > f.w || r.Y+r.H > f.h || r.W == 0 || r.H == 0 {
			reply[1], reply[10] = 8, req[0] // BadMatch
			_, _ = c.Write(reply)
			continue
		}
		img := make([]byte, 0, 4*r.W*r.H)
		for y := r.Y; y < r.Y+r.H; y++ {
			for x := r.X; x < r.X+r.W; x++ {
				v := f.luma(x, y)
				img = append(img, v, v, v, 0xff) // a grey, and padding to ignore
			}
		}
		reply[0], reply[1] = 1, 24
		le.PutUint32(reply[4:], uint32(len(img)/4))
		if f.answer != nil {
			reply, img = f.answer(reply, img)
		}
		if _, err := c.Write(append(reply, img...)); err != nil {
			return
		}
	}
}

// reader is a gridReader of the screen, over pipes.
func (f *fakeScreen) reader(t *testing.T) *gridReader {
	t.Helper()
	g := newGridReader()
	g.dial = func(ctx context.Context) (*xconn, error) {
		cli, srv := net.Pipe()
		go f.serve(srv)
		_ = cli.SetDeadline(time.Now().Add(5 * time.Second))
		stop := context.AfterFunc(ctx, func() { _ = cli.Close() })
		x, err := xSetup(cli)
		if err != nil {
			stop()
			_ = cli.Close()
			return nil, err
		}
		x.stop = stop
		return x, nil
	}
	return g
}

func (f *fakeScreen) get(t *testing.T, g *gridReader, query string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	g.register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/grid"+query, nil))
	return rec
}

// A grid is each cell's average brightness, of a region cut off at the
// screen's edges or, without one, of all but the taskbar; it is always
// the same size, and read in strips of at most 1 MiB.
func TestGrid(t *testing.T) {
	byX := func(x, _ int) byte { return byte(x * 255 / 1280) }
	for _, c := range []struct {
		name, query string
		luma        func(x, y int) byte
		want        map[int]byte // cell: brightness
		strips      int
	}{
		{"everything but the taskbar", "", func(_, y int) byte {
			if y >= 800-panelHeight {
				return 255
			}
			return 40
		}, map[int]byte{0: 40, gridCols*gridRows - 1: 40}, 4},
		{"a gradient", "", byX, map[int]byte{0: 0, 80: 128, 159: 254}, 4},
		{"a region", "?x=640&y=100&w=320&h=200", byX, map[int]byte{0: 127, 159: 191}, 1},
		{"a region past the edges", "?x=1120&y=700&w=1000&h=1000", func(x, y int) byte {
			if x >= 1200 {
				return 200
			}
			return 10
		}, map[int]byte{0: 10, 79: 10, 80: 200, 159: 200}, 1},
		{"a region smaller than the grid", "?x=0&y=0&w=8&h=8", func(x, y int) byte { return byte(10 * (x + y)) },
			map[int]byte{0: 0, 159: 70, 99 * 160: 70, 100*160 - 1: 140}, 1},
		{"one bright row", "?x=0&y=0&w=1280&h=100", func(_, y int) byte {
			if y == 50 {
				return 100
			}
			return 0
		}, map[int]byte{49*160 + 5: 0, 50*160 + 5: 100, 51 * 160: 0}, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeScreen{w: 1280, h: 800, luma: c.luma}
			g := f.reader(t)
			for range 2 { // again, into the same buffers
				f.images = nil
				rec := f.get(t, g, c.query)
				if rec.Code != http.StatusOK || rec.Body.Len() != gridCols*gridRows || rec.Header().Get("Content-Type") != "application/octet-stream" {
					t.Fatalf("%d, %d bytes: %.100s", rec.Code, rec.Body.Len(), rec.Body)
				}
				for cell, want := range c.want {
					if got := int(rec.Body.Bytes()[cell]); got < int(want)-2 || got > int(want)+2 {
						t.Errorf("cell %d is %d, want %d", cell, got, want)
					}
				}
				if len(f.images) != c.strips {
					t.Errorf("read in %d strips, want %d", len(f.images), c.strips)
				}
				for _, r := range f.images {
					if 4*r.W*r.H > maxStrip {
						t.Errorf("a strip of %d bytes: %+v", 4*r.W*r.H, r)
					}
				}
			}
		})
	}
}

// What the server answers is checked before any of it is read, and only a
// display in the one format it can read is.
func TestGridRefusesWhatItCannotRead(t *testing.T) {
	le := binary.LittleEndian
	for name, f := range map[string]*fakeScreen{
		"too long":        {answer: func(head, data []byte) ([]byte, []byte) { le.PutUint32(head[4:], 1<<30); return head, data }},
		"too short":       {answer: func(head, data []byte) ([]byte, []byte) { le.PutUint32(head[4:], 1); return head, data[:4] }},
		"another depth":   {answer: func(head, data []byte) ([]byte, []byte) { head[1] = 16; return head, data }},
		"an error":        {answer: func(head, _ []byte) ([]byte, []byte) { head[0], head[1] = 0, 11; return head, nil }},
		"cut off":         {answer: func(head, data []byte) ([]byte, []byte) { return head[:16], nil }},
		"big-endian":      {setup: func(d []byte) { d[22] = 1 }},
		"16 bits deep":    {setup: func(d []byte) { d[56+38] = 16 }},
		"24-bit pixels":   {setup: func(d []byte) { d[40+8+1] = 24 }},
		"other masks":     {setup: func(d []byte) { le.PutUint32(d[56+48+8+24+8:], 0xff) }},
		"no such visual":  {setup: func(d []byte) { le.PutUint32(d[56+32:], 0x99) }},
		"too many depths": {setup: func(d []byte) { le.PutUint32(d[56+32:], 0x99); d[56+39] = 255 }},
		"no visuals there": {setup: func(d []byte) {
			le.PutUint16(d[56+48+2:], 0xffff)
		}},
		"no screen size": {setup: func(d []byte) { le.PutUint16(d[56+20:], 0) }},
	} {
		t.Run(name, func(t *testing.T) {
			f.w, f.h, f.luma = 1280, 800, func(int, int) byte { return 7 }
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- f.get(t, f.reader(t), "?x=0&y=0&w=100&h=100") }()
			select {
			case rec := <-done:
				if rec.Code != http.StatusInternalServerError || rec.Body.Len() > 500 {
					t.Errorf("%d, %d bytes: %.200s", rec.Code, rec.Body.Len(), rec.Body)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("it hangs")
			}
		})
	}
}

func TestGridRefusesBadRegions(t *testing.T) {
	f := &fakeScreen{w: 1280, h: 800, luma: func(int, int) byte { return 0 }}
	g := f.reader(t)
	for _, query := range []string{"?x=1", "?x=0&y=0&w=0&h=10", "?x=-1&y=0&w=10&h=10", "?x=0&y=0&w=10&h=40000",
		"?x=a&y=0&w=10&h=10", "?x=1280&y=0&w=10&h=10", "?x=0&y=800&w=10&h=10", "?x=99999999999999999999&y=0&w=10&h=10"} {
		if rec := f.get(t, g, query); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", query, rec.Code, rec.Body)
		}
	}
	if len(f.images) != 0 {
		t.Errorf("read %v", f.images)
	}
}

// One grab runs at a time, and one whose caller goes away lets go at
// once, though the X server never answers.
func TestGridGrabsLetGo(t *testing.T) {
	f := &fakeScreen{w: 1280, h: 800, luma: func(int, int) byte { return 0 }, silent: true}
	g := f.reader(t)
	grab := func(ctx context.Context) <-chan int {
		got := make(chan int, 1)
		go func() {
			rec := httptest.NewRecorder()
			g.serve(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/grid", nil))
			got <- rec.Code
		}()
		return got
	}
	asked := func(n int) {
		t.Helper()
		for start := time.Now(); ; time.Sleep(time.Millisecond) {
			f.mu.Lock()
			got := len(f.images)
			f.mu.Unlock()
			if got == n {
				return
			}
			if time.Since(start) > 2*time.Second {
				t.Fatalf("the server was asked %d times, want %d", got, n)
			}
		}
	}
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	first := grab(ctx1)
	asked(1)
	ctx2, cancel2 := context.WithCancel(context.Background())
	second := grab(ctx2)
	cancel2()
	select {
	case code := <-second:
		if code != http.StatusServiceUnavailable {
			t.Errorf("one waiting whose caller went away: %d", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("one waiting didn't let go")
	}
	asked(1) // it never ran
	start := time.Now()
	cancel1()
	select {
	case <-first:
		if took := time.Since(start); took > time.Second {
			t.Errorf("let go after %v", took)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("one under way didn't let go")
	}
	ctx3, cancel3 := context.WithCancel(context.Background())
	third := grab(ctx3)
	asked(2) // the next one runs
	cancel3()
	<-third
}
