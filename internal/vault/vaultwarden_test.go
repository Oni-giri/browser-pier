package vault

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	itemA = "aaaaaaaa-0000-4000-8000-000000000001"
	itemB = "aaaaaaaa-0000-4000-8000-000000000002"
)

// standardItems are one of each kind of item the account might see.
func standardItems() []item {
	return []item{
		{id: itemA, org: testOrg, typ: cipherLogin, name: "Mail", username: "me@example.com", password: "pa55", totp: "JBSWY3DPEHPK3PXP",
			uris: []URI{{Value: "https://mail.example.com"}, {Value: ".*", Match: matchOf(MatchRegex)}}},
		{id: itemB, org: testOrg, typ: cipherLogin, name: "Bank", password: "pw", ownKey: true, reprompt: 1,
			uris: []URI{{Value: "bank.example", Match: matchOf(MatchDomain)}}},
		{id: "aaaaaaaa-0000-4000-8000-000000000003", typ: cipherLogin, name: "Personal", password: "p"},                         // the account's own vault
		{id: "aaaaaaaa-0000-4000-8000-000000000004", org: testOrg, typ: cipherLogin, name: "Old", password: "p", deleted: true}, // in the trash
		{id: "aaaaaaaa-0000-4000-8000-000000000005", org: testOrg, typ: 2, name: "A note"},                                      // a secure note
		{id: "aaaaaaaa-0000-4000-8000-000000000006", org: "99999999-9999-4999-8999-999999999999", typ: cipherLogin, name: "Unconfirmed", password: "p"},
		{id: "aaaaaaaa-0000-4000-8000-000000000007", org: testOrg, typ: cipherLogin, name: "Unassigned", password: "p", unassigned: true}, // in the organization, in no collection
	}
}

func newStandardVault(t *testing.T, k kdf, pascal bool) *fakeVault {
	t.Helper()
	f := newFakeVault(t, newAccount(t, testEmail, "master-pw", k))
	f.pascal = pascal
	f.orgs = append(f.orgs, org{id: "99999999-9999-4999-8999-999999999999", key: randomKey(t), status: 1}) // invited, not confirmed
	f.items = standardItems()
	return f
}

func TestListItemsBothCasesAndKDFs(t *testing.T) {
	for _, c := range []struct {
		name   string
		k      kdf
		pascal bool
	}{
		{"argon2id camelCase", fastArgon, false},
		{"argon2id PascalCase", fastArgon, true},
		{"pbkdf2 camelCase", kdf{Type: kdfPBKDF2, Iterations: 100_000}, false},
		{"pbkdf2 PascalCase", kdf{Type: kdfPBKDF2, Iterations: 100_000}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newStandardVault(t, c.k, c.pascal)
			v := f.client(t)
			items, err := v.ListItems(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(items) != 2 {
				t.Fatalf("got %d items, want the two shared logins: %+v", len(items), items)
			}
			mail, bank := items[0], items[1]
			if mail.ID != itemA || mail.Name != "Mail" || !mail.HasUsername || !mail.HasPassword || !mail.HasTOTP || mail.Reprompt {
				t.Fatalf("mail: %+v", mail)
			}
			if !mail.HasUnmatchable() || !mail.MatchesAny("https://mail.example.com/inbox") {
				t.Fatalf("mail's URIs: %+v", mail.URIs)
			}
			if bank.Name != "Bank" || bank.HasUsername || !bank.HasPassword || bank.HasTOTP || !bank.Reprompt {
				t.Fatalf("bank (item key, reprompt): %+v", bank)
			}
			if len(bank.URIs) != 1 || bank.URIs[0].Rule() != MatchDomain || !bank.MatchesAny("https://www.bank.example/") {
				t.Fatalf("bank's URIs: %+v", bank.URIs)
			}
		})
	}
}

