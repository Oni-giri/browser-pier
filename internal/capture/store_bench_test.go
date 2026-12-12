package capture

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/diskspace"
)

const (
	benchProfileCount       = 20
	benchSessionsPerProfile = 5
	benchSegmentCount       = 4
	benchSegmentBytes       = int64(64 << 10) // 64 KiB per finalized segment
	benchIndexBytes         = int64(512)
	benchChunkBytes         = int64(4 << 10) // 4 KiB per reservation (~200 ms stream chunk)
)

var (
	benchCaptureCounts = []int{10, 100, 1_000, 10_000}
	benchNow           = time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	benchVictimPayload = make([]byte, 1024)
	benchVictimIndex   = make([]byte, benchIndexBytes)
)

func benchProfileName(i int) string {
	return fmt.Sprintf("prof-%02d", i%benchProfileCount)
}

func benchSessionID(profileIdx, sessIdx int) string {
	return fmt.Sprintf("%012x%012x", profileIdx+1, sessIdx+1)
}

func benchCaptureID(i int) string {
	return fmt.Sprintf("%024x", i+1)
}

// newBenchStore creates a Store rooted in b.TempDir() with an open os.Root and
// a deterministic in-memory catalogue of count captures distributed across up
// to benchProfileCount profiles and benchSessionsPerProfile sessions per
// profile. Entry 0 is StateRunning; the remaining count-1 entries are
// StateEnded with EndedAt staggered within the 24h retention window.
func newBenchStore(b *testing.B, count int, realFree bool) (st *Store, expectedTotal int64, activeProf, activeCapID string) {
	b.Helper()

	dir := filepath.Join(b.TempDir(), "captures")
	st = NewStore(dir, slog.New(slog.DiscardHandler))
	b.Cleanup(st.Close)

	st.SetClock(func() time.Time { return benchNow })
	st.SetLimits(Limits{
		MaxBytes:  1 << 50,
		MinFree:   0,
		Retention: DefaultRetention,
	})
	if !realFree {
		st.Free = func() (int64, error) { return 1 << 50, nil }
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	if _, err := st.openRootLocked(true); err != nil {
		b.Fatalf("openRootLocked: %v", err)
	}

	for i := 0; i < count; i++ {
		pIdx := i % benchProfileCount
		sIdx := (i / benchProfileCount) % benchSessionsPerProfile
		prof := benchProfileName(pIdx)
		sess := benchSessionID(pIdx, sIdx)
		cid := benchCaptureID(i)

		// Stagger ended captures from 1 minute to 10 hours before benchNow
		// so all stay safely inside DefaultRetention (24h).
		age := time.Duration(1+(i%600)) * time.Minute
		started := benchNow.Add(-age - 2*time.Minute)

		segs := make([]Segment, benchSegmentCount)
		for s := 0; s < benchSegmentCount; s++ {
			segStart := started.Add(time.Duration(s*30) * time.Second)
			segs[s] = Segment{
				File:  fmt.Sprintf("%04d.ogg", s+1),
				Start: segStart,
				End:   segStart.Add(30 * time.Second),
				Bytes: benchSegmentBytes,
			}
		}

		ix := &CaptureInfo{
			ID:              cid,
			SessionID:       sess,
			Profile:         prof,
			TokenID:         "tok-bench",
			State:           StateEnded,
			StartedAt:       started,
			MaxMinutes:      45,
			TotalBytes:      benchSegmentCount * benchSegmentBytes,
			DurationSeconds: float64(benchSegmentCount * 30),
			Segments:        segs,
			indexSize:       benchIndexBytes,
		}
		if i == 0 {
			ix.State = StateRunning
			activeProf = prof
			activeCapID = cid
		} else {
			ended := started.Add(2 * time.Minute)
			ix.EndedAt = &ended
			ix.StopReason = "stopped"
		}
		st.putLocked(ix)
		expectedTotal += ix.TotalBytes + ix.indexSize
	}
	return st, expectedTotal, activeProf, activeCapID
}

// seedRealVictimOnDisk writes one real finished capture directory (index.json
// plus 4 small segment files) under st.root and inserts it into the catalogue
// with EndedAt older than all background captures (20h old, still within 24h
// retention) so cap-pressure eviction deterministically selects and deletes it.
func seedRealVictimOnDisk(b *testing.B, st *Store, seq int) string {
	b.Helper()

	const (
		victimProf = "prof-00"
		victimSess = "ffffffffffffffffffffffff"
	)
	cid := fmt.Sprintf("f%023x", seq+1)
	dir := captureDir(victimProf, victimSess, cid)

	st.mu.Lock()
	defer st.mu.Unlock()

	if err := st.root.MkdirAll(dir, 0o700); err != nil {
		b.Fatalf("MkdirAll(%q): %v", dir, err)
	}
	if err := st.root.WriteFile(dir+"/"+indexFile, benchVictimIndex, 0o600); err != nil {
		b.Fatalf("WriteFile(index): %v", err)
	}

	ended := benchNow.Add(-20 * time.Hour)
	started := ended.Add(-2 * time.Minute)
	segs := make([]Segment, benchSegmentCount)
	var totalBytes int64
	for s := 0; s < benchSegmentCount; s++ {
		name := fmt.Sprintf("%04d.ogg", s+1)
		if err := st.root.WriteFile(dir+"/"+name, benchVictimPayload, 0o600); err != nil {
			b.Fatalf("WriteFile(%q): %v", name, err)
		}
		segStart := started.Add(time.Duration(s*30) * time.Second)
		segs[s] = Segment{
			File:  name,
			Start: segStart,
			End:   segStart.Add(30 * time.Second),
			Bytes: int64(len(benchVictimPayload)),
		}
		totalBytes += int64(len(benchVictimPayload))
	}

	ix := &CaptureInfo{
		ID:              cid,
		SessionID:       victimSess,
		Profile:         victimProf,
		TokenID:         "tok-bench",
		State:           StateEnded,
		StartedAt:       started,
		EndedAt:         &ended,
		StopReason:      "stopped",
		MaxMinutes:      45,
		TotalBytes:      totalBytes,
		DurationSeconds: float64(benchSegmentCount * 30),
		Segments:        segs,
		indexSize:       int64(len(benchVictimIndex)),
	}
	st.putLocked(ix)
	return cid
}

func BenchmarkStoreUsageLocked(b *testing.B) {
	for _, count := range benchCaptureCounts {
		b.Run(fmt.Sprintf("captures=%d", count), func(b *testing.B) {
			st, expectedTotal, activeProf, activeCapID := newBenchStore(b, count, false)

			// Seed one in-flight reservation so usageLocked exercises pendingProf too.
			st.mu.Lock()
			st.pending[activeCapID] = benchChunkBytes
			st.pendingProf[activeProf] = benchChunkBytes
			wantTotal := expectedTotal + benchChunkBytes

			var (
				gotTotal int64
				gotProf  map[string]int64
			)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				gotTotal, gotProf = st.usageLocked()
			}
			b.StopTimer()
			st.mu.Unlock()

			if gotTotal != wantTotal || len(gotProf) == 0 {
				b.Fatalf("usageLocked() = (%d, len=%d), want (%d, >0)", gotTotal, len(gotProf), wantTotal)
			}
		})
	}
}

