package api

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/capture"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// makeTestOggPage constructs a valid RFC 3533 Ogg page for unit tests.
func makeTestOggPage(flags byte, granule uint64, serial, seq uint32, payload []byte) []byte {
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
	binary.LittleEndian.PutUint32(raw[22:26], 0x11223344)
	raw[26] = byte(len(lacing))
	copy(raw[27:], lacing)
	copy(raw[27+len(lacing):], payload)
	return raw
}

func makeTestOpusHeaders(serial uint32) []byte {
	head := make([]byte, 19)
	copy(head[0:8], "OpusHead")
	head[8] = 1
	head[9] = 1
	binary.LittleEndian.PutUint32(head[12:16], 48000)
	tags := make([]byte, 16)
	copy(tags[0:8], "OpusTags")
	p0 := makeTestOggPage(capture.OggFlagBOS, 0, serial, 0, head)
	p1 := makeTestOggPage(0, 0, serial, 1, tags)
	return append(p0, p1...)
}

// syntheticOggDialer streams valid Ogg/Opus pages (optionally embedding payloadMarker)
// until ctx is cancelled.
func syntheticOggDialer(payloadMarker []byte) capture.Dialer {
	var serial atomic.Uint32
	return func(ctx context.Context, _ string, _ bool) (io.ReadCloser, error) {
		pr, pw := io.Pipe()
		s := serial.Add(1)
		go func() {
			defer func() { _ = pw.Close() }()
			if _, err := pw.Write(makeTestOpusHeaders(s)); err != nil {
				return
			}
			payload := payloadMarker
			if len(payload) == 0 {
				payload = bytes.Repeat([]byte{0x5a}, 64)
			}
			seq := uint32(2)
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					page := makeTestOggPage(0, uint64(seq)*960, s, seq, payload)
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

func wireTestCapturer(t *testing.T, f *fixture, dial capture.Dialer) (*capture.Capturer, *capture.Store) {
	t.Helper()
	store := capture.NewStore(filepath.Join(f.m.Layout().DataDir, "captures"), slog.New(slog.DiscardHandler))
	cap := capture.NewCapturer(store, dial, slog.New(slog.DiscardHandler))
	t.Cleanup(func() {
		cap.Close()
		store.Close()
	})
	f.m.SetCapturer(cap, store)
	return cap, store
}

func enableSoundCapture(t *testing.T, f *fixture, profile string, on bool) {
	t.Helper()
	p, err := f.m.Profiles().Get(context.Background(), profile)
	if err != nil {
		t.Fatal(err)
	}
	p.AllowSoundCapture = on
	if _, err := f.m.Profiles().Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if err := f.m.RefreshCapture(context.Background(), profile); err != nil {
		t.Fatal(err)
	}
}

func TestCaptureLifecycleAndAfterSessionEnd(t *testing.T) {
	f := newFixture(t)
	cap, _ := wireTestCapturer(t, f, syntheticOggDialer(nil))
	cap.SetSegmentTiming(80*time.Millisecond, 20*time.Millisecond)

	s := f.start(f.all, "google", "visual")

	// Profile switch is off by default -> 403.
	code, _, body := f.request(f.all, http.MethodPost, "/api/sessions/"+s.ID+"/capture", "")
	if code != http.StatusForbidden || !strings.Contains(strings.ToLower(body), "sound capture is off") {
		t.Fatalf("start with switch off: %d %s", code, body)
	}

	// Enable sound capture on profile.
	enableSoundCapture(t, f, "google", true)

	// Invalid bodies -> 400.
	for _, bad := range []string{
		`{"max_minutes": 0}`,
		`{"max_minutes": -5}`,
		`{"max_minutes": 121}`,
		`{"unknown": 1}`,
		`{not json`,
	} {
		code, _, body = f.request(f.all, http.MethodPost, "/api/sessions/"+s.ID+"/capture", bad)
		if code != http.StatusBadRequest {
			t.Errorf("start with %s: got %d (%s), want 400", bad, code, body)
		}
	}

	// No capture yet -> 404 on GET/DELETE.
	if code, _, _ := f.request(f.all, http.MethodGet, "/api/sessions/"+s.ID+"/capture", ""); code != http.StatusNotFound {
		t.Fatalf("get before start: %d, want 404", code)
	}
	if code, _, _ := f.request(f.all, http.MethodDelete, "/api/sessions/"+s.ID+"/capture", ""); code != http.StatusNotFound {
		t.Fatalf("stop before start: %d, want 404", code)
	}

	// Start with empty body -> defaults to 45 minutes.
	code, _, body = f.request(f.all, http.MethodPost, "/api/sessions/"+s.ID+"/capture", "")
	if code != http.StatusCreated {
		t.Fatalf("start capture: %d %s", code, body)
	}
	var started captureJSON
	if err := json.Unmarshal([]byte(body), &started); err != nil {
		t.Fatalf("unmarshal start: %v (%s)", err, body)
	}
	if started.ID == "" || started.SessionID != s.ID || started.State != "running" || started.MaxMinutes != 45 {
		t.Fatalf("unexpected start response: %+v", started)
	}
	wantPrefix := "/api/sessions/" + s.ID + "/captures/" + started.ID
	if started.DownloadPrefix != wantPrefix {
		t.Fatalf("download_prefix = %q, want %q", started.DownloadPrefix, wantPrefix)
	}

	// Wait for at least one finished segment while capture is STILL running.
	var running captureJSON
	deadline := time.Now().Add(5 * time.Second)
	for {
		code, _, body = f.request(f.all, http.MethodGet, "/api/sessions/"+s.ID+"/capture", "")
		if code != http.StatusOK {
			t.Fatalf("get while running: %d %s", code, body)
		}
		if err := json.Unmarshal([]byte(body), &running); err != nil {
			t.Fatal(err)
		}
		if len(running.Segments) >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for segment while running: %+v", running)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if running.State != "running" || running.TotalBytes <= 0 || running.DurationSeconds <= 0 {
		t.Errorf("running status: %+v", running)
	}
	seg := running.Segments[0]
	if seg.File != "0001.ogg" || seg.URL != wantPrefix+"/0001.ogg" || seg.Bytes <= 0 {
		t.Fatalf("first segment: %+v", seg)
	}

	// Fetch finished segment WHILE capture is still running.
	code, hdr, rawSeg := f.request(f.all, http.MethodGet, seg.URL, "")
	if code != http.StatusOK {
		t.Fatalf("download while running: %d %s", code, rawSeg)
	}
	if hdr.Get("Content-Type") != "application/octet-stream" {
		t.Errorf("Content-Type = %q, want application/octet-stream", hdr.Get("Content-Type"))
	}
	if hdr.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", hdr.Get("X-Content-Type-Options"))
	}
	if hdr.Get("Content-Security-Policy") != "sandbox" {
		t.Errorf("Content-Security-Policy = %q, want sandbox", hdr.Get("Content-Security-Policy"))
	}
	if !strings.HasPrefix(rawSeg, "OggS") || !strings.Contains(rawSeg, "OpusHead") {
		t.Errorf("segment missing OggS/OpusHead header")
	}

	// Deleting a running capture returns 409.
	if code, _, body := f.request(f.all, http.MethodDelete, wantPrefix, ""); code != http.StatusConflict {
		t.Errorf("delete while running: %d %s, want 409", code, body)
	}

	// Stop capture via DELETE /api/sessions/{id}/capture.
	code, _, body = f.request(f.all, http.MethodDelete, "/api/sessions/"+s.ID+"/capture", "")
	if code != http.StatusOK {
		t.Fatalf("stop capture: %d %s", code, body)
	}
	var stopped captureJSON
	if err := json.Unmarshal([]byte(body), &stopped); err != nil {
		t.Fatal(err)
	}
	if stopped.State != "ended" || stopped.StopReason != "stopped" || stopped.EndedAt == nil || len(stopped.Segments) == 0 {
		t.Fatalf("stopped response: %+v", stopped)
	}

	// Activity log must contain exactly one start and one stop entry (no duplicates).
	starts, stops := 0, 0
	for _, a := range f.m.Activity(s.ID) {
		if a.What == "Started a capture" {
			starts++
		}
		if strings.HasPrefix(a.What, "Stopped a capture (") {
			stops++
		}
	}
	if starts != 1 || stops != 1 {
		t.Errorf("activity counts: starts=%d stops=%d, want 1 and 1", starts, stops)
	}

	// Stop the browser session; status, list, download, and delete must still work!
	if code := f.call(f.all, http.MethodDelete, "/api/sessions/"+s.ID, "", nil); code != http.StatusOK {
		t.Fatalf("stop session: %d", code)
	}

	// Start on stopped session -> 409.
	if code, _, body := f.request(f.all, http.MethodPost, "/api/sessions/"+s.ID+"/capture", `{"max_minutes": 10}`); code != http.StatusConflict {
		t.Errorf("start on stopped session: %d %s, want 409", code, body)
	}

	// GET /capture works after session ends.
	var afterEnd captureJSON
	if code := f.call(f.all, http.MethodGet, "/api/sessions/"+s.ID+"/capture", "", &afterEnd); code != http.StatusOK || afterEnd.ID != started.ID || afterEnd.State != "ended" {
		t.Fatalf("get capture after session end: %d %+v", code, afterEnd)
	}

	// GET /captures lists it after session ends.
	var listed struct {
		Captures []captureJSON `json:"captures"`
	}
	if code := f.call(f.all, http.MethodGet, "/api/sessions/"+s.ID+"/captures", "", &listed); code != http.StatusOK || len(listed.Captures) != 1 || listed.Captures[0].ID != started.ID {
		t.Fatalf("list captures after session end: %d %+v", code, listed)
	}

	// Segment download still works after session ends.
	code, hdr, rawAfter := f.request(f.all, http.MethodGet, seg.URL, "")
	if code != http.StatusOK || rawAfter != rawSeg || hdr.Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("download after session end: %d len=%d want=%d ct=%q", code, len(rawAfter), len(rawSeg), hdr.Get("Content-Type"))
	}

	// DELETE /captures/{cid} works after session ends.
	if code, _, body := f.request(f.all, http.MethodDelete, wantPrefix, ""); code != http.StatusNoContent {
		t.Fatalf("delete capture after session end: %d %s", code, body)
	}
	if code, _, _ := f.request(f.all, http.MethodGet, seg.URL, ""); code != http.StatusNotFound {
		t.Fatalf("download after delete: %d, want 404", code)
	}
	if code := f.call(f.all, http.MethodGet, "/api/sessions/"+s.ID+"/captures", "", &listed); code != http.StatusOK || len(listed.Captures) != 0 {
		t.Fatalf("list after delete: %d %+v", code, listed)
	}
}

func TestCaptureTokenIsolationAndNoOwnerLeak(t *testing.T) {
	f := newFixture(t)
	cap, _ := wireTestCapturer(t, f, syntheticOggDialer(nil))
	cap.SetSegmentTiming(80*time.Millisecond, 20*time.Millisecond)
	enableSoundCapture(t, f, "google", true)

	_, otherTok, err := f.tokens.Create(context.Background(), "secret-bot-name", true, nil)
	if err != nil {
		t.Fatal(err)
	}

	s := f.start(f.all, "google", "api")

	// Start with otherTok ("secret-bot-name").
	code, _, body := f.request(otherTok, http.MethodPost, "/api/sessions/"+s.ID+"/capture", `{"max_minutes": 15}`)
	if code != http.StatusCreated {
		t.Fatalf("start by otherTok: %d %s", code, body)
	}
	var started captureJSON
	if err := json.Unmarshal([]byte(body), &started); err != nil {
		t.Fatal(err)
	}
	if started.MaxMinutes != 15 {
		t.Fatalf("max_minutes = %d, want 15", started.MaxMinutes)
	}

	// Wait for 0001.ogg to commit.
	deadline := time.Now().Add(5 * time.Second)
	for {
		var st captureJSON
		if c := f.call(otherTok, http.MethodGet, "/api/sessions/"+s.ID+"/capture", "", &st); c == http.StatusOK && len(st.Segments) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for segment")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// f.all ("claude") tries to start -> 409 WITHOUT naming "secret-bot-name"!
	code, _, body = f.request(f.all, http.MethodPost, "/api/sessions/"+s.ID+"/capture", "")
	if code != http.StatusConflict {
		t.Fatalf("second token start: %d %s, want 409", code, body)
	}
	if strings.Contains(body, "secret-bot-name") || strings.Contains(body, started.ID) {
		t.Errorf("409 leaked capture owner or id: %s", body)
	}

	// f.all gets 404 for GET /capture, DELETE /capture, segment download, and DELETE /captures/{cid}.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/sessions/" + s.ID + "/capture"},
		{http.MethodDelete, "/api/sessions/" + s.ID + "/capture"},
		{http.MethodGet, started.DownloadPrefix + "/0001.ogg"},
		{http.MethodDelete, started.DownloadPrefix},
	} {
		if code, _, b := f.request(f.all, tc.method, tc.path, ""); code != http.StatusNotFound {
			t.Errorf("other token %s %s: %d %s, want 404", tc.method, tc.path, code, b)
		}
	}

	// f.all's GET /captures returns empty list, never otherTok's capture.
	var list struct {
		Captures []captureJSON `json:"captures"`
	}
	if code := f.call(f.all, http.MethodGet, "/api/sessions/"+s.ID+"/captures", "", &list); code != http.StatusOK || len(list.Captures) != 0 {
		t.Fatalf("other token list: %d %+v, want empty", code, list)
	}

	// Stop as otherTok, then verify f.all STILL gets 404 after capture ended.
	if code, _, b := f.request(otherTok, http.MethodDelete, "/api/sessions/"+s.ID+"/capture", ""); code != http.StatusOK {
		t.Fatalf("owner stop: %d %s", code, b)
	}
	if code, _, _ := f.request(f.all, http.MethodGet, started.DownloadPrefix+"/0001.ogg", ""); code != http.StatusNotFound {
		t.Fatalf("other token download after stop: %d, want 404", code)
	}
	if code, _, _ := f.request(f.all, http.MethodDelete, started.DownloadPrefix, ""); code != http.StatusNotFound {
		t.Fatalf("other token delete after stop: %d, want 404", code)
	}
}

func TestCaptureConcurrentRevocationDuringStart(t *testing.T) {
	f := newFixture(t)
	wireTestCapturer(t, f, syntheticOggDialer(nil))
	enableSoundCapture(t, f, "google", true)

	tok, secret, err := f.tokens.Create(context.Background(), "ephemeral", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := f.start(f.all, "google", "api")

	// Start a request with a slow body that revokes the token AFTER RequireToken
	// has admitted the request, right before m.StartCapture's checkToken runs.
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte(`{"max_`))
		_ = f.tokens.Revoke(context.Background(), tok.ID)
		_, _ = pw.Write([]byte(`minutes": 10}`))
		_ = pw.Close()
	}()
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+"/api/sessions/"+s.ID+"/capture", pr)
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked during start: got %d %s, want 401", resp.StatusCode, body)
	}
	if _, active := f.m.CaptureStatus(s.ID); active {
		t.Fatal("capture was left active after revoked start")
	}
}

