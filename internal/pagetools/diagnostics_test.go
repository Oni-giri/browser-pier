package pagetools

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/cdp"
	"github.com/Oni-giri/browser-pier/internal/cdp/cdptest"
	"github.com/Oni-giri/browser-pier/internal/scrub"
)

func TestDiagnosticLimits(t *testing.T) {
	o := observation{Available: true, Limited: true, Nav: []float64{2.1, 3.8, 0}, Console: &cdp.ConsoleCounts{Partial: true}}
	for i := range 250 {
		o.Resources = append(o.Resources, resourceTime{ID: i + 1, Kind: "fetch", Duration: float64(i / 2), Status: 400 + i%100})
	}
	o.Resources[0].Status = 0
	for _, tc := range []struct {
		name   string
		count  int
		marker string
	}{
		{"diagnose", 5, "HTTP "}, {"network", 30, "HTTP "}, {"performance", 5, "#"},
	} {
		out := o.report(tc.name)
		if strings.Count(out, tc.marker) != tc.count || len(out) > 4000 || !strings.Contains(out, "250 entries") {
			t.Errorf("%s: %s", tc.name, out)
		}
		if tc.name == "diagnose" && (!strings.Contains(out, "Unknown status: 1") || !strings.Contains(out, "omitted") || !strings.Contains(out, "events skipped")) {
			t.Error(out)
		}
		if tc.name == "performance" && (!strings.Contains(out, "#249 fetch 124 ms, start +0 ms, status 448\n#250 fetch 124 ms, start +0 ms, status 449") ||
			!strings.Contains(out, "load pending") || !strings.Contains(out, "Paint milestones unavailable")) {
			t.Error(out)
		}
	}
}

func TestDiagnosticAvailability(t *testing.T) {
	for _, tc := range []struct {
		o    observation
		want string
	}{
		{observation{}, "Resource timing unavailable"},
		{observation{Available: true}, "Console unavailable"},
		{observation{Available: true, Console: &cdp.ConsoleCounts{}}, "No issues observed"},
		{observation{Available: true, Resources: []resourceTime{{Kind: "other"}}}, "Unknown status: 1"},
	} {
		if out := tc.o.report("diagnose"); !strings.Contains(out, tc.want) {
			t.Error(out)
		}
	}
}

