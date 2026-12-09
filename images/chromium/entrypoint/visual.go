package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Oni-giri/browser-pier/internal/keyplan"
	"github.com/Oni-giri/browser-pier/internal/motion"
)

// visual serves Visual mode: screenshots of the X display and OS-level
// input through xdotool. Nothing here touches CDP, so a page can't tell
// an agent from a person by a debugger being attached.
type visual struct {
	width, height int
	// run runs a command, returning what it wrote to fd 3; output runs
	// one returning what it wrote to stdout.
	run, output func(ctx context.Context, name string, args ...string) ([]byte, error)
	mu          sync.Mutex // one input action at a time, so two never interleave
	// mot paces input like a hand (PROJ-113), with v.mu held. Each
	// container is one session, so its seed, from crypto/rand, is this
	// session's own.
	mot *motion.Motion
	// moved: an action has moved the pointer since the container started
	// (with mu held). Before that, a pointer in the middle of the screen
	// is where X put it, not where a hand left it.
	moved bool
	// live is the live view's continuous mouse and keyboard.
	live *liveInput
	// clip is the live view's clipboard box's side of the X clipboard
	// (clipboard.go).
	clip clipState
	// fence refuses what a person sends once their takeover has ended
	// (fence.go): the live input's, shared.
	fence *takeoverFence
	// keymap opens the X keyboard map, to bind characters the map lacks
	// before typing them (keymap.go), and bindSettle is how long Chromium
	// gets to take a change of it (keymapSettle).
	keymap     func(context.Context) (keymapConn, error)
	bindSettle time.Duration
	log        *slog.Logger
	// leftover is keys a type bound and couldn't put back (with mu
	// held): the next type puts them back first. The entrypoint lives as
	// long as the display, so memory is enough.
	leftover       []keyRun
	leftoverPerKey int
	// grid reads the screen as a small grid, for screen watches, in both
	// modes (PROJ-214).
	grid *gridReader
	// tree reads the page from the accessibility bus, in Visual-mode
	// sessions only (PROJ-150); nil in API mode, where /tree is 404.
	tree *treeReader
	// shortcutAt is when the last agent key call that ended on a
	// browser-bound combination ended (with mu held); the next keyboard
	// action waits until shortcutGap after it (PROJ-151).
	shortcutAt time.Time
	// now and sleep are the clock, replaced in tests. sleep returns
	// early with ctx's error if ctx ends first.
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error
	// look reads the screen at a point (lookAt), replaced in tests.
	look func(ctx context.Context, x, y int) (screenLook, error)
	// chromium is the installed Chromium's major version (0 if unknown),
	// which the address bar's place depends on (open.go).
	chromium int
	// secrets serves /input/secret, in Visual-mode sessions only (API
	// mode fills through CDP), and runSecret runs its xdotool, replaced
	// in tests (secret.go).
	secrets   bool
	runSecret func(ctx context.Context, cmd *exec.Cmd) error
}

// shortcutGap is the least time between an agent's key call that ends on
// a browser-bound combination (ctrl+l, alt+d, F6…) and its next keyboard
// action (PROJ-151). While a page has the keyboard, Chrome sends it every
// key and moves the focus to its own UI only once the page has answered
// that it left the key alone; keys that come before that answer are the
// page's. On Chromium 156 over xdotool, a page answers at once unless its
// key handler is busy, and the agent's text then went to the page as long
// as the handler took for the shortcut's keys (images/chromium/ANTI-BOT.md).
// The gap covers pages that take up to about 100 ms a key; a slower page
// still gets the text. It is a floor, not a guarantee, and it costs
// nothing to a call that comes later than it. At most 250 ms, so a wait
// under v.mu holds a handoff back by no more than that. The value is
// motion.ShortcutGap, which the press_keys description and the Docker
// tests in internal/api read too.
const shortcutGap = motion.ShortcutGap

// browserBound reports whether a key combination is one the browser's
// own UI may take instead of the page: any with ctrl, alt or super (by
// any of their names, in any case, wherever they come in it, as xdotool
// presses them all at once), and F1–F12, alone or with shift.
// Plain keys, Return, Tab, Escape, arrows and shift-only combinations are
// the page's, in order, so they don't wait: typing a password key by key
// isn't slowed.
func browserBound(combo string) bool {
	fkey, other := false, false
	for _, p := range strings.Split(combo, "+") {
		k := strings.ToLower(strings.TrimSpace(p))
		if a, ok := keyAliases[k]; ok {
			k = a
		}
		switch {
		case k == "ctrl" || k == "alt" || k == "super":
			return true
		case strings.HasPrefix(k, "control_") || strings.HasPrefix(k, "alt_") || strings.HasPrefix(k, "super_") ||
			strings.HasPrefix(k, "meta_") || strings.HasPrefix(k, "hyper_"):
			return true
		case fkeyRE.MatchString(k):
			fkey = true
		case k != "shift" && !strings.HasPrefix(k, "shift_"):
			other = true
		}
	}
	return fkey && !other
}

var fkeyRE = regexp.MustCompile(`^f([1-9]|1[0-2])$`)

// settle waits, with v.mu held, until shortcutGap has passed since the
// last browser-bound key call, if it hasn't. If ctx ends first it stops
// waiting and returns ctx's error; nothing has been sent.
func (v *visual) settle(ctx context.Context) error {
	if v.shortcutAt.IsZero() {
		return nil
	}
	if d := v.shortcutAt.Add(shortcutGap).Sub(v.now()); d > 0 {
		return v.sleep(ctx, d)
	}
	return nil
}

// sleepCtx sleeps for d, or until ctx ends.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// maxTypeLen caps one type action; at human pace, which takes about a
// quarter of a second a character, maxHumanTypeLen does (500 characters
// is about two minutes).
const (
	maxTypeLen      = 2000
	maxHumanTypeLen = 500
)

