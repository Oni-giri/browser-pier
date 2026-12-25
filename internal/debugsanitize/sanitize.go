// Package debugsanitize provides reusable origin-gated redaction and
// sanitization helpers for DevTools debugging evidence: URLs, queries,
// headers, JSON, forms, and plain text.
//
// Registered session secrets, credential fields, cookies, tokens, and
// authorization values are filtered BEFORE any clipping or truncation.
// Malformed, oversized, deeply nested, or unsupported sensitive payloads fail
// closed and never echo raw input in either rendered output or returned errors.
package debugsanitize

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Oni-giri/browser-pier/internal/fence"
	"github.com/Oni-giri/browser-pier/internal/profiles"
)

// Static sentinel errors. Returned errors never include raw input, keys,
// values, URLs, or secrets.
var (
	ErrUntrustedOrigin        = errors.New("origin is not in trusted debugging origins")
	ErrOversizedPayload       = errors.New("payload exceeds maximum size")
	ErrMalformedPayload       = errors.New("payload is malformed")
	ErrUnsupportedContentType = errors.New("content type is not supported for inspection")
	ErrMaxDepthExceeded       = errors.New("payload exceeds maximum nesting depth")
)

const (
	Redacted        = "[redacted]"
	URLWithheld     = "[URL withheld]"
	MessageWithheld = "[message withheld]"
	PayloadWithheld = "[payload withheld]"
	FileOmitted     = "[file omitted]"

	DefaultMaxInputBytes  = 64 << 10
	DefaultMaxOutputBytes = 4096
	DefaultMaxDepth       = 16
	DefaultMaxItems       = 64
	DefaultMaxValueChars  = 200
	maxURLInputBytes      = 4096
	maxURLOutputBytes     = 240
)

// Config controls sanitization limits, registered-secret scrubbing, and
// trusted-origin gating. The zero value uses safe defaults and a metadata-only
// origin policy.
type Config struct {
	// Scrub replaces registered session secrets (for example from
	// sessions.Manager.Scrubber). Always applied before clipping.
	Scrub func(string) string
	// Policy gates payload inspection by origin trust. Zero value denies all
	// origins (metadata only).
	Policy profiles.DevToolsOriginPolicy
	// IncludeQuery includes sanitized query parameters in SanitizeURL output
	// when true. Metadata-only callers leave this false.
	IncludeQuery bool
	// Limits; zero values use the Default* constants.
	MaxInputBytes  int
	MaxOutputBytes int
	MaxDepth       int
	MaxItems       int
	MaxValueChars  int
}

func (c Config) maxInputBytes() int {
	if c.MaxInputBytes > 0 {
		return c.MaxInputBytes
	}
	return DefaultMaxInputBytes
}

func (c Config) maxOutputBytes() int {
	if c.MaxOutputBytes > 0 {
		return c.MaxOutputBytes
	}
	return DefaultMaxOutputBytes
}

func (c Config) maxDepth() int {
	if c.MaxDepth > 0 {
		return c.MaxDepth
	}
	return DefaultMaxDepth
}

func (c Config) maxItems() int {
	if c.MaxItems > 0 {
		return c.MaxItems
	}
	return DefaultMaxItems
}

func (c Config) maxValueChars() int {
	if c.MaxValueChars > 0 {
		return c.MaxValueChars
	}
	return DefaultMaxValueChars
}

func (c Config) scrub(s string) string {
	if c.Scrub == nil {
		return s
	}
	return c.Scrub(s)
}

// HeaderPair preserves header name casing and repeated entries in order.
type HeaderPair struct {
	Name  string
	Value string
}

// PayloadResult is the outcome of origin-gated payload sanitization.
type PayloadResult struct {
	Content  string
	Withheld bool
	Reason   string
}

