//go:build docker

package api

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/browsertest"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/settings"
	"github.com/Oni-giri/browser-pier/internal/vault"
)

// Vault fills on real browsers: Always, then fills under the standing
// approval it made, in both modes, with the value hidden from raw CDP and
// kept out of everything BrowserPier stores or logs.
//
// The vault is BrowserPier's own vault.Service over an in-process backend
// (vault.Backend) holding one login: what this test checks is the
// browser's side. Vaultwarden's wire protocol has its own tests against a
// protocol-level fake server (internal/vault).

// vaultCanary is the login's password: it must show nowhere but in the
// page it was typed into.
const vaultCanary = "Vault-C4nary-Pw!9"

const e2eItem = "aaaaaaaa-0000-4000-8000-0000000000e2"

// e2eBackend is the vault's one login, for the site at origin.
type e2eBackend struct{ origin string }

func (b e2eBackend) item() vault.ItemSummary {
	return vault.ItemSummary{ID: e2eItem, Name: "Fill site", URIs: []vault.URI{{Value: b.origin}}, HasUsername: true, HasPassword: true, HasTOTP: true}
}
func (b e2eBackend) Test(context.Context) (vault.TestResult, error) { return vault.TestResult{}, nil }
func (b e2eBackend) ListItems(context.Context) ([]vault.ItemSummary, error) {
	return []vault.ItemSummary{b.item()}, nil
}
func (b e2eBackend) Summary(_ context.Context, id string) (vault.ItemSummary, error) {
	if id != e2eItem {
		return vault.ItemSummary{}, vault.ErrUnavailable
	}
	return b.item(), nil
}
func (b e2eBackend) GetSecret(_ context.Context, _ string, f vault.Field) (string, error) {
	switch f {
	case vault.FieldUsername:
		return "ada@fill.test", nil
	case vault.FieldPassword:
		return vaultCanary, nil
	}
	return "JBSWY3DPEHPK3PXP", nil
}

// fillSite serves the pages fills are tried on. Each page's one field
// covers the whole viewport, so a click anywhere in it focuses the field;
// what the field holds is echoed in the page (its text and an attribute)
// and posted back here, so the test sees what was typed, and where.
type fillSite struct {
	URL string
	// foreign is the origin /foreign's form posts to.
	foreign  string
	mu       sync.Mutex
	typed    map[string]string // the field's last value, by page
	domFocus map[string]bool   // pages whose field was activeElement
	winFocus map[string]bool   // pages whose field had window/keyboard focus
}

// newFillSite serves the site on every interface; host is how the browser
// container reaches this machine (browsertest.SiteHost).
func newFillSite(t *testing.T, host, foreign string) *fillSite {
	t.Helper()
	s := &fillSite{foreign: foreign, typed: map[string]string{}, domFocus: map[string]bool{}, winFocus: map[string]bool{}}
	ln, err := net.Listen("tcp", ":0") //nolint:gosec // the browser container reaches it over the bridge
	if err != nil {
		t.Fatal(err)
	}
	s.URL = fmt.Sprintf("http://%s:%d", host, ln.Addr().(*net.TCPAddr).Port)
	s.serve(t, ln)
	return s
}

// fillPage is a page with one field of type and autocomplete, in a form
// posting to action ("" for its own page).
func fillPage(typ, autocomplete, action string) string {
	return `<!doctype html><title>Sign in</title>
<form method="post" action="` + action + `"><input id="f" name="f" type="` + typ + `" autocomplete="` + autocomplete + `" autofocus
 style="position:fixed;inset:0;width:100%;height:100%;font-size:40px;border:0"></form>
<p id="echo" style="position:fixed;left:0;bottom:0;margin:0;z-index:1"></p>
<script>
const f = document.getElementById('f'), here = location.pathname;
const reportFocus = () => {
  if (document.activeElement !== f) return;
  const win = document.hasFocus() ? '1' : '0';
  fetch('/focus?p=' + encodeURIComponent(here) + '&win=' + win, {method: 'POST'});
};
f.focus();
// Report DOM focus (enough for API mode) and window/keyboard focus (needed
// for Visual mode, including clicks on an already-autofocused input).
f.addEventListener('focus', reportFocus);
f.addEventListener('mousedown', () => setTimeout(reportFocus, 0));
f.addEventListener('click', reportFocus);
window.addEventListener('focus', reportFocus);
reportFocus();
f.addEventListener('input', () => {
  document.getElementById('echo').textContent = 'You typed: ' + f.value;
  f.setAttribute('data-v', f.value);
  fetch('/typed?p=' + encodeURIComponent(here), {method: 'POST', body: f.value});
});
</script>`
}

