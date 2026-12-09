package pagetools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
)

// hops sends /hop1 to /hop2 to /landed by script, and /loop to itself
// with a new query, forever.
func hops(u string) string {
	switch {
	case strings.HasSuffix(u, "/hop1"):
		return strings.TrimSuffix(u, "1") + "2"
	case strings.HasSuffix(u, "/hop2"):
		return strings.TrimSuffix(u, "hop2") + "landed"
	case strings.Contains(u, "/loop"):
		base, n, _ := strings.Cut(u, "?n=")
		i, _ := strconv.Atoi(n)
		return base + "?n=" + strconv.Itoa(i+1)
	}
	return ""
}

func TestNavigateFollowsScriptRedirects(t *testing.T) {
	f := newFixture(t)
	f.fb.addTab("https://example.com/", loginPage(), true)
	f.fb.scripted = hops
	// 1: the first page has moved on before navigate first looks; 3: it
	// moves on while navigate watches it.
	for _, reads := range []int{1, 3} {
		t.Run(fmt.Sprint(reads), func(t *testing.T) {
			f.fb.mu.Lock()
			f.fb.hopReads = reads
			f.fb.mu.Unlock()
			out, err := f.tools.Navigate(context.Background(), f.session(), f.who, NavigateIn{URL: "https://example.com/hop1"})
			if err != nil {
				t.Fatal(err)
			}
			f.closedAfter()
			if !strings.Contains(out, "URL: https://example.com/landed\n") || !strings.Contains(out, "Title: Page https://example.com/landed\n") {
				t.Errorf("not the chain's last page:\n%s", out)
			}
			if !strings.Contains(out, "Redirected from: https://example.com/hop1\n") || strings.Contains(out, "still") {
				t.Errorf("the note:\n%s", out)
			}
			// The tab's refs are the landed page's.
			snap, err := f.tools.Snapshot(context.Background(), f.session(), f.who, SnapshotIn{})
			if err != nil || envelope(t, snap).url != "https://example.com/landed" {
				t.Errorf("snapshot after: %v\n%s", err, snap)
			}
		})
	}
}

func TestNavigateStopsFollowingAtTheCap(t *testing.T) {
	f := newFixture(t)
	f.fb.addTab("https://example.com/", loginPage(), true)
	f.fb.scripted, f.fb.hopReads = hops, 2
	f.tools.chainCap = 300 * time.Millisecond
	start := time.Now()
	out, err := f.tools.Navigate(context.Background(), f.session(), f.who, NavigateIn{URL: "https://example.com/loop"})
	took := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	f.closedAfter()
	if took < 300*time.Millisecond || took > 3*time.Second {
		t.Errorf("took %v, with a 300 ms cap", took)
	}
	if !strings.Contains(out, "still redirecting after") || !strings.Contains(out, "URL: https://example.com/loop?n=") {
		t.Errorf("at the cap:\n%s", out)
	}
	// The session is still usable.
	f.fb.mu.Lock()
	f.fb.scripted = nil
	f.fb.mu.Unlock()
	out, err = f.tools.Navigate(context.Background(), f.session(), f.who, NavigateIn{URL: "https://example.com/plain"})
	if err != nil || !strings.Contains(out, "URL: https://example.com/plain\n") || strings.Contains(out, "still") {
		t.Errorf("after the loop: %v\n%s", err, out)
	}
}

func TestNavigateChainEndsWithTheCaller(t *testing.T) {
	f := newFixture(t)
	f.fb.addTab("https://example.com/", loginPage(), true)
	f.fb.scripted, f.fb.hopReads = hops, 2
	f.tools.chainCap = time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := f.tools.Navigate(ctx, f.session(), f.who, NavigateIn{URL: "https://example.com/loop"})
	if err == nil {
		t.Fatal("a cancelled navigate answered")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("took %v to stop after its caller left", took)
	}
	f.closedAfter()
}

func TestNavigateToAFragmentDoesntWait(t *testing.T) {
	f := newFixture(t)
	f.fb.addTab("https://example.com/page", loginPage(), true)
	f.tools.chainQuiet = 5 * time.Second
	start := time.Now()
	out, err := f.tools.Navigate(context.Background(), f.session(), f.who, NavigateIn{URL: "https://example.com/page#section"})
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("a fragment took %v", took)
	}
	if !strings.Contains(out, "URL: https://example.com/page#section\n") || strings.Contains(out, "Redirected") || strings.Contains(out, "still") {
		t.Errorf("a fragment:\n%s", out)
	}
	f.closedAfter()
}

