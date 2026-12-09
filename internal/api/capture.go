package api

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"time"

	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/capture"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// registerCaptures adds the agent sound-capture routes. Every route is built
// via API.agent (token-checked, scrubbed, and refusing Idempotency-Key with 400).
// Status, list, segment download, and delete work after the session ends.
func (a *API) registerCaptures(mux Router) {
	t := a.agent
	mux.Handle("POST /api/sessions/{id}/capture", t(a.startCapture))
	mux.Handle("GET /api/sessions/{id}/capture", t(a.getCapture))
	mux.Handle("DELETE /api/sessions/{id}/capture", t(a.stopCapture))
	mux.Handle("GET /api/sessions/{id}/captures", t(a.listCaptures))
	mux.Handle("GET /api/sessions/{id}/captures/{cid}/{file}", t(a.getCaptureSegment))
	mux.Handle("DELETE /api/sessions/{id}/captures/{cid}", t(a.deleteCapture))
}

type startCaptureRequest struct {
	MaxMinutes *int            `json:"max_minutes"`
	Video      *bool           `json:"video"`
	Region     *capture.Region `json:"region"`
}

type captureSegmentJSON struct {
	File       string    `json:"file"`
	Start      time.Time `json:"start"`
	End        time.Time `json:"end"`
	Bytes      int64     `json:"bytes"`
	URL        string    `json:"url"`
	VideoFile  string    `json:"video_file,omitempty"`
	VideoBytes int64     `json:"video_bytes,omitempty"`
	VideoURL   string    `json:"video_url,omitempty"`
}

type captureGapJSON struct {
	Start  time.Time `json:"start"`
	End    time.Time `json:"end"`
	Reason string    `json:"reason"`
}

type captureJSON struct {
	ID              string               `json:"id"`
	SessionID       string               `json:"session_id"`
	State           string               `json:"state"`
	Video           bool                 `json:"video,omitempty"`
	Region          *capture.Region      `json:"region,omitempty"`
	StartedAt       time.Time            `json:"started_at"`
	EndedAt         *time.Time           `json:"ended_at,omitempty"`
	MaxMinutes      int                  `json:"max_minutes"`
	StopReason      string               `json:"stop_reason,omitempty"`
	DurationSeconds float64              `json:"duration_seconds"`
	TotalBytes      int64                `json:"total_bytes"`
	DownloadPrefix  string               `json:"download_prefix"`
	Segments        []captureSegmentJSON `json:"segments"`
	Gaps            []captureGapJSON     `json:"gaps,omitempty"`
}

func captureDownloadPrefix(sessionID, captureID string) string {
	return "/api/sessions/" + url.PathEscape(sessionID) + "/captures/" + url.PathEscape(captureID)
}

func captureOut(info capture.CaptureInfo) captureJSON {
	prefix := captureDownloadPrefix(info.SessionID, info.ID)
	out := captureJSON{
		ID:              info.ID,
		SessionID:       info.SessionID,
		State:           string(info.State),
		Video:           info.Video,
		StartedAt:       info.StartedAt.UTC(),
		MaxMinutes:      info.MaxMinutes,
		StopReason:      info.StopReason,
		DurationSeconds: info.DurationSeconds,
		TotalBytes:      info.TotalBytes,
		DownloadPrefix:  prefix,
		Segments:        make([]captureSegmentJSON, 0, len(info.Segments)),
	}
	if info.Region != nil {
		r := *info.Region
		out.Region = &r
	}
	if info.EndedAt != nil {
		t := info.EndedAt.UTC()
		out.EndedAt = &t
	}
	for _, seg := range info.Segments {
		item := captureSegmentJSON{
			File:       seg.File,
			Start:      seg.Start.UTC(),
			End:        seg.End.UTC(),
			Bytes:      seg.Bytes,
			VideoFile:  seg.VideoFile,
			VideoBytes: seg.VideoBytes,
		}
		if seg.File != "" {
			item.URL = prefix + "/" + url.PathEscape(seg.File)
		}
		if seg.VideoFile != "" {
			item.VideoURL = prefix + "/" + url.PathEscape(seg.VideoFile)
		}
		out.Segments = append(out.Segments, item)
	}
	if len(info.Gaps) > 0 {
		out.Gaps = make([]captureGapJSON, 0, len(info.Gaps))
		for _, g := range info.Gaps {
			out.Gaps = append(out.Gaps, captureGapJSON{
				Start:  g.Start.UTC(),
				End:    g.End.UTC(),
				Reason: string(g.Reason),
			})
		}
	}
	return out
}

