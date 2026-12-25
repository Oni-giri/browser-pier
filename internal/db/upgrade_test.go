package db_test

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/db"
	"github.com/Oni-giri/browser-pier/internal/docker"
	"github.com/Oni-giri/browser-pier/internal/sessions"
	"github.com/Oni-giri/browser-pier/internal/sessions/sessionstest"
)

// v060 is how many migrations 0.6.0 has.
const v060 = 15

// rows reads a table's rows by key, each as its columns.
func rows(t *testing.T, d *sql.DB, table, key string) map[string]map[string]any {
	t.Helper()
	rs, err := d.Query("SELECT * FROM " + table) //nolint:gosec // a test's own table
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rs.Close() }()
	cols, err := rs.Columns()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]any{}
	for rs.Next() {
		vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rs.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		row := map[string]any{}
		for i, c := range cols {
			row[c] = vals[i]
		}
		out[fmt.Sprint(row[key])] = row
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// A database from 0.6.0 keeps its sessions, a running one among them, as
// they were, but for the size of the screen each was started with
// (PROJ-214), which isn't known; its profiles keep their settings, and
// the ones added since take their defaults (agents' input human-paced).
func TestSessionsFrom060KeepAllButTheirUnknownScreen(t *testing.T) {
	ctx := context.Background()
	// Not t.TempDir: its long paths would overflow a Unix socket path.
	dir, err := os.MkdirTemp("", "bp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "browserpier.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for i, q := range db.Migrations[:v060] {
		if _, err := old.ExecContext(ctx, q); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	// The running one's container, which its orchestrator left running.
	rt := sessionstest.New(dir)
	layout := sessions.Layout{DataDir: dir, HostDataDir: dir, UID: os.Getuid(), GID: os.Getgid()}
	control := filepath.Dir(layout.ControlSocket("up"))
	if err := os.MkdirAll(control, 0o700); err != nil {
		t.Fatal(err)
	}
	container, err := rt.Create(ctx, docker.BrowserSpec{Name: "browserpier-up", Profile: "up", Session: "s_up", ControlDir: control})
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Start(ctx, container); err != nil {
		t.Fatal(err)
	}
	if _, err := old.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d;
		INSERT INTO profiles (name, default_mode, auto_stop_minutes, screen_width, screen_height, proxy, handoff_policy, created_at, updated_at) VALUES
			('up', 'visual', 0, 1440, 900, '', 'pin', 1, 2), ('down', 'api', 15, 1280, 800, '', 'link', 3, 4);
		INSERT INTO sessions (id, profile, state, mode, container_id, last_log, error, created_at, updated_at, block_ads, had_fills, takeover_gen, help_epoch) VALUES
			('s_up', 'up', 'running', 'visual', ?, '', '', 1000, 2000, 1, 0, 7, 3),
			('s_old', 'up', 'stopped', 'api', 'c_old', 'bye', '', 10, 20, 0, 1, 1, 0),
			('s_failed', 'down', 'failed', 'api', 'c_failed', 'a line', 'it crashed', 30, 40, 1, 0, 0, 2)`, v060), container); err != nil {
		t.Fatal(err)
	}
	before, profiles := rows(t, old, "sessions", "id"), rows(t, old, "profiles", "name")
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	d, err := db.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	after := rows(t, d, "sessions", "id")
	if len(after) != 3 || len(after) != len(before) {
		t.Fatalf("%d sessions after, %d before", len(after), len(before))
	}
	for id, row := range after {
		if row["screen_width"] != int64(0) || row["screen_height"] != int64(0) {
			t.Errorf("%s: its screen is %v×%v, want unknown", id, row["screen_width"], row["screen_height"])
		}
		delete(row, "screen_width")
		delete(row, "screen_height")
		if row["password_manager_disabled"] != int64(0) {
			t.Errorf("%s: password_manager_disabled = %v, want 0: started without the policy", id, row["password_manager_disabled"])
		}
		delete(row, "password_manager_disabled")
		if !maps.Equal(row, before[id]) {
			t.Errorf("%s changed:\n%v\n%v", id, before[id], row)
		}
	}
	if len(profiles) != 2 {
		t.Fatalf("%d profiles", len(profiles))
	}
	for name, row := range rows(t, d, "profiles", "name") {
		if row["import_state"] != "" {
			t.Errorf("%s: import_state = %v, want empty", name, row["import_state"])
		}
		delete(row, "import_state")
		if row["allow_sound_capture"] != int64(0) {
			t.Errorf("%s: allow_sound_capture = %v, want 0", name, row["allow_sound_capture"])
		}
		delete(row, "allow_sound_capture")
		if row["pace"] != "human" {
			t.Errorf("%s: pace = %v, want human", name, row["pace"])
		}
		delete(row, "pace")
		if row["devtools"] != int64(0) {
			t.Error("DevTools enabled by migration")
		}
		delete(row, "devtools")
		if row["devtools_origins"] != "" {
			t.Errorf("%s: devtools_origins = %v, want empty", name, row["devtools_origins"])
		}
		delete(row, "devtools_origins")
		if row["devtools_all_origins"] != int64(0) {
			t.Errorf("%s: devtools_all_origins = %v, want 0", name, row["devtools_all_origins"])
		}
		delete(row, "devtools_all_origins")
		if !maps.Equal(row, profiles[name]) {
			t.Errorf("a profile changed:\n%v\n%v", profiles[name], row)
		}
	}

	m, err := sessions.NewManager(d, rt, layout, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	check := func(when string) {
		t.Helper()
		for _, want := range []sessions.Session{
			{ID: "s_up", Profile: "up", State: sessions.Running, Mode: "visual", ContainerID: container, CreatedAt: time.UnixMilli(1000), BlockAds: true},
			{ID: "s_old", Profile: "up", State: sessions.Stopped, Mode: "api", ContainerID: "c_old", LastLog: "bye", CreatedAt: time.UnixMilli(10), HadFills: true},
			{ID: "s_failed", Profile: "down", State: sessions.Failed, Mode: "api", ContainerID: "c_failed", LastLog: "a line", Error: "it crashed", CreatedAt: time.UnixMilli(30), BlockAds: true},
		} {
			got, err := m.Get(ctx, want.ID)
			if err != nil {
				t.Fatalf("%s: %s: %v", when, want.ID, err)
			}
			if got.Width != 0 || got.Height != 0 {
				t.Errorf("%s: %s: its screen is %d×%d, want unknown", when, want.ID, got.Width, got.Height)
			}
			if got.Profile != want.Profile || got.State != want.State || got.Mode != want.Mode || got.ContainerID != want.ContainerID || got.LastLog != want.LastLog ||
				got.Error != want.Error || !got.CreatedAt.Equal(want.CreatedAt) || got.BlockAds != want.BlockAds || got.HadFills != want.HadFills {
				t.Errorf("%s: loaded %+v, want %+v", when, got, want)
			}
		}
	}
	check("loaded")
	// The running one is picked up where it was (it had no secrets typed
	// into it, which would have it stopped).
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if got, ok := m.Live("up"); !ok || got.ID != "s_up" {
		t.Fatalf("not picked up: %+v, %t", got, ok)
	}
	check("picked up")
}