var (
	rePEMBlock   = regexp.MustCompile(`(?i)-----BEGIN\s+[A-Z0-9 _-]{2,}-----`)
	reSSHKey     = regexp.MustCompile(`(?i)\b(ssh-rsa|ssh-ed25519|ssh-dss|ecdsa-sha2-[a-z0-9-]+)\s+[A-Za-z0-9+/=]{12,}`)
	reAuthVal    = regexp.MustCompile(`(?i)(^|[\s"'=,;:])(bearer|basic|digest|oauth|apikey|api-key|token|aws4-hmac-sha256)\s+[A-Za-z0-9._~+/=-]{3,}`)
	reHTTPStatus = regexp.MustCompile(`(?i)\bstatus code: *[1-5][0-9]{2}(?:$|[ ,;])`)
	reAssign     = regexp.MustCompile(`(?i)(^|[^a-z0-9_])(authorization|proxy-authorization|set-cookie|cookie|password|passwd|passphrase|secret|api[_-]?key|access[_-]?token|refresh[_-]?token|id[_-]?token|session[_-]?id|csrf[_-]?token|xsrf[_-]?token|token|private[ _-]?key|signature|otp|totp|pin|passcode|client[_-]?secret|auth[_-]?code|code)(?:\\?["'])?\s*[:=]\s*\S`)
	reJWT        = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{6,}\.[A-Za-z0-9_-]{6,}(\.[A-Za-z0-9_-]*)?`)
	reKnownTok   = regexp.MustCompile(`\b((ghp|gho|ghu|ghs|ghr|github_pat|sk_live|sk_test|pk_live|pk_test|rk_live|rk_test|xoxb|xoxp|xoxa|xoxr|glpat|sq0atp|sq0csp|npm|pypi|bp)_[A-Za-z0-9_-]{6,}|sk-[A-Za-z0-9_-]{12,}|AKIA[0-9A-Z]{16}|ASIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{20,}|ya29\.[0-9A-Za-z_-]{12,}|SG\.[0-9A-Za-z_-]{12,})`)
	reCookieAt   = regexp.MustCompile(`(?i)(;\s*(httponly|secure|samesite\s*=)|\b(jsessionid|phpsessid|connect\.sid|__host-[a-z0-9_.-]+|__secure-[a-z0-9_.-]+)\s*=)`)
	reUserinfo   = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s/@]*@`)
	reEmail      = regexp.MustCompile(`(?i)[a-z0-9._%+-]+@[a-z0-9.-]+`)
	reLongTok    = regexp.MustCompile(`([A-Za-z0-9_-]{28,}|[A-Za-z0-9+/]{28,}={0,2}|[0-9]{9,})`)
	reURLText    = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://|data:|blob:|file:|[?#][^\s]|%[0-9a-f]{2})`)
	rePathSeg    = regexp.MustCompile(`^[a-zA-Z0-9._~-]{1,80}$`)
	reFoldHdr    = regexp.MustCompile(`(?i)(^|[\r\n])\s*(authorization|proxy-authorization|cookie|set-cookie|x-api-key|x-auth-token|x-csrf-token|x-xsrf-token)\s*:`)
)

// sensitiveKeyTokens matches split lowercase key segments.
var sensitiveKeyTokens = map[string]bool{
	"authorization": true,
	"auth":          true,
	"cookie":        true,
	"cookies":       true,
	"password":      true,
	"passwords":     true,
	"passwd":        true,
	"passphrase":    true,
	"passcode":      true,
	"pwd":           true,
	"pass":          true,
	"secret":        true,
	"secrets":       true,
	"token":         true,
	"tokens":        true,
	"bearer":        true,
	"credential":    true,
	"credentials":   true,
	"creds":         true,
	"apikey":        true,
	"key":           true,
	"keys":          true,
	"privatekey":    true,
	"session":       true,
	"sessionid":     true,
	"sess":          true,
	"sid":           true,
	"jsessionid":    true,
	"phpsessid":     true,
	"csrf":          true,
	"xsrf":          true,
	"otp":           true,
	"totp":          true,
	"mfa":           true,
	"pin":           true,
	"signature":     true,
	"sig":           true,
	"hmac":          true,
	"jwt":           true,
	"oauth":         true,
	"saml":          true,
	"assertion":     true,
	"nonce":         true,
	"verifier":      true,
	"cvv":           true,
	"cvc":           true,
	"ssn":           true,
	"ticket":        true,
}

// sensitiveKeyStems matches unambiguous credential stems inside concatenated
// alphanumeric keys (for example "xauthtoken", "mysecretvalue", "dbpassword").
var sensitiveKeyStems = []string{
	"password",
	"passwd",
	"passphrase",
	"passcode",
	"secret",
	"token",
	"cookie",
	"authorization",
	"credential",
	"privatekey",
	"apikey",
	"sessionid",
	"jsessionid",
	"phpsessid",
	"xsrf",
	"csrf",
	"bearer",
	"oauth",
	"totp",
	"xauth",
}

// benignCodePrefixes keeps common non-secret status/error/country code keys
// readable in structured JSON while still redacting bare "code" and auth codes.
var benignCodePrefixes = map[string]bool{
	"status":   true,
	"error":    true,
	"err":      true,
	"http":     true,
	"response": true,
	"result":   true,
	"country":  true,
	"currency": true,
	"language": true,
	"locale":   true,
	"postal":   true,
	"zip":      true,
	"area":     true,
	"reason":   true,
}

var sensitiveHeaders = map[string]bool{
	"authorization":             true,
	"proxy-authorization":       true,
	"cookie":                    true,
	"set-cookie":                true,
	"www-authenticate":          true,
	"proxy-authenticate":        true,
	"authentication-info":       true,
	"proxy-authentication-info": true,
	"sec-websocket-key":         true,
	"sec-websocket-accept":      true,
	"last-event-id":             true,
	"x-api-key":                 true,
	"x-auth-token":              true,
	"x-csrf-token":              true,
	"x-xsrf-token":              true,
	"x-session-id":              true,
	"x-session-token":           true,
	"x-access-token":            true,
	"x-refresh-token":           true,
	"x-id-token":                true,
	"x-amz-security-token":      true,
	"x-amz-credential":          true,
	"x-amz-signature":           true,
	"x-goog-api-key":            true,
	"x-hub-signature":           true,
	"x-hub-signature-256":       true,
	"x-signature":               true,
}

var urlHeaders = map[string]bool{
	"referer":  true,
	"location": true,
	"origin":   true,
}

