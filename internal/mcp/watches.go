package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/png"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Oni-giri/browser-pier/internal/fence"
)

const (
	// eventWait is how long wait_for_event waits unless asked: it ends
	// inside the 60 s many clients give a call. maxEventWait caps what it
	// may be asked.
	eventWait    = 45 * time.Second
	maxEventWait = 4 * time.Minute
)

// eventTurn is one turn of wait_for_event's wait, after which it reports
// progress, as wait_for_handoff does. Tests shorten it.
var eventTurn = 20 * time.Second

// addWatchTools adds the watches (PROJ-214): the API's routes, with
// regions and screenshots in the screenshot's pixels.
func (s *Server) addWatchTools(srv *sdk.Server) {
	sdk.AddTool(srv, &sdk.Tool{Name: "watch", Description: "Be told when something happens in the browser, instead of looking again and again: set a watch, then call wait_for_event. Kinds: text (the text appears in the page: if it's already there it fires at once, marked initial, and a page, or a frame in it, that reloads can make it fire again when the text comes back. Visual mode sees text in frames; API mode doesn't. Text the page hides from accessibility isn't seen in Visual mode, and can fire it again when it's back, as can text that changes or moves as the page is read. With gone, in API mode only, it fires when the text goes instead: only once the text has been seen and then isn't there any more, in the same page; text in frames never counts. A reload, another page or another tab starts that over, so use url_change for those; if the text isn't seen at first, you get one event marked waiting, which isn't a firing. Visual mode refuses gone, as it can't tell: pages can hide text from accessibility while it's still on the screen. Use text without gone, still, changed or url_change there), changed (more than percent of the region changes), still (the region stays the same for_seconds: a video paused behind a pop-up), url_change, title_change, tabs (one opens or closes), timer (every every_seconds), session (a person takes control or hands back, a handoff opens or ends, the browser is stopping, or couldn't be stopped), " +
		"sound (the browser starts playing sound; sound already playing when it starts looking isn't a start), silent (no sound for for_seconds), chooser_opened (a page's file chooser is open: if one already is, it fires at once; answer it with choose_files), " +
		"download_finished (a download finished; the event names it, and list_files has it), element (an element matching target is visible: role=button[name=\"Save\"] in either mode, text= and >> nth= in API mode too; Visual mode refuses role=generic. With gone, it fires when none is visible). " +
		"snapshot adds the page's elements with refs to the event, as snapshot or visual_snapshot would; webhook also rings the admin's webhook, if they turned that on (the answer says webhook_active), once until you read the event. " +
		"It fires when its condition becomes true, and again only once it has been false. Watches only read the browser, pause while you act and while a person has it, and never act. They belong to you alone, last 6 h at most (renew_watch) and end with the browser; with no wait_for_event for 2 minutes they pause until the next. At most 4 each, 8 on a browser."}, s.watch)
	sdk.AddTool(srv, &sdk.Tool{Name: "wait_for_event", Description: "Wait for your watches' events, oldest first, with their screenshots. Every answer gives a cursor: pass it as after next time, which says you received everything up to it. If an answer is lost, call again with the same after: nothing is lost. Errors give the cursor too, unless after itself is what's wrong. Start with after 0. Call it in a loop."}, s.waitForEvent)
	sdk.AddTool(srv, &sdk.Tool{Name: "list_watches", Description: "List your own watches on a browser, with how often each has fired and when it ends."}, s.listWatches)
	sdk.AddTool(srv, &sdk.Tool{Name: "cancel_watch", Description: "End one of your watches. Events it already queued can still be read."}, s.cancelWatch)
	sdk.AddTool(srv, &sdk.Tool{Name: "renew_watch", Description: "Make one of your watches last longer, counted from now."}, s.renewWatch)
}

type watchRegion struct {
	X      int `json:"x" jsonschema:"the region's left edge, in the last screenshot's pixels"`
	Y      int `json:"y" jsonschema:"the region's top edge"`
	Width  int `json:"width" jsonschema:"the region's width"`
	Height int `json:"height" jsonschema:"the region's height"`
}

