package ui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/Oni-giri/browser-pier/internal/handoff"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/recording"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// sideLog is how many of the current run's entries the side column
// shows; the log page shows them all.
const sideLog = 50

type profilePageData struct {
	profileView
	// Log is the current run's newest entries (sideLog), LogMore set when
	// it has more; LastRun the last kept run, while the browser is stopped.
	Log     []sessions.Activity
	LogMore bool
	// Refusals are the running browser's refusals, for the Activity
	// panel only: read on the profile page and its refresh (loadRefusals).
	Refusals refusalsView
	LastRun  *sessions.Run
	// LastRunRec is the player of the last kept run's recording, if any.
	LastRunRec string
	// StartNow: the page was opened right after creating the profile, to
	// log in; it starts the browser itself.
	StartNow bool
	Mem      int64
	// Blocked is how many connections the running browser refused for
	// the ad and tracker list; BlockedRead whether it could be read.
	Blocked     int64
	BlockedRead bool
	// Recordings are the profile's session recordings, newest first;
	// RetentionDays how long they are kept.
	Recordings    []recordingRow
	RetentionDays int
	// Captures are the profile's agent sound and video+sound captures, newest first.
	Captures      []captureRow
	CaptureVideo  bool
	CaptureRegion string
	// liveRec is the live session's recording so far, for LogLink.
	liveRec *recording.Index
	// Losing: the session may be recorded, but nothing is kept for now.
	Losing bool
	// Login is the profile's vault login, nil when no vault can be set up.
	Login *loginStatus
	// Vault is the profile's standing approvals and fill history, nil
	// when it has neither and no login (vaultActivity).
	Vault *vaultActivity
}

// vaultActivity is what the profile's page shows of vault fills: its
// standing approvals, which the admin can revoke, and its fill history.
type vaultActivity struct {
	Standing []handoff.StandingApproval
	Fills    []handoff.FillRecord
	// Paused: the profile's handoff policy is Full sign-in, under which
	// no standing approval fills.
	Paused bool
}

// vaultActivity reads what the profile's page shows of vault fills: nil
// when no vault can be set up, or the profile has no login, no standing
// approval and no fill in its history, so profiles that don't use the
// vault stay uncluttered.
func (u *UI) vaultActivity(ctx context.Context, p profiles.Profile, login *loginStatus) *vaultActivity {
	if login == nil {
		return nil
	}
	v := &vaultActivity{Paused: p.HandoffPolicy == profiles.PolicySignIn}
	var err error
	if v.Standing, err = u.handoffs.StandingApprovals(ctx, p.Name); err != nil {
		u.log.Warn("reading a profile's standing approvals", "profile", p.Name, "err", err)
	}
	if v.Fills, err = u.handoffs.FillHistory(ctx, p.Name); err != nil {
		u.log.Warn("reading a profile's fill history", "profile", p.Name, "err", err)
	}
	if login.Link == nil && len(v.Standing) == 0 && len(v.Fills) == 0 {
		return nil
	}
	return v
}

// revokeStanding deletes one of a profile's standing approvals: the
// agent's next request for that field on that page asks the admin again.
func (u *UI) revokeStanding(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	back := "/profiles/" + url.PathEscape(name)
	err := u.handoffs.RevokeStanding(r.Context(), name, r.PathValue("id"))
	switch {
	case errors.Is(err, handoff.ErrNotFound):
		done(w, r, back, "That standing approval had already gone", true)
	case err != nil:
		u.log.Error("revoking a standing approval", "profile", name, "err", err)
		done(w, r, back, "Couldn't revoke the standing approval", true)
	default:
		done(w, r, back, "Standing approval revoked: the agent will ask again", false)
	}
}

// LogLink is the player at the moment of an agent log entry, while the
// live session's recording covers it; "" otherwise. A kept run's entries
// link to its own recording on the log page.
func (d profilePageData) LogLink(at time.Time) string { return recordingAt(d.Name, d.liveRec, at) }

// recordingAt is the player of profile's recording ix at the moment at,
// while one of ix's segments covers it (from a second before it starts,
// as an entry can be written just before); "" otherwise, in a gap
// between segments too (a person had control, say).
func recordingAt(profile string, ix *recording.Index, at time.Time) string {
	if ix == nil {
		return ""
	}
	for _, seg := range ix.Segments {
		if !at.Before(seg.Start.Add(-time.Second)) && !at.After(seg.End) {
			return "/profiles/" + url.PathEscape(profile) + "/recordings/" + ix.Session + "?t=" + strconv.FormatInt(at.UnixMilli(), 10)
		}
	}
	return ""
}

// RecordingLabel says whether the live session is being recorded, for a
// profile that records: "" when it doesn't.
func (d profilePageData) RecordingLabel() string {
	switch {
	case !d.Live() || !d.Session.Record:
		return ""
	case d.Session.Recording && !d.Losing:
		return "Recording"
	}
	return "Recording paused"
}

// AdsLabel says what the ad and tracker blocking is doing: the live
// session's count, or the profile's setting.
func (d profilePageData) AdsLabel() string {
	switch {
	case d.Live() && d.Session.AdListMissing:
		return "No list yet"
	case d.Live() && !d.Session.BlockAds && d.BlockAds:
		return "Off this session"
	case d.Live() && d.Session.BlockAds && d.BlockedRead:
		return fmt.Sprintf("%d blocked", d.Blocked)
	case d.Live():
		if d.Session.BlockAds {
			return "On"
		}
		return "Off"
	case d.BlockAds:
		return "On"
	}
	return "Off"
}

// UpFor is how long the browser has been running.
func (d profilePageData) UpFor() string {
	if !d.Live() {
		return "—"
	}
	return minutes(time.Since(d.Session.CreatedAt))
}

