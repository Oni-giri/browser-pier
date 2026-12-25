package pagetools

import (
	"context"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/scrub"
)

func TestPerformanceResourcePhaseArithmetic(t *testing.T) {
	const docOrigin = "https://app.example"

	t.Run("https overlapping tls excludes tls from tcp connect", func(t *testing.T) {
		r := resourceTime{
			ID:                    1,
			Kind:                  "script",
			URL:                   "https://app.example/assets/bundle.js",
			Start:                 100,
			FetchStart:            105,
			DomainLookupStart:     110,
			DomainLookupEnd:       122, // 12 ms DNS
			ConnectStart:          122,
			SecureConnectionStart: 137, // 15 ms TCP connect (137 - 122)
			ConnectEnd:            167, // 30 ms TLS (167 - 137); total span 45 ms, not double-counted
			RequestStart:          170,
			ResponseStart:         250, // 80 ms TTFB
			ResponseEnd:           290, // 40 ms transfer
			Duration:              190,
			TransferSize:          24500,
			EncodedBodySize:       24000,
			RenderBlockingStatus:  "blocking",
			Status:                200,
		}
		ph := computeResourcePhases(r, docOrigin)
		if ph.DNS.State != phaseOK || ph.DNS.MS != 12 {
			t.Errorf("DNS = %+v, want 12 ms", ph.DNS)
		}
		if ph.Connect.State != phaseOK || ph.Connect.MS != 15 {
			t.Errorf("Connect = %+v, want 15 ms (excluding overlapping TLS)", ph.Connect)
		}
		if ph.TLS.State != phaseOK || ph.TLS.MS != 30 {
			t.Errorf("TLS = %+v, want 30 ms", ph.TLS)
		}
		if ph.TTFB.State != phaseOK || ph.TTFB.MS != 80 {
			t.Errorf("TTFB = %+v, want 80 ms", ph.TTFB)
		}
		if ph.Transfer.State != phaseOK || ph.Transfer.MS != 40 || ph.TransferBytes != 24500 {
			t.Errorf("Transfer = %+v bytes=%d, want 40 ms / 24500", ph.Transfer, ph.TransferBytes)
		}
		if ph.RenderBlocking != "blocking" {
			t.Errorf("RenderBlocking = %q, want blocking", ph.RenderBlocking)
		}
		// Connect + TLS must equal connectEnd - connectStart (no double counting).
		if ph.Connect.MS+ph.TLS.MS != r.ConnectEnd-r.ConnectStart {
			t.Errorf("connect+tls = %v, want %v", ph.Connect.MS+ph.TLS.MS, r.ConnectEnd-r.ConnectStart)
		}
		line := formatResourcePhasesLine("r1 script", ph, true)
		want := "r1 script: dns 12 ms, connect 15 ms, tls 30 ms, ttfb 80 ms, transfer 40 ms (24.5 kB), render-blocking: blocking"
		if line != want {
			t.Errorf("line =\n%s\nwant:\n%s", line, want)
		}
	})

	t.Run("full tls overlap at connectStart", func(t *testing.T) {
		r := resourceTime{
			URL:                   "https://app.example/h3.js",
			DomainLookupStart:     10,
			DomainLookupEnd:       15,
			ConnectStart:          15,
			SecureConnectionStart: 15,
			ConnectEnd:            40,
			RequestStart:          40,
			ResponseStart:         60,
			ResponseEnd:           65,
			Status:                200,
			RenderBlockingStatus:  "non-blocking",
		}
		ph := computeResourcePhases(r, docOrigin)
		if ph.Connect.State != phaseOK || ph.Connect.MS != 0 || ph.TLS.State != phaseOK || ph.TLS.MS != 25 {
			t.Errorf("full overlap: connect=%+v tls=%+v", ph.Connect, ph.TLS)
		}
	})

	t.Run("connection reuse on https and plain http", func(t *testing.T) {
		httpsReused := resourceTime{
			URL:                  "https://app.example/api/data",
			Start:                500,
			FetchStart:           500,
			DomainLookupStart:    500,
			DomainLookupEnd:      500,
			ConnectStart:         500,
			ConnectEnd:           500,
			RequestStart:         502,
			ResponseStart:        542,
			ResponseEnd:          550,
			Duration:             50,
			TransferSize:         1200,
			RenderBlockingStatus: "non-blocking",
			Status:               200,
		}
		ph := computeResourcePhases(httpsReused, docOrigin)
		if !ph.Reused || ph.DNS.Reason != "reused" || ph.Connect.Reason != "reused" || ph.TLS.State != phaseOK || ph.TLS.Reason != "reused" {
			t.Errorf("https reused: %+v", ph)
		}
		if ph.TTFB.MS != 40 || ph.Transfer.MS != 8 {
			t.Errorf("https reused ttfb/transfer: %+v %+v", ph.TTFB, ph.Transfer)
		}

		httpReused := httpsReused
		httpReused.URL = "http://app.example/api/data"
		phHTTP := computeResourcePhases(httpReused, "http://app.example")
		if phHTTP.TLS.State != phaseNA || phHTTP.TLS.Reason != "plain HTTP" {
			t.Errorf("http reused TLS = %+v, want n/a (plain HTTP)", phHTTP.TLS)
		}
	})

	t.Run("cached resource with and without timestamps", func(t *testing.T) {
		withStamps := resourceTime{
			URL:                  "https://app.example/logo.png",
			Start:                200,
			FetchStart:           200,
			DomainLookupStart:    200,
			DomainLookupEnd:      200,
			ConnectStart:         200,
			ConnectEnd:           200,
			RequestStart:         200,
			ResponseStart:        202,
			ResponseEnd:          203,
			Duration:             3,
			TransferSize:         0,
			EncodedBodySize:      4096,
			DeliveryType:         "cache",
			Cached:               true,
			RenderBlockingStatus: "non-blocking",
			Status:               200,
		}
		ph := computeResourcePhases(withStamps, docOrigin)
		if !ph.Cached || ph.CrossOriginMasked {
			t.Fatalf("expected cached, not cross-origin masked: %+v", ph)
		}
		if ph.DNS.State != phaseNA || ph.Connect.State != phaseNA || ph.TLS.State != phaseNA {
			t.Errorf("cached network phases should be n/a: %+v", ph)
		}
		if ph.TTFB.State != phaseOK || ph.TTFB.MS != 2 || ph.TTFB.Reason != "cache" {
			t.Errorf("cached TTFB = %+v", ph.TTFB)
		}

		withoutStamps := resourceTime{
			URL:                  "https://app.example/mem.js",
			Start:                210,
			ResponseEnd:          211,
			Duration:             1,
			TransferSize:         0,
			EncodedBodySize:      2048, // indicates cache even without deliveryType
			RenderBlockingStatus: "non-blocking",
			Status:               200,
		}
		ph2 := computeResourcePhases(withoutStamps, docOrigin)
		if !ph2.Cached || ph2.CrossOriginMasked {
			t.Fatalf("expected encodedBodySize cache detection: %+v", ph2)
		}
		if line := formatResourcePhasesLine("r2 script", ph2, true); !strings.Contains(line, "n/a (cache)") {
			t.Errorf("cached line missing reason: %s", line)
		}
	})

	t.Run("masked cross-origin timing", func(t *testing.T) {
		r := resourceTime{
			URL:                  "https://cdn.other.example/hero.jpg",
			Start:                80,
			FetchStart:           80,
			ResponseEnd:          220,
			Duration:             140,
			Status:               0,
			CrossOrigin:          true,
			RenderBlockingStatus: "non-blocking",
		}
		ph := computeResourcePhases(r, docOrigin)
		if !ph.CrossOriginMasked || ph.Cached {
			t.Fatalf("expected cross-origin masked: %+v", ph)
		}
		for _, m := range []phaseMetric{ph.DNS, ph.Connect, ph.TLS, ph.TTFB, ph.Transfer} {
			if m.State != phaseUnavailable || m.Reason != "cross-origin timing masked" {
				t.Errorf("phase = %+v, want unavailable (cross-origin timing masked)", m)
			}
		}
		line := formatResourcePhasesLine("r3 img", ph, true)
		if !strings.Contains(line, "dns/connect/tls/ttfb/transfer unavailable (cross-origin timing masked), render-blocking: non-blocking") {
			t.Errorf("unexpected masked line: %s", line)
		}
	})

	t.Run("missing and invalid timestamp order entries", func(t *testing.T) {
		allMissing := resourceTime{
			URL:      "https://app.example/missing.json",
			Start:    50,
			Duration: 100,
			Status:   200,
		}
		ph := computeResourcePhases(allMissing, docOrigin)
		if ph.CrossOriginMasked || ph.DNS.State != phaseUnavailable || ph.DNS.Reason != "missing" || ph.RenderBlocking != "unavailable" {
			t.Errorf("all missing: %+v", ph)
		}

		partialMissing := resourceTime{
			URL:               "https://app.example/partial.json",
			DomainLookupStart: 10,
			DomainLookupEnd:   15,
			ConnectStart:      15,
			ConnectEnd:        25,
			// missing secureConnectionStart on https, requestStart, responseStart
			ResponseEnd: 90,
			Status:      200,
		}
		ph2 := computeResourcePhases(partialMissing, docOrigin)
		if ph2.DNS.State != phaseOK || ph2.Connect.State != phaseOK ||
			ph2.TLS.State != phaseUnavailable || ph2.TLS.Reason != "missing secureConnectionStart" ||
			ph2.TTFB.State != phaseUnavailable || ph2.Transfer.State != phaseUnavailable {
			t.Errorf("partial missing: %+v", ph2)
		}

		badOrder := resourceTime{
			URL:                   "https://app.example/bad.js",
			DomainLookupStart:     30,
			DomainLookupEnd:       20, // backwards
			ConnectStart:          40,
			SecureConnectionStart: 90, // past connectEnd
			ConnectEnd:            60,
			RequestStart:          100,
			ResponseStart:         80, // backwards
			ResponseEnd:           math.NaN(),
			Status:                200,
		}
		ph3 := computeResourcePhases(badOrder, docOrigin)
		if ph3.DNS.Reason != "invalid timestamp order" ||
			ph3.Connect.Reason != "invalid timestamp order" ||
			ph3.TLS.Reason != "invalid timestamp order" ||
			ph3.TTFB.Reason != "invalid timestamp order" ||
			ph3.Transfer.Reason != "missing" {
			t.Errorf("bad order: %+v", ph3)
		}
	})

	t.Run("late start with queueing gap", func(t *testing.T) {
		r := resourceTime{
			URL:               "http://app.example/lazy.json",
			Start:             15000,
			FetchStart:        15080, // 80 ms redirect/queueing gap
			DomainLookupStart: 15100,
			DomainLookupEnd:   15105, // 5 ms
			ConnectStart:      15105,
			ConnectEnd:        15115, // 10 ms
			RequestStart:      15120,
			ResponseStart:     15220, // 100 ms
			ResponseEnd:       15230, // 10 ms
			Duration:          230,   // > 5+10+100+10 = 125 because of queueing
			TransferSize:      500,
			Status:            200,
		}
		ph := computeResourcePhases(r, "http://app.example")
		if ph.DNS.MS != 5 || ph.Connect.MS != 10 || ph.TTFB.MS != 100 || ph.Transfer.MS != 10 {
			t.Errorf("late start phases wrong: %+v", ph)
		}
	})
}

