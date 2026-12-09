package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/handoff"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// Watches (PROJ-214): an agent is told of what happens in its browser
// instead of asking. The rules are sessions' (watch.go); this is the HTTP
// side. None of these routes counts as using the browser (no Touch), reads
// it, or takes a call id, and all answer a token about its own watches and
// events alone, with the same 404 for another's as for none.

func (a *API) registerWatches(mux Router) {
	t := a.agent
	mux.Handle("POST /api/sessions/{id}/watches", t(a.setWatch))
	mux.Handle("GET /api/sessions/{id}/watches", t(a.listWatches))
	mux.Handle("DELETE /api/sessions/{id}/watches/{wid}", t(a.cancelWatch))
	mux.Handle("POST /api/sessions/{id}/watches/{wid}/renew", t(a.renewWatch))
	mux.Handle("GET /api/sessions/{id}/events", t(a.watchEvents))
	mux.Handle("GET /api/sessions/{id}/events/{cursor}/screenshot", t(a.watchScreenshot))
}

type regionJSON struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

// watchRequest is a watch as an agent asks for it, and how it reads one
// back. Durations are whole seconds; a field left out, or 0, takes its
// default, but cooldown_s, for which 0 is none.
type watchRequest struct {
	// Kind is timer, changed, still, url_change, title_change, tabs, text,
	// session, sound, silent, chooser_opened, download_finished or element.
	Kind string `json:"kind"`
	// EveryS is a timer's period.
	EveryS int `json:"every_s,omitempty"`
	// IntervalS is how often the browser is looked at, for the rest.
	IntervalS int `json:"interval_s,omitempty"`
	// Region, in screen pixels, is what a screen watch looks at and what
	// a screenshot shows; left out, the screen (but, for a screen watch,
	// its taskbar).
	Region *regionJSON `json:"region,omitempty"`
	// Percent: changed fires when more than this much of it changed.
	Percent int `json:"percent,omitempty"`
	// ForS: still fires once it has stayed the same this long, and
	// silent once no sound has played for this long.
	ForS int `json:"for_s,omitempty"`
	// Text, ignoring case: text fires when it appears, and again each time
	// after the page has been seen without it, a reload included. In
	// Visual mode its frames' text counts, and a frame that reloads can
	// make it fire again; API mode doesn't see text in frames. With Gone,
	// which Visual mode refuses, it fires when it goes: once it has been
	// seen, and then isn't there any more, in the same document. Reloading,
	// moving to another page or bringing another tab to the front starts
	// that over.
	Text string `json:"text,omitempty"`
	// Target is what element looks for: role=button[name="Save"] in
	// either mode, and text=… or … >> nth=N in API mode too, as act takes
	// them. Visual mode refuses role=generic. With Gone it fires when no
	// visible element matches.
	Target string `json:"target,omitempty"`
	Gone   bool   `json:"gone,omitempty"`
	// Once ends the watch after its first event.
	Once bool `json:"once,omitempty"`
	// CooldownS is how long after an event the next may come.
	CooldownS *int `json:"cooldown_s,omitempty"`
	// Screenshot attaches the screen, or Region, as the watch fires,
	// Width wide if set.
	Screenshot bool `json:"screenshot,omitempty"`
	Width      int  `json:"width,omitempty"`
	// Snapshot attaches the page's elements as text with refs, as
	// snapshot or visual_snapshot read them, as the watch fires.
	Snapshot bool `json:"snapshot,omitempty"`
	// Webhook rings the admin's webhook (watch.fired) as it fires, if the
	// admin turned that on: once while the event that rang is unread.
	Webhook bool `json:"webhook,omitempty"`
	// KeepAlive keeps the browser from stopping as idle while the token
	// polls for events, at most 2 h since it was last used.
	KeepAlive bool `json:"keep_alive,omitempty"`
	// LifetimeS is how long the watch lasts: 6 h by default, and at most.
	LifetimeS int `json:"lifetime_s,omitempty"`
}

// watchJSON is one of the token's own watches.
type watchJSON struct {
	ID string `json:"id"`
	watchRequest
	CreatedAt   time.Time  `json:"created_at"`
	ExpiresAt   time.Time  `json:"expires_at"`
	Fired       int        `json:"fired"`
	LastFiredAt *time.Time `json:"last_fired_at,omitempty"`
	// Hibernating: no poll came for 2 minutes, so it isn't looked at
	// until one does.
	Hibernating bool `json:"hibernating,omitempty"`
	// TextSeen, with gone, is whether the text has been seen in the
	// document last looked at, outside its frames: until it has, the
	// watch can't fire.
	TextSeen *bool `json:"text_seen,omitempty"`
	// WebhookActive, with webhook, says whether the admin turned the
	// webhook on for watches; not whether one is set.
	WebhookActive *bool `json:"webhook_active,omitempty"`
}

