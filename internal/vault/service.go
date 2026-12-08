package vault

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Store keeps the vault's settings: what the admin saved in Settings, the
// device ID BrowserPier signs in as, and the last error.
type Store interface {
	VaultConfig(ctx context.Context) (Config, error)
	// VaultDeviceID returns the device ID, made and kept the first time.
	VaultDeviceID(ctx context.Context) (string, error)
	VaultLastError(ctx context.Context) (LastError, error)
	// SetVaultLastError records an error; a zero LastError clears it.
	SetVaultLastError(ctx context.Context, e LastError) error
}

// Locked says which settings come from BROWSERPIER_VAULT_* and so can't
// be changed in Settings.
type Locked struct {
	URL, Email, ClientID, ClientSecret, MasterPassword bool
}

// Any says whether any setting comes from the environment.
func (l Locked) Any() bool {
	return l.URL || l.Email || l.ClientID || l.ClientSecret || l.MasterPassword
}

// NewBackend makes the Backend for a configuration.
type NewBackend func(cfg Config, deviceID string) (Backend, error)

// Service is the vault as the rest of BrowserPier uses it: the
// environment's settings over the admin's, one backend kept while they
// don't change (so its unlocked keys are reused), and the last error
// recorded for the admin.
type Service struct {
	store      Store
	env        Config
	newBackend NewBackend
	now        func() time.Time

	mu      sync.Mutex
	backend Backend
	cfg     Config // what backend was made for
}

// NewService makes the service. env holds the BROWSERPIER_VAULT_*
// settings; each one set wins over the saved one. newBackend nil makes
// Vaultwarden clients with o.
func NewService(store Store, env Config, newBackend NewBackend, o Options) *Service {
	if newBackend == nil {
		newBackend = func(cfg Config, deviceID string) (Backend, error) { return NewVaultwarden(cfg, deviceID, o) }
	}
	now := o.Now
	if now == nil {
		now = time.Now
	}
	return &Service{store: store, env: env, newBackend: newBackend, now: now}
}

// Settings are the settings in effect, and which come from the
// environment. They hold the secrets: never show or log them.
func (s *Service) Settings(ctx context.Context) (Config, Locked, error) {
	saved, err := s.store.VaultConfig(ctx)
	if err != nil {
		return Config{}, Locked{}, err
	}
	var l Locked
	pick := func(env, saved string, locked *bool) string {
		if env != "" {
			*locked = true
			return env
		}
		return saved
	}
	cfg := Config{
		URL:            pick(s.env.URL, saved.URL, &l.URL),
		Email:          pick(s.env.Email, saved.Email, &l.Email),
		ClientID:       pick(s.env.ClientID, saved.ClientID, &l.ClientID),
		ClientSecret:   pick(s.env.ClientSecret, saved.ClientSecret, &l.ClientSecret),
		MasterPassword: pick(s.env.MasterPassword, saved.MasterPassword, &l.MasterPassword),
	}
	return cfg, l, nil
}

// Configured says whether every setting is there.
func (s *Service) Configured(ctx context.Context) bool {
	cfg, _, err := s.Settings(ctx)
	return err == nil && cfg.Complete()
}

// LastError is the last error recorded.
func (s *Service) LastError(ctx context.Context) (LastError, error) {
	return s.store.VaultLastError(ctx)
}

// current returns the backend for the settings in effect, made again when
// they changed.
func (s *Service) current(ctx context.Context) (Backend, error) {
	cfg, _, err := s.Settings(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !cfg.Complete() {
		s.drop()
		return nil, ErrNotConfigured
	}
	if s.backend != nil && s.cfg == cfg {
		return s.backend, nil
	}
	s.drop()
	id, err := s.store.VaultDeviceID(ctx)
	if err != nil {
		return nil, err
	}
	b, err := s.newBackend(cfg, id)
	if err != nil {
		return nil, err
	}
	s.backend, s.cfg = b, cfg
	return b, nil
}

// Reset closes the backend, so its token and unlocked keys are forgotten
// now rather than when the settings are next read: on saving or removing
// the settings.
func (s *Service) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drop()
}

// drop closes and forgets the backend. s.mu must be held.
func (s *Service) drop() {
	if c, ok := s.backend.(interface{ Close() }); ok {
		c.Close()
	}
	s.backend, s.cfg = nil, Config{}
}

// record keeps err as the last error, or clears the last error after a
// call that worked. Not set up, an item that isn't there and a caller
// that gave up aren't the vault's errors.
func (s *Service) record(ctx context.Context, err error) {
	switch {
	case ctx.Err() != nil, errors.Is(err, ErrNotConfigured), errors.Is(err, ErrUnavailable):
		return
	case err == nil:
		_ = s.store.SetVaultLastError(ctx, LastError{})
	default:
		_ = s.store.SetVaultLastError(ctx, LastError{At: s.now(), Message: err.Error()})
	}
}

func (s *Service) Test(ctx context.Context) (TestResult, error) {
	b, err := s.current(ctx)
	if err != nil {
		s.record(ctx, err)
		return TestResult{}, err
	}
	r, err := b.Test(ctx)
	s.record(ctx, err)
	return r, err
}

func (s *Service) ListItems(ctx context.Context) ([]ItemSummary, error) {
	b, err := s.current(ctx)
	if err != nil {
		s.record(ctx, err)
		return nil, err
	}
	items, err := b.ListItems(ctx)
	s.record(ctx, err)
	return items, err
}

func (s *Service) Summary(ctx context.Context, id string) (ItemSummary, error) {
	b, err := s.current(ctx)
	if err != nil {
		s.record(ctx, err)
		return ItemSummary{}, err
	}
	item, err := b.Summary(ctx, id)
	s.record(ctx, err)
	return item, err
}

func (s *Service) GetSecret(ctx context.Context, id string, field Field) (string, error) {
	b, err := s.current(ctx)
	if err != nil {
		s.record(ctx, err)
		return "", err
	}
	val, err := b.GetSecret(ctx, id, field)
	s.record(ctx, err)
	return val, err
}

var _ Backend = (*Service)(nil)
var _ Backend = (*Vaultwarden)(nil)