func TestPerformanceLayoutShiftWindows(t *testing.T) {
	// Window 1: 100ms (0.05) + 500ms (0.08) + 1200ms (0.04) = 0.17 (gaps 400ms, 700ms <= 1000ms; span 1100ms <= 5000ms).
	// Gap 1300ms (> 1000ms) -> Window 2: 2500ms (0.12) + 3400ms (0.11) + 4300ms (0.06) + 5200ms (0.05) + 6100ms (0.04) + 7000ms (0.03) = 0.41 (span 4500ms <= 5000ms).
	// Next shift at 7600ms: gap 600ms <= 1000ms, BUT span 7600-2500 = 5100ms > 5000ms -> Window 3: 7600ms (0.20).
	// Recent-input shift at 300ms (0.90) must be ignored.
	entries := []layoutShiftEntry{
		{Start: 7600, Value: 0.20}, // intentionally out of order
		{Start: 100, Value: 0.05},
		{Start: 300, Value: 0.90, HadRecentInput: true},
		{Start: 500, Value: 0.08},
		{Start: 1200, Value: 0.04},
		{Start: 2500, Value: 0.12},
		{Start: 3400, Value: 0.11},
		{Start: 4300, Value: 0.06},
		{Start: 5200, Value: 0.05},
		{Start: 6100, Value: 0.04},
		{Start: 7000, Value: 0.03},
		{Start: -5, Value: 0.50}, // invalid start ignored
		{Start: 8000, Value: math.NaN()},
	}
	cls := computeCLS(entries)
	if cls.ShiftCount != 10 {
		t.Errorf("ShiftCount = %d, want 10", cls.ShiftCount)
	}
	if cls.IgnoredRecent != 1 {
		t.Errorf("IgnoredRecent = %d, want 1", cls.IgnoredRecent)
	}
	if cls.WindowCount != 3 {
		t.Errorf("WindowCount = %d, want 3", cls.WindowCount)
	}
	if math.Abs(cls.Score-0.41) > 1e-9 {
		t.Errorf("Score = %.6f, want 0.41", cls.Score)
	}
	if cls.WorstWindow == nil || cls.WorstWindow.Start != 2500 || cls.WorstWindow.End != 7000 || cls.WorstWindow.Count != 6 {
		t.Errorf("WorstWindow = %+v", cls.WorstWindow)
	}
}

