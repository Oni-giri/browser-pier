package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// cdpConn connects to the session's browser over the CDP proxy.
func (f *fixture) cdpConn(ctx context.Context, sessionID string) *websocket.Conn {
	f.t.Helper()
	//nolint:bodyclose // after an upgrade the connection owns the body
	conn, _, err := websocket.Dial(ctx, f.ticket(f.all, sessionID), nil)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = conn.CloseNow() })
	conn.SetReadLimit(-1)
	return conn
}

// roundTrip sends msg and returns the browser's answer as the agent got it.
func roundTrip(ctx context.Context, t *testing.T, conn *websocket.Conn, typ websocket.MessageType, msg string) (websocket.MessageType, string) {
	t.Helper()
	if err := conn.Write(ctx, typ, []byte(msg)); err != nil {
		t.Fatal(err)
	}
	gotTyp, got, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return gotTyp, string(got)
}

func TestCDPRelayScrubsFilledSecrets(t *testing.T) {
	f := newFixture(t)
	s := f.start(f.all, "google", "api")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn := f.cdpConn(ctx, s.ID)

	// No secret yet: the browser's answers come byte for byte.
	// (The fake browser re-encodes its answer, so no "&" here.)
	plain := `{"id":1,"method":"Test.echo","params":{"value":"Vault Value+\"é🙂42","n":1.50}}`
	if _, got := roundTrip(ctx, t, conn, websocket.MessageText, plain); got != `{"id":1,"result":{"value":"Vault Value+\"é🙂42","n":1.50}}` {
		t.Fatalf("unscrubbed relay changed the answer: %s", got)
	}

	// A secret filled while the connection is open counts from the next
	// message, in every form the page may echo it.
	if err := f.m.RegisterSecret(s.ID, filledSecret); err != nil {
		t.Fatal(err)
	}
	escaped, _ := json.Marshal(filledSecret)
	forms := map[string]string{
		"plain":           `{"id":2,"method":"Test.echo","params":{"title":` + string(escaped) + `}}`,
		"JSON-escaped":    `{"id":3,"method":"Test.echo","params":{"value":"Vault Value+\"&é🙂42"}}`,
		"percent-encoded": `{"id":4,"method":"Test.echo","params":{"url":"https://x.example/?q=` + url.QueryEscape(filledSecret) + `"}}`,
		"not JSON":        `echo me ` + filledSecret,
	}
	for name, msg := range forms {
		typ, got := roundTrip(ctx, t, conn, websocket.MessageText, msg)
		if typ != websocket.MessageText || !strings.Contains(got, "hidden") {
			t.Errorf("%s: nothing hidden: %s", name, got)
		}
		for _, leak := range []string{filledSecret, url.QueryEscape(filledSecret), "Vault Value", `é\ud83d`} {
			if strings.Contains(got, leak) {
				t.Errorf("%s: %q leaked: %s", name, leak, got)
			}
		}
		if name != "not JSON" && !json.Valid([]byte(got)) {
			t.Errorf("%s: no longer JSON: %s", name, got)
		}
	}

	// What the agent sends goes to the browser as it is, and binary
	// messages come back as they are (CDP sends none).
	typ, got := roundTrip(ctx, t, conn, websocket.MessageBinary, "raw "+filledSecret)
	if typ != websocket.MessageBinary || got != "echo:raw "+filledSecret {
		t.Errorf("binary: %v %q", typ, got)
	}

	// Tab titles and URLs in /json/list too.
	f.b.mu.Lock()
	f.b.pageURL = "https://x.example/?q=" + url.QueryEscape(filledSecret)
	f.b.mu.Unlock()
	var targets []map[string]any
	f.call(f.all, "GET", "/cdp/google/json/list", "", &targets)
	if len(targets) != 1 || strings.Contains(targets[0]["url"].(string), "Vault") || !strings.Contains(targets[0]["url"].(string), "hidden") {
		t.Errorf("json/list: %v", targets)
	}
}

// relayLog is a fixture whose log the test reads.
func relayLog(t *testing.T) (*fixture, func() string) {
	var buf bytes.Buffer
	var mu sync.Mutex
	f := newFixtureLogging(t, slog.New(slog.NewTextHandler(&lockedWriter{w: &buf, mu: &mu}, nil)))
	return f, func() string {
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}
}

