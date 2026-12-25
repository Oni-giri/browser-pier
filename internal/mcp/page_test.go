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

// pageTools are the API-mode page tools, which say so, with valid arguments.
var pageTools = map[string]map[string]any{
	"snapshot":            {},
	"browser_console":     {},
	"browser_network":     {},
	"browser_diagnose":    {},
	"browser_performance": {},
	"browser_simulate":    {"reset": true},
	"browser_debug":       {"action": "status"},
	"browser_inspect":     {"ref": "a7e1"},
	"find":                {"text": "x"},
	"navigate":            {"url": "https://example.com"},
	"act":                 {"steps": []any{map[string]any{"action": "press", "keys": "Enter"}}},
	"wait_for":            {"text": "x"},
	"tabs":                {},
	"extract":             {"schema": map[string]any{"title": "h1"}},
}

func TestPageToolsAreAPIModeOnly(t *testing.T) {
	f := newFixture(t)
	cs := f.connect(f.all, versions[0], nil)
	list, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	desc := map[string]string{}
	for _, tl := range list.Tools {
		desc[tl.Name] = tl.Description
	}
	for name := range pageTools {
		if !strings.HasPrefix(desc[name], "API mode only.") {
			t.Errorf("%s: %q", name, desc[name])
		}
	}
	// PROJ-151: what an agent must do itself after a shortcut.
	if !strings.Contains(desc["press_keys"], "look at the screen before you type") || !strings.Contains(desc["press_keys"], "use open_url") {
		t.Errorf("press_keys: %q", desc["press_keys"])
	}
	// PROJ-164: when to open a URL with open_url rather than ctrl+l.
	if !strings.Contains(desc["open_url"], "rather than press_keys ctrl+l") || !strings.Contains(desc["open_url"], "full screen") {
		t.Errorf("open_url: %q", desc["open_url"])
	}
	// The fixture's browsers start in Visual mode: the API answers 409.
	call(t, cs, "start_browser", map[string]any{"profile": "google"})
	s, _ := f.m.Live("google")
	for name, args := range pageTools {
		args["session_id"] = s.ID
		res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		text := res.Content[0].(*sdk.TextContent).Text
		if !res.IsError || !strings.Contains(text, "Visual mode") {
			t.Errorf("%s in Visual mode: %v %s", name, res.IsError, text)
		}
	}
}

func TestPageContent(t *testing.T) {
	f := newFixture(t)
	cs := f.connect(f.all, versions[0], nil)
	call(t, cs, "start_browser", map[string]any{"profile": "google"})
	s, _ := f.m.Live("google")
	// Visual mode: the text formats and PDF need CDP; a screenshot doesn't.
	for _, format := range []string{"outline", "markdown", "readability", "pdf"} {
		res, out := call(t, cs, "page_content", map[string]any{"session_id": s.ID, "format": format})
		if !res.IsError || !strings.Contains(out, "Visual mode") {
			t.Errorf("%s in Visual mode: %v %s", format, res.IsError, out)
		}
	}
	res, out := call(t, cs, "page_content", map[string]any{"session_id": s.ID, "format": "screenshot"})
	if res.IsError || !strings.Contains(out, "1152×720") || len(res.Content) != 2 {
		t.Fatalf("screenshot: %s", out)
	}
	if _, ok := res.Content[1].(*sdk.ImageContent); !ok {
		t.Errorf("no image: %T", res.Content[1])
	}
	if res, out := call(t, cs, "page_content", map[string]any{"session_id": s.ID, "format": "html"}); !res.IsError || !strings.Contains(out, "outline, markdown") {
		t.Errorf("format html: %s", out)
	}
}

// page_content's request: outline's max_chars 0 gets through (only the
// URL and title), markdown's means the default; diff and offset go to the
// endpoint, which refuses them with the wrong format (PROJ-167).
func TestPageContentBody(t *testing.T) {
	zero, some := 0, 300
	for _, c := range []struct {
		in   contentArgs
		want string
	}{
		{contentArgs{Format: "outline", MaxChars: &zero}, `{"format":"outline","max_chars":0}`},
		{contentArgs{Format: "outline"}, `{"format":"outline"}`},
		{contentArgs{Format: "outline", MaxChars: &some, Diff: true}, `{"diff":true,"format":"outline","max_chars":300}`},
		{contentArgs{Format: "outline", Offset: 10}, `{"format":"outline","offset":10}`},
		{contentArgs{Format: "markdown", MaxChars: &zero}, `{"format":"markdown"}`},
		{contentArgs{Format: "readability", MaxChars: &some, Offset: 5}, `{"format":"readability","max_chars":300,"offset":5}`},
		{contentArgs{Format: "markdown", Diff: true}, `{"diff":true,"format":"markdown"}`},
		{contentArgs{Format: "outline", Pages: "1", Landscape: true}, `{"format":"outline","landscape":true,"pages":"1"}`},
		{contentArgs{Format: "pdf", MaxChars: &some, Background: true}, `{"background":true,"format":"pdf","max_chars":300}`},
		{contentArgs{Format: "pdf"}, `{"format":"pdf"}`},
	} {
		body, err := contentBody(c.in)
		raw, _ := json.Marshal(body)
		if err != nil || string(raw) != c.want {
			t.Errorf("%+v: %v %s, want %s", c.in, err, raw, c.want)
		}
	}
	if _, err := contentBody(contentArgs{Format: "html"}); err == nil {
		t.Error("format html went through")
	}
	if _, err := contentBody(contentArgs{Format: "screenshot", Diff: true}); err == nil {
		t.Error("screenshot with diff went through")
	}
	if _, err := contentBody(contentArgs{Format: "screenshot"}); err != nil {
		t.Errorf("screenshot: %v", err)
	}
}

