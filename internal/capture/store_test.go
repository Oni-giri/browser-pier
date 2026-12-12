package capture

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

const (
	testProf  = "work"
	testSess  = "0123456789abcdef01234567"
	testSess2 = "fedcba9876543210fedcba98"
	testCap1  = "111111111111111111111111"
	testCap2  = "222222222222222222222222"
	testCap3  = "333333333333333333333333"
)

func newTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "captures")
	st := NewStore(dir, slog.New(slog.DiscardHandler))
	st.Free = func() (int64, error) { return 1 << 40, nil }
	t.Cleanup(st.Close)
	return st, dir
}

func seedCapture(t *testing.T, st *Store, prof, sess, cid string, state State, started time.Time, ended *time.Time, payloadBytes int) {
	t.Helper()
	info := CaptureInfo{
		ID:         cid,
		SessionID:  sess,
		Profile:    prof,
		TokenID:    "tok1",
		TokenName:  "agent-a",
		State:      StateRunning,
		StartedAt:  started,
		MaxMinutes: 45,
		Segments:   []Segment{},
	}
	if err := st.createCapture(info); err != nil {
		t.Fatal(err)
	}
	if payloadBytes > 0 {
		d, err := st.createSegment(prof, sess, cid, bytes.Repeat([]byte{'a'}, payloadBytes))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.commit(started, started.Add(time.Second), nil, 1); err != nil {
			t.Fatal(err)
		}
	}
	if state == StateEnded {
		if _, err := st.updateCaptureState(prof, sess, cid, StateEnded, ended, "stopped", 1, nil); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStorePermissionsAndAtomicSegmentVisibility(t *testing.T) {
	st, dir := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	info := CaptureInfo{
		ID:         testCap1,
		SessionID:  testSess,
		Profile:    testProf,
		TokenID:    "tok1",
		State:      StateRunning,
		StartedAt:  now,
		MaxMinutes: 45,
		Segments:   []Segment{},
	}
	if err := st.createCapture(info); err != nil {
		t.Fatal(err)
	}

	data := append(testOggHeaders(1), testAudioPage(1, 2, 'Z', 100)...)
	d, err := st.createSegment(testProf, testSess, testCap1, data)
	if err != nil {
		t.Fatal(err)
	}

	// While still .part, OpenSegment must refuse it.
	if _, _, err := st.OpenSegment(testProf, testSess, testCap1, "0001.ogg"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenSegment before commit = %v, want ErrNotFound", err)
	}
	if _, _, err := st.OpenSegment(testProf, testSess, testCap1, "0001.ogg.part"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenSegment(.part) = %v, want ErrNotFound", err)
	}

	// Commit segment while capture is STILL running.
	if _, err := d.commit(now, now.Add(5*time.Second), nil, 5); err != nil {
		t.Fatal(err)
	}

	// Finalized segment is immediately downloadable while capture runs.
	f, seg, err := st.OpenSegment(testProf, testSess, testCap1, "0001.ogg")
	if err != nil {
		t.Fatalf("OpenSegment after commit: %v", err)
	}
	got, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) || seg.Bytes != int64(len(data)) {
		t.Fatalf("downloaded segment mismatch: got %d bytes, seg.Bytes=%d", len(got), seg.Bytes)
	}

	// Verify 0700 dirs and 0600 files.
	for _, p := range []string{
		dir,
		filepath.Join(dir, testProf),
		filepath.Join(dir, testProf, testSess),
		filepath.Join(dir, testProf, testSess, testCap1),
	} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if perm := fi.Mode().Perm(); perm != 0o700 {
			t.Errorf("dir %s perm = %04o, want 0700", p, perm)
		}
	}
	for _, p := range []string{
		filepath.Join(dir, testProf, testSess, testCap1, "index.json"),
		filepath.Join(dir, testProf, testSess, testCap1, "0001.ogg"),
	} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Errorf("file %s perm = %04o, want 0600", p, perm)
		}
	}
}

