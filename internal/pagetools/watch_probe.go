package pagetools

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/Oni-giri/browser-pier/internal/cdp"
	"github.com/Oni-giri/browser-pier/internal/fence"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// Watches' reads of an API-mode page: element watches and snapshots in
// events. Their callers hold a probe, not a lease, whose context ends the
// read. They read only, over a connection and an allow-list of their own,
// and leave the tools' state alone: no diff baseline is stored or
// replaced, no tab is listed (so no new-tab notice is spent), and nothing
// is written to the activity log. A snapshot's refs are the session's,
// made for the probe's lease generation, so act takes them.
//
// A whole-page read takes a read slot (maxReads), but a watch never waits
// for one: one watch read at a time holds a slot, and only while no call
// holds or waits for one, both as it begins and as it takes the slot
// (readSlot), so at least one is always left for agents' calls.
// Otherwise the read is skipped (sessions.ErrSourceBusy).

// watchAllowList is what a watch's read may send: find the tab in front,
// and read it as snapshot does.
var watchAllowList = cdp.NewAllowList("watch reads",
	"Target.getTargets", "Target.attachToTarget", "Target.detachFromTarget",
	"Page.getFrameTree", "Page.createIsolatedWorld", "Page.getNavigationHistory",
	"Runtime.evaluate", "Runtime.callFunctionOn", "Runtime.releaseObject",
	"DOM.describeNode", "Accessibility.getFullAXTree", "DOMSnapshot.captureSnapshot")

// WatchAllowedMethods lists the CDP methods a watch's read may send, for
// docs and tests.
func WatchAllowedMethods() []string { return watchAllowList.Methods() }

// watchSlot lets a watch read take a read slot, if it may now: release
// lets the next one. A call that holds a slot, or waits for one (only
// when both are taken), makes it skip. It is checked again as the slot
// is taken (readSlot): a call may have taken one since.
func (t *Tools) watchSlot() (release func(), ok bool) {
	select {
	case t.watchReads <- struct{}{}:
	default:
		return nil, false
	}
	if len(t.reads) > 0 {
		<-t.watchReads
		return nil, false
	}
	return func() { <-t.watchReads }, true
}

// CheckWatchTarget says what is wrong with an element watch's target in
// API mode: a target as act and wait_for take them.
func CheckWatchTarget(target string) error {
	_, err := parseTarget(target)
	return err
}

