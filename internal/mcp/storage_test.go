package mcp

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
	"github.com/Oni-giri/browser-pier/internal/pagetools"
	"github.com/Oni-giri/browser-pier/internal/profiles"
)

func TestMCPBrowserStorageContract(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	cs := f.connect(f.all, versions[0], nil)

	// 1. Tool discovery and API-mode description contract.
	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	desc := ""
	for _, tl := range list.Tools {
		if tl.Name == "browser_storage" {
			desc = tl.Description
			break
		}
	}
	if !strings.HasPrefix(desc, "API mode only.") {
		t.Fatalf("browser_storage tool missing or wrong prefix: %q", desc)
	}

	// 2. MCP storageArgs fields match REST pagetools.StorageIn fields 1-for-1
	// and never include arbitrary origin/url fields.
	jsonFields := func(v any) []string {
		var out []string
		ty := reflect.TypeOf(v)
		for i := range ty.NumField() {
			out = append(out, strings.Split(ty.Field(i).Tag.Get("json"), ",")[0])
		}
		slices.Sort(out)
		return out
	}
	mcpFields := slices.DeleteFunc(jsonFields(storageArgs{}), func(n string) bool { return n == "session_id" })
	restFields := jsonFields(pagetools.StorageIn{})
	if !slices.Equal(mcpFields, restFields) {
		t.Fatalf("MCP storageArgs fields %v != REST StorageIn fields %v", mcpFields, restFields)
	}
	for _, forbidden := range []string{"origin", "url", "domain"} {
		if slices.Contains(mcpFields, forbidden) {
			t.Fatalf("browser_storage exposes forbidden field %q", forbidden)
		}
	}

	// 3. Visual mode refusal.
	call(t, cs, "start_browser", map[string]any{"profile": "google"})
	vis, _ := f.m.Live("google")
	res, out := call(t, cs, "browser_storage", map[string]any{"session_id": vis.ID})
	if !res.IsError || !strings.Contains(out, "Visual mode") {
		t.Fatalf("Visual mode browser_storage: isError=%t out=%q", res.IsError, out)
	}

	// 4. DevTools disabled API profile refusal.
	apiSess, _, err := f.m.Start(ctx, "github", profiles.ModeAPI)
	if err != nil {
		t.Fatal(err)
	}
	res, out = call(t, cs, "browser_storage", map[string]any{"session_id": apiSess.ID})
	if !res.IsError || !strings.Contains(out, "DevTools are disabled") {
		t.Fatalf("disabled profile browser_storage: isError=%t out=%q", res.IsError, out)
	}

	// 5. Invalid arguments refusal.
	res, out = call(t, cs, "browser_storage", map[string]any{"session_id": apiSess.ID, "areas": []string{"indexeddb"}})
	if !res.IsError || !strings.Contains(out, "areas:") {
		t.Fatalf("invalid areas browser_storage: isError=%t out=%q", res.IsError, out)
	}

	// 6. Scoped token cannot access github's session.
	scopedCS := f.connect(f.scoped, versions[0], nil)
	res, out = call(t, scopedCS, "browser_storage", map[string]any{"session_id": apiSess.ID})
	if !res.IsError || !strings.Contains(out, "no such session") {
		t.Fatalf("scoped token browser_storage: isError=%t out=%q", res.IsError, out)
	}

	// 7. Enable DevTools without approved origins -> metadata-only refusal.
	p, err := f.m.Profiles().Get(ctx, "github")
	if err != nil {
		t.Fatal(err)
	}
	p.DevTools = true
	if _, err := f.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	res, out = call(t, cs, "browser_storage", map[string]any{"session_id": apiSess.ID})
	if !res.IsError || !strings.Contains(out, "approved debugging origin") {
		t.Fatalf("metadata-only browser_storage: isError=%t out=%q", res.IsError, out)
	}

	// 8. Approve origin and verify end-to-end MCP inspection + browser_debug bypass_service_worker.
	p.DevToolsOrigins = "https://alpha.test"
	if _, err := f.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	const vaultSecret = "VaultMCPStorageSecret42"
	if err := f.m.RegisterSecret(apiSess.ID, vaultSecret); err != nil {
		t.Fatal(err)
	}

	f.mu.Lock()
	f.cdp = func(m cdptest.Message) (any, error) {
		switch m.Method {
		case "Target.getTargets":
			return map[string]any{"targetInfos": []map[string]any{
				{"targetId": "T1", "type": "page", "url": "https://alpha.test/app", "title": "App"},
			}}, nil
		case "Target.attachToTarget":
			return map[string]any{"sessionId": "S1"}, nil
		case "Page.getFrameTree":
			return map[string]any{"frameTree": map[string]any{
				"frame": map[string]any{
					"id":             "F1",
					"loaderId":       "L1",
					"url":            "https://alpha.test/app",
					"securityOrigin": "https://alpha.test",
				},
			}}, nil
		case "Page.createIsolatedWorld":
			return map[string]any{"executionContextId": 101}, nil
		case "Runtime.evaluate":
			return map[string]any{"result": map[string]any{"type": "object", "objectId": "obj-global"}}, nil
		case "Runtime.callFunctionOn":
			var p struct {
				FunctionDeclaration string `json:"functionDeclaration"`
			}
			_ = json.Unmarshal(m.Params, &p)
			if strings.Contains(p.FunctionDeclaration, "visibilityState") {
				return map[string]any{"result": map[string]any{"type": "string", "value": "visible"}}, nil
			}
			return map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{
				"origin":        "https://alpha.test",
				"selfOrigin":    "https://alpha.test",
				"href":          "https://alpha.test/app",
				"secureContext": true,
				"local": map[string]any{
					"available": true,
					"total":     2,
					"matched":   2,
					"entries": []map[string]any{
						{"key": "theme", "value": "light"},
						{"key": "note", "value": vaultSecret},
					},
				},
				"session":     map[string]any{"available": true, "total": 0, "matched": 0, "entries": []any{}},
				"swSupported": true,
				"swChecked":   true,
				"swRegs": []map[string]any{
					{"scope": "https://alpha.test/", "active": map[string]any{"scriptURL": "https://alpha.test/sw.js", "state": "activated"}},
				},
			}}}, nil
		case "Network.getCookies":
			return map[string]any{"cookies": []map[string]any{
				{"name": "sid", "value": "NEVER-EXPOSE-THIS", "domain": "alpha.test", "path": "/", "httpOnly": true, "secure": true, "session": true, "sameSite": "Strict"},
			}}, nil
		default:
			return map[string]any{}, nil
		}
	}
	f.mu.Unlock()

	res, out = call(t, cs, "browser_storage", map[string]any{"session_id": apiSess.ID})
	if res.IsError || !strings.HasPrefix(out, "<untrusted-content-") || !strings.Contains(out, "theme = light") || !strings.Contains(out, "note = [redacted]") || !strings.Contains(out, "name=sid") || !strings.Contains(out, "scope=https://alpha.test/") {
		t.Fatalf("MCP browser_storage: isError=%t out=%s", res.IsError, out)
	}
	if strings.Contains(out, vaultSecret) || strings.Contains(out, "NEVER-EXPOSE-THIS") {
		t.Fatalf("MCP browser_storage leaked secret:\n%s", out)
	}

	// Verify browser_debug bypass_service_worker works through MCP.
	res, out = call(t, cs, "browser_debug", map[string]any{
		"session_id":            apiSess.ID,
		"action":                "start",
		"bypass_service_worker": true,
	})
	if res.IsError || !strings.Contains(out, "service_worker_bypass: true") {
		t.Fatalf("MCP browser_debug start bypass_service_worker: isError=%t out=%s", res.IsError, out)
	}
	res, out = call(t, cs, "browser_debug", map[string]any{
		"session_id": apiSess.ID,
		"action":     "stop",
	})
	if res.IsError || !strings.Contains(out, "service_worker_bypass: true (restored: true)") {
		t.Fatalf("MCP browser_debug stop bypass_service_worker: isError=%t out=%s", res.IsError, out)
	}
}
