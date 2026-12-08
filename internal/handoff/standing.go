package handoff

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/Oni-giri/browser-pier/internal/fence"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/vault"
)

// Standing approvals and the fill history.
//
// A standing approval is the person's Always on a credential approval:
// from then on the same token may have the same field of the same vault
// item filled on the same page (origin and path, never the query) in the
// same mode, without asking. Each fill still checks the page twice and
// types under the session's fill hold, as an allowed one does. Always is
// never offered, nor a standing approval honoured, on a profile whose
// handoff policy is Full sign-in or for an item that asks for the master
// password again (vault.ItemSummary.Reprompt). One unused for
// StandingLife goes.
//
// Standing approvals go with their token (revoked: ON DELETE CASCADE, or
// its vault fills turned off: auth.Tokens.SetVaultFills) and their
// profile (deleted: ON DELETE CASCADE, its login unlinked or replaced:
// profiles.Store.Unlink, SetLogin).
//
// The fill history is the one lasting record of what agents did: every
// credential fill and every approval a person answered, kept HistoryLife.
// Never a value: the token's and the item's names, the origin, the field,
// the mode, how it was approved and how it ended.

const (
	// StandingLife is how long a standing approval lasts unused.
	StandingLife = 90 * 24 * time.Hour
	// HistoryLife is how long the fill history keeps an entry.
	HistoryLife = 30 * 24 * time.Hour
	// historyShown is how many entries FillHistory returns at most.
	historyShown = 100
)

// Approval is how a fill was approved, in the fill history.
type Approval string

const (
	ApprovalOnce     Approval = "allow_once" // Allow once
	ApprovalAlways   Approval = "always"     // Always: a standing approval made
	ApprovalStanding Approval = "standing"   // filled under a standing approval
	ApprovalRefused  Approval = "refused"    // No
	ApprovalSelf     Approval = "self"       // I'll do it myself
)

var approvalWords = map[Approval]string{
	ApprovalOnce: "Allowed once", ApprovalAlways: "Always", ApprovalStanding: "Standing approval",
	ApprovalRefused: "Refused", ApprovalSelf: "Did it themselves",
}

// Label is the approval in words.
func (a Approval) Label() string { return approvalWords[a] }

// StandingApproval is one standing approval. Path is for matching only:
// the page's path, which the page chooses, is never shown.
type StandingApproval struct {
	ID      string
	TokenID string
	Agent   string // the token's name
	Profile string
	ItemID  string
	Origin  string
	Path    string
	Field   fence.CredentialKind
	Mode    profiles.Mode
	// CreatedAt is when the person chose Always, LastUsedAt when it last
	// filled (CreatedAt until it does).
	CreatedAt, LastUsedAt time.Time
}

// FillRecord is an entry of the fill history.
type FillRecord struct {
	At       time.Time
	Profile  string
	Agent    string // the token's name then
	Item     string // the vault item's name then
	Origin   string
	Field    fence.CredentialKind
	Mode     profiles.Mode
	Approval Approval
	// Outcome is filled, refused, fill_failed, or done or cant when the
	// person did it themselves.
	Outcome Status
}

// scope is what a standing approval is for.
type scope struct {
	tokenID, profile, itemID, origin, path string
	field                                  fence.CredentialKind
	mode                                   profiles.Mode
}

// NormalizePath is a page's path as a standing approval matches it:
// without its query or fragment, "/" for none.
func NormalizePath(p string) string {
	if i := strings.IndexAny(p, "?#"); i >= 0 {
		p = p[:i]
	}
	if p == "" {
		return "/"
	}
	return p
}

// alwaysAllowed reports whether Always may be offered, or a standing
// approval honoured, for item on a profile with policy.
func alwaysAllowed(policy profiles.HandoffPolicy, item vault.ItemSummary) bool {
	return policy != profiles.PolicySignIn && !item.Reprompt
}

// alwaysFor is alwaysAllowed for profile, read now: false if it can't be
// read.
func (s *Service) alwaysFor(ctx context.Context, profile string, item vault.ItemSummary) bool {
	p, err := s.m.Profiles().Get(ctx, profile)
	return err == nil && alwaysAllowed(p.HandoffPolicy, item)
}

// saveStanding makes the standing approval for sc, or, if there is one,
// counts it as used now, and reports whether it did. It makes none, in
// the same transaction as it checks, unless the token's vault fills are
// still on, the profile's login is still sc's item and its policy isn't
// Full sign-in: those may have changed as the fill ran, and the changes
// that delete standing approvals (auth.Tokens.SetVaultFills,
// profiles.Store.Unlink, SetLogin) have committed by then, so one saved
// after them would outlive them.
func (s *Service) saveStanding(ctx context.Context, sc scope) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	now := s.now().UnixMilli()
	res, err := tx.ExecContext(ctx, `INSERT INTO vault_standing_approvals (id, token_id, profile, item_id, origin, path, field, mode, created_at, last_used_at)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		WHERE EXISTS (SELECT 1 FROM agent_tokens WHERE id = ? AND vault_fills = 1)
		AND EXISTS (SELECT 1 FROM profile_logins WHERE profile_name = ? AND item_id = ?)
		AND EXISTS (SELECT 1 FROM profiles WHERE name = ? AND handoff_policy != ?)
		ON CONFLICT (token_id, profile, item_id, origin, path, field, mode) DO UPDATE SET last_used_at = excluded.last_used_at`,
		"sa_"+randomToken()[:16], sc.tokenID, sc.profile, sc.itemID, sc.origin, NormalizePath(sc.path), sc.field, sc.mode, now, now,
		sc.tokenID, sc.profile, sc.itemID, sc.profile, profiles.PolicySignIn)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return n == 1, nil
}

