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

// maxSecretRunes caps a value: at 50 ms a key, 256 characters take about
// 13 s, well inside the run's 30 s.
const maxSecretRunes = 256

// Delays between keys: 12 ms, as /input/type's; 50 ms when the value has
// non-ASCII characters, which xdotool binds to a spare key each, and
// which slow machines dropped at 12 ms.
const (
	secretDelay         = "12"
	secretDelayNonASCII = "50"
)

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
	delay := secretDelay
	for _, c := range value {
		if c > unicode.MaxASCII {
			delay = secretDelayNonASCII
			break
		}
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, err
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
	cmd := exec.Command("xdotool", "type", "--clearmodifiers", "--delay", delay, "--file", "-")
	cmd.Env = append(os.Environ(), "DISPLAY="+display, "LC_ALL=C.UTF-8")
	cmd.Stdin = pr
	return cmd, nil
}

// runSecretCommand starts cmd through the reaper, kills it after 30 s or
// when ctx ends, and waits for it. Its stderr is withheld: it can name
// typed keys.
func runSecretCommand(ctx context.Context, cmd *exec.Cmd) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if f, ok := cmd.Stdin.(*os.File); ok {
		defer func() { _ = f.Close() }()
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
// keyboard: ctrl+a to select what is there, then the value, which
// replaces it. v.mu is held for this one request (and the live view's
// input waits, as xdotool may bind keys meanwhile). If typing fails, the
// field is cleared (ctrl+a, BackSpace) before the answer, which says
// nothing of the value: a part of it is never left in the field.
func (v *visual) secret(w http.ResponseWriter, r *http.Request) {
	value, err := decodeSecret(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	cmd, err := secretCommand(value)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.live != nil {
		v.live.mu.Lock()
		defer v.live.mu.Unlock()
	}
	ctx := r.Context()
	if err := v.runAll(ctx, []xcmd{{args: []string{"key", "--clearmodifiers", "ctrl+a"}, release: []string{"keyup", "ctrl", "a"}}}, true); err != nil {
		if f, ok := cmd.Stdin.(*os.File); ok {
			_ = f.Close()
		}
		http.Error(w, "nothing was typed: selecting the field failed", http.StatusInternalServerError)
		return
	}
	if err := v.runSecret(ctx, cmd); err != nil {
		// Released, and cleared, whatever the caller does now.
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
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
