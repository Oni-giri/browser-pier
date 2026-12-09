// Package handoff lets an agent ask a person to take over its browser: a
// one-time link, checked against the profile's policy, that gives one
// browser control of that one profile until the person hands back.
package handoff

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/fence"
	"github.com/Oni-giri/browser-pier/internal/notify"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
	"github.com/Oni-giri/browser-pier/internal/webrtc"
)

// Reason says what kind of help is needed, so the page can word it.
type Reason string

const (
	SensitiveInput Reason = "sensitive_input" // login, 2FA, payment
	Captcha        Reason = "captcha"
	FileUpload     Reason = "file_upload"
	Review         Reason = "review" // check before the agent continues
	ManualStep     Reason = "manual_step"
	// Credential asks the person to approve a login from the vault being
	// filled (credential.go). Only BrowserPier opens one: an agent asks
	// with RequestCredential, never with this reason.
	Credential Reason = "credential"
)

//nolint:gosec // reasons' labels, not credentials
var reasons = map[Reason]string{
	SensitiveInput: "Sign-in or payment", Captcha: "CAPTCHA", FileUpload: "File upload", Review: "Review", ManualStep: "Manual step",
	Credential: "Login from the vault",
}

// Label is the reason in words.
func (r Reason) Label() string { return reasons[r] }

// Status is where a handoff stands.
type Status string

const (
	Pending   Status = "pending"   // waiting for the person
	Done      Status = "done"      // handed back
	Cant      Status = "cant"      // the person couldn't do it
	Cancelled Status = "cancelled" // five wrong PINs, or the browser stopped
	Expired   Status = "expired"   // nobody came within 15 minutes
	// A credential approval's ends besides those (credential.go): filled
	// once allowed, refused by the person, or allowed and the fill failed.
	Filled     Status = "filled"
	Refused    Status = "refused"
	FillFailed Status = "fill_failed"
)

// Final reports whether the handoff is over.
func (s Status) Final() bool { return s != Pending }

// Lifetime is how long a handoff link works.
const Lifetime = 15 * time.Minute

// MaxPINFailures cancels a link.
const MaxPINFailures = 5

var (
	ErrNotFound     = errors.New("no such handoff")
	ErrBadReason    = errors.New("reason: want sensitive_input, captcha, file_upload, review or manual_step")
	ErrBadRequire   = errors.New("require: want link, pin or signin")
	ErrNotRunning   = errors.New("the browser isn't running")
	ErrOpen         = errors.New("this browser already has a handoff open")
	ErrOtherBrowser = errors.New("this link was opened in another browser")
	ErrInUse        = errors.New("a person has opened this link; wait for them to hand back")
	// ErrBadUntilURL wraps why an until_url pattern was refused.
	ErrBadUntilURL = errors.New("until_url")
)

// Handoff is one request for help.
type Handoff struct {
	ID, SessionID, Profile string
	Agent                  string // the token's name
	Reason                 Reason
	Detail                 string
	// Origin is the page's scheme and host, never its path or query,
	// which the page controls and could word a phishing message with.
	Origin string
	Policy profiles.HandoffPolicy
	Status Status
	Note   string // the person's, for the agent
	// UntilURL, if set, ends the handoff as done once a tab reaches an
	// address it is part of (see watch.go); Auto says it ended that way.
	UntilURL    string
	Auto        bool
	PINFailures int
	CreatedAt   time.Time
	ExpiresAt   time.Time
	unlocked    bool // a browser has passed the policy check
	// helpEpoch is which time the browser went to Needs help for this
	// handoff (sessions.Manager.OpenHelp): its end ends only that help.
	helpEpoch uint64
	// Notified, set by Open only, says a handoff.requested event was
	// queued for the admin's webhook: queued, not delivered.
	Notified bool
	// A credential approval's (credential.go): the token that asked, the
	// field, the vault item checked, its name then, and the person's
	// choice ("" until they make one). Origin is then the origin the
	// field was checked on.
	TokenID  string
	Field    fence.CredentialKind
	ItemID   string
	ItemName string
	Choice   Choice
}

// Service creates and tracks handoffs.
type Service struct {
	db  *sql.DB
	m   *sessions.Manager
	log *slog.Logger
	now func() time.Time
	// notify tells the admin's webhook; nil for none (SetNotifier).
	notify *notify.Notifier
	// beforeListen, if set, runs in Wait between its first read and
	// registering to be woken (tests).
	beforeListen func()
	// onLetGo, if set, runs right after a fill lets its hold on a
	// session's browser go (hold; tests).
	onLetGo func(sessionID string)

	// base ends every address watch when the service closes; watchPoll is
	// how often a watch looks at the tabs (watchEvery; tests shorten it).
	base      context.Context
	closeBase context.CancelFunc
	watchPoll time.Duration
	watchWG   sync.WaitGroup
	// endWG counts the ends under way (runEnd), the sweep (Sweep) and the
	// waits (Wait), which Close waits for.
	endWG sync.WaitGroup
	// handBackWait bounds how long an explicit end (Finish, Withdraw)
	// waits for the browser's hand-back (sessions.HandBackWait; tests
	// shorten it).
	handBackWait time.Duration
	// vault reads the logins credential approvals fill, and tokenFills
	// says whether a token may still ask for one (SetCredentials); nil
	// refuses them. fills are each profile's recent fill requests, under
	// fillsMu (credential.go).
	vault      Vault
	tokenFills func(ctx context.Context, tokenID string) (bool, error)
	fillsMu    sync.Mutex
	fills      map[string][]time.Time

	mu      sync.Mutex
	waiters map[string][]chan struct{}
	// ending are the handoffs whose end is under way (runEnd): one at a
	// time per handoff, which any other end of it joins.
	ending   map[string]*ending
	viewers  map[string][]*webrtc.Viewer // live views opened through a handoff
	checking map[string]int              // PIN checks under way, per handoff
	watching map[string]*watch           // address watches, per handoff (watch.go)
}

