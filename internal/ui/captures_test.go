package ui

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/capture"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

const (
	capTestSession = "abcdef0123456789abcdef01"
	capTestID      = "cap_0123456789abcdef01234567"
)

func buildTestOggPage(headerType byte, granule uint64, serial, seq uint32, payload []byte) []byte {
	var segs []byte
	rem := len(payload)
	for rem >= 255 {
		segs = append(segs, 255)
		rem -= 255
	}
	segs = append(segs, byte(rem))
	var buf bytes.Buffer
	buf.WriteString("OggS")
	buf.WriteByte(0)
	buf.WriteByte(headerType)
	var b8 [8]byte
	binary.LittleEndian.PutUint64(b8[:], granule)
	buf.Write(b8[:])
	var b4 [4]byte
	binary.LittleEndian.PutUint32(b4[:], serial)
	buf.Write(b4[:])
	binary.LittleEndian.PutUint32(b4[:], seq)
	buf.Write(b4[:])
	buf.Write([]byte{0, 0, 0, 0})
	buf.WriteByte(byte(len(segs)))
	buf.Write(segs)
	buf.Write(payload)
	return buf.Bytes()
}

func buildTestOpusStream(serial uint32, payload []byte) []byte {
	opusHead := make([]byte, 19)
	copy(opusHead[0:8], "OpusHead")
	opusHead[8] = 1
	opusHead[9] = 1
	binary.LittleEndian.PutUint32(opusHead[12:16], 48000)

	opusTags := make([]byte, 16)
	copy(opusTags[0:8], "OpusTags")
	binary.LittleEndian.PutUint32(opusTags[8:12], 0)
	binary.LittleEndian.PutUint32(opusTags[12:16], 0)

	var out bytes.Buffer
	out.Write(buildTestOggPage(0x02, 0, serial, 0, opusHead))
	out.Write(buildTestOggPage(0x00, 0, serial, 1, opusTags))
	out.Write(buildTestOggPage(0x00, 960, serial, 2, payload))
	return out.Bytes()
}

type fakeCapDialer struct {
	mu sync.Mutex
	ch chan *io.PipeWriter
}

func newFakeCapDialer() *fakeCapDialer {
	return &fakeCapDialer{ch: make(chan *io.PipeWriter, 16)}
}

func (d *fakeCapDialer) dial(ctx context.Context, _ string, _ bool) (io.ReadCloser, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	pr, pw := io.Pipe()
	d.mu.Lock()
	select {
	case d.ch <- pw:
	default:
	}
	d.mu.Unlock()
	go func() {
		<-ctx.Done()
		_ = pw.Close()
	}()
	return pr, nil
}

func (f *fixture) withCapture() (*capture.Store, *capture.Capturer, *fakeCapDialer) {
	f.t.Helper()
	log := slog.New(slog.DiscardHandler)
	store := capture.NewStore(filepath.Join(f.m.Layout().DataDir, "captures"), log)
	dialer := newFakeCapDialer()
	capr := capture.NewCapturer(store, dialer.dial, log)
	f.m.SetCapturer(capr, store)
	f.t.Cleanup(func() {
		capr.Close()
		store.Close()
	})
	return store, capr, dialer
}