type watchArgs struct {
	SessionID string       `json:"session_id" jsonschema:"from start_browser"`
	Kind      string       `json:"kind" jsonschema:"text, changed, still, url_change, title_change, tabs, timer, session, sound, silent, chooser_opened, download_finished or element"`
	Text      string       `json:"text,omitempty" jsonschema:"text: what to look for, ignoring case, up to 200 characters; never a password or other secret"`
	Target    string       `json:"target,omitempty" jsonschema:"element: role=button[name=\"Save\"] (a role, and part of its name); in API mode also text=Save and >> nth=N, as act takes them"`
	Gone      bool         `json:"gone,omitempty" jsonschema:"text, in API mode only: fire when it goes instead, having been seen in the same page; text in frames doesn't count. element: fire when no matching element is visible"`
	Region    *watchRegion `json:"region,omitempty" jsonschema:"what changed and still look at, and what a screenshot shows, in the last screenshot's pixels; default the screen (for changed and still, without its taskbar)"`
	Percent   int          `json:"percent,omitempty" jsonschema:"changed: how much must change, 1 to 99; default 10"`
	For       int          `json:"for_seconds,omitempty" jsonschema:"still: how long it must stay the same; silent: how long without sound"`
	Every     int          `json:"every_seconds,omitempty" jsonschema:"timer: its period; at least 5 with a screenshot"`
	Interval  int          `json:"interval_seconds,omitempty" jsonschema:"how often to look; default 2 (text in Visual mode, and element: 10, at least 5)"`
	Cooldown  *int         `json:"cooldown_seconds,omitempty" jsonschema:"how long after firing it may fire again; default 10"`
	Once      bool         `json:"once,omitempty" jsonschema:"end the watch after its first event"`
	Shot      bool         `json:"screenshot,omitempty" jsonschema:"attach a screenshot, or the region, as it fires; not for session watches"`
	Snapshot  bool         `json:"snapshot,omitempty" jsonschema:"attach the page's elements with refs, as snapshot or visual_snapshot read them, as it fires; not for session watches"`
	Webhook   bool         `json:"webhook,omitempty" jsonschema:"also ring the admin's webhook as it fires, if they turned that on"`
	KeepAlive bool         `json:"keep_alive,omitempty" jsonschema:"keep the browser from stopping as idle while you keep calling wait_for_event, at most 2 h since you last used it"`
	Lifetime  int          `json:"lifetime_seconds,omitempty" jsonschema:"how long it lasts; default and at most 21600 (6 h)"`
}

// watchOut is a watch, as the API answers it.
type watchOut struct {
	ID          string    `json:"id"`
	Kind        string    `json:"kind"`
	Text        string    `json:"text"`
	Target      string    `json:"target"`
	Gone        bool      `json:"gone"`
	EveryS      int       `json:"every_s"`
	ForS        int       `json:"for_s"`
	Percent     int       `json:"percent"`
	ExpiresAt   time.Time `json:"expires_at"`
	Fired       int       `json:"fired"`
	Hibernating bool      `json:"hibernating"`
	TextSeen    *bool     `json:"text_seen"`
	Webhook     *bool     `json:"webhook_active"`
}

// words say a watch on one line: its own condition is the agent's.
func (w watchOut) words() string {
	out := w.ID + ": " + w.Kind
	switch {
	case w.Text != "" && w.Gone:
		out += " gone " + strconv.Quote(w.Text)
	case w.Text != "":
		out += " " + strconv.Quote(w.Text)
	case w.Target != "" && w.Gone:
		out += " gone " + strconv.Quote(w.Target)
	case w.Target != "":
		out += " " + strconv.Quote(w.Target)
	case w.EveryS > 0:
		out += fmt.Sprintf(" every %d s", w.EveryS)
	case w.ForS > 0:
		out += fmt.Sprintf(" for %d s", w.ForS)
	case w.Percent > 0:
		out += fmt.Sprintf(" over %d%%", w.Percent)
	}
	return out
}

func watchesPath(sessionID string) string {
	return "/api/sessions/" + url.PathEscape(sessionID) + "/watches"
}

