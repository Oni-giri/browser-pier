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

// addCaptureTools registers the agent sound and video capture tools:
// start_capture, capture_status, and stop_capture. None of their names,
// descriptions, or schemas may mention admin session archives.
func (s *Server) addCaptureTools(srv *sdk.Server) {
	sdk.AddTool(srv, &sdk.Tool{
		Name: "start_capture",
		Description: "Start capturing the browser's sound (and optionally video with sound) into standalone segments (up to 10 minutes each): " +
			"mono Opus-in-Ogg (.ogg) for speech-to-text, and when video is true or region is set, paired H.264+Opus fragmented MP4 (.mp4) beside it. " +
			"Whole-screen video scales to 3/4 size at 5 fps; an explicit region is cropped at full 1:1 resolution (clamped and rounded down to even width and height >= 2). " +
			"Returns at once; the profile's sound-capture switch must be enabled by the admin. " +
			"Keeps the browser from stopping as idle until the capture ends or reaches max_minutes (default 45, max 120). " +
			"Pauses automatically while a person has control or a handoff is open. " +
			"Call capture_status for finished segment download routes, and fetch them over HTTP with your token while it runs or after it ends.",
	}, s.startCapture)
	sdk.AddTool(srv, &sdk.Tool{
		Name: "capture_status",
		Description: "Check the state, length, size, finished segments (.ogg and, for video captures, .mp4), and any gaps of your capture on a session (works while running and after the session ends). " +
			"Returns HTTP download routes for finished segments, which you fetch with your token.",
	}, s.captureStatus)
	sdk.AddTool(srv, &sdk.Tool{
		Name: "stop_capture",
		Description: "Stop your active capture on a session and keep its files. " +
			"Returns the final status, finished segments, gaps, and HTTP download routes to fetch with your token.",
	}, s.stopCapture)
}

type captureRegion struct {
	X      int `json:"x" jsonschema:"the region's left edge, in the last screenshot's pixels"`
	Y      int `json:"y" jsonschema:"the region's top edge"`
	Width  int `json:"width" jsonschema:"the region's width"`
	Height int `json:"height" jsonschema:"the region's height"`
}

type startCaptureArgs struct {
	SessionID  string         `json:"session_id" jsonschema:"from start_browser"`
	MaxMinutes *int           `json:"max_minutes,omitempty" jsonschema:"maximum capture length in minutes, 1 to 120; default 45"`
	Video      *bool          `json:"video,omitempty" jsonschema:"capture video with sound as fragmented MP4 alongside sound-only Ogg; implied when region is set"`
	Region     *captureRegion `json:"region,omitempty" jsonschema:"screen region to capture at full 1:1 resolution, in the last screenshot's pixels; implies video: true"`
}

type captureRegionOut struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

type captureSegmentOut struct {
	File       string    `json:"file"`
	Start      time.Time `json:"start"`
	End        time.Time `json:"end"`
	Bytes      int64     `json:"bytes"`
	URL        string    `json:"url"`
	VideoFile  string    `json:"video_file"`
	VideoBytes int64     `json:"video_bytes"`
	VideoURL   string    `json:"video_url"`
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
	Video           bool                `json:"video"`
	Region          *captureRegionOut   `json:"region"`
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

func (s *Server) captureSessionScreen(ctx context.Context, extra *sdk.RequestExtra, id string) (screen, error) {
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
		return screen{}, toolError("this browser's screen size isn't known; stop it and start it again, then start the capture")
	}
	return screen{W: out.Screen.Width, H: out.Screen.Height}, nil
}

