package seedimport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

// The localStorage export reads Chromium's LevelDB offline, once the
// export browser has exited. The folder is browser-written, so it is
// treated as hostile, as the favicon reader treats its databases: copied
// through os.Root (regular files only, links never followed) into a
// private 0700 folder beside chrome/, with caps on size, entries and time,
// and only the copy is opened, read-only.

// LocalStorageScratchPrefix names the private copies of a profile's
// localStorage folder, made in its folder beside chrome/. Profile names
// can't start with a dot, and Reconcile sweeps any a crash left behind.
const LocalStorageScratchPrefix = ".lsexport-"

// localStorageDir is Chromium's localStorage LevelDB in a user data dir.
const localStorageDir = "Default/Local Storage/leveldb"

// Caps on what is read from a profile's localStorage.
type lsLimits struct {
	copyBytes int64         // the folder, copied
	entries   int           // LevelDB entries looked at
	decoded   int           // localStorage keys and values kept, as UTF-8
	timeout   time.Duration // the whole read, copy included
	hook      func()        // tests: runs for each LevelDB entry read
}

var defaultLSLimits = lsLimits{
	copyBytes: 64 << 20,
	entries:   200_000,
	decoded:   64 << 20,
	timeout:   10 * time.Second,
}

// Why localStorage was left out of an export. The words are shown to the
// admin; neither quotes anything read from the profile.
var (
	ErrLocalStorageTooLarge = errors.New("it's over the 64 MiB the export reads")
	ErrLocalStorageUnread   = errors.New("it couldn't be read")
)

// ReadLocalStorage reads every first-party http(s) origin's localStorage
// from chromeDir, a stopped browser's user data dir, through a private
// copy in scratchParent (the profile's folder), which it always removes,
// along with copies a crash left there. A profile that never stored
// anything gives none and no error. Any failure is ErrLocalStorageTooLarge
// or ErrLocalStorageUnread: the export then goes on with cookies alone.
func ReadLocalStorage(ctx context.Context, chromeDir, scratchParent string) ([]OriginStorage, error) {
	return readLocalStorage(ctx, chromeDir, scratchParent, defaultLSLimits)
}

// SweepLocalStorageCopies removes the localStorage copies a crash left in
// dir, a profile's folder.
func SweepLocalStorageCopies(dir string) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), LocalStorageScratchPrefix) {
			_ = os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
}

func readLocalStorage(ctx context.Context, chromeDir, scratchParent string, lim lsLimits) (out []OriginStorage, err error) {
	ctx, cancel := context.WithTimeout(ctx, lim.timeout)
	defer cancel()
	SweepLocalStorageCopies(scratchParent)
	root, err := os.OpenRoot(chromeDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil // never started
	}
	if err != nil {
		return nil, ErrLocalStorageUnread
	}
	defer func() { _ = root.Close() }()
	src, err := root.OpenRoot(localStorageDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil // no page stored anything
	}
	if err != nil {
		return nil, ErrLocalStorageUnread
	}
	defer func() { _ = src.Close() }()

	scratch, err := os.MkdirTemp(scratchParent, LocalStorageScratchPrefix)
	if err != nil {
		return nil, ErrLocalStorageUnread
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	if err := copyLevelDB(ctx, src, scratch, lim.copyBytes); err != nil {
		if errors.Is(err, ErrLocalStorageTooLarge) {
			return nil, err
		}
		return nil, ErrLocalStorageUnread
	}
	// The reader runs on its own goroutine so a panic in it, on a crafted
	// file, is recovered, and so the time cap holds even if it is stuck
	// inside LevelDB: it is then left to stop at its next entry (or when
	// its files are gone), and the copy is removed under it, which costs
	// nothing on Linux: it only ever reads.
	type result struct {
		out []OriginStorage
		err error
	}
	done := make(chan result, 1)
	go func() {
		var r result
		defer func() {
			if p := recover(); p != nil {
				r = result{err: ErrLocalStorageUnread}
			}
			done <- r
		}()
		r.out, r.err = readLevelDB(ctx, scratch, lim)
	}()
	var r result
	select {
	case r = <-done:
	case <-ctx.Done():
		return nil, ErrLocalStorageUnread
	}
	if r.err != nil {
		if errors.Is(r.err, ErrLocalStorageTooLarge) {
			return nil, r.err
		}
		return nil, ErrLocalStorageUnread
	}
	return r.out, nil
}

// copyLevelDB copies the regular files of src into dst, at most limit
// bytes in all. A link, folder, FIFO or device is refused, never followed:
// os.Root keeps a link from leading out, O_NOFOLLOW from being opened, and
// O_NONBLOCK keeps a FIFO from hanging the open.
func copyLevelDB(ctx context.Context, src *os.Root, dst string, limit int64) error {
	dir, err := src.Open(".")
	if err != nil {
		return err
	}
	entries, err := dir.ReadDir(-1)
	_ = dir.Close()
	if err != nil {
		return err
	}
	var total int64
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !e.Type().IsRegular() {
			return fmt.Errorf("%q isn't a file", e.Name())
		}
		n, err := copyRegular(src, e.Name(), filepath.Join(dst, e.Name()), limit-total)
		if err != nil {
			return err
		}
		total += n
	}
	return nil
}