var sensitivePathSegments = map[string]bool{
	"reset":    true,
	"invite":   true,
	"auth":     true,
	"verify":   true,
	"token":    true,
	"secret":   true,
	"password": true,
	"callback": true,
	"oauth":    true,
	"sso":      true,
	"login":    false, // keep /login visible as a path unless followed by secrets
}

// decodeKeyIteratively unescapes percent-encoded and form-encoded keys up to
// three rounds so single- or double-encoded keys (for example %74%6f%6b%65%6e
// or to%256ben) cannot bypass sensitive-key detection. Malformed escapes fail
// closed (ok = false).
func decodeKeyIteratively(raw string) (string, bool) {
	cur := raw
	for range 3 {
		next, err := url.QueryUnescape(cur)
		if err != nil {
			return "", false
		}
		if next == cur {
			break
		}
		cur = next
	}
	return cur, true
}

// IsSensitiveKey reports whether a header, query parameter, form field, or
// JSON object key names a credential, cookie, token, secret, or authorization
// field. Malformed percent-encoding in the key fails closed (returns true).
func IsSensitiveKey(rawKey string) bool {
	decoded, ok := decodeKeyIteratively(rawKey)
	if !ok {
		return true
	}
	tokens := splitKeyTokens(decoded)
	if len(tokens) == 0 {
		return false
	}
	for i, tok := range tokens {
		if sensitiveKeyTokens[tok] {
			return true
		}
		if tok == "code" || tok == "codes" {
			if i == 0 || !benignCodePrefixes[tokens[i-1]] {
				return true
			}
		}
	}
	joined := strings.Join(tokens, "")
	for _, stem := range sensitiveKeyStems {
		if strings.Contains(joined, stem) {
			return true
		}
	}
	return false
}

// IsSensitiveHeaderName reports whether an HTTP header name is sensitive.
func IsSensitiveHeaderName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if sensitiveHeaders[lower] {
		return true
	}
	return IsSensitiveKey(lower)
}

func splitKeyTokens(s string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, strings.ToLower(cur.String()))
			cur.Reset()
		}
	}
	var prev rune
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			prev = 0
			continue
		}
		if prev != 0 && unicode.IsLower(prev) && unicode.IsUpper(r) {
			flush()
		}
		cur.WriteRune(r)
		prev = r
	}
	flush()
	return out
}

// IsSensitiveValue reports whether raw contains a registered secret, private
// key, authorization token, JWT, cookie attribute, URL userinfo, email,
// inline credential assignment, or long opaque token. It inspects the full
// unclipped value.
func IsSensitiveValue(raw string, scrub func(string) string) bool {
	if raw == "" {
		return false
	}
	if scrub != nil {
		if scrub(raw) != raw {
			return true
		}
		if unesc, err := url.QueryUnescape(raw); err == nil && unesc != raw && scrub(unesc) != unesc {
			return true
		}
	}
	if rePEMBlock.MatchString(raw) || reSSHKey.MatchString(raw) || reFoldHdr.MatchString(raw) {
		return true
	}
	if reAuthVal.MatchString(raw) || reAssign.MatchString(reHTTPStatus.ReplaceAllString(raw, "status ")) || reJWT.MatchString(raw) ||
		reKnownTok.MatchString(raw) || reCookieAt.MatchString(raw) || reUserinfo.MatchString(raw) ||
		reEmail.MatchString(raw) {
		return true
	}
	if reLongTok.MatchString(raw) {
		return true
	}
	return false
}

func containsControlChars(s string, allowNewlineTab bool) bool {
	for i := range len(s) {
		b := s[i]
		if b == 0 || b == 0x7f {
			return true
		}
		if b < 0x20 {
			if allowNewlineTab && (b == '\n' || b == '\r' || b == '\t') {
				continue
			}
			return true
		}
	}
	return false
}

func clipRunes(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	n := 0
	for i := range s {
		if n == limit {
			return s[:i] + "…"
		}
		n++
	}
	return s
}

// clipBytes clips a valid UTF-8 string to at most maxBytes bytes without
// splitting a multi-byte rune, keeping the trailing ellipsis inside maxBytes.
func clipBytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	const ellipsis = "…" // 3 bytes in UTF-8
	if maxBytes <= len(ellipsis) {
		cut := 0
		for i := range s {
			if i > maxBytes {
				break
			}
			cut = i
		}
		return s[:cut]
	}
	budget := maxBytes - len(ellipsis)
	cut := 0
	for i := range s {
		if i > budget {
			break
		}
		cut = i
	}
	return s[:cut] + ellipsis
}

func sanitizeSafeScalar(raw string, cfg Config) string {
	// Scrub and check sensitivity BEFORE any clipping.
	if IsSensitiveValue(raw, cfg.Scrub) {
		return Redacted
	}
	clean := fence.Clean(raw)
	if IsSensitiveValue(clean, cfg.Scrub) {
		return Redacted
	}
	collapsed := strings.Join(strings.Fields(clean), " ")
	if IsSensitiveValue(collapsed, cfg.Scrub) {
		return Redacted
	}
	clipped := clipRunes(collapsed, cfg.maxValueChars())
	if cfg.scrub(clipped) != clipped {
		return Redacted
	}
	return clipped
}

