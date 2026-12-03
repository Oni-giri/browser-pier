// Package settings stores the admin's defaults from the web UI's
// Settings screen: what new profiles start with, and the memory cap.
package settings

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"time"

	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/recording"
)

// Defaults and bounds for agent sound capture storage ("Space for captures").
const (
	DefaultCaptureCapMiB    = 1024 // 1 GiB
	MinCaptureCapMiB        = 64
	MaxCaptureCapMiB        = 1 << 20 // 1 TiB
	CaptureKeepFree         = 1 << 30 // 1 GiB left free on the disk
	DefaultCaptureRetention = 24 * time.Hour
)

// CaptureLimits are the storage limits for agent sound captures.
type CaptureLimits struct {
	Cap       int64         // bytes, all profiles together
	KeepFree  int64         // bytes left free on the disk
	Retention time.Duration // finished captures older than this go
}

// Settings are the admin's defaults.
type Settings struct {
	// DefaultPolicy is the handoff policy new profiles get.
	DefaultPolicy profiles.HandoffPolicy
	// DefaultAutoStop is new profiles' idle timeout, one of
	// profiles.AutoStopChoices; 0 is never.
	DefaultAutoStop time.Duration
	// DefaultProxy is new profiles' proxy URL, "" for none. It may hold
	// credentials: never log it.
	DefaultProxy string
	// DefaultBlockAds is whether new profiles block ad and tracker
	// domains (PROJ-119); on unless the admin turns it off.
	DefaultBlockAds bool
	// RAMLimitPercent caps the memory all browsers may use together, as a
	// share of the host's: 1 to 100, or 0 for not set here (the
	// BROWSERPIER_RAM_LIMIT_PERCENT default then applies).
	RAMLimitPercent int
	// RecordingRetentionDays is how long session recordings are kept
	// (PROJ-23), from recording.MinRetentionDays to MaxRetentionDays; 0
	// for the default.
	RecordingRetentionDays int
	// RecordingCapMiB is what all recordings may hold together, in MiB,
	// from recording.MinCapMiB to MaxCapMiB; 0 for the default.
	RecordingCapMiB int
	// CaptureCapMiB is what all agent sound captures may hold together,
	// in MiB, from MinCaptureCapMiB to MaxCaptureCapMiB; 0 for the
	// default (1024 MiB). Completely separate from RecordingCapMiB.
	CaptureCapMiB int
}

// RecordingLimits are the recordings' limits these settings give.
func (s Settings) RecordingLimits() recording.Limits {
	days, capMiB := s.RecordingRetentionDays, s.RecordingCapMiB
	if days == 0 {
		days = recording.DefaultRetentionDays
	}
	if capMiB == 0 {
		capMiB = recording.DefaultCapMiB
	}
	return recording.Limits{
		Retention: time.Duration(days) * 24 * time.Hour,
		Cap:       int64(capMiB) << 20,
		KeepFree:  recording.KeepFree,
	}
}

// CaptureLimits returns the sound capture storage limits these settings give.
func (s Settings) CaptureLimits() CaptureLimits {
	capMiB := s.CaptureCapMiB
	if capMiB == 0 {
		capMiB = DefaultCaptureCapMiB
	}
	return CaptureLimits{
		Cap:       int64(capMiB) << 20,
		KeepFree:  CaptureKeepFree,
		Retention: DefaultCaptureRetention,
	}
}

// defaults are the settings before the admin changes any.
func defaults() Settings {
	p := profiles.New("")
	return Settings{DefaultPolicy: p.HandoffPolicy, DefaultAutoStop: p.AutoStop, DefaultBlockAds: p.BlockAds,
		RecordingRetentionDays: recording.DefaultRetentionDays, RecordingCapMiB: recording.DefaultCapMiB,
		CaptureCapMiB: DefaultCaptureCapMiB}
}

// NewProfile is profiles.New with these defaults applied.
func (s Settings) NewProfile(name string) profiles.Profile {
	p := profiles.New(name)
	p.HandoffPolicy, p.AutoStop, p.Proxy, p.BlockAds = s.DefaultPolicy, s.DefaultAutoStop, s.DefaultProxy, s.DefaultBlockAds
	return p
}