func newVisual(width, height int) *visual {
	live := newLiveInput(width, height)
	v := &visual{width: width, height: height, run: runCommand, output: runStdout, mot: motion.NewRandom(), live: live,
		clip: clipState{hold: holdClipboard, read: readSelection}, now: time.Now, sleep: sleepCtx, look: lookAt, chromium: installedChromium(chromiumVersionFile),
		keymap: dialKeyboard, bindSettle: keymapSettle, log: slog.New(slog.NewTextHandler(os.Stderr, nil)), fence: live.fence, grid: newGridReader(),
		runSecret: runSecretCommand}
	v.live.runSync = func(args ...string) error {
		_, err := v.run(context.Background(), "xdotool", args...)
		return err
	}
	return v
}

func (v *visual) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /screenshot", v.screenshot)
	v.grid.register(mux)
	mux.HandleFunc("POST /input/click", v.click)
	mux.HandleFunc("POST /input/type", v.typeText)
	mux.HandleFunc("POST /input/live-type", v.liveType)
	mux.HandleFunc("POST /input/scroll", v.scroll)
	mux.HandleFunc("POST /input/key", v.key)
	mux.HandleFunc("POST /input/drag", v.drag)
	mux.HandleFunc("POST /input/open", v.open)
	if v.tree != nil {
		v.tree.register(mux)
	}
	if v.secrets {
		mux.HandleFunc("POST /input/secret", v.secret)
	}
	if v.live != nil {
		mux.HandleFunc("POST /input/events", v.live.events)
		mux.HandleFunc("POST /input/release", v.live.release)
	}
	v.registerClipboard(mux)
}

// screenshotArgs captures one frame as PNG to fd 3, scaled to width (and
// the matching height) when width is smaller than the screen.
func (v *visual) screenshotArgs(width int) []string {
	args := []string{"-q", "ximagesrc", "display-name=" + display, "num-buffers=1", "use-damage=false", "show-pointer=false", "!", "videoconvert", "!"}
	if width > 0 && width < v.width {
		height := v.height * width / v.width
		args = append(args, "videoscale", "!", fmt.Sprintf("video/x-raw,width=%d,height=%d", width, height), "!")
	}
	return append(args, "pngenc", "!", "fdsink", "fd=3")
}

