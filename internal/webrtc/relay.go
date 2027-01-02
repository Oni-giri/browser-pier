// Package webrtc relays each browser's H.264 stream to live viewers with
// pion, on one muxed UDP port (and the same port over TCP as a fallback),
// and carries their mouse and keyboard back over a data channel. No CDP is
// involved, so watching or helping doesn't change what a page can detect.
package webrtc

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"

	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// Options say how viewers reach the relay.
type Options struct {
	// Port is the one UDP port (and TCP port, for networks that block UDP)
	// all live views use.
	Port int
	// IPs, if set, are the addresses to advertise to viewers: a VPS's
	// public IP or the Tailscale IP. Otherwise every local address is.
	IPs []string
	// TURN is offered to viewers on networks that block UDP or direct
	// connections. Its PeerIPs are advertised as well.
	TURN TURN
}

// StreamOpener opens the H.264 stream for one session (sessions.Manager.LiveStream).
// Returning an error wrapping sessions.ErrNotRunning tells the relay
// the session has ended for good: it stops retrying and closes every
// viewer watching that session.
type StreamOpener func(ctx context.Context, session string) (io.ReadCloser, error)

// Relay serves live views.
type Relay struct {
	api     *webrtc.API
	open    StreamOpener
	turn    TURN
	log     *slog.Logger
	closers []io.Closer

	mu      sync.Mutex
	streams map[string]*stream // by session, while someone watches
}

// New starts listening on the live-view port.
func New(o Options, open StreamOpener, log *slog.Logger) (*Relay, error) {
	me := &webrtc.MediaEngine{}
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
			SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f"},
		PayloadType: 102,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, err
	}
	se := webrtc.SettingEngine{}
	// Link-local addresses are left out: no viewer can reach them, and
	// Docker's come and go with containers, failing the bind.
	udp, err := ice.NewMultiUDPMuxFromPort(o.Port, ice.UDPMuxFromPortWithIPFilter(func(ip net.IP) bool {
		return !ip.IsLinkLocalUnicast()
	}))
	if err != nil {
		return nil, fmt.Errorf("live view UDP port %d: %w", o.Port, err)
	}
	// #nosec G102 -- Remote viewers need the TCP fallback on every advertised interface.
	tcpLn, err := net.Listen("tcp", ":"+strconv.Itoa(o.Port))
	if err != nil {
		_ = udp.Close()
		return nil, fmt.Errorf("live view TCP port %d: %w", o.Port, err)
	}
	tcp := ice.NewTCPMuxDefault(ice.TCPMuxParams{Listener: tcpLn, ReadBufferSize: 8})
	se.SetICEUDPMux(udp)
	se.SetICETCPMux(tcp)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeUDP6, webrtc.NetworkTypeTCP4, webrtc.NetworkTypeTCP6})
	if rule, ok := rewriteRule(o); ok {
		if err := se.SetICEAddressRewriteRules(rule); err != nil {
			_ = udp.Close()
			_ = tcp.Close()
			return nil, err
		}
	}
	return &Relay{
		api:     webrtc.NewAPI(webrtc.WithMediaEngine(me), webrtc.WithSettingEngine(se)),
		open:    open,
		turn:    o.TURN,
		log:     log,
		closers: []io.Closer{udp, tcp},
		streams: map[string]*stream{},
	}, nil
}

// rewriteRule says which addresses to advertise, if not the host's own:
// o.IPs instead of them, and a TURN server's way in (o.TURN.PeerIPs) on
// top, so the server can relay to an address it reaches directly.
func rewriteRule(o Options) (webrtc.ICEAddressRewriteRule, bool) {
	var peers []string
	if o.TURN.Enabled() {
		for _, ip := range o.TURN.PeerIPs {
			if !slices.Contains(o.IPs, ip) && !slices.Contains(peers, ip) {
				peers = append(peers, ip)
			}
		}
	}
	switch {
	case len(o.IPs) > 0:
		return webrtc.ICEAddressRewriteRule{External: append(slices.Clone(o.IPs), peers...), AsCandidateType: webrtc.ICECandidateTypeHost, Mode: webrtc.ICEAddressRewriteReplace}, true
	case len(peers) > 0:
		return webrtc.ICEAddressRewriteRule{External: peers, AsCandidateType: webrtc.ICECandidateTypeHost, Mode: webrtc.ICEAddressRewriteAppend}, true
	}
	return webrtc.ICEAddressRewriteRule{}, false
}

