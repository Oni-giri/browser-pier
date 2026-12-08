package seedimport

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/coder/websocket"
)

var updateGolden = flag.Bool("update-golden", false, "rewrite testdata/storage-state.golden.json")

const (
	goldenState = "testdata/storage-state.golden.json"
	testPass    = "correct horse battery"
)

// exportSample is a profile's cookies and localStorage as the export
// browser and the LevelDB reader give them.
func exportSample() ([]ExportCookie, []OriginStorage) {
	exp := float64(time.Date(2027, 6, 1, 12, 0, 0, 0, time.UTC).Unix())
	cookies := []ExportCookie{
		{Name: "sid", Value: "CANARY_COOKIE_VALUE_1", Domain: ".example.com", Path: "/", Expires: exp, HTTPOnly: true, Secure: true, SameSite: "Lax"},
		{Name: "pref", Value: "dark", Domain: "app.example.com", Path: "/settings", Expires: exp, Secure: true, SameSite: ""},
		{Name: "tmp", Value: "CANARY_SESSION_VALUE", Domain: "example.com", Path: "/", Expires: -1, Session: true, SameSite: "Strict"},
		{Name: "__Host-chip", Value: "c1", Domain: "embed.example.com", Path: "/", Expires: exp, Secure: true, SameSite: "None",
			PartitionKey: &PartitionKey{TopLevelSite: "https://news.example", HasCrossSiteAncestor: true}},
		{Name: "first", Value: "f1", Domain: "embed.example.com", Path: "/", Expires: exp, Secure: true, SameSite: "None",
			PartitionKey: &PartitionKey{TopLevelSite: "https://example.com"}},
		{Name: "other", Value: "o1", Domain: ".other.org", Path: "/", Expires: exp, SameSite: "Strict"},
	}
	storage := []OriginStorage{
		{Origin: "https://app.example.com", RegDomain: "example.com", Entries: map[string]string{"token": "CANARY_LS_VALUE", "clé ✓": "naïve 😀"}},
		{Origin: "https://storage-only.net", RegDomain: "storage-only.net", Entries: map[string]string{"k": "v"}},
	}
	return cookies, storage
}

