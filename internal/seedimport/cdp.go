package seedimport

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// ApplyResult summarizes what Apply wrote into Chromium (counts and domains
// only — never cookie names, cookie values, or localStorage values).
type ApplyResult struct {
	CookiesWritten     int
	StorageKeysWritten int
	ImportedDomains    []string
	FailedStep         string
	FailedDomain       string
}

// Apply writes selected cookies and localStorage into an offline browser via
// its control socket, checks caps against existing cookies first, and reads
// back both cookie key sets and localStorage key sets to verify.
func Apply(ctx context.Context, controlSock string, cookies []Cookie, storage []OriginStorage, log *slog.Logger) (ApplyResult, error) {
	return applyVia(ctx, unixHTTPClient(controlSock), "http://control/cdp", cookies, storage, log)
}

func unixHTTPClient(sock string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sock)
			},
			DisableKeepAlives: true,
		},
	}
}

// applyVia is Apply against an arbitrary CDP HTTP base (e.g. an httptest server
// in unit tests, or "http://control/cdp" over the control socket).
func applyVia(ctx context.Context, client *http.Client, baseURL string, cookies []Cookie, storage []OriginStorage, log *slog.Logger) (ApplyResult, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	var res ApplyResult
	c, err := dialCDP(ctx, client, baseURL)
	if err != nil {
		res.FailedStep = "connecting to import browser"
		return res, errors.New("couldn't connect to the import browser")
	}
	defer c.close()

	// 1. Read existing cookies and check caps before writing anything.
	existing, err := c.getCookies(ctx)
	if err != nil {
		res.FailedStep = "reading existing cookies"
		return res, errors.New("couldn't read existing cookies from the profile")
	}
	if err := CheckCaps(existing, cookies); err != nil {
		res.FailedStep = "checking cookie limits"
		return res, err
	}

	// 2. Write cookies one registrable domain at a time.
	byDom := map[string][]Cookie{}
	for _, ck := range cookies {
		byDom[ck.RegDomain] = append(byDom[ck.RegDomain], ck)
	}
	doms := make([]string, 0, len(byDom))
	for d := range byDom {
		doms = append(doms, d)
	}
	sort.Strings(doms)

	importedSet := map[string]bool{}
	for _, dom := range doms {
		batch := byDom[dom]
		params := make([]cdpCookieParam, 0, len(batch))
		for _, ck := range batch {
			p := cdpCookieParam{
				Name:         ck.Name,
				Value:        ck.Value,
				Path:         ck.Path,
				Secure:       ck.Secure,
				HTTPOnly:     ck.HTTPOnly,
				SameSite:     ck.SameSite,
				Expires:      ck.Expires,
				PartitionKey: ck.PartitionKey,
			}
			// Chromium's CanonicalCookie::CreateSanitizedCookie requires an
			// empty domain attribute plus an https:// URL for __Host- cookies;
			// sending a non-empty domain causes Storage.setCookies to reject
			// the batch with -32602.
			if strings.HasPrefix(ck.Name, "__Host-") {
				host := ck.Domain
				if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
					host = "[" + host + "]"
				}
				p.URL = "https://" + host + "/"
			} else {
				p.Domain = ck.Domain
			}
			params = append(params, p)
		}
		if err := c.call(ctx, "", "Storage.setCookies", map[string]any{"cookies": params}, nil); err != nil {
			res.FailedStep = "setting cookies"
			res.FailedDomain = dom
			log.Warn("cookie import failed on domain", "step", res.FailedStep, "domain", dom, "count", len(batch))
			return res, fmt.Errorf("setting cookies for %s failed", dom)
		}
		res.CookiesWritten += len(batch)
		if !importedSet[dom] {
			importedSet[dom] = true
			res.ImportedDomains = append(res.ImportedDomains, dom)
		}
		log.Info("imported cookies for domain", "domain", dom, "count", len(batch))
	}

	// 3. Write localStorage per origin via locally fulfilled navigation.
	sortedStorage := append([]OriginStorage(nil), storage...)
	sort.Slice(sortedStorage, func(i, j int) bool {
		if sortedStorage[i].RegDomain != sortedStorage[j].RegDomain {
			return sortedStorage[i].RegDomain < sortedStorage[j].RegDomain
		}
		return sortedStorage[i].Origin < sortedStorage[j].Origin
	})
	for _, orig := range sortedStorage {
		if len(orig.Entries) == 0 {
			continue
		}
		if err := c.setOriginStorage(ctx, orig); err != nil {
			res.FailedStep = "setting localStorage"
			res.FailedDomain = orig.RegDomain
			log.Warn("localStorage import failed", "step", res.FailedStep, "domain", orig.RegDomain, "keys", len(orig.Entries))
			return res, fmt.Errorf("setting localStorage for %s failed", orig.RegDomain)
		}
		res.StorageKeysWritten += len(orig.Entries)
		if !importedSet[orig.RegDomain] {
			importedSet[orig.RegDomain] = true
			res.ImportedDomains = append(res.ImportedDomains, orig.RegDomain)
		}
		log.Info("imported localStorage for domain", "domain", orig.RegDomain, "keys", len(orig.Entries))
	}

	// 4. Verify cookies by comparing (name, domain, path) sets.
	if len(cookies) > 0 {
		after, err := c.getCookies(ctx)
		if err != nil {
			res.FailedStep = "verifying cookies"
			return res, errors.New("couldn't read back cookies to verify the import")
		}
		present := make(map[CookieKey]bool, len(after))
		for _, k := range after {
			present[CookieKey{Name: k.Name, Domain: strings.ToLower(k.Domain), Path: k.Path}] = true
		}
		for _, dom := range doms {
			missing := 0
			for _, ck := range byDom[dom] {
				if !present[CookieKey{Name: ck.Name, Domain: strings.ToLower(ck.Domain), Path: ck.Path}] {
					missing++
				}
			}
			if missing > 0 {
				res.FailedStep = "verifying cookies"
				res.FailedDomain = dom
				log.Warn("cookie verification mismatch", "domain", dom, "missing", missing, "expected", len(byDom[dom]))
				return res, fmt.Errorf("verifying cookies for %s failed (%d of %d missing after write)", dom, missing, len(byDom[dom]))
			}
		}
	}

	sort.Strings(res.ImportedDomains)
	return res, nil
}

