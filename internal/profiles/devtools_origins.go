package profiles

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// MaxDevToolsOrigins caps how many explicit trusted debugging origins a profile
// may configure.
const MaxDevToolsOrigins = 32

// maxDevToolsOriginLen caps a single origin string before parsing.
const maxDevToolsOriginLen = 256

// DevToolsAllOriginsWarning explains the isolated-development risk of allowing
// all HTTP(S) origins for richer DevTools inspection.
const DevToolsAllOriginsWarning = "Isolated development only: allowing all HTTP(S) origins lets DevTools inspect sanitized payloads from every site this profile visits, including third-party and SSO traffic. Leave off for profiles that touch real accounts."

// ParseDevToolsOrigin validates and canonicalizes a single HTTP(S) origin
// (scheme://host[:port]). It rejects non-HTTP(S) schemes, paths, queries,
// fragments, userinfo, wildcards, backslashes, percent-encoding, IPv6 zone
// identifiers, non-canonical IPv4 forms, trailing dots, and control or
// non-ASCII characters. Default ports (:80 for http, :443 for https) are
// omitted in the canonical form, and IPv6 literals are canonicalized per
// RFC 5952.
func ParseDevToolsOrigin(raw string) (string, error) {
	s := strings.Trim(raw, " \t")
	if s == "" {
		return "", errors.New("trusted debugging origin cannot be empty")
	}
	if len(s) > maxDevToolsOriginLen {
		return "", errors.New("trusted debugging origin is too long")
	}
	for i := range len(s) {
		b := s[i]
		if b < 0x21 || b > 0x7e {
			return "", errors.New("trusted debugging origins must contain only printable ASCII characters without spaces")
		}
		switch b {
		case '\\', '?', '#', '@', '*', '%', ',', ';', '\'', '"', '<', '>':
			return "", errors.New("trusted debugging origins must be exact http:// or https:// origins without credentials, paths, queries, fragments, or wildcards")
		}
	}
	idx := strings.Index(s, "://")
	if idx <= 0 {
		return "", errors.New("trusted debugging origins must start with http:// or https://")
	}
	scheme := strings.ToLower(s[:idx])
	if scheme != "http" && scheme != "https" {
		return "", errors.New("trusted debugging origins must use http:// or https://")
	}
	authority := s[idx+3:]
	if authority == "" {
		return "", errors.New("trusted debugging origin is missing a host")
	}
	if strings.ContainsRune(authority, '/') {
		return "", errors.New("trusted debugging origins must not include a path or trailing slash")
	}

	var canonHost string
	var port int
	var err error
	if strings.HasPrefix(authority, "[") {
		closeIdx := strings.IndexByte(authority, ']')
		if closeIdx < 0 {
			return "", errors.New("trusted debugging origin has an unclosed IPv6 literal")
		}
		ipText := authority[1:closeIdx]
		rest := authority[closeIdx+1:]
		if ipText == "" || strings.ContainsAny(ipText, "[]%") {
			return "", errors.New("trusted debugging origin has an invalid IPv6 host")
		}
		addr, parseErr := netip.ParseAddr(ipText)
		if parseErr != nil || !addr.Is6() || addr.Zone() != "" {
			return "", errors.New("trusted debugging origin has an invalid IPv6 host")
		}
		if rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return "", errors.New("trusted debugging origin has invalid characters after IPv6 host")
			}
			port, err = parseOriginPort(rest[1:])
			if err != nil {
				return "", err
			}
		}
		canonHost = "[" + addr.String() + "]"
	} else {
		if strings.ContainsAny(authority, "[]") {
			return "", errors.New("trusted debugging origin has an invalid host")
		}
		host := authority
		if colon := strings.IndexByte(authority, ':'); colon >= 0 {
			if strings.IndexByte(authority[colon+1:], ':') >= 0 {
				return "", errors.New("trusted debugging origin IPv6 addresses must be enclosed in brackets")
			}
			port, err = parseOriginPort(authority[colon+1:])
			if err != nil {
				return "", err
			}
			host = authority[:colon]
		}
		canonHost, err = canonicalOriginHost(host)
		if err != nil {
			return "", err
		}
	}

	if (scheme == "http" && port == 80) || (scheme == "https" && port == 443) {
		port = 0
	}
	if port > 0 {
		return scheme + "://" + canonHost + ":" + strconv.Itoa(port), nil
	}
	return scheme + "://" + canonHost, nil
}

func parseOriginPort(raw string) (int, error) {
	if raw == "" || len(raw) > 5 || raw[0] == '0' {
		return 0, errors.New("trusted debugging origin has an invalid port")
	}
	for i := range len(raw) {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, errors.New("trusted debugging origin has an invalid port")
		}
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 65535 {
		return 0, errors.New("trusted debugging origin port must be between 1 and 65535")
	}
	return n, nil
}