func TestNavigateHistoryFragmentChanges(t *testing.T) {
	f := newFixture(t)
	f.fb.addTab("https://example.com/login", loginPage(), true)
	f.tools.chainQuiet = 5 * time.Second
	f.tools.navWait = 5 * time.Second

	nav := func(in NavigateIn, wantURL string) {
		t.Helper()
		start := time.Now()
		out, err := f.tools.Navigate(context.Background(), f.session(), f.who, in)
		if err != nil {
			t.Fatalf("%+v: %v", in, err)
		}
		if took := time.Since(start); took > time.Second {
			t.Errorf("%+v took %v, want immediate same-document move", in, took)
		}
		if !strings.Contains(out, "URL: "+wantURL+"\n") || strings.Contains(out, "still") || strings.Contains(out, "Redirected") {
			t.Errorf("%+v:\n%s", in, out)
		}
		f.closedAfter()
	}

	// Take a snapshot so we can verify refs survive same-document moves.
	ref := f.refs()["Sign in"]

	nav(NavigateIn{URL: "https://example.com/login#top"}, "https://example.com/login#top")
	nav(NavigateIn{URL: "https://example.com/login#bottom"}, "https://example.com/login#bottom")
	// Back between two fragments, then back to no fragment, then forward again.
	nav(NavigateIn{Action: "back"}, "https://example.com/login#top")
	nav(NavigateIn{Action: "back"}, "https://example.com/login")
	nav(NavigateIn{Action: "forward"}, "https://example.com/login#top")
	nav(NavigateIn{Action: "forward"}, "https://example.com/login#bottom")

	// Same document throughout: the ref from /login is still live.
	if _, err := f.tools.WaitFor(context.Background(), f.session(), f.who, WaitIn{Ref: ref, TimeoutMS: 100}); err != nil {
		t.Errorf("ref went stale across fragment history moves: %v", err)
	}
	f.closedAfter()
}

func TestNavigateBackCrossDocumentWaitsForCommit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f *fixture)
		want  string
	}{
		{
			name: "different path",
			setup: func(t *testing.T, f *fixture) {
				f.fb.addTab("https://example.com/first", loginPage(), true)
				if _, err := f.tools.Navigate(context.Background(), f.session(), f.who, NavigateIn{URL: "https://example.com/second"}); err != nil {
					t.Fatal(err)
				}
				f.closedAfter()
			},
			want: "https://example.com/first",
		},
		{
			name: "reloaded fragment",
			setup: func(t *testing.T, f *fixture) {
				f.fb.addTab("https://example.com/login", loginPage(), true)
				for _, in := range []NavigateIn{
					{URL: "https://example.com/login#top"},
					{Action: "reload"},
				} {
					if _, err := f.tools.Navigate(context.Background(), f.session(), f.who, in); err != nil {
						t.Fatal(err)
					}
					f.closedAfter()
				}
			},
			want: "https://example.com/login",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tc.setup(t, f)

			// Delay the history commit until 3 getFrameTree polls have run, so waitLoad
			// must keep polling while loader, frame URL and location.href stay unchanged.
			var pendingEntry int
			polls := 0
			f.fb.mu.Lock()
			f.fb.intercept = func(tb *ftab, m cdptest.Message) (any, bool, error) {
				switch m.Method {
				case "Page.navigateToHistoryEntry":
					var p struct {
						EntryID int `json:"entryId"`
					}
					_ = json.Unmarshal(m.Params, &p)
					pendingEntry = p.EntryID
					return nil, true, nil
				case "Page.getFrameTree":
					if pendingEntry > 0 {
						polls++
						if polls >= 3 {
							i := pendingEntry - 1
							pendingEntry = 0
							tb.at = i
							f.fb.go_(tb, tb.history[i].url)
							tb.history[i].doc = tb.docID
						}
					}
				}
				return nil, false, nil
			}
			f.fb.mu.Unlock()

			out, err := f.tools.Navigate(context.Background(), f.session(), f.who, NavigateIn{Action: "back"})
			if err != nil {
				t.Fatal(err)
			}
			f.closedAfter()
			if polls < 3 {
				t.Errorf("waitLoad returned after %d polls before the cross-document commit", polls)
			}
			if !strings.Contains(out, "URL: "+tc.want+"\n") || strings.Contains(out, "still") {
				t.Errorf("cross-doc back:\n%s", out)
			}
		})
	}
}

