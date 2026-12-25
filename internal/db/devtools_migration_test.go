package db

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

func TestDevToolsOriginsMigrationDefaultsToMetadataOnly(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "upgrade.db")

	// Apply every migration up to the one right before devtools_origins /
	// devtools_all_origins, then insert existing profiles (both devtools off
	// and devtools on) to simulate an upgrade of an existing installation.
	rawDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	preCount := len(migrations) - 1
	for i := range preCount {
		if _, err := rawDB.ExecContext(ctx, migrations[i]); err != nil {
			_ = rawDB.Close()
			t.Fatalf("pre-migration %d: %v", i+1, err)
		}
	}
	if _, err := rawDB.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", preCount)); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO profiles (name, default_mode, auto_stop_minutes, screen_width, screen_height, proxy, handoff_policy, created_at, updated_at, devtools)
		VALUES ('ordinary', 'visual', 15, 1440, 900, '', 'pin', 100, 100, 0),
		       ('existing-debug', 'api', 15, 1440, 900, '', 'pin', 200, 200, 1)`); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	// Open runs the new migration; existing profiles must default to empty
	// origins and all-origins disabled (metadata only).
	d, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	var version int
	if err := d.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != len(migrations) {
		t.Fatalf("user_version = %d, err = %v; want %d", version, err, len(migrations))
	}

	for _, tc := range []struct {
		name         string
		wantDevTools int
	}{
		{"ordinary", 0},
		{"existing-debug", 1},
	} {
		var devtools, allOrigins int
		var origins string
		if err := d.QueryRowContext(ctx, `SELECT devtools, devtools_origins, devtools_all_origins FROM profiles WHERE name = ?`, tc.name).
			Scan(&devtools, &origins, &allOrigins); err != nil {
			t.Fatalf("query %s: %v", tc.name, err)
		}
		if devtools != tc.wantDevTools || origins != "" || allOrigins != 0 {
			t.Errorf("%s after upgrade = (devtools=%d, origins=%q, all=%d); want (%d, \"\", 0)",
				tc.name, devtools, origins, allOrigins, tc.wantDevTools)
		}
	}
}
