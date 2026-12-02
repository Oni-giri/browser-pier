package seedimport

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

var fixedNow = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func futureExp() int64 { return fixedNow.Add(30 * 24 * time.Hour).Unix() }

func TestParsePlaywrightFormat(t *testing.T) {
	exp := futureExp()
	past := fixedNow.Add(-time.Hour).Unix()
	src := fmt.Sprintf(`{
		"cookies": [
			{"name":"sid","value":"v1","domain":".example.com","path":"/","expires":%d,"httpOnly":true,"secure":true,"sameSite":"Lax"},
			{"name":"host","value":"v2","domain":"app.example.com","path":"/app","expires":%d,"httpOnly":false,"secure":true,"sameSite":"Strict"},
			{"name":"part","value":"v3","domain":"sub.example.com","path":"/","expires":%d,"secure":true,"sameSite":"None","partitionKey":"https://top.example.org","_crHasCrossSiteAncestor":true},
			{"name":"badpart","value":"v4","domain":"sub.example.com","path":"/","expires":%d,"secure":true,"partitionKey":"javascript:alert(1)"},
			{"name":"sess","value":"s1","domain":".example.com","path":"/","expires":-1,"secure":true},
			{"name":"old","value":"o1","domain":".example.com","path":"/","expires":%d,"secure":true}
		],
		"origins": [
			{
				"origin": "https://app.example.com",
				"localStorage": [{"name":"theme","value":"dark"},{"name":"prefs","value":"1"}],
				"indexedDB": [{"name":"db1"},{"name":"db2"}]
			}
		]
	}`, exp, exp, exp, exp, past)

	p, err := Parse(strings.NewReader(src), fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	if p.Format != FormatPlaywright {
		t.Fatalf("format = %q, want playwright", p.Format)
	}
	if p.TotalCookies != 3 || p.TotalSessionDropped != 1 {
		t.Fatalf("totals = cookies:%d sessionDropped:%d, want 3, 1", p.TotalCookies, p.TotalSessionDropped)
	}
	if len(p.Domains) != 1 || p.Domains[0].Domain != "example.com" {
		t.Fatalf("domains = %+v", p.Domains)
	}
	d := p.Domains[0]
	if d.Cookies != 3 || d.HTTPOnly != 1 || d.Secure != 3 || d.SessionDropped != 1 || !d.HasLocalStorage || d.StorageKeys != 2 {
		t.Fatalf("domain summary = %+v", d)
	}
	cks := p.CookiesByDomain["example.com"]
	if cks[0].HostOnly || cks[0].Domain != ".example.com" || cks[0].SameSite != "Lax" {
		t.Errorf("domain cookie = %+v", cks[0])
	}
	if !cks[1].HostOnly || cks[1].Domain != "app.example.com" || cks[1].SameSite != "Strict" {
		t.Errorf("host-only cookie = %+v", cks[1])
	}
	if cks[2].PartitionKey == nil || cks[2].PartitionKey.TopLevelSite != "https://top.example.org" || !cks[2].PartitionKey.HasCrossSiteAncestor {
		t.Errorf("partitionKey = %+v", cks[2].PartitionKey)
	}
	wantDropped := map[string]int{
		"IndexedDB isn't supported":          2,
		"expired":                            1,
		"invalid partition key":              1,
		"session cookie (can't be imported)": 1,
	}
	for _, dr := range p.Dropped {
		if wantDropped[dr.Reason] != dr.Count {
			t.Errorf("dropped[%q] = %d, want %d", dr.Reason, dr.Count, wantDropped[dr.Reason])
		}
		delete(wantDropped, dr.Reason)
	}
	if len(wantDropped) != 0 {
		t.Errorf("missing dropped reasons: %+v", wantDropped)
	}
}

func TestParseCookieEditorFormat(t *testing.T) {
	exp := futureExp()
	src := fmt.Sprintf(`[
		{"domain":".site.example.org","name":"a","value":"1","path":"/","secure":true,"httpOnly":true,"sameSite":"no_restriction","expirationDate":%d,"hostOnly":false},
		{"domain":".api.site.example.org","name":"b","value":"2","secure":false,"sameSite":"lax","expirationDate":%d,"hostOnly":true},
		{"domain":"site.example.org","name":"c","value":"3","sameSite":"strict","expirationDate":%d},
		{"domain":"site.example.org","name":"d","value":"4","sameSite":"unspecified","expirationDate":%d},
		{"domain":"site.example.org","name":"s1","value":"5","session":true,"expirationDate":%d},
		{"domain":"site.example.org","name":"s2","value":"6"}
	]`, exp, exp, exp, exp, exp)

	p, err := Parse(strings.NewReader(src), fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	if p.Format != FormatCookieEditor {
		t.Fatalf("format = %q", p.Format)
	}
	if p.TotalCookies != 4 || p.TotalSessionDropped != 2 {
		t.Fatalf("totals = cookies:%d session:%d", p.TotalCookies, p.TotalSessionDropped)
	}
	cks := p.CookiesByDomain["example.org"]
	if len(cks) != 4 {
		t.Fatalf("cookies = %+v", cks)
	}
	if cks[0].HostOnly || cks[0].Domain != ".site.example.org" || cks[0].SameSite != "None" {
		t.Errorf("cookie 0 = %+v", cks[0])
	}
	// hostOnly: true strips leading dot even if domain had one.
	if !cks[1].HostOnly || cks[1].Domain != "api.site.example.org" || cks[1].SameSite != "Lax" || cks[1].Path != "/" {
		t.Errorf("cookie 1 = %+v", cks[1])
	}
	if !cks[2].HostOnly || cks[2].SameSite != "Strict" {
		t.Errorf("cookie 2 = %+v", cks[2])
	}
	if !cks[3].HostOnly || cks[3].SameSite != "" {
		t.Errorf("cookie 3 = %+v", cks[3])
	}
}

func TestParseNetscapeCookiesTxt(t *testing.T) {
	exp := futureExp()
	src := strings.Join([]string{
		"# Netscape HTTP Cookie File",
		"# This is a comment",
		"",
		fmt.Sprintf("#HttpOnly_.example.com\tTRUE\t/\tTRUE\t%d\tsid\tval1", exp),
		fmt.Sprintf("app.example.com\tFALSE\t/dash\tFALSE\t%d\tpref\tval2", exp),
		"app.example.com\tFALSE\t/\tFALSE\t0\tsess\tval3",
		fmt.Sprintf("192.168.1.5\tTRUE\t/\tFALSE\t%d\tipc\tval4", exp),
		fmt.Sprintf("intranet\tTRUE\t/\tFALSE\t%d\tsingle\tval5", exp),
	}, "\n")

	p, err := Parse(strings.NewReader(src), fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	if p.Format != FormatNetscape {
		t.Fatalf("format = %q", p.Format)
	}
	if p.TotalCookies != 4 || p.TotalSessionDropped != 1 {
		t.Fatalf("totals = cookies:%d session:%d", p.TotalCookies, p.TotalSessionDropped)
	}
	ex := p.CookiesByDomain["example.com"]
	if len(ex) != 2 {
		t.Fatalf("example.com cookies = %+v", ex)
	}
	if ex[0].HostOnly || !ex[0].HTTPOnly || ex[0].Domain != ".example.com" {
		t.Errorf("HttpOnly domain cookie = %+v", ex[0])
	}
	if !ex[1].HostOnly || ex[1].HTTPOnly || ex[1].Domain != "app.example.com" {
		t.Errorf("host-only cookie = %+v", ex[1])
	}
	// IP literal and single-label hosts are ALWAYS host-only even if TRUE.
	if c := p.CookiesByDomain["192.168.1.5"][0]; !c.HostOnly || c.Domain != "192.168.1.5" {
		t.Errorf("IP cookie = %+v", c)
	}
	if c := p.CookiesByDomain["intranet"][0]; !c.HostOnly || c.Domain != "intranet" {
		t.Errorf("single-label cookie = %+v", c)
	}
}

func TestRejectObscuraAndUnknownFormatsAndSizeCap(t *testing.T) {
	exp := futureExp()
	cases := []struct {
		name string
		body string
		want string
	}{
		{"obscura object cookies", fmt.Sprintf(`{"cookies":[{"name":"a","value":"b","domain":"example.com","http_only":true,"expires":%d}]}`, exp), "Obscura"},
		{"obscura array cookies", fmt.Sprintf(`[{"name":"a","value":"b","domain":"example.com","same_site":"Lax","expirationDate":%d}]`, exp), "Obscura"},
		{"obscura localStorage pairs", `{"cookies":[],"origins":[{"origin":"https://example.com","localStorage":[["k","v"]]}]}`, "Obscura"},
		{"arbitrary json object", `{"hello":"world"}`, "Playwright"},
		{"arbitrary json array", `[1,2,3]`, "Cookie-Editor"},
		{"plain text", "just some random text\nnot a cookie file\n", "cookies.txt"},
		{"empty", "   \n  ", "Playwright"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(strings.NewReader(tc.body), fixedNow)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Parse = %v, want error mentioning %q", err, tc.want)
			}
		})
	}

	// 5 MiB + 1 byte refused.
	big := bytes.Repeat([]byte("a"), MaxUploadBytes+1)
	if _, err := Parse(bytes.NewReader(big), fixedNow); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversized file = %v, want ErrTooLarge", err)
	}
}