func (s *fillSite) serve(t *testing.T, ln net.Listener) {
	mux := http.NewServeMux()
	page := func(path, body string) {
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, body)
		})
	}
	page("/login", fillPage("password", "current-password", ""))
	page("/confirm-password", fillPage("password", "current-password", ""))
	page("/totp", fillPage("text", "one-time-code", ""))
	page("/username", fillPage("email", "username", ""))
	page("/frame", `<!doctype html><title>Framed</title><iframe src="/login" style="position:fixed;inset:0;width:100%;height:100%;border:0"></iframe>`)
	page("/foreign", fillPage("password", "current-password", s.foreign+"/collect"))
	mux.HandleFunc("POST /typed", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<10))
		s.mu.Lock()
		s.typed[r.URL.Query().Get("p")] = string(b)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /focus", func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Query().Get("p")
		s.mu.Lock()
		s.domFocus[p] = true
		if r.URL.Query().Get("win") == "1" {
			s.winFocus[p] = true
		}
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
}

// typedOn is what the field of the page at path last held.
func (s *fillSite) typedOn(path string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.typed[path]
}

func (s *fillSite) domFocused(path string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.domFocus[path]
}

func (s *fillSite) winFocused(path string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.winFocus[path]
}

// waitTyped waits for the field of the page at path to hold want.
func (s *fillSite) waitTyped(t *testing.T, path, want string) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); s.typedOn(path) != want; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s holds %d characters, want %d", path, len(s.typedOn(path)), len(want))
		}
	}
}

// vaultFills is a browser whose profile has the vault's login linked, the
// token that asks for fills, and the person who answers.
type vaultFills struct {
	a      agent // the filler token's
	site   *fillSite
	other  *fillSite
	s      sessionJSON
	person *http.Client
	bodies []string // every answer the agent got
}

func newVaultFills(t *testing.T, mode string) *vaultFills {
	t.Helper()
	a := newRealAPI(t)
	ctx := context.Background()
	host := browsertest.SiteHost(t)
	other := newFillSite(t, host, "") // another site: the login isn't for it
	site := newFillSite(t, host, other.URL)
	backend := e2eBackend{origin: site.URL}
	svc := vault.NewService(settings.New(a.db), vault.Config{URL: "https://vault.fill.test", Email: "pier@fill.test", ClientID: "user.e2e",
		ClientSecret: "client-secret", MasterPassword: "master-password"}, func(vault.Config, string) (vault.Backend, error) { return backend, nil }, vault.Options{})
	tokens := auth.NewTokens(a.db)
	a.ho.SetCredentials(svc, func(ctx context.Context, id string) (bool, error) {
		tok, err := tokens.Get(ctx, id)
		return err == nil && tok.VaultFills, nil
	})
	if err := a.web.Admin().SetPIN(ctx, "4821"); err != nil {
		t.Fatal(err)
	}
	_, filler, err := tokens.CreateToken(ctx, auth.NewToken{Name: "filler", All: true, VaultFills: true})
	if err != nil {
		t.Fatal(err)
	}
	a.token = filler

	name := fmt.Sprintf("vf%s%d", mode, time.Now().UnixNano()%1e9)
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "browserpier-"+name).Run() })
	if code := a.do(http.MethodPost, "/api/profiles", fmt.Sprintf(`{"name": %q, "default_mode": %q}`, name, mode), nil); code != http.StatusCreated {
		t.Fatalf("create profile: %d", code)
	}
	a.allowLocalNetwork(t, name)
	if err := a.m.Profiles().SetLogin(ctx, name, profiles.Login{ItemID: e2eItem, Label: "login 1"}); err != nil {
		t.Fatal(err)
	}
	var s sessionJSON
	if code := a.do(http.MethodPost, "/api/sessions", fmt.Sprintf(`{"profile": %q}`, name), &s); code != http.StatusCreated || s.Mode != mode {
		t.Fatalf("start: %d %+v", code, s)
	}
	jar, _ := cookiejar.New(nil)
	person := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &vaultFills{a: a, site: site, other: other, s: s, person: person}
}