// probeCall is a call for a watch's read of the tab in front, under ctx
// (the probe's): it holds no lease, and its read slot is never waited for.
// st is the tools' state the refs go to, or a scratch one. Its connection
// is closed, detaching from the tab, as ctx ends (a call cancelled by its
// context leaves its connection open), and by done.
func (t *Tools) probeCall(ctx context.Context, s sessions.Session, st *state, gen uint64) (c *call, done func(), err error) {
	if s.Mode != profiles.ModeAPI {
		return nil, nil, &Error{Status: http.StatusConflict, Msg: "not an API-mode session"}
	}
	conn, err := cdp.Dial(ctx, t.m.Layout().ControlSocket(s.Profile), watchAllowList, cdp.Options{MaxMessage: maxMessage})
	if err != nil {
		return nil, nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	done = func() {
		stop()
		_ = conn.Close()
	}
	c = &call{t: t, st: st, sess: s, ctx: ctx, lease: &sessions.Lease{Ctx: ctx, Generation: gen}, conn: conn, watch: true}
	if err := c.frontTab(ctx); err != nil {
		done()
		return nil, nil, err
	}
	return c, done, nil
}

// frontTab attaches to the tab whose page is visible, without listing the
// tabs into the session's state.
func (c *call) frontTab(ctx context.Context) error {
	var r struct {
		TargetInfos []targetInfo `json:"targetInfos"`
	}
	if err := c.browser(ctx, "Target.getTargets", nil, &r); err != nil {
		return err
	}
	for _, ti := range r.TargetInfos {
		if ti.Type != "page" {
			continue
		}
		tgt, err := c.attach(ctx, ti.TargetID)
		if err != nil {
			continue // closed meanwhile
		}
		if vis, err := c.visibility(ctx, tgt, min(c.t.quick, 2*time.Second)); err == nil && vis == "visible" {
			c.tgt = tgt
			return nil
		}
		tgt.Detach()
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return errors.New("no tab is in front")
}

// busy maps a read slot that was taken to the watch's skip.
func busy(err error) error {
	if errors.Is(err, errBusy) {
		return sessions.ErrSourceBusy
	}
	return err
}

// WatchElements looks for targets' visible matches in the tab in front,
// in one read as act's targets are resolved: a role, a name or a text, and
// nth. A page past the size cap is no answer at all, so every answer is of
// the whole of one document.
func (t *Tools) WatchElements(ctx context.Context, s sessions.Session, targets []string) (sessions.ElementsSeen, error) {
	ts := make([]target, len(targets))
	generic := false
	for i, raw := range targets {
		var err error
		if ts[i], err = parseTarget(raw); err != nil {
			return sessions.ElementsSeen{}, err
		}
		generic = generic || ts[i].role == "" || ts[i].role == "generic"
	}
	release, ok := t.watchSlot()
	if !ok {
		return sessions.ElementsSeen{}, sessions.ErrSourceBusy
	}
	defer release()
	scratch := &state{refs: newRefs(), tabs: map[string]*tabState{}}
	c, done, err := t.probeCall(ctx, s, scratch, 0)
	if err != nil {
		return sessions.ElementsSeen{}, err
	}
	defer done()

	slot, err := c.readSlot(ctx)
	if err != nil {
		return sessions.ElementsSeen{}, busy(err)
	}
	defer slot()
	if err := c.refresh(ctx); err != nil {
		return sessions.ElementsSeen{}, err
	}
	frame, loader := c.frame, c.loader
	// A document still loading may not have all its elements yet: what
	// isn't found in it says nothing (Complete).
	pi, err := c.info(ctx)
	if err != nil {
		return sessions.ElementsSeen{}, err
	}
	d, err := c.readDOM(ctx)
	if err != nil {
		return sessions.ElementsSeen{}, err
	}
	if len(d.s.Documents[0].Nodes.BackendNodeID) > maxDOMNodes {
		return sessions.ElementsSeen{}, errTargetTooLarge
	}
	nodes, err := c.readAX(ctx)
	if err != nil {
		return sessions.ElementsSeen{}, err
	}
	var gs *generics
	if generic {
		if gs, err = findGenerics(ctx, nodes, d); err != nil {
			return sessions.ElementsSeen{}, err
		}
	}
	out := sessions.ElementsSeen{Found: make([]bool, len(ts)), Complete: pi.Ready != "loading"}
	for i, tg := range ts {
		r := &targetRead{frame: frame, loader: loader}
		switch {
		case tg.role == "generic":
			matchGeneric(tg, d, gs, r)
		case tg.role != "":
			err = matchRole(ctx, tg, nodes, d, r)
		default:
			err = matchText(ctx, tg, nodes, d, gs, r)
		}
		if err != nil {
			return sessions.ElementsSeen{}, err
		}
		n := len(r.matches)
		out.Found[i] = n > 0 && (!tg.hasNth || (tg.nth >= 0 && tg.nth < n) || (tg.nth < 0 && n+tg.nth >= 0))
	}
	// The read must be of one document.
	f, err := c.topFrame(ctx, c.tgt)
	if err != nil {
		return sessions.ElementsSeen{}, err
	}
	if f.ID != frame || f.LoaderID != loader {
		return sessions.ElementsSeen{}, errTargetMoved
	}
	return out, nil
}

// WatchSnapshot reads the tab in front as snapshot does, with its
// default budget, for a watch's event, its refs made for lease generation
// gen. A read that straddles a navigation is no answer.
func (t *Tools) WatchSnapshot(ctx context.Context, s sessions.Session, gen uint64) (string, error) {
	release, ok := t.watchSlot()
	if !ok {
		return "", sessions.ErrSourceBusy
	}
	defer release()
	// The refs go where act finds them, for gen: a later generation (a
	// person had the browser since) drops them, as every call does.
	st := t.state(s.ID, gen)
	c, done, err := t.probeCall(ctx, s, st, gen)
	if err != nil {
		return "", err
	}
	defer done()
	p, moved, err := c.readDoc(ctx)
	if err != nil {
		return "", busy(err)
	}
	if moved {
		return "", errTargetMoved
	}
	st.refs.dropStale(c.tgt.ID, p.live...)
	body, marker := c.render(p, DefaultMaxChars)
	out := fence.WrapPage("page snapshot", fence.Page{
		URL:     capText(collapse(p.url), maxHeader),
		Title:   capText(collapse(p.title), maxHeader),
		Format:  "outline",
		Content: body,
	})
	if marker != "" {
		out += "\n" + marker
	}
	return out, nil
}
