package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"unicode"
)

const testSecret = `Pa$$ w0rd!"\é€`

// secretArgs are the only arguments a secret's xdotool gets: fixed words,
// 12 ms between keys whatever the value.
var secretArgs = []string{"xdotool", "type", "--clearmodifiers", "--delay", "12", "--file", "-"}

func TestSecretCommandTakesTheValueOnStdinOnly(t *testing.T) {
	for _, c := range []struct{ value string }{{"hunter2-Abc!"}, {testSecret}} {
		cmd, err := secretCommand(c.value)
		if err != nil {
			t.Fatal(err)
		}
		want := secretArgs
		if !slices.Equal(cmd.Args, want) {
			t.Errorf("args %q, want %q", cmd.Args, want)
		}
		for _, a := range cmd.Args {
			if strings.Contains(a, c.value) || strings.Contains(c.value, a) && len(a) > 2 {
				t.Errorf("the value is in the arguments: %q", cmd.Args)
			}
		}
		if !slices.Contains(cmd.Env, "LC_ALL=C.UTF-8") || !slices.Contains(cmd.Env, "DISPLAY="+display) {
			t.Errorf("env lacks the UTF-8 locale or the display: %q", cmd.Env)
		}
		for _, e := range cmd.Env {
			if strings.Contains(e, c.value) {
				t.Error("the value is in the environment")
			}
		}
		f, ok := cmd.Stdin.(*os.File)
		if !ok {
			t.Fatalf("stdin is %T, want a pipe", cmd.Stdin)
		}
		got, err := io.ReadAll(f)
		_ = f.Close()
		if err != nil || string(got) != c.value {
			t.Errorf("stdin %q, %v; want exactly the value, no newline", got, err)
		}
	}
}

func TestDecodeSecret(t *testing.T) {
	req := func(body string) *http.Request {
		r, _ := http.NewRequest(http.MethodPost, "/input/secret", strings.NewReader(body))
		return r
	}
	body, _ := json.Marshal(map[string]string{"value": testSecret})
	if v, err := decodeSecret(req(string(body))); err != nil || v != testSecret {
		t.Fatalf("decodeSecret = %q, %v", v, err)
	}
	for _, body := range []string{
		``, `{}`, `{"value": ""}`, `{"value": "a\nb"}`, `{"value": "a\rb"}`, `{"value": "a\tb"}`, `{"value": "a\u0000"}`,
		`{"value": "` + strings.Repeat("x", maxSecretRunes+1) + `"}`, `{"value": "s3cr3t", "extra": 1}`, `{"value": "s3cr3t"} {}`,
		`{"value": s3cr3t}`, `{"value": "�"}`,
	} {
		_, err := decodeSecret(req(body))
		if err == nil {
			t.Errorf("%q: accepted", body)
			continue
		}
		if strings.Contains(err.Error(), "s3cr3t") || strings.Contains(err.Error(), "xxxx") {
			t.Errorf("%q: the error quotes the body: %v", body, err)
		}
	}
}

// secretRun is one xdotool run of /input/secret, as runSecret got it:
// its arguments, environment and stdin, and the characters of that stdin
// the keyboard map had no key for while it ran.
type secretRun struct {
	args, env []string
	stdin     string
	unbound   []rune
}

// secretTest is a Visual-mode visual whose keyboard map has the given
// spare keys, whose xdotool runs are recorded (the secret's as "secret
// type", by runSecret) and whose log is kept, without times.
type secretTest struct {
	v     *visual
	calls *[]call
	kb    *fakeKeyboard
	runs  []secretRun
	log   bytes.Buffer
	// fail is the result of the nth secret run (1-based), nil if unset.
	fail func(n int) error
}