func copyRegular(src *os.Root, name, dst string, budget int64) (int64, error) {
	f, err := src.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("%q isn't a file", name)
	}
	if info.Size() > budget {
		return 0, ErrLocalStorageTooLarge
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // dst is in our own scratch folder
	if err != nil {
		return 0, err
	}
	// A file still growing can't take more than the budget either.
	n, err := io.Copy(out, io.LimitReader(f, budget+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return n, err
	}
	if n > budget {
		return n, ErrLocalStorageTooLarge
	}
	return n, nil
}

// readLevelDB opens the copy at dir read-only and decodes its localStorage
// entries. Chromium's layout (components/services/storage/dom_storage):
//
//	VERSION                                  schema version
//	META:<storage key>, METAACCESS:<key>     per-origin bookkeeping
//	_<storage key>\x00<format><key bytes>    one item; the value is
//	                                         <format><value bytes>
//
// with format 0 for UTF-16LE and 1 for Latin-1. A first-party storage key
// is the origin itself; partitioned ones (third-party, or with a nonce)
// hold a '^' and are left out, as are non-http(s) origins
// (chrome-extension://). Entries that don't decode are skipped.
func readLevelDB(ctx context.Context, dir string, lim lsLimits) ([]OriginStorage, error) {
	db, err := leveldb.OpenFile(dir, &opt.Options{
		ReadOnly:               true,
		ErrorIfMissing:         true,
		OpenFilesCacheCapacity: 16,
	})
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	it := db.NewIterator(nil, nil)
	defer it.Release()

	byOrigin := map[string]*OriginStorage{}
	entries, decoded := 0, 0
	for it.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if entries++; entries > lim.entries {
			return nil, ErrLocalStorageTooLarge
		}
		if lim.hook != nil {
			lim.hook()
		}
		origin, reg, k, v, ok := decodeLSEntry(it.Key(), it.Value())
		if !ok {
			continue
		}
		o := byOrigin[origin]
		if o == nil {
			o = &OriginStorage{Origin: origin, RegDomain: reg, Entries: map[string]string{}}
			byOrigin[origin] = o
		}
		if old, had := o.Entries[k]; had {
			o.Bytes -= len(k) + len(old)
			decoded -= len(k) + len(old)
		}
		o.Entries[k] = v
		o.Bytes += len(k) + len(v)
		if decoded += len(k) + len(v); decoded > lim.decoded {
			return nil, ErrLocalStorageTooLarge
		}
	}
	if err := it.Error(); err != nil {
		return nil, err
	}
	out := make([]OriginStorage, 0, len(byOrigin))
	for _, o := range byOrigin {
		out = append(out, *o)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Origin < out[j].Origin })
	return out, nil
}

// decodeLSEntry decodes one LevelDB entry as a localStorage item, giving
// its normalized origin, registrable domain, key and value. ok is false
// for bookkeeping, partitioned, non-web and malformed entries.
func decodeLSEntry(key, value []byte) (origin, reg, k, v string, ok bool) {
	if len(key) < 2 || key[0] != '_' {
		return "", "", "", "", false // VERSION, META:, METAACCESS: and anything else
	}
	sep := -1
	for i := 1; i < len(key); i++ {
		if key[i] == 0 {
			sep = i
			break
		}
	}
	if sep < 0 {
		return "", "", "", "", false
	}
	storageKey := string(key[1:sep])
	if strings.Contains(storageKey, "^") {
		return "", "", "", "", false
	}
	lower := strings.ToLower(storageKey)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return "", "", "", "", false
	}
	origin, reg, err := validateOrigin(strings.TrimSuffix(storageKey, "/"))
	if err != nil {
		return "", "", "", "", false
	}
	k, okK := decodeLSString(key[sep+1:])
	v, okV := decodeLSString(value)
	if !okK || !okV {
		return "", "", "", "", false
	}
	return origin, reg, k, v, true
}

// decodeLSString decodes Chromium's <format><bytes> string encoding.
func decodeLSString(b []byte) (string, bool) {
	if len(b) == 0 {
		return "", false
	}
	switch b[0] {
	case 0: // UTF-16LE
		b = b[1:]
		if len(b)%2 != 0 {
			return "", false
		}
		u := make([]uint16, len(b)/2)
		for i := range u {
			u[i] = uint16(b[2*i]) | uint16(b[2*i+1])<<8
		}
		return string(utf16.Decode(u)), true
	case 1: // Latin-1
		r := make([]rune, len(b)-1)
		for i, c := range b[1:] {
			r[i] = rune(c)
		}
		return string(r), true
	default:
		return "", false
	}
}
