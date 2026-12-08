package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestCloseBrowserSendsBrowserClose(t *testing.T) {
	got := make(chan string, 1)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_, _ = fmt.Fprintf(w, `{"webSocketDebuggerUrl":"ws://%s/devtools/browser/abc"}`, srv.Listener.Addr())
		case "/devtools/browser/abc":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			_, msg, err := conn.Read(r.Context())
			if err != nil {
				t.Error(err)
				return
			}
			got <- string(msg)
			// Chromium drops the connection as it closes rather than answering.
			_ = conn.CloseNow()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := closeBrowser(ctx, http.DefaultClient, srv.Listener.Addr().String()); err != nil {
		t.Fatal(err)
	}
	if msg := <-got; !strings.Contains(msg, `"method":"Browser.close"`) {
		t.Fatalf("sent %s", msg)
	}
}

func TestCloseBrowserFailsWithoutCDP(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := closeBrowser(ctx, http.DefaultClient, "127.0.0.1:1"); err == nil {
		t.Fatal("want an error when nothing listens")
	}
}

func TestCloseChromiumFallbackIsAnError(t *testing.T) {
	// With no CDP to answer, the SIGTERM fallback stops the process but may
	// have lost cookie writes, so it must not count as a clean close.
	p, err := spawn(exec.Command("sleep", "30"))
	if err != nil {
		t.Fatal(err)
	}
	err = closeChromium(p, http.DefaultClient, "127.0.0.1:1", 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "SIGTERM") {
		t.Fatalf("closeChromium = %v, want an error naming the SIGTERM fallback", err)
	}
	select {
	case <-p.done:
	default:
		t.Fatal("process still running after the fallback")
	}
}

func TestTrimTabsUnderCapDoesNothing(t *testing.T) {
	wsDialed := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/list":
			_ = json.NewEncoder(w).Encode([]map[string]string{
				{"id": "p1", "type": "page"},
				{"id": "sw1", "type": "service_worker"},
				{"id": "p2", "type": "page"},
				{"id": "p3", "type": "page"},
				{"id": "if1", "type": "iframe"},
				{"id": "p4", "type": "page"},
				{"id": "p5", "type": "page"},
			})
		default:
			wsDialed = true
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := trimTabs(ctx, http.DefaultClient, srv.Listener.Addr().String(), maxRestoredTabs); err != nil {
		t.Fatal(err)
	}
	if wsDialed {
		t.Fatal("opened CDP WebSocket when open pages were within the cap")
	}
}

