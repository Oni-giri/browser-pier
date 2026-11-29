package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/files"
)

// pageLeaseRoutes are the agent routes that take a page lease
// (sessions.Manager.PageLease or ReadLease) or an input (AgentInput: the
// Visual-mode input and a file chooser's answer, PROJ-212) before they
// reach the browser, and content's screenshot, which takes none but
// checks the token again too. "REF" in a body is a Visual-mode ref to the login
// form's button. call: the route takes an Idempotency-Key.
var pageLeaseRoutes = []struct {
	name, method, route, body, mode string
	call                            bool
}{
	{"snapshot", http.MethodPost, "snapshot", `{}`, "api", false},
	{"find", http.MethodPost, "find", `{"text": "x"}`, "api", false},
	{"navigate", http.MethodPost, "navigate", `{"url": "https://example.com"}`, "api", true},
	{"act", http.MethodPost, "act", `{"steps": [{"action": "press", "keys": "Enter"}]}`, "api", true},
	{"wait", http.MethodPost, "wait", `{"text": "x"}`, "api", false},
	{"tabs list", http.MethodGet, "tabs", ``, "api", false},
	{"tabs", http.MethodPost, "tabs", `{"action": "list"}`, "api", true},
	{"markdown", http.MethodPost, "content", `{"format": "markdown"}`, "api", false},
	{"readability", http.MethodPost, "content", `{"format": "readability"}`, "api", false},
	{"pdf", http.MethodPost, "content", `{"format": "pdf"}`, "api", false},
	{"screenshot", http.MethodPost, "content", `{"format": "screenshot"}`, "api", false},
	{"visual screenshot", http.MethodPost, "content", `{"format": "screenshot"}`, "visual", false},
	{"visual-snapshot", http.MethodPost, "visual-snapshot", `{}`, "visual", false},
	{"click by ref", http.MethodPost, "click", `{"ref": "REF"}`, "visual", true},
	{"computer click by ref", http.MethodPost, "computer", `{"action": "click", "ref": "REF"}`, "visual", true},
	{"click", http.MethodPost, "click", `{"x": 1, "y": 2}`, "visual", true},
	{"type", http.MethodPost, "type", `{"text": "hi"}`, "visual", true},
	{"computer open", http.MethodPost, "computer", `{"action": "open", "url": "https://example.com"}`, "visual", true},
	{"chooser files", http.MethodPost, "chooser", `{"id": "c1", "files": ["report.pdf"]}`, "visual", false},
	{"chooser files, API mode", http.MethodPost, "chooser", `{"id": "c1", "files": ["report.pdf"]}`, "api", false},
	{"chooser cancel", http.MethodPost, "chooser", `{"id": "c1", "cancel": true}`, "visual", false},
}

// browserCalls counts what reached the browser: CDP methods, element tree
// reads (whole and by node), input actions, screenshots, file chooser
// reads and answers, and ad-list exemptions.
func (f *fixture) browserCalls(nodes *int, mu *sync.Mutex) int {
	f.b.mu.Lock()
	n := len(f.b.methods) + f.b.treeGets + len(f.b.inputs) + f.b.screenshots + f.b.chooserGets + len(f.b.chosen) + len(f.b.exempts)
	f.b.mu.Unlock()
	mu.Lock()
	defer mu.Unlock()
	return n + *nodes
}

