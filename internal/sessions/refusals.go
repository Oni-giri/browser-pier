package sessions

import (
	"context"
	"net/http"
	"time"
)

// refusalsWait is how long the profile page waits for a browser's
// refusals before it renders without them.
const refusalsWait = 500 * time.Millisecond

// Refusals are the connections a running browser's forwarder refused
// for the egress ranges this session (GET /proxy/refusals on its control
// socket). They are for the admin alone, and never written to the
// activity log: the addresses and names are the page's choice, and what
// would let them through is the admin's to decide. The forwarder holds
// them, so they last as long as the browser runs.
type Refusals struct {
	// LocalNetwork is whether the running browser lets pages reach the
	// local network (the profile's setting when it started); Upstream
	// whether it goes through an upstream proxy.
	LocalNetwork bool `json:"local_network"`
	Upstream     bool `json:"upstream"`
	// Local are the local-network addresses refused, the most recent
	// first, up to the forwarder's bound; LocalEvicted counts those it
	// had to forget.
	Local        []RefusedAddr `json:"entries"`
	LocalEvicted int           `json:"local_evicted"`
	// Always counts the refusals of addresses no profile may reach, and
	// names the last one.
	Always struct {
		Count int64  `json:"count"`
		Last  string `json:"last"`
	} `json:"always"`
}

// RefusedAddr is one local-network address refused. Name and Last are
// page-chosen text, as the browser's container gave them.
type RefusedAddr struct {
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
	Count     int64     `json:"count"`
	IP        string    `json:"ip"`
	Name      string    `json:"name"`
	Ports     []int     `json:"ports"`
}

// Refusals asks profile's running browser for its refusals. ok is false
// when it can't be read within refusalsWait: no browser, a busy one, or
// an image from before the refusals were kept (404). It holds no lock of
// the manager's, so a slow browser holds up only its own page.
func (m *Manager) Refusals(ctx context.Context, profile string) (r Refusals, ok bool) {
	ctx, cancel := context.WithTimeout(ctx, refusalsWait)
	defer cancel()
	if err := m.control(ctx, profile, http.MethodGet, "/proxy/refusals", nil, &r); err != nil {
		return Refusals{}, false
	}
	return r, true
}