func newSecretTest(t *testing.T, spare ...byte) *secretTest {
	t.Helper()
	st := &secretTest{}
	st.v, st.calls, st.kb = keymapVisual(t, spare...)
	st.v.secrets = true
	st.v.log = slog.New(slog.NewTextHandler(&st.log, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}}))
	st.v.runSecret = func(_ context.Context, cmd *exec.Cmd) error {
		b, err := io.ReadAll(cmd.Stdin)
		if err != nil {
			t.Fatal(err)
		}
		_ = cmd.Stdin.(*os.File).Close()
		m, err := readKeyboardMap(st.kb)
		if err != nil {
			t.Fatal(err)
		}
		run := secretRun{args: cmd.Args, env: cmd.Env, stdin: string(b)}
		for _, r := range string(b) {
			if _, ok := keysym(r); ok {
				continue
			}
			if sym, _ := runeKeysym(r); !m.has(sym) {
				run.unbound = append(run.unbound, r)
			}
		}
		st.runs = append(st.runs, run)
		*st.calls = append(*st.calls, call{"secret", cmd.Args[1:]})
		if st.fail != nil {
			return st.fail(len(st.runs))
		}
		return nil
	}
	return st
}

// post sends value to /input/secret.
func (st *secretTest) post(t *testing.T, value string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"value": value})
	return serveVisual(st.v, http.MethodPost, "/input/secret", string(body))
}

// noLeak checks that nothing of value reached the answer, the log, a
// command line or a secret run's environment: none of its non-ASCII
// characters, no stretch of 4 of its characters, and, in the answer and
// the log, no number at all (not how long it is, nor how many keys it
// took). Every secret run has the fixed arguments.
func (st *secretTest) noLeak(t *testing.T, rec *httptest.ResponseRecorder, value string) {
	t.Helper()
	runes := []rune(value)
	leaks := func(s string) bool {
		for _, r := range runes {
			if r > unicode.MaxASCII && strings.ContainsRune(s, r) {
				return true
			}
		}
		for i := 0; i+4 <= len(runes); i++ {
			if strings.Contains(s, string(runes[i:i+4])) {
				return true
			}
		}
		return false
	}
	for name, s := range map[string]string{"answer": rec.Body.String(), "log": st.log.String()} {
		if leaks(s) || strings.ContainsFunc(s, unicode.IsDigit) {
			t.Errorf("the %s says something of the value: %q", name, s)
		}
	}
	for _, c := range *st.calls {
		if c.name != "keymap" && leaks(strings.Join(c.args, " ")) {
			t.Errorf("the value is on a command line: %s %q", c.name, c.args)
		}
	}
	for _, r := range st.runs {
		if !slices.Equal(r.args, secretArgs) {
			t.Errorf("secret run args %q, want %q", r.args, secretArgs)
		}
		// The entrypoint's own environment, the display and the locale:
		// nothing of the value.
		if want := append(os.Environ(), "DISPLAY="+display, "LC_ALL=C.UTF-8"); !slices.Equal(r.env, want) {
			t.Errorf("secret run env ends %q, want the entrypoint's, the display and the locale", r.env[max(len(r.env)-2, 0):])
		}
	}
}

// typedStdin is every secret run's stdin, in order.
func (st *secretTest) typedStdin() []string {
	var out []string
	for _, r := range st.runs {
		out = append(out, r.stdin)
	}
	return out
}

// eventsWithRelease is events, with the fixed ASCII release as "release".
func eventsWithRelease(t *testing.T, calls []call) []string {
	t.Helper()
	got := events(calls)
	for i, c := range calls {
		if c.name == "xdotool" && c.args[0] == "keyup" {
			if !slices.Equal(c.args, asciiRelease) {
				t.Errorf("release %q, want every ASCII key's", c.args)
			}
			got[i] = "release"
		}
	}
	return got
}

func TestSecretEndpoint(t *testing.T) {
	st := newSecretTest(t)
	rec := st.post(t, "hunter2-Abc!")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	// ASCII: no keyboard map, one run.
	want := []string{"xdotool key", "secret type"}
	if got := events(*st.calls); !slices.Equal(got, want) {
		t.Errorf("ran %q, want %q", got, want)
	}
	if got := strings.Join((*st.calls)[0].args, " "); got != "key --clearmodifiers ctrl+a" {
		t.Errorf("selected with %q", got)
	}
	if got := st.typedStdin(); !slices.Equal(got, []string{"hunter2-Abc!"}) {
		t.Errorf("typed %q", got)
	}
	st.noLeak(t, rec, "hunter2-Abc!")

	// API mode has no such endpoint: it fills through CDP.
	api, _ := newTestVisual(false)
	if rec := serveVisual(api, http.MethodPost, "/input/secret", `{"value": "hunter2"}`); rec.Code != http.StatusNotFound {
		t.Errorf("API mode: %d", rec.Code)
	}
}

