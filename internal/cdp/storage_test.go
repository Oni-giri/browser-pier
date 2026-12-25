package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
)

func TestStorageCapabilityAndAllowList(t *testing.T) {
	base := NewAllowList("normal", "Target.attachToTarget", "Target.detachFromTarget")
	c := &Conn{allow: base}
	tgt := &Target{c: c, SessionID: "S1"}

	// Without WithStorage, CookieMetadata and ServiceWorkers are refused.
	if _, err := tgt.CookieMetadata(context.Background(), []string{"https://alpha.test/"}); !errors.Is(err, ErrNotAllowed) || !errors.Is(err, ErrNotSent) {
		t.Fatalf("CookieMetadata on base allow-list = %v, want ErrNotAllowed/ErrNotSent", err)
	}
	if _, err := tgt.ServiceWorkers(context.Background(), "https://alpha.test"); !errors.Is(err, ErrNotAllowed) || !errors.Is(err, ErrNotSent) {
		t.Fatalf("ServiceWorkers on base allow-list = %v, want ErrNotAllowed/ErrNotSent", err)
	}

	stAllow := WithStorage(base)
	if base.storage || !stAllow.storage {
		t.Fatal("WithStorage mutated base or failed to set storage capability")
	}
	c.allow = stAllow

	// Generic Call must still reject every storage/cookie/SW/bypass method.
	for _, method := range []string{
		"Network.getCookies",
		"Network.getAllCookies",
		"Network.setCookie",
		"Network.setBypassServiceWorker",
		"ServiceWorker.enable",
		"ServiceWorker.disable",
		"ServiceWorker.unregister",
		"Storage.getCookies",
		"Storage.clearDataForOrigin",
	} {
		err := tgt.Call(context.Background(), method, nil, nil)
		if !errors.Is(err, ErrNotAllowed) || !errors.Is(err, ErrNotSent) {
			t.Errorf("generic Call(%q) = %v, want ErrNotAllowed/ErrNotSent", method, err)
		}
	}
}

