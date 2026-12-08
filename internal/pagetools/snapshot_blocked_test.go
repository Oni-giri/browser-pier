package pagetools

import (
	"context"
	"strings"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// blockingFixture is a fixture whose session blocks ads, with the
// forwarder reporting blocked connections refused (nil: it can't say).
func blockingFixture(t *testing.T, blocked *int64) *fixture {
	t.Helper()
	f := newFixture(t)
	f.fb.addTab("https://example.com/login", loginPage(), true)
	f.fb.mu.Lock()
	f.fb.blocked = blocked
	f.fb.mu.Unlock()
	return f
}

// blocking is the fixture's session, blocking ads or not. The fixture's
// browser has no list, so its session says it doesn't block: the tools
// trust the session they are given.
func (f *fixture) blocking(on bool) sessions.Session {
	s := f.session()
	s.BlockAds = on
	return s
}

func (f *fixture) statsReads() int {
	f.fb.mu.Lock()
	defer f.fb.mu.Unlock()
	return f.fb.statsReads
}

func count(n int64) *int64 { return &n }

// afterFence checks out ends with line, once, after the fence.
func afterFence(t *testing.T, out, line string) {
	t.Helper()
	if strings.Count(out, line) != 1 {
		t.Fatalf("want %q once:\n%s", line, out)
	}
	i, end := strings.Index(out, "\n"+line), strings.LastIndex(out, "</untrusted-content-")
	if i < 0 || i < end {
		t.Fatalf("%q isn't a line after the fence:\n%s", line, out)
	}
}

func TestSnapshotNotesBlockedConnections(t *testing.T) {
	for _, tc := range []struct {
		blocked *int64
		line    string // "" for none
	}{
		{count(1), "1 connection blocked"},
		{count(3), "3 connections blocked"},
		{count(1234), "1,234 connections blocked"},
		{count(0), ""},
		{nil, ""}, // the count can't be read: no line, and the snapshot answers
	} {
		f := blockingFixture(t, tc.blocked)
		out, err := f.tools.Snapshot(context.Background(), f.blocking(true), f.who, SnapshotIn{})
		if err != nil {
			t.Fatal(err)
		}
		f.closedAfter()
		if !strings.Contains(out, `textbox "Email"`) {
			t.Fatalf("not a snapshot:\n%s", out)
		}
		if tc.line != "" {
			afterFence(t, out, tc.line)
			if !strings.HasSuffix(out, "\n"+tc.line) {
				t.Errorf("the line isn't last:\n%s", out)
			}
		} else if strings.Contains(out, "blocked") {
			t.Errorf("a blocked line with %v:\n%s", tc.blocked, out)
		}
		if f.statsReads() != 1 {
			t.Errorf("the forwarder's count was read %d times, want once", f.statsReads())
		}
	}
}

// A session that doesn't block doesn't ask.
func TestSnapshotNotBlockingAsksNothing(t *testing.T) {
	f := blockingFixture(t, count(5))
	out, err := f.tools.Snapshot(context.Background(), f.blocking(false), f.who, SnapshotIn{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "blocked") || f.statsReads() != 0 {
		t.Errorf("%d reads:\n%s", f.statsReads(), out)
	}
}

// Every way to a snapshot says it: max_chars 0, a diff with nothing to
// compare with and one with, and page_content's outline.
func TestSnapshotBlockedLineOnEveryPath(t *testing.T) {
	f := blockingFixture(t, count(2))
	ctx := context.Background()
	zero := 0
	for _, run := range []struct {
		name string
		do   func() (string, error)
	}{
		{"max_chars 0", func() (string, error) {
			return f.tools.Snapshot(ctx, f.blocking(true), f.who, SnapshotIn{MaxChars: &zero})
		}},
		{"diff, the whole page", func() (string, error) {
			return f.tools.Snapshot(ctx, f.blocking(true), f.who, SnapshotIn{Diff: true})
		}},
		{"diff", func() (string, error) {
			return f.tools.Snapshot(ctx, f.blocking(true), f.who, SnapshotIn{Diff: true})
		}},
		{"outline", func() (string, error) {
			return f.tools.Content(ctx, f.blocking(true), f.who, ContentIn{Format: "outline"})
		}},
	} {
		out, err := run.do()
		if err != nil {
			t.Fatalf("%s: %v", run.name, err)
		}
		f.closedAfter()
		afterFence(t, out, "2 connections blocked")
		switch run.name {
		case "diff, the whole page":
			if !strings.HasPrefix(out, "No earlier snapshot") {
				t.Fatalf("%s:\n%s", run.name, out)
			}
		case "diff":
			if strings.Contains(out, "No earlier snapshot") {
				t.Fatalf("%s:\n%s", run.name, out)
			}
		}
	}
	if f.statsReads() != 4 {
		t.Errorf("%d reads, want 4", f.statsReads())
	}
}

// The other tools don't ask, nor say it.
func TestBlockedLineOnlyInSnapshots(t *testing.T) {
	f := blockingFixture(t, count(2))
	ctx := context.Background()
	s := f.blocking(true)
	for name, do := range map[string]func() (string, error){
		"find":     func() (string, error) { return f.tools.Find(ctx, s, f.who, FindIn{Text: "Sign in"}) },
		"wait_for": func() (string, error) { return f.tools.WaitFor(ctx, s, f.who, WaitIn{Text: "Sign in"}) },
		"tabs":     func() (string, error) { return f.tools.Tabs(ctx, s, f.who, TabsIn{}) },
		"act": func() (string, error) {
			return f.tools.Act(ctx, s, f.who, ActIn{Steps: []Step{{Action: "press", Keys: "Tab"}}, Snapshot: true})
		},
		"navigate": func() (string, error) {
			return f.tools.Navigate(ctx, s, f.who, NavigateIn{URL: "https://example.com/next"})
		},
	} {
		out, err := do()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		f.closedAfter()
		if strings.Contains(out, "connection") {
			t.Errorf("%s says it:\n%s", name, out)
		}
	}
	if f.statsReads() != 0 {
		t.Errorf("%d reads", f.statsReads())
	}
}