func TestDiagnosticNetworkWaterfallAndPerformance(t *testing.T) {
	o := observation{
		Origin:    10000,
		Available: true,
		Nav:       []float64{15, 90, 240},
		Paints: []paintTime{
			{Name: "first-contentful-paint", Start: 72.4},
			{Name: "first-paint", Start: 41.2},
			{Name: "ignored-mark", Start: 10},
		},
		Resources: []resourceTime{
			{ID: 1, Kind: "script", Start: 120, Duration: 30, Status: 200, Cached: true, URL: "https://app.example/assets/app.js?v=secret_q#frag"},
			{ID: 2, Kind: "fetch", Start: 20, Duration: 1850, Status: 200, URL: "https://api.example/reports/monthly?token=leak_me"},
			{ID: 3, Kind: "fetch", Start: 100, Duration: 420, Status: 500, URL: "https://api.example/orders/submit?key=nope"},
			{ID: 4, Kind: "img", Start: 100, Duration: 60, Status: 0, URL: "https://cdn.example/hero.png?sig=hidden"},
		},
	}

	netOut := o.report("network")
	if len(netOut) > maxDiagnosticBytes {
		t.Fatalf("network exceeded cap: %d", len(netOut))
	}
	for _, want := range []string{
		"HTTP 200 fetch: 1, longest 1850 ms",
		"HTTP 500 fetch: 1, longest 420 ms",
		"unknown img: 1, longest 60 ms",
		"+20 ms 1850 ms fetch status 200 ",
		"+100 ms 420 ms fetch status 500 ",
		"+100 ms 60 ms img status 0 (unknown) ",
		"+120 ms 30 ms script status 200 (cache) ",
		"api.example",
		"app.example",
		"cdn.example",
	} {
		if !strings.Contains(netOut, want) {
			t.Errorf("network missing %q:\n%s", want, netOut)
		}
	}
	// Ordered by start offset, tie-breaking by ID on overlapping start (+100 ms: #3 before #4).
	order := []string{"+20 ms 1850 ms", "+100 ms 420 ms", "+100 ms 60 ms", "+120 ms 30 ms"}
	pos := 0
	for _, s := range order {
		i := strings.Index(netOut[pos:], s)
		if i < 0 {
			t.Fatalf("network waterfall out of order at %q:\n%s", s, netOut)
		}
		pos += i + len(s)
	}
	for _, bad := range []string{"secret_q", "leak_me", "key=nope", "sig=hidden", "#frag", "GET ", "POST "} {
		if strings.Contains(netOut, bad) {
			t.Errorf("network leaked or invented %q:\n%s", bad, netOut)
		}
	}

	perfOut := o.report("performance")
	if strings.Count(perfOut, "#") != 4 {
		t.Errorf("performance # count = %d, want 4:\n%s", strings.Count(perfOut, "#"), perfOut)
	}
	// Canonical paint order (first-paint before first-contentful-paint), ignoring unknown entries.
	fpIdx := strings.Index(perfOut, "first-paint 41 ms")
	fcpIdx := strings.Index(perfOut, "first-contentful-paint 72 ms")
	if fpIdx < 0 || fcpIdx < 0 || fpIdx > fcpIdx {
		t.Errorf("paint milestones missing or out of order:\n%s", perfOut)
	}
	if strings.Contains(perfOut, "ignored-mark") {
		t.Errorf("unexpected paint entry:\n%s", perfOut)
	}
	for _, want := range []string{
		"#2 fetch 1850 ms, start +20 ms, status 200 ",
		"#3 fetch 420 ms, start +100 ms, status 500 ",
		"#4 img 60 ms, start +100 ms, status 0 (unknown) ",
		"#1 script 30 ms, start +120 ms, status 200 (cache) ",
	} {
		if !strings.Contains(perfOut, want) {
			t.Errorf("performance missing %q:\n%s", want, perfOut)
		}
	}
	for _, bad := range []string{"secret_q", "leak_me", "key=nope", "sig=hidden", "#frag", "GET ", "POST "} {
		if strings.Contains(perfOut, bad) {
			t.Errorf("performance leaked or invented %q:\n%s", bad, perfOut)
		}
	}
}