func canonicalOriginHost(raw string) (string, error) {
	host := strings.ToLower(raw)
	if host == "" || len(host) > 253 {
		return "", errors.New("trusted debugging origin has an invalid host")
	}
	if strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") {
		return "", errors.New("trusted debugging origin host cannot start or end with a dot")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if !addr.Is4() {
			return "", errors.New("trusted debugging origin has an invalid host")
		}
		return addr.String(), nil
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return "", errors.New("trusted debugging origin has an invalid host")
		}
		for i := range len(label) {
			c := label[i]
			ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || (c == '-' && i > 0 && i < len(label)-1)
			if !ok {
				return "", errors.New("trusted debugging origin has an invalid host")
			}
		}
	}
	// Reject non-canonical IPv4 obfuscations (decimal integer, short form like
	// 127.1, octal like 0177.0.0.1, hex like 0x7f000001).
	last := labels[len(labels)-1]
	if isAllDigits(last) || isHexNumberLabel(last) {
		return "", errors.New("trusted debugging origin must use a hostname or canonical IPv4/IPv6 address")
	}
	return host, nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isHexNumberLabel(s string) bool {
	if len(s) < 3 || !strings.HasPrefix(s, "0x") {
		return false
	}
	for i := 2; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ParseDevToolsOriginsList validates, canonicalizes, and deduplicates a slice
// of explicit trusted debugging origins.
func ParseDevToolsOriginsList(items []string) ([]string, string, error) {
	if len(items) == 0 {
		return nil, "", nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		origin, err := ParseDevToolsOrigin(item)
		if err != nil {
			return nil, "", err
		}
		if _, dup := seen[origin]; dup {
			continue
		}
		if len(out) >= MaxDevToolsOrigins {
			return nil, "", fmt.Errorf("at most %d trusted debugging origins may be configured", MaxDevToolsOrigins)
		}
		seen[origin] = struct{}{}
		out = append(out, origin)
	}
	return out, strings.Join(out, "\n"), nil
}

// ParseDevToolsOriginsText parses newline-separated trusted debugging origins
// (as entered in the web UI or stored in the database). Blank lines are
// ignored.
func ParseDevToolsOriginsText(raw string) ([]string, string, error) {
	if raw == "" {
		return nil, "", nil
	}
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	if strings.ContainsRune(raw, '\r') {
		return nil, "", errors.New("trusted debugging origins contain invalid line endings")
	}
	var items []string
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.Trim(line, " \t")
		if trimmed == "" {
			continue
		}
		items = append(items, trimmed)
	}
	return ParseDevToolsOriginsList(items)
}

// ExtractHTTPOrigin extracts and canonicalizes the HTTP(S) origin of a runtime
// URL. It fails closed on opaque origins (null, about:, data:, blob:, file:),
// non-HTTP(S) schemes, relative URLs, userinfo-bearing URLs, backslashes in
// the authority, or malformed URLs.
func ExtractHTTPOrigin(rawURL string) (string, bool) {
	if rawURL == "" || len(rawURL) > 8192 {
		return "", false
	}
	for i := range len(rawURL) {
		b := rawURL[i]
		if b <= 0x1f || b == 0x7f {
			return "", false
		}
	}
	idx := strings.Index(rawURL, "://")
	if idx <= 0 {
		return "", false
	}
	scheme := strings.ToLower(rawURL[:idx])
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	rest := rawURL[idx+3:]
	authority := rest
	if cut := strings.IndexAny(rest, "/?#"); cut >= 0 {
		authority = rest[:cut]
	}
	origin, err := ParseDevToolsOrigin(scheme + "://" + authority)
	if err != nil {
		return "", false
	}
	return origin, true
}

// ResolveRedirectURL resolves a redirect Location value against baseURL and
// fails closed if either URL is opaque, non-HTTP(S), malformed, carries
// backslashes, or carries userinfo.
func ResolveRedirectURL(baseURL, location string) (string, bool) {
	if _, ok := ExtractHTTPOrigin(baseURL); !ok {
		return "", false
	}
	if location == "" || len(location) > 8192 || strings.ContainsRune(location, '\\') {
		return "", false
	}
	for i := range len(location) {
		b := location[i]
		if b <= 0x1f || b == 0x7f {
			return "", false
		}
	}
	base, err := url.Parse(baseURL)
	if err != nil || base.User != nil {
		return "", false
	}
	ref, err := url.Parse(location)
	if err != nil || ref.User != nil {
		return "", false
	}
	resolved := base.ResolveReference(ref)
	if resolved.User != nil {
		return "", false
	}
	out := resolved.String()
	if _, ok := ExtractHTTPOrigin(out); !ok {
		return "", false
	}
	return out, true
}

