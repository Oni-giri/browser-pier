package webrtc

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pion "github.com/pion/webrtc/v4"

	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// taggedStream serves Annex-B H.264 frames whose slice payloads are filled
// with byte(tag.Load()), so a test can tell which session's frames reached
// a viewer (#269).
func taggedStream(tag *atomic.Uint32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mkNAL := func(typ, fill byte) []byte {
			return append([]byte{0, 0, 0, 1, typ}, bytes.Repeat([]byte{fill}, 96)...)
		}
		for i := 0; r.Context().Err() == nil; i++ {
			fill := byte(tag.Load())
			var b []byte
			if i%10 == 0 {
				b = append(append(append(b, mkNAL(0x67, fill)...), mkNAL(0x68, fill)...), mkNAL(0x65, fill)...)
			} else {
				b = mkNAL(0x41, fill)
			}
			if _, err := w.Write(b); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
}

type testPeer struct {
	pc       *pion.PeerConnection
	dc       *pion.DataChannel
	opened   chan struct{}
	closed   chan struct{}
	stopped  chan struct{}
	replaced chan struct{}
	gotTag   func(byte) bool
	sawMu    sync.Mutex
	sawBytes map[byte]int
}

func connectTestPeer(t *testing.T, answer func(sdp string) (string, error)) *testPeer {
	t.Helper()
	pc, err := pion.NewPeerConnection(pion.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	if _, err := pc.AddTransceiverFromKind(pion.RTPCodecTypeVideo, pion.RTPTransceiverInit{Direction: pion.RTPTransceiverDirectionRecvonly}); err != nil {
		t.Fatal(err)
	}
	dc, err := pc.CreateDataChannel(InputLabel, nil)
	if err != nil {
		t.Fatal(err)
	}
	tp := &testPeer{
		pc:       pc,
		dc:       dc,
		opened:   make(chan struct{}),
		closed:   make(chan struct{}),
		stopped:  make(chan struct{}),
		replaced: make(chan struct{}),
		sawBytes: map[byte]int{},
	}
	var openOnce, closeOnce, stopOnce, replaceOnce sync.Once
	dc.OnOpen(func() { openOnce.Do(func() { close(tp.opened) }) })
	dc.OnMessage(func(msg pion.DataChannelMessage) {
		var m struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(msg.Data, &m) == nil {
			switch m.Type {
			case "stopped":
				stopOnce.Do(func() { close(tp.stopped) })
			case "replaced":
				replaceOnce.Do(func() { close(tp.replaced) })
			}
		}
	})
	pc.OnConnectionStateChange(func(s pion.PeerConnectionState) {
		if s == pion.PeerConnectionStateClosed || s == pion.PeerConnectionStateFailed || s == pion.PeerConnectionStateDisconnected {
			closeOnce.Do(func() { close(tp.closed) })
		}
	})
	pc.OnTrack(func(tr *pion.TrackRemote, _ *pion.RTPReceiver) {
		for {
			pkt, _, err := tr.ReadRTP()
			if err != nil {
				return
			}
			for _, tag := range []byte{0xAA, 0xBB} {
				if bytes.Contains(pkt.Payload, bytes.Repeat([]byte{tag}, 32)) {
					tp.sawMu.Lock()
					tp.sawBytes[tag]++
					tp.sawMu.Unlock()
				}
			}
		}
	})
	tp.gotTag = func(tag byte) bool {
		tp.sawMu.Lock()
		defer tp.sawMu.Unlock()
		return tp.sawBytes[tag] > 0
	}

	off, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered := pion.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(off); err != nil {
		t.Fatal(err)
	}
	<-gathered
	ans, err := answer(pc.LocalDescription().SDP)
	if err != nil {
		t.Fatal(err)
	}
	if err := pc.SetRemoteDescription(pion.SessionDescription{Type: pion.SDPTypeAnswer, SDP: ans}); err != nil {
		t.Fatal(err)
	}
	return tp
}

// TestLiveViewDoesNotReceiveNextSessionsVideo (#269): a live viewer that
// stays connected while its profile stops and starts again receives no
// frame from the new session, is told the browser stopped, and is
// disconnected; a new offer after the restart gets the new session's video.
func TestLiveViewDoesNotReceiveNextSessionsVideo(t *testing.T) {
	var tag atomic.Uint32
	tag.Store(0xAA)
	r := newOfferRig(t, func(mux *http.ServeMux) {
		mux.HandleFunc("GET /stream", taggedStream(&tag))
	}, slog.New(slog.DiscardHandler))

	offerSDP := func(sdp string) (string, error) {
		body, _ := json.Marshal(map[string]string{"sdp": sdp})
		rec := offer(r.h, OfferOptions{Holder: sessions.AdminHolder}, string(body))
		if rec.Code != http.StatusOK {
			t.Fatalf("offer: %d %s", rec.Code, rec.Body)
		}
		var out struct {
			SDP string `json:"sdp"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			return "", err
		}
		return out.SDP, nil
	}

	v1 := connectTestPeer(t, offerSDP)
	select {
	case <-v1.opened:
	case <-time.After(10 * time.Second):
		t.Fatal("viewer 1 data channel never opened")
	}
	for deadline := time.Now().Add(10 * time.Second); !v1.gotTag(0xAA); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("viewer 1 never received session 1's video")
		}
	}

	// Stop session 1 and start session 2 on the same profile (same socket),
	// streaming frames tagged 0xBB.
	ctx := context.Background()
	if _, err := r.m.Stop(ctx, r.s.ID); err != nil {
		t.Fatal(err)
	}
	tag.Store(0xBB)
	s2, _, err := r.m.Start(ctx, "google", "")
	if err != nil {
		t.Fatal(err)
	}
	if s2.ID == r.s.ID {
		t.Fatal("restarted session reused ID")
	}

	select {
	case <-v1.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("viewer 1 was not told the browser stopped")
	}
	select {
	case <-v1.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("viewer 1 connection did not close after session 1 ended")
	}

	// Wait past the old 1 s pump retry interval to be sure nothing reconnects
	// viewer 1's track to session 2's socket.
	time.Sleep(1200 * time.Millisecond)
	if v1.gotTag(0xBB) {
		t.Fatal("viewer 1 received frames from session 2")
	}

	// A new offer after the restart gets session 2's video.
	v2 := connectTestPeer(t, offerSDP)
	for deadline := time.Now().Add(10 * time.Second); !v2.gotTag(0xBB); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("viewer 2 never received session 2's video")
		}
	}
}

// TestRelayStopsOnSessionEndWithoutHandler (#269): even when Relay is used
// directly with Manager.LiveStream (without Handler's OnEnd hook), stopping
// the session ends the pump for good so no frame from a restarted session
// reaches the old viewer.
func TestRelayStopsOnSessionEndWithoutHandler(t *testing.T) {
	var tag atomic.Uint32
	tag.Store(0xAA)
	r := newOfferRig(t, func(mux *http.ServeMux) {
		mux.HandleFunc("GET /stream", taggedStream(&tag))
	}, slog.New(slog.DiscardHandler))

	// A separate Relay not hooked to Manager.OnEnd.
	relay, err := New(Options{Port: 0, IPs: []string{"127.0.0.1"}}, r.m.LiveStream, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = relay.Close() }()

	var v1Srv *Viewer
	v1 := connectTestPeer(t, func(sdp string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		v, ans, err := relay.Connect(ctx, r.s.ID, sdp, Input{})
		v1Srv = v
		return ans, err
	})
	select {
	case <-v1.opened:
	case <-time.After(10 * time.Second):
		t.Fatal("viewer 1 data channel never opened")
	}
	for deadline := time.Now().Add(10 * time.Second); !v1.gotTag(0xAA); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("viewer 1 never received session 1's video")
		}
	}

	ctx := context.Background()
	if _, err := r.m.Stop(ctx, r.s.ID); err != nil {
		t.Fatal(err)
	}
	tag.Store(0xBB)
	if _, _, err := r.m.Start(ctx, "google", ""); err != nil {
		t.Fatal(err)
	}

	select {
	case <-v1.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("viewer 1 was not told the browser stopped")
	}
	select {
	case <-v1Srv.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("server viewer did not close")
	}
	time.Sleep(1200 * time.Millisecond)
	if v1.gotTag(0xBB) {
		t.Fatal("viewer 1 received frames from session 2")
	}
}

// TestRelayCloseClosesActiveViewers (#269): closing the relay disconnects
// active viewers so their PeerConnections and cleanup goroutines end.
func TestRelayCloseClosesActiveViewers(t *testing.T) {
	var tag atomic.Uint32
	tag.Store(0xAA)
	r := newOfferRig(t, func(mux *http.ServeMux) {
		mux.HandleFunc("GET /stream", taggedStream(&tag))
	}, slog.New(slog.DiscardHandler))

	relay, err := New(Options{Port: 0, IPs: []string{"127.0.0.1"}}, r.m.LiveStream, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	var srvViewer *Viewer
	tp := connectTestPeer(t, func(sdp string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		v, ans, err := relay.Connect(ctx, r.s.ID, sdp, Input{})
		srvViewer = v
		return ans, err
	})
	select {
	case <-tp.opened:
	case <-time.After(10 * time.Second):
		t.Fatal("data channel never opened")
	}
	if err := relay.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-srvViewer.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Relay.Close did not close active viewer")
	}
}

// TestOfferReturnsConflictWhenSessionEndsDuringConnect (#269): if a
// session ends while Handler.Offer is connecting the viewer, Offer
// refuses with 409 Conflict instead of answering 200 for a dead session.
func TestOfferReturnsConflictWhenSessionEndsDuringConnect(t *testing.T) {
	r := newOfferRig(t, nil, slog.New(slog.DiscardHandler))
	deadRelay, err := New(Options{Port: 0, IPs: []string{"127.0.0.1"}}, func(context.Context, string) (io.ReadCloser, error) {
		return nil, sessions.ErrNotRunning
	}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = deadRelay.Close() }()
	h := NewHandler(deadRelay, r.m, nil, slog.New(slog.DiscardHandler))

	pc, err := pion.NewPeerConnection(pion.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pc.Close() }()
	if _, err := pc.AddTransceiverFromKind(pion.RTPCodecTypeVideo, pion.RTPTransceiverInit{Direction: pion.RTPTransceiverDirectionRecvonly}); err != nil {
		t.Fatal(err)
	}
	if _, err := pc.CreateDataChannel(InputLabel, nil); err != nil {
		t.Fatal(err)
	}
	off, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered := pion.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(off); err != nil {
		t.Fatal(err)
	}
	<-gathered
	body, _ := json.Marshal(map[string]string{"sdp": pc.LocalDescription().SDP})
	rec := offer(h, OfferOptions{Holder: sessions.AdminHolder}, string(body))
	if rec.Code != http.StatusConflict {
		t.Fatalf("offer for ending session: %d %s, want 409", rec.Code, rec.Body)
	}
	if s, _ := r.m.Live("google"); s.Viewers != 0 {
		t.Fatalf("failed offer leaked watcher: %+v", s)
	}
}

func TestViewerReplaceSendsReplacedAndCloses(t *testing.T) {
	fb := newFakeBrowser(t)
	relay, err := New(Options{Port: 0, IPs: []string{"127.0.0.1"}}, socketStream(func(string) string { return fb.sock }), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = relay.Close() }()

	var srvViewer *Viewer
	tp := connectTestPeer(t, func(sdp string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		v, ans, err := relay.Connect(ctx, "s1", sdp, Input{})
		srvViewer = v
		return ans, err
	})
	select {
	case <-tp.opened:
	case <-time.After(10 * time.Second):
		t.Fatal("data channel never opened")
	}

	srvViewer.Replace()
	srvViewer.Replace() // idempotent

	select {
	case <-tp.replaced:
	case <-time.After(5 * time.Second):
		t.Fatal("viewer never received replaced message")
	}
	select {
	case <-tp.stopped:
		t.Fatal("Replace unexpectedly sent stopped message")
	default:
	}
	select {
	case <-srvViewer.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Replace did not close viewer")
	}
}