func BenchmarkStoreDiskFree(b *testing.B) {
	b.Run("existing_dir", func(b *testing.B) {
		dir := b.TempDir()
		if free, err := diskspace.Free(dir); err != nil || free <= 0 {
			b.Fatalf("diskspace.Free(%q) = (%d, %v), want >0 and nil err", dir, free, err)
		}

		var got int64
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			free, err := diskspace.Free(dir)
			if err != nil {
				b.Fatal(err)
			}
			got = free
		}
		b.StopTimer()
		if got <= 0 {
			b.Fatalf("diskspace.Free() = %d, want >0", got)
		}
	})

	b.Run("missing_nested_dir", func(b *testing.B) {
		dir := filepath.Join(b.TempDir(), "captures", "nested")
		if free, err := diskspace.Free(dir); err != nil || free <= 0 {
			b.Fatalf("diskspace.Free(%q) = (%d, %v), want >0 and nil err", dir, free, err)
		}

		var got int64
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			free, err := diskspace.Free(dir)
			if err != nil {
				b.Fatal(err)
			}
			got = free
		}
		b.StopTimer()
		if got <= 0 {
			b.Fatalf("diskspace.Free() = %d, want >0", got)
		}
	})
}

func BenchmarkStoreSweep(b *testing.B) {
	b.Run("sweepLocked", func(b *testing.B) {
		for _, count := range benchCaptureCounts {
			b.Run(fmt.Sprintf("captures=%d", count), func(b *testing.B) {
				st, _, _, _ := newBenchStore(b, count, false)
				st.mu.Lock()
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					st.sweepLocked()
				}
				b.StopTimer()
				remaining := len(st.byID)
				st.mu.Unlock()

				if remaining != count {
					b.Fatalf("sweepLocked evicted unexpected captures: got %d, want %d", remaining, count)
				}
			})
		}
	})

	b.Run("Sweep_stubFree", func(b *testing.B) {
		for _, count := range benchCaptureCounts {
			b.Run(fmt.Sprintf("captures=%d", count), func(b *testing.B) {
				st, _, _, _ := newBenchStore(b, count, false)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					st.Sweep()
				}
				b.StopTimer()

				st.mu.Lock()
				remaining := len(st.byID)
				st.mu.Unlock()
				if remaining != count {
					b.Fatalf("Sweep evicted unexpected captures: got %d, want %d", remaining, count)
				}
			})
		}
	})
}

