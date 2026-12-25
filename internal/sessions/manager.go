package sessions

import (
	"context"
	"database/sql"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Oni-giri/browser-pier/internal/capture"
	"github.com/Oni-giri/browser-pier/internal/docker"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/recording"
	"github.com/Oni-giri/browser-pier/internal/scrub"
)

// Runtime runs browser containers; *docker.Client is the real one.
type Runtime interface {
	Create(ctx context.Context, spec docker.BrowserSpec) (string, error)
	Start(ctx context.Context, id string) error
	Stop(ctx context.Context, id string) error
	Wait(ctx context.Context, id string) (int, error)
	LastLogLine(ctx context.Context, id string) (string, error)
	Remove(ctx context.Context, id string) error
	RemoveStale(ctx context.Context, name, profile string) error
	List(ctx context.Context) ([]docker.Container, error)
	MemoryUsage(ctx context.Context, id string) (int64, error)
	// Outdated reports whether a container labelled with this definition
	// version (docker.Container.Spec) must not run on: Reconcile stops it.
	Outdated(spec string) bool
	// TestProxy runs the proxy check with the proxy file in spec.Dir
	// (see TestProxy).
	TestProxy(ctx context.Context, spec docker.ProxyTestSpec) (docker.ProxyResult, error)
}

const (
	// ReadyTimeout is how long a browser gets from container start to answering on its control socket.
	ReadyTimeout = 60 * time.Second
	// createTimeout covers pulling the image on first use.
	createTimeout = 10 * time.Minute
	stopTimeout   = docker.StopTimeout + 15*time.Second
)

// Manager starts, stops and tracks sessions. It holds one live session per
// profile; the database records every session.
type Manager struct {
	db           *sql.DB
	profiles     *profiles.Store
	rt           Runtime
	layout       Layout
	log          *slog.Logger
	readyTimeout time.Duration
	now          func() time.Time
	geoURL       string // where browsers look up their exit location; "" for nowhere
	hostIPs      string // the Docker host's own addresses, comma separated
	// blocklist returns the ad and tracker list's file for a browser
	// container, nil for none (SetBlocklist).
	blocklist func() []byte
	// mem is the memory cap, set by SetMemoryLimit; nil for none.
	mem atomic.Pointer[memLimits]
	// hostFree reads what the host has free, set by SetHostFree; nil to
	// leave the host unchecked.
	hostFree func() (int64, error)

	ctx            context.Context // ends with Close
	cancel         context.CancelFunc
	watchClosed    chan struct{} // closed by CloseWatches or Close to wake long-polling event waits at shutdown
	watchCloseOnce sync.Once
	wg             sync.WaitGroup
	goMu           sync.Mutex
	closed         bool // set by Close; guarded by goMu

	mu        sync.Mutex
	live      map[string]*live          // by profile name
	held      map[string]bool           // profiles whose folder is being exported or imported (Hold)
	importing map[string]*importBrowser // offline cookie/localStorage import browsers (#127)
	// draining is set by StopAll: no browser starts any more.
	draining bool
	// inputsDone is signalled, with mu, when an agent input action, a
	// page call or a probe ends, and when a person's input or hand-back
	// does.
	inputsDone *sync.Cond
	// onEnd is called with a session's ID once it has ended (OnEnd).
	onEnd []func(id string)
	// tokenCheck, if set, looks the token of a page call, an agent input
	// or a watch call up again once it is registered (SetTokenCheck).
	tokenCheck func(ctx context.Context, tokenID string) error
	// onFailed is called with each session that failed, and how (OnFailed).
	onFailed []func(s Session, how EndReason)
	// secrets are the values BrowserPier typed into each live session's
	// page, by session ID (RegisterSecret); in memory only. Its lock
	// nests inside mu.
	secrets *scrub.Registry
	// markMu makes RegisterSecret's first secret wait until the session's
	// mark is stored, so no second caller types before it is.
	markMu sync.Mutex
	// kept are the runs whose sessions ended, by profile, oldest first
	// (Runs); in memory only.
	kept map[string][]*keptRun
	// watchSources reads browsers for watches (SetWatchSources), and
	// keptEnds are the final events of sessions that ended
	// (endWatchesLocked). watchBytes is what every session's watches
	// hold. watchByHand, set by tests, starts no loops: they call look.
	watchSources WatchSources
	keptEnds     map[keptKey]*keptEnd
	watchBytes   int
	watchByHand  bool
	// doorbell rings the admin's webhook as a watch set with webhook
	// fires (SetWatchDoorbell); nil for none.
	doorbell WatchDoorbell

	// rec records screens and recStore keeps the recordings
	// (SetRecorder); nil for none.
	rec      Recorder
	recStore *recording.Store

	// cap captures sound for agents and capStore keeps the captures
	// (SetCapturer); nil for none. capGateHook is for tests.
	cap         *capture.Capturer
	capStore    *capture.Store
	capGateHook func(sessionID string, allow bool, why capture.Reason)

	// debugHook synchronizes bounded debugging sessions with session lifecycle.
	debugHook DebugHook

	// admit is held from checking there is room for a new browser to
	// recording its session, so two starts can't both squeeze in.
	admit sync.Mutex
	// proxyTest is held by the one proxy test running (TestProxy).
	proxyTest sync.Mutex
}