// open opens url in the browser and puts the focus in its field: in
// Visual mode as a person would, through the address bar, then a click.
func (v *vaultFills) open(t *testing.T, site *fillSite, path string) {
	t.Helper()
	u := site.URL + path
	page := path
	if i := strings.IndexByte(page, '?'); i >= 0 {
		page = page[:i]
	}
	if page == "/frame" {
		page = "/login" // the frame's own page says it has the focus
	}
	site.mu.Lock()
	delete(site.domFocus, page)
	delete(site.winFocus, page)
	site.mu.Unlock()
	if v.s.Mode == "api" {
		v.a.mustTool(v.s.ID, "navigate", map[string]string{"url": u})
		// Wait for the page's (or frame's) f.focus() to land before checking.
		for deadline := time.Now().Add(5 * time.Second); !site.domFocused(page); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Logf("%s's field didn't say it had the focus", path)
				break
			}
		}
		return
	}
	v.a.openVisually(t, v.s.ID, u)
	for deadline := time.Now().Add(20 * time.Second); !site.winFocused(page); time.Sleep(500 * time.Millisecond) {
		if code, msg := v.a.computerTool(v.s.ID, map[string]any{"action": "click", "x": 640, "y": 400, "pace": "instant"}); code != http.StatusNoContent && code != http.StatusOK {
			t.Fatalf("click: %d %s", code, msg)
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s's field never had the focus", path)
		}
	}
}

// ask asks for field, returning the status and the answer.
func (v *vaultFills) ask(t *testing.T, field string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, v.a.base+"/api/sessions/"+v.s.ID+"/credential", strings.NewReader(`{"field": "`+field+`"}`))
	req.Header = v.a.header()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	v.bodies = append(v.bodies, string(raw))
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