type cdpCookieParam struct {
	Name         string        `json:"name"`
	Value        string        `json:"value"`
	URL          string        `json:"url,omitempty"`
	Domain       string        `json:"domain,omitempty"`
	Path         string        `json:"path"`
	Secure       bool          `json:"secure"`
	HTTPOnly     bool          `json:"httpOnly"`
	SameSite     string        `json:"sameSite,omitempty"`
	Expires      float64       `json:"expires"`
	PartitionKey *PartitionKey `json:"partitionKey,omitempty"`
}

// cdpClient is a minimal browser-level CDP client used strictly by the
// offline import browser. It routes RPC responses and Fetch.requestPaused
// events concurrently so local request fulfillment cannot deadlock navigation.
type cdpClient struct {
	conn   *websocket.Conn
	cancel context.CancelFunc
	wmu    sync.Mutex
	mu     sync.Mutex
	nextID int
	wait   map[int]chan cdpResponse
	paused chan fetchPausedEvent
	done   chan struct{}
	closed bool
}

type cdpResponse struct {
	result json.RawMessage
	err    error
}

type fetchPausedEvent struct {
	SessionID    string
	RequestID    string
	URL          string
	ResourceType string
}

func dialCDP(ctx context.Context, client *http.Client, baseURL string) (*cdpClient, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/json/version", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("version status %d", resp.StatusCode)
	}
	var ver struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ver); err != nil || ver.WebSocketDebuggerURL == "" {
		return nil, errors.New("missing webSocketDebuggerUrl")
	}
	wsURL := ver.WebSocketDebuggerURL
	if idx := strings.Index(wsURL, "/devtools/"); idx >= 0 {
		wsBase := strings.TrimRight(baseURL, "/")
		wsBase = "ws" + strings.TrimPrefix(wsBase, "http")
		wsURL = wsBase + wsURL[idx:]
	}
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPClient: client}) //nolint:bodyclose // connection owns the body
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(64 << 20)
	readCtx, readCancel := context.WithCancel(context.WithoutCancel(ctx))
	c := &cdpClient{
		conn:   conn,
		cancel: readCancel,
		wait:   map[int]chan cdpResponse{},
		paused: make(chan fetchPausedEvent, 32),
		done:   make(chan struct{}),
	}
	go c.readLoop(readCtx)
	return c, nil
}