func watchOut(w sessions.WatchInfo) watchJSON {
	secs := func(d time.Duration) int { return int(d / time.Second) }
	out := watchJSON{ID: w.ID, CreatedAt: w.Created.UTC(), ExpiresAt: w.Expires.UTC(), Fired: w.Fired, Hibernating: w.Hibernating,
		watchRequest: watchRequest{Kind: string(w.Kind), EveryS: secs(w.Every), IntervalS: secs(w.Interval), Percent: w.Percent,
			ForS: secs(w.For), Text: w.Text, Target: w.Target, Gone: w.Gone, Once: w.Once, Screenshot: w.Screenshot, Width: w.Width,
			Snapshot: w.Snapshot, Webhook: w.Webhook, KeepAlive: w.KeepAlive, LifetimeS: secs(w.Life)}}
	if r := w.Region; r != nil {
		out.Region = &regionJSON{r.X, r.Y, r.W, r.H}
	}
	if w.Cooldown != nil {
		c := secs(*w.Cooldown)
		out.CooldownS = &c
	}
	if w.Gone && w.Kind == sessions.WatchText {
		seen := w.TextSeen
		out.TextSeen = &seen
	}
	if w.Webhook {
		active := w.WebhookActive
		out.WebhookActive = &active
	}
	if !w.LastFired.IsZero() {
		t := w.LastFired.UTC()
		out.LastFiredAt = &t
	}
	return out
}

// watchSeconds is n seconds, or an error that names field. More than a
// day is past every bound, and is refused before it can overflow.
func watchSeconds(field string, n int) (time.Duration, error) {
	if n < 0 || n > 24*60*60 {
		return 0, fmt.Errorf("%s: want a number of seconds", field)
	}
	return time.Duration(n) * time.Second, nil
}

func (in watchRequest) spec() (sessions.WatchSpec, error) {
	out := sessions.WatchSpec{Kind: sessions.WatchKind(in.Kind), Percent: in.Percent, Text: in.Text, Target: in.Target, Gone: in.Gone,
		Once: in.Once, Screenshot: in.Screenshot, Width: in.Width, Snapshot: in.Snapshot, Webhook: in.Webhook, KeepAlive: in.KeepAlive}
	for _, f := range []struct {
		name string
		n    int
		to   *time.Duration
	}{{"every_s", in.EveryS, &out.Every}, {"interval_s", in.IntervalS, &out.Interval}, {"for_s", in.ForS, &out.For}, {"lifetime_s", in.LifetimeS, &out.Life}} {
		d, err := watchSeconds(f.name, f.n)
		if err != nil {
			return out, err
		}
		*f.to = d
	}
	if in.CooldownS != nil {
		d, err := watchSeconds("cooldown_s", *in.CooldownS)
		if err != nil {
			return out, err
		}
		out.Cooldown = &d
	}
	if r := in.Region; r != nil {
		out.Region = &sessions.Region{X: r.X, Y: r.Y, W: r.W, H: r.H}
	}
	return out, nil
}

// watchError answers a watch call that failed.
func (a *API) watchError(w http.ResponseWriter, r *http.Request, what string, err error) {
	var bad *sessions.WatchError
	switch {
	case errors.As(err, &bad), errors.Is(err, sessions.ErrBadCursor):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, sessions.ErrRevoked):
		writeError(w, http.StatusUnauthorized, err.Error())
	case errors.Is(err, sessions.ErrNoWatch), errors.Is(err, sessions.ErrNoScreenshot):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, sessions.ErrShotGone):
		writeError(w, http.StatusGone, err.Error())
	case errors.Is(err, sessions.ErrNotRunning):
		writeError(w, http.StatusConflict, "the session isn't running")
	case errors.Is(err, sessions.ErrTooManyWatches):
		// The same words for either cap.
		writeError(w, http.StatusTooManyRequests, fmt.Sprintf("too many watches: at most %d on a browser, and %d of them yours; cancel one, or wait for one to end",
			sessions.MaxWatches, sessions.MaxTokenWatches))
	case errors.Is(err, sessions.ErrClosed), handoff.ShuttingDown(r.Context()):
		writeError(w, http.StatusServiceUnavailable, "BrowserPier is shutting down; ask again shortly")
	case r.Context().Err() != nil:
		// The client went away. An answer all the same: MCP calls this
		// in-process, where no answer reads as success.
		writeError(w, http.StatusConflict, "the caller went away")
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusServiceUnavailable, "this took too long; ask again shortly")
	default:
		a.internal(w, what, err)
	}
}