// answer opens the approval's link past its PIN and answers it as form
// says, returning the page.
func (v *vaultFills) answer(t *testing.T, link string, form url.Values) string {
	t.Helper()
	post := func(path string, f url.Values) (int, string) {
		resp, err := v.person.PostForm(link+path, f)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, body := post("/pin", url.Values{"pin": {"4821"}}); code != http.StatusSeeOther {
		t.Fatalf("PIN: %d %s", code, body)
	}
	code, body := post("/approve", form)
	if code != http.StatusOK {
		t.Fatalf("approve %v: %d %s", form, code, body)
	}
	return body
}

// always asks for field on the page in front, and has the person answer
// Always (confirmed, for a 2FA code); the fill must work.
func (v *vaultFills) always(t *testing.T, field string) {
	t.Helper()
	code, out := v.ask(t, field)
	h, _ := out["handoff"].(map[string]any)
	link, _ := h["url"].(string)
	if code != http.StatusAccepted || link == "" {
		t.Fatalf("ask %s: %d %v", field, code, out)
	}
	form := url.Values{"choice": {"always"}}
	if field == "totp" {
		form.Set("confirm", "yes")
	}
	if page := v.answer(t, link, form); !strings.Contains(page, "Filled") {
		t.Fatalf("Always for the %s: %s", field, page)
	}
}

// standing asks for field and expects a standing approval to fill it at
// once.
func (v *vaultFills) standing(t *testing.T, field string) {
	t.Helper()
	code, out := v.ask(t, field)
	if code != http.StatusOK || out["status"] != "filled" || out["standing"] != true || out["handoff"] != nil {
		t.Fatalf("a standing fill of the %s: %d %v", field, code, out)
	}
}

// refused asks for field on a page that mustn't be filled: 409, no
// approval, nothing typed.
func (v *vaultFills) refused(t *testing.T, field, path, why string) {
	t.Helper()
	code, out := v.ask(t, field)
	if code != http.StatusConflict || out["handoff"] != nil || !strings.Contains(fmt.Sprint(out["error"]), why) {
		t.Fatalf("%s: %d %v, want 409 %q", path, code, out, why)
	}
}

// TestStandingApprovalFillsAPIMode: Always, then a fill at once on the
// same page with another query, inserted with Input.insertText; raw CDP
// reads <hidden> where the page echoes it. Another path of the site asks
// again; the wrong site, field, form or a frame are refused before
// anything is typed. And Always for a 2FA code, confirmed.
func TestStandingApprovalFillsAPIMode(t *testing.T) {
	v := newVaultFills(t, "api")
	v.open(t, v.site, "/login")
	v.always(t, "password")
	v.site.waitTyped(t, "/login", vaultCanary)

	v.site.mu.Lock()
	delete(v.site.typed, "/login")
	v.site.mu.Unlock()
	v.open(t, v.site, "/login?next=/home")
	v.standing(t, "password")
	v.site.waitTyped(t, "/login", vaultCanary)

	// Raw CDP: the agent's own connection reads <hidden> where the page
	// shows the value, as Runtime.evaluate and DOM.getOuterHTML answer it.
	p := browsertest.PageVia(t, strings.Replace(v.s.CDPURL, "ws://", "http://", 1)+"/json/list", v.a.header())
	echo := fmt.Sprint(p.Eval(`document.getElementById('echo').textContent`))
	if echo != "You typed: <hidden>" {
		t.Errorf("Runtime.evaluate of the echo: %q", echo)
	}
	var doc struct{ Root struct{ NodeID int } }
	_ = json.Unmarshal(p.Call("DOM.getDocument", map[string]any{}), &doc)
	var outer struct{ OuterHTML string }
	_ = json.Unmarshal(p.Call("DOM.getOuterHTML", map[string]any{"nodeId": doc.Root.NodeID}), &outer)
	if !strings.Contains(outer.OuterHTML, `data-v="&lt;hidden&gt;"`) && !strings.Contains(outer.OuterHTML, `data-v="<hidden>"`) {
		t.Errorf("DOM.getOuterHTML of the page: %s", outer.OuterHTML)
	}
	// The documented limit (§11, and the approval page in API mode): a
	// CDP client can encode the value before reading it back.
	encoded := fmt.Sprint(p.Eval(`btoa(document.getElementById('f').value)`))
	if dec, _ := base64.StdEncoding.DecodeString(encoded); string(dec) != vaultCanary {
		t.Logf("btoa(value) came back as %q: the documented limit no longer holds", encoded)
	}
	p.Close()

	// Another path of the same site asks a person again.
	v.open(t, v.site, "/confirm-password")
	code, out := v.ask(t, "password")
	h, _ := out["handoff"].(map[string]any)
	if code != http.StatusAccepted || h == nil {
		t.Fatalf("/confirm-password: %d %v", code, out)
	}
	if c := v.a.do(http.MethodDelete, "/api/handoffs/"+fmt.Sprint(h["id"]), "", nil); c != http.StatusOK {
		t.Fatalf("withdraw: %d", c)
	}
	if got := v.site.typedOn("/confirm-password"); got != "" {
		t.Fatal("typed into /confirm-password without asking")
	}

	v.refusals(t)

	// A 2FA code: Always takes its confirmation, then fills six digits.
	v.open(t, v.site, "/totp")
	v.always(t, "totp")
	sixDigits := func() {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); len(v.site.typedOn("/totp")) != 6; time.Sleep(100 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("/totp holds %q", v.site.typedOn("/totp"))
			}
		}
	}
	sixDigits()
	// Then, on the page afresh, its standing approval fills one at once
	// (the 9th request of the 10 allowed).
	v.site.mu.Lock()
	delete(v.site.typed, "/totp")
	v.site.mu.Unlock()
	v.open(t, v.site, "/totp")
	v.standing(t, "totp")
	sixDigits()
	v.noCanary(t)
}