func (c *cdpClient) readLoop(ctx context.Context) {
	defer func() {
		c.mu.Lock()
		c.closed = true
		for id, ch := range c.wait {
			ch <- cdpResponse{err: errors.New("connection closed")}
			delete(c.wait, id)
		}
		c.mu.Unlock()
		close(c.done)
	}()
	for {
		_, b, err := c.conn.Read(ctx)
		if err != nil {
			return
		}
		var env struct {
			ID        int             `json:"id"`
			SessionID string          `json:"sessionId"`
			Method    string          `json:"method"`
			Params    json.RawMessage `json:"params"`
			Result    json.RawMessage `json:"result"`
			Error     *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(b, &env) != nil {
			continue
		}
		if env.ID > 0 {
			c.mu.Lock()
			ch := c.wait[env.ID]
			delete(c.wait, env.ID)
			c.mu.Unlock()
			if ch != nil {
				if env.Error != nil {
					ch <- cdpResponse{err: fmt.Errorf("CDP error %d", env.Error.Code)}
				} else {
					ch <- cdpResponse{result: env.Result}
				}
			}
			continue
		}
		if env.Method == "Fetch.requestPaused" {
			var p struct {
				RequestID    string `json:"requestId"`
				ResourceType string `json:"resourceType"`
				Request      struct {
					URL string `json:"url"`
				} `json:"request"`
			}
			if json.Unmarshal(env.Params, &p) == nil && p.RequestID != "" {
				select {
				case c.paused <- fetchPausedEvent{SessionID: env.SessionID, RequestID: p.RequestID, URL: p.Request.URL, ResourceType: p.ResourceType}:
				default:
				}
			}
		}
	}
}

func (c *cdpClient) close() {
	c.cancel()
	_ = c.conn.Close(websocket.StatusNormalClosure, "")
	<-c.done
}

func (c *cdpClient) call(ctx context.Context, sessionID, method string, params any, out any) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errors.New("connection closed")
	}
	c.nextID++
	id := c.nextID
	ch := make(chan cdpResponse, 1)
	c.wait[id] = ch
	c.mu.Unlock()

	msg := map[string]any{"id": id, "method": method}
	if sessionID != "" {
		msg["sessionId"] = sessionID
	}
	if params != nil {
		msg["params"] = params
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		c.mu.Lock()
		delete(c.wait, id)
		c.mu.Unlock()
		return err
	}
	c.wmu.Lock()
	err = c.conn.Write(ctx, websocket.MessageText, raw)
	c.wmu.Unlock()
	if err != nil {
		c.mu.Lock()
		delete(c.wait, id)
		c.mu.Unlock()
		return err
	}
	select {
	case resp := <-ch:
		if resp.err != nil {
			return resp.err
		}
		if out != nil && len(resp.result) > 0 {
			return json.Unmarshal(resp.result, out)
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.wait, id)
		c.mu.Unlock()
		return ctx.Err()
	}
}

func (c *cdpClient) getCookies(ctx context.Context) ([]CookieKey, error) {
	var r struct {
		Cookies []struct {
			Name   string `json:"name"`
			Domain string `json:"domain"`
			Path   string `json:"path"`
		} `json:"cookies"`
	}
	if err := c.call(ctx, "", "Storage.getCookies", nil, &r); err != nil {
		return nil, err
	}
	keys := make([]CookieKey, 0, len(r.Cookies))
	for _, ck := range r.Cookies {
		keys = append(keys, CookieKey{Name: ck.Name, Domain: ck.Domain, Path: ck.Path})
	}
	return keys, nil
}

var emptyPageBase64 = base64.StdEncoding.EncodeToString([]byte("<!doctype html><title></title>"))

