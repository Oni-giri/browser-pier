package mcp

import (
	"context"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Oni-giri/browser-pier/internal/pagetools"
)

func (s *Server) addDebugTools(srv *sdk.Server) {
	sdk.AddTool(srv, &sdk.Tool{
		Name: "browser_debug",
		Description: "API mode only. Requires DevTools enabled on the profile. " +
			"Capture a bounded debugging session (console errors/warnings/exceptions, network status/failures/timing, and explicit mark, action, navigation and popup boundaries) on one selected tab across actions and navigations. " +
			"Actions: start (default 300s TTL, max 900s; optional disable_cache and bypass_service_worker are automatically restored; optional tab_id), status (optional after cursor and limit), mark (optional label), clear (clears buffered events and invalidates prior IDs), stop (detaches and keeps readable history until expiry). " +
			"Human takeover synchronously detaches, purges prior events and leaves only an intervention marker; capture never resumes automatically. Sites may detect an active capture.",
	}, s.debugSession)
	sdk.AddTool(srv, &sdk.Tool{
		Name: "browser_simulate",
		Description: "API mode only. Requires DevTools and your own active browser_debug capture. " +
			"Change the selected tab's CSS viewport, network conditions, HTTP cache or service worker bypass without changing browser identity. " +
			"Omitted options stay in effect. Returns effective values and a timeline marker. Stop or handoff restores normal operation.",
	}, s.simulate)
	sdk.AddTool(srv, &sdk.Tool{
		Name: "browser_request",
		Description: "API mode only. Requires DevTools enabled on the profile. " +
			"Inspect one captured HTTP request hop by its generation-scoped request_id from browser_network: hop-specific timing, redirect/preflight/CORS/CSP/transport/cache/auth-redirect evidence, and—when the actual hop origin is in the profile's trusted debugging origins—sanitized query parameters, request and response headers (preserving duplicates), JSON/form request payloads and bounded textual responses including API errors. " +
			"WebSocket and SSE streams include direction, timestamps, losses and sanitized trusted text. Binary data and server event IDs are omitted. " +
			"Disallowed origins return metadata only and never fetch bodies. Reports explicit unavailable reasons (disallowed, pending, evicted, oversized, binary, failed).",
	}, s.debugRequest)
}

type debugArgs struct {
	SessionID           string  `json:"session_id" jsonschema:"from start_browser"`
	Action              string  `json:"action" jsonschema:"start, status, mark, clear or stop"`
	TTLSeconds          *int    `json:"ttl_seconds,omitempty" jsonschema:"for start: capture lifetime in seconds, default 300 (5 minutes), min 1, max 900"`
	DisableCache        *bool   `json:"disable_cache,omitempty" jsonschema:"for start: disable browser HTTP cache during capture; automatically restored on stop, expiry or takeover"`
	BypassServiceWorker *bool   `json:"bypass_service_worker,omitempty" jsonschema:"for start: bypass service workers during capture; automatically restored on stop, expiry or takeover"`
	TabID               string  `json:"tab_id,omitempty" jsonschema:"for start: optional tab id such as t1 from tabs; omitted captures the active tab"`
	Label               *string `json:"label,omitempty" jsonschema:"for mark: short label for the boundary marker (1 to 120 characters, default mark)"`
	After               string  `json:"after,omitempty" jsonschema:"for status: generation-scoped event id cursor to read only newer events"`
	Limit               *int    `json:"limit,omitempty" jsonschema:"for status: maximum events to return, default 50, max 100"`
}

func (s *Server) debugSession(ctx context.Context, req *sdk.CallToolRequest, in debugArgs) (*sdk.CallToolResult, any, error) {
	return s.pageCall(ctx, req, in.SessionID, "debug", pagetools.DebugIn{
		Action:              in.Action,
		TTLSeconds:          in.TTLSeconds,
		DisableCache:        in.DisableCache,
		BypassServiceWorker: in.BypassServiceWorker,
		TabID:               in.TabID,
		Label:               in.Label,
		After:               in.After,
		Limit:               in.Limit,
	})
}

type requestArgs struct {
	SessionID string `json:"session_id" jsonschema:"from start_browser"`
	RequestID string `json:"request_id" jsonschema:"generation-scoped captured request id from browser_network (e.g. ab12-g1-r3)"`
}

func (s *Server) debugRequest(ctx context.Context, req *sdk.CallToolRequest, in requestArgs) (*sdk.CallToolResult, any, error) {
	return s.pageCall(ctx, req, in.SessionID, "request", pagetools.RequestIn{
		RequestID: in.RequestID,
	})
}

type simulateArgs struct {
	SessionID           string                `json:"session_id" jsonschema:"from start_browser"`
	Reset               bool                  `json:"reset,omitempty" jsonschema:"use alone to restore the original viewport, normal network and the cache and worker settings from capture start"`
	Viewport            *pagetools.ViewportIn `json:"viewport,omitempty" jsonschema:"width 200 to 3840 and height 200 to 2160 in CSS pixels"`
	ResetViewport       bool                  `json:"reset_viewport,omitempty" jsonschema:"restore the original viewport"`
	Offline             *bool                 `json:"offline,omitempty" jsonschema:"simulate a disconnected network"`
	LatencyMS           *int                  `json:"latency_ms,omitempty" jsonschema:"minimum latency in milliseconds, 0 to 30000"`
	DownloadKbps        *int                  `json:"download_kbps,omitempty" jsonschema:"download limit in kilobits per second, 0 (unlimited) to 1000000"`
	UploadKbps          *int                  `json:"upload_kbps,omitempty" jsonschema:"upload limit in kilobits per second, 0 (unlimited) to 1000000"`
	ResetNetwork        bool                  `json:"reset_network,omitempty" jsonschema:"go online and remove latency and throughput limits"`
	DisableCache        *bool                 `json:"disable_cache,omitempty" jsonschema:"disable the browser HTTP cache"`
	BypassServiceWorker *bool                 `json:"bypass_service_worker,omitempty" jsonschema:"bypass service workers"`
}

func (s *Server) simulate(ctx context.Context, req *sdk.CallToolRequest, in simulateArgs) (*sdk.CallToolResult, any, error) {
	return s.pageCall(ctx, req, in.SessionID, "simulate", pagetools.SimulateIn{
		Reset: in.Reset, Viewport: in.Viewport, ResetViewport: in.ResetViewport,
		Offline: in.Offline, LatencyMS: in.LatencyMS, DownloadKbps: in.DownloadKbps,
		UploadKbps: in.UploadKbps, ResetNetwork: in.ResetNetwork,
		DisableCache: in.DisableCache, BypassServiceWorker: in.BypassServiceWorker,
	})
}