func TestCookieMetadataNeverDecodesValues(t *testing.T) {
	const rawSecret = "SUPER-SECRET-COOKIE-VALUE-999"

	var gotURLs []string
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
		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var req struct {
				ID        int64           `json:"id"`
				SessionID string          `json:"sessionId"`
				Method    string          `json:"method"`
				Params    json.RawMessage `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			var res any = map[string]any{}
			switch req.Method {
			case "Target.attachToTarget":
				res = map[string]any{"sessionId": "S1"}
			case "Network.getCookies":
				var p struct {
					URLs []string `json:"urls"`
				}
				_ = json.Unmarshal(req.Params, &p)
				gotURLs = p.URLs
				res = map[string]any{
					"cookies": []map[string]any{
						{
							"name":         "sid",
							"value":        rawSecret,
							"domain":       "alpha.test",
							"path":         "/",
							"expires":      1800000000,
							"size":         len(rawSecret) + 3,
							"httpOnly":     true,
							"secure":       true,
							"session":      false,
							"sameSite":     "Strict",
							"priority":     "High",
							"sourceScheme": "Secure",
							"partitionKey": map[string]any{
								"topLevelSite":         "https://alpha.test",
								"hasCrossSiteAncestor": false,
							},
						},
						{
							"name":         "legacy_part",
							"value":        rawSecret,
							"domain":       "alpha.test",
							"path":         "/app",
							"expires":      -1,
							"httpOnly":     false,
							"secure":       true,
							"session":      true,
							"sameSite":     "Lax",
							"partitionKey": "https://alpha.test",
						},
					},
				}
			}
			out := map[string]any{"id": req.ID, "result": res}
			if req.SessionID != "" {
				out["sessionId"] = req.SessionID
			}
			raw, _ := json.Marshal(out)
			_ = conn.Write(r.Context(), websocket.MessageText, raw)
		}
	})

	sock := cdptest.Serve(t, mux)
	allow := WithStorage(NewAllowList("storage", "Target.attachToTarget", "Target.detachFromTarget"))
	c, err := Dial(context.Background(), sock, allow, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()

	tgt, err := c.Attach(context.Background(), "T1")
	if err != nil {
		t.Fatal(err)
	}

	// Empty or non-HTTP URLs must be rejected before sending.
	if _, err := tgt.CookieMetadata(context.Background(), nil); !errors.Is(err, ErrNotSent) {
		t.Fatalf("empty urls = %v, want ErrNotSent", err)
	}
	if _, err := tgt.CookieMetadata(context.Background(), []string{"about:blank"}); !errors.Is(err, ErrNotSent) {
		t.Fatalf("opaque url = %v, want ErrNotSent", err)
	}

	got, err := tgt.CookieMetadata(context.Background(), []string{"https://alpha.test/app"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(gotURLs, []string{"https://alpha.test/app"}) {
		t.Fatalf("Network.getCookies urls = %v", gotURLs)
	}
	if got.Total != 2 || got.Truncated || len(got.Cookies) != 2 {
		t.Fatalf("unexpected CookieMetadataResult: %+v", got)
	}
	if got.Cookies[0].Name != "sid" || !got.Cookies[0].HTTPOnly || !got.Cookies[0].Secure || got.Cookies[0].SameSite != "Strict" {
		t.Errorf("unexpected first cookie metadata: %+v", got.Cookies[0])
	}
	if got.Cookies[0].PartitionKey == nil || got.Cookies[0].PartitionKey.TopLevelSite != "https://alpha.test" || got.Cookies[0].PartitionKey.HasCrossSiteAncestor {
		t.Errorf("unexpected object partitionKey: %+v", got.Cookies[0].PartitionKey)
	}
	if got.Cookies[1].PartitionKey == nil || got.Cookies[1].PartitionKey.TopLevelSite != "https://alpha.test" {
		t.Errorf("unexpected string partitionKey: %+v", got.Cookies[1].PartitionKey)
	}
	if serialized := fmt.Sprintf("%+v", got); strings.Contains(serialized, rawSecret) {
		t.Fatalf("cookie value leaked into CookieMetadataResult: %s", serialized)
	}
}

func TestServiceWorkersOriginFilteringAndDisableCleanup(t *testing.T) {
	prev := swSettleDelay
	swSettleDelay = 10 * time.Millisecond
	t.Cleanup(func() { swSettleDelay = prev })

	var mu sync.Mutex
	var calls []string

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
		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var req struct {
				ID        int64  `json:"id"`
				SessionID string `json:"sessionId"`
				Method    string `json:"method"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			mu.Lock()
			calls = append(calls, req.Method)
			mu.Unlock()

			var res any = map[string]any{}
			if req.Method == "Target.attachToTarget" {
				res = map[string]any{"sessionId": "S1"}
			}
			out := map[string]any{"id": req.ID, "result": res}
			if req.SessionID != "" {
				out["sessionId"] = req.SessionID
			}
			raw, _ := json.Marshal(out)
			_ = conn.Write(r.Context(), websocket.MessageText, raw)

			if req.Method == "ServiceWorker.enable" {
				events := []string{
					// Same-origin active registration + foreign-origin registration + deleted registration.
					`{"sessionId":"S1","method":"ServiceWorker.workerRegistrationUpdated","params":{"registrations":[` +
						`{"registrationId":"r1","scopeURL":"https://alpha.test/","isDeleted":false},` +
						`{"registrationId":"r2","scopeURL":"https://beta.test/","isDeleted":false},` +
						`{"registrationId":"r3","scopeURL":"https://alpha.test/old/","isDeleted":false}` +
						`]}}`,
					// Event from another target session must be ignored.
					`{"sessionId":"S-OTHER","method":"ServiceWorker.workerRegistrationUpdated","params":{"registrations":[` +
						`{"registrationId":"r9","scopeURL":"https://alpha.test/other/","isDeleted":false}` +
						`]}}`,
					// Versions for r1 (same origin), r2 (foreign origin), r3 (will be deleted).
					`{"sessionId":"S1","method":"ServiceWorker.workerVersionUpdated","params":{"versions":[` +
						`{"versionId":"v1","registrationId":"r1","scriptURL":"https://alpha.test/sw.js","runningStatus":"running","status":"activated","controlledClients":["c1","c2"]},` +
						`{"versionId":"v2","registrationId":"r2","scriptURL":"https://beta.test/sw.js","runningStatus":"running","status":"activated","controlledClients":["c9"]},` +
						`{"versionId":"v3","registrationId":"r3","scriptURL":"https://alpha.test/old-sw.js","runningStatus":"stopped","status":"redundant"}` +
						`]}}`,
					// Delete r3.
					`{"sessionId":"S1","method":"ServiceWorker.workerRegistrationUpdated","params":{"registrations":[` +
						`{"registrationId":"r3","scopeURL":"https://alpha.test/old/","isDeleted":true}` +
						`]}}`,
				}
				for _, ev := range events {
					_ = conn.Write(r.Context(), websocket.MessageText, []byte(ev))
				}
			}
		}
	})

	sock := cdptest.Serve(t, mux)
	allow := WithStorage(NewAllowList("storage", "Target.attachToTarget", "Target.detachFromTarget"))
	c, err := Dial(context.Background(), sock, allow, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()

	tgt, err := c.Attach(context.Background(), "T1")
	if err != nil {
		t.Fatal(err)
	}
	snap, err := tgt.ServiceWorkers(context.Background(), "https://alpha.test:443")
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Available || len(snap.Registrations) != 1 || snap.Registrations[0].ScopeURL != "https://alpha.test/" {
		t.Fatalf("unexpected registrations: %+v", snap.Registrations)
	}
	if len(snap.Versions) != 1 || snap.Versions[0].ScriptURL != "https://alpha.test/sw.js" || snap.Versions[0].ControlledClients != 2 {
		t.Fatalf("unexpected versions: %+v", snap.Versions)
	}

	mu.Lock()
	gotCalls := slices.Clone(calls)
	mu.Unlock()
	if !slices.Contains(gotCalls, "ServiceWorker.enable") || !slices.Contains(gotCalls, "ServiceWorker.disable") {
		t.Fatalf("expected ServiceWorker.enable and ServiceWorker.disable, got %v", gotCalls)
	}
}