func (u *UI) profileData(ctx context.Context, r *http.Request, name string) (profilePageData, bool) {
	p, err := u.getProfile(ctx, name)
	if err != nil {
		return profilePageData{}, false
	}
	last, err := u.m.LastSession(ctx, name)
	if err != nil {
		u.log.Warn("reading sessions", "err", err)
	}
	asks := map[string]*handoff.Handoff{}
	if open, err := u.handoffs.Pending(ctx); err == nil {
		for i := range open {
			asks[open[i].SessionID] = &open[i]
		}
	}
	mem := map[string]int64{}
	if last.State.Live() {
		for _, b := range u.memory(ctx).Browsers {
			mem[b.Profile] = b.Bytes
		}
	}
	d := profilePageData{profileView: u.view(r, p, last, asks, mem), Recordings: u.recordings(name), Captures: u.captures(name),
		Login: u.loginStatus(ctx, name, false)}
	d.Vault = u.vaultActivity(ctx, p, d.Login)
	if u.o.Recordings != nil {
		d.RetentionDays = int(u.o.Recordings.Limits().Retention / (24 * time.Hour))
		if d.Live() {
			d.Losing = u.o.Recorder != nil && d.Session.Recording && u.o.Recorder.Losing(d.Session.ID)
			if ix, err := u.o.Recordings.Get(name, d.Session.ID); err == nil {
				d.liveRec = &ix
			}
		}
	}
	if d.Live() {
		d.Log, d.LogMore = u.m.RecentActivity(d.Session.ID, sideLog)
		if d.Session.BlockAds {
			d.Blocked, d.BlockedRead = u.m.Blocked(ctx, name)
		}
		if info, ok := u.m.CaptureStatus(d.Session.ID); ok && info.Video {
			d.CaptureVideo = true
			if info.Region != nil {
				d.CaptureRegion = fmt.Sprintf("%d×%d", info.Region.W, info.Region.H)
			} else {
				d.CaptureRegion = "Full screen"
			}
		}
	}
	if !d.Live() {
		if run, ok := u.m.LastRun(name); ok {
			d.LastRun = &run
			if u.o.Recordings != nil {
				if _, err := u.o.Recordings.Get(name, run.SessionID); err == nil {
					d.LastRunRec = "/profiles/" + url.PathEscape(name) + "/recordings/" + run.SessionID
				}
			}
		}
	}
	return d, true
}

func (u *UI) profilePage(w http.ResponseWriter, r *http.Request) {
	d, ok := u.profileData(r.Context(), r, r.PathValue("name"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	d.StartNow = r.URL.Query().Get("start") == "1" && !d.Live()
	u.loadRefusals(r.Context(), &d)
	u.render(w, r, http.StatusOK, "profile", d.Name, "profiles", d)
}

// profileSide is the live view's side column, polled to stay current.
func (u *UI) profileSide(w http.ResponseWriter, r *http.Request) {
	d, ok := u.profileData(r.Context(), r, r.PathValue("name"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	u.loadRefusals(r.Context(), &d)
	if r.Header.Get("HX-Request") == "true" {
		u.fragment(w, http.StatusOK, "profile", "side-poll", d)
		return
	}
	u.fragment(w, http.StatusOK, "profile", "side", d)
}

// handBack answers the agent's request for help from the app, as the
// phone page does: done or can't, with a note, and the browser goes back
// to the agent.
func (u *UI) handBack(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	back := "/profiles/" + url.PathEscape(name)
	s, ok := u.m.Live(name)
	if !ok {
		done(w, r, back, name+" isn't running", true)
		return
	}
	open, err := u.handoffs.Pending(r.Context())
	if err != nil {
		u.log.Error("listing handoffs", "err", err)
		http.Error(w, "something went wrong", http.StatusInternalServerError)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	status := handoff.Done
	if r.PostFormValue("status") == string(handoff.Cant) {
		status = handoff.Cant
	}
	for _, h := range open {
		if h.SessionID != s.ID {
			continue
		}
		_, err := u.handoffs.Finish(r.Context(), h, status, r.PostFormValue("note"))
		if errors.Is(err, handoff.ErrHandingBack) || errors.Is(err, handoff.ErrClosing) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			// Expected with a browser slow to answer: the hand-back goes
			// on by itself, as below.
			done(w, r, back, "Couldn't hand back yet: "+err.Error(), true)
			return
		}
		if err != nil {
			u.log.Error("finishing a handoff from the UI", "handoff", h.ID, "err", err)
			done(w, r, back, "Couldn't hand back: "+err.Error(), true)
			return
		}
		u.log.Info("handoff finished from the UI", "handoff", h.ID, "profile", name, "status", status)
		done(w, r, back, "Handed back to "+h.Agent, false)
		return
	}
	// No request open: just let go of the controls, waiting for that as
	// long as this request lasts, and sessions.HandBackWait at most. If
	// that ends first, the hand-back goes on by itself.
	hctx, cancel := context.WithTimeout(r.Context(), sessions.HandBackWait)
	defer cancel()
	if err := u.m.HandBack(hctx, s.ID); err != nil {
		done(w, r, back, "Couldn't hand back yet: "+err.Error(), true)
		return
	}
	done(w, r, back, "Handed back", false)
}

// chooser serves the live view's file chooser routes (PROJ-181) for the
// profile's running browser; the picker checks that the admin's live
// view has control of it, not a handoff link (PROJ-184).
func (u *UI) chooser(serve func(http.ResponseWriter, *http.Request, sessions.Session, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s, ok := u.m.Live(r.PathValue("name"))
		if !ok || (s.State != sessions.Running && s.State != sessions.NeedsHelp) {
			http.Error(w, "The browser isn't running.", http.StatusConflict)
			return
		}
		serve(w, r, s, sessions.AdminHolder)
	}
}