func (a *API) setWatch(w http.ResponseWriter, r *http.Request) {
	s, ok := a.session(w, r)
	if !ok {
		return
	}
	var in watchRequest
	if !readJSON(w, r, &in) {
		return
	}
	spec, err := in.spec()
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	tok, _ := auth.TokenFromContext(r.Context())
	out, err := a.m.SetWatch(r.Context(), s.ID, tok.ID, tok.Name, spec)
	if err != nil {
		a.watchError(w, r, "setting a watch", err)
		return
	}
	a.m.NoteFor(r.Context(), s.ID, tok.Name, "Watch set ("+out.WatchLabel()+")")
	writeJSON(w, http.StatusCreated, watchOut(out))
}

func (a *API) listWatches(w http.ResponseWriter, r *http.Request) {
	s, ok := a.session(w, r)
	if !ok {
		return
	}
	tok, _ := auth.TokenFromContext(r.Context())
	out := []watchJSON{}
	for _, i := range a.m.Watches(s.ID, tok.ID) {
		out = append(out, watchOut(i))
	}
	writeJSON(w, http.StatusOK, map[string]any{"watches": out})
}

func (a *API) cancelWatch(w http.ResponseWriter, r *http.Request) {
	s, ok := a.session(w, r)
	if !ok {
		return
	}
	tok, _ := auth.TokenFromContext(r.Context())
	if _, err := a.m.CancelWatch(s.ID, tok.ID, r.PathValue("wid")); err != nil {
		a.watchError(w, r, "cancelling a watch", err)
		return
	}
	a.m.NoteFor(r.Context(), s.ID, tok.Name, "Watch cancelled")
	w.WriteHeader(http.StatusNoContent)
}

// renewWatch has a watch last lifetime_s more from now, or with no body
// as long as it was set for.
func (a *API) renewWatch(w http.ResponseWriter, r *http.Request) {
	s, ok := a.session(w, r)
	if !ok {
		return
	}
	var in struct {
		LifetimeS int `json:"lifetime_s"`
	}
	// The body is optional: read whatever came, chunked or not.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<10))
	if err != nil {
		writeError(w, http.StatusBadRequest, "body too large")
		return
	}
	if len(bytes.TrimSpace(body)) > 0 {
		if err := decodeOne(bytes.NewReader(body), &in); err != nil {
			writeError(w, http.StatusBadRequest, "bad JSON: "+err.Error())
			return
		}
	}
	life, err := watchSeconds("lifetime_s", in.LifetimeS)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	tok, _ := auth.TokenFromContext(r.Context())
	out, err := a.m.RenewWatch(r.Context(), s.ID, tok.ID, r.PathValue("wid"), life)
	if err != nil {
		a.watchError(w, r, "renewing a watch", err)
		return
	}
	writeJSON(w, http.StatusOK, watchOut(out))
}

// eventJSON is one event: never page text, nor the image itself.
type eventJSON struct {
	Cursor  uint64    `json:"cursor"`
	At      time.Time `json:"at"`
	WatchID string    `json:"watch_id,omitempty"`
	Kind    string    `json:"kind"`
	// Event is what happened, for a session event: control.taken,
	// control.returned, handoff.opened, handoff.ended, browser.stopping,
	// browser.running or browser.needs_help (the stop failed),
	// browser.stopped or browser.failed.
	Event string `json:"event,omitempty"`
	// What says it in BrowserPier's words, the watch's own condition quoted.
	What    string `json:"what"`
	Initial bool   `json:"initial,omitempty"` // it already held at the first look
	// Waiting: the watch hasn't fired. Its text, which it waits to see
	// go, wasn't seen at the first look. Sent once for each watch.
	Waiting bool `json:"waiting,omitempty"`
	// HasScreenshot: GET …/events/{cursor}/screenshot has it, of this
	// many bytes. Otherwise, for one asked for, whether it was evicted,
	// or why it wasn't taken.
	HasScreenshot     bool   `json:"has_screenshot"`
	ScreenshotBytes   int    `json:"screenshot_bytes,omitempty"`
	ScreenshotEvicted bool   `json:"screenshot_evicted,omitempty"`
	ScreenshotMissing string `json:"screenshot_missing,omitempty"`
	// ScreenshotRegion is the watch's region it shows, in screen pixels;
	// left out, the whole screen.
	ScreenshotRegion *regionJSON `json:"screenshot_region,omitempty"`
	// Files names the downloads a download_finished watch fired for, at
	// most 5 then "and N more": page text, cleaned, as list_files has
	// them.
	Files []string `json:"files,omitempty"`
	// Snapshot is the page's elements, fenced as snapshot's answer is,
	// with refs that act or click take until the page navigates or a
	// person has the browser. Otherwise, for one asked for, why there is
	// none, or that it was skipped: the read slots were for agents'
	// calls, or the watch had read one moments before.
	Snapshot            string `json:"snapshot,omitempty"`
	SnapshotMissing     string `json:"snapshot_missing,omitempty"`
	SnapshotSkippedBusy bool   `json:"snapshot_skipped_busy,omitempty"`
	// UnreadDropped is how many of the token's events the session's end
	// dropped unread.
	UnreadDropped int `json:"unread_dropped,omitempty"`
}