func TestDebugStreamReversibleServiceWorkerBypass(t *testing.T) {
	t.Run("start_and_stop_restores_before_disable", func(t *testing.T) {
		var mu sync.Mutex
		var calls []string
		var bypassStates []bool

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
			for {
				_, data, err := conn.Read(r.Context())
				if err != nil {
					return
				}
				var req struct {
					ID        int64           `json:"id"`
					SessionID string          `json:"sessionId"`
					Method    string          `json:"method"`
					Params    json.RawMessage `json:"params"`
				}
				if json.Unmarshal(data, &req) != nil {
					continue
				}
				mu.Lock()
				calls = append(calls, req.Method)
				if req.Method == "Network.setBypassServiceWorker" {
					var p struct {
						Bypass bool `json:"bypass"`
					}
					if json.Unmarshal(req.Params, &p) == nil {
						bypassStates = append(bypassStates, p.Bypass)
					}
				}
				mu.Unlock()

				var res any = map[string]any{}
				if req.Method == "Target.attachToTarget" {
					res = map[string]any{"sessionId": "S1"}
				}
				out := map[string]any{"id": req.ID, "result": res}
				if req.SessionID != "" {
					out["sessionId"] = req.SessionID
				}
				raw, _ := json.Marshal(out)
				_ = conn.Write(r.Context(), websocket.MessageText, raw)
			}
		})

		sock := cdptest.Serve(t, mux)
		allow := WithDebugSession(NewAllowList("debug", "Target.attachToTarget", "Target.detachFromTarget"))
		c, err := Dial(context.Background(), sock, allow, Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()

		tgt, err := c.Attach(context.Background(), "T1")
		if err != nil {
			t.Fatal(err)
		}
		// Generic Call still refuses Network.setBypassServiceWorker on debug allow-list.
		if err := tgt.Call(context.Background(), "Network.setBypassServiceWorker", map[string]bool{"bypass": true}, nil); !errors.Is(err, ErrNotAllowed) {
			t.Fatalf("generic Call(Network.setBypassServiceWorker) = %v, want ErrNotAllowed", err)
		}

		stream, err := tgt.StartDebugStream(context.Background(), DebugStreamOptions{
			BypassServiceWorker: true,
			Observer:            newRecordingObserver(),
		})
		if err != nil {
			t.Fatal(err)
		}
		res := stream.Stop(context.Background())
		if !res.ServiceWorkerBypassRestored {
			t.Fatal("ServiceWorkerBypassRestored = false, want true")
		}

		mu.Lock()
		gotCalls := slices.Clone(calls)
		gotStates := slices.Clone(bypassStates)
		mu.Unlock()
		if !slices.Equal(gotStates, []bool{true, false}) {
			t.Fatalf("bypass states = %v, want [true false]", gotStates)
		}
		restoreIdx := -1
		for i, call := range gotCalls {
			if call == "Network.setBypassServiceWorker" {
				restoreIdx = i
			}
		}
		disableIdx := slices.Index(gotCalls, "Network.disable")
		if restoreIdx < 0 || disableIdx < 0 || restoreIdx > disableIdx {
			t.Fatalf("expected Network.setBypassServiceWorker(false) before Network.disable, got %v", gotCalls)
		}
	})

	t.Run("setup_error_rolls_back_cache_and_sw_bypass", func(t *testing.T) {
		var mu sync.Mutex
		var bypassStates []bool
		var cacheStates []bool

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
			for {
				_, data, err := conn.Read(r.Context())
				if err != nil {
					return
				}
				var req struct {
					ID        int64           `json:"id"`
					SessionID string          `json:"sessionId"`
					Method    string          `json:"method"`
					Params    json.RawMessage `json:"params"`
				}
				if json.Unmarshal(data, &req) != nil {
					continue
				}
				out := map[string]any{"id": req.ID}
				if req.SessionID != "" {
					out["sessionId"] = req.SessionID
				}
				switch req.Method {
				case "Target.attachToTarget":
					out["result"] = map[string]any{"sessionId": "S1"}
				case "Network.setCacheDisabled":
					var p struct {
						CacheDisabled bool `json:"cacheDisabled"`
					}
					if json.Unmarshal(req.Params, &p) == nil {
						mu.Lock()
						cacheStates = append(cacheStates, p.CacheDisabled)
						mu.Unlock()
					}
					out["result"] = map[string]any{}
				case "Network.setBypassServiceWorker":
					var p struct {
						Bypass bool `json:"bypass"`
					}
					if json.Unmarshal(req.Params, &p) == nil {
						mu.Lock()
						bypassStates = append(bypassStates, p.Bypass)
						mu.Unlock()
						if p.Bypass {
							out["error"] = map[string]any{"code": -32000, "message": "sw bypass failed"}
						} else {
							out["result"] = map[string]any{}
						}
					}
				default:
					out["result"] = map[string]any{}
				}
				raw, _ := json.Marshal(out)
				_ = conn.Write(r.Context(), websocket.MessageText, raw)
			}
		})

		sock := cdptest.Serve(t, mux)
		allow := WithDebugSession(NewAllowList("debug", "Target.attachToTarget", "Target.detachFromTarget"))
		c, err := Dial(context.Background(), sock, allow, Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()

		tgt, err := c.Attach(context.Background(), "T1")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tgt.StartDebugStream(context.Background(), DebugStreamOptions{
			DisableCache:        true,
			BypassServiceWorker: true,
			Observer:            newRecordingObserver(),
		}); err == nil {
			t.Fatal("expected StartDebugStream error when Network.setBypassServiceWorker fails")
		}
		mu.Lock()
		gotCache := slices.Clone(cacheStates)
		gotBypass := slices.Clone(bypassStates)
		mu.Unlock()
		if !slices.Equal(gotCache, []bool{true, false}) {
			t.Fatalf("cache rollback states = %v, want [true false]", gotCache)
		}
		if !slices.Equal(gotBypass, []bool{true, false}) {
			t.Fatalf("sw bypass rollback states = %v, want [true false]", gotBypass)
		}
	})
}
