package pagetools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// blockingFixture is a fixture whose session blocks ads, with the
// forwarder reporting blocked connections refused (nil: it can't say).
func blockingFixture(t *testing.T, blocked *int64) *fixture {
	t.Helper()
	return blockingFixtureOn(t, loginPage(), blocked)
}

// blockingFixtureOn is blockingFixture on the page doc.
func blockingFixtureOn(t *testing.T, doc *fnode, blocked *int64) *fixture {
	t.Helper()
	f := newFixture(t)
	f.fb.addTab("https://example.com/login", doc, true)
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

// afterFence checks out is fenced and has line, once, after the fence.
func afterFence(t *testing.T, out, line string) {
	t.Helper()
	end := strings.LastIndex(out, "</untrusted-content-")
	if end < 0 {
		t.Fatalf("no fence:\n%s", out)
	}
	lineOnce(t, out, line, end)
}

// withoutFence checks out has no fence (a diff with no changes) and has
// line, once.
func withoutFence(t *testing.T, out, line string) {
	t.Helper()
	if strings.Contains(out, "untrusted-content") {
		t.Fatalf("fenced:\n%s", out)
	}
	lineOnce(t, out, line, 0)
}

// lineOnce checks line is in out once, as a whole line from from on.
func lineOnce(t *testing.T, out, line string, from int) {
	t.Helper()
	if strings.Count(out, line) != 1 {
		t.Fatalf("want %q once:\n%s", line, out)
	}
	i := strings.Index(out, "\n"+line)
	if i < from {
		t.Fatalf("%q isn't a line after the fence:\n%s", line, out)
	}
	if rest := out[i+1+len(line):]; rest != "" && !strings.HasPrefix(rest, "\n") {
		t.Fatalf("%q isn't a whole line:\n%s", line, out)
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
// compare with, one where nothing changed (no fence), one with changes
// (fenced outline-diff), and page_content's outline.
func TestSnapshotBlockedLineOnEveryPath(t *testing.T) {
	doc := loginPage()
	heading := doc.kids[1].kids[0].kids[0] // main > h1 > its text
	f := blockingFixtureOn(t, doc, count(2))
	ctx := context.Background()
	zero := 0
	runs := []struct {
		name string
		do   func() (string, error)
	}{
		{"max_chars 0", func() (string, error) {
			return f.tools.Snapshot(ctx, f.blocking(true), f.who, SnapshotIn{MaxChars: &zero})
		}},
		{"diff, the whole page", func() (string, error) {
			return f.tools.Snapshot(ctx, f.blocking(true), f.who, SnapshotIn{Diff: true})
		}},
		{"diff, no changes", func() (string, error) {
			return f.tools.Snapshot(ctx, f.blocking(true), f.who, SnapshotIn{Diff: true})
		}},
		{"diff, changes", func() (string, error) {
			f.fb.mu.Lock()
			heading.text, heading.name = "Signed in", "Signed in"
			f.fb.mu.Unlock()
			return f.tools.Snapshot(ctx, f.blocking(true), f.who, SnapshotIn{Diff: true})
		}},
		{"outline", func() (string, error) {
			return f.tools.Content(ctx, f.blocking(true), f.who, ContentIn{Format: "outline"})
		}},
	}
	for _, run := range runs {
		out, err := run.do()
		if err != nil {
			t.Fatalf("%s: %v", run.name, err)
		}
		f.closedAfter()
		switch run.name {
		case "diff, the whole page":
			if !strings.HasPrefix(out, "No earlier snapshot") {
				t.Fatalf("%s:\n%s", run.name, out)
			}
		case "diff, no changes":
			if !strings.Contains(out, diffNoChanges) {
				t.Fatalf("%s:\n%s", run.name, out)
			}
			withoutFence(t, out, "2 connections blocked")
			continue
		case "diff, changes":
			if !strings.Contains(out, `format="outline-diff"`) || !strings.Contains(out, "Signed in") {
				t.Fatalf("%s:\n%s", run.name, out)
			}
		}
		afterFence(t, out, "2 connections blocked")
	}
	if f.statsReads() != len(runs) {
		t.Errorf("%d reads, want %d", f.statsReads(), len(runs))
	}
}

// The other tools don't ask, nor say it.
func TestBlockedLineOnlyInSnapshots(t *testing.T) {
	f := blockingFixture(t, count(2))
	f.fb.extract = func(tb *ftab, _ []any) (any, error) {
		return map[string]any{"url": tb.url, "title": "Sign in", "data": []any{"Sign in"}, "dropped": 0, "full": false}, nil
	}
	ctx := context.Background()
	s := f.blocking(true)
	// navigate last: it leaves the login page, which wait_for waits for.
	for _, run := range []struct {
		name string
		do   func() (string, error)
	}{
		{"find", func() (string, error) { return f.tools.Find(ctx, s, f.who, FindIn{Text: "Sign in"}) }},
		{"wait_for", func() (string, error) { return f.tools.WaitFor(ctx, s, f.who, WaitIn{Text: "Sign in"}) }},
		{"tabs", func() (string, error) { return f.tools.Tabs(ctx, s, f.who, TabsIn{}) }},
		{"act", func() (string, error) {
			return f.tools.Act(ctx, s, f.who, ActIn{Steps: []Step{{Action: "press", Keys: "Tab"}}, Snapshot: true})
		}},
		{"page_content markdown", func() (string, error) {
			return f.tools.Content(ctx, s, f.who, ContentIn{Format: "markdown"})
		}},
		{"page_content readability", func() (string, error) {
			return f.tools.Content(ctx, s, f.who, ContentIn{Format: "readability"})
		}},
		{"extract", func() (string, error) {
			return f.tools.Extract(ctx, s, f.who, ExtractIn{Schema: json.RawMessage(`{"heading": "h1"}`)})
		}},
		{"navigate", func() (string, error) {
			return f.tools.Navigate(ctx, s, f.who, NavigateIn{URL: "https://example.com/next"})
		}},
	} {
		out, err := run.do()
		if err != nil {
			t.Fatalf("%s: %v", run.name, err)
		}
		f.closedAfter()
		if strings.Contains(out, "connection") {
			t.Errorf("%s says it:\n%s", run.name, out)
		}
	}
	if f.statsReads() != 0 {
		t.Errorf("%d reads", f.statsReads())
	}
}