func TestStoreEvictionOrderAndNeverEvictsRunning(t *testing.T) {
	st, _ := newTestStore(t)
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return now })

	// Seed all four captures while none are expired yet.
	expEnd := now.Add(-23 * time.Hour)
	seedCapture(t, st, testProf, testSess, testCap1, StateEnded, expEnd.Add(-time.Minute), &expEnd, 1000)

	oldEnd := now.Add(-2 * time.Hour)
	seedCapture(t, st, testProf, testSess, testCap2, StateEnded, oldEnd.Add(-time.Minute), &oldEnd, 1000)

	newEnd := now.Add(-10 * time.Minute)
	seedCapture(t, st, testProf, testSess, testCap3, StateEnded, newEnd.Add(-time.Minute), &newEnd, 1000)

	// Running capture started 30h ago — MUST NEVER be evicted or expired!
	runningID := "444444444444444444444444"
	seedCapture(t, st, testProf, testSess2, runningID, StateRunning, now.Add(-30*time.Hour), nil, 1000)

	// Advance clock by 2h so testCap1 is expired (25h > 24h), testCap2 is 4h old, testCap3 is 2h10m old.
	now = now.Add(2 * time.Hour)

	// Cap allows only ~2 captures (running + 1 finished) plus a new 1000-byte write.
	// Expect expired testCap1 deleted first, then oldest finished testCap2;
	// testCap3 and runningID remain!
	totalBefore, _ := st.Usage()
	st.SetLimits(Limits{
		MaxBytes:  totalBefore - 1200,
		MinFree:   0,
		Retention: 24 * time.Hour,
	})

	d, err := st.createSegment(testProf, testSess2, runningID, bytes.Repeat([]byte{'r'}, 1000))
	if err != nil {
		t.Fatalf("createSegment should have evicted expired + oldest finished: %v", err)
	}
	if _, err := d.commit(now, now.Add(time.Second), nil, 1); err != nil {
		t.Fatal(err)
	}

	if _, err := st.Get(testCap1); !errors.Is(err, ErrNotFound) {
		t.Errorf("expired capture %s still exists", testCap1)
	}
	if _, err := st.Get(testCap2); !errors.Is(err, ErrNotFound) {
		t.Errorf("oldest finished capture %s still exists", testCap2)
	}
	if _, err := st.Get(testCap3); err != nil {
		t.Errorf("newest finished capture %s was evicted early: %v", testCap3, err)
	}
	if _, err := st.Get(runningID); err != nil {
		t.Errorf("running capture %s was evicted: %v", runningID, err)
	}

	// Now lower MaxBytes below the running capture alone: even after evicting testCap3,
	// there's still no room, so createSegment must return ErrNoRoom WITHOUT wiping testCap3
	// or touching the running capture!
	st.SetLimits(Limits{
		MaxBytes:  500,
		MinFree:   0,
		Retention: 24 * time.Hour,
	})
	if _, err := st.createSegment(testProf, testSess2, runningID, bytes.Repeat([]byte{'x'}, 100)); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("expected ErrNoRoom, got %v", err)
	}
	if _, err := st.Get(testCap3); err != nil {
		t.Errorf("testCap3 should not have been evicted when eviction cannot make room: %v", err)
	}
	if _, err := st.Get(runningID); err != nil {
		t.Errorf("running capture must remain intact: %v", err)
	}
}

func TestStoreFreeDiskFloor(t *testing.T) {
	st, _ := newTestStore(t)
	now := time.Now()
	const disk = int64(1 << 20)
	floor := disk - 4000
	st.Free = func() (int64, error) {
		total, _ := st.usageLocked()
		return disk - total, nil
	}
	st.SetLimits(Limits{MaxBytes: 1 << 30, MinFree: floor, Retention: 24 * time.Hour})

	end1 := now.Add(-time.Hour)
	seedCapture(t, st, testProf, testSess, testCap1, StateEnded, end1.Add(-time.Minute), &end1, 2000)

	// Start a running capture and write 2000 bytes: must evict testCap1 to stay above floor.
	seedCapture(t, st, testProf, testSess2, testCap2, StateRunning, now, nil, 0)
	d, err := st.createSegment(testProf, testSess2, testCap2, bytes.Repeat([]byte{'a'}, 2000))
	if err != nil {
		t.Fatalf("expected eviction to make room above floor: %v", err)
	}
	if _, err := st.Get(testCap1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("testCap1 should have been evicted to stay above MinFree")
	}

	// Next write of 2500 bytes exceeds floor with nothing left to evict -> ErrNoRoom.
	if err := d.write(bytes.Repeat([]byte{'b'}, 2500)); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("expected ErrNoRoom at disk floor, got %v", err)
	}
	d.abort()
}

