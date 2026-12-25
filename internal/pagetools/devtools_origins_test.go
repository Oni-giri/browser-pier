package pagetools

import (
	"strings"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/cdp"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/scrub"
)

// TestTrustedOriginDiagnosticsScopingAndSanitization is a regression test that
// verifies trusted debugging origins expose benign first-party queries while
// excluding untrusted SSO/suffix-trick origins and redacting credentials and
// registered secrets before clipping.
func TestTrustedOriginDiagnosticsScopingAndSanitization(t *testing.T) {
	regSecret := "VAULT_DIAG_SENTINEL_42"
	hide := scrub.New([]string{regSecret}).String

	obs := observation{
		Origin:    1000,
		Available: true,
		Console: &cdp.ConsoleCounts{
			Errors: 2,
			Events: []cdp.ConsoleEvent{
				{Kind: "error", Timestamp: 1100, Message: "Invoice form invalid"},
				{Kind: "error", Timestamp: 1120, Message: "Authorization:\n  Bearer CONSOLE_SNT_01"},
			},
		},
		Resources: []resourceTime{
			{
				ID: 1, Kind: "fetch", Start: 10, Duration: 40, Status: 500,
				URL: "https://app.example.com:443/api/orders?view=open&token=FP_SNT_01&%70%61%73%73%77%6f%72%64=FP_SNT_02#frag",
			},
			{
				ID: 2, Kind: "fetch", Start: 20, Duration: 50, Status: 401,
				URL: "https://sso.idp.example/authorize?sso_hint=SSO_PARAM_01&code=SSO_SNT_02",
			},
			{
				ID: 3, Kind: "fetch", Start: 30, Duration: 30, Status: 502,
				URL: "https://app.example.com.evil.com/api/orders?view=spoofed_suffix",
			},
			{
				ID: 4, Kind: "fetch", Start: 40, Duration: 20, Status: 500,
				URL: "https://app.example.com/api/check?q=" + regSecret,
			},
			{
				ID: 5, Kind: "fetch", Start: 50, Duration: 25, Status: 500,
				URL: "https://user:USERINFO_SNT_03@app.example.com/api/profile?view=tab",
			},
			{
				ID: 6, Kind: "fetch", Start: 60, Duration: 10, Status: 0,
				URL: "data:text/plain,OPAQUE_SNT_04",
			},
		},
	}

	sentinels := []string{
		"CONSOLE_SNT_01",
		"FP_SNT_01",
		"FP_SNT_02",
		"SSO_SNT_02",
		"USERINFO_SNT_03",
		"OPAQUE_SNT_04",
		regSecret,
		"#frag",
	}

	// 1. Default empty policy -> metadata only (no query strings on any origin).
	emptyPol, err := profiles.NewDevToolsOriginPolicy(true, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	metaNet := obs.reportWithPolicy("network", emptyPol, hide)
	for _, forbidden := range append(slicesClone(sentinels), "view=open", "SSO_PARAM_01", "spoofed_suffix") {
		if strings.Contains(metaNet, forbidden) {
			t.Errorf("metadata-only leaked %q:\n%s", forbidden, metaNet)
		}
	}

	// 2. Explicit trusted origin (first-party only): first-party benign query is
	// included and sanitized; SSO, suffix-trick, and userinfo URLs stay stripped.
	fpPol, err := profiles.NewDevToolsOriginPolicy(true, false, []string{"https://app.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	fpNet := obs.reportWithPolicy("network", fpPol, hide)
	fpDiag := obs.reportWithPolicy("diagnose", fpPol, hide)
	for _, out := range []string{fpNet, fpDiag} {
		for _, forbidden := range append(slicesClone(sentinels), "SSO_PARAM_01", "spoofed_suffix", "view=tab") {
			if strings.Contains(out, forbidden) {
				t.Errorf("first-party policy leaked %q:\n%s", forbidden, out)
			}
		}
		if !strings.Contains(out, "https://app.example.com/api/orders?view=open&token=[redacted]&password=[redacted]") {
			t.Errorf("expected sanitized first-party query in:\n%s", out)
		}
		if !strings.Contains(out, "https://sso.idp.example/authorize") {
			t.Errorf("expected metadata-only SSO path in:\n%s", out)
		}
	}
	if !strings.Contains(fpDiag, "Invoice form invalid") {
		t.Errorf("expected benign console message in diagnose:\n%s", fpDiag)
	}

	// 3. Explicit all-origins policy: both HTTP(S) origins get sanitized queries,
	// while all credentials, userinfo, registered secrets, and opaque URLs stay protected.
	allPol, err := profiles.NewDevToolsOriginPolicy(true, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	allNet := obs.reportWithPolicy("network", allPol, hide)
	for _, forbidden := range append(slicesClone(sentinels), "view=tab") {
		if strings.Contains(allNet, forbidden) {
			t.Errorf("all-origins policy leaked %q:\n%s", forbidden, allNet)
		}
	}
	if !strings.Contains(allNet, "view=open") || !strings.Contains(allNet, "sso_hint=SSO_PARAM_01&code=[redacted]") {
		t.Errorf("expected sanitized queries on all HTTP(S) origins:\n%s", allNet)
	}
}

func slicesClone(in []string) []string {
	out := make([]string, len(in))
	copy(out, in)
	return out
}
