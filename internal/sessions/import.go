package sessions

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/Oni-giri/browser-pier/internal/docker"
	"github.com/Oni-giri/browser-pier/internal/profiles"
)

// importBrowser tracks an offline cookie/localStorage import container (#127).
// It is held and running at the same time: invisible to agents (List/Live),
// live views, handoffs, stopIdle, and makeRoom, while still counted toward
// memoryInUse and stopped gracefully on orchestrator shutdown.
type importBrowser struct {
	profile string
	isNew   bool
	cid     string
	ready   bool
	cancel  context.CancelFunc
	done    chan struct{}
}

func (imp *importBrowser) stopAndWait(ctx context.Context) error {
	imp.cancel()
	select {
	case <-imp.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ImportingCount reports how many offline cookie import browsers are running.
func (m *Manager) ImportingCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.importing)
}

// IsImporting reports whether profile currently has an offline import running.
func (m *Manager) IsImporting(profile string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.importing[profile] != nil
}

// checkRoomNoEvict checks whether one more browser fits under the memory limit
// and host-free budget without stopping any running browser. m.admit must be held.
func (m *Manager) checkRoomNoEvict(ctx context.Context) error {
	limit, each := m.memLimits()
	if each <= 0 || (limit <= 0 && m.hostFree == nil) {
		return nil
	}
	used, growing, running := m.memoryInUse(ctx, each)
	underLimit := limit <= 0 || used+each <= limit
	free, inHost := int64(0), true
	if m.hostFree != nil {
		if n, err := m.hostFree(); err != nil {
			m.log.Warn("reading the host's free memory; starting import without checking it", "err", err)
		} else {
			free = max(n-growing, 0)
			inHost = each <= free
		}
	}
	if underLimit && inHost {
		return nil
	}
	return &NoRoomError{Limit: limit, Used: used, Host: underLimit, Booting: growing > 0, Free: free, Each: each, Running: running}
}