func TestStoreReconcileCleansDeletedProfilesPartsAndInterrupted(t *testing.T) {
	st, dir := newTestStore(t)
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return now })

	// 1. Deleted profile capture.
	e1 := now.Add(-time.Hour)
	seedCapture(t, st, "gone", testSess, testCap1, StateEnded, e1.Add(-time.Minute), &e1, 200)
	// 2. Live profile capture interrupted mid-run with a half-written .part and unlisted file.
	seedCapture(t, st, testProf, testSess, testCap2, StateRunning, now.Add(-10*time.Minute), nil, 300)
	half, err := st.createSegment(testProf, testSess, testCap2, []byte("half-written"))
	if err != nil {
		t.Fatal(err)
	}
	_ = half.f.Close() // simulate crash before commit
	if err := os.WriteFile(filepath.Join(dir, testProf, testSess, testCap2, "9999.ogg"), []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 3. Stale .deleted-* staging dir.
	if err := os.MkdirAll(filepath.Join(dir, ".deleted-old-abc"), 0o700); err != nil {
		t.Fatal(err)
	}
	// 4. Expired finished capture on live profile.
	exp := now.Add(-25 * time.Hour)
	seedCapture(t, st, testProf, testSess2, testCap3, StateEnded, exp.Add(-time.Minute), &exp, 100)
	st.Close()

	// Reopen and Reconcile.
	restarted := NewStore(dir, slog.New(slog.DiscardHandler))
	restarted.Free = func() (int64, error) { return 1 << 40, nil }
	restarted.SetClock(func() time.Time { return now })
	defer restarted.Close()

	if err := restarted.Reconcile(map[string]bool{testProf: true}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	if _, err := restarted.Get(testCap1); !errors.Is(err, ErrNotFound) {
		t.Error("deleted profile capture survived Reconcile")
	}
	if _, err := os.Stat(filepath.Join(dir, "gone")); !errors.Is(err, os.ErrNotExist) {
		t.Error("deleted profile dir survived Reconcile")
	}
	if _, err := os.Stat(filepath.Join(dir, ".deleted-old-abc")); !errors.Is(err, os.ErrNotExist) {
		t.Error("stale .deleted-* dir survived Reconcile")
	}
	if _, err := restarted.Get(testCap3); !errors.Is(err, ErrNotFound) {
		t.Error("expired capture survived Reconcile")
	}

	info, err := restarted.Get(testCap2)
	if err != nil {
		t.Fatalf("interrupted capture missing: %v", err)
	}
	if info.State != StateEnded || info.StopReason != "restart" || info.EndedAt == nil {
		t.Fatalf("interrupted capture = %+v, want ended/restart", info)
	}
	if len(info.Segments) != 1 || info.Segments[0].File != "0001.ogg" {
		t.Fatalf("segments = %+v, want only 0001.ogg", info.Segments)
	}
	entries, err := os.ReadDir(filepath.Join(dir, testProf, testSess, testCap2))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "index.json" && e.Name() != "0001.ogg" {
			t.Errorf("unexpected leftover file %s", e.Name())
		}
	}
}

func TestStoreMoveAsideDeleteAndTraversalProtection(t *testing.T) {
	st, dir := newTestStore(t)
	now := time.Now()
	end := now.Add(-time.Minute)
	seedCapture(t, st, testProf, testSess, testCap1, StateEnded, end.Add(-time.Minute), &end, 150)

	// Path traversal checks.
	for _, bad := range []string{"..", "../x", "a/b", ".deleted-work", ""} {
		if _, err := st.GetInSession(bad, testSess, testCap1); !errors.Is(err, ErrNotFound) {
			t.Errorf("GetInSession(profile=%q) = %v, want ErrNotFound", bad, err)
		}
		if _, _, err := st.OpenSegment(testProf, testSess, testCap1, bad); !errors.Is(err, ErrNotFound) {
			t.Errorf("OpenSegment(file=%q) = %v, want ErrNotFound", bad, err)
		}
	}
	for _, badFile := range []string{"index.json", "../index.json", "0001.ogg/..", "/etc/passwd", "0002.ogg"} {
		if _, _, err := st.OpenSegment(testProf, testSess, testCap1, badFile); !errors.Is(err, ErrNotFound) {
			t.Errorf("OpenSegment(%q) = %v, want ErrNotFound", badFile, err)
		}
	}

	// MoveAside + restore.
	restore, remove, err := st.MoveAside(testProf, "stage1")
	if err != nil {
		t.Fatalf("MoveAside: %v", err)
	}
	if _, err := st.Get(testCap1); !errors.Is(err, ErrNotFound) {
		t.Fatal("capture still visible after MoveAside")
	}
	if err := restore(); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if _, err := st.Get(testCap1); err != nil {
		t.Fatalf("capture missing after restore: %v", err)
	}
	_ = remove

	// MoveAside + remove.
	_, remove2, err := st.MoveAside(testProf, "stage2")
	if err != nil {
		t.Fatalf("MoveAside 2: %v", err)
	}
	remove2()
	if _, err := os.Stat(filepath.Join(dir, ".deleted-work-stage2")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("staged dir still exists after remove()")
	}

	// Delete refuses running capture, succeeds once ended.
	seedCapture(t, st, testProf, testSess, testCap2, StateRunning, now, nil, 100)
	if err := st.Delete(testProf, testSess, testCap2); !errors.Is(err, ErrCaptureRunning) {
		t.Fatalf("Delete(running) = %v, want ErrCaptureRunning", err)
	}
	if _, _, err := st.MoveAside(testProf, "stage3"); err == nil {
		t.Fatal("MoveAside succeeded while capture running")
	}
	if _, err := st.updateCaptureState(testProf, testSess, testCap2, StateEnded, &now, "stopped", 1, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.Delete(testProf, testSess, testCap2); err != nil {
		t.Fatalf("Delete(ended): %v", err)
	}
	if len(st.ListAll()) != 0 {
		t.Fatalf("ListAll = %d, want 0", len(st.ListAll()))
	}

	// Periodic Run exits cleanly on cancel.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		st.Run(ctx, 10*time.Millisecond)
		close(done)
	}()
	time.Sleep(25 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Store.Run did not exit on ctx cancel")
	}
}

