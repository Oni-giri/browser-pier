package vault

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

// memStore is a Store in memory.
type memStore struct {
	mu      sync.Mutex
	cfg     Config
	device  string
	devices int // how many IDs were made
	last    LastError
}

func (m *memStore) VaultConfig(context.Context) (Config, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg, nil
}

func (m *memStore) VaultDeviceID(context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.device == "" {
		m.devices++
		m.device = "44444444-4444-4444-8444-444444444444"
	}
	return m.device, nil
}

func (m *memStore) VaultLastError(context.Context) (LastError, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.last, nil
}

func (m *memStore) SetVaultLastError(_ context.Context, e LastError) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.last = e
	return nil
}

func TestServiceEnvWinsAndLocks(t *testing.T) {
	st := &memStore{cfg: Config{URL: "https://saved.example", Email: "saved@example.com", ClientID: "user.saved", ClientSecret: "saved-secret"}}
	s := NewService(st, Config{URL: "https://env.example", MasterPassword: "env-pw"}, nil, Options{})
	cfg, l, err := s.Settings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := Config{URL: "https://env.example", Email: "saved@example.com", ClientID: "user.saved", ClientSecret: "saved-secret", MasterPassword: "env-pw"}
	if cfg != want {
		t.Fatalf("settings %+v", cfg)
	}
	if (l != Locked{URL: true, MasterPassword: true}) || !l.Any() {
		t.Fatalf("locked %+v", l)
	}
	if !s.Configured(context.Background()) {
		t.Fatal("complete settings not configured")
	}
	st.cfg = Config{}
	s = NewService(st, Config{}, nil, Options{})
	if s.Configured(context.Background()) {
		t.Fatal("empty settings configured")
	}
	if _, err := s.ListItems(context.Background()); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("not configured: %v", err)
	}
	if st.last != (LastError{}) {
		t.Fatal("not being set up was recorded as a vault error")
	}
}