func (s *Server) startCapture(ctx context.Context, req *sdk.CallToolRequest, in startCaptureArgs) (*sdk.CallToolResult, any, error) {
	if in.Region != nil {
		if in.Video != nil && !*in.Video {
			return nil, nil, toolError("region requires video: true")
		}
		if in.Region.Width <= 0 || in.Region.Height <= 0 {
			return nil, nil, toolError("give the region a width and a height")
		}
	}
	var body map[string]any
	if in.MaxMinutes != nil || in.Video != nil || in.Region != nil {
		body = map[string]any{}
		if in.MaxMinutes != nil {
			body["max_minutes"] = *in.MaxMinutes
		}
		if in.Video != nil {
			body["video"] = *in.Video
		}
		if r := in.Region; r != nil {
			sc, err := s.captureSessionScreen(ctx, req.Extra, in.SessionID)
			if err != nil {
				return nil, nil, err
			}
			// Convert screenshot pixels to screen pixels identically to zoom and watch.
			x, y := sc.ToScreen(r.X, r.Y)
			x2, y2 := sc.Scale(r.X+r.Width, r.Y+r.Height)
			body["region"] = map[string]int{"x": x, "y": y, "w": max(1, x2-x), "h": max(1, y2-y)}
		}
	}
	var out captureOut
	if err := s.callJSON(ctx, req.Extra, "POST", capturePath(in.SessionID), body, &out); err != nil {
		return nil, nil, err
	}
	var b strings.Builder
	switch {
	case out.Video && out.Region != nil:
		fmt.Fprintf(&b, "Video+sound capture %s started (state: %s, max_minutes: %d, region: %dx%d at (%d,%d) screen pixels).\n",
			out.ID, out.State, out.MaxMinutes, out.Region.W, out.Region.H, out.Region.X, out.Region.Y)
		fmt.Fprintf(&b, "Segment download routes: GET %s/{file} (.mp4 video+sound and .ogg sound-only) with your token.\n", out.DownloadPrefix)
	case out.Video:
		fmt.Fprintf(&b, "Video+sound capture %s started (state: %s, max_minutes: %d, whole screen).\n",
			out.ID, out.State, out.MaxMinutes)
		fmt.Fprintf(&b, "Segment download routes: GET %s/{file} (.mp4 video+sound and .ogg sound-only) with your token.\n", out.DownloadPrefix)
	default:
		fmt.Fprintf(&b, "Sound capture %s started (state: %s, max_minutes: %d).\n", out.ID, out.State, out.MaxMinutes)
		fmt.Fprintf(&b, "Segment download routes: GET %s/{file} with your token.\n", out.DownloadPrefix)
	}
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
	kind := "sound"
	if out.Video {
		kind = "video+sound"
	}
	return text("Stopped %s capture %s; files kept.\n%s", kind, out.ID, formatCaptureSummary(out)), nil, nil
}

func formatCaptureSummary(c captureOut) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Capture %s: %s", c.ID, c.State)
	if c.StopReason != "" {
		fmt.Fprintf(&b, " (%s)", c.StopReason)
	}
	if c.Video {
		if c.Region != nil {
			fmt.Fprintf(&b, ", video+sound %dx%d at (%d,%d)", c.Region.W, c.Region.H, c.Region.X, c.Region.Y)
		} else {
			b.WriteString(", video+sound (whole screen)")
		}
	}
	fmt.Fprintf(&b, ", %.1f s, %d bytes (max %d min).\n", math.Max(0, c.DurationSeconds), c.TotalBytes, c.MaxMinutes)
	if len(c.Segments) == 0 {
		if c.Video {
			fmt.Fprintf(&b, "Segments: none finished yet (download routes: GET %s/{file} for .mp4 and .ogg with your token).", c.DownloadPrefix)
		} else {
			fmt.Fprintf(&b, "Segments: none finished yet (download route: GET %s/{file} with your token).", c.DownloadPrefix)
		}
	} else {
		fmt.Fprintf(&b, "Segments (%d):", len(c.Segments))
		for _, seg := range c.Segments {
			startStr := seg.Start.UTC().Format(time.RFC3339)
			endStr := seg.End.UTC().Format(time.RFC3339)
			switch {
			case seg.File != "" && seg.VideoFile != "":
				fmt.Fprintf(&b, "\n- %s (%d bytes, %s to %s): GET %s", seg.File, seg.Bytes, startStr, endStr, seg.URL)
				fmt.Fprintf(&b, "\n  video: %s (%d bytes): GET %s", seg.VideoFile, seg.VideoBytes, seg.VideoURL)
			case seg.File != "":
				fmt.Fprintf(&b, "\n- %s (%d bytes, %s to %s): GET %s", seg.File, seg.Bytes, startStr, endStr, seg.URL)
			case seg.VideoFile != "":
				fmt.Fprintf(&b, "\n- %s (%d bytes, %s to %s): GET %s", seg.VideoFile, seg.VideoBytes, startStr, endStr, seg.VideoURL)
			}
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