// live is a session with a container, from Starting until it is final.
type live struct {
	sess      Session // guarded by Manager.mu
	ready     chan struct{}
	readyOnce sync.Once
	done      chan struct{} // closed once the session is final and its container gone
	// failure, when set, is why the orchestrator gave up on the session;
	// it's applied once the container has exited.
	failure string
	// stop is the stop in progress, if any; everyone stopping waits on it.
	stop *stopAttempt
	// stopPrev is the state a failed stop puts back: what the session was
	// as the stop began, or what a handoff ending, or one refused as it
	// opened, left it meanwhile (EndHandoff, SetNeedsHelp).
	stopPrev State
	// helpOpening: Needs help is still waiting for what was under way to
	// end (setNeedsHelpLocked). It may yet be refused, so no one is told
	// of it.
	helpOpening bool
	// opCtx is for this session's calls on its profile's control socket
	// that run without m.mu: the person's input (HumanInput) and a
	// hand-back's lift and clipboard emptying. It ends as the session
	// does (end), and end waits for those calls (sockOps, humanInputs)
	// before it lets go of the profile, so none outlives the session to
	// reach the next browser on the same socket.
	opCtx    context.Context
	opCancel context.CancelFunc
	sockOps  int
	// stops counts the stops begun, failed ones included: a Take control
	// that waited across one gives up (TakeControlTurn).
	stops uint64
	// takeCtx is for the person's operations admitted under the takeover
	// in progress (HumanInput): a child of opCtx, cancelled the moment
	// its hand-back begins, so nothing admitted for it can reach the
	// browser once the clipboard is being emptied.
	takeCtx    context.Context
	takeCancel context.CancelFunc
	// conns are the agents' open connections to the browser.
	conns map[*conn]struct{}
	// proxyHide hides the parts of the proxy the browser was given from
	// its last log line and error (end); nil without a proxy.
	proxyHide *scrub.Scrubber
	// lastActivity is when an agent or person last used the browser.
	lastActivity time.Time
	// lastAgentInput is when an agent last clicked or typed.
	lastAgentInput time.Time
	// wantControl is when a person was first refused Take control while
	// an agent was driving, and wantControlSeen is the last such refusal:
	// once takeOverYield has passed without a gap of takeOverClaim, the
	// next Take control breaks off short inputs and breakable page calls
	// and bypasses agentQuiet so rapid agent actions cannot starve a
	// person (#201).
	wantControl     time.Time
	wantControlSeen time.Time
	// inputs are agent input actions under way (AgentInput leases).
	inputs map[*lease]struct{}
	// leases are BrowserPier's own calls into the page under way
	// (PageLease); turn lets one run at a time.
	leases map[*lease]struct{}
	turn   chan struct{}
	// queued are page calls waiting for their turn, which a token's
	// revocation ends as it ends leases.
	queued map[*lease]struct{}
	// probes are the watches' looks under way (ProbeLease). They never
	// hold the turn and aren't the agent acting; whatever needs the
	// browser cancels them and waits until there are none.
	probes map[*lease]struct{}
	// watches are the session's watches, oldest first (PROJ-214), and
	// queues what they queued, by token (watchevents.go). watchEpoch
	// changes each time something other than an agent's call interrupts
	// their looks, watchLoops are the goroutines making them
	// (watchrun.go), and watchBytes is what queues hold.
	watches    []*watch
	queues     map[string]*watchQueue
	watchEpoch uint64
	watchLoops map[watchSource]*watchLoop
	watchBytes int
	// firedRun is how many firings the last entry of the log counts, if
	// it is one ("Watch fired (×12)").
	firedRun int
	// holds counts HoldSession and FillHold holds: page calls wait while
	// there is one. fillHolds counts the FillHold ones, which also keep
	// agents' input and CDP connections, and a person's Take control,
	// off (fill.go).
	holds     int
	fillHolds int
	// fillsLocked: a credential fill saw the page move to another site
	// while it typed; no fill until a person has had the browser through
	// a handoff (LockFills).
	fillsLocked bool
	// generation changes each time a person takes the browser.
	generation       uint64
	diagnosticsSince time.Time
	// human is set while a person has control from the live view, and
	// holder names who: the opaque id TakeControl was given (PROJ-184).
	// humanGen is the generation the person in control took it at, which
	// is the number of their turn (TakeControlTurn): only input and a
	// hand-back that name it count, so a live view whose control ended
	// elsewhere can't use, or end, the next person's (PROJ-196).
	human    bool
	holder   string
	humanGen uint64
	// humanHelpEpoch is the helpEpoch under which this takeover began
	// when taken during NeedsHelp, or 0 when taken directly while
	// Running. EndHandoff only ends control taken for its own epoch, so
	// an agent handoff never drops a person's direct takeover.
	humanHelpEpoch uint64
	// hadHelpEpoch is the last helpEpoch under which a person took
	// control, kept once they hand back: a person who had the browser
	// for a handoff has seen where it is, even if they handed it back
	// before the handoff ended (EndHandoff, LockFills).
	hadHelpEpoch uint64
	// releasing is set while ReleaseControl empties the clipboard, before
	// human is cleared; humanInputs counts the person's inputs under way
	// (HumanInput), which it waits for first.
	releasing   bool
	humanInputs int
	// clipboardLeft is set when a hand-back came while the browser was
	// stopping and left its clipboard as it was: the container takes it
	// along, but if the stop fails, runStop empties it, for the takeover
	// clipboardLeftGen, before agents get the browser back.
	clipboardLeft    bool
	clipboardLeftGen uint64
	// released is closed once the hand-back in progress (releasing) is
	// over; releaseStarted is when it began.
	released       chan struct{}
	releaseStarted time.Time
	// viewers counts open live views.
	viewers int
	// exemptFull is set once the browser refused an exemption from the ad
	// and tracker list for its cap (logged once).
	exemptFull atomic.Bool
	// activity is the run's log, oldest first, and activityBytes what it
	// counts for (entrySize); it moves to the kept runs when the session
	// ends (keepRunLocked).
	activity      []Activity
	activityBytes int
	// lastTitle is a hash of the last tab title recorded (NoteTitle).
	lastTitle [32]byte
	// unwatchedAt is when the last live view went, if its "Nobody is
	// watching" entry may still be taken back.
	unwatchedAt time.Time
	// startedBy, fromApp and fresh record how this session was started (StartOptions).
	startedBy string
	fromApp   bool
	fresh     bool
	// stopWhy is why the stop in progress was asked for (stopPrev, what
	// it stopped from).
	stopWhy StopReason
	// record is the profile's Record sessions setting, as of the start or
	// the admin's last change (RefreshRecording).
	record bool
	// agentAt is when an agent last began or ended an action (a CDP
	// connection, a page call, an input action), for the recording's
	// tail; zero once a person takes the browser.
	agentAt time.Time
	// recPauses counts PauseRecording holds.
	recPauses int
	// recAllow and recWhy are what the recorder was last told
	// (regateLocked); recTimer looks again when the tail ends.
	recAllow bool
	recWhy   recording.Reason
	recEver  bool // the recorder was told yes once
	recTimer *time.Timer
	// allowCapture is the profile's AllowSoundCapture setting, as of start,
	// reconcile, or the admin's last change (RefreshCapture).
	allowCapture bool
	// Active or pending sound capture state for this session (capture.go).
	capStarting  bool
	capRevoked   bool
	capID        string
	capTokenID   string
	capTokenName string
	capAllow     bool
	capWhy       capture.Reason
	// calls are the receipts of calls with an id (PROJ-156), by token and
	// id; endSeq counts the ones that ended. They go with the session.
	calls  map[callKey]*receipt
	endSeq uint64
}

