package pagetools

import (
	"strings"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/scrub"
)

func TestDebugLabels(t *testing.T) {
	hide := scrub.New([]string{"vault-value"}).String
	if got := debugURL("https://name:pass@example.org:8080/api/orders?x=abc#other", hide); got != "https://example.org:8080/api/orders" {
		t.Fatal(got)
	}
	for _, value := range []string{"https://example.org/vault-value", "https://example.org/reset/abc", "https://example.org/%76ault-value", "data:text/plain,abc", "https://example.org/token/abc"} {
		if got := debugURL(value, hide); strings.Contains(got, "abc") || strings.Contains(got, "vault-value") {
			t.Fatal(got)
		}
	}
	for _, value := range []string{"Password: foo", "Authorization: Bearer foo", "error https://name:foo@site.org/x", "cookie=foo", "email foo@bar.test", "?key=foo", "vault-value"} {
		if got := debugText(value, hide); strings.Contains(got, "foo") || strings.Contains(got, "vault-value") {
			t.Fatal(got)
		}
	}
	const msg = "TypeError: Cannot read properties of undefined (reading 'id')"
	if debugText(msg, hide) != msg {
		t.Fatal("lost debugging context")
	}
}
