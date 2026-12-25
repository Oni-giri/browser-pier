package pagetools

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSimulateConcurrentClearStopAndHandoff(t *testing.T) {
	for _, end := range []string{"stop", "handoff"} {
		t.Run(end, func(t *testing.T) {
			f := newDebugFixture(t, true)
			ctx := t.Context()
			if _, err := f.tools.Debug(ctx, f.sess, f.whoA, DebugIn{Action: "start"}); err != nil {
				t.Fatal(err)
			}
			on := true
			if _, err := f.tools.Simulate(ctx, f.sess, f.whoA, SimulateIn{Offline: &on, DisableCache: &on, BypassServiceWorker: &on}); err != nil {
				t.Fatal(err)
			}
			// Leave viewport application unacknowledged. Both stop and handoff
			// must cancel it and issue a clear even though it never committed.
			f.wb.mu.Lock()
			f.wb.ignoreReply = "Emulation.setDeviceMetricsOverride"
			f.wb.mu.Unlock()
			pending := make(chan error, 1)
			go func() {
				_, err := f.tools.Simulate(ctx, f.sess, f.whoA, SimulateIn{Viewport: &ViewportIn{Width: 375, Height: 667}})
				pending <- err
			}()
			waitUntil(t, "viewport command", func() bool {
				_, _, _, methods := f.wb.stats()
				return slices.Contains(methods, "Emulation.setDeviceMetricsOverride")
			})
			cleared, err := f.tools.Debug(ctx, f.sess, f.whoA, DebugIn{Action: "clear"})
			if err != nil || !strings.Contains(cleared, "generation: 2") || !strings.Contains(cleared, "network_override: offline=true") {
				t.Fatalf("clear lost active settings: %v %s", err, cleared)
			}
			switch end {
			case "stop":
				if _, err := f.tools.Debug(ctx, f.sess, f.whoA, DebugIn{Action: "stop"}); err != nil {
					t.Fatal(err)
				}
			case "handoff":
				epoch, err := f.m.OpenHelp(f.sess.ID)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.tools.Simulate(ctx, f.session(), f.whoA, SimulateIn{Reset: true}); !isStatus(err, http.StatusConflict) {
					t.Fatalf("simulation during handoff: %v", err)
				}
				if _, err := f.m.EndHandoff(f.sess.ID, epoch); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case err := <-pending:
				if !isStatus(err, http.StatusConflict) {
					t.Fatalf("in-flight update returned %v, want 409", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("in-flight update did not finish")
			}
			_, _, cache, methods := f.wb.stats()
			if !slices.Equal(cache, []bool{true, false}) || !slices.Contains(methods, "Emulation.clearDeviceMetricsOverride") {
				t.Fatalf("missing cleanup: cache %v, calls %v", cache, methods)
			}
			out, err := f.tools.Debug(ctx, f.session(), f.whoA, DebugIn{Action: "status"})
			if err != nil || strings.Contains(out, "simulate:") || strings.Contains(out, "(restored: false)") ||
				!strings.Contains(out, "service_worker_bypass: true (restored: true)") || !strings.Contains(out, "network_override: offline=true") {
				t.Fatalf("unexpected retained status: %v %s", err, out)
			}
		})
	}
}

func TestSimulateLifecycleRestoration(t *testing.T) {
	for _, end := range []string{"expiry", "hold", "revocation", "shutdown"} {
		t.Run(end, func(t *testing.T) {
			f := newDebugFixture(t, true)
			ctx := t.Context()
			ttl := 60
			if _, err := f.tools.Debug(ctx, f.sess, f.whoA, DebugIn{Action: "start", TTLSeconds: &ttl}); err != nil {
				t.Fatal(err)
			}
			offline := true
			if _, err := f.tools.Simulate(ctx, f.sess, f.whoA, SimulateIn{Viewport: &ViewportIn{Width: 200, Height: 200}, Offline: &offline}); err != nil {
				t.Fatal(err)
			}
			switch end {
			case "expiry":
				f.clock.Advance(time.Minute)
			case "hold":
				release, err := f.m.HoldSession(f.sess.ID)
				if err != nil {
					t.Fatal(err)
				}
				release()
			case "revocation":
				f.m.DisconnectToken(f.whoA.TokenID)
			case "shutdown":
				f.tools.debug.Close()
			}
			_, _, _, methods := f.wb.stats()
			var network int
			for _, m := range methods {
				if m == "Network.emulateNetworkConditions" {
					network++
				}
			}
			if !slices.Contains(methods, "Emulation.clearDeviceMetricsOverride") || network != 2 {
				t.Fatalf("missing cleanup before %s returned: %v", end, methods)
			}
		})
	}
}
