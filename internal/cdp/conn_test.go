package cdp_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"github.com/Oni-giri/browser-pier/internal/cdp"
	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
)

// rawCDPServer serves a fake control socket whose WebSocket calls reply
// to produce the exact wire bytes for each CDP request.
func rawCDPServer(t *testing.T, reply func(id int64, method string) []byte) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /cdp/json/version", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"Browser":"Chrome/156","webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/fake"}`)
	})
	mux.HandleFunc("GET /cdp/devtools/browser/fake", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		conn.SetReadLimit(1 << 20)
		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var req struct {
				ID     int64  `json:"id"`
				Method string `json:"method"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			if out := reply(req.ID, req.Method); out != nil {
				if err := conn.Write(r.Context(), websocket.MessageText, out); err != nil {
					return
				}
			}
		}
	})
	return cdptest.Serve(t, mux)
}

func TestLargeReplyErrorsAndValidation(t *testing.T) {
	pad := strings.Repeat("x", 70<<10) // > 64 KiB fast-path threshold

	t.Run("error_with_out_and_nil_out", func(t *testing.T) {
		sock := rawCDPServer(t, func(id int64, _ string) []byte {
			return fmt.Appendf(nil,
				`{"id":%d,"result":{"pad":%q},"error":{"code":-32000,"message":"large failure"}}`,
				id, pad)
		})
		c := dial(t, sock, cdp.Options{})
		ctx := context.Background()

		var out struct {
			Nodes []int `json:"nodes"`
		}
		err := c.Call(ctx, "", "Accessibility.getFullAXTree", nil, &out)
		var ce *cdp.Error
		if !errors.As(err, &ce) || ce.Method != "Accessibility.getFullAXTree" || ce.Code != -32000 || ce.Message != "large failure" {
			t.Fatalf("with out: got %v, want *cdp.Error{Method:Accessibility.getFullAXTree, Code:-32000, Message:large failure}", err)
		}

		err = c.Call(ctx, "", "Accessibility.getFullAXTree", nil, nil)
		ce = nil
		if !errors.As(err, &ce) || ce.Method != "Accessibility.getFullAXTree" || ce.Code != -32000 || ce.Message != "large failure" {
			t.Fatalf("with nil out: got %v, want *cdp.Error{Method:Accessibility.getFullAXTree, Code:-32000, Message:large failure}", err)
		}
	})

	t.Run("error_with_mismatched_result_shape", func(t *testing.T) {
		sock := rawCDPServer(t, func(id int64, _ string) []byte {
			return fmt.Appendf(nil,
				`{"id":%d,"result":%q,"error":{"code":-32001,"message":"result wrong type"}}`,
				id, pad)
		})
		c := dial(t, sock, cdp.Options{})
		var out struct {
			Nodes []int `json:"nodes"`
		}
		err := c.Call(context.Background(), "", "Accessibility.getFullAXTree", nil, &out)
		var ce *cdp.Error
		if !errors.As(err, &ce) || ce.Code != -32001 || ce.Message != "result wrong type" {
			t.Fatalf("got %v, want *cdp.Error{Code:-32001, Message:result wrong type}", err)
		}
	})

	t.Run("error_on_recorded_method_does_not_record", func(t *testing.T) {
		sock := rawCDPServer(t, func(id int64, _ string) []byte {
			return fmt.Appendf(nil,
				`{"id":%d,"result":{"executionContextId":42,"pad":%q},"error":{"code":-32002,"message":"world denied"}}`,
				id, pad)
		})
		c := dial(t, sock, cdp.Options{})
		ctx := context.Background()

		var out struct {
			ExecutionContextID int64 `json:"executionContextId"`
		}
		err := c.Call(ctx, "S1", "Page.createIsolatedWorld", map[string]any{"frameId": "F1"}, &out)
		var ce *cdp.Error
		if !errors.As(err, &ce) || ce.Method != "Page.createIsolatedWorld" || ce.Code != -32002 || ce.Message != "world denied" {
			t.Fatalf("got %v, want *cdp.Error{Method:Page.createIsolatedWorld, Code:-32002, Message:world denied}", err)
		}
		// World 42 must not have been recorded on error.
		err = c.Call(ctx, "S1", "Runtime.evaluate", map[string]any{"contextId": 42, "expression": "this"}, nil)
		if !errors.Is(err, cdp.ErrNotAllowed) {
			t.Fatalf("subsequent Runtime.evaluate on rejected world: got %v, want ErrNotAllowed", err)
		}
	})

	t.Run("malformed_json_rejected", func(t *testing.T) {
		sock := rawCDPServer(t, func(id int64, _ string) []byte {
			return fmt.Appendf(nil, `{"id":%d,"result":{"pad":%q} trailing`, id, pad)
		})
		c := dial(t, sock, cdp.Options{})
		ctx := context.Background()

		if err := c.Call(ctx, "", "Accessibility.getFullAXTree", nil, nil); err == nil {
			t.Fatal("malformed large reply with out=nil: expected error, got nil")
		}
		var out map[string]any
		if err := c.Call(ctx, "", "Accessibility.getFullAXTree", nil, &out); err == nil {
			t.Fatal("malformed large reply with out!=nil: expected error, got nil")
		}
		if err := c.Call(ctx, "S1", "Page.createIsolatedWorld", map[string]any{"frameId": "F1"}, nil); err == nil {
			t.Fatal("malformed large reply on recorded method: expected error, got nil")
		}
	})

	t.Run("valid_large_reply", func(t *testing.T) {
		sock := rawCDPServer(t, func(id int64, _ string) []byte {
			return fmt.Appendf(nil, `{"id":%d,"result":{"pad":%q}}`, id, pad)
		})
		c := dial(t, sock, cdp.Options{})
		ctx := context.Background()

		var out struct {
			Pad string `json:"pad"`
		}
		if err := c.Call(ctx, "", "Accessibility.getFullAXTree", nil, &out); err != nil {
			t.Fatalf("valid large reply with out!=nil: %v", err)
		}
		if out.Pad != pad {
			t.Fatalf("decoded pad length %d, want %d", len(out.Pad), len(pad))
		}
		if err := c.Call(ctx, "", "Accessibility.getFullAXTree", nil, nil); err != nil {
			t.Fatalf("valid large reply with out=nil: %v", err)
		}
	})
}
