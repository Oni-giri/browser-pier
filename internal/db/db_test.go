package db

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestOpenMigratesAndReopens(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.ExecContext(ctx, `INSERT INTO profiles (name, default_mode, auto_stop_minutes, screen_width, screen_height, proxy, handoff_policy, created_at, updated_at) VALUES ('google', 'visual', 15, 1440, 900, '', 'pin', 0, 0)`); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopening must not re-run migrations or lose data.
	d, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	var n, version int
	if err := d.QueryRowContext(ctx, "SELECT count(*) FROM profiles").Scan(&n); err != nil || n != 1 {
		t.Fatalf("profiles after reopen = %d, %v", n, err)
	}
	if err := d.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != len(migrations) {
		t.Fatalf("user_version = %d, %v; want %d", version, err, len(migrations))
	}
}

func TestOneLiveSessionPerProfile(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	mustExec := func(q string) {
		t.Helper()
		if _, err := d.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(`INSERT INTO profiles (name, default_mode, auto_stop_minutes, screen_width, screen_height, proxy, handoff_policy, created_at, updated_at) VALUES ('google', 'visual', 15, 1440, 900, '', 'pin', 0, 0)`)
	mustExec(`INSERT INTO sessions (id, profile, state, mode, created_at, updated_at) VALUES ('a', 'google', 'stopped', 'api', 0, 0)`)
	mustExec(`INSERT INTO sessions (id, profile, state, mode, created_at, updated_at) VALUES ('b', 'google', 'running', 'api', 0, 0)`)
	_, err = d.ExecContext(ctx, `INSERT INTO sessions (id, profile, state, mode, created_at, updated_at) VALUES ('c', 'google', 'starting', 'api', 0, 0)`)
	if err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Fatalf("second live session: err = %v, want a UNIQUE violation", err)
	}
}

func TestRefusesNewerSchema(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.ExecContext(ctx, "PRAGMA user_version = 999"); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
	if _, err := Open(ctx, path); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("Open = %v, want a newer-schema error", err)
	}
}

func TestOpenKeepsOddCharactersInThePath(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"bp?x", "bp#x", "bp%41x", "bp x"} {
		dir := filepath.Join(t.TempDir(), name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "browserpier.db")
		d, err := Open(ctx, path)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		_ = d.Close()
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s: the database isn't where it was asked to be: %v", name, err)
		}
	}
}

// migrationsBefore returns the number of migrations before the first that holds
// what, so a test can build a database from before it.
func migrationsBefore(t *testing.T, what string) int {
	t.Helper()
	i := slices.IndexFunc(migrations, func(m string) bool { return strings.Contains(m, what) })
	if i < 0 {
		t.Fatalf("no migration holds %q", what)
	}
	return i
}

