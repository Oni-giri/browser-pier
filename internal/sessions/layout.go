package sessions

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Oni-giri/browser-pier/internal/docker"
)

// Layout is where profile folders live:
//
//	<data dir>/profiles/<name>/chrome  Chromium's user data dir, mounted at /profile
//	<data dir>/profiles/<name>/run     the control socket, mounted at /run/browserpier
//	<data dir>/profiles/<name>/files   downloads/ and uploads/, mounted at /files
//	<data dir>/profiles/<name>/icon.png  the icon read from chrome/ at each stop, not mounted
type Layout struct {
	DataDir     string // absolute, as the orchestrator sees it
	HostDataDir string // the same folder as the Docker daemon sees it
	// UID and GID run browser containers and own profile folders.
	UID, GID int
}

// mountMarker is the file each start writes into both folders; the browser
// image's entrypoint refuses to start unless it finds it (see
// images/chromium/entrypoint).
const mountMarker = ".browserpier-mount"

// maxSocketPath is the longest path a Unix socket can be dialled at.
const maxSocketPath = 107

func (l Layout) dir(profile string, sub ...string) string {
	return filepath.Join(append([]string{l.DataDir, "profiles", profile}, sub...)...)
}

func (l Layout) hostDir(profile, sub string) string {
	return filepath.Join(l.HostDataDir, "profiles", profile, sub)
}

// ProfileDir is a profile's whole folder, as the orchestrator sees it.
func (l Layout) ProfileDir(profile string) string { return l.dir(profile) }

// FilesDir is a profile's downloads and uploads folder, as the orchestrator sees it.
func (l Layout) FilesDir(profile string) string { return l.dir(profile, "files") }

// ControlSocket is the path of a profile's control socket, as the orchestrator sees it.
func (l Layout) ControlSocket(profile string) string { return l.dir(profile, "run", "control.sock") }

func (l Layout) check() error {
	if !filepath.IsAbs(l.DataDir) || !filepath.IsAbs(l.HostDataDir) {
		return errors.New("the data dir and its host path must be absolute")
	}
	if p := l.ControlSocket(strings.Repeat("x", 32)); len(p) > maxSocketPath {
		return fmt.Errorf("the data dir %s is too long: control sockets under it would exceed %d bytes; use a shorter path", l.DataDir, maxSocketPath)
	}
	return nil
}