// ICEServers returns the iceServers a viewer connects with: the TURN
// server, if there is one, with credentials for that viewer (see
// TURN.Servers). Give them only to someone already allowed to watch.
func (r *Relay) ICEServers(until time.Time, viewer string) []ICEServer {
	return r.turn.Servers(until, viewer)
}

// Close stops listening, cancels every active stream pump and closes
// active viewers.
func (r *Relay) Close() error {
	r.mu.Lock()
	streams := make([]*stream, 0, len(r.streams))
	var viewers []*Viewer
	for id, st := range r.streams {
		streams = append(streams, st)
		for v := range st.viewers {
			viewers = append(viewers, v)
		}
		delete(r.streams, id)
	}
	r.mu.Unlock()
	for _, st := range streams {
		st.cancel()
	}
	for _, v := range viewers {
		v.Close()
	}
	var errs []error
	for _, c := range r.closers {
		errs = append(errs, c.Close())
	}
	return errors.Join(errs...)
}

// stopFlush gives pion's SCTP/DTLS transport a brief moment to send the
// "stopped" message before tearing down the peer connection.
var stopFlush = 50 * time.Millisecond

// Viewer is one live view, connected or connecting.
type Viewer struct {
	pc     *webrtc.PeerConnection
	closed chan struct{}
	// gone is closed once the viewer has gone and whatever control it had
	// is handed back (Handler.Offer).
	gone     chan struct{}
	goneOnce sync.Once
	onGone   func()

	// session and stream are set under Relay.mu when the viewer acquires
	// its session's stream.
	session string
	stream  *stream

	dcMu     sync.Mutex
	dc       *webrtc.DataChannel
	stopOnce sync.Once
	stopped  atomic.Bool
}

// Done is closed when the viewer has gone.
func (v *Viewer) Done() <-chan struct{} { return v.closed }

// Gone is closed once the viewer has gone and its control, if it had
// any, has been handed back: someone opening the same link again then
// finds the browser free.
func (v *Viewer) Gone() <-chan struct{} { return v.gone }

func (v *Viewer) markGone() { v.goneOnce.Do(func() { close(v.gone) }) }

// Close hangs up.
func (v *Viewer) Close() {
	_ = v.pc.Close()
	if v.onGone != nil {
		v.onGone()
	}
}

// Stop tells the viewer the browser stopped (if its input channel is
// open) and hangs up. Safe to call more than once.
func (v *Viewer) Stop() {
	v.endWith(`{"type":"stopped"}`, true)
}

// Replace tells the viewer another tab took over its live view (if its
// input channel is open) and hangs up. Safe to call more than once.
func (v *Viewer) Replace() {
	v.endWith(`{"type":"replaced"}`, false)
}

func (v *Viewer) endWith(msg string, stopped bool) {
	if stopped {
		v.stopped.Store(true)
	}
	v.stopOnce.Do(func() {
		v.dcMu.Lock()
		dc := v.dc
		v.dcMu.Unlock()
		if dc != nil && dc.ReadyState() == webrtc.DataChannelStateOpen && dc.SendText(msg) == nil {
			time.Sleep(stopFlush)
		}
		v.Close()
	})
}

// InputLabel is the label of a viewer's input data channel (live.js).
const InputLabel = "input"

// Input is what a viewer's input channel, the first data channel it
// opens labelled InputLabel, does. Any other channel is closed unheard.
type Input struct {
	// Message gets each message on it, in order, with a function that
	// replies on it.
	Message func(msg []byte, reply func(string))
	// Opened, if set, is called once it is open.
	Opened func()
	// Closed, if set, is called when it closes, though the video may
	// stay connected.
	Closed func()
}