func newLive(parent context.Context, s Session) *live {
	l := &live{sess: s, ready: make(chan struct{}), done: make(chan struct{}), lastActivity: time.Now()}
	l.opCtx, l.opCancel = context.WithCancel(parent)
	return l
}

// markReady unblocks everyone waiting for the start to resolve, either way.
func (l *live) markReady() { l.readyOnce.Do(func() { close(l.ready) }) }

func NewManager(db *sql.DB, rt Runtime, layout Layout, log *slog.Logger) (*Manager, error) {
	if err := layout.check(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		db:           db,
		profiles:     profiles.NewStore(db),
		rt:           rt,
		layout:       layout,
		log:          log,
		readyTimeout: ReadyTimeout,
		now:          func() time.Time { return time.Now().Truncate(time.Millisecond) },
		ctx:          ctx,
		cancel:       cancel,
		watchClosed:  make(chan struct{}),
		live:         map[string]*live{},
		held:         map[string]bool{},
		importing:    map[string]*importBrowser{},
		secrets:      scrub.NewRegistry(),
		kept:         map[string][]*keptRun{},
	}
	m.inputsDone = sync.NewCond(&m.mu)
	return m, nil
}

// OnEnd registers f to be called, without the manager's lock, with each
// session's ID once the session has ended (stopped or failed), so what
// others keep about it can go.
func (m *Manager) OnEnd(f func(id string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onEnd = append(m.onEnd, f)
}

// OnFailed registers f to be called, without the manager's lock, with each
// session that fails and how: one of the failed EndReasons (EndReason.
// Failed), in fixed words, never its error or its container's log, which a
// page can write to. A start cut short by BrowserPier shutting down ends
// with EndShutdown, so it isn't one. f must not wait.
func (m *Manager) OnFailed(f func(s Session, how EndReason)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onFailed = append(m.onFailed, f)
}

// CloseWatches wakes long-polling WatchEvents waits with ErrClosed so HTTP and
// MCP callers flush their shutdown error while their request context is still
// open, before Close ends the manager itself (#278, #281).
func (m *Manager) CloseWatches() {
	m.watchCloseOnce.Do(func() { close(m.watchClosed) })
}

// Close stops tracking sessions. Browsers keep running; Reconcile picks them
// up on the next start, so restarting the orchestrator doesn't log anyone out.
func (m *Manager) Close() {
	m.CloseWatches()
	m.mu.Lock()
	dbg := m.debugHook
	m.mu.Unlock()
	if dbg != nil {
		dbg.Close()
	}
	m.goMu.Lock()
	m.closed = true
	m.goMu.Unlock()
	m.cancel()
	m.wg.Wait()
}

// spawn runs f in a goroutine that Close waits for. Once Close has begun
// it runs nothing and returns false.
func (m *Manager) spawn(f func()) bool {
	m.goMu.Lock()
	defer m.goMu.Unlock()
	if m.closed {
		return false
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		f()
	}()
	return true
}

// wait waits for ch, the caller's ctx, or the manager closing.
func (m *Manager) wait(ctx context.Context, ch <-chan struct{}) error {
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-m.ctx.Done():
		return ErrClosed
	}
}

