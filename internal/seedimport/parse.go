// Package seedimport parses, validates, and writes exported browser cookies
// and localStorage into a BrowserPier profile through an offline Chromium
// container (#127), and reads them back out of a stopped profile for an
// encrypted Playwright storageState export: cookies over CDP from the same
// offline container, localStorage from a private copy of its LevelDB once
// the container has stopped.
//
// Security invariant: cookie names, cookie values, and localStorage values
// are never included in errors, logs, or review summaries — only counts,
// registrable domains, and fixed reason strings.
package seedimport

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/publicsuffix"
)

// Format identifies which export format an uploaded file used.
type Format string

const (
	FormatPlaywright   Format = "playwright"
	FormatCookieEditor Format = "cookie-editor"
	FormatNetscape     Format = "netscape"
)

// Label returns a human-readable name for the format.
func (f Format) Label() string {
	switch f {
	case FormatPlaywright:
		return "Playwright storageState"
	case FormatCookieEditor:
		return "Cookie-Editor / EditThisCookie JSON"
	case FormatNetscape:
		return "Netscape cookies.txt"
	default:
		return "unknown"
	}
}

// Validation and eviction limits (#127).
const (
	MaxUploadBytes        = 5 << 20 // 5 MiB
	MaxCookieBytes        = 4096    // len(name) + len(value)
	MaxTotalCookies       = 3000    // under Chromium's ~3,300 eviction limit
	MaxCookiesPerDomain   = 150     // under Chromium's ~180 per-domain limit
	MaxOriginStorageBytes = 5 << 20 // 5 MiB per origin
	MaxTotalStorageBytes  = 20 << 20
)

// ErrTooLarge is returned when an upload exceeds MaxUploadBytes.
var ErrTooLarge = errors.New("file is over 5 MiB")

const acceptedFormatsHint = "upload Playwright storageState JSON, Cookie-Editor / EditThisCookie JSON, or Netscape cookies.txt"

// PartitionKey maps to CDP's Network.CookiePartitionKey.
type PartitionKey struct {
	TopLevelSite         string `json:"topLevelSite"`
	HasCrossSiteAncestor bool   `json:"hasCrossSiteAncestor"`
}

// Cookie is a validated, persistent cookie ready for CDP Storage.setCookies.
// Domain carries a leading dot for domain cookies and no leading dot for
// host-only cookies, matching Chromium's MakeCookieFromProtocolValues.
type Cookie struct {
	Name         string
	Value        string
	Domain       string
	Path         string
	HostOnly     bool
	HTTPOnly     bool
	Secure       bool
	SameSite     string // "", "Strict", "Lax", or "None"
	Expires      float64
	PartitionKey *PartitionKey
	RegDomain    string // registrable domain (eTLD+1), or IP / single-label host
}

// CookieKey identifies a cookie for deduplication and read-back verification.
type CookieKey struct {
	Name   string
	Domain string
	Path   string
}

// OriginStorage holds validated localStorage key/value pairs for one origin.
type OriginStorage struct {
	Origin    string
	RegDomain string
	Entries   map[string]string
	Bytes     int
}

// DroppedCount records how many items were dropped for a single reason.
type DroppedCount struct {
	Reason string
	Count  int
}

// DomainSummary summarizes importable items for one registrable domain in
// the review step (never containing cookie names or values).
type DomainSummary struct {
	Domain          string
	Cookies         int
	HTTPOnly        int
	Secure          int
	SessionDropped  int
	LatestExpiry    time.Time
	HasLocalStorage bool
	StorageOrigins  int
	StorageKeys     int
}

// Parsed is the in-memory result of parsing and validating one upload.
type Parsed struct {
	Format              Format
	Domains             []DomainSummary
	CookiesByDomain     map[string][]Cookie
	StorageByDomain     map[string][]OriginStorage
	Dropped             []DroppedCount
	TotalCookies        int
	TotalSessionDropped int
	TotalDropped        int
}