func TestCaptureSegmentPassesThroughScrubberUntouched(t *testing.T) {
	f := newFixture(t)
	// Embed the filledSecret verbatim inside binary Ogg payload bytes to prove
	// the scrubbing middleware passes application/octet-stream untouched.
	marker := append([]byte{0x00, 0xff, 0x01}, []byte(filledSecret)...)
	marker = append(marker, 0xfe, 0x00)
	cap, _ := wireTestCapturer(t, f, syntheticOggDialer(marker))
	cap.SetSegmentTiming(60*time.Millisecond, 15*time.Millisecond)
	enableSoundCapture(t, f, "google", true)

	s := f.start(f.all, "google", "visual")
	if err := f.m.RegisterSecret(s.ID, filledSecret); err != nil {
		t.Fatal(err)
	}

	var started captureJSON
	if code := f.call(f.all, http.MethodPost, "/api/sessions/"+s.ID+"/capture", "", &started); code != http.StatusCreated {
		t.Fatalf("start: %d", code)
	}
	var st captureJSON
	deadline := time.Now().Add(5 * time.Second)
	for {
		if code := f.call(f.all, http.MethodGet, "/api/sessions/"+s.ID+"/capture", "", &st); code == http.StatusOK && len(st.Segments) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for segment")
		}
		time.Sleep(20 * time.Millisecond)
	}

	code, hdr, raw := f.request(f.all, http.MethodGet, st.Segments[0].URL, "")
	if code != http.StatusOK {
		t.Fatalf("download: %d %s", code, raw)
	}
	if hdr.Get("Content-Type") != "application/octet-stream" ||
		hdr.Get("X-Content-Type-Options") != "nosniff" ||
		hdr.Get("Content-Security-Policy") != "sandbox" {
		t.Fatalf("headers: ct=%q nosniff=%q csp=%q", hdr.Get("Content-Type"), hdr.Get("X-Content-Type-Options"), hdr.Get("Content-Security-Policy"))
	}
	if !bytes.Contains([]byte(raw), marker) {
		t.Fatal("binary Ogg bytes were altered by scrubbing middleware")
	}
	if strings.Contains(raw, "<hidden>") {
		t.Fatal("binary Ogg response contains <hidden> scrubber substitution")
	}
}