// Connect answers a viewer's SDP offer for session's browser, with in
// for its input channel.
func (r *Relay) Connect(ctx context.Context, session string, offer string, in Input) (*Viewer, string, error) {
	pc, err := r.api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return nil, "", err
	}
	v := &Viewer{pc: pc, closed: make(chan struct{}), gone: make(chan struct{})}
	var once sync.Once
	gone := func() {
		once.Do(func() {
			r.release(v)
			close(v.closed)
		})
	}
	v.onGone = gone
	fail := func(err error) (*Viewer, string, error) {
		_ = pc.Close()
		gone()
		if v.stopped.Load() {
			return nil, "", sessions.ErrNotRunning
		}
		return nil, "", err
	}
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		switch s {
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed, webrtc.PeerConnectionStateDisconnected:
			_ = pc.Close()
			gone()
		}
	})
	st := r.acquire(session, v)
	sender, err := pc.AddTrack(st.track)
	if err != nil {
		return fail(err)
	}
	go func() {
		// Read RTCP so the sender's interceptors run; it ends with the connection.
		buf := make([]byte, 1500)
		for {
			if _, _, err := sender.Read(buf); err != nil {
				return
			}
		}
	}()
	var claimed atomic.Bool
	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		if dc.Label() != InputLabel || !claimed.CompareAndSwap(false, true) {
			// Not the input channel: nothing it sends, nor its closing,
			// may drive or hand back the browser.
			go func() { _ = dc.Close() }()
			return
		}
		v.dcMu.Lock()
		v.dc = dc
		v.dcMu.Unlock()
		reply := func(s string) { _ = dc.SendText(s) }
		dc.OnMessage(func(msg webrtc.DataChannelMessage) {
			if in.Message != nil {
				in.Message(msg.Data, reply)
			}
		})
		var openOnce sync.Once
		opened := func() {
			if in.Opened != nil {
				openOnce.Do(func() { go in.Opened() })
			}
		}
		dc.OnOpen(opened)
		if dc.ReadyState() == webrtc.DataChannelStateOpen {
			opened()
		}
		dc.OnClose(func() {
			v.dcMu.Lock()
			if v.dc == dc {
				v.dc = nil
			}
			v.dcMu.Unlock()
			if in.Closed != nil {
				go in.Closed() // it may wait: not on pion's goroutine
			}
		})
	})
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		return fail(fmt.Errorf("bad offer: %w", err))
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		return fail(err)
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		return fail(err)
	}
	select {
	case <-gathered:
	case <-v.closed:
		return fail(sessions.ErrNotRunning)
	case <-ctx.Done():
		return fail(ctx.Err())
	}
	if v.stopped.Load() {
		return fail(sessions.ErrNotRunning)
	}
	return v, pc.LocalDescription().SDP, nil
}

// End stops session's stream for good and closes every viewer watching
// it, telling them the browser stopped.
func (r *Relay) End(session string) {
	r.mu.Lock()
	st := r.streams[session]
	r.mu.Unlock()
	if st != nil {
		r.endStream(session, st)
	}
}

func (r *Relay) endStream(session string, st *stream) {
	r.mu.Lock()
	if st.stopped {
		r.mu.Unlock()
		return
	}
	st.stopped = true
	if r.streams[session] == st {
		delete(r.streams, session)
	}
	st.cancel()
	viewers := make([]*Viewer, 0, len(st.viewers))
	for v := range st.viewers {
		v.stopped.Store(true)
		viewers = append(viewers, v)
	}
	r.mu.Unlock()
	for _, v := range viewers {
		go v.Stop()
	}
}

// stream is one session's video, read while anyone watches, until the
// session ends.
type stream struct {
	track   *webrtc.TrackLocalStaticSample
	viewers map[*Viewer]struct{}
	cancel  context.CancelFunc
	stopped bool
}

func (r *Relay) acquire(session string, v *Viewer) *stream {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.streams[session]
	if st == nil {
		track, _ := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264}, "video", "browserpier-"+session)
		ctx, cancel := context.WithCancel(context.Background())
		st = &stream{track: track, viewers: map[*Viewer]struct{}{}, cancel: cancel}
		r.streams[session] = st
		go r.pump(ctx, session, st)
	}
	v.session = session
	v.stream = st
	st.viewers[v] = struct{}{}
	return st
}

func (r *Relay) release(v *Viewer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := v.stream
	if st == nil {
		return
	}
	delete(st.viewers, v)
	if len(st.viewers) == 0 && r.streams[v.session] == st {
		st.cancel()
		delete(r.streams, v.session)
	}
}

