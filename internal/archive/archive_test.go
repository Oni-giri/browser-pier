package archive

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Oni-giri/browser-pier/internal/profiles"
)

const pass = "correct horse battery"

// profileDir is a stopped profile's folder, with what must and mustn't go.
func profileDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write := func(name, content string) {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("chrome/Default/Cookies", "session=abc")
	write("chrome/Default/Local Storage/leveldb/000003.log", "storage")
	write("chrome/Default/Cache/Cache_Data/data_0", "cache")
	write("chrome/.browserpier-mount", "s1")
	write("files/downloads/report.csv", "a,b")
	write("run/proxy.json", `{"password":"s3cret"}`)
	write("run/.browserpier-mount", "s1")
	// Recordings live in <data dir>/recordings, never here; even one put
	// here by hand isn't exported (PROJ-23).
	write("recordings/0123456789abcdef01234567/000001.mp4", "mp4")
	// Sound captures live in <data dir>/captures, never here; even one
	// put here by hand isn't exported.
	write("captures/0123456789abcdef01234567/cap1/0001.ogg", "ogg")
	if err := os.Symlink("/etc/passwd", filepath.Join(dir, "chrome/Default/link")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "chrome/Default/fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRoundTrip(t *testing.T) {
	src := profileDir(t)
	var buf bytes.Buffer
	m := Manifest{Version: "test", ExportedAt: time.Now(), Profile: Profile{Name: "google", DefaultMode: "visual", Width: 1440, Height: 900, Proxy: "http://u-{sticky}:p@proxy:1", StickyToken: "k3y9x2m1", Pace: "instant"}}
	if err := Export(&buf, src, m, pass); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(buf.Bytes(), []byte("session=abc")) || bytes.Contains(buf.Bytes(), []byte("p@proxy")) || bytes.Contains(buf.Bytes(), []byte("k3y9x2m1")) {
		t.Fatal("the archive isn't encrypted")
	}
	dest := filepath.Join(t.TempDir(), "imported")
	got, err := Import(bytes.NewReader(buf.Bytes()), pass, dest, DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Profile, m.Profile) || got.Format != Format {
		t.Fatalf("manifest %+v", got)
	}
	for name, want := range map[string]string{
		"chrome/Default/Cookies":                          "session=abc",
		"chrome/Default/Local Storage/leveldb/000003.log": "storage",
		"files/downloads/report.csv":                      "a,b",
	} {
		if b, err := os.ReadFile(filepath.Join(dest, name)); err != nil || string(b) != want {
			t.Errorf("%s: %q, %v", name, b, err)
		}
	}
	for _, name := range []string{"run", "chrome/Default/Cache", "chrome/.browserpier-mount", "chrome/Default/link", "chrome/Default/fifo", "recordings", "captures"} {
		if _, err := os.Lstat(filepath.Join(dest, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s was carried over", name)
		}
	}
}

// TestRoundTripCarriesTheIcon: the main site, the fallback icon and the
// cached icon go with the profile; the icon comes back drawn again.
func TestRoundTripCarriesTheIcon(t *testing.T) {
	src := profileDir(t)
	var icon bytes.Buffer
	if err := png.Encode(&icon, image.NewNRGBA(image.Rect(0, 0, 16, 16))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "icon.png"), icon.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	m := Manifest{Profile: Profile{Name: "mail", Site: "mail.google.com", SiteInferred: "google.com", IconGlyph: "envelope", IconColor: "sky"}}
	var buf bytes.Buffer
	if err := Export(&buf, src, m, pass); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "imported")
	got, err := Import(&buf, pass, dest, DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	p := got.Profile
	if p.Site != "mail.google.com" || p.SiteInferred != "google.com" || p.IconGlyph != "envelope" || p.IconColor != "sky" {
		t.Fatalf("profile %+v", p)
	}
	b, err := os.ReadFile(filepath.Join(dest, "icon.png"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(b))
	if err != nil || cfg.Width != 64 || cfg.Height != 64 {
		t.Fatalf("imported icon: %+v, %v; want a 64×64 PNG", cfg, err)
	}
	if !bytes.Equal(p.Icon, b) {
		t.Fatal("the manifest's icon isn't the one written")
	}
}

// TestImportDropsABadIcon: an icon that isn't an image doesn't land in
// the profile, and doesn't stop the import.
func TestImportDropsABadIcon(t *testing.T) {
	src := profileDir(t)
	if err := os.WriteFile(filepath.Join(src, "icon.png"), []byte(`<svg onload="alert(1)"/>`), 0o600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := Export(&buf, src, Manifest{}, pass); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "imported")
	got, err := Import(&buf, pass, dest, DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if got.Profile.Icon != nil {
		t.Fatal("kept a bad icon")
	}
	if _, err := os.Stat(filepath.Join(dest, "icon.png")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wrote a bad icon: %v", err)
	}
}

// An upload still being written is left out: it would import as a
// stray partial file.
func TestExportSkipsUploadsInProgress(t *testing.T) {
	dir := profileDir(t)
	if err := os.MkdirAll(filepath.Join(dir, "files/uploads"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "files/uploads/.upload-123"), []byte("part"), 0o600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := Export(&buf, dir, Manifest{}, pass); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "x")
	if _, err := Import(&buf, pass, dest, DefaultLimits); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dest, "files/uploads/.upload-123")); err == nil {
		t.Fatal("exported an upload in progress")
	}
}

func TestExportRefusesAShortPassphrase(t *testing.T) {
	if err := Export(&bytes.Buffer{}, profileDir(t), Manifest{}, "short"); err == nil {
		t.Fatal("exported with a short passphrase")
	}
	if err := Export(&bytes.Buffer{}, profileDir(t), Manifest{}, strings.Repeat("x", MaxPassphrase+1)); err == nil {
		t.Fatal("exported with a passphrase no import takes")
	}
}

func TestWrongPassphrase(t *testing.T) {
	var buf bytes.Buffer
	if err := Export(&buf, profileDir(t), Manifest{}, pass); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "x")
	if _, err := Import(&buf, "not the passphrase", dest, DefaultLimits); !errors.Is(err, ErrWrongPassphrase) {
		t.Fatalf("wrong passphrase: %v", err)
	}
	if _, err := Import(strings.NewReader("not an archive at all"), pass, dest, DefaultLimits); !errors.Is(err, ErrWrongPassphrase) {
		t.Fatalf("not an archive: %v", err)
	}
}

// crafted builds an encrypted archive from raw tar entries.
func crafted(t *testing.T, entries []tar.Header, body []byte) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	r, _ := age.NewScryptRecipient(pass)
	r.SetWorkFactor(10)
	enc, _ := age.Encrypt(&buf, r)
	gz := gzip.NewWriter(enc)
	tw := tar.NewWriter(gz)
	_ = writeManifest(tw, Manifest{Format: Format})
	for _, h := range entries {
		h := h
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			_, _ = tw.Write(body[:h.Size])
		}
	}
	_ = tw.Close()
	_ = gz.Close()
	_ = enc.Close()
	return &buf
}

