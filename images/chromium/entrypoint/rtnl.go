package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"syscall"
)

// A minimal rtnetlink client (rtnetlink(7)), just enough to bring up the
// network inside Chromium's namespace (netns.go): a link up, a veth pair
// (veth(4)), an IPv4 address, and IPv6 address generation off. It needs
// CAP_NET_ADMIN in the user namespace that owns the network namespace.

// Attribute and value numbers from <linux/if_link.h>, <linux/veth.h> and
// <linux/if_addr.h> that the syscall package lacks.
const (
	iflaInfoKind         = 1  // IFLA_INFO_KIND, in IFLA_LINKINFO
	iflaInfoData         = 2  // IFLA_INFO_DATA, in IFLA_LINKINFO
	vethInfoPeer         = 1  // VETH_INFO_PEER, in IFLA_INFO_DATA
	iflaAFSpec           = 26 // IFLA_AF_SPEC
	iflaInet6AddrGenMode = 8  // IFLA_INET6_ADDR_GEN_MODE, in IFLA_AF_SPEC's AF_INET6
	in6AddrGenModeNone   = 1  // IN6_ADDR_GEN_MODE_NONE: no link-local or SLAAC address
	nlaFNested           = 0x8000
)

type rtnl struct {
	fd  int
	seq uint32
}

func openRtnl() (*rtnl, error) {
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, syscall.NETLINK_ROUTE)
	if err != nil {
		return nil, fmt.Errorf("rtnetlink socket: %w", err)
	}
	if err := syscall.Bind(fd, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("rtnetlink bind: %w", err)
	}
	return &rtnl{fd: fd}, nil
}

func (r *rtnl) close() { _ = syscall.Close(r.fd) }

// do sends one request and waits for the kernel's acknowledgement.
func (r *rtnl) do(typ, flags uint16, body []byte) error {
	r.seq++
	if err := syscall.Sendto(r.fd, nlMessage(typ, flags|syscall.NLM_F_REQUEST|syscall.NLM_F_ACK, r.seq, body), 0,
		&syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
		return err
	}
	buf := make([]byte, 1<<16)
	for {
		n, from, err := syscall.Recvfrom(r.fd, buf, 0)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		// Only the kernel's replies (port 0) count.
		if sa, ok := from.(*syscall.SockaddrNetlink); !ok || sa.Pid != 0 {
			continue
		}
		done, err := nlAck(buf[:n], r.seq)
		if done {
			return err
		}
	}
}

// nlAck reads the acknowledgement for seq from a batch of replies: done
// once it is there, with the kernel's error.
func nlAck(b []byte, seq uint32) (done bool, err error) {
	msgs, err := syscall.ParseNetlinkMessage(b)
	if err != nil {
		return true, err
	}
	for _, m := range msgs {
		if m.Header.Seq != seq || m.Header.Type != syscall.NLMSG_ERROR {
			continue
		}
		if len(m.Data) < 4 {
			return true, errors.New("rtnetlink: short error message")
		}
		switch code := int32(binary.NativeEndian.Uint32(m.Data[:4])); { //nolint:gosec // the kernel's errno, negated
		case code < 0:
			return true, syscall.Errno(-code) //nolint:gosec // a negated errno, small and positive
		case code > 0:
			return true, fmt.Errorf("rtnetlink: unexpected error code %d", code)
		}
		return true, nil
	}
	return false, nil
}

func nlMessage(typ, flags uint16, seq uint32, body []byte) []byte {
	b := make([]byte, syscall.NLMSG_HDRLEN, syscall.NLMSG_HDRLEN+len(body))
	binary.NativeEndian.PutUint32(b[0:], uint32(syscall.NLMSG_HDRLEN+len(body))) //nolint:gosec // a few hundred bytes
	binary.NativeEndian.PutUint16(b[4:], typ)
	binary.NativeEndian.PutUint16(b[6:], flags)
	binary.NativeEndian.PutUint32(b[8:], seq)
	return append(b, body...)
}

// rtattr is one attribute, padded to 4 bytes.
func rtattr(typ uint16, data []byte) []byte {
	n := syscall.SizeofRtAttr + len(data)
	b := make([]byte, (n+syscall.RTA_ALIGNTO-1)&^(syscall.RTA_ALIGNTO-1))
	binary.NativeEndian.PutUint16(b[0:], uint16(n)) //nolint:gosec // a few hundred bytes
	binary.NativeEndian.PutUint16(b[2:], typ)
	copy(b[syscall.SizeofRtAttr:], data)
	return b
}

