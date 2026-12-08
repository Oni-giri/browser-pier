// Package fillcheck finds the page that has the keyboard, the check a
// credential fill makes before it types anything, and, in API mode, puts
// text into a page's focused field.
//
// It is quiet as the page tools are (images/chromium/ANTI-BOT.md): one
// short-lived browser-level connection per call through the control
// socket, no domain ever enabled, scripts only in an isolated world, and
// every session detached before it returns. Read sends only
// Target.getTargets, Target.attachToTarget (flat), Page.getFrameTree,
// Page.createIsolatedWorld, Runtime.evaluate (the world's bootstrap),
// Runtime.callFunctionOn (in that world) and Target.detachFromTarget.
// Insert drops Target.getTargets and adds Input.dispatchKeyEvent and
// Input.insertText, on a list of its own, so a read can never send input.
//
// Why the page's own view, and not X: in Visual mode, the address bar
// (ctrl+l), its suggestions, a permission prompt and an HTTP sign-in
// dialog are all drawn inside the browser's one X window, which keeps
// the X input focus throughout; only document.hasFocus() in the page
// changes. A window.open pop-up is a window of its own, and the page in
// it is the one with focus. Measured on Chromium 156 (2026-12-08).
package fillcheck

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Oni-giri/browser-pier/internal/cdp"
)

var readList = cdp.NewAllowList("fill check",
	"Target.getTargets", "Target.attachToTarget", "Target.detachFromTarget",
	"Page.getFrameTree", "Page.createIsolatedWorld", "Runtime.evaluate", "Runtime.callFunctionOn")

var insertList = cdp.NewAllowList("fill insert",
	"Target.attachToTarget", "Target.detachFromTarget",
	"Page.getFrameTree", "Page.createIsolatedWorld", "Runtime.evaluate", "Runtime.callFunctionOn",
	"Input.dispatchKeyEvent", "Input.insertText")

// pageTimeout bounds the read of one page: a page blocked by a
// JavaScript dialog never answers (see internal/cdp). A variable for tests.
var pageTimeout = 3 * time.Second

// Page is what Read saw of one tab or pop-up.
type Page struct {
	TargetID string `json:"target_id"`
	// URL is the target's, from Target.getTargets; DocURL the document's
	// own location (chrome-error://chromewebdata/ under an HTTP sign-in
	// dialog, while the target's URL is the address asked for).
	URL      string `json:"url"`
	DocURL   string `json:"doc_url"`
	OpenerID string `json:"opener_id,omitempty"`
	// Visible is document.visibilityState == "visible"; Focused is
	// document.hasFocus(), true only while the page has the keyboard.
	Visible bool `json:"visible"`
	Focused bool `json:"focused"`
	// Active is the document's focused element. It stays on a field when
	// the keyboard goes to the address bar, so only Focused says where
	// keys go.
	Active Element `json:"active"`
	// Err is why the page couldn't be read ("" if it was).
	Err string `json:"error,omitempty"`
}

// Element describes a focused element.
type Element struct {
	Tag          string `json:"tag"`
	Type         string `json:"type,omitempty"`
	Autocomplete string `json:"autocomplete,omitempty"`
	// Editable: a text input, a textarea or contenteditable, enabled and
	// writable.
	Editable bool `json:"editable"`
}

// pageState is read in the isolated world: the page's own functions,
// which the page's scripts can't wrap there. Only the input types that
// take typed text count, so a date, a time or a type added later fails
// closed; str keeps an SVG element's non-string type from breaking the
// result. document.activeElement stops at an <iframe> on purpose and
// doesn't enter open shadow roots yet (phase 2): both read as not a text
// field.
const pageState = `(() => {
  const a = document.activeElement;
  const str = v => typeof v === 'string' ? v : '';
  const textInput = a instanceof HTMLInputElement && ['text', 'password', 'email', 'tel', 'search', 'url', 'number'].includes(a.type);
  const editable = !!a && !a.disabled && !a.readOnly && (textInput || a instanceof HTMLTextAreaElement || a.isContentEditable === true);
  return {doc: location.href, visible: document.visibilityState === 'visible', focused: document.hasFocus(),
    active: {tag: a ? str(a.tagName).toLowerCase() : '', type: a ? str(a.type) : '', autocomplete: a ? str(a.autocomplete) : '', editable}};
})()`

// Read reads every page of the browser whose control socket is sock.
// A page that can't be read is listed with Err set.
func Read(ctx context.Context, sock string) ([]Page, error) {
	c, err := cdp.Dial(ctx, sock, readList, cdp.Options{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Close() }()
	var r struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
			URL      string `json:"url"`
			OpenerID string `json:"openerId"`
		} `json:"targetInfos"`
	}
	if err := c.Call(ctx, "", "Target.getTargets", nil, &r); err != nil {
		return nil, err
	}
	var pages []Page
	for _, ti := range r.TargetInfos {
		if ti.Type != "page" {
			continue // browser_ui (the address bar's suggestions), workers…
		}
		p := Page{TargetID: ti.TargetID, URL: ti.URL, OpenerID: ti.OpenerID}
		if err := readPage(ctx, c, &p); err != nil {
			p.Err = err.Error()
		}
		pages = append(pages, p)
	}
	return pages, nil
}