// SanitizeURL strips URL userinfo and fragments, canonicalizes the HTTP(S)
// origin, redacts sensitive path segments, and either strips the query string
// (default metadata-only) or sanitizes it when cfg.IncludeQuery is true.
// Registered secrets, invalid schemes, control characters, backslashes, or
// malformed URLs fail closed and return URLWithheld.
func SanitizeURL(raw string, cfg Config) (string, error) {
	if raw == "" || len(raw) > maxURLInputBytes {
		return URLWithheld, ErrMalformedPayload
	}
	if !utf8.ValidString(raw) || containsControlChars(raw, false) || strings.ContainsRune(raw, '\\') {
		return URLWithheld, ErrMalformedPayload
	}
	if fence.Clean(raw) != raw {
		return URLWithheld, ErrMalformedPayload
	}
	// Drop the entire URL if a registered secret matches anywhere before
	// splitting components (a secret could straddle delimiters).
	if cfg.scrub(raw) != raw {
		return URLWithheld, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return URLWithheld, ErrMalformedPayload
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return URLWithheld, ErrMalformedPayload
	}
	if idx := strings.Index(raw, "://"); idx > 0 {
		rest := raw[idx+3:]
		if cut := strings.IndexAny(rest, "/?#"); cut >= 0 {
			rest = rest[:cut]
		}
		if strings.Count(rest, "@") > 1 {
			return URLWithheld, ErrMalformedPayload
		}
	}
	if u.Host == "" || len(u.Host) > 120 {
		return URLWithheld, ErrMalformedPayload
	}
	// Strip userinfo completely and validate the host/port strictly through
	// ParseDevToolsOrigin so default ports, IPv6, and host syntax are consistent.
	origin, err := profiles.ParseDevToolsOrigin(scheme + "://" + u.Host)
	if err != nil {
		return URLWithheld, ErrMalformedPayload
	}
	if IsSensitiveValue(u.Hostname(), cfg.Scrub) {
		return URLWithheld, nil
	}
	parts := strings.Split(u.EscapedPath(), "/")
	if len(parts) > 16 {
		return URLWithheld, ErrMalformedPayload
	}
	for i, seg := range parts {
		if seg == "" {
			continue
		}
		lowerSeg := strings.ToLower(seg)
		if !rePathSeg.MatchString(seg) || sensitivePathSegments[lowerSeg] || IsSensitiveValue(seg, cfg.Scrub) {
			parts = append(parts[:i], Redacted)
			break
		}
	}
	label := origin + strings.Join(parts, "/")
	if cfg.IncludeQuery && u.RawQuery != "" {
		sanQ, qErr := SanitizeQuery(u.RawQuery, cfg)
		if qErr != nil {
			label += "?[query withheld]"
		} else if sanQ != "" {
			label += "?" + sanQ
		}
	}
	maxOut := maxURLOutputBytes
	if cfg.MaxOutputBytes > 0 && cfg.MaxOutputBytes < maxOut {
		maxOut = cfg.MaxOutputBytes
	}
	if len(label) > maxOut {
		// Never slice a URL mid-query if it could clip weirdly; fail closed if
		// the base origin+path alone exceeds the limit, otherwise withhold query.
		base := origin + strings.Join(parts, "/")
		if len(base) > maxOut {
			return URLWithheld, nil
		}
		label = base
	}
	if cfg.scrub(label) != label {
		return URLWithheld, nil
	}
	return label, nil
}

