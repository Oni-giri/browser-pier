package ui

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/sessions"
)

func TestRefusalsFor(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var r sessions.Refusals
	for i := range 8 {
		r.Local = append(r.Local, sessions.RefusedAddr{IP: fmt.Sprintf("192.168.1.%d", i+1), LastSeen: at.Add(time.Duration(i) * time.Second), Count: int64(i)})
	}
	r.Local = append(r.Local,
		sessions.RefusedAddr{IP: "not an address", LastSeen: at.Add(time.Hour)},
		sessions.RefusedAddr{IP: "::ffff:10.0.0.1", LastSeen: at.Add(-time.Hour), Ports: []int{8443, 0, 443, 80, 70000, 22}})
	r.LocalEvicted = 40
	r.Always.Count, r.Always.Last = 12, "::ffff:127.0.0.1"
	v := refusalsFor(r, false)
	if len(v.Rows) != maxRefusalRows || v.More != 4+40 || v.Always != 12 || v.AlwaysLast != "127.0.0.1" {
		t.Fatalf("%+v", v)
	}
	for i, row := range v.Rows {
		if want := fmt.Sprintf("192.168.1.%d", 8-i); row.IP != want || row.Note != refusalSetting || row.Count < 1 {
			t.Errorf("row %d: %+v, want %s first", i, row, want)
		}
	}
	// Ports: real ones only, three, in order; an address as it reads.
	r.Local = r.Local[len(r.Local)-1:]
	if row := refusalsFor(r, false).Rows[0]; row.IP != "10.0.0.1" || row.Ports != "22, 80, 443" || !row.Many || row.Count != 1 {
		t.Errorf("%+v", row)
	}

	// The context line: the proxy, then a pending restart, then the setting.
	for _, c := range []struct {
		upstream, running, profile bool
		want                       string
	}{
		{true, false, false, refusalViaProxy},
		{true, false, true, refusalViaProxy},
		{false, false, true, refusalRestart},
		{false, false, false, refusalSetting},
		{false, true, false, refusalSetting},
	} {
		r.Upstream, r.LocalNetwork = c.upstream, c.running
		if got := refusalsFor(r, c.profile).Rows[0].Note; got != c.want {
			t.Errorf("upstream %t, running %t, profile %t: %q", c.upstream, c.running, c.profile, got)
		}
	}
	if strings.Contains(refusalViaProxy, "Local network access") || strings.Contains(refusalViaProxy, "Let pages reach") || strings.Contains(refusalViaProxy, "Edit") {
		t.Error("the proxy's line points to the setting")
	}
	// The same port asked again is one port.
	r.Local[0].Ports = []int{80, 80, 443, 80}
	if row := refusalsFor(r, false).Rows[0]; row.Ports != "80, 443" {
		t.Errorf("ports %q, want each once", row.Ports)
	}
	r.Local[0].Ports = []int{80, 80, 80}
	if row := refusalsFor(r, false).Rows[0]; row.Ports != "80" || row.Many {
		t.Errorf("ports %q (many %t), want one", row.Ports, row.Many)
	}
	// Counts the browser sends can't overflow what the panel adds to them.
	huge := sessions.Refusals{LocalEvicted: math.MaxInt}
	for i := range maxRefusalRows + 3 {
		huge.Local = append(huge.Local, sessions.RefusedAddr{IP: fmt.Sprintf("10.0.0.%d", i+1)})
	}
	if v := refusalsFor(huge, false); v.More != 1<<31-1+3 {
		t.Errorf("more = %d", v.More)
	}
	if (refusalsFor(sessions.Refusals{}, false)).Any() {
		t.Error("nothing refused, yet something to show")
	}
}

// TestRefusalZones: an IPv6 zone is free text after the "%"; it never
// reaches the panel, of a local address or an always-blocked one.
func TestRefusalZones(t *testing.T) {
	for in, want := range map[string]string{
		"fd00::1%evil\u202etext":              "fd00::1",
		"fe80::1%evil":                        "fe80::1",
		"fe80::1%<script>alert(1)</script>":   "fe80::1",
		"fe80::1%" + strings.Repeat("a", 300): "fe80::1",
		"::ffff:10.0.0.1%evil":                "10.0.0.1",
	} {
		r := sessions.Refusals{Local: []sessions.RefusedAddr{{IP: in, Count: 1}}}
		r.Always.Count, r.Always.Last = 1, in
		v := refusalsFor(r, false)
		if len(v.Rows) != 1 || v.Rows[0].IP != want || v.AlwaysLast != want {
			t.Errorf("%q: %+v, want %s", in, v, want)
		}
	}
}