func New(db *sql.DB, m *sessions.Manager, log *slog.Logger) *Service {
	base, closeBase := context.WithCancel(context.Background())
	s := &Service{db: db, m: m, log: log, now: time.Now, base: base, closeBase: closeBase, watchPoll: watchEvery, handBackWait: sessions.HandBackWait,
		waiters: map[string][]chan struct{}{}, ending: map[string]*ending{}, viewers: map[string][]*webrtc.Viewer{}, checking: map[string]int{}, watching: map[string]*watch{}}
	if m != nil {
		m.OnEnd(s.sessionEnded)
	}
	return s
}

// sessionEnded cancels any pending handoff for sessionID as soon as its
// browser stops, closing its live views and waking waiters without
// waiting for the sweep (#269).
func (s *Service) sessionEnded(sessionID string) {
	s.mu.Lock()
	if s.base.Err() != nil {
		s.mu.Unlock()
		return
	}
	s.endWG.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.endWG.Done()
		rows, err := s.db.QueryContext(s.base, `SELECT `+columns+` FROM handoffs WHERE session_id = ? AND status = 'pending'`, sessionID)
		if err != nil {
			return
		}
		var open []Handoff
		for rows.Next() {
			if h, err := scan(rows); err == nil {
				open = append(open, h)
			}
		}
		_ = rows.Close()
		for _, h := range open {
			_, _, _ = s.startEnd(h, endAs{status: Cancelled, note: "the browser stopped", how: endAny, stopped: true})
		}
	}()
}

// SetNotifier tells n of handoffs asked for, expired or cancelled by
// wrong PINs. Call it before the service is used.
func (s *Service) SetNotifier(n *notify.Notifier) { s.notify = n }

// SetHandBackWait changes how long an explicit end (Finish, Withdraw)
// waits for the browser's hand-back before it answers ErrHandingBack
// (sessions.HandBackWait by default; tests shorten it). Call it before
// the service is used.
func (s *Service) SetHandBackWait(d time.Duration) { s.handBackWait = d }

// Close stops every address watch and waits for them, and for the sweep,
// the waits (Wait, which answer ErrClosing) and the ends under way
// (runEnd), so nothing of the service touches the database once Close
// has returned. Call it before the sessions manager closes and the
// database does. Open handoffs stay open; the next start's sweep watches
// them again.
//
// An end whose hand-back hasn't finished stops waiting for it and leaves
// the handoff pending, saving nothing: its browser isn't fenced in this
// process, so no agent is told it is over (done, say) on the strength of
// it. The next start's Reconcile fences the browser, and the first read
// of the handoff then ends it, cancelled, its browser no longer waiting
// for its help (checkLive) (PROJ-196).
func (s *Service) Close() {
	s.mu.Lock() // so watch and startEnd, which check base under it, start nothing after
	s.closeBase()
	s.mu.Unlock()
	s.watchWG.Wait()
	s.endWG.Wait()
}

var rank = map[profiles.HandoffPolicy]int{profiles.PolicyLink: 0, profiles.PolicyPIN: 1, profiles.PolicySignIn: 2}

// Stricter returns the stricter of two policies. An agent can raise its
// profile's policy for one handoff, never lower it: it browses untrusted
// pages and could be talked into asking for less.
func Stricter(a, b profiles.HandoffPolicy) profiles.HandoffPolicy {
	if _, ok := rank[b]; ok && rank[b] > rank[a] {
		return b
	}
	return a
}

func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
}

func hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// Request is what an agent asks for when it opens a handoff.
type Request struct {
	SessionID string
	Agent     string // the token's name
	Reason    Reason
	Detail    string
	Require   profiles.HandoffPolicy // stricter than the profile's, or ignored
	// UntilURL, if not empty, ends the handoff by itself once a tab
	// reaches an address with it in its origin and path (CheckUntilURL).
	UntilURL string
}

// Create opens a handoff with no until_url; see Open.
func (s *Service) Create(ctx context.Context, sessionID, agent string, reason Reason, detail string, require profiles.HandoffPolicy) (Handoff, string, error) {
	return s.Open(ctx, Request{SessionID: sessionID, Agent: agent, Reason: reason, Detail: detail, Require: require})
}

// Open opens a handoff for a running session and pauses the agent
// (Needs help closes its connections). It returns the handoff and the
// link's token, which is not stored. An agent can't ask for a credential
// approval this way (ErrBadReason): RequestCredential opens those.
func (s *Service) Open(ctx context.Context, r Request) (Handoff, string, error) {
	if r.Reason == Credential {
		return Handoff{}, "", ErrBadReason
	}
	return s.open(ctx, r, nil)
}

// credentialOpen is what a credential approval stores besides a
// handoff's own (RequestCredential).
type credentialOpen struct {
	tokenID  string
	field    fence.CredentialKind
	itemID   string
	itemName string
	origin   string
}