func TestPerformanceInteractionGroupingAndINP(t *testing.T) {
	t.Run("groups by interactionId and ignores non-interactions", func(t *testing.T) {
		events := []eventTimingEntry{
			// Non-interaction hover event must be ignored even with huge duration.
			{Name: "mouseover", Start: 10, Duration: 999, InteractionID: 0},
			// Interaction 10: pointerdown (40ms), pointerup (180ms), click (160ms) -> grouped as 180ms.
			{Name: "pointerdown", Start: 100, ProcessingStart: 105, ProcessingEnd: 120, Duration: 40, InteractionID: 10},
			{Name: "pointerup", Start: 110, ProcessingStart: 120, ProcessingEnd: 270, Duration: 180, InteractionID: 10},
			{Name: "click", Start: 112, ProcessingStart: 120, ProcessingEnd: 260, Duration: 160, InteractionID: 10},
			// Interaction 20: keydown (120ms), keyup (32ms) -> grouped as 120ms.
			{Name: "keydown", Start: 500, ProcessingStart: 510, ProcessingEnd: 610, Duration: 120, InteractionID: 20},
			{Name: "keyup", Start: 520, ProcessingStart: 525, ProcessingEnd: 540, Duration: 32, InteractionID: 20},
		}
		// first-input duplicates interaction 10; must not create a 3rd interaction.
		fi := &eventTimingEntry{Name: "pointerdown", Start: 100, ProcessingStart: 105, ProcessingEnd: 120, Duration: 40, InteractionID: 10}
		inp := computeINP(events, fi, 5, false, false)
		if inp.ObservedCount != 2 || inp.TotalInteractions != 5 {
			t.Fatalf("counts: observed=%d total=%d", inp.ObservedCount, inp.TotalInteractions)
		}
		if inp.Selected == nil || inp.Selected.InteractionID != 10 || inp.Selected.Duration != 180 || inp.Selected.Name != "pointerup" {
			t.Fatalf("selected = %+v, want interaction 10 pointerup 180 ms", inp.Selected)
		}
		if !inp.Selected.HasBreakdown || inp.Selected.InputDelay != 10 || inp.Selected.ProcessingTime != 150 || inp.Selected.PresentationDelay != 20 {
			t.Errorf("breakdown = %+v, want input 10 processing 150 presentation 20", inp.Selected)
		}
		if !inp.Partial || !strings.Contains(inp.PartialReason, "2 of 5") {
			t.Errorf("expected partial reason for 2 of 5 interactions: %+v", inp)
		}
	})

	t.Run("p98 selects second worst at 50+ interactions", func(t *testing.T) {
		events := make([]eventTimingEntry, 0, 55)
		for i := range 55 {
			dur := 50.0
			switch i {
			case 0:
				dur = 500.0
			case 1:
				dur = 340.0
			case 2:
				dur = 200.0
			}
			events = append(events, eventTimingEntry{
				Name:          "click",
				Start:         float64(100 + i*20),
				Duration:      dur,
				InteractionID: int64(i + 1),
			})
		}
		inp := computeINP(events, nil, 55, false, false)
		if inp.Selected == nil || inp.Worst == nil {
			t.Fatal("missing selected/worst")
		}
		if inp.INPMS != 340 || inp.Worst.Duration != 500 {
			t.Errorf("p98 INP = %.0f worst = %.0f, want 340 / 500", inp.INPMS, inp.Worst.Duration)
		}
	})

	t.Run("first-input fallback when event buffer omits fast click", func(t *testing.T) {
		fi := &eventTimingEntry{Name: "click", Start: 200, ProcessingStart: 204, ProcessingEnd: 218, Duration: 24, InteractionID: 7}
		inp := computeINP(nil, fi, 1, false, false)
		if inp.Selected == nil || inp.INPMS != 24 || !inp.UsedFirstInput || inp.Partial {
			t.Errorf("first-input fallback: %+v", inp)
		}
	})
}