// standingFor is the ID of the standing approval for sc that may fill now,
// "" for none: none is honoured on a profile whose policy is Full sign-in
// or for an item that reprompts, and one unused for StandingLife is
// deleted.
func (s *Service) standingFor(ctx context.Context, sc scope, item vault.ItemSummary) string {
	if !s.alwaysFor(ctx, sc.profile, item) {
		return ""
	}
	var id string
	var used int64
	err := s.db.QueryRowContext(ctx, `SELECT id, last_used_at FROM vault_standing_approvals
		WHERE token_id = ? AND profile = ? AND item_id = ? AND origin = ? AND path = ? AND field = ? AND mode = ?`,
		sc.tokenID, sc.profile, sc.itemID, sc.origin, NormalizePath(sc.path), sc.field, sc.mode).Scan(&id, &used)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ""
	case err != nil:
		s.log.Warn("reading a standing approval", "profile", sc.profile, "err", err)
		return ""
	case s.now().Sub(time.UnixMilli(used)) >= StandingLife:
		if _, err := s.db.ExecContext(ctx, `DELETE FROM vault_standing_approvals WHERE id = ?`, id); err != nil {
			s.log.Warn("deleting an expired standing approval", "profile", sc.profile, "err", err)
		}
		return ""
	}
	return id
}

// usedStanding counts standing approval id as used now.
func (s *Service) usedStanding(ctx context.Context, id string) {
	if _, err := s.db.ExecContext(ctx, `UPDATE vault_standing_approvals SET last_used_at = ? WHERE id = ?`, s.now().UnixMilli(), id); err != nil {
		s.log.Warn("counting a standing approval as used", "err", err)
	}
}

// StandingApprovals lists a profile's standing approvals, newest first,
// with their tokens' names.
func (s *Service) StandingApprovals(ctx context.Context, profile string) ([]StandingApproval, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT a.id, a.token_id, t.name, a.profile, a.item_id, a.origin, a.path, a.field, a.mode, a.created_at, a.last_used_at
		FROM vault_standing_approvals a JOIN agent_tokens t ON t.id = a.token_id
		WHERE a.profile = ? AND a.last_used_at > ? ORDER BY a.created_at DESC, a.rowid DESC`,
		profile, s.now().Add(-StandingLife).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []StandingApproval
	for rows.Next() {
		var a StandingApproval
		var created, used int64
		if err := rows.Scan(&a.ID, &a.TokenID, &a.Agent, &a.Profile, &a.ItemID, &a.Origin, &a.Path, &a.Field, &a.Mode, &created, &used); err != nil {
			return nil, err
		}
		a.CreatedAt, a.LastUsedAt = time.UnixMilli(created), time.UnixMilli(used)
		out = append(out, a)
	}
	return out, rows.Err()
}

// RevokeStanding deletes one of a profile's standing approvals: the next
// request for it asks a person again. ErrNotFound if it has none by id.
func (s *Service) RevokeStanding(ctx context.Context, profile, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM vault_standing_approvals WHERE id = ? AND profile = ?`, id, profile)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	s.log.Info("standing approval revoked", "profile", profile)
	return nil
}

// recordFill adds r to the fill history, at now.
func (s *Service) recordFill(ctx context.Context, r FillRecord) {
	_, err := s.db.ExecContext(ctx, `INSERT INTO vault_fill_history (created_at, profile, token_name, item_name, origin, field, mode, approval, outcome)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		s.now().UnixMilli(), r.Profile, r.Agent, r.Item, r.Origin, r.Field, r.Mode, r.Approval, r.Outcome)
	if err != nil {
		s.log.Warn("recording a fill in the history", "profile", r.Profile, "err", err)
	}
}

// FillHistory is a profile's fill history over HistoryLife, newest first,
// historyShown entries at most.
func (s *Service) FillHistory(ctx context.Context, profile string) ([]FillRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT created_at, profile, token_name, item_name, origin, field, mode, approval, outcome
		FROM vault_fill_history WHERE profile = ? AND created_at > ? ORDER BY created_at DESC, id DESC LIMIT ?`,
		profile, s.now().Add(-HistoryLife).UnixMilli(), historyShown)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []FillRecord
	for rows.Next() {
		var r FillRecord
		var at int64
		if err := rows.Scan(&at, &r.Profile, &r.Agent, &r.Item, &r.Origin, &r.Field, &r.Mode, &r.Approval, &r.Outcome); err != nil {
			return nil, err
		}
		r.At = time.UnixMilli(at)
		out = append(out, r)
	}
	return out, rows.Err()
}

// pruneVault deletes the standing approvals unused for StandingLife and
// the fill history's entries older than HistoryLife.
func (s *Service) pruneVault(ctx context.Context) {
	now := s.now()
	if _, err := s.db.ExecContext(ctx, `DELETE FROM vault_standing_approvals WHERE last_used_at <= ?`, now.Add(-StandingLife).UnixMilli()); err != nil {
		s.log.Warn("deleting expired standing approvals", "err", err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM vault_fill_history WHERE created_at <= ?`, now.Add(-HistoryLife).UnixMilli()); err != nil {
		s.log.Warn("pruning the fill history", "err", err)
	}
}
