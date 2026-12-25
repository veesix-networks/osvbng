// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package nosaic

import (
	"encoding/binary"
	"net/netip"
	"slices"
)

// The subscriber's ARP for its gateway is answered here, on the user
// plane, and never rides the CPRi (cpri.proto, Protocol: "ARP and IPv6
// ND are answered by the UP"). On a VPP user plane the dataplane's own
// plugin answers. A switch chip cannot generate a reply, so the chip
// traps the request and this is the UP-local responder: the agent's slow
// path doing what the dataplane has no offload for.
//
// It answers only for a gateway of the circuit the request arrived on.
// A request for any other address is dropped: whether a BNG answers for
// other subscribers' addresses (proxy ARP between subscribers) is an
// operator's choice this driver does not make (rule 8).

// gateways is the addresses a circuit's subscribers may resolve: those
// of the core interface the circuit borrows its address from, and those
// of every resilience group that lists the circuit's port.
func (d *Driver) gateways(c *circuit) []netip.Addr {
	out := append([]netip.Addr(nil), d.coreIfs[c.gateway]...)
	for _, g := range d.srgs {
		if !slices.Contains(g.GetLogicalPorts(), c.port) {
			continue
		}
		for _, s := range g.GetGatewayIpv4Addresses() {
			if a, err := netip.ParseAddr(s); err == nil {
				out = append(out, a)
			}
		}
	}
	return out
}

// arpReply is the frame that answers an ARP request trapped on a port,
// nil when this UP is not the address asked for. arp indexes the ARP
// packet, past the EtherType. It follows rfc826, "Packet Reception".
func (d *Driver) arpReply(role string, outer, inner uint16, frame []byte, arp int) []byte {
	p := frame[arp:]
	// ?Do I have the hardware type in ar$hrd? ?Do I speak the protocol
	// in ar$pro? Ethernet and IPv4, with their lengths.
	if len(p) < 28 || binary.BigEndian.Uint16(p[0:]) != 1 || binary.BigEndian.Uint16(p[2:]) != 0x0800 ||
		p[4] != 6 || p[5] != 4 {
		return nil
	}
	target, _ := netip.AddrFromSlice(p[24:28])

	d.held.Lock()
	var c *circuit
	for _, cand := range d.circuits {
		if cand.port == role && cand.outer == outer && (cand.innerAny || cand.inner == inner) {
			c = cand
			break
		}
	}
	mac := d.portMAC[role]
	var mine bool
	if c != nil {
		mine = slices.Contains(d.gateways(c), target)
	}
	d.held.Unlock()

	// ?Am I the target protocol address? This UP keeps no translation
	// table of its own to merge the sender into: a subscriber's MAC is
	// the one its session carries, from DHCP.
	if !mine || mac == nil {
		return nil
	}
	// ?Is the opcode ares_op$REQUEST?
	if binary.BigEndian.Uint16(p[6:]) != 1 {
		return nil
	}

	// Swap hardware and protocol fields, putting the local hardware and
	// protocol addresses in the sender fields; set ar$op to REPLY; send
	// to the (new) target hardware address on the same hardware, which
	// here is the same port and the same two tags.
	out := make([]byte, 0, 64)
	out = append(out, p[8:14]...) // the requester
	out = append(out, mac...)
	for _, vid := range []uint16{outer, inner} {
		if vid != 0 {
			out = append(out, 0x81, 0x00, byte(vid>>8), byte(vid))
		}
	}
	out = append(out, 0x08, 0x06)
	out = append(out, p[0:6]...) // ar$hrd, ar$pro, ar$hln, ar$pln
	out = append(out, 0, 2)      // ares_op$REPLY
	out = append(out, mac...)    // ar$sha: this port
	out = append(out, p[24:28]...)
	out = append(out, p[8:14]...)  // ar$tha: the requester
	out = append(out, p[14:18]...) // ar$tpa: its address
	for len(out) < 60 {
		out = append(out, 0)
	}
	return out
}