// Parse reads up to MaxUploadBytes from r in memory, detects the format,
// validates all cookies and localStorage entries, drops invalid/expired/session
// items with reasons, and groups importable items by registrable domain.
func Parse(r io.Reader, now time.Time) (*Parsed, error) {
	raw, err := io.ReadAll(io.LimitReader(r, MaxUploadBytes+1))
	if err != nil {
		return nil, errors.New("couldn't read the uploaded file")
	}
	if len(raw) > MaxUploadBytes {
		return nil, ErrTooLarge
	}
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("file is empty; " + acceptedFormatsHint)
	}

	var (
		format  Format
		cookies []rawCookie
		storage []OriginStorage
		dropped = map[string]int{}
	)
	switch trimmed[0] {
	case '{':
		format = FormatPlaywright
		cookies, storage, err = parsePlaywright(trimmed, dropped)
	case '[':
		format = FormatCookieEditor
		cookies, err = parseCookieEditor(trimmed, dropped)
	default:
		format = FormatNetscape
		cookies, err = parseNetscape(trimmed, dropped)
	}
	if err != nil {
		return nil, err
	}

	return buildParsed(format, cookies, storage, dropped, now)
}

type rawCookie struct {
	name         string
	value        string
	domain       string
	path         string
	hostOnly     bool
	httpOnly     bool
	secure       bool
	sameSite     string
	sameSiteBad  bool
	expires      float64
	session      bool
	partitionKey *PartitionKey
	partitionBad bool
}

var obscuraCookieKeys = []string{"http_only", "same_site", "expiration_date", "host_only"}

func hasObscuraKey(m map[string]json.RawMessage) bool {
	for _, k := range obscuraCookieKeys {
		if _, ok := m[k]; ok {
			return true
		}
	}
	return false
}

