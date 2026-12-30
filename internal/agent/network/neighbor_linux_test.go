//go:build linux

package network

import (
	"testing"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func TestNeighborRequest(t *testing.T) {
	// Ethernet broadcast from a guest asking for another VM's IPv4 address.
	frame := []byte{
		255, 255, 255, 255, 255, 255, 2, 0, 0, 0, 0, 1, 8, 6,
		0, 1, 8, 0, 6, 4, 0, 1,
		2, 0, 0, 0, 0, 1, 192, 0, 2, 1,
		0, 0, 0, 0, 0, 0, 192, 0, 2, 2,
	}
	src := &unix.SockaddrLinklayer{Ifindex: 5, Pkttype: unix.PACKET_BROADCAST}
	bridge := &netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: BridgeName("demo/net"), Index: 4}}
	tap := &netlink.Tuntap{LinkAttrs: netlink.LinkAttrs{Name: TAPName("demo/caller"), Index: 5, MasterIndex: 4}}
	links := map[int]netlink.Link{5: tap, 4: bridge}
	lookup := func(i int) (netlink.Link, error) {
		if links[i] == nil {
			return nil, unix.ENODEV
		}
		return links[i], nil
	}
	want := NeighborRequest{Bridge: bridge.Name, Target: "192.0.2.2"}
	if hit, ok := neighborRequest(frame, src, lookup); !ok || hit != want {
		t.Fatalf("got %+v, %t", hit, ok)
	}
	reject := func(t *testing.T, b []byte, addr unix.Sockaddr) {
		t.Helper()
		if hit, ok := neighborRequest(b, addr, lookup); ok {
			t.Fatalf("unexpected wake %+v", hit)
		}
	}
	for n := range len(frame) {
		reject(t, frame[:n], src)
	}
	for name, edit := range map[string]func([]byte){
		"IPv6":           func(b []byte) { b[12], b[13] = 0x86, 0xdd },
		"unicast":        func(b []byte) { b[0] = 2 },
		"wrong hardware": func(b []byte) { b[15] = 2 },
		"wrong protocol": func(b []byte) { b[16] = 4 },
		"invalid length": func(b []byte) { b[19] = 16 },
		"reply":          func(b []byte) { b[21] = 2 },
		"wrong sender":   func(b []byte) { b[27] = 3 },
		"probe":          func(b []byte) { clear(b[28:32]) },
		"announcement":   func(b []byte) { b[41] = 1 },
		"multicast":      func(b []byte) { b[38] = 224 },
	} {
		t.Run(name, func(t *testing.T) {
			b := append([]byte(nil), frame...)
			edit(b)
			reject(t, b, src)
		})
	}
	reject(t, frame, nil)
	reject(t, frame, &unix.SockaddrLinklayer{Ifindex: 5, Pkttype: unix.PACKET_OUTGOING})
	reject(t, frame, &unix.SockaddrLinklayer{Ifindex: 19, Pkttype: unix.PACKET_BROADCAST})
	tap.MasterIndex = 0
	reject(t, frame, src)
	tap.MasterIndex = 4
	tap.Name = "eth0"
	reject(t, frame, src)
	tap.Name = TAPName("demo/caller")
	bridge.Name = "other"
	reject(t, frame, src)
}