func TestServiceReusesTheBackendAndKeepsOneDevice(t *testing.T) {
	f := newStandardVault(t, fastArgon, false)
	st := &memStore{cfg: f.config()}
	s := NewService(st, Config{}, nil, f.options())
	ctx := context.Background()
	for range 3 {
		if _, err := s.ListItems(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// One backend: one sign-in, its keys unlocked once.
	if n := f.signInCount(); n != 1 {
		t.Fatalf("%d sign-ins", n)
	}
	// Changed settings make a new backend, as the same device.
	st.mu.Lock()
	st.cfg.ClientSecret = "the-client-secret" // the same, so...
	st.cfg.URL += "/"                         // ...change something harmless
	st.mu.Unlock()
	if _, err := s.ListItems(ctx); err != nil {
		t.Fatal(err)
	}
	if n := f.signInCount(); n != 2 {
		t.Fatalf("%d sign-ins after a change, want 2", n)
	}
	var ids []string
	f.set(func() {
		for _, form := range f.forms {
			ids = append(ids, form.Get("device_identifier"))
		}
	})
	if st.devices != 1 || len(ids) != 2 || ids[0] != ids[1] || ids[0] != st.device {
		t.Fatalf("device IDs %v, %d made", ids, st.devices)
	}
}

// closingBackend is a Backend that counts its Close calls.
type closingBackend struct {
	Backend
	closed *int
}

func (b closingBackend) ListItems(context.Context) ([]ItemSummary, error) { return nil, nil }
func (b closingBackend) Close()                                           { *b.closed++ }

func TestServiceDropsTheBackendOnResetAndRemoval(t *testing.T) {
	st := &memStore{cfg: Config{URL: "https://vault.example", Email: "a@example.com", ClientID: "user.x", ClientSecret: "s", MasterPassword: "pw"}}
	made, closed := 0, 0
	s := NewService(st, Config{}, func(Config, string) (Backend, error) {
		made++
		return closingBackend{closed: &closed}, nil
	}, Options{})
	ctx := context.Background()
	list := func() error { _, err := s.ListItems(ctx); return err }
	if err := list(); err != nil {
		t.Fatal(err)
	}
	// Reset closes the backend at once; the next call makes another.
	s.Reset()
	if closed != 1 || s.backend != nil {
		t.Fatalf("after Reset: %d closed, backend %v", closed, s.backend)
	}
	if err := list(); err != nil || made != 2 {
		t.Fatalf("after Reset: %v, %d made", err, made)
	}
	// Settings no longer complete (removed): the backend is closed on the
	// next call, not kept for when they come back.
	st.mu.Lock()
	st.cfg = Config{}
	st.mu.Unlock()
	if err := list(); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("removed: %v", err)
	}
	if closed != 2 || s.backend != nil || s.cfg != (Config{}) {
		t.Fatalf("removed: %d closed, backend %v, settings kept %v", closed, s.backend, s.cfg != (Config{}))
	}
	s.Reset() // nothing to close
	if closed != 2 {
		t.Fatalf("Reset with no backend closed %d", closed)
	}
}

func TestVaultwardenCloseForgetsTheKeys(t *testing.T) {
	f := newStandardVault(t, fastArgon, false)
	v := f.client(t)
	ctx := context.Background()
	if _, err := v.ListItems(ctx); err != nil {
		t.Fatal(err)
	}
	if v.keys == nil || v.token == "" || len(v.orgs) == 0 {
		t.Fatal("not unlocked")
	}
	v.Close()
	if v.keys != nil || v.token != "" || v.orgs != nil {
		t.Fatal("Close kept the token or keys")
	}
	// Used again, it signs in and unlocks afresh.
	if _, err := v.ListItems(ctx); err != nil || f.signInCount() != 2 {
		t.Fatalf("after Close: %v, %d sign-ins", err, f.signInCount())
	}
}

func TestServiceRecordsAndClearsTheLastError(t *testing.T) {
	f := newStandardVault(t, fastArgon, false)
	st := &memStore{cfg: f.config()}
	at := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	o := f.options()
	o.Now = func() time.Time { return at }
	s := NewService(st, Config{}, nil, o)
	ctx := context.Background()
	f.set(func() { f.apiCode = 500 })
	if _, err := s.ListItems(ctx); err == nil {
		t.Fatal("no error")
	}
	if st.last.Message == "" || !st.last.At.Equal(at) || !strings.Contains(st.last.Message, "500") {
		t.Fatalf("last error %+v", st.last)
	}
	// An item that isn't there isn't the vault's error.
	f.set(func() { f.apiCode = 0 })
	if _, err := s.Summary(ctx, "aaaaaaaa-0000-4000-8000-0000000000ff"); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	if st.last.Message == "" {
		t.Fatal("an unavailable item cleared or replaced the error")
	}
	if _, err := s.Test(ctx); err != nil {
		t.Fatal(err)
	}
	if st.last != (LastError{}) {
		t.Fatalf("a working call left %+v", st.last)
	}
}

// TestNoSecretInAnyError runs every error path with unique canaries for
// each credential and value, and checks that none comes back in an error,
// the recorded last error or the log.
func TestNoSecretInAnyError(t *testing.T) {
	const (
		canaryPassword = "canary-master-PW-7f3a"
		canarySecret   = "canary-client-SECRET-91bc"
		canaryToken    = "canary-access-TOKEN-55de"
		canaryUser     = "canary-username-0a1b"
		canaryPass     = "canary-item-password-2c3d"
		canaryTOTP     = "canary-totp-JBSWY3DPEHPK3PXP"
	)
	canaries := []string{canaryPassword, canarySecret, canaryToken, canaryUser, canaryPass, canaryTOTP, "JBSWY3DPEHPK3PXP"}
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	f := newFakeVault(t, newAccount(t, testEmail, canaryPassword, fastArgon))
	f.token = canaryToken
	f.items = []item{{id: itemA, org: testOrg, typ: cipherLogin, name: "Mail", username: canaryUser, password: canaryPass, totp: canaryTOTP,
		uris: []URI{{Value: "https://mail.example.com"}}}}
	echo := strings.Join(canaries, " ")
	cfg := f.config()
	cfg.ClientSecret, cfg.MasterPassword = canarySecret, canaryPassword
	ctx := context.Background()
	var errs []string
	check := func(name string, err error) {
		if err == nil {
			t.Errorf("%s: no error", name)
			return
		}
		errs = append(errs, name+": "+err.Error())
	}
	run := func(name string, c Config, o Options, setup func()) {
		f.set(func() { f.tokenCode, f.apiCode, f.badJSON, f.echo = 0, 0, false, echo })
		f.set(setup)
		st := &memStore{cfg: c}
		s := NewService(st, Config{}, nil, o)
		_, err := s.Test(ctx)
		check(name+"/test", err)
		_, err = s.ListItems(ctx)
		check(name+"/list", err)
		_, err = s.Summary(ctx, itemA)
		check(name+"/summary", err)
		for _, field := range []Field{FieldUsername, FieldPassword, FieldTOTP} {
			_, err = s.GetSecret(ctx, itemA, field)
			check(name+"/secret", err)
		}
		errs = append(errs, st.last.Message)
	}
	o := f.options()
	run("token refused, body echoing", cfg, o, func() { f.tokenCode = 400 })
	run("token 500, body echoing", cfg, o, func() { f.tokenCode = 500 })
	run("api 500, body echoing", cfg, o, func() { f.apiCode = 500 })
	run("api 403, body echoing", cfg, o, func() { f.apiCode = 403 })
	run("sync not JSON, echoing", cfg, o, func() { f.badJSON = true })
	wrong := cfg
	wrong.MasterPassword = canaryPassword + "-wrong"
	run("wrong master password", wrong, o, func() {})
	unreachable := o
	unreachable.Dial = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("connection refused")
	}
	run("unreachable", cfg, unreachable, func() {})
	public := o
	public.Lookup = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.215.14")}, nil
	}
	plain := cfg
	plain.URL = strings.Replace(cfg.URL, "127.0.0.1", "vault.example", 1)
	run("plain http to a public address", plain, public, func() {})

	// A tampered value fails to decrypt without saying what it held.
	f.set(func() { f.tokenCode, f.apiCode, f.badJSON = 0, 0, false })
	s := NewService(&memStore{cfg: cfg}, Config{}, nil, o)
	if _, err := s.GetSecret(ctx, itemA, FieldPassword); err != nil {
		t.Fatalf("the canary item should work before tampering: %v", err)
	}
	k := f.orgs[0].key
	tampered := tamper(t, encSym(t, []byte(canaryPass), k), 1)
	if _, err := decryptField(&tampered, k); err == nil {
		t.Fatal("tampered value decrypted")
	} else {
		errs = append(errs, err.Error())
	}
	// Bad configurations are refused without echoing what was typed.
	for _, bad := range []Config{
		{URL: "https://" + canarySecret + ":" + canaryPassword + "@vault.example"},
		{URL: "ftp://" + canaryPassword},
		{Email: canaryPassword},
		{ClientID: canarySecret},
		{ClientSecret: strings.Repeat(canarySecret, 20)},
		{MasterPassword: strings.Repeat(canaryPassword, 60)},
	} {
		if err := bad.Check(); err == nil {
			t.Errorf("%+v passed the check", bad)
		} else {
			errs = append(errs, err.Error())
		}
	}
	if _, err := ParseTOTP(canaryTOTP); err != nil {
		errs = append(errs, err.Error())
	}

	all := strings.Join(errs, "\n") + logs.String()
	for _, c := range canaries {
		if strings.Contains(all, c) {
			t.Errorf("canary %q leaked:\n%s", c, all)
		}
	}
	if len(errs) < 40 {
		t.Fatalf("only %d error paths ran", len(errs))
	}
}