// pump reads the session's H.264 stream and writes it to the track, one
// frame per sample, reconnecting if the stream drops while the same
// session is still live. Once the session ends (ErrNotRunning or ctx
// cancelled by End), the pump stops for good and closes its viewers.
func (r *Relay) pump(ctx context.Context, session string, st *stream) {
	for ctx.Err() == nil {
		err := r.pumpOnce(ctx, session, st.track)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, sessions.ErrNotRunning) {
			r.endStream(session, st)
			return
		}
		r.log.Debug("live view stream ended; retrying", "session", session, "err", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func (r *Relay) pumpOnce(ctx context.Context, session string, track *webrtc.TrackLocalStaticSample) error {
	body, err := r.open(ctx, session)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	return writeFrames(body, track.WriteSample)
}

// socketStream opens GET /stream on the Unix socket returned by socket;
// used by unit tests without a sessions.Manager.
func socketStream(socket func(string) string) StreamOpener {
	return func(ctx context.Context, id string) (io.ReadCloser, error) {
		sock := socket(id)
		c := &http.Client{Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sock)
			},
		}}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://control/stream", nil)
		if err != nil {
			return nil, err
		}
		resp, err := c.Do(req)
		if err != nil {
			c.CloseIdleConnections()
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			c.CloseIdleConnections()
			return nil, fmt.Errorf("stream: %d", resp.StatusCode)
		}
		return resp.Body, nil
	}
}

var startCode = []byte{0, 0, 0, 1}

// frameDuration is the encoder's frame interval (30 fps, see the image's
// stream pipeline); frames are timed by it, not by when they were read,
// since a burst of buffered frames would otherwise share a timestamp.
const frameDuration = time.Second / 30

// maxFrame caps one frame, so a misbehaving browser container can't make
// the orchestrator buffer without end.
const maxFrame = 8 << 20

// writeFrames splits an Annex-B stream into frames: each slice NAL, with
// the parameter sets and SEI before it, is one sample. A NAL or frame over maxFrame ends the stream with an error.
func writeFrames(in io.Reader, write func(media.Sample) error) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 256<<10), maxFrame)
	sc.Split(newNALSplitter())
	var pending []byte
	for sc.Scan() {
		nal := sc.Bytes()
		if len(nal) == 0 {
			continue
		}
		if len(pending)+len(startCode)+len(nal) > maxFrame {
			return errors.New("frame too large")
		}
		pending = append(append(pending, startCode...), nal...)
		if t := nal[0] & 0x1f; t != 1 && t != 5 { // not a slice: keep collecting
			continue
		}
		if err := write(media.Sample{Data: pending, Duration: frameDuration}); err != nil && !errors.Is(err, io.ErrClosedPipe) {
			return err
		}
		pending = nil
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return io.EOF
}

// newNALSplitter returns a bufio.SplitFunc for Annex-B: each token is one
// NAL unit, without its start code (00 00 01 or 00 00 00 01). It remembers
// how far it has searched, so a NAL that trickles in a byte at a time is
// still scanned once, not again on every read.
func newNALSplitter() bufio.SplitFunc {
	code := []byte{0, 0, 1}
	searched := 0 // bytes after the current NAL's start code already searched
	return func(data []byte, atEOF bool) (advance int, token []byte, err error) {
		start := bytes.Index(data, code)
		if start < 0 {
			if atEOF {
				return len(data), nil, nil
			}
			// Keep the last two bytes: they may begin a start code.
			return max(0, len(data)-2), nil, nil
		}
		body := start + 3
		from := body + max(0, searched-2) // a start code may straddle the old end
		if from > len(data) {
			from = len(data)
		}
		if next := bytes.Index(data[from:], code); next >= 0 {
			searched = 0
			end := from + next
			return end, trimZeros(data[body:end]), nil
		}
		if atEOF {
			searched = 0
			return len(data), trimZeros(data[body:]), nil
		}
		searched = len(data) - body
		// Drop anything before the start code; the NAL then begins at 0.
		return start, nil, nil
	}
}

// trimZeros drops the zero that starts a four-byte start code, which
// belongs to the next NAL, not this one.
func trimZeros(b []byte) []byte {
	for len(b) > 0 && b[len(b)-1] == 0 {
		b = b[:len(b)-1]
	}
	return b
}