func TestImportRefusesWhatAnExportNeverHolds(t *testing.T) {
	body := []byte("x")
	for name, h := range map[string]tar.Header{
		"parent":      {Name: "chrome/../../evil", Typeflag: tar.TypeReg, Size: 1, Mode: 0o600},
		"absolute":    {Name: "/tmp/evil", Typeflag: tar.TypeReg, Size: 1, Mode: 0o600},
		"elsewhere":   {Name: "run/proxy.json", Typeflag: tar.TypeReg, Size: 1, Mode: 0o600},
		"captures":    {Name: "captures/s1/c1/0001.ogg", Typeflag: tar.TypeReg, Size: 1, Mode: 0o600},
		"symlink":     {Name: "chrome/link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
		"hardlink":    {Name: "chrome/hard", Typeflag: tar.TypeLink, Linkname: "chrome/x"},
		"fifo":        {Name: "chrome/fifo", Typeflag: tar.TypeFifo},
		"not clean":   {Name: "chrome//x", Typeflag: tar.TypeReg, Size: 1, Mode: 0o600},
		"backslashes": {Name: `chrome\..\x`, Typeflag: tar.TypeReg, Size: 1, Mode: 0o600},
		"chrome file": {Name: "chrome", Typeflag: tar.TypeReg, Size: 1, Mode: 0o600},
		"files file":  {Name: "files", Typeflag: tar.TypeReg, Size: 1, Mode: 0o600},
	} {
		dest := filepath.Join(t.TempDir(), "x")
		if _, err := Import(crafted(t, []tar.Header{h}, body), pass, dest, DefaultLimits); err == nil {
			t.Errorf("%s: imported", name)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(dest), "evil")); err == nil {
			t.Errorf("%s: wrote outside dest", name)
		}
	}
}

