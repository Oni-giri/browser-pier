package sessions

import (
	"context"
	"errors"
	"sync"
)

// StopAll stops every live browser (and any active offline import browsers),
// each closing gracefully, and refuses new ones from then on. It's for an
// orchestrator that takes its browsers down with it
// (BROWSERPIER_STOP_BROWSERS_ON_EXIT, as on Umbrel); call it before Close.
func (m *Manager) StopAll(ctx context.Context) error {
	m.mu.Lock()
	m.draining = true
	ids := make([]string, 0, len(m.live))
	for _, l := range m.live {
		ids = append(ids, l.sess.ID)
	}
	imps := make([]*importBrowser, 0, len(m.importing))
	for _, imp := range m.importing {
		imps = append(imps, imp)
	}
	m.mu.Unlock()

	var wg sync.WaitGroup
	errs := make([]error, len(ids)+len(imps))
	for i, id := range ids {
		wg.Go(func() {
			_, errs[i] = m.StopFor(ctx, id, stopShutdown)
		})
	}
	for i, imp := range imps {
		wg.Go(func() {
			errs[len(ids)+i] = imp.stopAndWait(ctx)
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// StopImports cancels and waits for any active offline cookie import browsers
// to stop gracefully, refusing new imports from then on (#127). Called on
// shutdown even when BROWSERPIER_STOP_BROWSERS_ON_EXIT is false.
func (m *Manager) StopImports(ctx context.Context) error {
	m.mu.Lock()
	m.draining = true
	imps := make([]*importBrowser, 0, len(m.importing))
	for _, imp := range m.importing {
		imps = append(imps, imp)
	}
	m.mu.Unlock()

	var wg sync.WaitGroup
	errs := make([]error, len(imps))
	for i, imp := range imps {
		wg.Go(func() {
			errs[i] = imp.stopAndWait(ctx)
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}