func TestPerformanceLongTasksAndJSHeap(t *testing.T) {
	// Neither LoAF nor live longtask observed -> unavailable with clear reason.
	unavail := computeLongTasks(&perfMetrics{})
	if !unavail.Unavailable || !strings.Contains(unavail.UnavailableNote, "observe_ms") {
		t.Errorf("unavailable long tasks = %+v", unavail)
	}

	// Buffered LoAF when observe_ms == 0.
	loaf := computeLongTasks(&perfMetrics{
		LoAFSupported: true,
		LoAFs: []longTaskEntry{
			{Start: 100, Duration: 130, BlockingDuration: 80},
			{Start: 400, Duration: 90, BlockingDuration: 0}, // a long frame can have zero blocking
		},
	})
	if loaf.Unavailable || loaf.Count != 2 || loaf.MaxMS != 130 || loaf.TotalBlockingMS != 80 || !strings.Contains(loaf.Source, "long-animation-frame") {
		t.Errorf("LoAF summary = %+v", loaf)
	}

	// Live longtask takes precedence when observed with entries.
	live := computeLongTasks(&perfMetrics{
		ObserveMS:        300,
		LongTaskObserved: true,
		LongTasks:        []longTaskEntry{{Start: 200, Duration: 160}},
		LoAFSupported:    true,
		LoAFs:            []longTaskEntry{{Start: 50, Duration: 80, BlockingDuration: 30}},
	})
	if live.Unavailable || live.Count != 1 || live.MaxMS != 160 || live.TotalBlockingMS != 110 || !strings.Contains(live.Source, "longtask") {
		t.Errorf("live longtask summary = %+v", live)
	}
}