// RunImport runs fn against a short-lived offline Chromium container for
// profile (#127). If newProfile is non-nil, the profile is created held and
// deleted on any failure or interruption. If newProfile is nil, profile must
// already exist and be stopped; it is re-checked and held, and marked
// profiles.ImportInterrupted if cancelled or stopped uncleanly.
func (m *Manager) RunImport(ctx context.Context, profile string, newProfile *profiles.Profile, fn func(ctx context.Context, controlSock string) error) error {
	if m.ctx.Err() != nil {
		return ErrClosed
	}
	if newProfile != nil {
		if newProfile.Name != profile {
			return fmt.Errorf("profile name mismatch: %q vs %q", newProfile.Name, profile)
		}
		if err := newProfile.Validate(); err != nil {
			return err
		}
	}

	m.admit.Lock()
	var (
		p   profiles.Profile
		err error
	)
	m.mu.Lock()
	switch {
	case m.draining:
		err = ErrClosed
	case m.live[profile] != nil:
		err = ErrProfileBusy
	case m.held[profile] || m.importing[profile] != nil:
		err = ErrProfileHeld
	}
	m.mu.Unlock()
	if err != nil {
		m.admit.Unlock()
		return err
	}

	if newProfile == nil {
		p, err = m.profiles.Get(ctx, profile)
		if err != nil {
			m.admit.Unlock()
			return err
		}
		if p.ImportState == profiles.ImportNew {
			m.admit.Unlock()
			return profiles.ErrNotFound
		}
	} else {
		if _, gerr := m.profiles.Get(ctx, profile); gerr == nil {
			m.admit.Unlock()
			return profiles.ErrExists
		}
	}

	if err := m.checkRoomNoEvict(ctx); err != nil {
		m.admit.Unlock()
		return err
	}

	impCtx, impCancel := context.WithCancel(ctx)
	stopParent := context.AfterFunc(m.ctx, impCancel)

	m.mu.Lock()
	switch {
	case m.draining:
		err = ErrClosed
	case m.live[profile] != nil:
		err = ErrProfileBusy
	case m.held[profile] || m.importing[profile] != nil:
		err = ErrProfileHeld
	}
	if err != nil {
		m.mu.Unlock()
		stopParent()
		impCancel()
		m.admit.Unlock()
		return err
	}
	if newProfile != nil {
		p, err = m.profiles.CreateWithImportState(ctx, *newProfile, profiles.ImportNew)
		if err != nil {
			m.mu.Unlock()
			stopParent()
			impCancel()
			m.admit.Unlock()
			return err
		}
	} else {
		if err := m.profiles.SetImportState(ctx, profile, profiles.ImportExisting); err != nil {
			m.mu.Unlock()
			stopParent()
			impCancel()
			m.admit.Unlock()
			return err
		}
	}
	imp := &importBrowser{profile: profile, isNew: newProfile != nil, cancel: impCancel, done: make(chan struct{})}
	m.importing[profile] = imp
	m.mu.Unlock()
	m.admit.Unlock()

	defer func() {
		stopParent()
		impCancel()
		close(imp.done)
	}()

	runErr, interrupted := m.runImportContainer(impCtx, imp, p, fn)

	bgCtx, bgCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer bgCancel()

	if runErr == nil && !interrupted {
		// Clearing import_state is the commit point: if it fails, propagate the
		// error and roll back a new profile so callers never report success for
		// a profile that stays hidden and would be deleted on restart.
		if err := m.profiles.SetImportState(bgCtx, profile, profiles.ImportNone); err != nil {
			m.log.Warn("clearing profile import_state", "profile", profile, "err", err)
			if newProfile != nil {
				m.deleteImportingProfile(bgCtx, profile)
			} else {
				m.mu.Lock()
				delete(m.importing, profile)
				m.mu.Unlock()
			}
			return fmt.Errorf("committing imported profile: %w", err)
		}
		m.mu.Lock()
		delete(m.importing, profile)
		m.mu.Unlock()
		return nil
	}

	if newProfile != nil {
		// Delete the newly created profile while keeping it out of reach until gone.
		m.deleteImportingProfile(bgCtx, profile)
	} else {
		nextState := profiles.ImportNone
		if interrupted {
			nextState = profiles.ImportInterrupted
		}
		if err := m.profiles.SetImportState(bgCtx, profile, nextState); err != nil {
			m.log.Warn("updating profile import_state after failure", "profile", profile, "state", nextState, "err", err)
		}
		m.mu.Lock()
		delete(m.importing, profile)
		m.mu.Unlock()
	}
	if runErr == nil {
		return ErrClosed
	}
	return runErr
}

func (m *Manager) deleteImportingProfile(ctx context.Context, name string) {
	m.mu.Lock()
	dir := m.layout.dir(name)
	tomb := filepath.Join(m.layout.DataDir, "profiles", tombstonePrefix+name+"-"+newID())
	moved := true
	if err := os.Rename(dir, tomb); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			m.log.Warn("moving failed import profile folder aside", "profile", name, "err", err)
		}
		moved = false
	}
	if err := m.profiles.Delete(ctx, name); err != nil && !errors.Is(err, profiles.ErrNotFound) {
		m.log.Warn("deleting failed import profile", "profile", name, "err", err)
	}
	delete(m.importing, name)
	m.mu.Unlock()
	if moved {
		_ = os.RemoveAll(tomb)
	}
}