func parsePlaywright(data []byte, dropped map[string]int) ([]rawCookie, []OriginStorage, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, nil, errors.New("invalid JSON; " + acceptedFormatsHint)
	}
	_, hasCookies := top["cookies"]
	_, hasOrigins := top["origins"]
	if !hasCookies && !hasOrigins {
		return nil, nil, errors.New("unrecognised JSON format; " + acceptedFormatsHint)
	}

	var cookies []rawCookie
	if rawList, ok := top["cookies"]; ok && !isNull(rawList) {
		var items []json.RawMessage
		if err := json.Unmarshal(rawList, &items); err != nil {
			return nil, nil, errors.New("cookies field must be a JSON array; " + acceptedFormatsHint)
		}
		for _, item := range items {
			var probe map[string]json.RawMessage
			if err := json.Unmarshal(item, &probe); err != nil {
				return nil, nil, errors.New("invalid cookie entry; " + acceptedFormatsHint)
			}
			if hasObscuraKey(probe) {
				return nil, nil, errors.New("the Obscura format isn't supported; " + acceptedFormatsHint)
			}
			var c struct {
				Name                   string          `json:"name"`
				Value                  string          `json:"value"`
				Domain                 string          `json:"domain"`
				Path                   string          `json:"path"`
				Expires                *float64        `json:"expires"`
				HTTPOnly               bool            `json:"httpOnly"`
				Secure                 bool            `json:"secure"`
				SameSite               string          `json:"sameSite"`
				PartitionKey           json.RawMessage `json:"partitionKey"`
				CrHasCrossSiteAncestor bool            `json:"_crHasCrossSiteAncestor"`
			}
			if err := json.Unmarshal(item, &c); err != nil {
				return nil, nil, errors.New("invalid Playwright cookie entry; " + acceptedFormatsHint)
			}
			rc := rawCookie{
				name:     c.Name,
				value:    c.Value,
				domain:   c.Domain,
				path:     c.Path,
				hostOnly: !strings.HasPrefix(c.Domain, "."),
				httpOnly: c.HTTPOnly,
				secure:   c.Secure,
				session:  c.Expires == nil || *c.Expires <= 0,
			}
			if c.Expires != nil {
				rc.expires = *c.Expires
			}
			rc.sameSite, rc.sameSiteBad = normalizeSameSite(c.SameSite)
			rc.partitionKey, rc.partitionBad = parsePartitionKey(c.PartitionKey, c.CrHasCrossSiteAncestor)
			cookies = append(cookies, rc)
		}
	}

	var storage []OriginStorage
	totalStorageBytes := 0
	if rawOrigins, ok := top["origins"]; ok && !isNull(rawOrigins) {
		var items []json.RawMessage
		if err := json.Unmarshal(rawOrigins, &items); err != nil {
			return nil, nil, errors.New("origins field must be a JSON array; " + acceptedFormatsHint)
		}
		byOrigin := map[string]*OriginStorage{}
		var originOrder []string
		for _, item := range items {
			var o struct {
				Origin       string            `json:"origin"`
				LocalStorage []json.RawMessage `json:"localStorage"`
				IndexedDB    []json.RawMessage `json:"indexedDB"`
			}
			if err := json.Unmarshal(item, &o); err != nil {
				return nil, nil, errors.New("invalid origin entry; " + acceptedFormatsHint)
			}
			if len(o.IndexedDB) > 0 {
				dropped["IndexedDB isn't supported"] += len(o.IndexedDB)
			}
			if len(o.LocalStorage) == 0 {
				continue
			}
			normOrigin, regDom, err := validateOrigin(o.Origin)
			if err != nil {
				return nil, nil, err
			}
			osEntry, exists := byOrigin[normOrigin]
			if !exists {
				osEntry = &OriginStorage{Origin: normOrigin, RegDomain: regDom, Entries: map[string]string{}}
				byOrigin[normOrigin] = osEntry
				originOrder = append(originOrder, normOrigin)
			}
			for _, rawKV := range o.LocalStorage {
				kvTrim := bytes.TrimSpace(rawKV)
				if len(kvTrim) > 0 && kvTrim[0] == '[' {
					return nil, nil, errors.New("the Obscura format isn't supported; " + acceptedFormatsHint)
				}
				var obj map[string]json.RawMessage
				if err := json.Unmarshal(kvTrim, &obj); err != nil {
					return nil, nil, errors.New("invalid localStorage entry; " + acceptedFormatsHint)
				}
				kRaw, okK := obj["name"]
				vRaw, okV := obj["value"]
				if !okK || !okV {
					return nil, nil, errors.New("localStorage entry must have string name and value")
				}
				var k, v string
				if !isJSONString(kRaw) || !isJSONString(vRaw) || json.Unmarshal(kRaw, &k) != nil || json.Unmarshal(vRaw, &v) != nil {
					return nil, nil, errors.New("localStorage entries must be strings only")
				}
				if old, had := osEntry.Entries[k]; had {
					oldBytes := len(k) + len(old)
					osEntry.Bytes -= oldBytes
					totalStorageBytes -= oldBytes
				}
				addBytes := len(k) + len(v)
				osEntry.Bytes += addBytes
				totalStorageBytes += addBytes
				if osEntry.Bytes > MaxOriginStorageBytes {
					return nil, nil, fmt.Errorf("localStorage for %s exceeds the 5 MiB per-origin limit", normOrigin)
				}
				if totalStorageBytes > MaxTotalStorageBytes {
					return nil, nil, errors.New("localStorage exceeds the 20 MiB total limit")
				}
				osEntry.Entries[k] = v
			}
		}
		for _, norm := range originOrder {
			if len(byOrigin[norm].Entries) > 0 {
				storage = append(storage, *byOrigin[norm])
			}
		}
	}
	return cookies, storage, nil
}

