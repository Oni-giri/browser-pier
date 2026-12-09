package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"time"
	"unicode"
	"unicode/utf8"
)

// The secret endpoint: POST /input/secret types a value from the admin's
// vault (a password, a username, a TOTP code) into the field that has the
// keyboard, for a credential fill the person approved (internal/handoff).
// Only the orchestrator calls it, over the control socket; no agent route
// reaches it, and nothing of the value is ever logged, put in an error,
// or passed on a command line: xdotool reads it from its stdin
// (`type --file -`), so it never shows in /proc/<pid>/cmdline.

// maxSecretRunes caps a value: at 12 ms a key, 256 characters take about
// 3 s. A value with characters the keyboard map lacks is typed in
// stretches of at most 13 of them (the image's spare keys), each waiting
// 2 × 150 ms for the map (keymapSettle): 20 stretches at most, about 6 s
// more. Well inside secretTimeout.
const maxSecretRunes = 256

// secretDelay is the time between keys, as /input/type's at instant pace:
// characters the keyboard map lacks are bound to keys before xdotool
// starts (secret), so it types them as it types ASCII.
const secretDelay = "12"

// secretTimeout bounds typing one value, from selecting the field to the
// map put back, within the orchestrator's 40 s (sessions.secretWait).
const secretTimeout = 30 * time.Second

// errSecretValue never quotes the value.
var errSecretValue = errors.New(`want {"value": "..."}: 1 to 256 characters, with no line break, tab or other control character`)

// decodeSecret reads the request's value. Its errors never quote the body:
// encoding/json's can quote part of it.
func decodeSecret(r *http.Request) (string, error) {
	var in struct {
		Value string `json:"value"`
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 4<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil || dec.More() {
		return "", errSecretValue
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 4<<10))
	v := in.Value
	if v == "" || !utf8.ValidString(v) || utf8.RuneCountInString(v) > maxSecretRunes {
		return "", errSecretValue
	}
	for _, c := range v {
		// A line break could submit the form, a tab move to the next
		// field and type the rest there.
		if unicode.IsControl(c) || c == utf8.RuneError {
			return "", errSecretValue
		}
	}
	return v, nil
}

// secretCommand is the xdotool run that types value: the value on its
// stdin, with no trailing newline, and a UTF-8 locale, without which
// xdotool stops at the first non-ASCII character. Its arguments are fixed
// words. The caller closes cmd.Stdin once the command has started.
func secretCommand(value string) (*exec.Cmd, error) {
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, errors.New("couldn't hand the value to xdotool")
	}
	// A value of at most 1 KiB fits the pipe's buffer: written whole
	// before xdotool starts.
	_, err = io.WriteString(pw, value)
	if cerr := pw.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = pr.Close()
		return nil, errors.New("couldn't hand the value to xdotool")
	}
	cmd := exec.Command("xdotool", "type", "--clearmodifiers", "--delay", secretDelay, "--file", "-")
	cmd.Env = append(os.Environ(), "DISPLAY="+display, "LC_ALL=C.UTF-8")
	cmd.Stdin = pr
	return cmd, nil
}