func TestValidationRules(t *testing.T) {
	exp := futureExp()
	bigVal := strings.Repeat("x", MaxCookieBytes)
	src := fmt.Sprintf(`[
		{"domain":"com","name":"ps1","value":"1","expirationDate":%d},
		{"domain":"co.uk","name":"ps2","value":"1","expirationDate":%d},
		{"domain":"github.io","name":"ps3","value":"1","expirationDate":%d},
		{"domain":"example.com","name":"big","value":"%s","expirationDate":%d},
		{"domain":".example.com","name":"__Host-dom","value":"1","path":"/","secure":true,"hostOnly":false,"expirationDate":%d},
		{"domain":"example.com","name":"__Host-nosec","value":"1","path":"/","secure":false,"hostOnly":true,"expirationDate":%d},
		{"domain":"example.com","name":"__Host-path","value":"1","path":"/sub","secure":true,"hostOnly":true,"expirationDate":%d},
		{"domain":"example.com","name":"__Host-ok","value":"1","path":"/","secure":true,"hostOnly":true,"expirationDate":%d},
		{"domain":"example.com","name":"__Secure-bad","value":"1","secure":false,"expirationDate":%d},
		{"domain":"example.com","name":"__Secure-ok","value":"1","secure":true,"expirationDate":%d},
		{"domain":"example.com","name":"none-bad","value":"1","secure":false,"sameSite":"no_restriction","expirationDate":%d},
		{"domain":"example.com","name":"none-ok","value":"1","secure":true,"sameSite":"no_restriction","expirationDate":%d}
	]`, exp, exp, exp, bigVal, exp, exp, exp, exp, exp, exp, exp, exp, exp)

	p, err := Parse(strings.NewReader(src), fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	if p.TotalCookies != 3 {
		t.Fatalf("kept %d cookies, want 3 (__Host-ok, __Secure-ok, none-ok)", p.TotalCookies)
	}
	gotDropped := map[string]int{}
	for _, d := range p.Dropped {
		gotDropped[d.Reason] = d.Count
	}
	for reason, want := range map[string]int{
		"public suffix or invalid domain": 3,
		"cookie over 4,096 bytes":         1,
		"invalid __Host- cookie":          3,
		"invalid __Secure- cookie":        1,
		"SameSite=None without Secure":    1,
	} {
		if gotDropped[reason] != want {
			t.Errorf("dropped[%q] = %d, want %d (all: %+v)", reason, gotDropped[reason], want, gotDropped)
		}
	}
}

func TestLocalStorageValidationAndCaps(t *testing.T) {
	// Non-http origin refused.
	if _, err := Parse(strings.NewReader(`{"cookies":[],"origins":[{"origin":"file:///etc/passwd","localStorage":[{"name":"a","value":"b"}]}]}`), fixedNow); err == nil {
		t.Fatal("accepted file:// localStorage origin")
	}
	// Origin with path refused.
	if _, err := Parse(strings.NewReader(`{"cookies":[],"origins":[{"origin":"https://example.com/path","localStorage":[{"name":"a","value":"b"}]}]}`), fixedNow); err == nil {
		t.Fatal("accepted path-bearing localStorage origin")
	}
	// Non-string value refused.
	if _, err := Parse(strings.NewReader(`{"cookies":[],"origins":[{"origin":"https://example.com","localStorage":[{"name":"a","value":123}]}]}`), fixedNow); err == nil {
		t.Fatal("accepted non-string localStorage value")
	}
	// Per-origin 5 MiB cap (within 5 MiB upload size? Wait: 5 MiB upload cap applies to Parse,
	// so test a payload slightly under 5 MiB if possible or check cap directly with buildParsed/parsePlaywright).
	big := strings.Repeat("a", MaxOriginStorageBytes+1)
	raw := []byte(fmt.Sprintf(`{"cookies":[],"origins":[{"origin":"https://big.example.com","localStorage":[{"name":"k","value":"%s"}]}]}`, big))
	if _, _, err := parsePlaywright(raw, map[string]int{}); err == nil || !strings.Contains(err.Error(), "5 MiB") {
		t.Fatalf("per-origin cap = %v, want 5 MiB error", err)
	}
	// Total 20 MiB cap across 5 origins of 4.5 MiB each.
	chunk := strings.Repeat("b", (4<<20)+(512<<10))
	var b strings.Builder
	b.WriteString(`{"cookies":[],"origins":[`)
	for i := range 5 {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"origin":"https://o%d.example.com","localStorage":[{"name":"k","value":"%s"}]}`, i, chunk)
	}
	b.WriteString(`]}`)
	if _, _, err := parsePlaywright([]byte(b.String()), map[string]int{}); err == nil || !strings.Contains(err.Error(), "20 MiB") {
		t.Fatalf("total storage cap = %v, want 20 MiB error", err)
	}
}

func TestCheckCapsAndMergeDeduplication(t *testing.T) {
	// 149 existing + 2 new on example.com = 151 -> refused naming example.com.
	var existing []CookieKey
	for i := range 149 {
		existing = append(existing, CookieKey{Name: fmt.Sprintf("e%d", i), Domain: ".example.com", Path: "/"})
	}
	selected := []Cookie{
		{Name: "n1", Domain: ".example.com", Path: "/", RegDomain: "example.com"},
		{Name: "n2", Domain: ".example.com", Path: "/", RegDomain: "example.com"},
	}
	if err := CheckCaps(existing, selected); err == nil || !strings.Contains(err.Error(), "example.com") {
		t.Fatalf("per-domain cap = %v, want error naming example.com", err)
	}

	// Replacing an existing cookie (same name, domain, path) does NOT double-count.
	replace := []Cookie{
		{Name: "e0", Domain: ".example.com", Path: "/", RegDomain: "example.com"},
		{Name: "n1", Domain: ".example.com", Path: "/", RegDomain: "example.com"},
	}
	if err := CheckCaps(existing, replace); err != nil {
		t.Fatalf("merge at exact 150 cap failed: %v", err)
	}

	// Total 3,000 cap across many domains.
	var manyExisting []CookieKey
	for d := range 30 {
		for i := range 100 {
			manyExisting = append(manyExisting, CookieKey{Name: fmt.Sprintf("c%d", i), Domain: fmt.Sprintf(".d%d.example", d), Path: "/"})
		}
	}
	oneMore := []Cookie{{Name: "over", Domain: ".extra.example", Path: "/", RegDomain: "extra.example"}}
	if err := CheckCaps(manyExisting, oneMore); err == nil || !strings.Contains(err.Error(), "3000") {
		t.Fatalf("total cap = %v, want 3000 limit error", err)
	}
}

func TestValidateOriginDefaultPortsAndInvalidPorts(t *testing.T) {
	// Default ports are stripped and merged into canonical origins.
	raw := `{"cookies":[],"origins":[
		{"origin":"https://example.com:443","localStorage":[{"name":"a","value":"1"}]},
		{"origin":"https://example.com","localStorage":[{"name":"b","value":"2"}]},
		{"origin":"http://example.com:80","localStorage":[{"name":"c","value":"3"}]},
		{"origin":"https://example.com:8443","localStorage":[{"name":"d","value":"4"}]}
	]}`
	p, err := Parse(strings.NewReader(raw), fixedNow)
	if err != nil {
		t.Fatalf("Parse valid ports: %v", err)
	}
	got := map[string]map[string]string{}
	for _, o := range p.StorageByDomain["example.com"] {
		got[o.Origin] = o.Entries
	}
	if len(got) != 3 {
		t.Fatalf("origins = %+v, want 3 canonical origins", got)
	}
	if got["https://example.com"]["a"] != "1" || got["https://example.com"]["b"] != "2" {
		t.Fatalf("https://example.com entries = %+v, want a=1 and b=2", got["https://example.com"])
	}
	if got["http://example.com"]["c"] != "3" {
		t.Fatalf("http://example.com entries = %+v, want c=3", got["http://example.com"])
	}
	if got["https://example.com:8443"]["d"] != "4" {
		t.Fatalf("https://example.com:8443 entries = %+v, want d=4", got["https://example.com:8443"])
	}

	// Invalid ports are rejected.
	for _, bad := range []string{
		"https://example.com:0",
		"https://example.com:65536",
		"https://example.com:99999",
		"https://example.com:",
	} {
		in := fmt.Sprintf(`{"cookies":[],"origins":[{"origin":%q,"localStorage":[{"name":"k","value":"v"}]}]}`, bad)
		if _, err := Parse(strings.NewReader(in), fixedNow); err == nil {
			t.Errorf("origin %q accepted, want error", bad)
		}
	}
}

func TestIPv6CanonicalizationAndCaseInsensitivePrefixes(t *testing.T) {
	exp := futureExp()
	src := fmt.Sprintf(`{
		"cookies": [
			{"name":"__Host-bare","value":"1","domain":"2001:db8::1","path":"/","secure":true,"expires":%d},
			{"name":"__hOsT-expanded","value":"2","domain":"[2001:0DB8:0000::0001]","path":"/","secure":true,"expires":%d},
			{"name":"__HOST-bad-path","value":"3","domain":"example.com","path":"/sub","secure":true,"expires":%d},
			{"name":"__host-bad-dom","value":"4","domain":".example.com","path":"/","secure":true,"expires":%d},
			{"name":"__host-bad-sec","value":"5","domain":"example.com","path":"/","secure":false,"expires":%d},
			{"name":"__SeCuRe-bad","value":"6","domain":".example.com","path":"/","secure":false,"expires":%d},
			{"name":"__sEcUrE-ok","value":"7","domain":".example.com","path":"/","secure":true,"expires":%d},
			{"name":"bad-bracket","value":"8","domain":"[2001:db8::1","path":"/","secure":true,"expires":%d},
			{"name":"bad-v4-bracket","value":"9","domain":"[192.168.1.5]","path":"/","secure":true,"expires":%d},
			{"name":"bad-zone","value":"10","domain":"2001:db8::1%%eth0","path":"/","secure":true,"expires":%d}
		],
		"origins": [
			{"origin":"https://[2001:0DB8::0001]:443","localStorage":[{"name":"k","value":"v"}]}
		]
	}`, exp, exp, exp, exp, exp, exp, exp, exp, exp, exp)

	p, err := Parse(strings.NewReader(src), fixedNow)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.TotalCookies != 3 {
		t.Fatalf("TotalCookies = %d, want 3 (2 IPv6 + 1 __sEcUrE-ok); dropped=%+v", p.TotalCookies, p.Dropped)
	}
	v6 := p.CookiesByDomain["[2001:db8::1]"]
	if len(v6) != 2 {
		t.Fatalf("IPv6 cookies = %+v, want 2 under [2001:db8::1]", v6)
	}
	for _, ck := range v6 {
		if !ck.HostOnly || ck.Domain != "[2001:db8::1]" || ck.RegDomain != "[2001:db8::1]" {
			t.Errorf("canonical IPv6 cookie = %+v, want host-only [2001:db8::1]", ck)
		}
	}
	if st := p.StorageByDomain["[2001:db8::1]"]; len(st) != 1 || st[0].Origin != "https://[2001:db8::1]" {
		t.Fatalf("IPv6 localStorage = %+v, want single https://[2001:db8::1]", st)
	}

	gotDropped := map[string]int{}
	for _, d := range p.Dropped {
		gotDropped[d.Reason] = d.Count
	}
	for reason, want := range map[string]int{
		"invalid __Host- cookie":          3,
		"invalid __Secure- cookie":        1,
		"public suffix or invalid domain": 3,
	} {
		if gotDropped[reason] != want {
			t.Errorf("dropped[%q] = %d, want %d (all: %+v)", reason, gotDropped[reason], want, gotDropped)
		}
	}

	// CheckCaps deduplicates and counts bare vs bracketed/expanded IPv6 together.
	var existing []CookieKey
	for i := range 149 {
		existing = append(existing, CookieKey{Name: fmt.Sprintf("e%d", i), Domain: "[2001:db8::1]", Path: "/"})
	}
	// Replacing e0 via bare IPv6 spelling plus 1 new cookie fits at 150.
	fit := []Cookie{
		{Name: "e0", Domain: "2001:0DB8::0001", Path: "/", RegDomain: "2001:db8::1"},
		{Name: "new1", Domain: "2001:db8::1", Path: "/", RegDomain: "2001:db8::1"},
	}
	if err := CheckCaps(existing, fit); err != nil {
		t.Fatalf("CheckCaps IPv6 dedup at 150 failed: %v", err)
	}
	// Two new cookies via bare IPv6 spelling push [2001:db8::1] to 151 -> refused.
	over := []Cookie{
		{Name: "new1", Domain: "2001:db8::1", Path: "/", RegDomain: "2001:db8::1"},
		{Name: "new2", Domain: "[2001:0db8::1]", Path: "/", RegDomain: "[2001:db8::1]"},
	}
	if err := CheckCaps(existing, over); err == nil || !strings.Contains(err.Error(), "[2001:db8::1]") {
		t.Fatalf("CheckCaps IPv6 over cap = %v, want error naming [2001:db8::1]", err)
	}
}