// act's MCP steps carry every field the REST step takes, by the same
// name, and a cover_wait_ms of 0 (don't wait) gets through.
func TestActStepsMatchREST(t *testing.T) {
	names := func(v any) []string {
		var out []string
		ty := reflect.TypeOf(v)
		for i := range ty.NumField() {
			out = append(out, strings.Split(ty.Field(i).Tag.Get("json"), ",")[0])
		}
		slices.Sort(out)
		return out
	}
	if m, r := names(stepArgs{}), names(pagetools.Step{}); !slices.Equal(m, r) {
		t.Errorf("MCP step fields %v, REST step fields %v", m, r)
	}
	// So do act's and snapshot's own options (PROJ-114), and wait_for's
	// (PROJ-122), but session_id and call_id (the API's Idempotency-Key
	// header, PROJ-156).
	without := func(v any) []string {
		return slices.DeleteFunc(names(v), func(n string) bool { return n == "session_id" || n == "call_id" })
	}
	if m, r := without(actArgs{}), names(pagetools.ActIn{}); !slices.Equal(m, r) {
		t.Errorf("MCP act fields %v, REST act fields %v", m, r)
	}
	if m, r := without(snapshotArgs{}), names(pagetools.SnapshotIn{}); !slices.Equal(m, r) {
		t.Errorf("MCP snapshot fields %v, REST snapshot fields %v", m, r)
	}
	if m, r := without(waitForArgs{}), names(pagetools.WaitIn{}); !slices.Equal(m, r) {
		t.Errorf("MCP wait_for fields %v, REST wait fields %v", m, r)
	}
	// changes: false gets through, unlike an unset one.
	no := false
	raw, _ := json.Marshal(map[string]any{"steps": nil, "changes": actArgs{Changes: &no}.Changes})
	var in pagetools.ActIn
	if err := json.Unmarshal(raw, &in); err != nil || in.Changes == nil || *in.Changes {
		t.Errorf("changes false became %s", raw)
	}
	raw, _ = json.Marshal(map[string]any{"steps": nil, "changes": actArgs{}.Changes})
	if in = (pagetools.ActIn{}); json.Unmarshal(raw, &in) != nil || in.Changes != nil {
		t.Errorf("unset changes became %s", raw)
	}
	zero := 0
	raw, _ = json.Marshal(stepArgs{Action: "click", Ref: "a1e2", CoverWaitMS: &zero})
	var st pagetools.Step
	if err := json.Unmarshal(raw, &st); err != nil || st.CoverWaitMS == nil || *st.CoverWaitMS != 0 {
		t.Errorf("cover_wait_ms 0 became %s", raw)
	}
}

// TestExtractKeepsTheSchemasOrder: extract's schema reaches the API as the
// agent wrote it, so the answer's fields come in the agent's order.
func TestExtractKeepsTheSchemasOrder(t *testing.T) {
	cs, api := leakyServer(t, true)
	api.mu.Lock()
	api.ok = true
	api.mu.Unlock()
	args := json.RawMessage(`{"session_id": "s1", "schema": {"zeta": "h1", "alpha": ["li", {"b": "a@href", "a": "span"}]}}`)
	if _, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: "extract", Arguments: args}); err != nil {
		t.Fatal(err)
	}
	api.mu.Lock()
	body := api.body
	api.mu.Unlock()
	var sent struct {
		Schema json.RawMessage `json:"schema"`
	}
	if err := json.Unmarshal([]byte(body), &sent); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	compact := strings.Join(strings.Fields(string(sent.Schema)), "")
	if compact != `{"zeta":"h1","alpha":["li",{"b":"a@href","a":"span"}]}` {
		t.Errorf("the API got %s", sent.Schema)
	}
}