func readPage(ctx context.Context, c *cdp.Conn, p *Page) error {
	ctx, cancel := context.WithTimeout(ctx, pageTimeout)
	defer cancel()
	t, world, err := attachWorld(ctx, c, p.TargetID)
	if err != nil {
		return err
	}
	defer t.Detach()
	var s struct {
		Doc     string  `json:"doc"`
		Visible bool    `json:"visible"`
		Focused bool    `json:"focused"`
		Active  Element `json:"active"`
	}
	if err := t.Eval(ctx, world, pageState, &s); err != nil {
		return err
	}
	p.DocURL, p.Visible, p.Focused, p.Active = s.Doc, s.Visible, s.Focused, s.Active
	return nil
}

// attachWorld attaches to a target and makes an isolated world in its
// main frame's document. The caller detaches.
func attachWorld(ctx context.Context, c *cdp.Conn, targetID string) (*cdp.Target, int64, error) {
	t, err := c.Attach(ctx, targetID)
	if err != nil {
		return nil, 0, err
	}
	var ft struct {
		FrameTree struct {
			Frame struct {
				ID string `json:"id"`
			} `json:"frame"`
		} `json:"frameTree"`
	}
	if err := t.Call(ctx, "Page.getFrameTree", nil, &ft); err != nil {
		t.Detach()
		return nil, 0, err
	}
	world, err := t.IsolatedWorld(ctx, ft.FrameTree.Frame.ID)
	if err != nil {
		t.Detach()
		return nil, 0, err
	}
	return t, world, nil
}

var (
	// ErrNoKeyboard: no page has the keyboard. In Visual mode the address
	// bar, its suggestions, a permission prompt or a sign-in dialog has it.
	ErrNoKeyboard = errors.New("no page has the keyboard")
	// ErrUnread: a page couldn't be read, so where keys go is unknown (a
	// JavaScript dialog, which takes the keyboard, blocks its page).
	ErrUnread = errors.New("a page couldn't be read")
)

// Keyboard picks the page that has the keyboard from what Read saw: the
// one page both focused and visible. Unless every page was read, it
// refuses: a page that doesn't answer may have a dialog open.
//
// It is Visual mode's check, for keys typed through X. A fill also needs
// the page's focused element to be a text field (Page.Active): when a
// pop-up closes, its opener gets the keyboard back on the button that
// opened it. In API mode it means nothing: after Page.navigate no page
// has focus, and CDP input gives a page focus of its own (a tab that
// received Input.dispatchKeyEvent still says it has focus when hidden)
// while the browser's keyboard stays in the address bar; there the tab
// is the visible one, and Insert types into it.
func Keyboard(pages []Page) (Page, error) {
	var found []Page
	for _, p := range pages {
		if p.Err != "" {
			return Page{}, fmt.Errorf("%w: target %s: %s", ErrUnread, p.TargetID, p.Err)
		}
		if p.Focused && p.Visible {
			found = append(found, p)
		}
	}
	switch len(found) {
	case 0:
		return Page{}, ErrNoKeyboard
	case 1:
		return found[0], nil
	}
	return Page{}, fmt.Errorf("%d pages say they have the keyboard", len(found))
}

var (
	// ErrNotEditable: the page's focused element isn't a text field. It
	// never names the element: the tag is the page's to choose.
	ErrNotEditable = errors.New("the focused element isn't a text field")
	// ErrBadText: Insert was given no text, or a line break, which could
	// submit the form.
	ErrBadText = errors.New("the text is empty or has a line break")
)

// Insert replaces the text of the focused field of an API-mode page
// (targetID) with text: the selectAll editing command, then
// Input.insertText, as the page tools' fill does. CDP input goes to the
// page whatever has the browser's keyboard, the address bar included.
// The field must already have the page's focus.
func Insert(ctx context.Context, sock, targetID, text string) error {
	if text == "" || strings.ContainsAny(text, "\r\n") {
		return ErrBadText
	}
	c, err := cdp.Dial(ctx, sock, insertList, cdp.Options{})
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	t, world, err := attachWorld(ctx, c, targetID)
	if err != nil {
		return err
	}
	defer t.Detach()
	var active Element
	if err := t.Eval(ctx, world, `(`+pageState+`).active`, &active); err != nil {
		return err
	}
	if !active.Editable {
		return ErrNotEditable
	}
	if err := selectAll(ctx, t); err != nil {
		return err
	}
	return t.Call(ctx, "Input.insertText", map[string]any{"text": text}, nil)
}

// releaseTimeout bounds the key-up, which a cancel doesn't cut short.
const releaseTimeout = 2 * time.Second

// selectAll presses ctrl+a with the selectAll editing command. Once the
// key-down may have gone out, even if its answer never came, the key-up
// follows on a context of its own, so a cancel never leaves a key down.
func selectAll(ctx context.Context, t *cdp.Target) error {
	key := func(typ string) map[string]any {
		const ctrl = 2
		return map[string]any{"type": typ, "key": "a", "code": "KeyA", "windowsVirtualKeyCode": 65, "modifiers": ctrl}
	}
	down := key("rawKeyDown")
	down["commands"] = []string{"selectAll"}
	err := t.Call(ctx, "Input.dispatchKeyEvent", down, nil)
	if errors.Is(err, cdp.ErrNotSent) {
		return err
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	if uerr := t.Call(rctx, "Input.dispatchKeyEvent", key("keyUp"), nil); err == nil {
		err = uerr
	}
	return err
}
