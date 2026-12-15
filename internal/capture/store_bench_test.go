package capture

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"runtime"
	"sync"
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

// BenchmarkStoreDiskFree measures diskspace.Free directly: the statfs probe
// that NewStore installs as the default Store.Free and that reserve and
// trimLocked call once per loop iteration. No Store is involved; the name
// groups it with the other Store benchmarks it feeds into.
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

var benchFreeModes = []struct {
	name     string
	realFree bool
}{
	{name: "stubFree", realFree: false},
	{name: "realFree", realFree: true},
}

// checkBenchReservationsDrained asserts that every reservation was released
// (pending and pendingProf are empty) and that the catalogue still holds
// exactly wantCount captures totalling wantTotal committed bytes.
func checkBenchReservationsDrained(b *testing.B, st *Store, wantCount int, wantTotal int64) {
	b.Helper()
	st.mu.Lock()
	pending, pendingProf, captures := len(st.pending), len(st.pendingProf), len(st.byID)
	total, _ := st.usageLocked()
	st.mu.Unlock()

	if pending != 0 || pendingProf != 0 {
		b.Fatalf("reservations not drained: len(pending)=%d len(pendingProf)=%d", pending, pendingProf)
	}
	if captures != wantCount {
		b.Fatalf("catalogue size changed: got %d captures, want %d", captures, wantCount)
	}
	if total != wantTotal {
		b.Fatalf("committed bytes changed: got %d, want %d", total, wantTotal)
	}
}

// BenchmarkStoreReserveConcurrent is a lock-contention microbenchmark. Its
// workers are synthetic: each RunParallel goroutine reserves against a made-up
// capture ID ("a…") that is not in the catalogue, under a profile picked by
// worker number rather than by any capture. reserve never checks either, so
// this isolates the cost of contending on st.mu around sweepLocked,
// usageLocked and Free. The worker count is GOMAXPROCS and has no relation to
// the catalogue size. See BenchmarkStoreReserveConcurrentRegistered for the
// variant where workers are registered running captures.
func BenchmarkStoreReserveConcurrent(b *testing.B) {
	for _, mode := range benchFreeModes {
		b.Run(mode.name, func(b *testing.B) {
			for _, count := range benchCaptureCounts {
				b.Run(fmt.Sprintf("captures=%d", count), func(b *testing.B) {
					st, expectedTotal, _, _ := newBenchStore(b, count, mode.realFree)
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

					checkBenchReservationsDrained(b, st, count, expectedTotal)
				})
			}
		})
	}
}

// benchWorker is a capture that a realistic concurrent worker writes to: the
// ID of a registered running capture and the profile it is catalogued under.
type benchWorker struct {
	prof, capID string
}

// markBenchRunning sets the first n catalogue entries to StateRunning (entry 0
// already is) and returns them as workers, one distinct capture each. Only the
// lifecycle state changes, so the catalogue keeps its exact size and committed
// bytes. n must not exceed the catalogue size.
func markBenchRunning(b *testing.B, st *Store, n int) []benchWorker {
	b.Helper()
	st.mu.Lock()
	defer st.mu.Unlock()

	workers := make([]benchWorker, n)
	for i := range workers {
		ix := st.byID[benchCaptureID(i)]
		if ix == nil {
			b.Fatalf("capture %s missing from bench catalogue", benchCaptureID(i))
		}
		ix.State = StateRunning
		ix.EndedAt = nil
		ix.StopReason = ""
		workers[i] = benchWorker{prof: ix.Profile, capID: ix.ID}
	}
	return workers
}

// BenchmarkStoreReserveConcurrentRegistered complements
// BenchmarkStoreReserveConcurrent with realistic workers: each worker is a
// distinct registered running capture and reserves under that capture's own
// profile, as concurrent segment writers do in production.
//
// The catalogue keeps exactly count captures. Since each worker needs its own
// capture, the worker count is min(GOMAXPROCS, count); with captures=10 on a
// machine with more CPUs, only 10 workers run. This is why the benchmark
// starts its own goroutines instead of using RunParallel, which always starts
// at least GOMAXPROCS of them. b.N iterations are split exactly across
// workers. The workers metric reports how many ran.
//
// Worker setup (choosing captures, starting goroutines) is done before the
// timer starts; the goroutines block until the timer is running.
func BenchmarkStoreReserveConcurrentRegistered(b *testing.B) {
	for _, mode := range benchFreeModes {
		b.Run(mode.name, func(b *testing.B) {
			for _, count := range benchCaptureCounts {
				b.Run(fmt.Sprintf("captures=%d", count), func(b *testing.B) {
					st, expectedTotal, _, _ := newBenchStore(b, count, mode.realFree)
					workers := markBenchRunning(b, st, min(runtime.GOMAXPROCS(0), count))
					if mode.realFree {
						if free, err := st.Free(); err != nil || free < int64(len(workers))*benchChunkBytes {
							b.Skipf("insufficient disk space for real Free benchmark: free=%d err=%v", free, err)
						}
					}

					start := make(chan struct{})
					done := make([]int, len(workers))
					var wg sync.WaitGroup
					for w, wk := range workers {
						iters := b.N / len(workers)
						if w < b.N%len(workers) {
							iters++
						}
						wg.Go(func() {
							<-start
							n := 0
							for range iters {
								if !st.reserve(wk.prof, wk.capID, benchChunkBytes) {
									b.Error("reserve failed unexpectedly")
									break
								}
								st.mu.Lock()
								st.unreserveLocked(wk.prof, wk.capID, benchChunkBytes)
								st.mu.Unlock()
								n++
							}
							done[w] = n
						})
					}

					b.ReportAllocs()
					b.ResetTimer()
					close(start)
					wg.Wait()
					b.StopTimer()
					b.ReportMetric(float64(len(workers)), "workers")

					if b.Failed() {
						return
					}
					total := 0
					for _, n := range done {
						total += n
					}
					if total != b.N {
						b.Fatalf("completed %d reservations, want b.N=%d", total, b.N)
					}
					checkBenchReservationsDrained(b, st, count, expectedTotal)

					st.mu.Lock()
					defer st.mu.Unlock()
					for _, wk := range workers {
						if ix := st.byID[wk.capID]; ix == nil || ix.State != StateRunning || ix.Profile != wk.prof {
							b.Fatalf("worker capture %s/%s not a registered running capture after benchmark", wk.prof, wk.capID)
						}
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
				b.StopTimer()
				for i := 0; i < b.N; i++ {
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