func (c *cdpClient) setOriginStorage(ctx context.Context, orig OriginStorage) error {
	var created struct {
		TargetID string `json:"targetId"`
	}
	if err := c.call(ctx, "", "Target.createTarget", map[string]any{"url": "about:blank"}, &created); err != nil {
		return err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = c.call(closeCtx, "", "Target.closeTarget", map[string]any{"targetId": created.TargetID}, nil)
	}()

	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := c.call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": created.TargetID, "flatten": true}, &attached); err != nil {
		return err
	}
	sid := attached.SessionID

	if err := c.call(ctx, sid, "Network.setBypassServiceWorker", map[string]any{"bypass": true}, nil); err != nil {
		return err
	}
	targetURL := orig.Origin + "/"
	if err := c.call(ctx, sid, "Fetch.enable", map[string]any{
		"patterns": []map[string]any{{"urlPattern": orig.Origin + "/*", "requestStage": "Request"}},
	}, nil); err != nil {
		return err
	}

	// Fulfill the single document request locally and block everything else.
	stopFetch := make(chan struct{})
	fulfilled := make(chan struct{}, 1)
	var fetchWG sync.WaitGroup
	fetchWG.Add(1)
	go func() {
		defer fetchWG.Done()
		for {
			select {
			case <-stopFetch:
				return
			case <-c.done:
				return
			case ev := <-c.paused:
				if ev.SessionID != sid {
					continue
				}
				if ev.URL == targetURL && (ev.ResourceType == "" || ev.ResourceType == "Document") {
					_ = c.call(ctx, sid, "Fetch.fulfillRequest", map[string]any{
						"requestId":    ev.RequestID,
						"responseCode": 200,
						"responseHeaders": []map[string]string{
							{"name": "Content-Type", "value": "text/html; charset=utf-8"},
						},
						"body": emptyPageBase64,
					}, nil)
					select {
					case fulfilled <- struct{}{}:
					default:
					}
				} else {
					_ = c.call(ctx, sid, "Fetch.failRequest", map[string]any{
						"requestId":   ev.RequestID,
						"errorReason": "BlockedByClient",
					}, nil)
				}
			}
		}
	}()
	defer func() {
		close(stopFetch)
		fetchWG.Wait()
	}()

	if err := c.call(ctx, sid, "Page.navigate", map[string]any{"url": targetURL}, nil); err != nil {
		return err
	}

	// Wait for the locally fulfilled document to commit on orig.Origin.
	deadline := time.Now().Add(15 * time.Second)
	var frameID string
	for {
		var tree struct {
			FrameTree struct {
				Frame struct {
					ID  string `json:"id"`
					URL string `json:"url"`
				} `json:"frame"`
			} `json:"frameTree"`
		}
		if err := c.call(ctx, sid, "Page.getFrameTree", nil, &tree); err != nil {
			return err
		}
		if strings.HasPrefix(tree.FrameTree.Frame.URL, targetURL) && tree.FrameTree.Frame.ID != "" {
			frameID = tree.FrameTree.Frame.ID
			break
		}
		if time.Now().After(deadline) {
			return errors.New("timed out waiting for local origin commit")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-fulfilled:
		case <-time.After(50 * time.Millisecond):
		}
	}

	var world struct {
		ExecutionContextID int `json:"executionContextId"`
	}
	if err := c.call(ctx, sid, "Page.createIsolatedWorld", map[string]any{
		"frameId":   frameID,
		"worldName": "browserpier-import",
	}, &world); err != nil {
		return err
	}

	var global struct {
		Result struct {
			ObjectID string `json:"objectId"`
		} `json:"result"`
	}
	if err := c.call(ctx, sid, "Runtime.evaluate", map[string]any{
		"expression": "globalThis",
		"contextId":  world.ExecutionContextID,
	}, &global); err != nil || global.Result.ObjectID == "" {
		return errors.New("couldn't get isolated world handle")
	}

	var written struct {
		Result struct {
			Value []string `json:"value"`
		} `json:"result"`
		ExceptionDetails any `json:"exceptionDetails"`
	}
	if err := c.call(ctx, sid, "Runtime.callFunctionOn", map[string]any{
		"objectId": global.Result.ObjectID,
		"functionDeclaration": `function(entries) {
			for (const [k, v] of Object.entries(entries)) {
				window.localStorage.setItem(k, v);
			}
			return Object.keys(window.localStorage);
		}`,
		"arguments":     []map[string]any{{"value": orig.Entries}},
		"returnByValue": true,
	}, &written); err != nil || written.ExceptionDetails != nil {
		return errors.New("couldn't write localStorage keys")
	}

	gotKeys := make(map[string]bool, len(written.Result.Value))
	for _, k := range written.Result.Value {
		gotKeys[k] = true
	}
	for k := range orig.Entries {
		if !gotKeys[k] {
			return errors.New("localStorage verification mismatch")
		}
	}
	return nil
}