func TestDiagnosticConsoleDetails(t *testing.T) {
	sc := scrub.New([]string{"TopSecretPass123"}).String
	o := observation{
		Origin: 10000,
		Console: &cdp.ConsoleCounts{
			Errors:     1,
			Exceptions: 1,
			Warnings:   1,
			Events: []cdp.ConsoleEvent{
				{
					Timestamp: 10310,
					Kind:      "exception",
					Message:   "Uncaught TypeError with TopSecretPass123",
					Frames: []cdp.ConsoleFrame{
						{URL: "https://app.example/app.js?auth=TopSecretPass123", Line: 42, Column: 13},
						{URL: "https://app.example/boot.js", Line: 9, Column: 0},
						{URL: "https://app.example/vendor.js", Line: 1, Column: 2},
						{URL: "https://app.example/fourth.js", Line: 5, Column: 6},
					},
				},
				{
					Timestamp: 10050,
					Kind:      "warning",
					Message:   "Slow widget",
				},
				{
					Timestamp: 10200,
					Kind:      "error",
					Message:   "Request failed",
					Frames:    []cdp.ConsoleFrame{{URL: "https://app.example/api.js", Line: 18, Column: 4}},
				},
			},
		},
	}
	out := o.reportWith("console", sc)
	if len(out) > maxDiagnosticBytes {
		t.Fatalf("console exceeded cap: %d", len(out))
	}
	for _, want := range []string{
		"exceptions: 1",
		"errors: 1",
		"warnings: 1",
		"+50 ms warning Slow widget",
		"+200 ms error Request failed @ ",
		":18:4",
		"+310 ms exception Uncaught TypeError",
		":42:13",
		":9",
		":1:2",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("console missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "TopSecretPass123") || strings.Contains(out, "auth=") || strings.Contains(out, "fourth.js") {
		t.Errorf("console leaked secret, query or 4th frame:\n%s", out)
	}
	if strings.Count(out, " <- ") != 2 {
		t.Errorf("expected 3 capped stack frames (2 separators):\n%s", out)
	}
	// Chronological order: +50 ms, +200 ms, +310 ms.
	i1, i2, i3 := strings.Index(out, "+50 ms"), strings.Index(out, "+200 ms"), strings.Index(out, "+310 ms")
	if i1 < 0 || i2 < 0 || i3 < 0 || i1 >= i2 || i2 >= i3 {
		t.Errorf("console events not chronological:\n%s", out)
	}
}

func TestDiagnosticDiagnoseCorrelation(t *testing.T) {
	o := observation{
		Origin:    10000,
		Available: true,
		Resources: []resourceTime{
			// Delayed failing request: starts +100 ms, completes +2100 ms.
			{ID: 1, Kind: "fetch", Start: 100, Duration: 2000, Status: 500, URL: "https://api.example/slow-job?secret=abc"},
			// Faster overlapping failing request: starts +500 ms, completes +550 ms.
			{ID: 2, Kind: "fetch", Start: 500, Duration: 50, Status: 404, URL: "https://api.example/missing"},
			// Successful request and status-0 request: not HTTP errors.
			{ID: 3, Kind: "fetch", Start: 300, Duration: 20, Status: 200, URL: "https://api.example/ok"},
			{ID: 4, Kind: "img", Start: 400, Duration: 10, Status: 0, URL: "https://cdn.example/opaque.png"},
		},
		Console: &cdp.ConsoleCounts{
			Errors:     1,
			Exceptions: 1,
			Warnings:   1,
			Events: []cdp.ConsoleEvent{
				// Pre-origin event from an earlier document must not be correlated.
				{Timestamp: 9500, Kind: "error", Message: "Old document error"},
				{Timestamp: 10560, Kind: "error", Message: "Item not found", Frames: []cdp.ConsoleFrame{{URL: "https://app.example/ui.js", Line: 20, Column: 5}}},
				{Timestamp: 12115, Kind: "exception", Message: "Job failed", Frames: []cdp.ConsoleFrame{{URL: "https://app.example/job.js", Line: 40, Column: 7}}},
				// Unrelated warning far from any failed request.
				{Timestamp: 22000, Kind: "warning", Message: "Idle notice"},
			},
		},
	}

	out := o.report("diagnose")
	if len(out) > maxDiagnosticBytes {
		t.Fatalf("diagnose exceeded cap: %d", len(out))
	}
	if strings.Count(out, "HTTP ") != 2 {
		t.Errorf("diagnose HTTP group count = %d, want 2:\n%s", strings.Count(out, "HTTP "), out)
	}
	for _, want := range []string{
		"Unknown status: 1",
		"proximity does not imply cause",
		"+550 ms request #2 fetch status 404 (start +500 ms, 50 ms)",
		"+560 ms console error Item not found @ ",
		"(10 ms after failed request #2)",
		"+2100 ms request #1 fetch status 500 (start +100 ms, 2000 ms)",
		"+2115 ms console exception Job failed @ ",
		"(15 ms after failed request #1)",
		"+12000 ms console warning Idle notice",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("diagnose missing %q:\n%s", want, out)
		}
	}
	for _, bad := range []string{"Old document error", "api.example/ok", "opaque.png", "secret=abc", "caused by", "GET ", "POST "} {
		if strings.Contains(out, bad) {
			t.Errorf("diagnose included unexpected %q:\n%s", bad, out)
		}
	}
	// Verify idle notice has no false proximity annotation.
	for line := range strings.SplitSeq(out, "\n") {
		if strings.Contains(line, "Idle notice") && strings.Contains(line, "failed request") {
			t.Errorf("distant warning falsely correlated: %q", line)
		}
	}
	// Ordered by completion/event time: #2 (+550) -> error (+560) -> #1 (+2100) -> exception (+2115) -> warning (+12000).
	seq := []string{"+550 ms request #2", "+560 ms console error", "+2100 ms request #1", "+2115 ms console exception", "+12000 ms console warning"}
	pos := 0
	for _, s := range seq {
		i := strings.Index(out[pos:], s)
		if i < 0 {
			t.Fatalf("diagnose timeline out of order at %q:\n%s", s, out)
		}
		pos += i + len(s)
	}
}