func (a *API) startCapture(w http.ResponseWriter, r *http.Request) {
	s, ok := a.session(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<10))
	if err != nil {
		writeError(w, http.StatusBadRequest, "body too large")
		return
	}
	opts := sessions.StartCaptureOptions{}
	if len(bytes.TrimSpace(body)) > 0 {
		var in startCaptureRequest
		if err := decodeOne(bytes.NewReader(body), &in); err != nil {
			writeError(w, http.StatusBadRequest, "bad JSON: "+err.Error())
			return
		}
		if in.MaxMinutes != nil {
			if *in.MaxMinutes < 1 || *in.MaxMinutes > capture.LimitMaxMinutes {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("max_minutes: want a number between 1 and %d", capture.LimitMaxMinutes))
				return
			}
			opts.MaxMinutes = *in.MaxMinutes
		}
		if in.Video != nil {
			opts.Video = *in.Video
		}
		if in.Region != nil {
			if in.Video != nil && !*in.Video {
				writeError(w, http.StatusBadRequest, "region requires video: true")
				return
			}
			opts.Video = true
			opts.Region = in.Region
		}
	}

	tok, _ := auth.TokenFromContext(r.Context())
	var checkErr error
	checkToken := func() bool {
		checkErr = a.checkToken(r.Context(), tok.ID)
		if errors.Is(checkErr, sessions.ErrRevoked) {
			a.m.DisconnectToken(tok.ID)
		}
		return checkErr == nil
	}

	info, err := a.m.StartCaptureWithOptions(r.Context(), s.ID, tok.ID, tok.Name, opts, checkToken)
	switch {
	case err == nil:
		writeJSON(w, http.StatusCreated, captureOut(info))
	case errors.Is(err, capture.ErrInvalidMaxMinutes), errors.Is(err, capture.ErrInvalidRegion):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, sessions.ErrRevoked):
		switch {
		case checkErr == nil || errors.Is(checkErr, sessions.ErrRevoked):
			writeError(w, http.StatusUnauthorized, err.Error())
		case r.Context().Err() != nil:
			writeError(w, http.StatusConflict, "the caller went away")
		default:
			a.internal(w, "checking the token", checkErr)
		}
	case errors.Is(err, sessions.ErrCaptureDisabled), errors.Is(err, capture.ErrDisabled):
		writeError(w, http.StatusForbidden, `sound capture is off for this profile; turn on "Agents may capture sound" in the web UI`)
	case errors.Is(err, capture.ErrCaptureActive):
		// Never reveal which token owns the running capture.
		writeError(w, http.StatusConflict, "a capture is already running on this session")
	case errors.Is(err, sessions.ErrHandedOver):
		writeError(w, http.StatusConflict, "a person has control of this browser; wait for the handoff to finish")
	case errors.Is(err, sessions.ErrHumanDriving):
		writeError(w, http.StatusConflict, "a person has control of this browser; wait for them to hand it back")
	case errors.Is(err, sessions.ErrSessionHeld):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, sessions.ErrNotRunning):
		if s.State == sessions.NeedsHelp {
			writeError(w, http.StatusConflict, "a person has control of this browser; wait for the handoff to finish")
			return
		}
		writeError(w, http.StatusConflict, "the session isn't running")
	case errors.Is(err, capture.ErrNoRoom):
		writeError(w, http.StatusInsufficientStorage, "no room left for captures within their limits")
	case errors.Is(err, capture.ErrClosed), errors.Is(err, sessions.ErrClosed):
		writeError(w, http.StatusServiceUnavailable, "BrowserPier is shutting down")
	default:
		a.internal(w, "starting a capture", err)
	}
}

