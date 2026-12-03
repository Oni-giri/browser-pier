package capture

import "testing"

func TestGateDecideTruthTableAndPrecedence(t *testing.T) {
	// Exhaustive check over all 2^6 = 64 combinations.
	for _, enabled := range []bool{false, true} {
		for _, running := range []bool{false, true} {
			for _, needsHelp := range []bool{false, true} {
				for _, human := range []bool{false, true} {
					for _, paused := range []bool{false, true} {
						for _, held := range []bool{false, true} {
							g := Gate{
								Enabled:   enabled,
								Running:   running,
								NeedsHelp: needsHelp,
								Human:     human,
								Paused:    paused,
								Held:      held,
							}
							allow, why := g.Decide()
							want := enabled && running && !needsHelp && !human && !paused && !held
							if allow != want {
								t.Errorf("%+v: Decide() allow = %v, want %v (reason=%q)", g, allow, want, why)
							}
							if allow && why != "" {
								t.Errorf("%+v: Decide() returned reason %q when allowed", g, why)
							}
							if !allow && why == "" {
								t.Errorf("%+v: Decide() returned empty reason when denied", g)
							}
						}
					}
				}
			}
		}
	}

	// Verify exact reason precedence and spec strings.
	cases := []struct {
		name string
		g    Gate
		want Reason
	}{
		{"off beats all", Gate{Enabled: false, Running: true, NeedsHelp: true, Human: true, Held: true, Paused: true}, Off},
		{"handoff beats person/held/paused/not-running", Gate{Enabled: true, Running: false, NeedsHelp: true, Human: true, Held: true, Paused: true}, Handoff},
		{"person beats held/paused/not-running", Gate{Enabled: true, Running: false, Human: true, Held: true, Paused: true}, Person},
		{"held beats paused/not-running", Gate{Enabled: true, Running: false, Held: true, Paused: true}, Held},
		{"paused beats not-running", Gate{Enabled: true, Running: false, Paused: true}, Paused},
		{"not running alone is off", Gate{Enabled: true, Running: false}, Off},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			allow, why := tc.g.Decide()
			if allow || why != tc.want {
				t.Fatalf("Decide() = (%v, %q), want (false, %q)", allow, why, tc.want)
			}
		})
	}

	// Verify exact 6 gap reason string constants from spec.
	wantReasons := map[Reason]string{
		Person:  "person",
		Handoff: "handoff",
		Paused:  "paused",
		Held:    "held",
		Off:     "off",
		Lost:    "lost",
	}
	for r, s := range wantReasons {
		if string(r) != s {
			t.Errorf("reason %q != %q", r, s)
		}
	}
}