// Validate reports the first setting that isn't allowed. Errors never
// echo the proxy URL.
func (s Settings) Validate() error {
	// A profile made from these defaults checks them the way any profile
	// is checked, proxy included.
	if err := s.NewProfile("default").Validate(); err != nil {
		return err
	}
	if s.RAMLimitPercent < 0 || s.RAMLimitPercent > 100 {
		return fmt.Errorf("RAM limit %d%%: want 1 to 100, or 0 for the default", s.RAMLimitPercent)
	}
	if d := s.RecordingRetentionDays; d != 0 && (d < recording.MinRetentionDays || d > recording.MaxRetentionDays) {
		return fmt.Errorf("keep recordings for %d days: want %d to %d", s.RecordingRetentionDays, recording.MinRetentionDays, recording.MaxRetentionDays)
	}
	if c := s.RecordingCapMiB; c != 0 && (c < recording.MinCapMiB || c > recording.MaxCapMiB) {
		return fmt.Errorf("recordings cap %d MiB: want %d MiB to %d MiB", s.RecordingCapMiB, recording.MinCapMiB, recording.MaxCapMiB)
	}
	if c := s.CaptureCapMiB; c != 0 && (c < MinCaptureCapMiB || c > MaxCaptureCapMiB) {
		return fmt.Errorf("captures cap %d MiB: want %d MiB to %d MiB", s.CaptureCapMiB, MinCaptureCapMiB, MaxCaptureCapMiB)
	}
	return nil
}

// Keys in the settings table; the ui. prefix keeps them apart from auth's.
const (
	keyPolicy   = "ui.default_handoff_policy"
	keyAutoStop = "ui.default_auto_stop_minutes"
	keyProxy    = "ui.default_proxy"
	keyRAM      = "ui.ram_limit_percent"
	keyBlockAds = "ui.default_block_ads"
	keyRecDays  = "ui.recording_retention_days"
	keyRecCap   = "ui.recording_cap_mib"
	keyCapCap   = "ui.capture_cap_mib"
)

// Store keeps the settings in the database's settings table.
type Store struct{ db *sql.DB }

func New(db *sql.DB) *Store { return &Store{db: db} }

// Get returns the settings, with the defaults for any never saved.
func (s *Store) Get(ctx context.Context) (Settings, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM settings WHERE key IN (?, ?, ?, ?, ?, ?, ?, ?)`,
		keyPolicy, keyAutoStop, keyProxy, keyRAM, keyBlockAds, keyRecDays, keyRecCap, keyCapCap)
	if err != nil {
		return Settings{}, err
	}
	defer func() { _ = rows.Close() }()
	out := defaults()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return Settings{}, err
		}
		switch k {
		case keyPolicy:
			out.DefaultPolicy = profiles.HandoffPolicy(v)
		case keyAutoStop:
			n, err := strconv.Atoi(v)
			if err != nil {
				return Settings{}, fmt.Errorf("stored setting %s: %w", k, err)
			}
			out.DefaultAutoStop = time.Duration(n) * time.Minute
		case keyProxy:
			out.DefaultProxy = v
		case keyRAM:
			if out.RAMLimitPercent, err = strconv.Atoi(v); err != nil {
				return Settings{}, fmt.Errorf("stored setting %s: %w", k, err)
			}
		case keyBlockAds:
			if out.DefaultBlockAds, err = strconv.ParseBool(v); err != nil {
				return Settings{}, fmt.Errorf("stored setting %s: %w", k, err)
			}
		case keyRecDays:
			if out.RecordingRetentionDays, err = strconv.Atoi(v); err != nil {
				return Settings{}, fmt.Errorf("stored setting %s: %w", k, err)
			}
		case keyRecCap:
			if out.RecordingCapMiB, err = strconv.Atoi(v); err != nil {
				return Settings{}, fmt.Errorf("stored setting %s: %w", k, err)
			}
		case keyCapCap:
			if out.CaptureCapMiB, err = strconv.Atoi(v); err != nil {
				return Settings{}, fmt.Errorf("stored setting %s: %w", k, err)
			}
		}
	}
	return out, rows.Err()
}

// Save checks the settings and stores them all, in one transaction.
func (s *Store) Save(ctx context.Context, set Settings) error {
	if err := set.Validate(); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, kv := range [][2]string{
		{keyPolicy, string(set.DefaultPolicy)},
		{keyAutoStop, strconv.Itoa(int(set.DefaultAutoStop / time.Minute))},
		{keyProxy, set.DefaultProxy},
		{keyRAM, strconv.Itoa(set.RAMLimitPercent)},
		{keyBlockAds, strconv.FormatBool(set.DefaultBlockAds)},
		{keyRecDays, strconv.Itoa(set.RecordingRetentionDays)},
		{keyRecCap, strconv.Itoa(set.RecordingCapMiB)},
		{keyCapCap, strconv.Itoa(set.CaptureCapMiB)},
	} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`, kv[0], kv[1]); err != nil {
			return err
		}
	}
	return tx.Commit()
}