func TestImportLimits(t *testing.T) {
	big := make([]byte, 4<<20)
	lim := DefaultLimits
	lim.MaxBytes = 1 << 20
	dest := filepath.Join(t.TempDir(), "x")
	if _, err := Import(crafted(t, []tar.Header{{Name: "chrome/big", Typeflag: tar.TypeReg, Size: int64(len(big)), Mode: 0o600}}, big), pass, dest, lim); err == nil || !strings.Contains(err.Error(), "MiB") {
		t.Fatalf("over the size cap: %v", err)
	}
	lim = DefaultLimits
	lim.MaxEntries = 3
	var many []tar.Header
	for i := range 5 {
		many = append(many, tar.Header{Name: "chrome/d" + string(rune('a'+i)), Typeflag: tar.TypeDir, Mode: 0o700})
	}
	dest = filepath.Join(t.TempDir(), "y")
	if _, err := Import(crafted(t, many, nil), pass, dest, lim); err == nil {
		t.Fatal("over the entry cap")
	}
	// One header making many folders counts each of them.
	dest = filepath.Join(t.TempDir(), "z")
	if _, err := Import(crafted(t, []tar.Header{{Name: "chrome/a/b/c/", Typeflag: tar.TypeDir, Mode: 0o700}}, nil), pass, dest, lim); err == nil {
		t.Fatal("one deep folder past the entry cap")
	}
	if _, err := os.Stat(filepath.Join(dest, "chrome/a/b/c")); err == nil {
		t.Fatal("made a folder past the entry cap")
	}
}

// PAX records the tar reader consumes itself count against the archive's
// size, though no entry or file size shows them.
func TestImportBoundsTarMetadata(t *testing.T) {
	lim := DefaultLimits
	lim.MaxBytes, lim.MaxEntries = 1<<10, 2
	h := tar.Header{Name: "chrome/", Typeflag: tar.TypeDir, Mode: 0o700, Format: tar.FormatPAX,
		PAXRecords: map[string]string{"BROWSERPIER.pad": strings.Repeat("x", 900<<10)}}
	h2 := h
	h2.Name = "files/"
	_, err := Import(crafted(t, []tar.Header{h, h2}, nil), pass, filepath.Join(t.TempDir(), "x"), lim)
	if err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("PAX padding past the budget: %v", err)
	}
}

func TestImportRefusesAnExpensivePassphraseHeader(t *testing.T) {
	var buf bytes.Buffer
	r, _ := age.NewScryptRecipient(pass)
	r.SetWorkFactor(maxWorkFactor + 1)
	enc, _ := age.Encrypt(&buf, r)
	_ = enc.Close()
	if _, err := Import(&buf, pass, filepath.Join(t.TempDir(), "x"), DefaultLimits); err == nil {
		t.Fatal("decrypted a header past the work factor cap")
	}
}

// A profile never started has no folder: it exports as its settings.
func TestExportAProfileThatNeverRan(t *testing.T) {
	var buf bytes.Buffer
	m := Manifest{Profile: Profile{Name: "new"}}
	if err := Export(&buf, filepath.Join(t.TempDir(), "missing"), m, pass); err != nil {
		t.Fatal(err)
	}
	got, err := Import(&buf, pass, filepath.Join(t.TempDir(), "x"), DefaultLimits)
	if err != nil || got.Profile.Name != "new" {
		t.Fatalf("import: %+v, %v", got, err)
	}
}

// A crafted deep path is refused at once, not walked level by level.
func TestImportRefusesDeepPaths(t *testing.T) {
	deep := "chrome/" + strings.Repeat("d/", 5000)
	start := time.Now()
	_, err := Import(crafted(t, []tar.Header{{Name: deep, Typeflag: tar.TypeDir, Mode: 0o700}}, nil), pass, filepath.Join(t.TempDir(), "x"), DefaultLimits)
	if err == nil || time.Since(start) > 3*time.Second || len(err.Error()) > 200 {
		t.Fatalf("deep path: %v after %s", err, time.Since(start))
	}
}

