package diskspace

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestFree(t *testing.T) {
	base := t.TempDir()

	statfsBytes := func(t *testing.T, p string) (int64, int64) {
		t.Helper()
		var st syscall.Statfs_t
		if err := syscall.Statfs(p, &st); err != nil {
			t.Fatalf("syscall.Statfs(%q): %v", p, err)
		}
		return int64(st.Bavail) * int64(st.Bsize), int64(st.Bsize)
	}
	assertNearStatfs := func(t *testing.T, got int64, refPath string) {
		t.Helper()
		want, bsize := statfsBytes(t, refPath)
		if got <= 0 {
			t.Fatalf("Free() = %d, want > 0", got)
		}
		if bsize > 0 && got%bsize != 0 {
			t.Fatalf("Free() = %d, not a multiple of block size %d", got, bsize)
		}
		diff := got - want
		if diff < 0 {
			diff = -diff
		}
		tol := max(int64(128<<20), want/10)
		if diff > tol {
			t.Fatalf("Free() = %d, want near %d (diff %d > tol %d)", got, want, diff, tol)
		}
	}

	t.Run("existing directory", func(t *testing.T) {
		got, err := Free(base)
		if err != nil {
			t.Fatalf("Free(%q) error = %v", base, err)
		}
		assertNearStatfs(t, got, base)
	})

	t.Run("missing single directory", func(t *testing.T) {
		missing := filepath.Join(base, "child")
		got, err := Free(missing)
		if err != nil {
			t.Fatalf("Free(%q) error = %v", missing, err)
		}
		assertNearStatfs(t, got, base)
		if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Free created %q: stat err = %v", missing, err)
		}
	})

	t.Run("missing deeply nested directory", func(t *testing.T) {
		nested := filepath.Join(base, "a", "b", "c", "d")
		got, err := Free(nested)
		if err != nil {
			t.Fatalf("Free(%q) error = %v", nested, err)
		}
		assertNearStatfs(t, got, base)
	})

	t.Run("missing directory with trailing slash", func(t *testing.T) {
		nested := filepath.Join(base, "x", "y") + "/"
		got, err := Free(nested)
		if err != nil {
			t.Fatalf("Free(%q) error = %v", nested, err)
		}
		assertNearStatfs(t, got, base)
	})

	t.Run("path traversing regular file returns ENOTDIR", func(t *testing.T) {
		reg := filepath.Join(base, "regular-file")
		if err := os.WriteFile(reg, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{
			reg + "/",
			filepath.Join(reg, "child"),
			filepath.Join(reg, "child", "deep"),
		} {
			got, err := Free(bad)
			if !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("Free(%q) err = %v, want ENOTDIR", bad, err)
			}
			if got != 0 {
				t.Fatalf("Free(%q) = %d, want 0 on error", bad, got)
			}
		}
	})

	t.Run("invalid NUL path returns EINVAL", func(t *testing.T) {
		bad := filepath.Join(base, "bad\x00path")
		got, err := Free(bad)
		if !errors.Is(err, syscall.EINVAL) {
			t.Fatalf("Free(%q) err = %v, want EINVAL", bad, err)
		}
		if got != 0 {
			t.Fatalf("Free(%q) = %d, want 0 on error", bad, got)
		}
	})

	t.Run("empty path walks to current directory via path.Dir", func(t *testing.T) {
		got, err := Free("")
		if err != nil {
			t.Fatalf("Free(\"\") error = %v", err)
		}
		assertNearStatfs(t, got, ".")
	})

	t.Run("relative missing path walks to current directory via path.Dir", func(t *testing.T) {
		got, err := Free("definitely-does-not-exist-dir/sub")
		if err != nil {
			t.Fatalf("Free(relative) error = %v", err)
		}
		assertNearStatfs(t, got, ".")
	})
}
