package main

import (
	"encoding/binary"
	"errors"
	"syscall"
	"testing"
)

func TestRtattrPadding(t *testing.T) {
	a := rtattr(3, []byte("eth0\x00"))
	if len(a) != 12 || binary.NativeEndian.Uint16(a[0:]) != 9 || binary.NativeEndian.Uint16(a[2:]) != 3 || string(a[4:9]) != "eth0\x00" {
		t.Errorf("rtattr = %v", a)
	}
}

func TestNlMessage(t *testing.T) {
	m := nlMessage(syscall.RTM_NEWLINK, syscall.NLM_F_REQUEST, 7, ifinfomsg(5, syscall.IFF_UP, syscall.IFF_UP))
	msgs, err := syscall.ParseNetlinkMessage(m)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("ParseNetlinkMessage: %v %v", msgs, err)
	}
	h := msgs[0].Header
	if h.Type != syscall.RTM_NEWLINK || h.Seq != 7 || int(h.Len) != len(m) {
		t.Errorf("header = %+v", h)
	}
	d := msgs[0].Data
	if binary.NativeEndian.Uint32(d[4:]) != 5 || binary.NativeEndian.Uint32(d[8:]) != syscall.IFF_UP || binary.NativeEndian.Uint32(d[12:]) != syscall.IFF_UP {
		t.Errorf("ifinfomsg = %v", d)
	}
}

// attrs splits b into its attributes, by type with the nested flag kept.
func attrs(t *testing.T, b []byte) map[uint16][]byte {
	t.Helper()
	m := map[uint16][]byte{}
	for len(b) > 0 {
		if len(b) < 4 {
			t.Fatalf("attribute header cut short: %v", b)
		}
		n := int(binary.NativeEndian.Uint16(b[0:]))
		if n < 4 || n > len(b) {
			t.Fatalf("attribute length %d of %d", n, len(b))
		}
		m[binary.NativeEndian.Uint16(b[2:])] = b[4:n]
		b = b[min(len(b), (n+3)&^3):]
	}
	return m
}

// The veth pair's request, attribute by attribute, nested flags where the
// kernel's policy has nested attributes and nowhere else.
func TestVethBody(t *testing.T) {
	body := vethBody("eth0", "eth1")
	top := attrs(t, body[syscall.SizeofIfInfomsg:])
	if string(top[syscall.IFLA_IFNAME]) != "eth0\x00" {
		t.Errorf("IFLA_IFNAME = %q", top[syscall.IFLA_IFNAME])
	}
	info, ok := top[syscall.IFLA_LINKINFO|nlaFNested]
	if !ok {
		t.Fatalf("no nested IFLA_LINKINFO: %v", top)
	}
	li := attrs(t, info)
	if string(li[iflaInfoKind]) != "veth" {
		t.Errorf("IFLA_INFO_KIND = %q", li[iflaInfoKind])
	}
	data, ok := li[iflaInfoData|nlaFNested]
	if !ok {
		t.Fatalf("no nested IFLA_INFO_DATA: %v", li)
	}
	d := attrs(t, data)
	if _, ok := d[vethInfoPeer|nlaFNested]; ok {
		t.Error("VETH_INFO_PEER marked nested")
	}
	peer, ok := d[vethInfoPeer]
	if !ok || len(peer) < syscall.SizeofIfInfomsg {
		t.Fatalf("VETH_INFO_PEER = %v", d)
	}
	if name := attrs(t, peer[syscall.SizeofIfInfomsg:])[syscall.IFLA_IFNAME]; string(name) != "eth1\x00" {
		t.Errorf("peer IFLA_IFNAME = %q", name)
	}
}

func TestNlAck(t *testing.T) {
	errMsg := func(seq uint32, code int32) []byte {
		body := make([]byte, 4+syscall.NLMSG_HDRLEN)
		binary.NativeEndian.PutUint32(body, uint32(code))
		return nlMessage(syscall.NLMSG_ERROR, 0, seq, body)
	}
	if done, err := nlAck(errMsg(3, 0), 3); !done || err != nil {
		t.Errorf("ack: %v %v", done, err)
	}
	if done, err := nlAck(errMsg(3, -int32(syscall.EEXIST)), 3); !done || !errors.Is(err, syscall.EEXIST) {
		t.Errorf("EEXIST: %v %v", done, err)
	}
	if done, err := nlAck(errMsg(3, 17), 3); !done || err == nil {
		t.Errorf("a positive error code: %v %v", done, err)
	}
	if done, _ := nlAck(errMsg(2, 0), 3); done {
		t.Error("took another request's ack")
	}
	// The ack among other replies in one batch.
	batch := append(nlMessage(syscall.RTM_NEWLINK, 0, 3, ifinfomsg(1, 0, 0)), errMsg(3, -int32(syscall.EPERM))...)
	if done, err := nlAck(batch, 3); !done || !errors.Is(err, syscall.EPERM) {
		t.Errorf("batch: %v %v", done, err)
	}
	if done, err := nlAck(errMsg(3, 0)[:syscall.NLMSG_HDRLEN+2], 3); !done || err == nil {
		t.Errorf("a short error message: %v %v", done, err)
	}
}