func TestSummaryAndSecrets(t *testing.T) {
	f := newStandardVault(t, fastArgon, false)
	v := f.client(t)
	ctx := context.Background()
	s, err := v.Summary(ctx, itemB)
	if err != nil || s.Name != "Bank" || !s.Reprompt {
		t.Fatalf("summary: %+v, %v", s, err)
	}
	for field, want := range map[Field]string{FieldUsername: "me@example.com", FieldPassword: "pa55", FieldTOTP: "JBSWY3DPEHPK3PXP"} {
		got, err := v.GetSecret(ctx, itemA, field)
		if err != nil || got != want {
			t.Fatalf("%s: %q, %v", field, got, err)
		}
	}
	if got, err := v.GetSecret(ctx, itemB, FieldPassword); err != nil || got != "pw" {
		t.Fatalf("password under an item key: %q, %v", got, err)
	}
	if _, err := v.GetSecret(ctx, itemB, FieldUsername); err == nil {
		t.Fatal("a missing username was returned")
	}
	// Every item that isn't a usable shared login is unavailable, with why.
	for id, why := range map[string]string{
		"aaaaaaaa-0000-4000-8000-000000000003": "organization",
		"aaaaaaaa-0000-4000-8000-000000000004": "trash",
		"aaaaaaaa-0000-4000-8000-000000000005": "isn't a login",
		"aaaaaaaa-0000-4000-8000-000000000006": "confirmed",
		"aaaaaaaa-0000-4000-8000-000000000007": "collection",
		"aaaaaaaa-0000-4000-8000-0000000000ff": "deleted",
		"../../api/sync":                       "ID",
	} {
		_, err := v.Summary(ctx, id)
		if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: %v, want unavailable (%s)", id, err, why)
		}
		if _, err := v.GetSecret(ctx, id, FieldPassword); !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: GetSecret %v", id, err)
		}
	}
	// Values are fetched afresh each time, never cached: a changed
	// password is the new one at once.
	f.mu.Lock()
	f.items[0].password = "changed"
	f.mu.Unlock()
	if got, _ := v.GetSecret(ctx, itemA, FieldPassword); got != "changed" {
		t.Fatalf("got %q after a change", got)
	}
}

func TestSignInFormAndDeviceID(t *testing.T) {
	f := newStandardVault(t, fastArgon, false)
	v := f.client(t)
	if _, err := v.ListItems(context.Background()); err != nil {
		t.Fatal(err)
	}
	var form url.Values
	f.set(func() { form = f.forms[0] })
	for k, want := range map[string]string{
		"grant_type": "client_credentials", "scope": "api", "client_id": "user.22222222-2222-4222-8222-222222222222",
		"client_secret": "the-client-secret", "device_identifier": "33333333-3333-4333-8333-333333333333",
		"device_name": "BrowserPier", "device_type": "25",
	} {
		if got := form.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
}

func TestExpiredTokenSignsInOnceAndRetries(t *testing.T) {
	f := newStandardVault(t, fastArgon, false)
	v := f.client(t)
	ctx := context.Background()
	if _, err := v.ListItems(ctx); err != nil {
		t.Fatal(err)
	}
	if n := f.signInCount(); n != 1 {
		t.Fatalf("%d sign-ins", n)
	}
	// The token expires: the next call is refused once, signs in again
	// and is retried.
	f.mu.Lock()
	f.token = "tok-2"
	f.mu.Unlock()
	if _, err := v.Summary(ctx, itemA); err != nil {
		t.Fatalf("after expiry: %v", err)
	}
	if n := f.signInCount(); n != 2 {
		t.Fatalf("%d sign-ins, want 2", n)
	}
	// Refused again after the new sign-in: no loop, an error.
	f.mu.Lock()
	f.expire = true
	f.mu.Unlock()
	if _, err := v.Summary(ctx, itemA); err != nil {
		t.Fatalf("one 401: %v", err)
	}
	f.mu.Lock()
	f.apiCode, f.echo = 401, ""
	f.mu.Unlock()
	if _, err := v.Summary(ctx, itemA); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("always 401: %v", err)
	}
	if n := f.signInCount(); n > 4 {
		t.Fatalf("%d sign-ins: it looped", n)
	}
}

