package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/coder/websocket"
)

const (
	// maxRestoredTabs is how many open tabs survive a graceful stop into
	// the next start (#210). RestoreOnStartup: 1 reopens every tab left
	// open; closing the oldest excess ones before Browser.close lets
	// Chromium write a valid session with the 5 most recently active tabs
	// and keeps all cookies and logins intact.
	maxRestoredTabs = 5
	// trimTabsTimeout bounds closing excess tabs before Browser.close so a
	// slow page never eats into Browser.close's time.
	trimTabsTimeout = 3 * time.Second
)

// dialBrowserCDP opens a browser-level CDP WebSocket at cdp without
// attaching to any page target.
func dialBrowserCDP(ctx context.Context, cdp string) (*websocket.Conn, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+cdp+"/json/version", nil)
	if err != nil {
		return nil, err
	}
	resp, err := cdpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("CDP version: status %d", resp.StatusCode)
	}
	var version struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&version); err != nil {
		return nil, fmt.Errorf("CDP version: %w", err)
	}
	if version.WebSocketDebuggerURL == "" {
		return nil, errors.New("CDP version: missing webSocketDebuggerUrl")
	}
	conn, _, err := websocket.Dial(ctx, version.WebSocketDebuggerURL, &websocket.DialOptions{HTTPClient: cdpClient}) //nolint:bodyclose // the connection owns the body
	if err != nil {
		return nil, err
	}
	return conn, nil
}

// listPageTargets returns the open page target IDs from CDP's /json/list,
// which Chromium sorts by last activity time descending (most recently
// active first).
func listPageTargets(ctx context.Context, cdp string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+cdp+"/json/list", nil)
	if err != nil {
		return nil, err
	}
	resp, err := cdpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("CDP list: status %d", resp.StatusCode)
	}
	var targets []struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&targets); err != nil {
		return nil, fmt.Errorf("CDP list: %w", err)
	}
	pages := make([]string, 0, len(targets))
	for _, tg := range targets {
		if tg.Type == "page" && tg.ID != "" {
			pages = append(pages, tg.ID)
		}
	}
	return pages, nil
}

// trimTabs closes excess page targets beyond the keep most recently active
// ones over the browser-level CDP WebSocket and waits until /json/list
// reflects at most keep pages (or ctx ends), so Chromium records the
// closures before Browser.close saves the session.
func trimTabs(ctx context.Context, cdp string, keep int) error {
	if keep <= 0 {
		return nil
	}
	pages, err := listPageTargets(ctx, cdp)
	if err != nil || len(pages) <= keep {
		return err
	}
	conn, err := dialBrowserCDP(ctx, cdp)
	if err != nil {
		return err
	}
	defer func() { _ = conn.CloseNow() }()

	for i, targetID := range pages[keep:] {
		id := i + 1
		msg, err := json.Marshal(struct {
			ID     int            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}{
			ID:     id,
			Method: "Target.closeTarget",
			Params: map[string]any{"targetId": targetID},
		})
		if err != nil {
			return err
		}
		if err := conn.Write(ctx, websocket.MessageText, msg); err != nil {
			return err
		}
		if err := waitCDPReply(ctx, conn, id); err != nil {
			return err
		}
	}
	// Close the WebSocket immediately rather than running a close handshake
	// with coder/websocket's 5 s read timeout, so trimTabs stays within ctx.
	_ = conn.CloseNow()

	// Wait briefly for Chromium's tab strip to drop the closed pages before
	// Browser.close snapshots the session.
	for {
		remaining, err := listPageTargets(ctx, cdp)
		if err != nil || len(remaining) <= keep {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func waitCDPReply(ctx context.Context, conn *websocket.Conn, id int) error {
	for {
		_, b, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		var reply struct {
			ID int `json:"id"`
		}
		if json.Unmarshal(b, &reply) == nil && reply.ID == id {
			return nil
		}
	}
}

// closeBrowser asks Chromium to close through CDP's Browser.close, the same
// path as closing its last window. Unlike SIGTERM, which exits before the
// network service flushes the cookie store, this shuts the profile down
// properly, so a cookie set a moment ago reaches disk. It returns once
// Chromium has the request; the caller waits for the process to exit.
func closeBrowser(ctx context.Context, cdp string) error {
	conn, err := dialBrowserCDP(ctx, cdp)
	if err != nil {
		return err
	}
	defer func() { _ = conn.CloseNow() }()
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"id":1,"method":"Browser.close"}`)); err != nil {
		return err
	}
	// Chromium answers, or drops the connection as it closes; either means it has the request.
	_, _, _ = conn.Read(ctx)
	return nil
}