func decrypt(t *testing.T, b []byte, pass string) ([]byte, error) {
	t.Helper()
	id, err := age.NewScryptIdentity(pass)
	if err != nil {
		t.Fatal(err)
	}
	r, err := age.Decrypt(bytes.NewReader(b), id)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

func TestExportSummaries(t *testing.T) {
	cookies, storage := exportSample()
	e := NewExport(cookies, storage, nil)
	var doms []string
	for _, d := range e.Domains {
		doms = append(doms, d.Domain)
	}
	if want := []string{"example.com", "other.org", "storage-only.net"}; !reflect.DeepEqual(doms, want) {
		t.Fatalf("domains = %v, want %v", doms, want)
	}
	ex := e.Domains[0]
	if ex.Cookies != 5 || ex.HTTPOnly != 1 || ex.Secure != 4 || !ex.HasLocalStorage || ex.StorageKeys != 2 || ex.StorageOrigins != 1 {
		t.Fatalf("example.com summary = %+v", ex)
	}
	if ex.LatestExpiry.Year() != 2027 {
		t.Fatalf("latest expiry = %v", ex.LatestExpiry)
	}
	if e.SessionCookies != 1 {
		t.Fatalf("session cookies = %d, want 1", e.SessionCookies)
	}
	if !e.Has("other.org") || e.Has("nowhere.test") || e.Has("") {
		t.Fatal("Has answers wrong")
	}
	if c, k := e.Counts([]string{"example.com", "storage-only.net"}); c != 5 || k != 3 {
		t.Fatalf("Counts = %d cookies, %d keys", c, k)
	}
}

// TestExportSkipsCookiesWithoutDomain: a cookie with no domain is listed
// under none, not under an empty one.
func TestExportSkipsCookiesWithoutDomain(t *testing.T) {
	e := NewExport([]ExportCookie{{Name: "a", Value: "1", Domain: "", Session: true}, {Name: "b", Value: "2", Domain: "."}}, nil, nil)
	if len(e.Domains) != 0 || e.SessionCookies != 0 || e.Has("") {
		t.Fatalf("export of domainless cookies = %+v", e)
	}
}

// TestExportGoldenRoundTrip: age -d gives Playwright storageState JSON
// for the ticked domains only, exactly as the golden file has it, which
// BrowserPier's own import then reads.
func TestExportGoldenRoundTrip(t *testing.T) {
	cookies, storage := exportSample()
	e := NewExport(cookies, storage, nil)
	var buf bytes.Buffer
	if err := e.Encrypt(&buf, []string{"storage-only.net", "example.com"}, testPass); err != nil {
		t.Fatal(err)
	}
	for _, canary := range []string{"CANARY", "example.com", "storageState", "cookies"} {
		if bytes.Contains(buf.Bytes(), []byte(canary)) {
			t.Fatalf("ciphertext holds %q in the clear", canary)
		}
	}
	if _, err := decrypt(t, buf.Bytes(), "wrong passphrase!"); err == nil {
		t.Fatal("decrypted with the wrong passphrase")
	}
	got, err := decrypt(t, buf.Bytes(), testPass)
	if err != nil {
		t.Fatal(err)
	}
	if *updateGolden {
		var pretty bytes.Buffer
		if err := json.Indent(&pretty, got, "", "  "); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(goldenState, append(pretty.Bytes(), '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(goldenState)
	if err != nil {
		t.Fatalf("golden file (regenerate with -update-golden): %v", err)
	}
	var gotV, wantV any
	if err := json.Unmarshal(got, &gotV); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	if err := json.Unmarshal(want, &wantV); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotV, wantV) {
		t.Fatalf("storageState differs from %s:\n%s", goldenState, got)
	}
	if strings.Contains(string(got), "other.org") {
		t.Fatal("an unticked domain was exported")
	}

	// Playwright's schema: every cookie has its fields, sameSite one of
	// three, and a partition key a string with _crHasCrossSiteAncestor.
	var state struct {
		Cookies []map[string]any `json:"cookies"`
		Origins []struct {
			Origin       string              `json:"origin"`
			LocalStorage []map[string]string `json:"localStorage"`
		} `json:"origins"`
	}
	if err := json.Unmarshal(got, &state); err != nil {
		t.Fatal(err)
	}
	for _, c := range state.Cookies {
		for _, f := range []string{"name", "value", "domain", "path", "expires", "httpOnly", "secure", "sameSite"} {
			if _, ok := c[f]; !ok {
				t.Fatalf("cookie %v lacks %q", c["name"], f)
			}
		}
		if ss := c["sameSite"]; ss != "Strict" && ss != "Lax" && ss != "None" {
			t.Fatalf("cookie %v sameSite = %v", c["name"], ss)
		}
		if pk, ok := c["partitionKey"]; ok {
			if _, isStr := pk.(string); !isStr {
				t.Fatalf("partitionKey isn't a string: %v", pk)
			}
			if _, ok := c["_crHasCrossSiteAncestor"].(bool); !ok {
				t.Fatalf("partitioned cookie %v lacks _crHasCrossSiteAncestor", c["name"])
			}
		}
		if c["name"] == "pref" && c["sameSite"] != "Lax" {
			t.Fatal("an unspecified sameSite must be written as Lax, as Playwright does")
		}
		if c["name"] == "tmp" && c["expires"] != float64(-1) {
			t.Fatal("a session cookie must expire at -1")
		}
	}
	if len(state.Origins) != 2 {
		t.Fatalf("origins = %+v", state.Origins)
	}

	// BrowserPier's own import reads it back (session cookies dropped, as
	// it always does).
	parsed, err := Parse(bytes.NewReader(got), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("import refuses the export: %v", err)
	}
	if parsed.Format != FormatPlaywright || parsed.TotalCookies != 4 || parsed.TotalSessionDropped != 1 {
		t.Fatalf("import read %+v", parsed)
	}
	if len(parsed.StorageByDomain["example.com"]) != 1 || parsed.StorageByDomain["example.com"][0].Entries["clé ✓"] != "naïve 😀" {
		t.Fatalf("import read localStorage %+v", parsed.StorageByDomain)
	}
}

func TestExportRefusesShortPassphrase(t *testing.T) {
	cookies, storage := exportSample()
	e := NewExport(cookies, storage, nil)
	for _, pass := range []string{"", "short", "123456789", strings.Repeat("x", 1025)} {
		var buf bytes.Buffer
		if err := e.Encrypt(&buf, []string{"example.com"}, pass); err == nil {
			t.Fatalf("passphrase of %d characters accepted", len(pass))
		}
		if buf.Len() != 0 {
			t.Fatalf("passphrase of %d characters: %d bytes written", len(pass), buf.Len())
		}
	}
}

// failingWriter fails after n bytes, as a download cut off midway.
type failingWriter struct {
	buf bytes.Buffer
	n   int
}

func (f *failingWriter) Write(p []byte) (int, error) {
	if f.buf.Len()+len(p) > f.n {
		k := f.n - f.buf.Len()
		f.buf.Write(p[:k])
		return k, io.ErrClosedPipe
	}
	return f.buf.Write(p)
}

// TestExportCutShortFailsToDecrypt: a stream that stops midway, or whose
// end is cut, never decrypts to part of the JSON.
func TestExportCutShortFailsToDecrypt(t *testing.T) {
	cookies, _ := exportSample()
	big := []OriginStorage{{Origin: "https://example.com", RegDomain: "example.com", Entries: map[string]string{}}}
	for i := range 5000 {
		big[0].Entries[fmt.Sprintf("key-%d", i)] = strings.Repeat("v", 40)
	}
	e := NewExport(cookies, big, nil)
	fw := &failingWriter{n: 100 << 10}
	if err := e.Encrypt(fw, []string{"example.com"}, testPass); err == nil {
		t.Fatal("a failed write wasn't reported")
	}
	if _, err := decrypt(t, fw.buf.Bytes(), testPass); err == nil {
		t.Fatal("a stream cut off midway decrypted")
	}
	var whole bytes.Buffer
	if err := e.Encrypt(&whole, []string{"example.com"}, testPass); err != nil {
		t.Fatal(err)
	}
	if _, err := decrypt(t, whole.Bytes()[:whole.Len()-20], testPass); err == nil {
		t.Fatal("a stream with its end cut decrypted")
	}
}

// fakeExportBrowser answers Storage.getCookies with raw, as Chromium does.
func fakeExportBrowser(t *testing.T, raw string) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_, _ = fmt.Fprintf(w, `{"webSocketDebuggerUrl":"ws://%s/devtools/browser/exp"}`, srv.Listener.Addr())
		case "/devtools/browser/exp":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.CloseNow() }()
			for {
				_, data, err := conn.Read(r.Context())
				if err != nil {
					return
				}
				var req struct {
					ID     int    `json:"id"`
					Method string `json:"method"`
				}
				_ = json.Unmarshal(data, &req)
				var resp string
				if req.Method == "Storage.getCookies" {
					resp = fmt.Sprintf(`{"id":%d,"result":{"cookies":%s}}`, req.ID, raw)
				} else {
					resp = fmt.Sprintf(`{"id":%d,"error":{"code":-32601,"message":"no %s"}}`, req.ID, req.Method)
				}
				_ = conn.Write(r.Context(), websocket.MessageText, []byte(resp))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestReadCookiesOverCDP(t *testing.T) {
	srv := fakeExportBrowser(t, `[
		{"name":"sid","value":"CANARY_CDP","domain":".example.com","path":"/","expires":1811246400,"size":13,"httpOnly":true,"secure":true,"session":false,"sameSite":"Lax","priority":"Medium","sourceScheme":"Secure","sourcePort":443},
		{"name":"s","value":"x","domain":"example.com","path":"/","expires":-1,"httpOnly":false,"secure":false,"session":true},
		{"name":"chip","value":"y","domain":"embed.example","path":"/","expires":1811246400,"secure":true,"session":false,"sameSite":"None","partitionKey":{"topLevelSite":"https://news.example","hasCrossSiteAncestor":true}},
		{"name":"old","value":"z","domain":"embed.example","path":"/","expires":1811246400,"secure":true,"session":false,"sameSite":"None","partitionKey":"https://news.example"},
		{"name":"opaque","value":"w","domain":"embed.example","path":"/","expires":1811246400,"secure":true,"session":false,"partitionKeyOpaque":true},
		{"name":"bad","value":"w","domain":"embed.example","path":"/","expires":1811246400,"secure":true,"session":false,"partitionKey":42}
	]`)
	got, err := readCookiesVia(context.Background(), srv.Client(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	want := []ExportCookie{
		{Name: "sid", Value: "CANARY_CDP", Domain: ".example.com", Path: "/", Expires: 1811246400, HTTPOnly: true, Secure: true, SameSite: "Lax"},
		{Name: "s", Value: "x", Domain: "example.com", Path: "/", Expires: -1, Session: true},
		{Name: "chip", Value: "y", Domain: "embed.example", Path: "/", Expires: 1811246400, Secure: true, SameSite: "None", PartitionKey: &PartitionKey{TopLevelSite: "https://news.example", HasCrossSiteAncestor: true}},
		{Name: "old", Value: "z", Domain: "embed.example", Path: "/", Expires: 1811246400, Secure: true, SameSite: "None", PartitionKey: &PartitionKey{TopLevelSite: "https://news.example"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}

	// Errors are fixed words.
	if _, err := readCookiesVia(context.Background(), http.DefaultClient, "http://127.0.0.1:1"); err == nil || strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("unreachable browser: %v", err)
	}
}