func (s *Server) watch(ctx context.Context, req *sdk.CallToolRequest, in watchArgs) (*sdk.CallToolResult, any, error) {
	body := map[string]any{"kind": in.Kind}
	for k, v := range map[string]int{"percent": in.Percent, "for_s": in.For, "every_s": in.Every, "interval_s": in.Interval, "lifetime_s": in.Lifetime} {
		if v != 0 {
			body[k] = v
		}
	}
	for k, v := range map[string]bool{"gone": in.Gone, "once": in.Once, "screenshot": in.Shot, "keep_alive": in.KeepAlive,
		"snapshot": in.Snapshot, "webhook": in.Webhook} {
		if v {
			body[k] = v
		}
	}
	if in.Text != "" {
		body["text"] = in.Text
	}
	if in.Target != "" {
		body["target"] = in.Target
	}
	if in.Cooldown != nil {
		body["cooldown_s"] = *in.Cooldown
	}
	if in.Region != nil || in.Shot {
		sc, err := s.sessionScreen(ctx, req.Extra, in.SessionID, "set the watch")
		if err != nil {
			return nil, nil, err
		}
		if r := in.Region; r != nil {
			// As zoom converts one; its screenshots stay at full resolution.
			if r.Width <= 0 || r.Height <= 0 {
				return nil, nil, toolError("give the region a width and a height")
			}
			x, y := sc.ToScreen(r.X, r.Y)
			x2, y2 := sc.Scale(r.X+r.Width, r.Y+r.Height)
			body["region"] = map[string]int{"x": x, "y": y, "w": max(1, x2-x), "h": max(1, y2-y)}
		} else if sw, _ := sc.Size(); sw < sc.W {
			body["width"] = sw // as screenshot scales it
		}
	}
	var w watchOut
	if err := s.callJSON(ctx, req.Extra, "POST", watchesPath(in.SessionID), body, &w); err != nil {
		return nil, nil, err
	}
	bell := ""
	switch {
	case w.Webhook == nil:
	case *w.Webhook:
		bell = " It also rings the admin's webhook, once until you read the event."
	default:
		bell = " The admin hasn't turned on the webhook for watches, so it rings nothing; events come as usual."
	}
	return text("Watch set: %s (until %s). Call wait_for_event with after 0, or the last cursor you were given, to be told when it fires.%s",
		w.words(), w.ExpiresAt.UTC().Format(time.RFC3339), bell), nil, nil
}

// sessionScreen is the size of the screen the session's browser was
// started with, as the API says it. Unlike screenOf, it takes no
// screenshot, which would count as using the browser: setting a watch
// or starting a capture never does. A size that isn't known is never guessed.
func (s *Server) sessionScreen(ctx context.Context, extra *sdk.RequestExtra, id, action string) (screen, error) {
	var out struct {
		Screen struct {
			Width  int `json:"width"`
			Height int `json:"height"`
		} `json:"screen"`
	}
	if err := s.callJSON(ctx, extra, "GET", "/api/sessions/"+url.PathEscape(id), nil, &out); err != nil {
		return screen{}, err
	}
	if out.Screen.Width <= 0 || out.Screen.Height <= 0 {
		return screen{}, toolError("this browser's screen size isn't known (it was started by an older BrowserPier); stop it and start it again, then " + action)
	}
	return screen{W: out.Screen.Width, H: out.Screen.Height}, nil
}

func (s *Server) listWatches(ctx context.Context, req *sdk.CallToolRequest, in sessionArgs) (*sdk.CallToolResult, any, error) {
	var out struct {
		Watches []watchOut `json:"watches"`
	}
	if err := s.callJSON(ctx, req.Extra, "GET", watchesPath(in.SessionID), nil, &out); err != nil {
		return nil, nil, err
	}
	if len(out.Watches) == 0 {
		return text("No watches."), nil, nil
	}
	var b strings.Builder
	for _, w := range out.Watches {
		fmt.Fprintf(&b, "%s; fired %d times; until %s", w.words(), w.Fired, w.ExpiresAt.UTC().Format(time.RFC3339))
		if w.TextSeen != nil && *w.TextSeen {
			b.WriteString("; its text has been seen in this page's own text, outside its frames")
		} else if w.TextSeen != nil {
			b.WriteString("; its text hasn't been seen in this page's own text, outside its frames, yet, so it can't fire")
		}
		if w.Hibernating {
			b.WriteString("; paused until you call wait_for_event")
		}
		b.WriteString("\n")
	}
	return text("%s", strings.TrimSuffix(b.String(), "\n")), nil, nil
}

