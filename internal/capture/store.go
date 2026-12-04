package capture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Default limits and bounds for capture storage.
const (
	DefaultCapMiB    = 1024
	MinCapMiB        = 64
	MaxCapMiB        = 1 << 20 // 1 TiB
	DefaultMaxBytes  = DefaultCapMiB << 20
	DefaultMinFree   = 1 << 30 // 1 GiB free disk floor
	DefaultRetention = 24 * time.Hour
)

// Limits governs capture disk usage and retention, completely independent from
// admin screen recordings.
type Limits struct {
	MaxBytes  int64         // "Space for captures", default 1 GiB
	MinFree   int64         // free disk floor via statfs, default 1 GiB
	Retention time.Duration // finished captures expire after this long (24h)
}

// DefaultLimits are the capture storage limits before the admin changes any.
var DefaultLimits = Limits{
	MaxBytes:  DefaultMaxBytes,
	MinFree:   DefaultMinFree,
	Retention: DefaultRetention,
}

// State is the lifecycle state of a capture.
type State string

const (
	StateRunning State = "running"
	StatePaused  State = "paused"
	StateEnded   State = "ended"
)

// Segment is one finalized standalone segment of a capture (audio .ogg, and
// for video captures, the paired .mp4 file beside it).
type Segment struct {
	File       string    `json:"file"`
	Start      time.Time `json:"start"`
	End        time.Time `json:"end"`
	Bytes      int64     `json:"bytes"`
	VideoFile  string    `json:"video_file,omitempty"`
	VideoBytes int64     `json:"video_bytes,omitempty"`
}

// Length is how long the segment lasts.
func (s Segment) Length() time.Duration { return s.End.Sub(s.Start) }

// Gap is a stretch of a capture with no audio, and why.
type Gap struct {
	Start  time.Time `json:"start"`
	End    time.Time `json:"end"`
	Reason Reason    `json:"reason"`
}

// CaptureInfo is the metadata stored in index.json and returned by query APIs.
// It holds times, sizes, segments, and gap reasons — never page text.
type CaptureInfo struct {
	ID              string     `json:"id"`
	SessionID       string     `json:"session_id"`
	Profile         string     `json:"profile"`
	TokenID         string     `json:"token_id"`
	TokenName       string     `json:"token_name,omitempty"`
	State           State      `json:"state"`
	Video           bool       `json:"video,omitempty"`
	Region          *Region    `json:"region,omitempty"`
	StartedAt       time.Time  `json:"started_at"`
	EndedAt         *time.Time `json:"ended_at,omitempty"`
	MaxMinutes      int        `json:"max_minutes"`
	StopReason      string     `json:"stop_reason,omitempty"`
	TotalBytes      int64      `json:"total_bytes"`
	DurationSeconds float64    `json:"duration_seconds"`
	Segments        []Segment  `json:"segments"`
	Gaps            []Gap      `json:"gaps,omitempty"`
	// indexSize is index.json's size on disk, counted against MaxBytes.
	indexSize int64
}

