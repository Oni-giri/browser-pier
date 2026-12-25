package debugsanitize

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/scrub"
)

func assertNoSentinels(t *testing.T, label, output string, err error, sentinels ...string) {
	t.Helper()
	for _, s := range sentinels {
		if strings.Contains(output, s) {
			t.Errorf("%s: output leaked sentinel %q:\n%s", label, s, output)
		}
		if err != nil && strings.Contains(err.Error(), s) {
			t.Errorf("%s: error leaked sentinel %q: %v", label, s, err)
		}
	}
}

func TestSanitizeHeadersTable(t *testing.T) {
	regSecret := "VAULT_HDR_SENTINEL_99"
	sc := scrub.New([]string{regSecret}).String
	pol, err := profiles.NewDevToolsOriginPolicy(true, false, []string{"https://app.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Scrub: sc, Policy: pol, MaxValueChars: 60}

	cases := []struct {
		name      string
		pairs     []HeaderPair
		sentinels []string
		wantSub   []string
		wantErr   error
	}{
		{
			name: "authorization_mixed_case_and_proxy_auth",
			pairs: []HeaderPair{
				{Name: "aUtHoRiZaTiOn", Value: "Bearer HDR_SNT_01"},
				{Name: "Proxy-Authorization", Value: "Basic HDR_SNT_02"},
				{Name: "X-Request-Id", Value: "req-42"},
			},
			sentinels: []string{"HDR_SNT_01", "HDR_SNT_02"},
			wantSub:   []string{"aUtHoRiZaTiOn=[redacted]", "Proxy-Authorization=[redacted]", "X-Request-Id=req-42"},
		},
		{
			name: "repeated_cookies_and_set_cookie",
			pairs: []HeaderPair{
				{Name: "Cookie", Value: "sid=HDR_SNT_03; pref=dark"},
				{Name: "Set-Cookie", Value: "s1=HDR_SNT_04; HttpOnly; Secure"},
				{Name: "sEt-CoOkIe", Value: "s2=HDR_SNT_05; SameSite=Lax"},
			},
			sentinels: []string{"HDR_SNT_03", "HDR_SNT_04", "HDR_SNT_05"},
			wantSub:   []string{"Cookie=[redacted]", "Set-Cookie=[redacted]", "sEt-CoOkIe=[redacted]"},
		},
		{
			name: "repeated_custom_header_second_sensitive",
			pairs: []HeaderPair{
				{Name: "X-Custom", Value: "benign-value"},
				{Name: "X-Custom", Value: "Bearer HDR_SNT_06"},
				{Name: "X-API-Key", Value: "HDR_SNT_07"},
			},
			sentinels: []string{"HDR_SNT_06", "HDR_SNT_07"},
			wantSub:   []string{"X-Custom=benign-value", "X-Custom=[redacted]", "X-API-Key=[redacted]"},
		},
		{
			name: "multiline_folded_header_credential",
			pairs: []HeaderPair{
				{Name: "X-Trace", Value: "ok\r\nAuthorization: Bearer HDR_SNT_08"},
				{Name: "X-Note", Value: "line1\nCookie: sid=HDR_SNT_09"},
			},
			sentinels: []string{"HDR_SNT_08", "HDR_SNT_09"},
			wantSub:   []string{"X-Trace=[redacted]", "X-Note=[redacted]"},
		},
		{
			name: "oversized_credential_and_registered_secret_before_clip",
			pairs: []HeaderPair{
				{Name: "X-Debug", Value: strings.Repeat("a ", 50) + "password=HDR_SNT_10"},
				{Name: "X-Vault", Value: strings.Repeat("b ", 50) + regSecret},
			},
			sentinels: []string{"HDR_SNT_10", regSecret},
			wantSub:   []string{"X-Debug=[redacted]", "X-Vault=[redacted]"},
		},
		{
			name: "referer_and_location_url_userinfo_and_untrusted_query",
			pairs: []HeaderPair{
				{Name: "Referer", Value: "https://alice:HDR_SNT_11@app.example.com:443/api/items?view=open&token=HDR_SNT_12#frag"},
				{Name: "Location", Value: "https://sso.idp.example/authorize?sso_hint=HDR_SNT_13&code=HDR_SNT_14"},
			},
			sentinels: []string{"HDR_SNT_11", "HDR_SNT_12", "HDR_SNT_13", "HDR_SNT_14", "frag"},
			wantSub:   []string{"Referer=https://app.example.com/api/items", "Location=https://sso.idp.example/authorize"},
		},
		{
			name: "malformed_header_name_fails_closed",
			pairs: []HeaderPair{
				{Name: "Bad Header", Value: "HDR_SNT_15"},
			},
			sentinels: []string{"HDR_SNT_15"},
			wantErr:   ErrMalformedPayload,
		},
		{
			name: "oversized_headers_fail_closed",
			pairs: []HeaderPair{
				{Name: "X-Huge", Value: strings.Repeat("x", DefaultMaxInputBytes) + "HDR_SNT_16"},
			},
			sentinels: []string{"HDR_SNT_16"},
			wantErr:   ErrOversizedPayload,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SanitizeHeaderPairs(tc.pairs, cfg)
			var rendered strings.Builder
			for _, p := range got {
				rendered.WriteString(p.Name)
				rendered.WriteByte('=')
				rendered.WriteString(p.Value)
				rendered.WriteByte('\n')
			}
			out := rendered.String()
			assertNoSentinels(t, tc.name, out, err, tc.sentinels...)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			for _, sub := range tc.wantSub {
				if !strings.Contains(out, sub) {
					t.Errorf("missing %q in:\n%s", sub, out)
				}
			}
		})
	}

	// Verify http.Header convenience wrapper as well.
	h := http.Header{
		"Authorization": []string{"Bearer HDR_MAP_SNT"},
		"Accept":        []string{"application/json"},
	}
	sanH, err := SanitizeHeaders(h, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if sanH.Get("Authorization") != Redacted || sanH.Get("Accept") != "application/json" {
		t.Fatalf("SanitizeHeaders = %v", sanH)
	}
}

func TestSanitizeQueryAndURLTable(t *testing.T) {
	regSecret := "VAULT_QUERY_SENTINEL_88"
	sc := scrub.New([]string{regSecret}).String
	cfg := Config{Scrub: sc, MaxValueChars: 40}

	queryCases := []struct {
		name      string
		raw       string
		sentinels []string
		wantSub   []string
		wantErr   error
	}{
		{
			name:      "repeated_and_mixed_case_keys",
			raw:       "view=open&Token=Q_SNT_01&token=Q_SNT_02&tag=ok&tag=Bearer+Q_SNT_03",
			sentinels: []string{"Q_SNT_01", "Q_SNT_02", "Q_SNT_03"},
			wantSub:   []string{"view=open", "Token=[redacted]", "token=[redacted]", "tag=ok", "tag=[redacted]"},
		},
		{
			name:      "percent_and_double_encoded_and_bracketed_keys",
			raw:       "%70%61%73%73%77%6f%72%64=Q_SNT_04&to%256ben=Q_SNT_05&user%5Bsecret%5D=Q_SNT_06&page=2",
			sentinels: []string{"Q_SNT_04", "Q_SNT_05", "Q_SNT_06"},
			wantSub:   []string{"password=[redacted]", "page=2"},
		},
		{
			name:      "semicolon_smuggling_and_multiline_encoded_credential",
			raw:       "ok=1;password=Q_SNT_07&note=hello%0Apassword%3DQ_SNT_08",
			sentinels: []string{"Q_SNT_07", "Q_SNT_08"},
			wantSub:   []string{"ok=1", "password=[redacted]", "note=[redacted]"},
		},
		{
			name:      "oversized_credential_value_filtered_before_clip",
			raw:       "note=" + strings.Repeat("x+", 40) + "Bearer+Q_SNT_09&vault=" + strings.Repeat("y+", 40) + regSecret,
			sentinels: []string{"Q_SNT_09", regSecret},
			wantSub:   []string{"note=[redacted]", "vault=[redacted]"},
		},
		{
			name:      "truncated_percent_escape_fails_closed",
			raw:       "token=Q_SNT_10&bad=%2",
			sentinels: []string{"Q_SNT_10"},
			wantErr:   ErrMalformedPayload,
		},
		{
			name:      "invalid_percent_escape_fails_closed",
			raw:       "%ZZ=Q_SNT_11",
			sentinels: []string{"Q_SNT_11"},
			wantErr:   ErrMalformedPayload,
		},
		{
			name:      "oversized_query_fails_closed",
			raw:       "q=" + strings.Repeat("a", DefaultMaxInputBytes) + "Q_SNT_12",
			sentinels: []string{"Q_SNT_12"},
			wantErr:   ErrOversizedPayload,
		},
	}

	for _, tc := range queryCases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := SanitizeQuery(tc.raw, cfg)
			assertNoSentinels(t, tc.name, out, err, tc.sentinels...)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			for _, sub := range tc.wantSub {
				if !strings.Contains(out, sub) {
					t.Errorf("missing %q in %q", sub, out)
				}
			}
		})
	}

	// Registered secret straddling query delimiter '&'.
	straddleScrub := scrub.New([]string{"STRADDLE_A&b=STRADDLE_B"}).String
	if out, err := SanitizeQuery("a=STRADDLE_A&b=STRADDLE_B&c=1", Config{Scrub: straddleScrub}); err != nil || strings.Contains(out, "STRADDLE_A") || strings.Contains(out, "STRADDLE_B") {
		t.Fatalf("straddling query secret leaked: out=%q err=%v", out, err)
	}

	// URL userinfo, default port, IPv6, and malformed/opaque fail-closed.
	urlCases := []struct {
		name         string
		raw          string
		includeQuery bool
		sentinels    []string
		want         string
		wantErr      error
	}{
		{
			name:         "strip_userinfo_and_fragment_keep_sanitized_query",
			raw:          "https://alice:URL_SNT_01@App.Example.com:443/api/orders?view=open&token=URL_SNT_02#URL_SNT_03",
			includeQuery: true,
			sentinels:    []string{"URL_SNT_01", "URL_SNT_02", "URL_SNT_03"},
			want:         "https://app.example.com/api/orders?view=open&token=[redacted]",
		},
		{
			name:         "metadata_only_strips_query",
			raw:          "https://alice:URL_SNT_04@app.example.com:8080/api/orders?view=open#frag",
			includeQuery: false,
			sentinels:    []string{"URL_SNT_04", "view=open", "frag"},
			want:         "https://app.example.com:8080/api/orders",
		},
		{
			name:         "ipv6_default_port_normalized",
			raw:          "http://[0:0:0:0:0:0:0:1]:80/api/ping?ok=1&secret=URL_SNT_05",
			includeQuery: true,
			sentinels:    []string{"URL_SNT_05"},
			want:         "http://[::1]/api/ping?ok=1&secret=[redacted]",
		},
		{
			name:      "double_at_ambiguous_authority_fails_closed",
			raw:       "https://user:URL_SNT_06@evil.example@app.example.com/api",
			sentinels: []string{"URL_SNT_06"},
			want:      URLWithheld,
			wantErr:   ErrMalformedPayload,
		},
		{
			name:      "opaque_data_url_fails_closed",
			raw:       "data:text/plain,URL_SNT_07",
			sentinels: []string{"URL_SNT_07"},
			want:      URLWithheld,
			wantErr:   ErrMalformedPayload,
		},
		{
			name:      "registered_secret_in_url_withheld_before_split",
			raw:       "https://app.example.com/path/" + regSecret + "/tail",
			sentinels: []string{regSecret},
			want:      URLWithheld,
		},
	}
	for _, tc := range urlCases {
		t.Run(tc.name, func(t *testing.T) {
			c := cfg
			c.IncludeQuery = tc.includeQuery
			out, err := SanitizeURL(tc.raw, c)
			assertNoSentinels(t, tc.name, out, err, tc.sentinels...)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if out != tc.want {
				t.Errorf("got %q, want %q", out, tc.want)
			}
		})
	}
}

