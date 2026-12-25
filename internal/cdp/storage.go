package cdp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	maxRawCookies          = 500
	maxCookieReplyBytes    = 2 << 20 // 2 MiB
	maxSWWireBytes         = 64 << 10
	maxSWRegistrations     = 64
	maxSWVersions          = 128
	swDisableTimeout       = 1500 * time.Millisecond
	defaultSWSettleTimeout = 50 * time.Millisecond
)

// swSettleDelay bounds the brief pause after ServiceWorker.enable so Chromium's
// initial registration/version replay events are received before disabling.
// Tests may shorten it.
var swSettleDelay = defaultSWSettleTimeout

// WithStorage authorizes read-only cookie metadata (Network.getCookies,
// never decoding values) and same-origin service worker inspection
// (ServiceWorker.enable/disable) on a short-lived page-tools connection.
// Generic Call still rejects Network.getCookies, ServiceWorker.enable,
// ServiceWorker.disable and every Storage.* method.
func WithStorage(base *AllowList) *AllowList {
	if base == nil {
		return nil
	}
	a := *base
	a.storage = true
	return &a
}

// CookiePartitionKey is the storage-partition metadata of a partitioned cookie.
type CookiePartitionKey struct {
	TopLevelSite         string
	HasCrossSiteAncestor bool
}

// CookieMetadata holds non-secret cookie attributes returned by Network.getCookies.
// Cookie values and raw sizes are intentionally absent and never decoded.
type CookieMetadata struct {
	Name         string
	Domain       string
	Path         string
	Expires      float64
	HTTPOnly     bool
	Secure       bool
	Session      bool
	SameSite     string
	Priority     string
	SourceScheme string
	PartitionKey *CookiePartitionKey
}

// CookieMetadataResult summarizes a bounded Network.getCookies metadata query.
type CookieMetadataResult struct {
	Cookies   []CookieMetadata
	Total     int
	Truncated bool
}

type wirePartitionKey struct {
	TopLevelSite         string
	HasCrossSiteAncestor bool
	present              bool
}

func (p *wirePartitionKey) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '"' {
		var site string
		if err := json.Unmarshal(trimmed, &site); err != nil {
			return err
		}
		if site != "" {
			p.TopLevelSite = site
			p.present = true
		}
		return nil
	}
	var obj struct {
		TopLevelSite         string `json:"topLevelSite"`
		HasCrossSiteAncestor bool   `json:"hasCrossSiteAncestor"`
	}
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return err
	}
	if obj.TopLevelSite != "" || obj.HasCrossSiteAncestor {
		p.TopLevelSite = obj.TopLevelSite
		p.HasCrossSiteAncestor = obj.HasCrossSiteAncestor
		p.present = true
	}
	return nil
}

// wireCookieMeta intentionally omits value and size so cookie values are never
// decoded into Go strings or memory.
type wireCookieMeta struct {
	Name         string            `json:"name"`
	Domain       string            `json:"domain"`
	Path         string            `json:"path"`
	Expires      float64           `json:"expires"`
	HTTPOnly     bool              `json:"httpOnly"`
	Secure       bool              `json:"secure"`
	Session      bool              `json:"session"`
	SameSite     string            `json:"sameSite"`
	Priority     string            `json:"priority"`
	SourceScheme string            `json:"sourceScheme"`
	PartitionKey *wirePartitionKey `json:"partitionKey"`
}

// CookieMetadata queries Network.getCookies scoped to the given URLs and
// decodes only non-secret cookie metadata (never values or sizes).
func (t *Target) CookieMetadata(ctx context.Context, urls []string) (CookieMetadataResult, error) {
	if t == nil || t.c == nil || t.SessionID == "" {
		return CookieMetadataResult{}, fmt.Errorf("%w: %w", ErrNotSent, ErrClosed)
	}
	c := t.c
	if c.allow == nil || !c.allow.storage {
		return CookieMetadataResult{}, fmt.Errorf("%w: %w: Network.getCookies", ErrNotSent, ErrNotAllowed)
	}
	if len(urls) == 0 {
		return CookieMetadataResult{}, fmt.Errorf("%w: cookie metadata query requires at least one URL", ErrNotSent)
	}
	for _, u := range urls {
		if _, ok := storageHTTPOrigin(u); !ok {
			return CookieMetadataResult{}, fmt.Errorf("%w: invalid cookie query URL", ErrNotSent)
		}
	}
	rawParams, err := json.Marshal(struct {
		URLs []string `json:"urls"`
	}{URLs: urls})
	if err != nil {
		return CookieMetadataResult{}, err
	}
	var resp struct {
		Cookies []wireCookieMeta `json:"cookies"`
	}
	if err := c.sendBounded(ctx, t.SessionID, "Network.getCookies", rawParams, maxCookieReplyBytes, &resp); err != nil {
		return CookieMetadataResult{}, err
	}
	total := len(resp.Cookies)
	truncated := total > maxRawCookies
	n := min(total, maxRawCookies)
	out := make([]CookieMetadata, 0, n)
	for _, w := range resp.Cookies[:n] {
		m := CookieMetadata{
			Name:         w.Name,
			Domain:       w.Domain,
			Path:         w.Path,
			Expires:      w.Expires,
			HTTPOnly:     w.HTTPOnly,
			Secure:       w.Secure,
			Session:      w.Session,
			SameSite:     w.SameSite,
			Priority:     w.Priority,
			SourceScheme: w.SourceScheme,
		}
		if w.PartitionKey != nil && w.PartitionKey.present {
			m.PartitionKey = &CookiePartitionKey{
				TopLevelSite:         w.PartitionKey.TopLevelSite,
				HasCrossSiteAncestor: w.PartitionKey.HasCrossSiteAncestor,
			}
		}
		out = append(out, m)
	}
	return CookieMetadataResult{
		Cookies:   out,
		Total:     total,
		Truncated: truncated,
	}, nil
}