func TestNavigateNamesTheAddressThatFailed(t *testing.T) {
	f := newFixture(t)
	f.fb.addTab("https://example.com/", loginPage(), true)
	f.fb.redirects = map[string]string{"https://example.com/sso": "https://idp.example/auth"}
	f.fb.fails = map[string]string{"https://idp.example/auth": "net::ERR_NAME_NOT_RESOLVED"}
	f.fb.scripted, f.fb.hopReads = func(u string) string {
		if u == "https://example.com/check" {
			return "https://idp.example/auth"
		}
		return ""
	}, 2
	nav := func(u string) *Error {
		t.Helper()
		out, err := f.tools.Navigate(context.Background(), f.session(), f.who, NavigateIn{URL: u})
		f.closedAfter()
		var e *Error
		if !errors.As(err, &e) || e.Status != 502 {
			t.Fatalf("%s: %v\n%s", u, err, out)
		}
		return e
	}
	// A server redirect to an address that fails: both are named.
	e := nav("https://example.com/sso")
	if !strings.Contains(e.Msg, "after a redirect") || !strings.Contains(e.Msg, "net::ERR_NAME_NOT_RESOLVED") || !strings.Contains(e.Msg, "Failed at: https://idp.example/auth") {
		t.Errorf("server redirect: %s", e.Msg)
	}
	if i, j := strings.Index(e.Msg, "Failed at"), strings.LastIndex(e.Msg, "</untrusted-content-"); i < 0 || i > j {
		t.Errorf("the address is outside the fence: %s", e.Msg)
	}
	// The address asked for itself: nothing more to say.
	if e := nav("https://idp.example/auth"); strings.Contains(e.Msg, "Failed at") || strings.Contains(e.Msg, "redirect") || !strings.Contains(e.Msg, "net::ERR_NAME_NOT_RESOLVED") {
		t.Errorf("direct: %s", e.Msg)
	}
	// A script redirect that fails, during the chain.
	if e := nav("https://example.com/check"); !strings.Contains(e.Msg, "after a redirect") || !strings.Contains(e.Msg, "Failed at: https://idp.example/auth") {
		t.Errorf("script redirect: %s", e.Msg)
	}
}

// TestNavigateFromAnErrorPage: an error page the tab was already on says
// nothing of a navigation that is still loading; net::ERR_ABORTED (a
// download, a 204) answers at once; a back that lands on an error page is
// in the activity log (PROJ-121).
func TestNavigateFromAnErrorPage(t *testing.T) {
	f := newFixture(t)
	f.fb.addTab("https://example.com/", loginPage(), true)
	f.fb.fails = map[string]string{"https://down.example/": "net::ERR_CONNECTION_REFUSED"}
	nav := func(in NavigateIn) (string, error) {
		t.Helper()
		out, err := f.tools.Navigate(context.Background(), f.session(), f.who, in)
		f.closedAfter()
		return out, err
	}
	if _, err := nav(NavigateIn{URL: "https://down.example/"}); !isStatus(err, 502) {
		t.Fatalf("down: %v", err)
	}
	// From the error page, a navigation that never commits: it was still
	// loading, not "Failed at" the old address.
	f.tools.navWait = 100 * time.Millisecond
	f.fb.mu.Lock()
	f.fb.intercept = func(tb *ftab, m cdptest.Message) (any, bool, error) {
		var p struct {
			URL string `json:"url"`
		}
		_ = json.Unmarshal(m.Params, &p)
		switch {
		case m.Method != "Page.navigate":
		case p.URL == "https://slow.example/":
			return map[string]any{"frameId": "F-" + tb.id, "loaderId": "L-pending"}, true, nil
		case p.URL == "https://example.com/report.pdf":
			return map[string]any{"frameId": "F-" + tb.id, "errorText": "net::ERR_ABORTED"}, true, nil
		}
		return nil, false, nil
	}
	f.fb.mu.Unlock()
	out, err := nav(NavigateIn{URL: "https://slow.example/"})
	if err != nil || !strings.Contains(out, "The page was still loading after 0.1 s.") || strings.Contains(out, "down.example") && strings.Contains(out, "Failed at") {
		t.Errorf("still loading: %v %q", err, out)
	}
	f.tools.navWait = navigateTimeout
	// A download address: no error page to wait for.
	start := time.Now()
	_, err = nav(NavigateIn{URL: "https://example.com/report.pdf"})
	if !isStatus(err, 502) || !strings.Contains(err.Error(), "net::ERR_ABORTED") || !strings.Contains(err.Error(), "the tab stayed on its page") || time.Since(start) > failedPageWait/2 {
		t.Errorf("aborted: %v after %s", err, time.Since(start))
	}
	// Back to the page that couldn't be loaded: the tab moved, so the log
	// says so.
	if _, err := nav(NavigateIn{URL: "https://example.com/next"}); err != nil {
		t.Fatal(err)
	}
	// Its 502 says the tab moved, so an agent doesn't go back twice.
	if _, err := nav(NavigateIn{Action: "back"}); !isStatus(err, 502) || !strings.HasPrefix(err.Error(), "went back, but that page couldn't be loaded; the tab is now there") ||
		!strings.Contains(err.Error(), "going back again would go back twice") || !strings.Contains(err.Error(), "Failed at: https://down.example/") {
		t.Fatalf("back: %v", err)
	}
	if acts := f.m.Activity(f.sess.ID); acts[0].What != "Went back, but the page couldn't be loaded" {
		t.Errorf("activity: %q", acts[0].What)
	}
}

