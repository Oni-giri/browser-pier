package vault

import (
	"net"
	"net/url"
	"strings"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

// Match is how an item's URI is compared with a page's address, as the
// server numbers the rules. An item's URI without one uses MatchHost.
type Match int

const (
	MatchDomain     Match = 0 // the same registrable domain (Public Suffix List)
	MatchHost       Match = 1 // the same host and port
	MatchStartsWith Match = 2 // the same origin, and the page's path starts with the URI's
	MatchExact      Match = 3 // the same origin, path and query
	MatchRegex      Match = 4 // never matches in BrowserPier
	MatchNever      Match = 5 // never matches
)

// URI is one of an item's addresses and its match rule; Match nil is the
// default (MatchHost).
type URI struct {
	Value string
	Match *Match
}

// Rule is the URI's match rule, the default filled in.
func (u URI) Rule() Match {
	if u.Match == nil {
		return MatchHost
	}
	return *u.Match
}

// NeverMatches says the URI can never match a page in BrowserPier:
// regular expressions and Never are refused, as are app URIs and
// anything that isn't http(s).
func (u URI) NeverMatches() bool {
	if r := u.Rule(); r == MatchRegex || r == MatchNever || r < MatchDomain || r > MatchNever {
		return true
	}
	_, ok := parseItemURI(u.Value)
	return !ok
}

// Matches says whether a page at page may get this URI's login. Stricter
// than Bitwarden's own rules: no equivalent domains, no regular
// expressions, a URI with no scheme is https:// only, and Starts with
// compares the origin before the path, never the raw string.
func (u URI) Matches(page string) bool {
	if u.NeverMatches() {
		return false
	}
	want, ok := parseItemURI(u.Value)
	if !ok {
		return false
	}
	got, ok := parseAddress(page)
	if !ok || got.scheme != want.scheme {
		return false
	}
	switch u.Rule() {
	case MatchDomain:
		return sameSite(got.host, want.host)
	case MatchHost:
		return got.host == want.host && got.port == want.port
	case MatchStartsWith:
		if got.host != want.host || got.port != want.port {
			return false
		}
		path := got.path
		if want.query != "" {
			path += "?" + got.query
			return strings.HasPrefix(path, want.path+"?"+want.query)
		}
		return strings.HasPrefix(path, want.path)
	case MatchExact:
		return got.host == want.host && got.port == want.port && got.path == want.path && got.query == want.query
	}
	return false
}

// MatchesAny says whether any of the item's URIs matches the page.
func (s ItemSummary) MatchesAny(page string) bool {
	for _, u := range s.URIs {
		if u.Matches(page) {
			return true
		}
	}
	return false
}

// HasUnmatchable says whether one of the item's URIs can never match (a
// regular expression, Never, an app's URI), for the profile page to
// explain.
func (s ItemSummary) HasUnmatchable() bool {
	for _, u := range s.URIs {
		if u.NeverMatches() {
			return true
		}
	}
	return false
}

// address is a URL cut into what the rules compare.
type address struct {
	scheme, host, port, path, query string
}

// otherSchemes are schemes an item's URI may name without "//"
// ("mailto:", "javascript:"), lower-case. Before "https://" is put in
// front of a URI with no "://", its text up to the first ":" is checked
// against them, so that "javascript:1234" or "data:80/foo" isn't read as
// a host and a port. (One with "@" in it, such as "mailto:a@example.com",
// is refused as a URL with a user name anyway.)
var otherSchemes = map[string]bool{
	"about": true, "androidapp": true, "blob": true, "chrome": true, "data": true, "file": true, "ftp": true,
	"http": true, "https": true, "intent": true, "iosapp": true, "javascript": true, "mailto": true,
	"sip": true, "sips": true, "sms": true, "tel": true, "vbscript": true, "ws": true, "wss": true,
}

// parseItemURI reads an item's URI. One without a scheme is https://.
func parseItemURI(raw string) (address, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return address{}, false
	}
	if !strings.Contains(raw, "://") {
		if head, _, ok := strings.Cut(raw, ":"); ok && otherSchemes[strings.ToLower(head)] {
			return address{}, false
		}
		raw = "https://" + raw
	}
	return parseAddress(raw)
}

// parseAddress reads an http(s) URL with a host and no user name or
// password; nothing else is an address a login can go to.
func parseAddress(raw string) (address, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil {
		return address{}, false
	}
	a := address{scheme: strings.ToLower(u.Scheme)}
	switch a.scheme {
	case "https":
		a.port = "443"
	case "http":
		a.port = "80"
	default:
		return address{}, false // androidapp://, iosapp:// and the rest
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return address{}, false
	}
	if net.ParseIP(host) == nil {
		ascii, err := idna.Lookup.ToASCII(host)
		if err != nil {
			return address{}, false
		}
		host = ascii
	}
	a.host = host
	if p := u.Port(); p != "" {
		a.port = p
	}
	a.path = u.EscapedPath()
	if a.path == "" {
		a.path = "/"
	}
	a.query = u.RawQuery
	return a, true
}

// sameSite says whether two hosts have the same registrable domain. An IP
// address is only ever itself, and a host that is a public suffix (such
// as github.io or co.uk) only itself too.
func sameSite(a, b string) bool {
	if a == b {
		return true
	}
	if net.ParseIP(a) != nil || net.ParseIP(b) != nil {
		return false
	}
	ra, err := publicsuffix.EffectiveTLDPlusOne(a)
	if err != nil {
		return false
	}
	rb, err := publicsuffix.EffectiveTLDPlusOne(b)
	if err != nil {
		return false
	}
	return ra == rb
}