func parseCookieEditor(data []byte, _ map[string]int) ([]rawCookie, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, errors.New("invalid JSON; " + acceptedFormatsHint)
	}
	cookies := make([]rawCookie, 0, len(items))
	for _, item := range items {
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(item, &probe); err != nil {
			return nil, errors.New("unrecognised JSON array format; " + acceptedFormatsHint)
		}
		if hasObscuraKey(probe) {
			return nil, errors.New("the Obscura format isn't supported; " + acceptedFormatsHint)
		}
		if _, okN := probe["name"]; !okN {
			if _, okD := probe["domain"]; !okD {
				return nil, errors.New("unrecognised JSON array format; " + acceptedFormatsHint)
			}
		}
		var c struct {
			Domain         string   `json:"domain"`
			Name           string   `json:"name"`
			Value          string   `json:"value"`
			Path           string   `json:"path"`
			Secure         bool     `json:"secure"`
			HTTPOnly       bool     `json:"httpOnly"`
			SameSite       string   `json:"sameSite"`
			ExpirationDate *float64 `json:"expirationDate"`
			Session        bool     `json:"session"`
			HostOnly       *bool    `json:"hostOnly"`
		}
		if err := json.Unmarshal(item, &c); err != nil {
			return nil, errors.New("invalid Cookie-Editor entry; " + acceptedFormatsHint)
		}
		hostOnly := !strings.HasPrefix(c.Domain, ".")
		if c.HostOnly != nil {
			hostOnly = *c.HostOnly
		}
		rc := rawCookie{
			name:     c.Name,
			value:    c.Value,
			domain:   c.Domain,
			path:     c.Path,
			hostOnly: hostOnly,
			httpOnly: c.HTTPOnly,
			secure:   c.Secure,
			session:  c.Session || c.ExpirationDate == nil || *c.ExpirationDate <= 0,
		}
		if c.ExpirationDate != nil {
			rc.expires = *c.ExpirationDate
		}
		rc.sameSite, rc.sameSiteBad = normalizeSameSite(c.SameSite)
		cookies = append(cookies, rc)
	}
	return cookies, nil
}

func parseNetscape(data []byte, dropped map[string]int) ([]rawCookie, error) {
	lines := strings.Split(string(data), "\n")
	var (
		cookies    []rawCookie
		hasHeader  bool
		validLines int
	)
	for _, rawLine := range lines {
		line := strings.TrimSuffix(rawLine, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		httpOnly := false
		if strings.HasPrefix(line, "#HttpOnly_") {
			httpOnly = true
			line = strings.TrimPrefix(line, "#HttpOnly_")
		} else if strings.HasPrefix(line, "#") {
			low := strings.ToLower(line)
			if strings.Contains(low, "netscape http cookie file") || strings.Contains(low, "http cookie file") {
				hasHeader = true
			}
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) != 7 {
			dropped["malformed cookies.txt line"]++
			continue
		}
		incSub, okInc := parseNetscapeBool(parts[1])
		secure, okSec := parseNetscapeBool(parts[3])
		exp, errExp := strconv.ParseFloat(strings.TrimSpace(parts[4]), 64)
		if !okInc || !okSec || errExp != nil {
			dropped["malformed cookies.txt line"]++
			continue
		}
		validLines++
		cookies = append(cookies, rawCookie{
			domain:   parts[0],
			hostOnly: !incSub,
			path:     parts[2],
			secure:   secure,
			httpOnly: httpOnly,
			expires:  exp,
			session:  exp <= 0,
			name:     parts[5],
			value:    parts[6],
		})
	}
	if validLines == 0 && !hasHeader {
		return nil, errors.New("unrecognised format; " + acceptedFormatsHint)
	}
	return cookies, nil
}

func parseNetscapeBool(s string) (bool, bool) {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "TRUE":
		return true, true
	case "FALSE":
		return false, true
	default:
		return false, false
	}
}

func normalizeSameSite(s string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "unspecified":
		return "", false
	case "lax":
		return "Lax", false
	case "strict":
		return "Strict", false
	case "none", "no_restriction":
		return "None", false
	default:
		return "", true
	}
}