// TestImportAnArchiveWithoutAStickyToken: an archive from before
// PROJ-153 has a proxy but no sticky_token; it still imports, with none.
// Nor has it a pace, which imports as human.
func TestImportAnArchiveWithoutAStickyToken(t *testing.T) {
	old := []byte(`{"format": 1, "browserpier_version": "1.0.0", "exported_at": "2026-01-02T03:04:05Z",
		"profile": {"name": "google", "default_mode": "visual", "auto_stop_minutes": 15, "width": 1440, "height": 900,
		"proxy": "http://u:p@proxy:1", "handoff_policy": "pin"}}`)
	var buf bytes.Buffer
	r, _ := age.NewScryptRecipient(pass)
	r.SetWorkFactor(10)
	enc, _ := age.Encrypt(&buf, r)
	gz := gzip.NewWriter(enc)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "manifest.json", Mode: 0o600, Size: int64(len(old)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write(old)
	_ = tw.Close()
	_ = gz.Close()
	_ = enc.Close()
	got, err := Import(&buf, pass, filepath.Join(t.TempDir(), "x"), DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if got.Profile.Proxy != "http://u:p@proxy:1" || got.Profile.StickyToken != "" {
		t.Fatalf("profile %+v", got.Profile)
	}
	// Nor a pace: its profile keeps the human pace it had.
	if got.Profile.Pace != "human" {
		t.Fatalf("pace %q, want human", got.Profile.Pace)
	}
}

// TestArchiveNeverExportsOrImportsAllowSoundCapture verifies that an
// exported manifest never includes allow_sound_capture (or record), and
// that a crafted archive setting allow_sound_capture: true cannot turn it
// on when imported.
func TestArchiveNeverExportsOrImportsAllowSoundCapture(t *testing.T) {
	// Export never writes allow_sound_capture or record into manifest.json.
	var exported bytes.Buffer
	m := Manifest{Version: "test", ExportedAt: time.Now(), Profile: Profile{
		Name: "video", DefaultMode: "visual", AutoStopMinutes: 15, Width: 1440, Height: 900, HandoffPolicy: "pin",
	}}
	if err := Export(&exported, profileDir(t), m, pass); err != nil {
		t.Fatal(err)
	}
	id, err := age.NewScryptIdentity(pass)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := age.Decrypt(bytes.NewReader(exported.Bytes()), id)
	if err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(dec)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	h, err := tr.Next()
	if err != nil || h.Name != "manifest.json" {
		t.Fatalf("first entry = %v, %v", h, err)
	}
	rawManifest, err := io.ReadAll(tr)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"allow_sound_capture", "AllowSoundCapture", `"record"`, "record_sessions"} {
		if strings.Contains(string(rawManifest), forbidden) {
			t.Errorf("exported manifest contains %s:\n%s", forbidden, rawManifest)
		}
	}

	// Crafted manifest trying to enable allow_sound_capture and record.
	craftedManifest := []byte(`{"format": 1, "browserpier_version": "1.0.0", "exported_at": "2026-01-02T03:04:05Z",
		"profile": {"name": "video", "default_mode": "visual", "auto_stop_minutes": 15, "width": 1440, "height": 900,
		"handoff_policy": "pin", "allow_sound_capture": true, "record": true, "record_sessions": true}}`)
	var buf bytes.Buffer
	r, _ := age.NewScryptRecipient(pass)
	r.SetWorkFactor(10)
	enc, _ := age.Encrypt(&buf, r)
	gw := gzip.NewWriter(enc)
	tw := tar.NewWriter(gw)
	if err := tw.WriteHeader(&tar.Header{Name: "manifest.json", Mode: 0o600, Size: int64(len(craftedManifest)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write(craftedManifest)
	_ = tw.Close()
	_ = gw.Close()
	_ = enc.Close()

	got, err := Import(&buf, pass, filepath.Join(t.TempDir(), "x"), DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	reencoded, err := json.Marshal(got.Profile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(reencoded), "allow_sound_capture") {
		t.Fatalf("imported manifest profile carried allow_sound_capture: %s", reencoded)
	}
	p := profiles.New(got.Profile.Name)
	p.DefaultMode = profiles.Mode(got.Profile.DefaultMode)
	p.AutoStop = time.Duration(got.Profile.AutoStopMinutes) * time.Minute
	p.Width, p.Height = got.Profile.Width, got.Profile.Height
	p.HandoffPolicy = profiles.HandoffPolicy(got.Profile.HandoffPolicy)
	if p.AllowSoundCapture {
		t.Fatal("imported profile has AllowSoundCapture=true")
	}
	if p.Record {
		t.Fatal("imported profile has Record=true")
	}
}

// TestRoundTripCarriesLoginLinksOnly: an archive carries a profile's vault
// logins as item IDs and labels, nothing else of them.
func TestRoundTripCarriesLoginLinksOnly(t *testing.T) {
	logins := []Login{{ItemID: "aaaaaaaa-0000-4000-8000-000000000001", Label: "login 1"}}
	m := Manifest{Version: "test", ExportedAt: time.Now(), Profile: Profile{Name: "mail", DefaultMode: "visual", Width: 1440, Height: 900, Logins: logins}}
	var buf bytes.Buffer
	if err := Export(&buf, profileDir(t), m, pass); err != nil {
		t.Fatal(err)
	}
	got, err := Import(bytes.NewReader(buf.Bytes()), pass, filepath.Join(t.TempDir(), "imported"), DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Profile.Logins, logins) {
		t.Fatalf("logins %+v", got.Profile.Logins)
	}
	raw, err := json.Marshal(got.Profile.Logins[0])
	if err != nil || string(raw) != `{"item_id":"aaaaaaaa-0000-4000-8000-000000000001","label":"login 1"}` {
		t.Fatalf("a login is written as %s", raw)
	}
	// A profile without one writes no logins key at all.
	b, _ := json.Marshal(Profile{Name: "x"})
	if strings.Contains(string(b), "logins") {
		t.Fatalf("an unlinked profile: %s", b)
	}
}