func (m *Manager) runImportContainer(ctx context.Context, imp *importBrowser, p profiles.Profile, fn func(ctx context.Context, controlSock string) error) (runErr error, interrupted bool) {
	importID := newID()
	if err := m.prepare(p.Name, importID); err != nil {
		return fmt.Errorf("preparing the profile folder: %w", err), ctx.Err() != nil
	}
	// Ensure no stale proxy or blocklist file exists for the offline import container.
	if root, err := os.OpenRoot(m.layout.dir(p.Name, "run")); err == nil {
		_ = root.Remove("proxy.json")
		_ = root.Remove("blocklist.txt")
		_ = root.Close()
	}
	if err := m.rt.RemoveStale(ctx, containerName(p.Name), p.Name); err != nil {
		return err, ctx.Err() != nil
	}

	spec := docker.BrowserSpec{
		Name:       containerName(p.Name),
		Profile:    p.Name,
		Session:    "import-" + importID,
		ProfileDir: m.layout.hostDir(p.Name, "chrome"),
		ControlDir: m.layout.hostDir(p.Name, "run"),
		FilesDir:   m.layout.hostDir(p.Name, "files"),
		User:       docker.User(m.layout.UID, m.layout.GID),
		Screen:     p.Screen(),
		MountCheck: importID,
		Env: []string{
			"BROWSERPIER_GEOIP_URL=",
			"BROWSERPIER_GEO_COUNTRY=" + p.Location.Country,
			"BROWSERPIER_GEO_TZ=" + p.Location.TimeZone,
			"BROWSERPIER_TZ_OVERRIDE=" + p.TimeZone,
			"BROWSERPIER_LOCALE_OVERRIDE=" + p.Locale,
			"BROWSERPIER_LOCAL_NETWORK=false",
			"BROWSERPIER_NO_NETWORK=true",
			"BROWSERPIER_HOST_IPS=" + m.hostIPs,
			"BROWSERPIER_BLOCK_ADS=false",
			"BROWSERPIER_MODE=api",
		},
	}

	var cid string
	for retried := false; ; retried = true {
		var err error
		cid, err = m.rt.Create(ctx, spec)
		if err != nil {
			return fmt.Errorf("creating the import browser: %w", err), ctx.Err() != nil
		}
		m.mu.Lock()
		imp.cid = cid
		m.mu.Unlock()
		err = m.rt.Start(ctx, cid)
		if err == nil {
			break
		}
		if !retried && errors.Is(err, docker.ErrAppArmorNotLoaded) {
			if rmErr := m.rt.Remove(context.Background(), cid); rmErr == nil {
				continue
			}
		}
		_ = m.rt.Remove(context.Background(), cid)
		return fmt.Errorf("starting the import browser: %w", err), ctx.Err() != nil
	}

	type waitRes struct {
		code int
		err  error
	}
	exited := make(chan waitRes, 1)
	waitCtx, waitCancel := context.WithCancel(context.WithoutCancel(ctx))
	defer waitCancel()
	go func() {
		code, err := m.rt.Wait(waitCtx, cid)
		exited <- waitRes{code, err}
	}()

	stopAndRemove := func() (int, error) {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopTimeout)
		defer cancel()
		stopErr := m.rt.Stop(stopCtx, cid)
		var wr waitRes
		select {
		case wr = <-exited:
		case <-stopCtx.Done():
			wr.err = stopCtx.Err()
		}
		_ = m.rt.Remove(stopCtx, cid)
		if stopErr != nil && wr.err == nil && wr.code != 0 {
			return wr.code, stopErr
		}
		if wr.err != nil {
			return wr.code, wr.err
		}
		return wr.code, stopErr
	}

	sock := m.layout.ControlSocket(p.Name)
	deadline := time.NewTimer(m.readyTimeout)
	tick := time.NewTicker(100 * time.Millisecond)
	for !healthy(ctx, sock) {
		select {
		case wr := <-exited:
			deadline.Stop()
			tick.Stop()
			_ = m.rt.Remove(context.Background(), cid)
			return fmt.Errorf("import browser exited during startup (status %d)", wr.code), ctx.Err() != nil
		case <-ctx.Done():
			deadline.Stop()
			tick.Stop()
			_, _ = stopAndRemove()
			return errors.New("import cancelled"), true
		case <-deadline.C:
			deadline.Stop()
			tick.Stop()
			_, _ = stopAndRemove()
			return fmt.Errorf("import browser wasn't ready after %s", m.readyTimeout), true
		case <-tick.C:
		}
	}
	deadline.Stop()
	tick.Stop()

	m.mu.Lock()
	imp.ready = true
	m.mu.Unlock()

	fnErr := fn(ctx, sock)
	cancelled := ctx.Err() != nil
	code, stopErr := stopAndRemove()

	if fnErr != nil {
		return fnErr, cancelled || stopErr != nil || code != 0
	}
	if cancelled {
		return errors.New("import cancelled"), true
	}
	if stopErr != nil || code != 0 {
		return fmt.Errorf("import browser didn't close cleanly (exit status %d)", code), true
	}
	return nil, false
}