func TestSanitizeJSONTable(t *testing.T) {
	regSecret := "VAULT_JSON_SENTINEL_77"
	sc := scrub.New([]string{regSecret}).String
	cfg := Config{Scrub: sc, MaxValueChars: 50, MaxDepth: 8}

	cases := []struct {
		name      string
		raw       string
		sentinels []string
		wantSub   []string
		wantErr   error
	}{
		{
			name:      "nested_arrays_mixed_case_encoded_and_unicode_keys",
			raw:       `{"ok":true,"status_code":200,"items":[[{"PaSsWoRd":"JS_SNT_01"},["Bearer JS_SNT_02",{"%74%6f%6b%65%6e":"JS_SNT_03","\u0070assword":"JS_SNT_04"}]]]}`,
			sentinels: []string{"JS_SNT_01", "JS_SNT_02", "JS_SNT_03", "JS_SNT_04"},
			wantSub:   []string{`"ok":true`, `"status_code":200`, `"[redacted]"`},
		},
		{
			name:      "repeated_duplicate_keys_both_inspected",
			raw:       `{"token":"JS_SNT_05","token":"JS_SNT_06","note":"Bearer JS_SNT_07","note":"safe"}`,
			sentinels: []string{"JS_SNT_05", "JS_SNT_06", "JS_SNT_07"},
			wantSub:   []string{`"note":"[redacted]"`, `"note":"safe"`},
		},
		{
			name:      "sensitive_key_with_nested_array_and_object",
			raw:       `{"cookies":["JS_SNT_08","JS_SNT_09"],"credentials":{"nested":["JS_SNT_10"],"pin":123456},"order_id":"ord-9"}`,
			sentinels: []string{"JS_SNT_08", "JS_SNT_09", "JS_SNT_10", "123456"},
			wantSub:   []string{`"cookies":"[redacted]"`, `"credentials":"[redacted]"`, `"order_id":"ord-9"`},
		},
		{
			name:      "multiline_and_truncated_pem_credentials",
			raw:       `{"pem":"-----BEGIN PRIVATE KEY-----\nJS_SNT_11\n-----END PRIVATE KEY-----","trunc":"-----BEGIN EC PRIVATE KEY-----\nJS_SNT_12","folded":"Authorization:\n  Bearer JS_SNT_13"}`,
			sentinels: []string{"JS_SNT_11", "JS_SNT_12", "JS_SNT_13"},
			wantSub:   []string{`"pem":"[redacted]"`, `"trunc":"[redacted]"`, `"folded":"[redacted]"`},
		},
		{
			name:      "oversized_value_with_credential_and_registered_secret_before_clip",
			raw:       `{"msg":"` + strings.Repeat("hello ", 30) + `password=JS_SNT_14","vault":"` + strings.Repeat("world ", 30) + regSecret + `"}`,
			sentinels: []string{"JS_SNT_14", regSecret},
			wantSub:   []string{`"msg":"[redacted]"`, `"vault":"[redacted]"`},
		},
		{
			name:      "truncated_json_fails_closed",
			raw:       `{"password":"JS_SNT_15`,
			sentinels: []string{"JS_SNT_15"},
			wantErr:   ErrMalformedPayload,
		},
		{
			name:      "trailing_garbage_json_fails_closed",
			raw:       `{"ok":true}{"secret":"JS_SNT_16"}`,
			sentinels: []string{"JS_SNT_16"},
			wantErr:   ErrMalformedPayload,
		},
		{
			name:      "exceeds_max_depth_fails_closed",
			raw:       `[[[[[[[[["JS_SNT_17"]]]]]]]]]`,
			sentinels: []string{"JS_SNT_17"},
			wantErr:   ErrMaxDepthExceeded,
		},
		{
			name:      "oversized_json_payload_fails_closed",
			raw:       `{"a":"` + strings.Repeat("z", DefaultMaxInputBytes) + `JS_SNT_18"}`,
			sentinels: []string{"JS_SNT_18"},
			wantErr:   ErrOversizedPayload,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := SanitizeJSON([]byte(tc.raw), cfg)
			assertNoSentinels(t, tc.name, string(out), err, tc.sentinels...)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			for _, sub := range tc.wantSub {
				if !strings.Contains(string(out), sub) {
					t.Errorf("missing %q in %s", sub, out)
				}
			}
		})
	}
}

