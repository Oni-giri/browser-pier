package api

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/coder/websocket"

	"github.com/Oni-giri/browser-pier/internal/scrub"
)

// maxScrubbedMessage caps a text message from the browser that is read
// whole to be scrubbed: 64 MiB. A bigger one closes the agent's
// connection: it is never passed on unscrubbed. A variable for tests.
var maxScrubbedMessage int64 = 64 << 20

// tooBigReason is the close reason for a message over maxScrubbedMessage.
const tooBigReason = "a message from the browser was too large to check for filled secrets"

// relayCDP relays one agent's CDP WebSocket to the browser's, message by
// message, until either side closes or ctx ends (Attach's: a person took
// over, the session ended or the token was revoked). The agent's messages
// go to the browser as they are. The browser's go to the agent as they
// are while scrubber says the token's browsers hold no filled secret;
// once one does, each text message is read whole (at most 64 MiB) and its
// JSON strings scrubbed before it goes on (scrub.Scrubber.JSON), so a
// field's value, a title or a URL that echoes a secret reads <hidden>.
// scrubber is asked again for every message, so a secret filled while the
// connection is open counts from the next message. A binary message goes
// through as it is (CDP sends none).
//
// Nothing of the messages is ever logged.
func (a *API) relayCDP(ctx context.Context, w http.ResponseWriter, r *http.Request, sock, target string, scrubber func() *scrub.Scrubber) {
	// The token or the ticket is what lets the agent in, already checked;
	// its Origin, if any, says nothing more (the proxy never checked it).
	agent, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return // Accept answered the client
	}
	defer func() { _ = agent.CloseNow() }()
	agent.SetReadLimit(-1)
	// The agent's headers (its token, its cookies) never reach the browser.
	//nolint:bodyclose // after an upgrade the connection owns the body
	browser, _, err := websocket.Dial(ctx, "ws://control/cdp"+target, &websocket.DialOptions{HTTPClient: controlClient(sock)})
	if err != nil {
		a.log.Warn("connecting the CDP relay to the browser", "err", err)
		_ = agent.Close(websocket.StatusInternalError, "the browser can't be reached")
		return
	}
	defer func() { _ = browser.CloseNow() }()
	browser.SetReadLimit(-1)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ended := make(chan error, 2)
	go func() { ended <- relayMessages(ctx, browser, agent, nil) }()
	go func() { ended <- relayMessages(ctx, agent, browser, scrubber) }()
	err = <-ended
	// Before cancel, ctx ending is Attach's: the relay was told to stop.
	stopped := ctx.Err() != nil
	var tooBig *tooBigError
	switch {
	case errors.As(err, &tooBig):
		// The browser first, so nothing more the agent sends reaches it;
		// then, before cancel (a read whose context ends closes the
		// connection at once), the agent hears why.
		_ = browser.CloseNow()
		_ = agent.Close(websocket.StatusMessageTooBig, tooBigReason)
	case websocket.CloseStatus(err) == -1 && !stopped && !errors.Is(err, io.EOF):
		// The close's reason is the peer's to word: only its code, if any.
		a.log.Info("CDP relay ended", "err", err)
	}
	// Both directions are over before the relay returns, and with it the
	// caller's Attach (which a fill hold waits for).
	cancel()
	_ = browser.CloseNow()
	_ = agent.CloseNow()
	<-ended //nolint:errcheck // the other direction ending: the first one said why
}

// tooBigError is a browser message over maxScrubbedMessage.
type tooBigError struct{}

func (*tooBigError) Error() string { return tooBigReason }

// relayMessages copies messages from src to dst until one side fails or
// ctx ends. With scrubber nil, or answering nil, a message is streamed as
// it comes; otherwise a text message is read whole and scrubbed first.
func relayMessages(ctx context.Context, dst, src *websocket.Conn, scrubber func() *scrub.Scrubber) error {
	for {
		typ, rd, err := src.Reader(ctx)
		if err != nil {
			return err
		}
		var sc *scrub.Scrubber
		if scrubber != nil && typ == websocket.MessageText {
			sc = scrubber()
		}
		if sc == nil {
			wr, err := dst.Writer(ctx, typ)
			if err != nil {
				return err
			}
			if _, err := io.Copy(wr, rd); err != nil {
				_ = wr.Close()
				return err
			}
			if err := wr.Close(); err != nil {
				return err
			}
			continue
		}
		msg, err := io.ReadAll(io.LimitReader(rd, maxScrubbedMessage+1))
		if err != nil {
			return err
		}
		if int64(len(msg)) > maxScrubbedMessage {
			return &tooBigError{}
		}
		if err := dst.Write(ctx, typ, sc.JSON(msg)); err != nil {
			return err
		}
	}
}