func TestTrimTabsClosesOldestExcessPages(t *testing.T) {
	type target struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	var (
		mu       sync.Mutex
		targets  []target
		closed   []string
		listPoll int
	)
	for i := 1; i <= 12; i++ {
		targets = append(targets, target{ID: fmt.Sprintf("p%d", i), Type: "page"})
		if i == 3 {
			targets = append(targets, target{ID: "sw1", Type: "service_worker"})
		}
		if i == 7 {
			targets = append(targets, target{ID: "if1", Type: "iframe"})
		}
	}

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/list":
			mu.Lock()
			listPoll++
			// Simulate one async tick before the closed targets vanish from /json/list.
			if listPoll >= 3 {
				targets = slices.DeleteFunc(targets, func(tg target) bool {
					return slices.Contains(closed, tg.ID)
				})
			}
			snap := slices.Clone(targets)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(snap)
		case "/json/version":
			_, _ = fmt.Fprintf(w, `{"webSocketDebuggerUrl":"ws://%s/devtools/browser/abc"}`, srv.Listener.Addr())
		case "/devtools/browser/abc":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = conn.CloseNow() }()
			for {
				_, b, err := conn.Read(r.Context())
				if err != nil {
					return
				}
				var req struct {
					ID     int    `json:"id"`
					Method string `json:"method"`
					Params struct {
						TargetID string `json:"targetId"`
					} `json:"params"`
				}
				if err := json.Unmarshal(b, &req); err != nil {
					t.Error(err)
					return
				}
				if req.Method != "Target.closeTarget" {
					t.Errorf("unexpected method %q", req.Method)
					return
				}
				mu.Lock()
				closed = append(closed, req.Params.TargetID)
				mu.Unlock()
				// Interleave an unrelated event to make sure waitCDPReply skips it.
				_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"method":"Target.targetDestroyed","params":{"targetId":"`+req.Params.TargetID+`"}}`))
				_ = conn.Write(r.Context(), websocket.MessageText, fmt.Appendf(nil, `{"id":%d,"result":{"success":true}}`, req.ID))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := trimTabs(ctx, http.DefaultClient, srv.Listener.Addr().String(), maxRestoredTabs); err != nil {
		t.Fatal(err)
	}
	wantClosed := []string{"p6", "p7", "p8", "p9", "p10", "p11", "p12"}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(closed, wantClosed) {
		t.Fatalf("closed = %v, want %v", closed, wantClosed)
	}
	if listPoll < 3 {
		t.Fatalf("expected trimTabs to wait for /json/list to drop closed tabs (polls=%d)", listPoll)
	}
}

func TestCloseChromiumTrimsBeforeBrowserClose(t *testing.T) {
	p, err := spawn(exec.Command("sleep", "30"))
	if err != nil {
		t.Fatal(err)
	}
	defer p.stop(9, time.Second)

	var (
		mu     sync.Mutex
		events []string
		pages  = []string{"p1", "p2", "p3", "p4", "p5", "p6", "p7"}
	)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/list":
			mu.Lock()
			out := make([]map[string]string, len(pages))
			for i, id := range pages {
				out[i] = map[string]string{"id": id, "type": "page"}
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(out)
		case "/json/version":
			_, _ = fmt.Fprintf(w, `{"webSocketDebuggerUrl":"ws://%s/devtools/browser/abc"}`, srv.Listener.Addr())
		case "/devtools/browser/abc":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.CloseNow() }()
			for {
				_, b, err := conn.Read(r.Context())
				if err != nil {
					return
				}
				var req struct {
					ID     int    `json:"id"`
					Method string `json:"method"`
					Params struct {
						TargetID string `json:"targetId"`
					} `json:"params"`
				}
				_ = json.Unmarshal(b, &req)
				mu.Lock()
				switch req.Method {
				case "Target.closeTarget":
					events = append(events, "close:"+req.Params.TargetID)
					pages = slices.DeleteFunc(pages, func(id string) bool { return id == req.Params.TargetID })
					mu.Unlock()
					_ = conn.Write(r.Context(), websocket.MessageText, fmt.Appendf(nil, `{"id":%d,"result":{"success":true}}`, req.ID))
				case "Browser.close":
					events = append(events, "Browser.close")
					mu.Unlock()
					_ = p.cmd.Process.Kill()
					return
				default:
					mu.Unlock()
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	if err := closeChromium(p, http.DefaultClient, srv.Listener.Addr().String(), 5*time.Second); err != nil {
		t.Fatal(err)
	}
	want := []string{"close:p6", "close:p7", "Browser.close"}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(events, want) {
		t.Fatalf("events = %v, want %v", events, want)
	}
}

func TestCloseChromiumStillClosesWhenTrimFails(t *testing.T) {
	p, err := spawn(exec.Command("sleep", "30"))
	if err != nil {
		t.Fatal(err)
	}
	defer p.stop(9, time.Second)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/list":
			http.Error(w, "boom", http.StatusInternalServerError)
		case "/json/version":
			_, _ = fmt.Fprintf(w, `{"webSocketDebuggerUrl":"ws://%s/devtools/browser/abc"}`, srv.Listener.Addr())
		case "/devtools/browser/abc":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			_, _, _ = conn.Read(r.Context())
			_ = p.cmd.Process.Kill()
			_ = conn.CloseNow()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	if err := closeChromium(p, http.DefaultClient, srv.Listener.Addr().String(), 5*time.Second); err != nil {
		t.Fatalf("closeChromium failed when trim failed: %v", err)
	}
}

func TestTrimTabsDoesNotBlockOnWebSocketCloseHandshake(t *testing.T) {
	var (
		mu    sync.Mutex
		pages = []string{"p1", "p2", "p3", "p4", "p5", "p6"}
	)
	holdWS := make(chan struct{})
	defer close(holdWS)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/list":
			mu.Lock()
			out := make([]map[string]string, len(pages))
			for i, id := range pages {
				out[i] = map[string]string{"id": id, "type": "page"}
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(out)
		case "/json/version":
			_, _ = fmt.Fprintf(w, `{"webSocketDebuggerUrl":"ws://%s/devtools/browser/abc"}`, srv.Listener.Addr())
		case "/devtools/browser/abc":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.CloseNow() }()
			_, b, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var req struct {
				ID     int `json:"id"`
				Params struct {
					TargetID string `json:"targetId"`
				} `json:"params"`
			}
			_ = json.Unmarshal(b, &req)
			mu.Lock()
			pages = slices.DeleteFunc(pages, func(id string) bool { return id == req.Params.TargetID })
			mu.Unlock()
			_ = conn.Write(r.Context(), websocket.MessageText, fmt.Appendf(nil, `{"id":%d,"result":{"success":true}}`, req.ID))
			// Never read again, so a graceful Close handshake would stall for
			// coder/websocket's 5 s timeout instead of completing within ctx.
			<-holdWS
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if err := trimTabs(ctx, http.DefaultClient, srv.Listener.Addr().String(), maxRestoredTabs); err != nil {
		t.Fatalf("trimTabs: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("trimTabs took %v, expected immediate close without 5 s handshake", elapsed)
	}
}