// SanitizeQuery parses and sanitizes a URL query string or
// application/x-www-form-urlencoded body. It handles repeated keys, mixed case,
// percent- and double-encoded keys, bracketed keys, and semicolon separators.
// Malformed percent-encoding, control characters, oversized inputs, or
// delimiter-straddling registered secrets fail closed.
func SanitizeQuery(rawQuery string, cfg Config) (string, error) {
	if rawQuery == "" {
		return "", nil
	}
	if len(rawQuery) > cfg.maxInputBytes() {
		return "", ErrOversizedPayload
	}
	if !utf8.ValidString(rawQuery) || containsControlChars(rawQuery, false) {
		return "", ErrMalformedPayload
	}
	rawHadSecret := cfg.scrub(rawQuery) != rawQuery

	// Split on both '&' and ';' so semicolon-delimited parameters cannot
	// smuggle credentials inside another parameter's value.
	rawParts := strings.FieldsFunc(rawQuery, func(r rune) bool { return r == '&' || r == ';' })
	maxItems := cfg.maxItems()
	var out []string
	var residualCheck strings.Builder
	oversized := false

	for _, part := range rawParts {
		if part == "" {
			continue
		}
		partHadSecret := cfg.scrub(part) != part
		rawKey, rawVal, hasEq := strings.Cut(part, "=")
		key, err := url.QueryUnescape(rawKey)
		if err != nil {
			return "", ErrMalformedPayload
		}
		var val string
		if hasEq {
			val, err = url.QueryUnescape(rawVal)
			if err != nil {
				return "", ErrMalformedPayload
			}
		}
		if !utf8.ValidString(key) || !utf8.ValidString(val) || containsControlChars(key, false) {
			return "", ErrMalformedPayload
		}
		if len(out) >= maxItems {
			oversized = true
			continue
		}

		cleanKey := fence.Clean(key)
		keySensitive := IsSensitiveKey(rawKey) || IsSensitiveKey(key) || IsSensitiveValue(cleanKey, cfg.Scrub)
		if cfg.scrub(rawKey) != rawKey || cfg.scrub(key) != key {
			// A registered secret inside the key name itself must never leak.
			out = append(out, Redacted+"="+Redacted)
			continue
		}
		if !hasEq {
			if keySensitive || partHadSecret {
				out = append(out, url.QueryEscape(clipRunes(cleanKey, 64))+"="+Redacted)
			} else {
				safeKey := url.QueryEscape(clipRunes(cleanKey, 64))
				out = append(out, safeKey)
				residualCheck.WriteString(rawKey)
				residualCheck.WriteByte('&')
			}
			continue
		}

		safeKey := url.QueryEscape(clipRunes(cleanKey, 64))
		if keySensitive || partHadSecret || IsSensitiveValue(rawVal, cfg.Scrub) || IsSensitiveValue(val, cfg.Scrub) || containsControlChars(val, true) {
			out = append(out, safeKey+"="+Redacted)
			continue
		}
		safeVal := sanitizeSafeScalar(val, cfg)
		if safeVal == Redacted {
			out = append(out, safeKey+"="+Redacted)
			continue
		}
		out = append(out, safeKey+"="+url.QueryEscape(safeVal))
		residualCheck.WriteString(rawKey)
		residualCheck.WriteByte('=')
		residualCheck.WriteString(rawVal)
		residualCheck.WriteByte('&')
	}

	if oversized {
		return "", ErrOversizedPayload
	}
	// If a registered secret appeared in the raw query and still matches across
	// unredacted pieces (for example straddling '&' or '='), fail closed.
	if rawHadSecret && cfg.scrub(residualCheck.String()) != residualCheck.String() {
		return "[query withheld]", nil
	}
	res := strings.Join(out, "&")
	if len(res) > cfg.maxOutputBytes() {
		return "", ErrOversizedPayload
	}
	if cfg.scrub(res) != res {
		return "[query withheld]", nil
	}
	return res, nil
}

func isValidHeaderName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	for i := range len(name) {
		b := name[i]
		// RFC 9110 tchar subset.
		ok := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') ||
			strings.IndexByte("!#$%&'*+-.^_`|~", b) >= 0
		if !ok {
			return false
		}
	}
	return true
}