func parsePartitionKey(raw json.RawMessage, crossSite bool) (*PartitionKey, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, false
	}
	var site string
	hasCross := crossSite
	switch trimmed[0] {
	case '"':
		if err := json.Unmarshal(trimmed, &site); err != nil {
			return nil, true
		}
		if site == "" {
			return nil, false
		}
	case '{':
		var obj struct {
			TopLevelSite         string `json:"topLevelSite"`
			HasCrossSiteAncestor bool   `json:"hasCrossSiteAncestor"`
		}
		if err := json.Unmarshal(trimmed, &obj); err != nil || obj.TopLevelSite == "" {
			return nil, true
		}
		site = obj.TopLevelSite
		hasCross = obj.HasCrossSiteAncestor
	default:
		return nil, true
	}
	norm, _, err := validateOrigin(site)
	if err != nil {
		return nil, true
	}
	return &PartitionKey{TopLevelSite: norm, HasCrossSiteAncestor: hasCross}, false
}

func validateOrigin(raw string) (origin, regDomain string, err error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", "", errors.New("localStorage origin must be a valid http(s) origin with no path")
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" || strings.HasSuffix(u.Host, ":") || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", "", errors.New("localStorage origin must be http(s) with no path")
	}
	host := strings.ToLower(u.Hostname())
	normHost, reg, _, err := classifyHost(host)
	if err != nil {
		return "", "", errors.New("localStorage origin has an invalid host or public suffix")
	}
	port := u.Port()
	if port != "" {
		p, perr := strconv.Atoi(port)
		if perr != nil || p < 1 || p > 65535 {
			return "", "", errors.New("localStorage origin has an invalid port")
		}
		if (scheme == "http" && p == 80) || (scheme == "https" && p == 443) {
			port = ""
		} else {
			port = strconv.Itoa(p)
		}
	}
	if port != "" {
		return scheme + "://" + normHost + ":" + port, reg, nil
	}
	return scheme + "://" + normHost, reg, nil
}

func parseIPLiteral(bare string) (netip.Addr, bool) {
	bracketed := strings.HasPrefix(bare, "[") && strings.HasSuffix(bare, "]")
	raw := bare
	if bracketed {
		raw = bare[1 : len(bare)-1]
	}
	ip, err := netip.ParseAddr(raw)
	if err != nil || ip.Zone() != "" {
		return netip.Addr{}, false
	}
	if bracketed && !ip.Is6() {
		return netip.Addr{}, false
	}
	return ip, true
}

// classifyHost validates bare (lowercase, no leading/trailing dot) and returns
// its canonical host (with IPv6 literals bracketed in RFC 5952 form to match
// Chromium's GURL::host()), its registrable domain (eTLD+1, or canonical IP /
// single-label host), and whether it must be host-only.
func classifyHost(bare string) (canonHost, regDomain string, forceHostOnly bool, err error) {
	if bare == "" || len(bare) > 253 {
		return "", "", false, errors.New("invalid host")
	}
	if ip, ok := parseIPLiteral(bare); ok {
		canon := ip.String()
		if ip.Is6() {
			canon = "[" + canon + "]"
		}
		return canon, canon, true, nil
	}
	if !strings.Contains(bare, ".") {
		if !validDNSLabel(bare) {
			return "", "", false, errors.New("invalid host")
		}
		if _, icann := publicsuffix.PublicSuffix(bare); icann {
			return "", "", false, errors.New("public suffix")
		}
		return bare, bare, true, nil
	}
	for label := range strings.SplitSeq(bare, ".") {
		if !validDNSLabel(label) {
			return "", "", false, errors.New("invalid host")
		}
	}
	reg, err := publicsuffix.EffectiveTLDPlusOne(bare)
	if err != nil {
		return "", "", false, errors.New("public suffix")
	}
	return bare, reg, false, nil
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

// isHostPrefixed and isSecurePrefixed match Chromium's case-insensitive
// cookie prefix checks (net/cookies/cookie_util.cc).
func isHostPrefixed(name string) bool   { return hasPrefixFold(name, "__Host-") }
func isSecurePrefixed(name string) bool { return hasPrefixFold(name, "__Secure-") }

// normalizeCookieKey canonicalizes a cookie key's domain (lowercasing,
// stripping trailing dots, and bracketing/compressing IPv6 literals) and
// returns its registrable domain for cap accounting and verification.
func normalizeCookieKey(k CookieKey) (CookieKey, string) {
	d := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(k.Domain), "."))
	leadingDot := strings.HasPrefix(d, ".")
	bare := strings.TrimPrefix(d, ".")
	canonHost, reg, forceHostOnly, err := classifyHost(bare)
	if err != nil {
		return CookieKey{Name: k.Name, Domain: d, Path: k.Path}, bare
	}
	normDomain := canonHost
	if leadingDot && !forceHostOnly {
		normDomain = "." + canonHost
	}
	return CookieKey{Name: k.Name, Domain: normDomain, Path: k.Path}, reg
}

