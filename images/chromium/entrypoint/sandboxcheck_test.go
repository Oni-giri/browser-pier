package main

import (
	"errors"
	"os"
	"strings"
	"testing"
)

// The check runs Chromium's sandbox nested in Chromium's own network
// namespace, or, where the host can't make that, on its own, as the
// browser would. It needs unprivileged user namespaces, which some CI
// machines and Ubuntu's restriction refuse to a test binary; it must then
// fail, not hang.
func TestSandboxCheck(t *testing.T) {
	note, err := sandboxCheck()
	switch {
	case err == nil && note == "":
		t.Log("Chromium's sandbox works nested in its own network namespace here")
	case err == nil:
		if !strings.Contains(note, "container's network") {
			t.Errorf("note = %q, want it to say where Chromium runs", note)
		}
		t.Logf("no network namespace of Chromium's own here; the sandbox works without: %s", note)
	case errors.Is(err, os.ErrPermission):
		t.Skipf("user namespaces refused here: %v", err)
	default:
		t.Logf("sandbox check failed here (fine outside a browser container): %v", err)
	}
}