// Characters the map lacks are bound to spare keys before xdotool
// starts, and the map is put back after.
func TestSecretEndpointBindsNonASCII(t *testing.T) {
	st := newSecretTest(t, 8, 153, 154, 248)
	before := slices.Clone(st.kb.syms)
	rec := st.post(t, testSecret)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	want := []string{"keymap open", "keymap change 8 1 e9", "keymap change 153 1 10020ac", "xdotool key", "secret type",
		"keymap open", "keymap change 8 1 0", "keymap change 153 1 0"}
	if got := events(*st.calls); !slices.Equal(got, want) {
		t.Fatalf("ran %q, want %q", got, want)
	}
	if got := strings.Join((*st.calls)[3].args, " "); got != "key --clearmodifiers ctrl+a" {
		t.Errorf("selected with %q", got)
	}
	if got := st.typedStdin(); !slices.Equal(got, []string{testSecret}) {
		t.Errorf("typed %q", got)
	}
	if st.runs[0].unbound != nil {
		t.Errorf("typed %q with no key bound", st.runs[0].unbound)
	}
	if !slices.Equal(st.kb.syms, before) || st.kb.closed != st.kb.opened || len(st.v.leftover) != 0 {
		t.Errorf("map not put back, or a connection left open (%d of %d closed)", st.kb.closed, st.kb.opened)
	}
	st.noLeak(t, rec, testSecret)
	if !st.v.mu.TryLock() || !st.v.live.mu.TryLock() {
		t.Error("a lock is still held")
	}
}

// More characters the map lacks than spare keys: stretches, each typed
// with its own bound, the field selected once.
func TestSecretEndpointInStretches(t *testing.T) {
	st := newSecretTest(t, 8, 248)
	before := slices.Clone(st.kb.syms)
	const value = "aébūcéd😀ūe"
	rec := st.post(t, value)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	want := []string{"keymap open",
		"keymap change 8 1 e9", "keymap change 248 1 100016b", "xdotool key", "secret type", "keymap open", "keymap change 8 1 0", "keymap change 248 1 0",
		"keymap change 8 1 101f600", "keymap change 248 1 100016b", "secret type", "keymap open", "keymap change 8 1 0", "keymap change 248 1 0"}
	if got := events(*st.calls); !slices.Equal(got, want) {
		t.Fatalf("ran %q, want %q", got, want)
	}
	got := st.typedStdin()
	if !slices.Equal(got, []string{"aébūcéd", "😀ūe"}) || strings.Join(got, "") != value {
		t.Errorf("typed %q", got)
	}
	for _, r := range st.runs {
		if r.unbound != nil {
			t.Errorf("typed %q with no key bound", r.unbound)
		}
	}
	if !slices.Equal(st.kb.syms, before) || st.kb.closed != st.kb.opened {
		t.Errorf("map not put back, or a connection left open (%d of %d closed)", st.kb.closed, st.kb.opened)
	}
	st.noLeak(t, rec, value)
}