func ifinfomsg(index int32, flags, change uint32) []byte {
	b := make([]byte, syscall.SizeofIfInfomsg)
	binary.NativeEndian.PutUint32(b[4:], uint32(index)) //nolint:gosec // an interface index
	binary.NativeEndian.PutUint32(b[8:], flags)
	binary.NativeEndian.PutUint32(b[12:], change)
	return b
}

func cstring(s string) []byte { return append([]byte(s), 0) }

// addVeth creates the veth pair name and peer, both in this namespace.
func (r *rtnl) addVeth(name, peer string) error {
	if err := r.do(syscall.RTM_NEWLINK, syscall.NLM_F_CREATE|syscall.NLM_F_EXCL, vethBody(name, peer)); err != nil {
		return fmt.Errorf("create veth %s/%s: %w", name, peer, err)
	}
	return nil
}

// vethBody is RTM_NEWLINK's body for a veth pair. VETH_INFO_PEER isn't
// marked nested: the kernel's policy has it as an ifinfomsg followed by
// attributes, not as a nested attribute.
func vethBody(name, peer string) []byte {
	peerMsg := append(ifinfomsg(0, 0, 0), rtattr(syscall.IFLA_IFNAME, cstring(peer))...)
	info := append(rtattr(iflaInfoKind, []byte("veth")),
		rtattr(iflaInfoData|nlaFNested, rtattr(vethInfoPeer, peerMsg))...)
	body := append(ifinfomsg(0, 0, 0), rtattr(syscall.IFLA_IFNAME, cstring(name))...)
	return append(body, rtattr(syscall.IFLA_LINKINFO|nlaFNested, info)...)
}

// setUp brings the link up.
func (r *rtnl) setUp(index int) error {
	if err := r.do(syscall.RTM_NEWLINK, 0, ifinfomsg(int32(index), syscall.IFF_UP, syscall.IFF_UP)); err != nil { //nolint:gosec // an interface index
		return fmt.Errorf("bring link %d up: %w", index, err)
	}
	return nil
}

// noIPv6Addresses turns IPv6 address generation off on the link, before
// it comes up: no link-local address, so no duplicate address detection
// that would end, a second later, in an address Chromium takes for a
// network change. Without IPv6 in the kernel (ipv6.disable=1) there is
// nothing to turn off.
func (r *rtnl) noIPv6Addresses(index int) error {
	af := rtattr(syscall.AF_INET6|nlaFNested, rtattr(iflaInet6AddrGenMode, []byte{in6AddrGenModeNone}))
	body := append(ifinfomsg(int32(index), 0, 0), rtattr(iflaAFSpec|nlaFNested, af)...) //nolint:gosec // an interface index
	err := r.do(syscall.RTM_NEWLINK, 0, body)
	if err != nil && !errors.Is(err, syscall.EAFNOSUPPORT) {
		return fmt.Errorf("turn IPv6 address generation off on link %d: %w", index, err)
	}
	return nil
}

// addIPv4 gives the link an IPv4 address; the kernel adds the route to
// its subnet, and no other.
func (r *rtnl) addIPv4(index int, p netip.Prefix) error {
	if !p.Addr().Is4() {
		return fmt.Errorf("%s isn't IPv4", p)
	}
	ip := p.Addr().As4()
	msg := make([]byte, syscall.SizeofIfAddrmsg)
	msg[0] = syscall.AF_INET
	msg[1] = byte(p.Bits())                               //nolint:gosec // 0 to 32 for IPv4
	binary.NativeEndian.PutUint32(msg[4:], uint32(index)) //nolint:gosec // an interface index
	body := append(msg, rtattr(syscall.IFA_LOCAL, ip[:])...)
	body = append(body, rtattr(syscall.IFA_ADDRESS, ip[:])...)
	if err := r.do(syscall.RTM_NEWADDR, syscall.NLM_F_CREATE|syscall.NLM_F_EXCL, body); err != nil {
		return fmt.Errorf("add %s to link %d: %w", p, index, err)
	}
	return nil
}