// relayLetGo fails unless the relay has let go of the session's browser
// at once: a fill hold, which waits for the agents' CDP connections to
// be gone, gets it without waiting.
func (f *fixture) relayLetGo(sessionID string) {
	f.t.Helper()
	deadline := time.Now().Add(time.Second)
	for len(f.m.ConnectedTokens()) > 0 {
		if time.Now().After(deadline) {
			f.t.Fatal("the relay still holds the browser")
		}
		time.Sleep(5 * time.Millisecond)
	}
	release, err := f.m.FillHold(sessionID)
	if err != nil {
		f.t.Fatal(err)
	}
	release()
}

func TestCDPRelayClosesOnAMessageTooBigToScrub(t *testing.T) {
	maxScrubbedMessage = 1 << 10
	t.Cleanup(func() { maxScrubbedMessage = 64 << 20 })
	f, logged := relayLog(t)
	s := f.start(f.all, "google", "api")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn := f.cdpConn(ctx, s.ID)

	// Without a secret, no cap.
	if _, got := roundTrip(ctx, t, conn, websocket.MessageText, `{"id":1,"method":"Test.big","params":4096}`); len(got) != 4098 {
		t.Fatalf("unscrubbed big message: %d bytes", len(got))
	}
	if err := f.m.RegisterSecret(s.ID, filledSecret); err != nil {
		t.Fatal(err)
	}
	if _, got := roundTrip(ctx, t, conn, websocket.MessageText, `{"id":2,"method":"Test.big","params":100}`); len(got) != 102 {
		t.Fatalf("small message: %d bytes", len(got))
	}
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"id":3,"method":"Test.big","params":4096}`)); err != nil {
		t.Fatal(err)
	}
	_, msg, err := conn.Read(ctx)
	if websocket.CloseStatus(err) != websocket.StatusMessageTooBig || len(msg) != 0 {
		t.Fatalf("read %d bytes, %v; want a 1009 close", len(msg), err)
	}
	var ce websocket.CloseError
	if !errors.As(err, &ce) || ce.Reason != tooBigReason {
		t.Errorf("close reason: %v", err)
	}
	// Both directions are over, the browser's connection closed too.
	f.relayLetGo(s.ID)
	if strings.Contains(logged(), "CDP relay ended") {
		t.Errorf("a too-big message logged as a failure: %s", logged())
	}
}

// The relay logs a connection that failed, never one it was told to end
// (Attach's context: the token revoked, a person took over).
func TestCDPRelayLogsOnlyItsFailures(t *testing.T) {
	f, logged := relayLog(t)
	s := f.start(f.all, "google", "api")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	conn := f.cdpConn(ctx, s.ID)
	if _, got := roundTrip(ctx, t, conn, websocket.MessageText, "hi"); got != "echo:hi" {
		t.Fatalf("relay: %q", got)
	}
	for _, id := range f.m.ConnectedTokens() {
		f.m.DisconnectToken(id)
	}
	if _, _, err := conn.Read(ctx); err == nil {
		t.Fatal("the connection outlived its token")
	}
	f.relayLetGo(s.ID)
	if strings.Contains(logged(), "CDP relay ended") {
		t.Fatalf("an ended connection logged as a failure: %s", logged())
	}

	// An agent that breaks the protocol (a frame a client must mask, not
	// masked) is a failure.
	u, err := url.Parse(f.ticket(f.all, s.ID))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	_, _ = raw.Write([]byte("GET " + u.RequestURI() + " HTTP/1.1\r\nHost: " + u.Host +
		"\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"))
	resp, err := http.ReadResponse(bufio.NewReader(raw), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close() // a 101's body is the connection, which raw holds
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %s", resp.Status)
	}
	_, _ = raw.Write([]byte{0x81, 0x01, 'x'})
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logged(), "CDP relay ended") {
		if time.Now().After(deadline) {
			t.Fatalf("a broken connection wasn't logged: %s", logged())
		}
		time.Sleep(10 * time.Millisecond)
	}
}