// TestPerformanceReportPhaseOrderAndRegression verifies the extended
// performance output format, phase ordering, unavailable reasons, extra
// render-blocking coverage, byte limits, and secret scrubbing.
func TestPerformanceReportPhaseOrderAndRegression(t *testing.T) {
	const secret = "PerfSecretToken42"
	sc := scrub.New([]string{secret}).String

	o := observation{
		Origin:    10000,
		DocOrigin: "https://shop.example",
		Available: true,
		Nav:       []float64{18, 120, 280},
		Paints: []paintTime{
			{Name: "first-paint", Start: 40},
			{Name: "first-contentful-paint", Start: 65},
		},
		Resources: []resourceTime{
			{
				ID: 1, Kind: "fetch", Start: 20, Duration: 300, Status: 200,
				URL:               "https://shop.example/api/items/" + secret + "?token=" + secret,
				DomainLookupStart: 22, DomainLookupEnd: 30,
				ConnectStart: 30, SecureConnectionStart: 45, ConnectEnd: 70,
				RequestStart: 72, ResponseStart: 272, ResponseEnd: 320,
				TransferSize: 12500, RenderBlockingStatus: "non-blocking",
			},
			{
				ID: 2, Kind: "img", Start: 50, Duration: 220, Status: 0,
				URL: "https://cdn.other.example/hero.png", CrossOrigin: true,
				FetchStart: 50, ResponseEnd: 270, RenderBlockingStatus: "non-blocking",
			},
			{
				ID: 3, Kind: "script", Start: 80, Duration: 180, Status: 200,
				URL:               "https://shop.example/reused.js",
				DomainLookupStart: 80, DomainLookupEnd: 80,
				ConnectStart: 80, ConnectEnd: 80,
				RequestStart: 85, ResponseStart: 245, ResponseEnd: 260,
				TransferSize: 4200, RenderBlockingStatus: "non-blocking",
			},
			{
				ID: 4, Kind: "script", Start: 90, Duration: 150, Status: 200,
				URL: "https://shop.example/cached.js", Cached: true, DeliveryType: "cache",
				RequestStart: 90, ResponseStart: 92, ResponseEnd: 94,
				EncodedBodySize: 2048, RenderBlockingStatus: "non-blocking",
			},
			{
				ID: 5, Kind: "fetch", Start: 100, Duration: 140, Status: 200,
				URL: "https://shop.example/missing-stamps",
			},
			// 6th resource (not in top 5 slowest), but render-blocking: must still appear in Resource phases.
			{
				ID: 6, Kind: "link", Start: 12, Duration: 55, Status: 200,
				URL:               "https://shop.example/app.css",
				DomainLookupStart: 12, DomainLookupEnd: 12,
				ConnectStart: 12, ConnectEnd: 12,
				RequestStart: 15, ResponseStart: 60, ResponseEnd: 67,
				TransferSize: 3100, RenderBlockingStatus: "blocking",
			},
		},
		Perf: &perfMetrics{
			ObserveMS:    250,
			WindowStart:  1000,
			WindowEnd:    1250,
			DocElapsedMS: 1250,
			NavTiming: &resourceTime{
				URL:               "https://shop.example/checkout",
				DomainLookupStart: 1, DomainLookupEnd: 4,
				ConnectStart: 4, SecureConnectionStart: 9, ConnectEnd: 14,
				RequestStart: 14, ResponseStart: 18, ResponseEnd: 24,
				TransferSize: 5400, Status: 200,
			},
			LCPSupported: true,
			LCP:          &lcpEntry{Start: 190, Size: 42000, URL: "https://shop.example/banner/" + secret + ".jpg"},
			CLSSupported: true,
			Shifts: []layoutShiftEntry{
				{Start: 120, Value: 0.12},
				{Start: 350, Value: 0.08},
				{Start: 400, Value: 0.50, HadRecentInput: true},
			},
			EventSupported:   true,
			FISupported:      true,
			InteractionCount: 2,
			Events: []eventTimingEntry{
				{Name: "pointerdown", Start: 420, ProcessingStart: 425, ProcessingEnd: 450, Duration: 40, InteractionID: 1},
				{Name: "click", Start: 422, ProcessingStart: 430, ProcessingEnd: 550, Duration: 148, InteractionID: 1},
			},
			LoAFSupported: true,
			LoAFs:         []longTaskEntry{{Start: 425, Duration: 135, BlockingDuration: 85}},
			Memory:        &jsHeapMemory{Used: 15_000_000, Total: 22_000_000, Limit: 4_294_000_000},
		},
	}

	out := o.reportWith("performance", sc)
	if len(out) > maxDiagnosticBytes {
		t.Fatalf("performance report exceeded cap: %d > %d\n%s", len(out), maxDiagnosticBytes, out)
	}
	if strings.Count(out, "#") != 5 {
		t.Errorf("want exactly 5 '#' resource markers, got %d:\n%s", strings.Count(out, "#"), out)
	}
	if strings.Contains(out, secret) || strings.Contains(out, "token=") {
		t.Errorf("secret leaked in performance report:\n%s", out)
	}

	for _, want := range []string{
		"Observation window: buffered document history + 250 ms live window",
		"Units: ms, bytes (B/kB/MB), CLS unitless.",
		"Limitations:",
		"navigation phases: dns 3 ms, connect 5 ms, tls 5 ms, ttfb 4 ms, transfer 6 ms (5.4 kB)",
		"LCP: 190 ms (partial until first input or unload, 42000 px^2, [URL withheld])",
		"CLS: 0.200 (2 shifts in 1 windows, 1 recent-input ignored)",
		"INP: 148 ms (1 observed of 2 interactions, partial: 1 of 2 interactions met buffered threshold; click 148 ms [input 8, processing 120, presentation 20 ms])",
		"long tasks (long-animation-frame, buffered): 1 (max 135 ms, blocking 85 ms; live longtask requires observe_ms)",
		"JS heap: 15.0 MB used / 22.0 MB total / 4294.0 MB limit (quantized snapshot)",
		"Render-blocking resources: 1 blocking, 4 non-blocking, 1 unavailable",
		"r1 fetch: dns 8 ms, connect 15 ms, tls 25 ms, ttfb 200 ms, transfer 48 ms (12.5 kB), render-blocking: non-blocking",
		"r2 img: dns/connect/tls/ttfb/transfer unavailable (cross-origin timing masked), render-blocking: non-blocking",
		"r3 script: dns 0 ms (reused), connect 0 ms (reused), tls 0 ms (reused), ttfb 160 ms, transfer 15 ms (4.2 kB), render-blocking: non-blocking",
		"r4 script: dns n/a (cache), connect n/a (cache), tls n/a (cache), ttfb 2 ms (cache), transfer 2 ms (cache), render-blocking: non-blocking",
		"r5 fetch: dns/connect/tls/ttfb/transfer unavailable (missing), render-blocking: unavailable",
		"r6 link: dns 0 ms (reused), connect 0 ms (reused), tls 0 ms (reused), ttfb 45 ms, transfer 7 ms (3.1 kB), render-blocking: blocking",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report missing %q:\n%s", want, out)
		}
	}

	// Assert canonical phase order on every resource phase line.
	for line := range strings.SplitSeq(out, "\n") {
		if !strings.HasPrefix(line, "r") || !strings.Contains(line, ": ") || !strings.Contains(line, "render-blocking:") {
			continue
		}
		tokens := []string{"dns", "connect", "tls", "ttfb", "transfer", "render-blocking:"}
		pos := 0
		for _, tok := range tokens {
			i := strings.Index(line[pos:], tok)
			if i < 0 {
				t.Errorf("phase %q missing or out of order in %q", tok, line)
				break
			}
			pos += i + len(tok)
		}
	}
}

