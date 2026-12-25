package pagetools

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Oni-giri/browser-pier/internal/cdp"
	"github.com/Oni-giri/browser-pier/internal/fence"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

const (
	maxDebugNetworkEntries = cdp.MaxNetworkEntries
	maxDebugNetworkChars   = 4000
	maxDebugNetworkMethod  = 16
	maxDebugNetworkError   = 64
)

// checkDebugAct enforces the API-mode and DevTools profile opt-in before
// act takes a lease, dials CDP or runs any step.
func (t *Tools) checkDebugAct(ctx context.Context, s sessions.Session) error {
	if s.Mode != profiles.ModeAPI {
		return &Error{Status: http.StatusConflict, Msg: "DevTools require API mode. Visual mode cannot attach to the page."}
	}
	if !t.devToolsEnabled(ctx, s.Profile) {
		return &Error{Status: http.StatusForbidden, Msg: "DevTools are disabled for this profile."}
	}
	return nil
}

// runAct runs act on an ordinary connection unless debug is requested, in
// which case it uses the same leased connection and active target with
// short-lived Network observation enabled while preserving many-tabs lines.
func (t *Tools) runAct(ctx context.Context, s sessions.Session, who Caller, debug bool, f func(c *call) (string, error)) (string, error) {
	if !debug {
		return t.run(ctx, s, who, f)
	}
	return t.runPage(ctx, s, who, cdp.WithNetwork(toolsAllowList), f)
}

func (c *call) startActNetwork(ctx context.Context) (*cdp.NetworkObserver, error) {
	if !c.t.devToolsEnabled(ctx, c.sess.Profile) {
		if sc := sessions.CallFrom(c.ctx); sc != nil {
			sc.Unrun()
		}
		return nil, &Error{Status: http.StatusForbidden, Msg: "DevTools are disabled for this profile."}
	}
	octx, cancel := context.WithTimeout(ctx, c.t.quick)
	obs, err := c.tgt.ObserveNetwork(octx, maxDebugNetworkEntries)
	cancel()
	if err != nil {
		return nil, c.timedOut(ctx, err)
	}
	return obs, nil
}

func (c *call) debugNetworkQuiet() (quiet, maxWait time.Duration) {
	if c.t.settle <= 0 {
		return 0, 0
	}
	return c.t.settle, 5 * c.t.settle
}

func (c *call) finishActNetwork(ctx context.Context, obs *cdp.NetworkObserver) (string, error) {
	if obs == nil {
		return "", nil
	}
	quiet, maxWait := c.debugNetworkQuiet()
	obs.WaitQuiet(ctx, quiet, maxWait)
	if c.lease.Ctx.Err() != nil || c.ctx.Err() != nil {
		obs.Cancel()
		return "", c.lease.Ctx.Err()
	}
	trace := obs.Stop(ctx)
	if c.lease.Ctx.Err() != nil || c.ctx.Err() != nil {
		return "", c.lease.Ctx.Err()
	}
	if !c.t.devToolsEnabled(ctx, c.sess.Profile) {
		return "### Network\nDevTools were disabled during the action; network timeline omitted.", nil
	}
	return "### Network\n" + formatNetworkTrace(trace, c.scrubProfile()), nil
}

func (c *call) finishActNetworkOnError(ctx context.Context, obs *cdp.NetworkObserver, stepErr, rawErr error, anyRan bool) error {
	if obs == nil {
		return stepErr
	}
	var pe *Error
	isError := errors.As(stepErr, &pe)
	// Never attach diagnostic output after revocation, human takeover,
	// handoff, hold, stop or caller cancellation.
	if c.lease.Ctx.Err() != nil || c.ctx.Err() != nil || !isError || pe.final || pe.Status == http.StatusUnauthorized {
		obs.Cancel()
		return stepErr
	}
	var trace cdp.NetworkTrace
	if errors.Is(rawErr, errUnresponsive) {
		trace = obs.Cancel()
	} else {
		if anyRan {
			quiet, maxWait := c.debugNetworkQuiet()
			obs.WaitQuiet(ctx, quiet, maxWait)
		}
		if c.lease.Ctx.Err() != nil || c.ctx.Err() != nil {
			obs.Cancel()
			return stepErr
		}
		trace = obs.Stop(ctx)
	}
	if c.lease.Ctx.Err() != nil || c.ctx.Err() != nil || !c.t.devToolsEnabled(ctx, c.sess.Profile) {
		return stepErr
	}
	return &Error{Status: pe.Status, Msg: pe.Msg + "\n### Network\n" + formatNetworkTrace(trace, c.scrubProfile())}
}

