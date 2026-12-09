//go:build docker

// The credential fill's phase 0 (images/chromium/ANTI-BOT.md, "Credential
// fill: phase 0"): whether BrowserPier can tell, before it types a
// credential, that the page has the keyboard, without anything a page
// could take for automation. Run with -v: each step logs what it measured.
package chromium

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/Oni-giri/browser-pier/internal/browsertest"
	"github.com/Oni-giri/browser-pier/internal/cdp"
	"github.com/Oni-giri/browser-pier/internal/fillcheck"
)

// TestFillCheckVisual runs the phase 0 checks in one Visual-mode browser.
func TestFillCheckVisual(t *testing.T) {
	image := testImage(t)
	host := browsertest.SiteHost(t)
	det := browsertest.NewDetector(t, host)
	site := newFillSite(t, host)
	b := startBrowserWith(t, image, newVolume(t), browserOptions{
		env:  []string{"BROWSERPIER_MODE=visual"},
		args: site.secureOriginPolicy(t),
	})
	sock := filepath.Join(b.sockDir, "control.sock")

	t.Run("detector", func(t *testing.T) { detectorAndChecker(t, b, sock, det) })
	t.Run("focus", func(t *testing.T) { focusCases(t, b, sock, site) })
	t.Run("tabs", func(t *testing.T) { visibleTabsVisual(t, b, sock, site) })
	t.Run("xdotool", func(t *testing.T) { xdotoolFromStdin(t, b, det) })
	t.Run("secret", func(t *testing.T) { secretEndpoint(t, b, browsertest.NewDetector(t, host)) })
}

// detectorAndChecker: the CDP detector sees nothing while the checker
// reads its page 20 times, and catches a Playwright-like client on the
// same page right after, so its silence means something.
func detectorAndChecker(t *testing.T, b *browser, sock string, det *browsertest.Detector) {
	open(t, b, det.CDPURL())
	det.ResetCDP()
	det.WaitCDPTicks(t, 50)
	if k := det.CDPKinds(); len(k) > 0 {
		t.Fatalf("with nothing attached, the detector saw %v", k)
	}

	det.ResetCDP()
	start := time.Now()
	for i := range 20 {
		pages, err := fillcheck.Read(ctx(t, 10), sock)
		if err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
		p, err := fillcheck.Keyboard(pages)
		if err != nil || p.DocURL != det.CDPURL() || !p.Active.Editable || p.Active.Autocomplete != "username" {
			t.Fatalf("read %d: keyboard %+v %v in %+v", i, p, err, pages)
		}
	}
	took := time.Since(start)
	before, _ := det.CDPTicks()
	det.WaitCDPTicks(t, before+25) // checks after the last read, too
	m, w := det.CDPTicks()
	t.Logf("checker: 20 reads in %v (%v each); the detector ran %d checks on its main thread and %d in its worker meanwhile, and saw %v",
		took.Round(time.Millisecond), (took / 20).Round(time.Millisecond), m, w, det.CDPKinds())
	if k := det.CDPKinds(); len(k) > 0 {
		t.Errorf("the checker was detected: %v (%v)", k, det.CDPHits())
	}
	if a := attachedPages(t, sock); len(a) > 0 {
		t.Errorf("after the checker, attached to %v", a)
	}

	// The 20 reads above take less time than one 20 ms check: most checks
	// fall between them. So also read back to back for 3 s, attached most
	// of the time, for checks that run while a session is attached.
	det.ResetCDP()
	reads := 0
	for start := time.Now(); time.Since(start) < 3*time.Second; reads++ {
		rctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, err := fillcheck.Read(rctx, sock)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
	}
	m, w = det.CDPTicks()
	det.WaitCDPTicks(t, m+25) // and the report batch after the last read
	t.Logf("checker: %d reads back to back in 3 s; the detector ran %d checks on its main thread and %d in its worker meanwhile, and saw %v", reads, m, w, det.CDPKinds())
	if k := det.CDPKinds(); len(k) > 0 {
		t.Errorf("reading back to back, the checker was detected: %v (%v)", k, det.CDPHits())
	}
	if a := attachedPages(t, sock); len(a) > 0 {
		t.Errorf("after reading back to back, attached to %v", a)
	}

	// Positive controls: Runtime and Page enabled on the page, then on
	// its worker as well.
	for _, workers := range []bool{false, true} {
		time.Sleep(time.Second) // reports from before come in
		det.ResetCDP()
		func() {
			detach := browsertest.AttachLikePlaywright(t, b.http, "/cdp", workers)
			defer detach()
			det.WaitCDPTicks(t, 25)
		}()
		got := det.CDPKinds()
		t.Logf("Playwright-like client (workers %t): the detector saw %v: %v", workers, got, det.CDPHits())
		if !slices.Contains(got, "prepare-stack@main") {
			t.Errorf("Runtime.enable on the page wasn't detected on the main thread: %v", got)
		}
		if workers != slices.Contains(got, "prepare-stack@worker") {
			t.Errorf("worker attached %t, but the worker saw %v", workers, got)
		}
	}
	time.Sleep(time.Second) // reports from before the detach come in
	det.ResetCDP()
	det.WaitCDPTicks(t, 50)
	if k := det.CDPKinds(); len(k) > 0 {
		t.Errorf("after the client detached, the detector still saw %v", k)
	}
	if a := attachedPages(t, sock); len(a) > 0 {
		t.Errorf("after the positive control, attached to %v", a)
	}
}