func canonicalCookieDomain(domain string) string {
	norm, _ := normalizeCookieKey(CookieKey{Domain: domain})
	return norm.Domain
}

func validDNSLabel(s string) bool {
	if len(s) == 0 || len(s) > 63 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
			continue
		}
		return false
	}
	return true
}

func hasControl(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func isNull(b json.RawMessage) bool {
	t := bytes.TrimSpace(b)
	return len(t) == 0 || bytes.Equal(t, []byte("null"))
}

func isJSONString(b json.RawMessage) bool {
	t := bytes.TrimSpace(b)
	return len(t) >= 2 && t[0] == '"' && t[len(t)-1] == '"'
}

func buildParsed(format Format, rawCookies []rawCookie, storage []OriginStorage, dropped map[string]int, now time.Time) (*Parsed, error) {
	p := &Parsed{
		Format:          format,
		CookiesByDomain: map[string][]Cookie{},
		StorageByDomain: map[string][]OriginStorage{},
	}
	sessionByDomain := map[string]int{}
	nowUnix := float64(now.Unix())

	for _, rc := range rawCookies {
		if rc.name == "" || hasControl(rc.name) || hasControl(rc.value) {
			dropped["invalid cookie name or value"]++
			continue
		}
		if len(rc.name)+len(rc.value) > MaxCookieBytes {
			dropped["cookie over 4,096 bytes"]++
			continue
		}
		if rc.sameSiteBad {
			dropped["invalid SameSite value"]++
			continue
		}
		if rc.partitionBad {
			dropped["invalid partition key"]++
			continue
		}
		bare := strings.TrimPrefix(strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rc.domain), ".")), ".")
		canonHost, reg, forceHostOnly, err := classifyHost(bare)
		if err != nil {
			dropped["public suffix or invalid domain"]++
			continue
		}
		hostOnly := rc.hostOnly || forceHostOnly
		path := rc.path
		if path == "" {
			path = "/"
		}
		if !strings.HasPrefix(path, "/") || hasControl(path) {
			dropped["invalid cookie path"]++
			continue
		}
		if isHostPrefixed(rc.name) && (!hostOnly || !rc.secure || path != "/") {
			dropped["invalid __Host- cookie"]++
			continue
		}
		if isSecurePrefixed(rc.name) && !rc.secure {
			dropped["invalid __Secure- cookie"]++
			continue
		}
		if rc.sameSite == "None" && !rc.secure {
			dropped["SameSite=None without Secure"]++
			continue
		}
		if rc.session {
			dropped["session cookie (can't be imported)"]++
			sessionByDomain[reg]++
			p.TotalSessionDropped++
			continue
		}
		if rc.expires <= nowUnix {
			dropped["expired"]++
			continue
		}

		canonicalDomain := canonHost
		if !hostOnly {
			canonicalDomain = "." + canonHost
		}
		c := Cookie{
			Name:         rc.name,
			Value:        rc.value,
			Domain:       canonicalDomain,
			Path:         path,
			HostOnly:     hostOnly,
			HTTPOnly:     rc.httpOnly,
			Secure:       rc.secure,
			SameSite:     rc.sameSite,
			Expires:      rc.expires,
			PartitionKey: rc.partitionKey,
			RegDomain:    reg,
		}
		p.CookiesByDomain[reg] = append(p.CookiesByDomain[reg], c)
		p.TotalCookies++
	}

	for _, st := range storage {
		p.StorageByDomain[st.RegDomain] = append(p.StorageByDomain[st.RegDomain], st)
	}

	domainSet := map[string]bool{}
	for d := range p.CookiesByDomain {
		domainSet[d] = true
	}
	for d := range p.StorageByDomain {
		domainSet[d] = true
	}
	domains := make([]string, 0, len(domainSet))
	for d := range domainSet {
		domains = append(domains, d)
	}
	sort.Strings(domains)

	for _, d := range domains {
		sum := DomainSummary{
			Domain:         d,
			SessionDropped: sessionByDomain[d],
		}
		for _, c := range p.CookiesByDomain[d] {
			sum.Cookies++
			if c.HTTPOnly {
				sum.HTTPOnly++
			}
			if c.Secure {
				sum.Secure++
			}
			exp := time.Unix(int64(c.Expires), 0).UTC()
			if exp.After(sum.LatestExpiry) {
				sum.LatestExpiry = exp
			}
		}
		for _, st := range p.StorageByDomain[d] {
			sum.HasLocalStorage = true
			sum.StorageOrigins++
			sum.StorageKeys += len(st.Entries)
		}
		p.Domains = append(p.Domains, sum)
	}

	reasons := make([]string, 0, len(dropped))
	for r := range dropped {
		reasons = append(reasons, r)
	}
	sort.Strings(reasons)
	for _, r := range reasons {
		p.Dropped = append(p.Dropped, DroppedCount{Reason: r, Count: dropped[r]})
		p.TotalDropped += dropped[r]
	}
	return p, nil
}

