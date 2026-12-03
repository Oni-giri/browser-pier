package mcp

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// addCaptureTools registers the agent sound-capture tools: start_capture,
// capture_status, and stop_capture. None of their names, descriptions, or
// schemas may mention admin session archives.
func (s *Server) addCaptureTools(srv *sdk.Server) {
	sdk.AddTool(srv, &sdk.Tool{
		Name: "start_capture",
		Description: "Start capturing the browser's sound into standalone mono Opus-in-Ogg segments (up to 10 minutes each) so you can turn speech into text. " +
			"Returns at once; the profile's sound-capture switch must be enabled by the admin. " +
			"Keeps the browser from stopping as idle until the capture ends or reaches max_minutes (default 45, max 120). " +
			"Pauses automatically while a person has control or a handoff is open. " +
			"Call capture_status for finished segment download routes, and fetch them over HTTP with your token while it runs or after it ends.",
	}, s.startCapture)
	sdk.AddTool(srv, &sdk.Tool{
		Name: "capture_status",
		Description: "Check the state, length, size, finished segments, and any gaps of your sound capture on a session (works while running and after the session ends). " +
			"Returns HTTP download routes for finished segments, which you fetch with your token.",
	}, s.captureStatus)
	sdk.AddTool(srv, &sdk.Tool{
		Name: "stop_capture",
		Description: "Stop your active sound capture on a session and keep its files. " +
			"Returns the final status, finished segments, gaps, and HTTP download routes to fetch with your token.",
	}, s.stopCapture)
}

type startCaptureArgs struct {
	SessionID  string `json:"session_id" jsonschema:"from start_browser"`
	MaxMinutes *int   `json:"max_minutes,omitempty" jsonschema:"maximum capture length in minutes, 1 to 120; default 45"`
}

type captureSegmentOut struct {
	File  string    `json:"file"`
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	Bytes int64     `json:"bytes"`
	URL   string    `json:"url"`
}

type captureGapOut struct {
	Start  time.Time `json:"start"`
	End    time.Time `json:"end"`
	Reason string    `json:"reason"`
}

type captureOut struct {
	ID              string              `json:"id"`
	SessionID       string              `json:"session_id"`
	State           string              `json:"state"`
	StartedAt       time.Time           `json:"started_at"`
	EndedAt         *time.Time          `json:"ended_at"`
	MaxMinutes      int                 `json:"max_minutes"`
	StopReason      string              `json:"stop_reason"`
	DurationSeconds float64             `json:"duration_seconds"`
	TotalBytes      int64               `json:"total_bytes"`
	DownloadPrefix  string              `json:"download_prefix"`
	Segments        []captureSegmentOut `json:"segments"`
	Gaps            []captureGapOut     `json:"gaps"`
}

func capturePath(sessionID string) string {
	return "/api/sessions/" + url.PathEscape(sessionID) + "/capture"
}

func (s *Server) startCapture(ctx context.Context, req *sdk.CallToolRequest, in startCaptureArgs) (*sdk.CallToolResult, any, error) {
	var body any
	if in.MaxMinutes != nil {
		body = map[string]int{"max_minutes": *in.MaxMinutes}
	}
	var out captureOut
	if err := s.callJSON(ctx, req.Extra, "POST", capturePath(in.SessionID), body, &out); err != nil {
		return nil, nil, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Sound capture %s started (state: %s, max_minutes: %d).\n", out.ID, out.State, out.MaxMinutes)
	fmt.Fprintf(&b, "Segment download routes: GET %s/{file} with your token.\n", out.DownloadPrefix)
	b.WriteString("Call capture_status to see finished segments as they arrive, and stop_capture when done.")
	return text("%s", b.String()), nil, nil
}

func (s *Server) captureStatus(ctx context.Context, req *sdk.CallToolRequest, in sessionArgs) (*sdk.CallToolResult, any, error) {
	var out captureOut
	if err := s.callJSON(ctx, req.Extra, "GET", capturePath(in.SessionID), nil, &out); err != nil {
		return nil, nil, err
	}
	return text("%s", formatCaptureSummary(out)), nil, nil
}

func (s *Server) stopCapture(ctx context.Context, req *sdk.CallToolRequest, in sessionArgs) (*sdk.CallToolResult, any, error) {
	var out captureOut
	if err := s.callJSON(ctx, req.Extra, "DELETE", capturePath(in.SessionID), nil, &out); err != nil {
		return nil, nil, err
	}
	return text("Stopped sound capture %s; files kept.\n%s", out.ID, formatCaptureSummary(out)), nil, nil
}

func formatCaptureSummary(c captureOut) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Capture %s: %s", c.ID, c.State)
	if c.StopReason != "" {
		fmt.Fprintf(&b, " (%s)", c.StopReason)
	}
	fmt.Fprintf(&b, ", %.1f s, %d bytes (max %d min).\n", math.Max(0, c.DurationSeconds), c.TotalBytes, c.MaxMinutes)
	if len(c.Segments) == 0 {
		fmt.Fprintf(&b, "Segments: none finished yet (download route: GET %s/{file} with your token).", c.DownloadPrefix)
	} else {
		fmt.Fprintf(&b, "Segments (%d):", len(c.Segments))
		for _, seg := range c.Segments {
			fmt.Fprintf(&b, "\n- %s (%d bytes, %s to %s): GET %s",
				seg.File, seg.Bytes, seg.Start.UTC().Format(time.RFC3339), seg.End.UTC().Format(time.RFC3339), seg.URL)
		}
		b.WriteString("\nFetch segments over HTTP with your Authorization: Bearer token.")
	}
	if len(c.Gaps) > 0 {
		fmt.Fprintf(&b, "\nGaps (%d):", len(c.Gaps))
		for _, g := range c.Gaps {
			fmt.Fprintf(&b, "\n- %s: %s to %s", g.Reason, g.Start.UTC().Format(time.RFC3339), g.End.UTC().Format(time.RFC3339))
		}
	}
	return b.String()
}