func (f *fixture) seedFinishedCapture(store *capture.Store, profile, sessionID, captureID, tokenName string) capture.CaptureInfo {
	f.t.Helper()
	dir := filepath.Join(f.m.Layout().DataDir, "captures", profile, sessionID, captureID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		f.t.Fatal(err)
	}
	at := time.Now().Add(-30 * time.Minute).UTC().Truncate(time.Second)
	ended := at.Add(2 * time.Minute)
	seg1 := buildTestOpusStream(1, []byte("opus-audio-segment-one"))
	seg2 := buildTestOpusStream(2, []byte("opus-audio-segment-two"))
	info := capture.CaptureInfo{
		ID:              captureID,
		SessionID:       sessionID,
		Profile:         profile,
		TokenID:         "tok_test",
		TokenName:       tokenName,
		State:           capture.StateEnded,
		StartedAt:       at,
		EndedAt:         &ended,
		MaxMinutes:      45,
		StopReason:      "stopped",
		TotalBytes:      int64(len(seg1) + len(seg2)),
		DurationSeconds: 120,
		Segments: []capture.Segment{
			{File: "0001.ogg", Start: at, End: at.Add(45 * time.Second), Bytes: int64(len(seg1))},
			{File: "0002.ogg", Start: at.Add(75 * time.Second), End: ended, Bytes: int64(len(seg2))},
		},
		Gaps: []capture.Gap{
			{Start: at.Add(45 * time.Second), End: at.Add(75 * time.Second), Reason: capture.Person},
		},
	}
	b, err := json.Marshal(info)
	if err != nil {
		f.t.Fatal(err)
	}
	for name, body := range map[string][]byte{
		"index.json": b,
		"0001.ogg":   seg1,
		"0002.ogg":   seg2,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
	if err := store.Reconcile(map[string]bool{profile: true}); err != nil {
		f.t.Fatal(err)
	}
	got, err := store.GetInSession(profile, sessionID, captureID)
	if err != nil {
		f.t.Fatal(err)
	}
	return got
}

func TestSoundCaptureProfileSwitchAndToggleOffStopsCapture(t *testing.T) {
	f := newFixture(t)
	_, _, dialer := f.withCapture()
	f.profile("google")

	// Default off.
	if p, _ := f.m.Profiles().Get(context.Background(), "google"); p.AllowSoundCapture {
		t.Fatal("a new profile has AllowSoundCapture enabled by default")
	}

	// New profile and Edit profile both render the switch and its explicit warning.
	for _, path := range []string{"/profiles/new", "/profiles/google/edit"} {
		page := f.get(path)
		want(t, page, http.StatusOK,
			`name="allow_sound_capture"`,
			"Agents may capture sound",
			"calls, voicemails, or meetings",
			"optional video",
			"what plays on screen",
		)
	}

	// Creating a profile with the switch checked persists AllowSoundCapture=true.
	createForm := url.Values{
		"name":                      {"media"},
		"policy":                    {"pin"},
		"mode":                      {"visual"},
		"auto_stop":                 {"15"},
		"screen":                    {"1440x900"},
		"allow_sound_capture_field": {"1"},
		"allow_sound_capture":       {"1"},
	}
	if r := f.post("/profiles", createForm); r.code != http.StatusSeeOther {
		t.Fatalf("create profile: %d %.400s", r.code, r.body)
	}
	if p, err := f.m.Profiles().Get(context.Background(), "media"); err != nil || !p.AllowSoundCapture {
		t.Fatalf("created profile AllowSoundCapture=%v err=%v, want true", p.AllowSoundCapture, err)
	}

	// Edit google to turn AllowSoundCapture on.
	editOn := url.Values{
		"policy":                    {"pin"},
		"mode":                      {"visual"},
		"auto_stop":                 {"15"},
		"screen":                    {"1440x900"},
		"allow_sound_capture_field": {"1"},
		"allow_sound_capture":       {"1"},
	}
	if r := f.post("/profiles/google/edit", editOn); r.code != http.StatusSeeOther {
		t.Fatalf("save on: %d %.400s", r.code, r.body)
	}
	if p, _ := f.m.Profiles().Get(context.Background(), "google"); !p.AllowSoundCapture {
		t.Fatal("AllowSoundCapture wasn't saved on edit")
	}

	// Start a browser and a sound capture on google.
	sess, _, err := f.m.Start(context.Background(), "google", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.StartCapture(context.Background(), sess.ID, "tok1", "transcriber", 45, func() bool { return true }); err != nil {
		t.Fatalf("StartCapture: %v", err)
	}
	select {
	case pw := <-dialer.ch:
		_, _ = pw.Write(buildTestOpusStream(1, []byte("hello")))
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for capture stream dial")
	}
	if active, _, _ := f.m.CaptureState(sess.ID); !active {
		t.Fatal("expected active capture before toggling switch off")
	}

	// Turn the switch off via Edit profile -> RefreshCapture stops the running capture immediately.
	editOff := url.Values{
		"policy":                    {"pin"},
		"mode":                      {"visual"},
		"auto_stop":                 {"15"},
		"screen":                    {"1440x900"},
		"allow_sound_capture_field": {"1"},
	}
	if r := f.post("/profiles/google/edit", editOff); r.code != http.StatusSeeOther {
		t.Fatalf("save off: %d %.400s", r.code, r.body)
	}
	if p, _ := f.m.Profiles().Get(context.Background(), "google"); p.AllowSoundCapture {
		t.Fatal("AllowSoundCapture stayed true after turning off")
	}
	if active, _, _ := f.m.CaptureState(sess.ID); active {
		t.Fatal("turning Agents may capture sound off did not stop the running capture")
	}
}

func TestSettingsSpaceForCapturesSeparateFromRecordings(t *testing.T) {
	f := newFixture(t)
	// Nil CaptureStore: Settings and profile pages must render cleanly without panicking.
	want(t, f.get("/settings"), http.StatusOK, "Space for captures", `name="cap_cap_mb"`, `value="1024"`)

	store, _, _ := f.withCapture()
	f.profile("google")
	f.seedFinishedCapture(store, "google", capTestSession, capTestID, "transcriber")

	// Settings renders default 1024 MB and shows current capture usage.
	want(t, f.get("/settings"), http.StatusOK,
		"Space for captures",
		`name="cap_cap_mb"`,
		`value="1024"`,
		`name="rec_cap_mb"`,
		`value="2048"`,
	)

	// Invalid capture caps are refused with 422 without changing recordings limits.
	for _, bad := range []url.Values{{"cap_cap_mb": {"10"}}, {"cap_cap_mb": {"0"}}, {"cap_cap_mb": {"abc"}}} {
		if r := f.post("/settings", bad); r.code != http.StatusUnprocessableEntity {
			t.Errorf("settings %v: %d, want 422", bad, r.code)
		}
	}

	// Changing Space for captures updates CaptureStore limits and leaves recordings limits untouched.
	recBefore := f.recordings.Limits()
	if r := f.post("/settings", url.Values{"cap_cap_mb": {"256"}}); r.code != http.StatusSeeOther {
		t.Fatalf("save settings: %d %.300s", r.code, r.body)
	}
	if got := store.Limits(); got.MaxBytes != 256<<20 || got.MinFree != 1<<30 || got.Retention != 24*time.Hour {
		t.Fatalf("capture store limits = %+v, want MaxBytes=256MiB MinFree=1GiB Retention=24h", got)
	}
	if recAfter := f.recordings.Limits(); recAfter != recBefore {
		t.Fatalf("recordings limits changed from %+v to %+v", recBefore, recAfter)
	}

	// Reloading Settings reflects the saved 256 MB cap.
	want(t, f.get("/settings"), http.StatusOK, `name="cap_cap_mb"`, `value="256"`)
}

func TestCapturePillLiveViewLineAndAdminStop(t *testing.T) {
	f := newFixture(t)
	_, _, dialer := f.withCapture()
	f.profile("google")
	p, _ := f.m.Profiles().Get(context.Background(), "google")
	p.AllowSoundCapture = true
	if _, err := f.m.Profiles().Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	sess, _, err := f.m.Start(context.Background(), "google", "")
	if err != nil {
		t.Fatal(err)
	}

	// Before capture starts: no Capturing pill, capture-line is hidden.
	before := f.get("/profiles/google")
	want(t, before, http.StatusOK, `id="capture-line"`, `hidden`, "Sound captures")
	if strings.Contains(before.body, `>Capturing<`) || strings.Contains(before.body, `>Capture paused<`) {
		t.Fatal("profile page showed Capturing pill before any capture started")
	}

	// Start capture.
	if _, err := f.m.StartCapture(context.Background(), sess.ID, "tok1", "transcriber", 45, func() bool { return true }); err != nil {
		t.Fatalf("StartCapture: %v", err)
	}
	select {
	case pw := <-dialer.ch:
		_, _ = pw.Write(buildTestOpusStream(1, []byte("hello-world")))
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for capture stream dial")
	}

	// Profile page shows Capturing pill (non-orange), Stop button, stop-dialog data-agent fallback, and visible live-view line.
	activePage := f.get("/profiles/google")
	want(t, activePage, http.StatusOK,
		`<span class="pill rec"`,
		`>Capturing</span>`,
		`action="/profiles/google/capture/stop"`,
		`id="capture-line" class="capture-line"`,
		`data-dialog="stop-dialog" data-name="google" data-agent="transcriber"`,
		`transcriber`,
	)
	if strings.Contains(activePage.body, "pill help") {
		t.Fatal("profile page rendered an orange pill while only capturing (no help needed)")
	}
	if strings.Contains(activePage.body, `id="capture-line" class="capture-line" role="status" hidden`) {
		t.Fatal("live-view capture line is hidden while capture is active")
	}

	// Profiles page menu also sets stop-dialog data-agent from CapturingBy when InUseBy is empty.
	profilesPage := f.get("/profiles")
	want(t, profilesPage, http.StatusOK, `data-dialog="stop-dialog" data-name="google" data-agent="transcriber"`)

	// Overview shows Capturing pill (non-orange).
	ov := f.get("/")
	want(t, ov, http.StatusOK, `<span class="pill rec">Capturing</span>`)
	if strings.Contains(ov.body, "pill help") {
		t.Fatal("overview rendered an orange pill while only capturing")
	}

	// htmx side poll includes OOB swaps for both header pill and live-view line.
	sidePoll := f.get("/profiles/google/side", "HX-Request", "true")
	want(t, sidePoll, http.StatusOK,
		`id="capture-pill"`,
		`hx-swap-oob="true"`,
		`id="capture-line"`,
		`hx-swap-oob="outerHTML"`,
		`Capturing`,
	)

	// Pause capture (via PauseRecording, simulating a takeover/hold/pause gate close).
	release, err := f.m.PauseRecording(sess.ID)
	if err != nil {
		t.Fatalf("PauseRecording: %v", err)
	}
	pausedPage := f.get("/profiles/google")
	want(t, pausedPage, http.StatusOK,
		`<span class="pill rec paused"`,
		`>Capture paused</span>`,
		`class="capture-line paused"`,
		`action="/profiles/google/capture/stop"`,
	)
	if strings.Contains(pausedPage.body, "pill help") {
		t.Fatal("paused capture rendered an orange pill")
	}
	release()

	// Admin Stop button stops the capture cleanly.
	stopResp := f.post("/profiles/google/capture/stop", url.Values{})
	if stopResp.code != http.StatusSeeOther {
		t.Fatalf("stop capture: %d %.300s", stopResp.code, stopResp.body)
	}
	if active, _, _ := f.m.CaptureState(sess.ID); active {
		t.Fatal("capture still active after admin Stop")
	}
	afterStop := f.get("/profiles/google")
	if strings.Contains(afterStop.body, `>Capturing</span>`) || strings.Contains(afterStop.body, `>Capture paused</span>`) {
		t.Fatal("Capturing pill still shown after admin Stop")
	}
}

func TestAdminCaptureListDownloadDeleteAndAuth(t *testing.T) {
	f := newFixture(t)
	store, _, dialer := f.withCapture()
	f.profile("google")
	f.seedFinishedCapture(store, "google", capTestSession, capTestID, "transcriber")

	// Profile page lists the capture with token name, length, size, segments, and gaps.
	page := f.get("/profiles/google")
	seg1URL := "/profiles/google/captures/" + capTestSession + "/" + capTestID + "/0001.ogg"
	seg2URL := "/profiles/google/captures/" + capTestSession + "/" + capTestID + "/0002.ogg"
	delURL := "/profiles/google/captures/" + capTestSession + "/" + capTestID + "/delete"
	want(t, page, http.StatusOK,
		"Sound captures",
		"transcriber",
		"2 min 0 s",
		"2 segments",
		"1 gap",
		"A person had control",
		seg1URL,
		seg2URL,
		delURL,
	)

	// Download segment with required security headers.
	seg := f.get(seg1URL)
	want(t, seg, http.StatusOK, "OggS", "OpusHead", "opus-audio-segment-one")
	for k, v := range map[string]string{
		"Content-Type":            "application/octet-stream",
		"X-Content-Type-Options":  "nosniff",
		"Content-Security-Policy": "sandbox",
		"Cache-Control":           "no-store",
	} {
		if got := seg.header.Get(k); got != v {
			t.Errorf("segment header %s = %q, want %q", k, got, v)
		}
	}

	// Traversal and non-segment filenames return 404.
	for _, bad := range []string{"index.json", "..%2Findex.json", "0003.ogg", "0001.ogg.part"} {
		if r := f.get("/profiles/google/captures/" + capTestSession + "/" + capTestID + "/" + bad); r.code != http.StatusNotFound {
			t.Errorf("bad segment %s: %d, want 404", bad, r.code)
		}
	}

	// Agent token and signed-out requests cannot download, delete, or stop captures.
	_, token, err := f.tokens.Create(context.Background(), "other-agent", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range [][2]string{
		{http.MethodGet, seg1URL},
		{http.MethodPost, delURL},
		{http.MethodPost, "/profiles/google/capture/stop"},
	} {
		for who, hdr := range map[string][]string{"agent token": {"Authorization", "Bearer " + token}, "signed out": nil} {
			req, _ := http.NewRequest(r[0], f.srv.URL+r[1], nil)
			for i := 0; i+1 < len(hdr); i += 2 {
				req.Header.Set(hdr[i], hdr[i+1])
			}
			resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			signIn := who == "signed out" && resp.StatusCode == http.StatusSeeOther && strings.HasPrefix(resp.Header.Get("Location"), "/login")
			ok := resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusNotFound || signIn
			if !ok || strings.Contains(string(body), "OggS") || strings.Contains(string(body), "opus-audio") {
				t.Errorf("%s %s with %s: %d %.200s", r[0], r[1], who, resp.StatusCode, body)
			}
			if who == "agent token" && resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusNotFound {
				t.Errorf("%s %s with agent token: %d, want 401 or 404", r[0], r[1], resp.StatusCode)
			}
		}
	}
	if len(store.ListProfile("google")) != 1 {
		t.Fatal("unauthorized request deleted capture")
	}

	// Cross-site POSTs (CSRF) are refused with 403 even with an admin cookie.
	for _, path := range []string{"/profiles/google/capture/stop", delURL} {
		req, _ := http.NewRequest(http.MethodPost, f.srv.URL+path, nil)
		req.Header.Set("Origin", "https://evil.example")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		resp, err := f.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("cross-site POST %s: %d, want 403", path, resp.StatusCode)
		}
	}
	if len(store.ListProfile("google")) != 1 {
		t.Fatal("cross-site POST deleted capture")
	}

	// Deleting a running capture is refused cleanly and leaves it active.
	pr, _ := f.m.Profiles().Get(context.Background(), "google")
	pr.AllowSoundCapture = true
	if _, err := f.m.Profiles().Update(context.Background(), pr); err != nil {
		t.Fatal(err)
	}
	liveSess, _, err := f.m.Start(context.Background(), "google", "")
	if err != nil {
		t.Fatal(err)
	}
	liveCap, err := f.m.StartCapture(context.Background(), liveSess.ID, "tok1", "transcriber", 45, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	select {
	case pw := <-dialer.ch:
		_, _ = pw.Write(buildTestOpusStream(1, []byte("live-bytes")))
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for capture stream dial")
	}
	liveDelURL := "/profiles/google/captures/" + liveSess.ID + "/" + liveCap.ID + "/delete"
	if r := f.post(liveDelURL, url.Values{}); r.code != http.StatusSeeOther {
		t.Fatalf("delete running capture: %d", r.code)
	}
	if active, _, _ := f.m.CaptureState(liveSess.ID); !active {
		t.Fatal("delete running capture stopped or removed active capture")
	}
	if _, err := store.GetInSession("google", liveSess.ID, liveCap.ID); err != nil {
		t.Fatalf("running capture vanished after refused delete: %v", err)
	}
	// Stop the live capture cleanly.
	if _, err := f.m.StopCapture(liveSess.ID, "", "admin", true); err != nil {
		t.Fatalf("StopCapture: %v", err)
	}

	// Deleting the finished capture removes it from disk and returns 404 on segment download afterwards.
	if r := f.post(delURL, url.Values{}); r.code != http.StatusSeeOther {
		t.Fatalf("delete finished capture: %d %.300s", r.code, r.body)
	}
	if _, err := store.GetInSession("google", capTestSession, capTestID); err == nil {
		t.Fatal("finished capture still present after delete")
	}
	if r := f.get(seg1URL); r.code != http.StatusNotFound {
		t.Fatalf("segment after delete: %d, want 404", r.code)
	}
}

func (f *fixture) seedFinishedVideoCapture(store *capture.Store, profile, sessionID, captureID, tokenName string, region *capture.Region) capture.CaptureInfo {
	f.t.Helper()
	dir := filepath.Join(f.m.Layout().DataDir, "captures", profile, sessionID, captureID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		f.t.Fatal(err)
	}
	at := time.Now().Add(-15 * time.Minute).UTC().Truncate(time.Second)
	ended := at.Add(90 * time.Second)
	audioBytes := buildTestOpusStream(11, []byte("video-capture-audio-one"))
	videoBytes := []byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isomiso2fake-mp4-video-one")
	info := capture.CaptureInfo{
		ID:              captureID,
		SessionID:       sessionID,
		Profile:         profile,
		TokenID:         "tok_vid",
		TokenName:       tokenName,
		State:           capture.StateEnded,
		StartedAt:       at,
		EndedAt:         &ended,
		MaxMinutes:      45,
		Video:           true,
		Region:          region,
		StopReason:      "stopped",
		TotalBytes:      int64(len(audioBytes) + len(videoBytes)),
		DurationSeconds: 90,
		Segments: []capture.Segment{
			{
				File:       "0001.ogg",
				Start:      at,
				End:        ended,
				Bytes:      int64(len(audioBytes)),
				VideoFile:  "0001.mp4",
				VideoBytes: int64(len(videoBytes)),
			},
		},
	}
	b, err := json.Marshal(info)
	if err != nil {
		f.t.Fatal(err)
	}
	for name, body := range map[string][]byte{
		"index.json": b,
		"0001.ogg":   audioBytes,
		"0001.mp4":   videoBytes,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
	if err := store.Reconcile(map[string]bool{profile: true}); err != nil {
		f.t.Fatal(err)
	}
	got, err := store.GetInSession(profile, sessionID, captureID)
	if err != nil {
		f.t.Fatal(err)
	}
	return got
}

func TestAdminVideoCaptureRenderingAndMP4Downloads(t *testing.T) {
	f := newFixture(t)
	store, _, _ := f.withCapture()
	f.profile("google")

	const (
		vidRegionID = "cap_111111111111111111111111"
		vidFullID   = "cap_222222222222222222222222"
	)
	f.seedFinishedCapture(store, "google", capTestSession, capTestID, "audio-agent")
	f.seedFinishedVideoCapture(store, "google", capTestSession, vidRegionID, "region-agent", &capture.Region{X: 120, Y: 80, W: 320, H: 240})
	f.seedFinishedVideoCapture(store, "google", capTestSession, vidFullID, "full-agent", nil)

	page := f.get("/profiles/google")
	regionMP4URL := "/profiles/google/captures/" + capTestSession + "/" + vidRegionID + "/0001.mp4"
	regionOGGURL := "/profiles/google/captures/" + capTestSession + "/" + vidRegionID + "/0001.ogg"
	fullMP4URL := "/profiles/google/captures/" + capTestSession + "/" + vidFullID + "/0001.mp4"
	fullOGGURL := "/profiles/google/captures/" + capTestSession + "/" + vidFullID + "/0001.ogg"

	want(t, page, http.StatusOK,
		`<span class="cap-tag">Video + sound</span>`,
		"region-agent",
		"320×240",
		"Region 320×240 at (120, 80)",
		"full-agent",
		"Full screen",
		"audio-agent",
		regionMP4URL,
		regionOGGURL,
		fullMP4URL,
		fullOGGURL,
	)
	if strings.Contains(page.body, "pill help") {
		t.Fatal("video capture rendered an orange pill")
	}

	// Admin download of .mp4 serves exact bytes, security headers, and .mp4 Content-Disposition.
	mp4Resp := f.get(regionMP4URL)
	want(t, mp4Resp, http.StatusOK, "ftypisom", "fake-mp4-video-one")
	for k, v := range map[string]string{
		"Content-Type":            "application/octet-stream",
		"X-Content-Type-Options":  "nosniff",
		"Content-Security-Policy": "sandbox",
		"Cache-Control":           "no-store",
		"Content-Disposition":     `attachment; filename="0001.mp4"`,
	} {
		if got := mp4Resp.header.Get(k); got != v {
			t.Errorf("mp4 header %s = %q, want %q", k, got, v)
		}
	}

	// Companion .ogg download keeps .ogg Content-Disposition and security headers.
	oggResp := f.get(regionOGGURL)
	want(t, oggResp, http.StatusOK, "OggS", "video-capture-audio-one")
	if got := oggResp.header.Get("Content-Disposition"); got != `attachment; filename="0001.ogg"` {
		t.Errorf("ogg Content-Disposition = %q, want attachment filename 0001.ogg", got)
	}

	// Unlisted .mp4, .part, and traversal paths return 404.
	for _, bad := range []string{"0002.mp4", "0001.mp4.part", "index.json", "..%2Findex.json"} {
		if r := f.get("/profiles/google/captures/" + capTestSession + "/" + vidRegionID + "/" + bad); r.code != http.StatusNotFound {
			t.Errorf("bad video segment %s: %d, want 404", bad, r.code)
		}
	}

	// Agent token and signed-out requests cannot download .mp4 from the admin route.
	_, token, err := f.tokens.Create(context.Background(), "other-agent", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	for who, hdr := range map[string][]string{"agent token": {"Authorization", "Bearer " + token}, "signed out": nil} {
		req, _ := http.NewRequest(http.MethodGet, f.srv.URL+regionMP4URL, nil)
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		signIn := who == "signed out" && resp.StatusCode == http.StatusSeeOther && strings.HasPrefix(resp.Header.Get("Location"), "/login")
		if (resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusNotFound && !signIn) || strings.Contains(string(body), "ftypisom") {
			t.Errorf("GET %s with %s: %d %.200s", regionMP4URL, who, resp.StatusCode, body)
		}
	}
}

func TestActiveVideoCaptureLiveLineAndSideCard(t *testing.T) {
	f := newFixture(t)
	_, capr, audioDialer := f.withCapture()
	videoDialer := newFakeCapDialer()
	capr.SetVideoDialer(func(ctx context.Context, profile string, _ *capture.Region, handover bool) (io.ReadCloser, error) {
		return videoDialer.dial(ctx, profile, handover)
	})
	f.profile("google")
	p, _ := f.m.Profiles().Get(context.Background(), "google")
	p.AllowSoundCapture = true
	if _, err := f.m.Profiles().Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	sess, _, err := f.m.Start(context.Background(), "google", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.StartCaptureWithOptions(context.Background(), sess.ID, "tok1", "watcher", sessions.StartCaptureOptions{
		MaxMinutes: 45,
		Video:      true,
		Region:     &capture.Region{X: 100, Y: 60, W: 321, H: 241},
	}, func() bool { return true }); err != nil {
		t.Fatalf("StartCaptureWithOptions: %v", err)
	}
	select {
	case pw := <-audioDialer.ch:
		_, _ = pw.Write(buildTestOpusStream(1, []byte("hello")))
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for audio dial")
	}

	page := f.get("/profiles/google")
	want(t, page, http.StatusOK,
		`<span class="pill rec"`,
		`>Capturing</span>`,
		`<span class="cap-tag">Video + sound</span>`,
		"video and sound (320×240)",
		"Capturing video + sound (320×240) for watcher.",
	)
	if strings.Contains(page.body, "pill help") {
		t.Fatal("active video capture rendered an orange pill")
	}
	if r := f.post("/profiles/google/capture/stop", url.Values{}); r.code != http.StatusSeeOther {
		t.Fatalf("stop video capture: %d", r.code)
	}
}

func TestAdminCaptureListOverlaysLivePausedStatus(t *testing.T) {
	f := newFixture(t)
	_, _, dialer := f.withCapture()
	f.profile("google")
	p, _ := f.m.Profiles().Get(context.Background(), "google")
	p.AllowSoundCapture = true
	if _, err := f.m.Profiles().Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	sess, _, err := f.m.Start(context.Background(), "google", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.StartCapture(context.Background(), sess.ID, "tok1", "transcriber", 45, func() bool { return true }); err != nil {
		t.Fatalf("StartCapture: %v", err)
	}
	select {
	case pw := <-dialer.ch:
		_, _ = pw.Write(buildTestOpusStream(1, []byte("live-in-flight")))
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for capture stream dial")
	}

	extractCapsList := func(body string) string {
		start := strings.Index(body, `<ul class="caps">`)
		if start < 0 {
			t.Fatalf("missing <ul class=\"caps\"> in page")
		}
		rest := body[start:]
		end := strings.Index(rest, `</ul>`)
		if end < 0 {
			t.Fatalf("unterminated <ul class=\"caps\"> in page")
		}
		return rest[:end+len(`</ul>`)]
	}

	// Pause capture before any segment commits to index.json: both .cap-live and
	// the active row inside <ul class="caps"> must render "Capture paused".
	release, err := f.m.PauseRecording(sess.ID)
	if err != nil {
		t.Fatalf("PauseRecording: %v", err)
	}
	pausedPage := f.get("/profiles/google")
	if pausedPage.code != http.StatusOK {
		t.Fatalf("GET /profiles/google = %d", pausedPage.code)
	}
	capsList := extractCapsList(pausedPage.body)
	if !strings.Contains(capsList, `<span class="pill rec paused">Capture paused</span>`) {
		t.Fatalf("<ul class=\"caps\"> did not overlay live paused state:\n%s", capsList)
	}
	if strings.Contains(capsList, `>Capturing</span>`) {
		t.Fatalf("<ul class=\"caps\"> still rendered stale Capturing state while paused:\n%s", capsList)
	}
	release()

	// Resuming updates <ul class="caps"> back to Capturing.
	resumedPage := f.get("/profiles/google")
	if resumedPage.code != http.StatusOK {
		t.Fatalf("GET /profiles/google after resume = %d", resumedPage.code)
	}
	resumedList := extractCapsList(resumedPage.body)
	if !strings.Contains(resumedList, `<span class="pill rec">Capturing</span>`) {
		t.Fatalf("<ul class=\"caps\"> did not return to Capturing after resume:\n%s", resumedList)
	}

	if r := f.post("/profiles/google/capture/stop", url.Values{}); r.code != http.StatusSeeOther {
		t.Fatalf("stop capture: %d", r.code)
	}
}