func (m *Manager) Profiles() *profiles.Store { return m.profiles }

// SetGeoURL sets the echoip-style endpoint browsers look up their exit
// location with ("" turns the lookup off). Call it before Start.
func (m *Manager) SetGeoURL(u string) { m.geoURL = u }

// SetHostIPs gives the Docker host's own addresses (its public IP, say),
// which pages may reach only with the profile's local-network opt-in, as
// the host's private ones. Call it before Start.
func (m *Manager) SetHostIPs(ips []string) { m.hostIPs = strings.Join(ips, ",") }

func (m *Manager) Layout() Layout { return m.layout }

// controlClient talks to a browser's control socket, one connection per request.
func controlClient(sock string) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
		DisableKeepAlives: true,
	}}
}

// update changes the session and saves it. If the save fails, the
// change is undone and the error returned.
func (m *Manager) update(l *live, change func(*Session)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.updateLocked(l, change)
}

// updateLive is update, skipping the write once the session is stopping
// or has ended so a concurrent attach never mutates a stopping session.
func (m *Manager) updateLive(l *live, change func(*Session)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l.sess.State == Stopping || !l.sess.State.Live() {
		return nil
	}
	return m.updateLocked(l, change)
}

func (m *Manager) updateLocked(l *live, change func(*Session)) error {
	before := l.sess
	change(&l.sess)
	l.sess.UpdatedAt = m.now()
	if err := updateSession(context.Background(), m.db, l.sess); err != nil {
		l.sess = before
		m.log.Error("saving session state", "session", before.ID, "err", err)
		return err
	}
	m.regateLocked(l)
	m.recapGateLocked(l)
	return nil
}