// TestStandingApprovalFillsVisualMode: the same in Visual mode, typed
// through /input/secret from xdotool's stdin, and no CDP client is left
// attached to the page.
func TestStandingApprovalFillsVisualMode(t *testing.T) {
	v := newVaultFills(t, "visual")
	v.open(t, v.site, "/login")
	v.always(t, "password")
	v.site.waitTyped(t, "/login", vaultCanary)

	v.site.mu.Lock()
	delete(v.site.typed, "/login")
	v.site.mu.Unlock()
	v.open(t, v.site, "/login?next=/home")
	v.standing(t, "password")
	v.site.waitTyped(t, "/login", vaultCanary)
	for _, tg := range targets(t, v.a.m.Layout().ControlSocket(v.s.Profile)) {
		if tg.Type == "page" && tg.Attached {
			t.Errorf("a CDP client is attached to %s after the fill", tg.URL)
		}
	}

	v.open(t, v.site, "/confirm-password")
	code, out := v.ask(t, "password")
	h, _ := out["handoff"].(map[string]any)
	if code != http.StatusAccepted || h == nil {
		t.Fatalf("/confirm-password: %d %v", code, out)
	}
	if c := v.a.do(http.MethodDelete, "/api/handoffs/"+fmt.Sprint(h["id"]), "", nil); c != http.StatusOK {
		t.Fatalf("withdraw: %d", c)
	}
	if got := v.site.typedOn("/confirm-password"); got != "" {
		t.Fatal("typed into /confirm-password without asking")
	}
	v.refusals(t)
	v.noCanary(t)
}

// refusals: the wrong site, field, form and a frame are refused before
// anything is typed, standing approval or not.
func (v *vaultFills) refusals(t *testing.T) {
	t.Helper()
	v.open(t, v.other, "/login")
	v.refused(t, "password", "another site's /login", "isn't for")
	v.open(t, v.site, "/username")
	v.refused(t, "password", "/username", "doesn't look like a password field")
	v.open(t, v.site, "/foreign")
	v.refused(t, "password", "/foreign", "form posts to")
	v.open(t, v.site, "/frame")
	v.refused(t, "password", "/frame", "frame")
	for _, page := range []string{"/username", "/foreign"} {
		if got := v.site.typedOn(page); got != "" {
			t.Errorf("typed into %s", page)
		}
	}
	if got := v.other.typedOn("/login"); got != "" {
		t.Error("typed into another site")
	}
}

// noCanary stops the browser, then looks for the password everywhere
// BrowserPier keeps or says anything: the agent's answers, the activity
// log, the fill history and every table of the database, the
// orchestrator's log and the profile's files.
func (v *vaultFills) noCanary(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	var where []string
	where = append(where, v.bodies...)
	for _, e := range v.a.m.Activity(v.s.ID) {
		where = append(where, e.What, e.Origin, e.Title)
	}
	hist, err := v.a.ho.FillHistory(ctx, v.s.Profile)
	if err != nil || len(hist) == 0 {
		t.Errorf("fill history: %+v, %v", hist, err)
	}
	for _, h := range hist {
		where = append(where, fmt.Sprintf("%+v", h))
	}
	if code := v.a.do(http.MethodDelete, "/api/sessions/"+v.s.ID, "", nil); code != http.StatusOK {
		t.Fatalf("stop: %d", code)
	}
	where = append(where, dumpTables(t, v.a.db), v.a.logs.String())
	for i, w := range where {
		if strings.Contains(w, vaultCanary) || strings.Contains(w, "C4nary") {
			t.Errorf("the password is in %d: %.300s", i, w)
		}
	}
	err = filepath.WalkDir(v.a.m.Layout().ProfileDir(v.s.Profile), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		b, err := os.ReadFile(path) //nolint:gosec // the test's own profile
		if err == nil && strings.Contains(string(b), vaultCanary) {
			t.Errorf("the password is in the profile's %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// dumpTables is every row of every table, as text.
func dumpTables(t *testing.T, d *sql.DB) string {
	t.Helper()
	rows, err := d.Query(`SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		tables = append(tables, n)
	}
	_ = rows.Close()
	var b strings.Builder
	for _, table := range tables {
		rows, err := d.Query(`SELECT * FROM "` + table + `"`)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			_ = rows.Scan(ptrs...)
			for _, v := range vals {
				if raw, ok := v.([]byte); ok {
					v = string(raw)
				}
				fmt.Fprint(&b, v, " ")
			}
			b.WriteByte('\n')
		}
		_ = rows.Close()
	}
	return b.String()
}
