package mcp

import (
	"context"
	"errors"
	"net/http"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestCallRawReturnsContextErrWhenUnwritten(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		api: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			cancel()
			<-r.Context().Done()
		}),
	}
	extra := &sdk.RequestExtra{Header: http.Header{"Authorization": {"Bearer tok"}}}
	_, err := s.callRaw(ctx, extra, http.MethodPost, "/api/sessions/s1/snapshot", "application/json", nil, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("callRaw err = %v, want context.Canceled", err)
	}
}

func TestCallRawKeepsExplicit204WhenCancelledAfterWrite(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		api: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Screenshot-Error", "done")
			w.WriteHeader(http.StatusNoContent)
			cancel()
		}),
	}
	extra := &sdk.RequestExtra{Header: http.Header{"Authorization": {"Bearer tok"}}}
	reply, err := s.callRaw(ctx, extra, http.MethodPost, "/api/sessions/s1/computer", "application/json", nil, nil)
	if err != nil {
		t.Fatalf("callRaw err = %v, want nil", err)
	}
	if reply.status != http.StatusNoContent || reply.header.Get("X-Screenshot-Error") != "done" {
		t.Fatalf("got status=%d header=%q, want 204 / done", reply.status, reply.header.Get("X-Screenshot-Error"))
	}
}
