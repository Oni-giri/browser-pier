package vault

import "testing"

func TestURIMatching(t *testing.T) {
	def, domain, host, starts, exact, regex, never := (*Match)(nil), matchOf(MatchDomain), matchOf(MatchHost), matchOf(MatchStartsWith), matchOf(MatchExact), matchOf(MatchRegex), matchOf(MatchNever)
	cases := []struct {
		uri   string
		match *Match
		page  string
		want  bool
	}{
		// Default and Host: scheme, host and port.
		{"https://example.com/login", def, "https://example.com/other?x=1", true},
		{"https://example.com", def, "https://www.example.com/", false},
		{"https://example.com", def, "https://example.com:443/", true},
		{"https://example.com", def, "https://example.com:8443/", false},
		{"https://example.com:8443", host, "https://example.com:8443/a", true},
		{"https://example.com:8443", host, "https://example.com/a", false},
		{"https://EXAMPLE.com.", host, "https://example.COM/", true},
		{"https://bücher.example", host, "https://xn--bcher-kva.example/", true},
		// No scheme: https:// only. An http:// page needs an explicit http:// URI.
		{"example.com", def, "https://example.com/", true},
		{"example.com/login", def, "https://example.com/elsewhere", true},
		{"example.com", def, "http://example.com/", false},
		{"https://example.com", def, "http://example.com/", false},
		{"http://example.com", def, "http://example.com/", true},
		{"http://example.com", def, "https://example.com/", false},
		{"http://router.lan:8080", def, "http://router.lan:8080/", true},
		// Base domain: the registrable domain, by the Public Suffix List.
		{"https://example.com", domain, "https://accounts.example.com/", true},
		{"https://login.example.com", domain, "https://example.com/", true},
		{"https://example.com", domain, "https://example.com:8443/", true},
		{"https://example.com", domain, "http://example.com/", false},
		{"https://example.com", domain, "https://example.org/", false},
		{"https://example.co.uk", domain, "https://www.example.co.uk/", true},
		{"https://example.co.uk", domain, "https://other.co.uk/", false},
		{"https://co.uk", domain, "https://example.co.uk/", false},
		{"https://alice.github.io", domain, "https://alice.github.io/x", true},
		{"https://alice.github.io", domain, "https://mallory.github.io/", false},
		{"https://github.io", domain, "https://alice.github.io/", false},
		// No equivalent domains: google.com doesn't cover youtube.com.
		{"https://google.com", domain, "https://youtube.com/", false},
		{"https://google.com", domain, "https://google.co.uk/", false},
		// IP addresses are only themselves.
		{"https://192.168.1.10", domain, "https://192.168.1.10/", true},
		{"https://192.168.1.10", domain, "https://192.168.1.11/", false},
		{"https://192.168.1.10", def, "https://192.168.1.10:8443/", false},
		{"https://[fd00::1]:8443", def, "https://[fd00::1]:8443/", true},
		// Starts with: the same origin first, then the path.
		{"https://example.com/app", starts, "https://example.com/app/login", true},
		{"https://example.com/app", starts, "https://example.com/other", false},
		{"https://example.com", starts, "https://example.com.evil.net/", false},
		{"https://example.com", starts, "https://example.com/anything", true},
		{"https://example.com/a?x=1", starts, "https://example.com/a?x=12", true},
		{"https://example.com/a?x=1", starts, "https://example.com/a?y=1", false},
		{"https://example.com/app", starts, "http://example.com/app", false},
		{"https://example.com/app", starts, "https://example.com:8443/app", false},
		{"https://example.com/app", starts, "https://sub.example.com/app", false},
		// Exact: origin, path and query; the fragment doesn't count.
		{"https://example.com/login?next=1", exact, "https://example.com/login?next=1#top", true},
		{"https://example.com/login?next=1", exact, "https://example.com/login?next=2", false},
		{"https://example.com/login", exact, "https://example.com/login/", false},
		{"https://example.com", exact, "https://example.com/", true},
		// Regular expressions and Never never match.
		{`^https://example\.com/.*$`, regex, "https://example.com/", false},
		{"https://example.com", never, "https://example.com/", false},
		// App URIs and other schemes are ignored.
		{"androidapp://com.example.app", def, "https://example.com/", false},
		{"iosapp://com.example.app", def, "https://example.com/", false},
		{"ftp://example.com", def, "ftp://example.com/", false},
		// Other schemes without "//" aren't a host and a port, and a user
		// name in a URI or a page refuses it.
		{"mailto:user@example.com", def, "https://example.com/", false},
		{"tel:123@example.com", def, "https://example.com/", false},
		{"sip:alice@example.com", def, "https://example.com/", false},
		{"androidapp:foo@example.com", def, "https://example.com/", false},
		{"https://evil.com@example.com", def, "https://example.com/", false},
		{"https://example.com", def, "https://evil.com@example.com/", false},
		{"javascript:1234", def, "https://javascript:1234/", false},
		{"JavaScript:1234", def, "https://javascript:1234/", false},
		{"data:80/foo", def, "https://data/foo", false},
		{"data:80/foo", def, "https://data:80/foo", false},
		// A host and a port without a scheme still are.
		{"example.com:8443/login", def, "https://example.com:8443/", true},
		{"example.com:8443/login", def, "https://example.com/", false},
		{"[::1]:8443", def, "https://[::1]:8443/", true},
		{"localhost:3000", def, "https://localhost:3000/", true},
		// A page that isn't an http(s) address matches nothing.
		{"https://example.com", def, "chrome://settings", false},
		{"https://example.com", def, "", false},
		{"", def, "https://example.com/", false},
	}
	for _, c := range cases {
		u := URI{Value: c.uri, Match: c.match}
		if got := u.Matches(c.page); got != c.want {
			r := "default"
			if c.match != nil {
				r = string(rune('0' + int(*c.match)))
			}
			t.Errorf("URI %q (match %s) on %q: %v, want %v", c.uri, r, c.page, got, c.want)
		}
	}
}

func TestUnmatchableURIsAreFlagged(t *testing.T) {
	s := ItemSummary{URIs: []URI{{Value: "https://example.com"}}}
	if s.HasUnmatchable() {
		t.Fatal("a plain URI flagged")
	}
	for _, u := range []URI{
		{Value: ".*", Match: matchOf(MatchRegex)},
		{Value: "https://example.com", Match: matchOf(MatchNever)},
		{Value: "androidapp://com.example"},
		{Value: "mailto:user@example.com"},
		{Value: "javascript:1234"},
		{Value: "https://evil.com@example.com"},
		{Value: "https://example.com", Match: matchOf(Match(9))},
	} {
		s := ItemSummary{URIs: []URI{{Value: "https://example.com"}, u}}
		if !s.HasUnmatchable() {
			t.Errorf("%+v not flagged", u)
		}
	}
	if !(ItemSummary{URIs: []URI{{Value: "https://a.example"}, {Value: "https://b.example"}}}).MatchesAny("https://b.example/") {
		t.Fatal("MatchesAny missed the second URI")
	}
}