var (
	profileRE      = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,30}[a-z0-9])?$`)
	sessionRE      = regexp.MustCompile(`^[0-9a-f]{24}$`)
	captureRE      = regexp.MustCompile(`^(?:cap_)?[0-9a-f]{24}$`)
	segmentRE      = regexp.MustCompile(`^[0-9]{4,6}\.(?:ogg|mp4)$`)
	audioSegmentRE = regexp.MustCompile(`^[0-9]{4,6}\.ogg$`)
	videoSegmentRE = regexp.MustCompile(`^[0-9]{4,6}\.mp4$`)
	stagingRE      = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

	// ErrNotFound: no such capture or segment.
	ErrNotFound = errors.New("capture not found")
	// ErrNoRoom: capture storage limits or the free disk floor leave no room.
	ErrNoRoom = errors.New("no room for captures within their limits")
	// ErrCaptureRunning: cannot delete a capture that is currently running or paused.
	ErrCaptureRunning = errors.New("cannot delete an active capture")
)

const (
	indexFile     = "index.json"
	partSuffix    = ".part"
	tempSuffix    = ".tmp"
	deletedPrefix = ".deleted-"
)

func checkProfile(profile string) error {
	if !profileRE.MatchString(profile) {
		return ErrNotFound
	}
	return nil
}

func checkSession(sessionID string) error {
	if !sessionRE.MatchString(sessionID) {
		return ErrNotFound
	}
	return nil
}

func checkCaptureID(captureID string) error {
	if !captureRE.MatchString(captureID) {
		return ErrNotFound
	}
	return nil
}

func checkAllIDs(profile, sessionID, captureID string) error {
	if !profileRE.MatchString(profile) || !sessionRE.MatchString(sessionID) || !captureRE.MatchString(captureID) {
		return ErrNotFound
	}
	return nil
}

// Store manages <data dir>/captures/<profile>/<session>/<capture>/ through an
// os.Root so paths can never escape the captures directory.
type Store struct {
	dir    string
	log    *slog.Logger
	limits atomic.Pointer[Limits]
	// Free returns bytes available on the data dir's filesystem.
	Free func() (int64, error)

	mu           sync.Mutex
	nowFn        func() time.Time
	root         *os.Root
	loaded       bool
	cat          map[string]map[string]map[string]*CaptureInfo // profile -> session -> captureID
	byID         map[string]*CaptureInfo                       // captureID -> info
	pending      map[string]int64                              // captureID -> reserved bytes of open drafts
	pendingProf  map[string]int64                              // profile -> reserved bytes of open drafts
	writing      map[string]int                                // captureID -> count of open segment drafts
	seq          map[string]int                                // captureID -> last segment sequence number
	noRoomWarned bool
}

// NewStore returns a Store rooted at dir. Nothing is created on disk until a
// capture starts.
func NewStore(dir string, log *slog.Logger) *Store {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	s := &Store{
		dir:         dir,
		log:         log,
		nowFn:       time.Now,
		cat:         map[string]map[string]map[string]*CaptureInfo{},
		byID:        map[string]*CaptureInfo{},
		pending:     map[string]int64{},
		pendingProf: map[string]int64{},
		writing:     map[string]int{},
		seq:         map[string]int{},
	}
	s.SetLimits(DefaultLimits)
	s.Free = func() (int64, error) { return diskFree(dir) }
	return s
}

// SetLimits updates storage limits atomically; safe to call concurrently.
func (s *Store) SetLimits(l Limits) { s.limits.Store(&l) }

// Limits returns the limits currently in force.
func (s *Store) Limits() Limits { return *s.limits.Load() }

// SetClock overrides the clock used for retention and reconcile timestamps.
func (s *Store) SetClock(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now == nil {
		s.nowFn = time.Now
	} else {
		s.nowFn = now
	}
}

func (s *Store) nowLocked() time.Time {
	return s.nowFn()
}

// Run sweeps expired and over-cap finished captures every interval until ctx ends.
func (s *Store) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Sweep()
		}
	}
}

func diskFree(dir string) (int64, error) {
	for {
		var st syscall.Statfs_t
		err := syscall.Statfs(dir, &st)
		if err == nil {
			return int64(st.Bavail) * int64(st.Bsize), nil //nolint:gosec,unconvert // block counts fit in int64
		}
		parent := path.Dir(dir)
		if !errors.Is(err, syscall.ENOENT) || parent == dir {
			return 0, err
		}
		dir = parent
	}
}

func (s *Store) openRootLocked(create bool) (*os.Root, error) {
	if s.root != nil {
		return s.root, nil
	}
	if create {
		if err := os.MkdirAll(s.dir, 0o700); err != nil {
			return nil, err
		}
	}
	r, err := os.OpenRoot(s.dir)
	if errors.Is(err, fs.ErrNotExist) && !create {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s.root = r
	return r, nil
}

// Close releases the underlying os.Root handle.
func (s *Store) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.root != nil {
		_ = s.root.Close()
		s.root = nil
	}
}

// Reconcile scans the captures directory on startup:
//   - removes captures of profiles not in liveProfiles (and stale .deleted-* staging dirs)
//   - removes half-written .part/.tmp files and unlisted files
//   - marks any running/paused captures left behind by a restart as ended ("restart")
//   - sweeps expired captures and enforces MaxBytes / MinFree on finished captures
func (s *Store) Reconcile(liveProfiles map[string]bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	root, err := s.openRootLocked(false)
	if err != nil || root == nil {
		s.loaded = err == nil
		return err
	}
	profiles, err := readDirNames(root, ".")
	if err != nil {
		return err
	}
	s.cat = map[string]map[string]map[string]*CaptureInfo{}
	s.byID = map[string]*CaptureInfo{}
	s.seq = map[string]int{}

	now := s.nowLocked()
	for _, p := range profiles {
		if !liveProfiles[p] || !profileRE.MatchString(p) {
			if err := root.RemoveAll(p); err != nil {
				s.log.Warn("removing captures of deleted profile", "folder", sanitizeLog(p), "err", err)
			}
			continue
		}
		sessions, err := readDirNames(root, p)
		if err != nil {
			return err
		}
		for _, sid := range sessions {
			sdir := p + "/" + sid
			if !sessionRE.MatchString(sid) {
				_ = root.RemoveAll(sdir)
				continue
			}
			captures, err := readDirNames(root, sdir)
			if err != nil {
				return err
			}
			for _, cid := range captures {
				cdir := sdir + "/" + cid
				if !captureRE.MatchString(cid) {
					_ = root.RemoveAll(cdir)
					continue
				}
				ix, rewrite := s.loadIndexLocked(root, p, sid, cid, now)
				if ix == nil {
					_ = root.RemoveAll(cdir)
					continue
				}
				if rewrite {
					if err := s.writeIndexLocked(ix); err != nil {
						s.log.Warn("updating interrupted capture index", "capture", cid, "err", err)
					}
				}
				s.putLocked(ix)
			}
			if len(s.cat[p][sid]) == 0 {
				_ = root.Remove(sdir)
			}
		}
		if len(s.cat[p]) == 0 {
			_ = root.Remove(p)
		}
	}
	s.loaded = true
	s.sweepLocked()
	s.trimLocked()
	return nil
}

func (s *Store) loadIndexLocked(root *os.Root, profile, sessionID, captureID string, now time.Time) (*CaptureInfo, bool) {
	dir := captureDir(profile, sessionID, captureID)
	b, err := root.ReadFile(dir + "/" + indexFile)
	if err != nil {
		return nil, false
	}
	var ix CaptureInfo
	if json.Unmarshal(b, &ix) != nil {
		return nil, false
	}
	ix.ID = captureID
	ix.SessionID = sessionID
	ix.Profile = profile
	ix.indexSize = int64(len(b))

	listed := map[string]bool{}
	kept := make([]Segment, 0, len(ix.Segments))
	var totalBytes int64
	rewrite := false
	for _, seg := range ix.Segments {
		if seg.File != "" {
			if !audioSegmentRE.MatchString(seg.File) {
				seg.File, seg.Bytes = "", 0
				rewrite = true
			} else if fi, err := root.Stat(dir + "/" + seg.File); err != nil || !fi.Mode().IsRegular() {
				seg.File, seg.Bytes = "", 0
				rewrite = true
			} else {
				if seg.Bytes != fi.Size() {
					seg.Bytes = fi.Size()
					rewrite = true
				}
				listed[seg.File] = true
				if n, _ := strconv.Atoi(strings.TrimSuffix(seg.File, ".ogg")); n > s.seq[captureID] {
					s.seq[captureID] = n
				}
			}
		} else if seg.Bytes != 0 {
			seg.Bytes = 0
			rewrite = true
		}

		if seg.VideoFile != "" {
			if !videoSegmentRE.MatchString(seg.VideoFile) {
				seg.VideoFile, seg.VideoBytes = "", 0
				rewrite = true
			} else if fi, err := root.Stat(dir + "/" + seg.VideoFile); err != nil || !fi.Mode().IsRegular() {
				seg.VideoFile, seg.VideoBytes = "", 0
				rewrite = true
			} else {
				if seg.VideoBytes != fi.Size() {
					seg.VideoBytes = fi.Size()
					rewrite = true
				}
				listed[seg.VideoFile] = true
				if n, _ := strconv.Atoi(strings.TrimSuffix(seg.VideoFile, ".mp4")); n > s.seq[captureID] {
					s.seq[captureID] = n
				}
			}
		} else if seg.VideoBytes != 0 {
			seg.VideoBytes = 0
			rewrite = true
		}

		if seg.File == "" && seg.VideoFile == "" {
			rewrite = true
			continue
		}
		kept = append(kept, seg)
		totalBytes += seg.Bytes + seg.VideoBytes
	}
	ix.Segments = kept
	if ix.TotalBytes != totalBytes {
		ix.TotalBytes = totalBytes
		rewrite = true
	}

	// Remove half-written .part/.tmp files and any unlisted files.
	names, _ := readDirNames(root, dir)
	for _, n := range names {
		if n != indexFile && !listed[n] {
			_ = root.RemoveAll(dir + "/" + n)
		}
	}

	// Mark any interrupted running/paused capture as ended.
	if ix.State != StateEnded {
		ix.State = StateEnded
		if ix.StopReason == "" {
			ix.StopReason = "restart"
		}
		ended := now
		if ix.EndedAt == nil {
			ix.EndedAt = &ended
		}
		if !ix.StartedAt.IsZero() && ix.EndedAt.After(ix.StartedAt) {
			ix.DurationSeconds = ix.EndedAt.Sub(ix.StartedAt).Seconds()
		}
		rewrite = true
	} else if ix.EndedAt == nil {
		ended := now
		if len(ix.Segments) > 0 {
			ended = ix.Segments[len(ix.Segments)-1].End
		}
		ix.EndedAt = &ended
		rewrite = true
	}

	return &ix, rewrite
}

func captureDir(profile, sessionID, captureID string) string {
	return profile + "/" + sessionID + "/" + captureID
}

func readDirNames(root *os.Root, dir string) ([]string, error) {
	f, err := root.Open(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	names, err := f.Readdirnames(-1)
	sort.Strings(names)
	return names, err
}

func sanitizeLog(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c < 0x20 || c > 0x7e {
			b[i] = '?'
		}
	}
	return string(b)
}

func (s *Store) putLocked(ix *CaptureInfo) {
	if s.cat[ix.Profile] == nil {
		s.cat[ix.Profile] = map[string]map[string]*CaptureInfo{}
	}
	if s.cat[ix.Profile][ix.SessionID] == nil {
		s.cat[ix.Profile][ix.SessionID] = map[string]*CaptureInfo{}
	}
	s.cat[ix.Profile][ix.SessionID][ix.ID] = ix
	s.byID[ix.ID] = ix
}

func (s *Store) usageLocked() (total int64, byProfile map[string]int64) {
	byProfile = map[string]int64{}
	for p, sessions := range s.cat {
		for _, captures := range sessions {
			for _, ix := range captures {
				byProfile[p] += ix.TotalBytes + ix.indexSize
			}
		}
	}
	for p, n := range s.pendingProf {
		byProfile[p] += n
	}
	for _, n := range byProfile {
		total += n
	}
	return total, byProfile
}

// Usage reports total bytes held by captures (committed + index + in-flight)
// overall and by profile.
func (s *Store) Usage() (total int64, byProfile map[string]int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.usageLocked()
}

func (s *Store) isFinishedLocked(ix *CaptureInfo) bool {
	return ix.State == StateEnded && s.writing[ix.ID] == 0 && s.pending[ix.ID] == 0
}

func (s *Store) captureBytesLocked(ix *CaptureInfo) int64 {
	return ix.TotalBytes + ix.indexSize
}

func (s *Store) endedAtOf(ix *CaptureInfo) time.Time {
	if ix.EndedAt != nil {
		return *ix.EndedAt
	}
	return ix.StartedAt
}

func (s *Store) removeCaptureLocked(ix *CaptureInfo) bool {
	if s.root == nil {
		return false
	}
	dir := captureDir(ix.Profile, ix.SessionID, ix.ID)
	if err := s.root.RemoveAll(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.log.Warn("removing capture folder", "profile", ix.Profile, "session", ix.SessionID, "capture", ix.ID, "err", err)
		return false
	}
	delete(s.byID, ix.ID)
	delete(s.seq, ix.ID)
	if sessions := s.cat[ix.Profile]; sessions != nil {
		if captures := sessions[ix.SessionID]; captures != nil {
			delete(captures, ix.ID)
			if len(captures) == 0 {
				delete(sessions, ix.SessionID)
				_ = s.root.Remove(ix.Profile + "/" + ix.SessionID)
			}
		}
		if len(sessions) == 0 {
			delete(s.cat, ix.Profile)
			_ = s.root.Remove(ix.Profile)
		}
	}
	return true
}

// sweepLocked deletes finished captures whose EndedAt is older than Retention.
// Running/paused captures are never evicted.
func (s *Store) sweepLocked() {
	if s.root == nil {
		return
	}
	lim := s.Limits()
	if lim.Retention <= 0 {
		return
	}
	cutoff := s.nowLocked().Add(-lim.Retention)
	var expired []*CaptureInfo
	for _, ix := range s.byID {
		if s.isFinishedLocked(ix) && !s.endedAtOf(ix).After(cutoff) {
			expired = append(expired, ix)
		}
	}
	for _, ix := range expired {
		s.removeCaptureLocked(ix)
	}
}

func (s *Store) oldestFinishedLocked() *CaptureInfo {
	var oldest *CaptureInfo
	for _, ix := range s.byID {
		if !s.isFinishedLocked(ix) {
			continue
		}
		if oldest == nil || compareFinished(ix, oldest) < 0 {
			oldest = ix
		}
	}
	return oldest
}

func compareFinished(a, b *CaptureInfo) int {
	ae, be := a.StartedAt, b.StartedAt
	if a.EndedAt != nil {
		ae = *a.EndedAt
	}
	if b.EndedAt != nil {
		be = *b.EndedAt
	}
	if ae.Before(be) {
		return -1
	}
	if ae.After(be) {
		return 1
	}
	if a.StartedAt.Before(b.StartedAt) {
		return -1
	}
	if a.StartedAt.After(b.StartedAt) {
		return 1
	}
	return strings.Compare(a.ID, b.ID)
}

func (s *Store) givableBytesLocked() int64 {
	var givable int64
	for _, ix := range s.byID {
		if s.isFinishedLocked(ix) {
			givable += s.captureBytesLocked(ix)
		}
	}
	return givable
}

// trimLocked evicts oldest finished captures until under MaxBytes (and above
// MinFree if evicting finished captures can reach it). Never evicts a running capture.
func (s *Store) trimLocked() {
	if s.root == nil {
		return
	}
	lim := s.Limits()
	for {
		total, _ := s.usageLocked()
		free, err := s.Free()
		if err != nil {
			free = 1 << 62
		}
		overCap := total > lim.MaxBytes
		underFree := free < lim.MinFree
		if !overCap && !underFree {
			return
		}
		// If only underFree and even removing all finished captures cannot
		// restore MinFree, leave finished captures intact.
		if !overCap && free+s.givableBytesLocked() < lim.MinFree {
			return
		}
		oldest := s.oldestFinishedLocked()
		if oldest == nil || !s.removeCaptureLocked(oldest) {
			return
		}
	}
}

// Sweep removes expired finished captures and trims oldest finished captures
// to stay within MaxBytes and MinFree. Never evicts a running capture.
func (s *Store) Sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.root != nil {
		s.sweepLocked()
		s.trimLocked()
	}
}

// reserve ensures room for n more bytes of captureID (profile) within MaxBytes
// and MinFree. It deletes expired finished captures first, then oldest finished
// captures by EndedAt. It NEVER evicts a running capture. If still no room,
// nothing more is evicted and it returns false.
func (s *Store) reserve(profile, captureID string, n int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	lim := s.Limits()
	if s.root != nil {
		s.sweepLocked()
	}
	for {
		total, _ := s.usageLocked()
		free, err := s.Free()
		if err != nil {
			free = 1 << 62
		}
		if total+n <= lim.MaxBytes && free-n >= lim.MinFree {
			s.pending[captureID] += n
			s.pendingProf[profile] += n
			s.noRoomWarned = false
			return true
		}
		givable := s.givableBytesLocked()
		if total-givable+n > lim.MaxBytes || free+givable-n < lim.MinFree {
			if !s.noRoomWarned {
				s.noRoomWarned = true
				s.log.Warn("no room for capture within limits",
					"free", free, "min_free", lim.MinFree, "captures", total, "max_bytes", lim.MaxBytes)
			}
			return false
		}
		oldest := s.oldestFinishedLocked()
		if oldest == nil || !s.removeCaptureLocked(oldest) {
			return false
		}
	}
}

func (s *Store) unreserveLocked(profile, captureID string, n int64) {
	if s.pending[captureID] -= n; s.pending[captureID] <= 0 {
		delete(s.pending, captureID)
	}
	if s.pendingProf[profile] -= n; s.pendingProf[profile] <= 0 {
		delete(s.pendingProf, profile)
	}
}

func segSortKey(seg Segment) string {
	if seg.File != "" {
		return seg.File
	}
	return seg.VideoFile
}

func (s *Store) writeIndexLocked(ix *CaptureInfo) error {
	sort.Slice(ix.Segments, func(i, j int) bool { return segSortKey(ix.Segments[i]) < segSortKey(ix.Segments[j]) })
	sort.Slice(ix.Gaps, func(i, j int) bool { return ix.Gaps[i].Start.Before(ix.Gaps[j].Start) })
	if ix.Segments == nil {
		ix.Segments = []Segment{}
	}
	b, err := json.Marshal(ix)
	if err != nil {
		return err
	}
	dir := captureDir(ix.Profile, ix.SessionID, ix.ID)
	tmp := dir + "/" + indexFile + tempSuffix
	if err := s.root.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := s.root.Rename(tmp, dir+"/"+indexFile); err != nil {
		_ = s.root.Remove(tmp)
		return err
	}
	ix.indexSize = int64(len(b))
	return nil
}

// createCapture initializes a capture folder and atomic index.json on disk.
func (s *Store) createCapture(info CaptureInfo) error {
	if err := checkAllIDs(info.Profile, info.SessionID, info.ID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	root, err := s.openRootLocked(true)
	if err != nil {
		return err
	}
	dir := captureDir(info.Profile, info.SessionID, info.ID)
	if err := root.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	ix := copyInfo(&info)
	if ix.Segments == nil {
		ix.Segments = []Segment{}
	}
	if err := s.writeIndexLocked(&ix); err != nil {
		return err
	}
	s.putLocked(&ix)
	return nil
}

// updateCaptureState updates state, stop reason, ended time, duration, and any
// new gaps, writing index.json atomically.
func (s *Store) updateCaptureState(profile, sessionID, captureID string, state State, endedAt *time.Time, stopReason string, durationSec float64, gaps []Gap) (CaptureInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ix := s.lookupLocked(profile, sessionID, captureID)
	if ix == nil || s.root == nil {
		return CaptureInfo{}, ErrNotFound
	}
	ix.State = state
	if endedAt != nil {
		t := *endedAt
		ix.EndedAt = &t
	}
	if stopReason != "" {
		ix.StopReason = stopReason
	}
	ix.DurationSeconds = durationSec
	if len(gaps) > 0 {
		ix.Gaps = append(ix.Gaps, gaps...)
	}
	if err := s.writeIndexLocked(ix); err != nil {
		return CaptureInfo{}, err
	}
	return copyInfo(ix), nil
}

// segmentDraft is an in-progress .ogg.part file being written.
type segmentDraft struct {
	s         *Store
	profile   string
	sessionID string
	captureID string
	name      string // final name e.g. 0001.ogg
	f         *os.File
	bytes     int64
}

func (s *Store) createSegment(profile, sessionID, captureID string, first []byte) (*segmentDraft, error) {
	if err := checkAllIDs(profile, sessionID, captureID); err != nil {
		return nil, err
	}
	if !s.reserve(profile, captureID, int64(len(first))) {
		return nil, ErrNoRoom
	}
	d, err := s.createSegmentReserved(profile, sessionID, captureID)
	if err != nil {
		s.mu.Lock()
		s.unreserveLocked(profile, captureID, int64(len(first)))
		s.mu.Unlock()
		return nil, err
	}
	if err := d.writeReserved(first); err != nil {
		d.abort()
		return nil, err
	}
	return d, nil
}

func (s *Store) createSegmentReserved(profile, sessionID, captureID string) (*segmentDraft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	root, err := s.openRootLocked(true)
	if err != nil {
		return nil, err
	}
	dir := captureDir(profile, sessionID, captureID)
	if err := root.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s.seq[captureID]++
	name := fmt.Sprintf("%04d.ogg", s.seq[captureID])
	f, err := root.OpenFile(dir+"/"+name+partSuffix, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	s.writing[captureID]++
	return &segmentDraft{
		s:         s,
		profile:   profile,
		sessionID: sessionID,
		captureID: captureID,
		name:      name,
		f:         f,
	}, nil
}

func (d *segmentDraft) write(b []byte) error {
	if !d.s.reserve(d.profile, d.captureID, int64(len(b))) {
		return ErrNoRoom
	}
	return d.writeReserved(b)
}

func (d *segmentDraft) writeReserved(b []byte) error {
	n, err := d.f.Write(b)
	d.bytes += int64(len(b))
	if err == nil && n < len(b) {
		err = errors.New("short write")
	}
	return err
}

func (d *segmentDraft) abort() {
	_ = d.f.Close()
	s := d.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.root != nil {
		_ = s.root.Remove(captureDir(d.profile, d.sessionID, d.captureID) + "/" + d.name + partSuffix)
	}
	s.unreserveLocked(d.profile, d.captureID, d.bytes)
	if s.writing[d.captureID]--; s.writing[d.captureID] <= 0 {
		delete(s.writing, d.captureID)
	}
}

// commit atomically renames the .part file to its final .ogg name and updates
// index.json so the segment is immediately downloadable while the capture runs.
func (d *segmentDraft) commit(start, end time.Time, gaps []Gap, durationSec float64) (Segment, error) {
	syncErr := d.f.Sync()
	closeErr := d.f.Close()
	s := d.s
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() {
		if s.writing[d.captureID]--; s.writing[d.captureID] <= 0 {
			delete(s.writing, d.captureID)
		}
	}()
	s.unreserveLocked(d.profile, d.captureID, d.bytes)

	dir := captureDir(d.profile, d.sessionID, d.captureID)
	partPath := dir + "/" + d.name + partSuffix
	finalPath := dir + "/" + d.name
	if err := errors.Join(syncErr, closeErr); err != nil {
		if s.root != nil {
			_ = s.root.Remove(partPath)
		}
		return Segment{}, err
	}
	if s.root == nil {
		return Segment{}, ErrNotFound
	}
	if err := s.root.Rename(partPath, finalPath); err != nil {
		_ = s.root.Remove(partPath)
		return Segment{}, err
	}
	ix := s.lookupLocked(d.profile, d.sessionID, d.captureID)
	if ix == nil {
		_ = s.root.Remove(finalPath)
		return Segment{}, ErrNotFound
	}
	seg := Segment{File: d.name, Start: start, End: end, Bytes: d.bytes}
	ix.Segments = append(ix.Segments, seg)
	ix.TotalBytes += seg.Bytes
	ix.DurationSeconds = durationSec
	if len(gaps) > 0 {
		ix.Gaps = append(ix.Gaps, gaps...)
	}
	if err := s.writeIndexLocked(ix); err != nil {
		return Segment{}, err
	}
	return seg, nil
}

// pairedSegmentDraft manages one logical segment NNNN with paired audio
// (NNNN.ogg.part) and video (NNNN.mp4.part) files written concurrently under
// the same sequence number and finalized atomically together.
type pairedSegmentDraft struct {
	s         *Store
	profile   string
	sessionID string
	captureID string

	mu         sync.Mutex
	seq        int
	audioName  string
	audioFile  *os.File
	audioBytes int64
	videoName  string
	videoFile  *os.File
	videoBytes int64
	closed     bool
}

func (s *Store) newPairedSegment(profile, sessionID, captureID string) (*pairedSegmentDraft, error) {
	if err := checkAllIDs(profile, sessionID, captureID); err != nil {
		return nil, err
	}
	return &pairedSegmentDraft{
		s:         s,
		profile:   profile,
		sessionID: sessionID,
		captureID: captureID,
	}, nil
}

func (d *pairedSegmentDraft) openTrack(ext string, first []byte) error {
	n := int64(len(first))
	if !d.s.reserve(d.profile, d.captureID, n) {
		return ErrNoRoom
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		d.s.mu.Lock()
		d.s.unreserveLocked(d.profile, d.captureID, n)
		d.s.mu.Unlock()
		return errors.New("segment draft is closed")
	}

	d.s.mu.Lock()
	root, err := d.s.openRootLocked(true)
	if err != nil {
		d.s.unreserveLocked(d.profile, d.captureID, n)
		d.s.mu.Unlock()
		return err
	}
	dir := captureDir(d.profile, d.sessionID, d.captureID)
	if err := root.MkdirAll(dir, 0o700); err != nil {
		d.s.unreserveLocked(d.profile, d.captureID, n)
		d.s.mu.Unlock()
		return err
	}
	allocated := false
	seq := d.seq
	if seq == 0 {
		d.s.seq[d.captureID]++
		seq = d.s.seq[d.captureID]
		d.s.writing[d.captureID]++
		allocated = true
	}
	name := fmt.Sprintf("%04d.%s", seq, ext)
	f, err := root.OpenFile(dir+"/"+name+partSuffix, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if allocated {
			if d.s.seq[d.captureID] == seq {
				d.s.seq[d.captureID]--
			}
			if d.s.writing[d.captureID]--; d.s.writing[d.captureID] <= 0 {
				delete(d.s.writing, d.captureID)
			}
		}
		d.s.unreserveLocked(d.profile, d.captureID, n)
		d.s.mu.Unlock()
		return err
	}
	d.s.mu.Unlock()

	written, werr := f.Write(first)
	if werr == nil && written < len(first) {
		werr = errors.New("short write")
	}
	if werr != nil {
		_ = f.Close()
		d.s.mu.Lock()
		if d.s.root != nil {
			_ = d.s.root.Remove(dir + "/" + name + partSuffix)
		}
		if allocated {
			if d.s.seq[d.captureID] == seq {
				d.s.seq[d.captureID]--
			}
			if d.s.writing[d.captureID]--; d.s.writing[d.captureID] <= 0 {
				delete(d.s.writing, d.captureID)
			}
		}
		d.s.unreserveLocked(d.profile, d.captureID, n)
		d.s.mu.Unlock()
		return werr
	}

	d.seq = seq
	if ext == "ogg" {
		d.audioName = name
		d.audioFile = f
		d.audioBytes += n
	} else {
		d.videoName = name
		d.videoFile = f
		d.videoBytes += n
	}
	return nil
}

func (d *pairedSegmentDraft) openAudio(first []byte) error { return d.openTrack("ogg", first) }
func (d *pairedSegmentDraft) openVideo(first []byte) error { return d.openTrack("mp4", first) }

func (d *pairedSegmentDraft) writeAudio(b []byte) error {
	n := int64(len(b))
	if !d.s.reserve(d.profile, d.captureID, n) {
		return ErrNoRoom
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.audioFile == nil {
		d.s.mu.Lock()
		d.s.unreserveLocked(d.profile, d.captureID, n)
		d.s.mu.Unlock()
		return errors.New("audio track is not open")
	}
	written, err := d.audioFile.Write(b)
	d.audioBytes += n
	if err == nil && written < len(b) {
		err = errors.New("short write")
	}
	return err
}

func (d *pairedSegmentDraft) writeVideo(b []byte) error {
	n := int64(len(b))
	if !d.s.reserve(d.profile, d.captureID, n) {
		return ErrNoRoom
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.videoFile == nil {
		d.s.mu.Lock()
		d.s.unreserveLocked(d.profile, d.captureID, n)
		d.s.mu.Unlock()
		return errors.New("video track is not open")
	}
	written, err := d.videoFile.Write(b)
	d.videoBytes += n
	if err == nil && written < len(b) {
		err = errors.New("short write")
	}
	return err
}

func (d *pairedSegmentDraft) stats() (hasBoth bool, audioBytes, videoBytes int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.audioFile != nil && d.videoFile != nil, d.audioBytes, d.videoBytes
}

func (d *pairedSegmentDraft) abort() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	d.closed = true
	if d.audioFile != nil {
		_ = d.audioFile.Close()
	}
	if d.videoFile != nil {
		_ = d.videoFile.Close()
	}
	s := d.s
	s.mu.Lock()
	defer s.mu.Unlock()
	dir := captureDir(d.profile, d.sessionID, d.captureID)
	if s.root != nil {
		if d.audioName != "" {
			_ = s.root.Remove(dir + "/" + d.audioName + partSuffix)
		}
		if d.videoName != "" {
			_ = s.root.Remove(dir + "/" + d.videoName + partSuffix)
		}
	}
	if total := d.audioBytes + d.videoBytes; total > 0 {
		s.unreserveLocked(d.profile, d.captureID, total)
	}
	if d.seq != 0 {
		if s.seq[d.captureID] == d.seq {
			s.seq[d.captureID]--
		}
		if s.writing[d.captureID]--; s.writing[d.captureID] <= 0 {
			delete(s.writing, d.captureID)
		}
	}
}

func (d *pairedSegmentDraft) commit(start, end time.Time, gaps []Gap, durationSec float64) (Segment, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return Segment{}, errors.New("segment draft already closed")
	}
	d.closed = true
	if d.seq == 0 {
		return Segment{}, nil
	}
	var ioErr error
	if d.audioFile != nil {
		ioErr = errors.Join(ioErr, d.audioFile.Sync(), d.audioFile.Close())
	}
	if d.videoFile != nil {
		ioErr = errors.Join(ioErr, d.videoFile.Sync(), d.videoFile.Close())
	}

	s := d.s
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() {
		if s.writing[d.captureID]--; s.writing[d.captureID] <= 0 {
			delete(s.writing, d.captureID)
		}
	}()
	if total := d.audioBytes + d.videoBytes; total > 0 {
		s.unreserveLocked(d.profile, d.captureID, total)
	}

	dir := captureDir(d.profile, d.sessionID, d.captureID)
	rollbackSeq := func() {
		if s.seq[d.captureID] == d.seq {
			s.seq[d.captureID]--
		}
	}
	cleanupParts := func() {
		if s.root == nil {
			return
		}
		if d.audioName != "" {
			_ = s.root.Remove(dir + "/" + d.audioName + partSuffix)
		}
		if d.videoName != "" {
			_ = s.root.Remove(dir + "/" + d.videoName + partSuffix)
		}
	}
	if d.audioName == "" || d.videoName == "" {
		cleanupParts()
		rollbackSeq()
		return Segment{}, errors.New("paired segment draft is incomplete")
	}
	if ioErr != nil {
		cleanupParts()
		rollbackSeq()
		return Segment{}, ioErr
	}
	if s.root == nil {
		rollbackSeq()
		return Segment{}, ErrNotFound
	}

	audioRenamed := false
	if d.audioName != "" {
		if err := s.root.Rename(dir+"/"+d.audioName+partSuffix, dir+"/"+d.audioName); err != nil {
			cleanupParts()
			rollbackSeq()
			return Segment{}, err
		}
		audioRenamed = true
	}
	videoRenamed := false
	if d.videoName != "" {
		if err := s.root.Rename(dir+"/"+d.videoName+partSuffix, dir+"/"+d.videoName); err != nil {
			if audioRenamed {
				_ = s.root.Remove(dir + "/" + d.audioName)
			}
			cleanupParts()
			rollbackSeq()
			return Segment{}, err
		}
		videoRenamed = true
	}

	ix := s.lookupLocked(d.profile, d.sessionID, d.captureID)
	if ix == nil {
		if audioRenamed {
			_ = s.root.Remove(dir + "/" + d.audioName)
		}
		if videoRenamed {
			_ = s.root.Remove(dir + "/" + d.videoName)
		}
		rollbackSeq()
		return Segment{}, ErrNotFound
	}
	seg := Segment{
		File:       d.audioName,
		Start:      start,
		End:        end,
		Bytes:      d.audioBytes,
		VideoFile:  d.videoName,
		VideoBytes: d.videoBytes,
	}
	ix.Segments = append(ix.Segments, seg)
	ix.TotalBytes += seg.Bytes + seg.VideoBytes
	ix.DurationSeconds = durationSec
	if len(gaps) > 0 {
		ix.Gaps = append(ix.Gaps, gaps...)
	}
	if err := s.writeIndexLocked(ix); err != nil {
		return Segment{}, err
	}
	return seg, nil
}

func (s *Store) lookupLocked(profile, sessionID, captureID string) *CaptureInfo {
	if sessions := s.cat[profile]; sessions != nil {
		if captures := sessions[sessionID]; captures != nil {
			return captures[captureID]
		}
	}
	return nil
}

func copyInfo(ix *CaptureInfo) CaptureInfo {
	c := *ix
	if ix.Region != nil {
		r := *ix.Region
		c.Region = &r
	}
	if ix.EndedAt != nil {
		t := *ix.EndedAt
		c.EndedAt = &t
	}
	if ix.Segments != nil {
		c.Segments = slices.Clone(ix.Segments)
	} else {
		c.Segments = []Segment{}
	}
	if ix.Gaps != nil {
		c.Gaps = slices.Clone(ix.Gaps)
	}
	return c
}

func sortCapturesNewestFirst(out []CaptureInfo) {
	sort.Slice(out, func(i, j int) bool {
		if !out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].StartedAt.After(out[j].StartedAt)
		}
		return out[i].ID > out[j].ID
	})
}

// Get returns a capture by its ID across all profiles and sessions.
func (s *Store) Get(captureID string) (CaptureInfo, error) {
	if err := checkCaptureID(captureID); err != nil {
		return CaptureInfo{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ix := s.byID[captureID]
	if ix == nil {
		return CaptureInfo{}, ErrNotFound
	}
	return copyInfo(ix), nil
}

// GetInSession returns one capture scoped to profile and sessionID.
func (s *Store) GetInSession(profile, sessionID, captureID string) (CaptureInfo, error) {
	if err := checkAllIDs(profile, sessionID, captureID); err != nil {
		return CaptureInfo{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ix := s.lookupLocked(profile, sessionID, captureID)
	if ix == nil {
		return CaptureInfo{}, ErrNotFound
	}
	return copyInfo(ix), nil
}

// ListSession returns all captures for a session, newest first.
func (s *Store) ListSession(profile, sessionID string) []CaptureInfo {
	if checkProfile(profile) != nil || checkSession(sessionID) != nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []CaptureInfo
	for _, ix := range s.cat[profile][sessionID] {
		out = append(out, copyInfo(ix))
	}
	sortCapturesNewestFirst(out)
	return out
}

// ListProfile returns all captures for a profile, newest first.
func (s *Store) ListProfile(profile string) []CaptureInfo {
	if checkProfile(profile) != nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []CaptureInfo
	for _, captures := range s.cat[profile] {
		for _, ix := range captures {
			out = append(out, copyInfo(ix))
		}
	}
	sortCapturesNewestFirst(out)
	return out
}

// ListAll returns all captures across all profiles, newest first.
func (s *Store) ListAll() []CaptureInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]CaptureInfo, 0, len(s.byID))
	for _, ix := range s.byID {
		out = append(out, copyInfo(ix))
	}
	sortCapturesNewestFirst(out)
	return out
}

// OpenSegment opens one finalized segment file for reading. filename is
// strictly validated and must appear in the capture's finalized segments list.
func (s *Store) OpenSegment(profile, sessionID, captureID, filename string) (*os.File, Segment, error) {
	if err := checkAllIDs(profile, sessionID, captureID); err != nil || !segmentRE.MatchString(filename) {
		return nil, Segment{}, ErrNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ix := s.lookupLocked(profile, sessionID, captureID)
	if ix == nil || s.root == nil {
		return nil, Segment{}, ErrNotFound
	}
	for _, seg := range ix.Segments {
		if seg.File == filename || (seg.VideoFile != "" && seg.VideoFile == filename) {
			f, err := s.root.Open(captureDir(profile, sessionID, captureID) + "/" + filename)
			if errors.Is(err, fs.ErrNotExist) {
				return nil, Segment{}, ErrNotFound
			}
			return f, seg, err
		}
	}
	return nil, Segment{}, ErrNotFound
}

// Delete deletes a finished capture and its files. It refuses with
// ErrCaptureRunning if the capture is still running/paused or writing segments.
func (s *Store) Delete(profile, sessionID, captureID string) error {
	if err := checkAllIDs(profile, sessionID, captureID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ix := s.lookupLocked(profile, sessionID, captureID)
	if ix == nil {
		return ErrNotFound
	}
	if !s.isFinishedLocked(ix) {
		return ErrCaptureRunning
	}
	if !s.removeCaptureLocked(ix) {
		return fmt.Errorf("removing capture %s", captureID)
	}
	return nil
}

// MoveAside atomically moves a profile's captures folder aside during profile
// deletion, returning restore (on failure) and remove (on success) callbacks.
// Matches recording.Store.MoveAside.
func (s *Store) MoveAside(profile, stagingID string) (restore func() error, remove func(), err error) {
	noop := func() error { return nil }
	if err := checkProfile(profile); err != nil {
		return nil, nil, err
	}
	if !stagingRE.MatchString(stagingID) {
		return nil, nil, errors.New("invalid staging id")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	root, err := s.openRootLocked(false)
	if err != nil {
		return nil, nil, err
	}
	if root == nil {
		return noop, func() {}, nil
	}
	if _, err := root.Stat(profile); errors.Is(err, fs.ErrNotExist) {
		return noop, func() {}, nil
	}
	if s.pendingProf[profile] > 0 {
		return nil, nil, errors.New("a capture of this profile is still running")
	}
	for _, captures := range s.cat[profile] {
		for _, ix := range captures {
			if !s.isFinishedLocked(ix) {
				return nil, nil, errors.New("a capture of this profile is still running")
			}
		}
	}
	aside := deletedPrefix + profile + "-" + stagingID
	if err := root.Rename(profile, aside); err != nil {
		return nil, nil, fmt.Errorf("moving the profile's captures aside: %w", err)
	}
	heldSessions := s.cat[profile]
	delete(s.cat, profile)
	for _, captures := range heldSessions {
		for id := range captures {
			delete(s.byID, id)
		}
	}
	restore = func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := root.Rename(aside, profile); err != nil {
			return err
		}
		if heldSessions != nil {
			s.cat[profile] = heldSessions
			for _, captures := range heldSessions {
				for id, ix := range captures {
					s.byID[id] = ix
				}
			}
		}
		return nil
	}
	remove = func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := root.RemoveAll(aside); err != nil {
			s.log.Warn("removing a deleted profile's captures; will retry at next start", "profile", profile, "err", err)
		}
	}
	return restore, remove, nil
}
