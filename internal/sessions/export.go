package sessions

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/Oni-giri/browser-pier/internal/seedimport"
)

// RunExport reads a stopped profile through a short-lived offline Chromium
// container, for the cookie export: the import browser's state (no
// network, invisible to agents, never evicted, stopped on shutdown), with
// no import_state, since nothing is written. online runs while the
// browser is up. offline runs once it has closed gracefully, with the
// profile's folder, the profile still held, to read what the browser keeps
// open while it runs; it doesn't run if the browser didn't close cleanly.
func (m *Manager) RunExport(ctx context.Context, profile string, online func(ctx context.Context, controlSock string) error, offline func(ctx context.Context, profileDir string) error) error {
	if m.ctx.Err() != nil {
		return ErrClosed
	}
	imp, p, impCtx, finish, err := m.admitOffline(ctx, profile, nil, true)
	if err != nil {
		return err
	}
	defer func() {
		m.mu.Lock()
		delete(m.importing, profile)
		m.mu.Unlock()
		finish()
	}()
	runErr, interrupted := m.runImportContainer(impCtx, imp, p, online)
	if runErr != nil {
		return runErr
	}
	if interrupted {
		return ErrClosed
	}
	return offline(impCtx, m.layout.dir(profile))
}

// removeLocalStorageCopies removes the private copies of profiles'
// localStorage that a cookie export was reading when BrowserPier stopped
// (seedimport.LocalStorageScratchPrefix). The next export of a profile
// sweeps its own too.
func (m *Manager) removeLocalStorageCopies() {
	root := filepath.Join(m.layout.DataDir, "profiles")
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range entries {
		// Tombstones and imports in progress start with a dot; profiles don't.
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			seedimport.SweepLocalStorageCopies(filepath.Join(root, e.Name()))
		}
	}
}
