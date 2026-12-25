package cdp

import (
	"context"
	"fmt"
	"math"
)

// maxRawEventListeners caps how many raw DOMDebugger.EventListener entries
// EventListeners scans from one response.
const (
	maxRawEventListeners = 1000
	maxListenerScriptID  = 64
)

// EventListener is one direct DOM event listener's fixed metadata and
// optional 1-based script location. Handler source and remote object
// handles are never decoded.
type EventListener struct {
	Type       string
	UseCapture bool
	Passive    bool
	Once       bool
	ScriptID   string
	Line       int
	Column     int
}

// EventListenersResult is the filtered, bounded direct listener metadata read
// for one DOM node.
type EventListenersResult struct {
	Listeners   []EventListener
	NonStandard int
	Partial     bool
}

// knownEventTypes is the closed set of standard DOM event names returned by
// EventListeners. Returning the map's fixed constant string prevents arbitrary
// page-chosen event names from leaving the browser boundary.
var knownEventTypes = func() map[string]string {
	names := []string{
		// Mouse
		"click", "dblclick", "auxclick", "contextmenu",
		"mousedown", "mouseup", "mousemove", "mouseenter", "mouseleave", "mouseover", "mouseout",
		// Pointer
		"pointerdown", "pointerup", "pointermove", "pointerenter", "pointerleave",
		"pointerover", "pointerout", "pointercancel", "gotpointercapture", "lostpointercapture",
		// Touch
		"touchstart", "touchend", "touchmove", "touchcancel",
		// Keyboard
		"keydown", "keyup", "keypress",
		// Focus
		"focus", "blur", "focusin", "focusout",
		// Form and input
		"input", "beforeinput", "change", "submit", "reset", "invalid", "select", "formdata", "search",
		// Composition
		"compositionstart", "compositionupdate", "compositionend",
		// Clipboard
		"copy", "cut", "paste",
		// Drag and drop
		"drag", "dragstart", "dragend", "dragenter", "dragleave", "dragover", "drop",
		// Wheel and scroll
		"wheel", "scroll", "scrollend",
		// Dialog, popover and details
		"toggle", "beforetoggle", "close", "cancel",
		// Media and load
		"load", "error", "abort", "play", "pause", "playing", "ended",
		"timeupdate", "volumechange", "loadeddata", "loadedmetadata",
		"canplay", "canplaythrough", "seeking", "seeked", "waiting", "stalled", "progress",
		// Animation and transition
		"animationstart", "animationend", "animationiteration", "animationcancel",
		"transitionstart", "transitionrun", "transitionend", "transitioncancel",
		// Selection, fullscreen, resize and shadow DOM
		"selectionchange", "selectstart", "fullscreenchange", "fullscreenerror", "resize", "slotchange",
	}
	m := make(map[string]string, len(names))
	for _, n := range names {
		m[n] = n
	}
	return m
}()

// EventListeners reads direct event listeners on a verified isolated-world
// node handle (objectID) via DOMDebugger.getEventListeners.
//
// It sends depth 1 and pierce true so Chromium reports main-world listeners
// attached to the underlying DOM node even though objectID lives in an
// isolated world. A positive backendNodeID is required, and only listeners
// whose backendNodeId matches backendNodeID are kept so pierced shadow roots,
// descendants, and non-Node targets (where CDP omits backendNodeId) never
// enter direct scope. Handler source and remote object handles are never
// decoded.
func (t *Target) EventListeners(ctx context.Context, objectID string, backendNodeID int64) (EventListenersResult, error) {
	if t == nil || t.c == nil || objectID == "" || backendNodeID <= 0 {
		return EventListenersResult{}, fmt.Errorf("cdp: %w: %w: invalid event listener target", ErrNotSent, ErrNotAllowed)
	}
	t.c.mu.Lock()
	trusted := t.c.trusted[objKey{t.SessionID, objectID}]
	t.c.mu.Unlock()
	if !trusted {
		return EventListenersResult{}, fmt.Errorf("cdp: %w: %w: DOMDebugger.getEventListeners on an object not from a verified isolated world", ErrNotSent, ErrNotAllowed)
	}
	var r struct {
		Listeners []struct {
			Type          string `json:"type"`
			UseCapture    bool   `json:"useCapture"`
			Passive       bool   `json:"passive"`
			Once          bool   `json:"once"`
			ScriptID      string `json:"scriptId"`
			LineNumber    *int   `json:"lineNumber"`
			ColumnNumber  *int   `json:"columnNumber"`
			BackendNodeID int64  `json:"backendNodeId"`
		} `json:"listeners"`
	}
	if err := t.Call(ctx, "DOMDebugger.getEventListeners", map[string]any{
		"objectId": objectID,
		"depth":    1,
		"pierce":   true,
	}, &r); err != nil {
		return EventListenersResult{}, WorldGone(err)
	}
	res := EventListenersResult{}
	limit := len(r.Listeners)
	if limit > maxRawEventListeners {
		limit = maxRawEventListeners
		res.Partial = true
	}
	for _, l := range r.Listeners[:limit] {
		if l.Type == "" {
			continue
		}
		if l.BackendNodeID != backendNodeID {
			continue
		}
		name, ok := knownEventTypes[l.Type]
		if !ok {
			res.NonStandard++
			continue
		}
		var line, col int
		if l.LineNumber != nil && *l.LineNumber >= 0 && *l.LineNumber < math.MaxInt {
			line = *l.LineNumber + 1
		}
		if l.ColumnNumber != nil && *l.ColumnNumber >= 0 && *l.ColumnNumber < math.MaxInt {
			col = *l.ColumnNumber + 1
		}
		scriptID := l.ScriptID
		if len(scriptID) > maxListenerScriptID {
			scriptID = ""
		}
		res.Listeners = append(res.Listeners, EventListener{
			Type:       name,
			UseCapture: l.UseCapture,
			Passive:    l.Passive,
			Once:       l.Once,
			ScriptID:   scriptID,
			Line:       line,
			Column:     col,
		})
	}
	return res, nil
}