func (v *visual) screenshot(w http.ResponseWriter, r *http.Request) {
	width := 0
	if s := r.URL.Query().Get("width"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 16 {
			http.Error(w, "width: want a number of pixels, at least 16", http.StatusBadRequest)
			return
		}
		width = n
	}
	png, err := v.run(r.Context(), "gst-launch-1.0", v.screenshotArgs(width)...)
	if err != nil {
		http.Error(w, "screenshot failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("X-Screen-Width", strconv.Itoa(v.width))
	w.Header().Set("X-Screen-Height", strconv.Itoa(v.height))
	_, _ = w.Write(png)
}

// Pace is how an input action moves (PROJ-113). At human pace, the
// default, the pointer glides along a hand's path, buttons and keys are
// held, and keystrokes come at a typist's uneven rhythm (internal/motion).
// At instant pace, the arguments are what they were before PROJ-113.
const (
	paceHuman   = "human"
	paceInstant = "instant"
)

// instant reports whether a request's pace is instant, or why it is
// neither pace.
func instant(pace string) (bool, error) {
	switch pace {
	case "", paceHuman:
		return false, nil
	case paceInstant:
		return true, nil
	}
	return false, fmt.Errorf("pace %q: want human or instant", pace)
}

// Visual mode sees only a point, not what is there, so it assumes a
// target's size. aimSize, a typical control's, sets the glide's Fitts's-law
// timing. landingSize sets the landing's scatter: small, because the point
// may be a 13 px checkbox or a row in a dense list, where a miss is the
// wrong action. A click lands within 40% of it (about 3 px) of the point
// asked for, with a standard deviation of about 1.3 px.
const (
	aimSize     = 44
	landingSize = 8
)

type clickRequest struct {
	X, Y   int
	Button string // left (default), middle or right
	Double bool
	Pace   string
}

var buttons = map[string]string{"": "1", "left": "1", "middle": "2", "right": "3"}

// onScreen refuses a point outside the screen.
func (v *visual) onScreen(x, y int) error {
	if x < 0 || y < 0 || x >= v.width || y >= v.height {
		return fmt.Errorf("(%d, %d) is outside the %dx%d screen", x, y, v.width, v.height)
	}
	return nil
}

func (v *visual) clickArgs(c clickRequest) ([]string, error) {
	if err := v.onScreen(c.X, c.Y); err != nil {
		return nil, err
	}
	b, ok := buttons[c.Button]
	if !ok {
		return nil, fmt.Errorf("button %q: want left, middle or right", c.Button)
	}
	// No --sync on the moves here: the X server takes events in order
	// anyway, and --sync to where the pointer already is stalls 15 s.
	args := []string{"mousemove", strconv.Itoa(c.X), strconv.Itoa(c.Y), "click"}
	if c.Double {
		args = append(args, "--repeat", "2", "--delay", "80")
	}
	return append(args, b), nil
}

// humanClick glides from the pointer to a point scattered around the one
// asked for, pauses, and presses and holds the button (twice for a
// double click). The request has been checked (clickArgs).
func (v *visual) humanClick(from hand, c clickRequest) []string {
	b := buttons[c.Button]
	at := v.mot.Aim(motion.Point{X: float64(c.X), Y: float64(c.Y)}, motion.Size{W: landingSize, H: landingSize})
	args := v.glide(nil, from, at)
	args = append(args, "sleep", secs(v.mot.Dwell()))
	presses := 1
	if c.Double {
		presses = 2
	}
	for i := range presses {
		if i > 0 {
			args = append(args, "sleep", secs(v.mot.JitterDuration(0.09, 0.02)))
		}
		args = append(args, "mousedown", b, "sleep", secs(v.mot.KeyHold()), "mouseup", b)
	}
	return args
}

func (v *visual) click(w http.ResponseWriter, r *http.Request) {
	var c clickRequest
	if !decode(w, r, &c) {
		return
	}
	now, err := instant(c.Pace)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	args, err := v.clickArgs(c)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	release := []string{"mouseup", buttons[c.Button]}
	v.perform(w, r, pointerAction, func(from func() hand) []xcmd {
		if !now {
			args = v.humanClick(from(), c)
		}
		return []xcmd{{args: args, release: release}}
	})
}

// xcmd is one xdotool run and, if it fails or is cut short, the commands
// that let go of whatever it may have left held; or, with check, a look
// at the screen in between runs, which may refuse the rest (a refusal
// answers 409).
type xcmd struct {
	args, release []string
	check         func(ctx context.Context) error
}

// keyboard is what an action does with the keyboard, for shortcutGap.
type keyboard int

const (
	pointerAction  keyboard = iota // neither waits for the gap nor arms it: pointer actions
	keysAction                     // waits for the gap
	shortcutAction                 // waits for the gap, and arms it again as it ends
	// shortcutInside waits for the gap and, if the run is cut short or
	// fails, arms it: a key list with a browser-bound combination before
	// its last, whose own pause after it may not have run out (PROJ-151).
	shortcutInside
)

// personAction is the live view's typing and its clipboard box's paste:
// the person's keys, which neither wait for an agent's gap nor arm it,
// as their keys in /input/events don't.
const personAction = pointerAction

// perform runs an action's xdotool commands one after another, with v.mu
// held: build can ask where the pointer is now. A keyboard action first
// waits out shortcutGap (settle). If one fails, or the request ends (a
// handoff interrupting a long type, say), the rest don't run and its
// release does, so no button or key stays held.
func (v *visual) perform(w http.ResponseWriter, r *http.Request, kb keyboard, build func(from func() hand) []xcmd) {
	v.mu.Lock()
	defer v.mu.Unlock()
	ctx := r.Context()
	if kb != pointerAction {
		// Nothing has been sent yet, so there is nothing to let go of.
		if err := v.settle(ctx); err != nil {
			http.Error(w, "input failed: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}
	// Armed once the keys have gone, even if a command failed part way:
	// a shortcut may have reached the browser.
	ok := false
	defer func() {
		if kb == shortcutAction || (kb == shortcutInside && !ok) {
			v.shortcutAt = v.now()
		}
	}()
	if err := v.runAll(ctx, build(func() hand { return v.pointer(ctx) }), false); err != nil {
		var no refusal
		if errors.As(err, &no) {
			http.Error(w, no.Error(), http.StatusConflict)
			return
		}
		http.Error(w, "input failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	ok = true
	w.WriteHeader(http.StatusNoContent)
}

// runAll runs xdotool commands in turn, with v.mu held, as perform says:
// any button or key left held by an earlier failed release is released
// first; a check that refuses stops the rest (nothing is held between
// runs, so there is no release to run); a run that fails, or a request
// that ends, stops the rest and runs the failed run's release (retrying
// once, and keeping what's held if both fail so the next input or lift
// releases it, #270). liveLocked says whether the caller already holds
// v.live.mu.
func (v *visual) runAll(ctx context.Context, cmds []xcmd, liveLocked bool) error {
	withLive := func(f func() error) error {
		if v.live == nil {
			return nil
		}
		if !liveLocked {
			v.live.mu.Lock()
			defer v.live.mu.Unlock()
		}
		return f()
	}
	if err := withLive(func() error { return v.live.releaseAgentLocked(ctx, v.run) }); err != nil {
		return err
	}
	for _, c := range cmds {
		err := ctx.Err()
		switch {
		case err != nil:
		case c.check != nil:
			if err = c.check(ctx); err != nil {
				return err
			}
			continue
		default:
			v.noteMove(c.args)
			_, err = v.run(ctx, "xdotool", c.args...)
		}
		if err != nil {
			if len(c.release) > 0 {
				rctx := context.WithoutCancel(ctx)
				if _, rerr := v.run(rctx, "xdotool", c.release...); rerr != nil {
					if _, rerr = v.run(rctx, "xdotool", c.release...); rerr != nil {
						_ = withLive(func() error {
							v.live.noteAgentHeldLocked(c.release)
							return nil
						})
					}
				}
			}
			return err
		}
	}
	return nil
}

// hand is where an action's pointer starts from.
type hand struct {
	at motion.Point
	// enter: the pointer has never moved, and glide first puts it at at,
	// just inside an edge, as if a hand came in from outside the window.
	enter bool
}

// noteMove records that an xdotool run moves the pointer: every pointer
// action's run starts with a mousemove, and no other does.
func (v *visual) noteMove(args []string) {
	if len(args) > 0 && args[0] == "mousemove" {
		v.moved = true
	}
}

// pointer is where the X pointer is now: wherever the last action, or a
// person in the live view, left it. Before any action has moved it, a
// pointer in the middle of the screen is where X put it at start, where
// no hand starts from; once one has, the middle is just another place.
func (v *visual) pointer(ctx context.Context) hand {
	out, err := v.output(ctx, "xdotool", "getmouselocation")
	var x, y int
	if err == nil {
		_, err = fmt.Sscanf(string(out), "x:%d y:%d", &x, &y)
	}
	if err != nil || (!v.moved && x == v.width/2 && y == v.height/2) {
		return hand{v.mot.Entry(motion.Size{W: float64(v.width), H: float64(v.height)}), true}
	}
	return hand{motion.Point{X: float64(x), Y: float64(y)}, false}
}

// glide appends the moves of a hand's path from the pointer to a point.
func (v *visual) glide(args []string, from hand, to motion.Point) []string {
	if from.enter {
		args = append(args, v.moveTo(from.at)...)
	}
	last := v.screenPoint(from.at)
	var wait time.Duration
	for _, s := range v.mot.Path(from.at, to, aimSize) {
		if p := v.screenPoint(motion.Point{X: s.X, Y: s.Y}); p != last {
			if wait > 0 {
				args = append(args, "sleep", secs(wait))
			}
			args = append(args, "mousemove", strconv.Itoa(p.X), strconv.Itoa(p.Y))
			last, wait = p, 0
		}
		wait += s.Pause
	}
	return args
}

func (v *visual) moveTo(p motion.Point) []string {
	s := v.screenPoint(p)
	return []string{"mousemove", strconv.Itoa(s.X), strconv.Itoa(s.Y)}
}

// screenPoint rounds a point to a pixel on the screen.
func (v *visual) screenPoint(p motion.Point) point {
	clamp := func(f float64, n int) int { return min(max(int(math.Round(f)), 0), n-1) }
	return point{clamp(p.X, v.width), clamp(p.Y, v.height)}
}

// secs writes a pause as xdotool's sleep takes it, in seconds.
func secs(d time.Duration) string { return strconv.FormatFloat(d.Seconds(), 'f', 3, 64) }

type typeRequest struct {
	Text string
	Pace string
}

func typeArgs(text string) ([]string, error) {
	if err := checkText(text, maxTypeLen); err != nil {
		return nil, err
	}
	// "--" so text starting with a dash is typed, not read as an option.
	return []string{"type", "--clearmodifiers", "--delay", "12", "--", text}, nil
}

// typeRelease lets go of what an "xdotool type" of text may hold if it
// is killed part way (a hand-back or a Take control cutting it short):
// libxdo holds each key, and Shift for a shifted character, for half the
// delay. Each distinct key it can press, then Shift; letting go of a key
// that isn't down does nothing. --clearmodifiers only puts back, at its
// end, modifiers that were down as it began, so a kill leaves none of
// those down.
func typeRelease(text string) []string {
	release := []string{"keyup"}
	seen := map[string]bool{}
	for _, r := range text {
		if k := keyName(r); !seen[k] {
			seen[k] = true
			release = append(release, k)
		}
	}
	return append(release, "Shift_L")
}

func checkText(text string, most int) error {
	if text == "" || !utf8.ValidString(text) {
		return fmt.Errorf("text: want non-empty UTF-8")
	}
	if n := utf8.RuneCountInString(text); n > most {
		msg := fmt.Sprintf("text: %d characters, at most %d per call", n, most)
		if most == maxHumanTypeLen {
			msg += " at human pace (about two minutes); split it, or type it at instant pace"
		}
		return errors.New(msg)
	}
	return nil
}

// charKeys names the X keysym of each character a US keyboard types,
// apart from letters and digits, which are their own names.
var charKeys = map[rune]string{
	' ': "space", '\n': "Return", '\r': "Return", '\t': "Tab",
	'!': "exclam", '"': "quotedbl", '#': "numbersign", '$': "dollar", '%': "percent", '&': "ampersand",
	'\'': "apostrophe", '(': "parenleft", ')': "parenright", '*': "asterisk", '+': "plus", ',': "comma",
	'-': "minus", '.': "period", '/': "slash", ':': "colon", ';': "semicolon", '<': "less", '=': "equal",
	'>': "greater", '?': "question", '@': "at", '[': "bracketleft", '\\': "backslash", ']': "bracketright",
	'^': "asciicircum", '_': "underscore", '`': "grave", '{': "braceleft", '|': "bar", '}': "braceright",
	'~': "asciitilde",
}

// keysym is the fixed X keysym name that types r, if it has one here.
func keysym(r rune) (string, bool) {
	if r < utf8.RuneSelf && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
		return string(r), true
	}
	k, ok := charKeys[r]
	return k, ok
}

// typeChunk is how many keystrokes one xdotool run types at human pace:
// at most about 2 s each, well inside runCommand's 30 s, and a cancel
// stops the rest between runs as well as killing the one under way.
const typeChunk = 8

// humanType types text one keystroke at a time: each key held for a
// typist's hold, with a typist's gaps between presses. The keys come
// from charKeys; a character with none there is pressed by its Unicode
// name (keyName), which typeMapped has bound to a key first. Each run's
// release lets go of its keys.
func (v *visual) humanType(text string) []xcmd {
	runes := []rune(text)
	var cmds []xcmd
	var args, held []string
	keys := 0
	flush := func() {
		if len(args) > 0 {
			release := []string(nil)
			if len(held) > 0 {
				release = append([]string{"keyup"}, held...)
			}
			cmds = append(cmds, xcmd{args: args, release: release})
		}
		args, held, keys = nil, nil, 0
	}
	for i, r := range runes {
		next := rune(0)
		if i+1 < len(runes) {
			next = runes[i+1]
		}
		gap := v.mot.KeyDelay(r, next)
		k := keyName(r)
		hold := v.mot.KeyHold()
		args = append(args, "keydown", k, "sleep", secs(hold), "keyup", k)
		if !slices.Contains(held, k) {
			held = append(held, k)
		}
		if next != 0 {
			args = append(args, "sleep", secs(max(gap-hold, 20*time.Millisecond)))
		}
		if keys++; keys == typeChunk {
			flush()
		}
	}
	flush()
	return cmds
}

// instantChunk is how many keys one xdotool run presses at instant pace
// in typeMapped (typeKeysInstantly): about 3 s each, well inside
// runCommand's 30 s.
const instantChunk = 200

// typeKeysInstantly presses text's keys at instant pace, 12 ms apart as
// type types. Each run's release lets go of its keys.
func typeKeysInstantly(text []rune) []xcmd {
	var cmds []xcmd
	for chunk := range slices.Chunk(text, instantChunk) {
		args := []string{"key", "--clearmodifiers", "--delay", "12", "--"}
		var held []string
		for _, r := range chunk {
			k := keyName(r)
			args = append(args, k)
			if !slices.Contains(held, k) {
				held = append(held, k)
			}
		}
		cmds = append(cmds, xcmd{args: args, release: append([]string{"keyup"}, held...)})
	}
	return cmds
}

func (v *visual) typeText(w http.ResponseWriter, r *http.Request) {
	var t typeRequest
	if !decode(w, r, &t) {
		return
	}
	now, err := instant(t.Pace)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	most := maxHumanTypeLen
	if now {
		most = maxTypeLen
	}
	v.typeAs(w, r, t.Text, most, now, keysAction, 0, false)
}

// liveTypeRequest is the live view's Type button's text, typed at instant
// pace, as /input/type's.
type liveTypeRequest struct{ Text string }

// liveType types the person's text from the live view's Type button: as
// /input/type at instant pace, characters the keyboard map lacks
// included (PROJ-195), but as the person's input, so it doesn't wait for
// an agent's shortcut gap (PROJ-151). Only the orchestrator's live view
// calls it; agents' input never reaches it.
//
// It names the person's takeover, and is refused once that has ended
// (fence.go), checked before it types (PROJ-196).
func (v *visual) liveType(w http.ResponseWriter, r *http.Request) {
	gen, person, err := v.fence.takeover(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var t liveTypeRequest
	if !decode(w, r, &t) {
		return
	}
	v.typeAs(w, r, t.Text, maxTypeLen, true, personAction, gen, person)
}

// typeAs types text at the pace asked for, as an agent's keys
// (keysAction: after its shortcut gap) or the person's (personAction, for
// takeover gen if person): through a binding if it has characters the
// keyboard map lacks (typeMapped), else with charKeys's keys (typeKeys).
func (v *visual) typeAs(w http.ResponseWriter, r *http.Request, text string, most int, now bool, kb keyboard, gen uint64, person bool) {
	if err := checkText(text, most); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// The orchestrator checks the same before the call's turn.
	if err := keyplan.Check(text); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// A person's text: refused if their takeover has ended, and the fence
	// waits for it to be typed (fence.go). An agent's names none.
	done, ok := v.fence.admit(gen, person)
	if !ok {
		refuseFenced(w)
		return
	}
	defer done()
	runes := []rune(text)
	switch {
	case needsKeymap(runes):
		v.typeMapped(w, r, runes, now, kb)
	case now:
		args, err := typeArgs(text)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		v.typeKeys(w, r, kb, func() []xcmd { return []xcmd{{args: args, release: typeRelease(text)}} })
	default:
		v.typeKeys(w, r, kb, func() []xcmd { return v.humanType(text) })
	}
}

// typeMapped types text with characters the keyboard map lacks
// (keymap.go): it binds them all to spare keys, waits for Chromium to
// take the new map, presses every character's key at the pace asked for,
// waits again, and puts the map back. Text with more such characters than
// there are spare keys is typed in stretches, each bound in turn. An
// agent's text first waits out its shortcut gap (settle), as perform's
// keys do. Its errors say whether anything may have been typed: a
// failure before the first key (no spare key, the map refused) leaves
// the field as it was, so the call can be retried; one after it may have
// left part of the text, or all of it, typed.
func (v *visual) typeMapped(w http.ResponseWriter, r *http.Request, text []rune, now bool, kb keyboard) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.live != nil {
		// The live view's xdotool reads the map when it starts and binds
		// keys of its own on the fly: neither while this one is changed,
		// nor a key the person sent before that it hasn't run yet.
		v.live.mu.Lock()
		defer v.live.mu.Unlock()
	}
	ctx := r.Context()
	before := func(err error) {
		nothingTyped(w, err)
	}
	if kb != pointerAction {
		if err := v.settle(ctx); err != nil {
			before(err)
			return
		}
	}
	if v.live != nil {
		if err := v.live.drain(); err != nil {
			before(err)
			return
		}
	}
	open := func() (keymapConn, error) { return v.keymap(context.WithoutCancel(ctx)) }
	if err := v.restoreLeftover(ctx); err != nil {
		before(err)
		return
	}
	conn, err := v.keymap(ctx)
	if err != nil {
		before(fmt.Errorf("couldn't open the keyboard map: %w", err))
		return
	}
	defer func() { _ = conn.Close() }()
	m, err := readKeyboardMap(conn)
	if err != nil {
		before(fmt.Errorf("couldn't read the keyboard map: %w", err))
		return
	}
	spare := m.spare()
	batches, err := planKeys(text, m.has, len(spare))
	if err != nil {
		before(err)
		return
	}
	for i, b := range batches {
		pressed, err := v.typeBatch(ctx, conn, open, m, spare, b, now)
		if err == nil {
			continue
		}
		if i == 0 && !pressed {
			before(err)
		} else {
			http.Error(w, "typing failed after part of the text, or all of it, may have been typed; look at the field before typing again: "+err.Error(), http.StatusInternalServerError)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// nothingTypedHeader marks a type that failed before any key was
// pressed: the orchestrator then gives the call's id back (PROJ-156), so
// the same call can be sent again.
const nothingTypedHeader = "X-Nothing-Typed"

// nothingTyped answers a type that failed before any key was pressed.
func nothingTyped(w http.ResponseWriter, err error) {
	w.Header().Set(nothingTypedHeader, "1")
	http.Error(w, "typing failed before anything was typed, so it can be retried, with the same call id if it had one: "+err.Error(), http.StatusInternalServerError)
}

// keepLeftover remembers keys a binding couldn't put back, with v.mu
// held, for the next type to put back first.
func (v *visual) keepLeftover(b *binding) {
	v.leftover, v.leftoverPerKey = append(v.leftover, b.runs...), b.perKey
}

// restoreLeftover puts back keys an earlier type couldn't, with v.mu
// held. Every type does it before typing anything, and fails if it can't.
func (v *visual) restoreLeftover(ctx context.Context) error {
	if len(v.leftover) == 0 {
		return nil
	}
	open := func() (keymapConn, error) { return v.keymap(context.WithoutCancel(ctx)) }
	if err := restoreRuns(open, v.leftoverPerKey, v.leftover); err != nil {
		return fmt.Errorf("keys an earlier type bound can't be put back: %w", err)
	}
	v.leftover = nil
	return nil
}

// typeKeys types ASCII text with v.mu held, running build's commands as
// perform does (an agent's after its shortcut gap), once keys an earlier
// type left bound are put back.
func (v *visual) typeKeys(w http.ResponseWriter, r *http.Request, kb keyboard, build func() []xcmd) {
	v.mu.Lock()
	defer v.mu.Unlock()
	ctx := r.Context()
	if kb != pointerAction {
		// Nothing has been sent yet, so there is nothing to let go of.
		if err := v.settle(ctx); err != nil {
			http.Error(w, "input failed: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}
	liveLocked := kb == personAction && v.live != nil
	if liveLocked {
		// The person's Type, ASCII too: with the live view's lock, once
		// its xdotool has run what it was sent and let go of what is
		// held, so neither their queued input nor a key they held mixes
		// with the text (cheap with nothing queued or held: no xdotool
		// runs).
		v.live.mu.Lock()
		defer v.live.mu.Unlock()
		if err := v.live.drain(); err != nil {
			nothingTyped(w, err)
			return
		}
	}
	if len(v.leftover) > 0 {
		// Changing the map, as typeMapped does: with the live view's
		// lock, once its xdotool has run what it was sent. Without
		// leftover keys, an agent's ASCII typing changes no map and
		// drains nothing.
		err := func() error {
			if v.live != nil && !liveLocked {
				v.live.mu.Lock()
				defer v.live.mu.Unlock()
				if err := v.live.drain(); err != nil {
					return err
				}
			}
			return v.restoreLeftover(ctx)
		}()
		if err != nil {
			nothingTyped(w, err)
			return
		}
	}
	if err := v.runAll(ctx, build(), liveLocked); err != nil {
		http.Error(w, "input failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// typeBatch types one stretch: binds its keys, waits, presses them, waits
// and puts the map back, even if typing fails or panics. pressed says
// whether any key may have been pressed. Keys it can't put back are left
// for the next type (v.leftover), and fail this one.
func (v *visual) typeBatch(ctx context.Context, conn keymapConn, open func() (keymapConn, error), m keyboardMap, spare []byte, b keyBatch, now bool) (pressed bool, err error) {
	if len(b.bind) > 0 {
		bound, berr := bind(conn, open, m, spare, b.bind)
		if berr != nil {
			if bound != nil {
				v.keepLeftover(bound)
			}
			return false, fmt.Errorf("couldn't bind %d characters to keys: %w", len(b.bind), berr)
		}
		defer func() {
			if pressed {
				// Chromium reads the last keys with this map, not the next.
				time.Sleep(v.bindSettle)
			}
			if rerr := bound.restore(); rerr != nil {
				v.keepLeftover(bound)
				v.log.Warn("couldn't put the keyboard map back", "keys", len(b.bind), "err", rerr)
				err = errors.Join(err, fmt.Errorf("couldn't put the keyboard map back: %w", rerr))
			}
		}()
		if serr := sleepCtx(ctx, v.bindSettle); serr != nil {
			return false, serr
		}
	}
	cmds := typeKeysInstantly(b.text)
	if !now {
		cmds = v.humanType(string(b.text))
	}
	return true, v.runAll(ctx, cmds, true)
}

type scrollRequest struct {
	X, Y   int
	DX, DY int // notches: positive scrolls right and down
	Pace   string
}

// maxScroll caps the notches of one scroll on each axis.
const maxScroll = 20

func (v *visual) scrollArgs(s scrollRequest) ([]string, error) {
	if err := v.onScreen(s.X, s.Y); err != nil {
		return nil, err
	}
	if s.DX == 0 && s.DY == 0 {
		return nil, errors.New("dx, dy: want a number of notches to scroll")
	}
	args := []string{"mousemove", strconv.Itoa(s.X), strconv.Itoa(s.Y)}
	steps := func(n int, neg, pos string) {
		b := pos
		if n < 0 {
			b, n = neg, -n
		}
		if n > 0 {
			args = append(args, "click", "--repeat", strconv.Itoa(min(n, maxScroll)), "--delay", "30", b)
		}
	}
	steps(s.DY, "4", "5") // up, down
	steps(s.DX, "6", "7") // left, right
	return args, nil
}

// humanScroll glides to the point and turns the wheel in notches that
// come faster in the middle of the turn than at its ends.
func (v *visual) humanScroll(from hand, s scrollRequest) []string {
	args := v.glide(nil, from, motion.Point{X: float64(s.X), Y: float64(s.Y)})
	args = append(args, "sleep", secs(v.mot.JitterDuration(0.12, 0.04)))
	steps := func(n int, neg, pos string) {
		b := pos
		if n < 0 {
			b, n = neg, -n
		}
		n = min(n, maxScroll)
		if n == 0 {
			return
		}
		// A notch's pause is shorter the bigger its share of the turn.
		ticks := v.mot.WheelTicks(float64(n) * 60)
		for _, t := range ticks {
			pause := time.Duration(float64(t.Pause) * 60 / t.Delta)
			args = append(args, "click", b, "sleep", secs(min(max(pause, 12*time.Millisecond), 150*time.Millisecond)))
		}
	}
	steps(s.DY, "4", "5")
	steps(s.DX, "6", "7")
	return args
}

func (v *visual) scroll(w http.ResponseWriter, r *http.Request) {
	var s scrollRequest
	if !decode(w, r, &s) {
		return
	}
	now, err := instant(s.Pace)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	args, err := v.scrollArgs(s)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if now {
		v.input(w, r, pointerAction, args)
		return
	}
	v.perform(w, r, pointerAction, func(from func() hand) []xcmd {
		// The wheel's notches are clicks, pressed and released inside
		// xdotool: nothing stays held between commands.
		return []xcmd{{args: v.humanScroll(from(), s)}}
	})
}

// combos is one key combination ("ctrl+shift+t") or a list of them.
type combos []string

func (c *combos) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*c = combos{one}
		return nil
	}
	var list []string
	if err := json.Unmarshal(b, &list); err != nil {
		return errors.New("keys: want a key combination or a list of them")
	}
	*c = list
	return nil
}

type keyRequest struct {
	Keys combos
	Pace string
}

const (
	maxCombos    = 10
	maxComboKeys = 5
)

// keyAliases maps friendly key names, lower-cased, to X keysym names.
var keyAliases = map[string]string{
	"ctrl": "ctrl", "control": "ctrl", "alt": "alt", "option": "alt", "shift": "shift",
	"cmd": "super", "command": "super", "meta": "super", "super": "super", "win": "super",
	"enter": "Return", "return": "Return", "esc": "Escape", "escape": "Escape",
	"tab": "Tab", "space": "space", "backspace": "BackSpace", "delete": "Delete", "del": "Delete",
	"insert": "Insert", "home": "Home", "end": "End",
	"pageup": "Prior", "pgup": "Prior", "pagedown": "Next", "pgdn": "Next",
	"up": "Up", "down": "Down", "left": "Left", "right": "Right",
	"arrowup": "Up", "arrowdown": "Down", "arrowleft": "Left", "arrowright": "Right",
}

// keyArgs presses each combination in turn. Every key must be an X keysym
// name (or an alias for one), so nothing else reaches xdotool.
// xdotoolCommand reports whether a word is one of xdotool's commands.
// xdotool key stops reading keys at the first argument that names a
// command (in any case, even after --) and runs the rest as that command:
// "Return exec touch x" would run a program. So no key may be one.
func xdotoolCommand(word string) bool {
	w := strings.ToLower(word)
	if xdotoolCommands[w] {
		return true
	}
	// Prefixes of whole families, for commands a newer xdotool may add.
	for _, p := range []string{"window", "get", "set_", "behave", "mouse"} {
		if strings.HasPrefix(w, p) {
			return true
		}
	}
	return false
}

// xdotoolCommands are `xdotool help`'s commands (3.x), plus a few from
// other versions.
var xdotoolCommands = map[string]bool{}

func init() {
	for _, c := range strings.Fields(`behave behave_screen_edge click exec get_desktop get_desktop_for_window
		get_desktop_viewport get_num_desktops getactivewindow getdisplaygeometry getmouselocation getwindowfocus
		getwindowgeometry getwindowname getwindowpid getwindowclassname help key keydown keyup mousedown mousemove
		mousemove_relative mouseup search selectwindow set_desktop set_desktop_for_window set_desktop_viewport
		set_num_desktops set_window sleep type version windowactivate windowclose windowfocus windowkill windowmap
		windowminimize windowmove windowraise windowreparent windowsize windowunmap windowstate windowquit
		windowlower windowunminimize`) {
		xdotoolCommands[c] = true
	}
}

var keyArgsPrefix = []string{"key", "--clearmodifiers", "--delay", "50", "--"}

func keyArgs(keys combos) ([]string, error) {
	if len(keys) == 0 || len(keys) > maxCombos {
		return nil, fmt.Errorf("keys: want 1 to %d key combinations", maxCombos)
	}
	args := slices.Clone(keyArgsPrefix)
	for _, c := range keys {
		parts := strings.Split(c, "+")
		if len(parts) > maxComboKeys {
			return nil, fmt.Errorf("key %q: at most %d keys at once", c, maxComboKeys)
		}
		for i, k := range parts {
			k = strings.TrimSpace(k)
			if a, ok := keyAliases[strings.ToLower(k)]; ok {
				k = a
			}
			if !keysymRE.MatchString(k) {
				return nil, fmt.Errorf("key %q: want X keysym names joined by +, like ctrl+l or Return", c)
			}
			if xdotoolCommand(k) {
				return nil, fmt.Errorf("key %q: %q isn't a key", c, k)
			}
			parts[i] = k
		}
		args = append(args, strings.Join(parts, "+"))
	}
	return args, nil
}

// humanKeys presses each combination (checked by keyArgs) and holds it
// as a hand would, with a pause between combinations, of at least
// shortcutGap after a browser-bound one.
func (v *visual) humanKeys(combos []string) []string {
	var args []string
	for i, c := range combos {
		if i > 0 {
			pause := v.mot.JitterDuration(0.18, 0.06)
			if browserBound(combos[i-1]) {
				pause = max(pause, shortcutGap)
			}
			args = append(args, "sleep", secs(pause))
		}
		args = append(args, "keydown", c, "sleep", secs(v.mot.KeyHold()), "keyup", c)
	}
	return args
}

// instantKeys presses each combination (checked by keyArgs) as keyArgs
// does, but after a browser-bound combination that isn't the last, it
// sleeps shortcutGap (a constant, never the request's) and starts a new
// key command for the rest. A single combination's arguments are
// keyArgs's.
func instantKeys(combos []string) []string {
	args := slices.Clone(keyArgsPrefix)
	for i, c := range combos {
		args = append(args, c)
		if i < len(combos)-1 && browserBound(c) {
			args = append(args, "sleep", secs(shortcutGap))
			args = append(args, keyArgsPrefix...)
		}
	}
	return args
}

func (v *visual) key(w http.ResponseWriter, r *http.Request) {
	var k keyRequest
	if !decode(w, r, &k) {
		return
	}
	now, err := instant(k.Pace)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	args, err := keyArgs(k.Keys)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	combos := args[len(keyArgsPrefix):]
	// A call that ends on a browser-bound combination arms the gap; one
	// with keys after it has had its gap inside, unless it was cut short.
	kb := keysAction
	if browserBound(combos[len(combos)-1]) {
		kb = shortcutAction
	} else if slices.ContainsFunc(combos, browserBound) {
		kb = shortcutInside
	}
	// Cut short (a handoff, a stop), a run lets go of its keys, at either
	// pace: a list's pauses make an instant run longer than it was.
	release := append([]string{"keyup"}, combos...)
	if now {
		v.perform(w, r, kb, func(func() hand) []xcmd { return []xcmd{{args: instantKeys(combos), release: release}} })
		return
	}
	v.perform(w, r, kb, func(func() hand) []xcmd {
		return []xcmd{{args: v.humanKeys(combos), release: release}}
	})
}

type point struct{ X, Y int }

type dragRequest struct {
	From, To point
	Button   string // left (default), middle or right
	Pace     string
}

// dragSteps is how many moves a drag makes between press and release, so
// pages that track the pointer (sliders, drag and drop) see it travel.
const dragSteps = 8

func (v *visual) dragArgs(d dragRequest) ([]string, error) {
	if err := v.onScreen(d.From.X, d.From.Y); err != nil {
		return nil, fmt.Errorf("from: %w", err)
	}
	if err := v.onScreen(d.To.X, d.To.Y); err != nil {
		return nil, fmt.Errorf("to: %w", err)
	}
	b, ok := buttons[d.Button]
	if !ok {
		return nil, fmt.Errorf("button %q: want left, middle or right", d.Button)
	}
	move := func(x, y int) []string { return []string{"mousemove", strconv.Itoa(x), strconv.Itoa(y)} }
	args := append(move(d.From.X, d.From.Y), "sleep", "0.05", "mousedown", b)
	for i := 1; i <= dragSteps; i++ {
		x := d.From.X + (d.To.X-d.From.X)*i/dragSteps
		y := d.From.Y + (d.To.Y-d.From.Y)*i/dragSteps
		args = append(append(args, "sleep", "0.02"), move(x, y)...)
	}
	return append(args, "sleep", "0.05", "mouseup", b), nil
}

// humanDrag glides to the start, presses, carries the pointer along a
// hand's path to the end and lets go. Both ends are exact: what a drag
// grabs and where it drops it matter more than a click's aim.
func (v *visual) humanDrag(from hand, d dragRequest) []string {
	b := buttons[d.Button]
	start, end := motion.Point{X: float64(d.From.X), Y: float64(d.From.Y)}, motion.Point{X: float64(d.To.X), Y: float64(d.To.Y)}
	args := v.glide(nil, from, start)
	args = append(args, "sleep", secs(v.mot.Dwell()), "mousedown", b, "sleep", secs(v.mot.JitterDuration(0.12, 0.03)))
	args = v.glide(args, hand{at: start}, end)
	return append(args, "sleep", secs(v.mot.JitterDuration(0.1, 0.03)), "mouseup", b)
}

func (v *visual) drag(w http.ResponseWriter, r *http.Request) {
	var d dragRequest
	if !decode(w, r, &d) {
		return
	}
	now, err := instant(d.Pace)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	args, err := v.dragArgs(d)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// Don't leave the button held if the drag breaks off half way.
	release := []string{"mouseup", buttons[d.Button]}
	v.perform(w, r, pointerAction, func(from func() hand) []xcmd {
		if !now {
			args = v.humanDrag(from(), d)
		}
		return []xcmd{{args: args, release: release}}
	})
}

// input runs one xdotool command at instant pace.
func (v *visual) input(w http.ResponseWriter, r *http.Request, kb keyboard, args []string) {
	v.perform(w, r, kb, func(func() hand) []xcmd { return []xcmd{{args: args}} })
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		http.Error(w, "bad JSON: "+err.Error(), http.StatusBadRequest)
		return false
	}
	// Read the body to its end: only then does the server notice the
	// caller going, which ends the request's context, so a long action
	// (a long type) breaks off when the orchestrator cancels it.
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 64<<10))
	return true
}

// runCommand runs a command through the reaper, killing it after 30 s or
// when ctx ends, and returns what it wrote to fd 3.
func runCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	return runTo(ctx, false, name, args...)
}

// runStdout is runCommand for what a command writes to stdout.
func runStdout(ctx context.Context, name string, args ...string) ([]byte, error) {
	return runTo(ctx, true, name, args...)
}

func runTo(ctx context.Context, stdout bool, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer func() { _ = pr.Close() }()
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), "DISPLAY="+display)
	if stdout {
		cmd.Stdout = pw
	} else {
		cmd.ExtraFiles = []*os.File{pw}
	}
	cmd.Stderr = os.Stderr
	if name == "xdotool" {
		stderr, err := withheldStderr(name)
		if err != nil {
			_ = pw.Close()
			return nil, err
		}
		defer func() { _ = stderr.Close() }()
		cmd.Stderr = stderr
	}
	exited, err := procs.start(cmd)
	_ = pw.Close()
	if err != nil {
		return nil, err
	}
	defer context.AfterFunc(ctx, func() { _ = cmd.Process.Kill() })()
	out, readErr := io.ReadAll(io.LimitReader(pr, maxOutput+1))
	if len(out) > maxOutput {
		// Stop reading and kill it; otherwise it would block on a full pipe.
		_ = pr.Close()
		_ = cmd.Process.Kill()
		<-exited
		return nil, fmt.Errorf("%s: output over %d bytes", name, maxOutput)
	}
	ws := <-exited
	if !ws.Exited() || ws.ExitStatus() != 0 {
		return nil, fmt.Errorf("%s: %s", name, describe(ws))
	}
	return out, readErr
}

// withheldStderr is a pipe for xdotool's stderr, which can name a typed
// key ("U00E9"): the log says how much it wrote, never what. It is an
// *os.File, as the reaper needs (nothing in os/exec copies from it); the
// caller closes it once the command has started, and the reading ends
// when the command does.
func withheldStderr(name string) (*os.File, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	go func() {
		n, _ := io.Copy(io.Discard, r)
		_ = r.Close()
		withheldLog(name, n)
	}()
	return w, nil
}

// withheldLog logs how much a command wrote to a withheld stderr.
var withheldLog = func(name string, n int64) {
	if n > 0 {
		_, _ = fmt.Fprintf(os.Stderr, "%s: %d bytes on stderr, withheld: they can name typed keys\n", name, n)
	}
}

// maxOutput caps what runCommand reads from a command, a screenshot say.
const maxOutput = 64 << 20