// SanitizeHeaderPairs sanitizes an ordered slice of HTTP header pairs,
// preserving repeated headers and filtering credentials, cookies, tokens,
// authorization headers, multiline/folded credential values, URL userinfo, and
// registered secrets before clipping.
func SanitizeHeaderPairs(pairs []HeaderPair, cfg Config) ([]HeaderPair, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	totalBytes := 0
	for _, p := range pairs {
		totalBytes += len(p.Name) + len(p.Value) + 4
		if totalBytes > cfg.maxInputBytes() {
			return nil, ErrOversizedPayload
		}
	}
	maxItems := cfg.maxItems()
	for _, p := range pairs {
		if !isValidHeaderName(p.Name) {
			return nil, ErrMalformedPayload
		}
		if !utf8.ValidString(p.Value) || containsControlChars(p.Value, true) {
			return nil, ErrMalformedPayload
		}
	}
	if len(pairs) > maxItems {
		return nil, ErrOversizedPayload
	}
	maxOut := cfg.maxOutputBytes()
	outBytes := 0
	out := make([]HeaderPair, 0, len(pairs))
	appendPair := func(hp HeaderPair) error {
		outBytes += len(hp.Name) + len(hp.Value) + 4
		if outBytes > maxOut {
			return ErrOversizedPayload
		}
		out = append(out, hp)
		return nil
	}
	for _, p := range pairs {
		name := p.Name
		lower := strings.ToLower(name)

		if cfg.scrub(name) != name {
			if err := appendPair(HeaderPair{Name: Redacted, Value: Redacted}); err != nil {
				return nil, err
			}
			continue
		}
		// Only expose the standard CORS flag. Other values remain sensitive.
		corsFlag := lower == "access-control-allow-credentials" && p.Value == "true"
		if !corsFlag && IsSensitiveHeaderName(name) {
			if err := appendPair(HeaderPair{Name: name, Value: Redacted}); err != nil {
				return nil, err
			}
			continue
		}
		// Reject/redact header values carrying CR/LF header injection or
		// multiline credentials before any folding or clipping.
		if strings.ContainsAny(p.Value, "\r\n") {
			if reFoldHdr.MatchString(p.Value) || IsSensitiveValue(p.Value, cfg.Scrub) {
				if err := appendPair(HeaderPair{Name: name, Value: Redacted}); err != nil {
					return nil, err
				}
				continue
			}
			// Check every line individually as well as the unfolded value.
			unfolded := strings.Join(strings.Fields(p.Value), " ")
			if IsSensitiveValue(unfolded, cfg.Scrub) {
				if err := appendPair(HeaderPair{Name: name, Value: Redacted}); err != nil {
					return nil, err
				}
				continue
			}
		}
		if urlHeaders[lower] {
			urlCfg := cfg
			urlCfg.IncludeQuery = cfg.Policy.AllowsURL(strings.TrimSpace(p.Value))
			sanURL, err := SanitizeURL(strings.TrimSpace(p.Value), urlCfg)
			if err != nil {
				if err := appendPair(HeaderPair{Name: name, Value: URLWithheld}); err != nil {
					return nil, err
				}
			} else {
				if err := appendPair(HeaderPair{Name: name, Value: sanURL}); err != nil {
					return nil, err
				}
			}
			continue
		}
		if err := appendPair(HeaderPair{Name: name, Value: sanitizeSafeScalar(p.Value, cfg)}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// SanitizeHeaders sanitizes an http.Header map deterministically (sorted by
// header name) and returns a fresh sanitized http.Header.
func SanitizeHeaders(h http.Header, cfg Config) (http.Header, error) {
	if len(h) == 0 {
		return http.Header{}, nil
	}
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var pairs []HeaderPair
	for _, k := range keys {
		for _, v := range h[k] {
			pairs = append(pairs, HeaderPair{Name: k, Value: v})
		}
	}
	san, err := SanitizeHeaderPairs(pairs, cfg)
	if err != nil {
		return nil, err
	}
	out := make(http.Header, len(san))
	for _, p := range san {
		out[p.Name] = append(out[p.Name], p.Value)
	}
	return out, nil
}

// orderedJSON types allow streaming JSON decoding with depth/item caps and
// duplicate-key inspection (Go's standard map[string]any silently drops earlier
// duplicate keys).
type jsonObject struct {
	fields []jsonField
}

type jsonField struct {
	key string
	val any
}

func (o jsonObject) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, f := range o.fields {
		if i > 0 {
			b.WriteByte(',')
		}
		kb, err := json.Marshal(f.key)
		if err != nil {
			return nil, err
		}
		vb, err := json.Marshal(f.val)
		if err != nil {
			return nil, err
		}
		b.Write(kb)
		b.WriteByte(':')
		b.Write(vb)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

type jsonParser struct {
	dec       *json.Decoder
	maxDepth  int
	maxItems  int
	nodes     int
	maxNodes  int
	oversized bool
}

func (p *jsonParser) parseValue(depth int) (any, error) {
	if depth > p.maxDepth {
		return nil, ErrMaxDepthExceeded
	}
	p.nodes++
	if p.nodes > p.maxNodes {
		return nil, ErrOversizedPayload
	}
	tok, err := p.dec.Token()
	if err != nil {
		return nil, ErrMalformedPayload
	}
	return p.parseToken(tok, depth)
}

func (p *jsonParser) parseToken(tok json.Token, depth int) (any, error) {
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			if depth+1 > p.maxDepth {
				return nil, ErrMaxDepthExceeded
			}
			var obj jsonObject
			for p.dec.More() {
				keyTok, err := p.dec.Token()
				if err != nil {
					return nil, ErrMalformedPayload
				}
				key, ok := keyTok.(string)
				if !ok {
					return nil, ErrMalformedPayload
				}
				val, err := p.parseValue(depth + 1)
				if err != nil {
					return nil, err
				}
				if len(obj.fields) < p.maxItems {
					obj.fields = append(obj.fields, jsonField{key: key, val: val})
				} else {
					p.oversized = true
				}
			}
			endTok, err := p.dec.Token()
			if err != nil || endTok != json.Delim('}') {
				return nil, ErrMalformedPayload
			}
			return obj, nil
		case '[':
			if depth+1 > p.maxDepth {
				return nil, ErrMaxDepthExceeded
			}
			var arr []any
			for p.dec.More() {
				val, err := p.parseValue(depth + 1)
				if err != nil {
					return nil, err
				}
				if len(arr) < p.maxItems {
					arr = append(arr, val)
				} else {
					p.oversized = true
				}
			}
			endTok, err := p.dec.Token()
			if err != nil || endTok != json.Delim(']') {
				return nil, ErrMalformedPayload
			}
			if arr == nil {
				arr = []any{}
			}
			return arr, nil
		default:
			return nil, ErrMalformedPayload
		}
	case string, bool, json.Number, nil:
		return t, nil
	default:
		return nil, ErrMalformedPayload
	}
}

// SanitizeJSON strictly parses a single JSON value, enforces size/depth/item
// bounds, and recursively redacts sensitive keys (including mixed-case,
// encoded, repeated, and nested keys) and sensitive values (including inside
// nested arrays) before clipping. Malformed, truncated, trailing-garbage,
// deeply nested, or oversized JSON fails closed.
func SanitizeJSON(raw []byte, cfg Config) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, ErrMalformedPayload
	}
	if len(raw) > cfg.maxInputBytes() {
		return nil, ErrOversizedPayload
	}
	if !utf8.Valid(raw) {
		return nil, ErrMalformedPayload
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	parser := &jsonParser{
		dec:      dec,
		maxDepth: cfg.maxDepth(),
		maxItems: cfg.maxItems(),
		maxNodes: cfg.maxItems() * 16,
	}
	val, err := parser.parseValue(0)
	if err != nil {
		return nil, err
	}
	// Reject any trailing tokens/garbage after the root JSON value.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, ErrMalformedPayload
	}
	if parser.oversized {
		return nil, ErrOversizedPayload
	}
	sanitized := sanitizeJSONValue(val, cfg)
	out, err := json.Marshal(sanitized)
	if err != nil {
		return nil, ErrMalformedPayload
	}
	if len(out) > cfg.maxOutputBytes() {
		return nil, ErrOversizedPayload
	}
	if cfg.scrub(string(out)) != string(out) {
		return nil, ErrMalformedPayload
	}
	return out, nil
}