// DevToolsOriginPolicy evaluates whether runtime URLs and redirect chains fall
// within a profile's trusted debugging origin scope. The zero value grants
// nothing (metadata only).
type DevToolsOriginPolicy struct {
	enabled    bool
	allOrigins bool
	origins    map[string]struct{}
	list       []string
}

// NewDevToolsOriginPolicy builds a validated DevToolsOriginPolicy. When enabled
// is false, the resulting policy denies all origins regardless of allOrigins or
// origins.
func NewDevToolsOriginPolicy(enabled, allOrigins bool, origins []string) (DevToolsOriginPolicy, error) {
	list, _, err := ParseDevToolsOriginsList(origins)
	if err != nil {
		return DevToolsOriginPolicy{}, err
	}
	if !enabled {
		return DevToolsOriginPolicy{}, nil
	}
	set := make(map[string]struct{}, len(list))
	for _, o := range list {
		set[o] = struct{}{}
	}
	return DevToolsOriginPolicy{
		enabled:    true,
		allOrigins: allOrigins,
		origins:    set,
		list:       list,
	}, nil
}

// Enabled reports whether DevTools are enabled on the profile.
func (p DevToolsOriginPolicy) Enabled() bool { return p.enabled }

// AllOrigins reports whether explicit all-origins debugging is active.
func (p DevToolsOriginPolicy) AllOrigins() bool { return p.enabled && p.allOrigins }

// MetadataOnly reports whether the policy restricts debugging to metadata only
// (DevTools disabled, or no explicit origins and all-origins off).
func (p DevToolsOriginPolicy) MetadataOnly() bool {
	return !p.enabled || (!p.allOrigins && len(p.origins) == 0)
}

// Origins returns a copy of the configured canonical trusted origins.
func (p DevToolsOriginPolicy) Origins() []string {
	if !p.enabled || len(p.list) == 0 {
		return nil
	}
	return slices.Clone(p.list)
}

// AllowsOrigin reports whether a standalone origin string (such as a document's
// securityOrigin) is trusted. Opaque ("null"), malformed, and non-HTTP(S)
// origins always return false, even when AllOrigins is true.
func (p DevToolsOriginPolicy) AllowsOrigin(rawOrigin string) bool {
	if !p.enabled {
		return false
	}
	origin, err := ParseDevToolsOrigin(rawOrigin)
	if err != nil {
		return false
	}
	if p.allOrigins {
		return true
	}
	_, ok := p.origins[origin]
	return ok
}

// AllowsURL reports whether a runtime URL belongs to a trusted HTTP(S) origin.
// Opaque, malformed, userinfo-bearing, and non-HTTP(S) URLs always return
// false, even when AllOrigins is true.
func (p DevToolsOriginPolicy) AllowsURL(rawURL string) bool {
	if !p.enabled {
		return false
	}
	origin, ok := ExtractHTTPOrigin(rawURL)
	if !ok {
		return false
	}
	if p.allOrigins {
		return true
	}
	_, allowed := p.origins[origin]
	return allowed
}

// AllowsRedirect reports whether both ends of a redirect hop are trusted.
func (p DevToolsOriginPolicy) AllowsRedirect(fromURL, toURL string) bool {
	return p.AllowsRedirectChain(fromURL, toURL)
}

// AllowsRedirectChain reports whether every URL in a redirect chain is trusted.
// An empty chain fails closed. If any hop leaves the trusted origin scope
// (for example, redirecting to an SSO identity provider) or enters an opaque
// origin, the entire chain returns false.
func (p DevToolsOriginPolicy) AllowsRedirectChain(urls ...string) bool {
	if !p.enabled || len(urls) == 0 {
		return false
	}
	for _, u := range urls {
		if !p.AllowsURL(u) {
			return false
		}
	}
	return true
}

// DevToolsOriginList returns the profile's canonical trusted debugging origins.
// Invalid stored values fail closed and return nil.
func (p Profile) DevToolsOriginList() []string {
	list, _, err := ParseDevToolsOriginsText(p.DevToolsOrigins)
	if err != nil {
		return nil
	}
	return list
}

// DevToolsOriginPolicy returns the runtime origin policy for p. If DevTools
// are off or stored origins fail validation, it fails closed to metadata only.
func (p Profile) DevToolsOriginPolicy() DevToolsOriginPolicy {
	if !p.DevTools {
		return DevToolsOriginPolicy{}
	}
	list, _, err := ParseDevToolsOriginsText(p.DevToolsOrigins)
	if err != nil {
		return DevToolsOriginPolicy{enabled: true}
	}
	pol, err := NewDevToolsOriginPolicy(true, p.DevToolsAllOrigins, list)
	if err != nil {
		return DevToolsOriginPolicy{enabled: true}
	}
	return pol
}