// focusCases: in each of the five cases where the keyboard may not be
// the page's, what X shows, what the checker reads, and where keys
// actually go. The checker must say a page has the keyboard exactly when
// typed text reaches it.
func focusCases(t *testing.T, b *browser, sock string, site *fillSite) {
	open(t, b, site.URL+"/field?tag=main")
	main := site.wait(t, "main", func(s fieldState) bool { return s.Focused })
	click := func(x, y int) {
		b.input(t, "/input/click", fmt.Sprintf(`{"x": %d, "y": %d, "pace": "instant"}`, x, y))
	}
	key := func(keys string) { b.input(t, "/input/key", fmt.Sprintf(`{"keys": %q, "pace": "instant"}`, keys)) }
	refocus := func() {
		click(640, main.Top+100)
		site.wait(t, "main", func(s fieldState) bool { return s.Focused })
	}
	baseline := xLook(t, b)
	t.Logf("baseline: X %s", baseline)

	n := 0
	check := func(name string, wantPage string) {
		t.Helper()
		x := xLook(t, b)
		pages, err := fillcheck.Read(ctx(t, 10), sock)
		if err != nil {
			t.Fatal(err)
		}
		kb, kerr := fillcheck.Keyboard(pages)
		n++
		marker := fmt.Sprintf("zq%d", n)
		b.input(t, "/input/type", fmt.Sprintf(`{"text": %q, "pace": "instant"}`, marker))
		time.Sleep(600 * time.Millisecond)
		landed, inField := site.landed(marker)
		t.Logf("%s: X %s; X same as baseline %t", name, x, x.sameAs(baseline))
		for _, p := range pages {
			t.Logf("%s:   page %s doc %s visible %t focused %t active %+v %s", name, p.URL, p.DocURL, p.Visible, p.Focused, p.Active, p.Err)
		}
		t.Logf("%s: checker says %q (%v), field %t; typed %q reached page %q, its field %t", name, tagOf(kb.URL), kerr, kb.Active.Editable, marker, landed, inField)
		if tagOf(kb.URL) != landed {
			t.Errorf("%s: the checker says the keyboard is %q's, but the keys went to %q", name, tagOf(kb.URL), landed)
		}
		if wantPage == "" && !errors.Is(kerr, fillcheck.ErrNoKeyboard) {
			t.Errorf("%s: the checker says %v, want %v", name, kerr, fillcheck.ErrNoKeyboard)
		}
		if wantPage != "" && kerr != nil {
			t.Errorf("%s: the checker says %v, want %q", name, kerr, wantPage)
		}
		if kerr == nil && kb.Active.Editable != inField {
			t.Errorf("%s: the checker says the focused element is a text field %t, but the keys reached the field %t", name, kb.Active.Editable, inField)
		}
		if landed != wantPage {
			t.Errorf("%s: keys went to %q, want %q", name, landed, wantPage)
		}
	}

	// What takes the keyboard from the page makes it report losing focus.
	unfocused := func() { site.wait(t, "main", func(s fieldState) bool { return !s.Focused }) }

	check("page focused", "main")

	key("ctrl+l")
	unfocused()
	check("1 address bar (ctrl+l)", "")
	key("Escape")
	key("Escape")
	refocus()

	key("ctrl+l")
	unfocused()
	b.input(t, "/input/type", fmt.Sprintf(`{"text": %q, "pace": "instant"}`, strings.SplitN(strings.TrimPrefix(site.URL, "http://"), ".", 2)[0]))
	time.Sleep(500 * time.Millisecond) // the suggestions show
	check("2 address bar suggestions", "")
	key("Escape")
	key("Escape")
	refocus()

	click(640, main.Top+230) // #perm
	site.waitEvent(t, "asking")
	unfocused() // the prompt shows
	check("3 permission prompt", "")
	key("Escape")
	site.waitEvent(t, "notification default")
	refocus()

	open(t, b, site.URL+"/auth")
	signInDialog(t, sock)
	check("4 HTTP sign-in dialog", "")
	// Where the keys went: the dialog's Username field. Send it.
	key("Tab")
	b.input(t, "/input/type", `{"text": "pw", "pace": "instant"}`)
	key("Return")
	deadline := time.Now().Add(10 * time.Second)
	for site.basicAuth() == "" && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("4 HTTP sign-in dialog: the site received Basic credentials %q", site.basicAuth())
	if want := fmt.Sprintf("zq%d:pw", n); site.basicAuth() != want {
		t.Errorf("the dialog sent %q, want %q: the keys didn't go to the dialog", site.basicAuth(), want)
	}

	site.forget("main")
	open(t, b, site.URL+"/field?tag=main")
	main = site.wait(t, "main", func(s fieldState) bool { return s.Focused })
	site.forget("popup")
	click(640, main.Top+290) // #pop
	site.wait(t, "popup", func(s fieldState) bool { return s.Focused })
	check("5 window.open pop-up", "popup")
	if x := xLook(t, b); x.FocusRole != "pop-up" {
		t.Errorf("with the pop-up open, X focus is on a %q window", x.FocusRole)
	}
	key("ctrl+w")
	site.wait(t, "main", func(s fieldState) bool { return s.Focused })
	t.Logf("pop-up closed: X %s; the opener reports %+v", xLook(t, b), site.state("main"))
	// The opener gets the keyboard back, on the button that opened the
	// pop-up, not on its text field.
	check("pop-up closed", "main")
}