func TestDiagnosticPostHandbackAlignment(t *testing.T) {
	// Same document survived handback (origin 10000, handback at 15000):
	// post-handback request at +5200 ms (epoch 15200..15350) aligns with
	// post-handback console event at epoch 15380 (+5380 ms).
	o := observation{
		Origin:    10000,
		Available: true,
		Resources: []resourceTime{
			{ID: 7, Kind: "xmlhttprequest", Start: 5200, Duration: 150, Status: 503, URL: "https://api.example/save"},
		},
		Console: &cdp.ConsoleCounts{
			Errors: 1,
			Events: []cdp.ConsoleEvent{
				{Timestamp: 15380, Kind: "error", Message: "Save unavailable"},
			},
		},
	}
	out := o.report("diagnose")
	for _, want := range []string{
		"+5350 ms request #7 xmlhttprequest status 503 (start +5200 ms, 150 ms)",
		"+5380 ms console error Save unavailable (30 ms after failed request #7)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("post-handback alignment missing %q:\n%s", want, out)
		}
	}
}

func TestDiagnosticScrubBeforeClippingAndCaps(t *testing.T) {
	const secret = "VaultBoundarySecret99"
	sc := scrub.New([]string{secret}).String
	var called, seenSecret bool
	recordingScrub := func(s string) string {
		called = true
		if strings.Contains(s, secret) {
			seenSecret = true
		}
		return sc(s)
	}
	// Place secret straddling the maxDiagMessage clip boundary.
	msg := strings.Repeat("a", maxDiagMessage-6) + secret + "trailing"
	urlWithSecret := "https://app.example/" + strings.Repeat("b", maxDiagURL) + "/" + secret + "?q=" + secret

	o := observation{
		Origin:    5000,
		Available: true,
		Console:   &cdp.ConsoleCounts{Errors: 40},
	}
	for i := range 40 {
		o.Console.Events = append(o.Console.Events, cdp.ConsoleEvent{
			Timestamp: 5000 + float64(i*10),
			Kind:      "error",
			Message:   msg,
			Frames:    []cdp.ConsoleFrame{{URL: urlWithSecret, Line: i + 1, Column: 1}},
		})
	}
	for i := range 250 {
		o.Resources = append(o.Resources, resourceTime{
			ID:       i + 1,
			Kind:     "fetch",
			Start:    float64(i * 5),
			Duration: float64(i + 10),
			Status:   500,
			URL:      fmt.Sprintf("https://api.example/item/%d/%s?token=%s", i, secret, secret),
		})
	}

	for _, name := range []string{"console", "network", "diagnose", "performance"} {
		called, seenSecret = false, false
		out := o.reportWith(name, recordingScrub)
		if len(out) > maxDiagnosticBytes {
			t.Errorf("%s exceeded %d bytes: %d", name, maxDiagnosticBytes, len(out))
		}
		if !called {
			t.Errorf("%s did not invoke scrub function", name)
		}
		if (name == "console" || name == "diagnose") && !seenSecret {
			t.Errorf("%s did not pass full secret message to scrub before clipping", name)
		}
		if strings.Contains(out, secret) || strings.Contains(out, secret[:8]) {
			t.Errorf("%s leaked secret or partial secret:\n%s", name, out)
		}
	}
}