// A page call or an input whose token is revoked after its request was
// let in, while its body is still being read (before its lease, where the
// revocation has nothing to cancel), reaches nothing in the browser: it
// answers 401 (PROJ-206, PROJ-212). It tells of no file chooser or
// download either, logs nothing, doesn't keep a person from taking
// control, and gives its call id back. A token lookup that fails refuses
// it too; a live token still gets through.
func TestATokenRevokedBeforeItsPageCallBeginsReadsNothing(t *testing.T) {
	for _, rt := range pageLeaseRoutes {
		for _, how := range []string{"revoked", "lookup fails", "live"} {
			t.Run(rt.name+"/"+how, func(t *testing.T) {
				f := newFixture(t)
				ctx := context.Background()
				s := f.start(f.all, "google", rt.mode)
				var mu sync.Mutex
				nodes := 0
				node := nodeAt(615, 167, onScreen, "")
				f.setTree(loginTree(onScreen), func(q url.Values) string {
					mu.Lock()
					nodes++
					mu.Unlock()
					return node(q)
				})
				body := rt.body
				if strings.Contains(body, "REF") {
					_, snap := f.vsnapshot(f.all, s.ID, "")
					body = strings.ReplaceAll(body, "REF", refNamed(t, snap, `button "Sign in"`))
				}
				// What a call's notices would tell: an open file chooser,
				// and a download since the last look (act's notice).
				f.openChooser(`[{"id":"c1","multiple":false,"accept":[]}]`)
				f.putUpload(s.Profile, "report.pdf", "%PDF") // a chooser's answer
				f.api.files.Mark(s.Profile, s.ID).Downloads(ctx, 0)
				dir := filepath.Join(f.m.Layout().FilesDir(s.Profile), files.Downloads)
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "unannounced.csv"), []byte("a,b\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				tok, secret, err := f.tokens.Create(ctx, "doomed", true, nil)
				if err != nil {
					t.Fatal(err)
				}
				before := f.browserCalls(&nodes, &mu)
				g := &gatedBody{r: strings.NewReader(body), reading: make(chan struct{}), release: make(chan struct{})}
				req := httptest.NewRequest(rt.method, "/api/sessions/"+s.ID+"/"+rt.route, g)
				req.Header.Set("Authorization", "Bearer "+secret)
				if rt.call {
					req.Header.Set(IdempotencyHeader, "k1")
				}
				rec := httptest.NewRecorder()
				done := make(chan struct{})
				go func() {
					defer close(done)
					f.srv.Config.Handler.ServeHTTP(rec, req)
				}()
				<-g.reading
				switch how {
				case "revoked":
					// As the UI revokes: the token goes, then its
					// connections and calls.
					if err := f.tokens.Revoke(ctx, tok.ID); err != nil {
						t.Fatal(err)
					}
					f.m.DisconnectToken(tok.ID)
				case "lookup fails":
					if _, err := f.db.ExecContext(ctx, `ALTER TABLE agent_tokens RENAME TO agent_tokens_gone`); err != nil {
						t.Fatal(err)
					}
				}
				close(g.release)
				<-done
				reached := f.browserCalls(&nodes, &mu) - before
				switch how {
				case "revoked":
					if rec.Code != http.StatusUnauthorized || rec.Body.String() != `{"error":"the agent token was revoked"}`+"\n" {
						t.Fatalf("answered %d %s", rec.Code, rec.Body)
					}
				case "lookup fails":
					if rec.Code != http.StatusInternalServerError {
						t.Fatalf("answered %d %s", rec.Code, rec.Body)
					}
				case "live":
					if rec.Code == http.StatusUnauthorized || reached == 0 {
						t.Fatalf("a live token's call: %d %s, %d calls reached the browser", rec.Code, rec.Body, reached)
					}
					return
				}
				if reached != 0 {
					t.Fatalf("%d calls reached the browser", reached)
				}
				if got := f.m.ConnectedTokens(); len(got) != 0 {
					t.Fatalf("still held by %v", got)
				}
				for _, what := range f.whats(s.ID) {
					if strings.HasPrefix(what, "doomed:") {
						t.Fatalf("logged %q", what)
					}
				}
				// It wasn't the agent acting.
				if err := f.m.TakeControl(s.ID, "person"); err != nil {
					t.Fatalf("take control just after = %v", err)
				}
				if !rt.call {
					return
				}
				if rc, ok := f.m.CallReceipt(s.ID, tok.ID, "k1"); ok {
					t.Fatalf("the refused call kept its receipt: %+v", rc)
				}
				if how == "lookup fails" { // as its agent sees it, too
					if _, err := f.db.ExecContext(ctx, `ALTER TABLE agent_tokens_gone RENAME TO agent_tokens`); err != nil {
						t.Fatal(err)
					}
					if state := f.receipt(secret, s.ID, "k1"); state != "" {
						t.Fatalf("the refused call kept its receipt: %s", state)
					}
				}
			})
		}
	}
}

// A click by ref whose token is revoked, or can't be looked up, between
// its element's read and its input (AgentInputAt) isn't sent, and leaves
// nothing: no log entry, no receipt, nothing that delays Take control
// (PROJ-212).
func TestAClickByRefChecksItsTokenAgainAfterItsRead(t *testing.T) {
	for route, body := range map[string]string{"click": `{"ref": %q}`, "computer": `{"action": "click", "ref": %q}`} {
		for how, want := range map[string]int{"revoked": http.StatusUnauthorized, "lookup fails": http.StatusInternalServerError} {
			t.Run(route+"/"+how, func(t *testing.T) {
				f := newFixture(t)
				ctx := context.Background()
				s := f.start(f.all, "google", "visual")
				f.setTree(loginTree(onScreen), nodeAt(615, 167, onScreen, ""))
				_, snap := f.vsnapshot(f.all, s.ID, "")
				btn := refNamed(t, snap, `button "Sign in"`)
				tok, secret, err := f.tokens.Create(ctx, "doomed", true, nil)
				if err != nil {
					t.Fatal(err)
				}
				located := false
				f.api.afterLocate = func() {
					located = true
					if how == "lookup fails" {
						if _, err := f.db.ExecContext(ctx, `ALTER TABLE agent_tokens RENAME TO agent_tokens_gone`); err != nil {
							t.Error(err)
						}
						return
					}
					if err := f.tokens.Revoke(ctx, tok.ID); err != nil {
						t.Error(err)
					}
					f.m.DisconnectToken(tok.ID)
				}
				r := f.send(f.srv, secret, s.ID, route, "k1", fmt.Sprintf(body, btn))
				if !located {
					t.Fatalf("refused before its input: %d %s", r.code, r.raw)
				}
				if r.code != want || (how == "revoked" && r.raw != `{"error":"the agent token was revoked"}`+"\n") {
					t.Fatalf("answered %d %s", r.code, r.raw)
				}
				if n := f.inputCount(); n != 0 {
					t.Fatalf("%d inputs reached the browser", n)
				}
				if rc, ok := f.m.CallReceipt(s.ID, tok.ID, "k1"); ok {
					t.Fatalf("the refused click kept its receipt: %+v", rc)
				}
				for _, what := range f.whats(s.ID) {
					if strings.HasPrefix(what, "doomed: Clicked") || strings.Contains(what, "interrupted") {
						t.Fatalf("logged %q", what)
					}
				}
				if err := f.m.TakeControl(s.ID, "person"); err != nil {
					t.Fatalf("take control just after = %v", err)
				}
			})
		}
	}
}