// visibleTabsVisual: with two tabs, then a pop-up, whether
// document.visibilityState === "visible" picks the tab that gets keys.
func visibleTabsVisual(t *testing.T, b *browser, sock string, site *fillSite) {
	key := func(keys string) { b.input(t, "/input/key", fmt.Sprintf(`{"keys": %q, "pace": "instant"}`, keys)) }
	open(t, b, site.URL+"/field?tag=tab1")
	tab1 := site.wait(t, "tab1", func(s fieldState) bool { return s.Focused })
	key("ctrl+t")
	site.wait(t, "tab1", func(s fieldState) bool { return !s.Visible })
	open(t, b, site.URL+"/field?tag=tab2")
	site.wait(t, "tab2", func(s fieldState) bool { return s.Focused })
	n := 0
	state := func(name, want string) {
		t.Helper()
		pages, err := fillcheck.Read(ctx(t, 10), sock)
		if err != nil {
			t.Fatal(err)
		}
		var visible []string
		for _, p := range pages {
			if p.Visible {
				visible = append(visible, tagOf(p.URL))
			}
			t.Logf("%s:   %s visible %t focused %t", name, tagOf(p.URL), p.Visible, p.Focused)
		}
		n++
		marker := fmt.Sprintf("vt%d", n)
		b.input(t, "/input/type", fmt.Sprintf(`{"text": %q, "pace": "instant"}`, marker))
		time.Sleep(600 * time.Millisecond)
		got, inField := site.landed(marker)
		t.Logf("%s: visible %v; keys went to %q (its field %t)", name, visible, got, inField)
		if got != want {
			t.Errorf("%s: keys went to %q, want %q", name, got, want)
		}
		if len(visible) != 1 || visible[0] != got {
			t.Errorf("%s: visible %v doesn't single out %q, which gets the keys", name, visible, got)
		}
	}
	state("two tabs, the second in front", "tab2")
	key("ctrl+Page_Up")
	site.wait(t, "tab1", func(s fieldState) bool { return s.Focused })
	state("two tabs, the first in front", "tab1")
	site.forget("popup")
	b.input(t, "/input/click", fmt.Sprintf(`{"x": 640, "y": %d, "pace": "instant"}`, tab1.Top+290))
	site.wait(t, "popup", func(s fieldState) bool { return s.Focused })
	t.Logf("pop-up: X %s", xLook(t, b))
	state("a pop-up from the first tab", "popup")
	key("ctrl+w")
	site.wait(t, "tab1", func(s fieldState) bool { return s.Focused })
	t.Logf("pop-up closed: X %s; the opener reports %+v", xLook(t, b), site.state("tab1"))
	state("pop-up closed", "tab1")
}