// TestMovedToError: back, forward and reload onto the browser's error
// page each say the tab moved, and how to retry, with the address fenced.
func TestMovedToError(t *testing.T) {
	for action, want := range map[string][]string{
		"back":    {"went back, but that page couldn't be loaded; the tab is now there", "going back again would go back twice"},
		"forward": {"went forward, but that page couldn't be loaded; the tab is now there", "going forward again would go forward twice"},
		"reload":  {"reloaded, but the page couldn't be loaded; the tab is now on the browser's error page (reload again to retry)"},
	} {
		err := movedToError(action, "https://down.example/")
		if err.Status != 502 || !strings.HasPrefix(err.Msg, want[0]) || !strings.Contains(err.Msg, "browser error") || !strings.Contains(err.Msg, "Failed at: https://down.example/") {
			t.Errorf("%s: %d %s", action, err.Status, err.Msg)
		}
		for _, w := range want[1:] {
			if !strings.Contains(err.Msg, w) {
				t.Errorf("%s: %q lacks %q", action, err.Msg, w)
			}
		}
	}
}

func TestNavigateRetriesWhenDepartingPageSupersedes(t *testing.T) {
	f := newFixture(t)
	f.fb.addTab("https://example.com/loop?n=1", loginPage(), true)
	hijacks := 0
	f.fb.mu.Lock()
	f.fb.intercept = func(tb *ftab, m cdptest.Message) (any, bool, error) {
		if m.Method != "Page.navigate" {
			return nil, false, nil
		}
		var p struct {
			URL string `json:"url"`
		}
		_ = json.Unmarshal(m.Params, &p)
		if p.URL == "https://example.com/landed" && hijacks < 2 {
			hijacks++
			// Simulate the departing /loop page calling location.replace
			// right before /landed commits: tb moves to /loop?n=... at the
			// same history index, while Page.navigate returns an uncommitted
			// loaderId with no errorText.
			f.fb.go_(tb, fmt.Sprintf("https://example.com/loop?n=%d", hijacks+1))
			return map[string]any{"frameId": "F-" + tb.id, "loaderId": fmt.Sprintf("L-uncommitted-%d", hijacks)}, true, nil
		}
		return nil, false, nil
	}
	f.fb.mu.Unlock()
	out, err := f.tools.Navigate(context.Background(), f.session(), f.who, NavigateIn{URL: "https://example.com/landed"})
	if err != nil {
		t.Fatal(err)
	}
	if hijacks != 2 || !strings.Contains(out, "URL: https://example.com/landed\n") || strings.Contains(out, "Redirected") {
		t.Errorf("hijacks=%d, out:\n%s", hijacks, out)
	}
	f.closedAfter()
}
