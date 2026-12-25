// Package profiles stores profiles: saved browser identities, each with its
// own persistent folder and settings.
package profiles

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata" // the orchestrator image has no zoneinfo to check time zones against
)

// Mode is how agents drive a session by default.
type Mode string

const (
	ModeAPI    Mode = "api"    // CDP
	ModeVisual Mode = "visual" // screenshots plus OS-level input
)

// HandoffPolicy is what a human must pass to open a handoff link.
type HandoffPolicy string

const (
	PolicyLink   HandoffPolicy = "link"   // the link alone
	PolicyPIN    HandoffPolicy = "pin"    // the link plus the handoff PIN
	PolicySignIn HandoffPolicy = "signin" // the admin password
)

// Pace is how agents' input moves when a call doesn't say.
type Pace string

const (
	PaceHuman   Pace = "human"   // the pointer glides, keys come at a typist's rhythm
	PaceInstant Pace = "instant" // at once
)

// ImportState tracks an offline cookie/localStorage import (#127).
type ImportState string

const (
	ImportNone        ImportState = ""
	ImportNew         ImportState = "importing_new"      // profile created by import; deleted if interrupted
	ImportExisting    ImportState = "importing_existing" // existing profile being merged; flagged interrupted on restart
	ImportInterrupted ImportState = "interrupted"        // shown on profile page until next import or dismissal
)

// Screen size limits, matching what the browser image accepts.
const (
	MinWidth, MinHeight = 640, 480
	MaxWidth, MaxHeight = 7680, 4320
)

// AutoStopChoices are the idle timeouts a profile can have, in minutes; 0 is never.
var AutoStopChoices = []int{5, 10, 15, 30, 0}

var (
	ErrNotFound = errors.New("profile not found")
	ErrExists   = errors.New("a profile with that name already exists")
)