// runSecretCommand starts cmd through the reaper, kills it when ctx ends
// (secretTimeout), and waits for it. Its stderr is withheld: it can name
// typed keys.
func runSecretCommand(ctx context.Context, cmd *exec.Cmd) error {
	if f, ok := cmd.Stdin.(*os.File); ok {
		defer func() { _ = f.Close() }()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	stderr, err := withheldStderr("xdotool")
	if err != nil {
		return err
	}
	defer func() { _ = stderr.Close() }()
	cmd.Stderr = stderr
	exited, err := procs.start(cmd)
	if err != nil {
		return errors.New("couldn't start xdotool")
	}
	defer context.AfterFunc(ctx, func() { _ = cmd.Process.Kill() })()
	if ws := <-exited; !ws.Exited() || ws.ExitStatus() != 0 {
		return fmt.Errorf("xdotool: %s", describe(ws))
	}
	return nil
}

// asciiRelease lets go of every key an "xdotool type" of ASCII text can
// hold if it is cut short, and Shift: a fixed list, never derived from the
// value, which mustn't reach a command line.
var asciiRelease = func() []string {
	var all []rune
	for c := rune(0x20); c < 0x7f; c++ {
		all = append(all, c)
	}
	return typeRelease(string(all))
}()

// secret types a value from the vault into the field that has the
// keyboard, with v.mu held for this one request, and the live view's
// input waiting: ctrl+a to select what is there, then the value, which
// replaces it. Characters the keyboard map lacks are bound to spare keys
// first, as typeMapped binds them (keymap.go): xdotool would bind each to
// a key for its press alone, and Chromium, reading the change late, drops
// some on a busy machine. A value with more of them than spare keys is
// typed in stretches, each bound in turn, the field selected once.
//
// A failure before anything is typed leaves the field as it was. One
// after it clears the field (ctrl+a, BackSpace) before the answer: a
// part of the value is never left in it. Every answer and log line is
// fixed words: never the value, nor how many characters it has or how
// many keys it took.
func (v *visual) secret(w http.ResponseWriter, r *http.Request) {
	value, err := decodeSecret(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.live != nil {
		v.live.mu.Lock()
		defer v.live.mu.Unlock()
	}
	ctx, cancel := context.WithTimeout(r.Context(), secretTimeout)
	defer cancel()
	untyped := func(why string) {
		v.log.Warn("a vault value wasn't typed", "why", why)
		http.Error(w, "nothing was typed: "+why, http.StatusInternalServerError)
	}
	text := []rune(value)
	mapped := needsKeymap(text)
	if v.live != nil && (mapped || len(v.leftover) > 0) {
		// The map is about to change: the live view's xdotool has run
		// what it was sent and holds no key first, as for typeMapped.
		if err := v.live.drain(); err != nil {
			untyped("the live view's keys couldn't be let go of")
			return
		}
	}
	if err := v.restoreLeftover(ctx); err != nil {
		untyped("keys an earlier type bound can't be put back")
		return
	}
	batches := []keyBatch{{text: text}}
	var bindKeys func(syms []uint32) (*binding, error)
	if mapped {
		conn, err := v.keymap(ctx)
		if err != nil {
			untyped("the keyboard map couldn't be opened")
			return
		}
		defer func() { _ = conn.Close() }()
		m, err := readKeyboardMap(conn)
		if err != nil {
			untyped("the keyboard map couldn't be read")
			return
		}
		spare := m.spare()
		if batches, err = planKeys(text, m.has, len(spare)); err != nil {
			untyped("the keyboard map has no spare keys for the value's characters")
			return
		}
		open := func() (keymapConn, error) { return v.keymap(context.WithoutCancel(ctx)) }
		bindKeys = func(syms []uint32) (*binding, error) { return bind(conn, open, m, spare, syms) }
	}
	for i, b := range batches {
		typed, err := v.secretBatch(ctx, b, bindKeys, i == 0)
		if err == nil {
			continue
		}
		if i == 0 && !typed {
			untyped(err.Error())
			return
		}
		v.clearSecret(ctx, w)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// The words of secretBatch's errors: fixed, as the answer says them.
var (
	errSecretBind    = errors.New("the value's characters couldn't be bound to keys")
	errSecretEnded   = errors.New("the request ended")
	errSecretSelect  = errors.New("selecting the field failed")
	errSecretRestore = errors.New("putting the keyboard map back failed")
)

// secretBatch types one stretch of a value: binds the keys its characters
// need (bindKeys), waits for Chromium to take the map, selects the field
// if selectField (the first stretch), types the stretch from xdotool's
// stdin, waits again and puts the map back, even if typing fails or
// panics. typed says whether xdotool may have typed any of it. Keys it
// can't put back are left for the next type (v.leftover), and fail this
// one. Its errors are secretBatch's fixed words.
func (v *visual) secretBatch(ctx context.Context, b keyBatch, bindKeys func([]uint32) (*binding, error), selectField bool) (typed bool, err error) {
	if len(b.bind) > 0 {
		bound, berr := bindKeys(b.bind)
		if berr != nil {
			if bound != nil {
				v.keepLeftover(bound)
			}
			return false, errSecretBind
		}
		defer func() {
			if typed {
				// Chromium reads the last keys with this map, not the next.
				time.Sleep(v.bindSettle)
			}
			if rerr := bound.restore(); rerr != nil {
				v.keepLeftover(bound)
				v.log.Warn("couldn't put the keyboard map back after typing a vault value")
				err = errors.Join(err, errSecretRestore)
			}
		}()
		if sleepCtx(ctx, v.bindSettle) != nil {
			return false, errSecretEnded
		}
	}
	if selectField {
		if v.runAll(ctx, []xcmd{{args: []string{"key", "--clearmodifiers", "ctrl+a"}, release: []string{"keyup", "ctrl", "a"}}}, true) != nil {
			return false, errSecretSelect
		}
	}
	cmd, err := secretCommand(string(b.text))
	if err != nil {
		return false, err
	}
	return true, v.runSecret(ctx, cmd)
}

// clearSecret answers a value typed in part, or perhaps in whole: it
// lets go of every ASCII key and Shift, clears the field (ctrl+a,
// BackSpace), whatever the caller does now, and says whether that
// worked. The keys a binding held were put back before (secretBatch).
func (v *visual) clearSecret(ctx context.Context, w http.ResponseWriter) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, _ = v.run(cctx, "xdotool", asciiRelease...)
	clearErr := v.runAll(cctx, []xcmd{
		{args: []string{"key", "--clearmodifiers", "ctrl+a"}, release: []string{"keyup", "ctrl", "a"}},
		{args: []string{"key", "--clearmodifiers", "BackSpace"}, release: []string{"keyup", "BackSpace"}},
	}, true)
	msg := "typing failed; the field was cleared"
	if clearErr != nil {
		msg = "typing failed, and clearing the field failed too: part of the value may be in it"
	}
	v.log.Warn("typing a vault value failed", "cleared", clearErr == nil)
	http.Error(w, msg, http.StatusInternalServerError)
}
