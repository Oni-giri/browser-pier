package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/pagetools"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// registerDebug adds the bounded debugging session and request inspection
// routes. Every route is an agent route (token-checked, scrubbed, refusing
// Idempotency-Key).
func (a *API) registerDebug(mux Router) {
	t := a.agent
	mux.Handle("POST /api/sessions/{id}/debug", t(pageTool(a, (*pagetools.Tools).Debug)))
	mux.Handle("GET /api/sessions/{id}/debug", t(a.debugStatus))
	mux.Handle("POST /api/sessions/{id}/simulate", t(pageTool(a, (*pagetools.Tools).Simulate)))
	status := pageTool(a, func(tools *pagetools.Tools, ctx context.Context, s sessions.Session, who pagetools.Caller, _ struct{}) (string, error) {
		return tools.SimulateStatus(ctx, s, who)
	})
	mux.Handle("GET /api/sessions/{id}/simulate", t(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			writeError(w, http.StatusBadRequest, "unknown query parameters")
			return
		}
		status(w, r)
	}))
	mux.Handle("POST /api/sessions/{id}/request", t(pageTool(a, (*pagetools.Tools).Request)))
	mux.Handle("GET /api/sessions/{id}/requests/{request_id}", t(a.debugRequest))
}

func (a *API) debugStatus(w http.ResponseWriter, r *http.Request) {
	s, ok := a.session(w, r)
	if !ok {
		return
	}
	in := pagetools.DebugIn{Action: "status"}
	q := r.URL.Query()
	for k := range q {
		if k != "after" && k != "limit" {
			writeError(w, http.StatusBadRequest, "unknown query parameter: "+k)
			return
		}
	}
	if after := q.Get("after"); after != "" {
		in.After = after
	}
	if rawLimit := q.Get("limit"); rawLimit != "" {
		n, err := strconv.Atoi(rawLimit)
		if err != nil {
			writeError(w, http.StatusBadRequest, "limit: want an integer")
			return
		}
		in.Limit = &n
	}
	tok, _ := auth.TokenFromContext(r.Context())
	out, err := a.tools.Debug(r.Context(), s, pagetools.Caller{TokenID: tok.ID, Agent: tok.Name}, in)
	var pe *pagetools.Error
	switch {
	case errors.As(err, &pe):
		writeError(w, pe.Status, pe.Msg)
		return
	case err != nil && (r.Context().Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)):
		writeError(w, http.StatusConflict, "the caller went away")
		return
	case err != nil:
		a.pageInternal(w, s, "a page tool", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"text": out})
}

func (a *API) debugRequest(w http.ResponseWriter, r *http.Request) {
	s, ok := a.session(w, r)
	if !ok {
		return
	}
	if len(r.URL.Query()) > 0 {
		writeError(w, http.StatusBadRequest, "unknown query parameters")
		return
	}
	tok, _ := auth.TokenFromContext(r.Context())
	out, err := a.tools.Request(r.Context(), s, pagetools.Caller{TokenID: tok.ID, Agent: tok.Name}, pagetools.RequestIn{
		RequestID: r.PathValue("request_id"),
	})
	var pe *pagetools.Error
	switch {
	case errors.As(err, &pe):
		writeError(w, pe.Status, pe.Msg)
		return
	case err != nil && (r.Context().Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)):
		writeError(w, http.StatusConflict, "the caller went away")
		return
	case err != nil:
		a.pageInternal(w, s, "a page tool", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"text": out})
}
