package pagetools

import (
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/cdp"
	"github.com/Oni-giri/browser-pier/internal/profiles"
)

func TestRedirectQueryRequiresEntireTrustedChain(t *testing.T) {
	trusted, err := profiles.NewDevToolsOriginPolicy(true, false, []string{"https://trusted.example"})
	if err != nil {
		t.Fatal(err)
	}
	all, err := profiles.NewDevToolsOriginPolicy(true, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	identity := func(s string) string { return s }
	ev := cdp.DebugRequestEvent{ResourceType: "EventSource", Phase: cdp.DebugRequestRedirect, ChainURLs: []string{"https://other.example/start"}, URL: "https://other.example/start", Status: 302, RedirectToURL: "https://trusted.example/end?order=fixture42", OriginAllowed: true}
	now := time.Now()
	denied := sanitizeDebugRequestUpdate(ev, trusted, identity, now, now)
	checkDenied := func(r *debugRequestRecord) {
		t.Helper()
		if strings.Contains(renderDebugRequestDetail(r, trusted, identity), "fixture42") || strings.Contains(r.RedirectToURL, "fixture42") {
			t.Fatal("untrusted redirect carried query")
		}
	}
	checkDenied(denied)
	allowed := sanitizeDebugRequestUpdate(ev, all, identity, now, now)
	if !strings.Contains(renderDebugRequestDetail(allowed, all, identity), "fixture42") {
		t.Fatal("trusted chain missing query")
	}
	if strings.Contains(renderDebugRequestDetail(allowed, trusted, identity), "fixture42") {
		t.Fatal("narrowed live policy exposed redirect query")
	}
	mergeDebugRequestRecord(allowed, &debugRequestRecord{OriginAllowed: false})
	checkDenied(allowed)
	mergeDebugRequestRecord(allowed, sanitizeDebugRequestUpdate(ev, all, identity, now, now))
	checkDenied(allowed)
}

func TestRedirectHeaderQueryAfterTrustNarrowed(t *testing.T) {
	all, err := profiles.NewDevToolsOriginPolicy(true, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	narrowed, err := profiles.NewDevToolsOriginPolicy(true, false, []string{"https://trusted.example"})
	if err != nil {
		t.Fatal(err)
	}
	identity := func(s string) string { return s }
	dest := "https://other.example/end?order=fixture42"
	ev := cdp.DebugRequestEvent{ResourceType: "EventSource", Phase: cdp.DebugRequestRedirect, ChainURLs: []string{"https://trusted.example/start"}, URL: "https://trusted.example/start", Status: 302, RedirectToURL: dest, OriginAllowed: true, RequestHeaders: []cdp.DebugHeader{{Name: "Referer", Value: dest}}, ResponseHeaders: []cdp.DebugHeader{{Name: "Location", Value: dest}}}
	r := sanitizeDebugRequestUpdate(ev, all, identity, time.Now(), time.Now())
	if got := renderDebugRequestDetail(r, all, identity); !strings.Contains(got, "Referer: "+dest) || !strings.Contains(got, "Location: "+dest) {
		t.Fatal("missing trusted headers")
	}
	if got := renderDebugRequestDetail(r, narrowed, identity); strings.Contains(got, "fixture42") || !strings.Contains(got, "Location: https://other.example/end") {
		t.Fatal("failed to remove the query on trust change")
	}
}