func formatNetworkTrace(trace cdp.NetworkTrace, scrub func(string) string) string {
	if scrub == nil {
		scrub = func(s string) string { return s }
	}
	var b strings.Builder
	omitted := trace.Dropped
	shown := 0
	used := 0
	const footerReserve = 120
	limit := maxDebugNetworkChars - footerReserve
	for i, e := range trace.Entries {
		if i >= maxDebugNetworkEntries {
			omitted += len(trace.Entries) - i
			break
		}
		line := formatNetworkLine(e, scrub)
		need := utf8.RuneCountInString(line)
		if shown > 0 {
			need++
		}
		if shown > 0 && used+need > limit {
			omitted += len(trace.Entries) - i
			break
		}
		if shown == 0 && need > limit {
			line = capText(line, limit)
			need = utf8.RuneCountInString(line)
		}
		if shown > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(line)
		used += need
		shown++
	}
	if shown == 0 {
		if trace.Skipped > 0 || trace.Partial {
			b.WriteString("No decodable requests observed.")
		} else {
			b.WriteString("No requests observed.")
		}
	}
	var notes []string
	if omitted > 0 {
		notes = append(notes, fmt.Sprintf("%d more requests omitted", omitted))
	}
	if trace.Skipped > 0 {
		notes = append(notes, fmt.Sprintf("%d oversized or unreadable events skipped", trace.Skipped))
	} else if trace.Partial && omitted == 0 {
		notes = append(notes, "timeline may be incomplete")
	}
	if len(notes) > 0 {
		b.WriteByte('\n')
		b.WriteString("... (" + strings.Join(notes, "; ") + ").")
	}
	return fence.Wrap("action network", b.String())
}

func formatNetworkLine(e cdp.NetworkEntry, scrub func(string) string) string {
	method := sanitizeDebugField(e.Method, scrub, maxDebugNetworkMethod)
	if method == "" {
		method = "UNKNOWN"
	}
	u := collapse(debugURL(e.URL, scrub))
	if u == "" {
		u = "(unknown)"
	}
	outcome := formatNetworkOutcome(e, scrub)
	return fmt.Sprintf("+%s %s %s %s -> %s", formatMS(e.Start), formatMS(e.Duration), method, u, outcome)
}

func formatNetworkOutcome(e cdp.NetworkEntry, scrub func(string) string) string {
	if e.Redirect {
		if e.Status > 0 {
			return fmt.Sprintf("HTTP %d redirect", e.Status)
		}
		return "redirect"
	}
	errText := sanitizeDebugField(e.ErrorText, scrub, maxDebugNetworkError)
	blocked := sanitizeDebugField(e.BlockedReason, scrub, maxDebugNetworkError)
	cors := sanitizeDebugField(e.CORSError, scrub, maxDebugNetworkError)
	if blocked != "" || cors != "" || e.Canceled || errText != "" || e.Failed {
		var reason string
		switch {
		case blocked != "" && errText != "":
			reason = fmt.Sprintf("blocked (%s: %s)", blocked, errText)
		case blocked != "":
			reason = fmt.Sprintf("blocked (%s)", blocked)
		case cors != "":
			reason = fmt.Sprintf("blocked (CORS: %s)", cors)
		case e.Canceled && errText != "":
			reason = fmt.Sprintf("canceled (%s)", errText)
		case e.Canceled:
			reason = "canceled"
		case strings.Contains(strings.ToUpper(errText), "BLOCKED"):
			reason = fmt.Sprintf("blocked (%s)", errText)
		case errText != "":
			reason = fmt.Sprintf("failed (%s)", errText)
		default:
			reason = "failed"
		}
		if e.Status > 0 {
			return fmt.Sprintf("HTTP %d, %s", e.Status, reason)
		}
		return reason
	}
	if e.Pending {
		if e.Status > 0 {
			return fmt.Sprintf("HTTP %d (pending)", e.Status)
		}
		return "pending"
	}
	if e.Status > 0 {
		return fmt.Sprintf("HTTP %d", e.Status)
	}
	return "finished (no status)"
}

func sanitizeDebugField(s string, scrub func(string) string, limit int) string {
	s = scrub(s)
	s = collapse(fence.StripInvisible(s))
	s = scrub(s)
	return capText(s, limit)
}

func formatMS(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	return fmt.Sprintf("%dms", d.Round(time.Millisecond)/time.Millisecond)
}