func TestCaptureRoutesRefuseIdempotencyKey(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.all, "google", "visual")
	for _, r := range [][2]string{
		{http.MethodPost, "/api/sessions/" + s.ID + "/capture"},
		{http.MethodGet, "/api/sessions/" + s.ID + "/capture"},
		{http.MethodDelete, "/api/sessions/" + s.ID + "/capture"},
		{http.MethodGet, "/api/sessions/" + s.ID + "/captures"},
		{http.MethodGet, "/api/sessions/" + s.ID + "/captures/0123456789abcdef01234567/0001.ogg"},
		{http.MethodDelete, "/api/sessions/" + s.ID + "/captures/0123456789abcdef01234567"},
	} {
		req, _ := http.NewRequest(r[0], f.srv.URL+r[1], strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+f.all)
		req.Header.Set(IdempotencyHeader, "cap-call-1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "no call id is taken here") {
			t.Errorf("%s %s with Idempotency-Key: %d %s, want 400", r[0], r[1], resp.StatusCode, body)
		}
	}
}

func TestAgentCannotSetAllowSoundCaptureOnProfiles(t *testing.T) {
	f := newFixture(t)

	// POST /api/profiles with allow_sound_capture: true must be refused (400).
	code, _, body := f.request(f.all, http.MethodPost, "/api/profiles", `{"name": "cap-denied", "allow_sound_capture": true}`)
	if code != http.StatusBadRequest {
		t.Fatalf("POST /api/profiles with allow_sound_capture: %d %s, want 400", code, body)
	}
	if _, err := f.m.Profiles().Get(context.Background(), "cap-denied"); err == nil {
		t.Fatal("profile cap-denied was created despite unknown allow_sound_capture field")
	}

	// Normal profile creation leaves AllowSoundCapture false.
	code, _, body = f.request(f.all, http.MethodPost, "/api/profiles", `{"name": "cap-safe"}`)
	if code != http.StatusCreated {
		t.Fatalf("POST /api/profiles: %d %s", code, body)
	}
	p, err := f.m.Profiles().Get(context.Background(), "cap-safe")
	if err != nil || p.AllowSoundCapture {
		t.Fatalf("new profile: AllowSoundCapture=%v err=%v, want false", p.AllowSoundCapture, err)
	}

	// PATCH /api/profiles/{name} does not exist and cannot turn it on.
	code, _, _ = f.request(f.all, http.MethodPatch, "/api/profiles/cap-safe", `{"allow_sound_capture": true}`)
	if code != http.StatusNotFound && code != http.StatusMethodNotAllowed {
		t.Fatalf("PATCH /api/profiles/cap-safe: %d, want 404 or 405", code)
	}
	p, err = f.m.Profiles().Get(context.Background(), "cap-safe")
	if err != nil || p.AllowSoundCapture {
		t.Fatalf("after PATCH: AllowSoundCapture=%v err=%v, want false", p.AllowSoundCapture, err)
	}
}