// xdotoolFromStdin: what a fill would run to type a secret without it
// showing in any process's arguments, the locale it needs, and a newline
// typed as Return. This is xdotool alone, without the keys
// /input/secret binds first (secretEndpoint), so xdotool binds each
// non-ASCII character for its press alone, and Chromium, reading the
// change late, can drop one: the sample is short, and typed 150 ms apart
// to give Chromium time.
func xdotoolFromStdin(t *testing.T, b *browser, det *browsertest.Detector) {
	focusRecorder(t, b, det)
	typeStdin := func(text string, env ...string) error {
		args := []string{"exec", "-i"}
		for _, e := range env {
			args = append(args, "-e", e)
		}
		// 12 ms, /input/secret's, for ASCII; 150 ms with non-ASCII.
		delay := "12"
		if strings.IndexFunc(text, func(r rune) bool { return r > unicode.MaxASCII }) >= 0 {
			delay = "150"
		}
		args = append(args, b.name, "xdotool", "type", "--clearmodifiers", "--delay", delay, "--file", "-")
		cmd := exec.Command("docker", args...) //nolint:gosec // the test's own container
		cmd.Stdin = strings.NewReader(text)
		out, err := cmd.CombinedOutput()
		if len(out) > 0 {
			t.Logf("xdotool: %s", strings.TrimSpace(string(out)))
		}
		return err
	}
	clear := func() {
		b.input(t, "/input/key", `{"keys": "ctrl+a", "pace": "instant"}`)
		b.input(t, "/input/key", `{"keys": "BackSpace", "pace": "instant"}`)
		waitValue(t, det, "")
	}
	// Shifted ASCII symbols, a short non-ASCII sample, over 64
	// characters, no newline.
	secret := `Pa$$w0rd!@#%^&*()_+{}|:"<>?~` + "`" + `-=[]\;',./ é€Л 0123456789abcdefghijklmnopqrstuvwxyz`
	start := time.Now()
	if err := typeStdin(secret, "LC_ALL=C.UTF-8"); err != nil {
		t.Fatalf("xdotool type --file - with a UTF-8 locale: %v", err)
	}
	waitValue(t, det, secret)
	t.Logf("UTF-8 locale: %d characters typed exactly in %v", len([]rune(secret)), time.Since(start).Round(time.Millisecond))
	clear()

	// The container's own locale (none set, so C): xdotool stops at the
	// first non-ASCII character, having typed what came before it.
	err := typeStdin("abécd")
	time.Sleep(500 * time.Millisecond)
	t.Logf("no locale: exit %v, the field has %q", err, det.Value())
	if err == nil || det.Value() != "ab" {
		t.Errorf("without a UTF-8 locale: exit %v and %q typed, want a failure after %q", err, det.Value(), "ab")
	}
	clear()

	// A newline is typed as Return: a fill must never pass one on.
	if err := typeStdin("a\nb", "LC_ALL=C.UTF-8"); err != nil {
		t.Fatal(err)
	}
	waitValue(t, det, "a\nb")
	t.Log(`"a\nb" arrived as "a", Return, "b"`)
}

// focusRecorder opens the input recorder and clicks into its textarea.
func focusRecorder(t *testing.T, b *browser, det *browsertest.Detector) {
	t.Helper()
	det.ResetEvents()
	open(t, b, det.InputURL())
	// The open action returns before the page loads: click the textarea
	// until the page itself sees the click.
	clicked := func(ev []browsertest.InputEvent) bool {
		return slices.ContainsFunc(ev, func(e browsertest.InputEvent) bool { return e.Type == "mousedown" && e.Target == "text" })
	}
	for i := 0; !clicked(det.Events()); i++ {
		if i == 20 {
			t.Fatal("the input recorder never saw a click on its textarea")
		}
		b.input(t, "/input/click", `{"x": 640, "y": 200, "pace": "instant"}`)
		time.Sleep(500 * time.Millisecond)
	}
}

// secretEndpoint: the entrypoint's POST /input/secret replaces what the
// focused field holds with the value, exactly, non-ASCII included: 13
// characters the keyboard map lacks, which the image's 13 spare keys
// take at once, and 15, typed in two stretches. It refuses a value with
// a line break before typing anything.
func secretEndpoint(t *testing.T, b *browser, det *browsertest.Detector) {
	focusRecorder(t, b, det)
	b.input(t, "/input/type", `{"text": "left over", "pace": "instant"}`)
	waitValue(t, det, "left over")
	const last = "éüßñ€ 漢字 ПАРОЛЬ αβ 0123456789"
	for _, secret := range []string{`Pa$$w0rd!@#%^&*()_+{}|:"<>?~-=[]\;',./`, "éüßñ€ 漢字 ПАРОЛЬ 0123456789", last} {
		body, _ := json.Marshal(map[string]string{"value": secret})
		start := time.Now()
		b.inputWithin(t, "/input/secret", string(body), 30*time.Second)
		waitValue(t, det, secret)
		t.Logf("%d characters typed exactly, replacing the field, in %v", len([]rune(secret)), time.Since(start).Round(time.Millisecond))
	}
	resp, err := b.http.Post("http://control/input/secret", "application/json", strings.NewReader(`{"value": "a\nb"}`))
	if err != nil {
		t.Fatal(err)
	}
	msg, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || strings.Contains(string(msg), "a\nb") {
		t.Errorf("a line break: %d %s", resp.StatusCode, msg)
	}
	time.Sleep(300 * time.Millisecond)
	if v := det.Value(); v != last {
		t.Errorf("a refused value changed the field: %q", v)
	}
}

