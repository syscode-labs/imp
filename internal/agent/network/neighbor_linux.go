//go:build linux

package network

import (
	"bytes"
	"encoding/binary"
	"net/netip"
	"strings"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// GuestNeighborRequest recognizes Ethernet/IPv4 address resolution from
// an Imp TAP. It neither answers ARP nor forwards the triggering packet.
func GuestNeighborRequest(frame []byte, from unix.Sockaddr) (NeighborRequest, bool) {
	return neighborRequest(frame, from, netlink.LinkByIndex)
}

func neighborRequest(frame []byte, from unix.Sockaddr, lookup func(int) (netlink.Link, error)) (NeighborRequest, bool) {
	src, ok := from.(*unix.SockaddrLinklayer)
	if !ok || src.Pkttype != unix.PACKET_BROADCAST || src.Ifindex <= 0 || len(frame) < 42 ||
		binary.BigEndian.Uint16(frame[12:14]) != unix.ETH_P_ARP {
		return NeighborRequest{}, false
	}
	// RFC 826: Ethernet, IPv4, six and four byte addresses, request.
	arp := frame[14:]
	if !bytes.Equal(frame[:6], []byte{255, 255, 255, 255, 255, 255}) ||
		!bytes.Equal(arp[:8], []byte{0, 1, 8, 0, 6, 4, 0, 1}) ||
		!bytes.Equal(frame[6:12], arp[8:14]) || frame[6]&1 != 0 {
		return NeighborRequest{}, false
	}
	sender := netip.AddrFrom4([4]byte(arp[14:18]))
	target := netip.AddrFrom4([4]byte(arp[24:28]))
	// Ignore probes and announcements. Only consult netlink for real requests.
	if !sender.IsGlobalUnicast() || !target.IsGlobalUnicast() || sender == target {
		return NeighborRequest{}, false
	}
	tap, err := lookup(src.Ifindex)
	if err != nil || tap.Type() != "tuntap" || !strings.HasPrefix(tap.Attrs().Name, "imptap-") || tap.Attrs().MasterIndex <= 0 {
		return NeighborRequest{}, false
	}
	bridge, err := lookup(tap.Attrs().MasterIndex)
	if err != nil || bridge.Type() != "bridge" || !strings.HasPrefix(bridge.Attrs().Name, "impbr-") {
		return NeighborRequest{}, false
	}
	return NeighborRequest{Bridge: bridge.Attrs().Name, Target: target.String()}, true
}