func sanitizeJSONValue(v any, cfg Config) any {
	switch x := v.(type) {
	case jsonObject:
		out := jsonObject{fields: make([]jsonField, 0, len(x.fields))}
		for _, f := range x.fields {
			cleanKey := fence.Clean(f.key)
			if cfg.scrub(f.key) != f.key || cfg.scrub(cleanKey) != cleanKey {
				out.fields = append(out.fields, jsonField{key: Redacted, val: Redacted})
				continue
			}
			if IsSensitiveKey(f.key) || IsSensitiveKey(cleanKey) {
				out.fields = append(out.fields, jsonField{key: clipRunes(cleanKey, 64), val: Redacted})
				continue
			}
			out.fields = append(out.fields, jsonField{
				key: clipRunes(cleanKey, 64),
				val: sanitizeJSONValue(f.val, cfg),
			})
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			out[i] = sanitizeJSONValue(elem, cfg)
		}
		return out
	case string:
		return sanitizeJSONString(x, cfg)
	case json.Number:
		s := x.String()
		if cfg.scrub(s) != s || reLongTok.MatchString(s) {
			return Redacted
		}
		return x
	default:
		return x
	}
}

func sanitizeJSONString(s string, cfg Config) string {
	// Scrub and check sensitivity BEFORE clipping.
	if cfg.scrub(s) != s {
		return Redacted
	}
	trimmed := strings.TrimSpace(s)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		urlCfg := cfg
		urlCfg.IncludeQuery = cfg.Policy.AllowsURL(trimmed)
		sanURL, err := SanitizeURL(trimmed, urlCfg)
		if err != nil {
			return URLWithheld
		}
		return sanURL
	}
	return sanitizeSafeScalar(s, cfg)
}

// SanitizeForm sanitizes application/x-www-form-urlencoded and
// multipart/form-data payloads. File uploads are omitted without reading their
// contents into output. Malformed, truncated, oversized, binary, or unsupported
// form payloads fail closed.
func SanitizeForm(contentType string, raw []byte, cfg Config) (string, error) {
	if len(raw) > cfg.maxInputBytes() {
		return "", ErrOversizedPayload
	}
	mediaType := "application/x-www-form-urlencoded"
	var params map[string]string
	if strings.TrimSpace(contentType) != "" {
		var err error
		mediaType, params, err = mime.ParseMediaType(contentType)
		if err != nil {
			return "", ErrUnsupportedContentType
		}
	}
	switch mediaType {
	case "application/x-www-form-urlencoded":
		if !utf8.Valid(raw) {
			return "", ErrMalformedPayload
		}
		return SanitizeQuery(string(raw), cfg)
	case "multipart/form-data":
		boundary := params["boundary"]
		if boundary == "" {
			return "", ErrMalformedPayload
		}
		return sanitizeMultipartForm(raw, boundary, cfg)
	default:
		return "", ErrUnsupportedContentType
	}
}

func sanitizeMultipartForm(raw []byte, boundary string, cfg Config) (string, error) {
	if len(raw) == 0 {
		return "", ErrMalformedPayload
	}
	mr := multipart.NewReader(bytes.NewReader(raw), boundary)
	maxItems := cfg.maxItems()
	var parts []string
	oversized := false
	sawAny := false

	for {
		p, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", ErrMalformedPayload
		}
		sawAny = true
		formName := p.FormName()
		if formName == "" {
			_ = p.Close()
			return "", ErrMalformedPayload
		}
		if p.FileName() != "" {
			_, _ = io.Copy(io.Discard, io.LimitReader(p, int64(cfg.maxInputBytes())+1))
			_ = p.Close()
			if len(parts) >= maxItems {
				oversized = true
				continue
			}
			safeName := sanitizeMultipartKey(formName, cfg)
			parts = append(parts, safeName+"="+FileOmitted)
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(p, int64(cfg.maxInputBytes())+1))
		_ = p.Close()
		if readErr != nil {
			return "", ErrMalformedPayload
		}
		if len(body) > cfg.maxInputBytes() {
			return "", ErrOversizedPayload
		}
		if !utf8.Valid(body) || bytes.IndexByte(body, 0) >= 0 {
			return "", ErrMalformedPayload
		}
		if len(parts) >= maxItems {
			oversized = true
			continue
		}
		val := string(body)
		safeName := sanitizeMultipartKey(formName, cfg)
		if safeName == Redacted || IsSensitiveKey(formName) || IsSensitiveValue(val, cfg.Scrub) {
			parts = append(parts, safeName+"="+Redacted)
			continue
		}
		parts = append(parts, safeName+"="+sanitizeSafeScalar(val, cfg))
	}
	if !sawAny {
		return "", ErrMalformedPayload
	}
	if oversized {
		return "", ErrOversizedPayload
	}
	out := strings.Join(parts, "\n")
	if len(out) > cfg.maxOutputBytes() {
		return "", ErrOversizedPayload
	}
	if cfg.scrub(out) != out {
		return PayloadWithheld, nil
	}
	return out, nil
}

