package settings

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Oni-giri/browser-pier/internal/vault"
)

// Keys of the vault's settings (Settings → Vault). The client secret and
// the master password are stored as they are, like a proxy's password or
// the webhook's secret: BrowserPier must use them to sign in and unlock,
// so a hash would do, and a key kept beside them would protect, nothing.
// Never log them.
const (
	keyVaultURL       = "vault_url"
	keyVaultEmail     = "vault_email"
	keyVaultClientID  = "vault_client_id"
	keyVaultSecret    = "vault_client_secret"
	keyVaultPassword  = "vault_master_password"
	keyVaultDevice    = "vault_device_id"
	keyVaultLastError = "vault_last_error"
)

// VaultConfig returns the vault's settings as saved in Settings, the
// environment's aside (see vault.Service).
func (s *Store) VaultConfig(ctx context.Context) (vault.Config, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM settings WHERE key IN (?, ?, ?, ?, ?)`,
		keyVaultURL, keyVaultEmail, keyVaultClientID, keyVaultSecret, keyVaultPassword)
	if err != nil {
		return vault.Config{}, err
	}
	defer func() { _ = rows.Close() }()
	var c vault.Config
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return vault.Config{}, err
		}
		switch k {
		case keyVaultURL:
			c.URL = v
		case keyVaultEmail:
			c.Email = v
		case keyVaultClientID:
			c.ClientID = v
		case keyVaultSecret:
			c.ClientSecret = v
		case keyVaultPassword:
			c.MasterPassword = v
		}
	}
	return c, rows.Err()
}

// SaveVault checks and stores the vault's settings, all of them: an empty
// field removes what was saved. Its errors never echo a value.
func (s *Store) SaveVault(ctx context.Context, c vault.Config) error {
	if err := c.Check(); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, kv := range [][2]string{
		{keyVaultURL, c.URL}, {keyVaultEmail, c.Email}, {keyVaultClientID, c.ClientID},
		{keyVaultSecret, c.ClientSecret}, {keyVaultPassword, c.MasterPassword},
	} {
		if err := put(ctx, tx, kv[0], kv[1]); err != nil {
			return err
		}
	}
	// What failed with the old settings says nothing of the new ones.
	if _, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, keyVaultLastError); err != nil {
		return err
	}
	return tx.Commit()
}

// put stores a setting, or removes it when v is empty.
func put(ctx context.Context, tx *sql.Tx, k, v string) error {
	if v == "" {
		_, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, k)
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`, k, v)
	return err
}

// VaultDeviceID returns the device ID BrowserPier signs in to the vault
// as, made the first time and kept, so signing in again (after a restart,
// or new settings) isn't a new device and sends no new-device email.
func (s *Store) VaultDeviceID(ctx context.Context) (string, error) {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT (key) DO NOTHING`, keyVaultDevice, newUUID()); err != nil {
		return "", err
	}
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, keyVaultDevice).Scan(&id)
	return id, err
}

// newUUID is a random (version 4) UUID.
func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

type lastErrorJSON struct {
	At      time.Time `json:"at"`
	Message string    `json:"message"`
}

// VaultLastError is the last vault error recorded; zero if none.
func (s *Store) VaultLastError(ctx context.Context) (vault.LastError, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, keyVaultLastError).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return vault.LastError{}, nil
	}
	if err != nil {
		return vault.LastError{}, err
	}
	var j lastErrorJSON
	if err := json.Unmarshal([]byte(v), &j); err != nil {
		return vault.LastError{}, fmt.Errorf("stored setting %s: %w", keyVaultLastError, err)
	}
	return vault.LastError{At: j.At, Message: j.Message}, nil
}

// SetVaultLastError records the last vault error; a zero one clears it.
// Its words are the vault package's, which never hold a secret.
func (s *Store) SetVaultLastError(ctx context.Context, e vault.LastError) error {
	if e.Message == "" {
		_, err := s.db.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, keyVaultLastError)
		return err
	}
	b, err := json.Marshal(lastErrorJSON{At: e.At.UTC(), Message: e.Message})
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`, keyVaultLastError, string(b))
	return err
}

var _ vault.Store = (*Store)(nil)