type watchIDArgs struct {
	SessionID string `json:"session_id" jsonschema:"from start_browser"`
	WatchID   string `json:"watch_id" jsonschema:"from watch or list_watches"`
}

func (s *Server) cancelWatch(ctx context.Context, req *sdk.CallToolRequest, in watchIDArgs) (*sdk.CallToolResult, any, error) {
	if err := s.callJSON(ctx, req.Extra, "DELETE", watchesPath(in.SessionID)+"/"+url.PathEscape(in.WatchID), nil, nil); err != nil {
		return nil, nil, err
	}
	return text("Watch cancelled. Events it queued can still be read."), nil, nil
}

type renewWatchArgs struct {
	watchIDArgs
	Lifetime int `json:"lifetime_seconds,omitempty" jsonschema:"how long it lasts from now; default what it was set for, at most 21600 (6 h)"`
}

func (s *Server) renewWatch(ctx context.Context, req *sdk.CallToolRequest, in renewWatchArgs) (*sdk.CallToolResult, any, error) {
	body := map[string]int{}
	if in.Lifetime != 0 {
		body["lifetime_s"] = in.Lifetime
	}
	var w watchOut
	if err := s.callJSON(ctx, req.Extra, "POST", watchesPath(in.SessionID)+"/"+url.PathEscape(in.WatchID)+"/renew", body, &w); err != nil {
		return nil, nil, err
	}
	return text("Renewed: %s (until %s).", w.words(), w.ExpiresAt.UTC().Format(time.RFC3339)), nil, nil
}

type waitEventArgs struct {
	SessionID string `json:"session_id" jsonschema:"from start_browser"`
	After     int64  `json:"after,omitempty" jsonschema:"the cursor of your last answer; 0 at first"`
	Wait      int    `json:"wait_seconds,omitempty" jsonschema:"how long to wait at most, up to 240; default 45"`
}

// eventOut is an event, as the API answers it.
type eventOut struct {
	Cursor            uint64    `json:"cursor"`
	At                time.Time `json:"at"`
	WatchID           string    `json:"watch_id"`
	Kind              string    `json:"kind"`
	Event             string    `json:"event"`
	What              string    `json:"what"`
	Initial           bool      `json:"initial"`
	Waiting           bool      `json:"waiting"`
	HasScreenshot     bool      `json:"has_screenshot"`
	ScreenshotEvicted bool      `json:"screenshot_evicted"`
	ScreenshotMissing string    `json:"screenshot_missing"`
	ScreenshotRegion  *struct{} `json:"screenshot_region"` // its presence is all that counts
	UnreadDropped     int       `json:"unread_dropped"`
	Files             []string  `json:"files"`
	Snapshot          string    `json:"snapshot"`
	SnapshotMissing   string    `json:"snapshot_missing"`
	SnapshotBusy      bool      `json:"snapshot_skipped_busy"`
}

type eventsOut struct {
	Events       []eventOut `json:"events"`
	Cursor       uint64     `json:"cursor"`
	Dropped      int        `json:"dropped"`
	SessionEnded bool       `json:"session_ended"`
}

// words say an event on one line, in BrowserPier's words and the watch's
// own condition: the API's, never page text.
func (e eventOut) words() string {
	out := fmt.Sprintf("Event %d, %s, ", e.Cursor, e.At.UTC().Format(time.RFC3339))
	if e.WatchID != "" {
		out += "watch " + e.WatchID + ", "
	}
	out += e.Kind
	if e.Event != "" {
		out += " " + e.Event
	}
	out += ": " + e.What
	if e.Initial {
		out += " (initial: it already was when the watch first looked)"
	}
	if e.Waiting {
		out += " (waiting: the watch hasn't fired)"
	}
	if e.UnreadDropped > 0 {
		out += fmt.Sprintf(" (%d unread events were dropped)", e.UnreadDropped)
	}
	switch {
	case e.ScreenshotEvicted:
		out += ". Its screenshot was dropped to make room for newer ones"
	case e.ScreenshotMissing != "":
		out += ". No screenshot: " + e.ScreenshotMissing
	}
	switch {
	case e.SnapshotBusy:
		out += ". No snapshot: skipped, as BrowserPier was reading pages for calls or had just read one; take one yourself"
	case e.SnapshotMissing != "":
		out += ". No snapshot: " + e.SnapshotMissing
	}
	out += "."
	if len(e.Files) > 0 {
		// Page text: the names are fenced.
		out += "\n" + fence.Wrap("downloaded file names", strings.Join(e.Files, "\n"))
	}
	return out
}

