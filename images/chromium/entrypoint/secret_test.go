package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

const testSecret = `Pa$$ w0rd!"\é€`

func TestSecretCommandTakesTheValueOnStdinOnly(t *testing.T) {
	for _, c := range []struct{ value, delay string }{
		{"hunter2-Abc!", secretDelay},
		{testSecret, secretDelayNonASCII},
	} {
		cmd, err := secretCommand(c.value)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"xdotool", "type", "--clearmodifiers", "--delay", c.delay, "--file", "-"}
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

// secretVisual is a Visual-mode visual whose xdotool runs are recorded,
// the secret's by runSecret, and whose log is kept.
func secretVisual(t *testing.T, typeErr error) (*visual, *[]call, *[]*exec.Cmd, *bytes.Buffer) {
	t.Helper()
	v, calls := newTestVisual(false)
	v.secrets = true
	var log bytes.Buffer
	v.log = slog.New(slog.NewTextHandler(&log, nil))
	var cmds []*exec.Cmd
	v.runSecret = func(_ context.Context, cmd *exec.Cmd) error {
		cmds = append(cmds, cmd)
		*calls = append(*calls, call{"secret", nil})
		return typeErr
	}
	return v, calls, &cmds, &log
}

func TestSecretEndpoint(t *testing.T) {
	v, calls, cmds, log := secretVisual(t, nil)
	rec := serveVisual(v, http.MethodPost, "/input/secret", `{"value": "hunter2-Abc!"}`)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var got []string
	for _, c := range *calls {
		got = append(got, c.name+" "+strings.Join(c.args, " "))
	}
	want := []string{"xdotool key --clearmodifiers ctrl+a", "secret "}
	if !slices.Equal(got, want) {
		t.Errorf("ran %q, want %q", got, want)
	}
	if len(*cmds) != 1 {
		t.Fatalf("%d secret runs", len(*cmds))
	}
	b, _ := io.ReadAll((*cmds)[0].Stdin)
	if string(b) != "hunter2-Abc!" {
		t.Errorf("typed %q", b)
	}
	for _, c := range *calls {
		if strings.Contains(strings.Join(c.args, " "), "hunter2") {
			t.Errorf("the value is on a command line: %q", c.args)
		}
	}
	if strings.Contains(log.String(), "hunter2") {
		t.Errorf("the value was logged: %s", log)
	}

	// API mode has no such endpoint: it fills through CDP.
	api, _ := newTestVisual(false)
	if rec := serveVisual(api, http.MethodPost, "/input/secret", `{"value": "hunter2"}`); rec.Code != http.StatusNotFound {
		t.Errorf("API mode: %d", rec.Code)
	}
}

func TestSecretEndpointClearsTheFieldWhenTypingFails(t *testing.T) {
	v, calls, _, log := secretVisual(t, errors.New("xdotool: exit status 1"))
	rec := serveVisual(v, http.MethodPost, "/input/secret", `{"value": "hunter2-Abc!"}`)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "cleared") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "hunter2") || strings.Contains(log.String(), "hunter2") {
		t.Errorf("the value leaked: %s / %s", rec.Body, log)
	}
	var got []string
	for _, c := range *calls {
		if c.name == "xdotool" && c.args[0] == "keyup" {
			// The fixed release: every ASCII key, never the value's alone.
			if !slices.Equal(c.args, asciiRelease) {
				t.Errorf("release %q", c.args)
			}
			got = append(got, "release")
			continue
		}
		got = append(got, c.name+" "+strings.Join(c.args, " "))
	}
	want := []string{"xdotool key --clearmodifiers ctrl+a", "secret ", "release", "xdotool key --clearmodifiers ctrl+a", "xdotool key --clearmodifiers BackSpace"}
	if !slices.Equal(got, want) {
		t.Errorf("ran %q, want %q", got, want)
	}
}

func TestSecretEndpointRefusesBadValuesUnread(t *testing.T) {
	v, calls, _, _ := secretVisual(t, nil)
	for _, body := range []string{`{"value": "a\nb"}`, `{"value": ""}`, `not json s3cr3t`} {
		rec := serveVisual(v, http.MethodPost, "/input/secret", body)
		if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "s3cr3t") {
			t.Errorf("%q: %d %s", body, rec.Code, rec.Body)
		}
	}
	if len(*calls) != 0 {
		t.Errorf("ran %v for refused values", *calls)
	}
}