// writeVaultPolicy writes the policy that turns off Chromium's password
// manager (docker.VaultPolicyJSON) unless it is there already. Its folder
// is BrowserPier's own and never mounted whole into a browser; the file
// is mounted read-only, so no browser can change it. It is replaced, not
// rewritten, so a browser running with it keeps the file it has.
func (m *Manager) writeVaultPolicy() error {
	path := filepath.Join(m.layout.DataDir, docker.VaultPolicyPath)
	if b, err := os.ReadFile(path); err == nil && bytes.Equal(b, docker.VaultPolicyJSON) { //nolint:gosec // a fixed path under the data dir
		return nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // browsers must read it, as any user they run as
		return err
	}
	tmp, err := os.CreateTemp(dir, ".policy-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(docker.VaultPolicyJSON); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// prepare creates the profile's folders and writes this start's marker.
// The browser can write anything inside both folders, symlinks included,
// so everything in them is touched through os.Root, which won't follow a
// link out of the folder.
func (m *Manager) prepare(profile, sessionID string) error {
	if err := m.prepareFiles(profile); err != nil {
		return err
	}
	for _, sub := range []string{"chrome", "run"} {
		dir := m.layout.dir(profile, sub)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		if err := m.writeMarker(dir, sessionID); err != nil {
			return err
		}
	}
	return nil
}

// prepareFiles creates files/downloads and files/uploads. The browser
// can replace either with a symlink, so they are checked through os.Root.
func (m *Manager) prepareFiles(profile string) error {
	dir := m.layout.FilesDir(profile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	for _, sub := range []string{".", "downloads", "uploads"} {
		if err := root.Mkdir(sub, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if os.Getuid() == 0 {
			if err := root.Lchown(sub, m.layout.UID, m.layout.GID); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *Manager) writeMarker(dir, sessionID string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := root.Remove(mountMarker); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := root.Remove("control.sock"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := root.OpenFile(mountMarker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(sessionID + "\n"); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if os.Getuid() == 0 {
		// Chromium won't run as root with its sandbox on, so a root
		// orchestrator hands the folders to the browser's user.
		if err := root.Lchown(".", m.layout.UID, m.layout.GID); err != nil {
			return err
		}
		if err := root.Lchown(mountMarker, m.layout.UID, m.layout.GID); err != nil {
			return err
		}
	}
	return nil
}

// DeleteProfile deletes a stopped profile, its session history and its
// folder: its logins and files are gone for good.
func (m *Manager) DeleteProfile(ctx context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.live[name]; ok {
		return ErrProfileBusy
	}
	if m.held[name] || m.importing[name] != nil {
		return ErrProfileHeld
	}
	if m.cap != nil && m.cap.HasProfile(name) {
		m.mu.Unlock()
		m.cap.StopProfile(name)
		m.mu.Lock()
		if _, ok := m.live[name]; ok {
			return ErrProfileBusy
		}
		if m.held[name] || m.importing[name] != nil {
			return ErrProfileHeld
		}
	}
	// Move the folder aside first, so a failure leaves either everything
	// (the record and the folder) or a tombstone that Reconcile removes,
	// never logged-in browser data with no profile pointing at it. name was
	// validated when the profile was created, so this stays inside profiles/.
	dir := m.layout.dir(name)
	tomb := filepath.Join(m.layout.DataDir, "profiles", tombstonePrefix+name+"-"+newID())
	moved := true
	if err := os.Rename(dir, tomb); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("moving the profile folder aside: %w", err)
		}
		moved = false
	}
	putBack := func() {
		if moved {
			if rerr := os.Rename(tomb, dir); rerr != nil {
				m.log.Error("putting the profile folder back", "profile", name, "err", rerr)
			}
		}
	}
	// Its recordings go with it, moved aside the same way.
	restoreRec, removeRec := func() error { return nil }, func() {}
	if m.recStore != nil {
		var err error
		if restoreRec, removeRec, err = m.recStore.MoveAside(name, newID()); err != nil {
			putBack()
			return err
		}
	}
	// Its captures go with it, moved aside the same way.
	restoreCap, removeCap := func() error { return nil }, func() {}
	if m.capStore != nil {
		var err error
		if restoreCap, removeCap, err = m.capStore.MoveAside(name, newID()); err != nil {
			putBack()
			if rerr := restoreRec(); rerr != nil {
				m.log.Error("putting the profile's recordings back", "profile", name, "err", rerr)
			}
			return err
		}
	}
	if err := m.profiles.Delete(ctx, name); err != nil {
		putBack()
		if rerr := restoreRec(); rerr != nil {
			m.log.Error("putting the profile's recordings back", "profile", name, "err", rerr)
		}
		if rerr := restoreCap(); rerr != nil {
			m.log.Error("putting the profile's captures back", "profile", name, "err", rerr)
		}
		return err
	}
	removeRec()
	removeCap()
	if moved {
		if err := os.RemoveAll(tomb); err != nil {
			m.log.Warn("removing a deleted profile's folder; will retry at the next start", "profile", name, "err", err)
		}
	}
	delete(m.kept, name)
	m.forgetKeptEndsLocked(func(_ keptKey, e *keptEnd) bool { return e.profile == name })
	m.debugProfileDeletedLocked(name)
	return nil
}

// tombstonePrefix names folders of deleted profiles not yet removed, and
// ImportPrefix folders an import was filling when it stopped. Profile
// names can't start with a dot, so they never collide.
const (
	tombstonePrefix = ".deleted-"
	ImportPrefix    = ".importing-"
)

// removeTombstones finishes deleting profile folders a past deletion
// couldn't remove.
func (m *Manager) removeTombstones() {
	entries, err := os.ReadDir(filepath.Join(m.layout.DataDir, "profiles"))
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() && (strings.HasPrefix(e.Name(), tombstonePrefix) || strings.HasPrefix(e.Name(), ImportPrefix)) {
			if err := os.RemoveAll(filepath.Join(m.layout.DataDir, "profiles", e.Name())); err != nil {
				m.log.Warn("removing a deleted profile's folder", "folder", e.Name(), "err", err)
			}
		}
	}
}