func TestSanitizeFormAndTextTable(t *testing.T) {
	regSecret := "VAULT_FORM_SENTINEL_66"
	sc := scrub.New([]string{regSecret}).String
	cfg := Config{Scrub: sc, MaxValueChars: 50}

	multipartOK := "--b1\r\n" +
		"Content-Disposition: form-data; name=\"title\"\r\n\r\n" +
		"Invoice\r\n" +
		"--b1\r\n" +
		"Content-Disposition: form-data; name=\"PaSsWoRd\"\r\n\r\n" +
		"FM_SNT_01\r\n" +
		"--b1\r\n" +
		"Content-Disposition: form-data; name=\"%74%6f%6b%65%6e\"\r\n\r\n" +
		"FM_SNT_02\r\n" +
		"--b1\r\n" +
		"Content-Disposition: form-data; name=\"notes\"\r\n\r\n" +
		"-----BEGIN PRIVATE KEY-----\nFM_SNT_03\r\n" +
		"--b1\r\n" +
		"Content-Disposition: form-data; name=\"attachment\"; filename=\"key.pem\"\r\n" +
		"Content-Type: application/octet-stream\r\n\r\n" +
		"FM_SNT_04_FILE_BYTES\r\n" +
		"--b1--\r\n"

	multipartTruncated := "--b1\r\n" +
		"Content-Disposition: form-data; name=\"secret\"\r\n\r\n" +
		"FM_SNT_05_TRUNC"

	formCases := []struct {
		name      string
		ct        string
		raw       string
		sentinels []string
		wantSub   []string
		wantErr   error
	}{
		{
			name:      "urlencoded_repeated_encoded_bracketed",
			ct:        "application/x-www-form-urlencoded",
			raw:       "user=alice&user%5Bpassword%5D=FM_SNT_06&to%256ben=FM_SNT_07&x=ok&x=" + regSecret,
			sentinels: []string{"FM_SNT_06", "FM_SNT_07", regSecret},
			wantSub:   []string{"user=alice", "x=ok", "x=[redacted]"},
		},
		{
			name:      "multipart_redacts_fields_and_omits_files",
			ct:        "multipart/form-data; boundary=b1",
			raw:       multipartOK,
			sentinels: []string{"FM_SNT_01", "FM_SNT_02", "FM_SNT_03", "FM_SNT_04_FILE_BYTES"},
			wantSub:   []string{"title=Invoice", "PaSsWoRd=[redacted]", "notes=[redacted]", "attachment=[file omitted]"},
		},
		{
			name:      "multipart_truncated_fails_closed",
			ct:        "multipart/form-data; boundary=b1",
			raw:       multipartTruncated,
			sentinels: []string{"FM_SNT_05_TRUNC"},
			wantErr:   ErrMalformedPayload,
		},
		{
			name:      "multipart_missing_boundary_fails_closed",
			ct:        "multipart/form-data",
			raw:       multipartOK,
			sentinels: []string{"FM_SNT_01"},
			wantErr:   ErrMalformedPayload,
		},
		{
			name:      "unsupported_form_content_type_fails_closed",
			ct:        "application/octet-stream",
			raw:       "password=FM_SNT_08",
			sentinels: []string{"FM_SNT_08"},
			wantErr:   ErrUnsupportedContentType,
		},
	}

	for _, tc := range formCases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := SanitizeForm(tc.ct, []byte(tc.raw), cfg)
			assertNoSentinels(t, tc.name, out, err, tc.sentinels...)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			for _, sub := range tc.wantSub {
				if !strings.Contains(out, sub) {
					t.Errorf("missing %q in:\n%s", sub, out)
				}
			}
		})
	}

	// Free-text sanitization table.
	textCases := []struct {
		name      string
		raw       string
		sentinels []string
		want      string
		wantErr   error
	}{
		{
			name: "benign_error_preserved",
			raw:  "TypeError: Cannot read properties of undefined (reading 'id')",
			want: "TypeError: Cannot read properties of undefined (reading 'id')",
		},
		{
			name:      "multiline_folded_authorization",
			raw:       "failed request\nAuthorization:\n  Bearer TXT_SNT_01",
			sentinels: []string{"TXT_SNT_01"},
			want:      MessageWithheld,
		},
		{
			name:      "truncated_pem_private_key",
			raw:       "key load error:\n-----BEGIN OPENSSH PRIVATE KEY-----\nTXT_SNT_02",
			sentinels: []string{"TXT_SNT_02"},
			want:      MessageWithheld,
		},
		{
			name:      "truncated_jwt",
			raw:       "invalid token eyJhbGciOiJIUzI1NiJ9.TXT_SNT_03_PAYLOAD",
			sentinels: []string{"TXT_SNT_03_PAYLOAD"},
			want:      MessageWithheld,
		},
		{
			name:      "registered_secret_scrubbed_in_place",
			raw:       "Uncaught TypeError with " + regSecret,
			sentinels: []string{regSecret},
			want:      "Uncaught TypeError with <hidden>",
		},
		{
			name:      "registered_secret_straddling_clip_bound_scrubbed_before_clip",
			raw:       strings.Repeat("word ", 18) + regSecret,
			sentinels: []string{regSecret, regSecret[:8]},
			want:      strings.Repeat("word ", 18) + "<hidden>",
		},
		{
			name:      "oversized_text_with_registered_secret_after_clip_bound",
			raw:       strings.Repeat("word ", 60) + regSecret,
			sentinels: []string{regSecret},
			want:      strings.Repeat("word ", 19) + "wo…",
		},
		{
			name:      "binary_nul_byte_fails_closed",
			raw:       "abc\x00TXT_SNT_04",
			sentinels: []string{"TXT_SNT_04"},
			want:      MessageWithheld,
			wantErr:   ErrUnsupportedContentType,
		},
		{
			name:      "oversized_text_fails_closed",
			raw:       strings.Repeat("a", DefaultMaxInputBytes+1) + "TXT_SNT_05",
			sentinels: []string{"TXT_SNT_05"},
			want:      MessageWithheld,
			wantErr:   ErrOversizedPayload,
		},
	}
	for _, tc := range textCases {
		t.Run(tc.name, func(t *testing.T) {
			c := cfg
			c.MaxOutputBytes = 100
			out, err := SanitizeText(tc.raw, c)
			assertNoSentinels(t, tc.name, out, err, tc.sentinels...)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if out != tc.want {
				t.Errorf("got %q, want %q", out, tc.want)
			}
		})
	}
}

