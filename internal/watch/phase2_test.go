package watch

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Oni-giri/browser-pier/internal/files"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

func TestSound(t *testing.T) {
	for _, c := range []struct {
		body string
		want float64
		ok   bool
	}{
		{`{"peak_db":-20.5,"levels":5,"playing":true}`, -20.5, true},
		{`{"peak_db":-200,"levels":1,"playing":true}`, -200, true},
		{`{"peak_db":-200,"levels":0,"playing":true}`, -200, true}, // nothing played: silence
		{`{"peak_db":-200,"levels":0}`, 0, false},                  // never played: unknown, not silence
		{`{"levels":3}`, 0, false},
		{`not json`, 0, false},
	} {
		b := newBrowser(t, nil, map[string]http.HandlerFunc{"/audio/level": serves(c.body)})
		got, err := b.src.Sound(context.Background(), visualSession, 1500*time.Millisecond)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("%s: %v, %v", c.body, got, err)
		}
		if asked := b.asked(); !slices.Equal(asked, []string{"/audio/level?ms=1500"}) {
			t.Errorf("asked %v", asked)
		}
	}
	b := newBrowser(t, nil, nil) // an image from before /audio/level
	if _, err := b.src.Sound(context.Background(), apiSession, time.Second); err == nil {
		t.Error("a 404 read as a level")
	}
}

func TestChoosers(t *testing.T) {
	b := newBrowser(t, nil, map[string]http.HandlerFunc{"/chooser": serves(
		`{"choosers":[{"id":"c3","multiple":false,"accept":["*.pdf"]},{"id":"<script>"},{"id":"c12","multiple":true}]}`)})
	ids, err := b.src.Choosers(context.Background(), apiSession)
	if err != nil || !slices.Equal(ids, []string{"c3", "c12"}) {
		t.Fatalf("%v, %v", ids, err)
	}
	b = newBrowser(t, nil, map[string]http.HandlerFunc{"/chooser": serves(`{"choosers":[]}`)})
	if ids, err := b.src.Choosers(context.Background(), apiSession); err != nil || ids == nil || len(ids) != 0 {
		t.Fatalf("none open: %v, %v", ids, err)
	}
	b = newBrowser(t, nil, map[string]http.HandlerFunc{"/chooser": func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no portal", http.StatusServiceUnavailable)
	}})
	if _, err := b.src.Choosers(context.Background(), apiSession); err == nil {
		t.Fatal("no portal read as no chooser")
	}
}

func TestDownloads(t *testing.T) {
	dir := t.TempDir()
	downloads := filepath.Join(dir, "google", files.Downloads)
	if err := os.MkdirAll(downloads, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name string) {
		if err := os.WriteFile(filepath.Join(downloads, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("report.csv")
	write("half.pdf.crdownload")
	write(".org.chromium.Chromium.abc")
	write("two\nlines\u200b.txt")
	write(strings.Repeat("é", 125) + ".bin") // 254 bytes: over the cap
	if err := os.Symlink("/etc/passwd", filepath.Join(downloads, "link")); err != nil {
		t.Fatal(err)
	}
	src := &Sources{}
	if _, err := src.Downloads(context.Background(), apiSession); err == nil {
		t.Fatal("read downloads with no files store")
	}
	src.With(nil, nil, files.New(func(p string) string { return filepath.Join(dir, p) }, 0, os.Getuid(), os.Getgid()))
	got, err := src.Downloads(context.Background(), apiSession)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range got {
		names = append(names, f.Name)
		if len(f.Name) > maxFileName+len("…") || !utf8.ValidString(f.Name) {
			t.Errorf("name too long or cut mid-character: %q", f.Name)
		}
	}
	slices.Sort(names)
	if len(names) != 3 || names[0] != "report.csv" || names[1] != "two lines.txt" || !strings.HasSuffix(names[2], "…") {
		t.Fatalf("names %q: want finished regular files only, cleaned", names)
	}
}

func TestElementsAndSnapshotsByMode(t *testing.T) {
	src := &Sources{sock: func(string) string { return "/nonexistent" }}
	if _, err := src.Elements(context.Background(), apiSession, []string{"role=button"}); err == nil {
		t.Error("API-mode elements read without the page tools")
	}
	if _, err := src.Snapshot(context.Background(), apiSession, 1); err == nil {
		t.Error("an API-mode snapshot read without the page tools")
	}
	if _, err := src.Snapshot(context.Background(), visualSession, 1); err == nil {
		t.Error("a Visual-mode snapshot read without the tree")
	}
	if err := src.CheckElement(profiles.ModeVisual, "role=generic"); err == nil {
		t.Error("Visual mode takes role=generic")
	}
	if err := src.CheckElement(profiles.ModeVisual, "text=Save"); err == nil {
		t.Error("Visual mode takes text=")
	}
	if err := src.CheckElement(profiles.ModeAPI, `text=Save >> nth=1`); err != nil {
		t.Errorf("API mode refuses act's targets: %v", err)
	}
	if err := src.CheckElement(profiles.ModeAPI, `role=nonsense`); err == nil {
		t.Error("API mode takes a role it doesn't know")
	}
}

// Visual mode's element looks read the tree, never CDP.
func TestVisualElementsNeverSpeakCDP(t *testing.T) {
	b := newBrowser(t, nil, map[string]http.HandlerFunc{
		"/tree": serves(`{"doc":{"app":":1.0","id":"/d"},"whole":true,"nodes":[{"parent":-1,"role":43,"states":1073741824,"name":"Save"}]}`),
	})
	got, err := b.src.Elements(context.Background(), visualSession, []string{`role=button[name="save"]`, "role=link"})
	if err != nil || !got.Complete || !slices.Equal(got.Found, []bool{true, false}) {
		t.Fatalf("%+v, %v", got, err)
	}
	if b.Dials() != 0 {
		t.Errorf("%d CDP connections", b.Dials())
	}
	var _ sessions.WatchSources = b.src
}
