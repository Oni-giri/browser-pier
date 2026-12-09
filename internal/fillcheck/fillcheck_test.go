package fillcheck

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
	"github.com/Oni-giri/browser-pier/internal/fence"
)

// browser fakes a browser whose pages answer with states (see pages).
func browser(t *testing.T, states map[string]map[string]any) (*cdptest.Browser, string) {
	t.Helper()
	b := cdptest.New(pages(states))
	return b, cdptest.Serve(t, b.Handler(nil))
}

// pages answers for a browser whose pages answer with states, by target
// ID; a page missing from states never answers its read, as one blocked
// by a dialog.
func pages(states map[string]map[string]any) cdptest.Handler {
	return func(m cdptest.Message) (any, error) {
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
	}
}

// failing answers method with an error and the rest with next.
func failing(next cdptest.Handler, method string) cdptest.Handler {
	return func(m cdptest.Message) (any, error) {
		if m.Method == method {
			return nil, cdptest.Error{Message: "boom"}
		}
		return next(m)
	}
}

// cancelling cancels the caller's context when method arrives and leaves
// it unanswered.
func cancelling(next cdptest.Handler, method string, cancel context.CancelFunc) cdptest.Handler {
	return func(m cdptest.Message) (any, error) {
		if m.Method == method {
			cancel()
			return nil, cdptest.NoReply
		}
		return next(m)
	}
}

// clean checks that the call closed its connection and detached every
// session it attached, and returns the input methods it sent.
func clean(t *testing.T, b *cdptest.Browser) []string {
	t.Helper()
	select {
	case <-b.Closed():
	case <-time.After(5 * time.Second):
		t.Error("the connection stayed open")
	}
	attached, detached := 0, 0
	var input []string
	for _, m := range b.Received() {
		switch {
		case m.Method == "Target.attachToTarget":
			attached++
		case m.Method == "Target.detachFromTarget":
			detached++
		case strings.HasPrefix(m.Method, "Input."):
			input = append(input, m.Method+" "+string(m.Params))
		}
	}
	if attached != detached {
		t.Errorf("attached %d times, detached %d", attached, detached)
	}
	b.Reset()
	return input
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
	clean(t, b)
}

func TestReadDetachesOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b, sock := browser(t, nil)
	b.SetHandler(cancelling(pages(nil), "Runtime.callFunctionOn", cancel))
	got, err := Read(ctx, sock)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range got {
		if p.Err == "" {
			t.Errorf("%s read after the cancel", p.TargetID)
		}
	}
	clean(t, b)
}

func TestAttachWorldDetachesOnError(t *testing.T) {
	for _, method := range []string{"Page.getFrameTree", "Page.createIsolatedWorld"} {
		b, sock := browser(t, nil)
		b.SetHandler(failing(pages(map[string]map[string]any{"tab1": {"active": field}}), method))
		if err := Insert(context.Background(), sock, "tab1", "secret"); err == nil {
			t.Errorf("%s failed: no error", method)
		}
		if in := clean(t, b); len(in) != 0 {
			t.Errorf("%s failed: sent input %q", method, in)
		}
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
		{"a page unread", []Page{tab("a", true, true), {TargetID: "b", URL: "https://b/?token=t0k", Err: "context deadline exceeded"}}, "", ErrUnread},
		{"no pages", nil, "", ErrNoKeyboard},
	} {
		p, err := Keyboard(c.pages)
		if p.TargetID != c.want || !errors.Is(err, c.err) {
			t.Errorf("%s: %q %v, want %q %v", c.name, p.TargetID, err, c.want, c.err)
		}
		if err != nil && strings.Contains(err.Error(), "t0k") {
			t.Errorf("%s: the page's URL is in the error: %v", c.name, err)
		}
	}
	if _, err := Keyboard([]Page{tab("a", true, true), tab("b", true, true)}); err == nil {
		t.Error("two pages with the keyboard: no error")
	}
}

func TestInsert(t *testing.T) {
	b, sock := browser(t, map[string]map[string]any{
		"tab1": {"active": field},
		"tab2": {"active": map[string]any{"tag": "x-evil-t0k", "editable": false}},
	})
	err := Insert(context.Background(), sock, "tab2", "secret")
	if !errors.Is(err, ErrNotEditable) || strings.Contains(err.Error(), "t0k") {
		t.Errorf("into a custom element: %v", err)
	}
	if in := clean(t, b); len(in) != 0 {
		t.Errorf("sent input to a custom element: %q", in)
	}
	for _, text := range []string{"", "a\nb", "a\r"} {
		if err := Insert(context.Background(), sock, "tab1", text); !errors.Is(err, ErrBadText) {
			t.Errorf("Insert(%q): %v", text, err)
		}
	}
	if b.Dials() != 1 {
		t.Errorf("dialled for bad text: %d dials", b.Dials())
	}
	if err := Insert(context.Background(), sock, "tab1", "s3cr3t é"); err != nil {
		t.Fatal(err)
	}
	for _, m := range b.Received() {
		if strings.HasSuffix(m.Method, ".enable") || !insertList.Allows(m.Method) {
			t.Errorf("sent %s", m.Method)
		}
	}
	input := clean(t, b)
	if len(input) != 3 || !strings.Contains(input[0], `"commands":["selectAll"]`) || !strings.Contains(input[0], `"type":"rawKeyDown"`) ||
		!strings.Contains(input[1], `"type":"keyUp"`) || input[2] != `Input.insertText {"text":"s3cr3t é"}` {
		t.Errorf("input sent: %q", input)
	}
	if readList.Allows("Input.insertText") || readList.Allows("Input.dispatchKeyEvent") {
		t.Error("the read-only list allows input")
	}
}