// TestFillCheckAPI: in API mode, after Page.navigate, the keyboard is in
// the address bar, yet the checker's Input.insertText reaches the page's
// field; and which tab is visible, with two tabs and a pop-up.
func TestFillCheckAPI(t *testing.T) {
	image := testImage(t)
	host := browsertest.SiteHost(t)
	site := newFillSite(t, host)
	b := startBrowserWith(t, image, newVolume(t), browserOptions{})
	sock := filepath.Join(b.sockDir, "control.sock")
	c, err := cdp.Dial(ctx(t, 10), sock, driverList, cdp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	page := firstPage(t, c)

	// Open the page with Page.navigate, nothing else attached.
	url := site.URL + "/field?tag=api&value=old"
	if err := page.Call(ctx(t, 10), "Page.navigate", map[string]any{"url": url}, nil); err != nil {
		t.Fatal(err)
	}
	page.Detach()
	before := site.wait(t, "api", func(s fieldState) bool { return s.Value == "old" })
	pages, err := fillcheck.Read(ctx(t, 10), sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("after Page.navigate: the page reports focused %t; the checker reads %+v", before.Focused, pages)
	if before.Focused || len(pages) != 1 || pages[0].Focused {
		t.Fatalf("after Page.navigate the page has focus: %+v %+v", before, pages)
	}
	// Keys from the keyboard go to the address bar, not the page.
	xType(t, b, "zq1")
	time.Sleep(600 * time.Millisecond)
	if got, _ := site.landed("zq1"); got != "" {
		t.Fatalf("after Page.navigate, typed keys reached %q", got)
	}
	t.Log("after Page.navigate: keys typed with xdotool don't reach the page")

	// Focus the field, from an isolated world, then insert.
	page = attachTo(t, c, pages[0].TargetID)
	evalIn(t, page, `document.getElementById('f').focus()`)
	page.Detach()
	focused := site.wait(t, "api", func(s fieldState) bool { return s.Active == "f" })
	afterFocus, err := fillcheck.Read(ctx(t, 10), sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("after focus() in an isolated world: the page reports focused %t; the checker reads focused %t, active %+v", focused.Focused, afterFocus[0].Focused, afterFocus[0].Active)
	const secret = "s3cr3t-Pa$$ é 漢"
	if err := fillcheck.Insert(ctx(t, 10), sock, pages[0].TargetID, secret); err != nil {
		t.Fatal(err)
	}
	got := site.wait(t, "api", func(s fieldState) bool { return s.Value != "old" })
	t.Logf("Insert: the field has %q", got.Value)
	if got.Value != secret {
		t.Errorf("the field has %q, want %q", got.Value, secret)
	}
	if a := attachedPages(t, sock); len(a) > 0 {
		t.Errorf("after Insert, attached to %v", a)
	}
	// And where the keyboard is now.
	xType(t, b, "zq2")
	time.Sleep(600 * time.Millisecond)
	got2, inField := site.landed("zq2")
	t.Logf("after Insert: keys typed with xdotool reached %q (its field %t; the field has %q)", got2, inField, site.state("api").Value)
	if got2 != "" {
		t.Errorf("after Insert, keys typed with xdotool reached %q", got2)
	}

	visibleTabsAPI(t, c, sock, site)
}

func visibleTabsAPI(t *testing.T, c *cdp.Conn, sock string, site *fillSite) {
	var created struct {
		TargetID string `json:"targetId"`
	}
	if err := c.Call(ctx(t, 10), "", "Target.createTarget", map[string]any{"url": site.URL + "/field?tag=tab2"}, &created); err != nil {
		t.Fatal(err)
	}
	site.wait(t, "tab2", func(fieldState) bool { return true })
	visible := func(name string) []string {
		t.Helper()
		pages, err := fillcheck.Read(ctx(t, 10), sock)
		if err != nil {
			t.Fatal(err)
		}
		var v []string
		for _, p := range pages {
			t.Logf("API, %s:   %s visible %t focused %t", name, tagOf(p.URL), p.Visible, p.Focused)
			if p.Visible {
				v = append(v, tagOf(p.URL))
			}
		}
		return v
	}
	if v := visible("a second tab created"); !slices.Equal(v, []string{"tab2"}) {
		t.Errorf("with tab2 created last, visible: %v", v)
	}
	first := ""
	for _, p := range mustRead(t, sock) {
		if tagOf(p.URL) == "api" {
			first = p.TargetID
		}
	}
	if err := c.Call(ctx(t, 10), "", "Target.activateTarget", map[string]any{"targetId": first}, nil); err != nil {
		t.Fatal(err)
	}
	site.wait(t, "api", func(s fieldState) bool { return s.Visible })
	if v := visible("the first tab activated"); !slices.Equal(v, []string{"api"}) {
		t.Errorf("with the first tab activated, visible: %v", v)
	}
	// A pop-up from the first tab, opened by a CDP click on #pop.
	page := attachTo(t, c, first)
	var box []float64
	if err := page.Eval(ctx(t, 5), worldOf(t, page), `(() => { const r = document.getElementById('pop').getBoundingClientRect(); return [r.x + r.width / 2, r.y + r.height / 2]; })()`, &box); err != nil {
		t.Fatal(err)
	}
	for _, typ := range []string{"mousePressed", "mouseReleased"} {
		if err := page.Call(ctx(t, 5), "Input.dispatchMouseEvent", map[string]any{"type": typ, "x": box[0], "y": box[1], "button": "left", "clickCount": 1}, nil); err != nil {
			t.Fatal(err)
		}
	}
	page.Detach()
	site.wait(t, "popup", func(s fieldState) bool { return s.Visible })
	v := visible("a pop-up from the first tab")
	t.Logf("API, a pop-up from the first tab: visible %v", v)
	if !slices.Contains(v, "popup") {
		t.Errorf("the pop-up isn't visible: %v", v)
	}
}

// driverList is the tests' own CDP use: opening pages, focusing a field
// and clicking in API mode, and listing targets. Not the checker's.
var driverList = cdp.NewAllowList("fill check tests",
	"Target.getTargets", "Target.attachToTarget", "Target.detachFromTarget", "Target.createTarget", "Target.activateTarget",
	"Page.getFrameTree", "Page.createIsolatedWorld", "Page.navigate", "Runtime.evaluate", "Runtime.callFunctionOn",
	"Input.dispatchMouseEvent")

func ctx(t *testing.T, seconds int) context.Context {
	c, cancel := context.WithTimeout(context.Background(), time.Duration(seconds)*time.Second)
	t.Cleanup(cancel)
	return c
}

// open opens url in the front tab as a person would (the open action).
func open(t *testing.T, b *browser, url string) {
	t.Helper()
	b.inputWithin(t, "/input/open", fmt.Sprintf(`{"url": %q, "pace": "instant"}`, url), 15*time.Second)
}

func xType(t *testing.T, b *browser, text string) {
	t.Helper()
	docker(t, "exec", b.name, "xdotool", "type", "--delay", "12", text)
}

func mustRead(t *testing.T, sock string) []fillcheck.Page {
	t.Helper()
	pages, err := fillcheck.Read(ctx(t, 10), sock)
	if err != nil {
		t.Fatal(err)
	}
	return pages
}

func firstPage(t *testing.T, c *cdp.Conn) *cdp.Target {
	t.Helper()
	var r struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
		} `json:"targetInfos"`
	}
	if err := c.Call(ctx(t, 5), "", "Target.getTargets", nil, &r); err != nil {
		t.Fatal(err)
	}
	for _, ti := range r.TargetInfos {
		if ti.Type == "page" {
			return attachTo(t, c, ti.TargetID)
		}
	}
	t.Fatal("no page")
	return nil
}

func attachTo(t *testing.T, c *cdp.Conn, id string) *cdp.Target {
	t.Helper()
	tg, err := c.Attach(ctx(t, 5), id)
	if err != nil {
		t.Fatal(err)
	}
	return tg
}

func worldOf(t *testing.T, tg *cdp.Target) int64 {
	t.Helper()
	var ft struct {
		FrameTree struct {
			Frame struct {
				ID string `json:"id"`
			} `json:"frame"`
		} `json:"frameTree"`
	}
	if err := tg.Call(ctx(t, 5), "Page.getFrameTree", nil, &ft); err != nil {
		t.Fatal(err)
	}
	w, err := tg.IsolatedWorld(ctx(t, 5), ft.FrameTree.Frame.ID)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func evalIn(t *testing.T, tg *cdp.Target, expr string) {
	t.Helper()
	if err := tg.Eval(ctx(t, 5), worldOf(t, tg), expr, nil); err != nil {
		t.Fatalf("%s: %v", expr, err)
	}
}

// attachedPages lists the pages something is attached to, read over a
// browser-level connection that attaches to none.
func attachedPages(t *testing.T, sock string) []string {
	t.Helper()
	c, err := cdp.Dial(ctx(t, 10), sock, driverList, cdp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	var r struct {
		TargetInfos []struct {
			Type     string `json:"type"`
			URL      string `json:"url"`
			Attached bool   `json:"attached"`
		} `json:"targetInfos"`
	}
	if err := c.Call(ctx(t, 5), "", "Target.getTargets", nil, &r); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ti := range r.TargetInfos {
		if ti.Type == "page" && ti.Attached {
			out = append(out, ti.URL)
		}
	}
	return out
}

// signInDialog waits until a tab shows an HTTP sign-in dialog: its
// document is then Chromium's error page.
func signInDialog(t *testing.T, sock string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if slices.ContainsFunc(mustRead(t, sock), func(p fillcheck.Page) bool { return p.DocURL == "chrome-error://chromewebdata/" }) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no sign-in dialog")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func waitValue(t *testing.T, det *browsertest.Detector, want string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for det.Value() != want {
		if time.Now().After(deadline) {
			t.Fatalf("the textarea has %q, want %q", det.Value(), want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// xState is what X shows: the window with the input focus, by role, and
// Chromium's viewable windows.
type xState struct {
	Focus, FocusRole string
	Windows          []string // role and geometry of each viewable Chromium window
	Viewable         int      // viewable top-level windows of any client, the taskbar included
}

func (x xState) String() string {
	return fmt.Sprintf("focus %s (%s), %d viewable top-level windows, Chromium's: %v", x.Focus, x.FocusRole, x.Viewable, x.Windows)
}

func (x xState) sameAs(o xState) bool {
	return x.Focus == o.Focus && x.FocusRole == o.FocusRole && x.Viewable == o.Viewable && slices.Equal(x.Windows, o.Windows)
}

// xLook reads the X focus and windows in the container, with the image's
// own xdotool, xprop and xwininfo.
func xLook(t *testing.T, b *browser) xState {
	t.Helper()
	const script = `role() { xprop -id "$1" WM_WINDOW_ROLE 2>/dev/null | sed -n 's/.*= "\(.*\)"/\1/p'; }
f=$(xdotool getwindowfocus)
echo "focus $f $(role $f)"
for w in $(xdotool search --onlyvisible --class chromium 2>/dev/null); do
  echo "window $(role $w) $(xwininfo -id $w | awk '/-geometry/ {print $2}')"
done
n=0
for w in $(xwininfo -root -children | awk '/^ +0x/ {print $1}'); do
  xwininfo -id $w | grep -q IsViewable && n=$((n+1))
done
echo "viewable $n"`
	out := docker(t, "exec", b.name, "sh", "-c", script)
	var x xState
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		switch {
		case len(f) >= 2 && f[0] == "focus":
			x.Focus = f[1]
			if len(f) > 2 {
				x.FocusRole = f[2]
			}
		case len(f) >= 1 && f[0] == "window":
			x.Windows = append(x.Windows, strings.Join(f[1:], " "))
		case len(f) == 2 && f[0] == "viewable":
			x.Viewable, _ = strconv.Atoi(f[1])
		}
	}
	slices.Sort(x.Windows)
	return x
}

// tagOf is the tag a fill site page was opened with (?tag=), "" for none.
func tagOf(url string) string {
	_, q, ok := strings.Cut(url, "?")
	if !ok {
		return ""
	}
	for _, kv := range strings.Split(q, "&") {
		if k, v, _ := strings.Cut(kv, "="); k == "tag" {
			return v
		}
	}
	return ""
}

// fillSite serves /field, a page with a text field that reports its
// state, and /auth, behind HTTP Basic authentication.
type fillSite struct {
	URL string

	mu     sync.Mutex
	states map[string]fieldState // by the page's ?tag=
	events []string
	auth   string // the last Basic credentials /auth received, "user:password"
}

// fieldState is what a /field page reports every 100 ms.
type fieldState struct {
	Value string `json:"value"`
	// Keys is every character key the page's document got (keydown).
	Keys    string `json:"keys"`
	Focused bool   `json:"focused"` // document.hasFocus()
	Visible bool   `json:"visible"`
	Active  string `json:"active"` // the focused element's id
	// Top is where the page's viewport starts on the screen, in pixels.
	Top int `json:"top"`
}

// fieldPage: #f fills the top 200 px of the viewport, then #perm (asks
// to show notifications) and #pop (opens a pop-up), 60 px each.
const fieldPage = `<!doctype html><title>Field</title>
<style>body{margin:0}input,button{display:block;box-sizing:border-box;width:100%;margin:0;border:0;font-size:18px}
#f{height:200px;background:#dbe7ff}button{height:60px}#perm{background:#fde68a}#pop{background:#bbf7d0}</style>
<input id="f" autocomplete="username" autofocus><button id="perm">Ask to notify</button><button id="pop">Open a pop-up</button>
<script>
const q = new URLSearchParams(location.search), tag = q.get('tag') || '', f = document.getElementById('f');
f.value = q.get('value') || '';
let keys = '';
addEventListener('keydown', e => { if (e.key.length === 1) keys += e.key; }, true);
const send = (path, body) => fetch(path, {method: 'POST', body}).catch(() => {});
setInterval(() => send('/state?tag=' + tag, JSON.stringify({value: f.value, keys, focused: document.hasFocus(),
  visible: document.visibilityState === 'visible', active: document.activeElement && document.activeElement.id || '',
  top: outerHeight - innerHeight})), 100);
document.getElementById('perm').onclick = () => { send('/ev', 'asking'); Notification.requestPermission().then(r => send('/ev', 'notification ' + r)); };
document.getElementById('pop').onclick = () => window.open('/field?tag=popup', 'pop', 'width=600,height=500');
</script>`

func newFillSite(t *testing.T, host string) *fillSite {
	t.Helper()
	s := &fillSite{states: map[string]fieldState{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /field", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, fieldPage)
	})
	mux.HandleFunc("POST /state", func(w http.ResponseWriter, r *http.Request) {
		var st fieldState
		if json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&st) == nil {
			s.mu.Lock()
			s.states[r.URL.Query().Get("tag")] = st
			s.mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /ev", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<10))
		s.mu.Lock()
		s.events = append(s.events, string(b))
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /auth", func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); ok {
			s.mu.Lock()
			s.auth = u + ":" + p
			s.mu.Unlock()
			_, _ = io.WriteString(w, "<p>Signed in</p>")
			return
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="fill check"`)
		http.Error(w, "sign in", http.StatusUnauthorized)
	})
	ln, err := net.Listen("tcp", ":0") //nolint:gosec // the browser container reaches it over the bridge
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	s.URL = fmt.Sprintf("http://%s:%d", host, ln.Addr().(*net.TCPAddr).Port)
	return s
}

// secureOriginPolicy is a `docker run` mount of a Chromium policy that
// treats the site's plain-HTTP origin as secure, so a page there may ask
// to show notifications. Only these tests' containers have it.
func (s *fillSite) secureOriginPolicy(t *testing.T) []string {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"OverrideSecurityRestrictionsOnInsecureOrigin": []string{s.URL}})
	f := filepath.Join(t.TempDir(), "fillcheck.json")
	if err := os.WriteFile(f, b, 0o644); err != nil { //nolint:gosec // the container's user reads it
		t.Fatal(err)
	}
	return []string{"-v", f + ":/etc/chromium/policies/managed/fillcheck.json:ro"}
}

// forget drops what the page tagged tag reported, before a new page with
// that tag opens.
func (s *fillSite) forget(tag string) {
	s.mu.Lock()
	delete(s.states, tag)
	s.mu.Unlock()
}

func (s *fillSite) state(tag string) fieldState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.states[tag]
}

// wait waits until the page tagged tag reports a state that satisfies ok.
func (s *fillSite) wait(t *testing.T, tag string, ok func(fieldState) bool) fieldState {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		s.mu.Lock()
		st, seen := s.states[tag]
		s.mu.Unlock()
		if seen && ok(st) {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("the page %q reports %+v (seen %t)", tag, st, seen)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (s *fillSite) waitEvent(t *testing.T, ev string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		s.mu.Lock()
		seen := slices.Contains(s.events, ev)
		s.mu.Unlock()
		if seen {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %q event; got %v", ev, s.events)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// landed is the tag of the page whose document got marker's keys, ""
// if none did, and whether they went into its text field.
func (s *fillSite) landed(marker string) (tag string, inField bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for tag, st := range s.states {
		if strings.Contains(st.Keys, marker) {
			return tag, strings.Contains(st.Value, marker)
		}
	}
	return "", false
}

func (s *fillSite) basicAuth() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.auth
}
