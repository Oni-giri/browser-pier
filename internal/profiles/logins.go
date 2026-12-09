package profiles

import (
	"context"
	"errors"
	"regexp"
	"strings"
)

// Login is a login in the admin's vault linked to a profile: the vault
// item's ID and the label agents know it by. Nothing of the item's
// values is kept, nor its name: agents see the label only. Only the
// admin, in the web UI, links one; an agent never can.
type Login struct {
	ItemID string
	Label  string
}

// DefaultLoginLabel is a new link's label until the admin changes it,
// never the vault item's name, which may say more than agents should
// know.
const DefaultLoginLabel = "login 1"

// MaxLogins is how many logins a profile may have linked for now. The
// table takes more; Go keeps it at one.
const MaxLogins = 1

var (
	loginLabelRE = regexp.MustCompile(`^[A-Za-z0-9 _.\-]{1,32}$`)
	itemIDRE     = regexp.MustCompile(`^[A-Za-z0-9\-]{1,64}$`)
)

// ErrLoginLabel is a label that isn't 1 to 32 letters, digits, spaces,
// dashes, underscores or dots.
var ErrLoginLabel = errors.New("a login's label is 1 to 32 letters, digits, spaces, dashes (-), underscores (_) or dots")

// CleanLoginLabel trims a label and checks it.
func CleanLoginLabel(s string) (string, error) {
	s = strings.TrimSpace(s)
	if !loginLabelRE.MatchString(s) {
		return "", ErrLoginLabel
	}
	return s, nil
}

// Check checks the link's item ID and label (which must be trimmed).
func (l Login) Check() error {
	if !itemIDRE.MatchString(l.ItemID) {
		return errors.New("a vault item's ID is 1 to 64 letters, digits or dashes")
	}
	if clean, err := CleanLoginLabel(l.Label); err != nil || clean != l.Label {
		return ErrLoginLabel
	}
	return nil
}

// Logins returns the logins linked to a profile.
func (s *Store) Logins(ctx context.Context, profile string) ([]Login, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT item_id, label FROM profile_logins WHERE profile_name = ? ORDER BY rowid`, profile)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Login
	for rows.Next() {
		var l Login
		if err := rows.Scan(&l.ItemID, &l.Label); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// HasLogin says whether a profile has a login linked.
func (s *Store) HasLogin(ctx context.Context, profile string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM profile_logins WHERE profile_name = ?`, profile).Scan(&n)
	return n > 0, err
}

// SetLogin links l to a profile in place of whatever was linked (a
// profile has MaxLogins, one).
func (s *Store) SetLogin(ctx context.Context, profile string, l Login) error {
	if err := l.Check(); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM profiles WHERE name = ?`, profile).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM profile_logins WHERE profile_name = ?`, profile); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO profile_logins (profile_name, item_id, label) VALUES (?, ?, ?)`, profile, l.ItemID, l.Label); err != nil {
		return err
	}
	// Standing approvals are for the item they were given for: another
	// item's go, so linking it again later starts from none.
	if _, err := tx.ExecContext(ctx, `DELETE FROM vault_standing_approvals WHERE profile = ? AND item_id != ?`, profile, l.ItemID); err != nil {
		return err
	}
	return tx.Commit()
}

// Unlink removes every login linked to a profile, and the profile's
// standing approvals with them.
func (s *Store) Unlink(ctx context.Context, profile string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM profile_logins WHERE profile_name = ?`, profile); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM vault_standing_approvals WHERE profile = ?`, profile); err != nil {
		return err
	}
	return tx.Commit()
}