// eventsJSON is what a poll answers: its events, oldest first, and the
// cursor to read after next.
type eventsJSON struct {
	Events []eventJSON `json:"events"`
	Cursor uint64      `json:"cursor"`
	// Dropped is how many events after the one read after were dropped
	// unread, for there being more than 200. Asking again with the same
	// after says it again.
	Dropped int `json:"dropped,omitempty"`
	// SessionEnded: the session is over, and no more events will come.
	SessionEnded bool `json:"session_ended,omitempty"`
}

// watchEvents answers the token's events after a cursor, waiting up to
// wait seconds for one. It reads a session that has ended too, whose final
// event is kept for 5 minutes.
func (a *API) watchEvents(w http.ResponseWriter, r *http.Request) {
	s, ok := a.session(w, r)
	if !ok {
		return
	}
	var after uint64
	if v := r.URL.Query().Get("after"); v != "" {
		var err error
		if after, err = strconv.ParseUint(v, 10, 64); err != nil {
			writeError(w, http.StatusBadRequest, "after: want a cursor from an earlier answer, or 0")
			return
		}
	}
	var wait time.Duration
	if v := r.URL.Query().Get("wait"); v != "" {
		secs, err := strconv.Atoi(v)
		if err != nil || secs < 0 {
			writeError(w, http.StatusBadRequest, "wait: want seconds")
			return
		}
		wait = time.Duration(min(secs, int(maxWait/time.Second))) * time.Second
	}
	tok, _ := auth.TokenFromContext(r.Context())
	got, err := a.m.WatchEvents(r.Context(), s.ID, tok.ID, tok.Name, after, wait)
	if err != nil {
		a.watchError(w, r, "reading events", err)
		return
	}
	out := eventsJSON{Events: []eventJSON{}, Cursor: got.Cursor, Dropped: got.Dropped, SessionEnded: got.Ended}
	for _, e := range got.Events {
		var region *regionJSON
		if r := e.ScreenshotRegion; r != nil {
			region = &regionJSON{r.X, r.Y, r.W, r.H}
		}
		out.Events = append(out.Events, eventJSON{ScreenshotRegion: region, Cursor: e.Cursor, At: e.At.UTC(), WatchID: e.WatchID, Kind: string(e.Kind),
			Event: string(e.Event), What: e.What, Initial: e.Initial, Waiting: e.Waiting, HasScreenshot: e.HasScreenshot, ScreenshotBytes: e.ScreenshotBytes,
			ScreenshotEvicted: e.ScreenshotEvicted, ScreenshotMissing: e.ScreenshotMissing, UnreadDropped: e.Unread,
			Files: e.Files, Snapshot: e.Snapshot, SnapshotMissing: e.SnapshotMissing, SnapshotSkippedBusy: e.SnapshotSkippedBusy})
	}
	writeJSON(w, http.StatusOK, out)
}

// watchScreenshot answers an event's screenshot, a PNG.
func (a *API) watchScreenshot(w http.ResponseWriter, r *http.Request) {
	s, ok := a.session(w, r)
	if !ok {
		return
	}
	cursor, err := strconv.ParseUint(r.PathValue("cursor"), 10, 64)
	if err != nil {
		writeError(w, http.StatusNotFound, sessions.ErrNoScreenshot.Error())
		return
	}
	tok, _ := auth.TokenFromContext(r.Context())
	png, err := a.m.WatchScreenshot(r.Context(), s.ID, tok.ID, cursor)
	if err != nil {
		a.watchError(w, r, "reading a screenshot", err)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(png)
}