func TestTestReportsCountsAndWarnings(t *testing.T) {
	f := newStandardVault(t, fastArgon, true)
	v := f.client(t)
	r, err := v.Test(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if r.Items != 2 || r.Collections != 1 || len(r.Warnings) != 0 {
		t.Fatalf("read-only setup: %+v", r)
	}
	// A collection the account can write to is warned about.
	f.set(func() {
		f.collections = append(f.collections, map[string]any{"id": "c2", "organizationId": testOrg, "readOnly": false})
	})
	r, err = v.Test(context.Background())
	if err != nil || len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "can change items in 1 collection") {
		t.Fatalf("writable collection: %+v, %v", r, err)
	}
	// So is a clock more than 30 s off the server's Date.
	f.set(func() { f.collections = f.collections[:1] })
	v.now = func() time.Time { return time.Now().Add(45 * time.Second) }
	r, err = v.Test(context.Background())
	if err != nil || len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "clock") {
		t.Fatalf("clock skew: %+v, %v", r, err)
	}
	v.now = func() time.Time { return time.Now().Add(-10 * time.Second) }
	if r, _ := v.Test(context.Background()); len(r.Warnings) != 0 {
		t.Fatalf("10 s off warned: %+v", r)
	}
	// No collection at all is said too.
	f.set(func() { f.collections = nil })
	if r, _ := v.Test(context.Background()); len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "no collection") {
		t.Fatalf("no collection: %+v", r)
	}
}

// A usable item that doesn't decrypt fails Test as it fails ListItems:
// Test never counts fewer items than the picker would list in silence.
func TestCorruptItemFailsTestAndListAlike(t *testing.T) {
	f := newStandardVault(t, fastArgon, false)
	f.items[1].corrupt = true
	v := f.client(t)
	ctx := context.Background()
	_, listErr := v.ListItems(ctx)
	_, testErr := v.Test(ctx)
	if listErr == nil || testErr == nil || errors.Is(listErr, ErrUnavailable) || listErr.Error() != testErr.Error() {
		t.Fatalf("list: %v; test: %v", listErr, testErr)
	}
}

func TestSignInAndUnlockErrors(t *testing.T) {
	f := newStandardVault(t, fastArgon, false)
	ctx := context.Background()
	cfg := f.config()

	bad := cfg
	bad.ClientSecret = "wrong"
	v, _ := NewVaultwarden(bad, "d", f.options())
	if _, err := v.Test(ctx); err == nil || !strings.Contains(err.Error(), "client ID and client secret") {
		t.Fatalf("wrong client secret: %v", err)
	}
	bad = cfg
	bad.MasterPassword = "wrong"
	v, _ = NewVaultwarden(bad, "d", f.options())
	if _, err := v.Test(ctx); err == nil || !strings.Contains(err.Error(), "master password or the email is wrong") {
		t.Fatalf("wrong master password: %v", err)
	}
	bad = cfg
	bad.Email = "someone-else@example.com"
	v, _ = NewVaultwarden(bad, "d", f.options())
	if _, err := v.Test(ctx); err == nil || !strings.Contains(err.Error(), "isn't the email of the account") {
		t.Fatalf("wrong email: %v", err)
	}
	// A server that answers with KDF settings out of bounds is refused
	// before anything is derived.
	f.set(func() { f.acct.kdf = kdf{Type: kdfArgon2id, Iterations: 3, MemoryMiB: 4096, Parallelism: 4} })
	v, _ = NewVaultwarden(cfg, "d", f.options())
	if _, err := v.Test(ctx); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("huge KDF memory: %v", err)
	}
	if _, err := NewVaultwarden(Config{URL: cfg.URL}, "d", f.options()); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("incomplete config: %v", err)
	}
}

func TestNewKeysAfterAPasswordChangeAreUnlockedAgain(t *testing.T) {
	f := newStandardVault(t, fastArgon, false)
	v := f.client(t)
	ctx := context.Background()
	if _, err := v.ListItems(ctx); err != nil {
		t.Fatal(err)
	}
	// The account is re-keyed: new KDF settings and a new user key. The
	// old token stops working, and the next sign-in brings the new keys.
	next := newAccount(t, testEmail, "master-pw", kdf{Type: kdfArgon2id, Iterations: 2, MemoryMiB: 1, Parallelism: 1})
	f.set(func() { f.acct, f.token = next, "tok-new" })
	if _, err := v.ListItems(ctx); err != nil {
		t.Fatalf("after re-keying: %v", err)
	}
}

