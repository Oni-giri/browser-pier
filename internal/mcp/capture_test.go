package mcp

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/capture"
)

func makeMCPTestOggPage(flags byte, granule uint64, serial, seq uint32, payload []byte) []byte {
	var lacing []byte
	rem := len(payload)
	if rem == 0 {
		lacing = []byte{0}
	} else {
		for rem >= 255 {
			lacing = append(lacing, 255)
			rem -= 255
		}
		lacing = append(lacing, byte(rem))
	}
	raw := make([]byte, 27+len(lacing)+len(payload))
	copy(raw[0:4], "OggS")
	raw[4] = 0
	raw[5] = flags
	binary.LittleEndian.PutUint64(raw[6:14], granule)
	binary.LittleEndian.PutUint32(raw[14:18], serial)
	binary.LittleEndian.PutUint32(raw[18:22], seq)
	binary.LittleEndian.PutUint32(raw[22:26], 0x22334455)
	raw[26] = byte(len(lacing))
	copy(raw[27:], lacing)
	copy(raw[27+len(lacing):], payload)
	return raw
}

func makeMCPTestOpusHeaders(serial uint32) []byte {
	head := make([]byte, 19)
	copy(head[0:8], "OpusHead")
	head[8] = 1
	head[9] = 1
	binary.LittleEndian.PutUint32(head[12:16], 48000)
	tags := make([]byte, 16)
	copy(tags[0:8], "OpusTags")
	p0 := makeMCPTestOggPage(capture.OggFlagBOS, 0, serial, 0, head)
	p1 := makeMCPTestOggPage(0, 0, serial, 1, tags)
	return append(p0, p1...)
}

func mcpSyntheticDialer() capture.Dialer {
	var serial atomic.Uint32
	return func(ctx context.Context, _ string, _ bool) (io.ReadCloser, error) {
		pr, pw := io.Pipe()
		s := serial.Add(1)
		go func() {
			defer func() { _ = pw.Close() }()
			if _, err := pw.Write(makeMCPTestOpusHeaders(s)); err != nil {
				return
			}
			seq := uint32(2)
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					page := makeMCPTestOggPage(0, uint64(seq)*960, s, seq, bytes.Repeat([]byte{0x3c}, 64))
					if _, err := pw.Write(page); err != nil {
						return
					}
					seq++
				}
			}
		}()
		return pr, nil
	}
}