func (m *Manager) snapshot(l *live) Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	return l.snapshotLocked(m.now())
}

func (l *live) snapshotLocked(now time.Time) Session {
	s := l.sess
	s.InUseBy = nil
	seen := map[string]bool{}
	for c := range l.conns {
		if !seen[c.agent] {
			seen[c.agent] = true
			s.InUseBy = append(s.InUseBy, c.agent)
		}
	}
	sort.Strings(s.InUseBy)
	s.HumanControl, s.Viewers = l.human, l.viewers
	s.HeldByWatch = nil
	if len(s.InUseBy) == 0 && !l.human {
		s.HeldByWatch = l.heldByLocked(now)
	}
	s.Record, s.Recording = l.record, l.recAllow
	if l.capID != "" {
		s.CapturingBy = l.capTokenName
	} else {
		s.CapturingBy = ""
	}
	return s
}

// Get returns a session, live or past.
func (m *Manager) Get(ctx context.Context, id string) (Session, error) {
	if l := m.find(id); l != nil {
		return m.snapshot(l), nil
	}
	return getSession(ctx, m.db, id)
}

// Live returns the profile's live session, if it has one.
func (m *Manager) Live(profile string) (Session, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l, ok := m.live[profile]; ok {
		return l.snapshotLocked(m.now()), true
	}
	return Session{}, false
}

// List returns the live sessions, by profile.
func (m *Manager) List() []Session {
	m.mu.Lock()
	out := make([]Session, 0, len(m.live))
	for _, l := range m.live {
		out = append(out, l.snapshotLocked(m.now()))
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Profile < out[j].Profile })
	return out
}

func (m *Manager) find(id string) *live {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.findLocked(id)
}

func (m *Manager) findLocked(id string) *live {
	for _, l := range m.live {
		if l.sess.ID == id {
			return l
		}
	}
	return nil
}