// FilterDomains returns the cookies and localStorage entries belonging to the
// selected registrable domains, in deterministic domain order.
func (p *Parsed) FilterDomains(selected []string) ([]Cookie, []OriginStorage) {
	want := make(map[string]bool, len(selected))
	for _, d := range selected {
		want[d] = true
	}
	var cookies []Cookie
	var storage []OriginStorage
	for _, d := range p.Domains {
		if !want[d.Domain] {
			continue
		}
		cookies = append(cookies, p.CookiesByDomain[d.Domain]...)
		storage = append(storage, p.StorageByDomain[d.Domain]...)
	}
	return cookies, storage
}

// CheckCaps verifies that merging selected into existing keeps the profile
// within MaxTotalCookies (3,000) and MaxCookiesPerDomain (150), accounting
// for cookies that will be replaced (same name, domain, and path).
// Errors name only the offending domain or total count, never cookie names.
func CheckCaps(existing []CookieKey, selected []Cookie) error {
	merged := make(map[CookieKey]string, len(existing)+len(selected))
	for _, k := range existing {
		norm, reg := normalizeCookieKey(k)
		merged[norm] = reg
	}
	for _, c := range selected {
		norm, reg := normalizeCookieKey(CookieKey{Name: c.Name, Domain: c.Domain, Path: c.Path})
		if reg == "" {
			reg = c.RegDomain
		}
		merged[norm] = reg
	}

	perDomain := map[string]int{}
	for _, reg := range merged {
		perDomain[reg]++
	}
	domains := make([]string, 0, len(perDomain))
	for d := range perDomain {
		domains = append(domains, d)
	}
	slices.Sort(domains)
	for _, d := range domains {
		if n := perDomain[d]; n > MaxCookiesPerDomain {
			return fmt.Errorf("too many cookies for %s (%d after merge, limit %d)", d, n, MaxCookiesPerDomain)
		}
	}
	if len(merged) > MaxTotalCookies {
		return fmt.Errorf("too many cookies in total (%d after merge, limit %d)", len(merged), MaxTotalCookies)
	}
	return nil
}