// sayCursor ends what an error of wait_for_event says: the cursor to go on
// from, which is the one it was called with, as nothing was read past it.
// If that isn't one (ok is false), it says so and makes none up.
func sayCursor(msg string, after int64, ok bool) string {
	if !ok {
		return msg + ". after isn't a cursor you were given: pass your last answer's, or 0 if you have none."
	}
	return fmt.Sprintf("%s. Nothing was read: call wait_for_event again with after=%d.", msg, after)
}

// waitEventKey is the context key of whether waitForEvent ran, a *bool.
type waitEventKey struct{}

// cursorInErrors adds the cursor to go on from to the errors that
// wait_for_event's arguments get before it runs (they don't fit its
// schema), which it can't say it in itself.
func cursorInErrors(next sdk.MethodHandler) sdk.MethodHandler {
	return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
		call, ok := req.(*sdk.CallToolRequest)
		if !ok || call.Params == nil || call.Params.Name != "wait_for_event" {
			return next(ctx, method, req)
		}
		ran := false
		res, err := next(context.WithValue(ctx, waitEventKey{}, &ran), method, req)
		if r, ok := res.(*sdk.CallToolResult); ok && r != nil && err == nil && r.IsError && !ran && len(r.Content) == 1 {
			if c, ok := r.Content[0].(*sdk.TextContent); ok {
				after, valid := afterIn(call.Params.Arguments)
				c.Text = sayCursor(c.Text, after, valid)
			}
		}
		return res, err
	}
}

// afterIn is the cursor in wait_for_event's arguments, whatever else is
// wrong with them: 0 if there is none. ok is false if it can't be one.
func afterIn(args json.RawMessage) (after int64, ok bool) {
	var in map[string]json.RawMessage
	if len(args) > 0 && json.Unmarshal(args, &in) != nil {
		return 0, false
	}
	v, given := in["after"]
	if !given {
		return 0, true
	}
	if string(v) == "null" || json.Unmarshal(v, &after) != nil || after < 0 {
		return 0, false
	}
	return after, true
}

// waitForEvent long-polls for events in short turns, as waitAndReport
// does for a handoff. Every answer says the cursor to read after next, a
// failure too (cursorInErrors), so no retry loses an event.
func (s *Server) waitForEvent(ctx context.Context, req *sdk.CallToolRequest, in waitEventArgs) (*sdk.CallToolResult, any, error) {
	if ran, ok := ctx.Value(waitEventKey{}).(*bool); ok {
		*ran = true
	}
	failed := func(msg string, cursor bool) error { return toolError(sayCursor(msg, in.After, cursor)) }
	switch {
	case in.After < 0:
		return nil, nil, failed("after: want 0 or more", false)
	case in.Wait < 0:
		return nil, nil, failed("wait_seconds: want 0 or more", true)
	}
	wait := eventWait
	if in.Wait > 0 {
		wait = min(time.Duration(min(in.Wait, int(maxEventWait/time.Second)))*time.Second, maxEventWait)
	}
	deadline := time.Now().Add(wait)
	token := req.Params.GetProgressToken()
	base := "/api/sessions/" + url.PathEscape(in.SessionID) + "/events"
	for turn := 1; ; turn++ {
		step := min(time.Until(deadline), eventTurn)
		secs := 0
		if step > 0 {
			secs = int((step + time.Second - 1) / time.Second) // up: a zero wait would spin
		}
		var out eventsOut
		path := base + "?after=" + strconv.FormatInt(in.After, 10) + "&wait=" + strconv.Itoa(secs)
		r, err := s.call(ctx, req.Extra, http.MethodGet, path, nil)
		switch {
		case err != nil:
			return nil, nil, failed(err.Error(), true)
		case r.status == http.StatusBadRequest: // of the two it was sent, only after can be wrong
			return nil, nil, failed("after: no such cursor here", false)
		case !r.ok():
			return nil, nil, failed(r.errorText(), true)
		}
		if err := json.Unmarshal(r.body, &out); err != nil {
			return nil, nil, failed(err.Error(), true)
		}
		if len(out.Events) > 0 || out.SessionEnded {
			return s.eventsResult(ctx, req.Extra, in.SessionID, out), nil, nil
		}
		if time.Until(deadline) <= 0 || ctx.Err() != nil {
			return text("No events yet (cursor %d). Call wait_for_event again with after=%d.", out.Cursor, out.Cursor), nil, nil
		}
		if token != nil && req.Session != nil {
			_ = req.Session.NotifyProgress(ctx, &sdk.ProgressNotificationParams{ProgressToken: token,
				Progress: float64(turn), Message: "Waiting for an event"})
		}
	}
}

