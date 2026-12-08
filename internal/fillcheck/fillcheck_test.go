package fillcheck

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
)

// browser fakes a browser whose pages answer with states, by target ID; a
// page missing from states never answers its read, as one blocked by a
// dialog.
func browser(t *testing.T, states map[string]map[string]any) (*cdptest.Browser, string) {
	t.Helper()
	b := cdptest.New(func(m cdptest.Message) (any, error) {
		target := strings.TrimPrefix(m.SessionID, "S-")
		switch m.Method {
		case "Target.getTargets":
			return map[string]any{"targetInfos": []map[string]any{
				{"targetId": "omnibox", "type": "browser_ui", "url": "chrome://omnibox-popup.top-chrome/"},
				{"targetId": "tab1", "type": "page", "url": "https://a.example/login"},
				{"targetId": "w", "type": "worker", "url": ""},
				{"targetId": "tab2", "type": "page", "url": "https://b.example/", "openerId": "tab1"},
			}}, nil
		case "Target.attachToTarget":
			var p struct{ TargetID string }
			_ = json.Unmarshal(m.Params, &p)
			return map[string]any{"sessionId": "S-" + p.TargetID}, nil
		case "Page.getFrameTree":
			return map[string]any{"frameTree": map[string]any{"frame": map[string]any{"id": "F-" + target, "loaderId": "L"}}}, nil
		case "Page.createIsolatedWorld":
			return map[string]any{"executionContextId": 7}, nil
		case "Runtime.evaluate":
			return map[string]any{"result": map[string]any{"type": "object", "objectId": "g-" + target}}, nil
		case "Runtime.callFunctionOn":
			s, ok := states[target]
			if !ok {
				return nil, cdptest.NoReply
			}
			var p struct{ FunctionDeclaration string }
			_ = json.Unmarshal(m.Params, &p)
			if strings.Contains(p.FunctionDeclaration, ").active") {
				return map[string]any{"result": map[string]any{"type": "object", "value": s["active"]}}, nil
			}
			return map[string]any{"result": map[string]any{"type": "object", "value": s}}, nil
		}
		return map[string]any{}, nil
	})
	return b, cdptest.Serve(t, b.Handler(nil))
}

var field = map[string]any{"tag": "input", "type": "password", "autocomplete": "current-password", "editable": true}

func TestReadSendsOnlyItsListAndDetaches(t *testing.T) {
	pageTimeout = 300 * time.Millisecond
	t.Cleanup(func() { pageTimeout = 3 * time.Second })
	b, sock := browser(t, map[string]map[string]any{
		"tab1": {"doc": "https://a.example/login", "visible": true, "focused": true, "active": field},
	})
	pages, err := Read(context.Background(), sock)
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 2 {
		t.Fatalf("read %+v, want the two pages only", pages)
	}
	if p := pages[0]; p.TargetID != "tab1" || !p.Focused || !p.Visible || p.DocURL != "https://a.example/login" || p.Active.Type != "password" || !p.Active.Editable || p.Err != "" {
		t.Errorf("tab1: %+v", p)
	}
	if p := pages[1]; p.TargetID != "tab2" || p.OpenerID != "tab1" || p.Err == "" {
		t.Errorf("tab2, which never answers: %+v", p)
	}
	attached, detached := 0, 0
	for _, m := range b.Received() {
		if strings.HasSuffix(m.Method, ".enable") || !readList.Allows(m.Method) {
			t.Errorf("sent %s", m.Method)
		}
		switch m.Method {
		case "Target.attachToTarget":
			attached++
			if !strings.Contains(string(m.Params), `"flatten":true`) {
				t.Errorf("attached without flatten: %s", m.Params)
			}
		case "Target.detachFromTarget":
			detached++
		}
	}
	if attached != 2 || detached != 2 {
		t.Errorf("attached %d times, detached %d", attached, detached)
	}
	select {
	case <-b.Closed():
	case <-time.After(5 * time.Second):
		t.Error("the connection stayed open")
	}
}

func TestKeyboard(t *testing.T) {
	tab := func(id string, focused, visible bool) Page {
		return Page{TargetID: id, URL: "https://" + id, Focused: focused, Visible: visible}
	}
	for _, c := range []struct {
		name  string
		pages []Page
		want  string
		err   error
	}{
		{"the front tab", []Page{tab("a", false, false), tab("b", true, true)}, "b", nil},
		// ctrl+l, the suggestions, a permission prompt, a sign-in dialog.
		{"the browser has it", []Page{tab("a", false, true), tab("b", false, false)}, "", ErrNoKeyboard},
		{"focused but hidden", []Page{tab("a", true, false)}, "", ErrNoKeyboard},
		{"a page unread", []Page{tab("a", true, true), {TargetID: "b", Err: "context deadline exceeded"}}, "", ErrUnread},
		{"no pages", nil, "", ErrNoKeyboard},
	} {
		p, err := Keyboard(c.pages)
		if p.TargetID != c.want || !errors.Is(err, c.err) {
			t.Errorf("%s: %q %v, want %q %v", c.name, p.TargetID, err, c.want, c.err)
		}
	}
	if _, err := Keyboard([]Page{tab("a", true, true), tab("b", true, true)}); err == nil {
		t.Error("two pages with the keyboard: no error")
	}
}

func TestInsert(t *testing.T) {
	b, sock := browser(t, map[string]map[string]any{
		"tab1": {"active": field},
		"tab2": {"active": map[string]any{"tag": "button", "editable": false}},
	})
	if err := Insert(context.Background(), sock, "tab2", "secret"); !errors.Is(err, ErrNotEditable) {
		t.Errorf("into a button: %v", err)
	}
	if slices.Contains(b.Methods(), "Input.insertText") || slices.Contains(b.Methods(), "Input.dispatchKeyEvent") {
		t.Errorf("sent input to a button: %v", b.Methods())
	}
	b.Reset()
	if err := Insert(context.Background(), sock, "tab1", "s3cr3t é"); err != nil {
		t.Fatal(err)
	}
	var input []string
	for _, m := range b.Received() {
		if strings.HasSuffix(m.Method, ".enable") || !insertList.Allows(m.Method) {
			t.Errorf("sent %s", m.Method)
		}
		if strings.HasPrefix(m.Method, "Input.") {
			input = append(input, m.Method+" "+string(m.Params))
		}
	}
	if len(input) != 3 || !strings.Contains(input[0], `"commands":["selectAll"]`) || !strings.Contains(input[0], `"type":"rawKeyDown"`) ||
		!strings.Contains(input[1], `"type":"keyUp"`) || input[2] != `Input.insertText {"text":"s3cr3t é"}` {
		t.Errorf("input sent: %q", input)
	}
	if readList.Allows("Input.insertText") || readList.Allows("Input.dispatchKeyEvent") {
		t.Error("the read-only list allows input")
	}
}
