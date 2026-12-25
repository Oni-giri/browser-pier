package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/pagetools"
)

// registerStorage adds the read-only site storage and service worker
// inspection routes. Both routes are agent routes (token-checked, scrubbed,
// refusing Idempotency-Key).
func (a *API) registerStorage(mux Router) {
	t := a.agent
	mux.Handle("POST /api/sessions/{id}/storage", t(pageTool(a, (*pagetools.Tools).Storage)))
	mux.Handle("GET /api/sessions/{id}/storage", t(a.storageGet))
}

func (a *API) storageGet(w http.ResponseWriter, r *http.Request) {
	s, ok := a.session(w, r)
	if !ok {
		return
	}
	var in pagetools.StorageIn
	q := r.URL.Query()
	for k := range q {
		if k != "area" && k != "areas" && k != "prefix" && k != "limit" {
			writeError(w, http.StatusBadRequest, "unknown query parameter: "+k)
			return
		}
	}
	for _, raw := range q["area"] {
		in.Areas = append(in.Areas, strings.TrimSpace(raw))
	}
	for _, raw := range q["areas"] {
		for part := range strings.SplitSeq(raw, ",") {
			in.Areas = append(in.Areas, strings.TrimSpace(part))
		}
	}
	if prefix := q.Get("prefix"); prefix != "" {
		in.Prefix = prefix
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
	out, err := a.tools.Storage(r.Context(), s, pagetools.Caller{TokenID: tok.ID, Agent: tok.Name}, in)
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