var nameRE = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,30}[a-z0-9])?$`)

// Profile is a saved browser identity and its settings. Settings apply the
// next time its browser starts.
type Profile struct {
	Name        string
	DefaultMode Mode
	// AutoStop is how long the browser may sit idle before it is stopped; 0 is never.
	AutoStop      time.Duration
	Width, Height int
	// Proxy is the upstream proxy URL, which may carry credentials: never
	// log it. It may be a template holding StickyPlaceholder in its user
	// name or password, stored and shown to the admin as such (agents see
	// only that a profile is proxied) and filled in only when the browser
	// starts.
	Proxy string `json:"-"`
	// StickyToken is what StickyPlaceholder becomes in this profile's
	// proxy: 8 characters from a-z0-9, given once (see Store.StickyToken)
	// and changed only by Store.NewExit. It is as secret as the proxy's
	// password: never log it, show it, or hand it to an agent. Update
	// never changes it.
	StickyToken   string `json:"-"`
	HandoffPolicy HandoffPolicy
	// TimeZone and Locale, when set, are used instead of the ones matching
	// the exit location: an IANA zone such as Europe/Berlin and a BCP 47
	// locale such as de-DE.
	TimeZone string
	Locale   string
	// LocalNetwork lets pages reach private addresses: the LAN, the Docker
	// host and its other containers. Loopback and link-local addresses (the
	// cloud metadata endpoint) stay out of reach. Only the admin sets it.
	LocalNetwork bool
	// BlockAds makes the browser refuse connections to ad and tracker
	// domains (PROJ-119). Only the admin sets it; an agent can turn it
	// off for one session, not here.
	BlockAds bool
	// Record keeps what agents do on the screen, for the admin to replay
	// (PROJ-23): only while an agent acts, never while a person has
	// control. Off by default; only the admin sets it, never an agent
	// (an agent that could turn it off would hide what it did).
	Record bool
	// AllowSoundCapture lets agents capture a profile's sound. Off by
	// default; only the admin sets it in the web UI, never an agent or
	// an archive import.
	AllowSoundCapture bool
	DevTools          bool
	// DevToolsOrigins holds canonical newline-separated HTTP(S) origins
	// trusted for richer DevTools inspection. Empty (with DevToolsAllOrigins
	// false) grants metadata only. Only the admin sets these on a stopped
	// profile; agents can never write them.
	DevToolsOrigins    string
	DevToolsAllOrigins bool
	// Pace is the pace agents' input takes when a call doesn't give one:
	// PaceHuman (the default; "" is read as it) or PaceInstant. A call's
	// own pace wins. Agents may set it when creating a profile: it is
	// how input looks, not a security setting.
	Pace Pace
	// Site is the profile's main site as set, a hostname such as
	// mail.google.com: its favicon is the profile's icon. Optional.
	Site string
	// SiteInferred is the most visited site in the profile's history,
	// for when Site isn't set. BrowserPier records it when the browser
	// stops; it can't be set, and never replaces Site.
	SiteInferred string
	// IconGlyph and IconColor are the icon shown when the site's favicon
	// isn't known, from Glyphs and Colors; empty picks one from the name
	// (see Icon).
	IconGlyph, IconColor string
	// Location is where the browser appeared to be the last time it ran.
	// BrowserPier records it; it can't be set.
	Location Location
	// ImportState records an offline cookie/localStorage import in progress
	// or interrupted by an orchestrator restart (#127).
	ImportState ImportState
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// Location is a browser's exit location as last seen.
type Location struct {
	Country   string // ISO 3166-1 alpha-2
	TimeZone  string // IANA
	IP        string
	CheckedAt time.Time // zero if never
}

var localeRE = regexp.MustCompile(`^[a-z]{2,3}(-[A-Z]{2})?$`)

// New returns a profile with the default settings.
func New(name string) Profile {
	return Profile{
		Name:          name,
		DefaultMode:   ModeVisual,
		AutoStop:      15 * time.Minute,
		Width:         1440,
		Height:        900,
		HandoffPolicy: PolicyPIN,
		BlockAds:      true,
		Pace:          PaceHuman,
	}
}

// Screen is the size in the WIDTHxHEIGHT form the browser image takes.
func (p Profile) Screen() string { return fmt.Sprintf("%dx%d", p.Width, p.Height) }

func redactProxy(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "[redacted]"
	}
	if u.User != nil {
		return u.Scheme + "://[redacted]@" + u.Host
	}
	return u.Scheme + "://" + u.Host
}

// LogValue redacts Proxy credentials and StickyToken for slog.
func (p Profile) LogValue() slog.Value {
	sticky := ""
	if p.StickyToken != "" {
		sticky = "[redacted]"
	}
	return slog.GroupValue(
		slog.String("name", p.Name),
		slog.String("default_mode", string(p.DefaultMode)),
		slog.String("proxy", redactProxy(p.Proxy)),
		slog.String("sticky_token", sticky),
	)
}

// String redacts Proxy credentials and StickyToken in fmt formatting.
func (p Profile) String() string {
	sticky := ""
	if p.StickyToken != "" {
		sticky = "[redacted]"
	}
	return fmt.Sprintf("Profile{Name:%q DefaultMode:%q Proxy:%q StickyToken:%q}", p.Name, p.DefaultMode, redactProxy(p.Proxy), sticky)
}

// GoString redacts Proxy credentials and StickyToken in %#v formatting.
func (p Profile) GoString() string { return p.String() }

// Validate reports the first setting that isn't allowed.
func (p Profile) Validate() error {
	if !nameRE.MatchString(p.Name) {
		return fmt.Errorf("name %q: use 1 to 32 lowercase letters, numbers and dashes, not starting or ending with a dash", p.Name)
	}
	if p.DefaultMode != ModeAPI && p.DefaultMode != ModeVisual {
		return fmt.Errorf("default mode %q: want %q or %q", p.DefaultMode, ModeAPI, ModeVisual)
	}
	if !validAutoStop(p.AutoStop) {
		return fmt.Errorf("auto-stop %s: want 5, 10, 15 or 30 minutes, or 0 for never", p.AutoStop)
	}
	if p.Width < MinWidth || p.Height < MinHeight || p.Width > MaxWidth || p.Height > MaxHeight {
		return fmt.Errorf("screen %s: want between %dx%d and %dx%d", p.Screen(), MinWidth, MinHeight, MaxWidth, MaxHeight)
	}
	switch p.HandoffPolicy {
	case PolicyLink, PolicyPIN, PolicySignIn:
	default:
		return fmt.Errorf("handoff policy %q: want %q, %q or %q", p.HandoffPolicy, PolicyLink, PolicyPIN, PolicySignIn)
	}
	switch p.Pace {
	case "", PaceHuman, PaceInstant:
	default:
		return fmt.Errorf("pace %q: want %q or %q", p.Pace, PaceHuman, PaceInstant)
	}
	if p.TimeZone != "" {
		if _, err := time.LoadLocation(p.TimeZone); err != nil || p.TimeZone == "Local" {
			return fmt.Errorf("time zone %q: want an IANA name such as Europe/Berlin", p.TimeZone)
		}
	}
	if p.Locale != "" && !localeRE.MatchString(p.Locale) {
		return fmt.Errorf("locale %q: want a language and country such as de-DE", p.Locale)
	}
	if err := validSite(p.Site); err != nil {
		return err
	}
	if err := validIcon(p.IconGlyph, p.IconColor); err != nil {
		return err
	}
	if p.StickyToken != "" && !stickyRE.MatchString(p.StickyToken) {
		return errors.New("sticky token: want 8 lowercase letters and digits")
	}
	if _, _, err := ParseDevToolsOriginsText(p.DevToolsOrigins); err != nil {
		return err
	}
	return validProxy(p.Proxy)
}

func validAutoStop(d time.Duration) bool {
	for _, m := range AutoStopChoices {
		if d == time.Duration(m)*time.Minute {
			return true
		}
	}
	return false
}

// ValidProxy checks a proxy URL or template by the rules a profile's is
// saved with. Its errors never echo the URL.
func ValidProxy(raw string) error { return validProxy(raw) }

// validProxy checks the proxy URL or template without ever echoing it,
// since it may hold a password. A template is checked filled in with a
// sample token, so what the browser gets passes the same rules.
func validProxy(raw string) error {
	if raw == "" {
		return nil
	}
	filled := FillSticky(raw, sampleSticky)
	// Braces left over are a placeholder outside the user info, or one
	// that isn't ours.
	if strings.ContainsAny(filled, "{}") {
		return errors.New("proxy: {sticky} is the only placeholder, and only in the user name or password")
	}
	u, err := url.Parse(filled)
	if err != nil {
		return errors.New("proxy: not a valid URL")
	}
	switch u.Scheme {
	case "http", "https", "socks5":
	default:
		return errors.New("proxy: the scheme must be http, https or socks5")
	}
	if u.Hostname() == "" || u.Port() == "" {
		return errors.New("proxy: give a host and a port, e.g. http://user:pass@proxy.example:8080")
	}
	if strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("proxy: give only scheme, credentials, host and port")
	}
	return checkCredentials(u)
}

// Store keeps profiles in the database.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

func NewStore(db *sql.DB) *Store { return &Store{db: db, now: time.Now} }

const columns = `name, default_mode, auto_stop_minutes, screen_width, screen_height, proxy, handoff_policy, created_at, updated_at,
	tz_override, locale_override, geo_country, geo_time_zone, geo_ip, geo_checked_at, local_network,
	site, site_inferred, icon_glyph, icon_color, block_ads, record_sessions, sticky_token, import_state, allow_sound_capture, devtools, pace, devtools_origins, devtools_all_origins`

// Create adds a new profile. SiteInferred and StickyToken are kept as
// given, for an imported profile; a profile without a token gets one.
func (s *Store) Create(ctx context.Context, p Profile) (Profile, error) {
	return s.create(ctx, p, ImportNone)
}

// CreateWithImportState adds a new profile with the given initial import_state
// in a single SQL statement, so concurrent readers never observe an uncommitted
// import as a normal profile (#127).
func (s *Store) CreateWithImportState(ctx context.Context, p Profile, state ImportState) (Profile, error) {
	return s.create(ctx, p, state)
}

func validImportState(state ImportState) error {
	switch state {
	case ImportNone, ImportNew, ImportExisting, ImportInterrupted:
		return nil
	default:
		return fmt.Errorf("invalid import state %q", state)
	}
}

func (s *Store) create(ctx context.Context, p Profile, state ImportState) (Profile, error) {
	if err := p.Validate(); err != nil {
		return Profile{}, err
	}
	if err := validImportState(state); err != nil {
		return Profile{}, err
	}
	if p.StickyToken == "" {
		p.StickyToken = NewStickyToken()
	}
	if p.Pace == "" {
		p.Pace = PaceHuman
	}
	_, canonOrigins, err := ParseDevToolsOriginsText(p.DevToolsOrigins)
	if err != nil {
		return Profile{}, err
	}
	p.DevToolsOrigins = canonOrigins
	if validSite(p.SiteInferred) != nil {
		p.SiteInferred = ""
	}
	now := s.now().Truncate(time.Millisecond)
	p.CreatedAt, p.UpdatedAt = now, now
	p.ImportState = state
	res, err := s.db.ExecContext(ctx, `INSERT INTO profiles (name, default_mode, auto_stop_minutes, screen_width, screen_height,
		proxy, handoff_policy, created_at, updated_at, tz_override, locale_override, local_network,
		site, site_inferred, icon_glyph, icon_color, block_ads, record_sessions, sticky_token, import_state, allow_sound_capture, devtools, pace, devtools_origins, devtools_all_origins) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (name) DO NOTHING`,
		p.Name, p.DefaultMode, int(p.AutoStop/time.Minute), p.Width, p.Height, p.Proxy, p.HandoffPolicy,
		now.UnixMilli(), now.UnixMilli(), p.TimeZone, p.Locale, p.LocalNetwork,
		p.Site, p.SiteInferred, p.IconGlyph, p.IconColor, p.BlockAds, p.Record, p.StickyToken, string(state), p.AllowSoundCapture, p.DevTools, p.Pace, p.DevToolsOrigins, p.DevToolsAllOrigins)
	if err != nil {
		return Profile{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return Profile{}, ErrExists
	}
	return p, nil
}

// Update replaces a profile's settings. The name can't change, nor what
// BrowserPier records itself (SiteInferred, Location), nor the sticky
// token (see NewExit).
func (s *Store) Update(ctx context.Context, p Profile) (Profile, error) {
	return s.update(ctx, p, true)
}

// UpdateKeepingDevTools leaves the current grants untouched in the same SQL
// statement. A concurrent admin edit can make a form's snapshot stale.
func (s *Store) UpdateKeepingDevTools(ctx context.Context, p Profile) (Profile, error) {
	return s.update(ctx, p, false)
}

func (s *Store) update(ctx context.Context, p Profile, updateDevTools bool) (Profile, error) {
	if err := p.Validate(); err != nil {
		return Profile{}, err
	}
	if p.Pace == "" {
		p.Pace = PaceHuman
	}
	_, canonOrigins, err := ParseDevToolsOriginsText(p.DevToolsOrigins)
	if err != nil {
		return Profile{}, err
	}
	p.DevToolsOrigins = canonOrigins
	now := s.now().Truncate(time.Millisecond)
	res, err := s.db.ExecContext(ctx, `UPDATE profiles SET default_mode = ?, auto_stop_minutes = ?, screen_width = ?,
		screen_height = ?, proxy = ?, handoff_policy = ?, tz_override = ?, locale_override = ?, local_network = ?,
		site = ?, icon_glyph = ?, icon_color = ?, block_ads = ?, record_sessions = ?, allow_sound_capture = ?, pace = ?,
        devtools = CASE WHEN ? THEN ? ELSE devtools END,
        devtools_origins = CASE WHEN ? THEN ? ELSE devtools_origins END,
        devtools_all_origins = CASE WHEN ? THEN ? ELSE devtools_all_origins END,
        updated_at = ? WHERE name = ?`,
		p.DefaultMode, int(p.AutoStop/time.Minute), p.Width, p.Height, p.Proxy, p.HandoffPolicy, p.TimeZone, p.Locale, p.LocalNetwork,
		p.Site, p.IconGlyph, p.IconColor, p.BlockAds, p.Record, p.AllowSoundCapture, p.Pace,
		updateDevTools, p.DevTools, updateDevTools, p.DevToolsOrigins, updateDevTools, p.DevToolsAllOrigins, now.UnixMilli(), p.Name)
	if err != nil {
		return Profile{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return Profile{}, ErrNotFound
	}
	return s.Get(ctx, p.Name)
}

// SetLocation records where the profile's browser appeared to be.
func (s *Store) SetLocation(ctx context.Context, name string, l Location) error {
	_, err := s.db.ExecContext(ctx, `UPDATE profiles SET geo_country = ?, geo_time_zone = ?, geo_ip = ?, geo_checked_at = ? WHERE name = ?`,
		l.Country, l.TimeZone, l.IP, l.CheckedAt.UnixMilli(), name)
	return err
}

// SetSiteInferred records the most visited site in the profile's history.
func (s *Store) SetSiteInferred(ctx context.Context, name, site string) error {
	if err := validSite(site); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE profiles SET site_inferred = ? WHERE name = ?`, site, name)
	return err
}