func (a *API) getCapture(w http.ResponseWriter, r *http.Request) {
	s, ok := a.session(w, r)
	if !ok {
		return
	}
	tok, _ := auth.TokenFromContext(r.Context())
	if info, active := a.m.CaptureStatus(s.ID); active {
		if info.TokenID != tok.ID {
			writeError(w, http.StatusNotFound, "no capture on this session")
			return
		}
		writeJSON(w, http.StatusOK, captureOut(info))
		return
	}
	if store := a.m.CaptureStore(); store != nil {
		for _, c := range store.ListSession(s.Profile, s.ID) {
			if c.TokenID == tok.ID {
				writeJSON(w, http.StatusOK, captureOut(c))
				return
			}
		}
	}
	writeError(w, http.StatusNotFound, "no capture on this session")
}

func (a *API) stopCapture(w http.ResponseWriter, r *http.Request) {
	s, ok := a.session(w, r)
	if !ok {
		return
	}
	tok, _ := auth.TokenFromContext(r.Context())
	info, err := a.m.StopCapture(s.ID, tok.ID, "stopped", false)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, captureOut(info))
	case errors.Is(err, capture.ErrNotFound):
		writeError(w, http.StatusNotFound, "no active capture on this session")
	default:
		a.internal(w, "stopping a capture", err)
	}
}

func (a *API) listCaptures(w http.ResponseWriter, r *http.Request) {
	s, ok := a.session(w, r)
	if !ok {
		return
	}
	tok, _ := auth.TokenFromContext(r.Context())
	live, hasLive := a.m.CaptureStatus(s.ID)
	out := []captureJSON{}
	if store := a.m.CaptureStore(); store != nil {
		for _, c := range store.ListSession(s.Profile, s.ID) {
			if c.TokenID != tok.ID {
				continue
			}
			if hasLive && live.ID == c.ID {
				c = live
			}
			out = append(out, captureOut(c))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"captures": out})
}

func (a *API) getCaptureSegment(w http.ResponseWriter, r *http.Request) {
	s, ok := a.session(w, r)
	if !ok {
		return
	}
	store := a.m.CaptureStore()
	if store == nil {
		writeError(w, http.StatusNotFound, "no such capture")
		return
	}
	tok, _ := auth.TokenFromContext(r.Context())
	cid := r.PathValue("cid")
	info, err := store.GetInSession(s.Profile, s.ID, cid)
	if err != nil || info.TokenID != tok.ID {
		writeError(w, http.StatusNotFound, "no such capture")
		return
	}
	requestedFile := r.PathValue("file")
	f, seg, err := store.OpenSegment(s.Profile, s.ID, cid, requestedFile)
	if errors.Is(err, capture.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no such segment")
		return
	}
	if err != nil {
		a.internal(w, "opening a capture segment", err)
		return
	}
	defer func() { _ = f.Close() }()
	downloadName := seg.File
	if seg.VideoFile != "" && requestedFile == seg.VideoFile {
		downloadName = seg.VideoFile
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": downloadName}))
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, "", seg.End, f)
}

func (a *API) deleteCapture(w http.ResponseWriter, r *http.Request) {
	s, ok := a.session(w, r)
	if !ok {
		return
	}
	store := a.m.CaptureStore()
	if store == nil {
		writeError(w, http.StatusNotFound, "no such capture")
		return
	}
	tok, _ := auth.TokenFromContext(r.Context())
	cid := r.PathValue("cid")
	info, err := store.GetInSession(s.Profile, s.ID, cid)
	if err != nil || info.TokenID != tok.ID {
		writeError(w, http.StatusNotFound, "no such capture")
		return
	}
	err = store.Delete(s.Profile, s.ID, cid)
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, capture.ErrNotFound):
		writeError(w, http.StatusNotFound, "no such capture")
	case errors.Is(err, capture.ErrCaptureRunning):
		writeError(w, http.StatusConflict, "stop the capture before deleting it")
	default:
		a.internal(w, "deleting a capture", err)
	}
}