// eventsResult says what came, with each event's screenshot after it.
func (s *Server) eventsResult(ctx context.Context, extra *sdk.RequestExtra, sessionID string, out eventsOut) *sdk.CallToolResult {
	base := "/api/sessions/" + url.PathEscape(sessionID) + "/events"
	res := &sdk.CallToolResult{}
	say := func(msg string) { res.Content = append(res.Content, &sdk.TextContent{Text: msg}) }
	if out.Dropped > 0 {
		say(fmt.Sprintf("%d older events were dropped unread: there were too many. Read them sooner, or set fewer watches or longer intervals.", out.Dropped))
	}
	var sc *screen
	for _, e := range out.Events {
		say(e.words())
		if e.Snapshot != "" {
			say(s.snapshotText(ctx, extra, sessionID, e.Snapshot, &sc))
		}
		if !e.HasScreenshot {
			continue
		}
		r, err := s.call(ctx, extra, http.MethodGet, base+"/"+strconv.FormatUint(e.Cursor, 10)+"/screenshot", nil)
		cfg, perr := png.DecodeConfig(bytes.NewReader(r.body))
		if err != nil || !r.ok() || perr != nil {
			say("Its screenshot isn't there any more.")
			continue
		}
		what := fmt.Sprintf("Its screenshot, %d×%d. Give coordinates in these pixels.", cfg.Width, cfg.Height)
		if e.ScreenshotRegion != nil {
			what = fmt.Sprintf("The region at full resolution, %d×%d. Coordinates for other tools are still in the screenshot's pixels.", cfg.Width, cfg.Height)
		}
		say(what)
		res.Content = append(res.Content, &sdk.ImageContent{Data: r.body, MIMEType: "image/png"})
	}
	switch {
	case out.SessionEnded && len(out.Events) == 0:
		say(fmt.Sprintf("The browser's session has ended: no more events will come (cursor %d).", out.Cursor))
	case out.SessionEnded:
		say(fmt.Sprintf("The browser's session has ended, and no more events will come (cursor %d).", out.Cursor))
	default:
		say(fmt.Sprintf("Cursor %d: call wait_for_event with after=%d to go on; that says you received these. Read the page before acting on it.", out.Cursor, out.Cursor))
	}
	return res
}

// snapshotText is an event's snapshot as MCP gives it: a Visual-mode
// snapshot's points, in screen pixels, put in the screenshot's, as
// visual_snapshot does. The screen's size is read once for all of an
// answer's events (sc), without a screenshot, which would count as use.
func (s *Server) snapshotText(ctx context.Context, extra *sdk.RequestExtra, sessionID, snap string, sc **screen) string {
	if !controlPoint.MatchString(snap) {
		return snap // API mode's have no points
	}
	if *sc == nil {
		got, err := s.sessionScreen(ctx, extra, sessionID, "read the snapshot")
		if err != nil {
			return "Its snapshot's points couldn't be put in the screenshot's pixels: take a visual_snapshot instead."
		}
		*sc = &got
	}
	return controlPoint.ReplaceAllStringFunc(snap, func(l string) string {
		m := controlPoint.FindStringSubmatch(l)
		x, _ := strconv.Atoi(m[2])
		y, _ := strconv.Atoi(m[3])
		x, y = (*sc).FromScreen(x, y)
		return m[1] + " @" + strconv.Itoa(x) + "," + strconv.Itoa(y)
	})
}