func TestCaptureStartDuringHandoffReturnsConflict(t *testing.T) {
	f := newFixture(t)
	wireTestCapturer(t, f, syntheticOggDialer(nil))
	enableSoundCapture(t, f, "google", true)

	s := f.start(f.all, "google", "visual")
	if code, _, b := f.request(f.all, http.MethodPost, "/api/sessions/"+s.ID+"/handoff", `{"reason": "captcha", "require": "signin"}`); code != http.StatusCreated {
		t.Fatalf("handoff: %d %s", code, b)
	}
	cur, err := f.m.Get(context.Background(), s.ID)
	if err != nil || cur.State != sessions.NeedsHelp {
		t.Fatalf("session state = %v err=%v, want needs_help", cur.State, err)
	}
	code, _, body := f.request(f.all, http.MethodPost, "/api/sessions/"+s.ID+"/capture", "")
	if code != http.StatusConflict {
		t.Fatalf("start during handoff: %d %s, want 409", code, body)
	}
}

func TestCaptureStartDuringHumanControlAndHold(t *testing.T) {
	f := newFixture(t)
	cap, _ := wireTestCapturer(t, f, syntheticOggDialer(nil))
	cap.SetSegmentTiming(60*time.Millisecond, 15*time.Millisecond)
	enableSoundCapture(t, f, "google", true)

	s := f.start(f.all, "google", "visual")

	// Start a capture and wait for a finished segment before a person takes control.
	var started captureJSON
	if code := f.call(f.all, http.MethodPost, "/api/sessions/"+s.ID+"/capture", "", &started); code != http.StatusCreated {
		t.Fatalf("start capture: %d", code)
	}
	var st captureJSON
	deadline := time.Now().Add(5 * time.Second)
	for {
		if code := f.call(f.all, http.MethodGet, "/api/sessions/"+s.ID+"/capture", "", &st); code == http.StatusOK && len(st.Segments) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for segment")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Person takes direct control in live view (State stays Running, l.human == true).
	if err := f.m.TakeControl(s.ID, sessions.AdminHolder); err != nil {
		t.Fatalf("TakeControl: %v", err)
	}

	// GET status, GET list, GET segment, DELETE stop, and DELETE capture still work while human drives.
	if code, _, b := f.request(f.all, http.MethodGet, "/api/sessions/"+s.ID+"/capture", ""); code != http.StatusOK {
		t.Fatalf("GET /capture during human control: %d %s, want 200", code, b)
	}
	if code, _, b := f.request(f.all, http.MethodGet, "/api/sessions/"+s.ID+"/captures", ""); code != http.StatusOK {
		t.Fatalf("GET /captures during human control: %d %s, want 200", code, b)
	}
	if code, _, b := f.request(f.all, http.MethodGet, st.Segments[0].URL, ""); code != http.StatusOK {
		t.Fatalf("GET segment during human control: %d %s, want 200", code, b)
	}
	if code, _, b := f.request(f.all, http.MethodDelete, "/api/sessions/"+s.ID+"/capture", ""); code != http.StatusOK {
		t.Fatalf("DELETE /capture (stop) during human control: %d %s, want 200", code, b)
	}
	if code, _, b := f.request(f.all, http.MethodDelete, started.DownloadPrefix, ""); code != http.StatusNoContent {
		t.Fatalf("DELETE /captures/{cid} during human control: %d %s, want 204", code, b)
	}

	// POST /capture must be refused with 409 while person has control.
	code, _, body := f.request(f.all, http.MethodPost, "/api/sessions/"+s.ID+"/capture", "")
	if code != http.StatusConflict {
		t.Fatalf("POST /capture during human control: %d %s, want 409", code, body)
	}
	if !strings.Contains(body, "a person has control of this browser; wait for them to hand it back") {
		t.Fatalf("unexpected 409 body during human control: %s", body)
	}
	if _, active := f.m.CaptureStatus(s.ID); active {
		t.Fatal("capture became active despite human control")
	}

	f.m.ReleaseControl(s.ID)

	// HoldSession also refuses POST /capture with 409.
	relHold, err := f.m.HoldSession(s.ID)
	if err != nil {
		t.Fatalf("HoldSession: %v", err)
	}
	code, _, body = f.request(f.all, http.MethodPost, "/api/sessions/"+s.ID+"/capture", "")
	if code != http.StatusConflict || !strings.Contains(body, sessions.ErrSessionHeld.Error()) {
		t.Fatalf("POST /capture during HoldSession: %d %s, want 409 with %q", code, body, sessions.ErrSessionHeld.Error())
	}
	relHold()

	// Once human control and hold end, POST /capture succeeds again.
	if code, _, b := f.request(f.all, http.MethodPost, "/api/sessions/"+s.ID+"/capture", ""); code != http.StatusCreated {
		t.Fatalf("POST /capture after release: %d %s, want 201", code, b)
	}
}

func makeTestMP4Box(typ string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], payload)
	return out
}