func TestPerformanceUnavailableResponsivenessReasons(t *testing.T) {
	o := observation{
		Origin:    10000,
		Available: true,
		Perf: &perfMetrics{
			CutoffActive:     true,
			LCPSupported:     true,
			CLSSupported:     false,
			EventSupported:   true,
			InteractionCount: 4,
			// No LCP, no events, no longtask/LoAF, no memory.
		},
	}
	out := o.report("performance")
	for _, want := range []string{
		"Partial: entries before cutoff filtered.",
		"LCP: unavailable (none observed after cutoff)",
		"CLS: unavailable (layout-shift unsupported)",
		"INP: unavailable (4 interactions recorded, none met 104 ms buffered threshold; pass observe_ms > 0)",
		"long tasks: unavailable (longtask is not buffered; pass observe_ms > 0)",
		"JS heap: unavailable (performance.memory not exposed)",
		"Resource phases: none (no completed resources)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
}

func TestPerformanceEndToEndGateValidationAndObservers(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.fb.addTab("https://app.example/dashboard", loginPage(), true)

	// Invalid observe_ms rejected before mode/DevTools checks or CDP dials.
	for _, bad := range []int{-1, -100, MaxPerformanceObserveMS + 1} {
		if _, err := f.tools.Performance(ctx, f.session(), f.who, PerformanceIn{ObserveMS: bad}); !isStatus(err, http.StatusBadRequest) {
			t.Errorf("observe_ms %d: got %v, want 400", bad, err)
		}
	}
	// Disabled DevTools refuses with 403 without dialing.
	if _, err := f.tools.Performance(ctx, f.session(), f.who, PerformanceIn{}); !isStatus(err, http.StatusForbidden) {
		t.Fatalf("disabled devtools: %v", err)
	}
	// Visual mode refuses with 409 without dialing.
	visual, _, err := f.m.Start(ctx, "shot", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.tools.Performance(ctx, visual, f.who, PerformanceIn{}); !isStatus(err, http.StatusConflict) {
		t.Fatalf("visual mode: %v", err)
	}
	if f.fb.Dials() != 0 {
		t.Fatalf("refused performance calls dialed browser %d times", f.fb.Dials())
	}

	// Enable DevTools and test human-control refusal.
	p, err := f.m.Profiles().Get(ctx, "web")
	if err != nil {
		t.Fatal(err)
	}
	p.DevTools = true
	if _, err := f.m.Profiles().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := f.m.TakeControl(f.sess.ID, "person"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.tools.Performance(ctx, f.session(), f.who, PerformanceIn{}); !isStatus(err, http.StatusConflict) {
		t.Fatalf("human control: %v", err)
	}
	f.m.ReleaseControl(f.sess.ID)

	// Verify isolated-world collector cleans up all observers in finally and
	// never passes buffered:true to longtask.
	compactJS := strings.Join(strings.Fields(readPerformance), " ")
	if !strings.Contains(compactJS, "}finally{ for(const item of observers){try{item.obs.disconnect()}catch{}} }") {
		t.Fatalf("readPerformance missing finally observer disconnect cleanup: %s", compactJS)
	}
	if strings.Contains(readPerformance, `type:"longtask",buffered:true`) {
		t.Fatal("readPerformance must not pass buffered:true to longtask")
	}

	const secret = "PerfVaultSecret77"
	if err := f.m.RegisterSecret(f.sess.ID, secret); err != nil {
		t.Fatal(err)
	}

	origin := float64(time.Now().Add(time.Second).UnixMilli())
	var lastExpr string
	f.fb.eval = func(_ *ftab, expr string) (any, error) {
		lastExpr = expr
		return map[string]any{
			"origin":    origin,
			"docOrigin": "https://app.example",
			"available": true,
			"limited":   false,
			"nav":       []float64{10, 50, 120},
			"paints":    []map[string]any{{"name": "first-paint", "start": 25}, {"name": "first-contentful-paint", "start": 40}},
			"resources": []map[string]any{
				{
					"id": 1, "start": 20, "duration": 100, "status": 200, "kind": "script",
					"url":               "https://app.example/s/" + secret + ".js",
					"domainLookupStart": 20, "domainLookupEnd": 25,
					"connectStart": 25, "secureConnectionStart": 35, "connectEnd": 55,
					"requestStart": 55, "responseStart": 105, "responseEnd": 120,
					"transferSize": 4000, "renderBlockingStatus": "blocking",
				},
			},
			"perf": map[string]any{
				"observeMS":        250,
				"windowStart":      500,
				"windowEnd":        750,
				"docElapsedMS":     750,
				"lcpSupported":     true,
				"lcp":              map[string]any{"start": 95, "size": 12000},
				"clsSupported":     true,
				"shifts":           []map[string]any{{"start": 60, "value": 0.15}},
				"eventSupported":   true,
				"events":           []map[string]any{{"name": "click", "start": 200, "processingStart": 205, "processingEnd": 315, "duration": 130, "interactionId": 1}},
				"interactionCount": 1,
				"longTaskObserved": true,
				"longTasks":        []map[string]any{{"start": 205, "duration": 110}},
				"memory":           map[string]any{"used": 10000000, "total": 20000000, "limit": 4000000000},
			},
		}, nil
	}

	out, err := f.tools.Performance(ctx, f.session(), f.who, PerformanceIn{ObserveMS: 250})
	if err != nil {
		t.Fatal(err)
	}
	f.closedAfter()

	if !strings.HasSuffix(lastExpr, ",250)") {
		t.Errorf("readPerformance did not receive observe_ms 250: %q", lastExpr[max(0, len(lastExpr)-30):])
	}
	if !strings.HasPrefix(out, "<untrusted-content-") {
		t.Errorf("output not fenced:\n%s", out)
	}
	if strings.Contains(out, secret) {
		t.Errorf("secret leaked:\n%s", out)
	}
	for _, want := range []string{
		"Human control or reconnection occurred",
		"Observation window: buffered document history + 250 ms live window",
		"LCP: 95 ms",
		"CLS: 0.150",
		"INP: 130 ms",
		"long tasks (longtask, live window): 1 (max 110 ms, blocking 60 ms, partial)",
		"JS heap: 10.0 MB used / 20.0 MB total / 4000.0 MB limit",
		"r1 script: dns 5 ms, connect 10 ms, tls 20 ms, ttfb 50 ms, transfer 15 ms (4.0 kB), render-blocking: blocking",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	// No generic CDP expansion: only toolsAllowList methods, never any .enable.
	checkSent(t, f.fb)
	for _, forbidden := range []string{"Runtime.enable", "Network.enable", "Performance.enable"} {
		if slices.Contains(f.fb.Methods(), forbidden) {
			t.Errorf("performance sent forbidden method %s: %v", forbidden, f.fb.Methods())
		}
	}

	// Mid-call DevTools disable fails closed with 409.
	f.fb.eval = func(_ *ftab, _ string) (any, error) {
		prof, err := f.m.Profiles().Get(ctx, "web")
		if err == nil {
			prof.DevTools = false
			_, _ = f.m.Profiles().Update(ctx, prof)
		}
		return map[string]any{"origin": origin, "available": true}, nil
	}
	if _, err := f.tools.Performance(ctx, f.session(), f.who, PerformanceIn{}); !isStatus(err, http.StatusConflict) {
		t.Errorf("mid-call devtools disable: got %v, want 409", err)
	}
	f.closedAfter()
}