// ServiceWorkerRegistration is one active same-origin service worker
// registration reported by CDP's ServiceWorker domain.
type ServiceWorkerRegistration struct {
	RegistrationID string
	ScopeURL       string
}

// ServiceWorkerVersion is one same-origin service worker version's lifecycle state.
type ServiceWorkerVersion struct {
	VersionID         string
	RegistrationID    string
	ScriptURL         string
	RunningStatus     string
	Status            string
	ControlledClients int
}

// ServiceWorkerSnapshot holds bounded same-origin service worker registrations
// and versions collected from a short-lived ServiceWorker.enable/disable window.
type ServiceWorkerSnapshot struct {
	Registrations []ServiceWorkerRegistration
	Versions      []ServiceWorkerVersion
	Truncated     bool
	Available     bool
}

func isServiceWorkerEvent(method string) bool {
	return method == "ServiceWorker.workerRegistrationUpdated" || method == "ServiceWorker.workerVersionUpdated"
}

type swCollector struct {
	session   string
	origin    string
	regs      map[string]ServiceWorkerRegistration
	vers      map[string]ServiceWorkerVersion
	truncated bool
}

func (s *swCollector) record(method string, data []byte) {
	if len(data) > maxSWWireBytes {
		s.truncated = true
		return
	}
	switch method {
	case "ServiceWorker.workerRegistrationUpdated":
		var env struct {
			SessionID string `json:"sessionId"`
			Params    struct {
				Registrations []struct {
					RegistrationID string `json:"registrationId"`
					ScopeURL       string `json:"scopeURL"`
					IsDeleted      bool   `json:"isDeleted"`
				} `json:"registrations"`
			} `json:"params"`
		}
		if json.Unmarshal(data, &env) != nil || env.SessionID != s.session {
			return
		}
		for _, r := range env.Params.Registrations {
			if r.RegistrationID == "" {
				continue
			}
			if r.IsDeleted {
				delete(s.regs, r.RegistrationID)
				for vid, v := range s.vers {
					if v.RegistrationID == r.RegistrationID {
						delete(s.vers, vid)
					}
				}
				continue
			}
			orig, ok := storageHTTPOrigin(r.ScopeURL)
			if !ok || orig != s.origin {
				continue
			}
			if _, exists := s.regs[r.RegistrationID]; !exists && len(s.regs) >= maxSWRegistrations {
				s.truncated = true
				continue
			}
			s.regs[r.RegistrationID] = ServiceWorkerRegistration{
				RegistrationID: r.RegistrationID,
				ScopeURL:       r.ScopeURL,
			}
		}
	case "ServiceWorker.workerVersionUpdated":
		var env struct {
			SessionID string `json:"sessionId"`
			Params    struct {
				Versions []struct {
					VersionID         string   `json:"versionId"`
					RegistrationID    string   `json:"registrationId"`
					ScriptURL         string   `json:"scriptURL"`
					RunningStatus     string   `json:"runningStatus"`
					Status            string   `json:"status"`
					ControlledClients []string `json:"controlledClients"`
				} `json:"versions"`
			} `json:"params"`
		}
		if json.Unmarshal(data, &env) != nil || env.SessionID != s.session {
			return
		}
		for _, v := range env.Params.Versions {
			if v.VersionID == "" || v.RegistrationID == "" {
				continue
			}
			orig, ok := storageHTTPOrigin(v.ScriptURL)
			if !ok || orig != s.origin {
				continue
			}
			if _, exists := s.vers[v.VersionID]; !exists && len(s.vers) >= maxSWVersions {
				s.truncated = true
				continue
			}
			s.vers[v.VersionID] = ServiceWorkerVersion{
				VersionID:         v.VersionID,
				RegistrationID:    v.RegistrationID,
				ScriptURL:         v.ScriptURL,
				RunningStatus:     v.RunningStatus,
				Status:            v.Status,
				ControlledClients: len(v.ControlledClients),
			}
		}
	}
}