func TestDiagnosticEndToEndAndHandback(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.fb.addTab("https://app.example/dashboard", loginPage(), true)

	// Disabled DevTools refuses with 403 without touching the browser.
	if _, err := f.tools.Diagnostic(ctx, f.session(), f.who, "network"); !isStatus(err, http.StatusForbidden) {
		t.Fatalf("disabled devtools: %v", err)
	}
	// Visual mode refuses with 409 without touching the browser.
	visual, _, err := f.m.Start(ctx, "shot", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.tools.Diagnostic(ctx, visual, f.who, "network"); !isStatus(err, http.StatusConflict) {
		t.Fatalf("visual mode: %v", err)
	}
	if f.fb.Dials() != 0 {
		t.Fatalf("refused diagnostics dialed browser %d times", f.fb.Dials())
	}

	// Enable DevTools and register a filled secret for the session.
	p, err := f.m.Profiles().Get(ctx, "web")
	if err != nil {
		t.Fatal(err)
	}
	p.DevTools = true
	if _, err := f.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	const secret = "VaultSecret987"
	if err := f.m.RegisterSecret(f.sess.ID, secret); err != nil {
		t.Fatal(err)
	}

	origin := float64(time.Now().Add(time.Second).UnixMilli())
	var lastExpr string
	f.fb.eval = func(_ *ftab, expr string) (any, error) {
		lastExpr = expr
		if expr == "({origin:performance.timeOrigin})" {
			return map[string]any{"origin": origin}, nil
		}
		return map[string]any{
			"origin":    origin,
			"available": true,
			"limited":   false,
			"nav":       []float64{12, 60, 140},
			"paints": []map[string]any{
				{"name": "first-paint", "start": 35},
				{"name": "first-contentful-paint", "start": 55},
			},
			"resources": []map[string]any{
				{"id": 1, "start": 25, "duration": 220, "status": 500, "kind": "fetch", "url": "https://api.example/orders/" + secret + "?token=" + secret, "cached": false},
				{"id": 2, "start": 10, "duration": 15, "status": 200, "kind": "script", "url": "https://app.example/main.js", "cached": true},
			},
		}, nil
	}
	f.fb.intercept = func(_ *ftab, m cdptest.Message) (any, bool, error) {
		if m.Method == "Runtime.enable" {
			return map[string]any{}, true, nil
		}
		return nil, false, nil
	}

	// Handback before agent calls sets DiagnosticsSince and bumps Generation.
	beforeHandback := time.Now().UnixMilli()
	if err := f.m.TakeControl(f.sess.ID, "person"); err != nil {
		t.Fatal(err)
	}
	f.m.ReleaseControl(f.sess.ID)

	netOut, err := f.tools.Diagnostic(ctx, f.session(), f.who, "network")
	if err != nil {
		t.Fatal(err)
	}
	f.closedAfter()
	if !strings.HasPrefix(netOut, "<untrusted-content-") {
		t.Errorf("network not fenced:\n%s", netOut)
	}
	if !strings.Contains(netOut, "Human control or reconnection occurred") {
		t.Errorf("missing handback notice:\n%s", netOut)
	}
	if strings.Contains(netOut, secret) || strings.Contains(netOut, "token=") {
		t.Errorf("network leaked secret or query:\n%s", netOut)
	}
	if !strings.Contains(netOut, "+10 ms 15 ms script status 200 (cache)") || !strings.Contains(netOut, "+25 ms 220 ms fetch status 500") {
		t.Errorf("network missing waterfall rows:\n%s", netOut)
	}
	// Verify readTimings received a handback cutoff >= beforeHandback.
	if i := strings.LastIndexByte(lastExpr, '('); i > 0 && strings.HasSuffix(lastExpr, ")") {
		gotSince, err := strconv.ParseInt(lastExpr[i+1:len(lastExpr)-1], 10, 64)
		if err != nil || gotSince < beforeHandback {
			t.Errorf("readTimings since=%q, want >= %d", lastExpr[i:], beforeHandback)
		}
	} else {
		t.Errorf("unexpected readTimings expr: %q", lastExpr)
	}
	if slices.Contains(f.fb.Methods(), "Runtime.enable") {
		t.Errorf("network enabled Runtime: %v", f.fb.Methods())
	}

	perfOut, err := f.tools.Diagnostic(ctx, f.session(), f.who, "performance")
	if err != nil {
		t.Fatal(err)
	}
	f.closedAfter()
	if !strings.HasPrefix(perfOut, "<untrusted-content-") || !strings.Contains(perfOut, "first-paint 35 ms") || !strings.Contains(perfOut, "first-contentful-paint 55 ms") {
		t.Errorf("performance missing paint milestones:\n%s", perfOut)
	}
	if strings.Contains(perfOut, secret) || !strings.Contains(perfOut, "#1 fetch 220 ms, start +25 ms, status 500") {
		t.Errorf("performance slowest resource:\n%s", perfOut)
	}
	if slices.Contains(f.fb.Methods(), "Runtime.enable") {
		t.Errorf("performance enabled Runtime: %v", f.fb.Methods())
	}

	diagOut, err := f.tools.Diagnostic(ctx, f.session(), f.who, "diagnose")
	if err != nil {
		t.Fatal(err)
	}
	f.closedAfter()
	if !strings.HasPrefix(diagOut, "<untrusted-content-") || strings.Contains(diagOut, secret) || !strings.Contains(diagOut, "+245 ms request #1 fetch status 500 (start +25 ms, 220 ms)") {
		t.Errorf("diagnose output:\n%s", diagOut)
	}
}
