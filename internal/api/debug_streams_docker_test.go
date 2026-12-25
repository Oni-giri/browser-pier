//go:build docker

package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestDebugStreamsRealChromium(t *testing.T) {
	a := newRealAPI(t)
	mux := http.NewServeMux()
	trusted := startLocalFixtureServer(t, mux)
	other := http.NewServeMux()
	denied := startLocalFixtureServer(t, other)
	echo := func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{strings.TrimPrefix(trusted, "http://")}})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		for {
			kind, data, err := conn.Read(ctx)
			if err != nil || conn.Write(ctx, kind, data) != nil {
				return
			}
		}
	}
	mux.HandleFunc("GET /echo", echo)
	mux.HandleFunc("GET /flood", echo)
	other.HandleFunc("GET /other-echo", echo)
	events := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", trusted)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "id: app-id-private\nevent: update\ndata: first-value\n\nid: second-id-private\nevent: update\ndata: {\"order\":\"second-value\",\"password\":\"sse-private\"}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}
	mux.HandleFunc("GET /events", events)
	other.HandleFunc("GET /other-events", events)
	mux.HandleFunc("GET /app", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprintf(w, `<!doctype html><button>Connect</button><script>
document.querySelector("button").onclick = () => {
  function echo(url, items) {
    const ws = new WebSocket(url);
    ws.onopen = () => items.forEach(item => ws.send(item));
    let n=0;
    ws.onmessage = () => { if (++n===items.length) ws.close(); };
  }
  function listen(url) {
    const es = new EventSource(url);
    let n=0;
    es.addEventListener("update", () => { if (++n===2) es.close(); });
  }
  echo("/echo?hello=private-query", ['{"value":"echo-test","token":"ws-private"}',new TextEncoder().encode("private-binary"),'{"bad":"malformed-private"']);
  echo(%q, ["private-denied"]);
  echo("/flood", Array.from({length:64},(_,i)=>"flood-"+i));
  listen("/events");
  listen(%q);
};
</script>`, "ws"+strings.TrimPrefix(denied, "http")+"/other-echo", denied+"/other-events")
	})

	s := a.startAPIBrowser(t, "streams")
	p, err := a.m.Profiles().Get(t.Context(), s.Profile)
	if err != nil {
		t.Fatal(err)
	}
	p.DevTools, p.DevToolsOrigins = true, trusted
	if _, err := a.m.Profiles().Update(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	a.mustTool(s.ID, "navigate", map[string]string{"url": trusted + "/app"})
	a.mustTool(s.ID, "debug", map[string]string{"action": "start"})
	a.mustTool(s.ID, "act", steps(map[string]any{"action": "click", "target": `role=button[name="Connect"]`, "pace": "instant"}))
	idPattern := regexp.MustCompile(`[a-z][a-z0-9]{3}-g\d+-r\d+`)
	inspect := func(kind, path, counts string) (string, string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			list := a.mustTool(s.ID, "network", map[string]string{"resource_type": kind, "url": path})
			id := idPattern.FindString(list)
			if id != "" && strings.Contains(list, "stream=closed "+counts) {
				detail := a.mustTool(s.ID, "request", map[string]string{"request_id": id})
				if !strings.HasPrefix(list, "<untrusted-content-") || !strings.HasPrefix(detail, "<untrusted-content-") || !strings.Contains(detail, "ms close") {
					t.Fatalf("missing fence or disconnect for %s", path)
				}
				for _, leak := range []string{"private-query", "ws-private", "private-binary", "cHJpdmF0ZS1iaW5hcnk=", "malformed-private", "private-denied", "sse-private", "app-id-private", "second-id-private"} {
					if strings.Contains(list+detail, leak) {
						t.Fatalf("sensitive stream data included for %s", path)
					}
				}
				return id, detail
			}
			if time.Now().After(deadline) {
				t.Fatalf("missing closed %s %s: %s", kind, path, list)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	id, ws := inspect("websocket", "/echo", "sent=3 received=3")
	if strings.Count(ws, "echo-test") != 2 || !strings.Contains(ws, "ms sent ") || strings.Index(ws, "ms sent ") >= strings.Index(ws, "ms received ") || !strings.Contains(ws, "(binary)") || !strings.Contains(ws, "(failed)") || strings.Contains(ws, "first-value") {
		t.Fatalf("echo, ordering or omission: %s", ws)
	}
	_, sse := inspect("sse", "/events", "sent=0 received=2")
	if !strings.Contains(sse, "event=update") || !strings.Contains(sse, "first-value") || strings.Index(sse, "first-value") >= strings.Index(sse, "second-value") || strings.Contains(sse, "echo-test") {
		t.Fatalf("SSE event association: %s", sse)
	}
	_, wsDenied := inspect("websocket", "/other-echo", "sent=1 received=1")
	_, sseDenied := inspect("eventsource", "/other-events", "sent=0 received=2")
	if !strings.Contains(wsDenied, "(disallowed)") || !strings.Contains(sseDenied, "(disallowed)") || strings.Contains(sseDenied, "first-value") || strings.Contains(sseDenied, "event=update") {
		t.Fatal("denied origins exposed text or lost metadata")
	}
	_, flood := inspect("websocket", "/flood", "sent=64 received=64")
	if !regexp.MustCompile(`lost=[1-9]`).MatchString(flood) || strings.Contains(flood, "flood-0\n") || !strings.Contains(flood, "flood-63") {
		t.Fatalf("unbounded stream or missing losses: %s", flood)
	}
	a.mustTool(s.ID, "debug", map[string]string{"action": "stop"})
	a.mustTool(s.ID, "debug", map[string]string{"action": "start"})
	if code, _ := a.tool(s.ID, "request", map[string]string{"request_id": id}); code != http.StatusConflict {
		t.Fatalf("stale socket ID: %d", code)
	}
	a.mustTool(s.ID, "debug", map[string]string{"action": "stop"})
}
