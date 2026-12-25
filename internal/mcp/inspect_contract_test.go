package mcp

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Oni-giri/browser-pier/internal/pagetools"
)

func TestInspectMCPContract(t *testing.T) {
	// MCP inspectArgs fields match REST pagetools.InspectIn (aside from session_id).
	names := func(v any) []string {
		var out []string
		ty := reflect.TypeOf(v)
		for i := range ty.NumField() {
			out = append(out, strings.Split(ty.Field(i).Tag.Get("json"), ",")[0])
		}
		slices.Sort(out)
		return out
	}
	mcpFields := slices.DeleteFunc(names(inspectArgs{}), func(n string) bool { return n == "session_id" })
	restFields := names(pagetools.InspectIn{})
	if !slices.Equal(mcpFields, restFields) {
		t.Fatalf("MCP inspect fields %v != REST inspect fields %v", mcpFields, restFields)
	}

	// Verify browser_inspect tool description and forwarding of properties to REST.
	cs, api := leakyServer(t, true)
	api.mu.Lock()
	api.ok = true
	api.text = "ok"
	api.mu.Unlock()

	list, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var desc string
	for _, tl := range list.Tools {
		if tl.Name == "browser_inspect" {
			desc = tl.Description
			break
		}
	}
	for _, want := range []string{"API mode only.", "box-model", "cascade", "properties"} {
		if !strings.Contains(desc, want) {
			t.Errorf("browser_inspect description missing %q: %q", want, desc)
		}
	}

	// Existing callers without properties omit the field in the REST body.
	if _, err := cs.CallTool(context.Background(), &sdk.CallToolParams{
		Name:      "browser_inspect",
		Arguments: map[string]any{"session_id": "s1", "ref": "a7e1"},
	}); err != nil {
		t.Fatal(err)
	}
	api.mu.Lock()
	bodyNoProps := api.body
	api.mu.Unlock()
	if strings.Contains(bodyNoProps, "properties") {
		t.Errorf("omitted properties still serialized: %s", bodyNoProps)
	}

	// Callers passing properties forward them cleanly to REST.
	if _, err := cs.CallTool(context.Background(), &sdk.CallToolParams{
		Name:      "browser_inspect",
		Arguments: map[string]any{"session_id": "s1", "target": `role=button[name="Save"]`, "properties": []string{"color", "--accent"}},
	}); err != nil {
		t.Fatal(err)
	}
	api.mu.Lock()
	bodyWithProps := api.body
	api.mu.Unlock()
	var sent pagetools.InspectIn
	if err := json.Unmarshal([]byte(bodyWithProps), &sent); err != nil {
		t.Fatalf("unmarshal forwarded inspect body: %v (%s)", err, bodyWithProps)
	}
	if sent.Target != `role=button[name="Save"]` || !slices.Equal(sent.Properties, []string{"color", "--accent"}) {
		t.Errorf("unexpected forwarded inspect payload: %+v", sent)
	}

	// End-to-end against fixture: disabled profile returns error on properties, Visual mode refuses, invalid properties rejected.
	f := newFixture(t)
	fcs := f.connect(f.all, versions[0], nil)
	call(t, fcs, "start_browser", map[string]any{"profile": "github", "mode": "api"})
	apiSess, _ := f.m.Live("github")
	if res, out := call(t, fcs, "browser_inspect", map[string]any{"session_id": apiSess.ID, "ref": "a7e1", "properties": []string{"color"}}); !res.IsError || !strings.Contains(out, "DevTools are disabled") {
		t.Errorf("disabled profile with properties: err=%v out=%s", res.IsError, out)
	}
	if res, out := call(t, fcs, "browser_inspect", map[string]any{"session_id": apiSess.ID, "ref": "a7e1", "properties": []string{"bad;prop"}}); !res.IsError || !strings.Contains(out, "properties:") {
		t.Errorf("invalid properties over MCP: err=%v out=%s", res.IsError, out)
	}
	call(t, fcs, "start_browser", map[string]any{"profile": "google", "mode": "visual"})
	visSess, _ := f.m.Live("google")
	if res, out := call(t, fcs, "browser_inspect", map[string]any{"session_id": visSess.ID, "ref": "a7e1", "properties": []string{"color"}}); !res.IsError || !strings.Contains(out, "Visual mode") {
		t.Errorf("visual mode with properties over MCP: err=%v out=%s", res.IsError, out)
	}
}