func TestSanitizePayloadOriginGatingAndContentTypes(t *testing.T) {
	pol, err := profiles.NewDevToolsOriginPolicy(true, false, []string{"https://app.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	allPol, err := profiles.NewDevToolsOriginPolicy(true, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	emptyPol, err := profiles.NewDevToolsOriginPolicy(true, false, nil)
	if err != nil {
		t.Fatal(err)
	}

	rawJSON := []byte(`{"invoice":"inv-7","password":"PAY_SNT_01"}`)

	// Default empty grants metadata only -> untrusted origin.
	res, err := SanitizePayload("https://app.example.com/api", "application/json", rawJSON, Config{Policy: emptyPol})
	assertNoSentinels(t, "empty_policy", res.Content, err, "PAY_SNT_01", "inv-7")
	if !errors.Is(err, ErrUntrustedOrigin) || !res.Withheld {
		t.Fatalf("empty policy = (%+v, %v), want ErrUntrustedOrigin", res, err)
	}

	// Untrusted SSO origin -> withheld.
	res, err = SanitizePayload("https://sso.idp.example/token", "application/json", rawJSON, Config{Policy: pol})
	assertNoSentinels(t, "untrusted_sso", res.Content, err, "PAY_SNT_01", "inv-7")
	if !errors.Is(err, ErrUntrustedOrigin) || !res.Withheld {
		t.Fatalf("sso origin = (%+v, %v), want ErrUntrustedOrigin", res, err)
	}

	// Redirect from trusted origin to untrusted SSO -> withheld.
	res, err = SanitizePayloadWithRedirects(
		[]string{"https://app.example.com/login", "https://sso.idp.example/authorize"},
		"application/json", rawJSON, Config{Policy: pol},
	)
	assertNoSentinels(t, "redirect_to_sso", res.Content, err, "PAY_SNT_01", "inv-7")
	if !errors.Is(err, ErrUntrustedOrigin) || !res.Withheld {
		t.Fatalf("redirect to SSO = (%+v, %v), want ErrUntrustedOrigin", res, err)
	}

	// Opaque origin denied even when all-origins is active.
	res, err = SanitizePayload("data:application/json,{}", "application/json", rawJSON, Config{Policy: allPol})
	assertNoSentinels(t, "opaque_all_origins", res.Content, err, "PAY_SNT_01", "inv-7")
	if !errors.Is(err, ErrUntrustedOrigin) || !res.Withheld {
		t.Fatalf("opaque origin = (%+v, %v), want ErrUntrustedOrigin", res, err)
	}

	// Trusted origin with JSON -> sanitized content returned, sentinel removed.
	res, err = SanitizePayload("https://APP.EXAMPLE.COM:443/api/orders", "application/problem+json; charset=utf-8", rawJSON, Config{Policy: pol})
	assertNoSentinels(t, "trusted_json", res.Content, err, "PAY_SNT_01")
	if err != nil || res.Withheld || !strings.Contains(res.Content, `"invoice":"inv-7"`) || !strings.Contains(res.Content, `"password":"[redacted]"`) {
		t.Fatalf("trusted JSON = (%+v, %v)", res, err)
	}

	// Trusted origin with unsupported/binary content types -> fail closed.
	for _, ct := range []string{"", "application/octet-stream", "text/html", "image/png", "application/x-protobuf", "not/a/valid/type"} {
		res, err = SanitizePayload("https://app.example.com/bin", ct, []byte("secret=PAY_SNT_02"), Config{Policy: pol})
		assertNoSentinels(t, "unsupported_"+ct, res.Content, err, "PAY_SNT_02")
		if !errors.Is(err, ErrUnsupportedContentType) || !res.Withheld {
			t.Errorf("ct=%q: got (%+v, %v), want ErrUnsupportedContentType", ct, res, err)
		}
	}
}

func TestSanitizeLimitsAndUTF8ByteCaps(t *testing.T) {
	// 1. Multi-byte UTF-8 text must enforce MaxOutputBytes in bytes, not runes.
	for _, tc := range []struct {
		name     string
		raw      string
		maxBytes int
	}{
		{"three_byte_runes_default_cap", strings.Repeat("€", DefaultMaxOutputBytes), DefaultMaxOutputBytes},
		{"four_byte_runes_default_cap", strings.Repeat("😀", 2048), DefaultMaxOutputBytes},
		{"tiny_cap_2", "€€", 2},
		{"tiny_cap_3", "€€", 3},
		{"tiny_cap_5", "€€", 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := SanitizeText(tc.raw, Config{MaxOutputBytes: tc.maxBytes})
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if len(out) > tc.maxBytes {
				t.Fatalf("len(out)=%d > maxBytes=%d", len(out), tc.maxBytes)
			}
			if !utf8.ValidString(out) {
				t.Fatalf("output is not valid UTF-8: %x", out)
			}
		})
	}

	// 2. SanitizeHeaderPairs: >MaxItems fails closed, validates past item 64,
	// and enforces MaxOutputBytes.
	headers65 := make([]HeaderPair, DefaultMaxItems+1)
	for i := range headers65 {
		headers65[i] = HeaderPair{Name: fmt.Sprintf("X-H-%d", i), Value: "LIM_HDR_SNT"}
	}
	if got, err := SanitizeHeaderPairs(headers65, Config{}); !errors.Is(err, ErrOversizedPayload) || got != nil {
		t.Fatalf("65 valid headers = (%v, %v), want (nil, ErrOversizedPayload)", got, err)
	} else {
		assertNoSentinels(t, "headers_65", "", err, "LIM_HDR_SNT")
	}

	headers65Bad := append([]HeaderPair(nil), headers65...)
	headers65Bad[DefaultMaxItems] = HeaderPair{Name: "Bad Header", Value: "LIM_HDR_BAD_SNT"}
	if got, err := SanitizeHeaderPairs(headers65Bad, Config{}); !errors.Is(err, ErrMalformedPayload) || got != nil {
		t.Fatalf("65th malformed header = (%v, %v), want (nil, ErrMalformedPayload)", got, err)
	} else {
		assertNoSentinels(t, "headers_65_bad", "", err, "LIM_HDR_BAD_SNT")
	}

	headersOutCap := []HeaderPair{
		{Name: "X-One", Value: strings.Repeat("a ", 30)},
		{Name: "X-Two", Value: strings.Repeat("b ", 30)},
	}
	if got, err := SanitizeHeaderPairs(headersOutCap, Config{MaxOutputBytes: 64}); !errors.Is(err, ErrOversizedPayload) || got != nil {
		t.Fatalf("headers exceeding MaxOutputBytes = (%v, %v), want (nil, ErrOversizedPayload)", got, err)
	}

	// 3. SanitizeQuery: >MaxItems fails closed and validates past item 64.
	qParts := make([]string, DefaultMaxItems+1)
	for i := range qParts {
		qParts[i] = fmt.Sprintf("k%d=LIM_Q_SNT", i)
	}
	if out, err := SanitizeQuery(strings.Join(qParts, "&"), Config{}); !errors.Is(err, ErrOversizedPayload) || out != "" {
		t.Fatalf("65 query params = (%q, %v), want (\"\", ErrOversizedPayload)", out, err)
	} else {
		assertNoSentinels(t, "query_65", out, err, "LIM_Q_SNT")
	}
	qPartsBad := append([]string(nil), qParts...)
	qPartsBad[DefaultMaxItems] = "bad=%2"
	if out, err := SanitizeQuery(strings.Join(qPartsBad, "&"), Config{}); !errors.Is(err, ErrMalformedPayload) || out != "" {
		t.Fatalf("65th malformed query param = (%q, %v), want (\"\", ErrMalformedPayload)", out, err)
	}

	// 4. SanitizeJSON: object/array >MaxItems fails closed and still catches trailing garbage.
	objFields := make([]string, DefaultMaxItems+1)
	arrElems := make([]string, DefaultMaxItems+1)
	for i := range DefaultMaxItems + 1 {
		objFields[i] = fmt.Sprintf(`"k%d":"LIM_JSON_SNT"`, i)
		arrElems[i] = fmt.Sprintf(`"v%d"`, i)
	}
	obj65 := "{" + strings.Join(objFields, ",") + "}"
	arr65 := "[" + strings.Join(arrElems, ",") + "]"
	if out, err := SanitizeJSON([]byte(obj65), Config{}); !errors.Is(err, ErrOversizedPayload) || out != nil {
		t.Fatalf("65 JSON object fields = (%s, %v), want (nil, ErrOversizedPayload)", out, err)
	} else {
		assertNoSentinels(t, "json_obj_65", string(out), err, "LIM_JSON_SNT")
	}
	if out, err := SanitizeJSON([]byte(arr65), Config{}); !errors.Is(err, ErrOversizedPayload) || out != nil {
		t.Fatalf("65 JSON array items = (%s, %v), want (nil, ErrOversizedPayload)", out, err)
	}
	if out, err := SanitizeJSON([]byte(obj65+`{"extra":1}`), Config{}); !errors.Is(err, ErrMalformedPayload) || out != nil {
		t.Fatalf("65 JSON fields + trailing garbage = (%s, %v), want (nil, ErrMalformedPayload)", out, err)
	}

	// 5. SanitizeForm (multipart): >MaxItems fails closed and validates past item 64.
	var mp65, mp65Bad strings.Builder
	for i := range DefaultMaxItems + 1 {
		fmt.Fprintf(&mp65, "--b2\r\nContent-Disposition: form-data; name=\"f%d\"\r\n\r\nLIM_MP_SNT\r\n", i)
		if i == DefaultMaxItems {
			fmt.Fprintf(&mp65Bad, "--b2\r\nContent-Disposition: form-data; name=\"f%d\"\r\n\r\nbad\x00LIM_MP_BAD\r\n", i)
		} else {
			fmt.Fprintf(&mp65Bad, "--b2\r\nContent-Disposition: form-data; name=\"f%d\"\r\n\r\nok\r\n", i)
		}
	}
	mp65.WriteString("--b2--\r\n")
	mp65Bad.WriteString("--b2--\r\n")

	if out, err := SanitizeForm("multipart/form-data; boundary=b2", []byte(mp65.String()), Config{}); !errors.Is(err, ErrOversizedPayload) || out != "" {
		t.Fatalf("65 multipart fields = (%q, %v), want (\"\", ErrOversizedPayload)", out, err)
	} else {
		assertNoSentinels(t, "mp_65", out, err, "LIM_MP_SNT")
	}
	if out, err := SanitizeForm("multipart/form-data; boundary=b2", []byte(mp65Bad.String()), Config{}); !errors.Is(err, ErrMalformedPayload) || out != "" {
		t.Fatalf("65th NUL multipart field = (%q, %v), want (\"\", ErrMalformedPayload)", out, err)
	} else {
		assertNoSentinels(t, "mp_65_bad", out, err, "LIM_MP_BAD")
	}
}

func TestQuotedCredentialAssignmentsInMessages(t *testing.T) {
	for _, raw := range []string{
		`request failed: {"password":"short-sentinel"}`,
		`{'access_token' : 'short-sentinel'`,
		`payload: {\"clientSecret\":\"short-sentinel\"}`,
		`response: {"apiKey":"short-sentinel"} trailing text`,
	} {
		got, err := SanitizeText(raw, Config{})
		if err != nil || got != MessageWithheld {
			t.Errorf("quoted credentials not withheld for %q", raw)
		}
	}
	got, err := SanitizeJSON([]byte(`{"error":"details: {\"password\":\"short-sentinel\"}"}`), Config{})
	if err != nil || strings.Contains(string(got), "short-sentinel") {
		t.Error("nested error string did not redact credentials")
	}
	if got, err := SanitizeText(`{"status":"pending"}`, Config{}); err != nil || got != `{"status":"pending"}` {
		t.Error("ordinary status message withheld")
	}
}

func TestDiagnosticExceptions(t *testing.T) {
	for in, want := range map[string]string{"status code: 404": "status code: 404", "status code: 404 password=abc": MessageWithheld, "code: 404": MessageWithheld, "status code: 404secret": MessageWithheld} {
		if out, err := SanitizeText(in, Config{}); err != nil || out != want {
			t.Errorf("%q => %q %v", in, out, err)
		}
	}
	const key = "Access-Control-Allow-Credentials"
	out, err := SanitizeHeaderPairs([]HeaderPair{{key, "true"}, {key, "private"}}, Config{})
	if err != nil || len(out) != 2 || out[0].Value != "true" || out[1].Value != Redacted {
		t.Fatalf("%v %v", out, err)
	}
}