// TestPageName: a page's name is shown as plain ASCII text, at most 60
// characters, never decoded.
func TestPageName(t *testing.T) {
	for in, want := range map[string]string{
		"printer.lan":                     "printer.lan",
		"pay\u200bpal.com":                "pay?pal.com",               // zero-width space
		"\u202egoogle.com":                "?google.com",               // right-to-left override
		"\u0430pple.com":                  "?pple.com",                 // Cyrillic a
		"xn--pple-43d.com":                "xn--pple-43d.com",          // punycode stays punycode
		"a b\tc\x00d\x7f":                 "a?b?c?d?",                  // controls and spaces
		"<script>alert(1)</script>":       "<script>alert(1)</script>", // escaped by the template
		"\xff\xfe.test":                   "??.test",
		strings.Repeat("a", 300):          strings.Repeat("a", 60),
		strings.Repeat("\u200b", 300):     strings.Repeat("?", 60),
		"accounts.google.com.signin.test": "accounts.google.com.signin.test",
	} {
		if got := pageName(in); got != want {
			t.Errorf("pageName(%q) = %q, want %q", in, got, want)
		}
	}
}

// refusalsControl adds GET /proxy/refusals to the fixture's browsers,
// answering what answer holds (and counting the requests), before any
// is started.
func refusalsControl(f *fixture, answer *atomic.Value, asked *atomic.Int32) {
	next := f.rt.Control
	f.rt.Control = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/proxy/refusals" {
			asked.Add(1)
			answer.Load().(func(http.ResponseWriter))(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func answerJSON(s string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) { _, _ = w.Write([]byte(s)) }
}

// TestActivityPanelRefusals: the profile page's Activity panel shows the
// running browser's refusals beside the agent's entries, for the admin
// only, bounded, with the right context line, hostile names made plain.
func TestActivityPanelRefusals(t *testing.T) {
	f := newFixture(t)
	f.profile("google")
	var answer atomic.Value
	var asked atomic.Int32
	now := time.Now().UTC()
	stamp := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339Nano) }
	answer.Store(answerJSON(`{"local_network":false,"upstream":false,"entries":[
		{"first_seen":"` + stamp(-time.Minute) + `","last_seen":"` + stamp(time.Second) + `","count":12,"ip":"192.168.1.20","name":"<script>alert(1)</script>\u200bprinter.lan","ports":[443,80]},
		{"first_seen":"` + stamp(-time.Minute) + `","last_seen":"` + stamp(-time.Minute) + `","count":1,"ip":"10.0.0.7","ports":[8080]}],
		"local_evicted":0,"always":{"count":3,"last":"169.254.169.254"}}`))
	refusalsControl(f, &answer, &asked)
	s, _, err := f.m.Start(context.Background(), "google", "")
	if err != nil {
		t.Fatal(err)
	}
	f.m.Note(s.ID, "research-bot", "Clicked at 1, 2")

	side := f.get("/profiles/google/side").body
	want(t, reply{code: 200, body: side}, 200,
		`id="log-title">Activity</h2>`,
		`<li class="refusal">The browser was refused <span class="mono">192.168.1.20</span> (local network), ports 80, 443 <span class="num">(×12)</span><span class="refusal-name mono">&lt;script&gt;alert(1)&lt;/script&gt;?printer.lan</span><span class="refusal-note">This profile doesn&#39;t allow the local network (Edit settings → Let pages reach the local network; applies at the next start).</span>`,
		`The browser was refused <span class="mono">10.0.0.7</span> (local network), port 8080<span class="refusal-note">`,
		`The browser was refused 3 connections to addresses that are always blocked (such as <span class="mono">169.254.169.254</span>).`,
		"Refused connections show only while the browser runs, and clear when it stops.",
		"Clicked at 1, 2")
	if strings.Contains(side, "<script>") {
		t.Error("a page's name went out unescaped")
	}
	// The newest refusal first, the older one after the agent's entry.
	if a, b, c := strings.Index(side, "192.168.1.20"), strings.Index(side, "Clicked at 1, 2"), strings.Index(side, "10.0.0.7"); a >= b || b >= c {
		t.Errorf("rows out of order: %d %d %d", a, b, c)
	}
	refusals := between(side, `<li class="refusal">`, `</section>`)
	if strings.Contains(refusals, "<a ") {
		t.Error("a refusal links somewhere")
	}
	sum := between(side, `class="refusal-sum"`, `</div>`)
	if strings.Contains(sum, "Local network access") || strings.Contains(sum, "Let pages reach") || strings.Contains(sum, "Edit") || strings.Contains(sum, "proxy") {
		t.Errorf("the always-blocked summary hints at a setting: %s", sum)
	}
	// The full page renders the panel too.
	want(t, f.get("/profiles/google"), 200, `<span class="mono">192.168.1.20</span>`)

	// The refusals never become log entries.
	for _, a := range f.m.Activity(s.ID) {
		if strings.Contains(a.What, "refused") || strings.Contains(a.What, "192.168") {
			t.Errorf("a refusal in the activity log: %+v", a)
		}
	}
	// Pages without the panel don't ask.
	n := asked.Load()
	for _, path := range []string{"/profiles/google/log", "/profiles", "/"} {
		f.get(path)
	}
	if asked.Load() != n {
		t.Errorf("asked for refusals %d times outside the profile page", asked.Load()-n)
	}

	// The setting turned on since the browser started: restart to apply.
	p, _ := f.m.Profiles().Get(context.Background(), "google")
	p.LocalNetwork = true
	if _, err := f.m.Profiles().Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	want(t, f.get("/profiles/google/side"), 200, "Local network access is on for this profile; restart the browser to apply it.")
	// Through a proxy: where it would go, never the setting.
	answer.Store(answerJSON(`{"local_network":false,"upstream":true,"entries":[{"first_seen":"` + stamp(0) + `","last_seen":"` + stamp(0) + `","count":1,"ip":"192.168.1.20"}],"local_evicted":0,"always":{"count":0,"last":""}}`))
	side = f.get("/profiles/google/side").body
	want(t, reply{code: 200, body: side}, 200, "This profile uses a proxy: local addresses would be reached from the proxy&#39;s network, not yours.")
	if strings.Contains(side, "Local network access") || strings.Contains(side, "Let pages reach") || strings.Contains(side, "always blocked") {
		t.Error("the proxy's refusal names the setting, or an always-blocked summary with none")
	}

	// An older image (404), garbage or a browser too slow: the log alone.
	for _, a := range []func(http.ResponseWriter){
		func(w http.ResponseWriter) { http.Error(w, "404 page not found", http.StatusNotFound) },
		answerJSON(`{"entries":"nope"`),
		func(w http.ResponseWriter) { time.Sleep(3 * time.Second); answerJSON(`{}`)(w) },
	} {
		answer.Store(a)
		start := time.Now()
		side := f.get("/profiles/google/side").body
		if strings.Contains(side, "refusal") || !strings.Contains(side, "Clicked at 1, 2") || time.Since(start) > 2*time.Second {
			t.Errorf("without refusals, after %v: %.300s", time.Since(start), between(side, `id="log-title"`, `</section>`))
		}
	}
}