// A cancel once the key-down went out still releases the key.
func TestInsertReleasesOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b, sock := browser(t, nil)
	b.SetHandler(func(m cdptest.Message) (any, error) {
		if m.Method == "Input.dispatchKeyEvent" && strings.Contains(string(m.Params), "rawKeyDown") {
			cancel()
			return nil, cdptest.NoReply
		}
		return pages(map[string]map[string]any{"tab1": {"active": field}})(m)
	})
	if err := Insert(ctx, sock, "tab1", "secret"); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
	input := clean(t, b)
	if len(input) != 2 || !strings.Contains(input[0], `"rawKeyDown"`) || !strings.Contains(input[1], `"keyUp"`) {
		t.Errorf("input sent: %q", input)
	}
}

func TestPick(t *testing.T) {
	tab := func(id string, focused, visible bool) Page {
		return Page{TargetID: id, Focused: focused, Visible: visible}
	}
	for _, c := range []struct {
		name   string
		pages  []Page
		visual bool
		want   string
		err    error
	}{
		{"visual: the page with the keyboard", []Page{tab("a", false, true), tab("b", true, true)}, true, "b", nil},
		{"visual: the address bar has it", []Page{tab("a", false, true)}, true, "", ErrNoKeyboard},
		// hasFocus means nothing in API mode: the visible tab is the one.
		{"api: the visible tab", []Page{tab("a", false, true), tab("b", true, false)}, false, "a", nil},
		{"api: two visible tabs", []Page{tab("a", false, true), tab("b", false, true)}, false, "", ErrNoTab},
		{"api: none visible", []Page{tab("a", true, false)}, false, "", ErrNoTab},
		{"api: a page unread", []Page{tab("a", false, true), {TargetID: "b", Err: "deadline"}}, false, "", ErrUnread},
	} {
		p, err := Pick(c.pages, c.visual)
		if p.TargetID != c.want || !errors.Is(err, c.err) {
			t.Errorf("%s: %q %v, want %q %v", c.name, p.TargetID, err, c.want, c.err)
		}
	}
}

func TestReadSeesTheFieldNeverItsValue(t *testing.T) {
	active := map[string]any{"tag": "input", "type": "password", "autocomplete": "current-password", "editable": true,
		"name": "pw", "id": "password", "label": "Password", "placeholder": "", "max_length": -1, "rendered": true,
		"form_origin": "https://a.example", "value_length": 3}
	b, sock := browser(t, map[string]map[string]any{
		"tab1": {"doc": "https://a.example/login", "origin": "https://a.example", "path": "/login", "visible": true, "focused": true, "active": active},
		"tab2": {"doc": "about:blank", "origin": "null", "visible": false, "active": map[string]any{"tag": "body", "max_length": -1}},
	})
	pages, err := Read(context.Background(), sock)
	if err != nil {
		t.Fatal(err)
	}
	p := pages[0]
	if p.Origin != "https://a.example" || p.Path != "/login" || p.Active.FormOrigin != "https://a.example" || p.Active.ValueLength != 3 ||
		p.Active.Label != "Password" || !p.Active.Rendered || p.Active.MaxLength != -1 {
		t.Errorf("tab1: %+v", p)
	}
	if got := fence.ClassifyCredentialField(p.Active.Field()); got != fence.CredentialPassword {
		t.Errorf("classified %q", got)
	}
	if pages[1].Origin != "null" {
		t.Errorf("tab2: %+v", pages[1])
	}
	for _, m := range b.Received() {
		if m.Method == "Runtime.callFunctionOn" && !strings.Contains(string(m.Params), "value.length") {
			t.Errorf("a read without the value's length: %s", m.Params)
		}
	}
	clean(t, b)
	// The scripts read a value's length and type only.
	for i := strings.Index(activeElement, ".value"); i >= 0; {
		rest := activeElement[i+len(".value"):]
		if !strings.HasPrefix(rest, ".length") && !strings.HasPrefix(rest, " === 'string'") && !strings.HasPrefix(rest, "_length") {
			t.Errorf("the script reads a value: …%s", activeElement[max(0, i-20):min(len(activeElement), i+30)])
		}
		next := strings.Index(rest, ".value")
		if next < 0 {
			break
		}
		i += len(".value") + next
	}
}

func TestCheckAfter(t *testing.T) {
	b, sock := browser(t, map[string]map[string]any{
		"tab1": {"origin": "https://a.example", "doc": "https://a.example/login", "active": map[string]any{"editable": true, "value_length": 12}},
	})
	got, err := CheckAfter(context.Background(), sock, "tab1")
	if err != nil || got != (After{Origin: "https://a.example", URL: "https://a.example/login", Editable: true, ValueLength: 12}) {
		t.Fatalf("CheckAfter = %+v, %v", got, err)
	}
	for _, m := range b.Received() {
		if strings.HasSuffix(m.Method, ".enable") || !readList.Allows(m.Method) || m.Method == "Target.getTargets" {
			t.Errorf("sent %s", m.Method)
		}
	}
	if in := clean(t, b); len(in) != 0 {
		t.Errorf("sent input: %q", in)
	}

	// A page that never answers (a dialog) fails within the timeout and
	// still detaches.
	pageTimeout = 200 * time.Millisecond
	t.Cleanup(func() { pageTimeout = 2 * time.Second })
	b, sock = browser(t, nil)
	if _, err := CheckAfter(context.Background(), sock, "tab1"); err == nil {
		t.Error("an unanswered read: no error")
	}
	clean(t, b)
}