// ServiceWorkers opens a bounded ServiceWorker.enable/disable window on target
// t and collects registrations and versions strictly matching approvedOrigin.
// ServiceWorker.disable is always sent before returning.
func (t *Target) ServiceWorkers(ctx context.Context, approvedOrigin string) (ServiceWorkerSnapshot, error) {
	if t == nil || t.c == nil || t.SessionID == "" {
		return ServiceWorkerSnapshot{}, fmt.Errorf("%w: %w", ErrNotSent, ErrClosed)
	}
	c := t.c
	if c.allow == nil || !c.allow.storage {
		return ServiceWorkerSnapshot{}, fmt.Errorf("%w: %w: ServiceWorker.enable", ErrNotSent, ErrNotAllowed)
	}
	canonOrigin, ok := storageHTTPOrigin(approvedOrigin)
	if !ok {
		return ServiceWorkerSnapshot{}, fmt.Errorf("%w: invalid approved origin", ErrNotSent)
	}
	col := &swCollector{
		session: t.SessionID,
		origin:  canonOrigin,
		regs:    map[string]ServiceWorkerRegistration{},
		vers:    map[string]ServiceWorkerVersion{},
	}
	c.mu.Lock()
	if c.sw != nil || c.err != nil {
		c.mu.Unlock()
		return ServiceWorkerSnapshot{}, errors.New("service worker inspection unavailable")
	}
	c.sw = col
	c.mu.Unlock()

	enabled := false
	disabled := false
	defer func() {
		if enabled && !disabled {
			dctx, cancel := context.WithTimeout(context.Background(), swDisableTimeout)
			_ = c.send(dctx, t.SessionID, "ServiceWorker.disable", []byte("{}"), nil)
			cancel()
		}
		c.mu.Lock()
		if c.sw == col {
			c.sw = nil
		}
		c.mu.Unlock()
	}()

	if err := c.send(ctx, t.SessionID, "ServiceWorker.enable", []byte("{}"), nil); err != nil {
		return ServiceWorkerSnapshot{}, err
	}
	enabled = true

	if swSettleDelay > 0 {
		timer := time.NewTimer(swSettleDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ServiceWorkerSnapshot{}, ctx.Err()
		case <-c.Done():
			timer.Stop()
			return ServiceWorkerSnapshot{}, ErrClosed
		case <-timer.C:
		}
	}

	// Disable before detaching the collector so events flushed prior to the
	// disable acknowledgment are still captured cleanly.
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), swDisableTimeout)
	_ = c.send(dctx, t.SessionID, "ServiceWorker.disable", []byte("{}"), nil)
	cancel()
	disabled = true

	c.mu.Lock()
	regs := make([]ServiceWorkerRegistration, 0, len(col.regs))
	for _, r := range col.regs {
		regs = append(regs, r)
	}
	vers := make([]ServiceWorkerVersion, 0, len(col.vers))
	for _, v := range col.vers {
		if _, ok := col.regs[v.RegistrationID]; ok {
			vers = append(vers, v)
		}
	}
	truncated := col.truncated
	if c.sw == col {
		c.sw = nil
	}
	c.mu.Unlock()

	slices.SortFunc(regs, func(a, b ServiceWorkerRegistration) int {
		if a.ScopeURL != b.ScopeURL {
			return strings.Compare(a.ScopeURL, b.ScopeURL)
		}
		return strings.Compare(a.RegistrationID, b.RegistrationID)
	})
	slices.SortFunc(vers, func(a, b ServiceWorkerVersion) int {
		if a.RegistrationID != b.RegistrationID {
			return strings.Compare(a.RegistrationID, b.RegistrationID)
		}
		if a.ScriptURL != b.ScriptURL {
			return strings.Compare(a.ScriptURL, b.ScriptURL)
		}
		return strings.Compare(a.VersionID, b.VersionID)
	})

	return ServiceWorkerSnapshot{
		Registrations: regs,
		Versions:      vers,
		Truncated:     truncated,
		Available:     true,
	}, nil
}

// storageHTTPOrigin extracts a canonical lowercase "scheme://host[:port]"
// origin for http/https URLs, stripping default ports (80/443) and rejecting
// opaque schemes, userinfo or malformed hosts.
func storageHTTPOrigin(raw string) (string, bool) {
	if raw == "" || strings.ContainsAny(raw, "\r\n\t \\") {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Host == "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", false
	}
	port := u.Port()
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", false
		}
		if (scheme == "http" && n == 80) || (scheme == "https" && n == 443) {
			port = ""
		} else {
			port = strconv.Itoa(n)
		}
	}
	if port != "" {
		return scheme + "://" + net.JoinHostPort(host, port), true
	}
	if strings.Contains(host, ":") {
		return scheme + "://[" + host + "]", true
	}
	return scheme + "://" + host, true
}
