package seedimport

import (
	"context"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/syndtr/goleveldb/leveldb"
)

// The fixture in testdata/localstorage is a LevelDB laid out as Chromium's
// localStorage, written by writeLSFixture. Regenerate it with
//
//	go test ./internal/seedimport -run TestLocalStorageFixture -update-ls-fixture
var updateLSFixture = flag.Bool("update-ls-fixture", false, "rewrite testdata/localstorage")

const lsFixture = "testdata/localstorage"

func utf16le(s string) []byte {
	var b []byte
	for _, u := range utf16.Encode([]rune(s)) {
		b = append(b, byte(u), byte(u>>8))
	}
	return b
}

func lsKey(storageKey string, format byte, key []byte) []byte {
	return append(append([]byte("_"+storageKey+"\x00"), format), key...)
}

// lsFixtureEntries are the fixture's entries: what Chromium writes, and
// what a hostile profile could.
func lsFixtureEntries() [][2][]byte {
	latin1 := func(s string) []byte { return append([]byte{1}, s...) }
	utf := func(s string) []byte { return append([]byte{0}, utf16le(s)...) }
	return [][2][]byte{
		// Bookkeeping, skipped.
		{[]byte("VERSION"), []byte("1")},
		{[]byte("META:https://example.com"), []byte("\x08\x80\x02\x10\x05")},
		{[]byte("METAACCESS:https://example.com"), []byte("\x08\x01")},
		// Items kept.
		{lsKey("https://example.com", 1, []byte("latin")), latin1("caf\xe9")},
		{lsKey("https://example.com", 0, utf16le("clé ✓")), utf("naïve 😀")},
		{lsKey("http://localhost:8080", 1, []byte("theme")), latin1("navy")},
		{lsKey("https://Sub.Example.com", 1, []byte("k")), latin1("v")},
		{lsKey("https://example.com", 1, []byte("empty")), latin1("")},
		// Partitioned and non-web storage keys, skipped.
		{lsKey("https://a.example/^0https://b.example", 1, []byte("part")), latin1("CANARY_PARTITIONED")},
		{lsKey("https://a.example/^112345^267890", 1, []byte("nonce")), latin1("CANARY_NONCE")},
		{lsKey("chrome-extension://abcdefghijklmnop", 1, []byte("ext")), latin1("CANARY_EXTENSION")},
		{lsKey("file://", 1, []byte("f")), latin1("CANARY_FILE")},
		// Malformed, skipped.
		{[]byte("_https://example.com-no-separator"), latin1("CANARY_NOSEP")},
		{append([]byte("_https://example.com\x00\x00"), 'a', 'b', 'c'), latin1("CANARY_ODDKEY")},
		{lsKey("https://example.com", 1, []byte("oddvalue")), []byte{0, 'a'}},
		{lsKey("https://example.com", 7, []byte("format")), latin1("CANARY_FORMAT")},
		{lsKey("https://example.com", 1, []byte("novalue")), nil},
		{lsKey("https://exa mple.com", 1, []byte("host")), latin1("CANARY_HOST")},
		{lsKey("https://example.com/path", 1, []byte("path")), latin1("CANARY_PATH")},
		{lsKey("https://com", 1, []byte("suffix")), latin1("CANARY_SUFFIX")},
		{[]byte("_"), latin1("CANARY_SHORT")},
	}
}

var lsFixtureWant = []OriginStorage{
	{Origin: "http://localhost:8080", RegDomain: "localhost", Entries: map[string]string{"theme": "navy"}, Bytes: 9},
	{Origin: "https://example.com", RegDomain: "example.com", Entries: map[string]string{"latin": "café", "clé ✓": "naïve 😀", "empty": ""}, Bytes: 5 + 5 + 8 + 11 + 5},
	{Origin: "https://sub.example.com", RegDomain: "example.com", Entries: map[string]string{"k": "v"}, Bytes: 2},
}

