package ui

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

const (
	agentAccessDenied   = "DevTools settings require admin sign-in, not an agent token"
	noAdminDevToolsAuth = "admin sign-in required"
)

// requireAdminJSON guards admin-only JSON management endpoints. It rejects both
// agent Bearer tokens (even if accompanied by a cookie) and unauthenticated
// requests with a 401 JSON error rather than redirecting to /login.
func (u *UI) requireAdminJSON(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			writeAdminJSONError(w, http.StatusUnauthorized, agentAccessDenied)
			return
		}
		if !u.web.SignedIn(r) {
			writeAdminJSONError(w, http.StatusUnauthorized, noAdminDevToolsAuth)
			return
		}
		next(w, r)
	})
}

type devToolsSettingsJSON struct {
	Profile            string   `json:"profile"`
	DevTools           bool     `json:"devtools"`
	DevToolsOrigins    []string `json:"devtools_origins"`
	DevToolsAllOrigins bool     `json:"devtools_all_origins"`
	MetadataOnly       bool     `json:"metadata_only"`
	Running            bool     `json:"running"`
	Warning            string   `json:"warning,omitempty"`
}

// optionalField distinguishes omitted JSON fields from explicit null or zero values.
type optionalField[T any] struct {
	set   bool
	isNil bool
	val   T
}

func (o *optionalField[T]) UnmarshalJSON(b []byte) error {
	o.set = true
	if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		o.isNil = true
		return nil
	}
	return json.Unmarshal(b, &o.val)
}

type devToolsPatchJSON struct {
	DevTools           optionalField[bool]     `json:"devtools"`
	DevToolsOrigins    optionalField[[]string] `json:"devtools_origins"`
	DevToolsAllOrigins optionalField[bool]     `json:"devtools_all_origins"`
}

func (u *UI) devToolsSettingsOut(p profiles.Profile, running bool) devToolsSettingsJSON {
	origins := p.DevToolsOriginList()
	if origins == nil {
		origins = []string{}
	}
	out := devToolsSettingsJSON{
		Profile:            p.Name,
		DevTools:           p.DevTools,
		DevToolsOrigins:    origins,
		DevToolsAllOrigins: p.DevToolsAllOrigins,
		MetadataOnly:       p.DevToolsOriginPolicy().MetadataOnly(),
		Running:            running,
	}
	if p.DevToolsAllOrigins {
		out.Warning = profiles.DevToolsAllOriginsWarning
	}
	return out
}

func (u *UI) getProfileDevTools(w http.ResponseWriter, r *http.Request) {
	p, err := u.getProfile(r.Context(), r.PathValue("name"))
	if err != nil {
		writeAdminJSONError(w, http.StatusNotFound, "profile not found")
		return
	}
	_, running := u.m.Live(p.Name)
	writeAdminJSON(w, http.StatusOK, u.devToolsSettingsOut(p, running))
}

func (u *UI) patchProfileDevTools(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, err := u.getProfile(r.Context(), name); err != nil {
		writeAdminJSONError(w, http.StatusNotFound, "profile not found")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	var in devToolsPatchJSON
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		writeAdminJSONError(w, http.StatusBadRequest, "invalid JSON request body")
		return
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeAdminJSONError(w, http.StatusBadRequest, "request body must contain a single JSON object")
		return
	}
	if in.DevTools.isNil {
		writeAdminJSONError(w, http.StatusBadRequest, "devtools cannot be null; omit to keep or pass true/false")
		return
	}
	if in.DevToolsOrigins.isNil {
		writeAdminJSONError(w, http.StatusBadRequest, "devtools_origins cannot be null; omit to keep or pass [] to clear")
		return
	}
	if in.DevToolsAllOrigins.isNil {
		writeAdminJSONError(w, http.StatusBadRequest, "devtools_all_origins cannot be null; omit to keep or pass true/false")
		return
	}
	var canonOrigins string
	if in.DevToolsOrigins.set {
		var err error
		_, canonOrigins, err = profiles.ParseDevToolsOriginsList(in.DevToolsOrigins.val)
		if err != nil {
			writeAdminJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	// Hold the stopped profile across the read-modify-write so a concurrent
	// Start, Hold, or import cannot race with DevTools settings changes.
	release, err := u.m.Hold(name)
	if err != nil {
		if errors.Is(err, sessions.ErrProfileBusy) {
			writeAdminJSONError(w, http.StatusConflict, "stop the browser before changing DevTools settings")
			return
		}
		writeAdminJSONError(w, http.StatusConflict, err.Error())
		return
	}
	defer release()

	p, err := u.getProfile(r.Context(), name)
	if err != nil {
		writeAdminJSONError(w, http.StatusNotFound, "profile not found")
		return
	}
	if in.DevTools.set {
		p.DevTools = in.DevTools.val
	}
	if in.DevToolsOrigins.set {
		p.DevToolsOrigins = canonOrigins
	}
	if in.DevToolsAllOrigins.set {
		p.DevToolsAllOrigins = in.DevToolsAllOrigins.val
	}
	updated, err := u.m.Profiles().Update(r.Context(), p)
	if err != nil {
		if errors.Is(err, profiles.ErrNotFound) {
			writeAdminJSONError(w, http.StatusNotFound, "profile not found")
			return
		}
		u.log.Error("updating profile DevTools settings", "profile", p.Name, "err", err)
		writeAdminJSONError(w, http.StatusInternalServerError, "could not update DevTools settings")
		return
	}
	u.log.Info("profile DevTools settings updated via management API",
		"profile", updated.Name,
		"devtools", updated.DevTools,
		"devtools_origins_count", len(updated.DevToolsOriginList()),
		"devtools_all_origins", updated.DevToolsAllOrigins)
	writeAdminJSON(w, http.StatusOK, u.devToolsSettingsOut(updated, false))
}

func writeAdminJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"error":"internal error"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func writeAdminJSONError(w http.ResponseWriter, status int, msg string) {
	writeAdminJSON(w, status, map[string]string{"error": msg})
}
