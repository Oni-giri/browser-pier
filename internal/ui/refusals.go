package ui

import (
	"context"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// Bounds of the refusals the Activity panel shows, so a page refused
// hundreds of times can't push the agent's entries out of sight.
const (
	maxRefusalRows = 5  // local-network addresses, the most recent
	maxPageName    = 60 // characters of a page's name
)

// The context line under a local refusal, the first that applies.
const (
	refusalViaProxy = "This profile uses a proxy: local addresses would be reached from the proxy's network, not yours."
	refusalRestart  = "Local network access is on for this profile; restart the browser to apply it."
	refusalSetting  = "This profile doesn't allow the local network (Edit settings → Let pages reach the local network; applies at the next start)."
)

// refusalRow is a local-network address the browser was refused, as the
// Activity panel shows it.
type refusalRow struct {
	At    time.Time // the last refusal
	IP    string
	Name  string // the last name that resolved to it, cleaned by pageName; "" if none
	Ports string // "80, 443"
	Many  bool   // more than one port
	Count int64
	Note  string // the context line
}

// refusalsView is what the Activity panel shows of the running browser's
// refusals: the most recent local addresses, how many more there were,
// and the always-blocked ones as a count.
type refusalsView struct {
	Rows       []refusalRow
	More       int
	Always     int
	AlwaysLast string
}

// Any is set when there is something to show.
func (v refusalsView) Any() bool { return len(v.Rows) > 0 || v.More > 0 || v.Always > 0 }

// activityRow is a row of the Activity panel: an agent log entry, or a
// refusal, merged by time at render. A refusal is never an entry of the
// log, so it can't push one out, and the log keeps its rule of no page
// content.
type activityRow struct {
	Entry   sessions.Activity
	Refusal *refusalRow
}

// Rows are the current run's entries and the local refusals, the most
// recent first.
func (d profilePageData) Rows() []activityRow {
	out := make([]activityRow, 0, len(d.Log)+len(d.Refusals.Rows))
	log, refused := d.Log, d.Refusals.Rows
	for len(log) > 0 || len(refused) > 0 {
		if len(refused) == 0 || len(log) > 0 && !refused[0].At.After(log[0].At) {
			out = append(out, activityRow{Entry: log[0]})
			log = log[1:]
			continue
		}
		out = append(out, activityRow{Refusal: &refused[0]})
		refused = refused[1:]
	}
	return out
}

// loadRefusals reads the running browser's refusals for the Activity
// panel, on the profile page and its refresh only. Without an answer in
// time, the panel shows the log alone.
func (u *UI) loadRefusals(ctx context.Context, d *profilePageData) {
	if !d.Live() {
		return
	}
	if r, ok := u.m.Refusals(ctx, d.Name); ok {
		d.Refusals = refusalsFor(r, d.LocalNetwork)
	}
}

// refusalsFor is what the panel shows of r, for a profile whose setting
// is localNetwork now. Everything in r came from the browser's container,
// so it is checked again here.
func refusalsFor(r sessions.Refusals, localNetwork bool) refusalsView {
	note := refusalSetting
	switch {
	case r.Upstream:
		note = refusalViaProxy
	case !r.LocalNetwork && localNetwork:
		note = refusalRestart
	}
	var rows []refusalRow
	for _, e := range r.Local {
		ip, err := netip.ParseAddr(e.IP)
		if err != nil {
			continue
		}
		row := refusalRow{At: e.LastSeen, IP: plainAddr(ip), Name: pageName(e.Name), Count: max(e.Count, 1), Note: note}
		var ports []string
		for _, p := range slices.Compact(slices.Sorted(slices.Values(e.Ports))) {
			if p > 0 && p < 1<<16 && len(ports) < 3 {
				ports = append(ports, strconv.Itoa(p))
			}
		}
		row.Ports, row.Many = strings.Join(ports, ", "), len(ports) > 1
		rows = append(rows, row)
	}
	slices.SortStableFunc(rows, func(a, b refusalRow) int { return b.At.Compare(a.At) })
	v := refusalsView{Always: int(min(max(r.Always.Count, 0), 1<<31-1)), More: min(max(r.LocalEvicted, 0), 1<<31-1)}
	if len(rows) > maxRefusalRows {
		v.More += len(rows) - maxRefusalRows
		rows = rows[:maxRefusalRows]
	}
	v.Rows = rows
	if v.Always > 0 {
		v.AlwaysLast = pageName(r.Always.Last)
		if ip, err := netip.ParseAddr(r.Always.Last); err == nil {
			v.AlwaysLast = plainAddr(ip)
		}
	}
	return v
}

// plainAddr is ip as the admin is shown it: an IPv4 address in IPv6 as
// IPv4, and without a zone, which is free text after the "%".
func plainAddr(ip netip.Addr) string { return ip.WithZone("").Unmap().String() }

// pageName is a name a page chose, as the admin is shown it: printable
// ASCII as it came (punycode stays punycode, never decoded), anything
// else a "?" so an invisible or look-alike character can't pass for
// another name, and at most maxPageName characters. It is shown as text,
// never as a link.
func pageName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if b.Len() == maxPageName {
			break
		}
		if r <= ' ' || r > '~' {
			r = '?'
		}
		b.WriteRune(r)
	}
	return b.String()
}