// open is Open, and RequestCredential's with cred.
func (s *Service) open(ctx context.Context, r Request, cred *credentialOpen) (Handoff, string, error) {
	sessionID, agent, reason, detail, require := r.SessionID, r.Agent, r.Reason, r.Detail, r.Require
	if _, ok := reasons[reason]; !ok {
		return Handoff{}, "", ErrBadReason
	}
	if require != "" {
		if _, ok := rank[require]; !ok {
			return Handoff{}, "", ErrBadRequire
		}
	}
	until, err := CheckUntilURL(r.UntilURL)
	if err != nil {
		return Handoff{}, "", err
	}
	detail = strings.TrimSpace(detail)
	if len(detail) > 500 {
		detail = detail[:500]
	}
	sess, err := s.m.Get(ctx, sessionID)
	if err != nil {
		return Handoff{}, "", err
	}
	if sess.State == sessions.NeedsHelp {
		return Handoff{}, "", ErrOpen
	}
	if sess.State != sessions.Running {
		return Handoff{}, "", ErrNotRunning
	}
	if sess.HumanControl {
		return Handoff{}, "", sessions.ErrHumanDriving
	}
	p, err := s.m.Profiles().Get(ctx, sess.Profile)
	if err != nil {
		return Handoff{}, "", err
	}
	now := s.now().Truncate(time.Millisecond)
	h := Handoff{
		ID: "h_" + randomToken()[:16], SessionID: sessionID, Profile: sess.Profile, Agent: agent,
		Reason: reason, Detail: detail,
		Policy: Stricter(p.HandoffPolicy, require), Status: Pending, UntilURL: until, CreatedAt: now, ExpiresAt: now.Add(Lifetime),
	}
	if cred != nil {
		h.TokenID, h.Field, h.ItemID, h.ItemName, h.Origin = cred.tokenID, cred.field, cred.itemID, cred.itemName, cred.origin
	} else {
		h.Origin = s.pageOrigin(ctx, sess.Profile)
	}
	token := randomToken()
	// The browser goes to Needs help for this handoff alone first: it
	// refuses if another handoff has it there already (one that got in
	// after the Running check), and the epoch it answers is stored with
	// the handoff's row in the same insert, so no open handoff is ever
	// stored without it: its end ends this help and no other.
	epoch, err := s.m.OpenHelp(sessionID)
	if err != nil {
		if errors.Is(err, sessions.ErrHelpOpen) {
			return Handoff{}, "", ErrOpen
		}
		return Handoff{}, "", err
	}
	h.helpEpoch = epoch
	// Stored and told in one step under s.mu, as its end is saved and told
	// (runEnd), which frees the browser for the next handoff: agents are
	// told of them in order.
	s.mu.Lock()
	_, err = s.db.ExecContext(ctx, `INSERT INTO handoffs (id, session_id, profile, agent, reason, detail, origin, policy, status, token_hash, created_at, expires_at, until_url, help_epoch, token_id, field, item_id, item_name)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		h.ID, h.SessionID, h.Profile, h.Agent, h.Reason, h.Detail, h.Origin, h.Policy, h.Status, hash(token),
		h.CreatedAt.UnixMilli(), h.ExpiresAt.UnixMilli(), h.UntilURL, epoch, h.TokenID, h.Field, h.ItemID, h.ItemName)
	if err == nil {
		s.m.TellHandoff(sessionID, sessions.HandoffOpened)
	} else {
		// The insert may have gone through all the same: it fails if its
		// caller leaves just as it ends.
		_, _ = s.db.Exec(`DELETE FROM handoffs WHERE id = ?`, h.ID)
	}
	s.mu.Unlock()
	if err != nil {
		// No handoff, so no help: the browser is the agent's again.
		if _, rerr := s.m.EndHandoff(sessionID, epoch); rerr != nil && !errors.Is(rerr, sessions.ErrNotRunning) && !errors.Is(rerr, sessions.ErrHandoffEnded) {
			s.log.Warn("rolling back help after failed handoff insert", "handoff", h.ID, "session", sessionID, "err", rerr)
		}
		if strings.Contains(err.Error(), "UNIQUE constraint failed: handoffs.session_id") {
			return Handoff{}, "", ErrOpen // another Create got in first
		}
		return Handoff{}, "", err
	}
	s.m.NoteAttention(ctx, sessionID, agent, "Paused, waiting for you: "+reason.Label())
	s.log.Info("handoff opened", "handoff", h.ID, "profile", h.Profile, "agent", agent, "reason", reason, "policy", h.Policy, "until_url", h.UntilURL != "")
	s.watch(h)
	h.Notified = s.tellRequested(h, token)
	return h, token, nil
}

// tellRequested queues handoff.requested without waiting. The link goes
// in it only for a PIN or sign-in handoff (its policy after Stricter):
// opening one asks for the PIN or the password and unlocks nothing, so a
// chat's preview fetch can't take it. A link-only handoff unlocks on the
// first open, so the event links to the profile's page instead. The
// token is never stored or logged; the event holds it in memory until
// it is delivered.
func (s *Service) tellRequested(h Handoff, token string) bool {
	if s.notify == nil {
		return false
	}
	link := ""
	if h.Policy == profiles.PolicyPIN || h.Policy == profiles.PolicySignIn {
		link = token
	}
	return s.notify.HandoffRequested(notifyInfo(h), link, func() bool {
		// Get, not the row's status alone: a handoff whose time is up or
		// whose browser stopped stays pending until something looks, and
		// its link is no use. Get starts its end, as the sweep would; one
		// that is ending is no longer open.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cur, err := s.Get(ctx, h.ID)
		return err == nil && cur.Status == Pending && !s.isEnding(h.ID)
	})
}

// notifyInfo is what an event says of a handoff: typed fields, the
// token's name and the origin. Never Detail, Note or UntilURL, which an
// agent, a person or a page wrote.
func notifyInfo(h Handoff) notify.Handoff {
	return notify.Handoff{ID: h.ID, Profile: h.Profile, Reason: string(h.Reason), ReasonLabel: h.Reason.Label(),
		Policy: string(h.Policy), Agent: h.Agent, Origin: h.Origin, ExpiresAt: h.ExpiresAt}
}

// pageOrigin is the origin of the browser's current page, or "" if it
// can't be read. It reads Chrome's target list over HTTP: no CDP client
// attaches to the page.
func (s *Service) pageOrigin(ctx context.Context, profile string) string {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	c := controlClient(s.m.Layout().ControlSocket(profile))
	defer c.CloseIdleConnections()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://control/cdp/json/list", nil)
	resp, err := c.Do(req)
	if err != nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	var targets []struct{ Type, URL string }
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&targets) != nil {
		return ""
	}
	for _, t := range targets {
		if t.Type != "page" {
			continue
		}
		return Origin(t.URL)
	}
	return ""
}

// Origin keeps only a URL's scheme and host (with a non-default port).
func Origin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

const columns = `id, session_id, profile, agent, reason, detail, origin, policy, status, note, pin_failures, created_at, expires_at, browser_hash, until_url, auto_done, help_epoch, token_id, field, item_id, item_name, choice`

func scan(row interface{ Scan(...any) error }) (Handoff, error) {
	var h Handoff
	var created, expires int64
	var browser string
	err := row.Scan(&h.ID, &h.SessionID, &h.Profile, &h.Agent, &h.Reason, &h.Detail, &h.Origin, &h.Policy, &h.Status, &h.Note,
		&h.PINFailures, &created, &expires, &browser, &h.UntilURL, &h.Auto, &h.helpEpoch, &h.TokenID, &h.Field, &h.ItemID, &h.ItemName, &h.Choice)
	if errors.Is(err, sql.ErrNoRows) {
		return Handoff{}, ErrNotFound
	}
	h.CreatedAt, h.ExpiresAt = time.UnixMilli(created), time.UnixMilli(expires)
	h.unlocked = browser != ""
	return h, err
}

// Get returns a handoff as it stands, starting its end if its time is up
// or its browser stopped (checkLive): a read, which never waits for a
// browser.
func (s *Service) Get(ctx context.Context, id string) (Handoff, error) {
	h, err := scan(s.db.QueryRowContext(ctx, `SELECT `+columns+` FROM handoffs WHERE id = ?`, id))
	if err != nil {
		return h, err
	}
	return s.checkLive(ctx, h)
}

// ByToken finds the handoff a link points to: a read, as Get.
func (s *Service) ByToken(ctx context.Context, token string) (Handoff, error) {
	h, err := scan(s.db.QueryRowContext(ctx, `SELECT `+columns+` FROM handoffs WHERE token_hash = ?`, hash(token)))
	if err != nil {
		return h, err
	}
	return s.checkLive(ctx, h)
}

// Pending returns the open handoffs, oldest first, starting the end of
// any whose time is up or whose browser stopped (checkLive). It never
// waits for a browser: a handoff whose end is under way is listed as it
// stands, still pending, and one that can't be checked is listed all the
// same, logged, rather than hide the others.
func (s *Service) Pending(ctx context.Context) ([]Handoff, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+columns+` FROM handoffs WHERE status = 'pending' ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	var open []Handoff
	for rows.Next() {
		h, err := scan(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		open = append(open, h)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	var out []Handoff
	for _, h := range open {
		cur, err := s.checkLive(ctx, h)
		if err != nil {
			s.log.Warn("checking a handoff", "handoff", h.ID, "err", fmt.Sprint(err))
			cur = h
		}
		if cur.Status == Pending {
			out = append(out, cur)
		}
	}
	return out, nil
}

// Stats counts the handoffs asked for since a time, and the median time
// people took to answer the ones they did: done or can't, or a credential
// approval allowed (filled or fill_failed) or refused.
func (s *Service) Stats(ctx context.Context, since time.Time) (count int, median time.Duration, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT status, finished_at - created_at FROM handoffs WHERE created_at >= ?`, since.UnixMilli())
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = rows.Close() }()
	var took []int64
	for rows.Next() {
		var status Status
		var ms int64
		if err := rows.Scan(&status, &ms); err != nil {
			return 0, 0, err
		}
		count++
		switch status {
		case Done, Cant, Filled, FillFailed, Refused: // a person answered
			took = append(took, ms)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	if n := len(took); n > 0 {
		slices.Sort(took)
		mid := took[n/2]
		if n%2 == 0 {
			mid = took[n/2-1] + (took[n/2]-took[n/2-1])/2
		}
		median = time.Duration(mid) * time.Millisecond
	}
	return count, median, nil
}

// checkLive is what every read of a handoff does: it starts the end of a
// pending handoff whose time is up or whose browser stopped, or whose
// browser no longer waits for its help (an end cut short by a restart, or
// whose final status couldn't be saved), joining an end already under
// way, and returns the handoff as it stands. It never waits for that end,
// which waits for the browser's hand-back: until it is over, the handoff
// reads as pending (PROJ-196). Only explicit ends wait (Finish, Withdraw).
func (s *Service) checkLive(ctx context.Context, h Handoff) (Handoff, error) {
	if h.Status.Final() {
		return h, nil
	}
	var as endAs
	switch {
	case !s.now().Before(h.ExpiresAt):
		as = endAs{status: Expired, how: endAny, tell: notify.HandoffExpired}
	case !s.browserLive(ctx, h):
		as = endAs{status: Cancelled, note: "the browser stopped", how: endAny, stopped: true}
	case !s.isEnding(h.ID) && !s.m.WaitsForHelp(h.SessionID, h.helpEpoch):
		as = endAs{status: Cancelled, note: "the browser stopped waiting for help", how: endAny}
	default:
		return h, nil
	}
	_, cur, err := s.startEnd(h, as)
	return cur, err
}

// browserLive reports whether h's browser still runs.
func (s *Service) browserLive(ctx context.Context, h Handoff) bool {
	sess, err := s.m.Get(ctx, h.SessionID)
	return err == nil && sess.State.Live()
}

// Unlock binds the handoff to one browser, identified by the value of a
// cookie only that browser holds. The first browser to pass the policy
// check gets it; any other is refused, so the link works once. The
// first one is noted in the agent log, once per handoff.
func (s *Service) Unlock(ctx context.Context, h Handoff, browser string) error {
	// Not one that is ending: under s.mu, as startEnd's checks are, so a
	// withdrawal that found it unopened ends it unopened.
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ending[h.ID] != nil {
		return ErrOtherBrowser
	}
	res, err := s.db.ExecContext(ctx, `UPDATE handoffs SET browser_hash = ? WHERE id = ? AND status = 'pending' AND browser_hash = ''`,
		hash(browser), h.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		s.m.NoteHandoff(h.SessionID, openedLog)
		return nil
	}
	// Already this browser's: unlocking again (a reload) is no news.
	if s.Unlocked(ctx, h, browser) {
		return nil
	}
	return ErrOtherBrowser
}

// Unlocked reports whether this browser holds the handoff.
func (s *Service) Unlocked(ctx context.Context, h Handoff, browser string) bool {
	if browser == "" {
		return false
	}
	var n int
	_ = s.db.QueryRowContext(ctx, `SELECT count(*) FROM handoffs WHERE id = ? AND browser_hash = ? AND status = 'pending'`, h.ID, hash(browser)).Scan(&n)
	return n == 1
}

// ReservePINTry starts a PIN check. It refuses while the link's wrong
// PINs plus the checks already under way reach MaxPINFailures, so parallel
// guesses can't all be tried before the count catches up. End each
// reserved check with PINRight or PINWrong; only a wrong PIN counts.
func (s *Service) ReservePINTry(ctx context.Context, h Handoff) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ending[h.ID] != nil {
		return false, nil // being handed back: no guess is counted
	}
	var failures int
	err := s.db.QueryRowContext(ctx, `SELECT pin_failures FROM handoffs WHERE id = ? AND status = 'pending'`, h.ID).Scan(&failures)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if failures+s.checking[h.ID] >= MaxPINFailures {
		return false, nil
	}
	s.checking[h.ID]++
	return true, nil
}

// doneChecking ends a reserved check. Call it with s.mu held.
func (s *Service) doneChecking(id string) {
	if s.checking[id]--; s.checking[id] <= 0 {
		delete(s.checking, id)
	}
}

// PINRight ends a check that found the right PIN (or never got to check
// it): it isn't counted.
func (s *Service) PINRight(h Handoff) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.doneChecking(h.ID)
}

// PINWrong ends a check that found a wrong PIN, counts it, and returns how
// many tries are left, cancelling the link when none are. It fails
// closed: the guess is counted even if the client has gone, and if it
// can't be recorded the check stays reserved, still using up a try.
func (s *Service) PINWrong(ctx context.Context, h Handoff) (int, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	s.mu.Lock()
	// Count it in the same step as ending the check, so a reservation never
	// sees it as neither.
	_, err := s.db.ExecContext(ctx, `UPDATE handoffs SET pin_failures = pin_failures + 1 WHERE id = ? AND status = 'pending'`, h.ID)
	if err == nil {
		s.doneChecking(h.ID)
	}
	s.mu.Unlock()
	if err != nil {
		return 0, err
	}
	h, err = s.Get(ctx, h.ID)
	if err != nil {
		return 0, err
	}
	left := MaxPINFailures - h.PINFailures
	if left <= 0 && !h.Status.Final() {
		// Its end starts; the guesser's request doesn't wait for the
		// browser's hand-back (an admin may be driving it meanwhile).
		_, _, err := s.startEnd(h, endAs{status: Cancelled, note: "five wrong PINs", how: endAny, logLine: pinsLog, tell: notify.HandoffCancelled})
		return 0, err
	}
	return max(left, 0), nil
}

// Finish records the person's answer: done or can't, with a note. It is
// an explicit end: it waits for the browser's hand-back, no longer than
// ctx or handBackWait, and returns ErrHandingBack if that passes first.
func (s *Service) Finish(ctx context.Context, h Handoff, status Status, note string) (Handoff, error) {
	if status != Done && status != Cant {
		return h, errors.New("status: want done or cant")
	}
	note = strings.TrimSpace(note)
	if len(note) > 1000 {
		note = note[:1000]
	}
	ctx, cancel := context.WithTimeout(ctx, s.handBackWait)
	defer cancel()
	return s.finish(ctx, h, status, note, "")
}

// Withdraw cancels a pending handoff at the agent's request; the agent
// gets its browser back. A handoff already over is returned as it is. It
// waits for the hand-back as Finish does.
//
// Once a person has opened the link it is theirs until they hand back: an
// agent taking the browser back then could read what they were typing.
func (s *Service) Withdraw(ctx context.Context, h Handoff, note string) (Handoff, error) {
	note = strings.TrimSpace(note)
	if len(note) > 300 {
		note = note[:300]
	}
	ctx, cancel := context.WithTimeout(ctx, s.handBackWait)
	defer cancel()
	return s.endSaying(ctx, h, Cancelled, note, endUnopened, withdrawnLog)
}

// finish ends a pending handoff, gives the browser back to the agent and
// wakes anyone waiting. tell is the event for the admin's webhook, "" for
// none.
func (s *Service) finish(ctx context.Context, h Handoff, status Status, note string, tell notify.Kind) (Handoff, error) {
	return s.endWith(ctx, h, status, note, endAny, "", tell)
}

// How end may end a handoff.
type endHow int

const (
	endAny      endHow = iota // whatever stage it is at
	endUnopened               // only if no person has opened the link
	endAuto                   // as done, by its until_url, only before it expires
)

// endSaying is endWith telling the webhook nothing.
func (s *Service) endSaying(ctx context.Context, h Handoff, status Status, note string, how endHow, logLine string) (Handoff, error) {
	return s.endWith(ctx, h, status, note, how, logLine, "")
}

// endWith ends h as how says, with logLine what the agent log says, in
// fixed words ("" for the status's own, finishedNotes), and tells the
// webhook of tell ("" for nothing). It is for explicit ends, which wait;
// reads only start an end (startEnd, through checkLive). The end runs on
// its own (runEnd), once per handoff: an end asked for while one is under
// way joins it, and gets its outcome, never undoing it, so a sweep and a
// Get that both find it expired send one event. The handoff's status
// turns final only once its browser is handed back (fenced, its
// clipboard emptied, agents let in again), so whoever reads it final can
// act on the browser at once; until then it reads as pending. endWith
// waits for that, no longer than ctx: if ctx ends first it returns
// ErrHandingBack, and the end goes on without it.
func (s *Service) endWith(ctx context.Context, h Handoff, status Status, note string, how endHow, logLine string, tell notify.Kind) (Handoff, error) {
	return s.end(ctx, h, endAs{status: status, note: note, how: how, logLine: logLine, tell: tell})
}

// end is endWith, as as says.
func (s *Service) end(ctx context.Context, h Handoff, as endAs) (Handoff, error) {
	e, cur, err := s.startEnd(h, as)
	if e == nil || err != nil {
		return cur, err
	}
	select {
	case <-e.done:
		return e.h, e.err
	case <-ctx.Done():
		return cur, ErrHandingBack
	}
}

// ErrHandingBack: the handoff is ending, but its browser isn't handed
// back yet; ask again shortly.
var ErrHandingBack = sessions.ErrHandingBack

// endAs is how an end ends a handoff: its final status and note, the
// condition it ends it on, what the agent log says ("" for the status's
// own), the webhook's event ("" for none), and whether the end is due to
// the browser stopping (so open viewers are told the browser stopped).
type endAs struct {
	status  Status
	note    string
	how     endHow
	logLine string
	tell    notify.Kind
	stopped bool
	// origin, if set, goes with logLine as the entry's own field
	// (sessions.NoteFill), and attention marks the entry: a credential
	// approval's end.
	origin    string
	attention bool
	// approval, for a credential approval's fill, is how it was approved
	// (fill history); "" otherwise.
	approval Approval
}

// ending is a handoff's end under way: done closes once it is over, with
// the handoff as it ended (h) or why it couldn't (err).
type ending struct {
	done chan struct{}
	h    Handoff
	err  error
}

// startEnd starts ending handoff h, as endWith describes, unless an end of
// it is under way, which it returns to join. It returns no ending, but
// the handoff as it stands, if the handoff has ended already, or with
// ErrInUse if how's condition doesn't hold (opened, for endUnopened;
// expired, for endAuto). Its checks, and Unlock's, run under s.mu.
func (s *Service) startEnd(h Handoff, as endAs) (*ending, Handoff, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.ending[h.ID]; e != nil {
		return e, h, nil
	}
	if s.base.Err() != nil {
		return nil, h, ErrClosing // the service is closing: the next start ends it
	}
	cur, err := scan(s.db.QueryRow(`SELECT `+columns+` FROM handoffs WHERE id = ?`, h.ID))
	switch {
	case err != nil:
		return nil, h, err
	case cur.Status.Final():
		return nil, cur, nil // someone else ended it first
	case as.how == endUnopened && cur.unlocked:
		return nil, cur, ErrInUse
	case as.how == endAuto && !s.now().Before(cur.ExpiresAt):
		return nil, cur, ErrInUse
	}
	e := &ending{done: make(chan struct{})}
	s.ending[h.ID] = e
	s.endWG.Add(1)
	go func() {
		defer s.endWG.Done()
		s.runEnd(e, cur, as)
	}()
	return e, cur, nil
}

// ErrClosing: the service is closing, and starts no end; ask again once
// BrowserPier is back. The server also ends every request's context with
// it as its cause as shutdown begins (cmd/browserpier's serve), so a
// handler can tell a shutdown from a client that went away
// (ShuttingDown).
var ErrClosing = auth.ErrClosing

// ShuttingDown reports whether ctx, a request's, ended because
// BrowserPier is shutting down, not because its client went away: the
// client is still there, and is answered 503.
func ShuttingDown(ctx context.Context) bool {
	return auth.ShuttingDown(ctx)
}

// ending reports whether an end of handoff id is under way.
func (s *Service) isEnding(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ending[id] != nil
}

// runEnd is the end startEnd began: the browser stops waiting for this
// handoff's help and is handed back, then the status turns final.
func (s *Service) runEnd(e *ending, h Handoff, as endAs) {
	// The link is dead: so are the live views it opened.
	s.closeViewers(h.ID, as.stopped)
	// One step: the browser stops waiting for this handoff's help, so no
	// live view of it can take control any more (TakeControlTurnByLink),
	// and the control of the person helping, if any, begins to end. A
	// take after this is someone else's, left alone, as is help another
	// handoff asked for.
	done, err := s.m.EndHandoff(h.SessionID, h.helpEpoch)
	if errors.Is(err, sessions.ErrHandoffEnded) {
		done, err = s.repairHelp(h)
	}
	if err != nil && !errors.Is(err, sessions.ErrNotRunning) {
		s.log.Warn("handing the browser back", "handoff", h.ID, "err", err)
	}
	if done != nil {
		// However long the browser takes: a browser that never answers is
		// still stopped (idle, for room, or by the admin), which ends it.
		// Or the service closes (Close): the status is saved without it,
		// and the next start's Reconcile fences the browser before any
		// agent can use it.
		select {
		case <-done:
		case <-s.base.Done():
			select {
			case <-done: // over just as the service closes: saved
			default:
				s.abandonEnd(e, h)
				return
			}
		}
	}
	now := s.now()
	auto := as.how == endAuto
	s.mu.Lock() // saved and told in one step (Open)
	res, err := s.db.Exec(`UPDATE handoffs SET status = ?, note = ?, finished_at = ?, auto_done = ? WHERE id = ? AND status = 'pending'`,
		as.status, as.note, now.UnixMilli(), auto, h.ID)
	var n int64
	if err == nil {
		n, _ = res.RowsAffected()
	}
	if n == 1 {
		s.m.TellHandoff(h.SessionID, sessions.HandoffEnded)
	}
	s.mu.Unlock()
	switch {
	case err != nil:
		// The next look at it ends it (checkLive): its browser no longer
		// waits for its help.
		s.log.Error("saving a handoff's end", "handoff", h.ID, "err", err)
	case n == 0:
		// Ended some other way meanwhile (a BrowserPier sharing the
		// database, or a row changed by hand): as it is now.
		if cur, gerr := scan(s.db.QueryRow(`SELECT `+columns+` FROM handoffs WHERE id = ?`, h.ID)); gerr == nil {
			h = cur
		}
	default:
		h.Status, h.Note, h.Auto = as.status, as.note, auto
		logNote := finishedNotes[as.status]
		switch {
		case h.Auto:
			logNote = autoDoneLog
		case as.logLine != "":
			logNote = as.logLine
		}
		// A handoff cancelled because its browser stopped ends after the
		// session, where this does nothing: the session's own end says so
		// (sessions, "Help request cancelled: the browser stopped").
		if as.origin != "" {
			s.m.NoteFill(h.SessionID, h.Agent, logNote, as.origin, as.attention)
		} else {
			s.m.NoteHandoff(h.SessionID, logNote)
		}
		if h.Reason == Credential {
			s.recordAnswer(h, as)
		}
		s.log.Info("handoff finished", "handoff", h.ID, "profile", h.Profile, "status", as.status, "until_url_reached", h.Auto)
	}
	// Only the end whose update ended the handoff tells the webhook,
	// queued before anyone waiting for the end hears it is over.
	if err == nil && n == 1 {
		switch as.tell {
		case notify.HandoffExpired:
			s.notify.HandoffExpired(notifyInfo(h))
		case notify.HandoffCancelled:
			s.notify.HandoffCancelled(notifyInfo(h))
		}
	}
	e.h, e.err = h, err
	s.mu.Lock()
	delete(s.ending, h.ID)
	s.mu.Unlock()
	s.wake(h.ID)
	close(e.done)
}

// abandonEnd lets go of end e of h as the service closes before its
// browser was handed back (Close): the handoff stays pending, nothing is
// saved, logged to the agent or told to the webhook.
func (s *Service) abandonEnd(e *ending, h Handoff) {
	s.log.Info("a handoff's end was left to the next start: BrowserPier is shutting down before its browser was handed back", "handoff", h.ID)
	e.h, e.err = h, ErrClosing
	s.mu.Lock()
	delete(s.ending, h.ID)
	s.mu.Unlock()
	close(e.done)
}

// repairHelp ends the help a handoff's browser waits for when its epoch
// isn't the handoff's (one stored by an older BrowserPier): only if that
// help is no newer than the handoff's, so it can't be a later handoff's.
// Logged.
func (s *Service) repairHelp(h Handoff) (<-chan struct{}, error) {
	cur, waiting := s.m.HelpEpoch(h.SessionID)
	if !waiting || cur > h.helpEpoch {
		return nil, nil // no help, or a later handoff's: left alone
	}
	s.log.Warn("a handoff ended without its browser's help epoch; ending the help it waits for all the same", "handoff", h.ID, "session", h.SessionID, "epoch", h.helpEpoch, "browser_epoch", cur)
	return s.m.EndHandoff(h.SessionID, cur)
}

// AutoNote is the note of a handoff its until_url ended. It is fixed, so
// it never quotes the address the person was on.
const AutoNote = "the page reached a matching address"

// autoDoneLog is what the agent log says then, without the address too.
const autoDoneLog = "Handed back when the page reached the expected address"

// What the agent log says when a link is opened, and why a handoff was
// cancelled: fixed words, never the note, the detail or an address.
const (
	openedLog    = "The handoff link was opened"
	withdrawnLog = "Help request withdrawn by the agent"
	pinsLog      = "Help request cancelled: five wrong PINs"
)

// finishedNotes are what the agent log says when a handoff ends.
var finishedNotes = map[Status]string{
	Done:       "Handed back: done",
	Cant:       "Handed back: couldn't do it",
	Cancelled:  "Help request cancelled",
	Expired:    "Help request expired",
	Filled:     "Filled from the vault",
	Refused:    "Refused credential fill",
	FillFailed: "Fill failed",
}

func (s *Service) wake(id string) {
	s.closeViewers(id, false)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ch := range s.waiters[id] {
		close(ch)
	}
	delete(s.waiters, id)
}

// closeViewers ends what a handoff that has ended still has going: the
// link is dead, so are the live views it opened, and its address watch.
// When stopped is true, viewers are told the browser stopped (Stop) so
// this converges with Relay.End instead of racing to cut off the notice.
func (s *Service) closeViewers(id string, stopped bool) {
	s.mu.Lock()
	vs := slices.Clone(s.viewers[id])
	delete(s.viewers, id)
	delete(s.checking, id)
	w := s.watching[id]
	s.mu.Unlock()
	if w != nil {
		w.cancel()
	}
	for _, v := range vs {
		if stopped {
			go v.Stop()
		} else {
			v.Close()
		}
	}
}

// track remembers a live view opened through a handoff, to close it when
// the handoff ends. If the handoff ended while the view was connecting,
// the view is closed at once.
func (s *Service) track(id string, v *webrtc.Viewer) {
	s.mu.Lock()
	var status Status
	err := s.db.QueryRow(`SELECT status FROM handoffs WHERE id = ?`, id).Scan(&status)
	if err != nil || status.Final() || s.ending[id] != nil {
		s.mu.Unlock()
		v.Close()
		return
	}
	s.viewers[id] = append(s.viewers[id], v)
	s.mu.Unlock()
	go func() {
		// Listed until it has gone and handed its control back, so a
		// reload of the page waits for that (replaceViewers).
		<-v.Gone()
		s.mu.Lock()
		defer s.mu.Unlock()
		list := s.viewers[id]
		for i, x := range list {
			if x == v {
				s.viewers[id] = append(list[:i], list[i+1:]...)
				break
			}
		}
		if len(s.viewers[id]) == 0 {
			delete(s.viewers, id)
		}
	}()
}

// replaceViewers closes the live views already open through a handoff,
// for when its browser opens it again (a reload), and waits until they
// have let go of the controls, so their hand-back can't take control from
// the new view.
func (s *Service) replaceViewers(ctx context.Context, h Handoff) {
	s.mu.Lock()
	old := slices.Clone(s.viewers[h.ID])
	s.mu.Unlock()
	for _, v := range old {
		v.Replace()
	}
	// A view stays listed until it has handed its control back (track),
	// even one already gone (a page closed, then reloaded): waiting for
	// each to be gone waits for its hand-back's own end, so the new view
	// finds the browser free. Bounded by the request and by
	// sessions.HandBackWait, as a live view's own hand-back is: a browser
	// that doesn't answer leaves the new view refused, not hanging.
	ctx, cancel := context.WithTimeout(ctx, sessions.HandBackWait)
	defer cancel()
	for _, v := range old {
		select {
		case <-v.Gone():
		case <-ctx.Done():
			return
		}
	}
}

func (s *Service) endingOf(id string) *ending {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ending[id]
}

// awaitSettled waits for an end still finishing its post-update steps (such
// as queueing its webhook event) after writing the final status.
func (s *Service) awaitSettled(ctx context.Context, id string, deadline <-chan time.Time) error {
	e := s.endingOf(id)
	if e == nil {
		return nil
	}
	select {
	case <-e.done:
		return nil
	case <-deadline:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-s.base.Done():
		return ErrClosing
	}
}

// Wait returns the handoff once it's over, or as it stands after wait,
// never later. Over means its browser is handed back too: its status
// turns final only then (runEnd). It is a read: once the handoff's time
// is up it starts the end (checkLive) and goes on waiting for it, within
// wait, but a browser that doesn't answer its hand-back holds it no
// longer than that, and it answers pending.
func (s *Service) Wait(ctx context.Context, id string, wait time.Duration) (Handoff, error) {
	// Counted, so Close waits for it, and ended by Close: no wait reads
	// the database once the service has closed.
	s.mu.Lock()
	if s.base.Err() != nil {
		s.mu.Unlock()
		return Handoff{}, ErrClosing
	}
	s.endWG.Add(1)
	s.mu.Unlock()
	defer s.endWG.Done()
	deadline := time.NewTimer(max(wait, 0))
	defer deadline.Stop()
	h, err := s.Get(ctx, id)
	if err != nil || wait <= 0 {
		return h, err
	}
	if h.Status.Final() {
		if werr := s.awaitSettled(ctx, id, deadline.C); werr != nil {
			return h, werr
		}
		return h, nil
	}
	if s.beforeListen != nil {
		s.beforeListen()
	}
	ch := make(chan struct{})
	s.mu.Lock()
	s.waiters[id] = append(s.waiters[id], ch)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		list := s.waiters[id]
		for i, c := range list {
			if c == ch {
				s.waiters[id] = append(list[:i], list[i+1:]...)
				break
			}
		}
		s.mu.Unlock()
	}()
	for {
		// It may have ended before we listened, waking nobody: read it
		// again. A read past its expiry starts its end.
		if h, err = s.Get(ctx, id); err != nil {
			return h, err
		}
		if h.Status.Final() {
			if werr := s.awaitSettled(ctx, id, deadline.C); werr != nil {
				return h, werr
			}
			return h, nil
		}
		// Wake by the expiry too, to start the end, so a waiter learns of
		// it without polling; once it has passed, the end wakes us.
		var expiry <-chan time.Time
		if until := h.ExpiresAt.Sub(s.now()); until >= 0 {
			t := time.NewTimer(until + 10*time.Millisecond)
			defer t.Stop()
			expiry = t.C
		}
		select {
		case <-ch:
			h, err = s.Get(ctx, id)
			if err == nil && h.Status.Final() {
				if werr := s.awaitSettled(ctx, id, deadline.C); werr != nil {
					return h, werr
				}
			}
			return h, err
		case <-expiry:
		case <-deadline.C:
			return h, nil
		case <-ctx.Done():
			return h, ctx.Err()
		case <-s.base.Done():
			return h, ErrClosing
		}
	}
}

// Sweep checks every pending handoff, every interval: one whose time is
// up expires and one whose browser stopped is cancelled, so the agents
// waiting on them hear at once and their browsers go back to them. At
// its start and every interval it also deletes the standing approvals
// unused for StandingLife and the fill history older than HistoryLife
// (pruneVault).
//
// It stops when ctx ends or the service closes, and Close waits for it,
// so no sweep reads the database after Close has returned.
func (s *Service) Sweep(ctx context.Context, every time.Duration) {
	s.mu.Lock()
	if s.base.Err() != nil {
		s.mu.Unlock()
		return
	}
	s.endWG.Add(1)
	s.mu.Unlock()
	defer s.endWG.Done()
	s.pruneVault(ctx)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.base.Done():
			return
		case <-t.C:
			s.sweep(ctx)
		}
	}
}

func (s *Service) sweep(ctx context.Context) {
	s.pruneVault(ctx)
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM handoffs WHERE status = 'pending'`)
	if err != nil {
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	_ = rows.Close()
	// Get only starts an end (checkLive), which runs on its own: one
	// whose browser doesn't answer its hand-back holds up neither the
	// others nor the sweep.
	for _, id := range ids {
		h, err := s.Get(ctx, id)
		if err != nil {
			s.log.Warn("checking a handoff", "handoff", id, "err", fmt.Sprint(err))
			continue
		}
		// An open handoff with an until_url and no watch (the
		// orchestrator restarted) is watched again.
		if h.Status == Pending && !s.isEnding(id) {
			s.watch(h)
		}
	}
}