func makeTestMP4Init() []byte {
	ftyp := makeTestMP4Box("ftyp", []byte("iso5\x00\x00\x02\x00iso5mp41"))
	var moovPayload []byte
	moovPayload = append(moovPayload, makeTestMP4Box("mvhd", make([]byte, 16))...)
	moovPayload = append(moovPayload, makeTestMP4Box("trak", make([]byte, 16))...)
	moovPayload = append(moovPayload, makeTestMP4Box("trak", make([]byte, 16))...)
	moovPayload = append(moovPayload, makeTestMP4Box("mvex", make([]byte, 16))...)
	moov := makeTestMP4Box("moov", moovPayload)
	return append(ftyp, moov...)
}

func makeTestMP4Fragment(seq uint32, payload []byte) []byte {
	mfhdBody := make([]byte, 8)
	binary.BigEndian.PutUint32(mfhdBody[4:8], seq)
	var moofPayload []byte
	moofPayload = append(moofPayload, makeTestMP4Box("mfhd", mfhdBody)...)
	moofPayload = append(moofPayload, makeTestMP4Box("traf", make([]byte, 12))...)
	moof := makeTestMP4Box("moof", moofPayload)
	mdat := makeTestMP4Box("mdat", payload)
	return append(moof, mdat...)
}

// syntheticMP4Dialer streams valid two-track fragmented MP4 boxes (optionally
// embedding payloadMarker in mdat) until ctx is cancelled, recording dialed regions.
func syntheticMP4Dialer(payloadMarker []byte, onDial func(region *capture.Region)) capture.VideoDialer {
	return func(ctx context.Context, _ string, region *capture.Region, _ bool) (io.ReadCloser, error) {
		if onDial != nil {
			var copyR *capture.Region
			if region != nil {
				r := *region
				copyR = &r
			}
			onDial(copyR)
		}
		pr, pw := io.Pipe()
		go func() {
			defer func() { _ = pw.Close() }()
			if _, err := pw.Write(makeTestMP4Init()); err != nil {
				return
			}
			payload := payloadMarker
			if len(payload) == 0 {
				payload = bytes.Repeat([]byte{0x42}, 64)
			}
			seq := uint32(1)
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if _, err := pw.Write(makeTestMP4Fragment(seq, payload)); err != nil {
						return
					}
					seq++
				}
			}
		}()
		return pr, nil
	}
}

