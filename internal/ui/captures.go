package ui

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"time"

	"github.com/Oni-giri/browser-pier/internal/capture"
)

// Admin sound-capture controls and listing: signed-in admin only. Agent
// tokens use the scoped REST API routes instead and are refused here.

func (u *UI) noAgentsCapture(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" && !u.web.SignedIn(r) {
			http.Error(w, "admin capture controls require admin sign-in", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

var captureGapLabels = map[capture.Reason]string{
	capture.Person:  "A person had control",
	capture.Handoff: "A handoff was open",
	capture.Paused:  "Capture was paused",
	capture.Held:    "Browser was held",
	capture.Off:     "Sound capture was off",
	capture.Lost:    "Stream lost or over limit",
}

type captureSegmentRow struct {
	capture.Segment
	URL      string
	VideoURL string
}

type captureGapRow struct {
	capture.Gap
	Label string
}

type captureRow struct {
	capture.CaptureInfo
	Segments  []captureSegmentRow
	Gaps      []captureGapRow
	DeleteURL string
}

func (c captureRow) IsActive() bool {
	return c.State == capture.StateRunning || c.State == capture.StatePaused
}

func (c captureRow) IsPaused() bool {
	return c.State == capture.StatePaused
}

func (c captureRow) StateLabel() string {
	switch c.State {
	case capture.StateRunning:
		return "Capturing"
	case capture.StatePaused:
		return "Capture paused"
	default:
		return "Ended"
	}
}

func (c captureRow) Duration() time.Duration {
	if c.DurationSeconds > 0 {
		return time.Duration(math.Round(c.DurationSeconds)) * time.Second
	}
	if c.EndedAt != nil && c.EndedAt.After(c.StartedAt) {
		return c.EndedAt.Sub(c.StartedAt)
	}
	var sum time.Duration
	for _, s := range c.Segments {
		sum += s.Length()
	}
	return sum
}

func (c captureRow) RegionLabel() string {
	if !c.Video {
		return ""
	}
	if c.Region != nil {
		return fmt.Sprintf("%d×%d", c.Region.W, c.Region.H)
	}
	return "Full screen"
}

func (c captureRow) RegionTitle() string {
	if !c.Video {
		return ""
	}
	if c.Region != nil {
		return fmt.Sprintf("Region %d×%d at (%d, %d)", c.Region.W, c.Region.H, c.Region.X, c.Region.Y)
	}
	return "Whole screen (scaled to 3/4)"
}

func (c captureRow) StopLabel() string {
	switch c.StopReason {
	case "", "stopped":
		return ""
	case "admin":
		return "stopped by admin"
	case "max_minutes":
		return "reached time limit"
	case "revoked":
		return "token revoked"
	case "off":
		return "switch turned off"
	case "no_room":
		return "no room left"
	case "limit":
		return "reached size limit"
	case "stream_error":
		if c.Video {
			return "media stream lost"
		}
		return "audio stream lost"
	case "session_ended":
		return "browser stopped"
	case "restart":
		return "interrupted by restart"
	default:
		return c.StopReason
	}
}

// captures lists a profile's sound captures, newest first.
// Nil-safe when no CaptureStore is configured.
func (u *UI) captures(profile string) []captureRow {
	cs := u.m.CaptureStore()
	if cs == nil {
		return nil
	}
	list := cs.ListProfile(profile)
	if len(list) == 0 {
		return nil
	}
	out := make([]captureRow, 0, len(list))
	escProfile := url.PathEscape(profile)
	for _, info := range list {
		if live, ok := u.m.CaptureStatus(info.SessionID); ok && live.ID == info.ID {
			info = live
		}
		base := "/profiles/" + escProfile + "/captures/" + info.SessionID + "/" + info.ID
		row := captureRow{
			CaptureInfo: info,
			DeleteURL:   base + "/delete",
		}
		for _, seg := range info.Segments {
			sr := captureSegmentRow{Segment: seg}
			if seg.File != "" {
				sr.URL = base + "/" + url.PathEscape(seg.File)
			}
			if seg.VideoFile != "" {
				sr.VideoURL = base + "/" + url.PathEscape(seg.VideoFile)
			}
			row.Segments = append(row.Segments, sr)
		}
		for _, g := range info.Gaps {
			label := captureGapLabels[g.Reason]
			if label == "" {
				label = string(g.Reason)
			}
			row.Gaps = append(row.Gaps, captureGapRow{Gap: g, Label: label})
		}
		out = append(out, row)
	}
	return out
}

// stopCapture stops the active sound capture on a profile's running browser.
func (u *UI) stopCapture(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	back := backTo(r, "/profiles/"+url.PathEscape(name))
	if _, err := u.getProfile(r.Context(), name); err != nil {
		http.NotFound(w, r)
		return
	}
	s, ok := u.m.Live(name)
	if !ok {
		done(w, r, back, name+" isn't running", true)
		return
	}
	if _, err := u.m.StopCapture(s.ID, "", "admin", true); err != nil {
		if errors.Is(err, capture.ErrNotFound) {
			done(w, r, back, "No sound capture is running on "+name, false)
			return
		}
		u.log.Warn("stopping a sound capture from the UI", "profile", name, "session", s.ID, "err", err)
		done(w, r, back, "Couldn't stop the capture: "+err.Error(), true)
		return
	}
	u.log.Info("sound capture stopped from the UI", "profile", name, "session", s.ID)
	done(w, r, back, "Sound capture stopped", false)
}

// captureSegment serves one finalized segment file (.ogg or .mp4) to the
// signed-in admin. Anyone else receives 404.
func (u *UI) captureSegment(w http.ResponseWriter, r *http.Request) {
	cs := u.m.CaptureStore()
	if cs == nil || !u.web.SignedIn(r) {
		http.NotFound(w, r)
		return
	}
	file := r.PathValue("file")
	f, seg, err := cs.OpenSegment(r.PathValue("name"), r.PathValue("session"), r.PathValue("capture"), file)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer func() { _ = f.Close() }()
	serveName := seg.File
	if seg.VideoFile != "" && file == seg.VideoFile {
		serveName = seg.VideoFile
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, serveName))
	http.ServeContent(w, r, serveName, seg.End, f)
}

// deleteCapture deletes a finished sound capture for a profile.
func (u *UI) deleteCapture(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	sessionID := r.PathValue("session")
	captureID := r.PathValue("capture")
	back := backTo(r, "/profiles/"+url.PathEscape(name))
	cs := u.m.CaptureStore()
	if cs == nil {
		http.NotFound(w, r)
		return
	}
	err := cs.Delete(name, sessionID, captureID)
	switch {
	case errors.Is(err, capture.ErrNotFound):
		http.NotFound(w, r)
		return
	case errors.Is(err, capture.ErrCaptureRunning):
		done(w, r, back, "Stop the capture before deleting it", true)
		return
	case err != nil:
		u.log.Warn("deleting a sound capture", "profile", name, "session", sessionID, "capture", captureID, "err", err)
		done(w, r, back, "Couldn't delete the capture: "+err.Error(), true)
		return
	}
	u.log.Info("sound capture deleted from the UI", "profile", name, "session", sessionID, "capture", captureID)
	done(w, r, back, "Capture deleted", false)
}