// writeLSFixture writes the fixture with goleveldb: half compacted into a
// table, half left in the journal, as a browser that just closed leaves it.
func writeLSFixture(t *testing.T, dir string) {
	t.Helper()
	db, err := leveldb.OpenFile(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	entries := lsFixtureEntries()
	for i, e := range entries {
		if err := db.Put(e[0], e[1], nil); err != nil {
			t.Fatal(err)
		}
		if i == len(entries)/2 {
			if err := db.CompactRange(struct{ Start, Limit []byte }{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(dir, "LOCK"))
	_ = os.Remove(filepath.Join(dir, "LOG"))
}

func TestLocalStorageFixture(t *testing.T) {
	if *updateLSFixture {
		if err := os.RemoveAll(lsFixture); err != nil {
			t.Fatal(err)
		}
		writeLSFixture(t, lsFixture)
	}
	if _, err := os.Stat(filepath.Join(lsFixture, "CURRENT")); err != nil {
		t.Fatalf("fixture missing (regenerate with -update-ls-fixture): %v", err)
	}
}

// lsProfile makes a profile folder whose chrome/ holds the fixture, and
// returns the profile folder.
func lsProfile(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	dst := filepath.Join(dir, "chrome", localStorageDir)
	if err := os.MkdirAll(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(lsFixture)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(lsFixture, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, e.Name()), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func noCopiesLeft(t *testing.T, dir string) {
	t.Helper()
	if left, _ := filepath.Glob(filepath.Join(dir, LocalStorageScratchPrefix+"*")); len(left) > 0 {
		t.Fatalf("copies left behind: %v", left)
	}
}

func TestReadLocalStorageFixture(t *testing.T) {
	dir := lsProfile(t)
	// A copy a crash left behind is swept.
	if err := os.MkdirAll(filepath.Join(dir, LocalStorageScratchPrefix+"old", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	var scratchMode os.FileMode
	lim := defaultLSLimits
	lim.hook = func() {
		if scratchMode != 0 {
			return
		}
		copies, _ := filepath.Glob(filepath.Join(dir, LocalStorageScratchPrefix+"*"))
		if len(copies) != 1 {
			t.Errorf("copies while reading = %v, want 1 (the old one swept)", copies)
			return
		}
		if info, err := os.Stat(copies[0]); err == nil {
			scratchMode = info.Mode().Perm()
		}
	}
	got, err := readLocalStorage(context.Background(), filepath.Join(dir, "chrome"), dir, lim)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, lsFixtureWant) {
		t.Fatalf("got %+v\nwant %+v", got, lsFixtureWant)
	}
	if scratchMode != 0o700 {
		t.Fatalf("copy folder mode = %v, want 0700", scratchMode)
	}
	noCopiesLeft(t, dir)
	// The source is left as it was: only the copy was opened.
	if _, err := os.Stat(filepath.Join(dir, "chrome", localStorageDir, "LOCK")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the source folder was opened as a database: LOCK err=%v", err)
	}
}

// TestSweepLocalStorageCopiesOddFolderName: a profile folder whose name
// is a glob pattern still has its copies swept, and nothing else.
func TestSweepLocalStorageCopiesOddFolderName(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a[b]*")
	for _, d := range []string{LocalStorageScratchPrefix + "old", "chrome"} {
		if err := os.MkdirAll(filepath.Join(dir, d, "x"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	SweepLocalStorageCopies(dir)
	if _, err := os.Stat(filepath.Join(dir, LocalStorageScratchPrefix+"old")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("copy left behind: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "chrome", "x")); err != nil {
		t.Fatalf("swept the profile itself: %v", err)
	}
}

func TestReadLocalStorageNothingStored(t *testing.T) {
	dir := t.TempDir()
	// Never started: no chrome/.
	if got, err := ReadLocalStorage(context.Background(), filepath.Join(dir, "chrome"), dir); err != nil || got != nil {
		t.Fatalf("never started = %v, %v", got, err)
	}
	// Started, but no page stored anything.
	if err := os.MkdirAll(filepath.Join(dir, "chrome", "Default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadLocalStorage(context.Background(), filepath.Join(dir, "chrome"), dir); err != nil || got != nil {
		t.Fatalf("no localStorage = %v, %v", got, err)
	}
	noCopiesLeft(t, dir)
}

func TestReadLocalStorageCaps(t *testing.T) {
	cases := []struct {
		name string
		lim  func(*lsLimits)
		want error
	}{
		{"copy size", func(l *lsLimits) { l.copyBytes = 512 }, ErrLocalStorageTooLarge},
		{"entries", func(l *lsLimits) { l.entries = 3 }, ErrLocalStorageTooLarge},
		{"decoded size", func(l *lsLimits) { l.decoded = 8 }, ErrLocalStorageTooLarge},
		{"panic", func(l *lsLimits) { l.hook = func() { panic("crafted file") } }, ErrLocalStorageUnread},
		{"time", func(l *lsLimits) {
			l.timeout = 100 * time.Millisecond
			l.hook = func() { time.Sleep(time.Second) }
		}, ErrLocalStorageUnread},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := lsProfile(t)
			lim := defaultLSLimits
			tc.lim(&lim)
			start := time.Now()
			got, err := readLocalStorage(context.Background(), filepath.Join(dir, "chrome"), dir, lim)
			if !errors.Is(err, tc.want) || got != nil {
				t.Fatalf("got %v, %v; want %v", got, err, tc.want)
			}
			if took := time.Since(start); took > 900*time.Millisecond {
				t.Fatalf("took %s: the time cap didn't hold", took)
			}
			noCopiesLeft(t, dir)
		})
	}
}

func TestReadLocalStorageRefusesLinksAndOddFiles(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("CANARY_OUTSIDE_FILE"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Run("a link among the files", func(t *testing.T) {
		dir := lsProfile(t)
		if err := os.Symlink(secret, filepath.Join(dir, "chrome", localStorageDir, "000099.ldb")); err != nil {
			t.Fatal(err)
		}
		lim := defaultLSLimits
		lim.hook = func() { t.Error("the database was opened despite a link in the folder") }
		if got, err := readLocalStorage(context.Background(), filepath.Join(dir, "chrome"), dir, lim); !errors.Is(err, ErrLocalStorageUnread) || got != nil {
			t.Fatalf("got %v, %v", got, err)
		}
		noCopiesLeft(t, dir)
	})
	t.Run("the folder a link out", func(t *testing.T) {
		dir := t.TempDir()
		outside := lsProfile(t)
		if err := os.MkdirAll(filepath.Join(dir, "chrome", "Default", "Local Storage"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(outside, "chrome", localStorageDir), filepath.Join(dir, "chrome", localStorageDir)); err != nil {
			t.Fatal(err)
		}
		if got, err := ReadLocalStorage(context.Background(), filepath.Join(dir, "chrome"), dir); !errors.Is(err, ErrLocalStorageUnread) || got != nil {
			t.Fatalf("got %v, %v", got, err)
		}
		noCopiesLeft(t, dir)
	})
	t.Run("a folder among the files", func(t *testing.T) {
		dir := lsProfile(t)
		if err := os.Mkdir(filepath.Join(dir, "chrome", localStorageDir, "sub"), 0o700); err != nil {
			t.Fatal(err)
		}
		if got, err := ReadLocalStorage(context.Background(), filepath.Join(dir, "chrome"), dir); !errors.Is(err, ErrLocalStorageUnread) || got != nil {
			t.Fatalf("got %v, %v", got, err)
		}
		noCopiesLeft(t, dir)
	})
}

func TestReadLocalStorageGarbage(t *testing.T) {
	dir := lsProfile(t)
	src := filepath.Join(dir, "chrome", localStorageDir)
	entries, _ := os.ReadDir(src)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "MANIFEST") {
			if err := os.WriteFile(filepath.Join(src, e.Name()), []byte("not a manifest"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got, err := ReadLocalStorage(context.Background(), filepath.Join(dir, "chrome"), dir); !errors.Is(err, ErrLocalStorageUnread) || got != nil {
		t.Fatalf("got %v, %v", got, err)
	}
	noCopiesLeft(t, dir)
}

// TestLocalStorageErrorsQuoteNothing: an error never carries what was read.
func TestLocalStorageErrorsQuoteNothing(t *testing.T) {
	for _, err := range []error{ErrLocalStorageTooLarge, ErrLocalStorageUnread} {
		if strings.Contains(err.Error(), "CANARY") || strings.Contains(err.Error(), "example") {
			t.Fatalf("error quotes data: %v", err)
		}
	}
}

func TestDecodeLSString(t *testing.T) {
	for _, tc := range []struct {
		in   []byte
		want string
		ok   bool
	}{
		{append([]byte{0}, utf16le("a😀")...), "a😀", true},
		{[]byte{1, 0xe9, 0xff}, "éÿ", true},
		{[]byte{1}, "", true},
		{[]byte{0, 'a'}, "", false},
		{[]byte{2, 'a'}, "", false},
		{nil, "", false},
	} {
		got, ok := decodeLSString(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("decodeLSString(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}
