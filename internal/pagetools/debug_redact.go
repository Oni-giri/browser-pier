package pagetools

import (
	"github.com/Oni-giri/browser-pier/internal/debugsanitize"
	"github.com/Oni-giri/browser-pier/internal/profiles"
)

// Debugging is for test profiles. These helpers delegate to internal/debugsanitize
// so origin gating, registered-secret scrubbing, and credential filtering stay
// consistent across diagnostics. Arbitrary application text can still be sensitive.

// debugURL formats a metadata-only sanitized URL (userinfo, query, and fragment
// removed; registered secrets and sensitive path segments withheld/redacted).
func debugURL(raw string, scrub func(string) string) string {
	out, _ := debugsanitize.SanitizeURL(raw, debugsanitize.Config{
		Scrub:        scrub,
		IncludeQuery: false,
	})
	return out
}

// debugURLWithPolicy formats a URL using the profile's trusted debugging origin
// policy. Untrusted or opaque origins (and default metadata-only profiles) strip
// queries completely; trusted origins include sanitized query parameters while
// still redacting credentials, userinfo, fragments, and registered secrets
// before clipping.
func debugURLWithPolicy(raw string, policy profiles.DevToolsOriginPolicy, scrub func(string) string, maxBytes int) string {
	trusted := policy.AllowsURL(raw)
	out, _ := debugsanitize.SanitizeURL(raw, debugsanitize.Config{
		Scrub:          scrub,
		Policy:         policy,
		IncludeQuery:   trusted,
		MaxOutputBytes: maxBytes,
	})
	return out
}

// debugText sanitizes a free-form diagnostic message (filtering registered
// secrets, multiline credentials, URLs, emails, and tokens before clipping).
func debugText(raw string, scrub func(string) string) string {
	out, _ := debugsanitize.SanitizeText(raw, debugsanitize.Config{
		Scrub:          scrub,
		MaxInputBytes:  8192,
		MaxOutputBytes: 8192,
	})
	return out
}