// A failure once anything may have been typed puts the map back (or
// keeps the keys for the next type), then lets go of every ASCII key and
// clears the field, and says nothing of the value.
func TestSecretEndpointClearsTheFieldWhenTypingFails(t *testing.T) {
	const value = "aébūcéd😀ūe"
	typeErr := errors.New("xdotool: exit status 1")
	clear := []string{"release", "xdotool key", "xdotool key"}
	for _, c := range []struct {
		name     string
		value    string
		failAt   int  // the secret run that fails, 0 for none
		restore  bool // putting the map back fails from then on
		bindNext bool // binding the second stretch fails
		leftover int
		tail     []string // the events from the failing run on
	}{
		{name: "ascii", value: "hunter2-Abc!", failAt: 1, tail: append([]string{"secret type"}, clear...)},
		{name: "first stretch", value: value, failAt: 1,
			tail: append([]string{"secret type", "keymap open", "keymap change 8 1 0", "keymap change 248 1 0"}, clear...)},
		{name: "second stretch", value: value, failAt: 2,
			tail: append([]string{"secret type", "keymap open", "keymap change 8 1 0", "keymap change 248 1 0"}, clear...)},
		{name: "first stretch, map stuck", value: value, failAt: 1, restore: true, leftover: 2,
			tail: append([]string{"secret type", "keymap open", "keymap change 8 1 0"}, clear...)},
		{name: "second stretch, map stuck", value: value, failAt: 2, restore: true, leftover: 2,
			tail: append([]string{"secret type", "keymap open", "keymap change 8 1 0"}, clear...)},
		{name: "typed, map stuck", value: value, failAt: 0, restore: true, leftover: 2,
			tail: append([]string{"secret type", "keymap open", "keymap change 8 1 0"}, clear...)},
		{name: "second stretch's binding refused", value: value, bindNext: true,
			tail: append([]string{"secret type", "keymap open", "keymap change 8 1 0", "keymap change 248 1 0",
				"keymap change 8 1 101f600", "keymap open", "keymap change 8 1 0"}, clear...)},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := newSecretTest(t, 8, 248)
			before := slices.Clone(st.kb.syms)
			st.fail = func(n int) error {
				if c.restore && (n == c.failAt || c.failAt == 0) {
					st.kb.restoreErr = errors.New("the X server sent error 2 for request 100")
				}
				if c.bindNext {
					st.kb.bindErr = errors.New("the X server sent error 11 for request 100")
				}
				if n == c.failAt {
					return typeErr
				}
				return nil
			}
			rec := st.post(t, c.value)
			if rec.Code != http.StatusInternalServerError || rec.Body.String() != "typing failed; the field was cleared\n" {
				t.Fatalf("%d %q", rec.Code, rec.Body)
			}
			got := eventsWithRelease(t, *st.calls)
			if len(got) < len(c.tail) || !slices.Equal(got[len(got)-len(c.tail):], c.tail) {
				t.Fatalf("ran %q, want it to end %q", got, c.tail)
			}
			if n := strings.Count(strings.Join(got, ","), "xdotool key"); n != 3 {
				t.Errorf("%d ctrl+a or BackSpace runs, want 1 to select and 2 to clear", n)
			}
			if c := (*st.calls)[len(*st.calls)-1]; strings.Join(c.args, " ") != "key --clearmodifiers BackSpace" {
				t.Errorf("last ran %q", c.args)
			}
			if len(st.v.leftover) != c.leftover {
				t.Errorf("leftover %v, want %d runs", st.v.leftover, c.leftover)
			}
			if c.leftover == 0 && !slices.Equal(st.kb.syms, before) {
				t.Error("map not put back")
			}
			if !strings.Contains(st.log.String(), "cleared=true") {
				t.Errorf("log %q", st.log.String())
			}
			st.noLeak(t, rec, c.value)
		})
	}
}

// A clearing that fails too says part of the value may be in the field.
func TestSecretEndpointClearingFails(t *testing.T) {
	st := newSecretTest(t)
	st.fail = func(int) error {
		st.v.run = func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("boom") }
		return errors.New("xdotool: exit status 1")
	}
	rec := st.post(t, "hunter2-Abc!")
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "part of the value may be in it") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	st.noLeak(t, rec, "hunter2-Abc!")
}

