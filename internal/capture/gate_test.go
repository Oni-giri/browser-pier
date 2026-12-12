package capture

import "testing"

func expectedGateDecision(g Gate) (bool, Reason) {
	switch {
	case !g.Enabled:
		return false, Off
	case g.NeedsHelp:
		return false, Handoff
	case g.Human:
		return false, Person
	case g.Held:
		return false, Held
	case g.Paused:
		return false, Paused
	case !g.Running:
		return false, Off
	default:
		return true, ""
	}
}

func TestGateDecideTruthTableAndPrecedence(t *testing.T) {
	// Exhaustive check over all 2^6 = 64 combinations for both allow and exact reason precedence.
	var checked, allowedCount int
	for _, enabled := range []bool{false, true} {
		for _, running := range []bool{false, true} {
			for _, needsHelp := range []bool{false, true} {
				for _, human := range []bool{false, true} {
					for _, paused := range []bool{false, true} {
						for _, held := range []bool{false, true} {
							checked++
							g := Gate{
								Enabled:   enabled,
								Running:   running,
								NeedsHelp: needsHelp,
								Human:     human,
								Paused:    paused,
								Held:      held,
							}
							allow, why := g.Decide()
							wantAllow, wantWhy := expectedGateDecision(g)
							if allow != wantAllow || why != wantWhy {
								t.Errorf("%+v: Decide() = (%v, %q), want (%v, %q)", g, allow, why, wantAllow, wantWhy)
							}
							if allow {
								allowedCount++
							}
						}
					}
				}
			}
		}
	}
	if checked != 64 {
		t.Fatalf("checked %d gate combinations, want 64", checked)
	}
	if allowedCount != 1 {
		t.Fatalf("allowed %d gate combinations, want exactly 1", allowedCount)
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

func TestGateDecideBoundaryTransitions(t *testing.T) {
	open := Gate{Enabled: true, Running: true}

	t.Run("single bit flip from open closes and restores", func(t *testing.T) {
		cases := []struct {
			name   string
			mutate func(*Gate)
			want   Reason
		}{
			{"disable switch", func(g *Gate) { g.Enabled = false }, Off},
			{"stop running", func(g *Gate) { g.Running = false }, Off},
			{"open handoff", func(g *Gate) { g.NeedsHelp = true }, Handoff},
			{"human takes control", func(g *Gate) { g.Human = true }, Person},
			{"hold session", func(g *Gate) { g.Held = true }, Held},
			{"pause recording", func(g *Gate) { g.Paused = true }, Paused},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				g := open
				if allow, why := g.Decide(); !allow || why != "" {
					t.Fatalf("open gate = (%v, %q), want (true, \"\")", allow, why)
				}
				tc.mutate(&g)
				if allow, why := g.Decide(); allow || why != tc.want {
					t.Fatalf("after %s: Decide() = (%v, %q), want (false, %q)", tc.name, allow, why, tc.want)
				}
				// Returning to the open state reopens cleanly.
				g = open
				if allow, why := g.Decide(); !allow || why != "" {
					t.Fatalf("restored gate = (%v, %q), want (true, \"\")", allow, why)
				}
			})
		}
	})

	t.Run("overlapping blockers peel off in strict precedence order", func(t *testing.T) {
		type step struct {
			name      string
			apply     func(*Gate)
			wantAllow bool
			wantWhy   Reason
		}
		steps := []step{
			{"all blockers active", func(g *Gate) {
				*g = Gate{Enabled: false, Running: false, NeedsHelp: true, Human: true, Held: true, Paused: true}
			}, false, Off},
			{"enable switch leaves handoff", func(g *Gate) { g.Enabled = true }, false, Handoff},
			{"end handoff leaves person", func(g *Gate) { g.NeedsHelp = false }, false, Person},
			{"release person leaves held", func(g *Gate) { g.Human = false }, false, Held},
			{"release hold leaves paused", func(g *Gate) { g.Held = false }, false, Paused},
			{"resume pause leaves not-running", func(g *Gate) { g.Paused = false }, false, Off},
			{"session becomes running opens gate", func(g *Gate) { g.Running = true }, true, ""},
		}
		var g Gate
		for _, st := range steps {
			st.apply(&g)
			allow, why := g.Decide()
			if allow != st.wantAllow || why != st.wantWhy {
				t.Fatalf("step %q (%+v): Decide() = (%v, %q), want (%v, %q)", st.name, g, allow, why, st.wantAllow, st.wantWhy)
			}
		}
	})

	t.Run("non-precedence removal order stays closed until final blocker clears", func(t *testing.T) {
		g := Gate{Enabled: true, Running: true, Human: true, Held: true, Paused: true}
		// Clearing lower-precedence blockers first keeps the higher reason unchanged.
		g.Paused = false
		if allow, why := g.Decide(); allow || why != Person {
			t.Fatalf("after clearing Paused: Decide() = (%v, %q), want (false, %q)", allow, why, Person)
		}
		g.Held = false
		if allow, why := g.Decide(); allow || why != Person {
			t.Fatalf("after clearing Held: Decide() = (%v, %q), want (false, %q)", allow, why, Person)
		}
		g.Human = false
		if allow, why := g.Decide(); !allow || why != "" {
			t.Fatalf("after clearing last blocker: Decide() = (%v, %q), want (true, \"\")", allow, why)
		}
	})
}
