package vault

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
)

// Lookup resolves a host name to its addresses.
type Lookup func(ctx context.Context, host string) ([]netip.Addr, error)

// DialFunc connects to one address.
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

func systemLookup(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// CheckURL checks a vault URL before it is saved or used: https://, or
// plain http:// for a vault on this machine or its network (checked
// again, on the addresses, when connecting); a host; no user name or
// password, query or fragment. Its errors never echo the URL.
func CheckURL(raw string) (*url.URL, error) {
	if len(raw) > 2048 {
		return nil, errors.New("the vault URL is longer than 2048 bytes")
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	switch {
	case err != nil:
		return nil, errors.New("the vault URL isn't a URL")
	case u.Scheme != "https" && u.Scheme != "http":
		return nil, errors.New("the vault URL must start with https://")
	case u.User != nil:
		return nil, errors.New("the vault URL can't hold a user name or password")
	case u.Hostname() == "" || u.Opaque != "":
		return nil, errors.New("the vault URL has no host")
	case u.RawQuery != "" || u.Fragment != "" || u.ForceQuery:
		return nil, errors.New("the vault URL can't have a query or a fragment")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	return u, nil
}

// errAddress is an address the vault may not be reached at. Its words
// never hold the URL.
var errAddress = errors.New("the vault's address isn't allowed")

var cgnat = netip.MustParsePrefix("100.64.0.0/10") // Tailscale

// private is what a plain http:// vault may be at: loopback, RFC 1918,
// fc00::/7 and 100.64.0.0/10, the ranges of the handoff page's
// "private" (internal/handoff/web.go).
func private(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsLoopback() || a.IsPrivate() || cgnat.Contains(a)
}

// forbidden is what no vault is at, over either scheme: unspecified,
// link-local (a VPS's metadata endpoint), multicast and broadcast.
func forbidden(a netip.Addr) bool {
	a = a.Unmap()
	return !a.IsValid() || a.IsUnspecified() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() ||
		a.IsInterfaceLocalMulticast() || a.IsMulticast() || a == netip.AddrFrom4([4]byte{255, 255, 255, 255})
}

// resolve returns a host's addresses, every one checked: one refused
// address refuses them all, so a name can't mix a private address with a
// public one to pass a plain http:// vault off as local.
func resolve(ctx context.Context, lookup Lookup, host string, plain bool) ([]netip.Addr, error) {
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	var addrs []netip.Addr
	if a, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{a}
	} else {
		if addrs, err = lookup(ctx, host); err != nil {
			return nil, fmt.Errorf("looking up the vault's host: %w", err)
		}
		if len(addrs) == 0 {
			return nil, errors.New("looking up the vault's host: no addresses")
		}
	}
	for _, a := range addrs {
		if forbidden(a) {
			return nil, fmt.Errorf("%w: link-local, multicast, broadcast and unspecified addresses never are", errAddress)
		}
		if plain && !private(a) {
			return nil, fmt.Errorf("%w: a plain http:// vault must be on this machine, its network or a Tailscale address; use https://", errAddress)
		}
	}
	return addrs, nil
}

// pinnedDial resolves the host once per connection, checks every address,
// and dials only the addresses it checked: a name can't resolve to one
// address for the check and another for the connection.
func pinnedDial(lookup Lookup, dial DialFunc, plain bool) DialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		addrs, err := resolve(ctx, lookup, host, plain)
		if err != nil {
			return nil, err
		}
		var last error
		for _, a := range addrs {
			c, err := dial(ctx, network, net.JoinHostPort(a.Unmap().String(), port))
			if err == nil {
				return c, nil
			}
			last = err
			if ctx.Err() != nil {
				break
			}
		}
		return nil, last
	}
}