func TestCaptureVideoValidationRegionAndDownload(t *testing.T) {
	f := newFixture(t)
	marker := append([]byte{0x00, 0x00, 0x01, 0x65}, []byte(filledSecret)...)
	marker = append(marker, 0xfe, 0x00)

	var dialedRegions []*capture.Region
	var dialMu = make(chan struct{}, 1)
	dialMu <- struct{}{}
	recordRegion := func(r *capture.Region) {
		<-dialMu
		dialedRegions = append(dialedRegions, r)
		dialMu <- struct{}{}
	}

	cap, _ := wireTestCapturer(t, f, syntheticOggDialer(nil))
	cap.SetVideoDialer(syntheticMP4Dialer(marker, recordRegion))
	cap.SetSegmentTiming(80*time.Millisecond, 20*time.Millisecond)
	enableSoundCapture(t, f, "google", true)

	_, otherTok, err := f.tokens.Create(context.Background(), "video-other", true, nil)
	if err != nil {
		t.Fatal(err)
	}

	s := f.start(f.all, "google", "visual")
	if err := f.m.RegisterSecret(s.ID, filledSecret); err != nil {
		t.Fatal(err)
	}

	// region with video: false -> 400 Bad Request.
	code, _, body := f.request(f.all, http.MethodPost, "/api/sessions/"+s.ID+"/capture",
		`{"video": false, "region": {"x": 10, "y": 20, "w": 200, "h": 100}}`)
	if code != http.StatusBadRequest || !strings.Contains(body, "region requires video: true") {
		t.Fatalf("region with video=false: %d %s, want 400 'region requires video: true'", code, body)
	}

	// Degenerate and out-of-bounds regions -> 400 Bad Request with ErrInvalidRegion.
	for _, bad := range []string{
		`{"video": true, "region": {"x": 10, "y": 10, "w": 0, "h": 100}}`,
		`{"video": true, "region": {"x": 10, "y": 10, "w": 1, "h": 100}}`,
		`{"video": true, "region": {"x": 9999, "y": 10, "w": 100, "h": 100}}`,
		`{"region": {"x": -100, "y": -100, "w": 50, "h": 50}}`,
	} {
		code, _, body = f.request(f.all, http.MethodPost, "/api/sessions/"+s.ID+"/capture", bad)
		if code != http.StatusBadRequest || !strings.Contains(body, capture.ErrInvalidRegion.Error()) {
			t.Errorf("bad region %s: got %d %s, want 400 %q", bad, code, body, capture.ErrInvalidRegion.Error())
		}
	}

	// Whole-screen video capture (video: true, no region).
	var whole captureJSON
	if code := f.call(f.all, http.MethodPost, "/api/sessions/"+s.ID+"/capture", `{"video": true}`, &whole); code != http.StatusCreated {
		t.Fatalf("start whole-screen video: %d", code)
	}
	if !whole.Video || whole.Region != nil {
		t.Fatalf("whole-screen start response: video=%v region=%+v, want true/nil", whole.Video, whole.Region)
	}
	if code, _, b := f.request(f.all, http.MethodDelete, "/api/sessions/"+s.ID+"/capture", ""); code != http.StatusOK {
		t.Fatalf("stop whole-screen capture: %d %s", code, b)
	}

	// Region without explicit video field -> implicitly enables video=true,
	// clamps to screen, and rounds width/height down to even >= 2.
	// Default profile screen is 1280x800; x=-10, y=50, w=321, h=241 -> x=0, y=50, w=310, h=240.
	var started captureJSON
	if code := f.call(f.all, http.MethodPost, "/api/sessions/"+s.ID+"/capture",
		`{"region": {"x": -10, "y": 50, "w": 321, "h": 241}}`, &started); code != http.StatusCreated {
		t.Fatalf("start region video: %d", code)
	}
	wantRegion := capture.Region{X: 0, Y: 50, W: 310, H: 240}
	if !started.Video || started.Region == nil || *started.Region != wantRegion {
		t.Fatalf("region start response: video=%v region=%+v, want true / %+v", started.Video, started.Region, wantRegion)
	}

	// Wait for at least one finalized segment containing BOTH .ogg and .mp4.
	var st captureJSON
	deadline := time.Now().Add(5 * time.Second)
	for {
		if code := f.call(f.all, http.MethodGet, "/api/sessions/"+s.ID+"/capture", "", &st); code == http.StatusOK && len(st.Segments) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for video segment: %+v", st)
		}
		time.Sleep(25 * time.Millisecond)
	}
	seg := st.Segments[0]
	wantPrefix := "/api/sessions/" + s.ID + "/captures/" + started.ID
	if seg.File != "0001.ogg" || seg.URL != wantPrefix+"/0001.ogg" || seg.Bytes <= 0 {
		t.Fatalf("unexpected audio segment metadata: %+v", seg)
	}
	if seg.VideoFile != "0001.mp4" || seg.VideoURL != wantPrefix+"/0001.mp4" || seg.VideoBytes <= 0 {
		t.Fatalf("unexpected video segment metadata: %+v", seg)
	}

	// Verify dialed region matches clamped/even screen-pixel region.
	<-dialMu
	gotDialed := append([]*capture.Region(nil), dialedRegions...)
	dialMu <- struct{}{}
	foundRegion := false
	for _, r := range gotDialed {
		if r != nil && *r == wantRegion {
			foundRegion = true
		}
	}
	if !foundRegion {
		t.Errorf("video dialer never received clamped region %+v (saw %+v)", wantRegion, gotDialed)
	}

	// Download .mp4 while running: verify exact binary passthrough (unscrubbed),
	// security headers, and filename in Content-Disposition.
	code, hdr, rawMP4 := f.request(f.all, http.MethodGet, seg.VideoURL, "")
	if code != http.StatusOK {
		t.Fatalf("download 0001.mp4 while running: %d %s", code, rawMP4)
	}
	if hdr.Get("Content-Type") != "application/octet-stream" ||
		hdr.Get("X-Content-Type-Options") != "nosniff" ||
		hdr.Get("Content-Security-Policy") != "sandbox" {
		t.Fatalf("mp4 security headers: ct=%q nosniff=%q csp=%q",
			hdr.Get("Content-Type"), hdr.Get("X-Content-Type-Options"), hdr.Get("Content-Security-Policy"))
	}
	if !strings.Contains(hdr.Get("Content-Disposition"), "0001.mp4") {
		t.Errorf("Content-Disposition = %q, want filename 0001.mp4", hdr.Get("Content-Disposition"))
	}
	if !bytes.Contains([]byte(rawMP4), []byte("ftyp")) || !bytes.Contains([]byte(rawMP4), marker) {
		t.Fatal("downloaded .mp4 missing ftyp or had binary secret marker altered by scrubber")
	}
	if strings.Contains(rawMP4, "<hidden>") {
		t.Fatal("downloaded .mp4 contains <hidden> scrubber substitution")
	}

	// Token isolation on .mp4 while running -> 404.
	if code, _, _ := f.request(otherTok, http.MethodGet, seg.VideoURL, ""); code != http.StatusNotFound {
		t.Fatalf("other token GET .mp4 while running: %d, want 404", code)
	}

	// Stop capture, then stop session; verify .mp4 remains downloadable and isolated.
	var stopped captureJSON
	if code := f.call(f.all, http.MethodDelete, "/api/sessions/"+s.ID+"/capture", "", &stopped); code != http.StatusOK {
		t.Fatalf("stop video capture: %d", code)
	}
	if !stopped.Video || stopped.Region == nil || *stopped.Region != wantRegion {
		t.Fatalf("stopped video metadata: video=%v region=%+v", stopped.Video, stopped.Region)
	}
	if code := f.call(f.all, http.MethodDelete, "/api/sessions/"+s.ID, "", nil); code != http.StatusOK {
		t.Fatalf("stop session: %d", code)
	}

	code, hdr, rawAfter := f.request(f.all, http.MethodGet, seg.VideoURL, "")
	if code != http.StatusOK || rawAfter != rawMP4 || hdr.Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("download .mp4 after session end: code=%d len=%d want=%d ct=%q", code, len(rawAfter), len(rawMP4), hdr.Get("Content-Type"))
	}
	if code, _, _ := f.request(otherTok, http.MethodGet, seg.VideoURL, ""); code != http.StatusNotFound {
		t.Fatalf("other token GET .mp4 after session end: %d, want 404", code)
	}
}