// SetImportState records or clears the profile's cookie import state (#127).
func (s *Store) SetImportState(ctx context.Context, name string, state ImportState) error {
	if err := validImportState(state); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE profiles SET import_state = ? WHERE name = ?`, string(state), name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// Get returns one profile.
func (s *Store) Get(ctx context.Context, name string) (Profile, error) {
	p, err := scan(s.db.QueryRowContext(ctx, `SELECT `+columns+` FROM profiles WHERE name = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return Profile{}, ErrNotFound
	}
	return p, err
}

// List returns every profile, by name.
func (s *Store) List(ctx context.Context) ([]Profile, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+columns+` FROM profiles ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Profile
	for rows.Next() {
		p, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Delete removes a profile's record and its session history, and with
// them (ON DELETE CASCADE) its vault login, standing approvals and fill
// history. Its folder is
// the caller's to remove (see sessions.Manager.DeleteProfile).
func (s *Store) Delete(ctx context.Context, name string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM profiles WHERE name = ?`, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func scan(row interface{ Scan(...any) error }) (Profile, error) {
	var p Profile
	var autoStop int
	var created, updated, checked int64
	err := row.Scan(&p.Name, &p.DefaultMode, &autoStop, &p.Width, &p.Height, &p.Proxy, &p.HandoffPolicy, &created, &updated,
		&p.TimeZone, &p.Locale, &p.Location.Country, &p.Location.TimeZone, &p.Location.IP, &checked, &p.LocalNetwork,
		&p.Site, &p.SiteInferred, &p.IconGlyph, &p.IconColor, &p.BlockAds, &p.Record, &p.StickyToken, &p.ImportState, &p.AllowSoundCapture, &p.DevTools, &p.Pace, &p.DevToolsOrigins, &p.DevToolsAllOrigins)
	p.AutoStop = time.Duration(autoStop) * time.Minute
	p.CreatedAt, p.UpdatedAt = time.UnixMilli(created), time.UnixMilli(updated)
	if checked != 0 {
		p.Location.CheckedAt = time.UnixMilli(checked)
	}
	return p, err
}
