package seedimport

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type fakeImportBrowser struct {
	mu            sync.Mutex
	cookies       []cdpCookieParam
	rawSetCookies []json.RawMessage
	failDomain    string
	dropVerify    bool
	bypassSW      bool
	fulfilledURL  string
	closedTarget  bool
	storage       map[string]map[string]string
	batches       int
}

func (f *fakeImportBrowser) server(t *testing.T) *httptest.Server {
	t.Helper()
	f.storage = map[string]map[string]string{}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_, _ = fmt.Fprintf(w, `{"webSocketDebuggerUrl":"ws://%s/devtools/browser/imp"}`, srv.Listener.Addr())
		case "/devtools/browser/imp":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.CloseNow() }()
			var currentURL string
			var wmu sync.Mutex
			send := func(v any) {
				b, _ := json.Marshal(v)
				wmu.Lock()
				_ = conn.Write(r.Context(), websocket.MessageText, b)
				wmu.Unlock()
			}
			for {
				_, data, err := conn.Read(r.Context())
				if err != nil {
					return
				}
				var req struct {
					ID        int             `json:"id"`
					SessionID string          `json:"sessionId"`
					Method    string          `json:"method"`
					Params    json.RawMessage `json:"params"`
				}
				if json.Unmarshal(data, &req) != nil {
					continue
				}
				switch req.Method {
				case "Storage.getCookies":
					f.mu.Lock()
					list := slices.Clone(f.cookies)
					if f.dropVerify && len(list) > 0 {
						list = list[:len(list)-1]
					}
					f.mu.Unlock()
					send(map[string]any{"id": req.ID, "result": map[string]any{"cookies": list}})
				case "Storage.setCookies":
					var p struct {
						Cookies []cdpCookieParam `json:"cookies"`
					}
					_ = json.Unmarshal(req.Params, &p)
					var raw struct {
						Cookies []json.RawMessage `json:"cookies"`
					}
					_ = json.Unmarshal(req.Params, &raw)
					f.mu.Lock()
					f.batches++
					f.rawSetCookies = append(f.rawSetCookies, raw.Cookies...)
					fail := false
					invalidHost := false
					for _, ck := range p.Cookies {
						if f.failDomain != "" && strings.Contains(ck.Domain, f.failDomain) {
							fail = true
						}
						// Match Chromium's CreateSanitizedCookie rule for __Host- cookies.
						if strings.HasPrefix(ck.Name, "__Host-") && (ck.Domain != "" || !strings.HasPrefix(ck.URL, "https://") || !ck.Secure || ck.Path != "/") {
							invalidHost = true
						}
					}
					if invalidHost {
						f.mu.Unlock()
						send(map[string]any{"id": req.ID, "error": map[string]any{"code": -32602, "message": "Invalid cookie fields"}})
						continue
					}
					if fail {
						f.mu.Unlock()
						// Simulate a CDP error that echoes a cookie name/value to test scrubbing.
						send(map[string]any{"id": req.ID, "error": map[string]any{"code": -32000, "message": "failed for " + p.Cookies[0].Name + "=" + p.Cookies[0].Value}})
						continue
					}
					for _, ck := range p.Cookies {
						if ck.Domain == "" && ck.URL != "" {
							if u, uerr := url.Parse(ck.URL); uerr == nil {
								ck.Domain = u.Hostname()
							}
						}
						replaced := false
						for i := range f.cookies {
							if f.cookies[i].Name == ck.Name && f.cookies[i].Domain == ck.Domain && f.cookies[i].Path == ck.Path {
								f.cookies[i] = ck
								replaced = true
								break
							}
						}
						if !replaced {
							f.cookies = append(f.cookies, ck)
						}
					}
					f.mu.Unlock()
					send(map[string]any{"id": req.ID, "result": map[string]any{}})
				case "Target.createTarget":
					send(map[string]any{"id": req.ID, "result": map[string]any{"targetId": "t1"}})
				case "Target.attachToTarget":
					send(map[string]any{"id": req.ID, "result": map[string]any{"sessionId": "s1"}})
				case "Target.closeTarget":
					f.mu.Lock()
					f.closedTarget = true
					f.mu.Unlock()
					send(map[string]any{"id": req.ID, "result": map[string]any{"success": true}})
				case "Network.setBypassServiceWorker":
					f.mu.Lock()
					f.bypassSW = true
					f.mu.Unlock()
					send(map[string]any{"id": req.ID, "result": map[string]any{}})
				case "Fetch.enable":
					send(map[string]any{"id": req.ID, "result": map[string]any{}})
				case "Page.navigate":
					var p struct {
						URL string `json:"url"`
					}
					_ = json.Unmarshal(req.Params, &p)
					currentURL = p.URL
					send(map[string]any{"id": req.ID, "result": map[string]any{"frameId": "f1"}})
					send(map[string]any{
						"sessionId": req.SessionID,
						"method":    "Fetch.requestPaused",
						"params": map[string]any{
							"requestId":    "r1",
							"resourceType": "Document",
							"request":      map[string]any{"url": p.URL},
						},
					})
				case "Fetch.fulfillRequest":
					f.mu.Lock()
					f.fulfilledURL = currentURL
					f.mu.Unlock()
					send(map[string]any{"id": req.ID, "result": map[string]any{}})
				case "Page.getFrameTree":
					f.mu.Lock()
					u := f.fulfilledURL
					f.mu.Unlock()
					send(map[string]any{"id": req.ID, "result": map[string]any{"frameTree": map[string]any{"frame": map[string]any{"id": "f1", "url": u}}}})
				case "Page.createIsolatedWorld":
					send(map[string]any{"id": req.ID, "result": map[string]any{"executionContextId": 42}})
				case "Runtime.evaluate":
					send(map[string]any{"id": req.ID, "result": map[string]any{"result": map[string]any{"objectId": "obj-global"}}})
				case "Runtime.callFunctionOn":
					var p struct {
						Arguments []struct {
							Value map[string]string `json:"value"`
						} `json:"arguments"`
					}
					_ = json.Unmarshal(req.Params, &p)
					origin := strings.TrimSuffix(currentURL, "/")
					f.mu.Lock()
					if f.storage[origin] == nil {
						f.storage[origin] = map[string]string{}
					}
					var keys []string
					for k, v := range p.Arguments[0].Value {
						f.storage[origin][k] = v
					}
					for k := range f.storage[origin] {
						keys = append(keys, k)
					}
					f.mu.Unlock()
					send(map[string]any{"id": req.ID, "result": map[string]any{"result": map[string]any{"value": keys}}})
				default:
					send(map[string]any{"id": req.ID, "result": map[string]any{}})
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestApplyWritesPerDomainAndLocalStorageAndNeverLogsCanaries(t *testing.T) {
	const (
		canaryCookieName = "canary_cookie_secret_name_91"
		canaryCookieVal  = "canary_cookie_secret_val_92"
		canaryStorageKey = "canary_ls_key_93"
		canaryStorageVal = "canary_ls_val_94"
	)
	fb := &fakeImportBrowser{
		cookies: []cdpCookieParam{{Name: "keep", Value: "existing", Domain: ".other.example", Path: "/"}},
	}
	srv := fb.server(t)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	cookies := []Cookie{
		{Name: canaryCookieName, Value: canaryCookieVal, Domain: ".alpha.example", Path: "/", Secure: true, HTTPOnly: true, Expires: float64(futureExp()), RegDomain: "alpha.example"},
		{Name: "b1", Value: "bv", Domain: "app.beta.example", Path: "/", HostOnly: true, Secure: true, Expires: float64(futureExp()), RegDomain: "beta.example"},
	}
	storage := []OriginStorage{
		{Origin: "https://app.beta.example", RegDomain: "beta.example", Entries: map[string]string{canaryStorageKey: canaryStorageVal}},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := applyVia(ctx, srv.Client(), srv.URL, cookies, storage, logger)
	if err != nil {
		t.Fatalf("applyVia: %v", err)
	}
	if res.CookiesWritten != 2 || res.StorageKeysWritten != 1 || fb.batches != 2 {
		t.Fatalf("res=%+v, batches=%d", res, fb.batches)
	}
	if !fb.bypassSW || !fb.closedTarget || fb.fulfilledURL != "https://app.beta.example/" {
		t.Fatalf("localStorage flow: bypassSW=%t closed=%t url=%q", fb.bypassSW, fb.closedTarget, fb.fulfilledURL)
	}
	if fb.storage["https://app.beta.example"][canaryStorageKey] != canaryStorageVal {
		t.Fatalf("localStorage not written: %+v", fb.storage)
	}
	for _, secret := range []string{canaryCookieName, canaryCookieVal, canaryStorageKey, canaryStorageVal} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("secret %q leaked into logs:\n%s", secret, logs.String())
		}
	}
}

func TestApplyPartialFailureNamesDomainNeverSecrets(t *testing.T) {
	const (
		canaryName = "secret_name_xyz"
		canaryVal  = "secret_val_xyz"
	)
	fb := &fakeImportBrowser{failDomain: "beta.example"}
	srv := fb.server(t)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))

	cookies := []Cookie{
		{Name: "ok1", Value: "v1", Domain: ".alpha.example", Path: "/", Expires: float64(futureExp()), RegDomain: "alpha.example"},
		{Name: canaryName, Value: canaryVal, Domain: ".beta.example", Path: "/", Expires: float64(futureExp()), RegDomain: "beta.example"},
	}
	res, err := applyVia(context.Background(), srv.Client(), srv.URL, cookies, nil, logger)
	if err == nil {
		t.Fatal("expected failure on beta.example")
	}
	if res.FailedDomain != "beta.example" || res.FailedStep != "setting cookies" || !slices.Equal(res.ImportedDomains, []string{"alpha.example"}) {
		t.Fatalf("partial res = %+v", res)
	}
	if !strings.Contains(err.Error(), "beta.example") {
		t.Fatalf("error %q doesn't name failing domain", err)
	}
	for _, secret := range []string{canaryName, canaryVal} {
		if strings.Contains(err.Error(), secret) || strings.Contains(logs.String(), secret) {
			t.Errorf("secret %q leaked in error/log", secret)
		}
	}
}