// A failure before anything is typed leaves the field alone: no ctrl+a,
// no xdotool, and the answer says nothing of the value.
func TestSecretEndpointFailsBeforeTyping(t *testing.T) {
	xErr := errors.New("the X server sent error 2 for request 100")
	stuck := func(st *secretTest) {
		st.v.leftover, st.v.leftoverPerKey = []keyRun{{first: 8, before: make([]uint32, fakePerKey), after: []uint32{0xe9, 0xe9, 0xe9, 0xe9}}}, fakePerKey
		st.kb.restoreErr = xErr
	}
	for _, c := range []struct {
		name, value string
		spare       []byte
		setup       func(*secretTest)
		why         string
		leftover    int
	}{
		{name: "leftover stuck, ascii", value: "hunter2-Abc!", spare: []byte{8, 248}, setup: stuck, why: "keys an earlier type bound can't be put back", leftover: 1},
		{name: "leftover stuck", value: testSecret, spare: []byte{8, 248}, setup: stuck, why: "keys an earlier type bound can't be put back", leftover: 1},
		{name: "map won't open", value: testSecret, spare: []byte{8, 248}, setup: func(st *secretTest) { st.kb.openErr = xErr }, why: "the keyboard map couldn't be opened"},
		{name: "no spare keys", value: testSecret, why: "the keyboard map has no spare keys for the value's characters"},
		{name: "binding refused", value: testSecret, spare: []byte{8, 248}, setup: func(st *secretTest) { st.kb.bindErr = xErr }, why: "the value's characters couldn't be bound to keys"},
		{name: "binding half done and stuck", value: testSecret, spare: []byte{8, 248}, setup: func(st *secretTest) {
			st.kb.bindErr, st.kb.bindsLeft, st.kb.restoreErr = xErr, 1, xErr
		}, why: "the value's characters couldn't be bound to keys", leftover: 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := newSecretTest(t, c.spare...)
			if c.setup != nil {
				c.setup(st)
			}
			rec := st.post(t, c.value)
			if rec.Code != http.StatusInternalServerError || rec.Body.String() != "nothing was typed: "+c.why+"\n" {
				t.Fatalf("%d %q", rec.Code, rec.Body)
			}
			if slices.ContainsFunc(*st.calls, func(c call) bool { return c.name != "keymap" }) {
				t.Errorf("ran %q", events(*st.calls))
			}
			if len(st.v.leftover) != c.leftover {
				t.Errorf("leftover %v, want %d runs", st.v.leftover, c.leftover)
			}
			st.noLeak(t, rec, c.value)
			if !st.v.mu.TryLock() || !st.v.live.mu.TryLock() {
				t.Error("a lock is still held")
			}
		})
	}
}

// Keys an earlier type left bound are put back before a value is typed,
// an ASCII one too.
func TestSecretEndpointRestoresLeftoverKeys(t *testing.T) {
	for _, value := range []string{"hunter2-Abc!", testSecret} {
		st := newSecretTest(t, 8, 153, 248)
		st.kb.restoreErr = errors.New("the X server sent error 2 for request 100")
		serveVisual(st.v, http.MethodPost, "/input/type", `{"text": "ž", "pace": "instant"}`)
		if len(st.v.leftover) != 1 {
			t.Fatalf("leftover %v", st.v.leftover)
		}
		st.kb.restoreErr = nil
		*st.calls = nil
		st.log.Reset()
		rec := st.post(t, value)
		got := events(*st.calls)
		if rec.Code != http.StatusNoContent || len(got) < 2 || !slices.Equal(got[:2], []string{"keymap open", "keymap change 8 1 0"}) || len(st.v.leftover) != 0 {
			t.Fatalf("%q: %d %s %q", value, rec.Code, rec.Body, got)
		}
		if got := st.typedStdin(); !slices.Equal(got, []string{value}) {
			t.Errorf("typed %q", got)
		}
		st.noLeak(t, rec, value)
	}
}

// Before binding, the live view's xdotool is ended, so a key the person
// sent has run, not still queued; an ASCII value with no keys left bound
// leaves it be.
func TestSecretEndpointDrainsTheLiveView(t *testing.T) {
	for _, c := range []struct {
		value  string
		closed int
	}{{"hunter2-Abc!", 0}, {testSecret, 1}} {
		st := newSecretTest(t, 8, 248)
		x := &closingXdotool{}
		st.v.live.start = func() (*xdo, error) { return x.proc(), nil }
		if rec := post(st.v.live.events, `[{"t":"keydown","k":"b"},{"t":"keyup","k":"b"}]`); rec.Code != http.StatusNoContent {
			t.Fatal(rec.Code)
		}
		if rec := st.post(t, c.value); rec.Code != http.StatusNoContent {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		if x.closed != c.closed {
			t.Errorf("%q: live xdotool closed %d times, want %d", c.value, x.closed, c.closed)
		}
	}
}

func TestSecretEndpointRefusesBadValuesUnread(t *testing.T) {
	st := newSecretTest(t, 8)
	for _, body := range []string{`{"value": "a\nb"}`, `{"value": ""}`, `not json s3cr3t`} {
		rec := serveVisual(st.v, http.MethodPost, "/input/secret", body)
		if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "s3cr3t") {
			t.Errorf("%q: %d %s", body, rec.Code, rec.Body)
		}
	}
	if len(*st.calls) != 0 {
		t.Errorf("ran %v for refused values", *st.calls)
	}
}