func TestStorePairedVideoSegmentsOpenAndReconcile(t *testing.T) {
	st, dir := newTestStore(t)
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return now })

	reg := &Region{X: 10, Y: 20, W: 400, H: 300}
	info := CaptureInfo{
		ID:         testCap1,
		SessionID:  testSess,
		Profile:    testProf,
		TokenID:    "tok1",
		State:      StateRunning,
		Video:      true,
		Region:     reg,
		StartedAt:  now,
		MaxMinutes: 45,
		Segments:   []Segment{},
	}
	if err := st.createCapture(info); err != nil {
		t.Fatal(err)
	}

	oggData := append(testOggHeaders(1), testAudioPage(1, 2, 'A', 100)...)
	mp4Data := append(testMP4Init(), testMP4Fragment(1, 'V', 200)...)

	pd, err := st.newPairedSegment(testProf, testSess, testCap1)
	if err != nil {
		t.Fatal(err)
	}
	if err := pd.openAudio(oggData); err != nil {
		t.Fatal(err)
	}
	if err := pd.openVideo(mp4Data); err != nil {
		t.Fatal(err)
	}

	// Uncommitted .part files must not be openable.
	for _, name := range []string{"0001.ogg", "0001.mp4", "0001.ogg.part", "0001.mp4.part"} {
		if _, _, err := st.OpenSegment(testProf, testSess, testCap1, name); !errors.Is(err, ErrNotFound) {
			t.Fatalf("OpenSegment(%q) before commit = %v, want ErrNotFound", name, err)
		}
	}

	seg, err := pd.commit(now, now.Add(2*time.Second), nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	if seg.File != "0001.ogg" || seg.VideoFile != "0001.mp4" || seg.Bytes != int64(len(oggData)) || seg.VideoBytes != int64(len(mp4Data)) {
		t.Fatalf("committed segment = %+v", seg)
	}

	gotInfo, err := st.Get(testCap1)
	if err != nil {
		t.Fatal(err)
	}
	wantTotal := int64(len(oggData) + len(mp4Data))
	if !gotInfo.Video || gotInfo.Region == nil || *gotInfo.Region != *reg || gotInfo.TotalBytes != wantTotal {
		t.Fatalf("Get = %+v, want Video=true Region=%+v TotalBytes=%d", gotInfo, reg, wantTotal)
	}
	// Mutating returned Region must not affect store state.
	gotInfo.Region.X = 999
	if check, _ := st.Get(testCap1); check.Region.X != 10 {
		t.Fatalf("Region was not deep-copied: got %+v", check.Region)
	}

	// OpenSegment serves both .ogg and .mp4, rejects unknown/traversal names.
	for name, wantBytes := range map[string][]byte{"0001.ogg": oggData, "0001.mp4": mp4Data} {
		f, gotSeg, err := st.OpenSegment(testProf, testSess, testCap1, name)
		if err != nil {
			t.Fatalf("OpenSegment(%q): %v", name, err)
		}
		raw, err := io.ReadAll(f)
		_ = f.Close()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(raw, wantBytes) || gotSeg.VideoFile != "0001.mp4" {
			t.Fatalf("OpenSegment(%q) mismatch: got %d bytes, seg=%+v", name, len(raw), gotSeg)
		}
	}
	for _, bad := range []string{"0002.mp4", "../0001.mp4", "0001.mp4.part", "0001.mkv"} {
		if _, _, err := st.OpenSegment(testProf, testSess, testCap1, bad); !errors.Is(err, ErrNotFound) {
			t.Fatalf("OpenSegment(%q) = %v, want ErrNotFound", bad, err)
		}
	}

	// Leave half-written .mp4.part/.ogg.part and orphaned .mp4 before restart Reconcile.
	pd2, err := st.newPairedSegment(testProf, testSess, testCap1)
	if err != nil {
		t.Fatal(err)
	}
	if err := pd2.openAudio([]byte("partial-ogg")); err != nil {
		t.Fatal(err)
	}
	if err := pd2.openVideo([]byte("partial-mp4")); err != nil {
		t.Fatal(err)
	}
	_ = pd2.audioFile.Close()
	_ = pd2.videoFile.Close()
	if err := os.WriteFile(filepath.Join(dir, testProf, testSess, testCap1, "9999.mp4"), []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	st.Close()

	restarted := NewStore(dir, slog.New(slog.DiscardHandler))
	restarted.Free = func() (int64, error) { return 1 << 40, nil }
	restarted.SetClock(func() time.Time { return now })
	defer restarted.Close()
	if err := restarted.Reconcile(map[string]bool{testProf: true}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	after, err := restarted.Get(testCap1)
	if err != nil {
		t.Fatalf("Get after Reconcile: %v", err)
	}
	if after.State != StateEnded || after.StopReason != "restart" || !after.Video || after.TotalBytes != wantTotal || len(after.Segments) != 1 {
		t.Fatalf("after Reconcile = %+v, want ended/restart Video=true TotalBytes=%d 1 segment", after, wantTotal)
	}
	if after.Segments[0].File != "0001.ogg" || after.Segments[0].VideoFile != "0001.mp4" {
		t.Fatalf("after Reconcile segment = %+v", after.Segments[0])
	}
	entries, err := os.ReadDir(filepath.Join(dir, testProf, testSess, testCap1))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "index.json" && e.Name() != "0001.ogg" && e.Name() != "0001.mp4" {
			t.Errorf("unexpected leftover file after Reconcile: %s", e.Name())
		}
	}
}

func TestDiskFree(t *testing.T) {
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
		st := NewStore(base, slog.New(slog.DiscardHandler))
		got, err := st.Free()
		if err != nil {
			t.Fatalf("Free(%q) error = %v", base, err)
		}
		assertNearStatfs(t, got, base)
	})

	t.Run("missing single directory", func(t *testing.T) {
		missing := filepath.Join(base, "captures")
		st := NewStore(missing, slog.New(slog.DiscardHandler))
		got, err := st.Free()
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
		st := NewStore(nested, slog.New(slog.DiscardHandler))
		got, err := st.Free()
		if err != nil {
			t.Fatalf("Free(%q) error = %v", nested, err)
		}
		assertNearStatfs(t, got, base)
	})

	t.Run("missing directory with trailing slash", func(t *testing.T) {
		nested := filepath.Join(base, "x", "y") + "/"
		st := NewStore(nested, slog.New(slog.DiscardHandler))
		got, err := st.Free()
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
		for _, bad := range []string{filepath.Join(reg, "child"), filepath.Join(reg, "child", "deep")} {
			st := NewStore(bad, slog.New(slog.DiscardHandler))
			got, err := st.Free()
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
		st := NewStore(bad, slog.New(slog.DiscardHandler))
		got, err := st.Free()
		if !errors.Is(err, syscall.EINVAL) {
			t.Fatalf("Free(%q) err = %v, want EINVAL", bad, err)
		}
		if got != 0 {
			t.Fatalf("Free(%q) = %d, want 0 on error", bad, got)
		}
	})

	t.Run("empty path walks to current directory via path.Dir", func(t *testing.T) {
		st := NewStore("", slog.New(slog.DiscardHandler))
		got, err := st.Free()
		if err != nil {
			t.Fatalf("Free(\"\") error = %v", err)
		}
		assertNearStatfs(t, got, ".")
	})
}