func TestURLRule(t *testing.T) {
	for _, raw := range []string{
		"ftp://vault.example.com", "vault.example.com", "https://user:pw@vault.example.com", "https://", "https://vault.example.com/?x=1",
		"https://vault.example.com/#f", "javascript:alert(1)",
	} {
		if _, err := CheckURL(raw); err == nil {
			t.Errorf("%q accepted", raw)
		} else if strings.Contains(err.Error(), "pw@") {
			t.Errorf("%q: the error echoes it", raw)
		}
	}
	for raw, path := range map[string]string{
		"https://vault.example.com":      "",
		"https://vault.example.com/":     "",
		"https://vault.example.com/bw/":  "/bw",
		"https://vault.example.com/bw//": "/bw",
		"  http://192.168.1.5:8080 ":     "",
	} {
		u, err := CheckURL(raw)
		if err != nil {
			t.Errorf("%q: %v", raw, err)
		} else if u.Path != path {
			t.Errorf("%q: path %q, want %q", raw, u.Path, path)
		}
	}
	lookup := func(addrs ...string) Lookup {
		return func(context.Context, string) ([]netip.Addr, error) {
			var out []netip.Addr
			for _, a := range addrs {
				out = append(out, netip.MustParseAddr(a))
			}
			return out, nil
		}
	}
	ctx := context.Background()
	for _, c := range []struct {
		addrs []string
		plain bool
		ok    bool
	}{
		{[]string{"93.184.215.14"}, false, true},                // https, public
		{[]string{"93.184.215.14"}, true, false},                // http, public
		{[]string{"127.0.0.1"}, true, true},                     // http, loopback
		{[]string{"::1"}, true, true},                           // http, loopback
		{[]string{"10.1.2.3"}, true, true},                      // RFC 1918
		{[]string{"172.16.0.9"}, true, true},                    // RFC 1918
		{[]string{"192.168.1.5"}, true, true},                   // RFC 1918
		{[]string{"fd12:3456::1"}, true, true},                  // ULA
		{[]string{"100.101.102.103"}, true, true},               // Tailscale
		{[]string{"100.128.0.1"}, true, false},                  // just past 100.64.0.0/10
		{[]string{"192.168.1.5", "93.184.215.14"}, true, false}, // one private, one public: refused
		{[]string{"169.254.169.254"}, false, false},             // metadata, never
		{[]string{"0.0.0.0"}, false, false},
		{[]string{"::ffff:192.168.1.5"}, true, true}, // mapped
	} {
		_, err := resolve(ctx, lookup(c.addrs...), "vault.example", c.plain)
		if (err == nil) != c.ok {
			t.Errorf("%v plain=%v: %v, want ok=%v", c.addrs, c.plain, err, c.ok)
		}
	}
	// An address in the URL is checked as itself, without a lookup.
	if _, err := resolve(ctx, nil, "[fd00::1]", true); err != nil {
		t.Fatalf("a private IPv6 literal: %v", err)
	}
	if _, err := resolve(ctx, nil, "8.8.8.8", true); err == nil {
		t.Fatal("a public literal over http")
	}
}

// An IPv4 address a lookup answers in its IPv6-mapped form is dialled as
// the IPv4 address it is, as it was checked.
func TestDialsAMappedAddressUnmapped(t *testing.T) {
	var dialled []string
	dial := pinnedDial(
		func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("::ffff:10.9.8.7")}, nil
		},
		func(_ context.Context, _, addr string) (net.Conn, error) {
			dialled = append(dialled, addr)
			return nil, errors.New("not dialling")
		}, true)
	if _, err := dial(context.Background(), "tcp", "vault.lan:8080"); err == nil {
		t.Fatal("no error")
	}
	if !slices.Equal(dialled, []string{"10.9.8.7:8080"}) {
		t.Fatalf("dialled %v", dialled)
	}
}