func TestApplyVerificationMismatchFailsWithoutSecrets(t *testing.T) {
	const canaryName = "verify_secret_name"
	fb := &fakeImportBrowser{dropVerify: true}
	srv := fb.server(t)
	cookies := []Cookie{
		{Name: canaryName, Value: "verify_secret_val", Domain: ".alpha.example", Path: "/", Expires: float64(futureExp()), RegDomain: "alpha.example"},
	}
	res, err := applyVia(context.Background(), srv.Client(), srv.URL, cookies, nil, nil)
	if err == nil || res.FailedStep != "verifying cookies" || res.FailedDomain != "alpha.example" {
		t.Fatalf("got res=%+v err=%v", res, err)
	}
	if strings.Contains(err.Error(), canaryName) || strings.Contains(err.Error(), "verify_secret_val") {
		t.Fatalf("secret leaked in verify error: %v", err)
	}
}

func TestApplyHostPrefixedCookieUsesURLWithoutDomain(t *testing.T) {
	fb := &fakeImportBrowser{}
	srv := fb.server(t)
	cookies := []Cookie{
		{Name: "__Host-sid", Value: "v1", Domain: "app.example.test", Path: "/", HostOnly: true, Secure: true, HTTPOnly: true, Expires: float64(futureExp()), RegDomain: "example.test"},
		{Name: "normal", Value: "v2", Domain: ".example.test", Path: "/", Secure: true, Expires: float64(futureExp()), RegDomain: "example.test"},
	}
	res, err := applyVia(context.Background(), srv.Client(), srv.URL, cookies, nil, nil)
	if err != nil {
		t.Fatalf("applyVia: %v", err)
	}
	if res.CookiesWritten != 2 {
		t.Fatalf("CookiesWritten = %d, want 2", res.CookiesWritten)
	}
	fb.mu.Lock()
	raw := slices.Clone(fb.rawSetCookies)
	fb.mu.Unlock()
	if len(raw) != 2 {
		t.Fatalf("captured %d setCookies entries, want 2", len(raw))
	}
	byName := map[string]map[string]any{}
	for _, entry := range raw {
		var m map[string]any
		if err := json.Unmarshal(entry, &m); err != nil {
			t.Fatalf("unmarshal raw cookie %s: %v", entry, err)
		}
		byName[m["name"].(string)] = m
	}
	hostCk := byName["__Host-sid"]
	if hostCk["url"] != "https://app.example.test/" {
		t.Errorf("__Host-sid url = %v, want https://app.example.test/", hostCk["url"])
	}
	if _, hasDomain := hostCk["domain"]; hasDomain {
		t.Errorf("__Host-sid unexpectedly set domain=%v", hostCk["domain"])
	}
	normCk := byName["normal"]
	if normCk["domain"] != ".example.test" {
		t.Errorf("normal domain = %v, want .example.test", normCk["domain"])
	}
	if _, hasURL := normCk["url"]; hasURL {
		t.Errorf("normal unexpectedly set url=%v", normCk["url"])
	}
}