func BenchmarkStoreReserveStubFree(b *testing.B) {
	for _, count := range benchCaptureCounts {
		b.Run(fmt.Sprintf("captures=%d", count), func(b *testing.B) {
			st, _, activeProf, activeCapID := newBenchStore(b, count, false)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if !st.reserve(activeProf, activeCapID, benchChunkBytes) {
					b.Fatal("reserve failed unexpectedly")
				}
				st.mu.Lock()
				st.unreserveLocked(activeProf, activeCapID, benchChunkBytes)
				st.mu.Unlock()
			}
			b.StopTimer()

			st.mu.Lock()
			pending := len(st.pending)
			st.mu.Unlock()
			if pending != 0 {
				b.Fatalf("pending map not drained: len=%d", pending)
			}
		})
	}
}

func BenchmarkStoreReserveRealFree(b *testing.B) {
	for _, count := range benchCaptureCounts {
		b.Run(fmt.Sprintf("captures=%d", count), func(b *testing.B) {
			st, _, activeProf, activeCapID := newBenchStore(b, count, true)
			if free, err := st.Free(); err != nil || free < benchChunkBytes {
				b.Skipf("insufficient disk space for real Free benchmark: free=%d err=%v", free, err)
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if !st.reserve(activeProf, activeCapID, benchChunkBytes) {
					b.Fatal("reserve failed unexpectedly")
				}
				st.mu.Lock()
				st.unreserveLocked(activeProf, activeCapID, benchChunkBytes)
				st.mu.Unlock()
			}
			b.StopTimer()

			st.mu.Lock()
			pending := len(st.pending)
			st.mu.Unlock()
			if pending != 0 {
				b.Fatalf("pending map not drained: len=%d", pending)
			}
		})
	}
}

