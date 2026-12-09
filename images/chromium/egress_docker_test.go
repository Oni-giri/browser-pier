//go:build docker

package chromium

import (
	"net"
	"slices"
	"testing"
	"time"
)

// quietHosts are the hosts Chromium asked for on its own, with no page
// or person asking, that the image's managed policies turn off
// (ANTI-BOT.md, Background requests; TestMeasureBackgroundRequests).
var quietHosts = []string{
	"clients2.google.com",           // the network time, at start: BrowserNetworkTimeQueriesEnabled
	"connectivitycheck.gstatic.com", // the captive portal check, on a certificate error: AlternateErrorPagesEnabled
}

// TestBrowserAsksForNoBackgroundHost checks that a new profile, left idle
// for a minute after its first address opens, then given a typed address
// and an https address whose certificate fails, asks for none of
// quietHosts. It runs in newSuggestRig's isolated proxy, which refuses,
// and records, every host but the test's own, so a host shows up even
// though nothing reached it.
func TestBrowserAsksForNoBackgroundHost(t *testing.T) {
	r := newSuggestRig(t, testImage(t), false)
	time.Sleep(time.Minute)
	if tp := r.open(t, "http://site.test/typed", "human"); !r.opened(tp) {
		t.Errorf("the typed address never opened; site.test got %v", uris(r.since("site.test", tp.enter)))
	}
	// The rig's TLS server, whose certificate fails: without the policy,
	// Chromium checks for a captive portal on this error. The address must
	// reach the server, end on the error page and never get its request
	// through, or the check could pass on a bare preconnect.
	tp := r.open(t, "https://site.test/cert", "instant")
	if !slices.Contains(tp.targets, "site.test:443") {
		t.Errorf("the https address never reached the TLS server, so no certificate error was tried; the proxy reached %v", tp.targets)
	}
	if urls := r.b.pageURLs(); !slices.Contains(urls, "https://site.test/cert") {
		t.Errorf("no tab is on the https address's certificate error; the tabs are on %v", urls)
	}
	if got := r.since("site.test", tp.enter); len(got) != 0 {
		t.Errorf("the https address's request went through despite its certificate: site.test got %v", uris(got))
	}
	time.Sleep(20 * time.Second)

	refused := r.up.Refused()
	// What the image keeps (ANTI-BOT.md) shows the proxy does see
	// Chromium's own requests.
	if !slices.Contains(refused, "accounts.google.com:443") {
		t.Errorf("the browser asked for no accounts.google.com, which it does at every start, so the proxy may not see its own requests; it refused %v", refused)
	}
	var asked []string
	for _, tg := range refused {
		host, _, _ := net.SplitHostPort(tg)
		if slices.Contains(quietHosts, host) && !slices.Contains(asked, tg) {
			asked = append(asked, tg)
		}
	}
	if len(asked) != 0 {
		t.Errorf("the browser asked for %v, which the image's policies turn off (all it asked for: %v)", asked, refused)
	}
	t.Logf("refused, so nothing reached them: %v", refused)
}