// TestActivityPanelRefusalFlood: hundreds of local addresses refused
// leave every agent entry in sight, with five rows and the rest counted.
func TestActivityPanelRefusalFlood(t *testing.T) {
	f := newFixture(t)
	f.profile("google")
	var answer atomic.Value
	var asked atomic.Int32
	// The forwarder keeps 64 of 300 addresses and counts the rest; all
	// refused after every agent entry.
	later := time.Now().Add(time.Hour).UTC()
	var b strings.Builder
	b.WriteString(`{"local_network":false,"upstream":false,"local_evicted":236,"always":{"count":5000,"last":"127.0.0.1"},"entries":[`)
	for i := range 64 {
		if i > 0 {
			b.WriteString(",")
		}
		at := later.Add(-time.Duration(i) * time.Second).Format(time.RFC3339Nano)
		fmt.Fprintf(&b, `{"first_seen":%q,"last_seen":%q,"count":3,"ip":"10.0.%d.%d","ports":[443]}`, at, at, (i+1)/256, (i+1)%256)
	}
	b.WriteString(`]}`)
	answer.Store(answerJSON(b.String()))
	refusalsControl(f, &answer, &asked)
	s, _, err := f.m.Start(context.Background(), "google", "")
	if err != nil {
		t.Fatal(err)
	}
	for i := range sideLog {
		f.m.Note(s.ID, "research-bot", fmt.Sprintf("Agent step %d.", i))
	}
	side := f.get("/profiles/google/side").body
	for i := range sideLog {
		if !strings.Contains(side, fmt.Sprintf("Agent step %d.", i)) {
			t.Fatalf("agent entry %d pushed out of the panel", i)
		}
	}
	if n := strings.Count(side, `<li class="refusal">`); n != maxRefusalRows {
		t.Errorf("%d refusal rows, want %d", n, maxRefusalRows)
	}
	want(t, reply{code: 200, body: side}, 200, "and 295 more local addresses refused",
		"The browser was refused 5000 connections to addresses that are always blocked")
	if asked.Load() != 1 {
		t.Errorf("asked %d times for one render", asked.Load())
	}
}