func BenchmarkStoreReserveConcurrent(b *testing.B) {
	for _, mode := range []struct {
		name     string
		realFree bool
	}{
		{name: "stubFree", realFree: false},
		{name: "realFree", realFree: true},
	} {
		b.Run(mode.name, func(b *testing.B) {
			for _, count := range benchCaptureCounts {
				b.Run(fmt.Sprintf("captures=%d", count), func(b *testing.B) {
					st, _, _, _ := newBenchStore(b, count, mode.realFree)
					if mode.realFree {
						if free, err := st.Free(); err != nil || free < 64*benchChunkBytes {
							b.Skipf("insufficient disk space for real Free benchmark: free=%d err=%v", free, err)
						}
					}

					var workerSeq atomic.Int64
					b.ReportAllocs()
					b.ResetTimer()
					b.RunParallel(func(pb *testing.PB) {
						wid := int(workerSeq.Add(1))
						prof := benchProfileName(wid)
						capID := fmt.Sprintf("a%023x", wid)
						for pb.Next() {
							if !st.reserve(prof, capID, benchChunkBytes) {
								b.Error("reserve failed unexpectedly")
								return
							}
							st.mu.Lock()
							st.unreserveLocked(prof, capID, benchChunkBytes)
							st.mu.Unlock()
						}
					})
					b.StopTimer()

					st.mu.Lock()
					pending := len(st.pending)
					st.mu.Unlock()
					if pending != 0 {
						b.Fatalf("pending map not drained: len=%d", pending)
					}
				})
			}
		})
	}
}

func BenchmarkStoreReserveUnderPressure(b *testing.B) {
	// evict_cap measures one cap-triggered eviction per reserve() call using
	// real diskspace.Free() and real on-disk capture removal via os.Root.
	b.Run("evict_cap", func(b *testing.B) {
		for _, count := range benchCaptureCounts {
			b.Run(fmt.Sprintf("captures=%d", count), func(b *testing.B) {
				st, expectedTotal, activeProf, activeCapID := newBenchStore(b, count, true)
				if free, err := st.Free(); err != nil || free < benchChunkBytes {
					b.Skipf("insufficient disk space for real Free benchmark: free=%d err=%v", free, err)
				}
				st.SetLimits(Limits{
					MaxBytes:  expectedTotal + benchChunkBytes,
					MinFree:   0,
					Retention: DefaultRetention,
				})

				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					b.StopTimer()
					victimID := seedRealVictimOnDisk(b, st, i)
					b.StartTimer()

					ok := st.reserve(activeProf, activeCapID, benchChunkBytes)

					b.StopTimer()
					if !ok {
						b.Fatal("expected reserve to succeed after evicting oldest finished capture")
					}
					st.mu.Lock()
					if _, exists := st.byID[victimID]; exists {
						st.mu.Unlock()
						b.Fatalf("expected victim %s to be evicted", victimID)
					}
					st.unreserveLocked(activeProf, activeCapID, benchChunkBytes)
					st.mu.Unlock()
				}
			})
		}
	})

	// no_room_floor measures steady-state rejection when free disk space is
	// below MinFree and even evicting all finished captures cannot restore it.
	b.Run("no_room_floor", func(b *testing.B) {
		for _, count := range benchCaptureCounts {
			b.Run(fmt.Sprintf("captures=%d", count), func(b *testing.B) {
				st, _, activeProf, activeCapID := newBenchStore(b, count, false)
				st.Free = func() (int64, error) { return 1 << 20, nil }
				st.SetLimits(Limits{
					MaxBytes:  1 << 50,
					MinFree:   1 << 40,
					Retention: DefaultRetention,
				})
				// Pre-warm the once-per-incident warning flag before timing.
				if st.reserve(activeProf, activeCapID, benchChunkBytes) {
					b.Fatal("expected reserve to fail below MinFree floor")
				}

				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if st.reserve(activeProf, activeCapID, benchChunkBytes) {
						b.Fatal("expected reserve to fail below MinFree floor")
					}
				}
				b.StopTimer()

				st.mu.Lock()
				remaining := len(st.byID)
				st.mu.Unlock()
				if remaining != count {
					b.Fatalf("floor rejection must not evict captures: got %d, want %d", remaining, count)
				}
			})
		}
	})
}