func sanitizeMultipartKey(raw string, cfg Config) string {
	clean := fence.Clean(raw)
	if cfg.scrub(raw) != raw || cfg.scrub(clean) != clean {
		return Redacted
	}
	return clipRunes(strings.Join(strings.Fields(clean), " "), 64)
}

// SanitizeText sanitizes free-form text (such as console messages or
// text/plain bodies) by filtering registered secrets, private keys, inline or
// multiline credentials, URLs, emails, and long token-like values BEFORE
// clipping. Binary or oversized text fails closed.
//
// Residual risk: heuristic filtering cannot recognize every secret embedded in
// arbitrary unstructured prose without a known key name, format, or registered
// secret value.
func SanitizeText(raw string, cfg Config) (string, error) {
	if len(raw) > cfg.maxInputBytes() {
		return MessageWithheld, ErrOversizedPayload
	}
	if !utf8.ValidString(raw) || strings.IndexByte(raw, 0) >= 0 {
		return MessageWithheld, ErrUnsupportedContentType
	}
	// Scrub registered secrets in place on the FULL unclipped text before
	// heuristic checks and byte clipping.
	scrubbed := cfg.scrub(raw)
	clean := cfg.scrub(fence.Clean(scrubbed))
	if IsSensitiveValue(scrubbed, nil) || IsSensitiveValue(clean, nil) || reURLText.MatchString(clean) {
		return MessageWithheld, nil
	}
	collapsed := cfg.scrub(strings.Join(strings.Fields(clean), " "))
	if IsSensitiveValue(collapsed, nil) || reURLText.MatchString(collapsed) {
		return MessageWithheld, nil
	}
	clipped := clipBytes(collapsed, cfg.maxOutputBytes())
	if cfg.scrub(clipped) != clipped {
		return MessageWithheld, nil
	}
	return clipped, nil
}

// SanitizePayload applies trusted-origin policy gating and then dispatches
// sanitization by Content-Type (JSON, forms, or plain text). Untrusted or
// opaque origins, oversized inputs, malformed structures, and unsupported or
// binary content types fail closed.
func SanitizePayload(originURL, contentType string, raw []byte, cfg Config) (PayloadResult, error) {
	return SanitizePayloadWithRedirects([]string{originURL}, contentType, raw, cfg)
}

// SanitizePayloadWithRedirects enforces that every URL in redirectChain belongs
// to the profile's trusted debugging origin scope before inspecting raw.
func SanitizePayloadWithRedirects(redirectChain []string, contentType string, raw []byte, cfg Config) (PayloadResult, error) {
	if !cfg.Policy.AllowsRedirectChain(redirectChain...) {
		return PayloadResult{Withheld: true, Reason: "untrusted origin"}, ErrUntrustedOrigin
	}
	if len(raw) > cfg.maxInputBytes() {
		return PayloadResult{Withheld: true, Reason: "oversized payload"}, ErrOversizedPayload
	}
	if strings.TrimSpace(contentType) == "" {
		return PayloadResult{Withheld: true, Reason: "unsupported content type"}, ErrUnsupportedContentType
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return PayloadResult{Withheld: true, Reason: "unsupported content type"}, ErrUnsupportedContentType
	}

	switch {
	case mediaType == "application/json" || mediaType == "text/json" ||
		(strings.HasPrefix(mediaType, "application/") && strings.HasSuffix(mediaType, "+json")):
		out, err := SanitizeJSON(raw, cfg)
		if err != nil {
			return PayloadResult{Withheld: true, Reason: err.Error()}, err
		}
		return PayloadResult{Content: string(out)}, nil

	case mediaType == "application/x-www-form-urlencoded" || mediaType == "multipart/form-data":
		out, err := SanitizeForm(contentType, raw, cfg)
		if err != nil {
			return PayloadResult{Withheld: true, Reason: err.Error()}, err
		}
		return PayloadResult{Content: out}, nil

	case mediaType == "text/plain":
		out, err := SanitizeText(string(raw), cfg)
		if err != nil {
			return PayloadResult{Withheld: true, Reason: err.Error()}, err
		}
		return PayloadResult{Content: out}, nil

	default:
		return PayloadResult{Withheld: true, Reason: "unsupported content type"}, ErrUnsupportedContentType
	}
}