func TestDialsOnlyTheCheckedAddress(t *testing.T) {
	f := newStandardVault(t, fastArgon, false)
	// The URL names a host on plain http://; it resolves to a private
	// address, which is the one dialled, never the name again.
	var mu sync.Mutex
	var dialled []string
	lookups := 0
	o := f.options()
	o.Lookup = func(_ context.Context, host string) ([]netip.Addr, error) {
		mu.Lock()
		defer mu.Unlock()
		lookups++
		if host != "vault.lan" {
			t.Errorf("looked up %q", host)
		}
		return []netip.Addr{netip.MustParseAddr("10.9.8.7")}, nil
	}
	inner := o.Dial
	o.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		mu.Lock()
		dialled = append(dialled, addr)
		mu.Unlock()
		return inner(ctx, network, addr)
	}
	cfg := f.config()
	cfg.URL = "http://vault.lan:" + f.srv.URL[strings.LastIndex(f.srv.URL, ":")+1:]
	v, err := NewVaultwarden(cfg, "d", o)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	if _, err := v.ListItems(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(dialled) == 0 || slices.ContainsFunc(dialled, func(a string) bool { return !strings.HasPrefix(a, "10.9.8.7:") }) {
		t.Fatalf("dialled %v, want only the checked address", dialled)
	}
	if lookups != len(dialled) {
		t.Fatalf("%d lookups for %d connections, want one each", lookups, len(dialled))
	}
	// The same name resolving to a public address on plain http is refused.
	o.Lookup = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("10.9.8.7"), netip.MustParseAddr("93.184.215.14")}, nil
	}
	v2, _ := NewVaultwarden(cfg, "d", o)
	defer v2.Close()
	if _, err := v2.ListItems(context.Background()); err == nil || !strings.Contains(err.Error(), "use https://") {
		t.Fatalf("mixed answer over http: %v", err)
	}
}

// Any re-prompt Bitwarden marks an item with counts, not only the master
// password's, so one it adds later is never taken for none.
func TestAnyRepromptCounts(t *testing.T) {
	f := newStandardVault(t, fastArgon, false)
	f.set(func() { f.items[1].reprompt = 2 })
	s, err := f.client(t).Summary(context.Background(), itemB)
	if err != nil || !s.Reprompt {
		t.Fatalf("summary: %+v, %v", s, err)
	}
}

func TestVaultConfigRedactsSecrets(t *testing.T) {
	cases := []Config{
		{
			URL:            "https://vuser:vpass@vault.example.com/api",
			Email:          "pier@example.com",
			ClientID:       "user.22222222-2222-4222-8222-222222222222",
			ClientSecret:   "vault-client-secret-xyz",
			MasterPassword: "vault-master-password-xyz",
		},
		{
			URL:            "vuser:vpass@vault.example.com",
			ClientSecret:   "vault-client-secret-xyz",
			MasterPassword: "vault-master-password-xyz",
		},
	}
	secrets := []string{"vuser", "vpass", "vault-client-secret-xyz", "vault-master-password-xyz"}
	for _, c := range cases {
		var textBuf, jsonBuf bytes.Buffer
		slog.New(slog.NewTextHandler(&textBuf, nil)).Info("vault", "c", c, "p", &c, "list", []Config{c})
		slog.New(slog.NewJSONHandler(&jsonBuf, nil)).Info("vault", "c", c, "p", &c, "list", []Config{c})
		rawJSON, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		for _, out := range []string{
			textBuf.String(), jsonBuf.String(), string(rawJSON),
			c.String(), fmt.Sprintf("%v", c), fmt.Sprintf("%+v", c), fmt.Sprintf("%#v", c),
			fmt.Sprintf("%v %+v %#v", &c, &c, &c),
		} {
			for _, sec := range secrets {
				if strings.Contains(out, sec) {
					t.Errorf("secret %q leaked in output: %s", sec, out)
				}
			}
		}
	}
}