// TestIconColumnsReachExistingProfiles: a database from before profile
// icons (PROJ-44) keeps its profiles, which get no site and the default icon.
func TestIconColumnsReachExistingProfiles(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	before := migrationsBefore(t, "ADD COLUMN icon_glyph")
	for i, q := range migrations[:before] {
		if _, err := d.ExecContext(ctx, q); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	if _, err := d.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", before)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ExecContext(ctx, `INSERT INTO profiles (name, default_mode, auto_stop_minutes, screen_width, screen_height, proxy, handoff_policy, created_at, updated_at) VALUES ('google', 'visual', 15, 1440, 900, '', 'pin', 0, 0)`); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()

	d, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	var site, inferred, glyph, color string
	err = d.QueryRowContext(ctx, `SELECT site, site_inferred, icon_glyph, icon_color FROM profiles WHERE name = 'google'`).Scan(&site, &inferred, &glyph, &color)
	if err != nil || site != "" || inferred != "" || glyph != "" || color != "" {
		t.Fatalf("after migrating: site %q, inferred %q, glyph %q, colour %q, %v; want all empty", site, inferred, glyph, color, err)
	}
}

// TestBlockAdsIsOffForExistingProfiles: profiles from before PROJ-119 ran
// without blocking and keep running without it; their sessions too.
func TestBlockAdsIsOffForExistingProfiles(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	before := migrationsBefore(t, "ADD COLUMN block_ads")
	for i, q := range migrations[:before] {
		if _, err := d.ExecContext(ctx, q); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	if _, err := d.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", before)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ExecContext(ctx, `INSERT INTO profiles (name, default_mode, auto_stop_minutes, screen_width, screen_height, proxy, handoff_policy, created_at, updated_at) VALUES ('google', 'visual', 15, 1440, 900, '', 'pin', 0, 0);
		INSERT INTO sessions (id, profile, state, mode, created_at, updated_at) VALUES ('s1', 'google', 'stopped', 'visual', 0, 0)`); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()

	d, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	var profile, session bool
	if err := d.QueryRowContext(ctx, `SELECT block_ads FROM profiles WHERE name = 'google'`).Scan(&profile); err != nil || profile {
		t.Fatalf("existing profile: block_ads %v, %v; want off", profile, err)
	}
	if err := d.QueryRowContext(ctx, `SELECT block_ads FROM sessions WHERE id = 's1'`).Scan(&session); err != nil || session {
		t.Fatalf("existing session: block_ads %v, %v; want off", session, err)
	}
}

func TestRecordSessionsIsOffForExistingProfiles(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	before := migrationsBefore(t, "ADD COLUMN record_sessions")
	for i, q := range migrations[:before] {
		if _, err := d.ExecContext(ctx, q); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	if _, err := d.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", before)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ExecContext(ctx, `INSERT INTO profiles (name, default_mode, auto_stop_minutes, screen_width, screen_height, proxy, handoff_policy, created_at, updated_at) VALUES ('google', 'visual', 15, 1440, 900, '', 'pin', 0, 0)`); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
	d, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	var on bool
	if err := d.QueryRowContext(ctx, `SELECT record_sessions FROM profiles WHERE name = 'google'`).Scan(&on); err != nil || on {
		t.Fatalf("existing profile: record_sessions %v, %v; want off", on, err)
	}
}

// TestStickyTokenIsEmptyForExistingProfiles: profiles from before
// PROJ-153 keep everything and have no sticky token yet; they get one the
// first time they need it (profiles.Store.StickyToken).
func TestStickyTokenIsEmptyForExistingProfiles(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	before := migrationsBefore(t, "ADD COLUMN sticky_token")
	for i, q := range migrations[:before] {
		if _, err := d.ExecContext(ctx, q); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	if _, err := d.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", before)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ExecContext(ctx, `INSERT INTO profiles (name, default_mode, auto_stop_minutes, screen_width, screen_height, proxy, handoff_policy, created_at, updated_at) VALUES ('google', 'visual', 15, 1440, 900, 'http://u-{sticky}:p@proxy.example:8080', 'pin', 0, 0)`); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()

	d, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	var proxy, token string
	if err := d.QueryRowContext(ctx, `SELECT proxy, sticky_token FROM profiles WHERE name = 'google'`).Scan(&proxy, &token); err != nil ||
		proxy != "http://u-{sticky}:p@proxy.example:8080" || token != "" {
		t.Fatalf("after migrating: proxy %q, token %q, %v", proxy, token, err)
	}
}

func TestAllowSoundCaptureIsOffForExistingProfiles(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	before := migrationsBefore(t, "ADD COLUMN allow_sound_capture")
	for i, q := range migrations[:before] {
		if _, err := d.ExecContext(ctx, q); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	if _, err := d.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", before)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ExecContext(ctx, `INSERT INTO profiles (name, default_mode, auto_stop_minutes, screen_width, screen_height, proxy, handoff_policy, created_at, updated_at) VALUES ('google', 'visual', 15, 1440, 900, '', 'pin', 0, 0)`); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()

	d, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	var on bool
	if err := d.QueryRowContext(ctx, `SELECT allow_sound_capture FROM profiles WHERE name = 'google'`).Scan(&on); err != nil || on {
		t.Fatalf("existing profile: allow_sound_capture %v, %v; want off", on, err)
	}
}

// TestPaceIsHumanForExistingProfiles: profiles from before the
// per-profile pace keep the human pace every call had by default.
func TestPaceIsHumanForExistingProfiles(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	before := migrationsBefore(t, "ADD COLUMN pace")
	for i, q := range migrations[:before] {
		if _, err := d.ExecContext(ctx, q); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	if _, err := d.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", before)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ExecContext(ctx, `INSERT INTO profiles (name, default_mode, auto_stop_minutes, screen_width, screen_height, proxy, handoff_policy, created_at, updated_at) VALUES
		('google', 'visual', 15, 1440, 900, '', 'pin', 0, 0), ('github', 'api', 15, 1440, 900, '', 'link', 0, 0)`); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()

	d, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	var n int
	if err := d.QueryRowContext(ctx, `SELECT count(*) FROM profiles WHERE pace = 'human'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("human-paced profiles after migrating: %d, %v; want 2", n, err)
	}
}

// TestProfileLogins: a profile's linked logins are one per item and one
// per label whatever its case, and go with the profile; sessions from
// before were started without the password manager policy.
func TestProfileLogins(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	before := migrationsBefore(t, "CREATE TABLE profile_logins")
	for i, q := range migrations[:before] {
		if _, err := d.ExecContext(ctx, q); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	if _, err := d.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d;
		INSERT INTO profiles (name, default_mode, auto_stop_minutes, screen_width, screen_height, proxy, handoff_policy, created_at, updated_at) VALUES
			('google', 'visual', 15, 1440, 900, '', 'pin', 0, 0), ('github', 'api', 15, 1440, 900, '', 'link', 0, 0);
		INSERT INTO sessions (id, profile, state, mode, created_at, updated_at) VALUES ('s1', 'google', 'running', 'visual', 0, 0)`, before)); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()

	d, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	var off int
	if err := d.QueryRowContext(ctx, `SELECT password_manager_disabled FROM sessions WHERE id = 's1'`).Scan(&off); err != nil || off != 0 {
		t.Fatalf("an existing session: %d, %v", off, err)
	}
	link := func(profile, item, label string) error {
		_, err := d.ExecContext(ctx, `INSERT INTO profile_logins (profile_name, item_id, label) VALUES (?, ?, ?)`, profile, item, label)
		return err
	}
	if err := link("google", "item-1", "login 1"); err != nil {
		t.Fatal(err)
	}
	if err := link("google", "item-1", "login 2"); err == nil {
		t.Fatal("the same item twice on one profile")
	}
	if err := link("google", "item-2", "LOGIN 1"); err == nil {
		t.Fatal("the same label, in another case, twice on one profile")
	}
	if err := link("github", "item-1", "login 1"); err != nil {
		t.Fatalf("another profile can link the same item and label: %v", err)
	}
	if err := link("nobody", "item-3", "login 1"); err == nil {
		t.Fatal("a login linked to no profile")
	}
	if _, err := d.ExecContext(ctx, `DELETE FROM profiles WHERE name = 'google'`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := d.QueryRowContext(ctx, `SELECT count(*) FROM profile_logins WHERE profile_name = 'google'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a deleted profile's logins: %d, %v", n, err)
	}
	if err := d.QueryRowContext(ctx, `SELECT count(*) FROM profile_logins`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("the other profile's login: %d, %v", n, err)
	}
}

// TestVaultStandingApprovalsAndFillHistory: migration 22's tables hold
// what a standing approval and a fill are for, never a value; they take
// one standing approval per scope, only known fields, modes, approvals
// and outcomes, and go with their token and profile.
func TestVaultStandingApprovalsAndFillHistory(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
	if d, err = Open(ctx, path); err != nil {
		t.Fatalf("reopening: %v", err)
	}
	defer func() { _ = d.Close() }()
	columns := func(table string) []string {
		rows, err := d.QueryContext(ctx, `SELECT name FROM pragma_table_info(?) ORDER BY cid`, table)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		var out []string
		for rows.Next() {
			var c string
			_ = rows.Scan(&c)
			out = append(out, c)
		}
		return out
	}
	if got := strings.Join(columns("vault_standing_approvals"), ","); got != "id,token_id,profile,item_id,origin,path,field,mode,created_at,last_used_at" {
		t.Errorf("vault_standing_approvals: %s", got)
	}
	if got := strings.Join(columns("vault_fill_history"), ","); got != "id,created_at,profile,token_name,item_name,origin,field,mode,approval,outcome" {
		t.Errorf("vault_fill_history: %s", got)
	}
	if !slices.Contains(columns("handoffs"), "item_name") {
		t.Error("handoffs has no item_name")
	}
	for _, ix := range []string{"vault_standing_approvals_profile", "vault_standing_approvals_token", "vault_standing_approvals_last_used",
		"vault_fill_history_profile", "vault_fill_history_created"} {
		var n int
		if err := d.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, ix).Scan(&n); err != nil || n != 1 {
			t.Errorf("index %s: %d, %v", ix, n, err)
		}
	}

	if _, err := d.ExecContext(ctx, `INSERT INTO profiles (name, default_mode, auto_stop_minutes, screen_width, screen_height, proxy, handoff_policy, created_at, updated_at)
		VALUES ('mail', 'visual', 15, 1440, 900, '', 'pin', 0, 0), ('bank', 'visual', 15, 1440, 900, '', 'pin', 0, 0);
		INSERT INTO agent_tokens (id, name, hash, hint, all_profiles, created_at) VALUES ('t1', 'a', 'h1', 'xxxx', 1, 0), ('t2', 'b', 'h2', 'yyyy', 1, 0)`); err != nil {
		t.Fatal(err)
	}
	standing := func(id, token, profile, path, field, mode string) error {
		_, err := d.ExecContext(ctx, `INSERT INTO vault_standing_approvals (id, token_id, profile, item_id, origin, path, field, mode, created_at, last_used_at)
			VALUES (?, ?, ?, 'item', 'https://mail.example.com', ?, ?, ?, 0, 0)`, id, token, profile, path, field, mode)
		return err
	}
	if err := standing("a1", "t1", "mail", "/login", "password", "visual"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		err  error
	}{
		{"the same scope twice", standing("a2", "t1", "mail", "/login", "password", "visual")},
		{"an unknown field", standing("a3", "t1", "mail", "/login", "pin", "visual")},
		{"an unknown mode", standing("a4", "t1", "mail", "/login", "password", "headless")},
		{"no such token", standing("a5", "t9", "mail", "/login", "password", "visual")},
		{"no such profile", standing("a6", "t1", "nobody", "/login", "password", "visual")},
	} {
		if c.err == nil {
			t.Errorf("%s: stored", c.name)
		}
	}
	for _, ok := range [][]string{{"b1", "t1", "mail", "/confirm-password", "password", "visual"}, {"b2", "t1", "mail", "/login", "password", "api"},
		{"b3", "t2", "mail", "/login", "password", "visual"}, {"b4", "t1", "bank", "/login", "totp", "visual"}} {
		if err := standing(ok[0], ok[1], ok[2], ok[3], ok[4], ok[5]); err != nil {
			t.Errorf("%v: %v", ok, err)
		}
	}
	history := func(profile, approval, outcome string) error {
		_, err := d.ExecContext(ctx, `INSERT INTO vault_fill_history (created_at, profile, token_name, item_name, origin, field, mode, approval, outcome)
			VALUES (0, ?, 'a', 'Mail', 'https://mail.example.com', 'password', 'visual', ?, ?)`, profile, approval, outcome)
		return err
	}
	for _, a := range []string{"allow_once", "always", "standing", "refused", "self"} {
		if err := history("mail", a, "filled"); err != nil {
			t.Errorf("approval %s: %v", a, err)
		}
	}
	for _, o := range []string{"filled", "refused", "fill_failed", "done", "cant"} {
		if err := history("bank", "allow_once", o); err != nil {
			t.Errorf("outcome %s: %v", o, err)
		}
	}
	if history("mail", "maybe", "filled") == nil || history("mail", "allow_once", "expired") == nil {
		t.Error("an unknown approval or outcome was stored")
	}

	count := func(q string) int {
		var n int
		if err := d.QueryRowContext(ctx, q).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if _, err := d.ExecContext(ctx, `DELETE FROM agent_tokens WHERE id = 't2'`); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT count(*) FROM vault_standing_approvals WHERE token_id = 't2'`); n != 0 {
		t.Errorf("a deleted token's standing approvals: %d", n)
	}
	if _, err := d.ExecContext(ctx, `DELETE FROM profiles WHERE name = 'mail'`); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT count(*) FROM vault_standing_approvals WHERE profile = 'mail'`) + count(`SELECT count(*) FROM vault_fill_history WHERE profile = 'mail'`); n != 0 {
		t.Errorf("a deleted profile's standing approvals and history: %d", n)
	}
	if count(`SELECT count(*) FROM vault_standing_approvals`) != 1 || count(`SELECT count(*) FROM vault_fill_history`) != 5 {
		t.Error("another profile's rows went too")
	}
}
