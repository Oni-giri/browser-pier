//go:build docker

package mcp

import (
	"strings"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/browsertest"
)

// TestWatchPausedVideoOverMCP is TestWatchPausedVideo (internal/api) with
// only MCP's tools, in Visual mode (PROJ-214): each pop-up that stops the
// picture gives one event from wait_for_event, with the region's picture,
// read on from the cursor each answer gives; a click on its button by ref
// sets the picture going again, and the watch is armed again.
func TestWatchPausedVideoOverMCP(t *testing.T) {
	e := newPageEnv(t, "mw")
	v := browsertest.NewVideo(t, e.host)
	if res, out := call(t, e.cs, "start_browser", map[string]any{"profile": e.name, "mode": "visual"}); res.IsError {
		t.Fatal(out)
	}
	s, ok := e.m.Live(e.name)
	if !ok {
		t.Fatal("no browser")
	}
	if res, out := call(t, e.cs, "open_url", map[string]any{"session_id": s.ID, "url": v.URL + "/video"}); res.IsError {
		t.Fatal(out)
	}
	// In the pixels of a 1152×720 screenshot of the 1440×900 screen.
	res, out := call(t, e.cs, "watch", map[string]any{"session_id": s.ID, "kind": "still", "for_seconds": 3, "cooldown_seconds": 0,
		"screenshot": true, "keep_alive": true, "region": map[string]any{"x": 160, "y": 160, "width": 512, "height": 320}})
	if res.IsError {
		t.Fatal(out)
	}
	var after int64
	did := ""
	for round := range 2 {
		res, out := call(t, e.cs, "wait_for_event", map[string]any{"session_id": s.ID, "after": after, "wait_seconds": 45})
		did += "paused"
		if res.IsError || strings.Count(out, "Event ") != 1 || !strings.Contains(out, "hasn't changed for 3 s") || v.Did() != did {
			t.Fatalf("round %d: %s; the page did %q", round, out, v.Did())
		}
		// The region, at full resolution: 640×400 screen pixels.
		if got := images(t, res); len(got) != 1 || got[0] != [2]int{640, 400} || !strings.Contains(out, "The region at full resolution, 640×400.") {
			t.Errorf("round %d: pictures %v: %s", round, got, out)
		}
		m := cursorIn.FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("round %d: no cursor to go on from: %s", round, out)
		}
		after = 0
		for _, c := range m[1] {
			after = after*10 + int64(c-'0')
		}
		if res, out := call(t, e.cs, "wait_for_event", map[string]any{"session_id": s.ID, "after": after, "wait_seconds": 3}); res.IsError || !strings.HasPrefix(out, "No events yet") {
			t.Errorf("round %d: told again while the pop-up shows: %s", round, out)
		}
		_, snap := call(t, e.cs, "visual_snapshot", map[string]any{"session_id": s.ID})
		ref := ""
		for _, l := range strings.Split(snap, "\n") {
			if strings.Contains(l, `button "Continue"`) {
				ref, _, _ = strings.Cut(l, " ")
			}
		}
		if ref == "" {
			t.Fatalf("round %d: no Continue button:\n%s", round, snap)
		}
		if res, out := call(t, e.cs, "click", map[string]any{"session_id": s.ID, "ref": ref}); res.IsError {
			t.Fatal(out)
		}
		did += " resumed"
		v.WaitDid(t, did)
		did += " "
	}
}