func TestCaptureMCPTools(t *testing.T) {
	f := newFixture(t)
	store := capture.NewStore(filepath.Join(f.m.Layout().DataDir, "captures"), slog.New(slog.DiscardHandler))
	cap := capture.NewCapturer(store, mcpSyntheticDialer(), slog.New(slog.DiscardHandler))
	cap.SetSegmentTiming(80*time.Millisecond, 20*time.Millisecond)
	t.Cleanup(func() {
		cap.Close()
		store.Close()
	})
	f.m.SetCapturer(cap, store)

	cs := f.connect(f.all, versions[0], nil)

	// Verify all three tools are registered and instructions never mention "record".
	list, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range list.Tools {
		names = append(names, tl.Name)
	}
	for _, want := range []string{"start_capture", "capture_status", "stop_capture"} {
		if !slices.Contains(names, want) {
			t.Errorf("missing MCP tool %q", want)
		}
	}
	if strings.Contains(strings.ToLower(instructions), "record") {
		t.Error("MCP instructions mention 'record'")
	}

	// Start a browser session.
	call(t, cs, "start_browser", map[string]any{"profile": "google", "mode": "visual"})
	s, ok := f.m.Live("google")
	if !ok {
		t.Fatal("expected live session for google")
	}

	// Switch off -> start_capture fails with a clear error.
	res, out := call(t, cs, "start_capture", map[string]any{"session_id": s.ID})
	if !res.IsError || !strings.Contains(strings.ToLower(out), "sound capture is off") {
		t.Fatalf("start_capture with switch off: err=%v out=%q", res.IsError, out)
	}

	// Turn profile sound capture switch on.
	p, err := f.m.Profiles().Get(context.Background(), "google")
	if err != nil {
		t.Fatal(err)
	}
	p.AllowSoundCapture = true
	if _, err := f.m.Profiles().Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if err := f.m.RefreshCapture(context.Background(), "google"); err != nil {
		t.Fatal(err)
	}

	// Invalid max_minutes -> error.
	res, out = call(t, cs, "start_capture", map[string]any{"session_id": s.ID, "max_minutes": 150})
	if !res.IsError {
		t.Fatalf("start_capture with max_minutes=150: expected error, got %q", out)
	}

	// Start capture with custom max_minutes.
	res, out = call(t, cs, "start_capture", map[string]any{"session_id": s.ID, "max_minutes": 30})
	if res.IsError || !strings.Contains(out, "max_minutes: 30") || !strings.Contains(out, "/api/sessions/"+s.ID+"/captures/") {
		t.Fatalf("start_capture: err=%v out=%q", res.IsError, out)
	}

	// Wait for at least one finished segment via capture_status while running.
	deadline := time.Now().Add(5 * time.Second)
	var statusOut string
	for {
		res, statusOut = call(t, cs, "capture_status", map[string]any{"session_id": s.ID})
		if res.IsError {
			t.Fatalf("capture_status: %q", statusOut)
		}
		if strings.Contains(statusOut, "0001.ogg") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for 0001.ogg in capture_status: %q", statusOut)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Extract the HTTP download route from capture_status output and fetch it over HTTP.
	idx := strings.Index(statusOut, "/api/sessions/"+s.ID+"/captures/")
	if idx < 0 {
		t.Fatalf("missing download route in capture_status: %q", statusOut)
	}
	routeEnd := strings.IndexAny(statusOut[idx:], "\n ")
	route := statusOut[idx:]
	if routeEnd > 0 {
		route = statusOut[idx : idx+routeEnd]
	}
	req, _ := http.NewRequest(http.MethodGet, f.srv.URL+route, nil)
	req.Header.Set("Authorization", "Bearer "+f.all)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	segBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/octet-stream" || !bytes.HasPrefix(segBytes, []byte("OggS")) {
		t.Fatalf("HTTP fetch %s: status=%d ct=%q len=%d", route, resp.StatusCode, resp.Header.Get("Content-Type"), len(segBytes))
	}

	// Another token cannot inspect, stop, or start a second capture.
	otherCS := f.connect(f.scoped, versions[0], nil)
	if res, out = call(t, otherCS, "capture_status", map[string]any{"session_id": s.ID}); !res.IsError {
		t.Errorf("other token capture_status succeeded: %q", out)
	}
	if res, out = call(t, otherCS, "stop_capture", map[string]any{"session_id": s.ID}); !res.IsError {
		t.Errorf("other token stop_capture succeeded: %q", out)
	}
	if res, out = call(t, otherCS, "start_capture", map[string]any{"session_id": s.ID}); !res.IsError || strings.Contains(out, "claude") {
		t.Errorf("other token start_capture: err=%v out=%q", res.IsError, out)
	}

	// Stop capture via MCP; files remain kept and download route is returned.
	res, out = call(t, cs, "stop_capture", map[string]any{"session_id": s.ID})
	if res.IsError || !strings.Contains(out, "Stopped sound capture") || !strings.Contains(out, "0001.ogg") {
		t.Fatalf("stop_capture: err=%v out=%q", res.IsError, out)
	}

	// Stop the browser, and verify capture_status STILL works after session ends.
	res, out = call(t, cs, "stop_browser", map[string]any{"session_id": s.ID})
	if res.IsError {
		t.Fatalf("stop_browser: %q", out)
	}
	res, out = call(t, cs, "capture_status", map[string]any{"session_id": s.ID})
	if res.IsError || !strings.Contains(out, "ended") || !strings.Contains(out, "0001.ogg") {
		t.Fatalf("capture_status after stop_browser: err=%v out=%q", res.IsError, out)
	}
}
