package mcp

import (
	"context"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Oni-giri/browser-pier/internal/pagetools"
)

func (s *Server) addStorageTools(srv *sdk.Server) {
	sdk.AddTool(srv, &sdk.Tool{
		Name: "browser_storage",
		Description: "API mode only. Requires DevTools enabled and an approved trusted debugging origin on the profile. " +
			"Read-only inspection of the active tab's current approved origin: bounded localStorage and sessionStorage keys with sanitized values, cookie metadata only (values are never exposed), and same-origin service worker scope and lifecycle state. " +
			"Refuses blocked or opaque origins and fails closed if the document navigates or changes origin during inspection.",
	}, s.storage)
}

type storageArgs struct {
	SessionID string   `json:"session_id" jsonschema:"from start_browser"`
	Areas     []string `json:"areas,omitempty" jsonschema:"optional areas to inspect: local_storage, session_storage, cookies, service_workers; omitted inspects all four"`
	Prefix    string   `json:"prefix,omitempty" jsonschema:"optional exact prefix filter for storage keys and cookie names (at most 128 bytes)"`
	Limit     *int     `json:"limit,omitempty" jsonschema:"maximum items per area, default 30, min 1, max 100"`
}

func (s *Server) storage(ctx context.Context, req *sdk.CallToolRequest, in storageArgs) (*sdk.CallToolResult, any, error) {
	return s.pageCall(ctx, req, in.SessionID, "storage", pagetools.StorageIn{
		Areas:  in.Areas,
		Prefix: in.Prefix,
		Limit:  in.Limit,
	})
}
