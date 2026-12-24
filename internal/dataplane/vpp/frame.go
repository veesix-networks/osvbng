// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"encoding/binary"
	"fmt"
	"net"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
)

// puntProtocolToCPRi maps the plugin's dense enum to the contract enum.
// This is the only place the two numbering schemes meet, deliberately:
// see up/vpp/plugins/bng_punt/docs/API.md for the table. ARP and IPv6 ND
// appear in neither, by design.
var puntProtocolToCPRi = map[uint8]cpriv1.Protocol{
	protoDHCPv4:         cpriv1.Protocol_PROTOCOL_DHCPV4,
	protoDHCPv6:         cpriv1.Protocol_PROTOCOL_DHCPV6,
	protoPPPoEDiscovery: cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY,
	protoPPPoESession:   cpriv1.Protocol_PROTOCOL_PPPOE_SESSION,
	protoL2TP:           cpriv1.Protocol_PROTOCOL_L2TP,
	protoL2GWTrigger:    cpriv1.Protocol_PROTOCOL_TRIGGER,
	protoPPP:            cpriv1.Protocol_PROTOCOL_PPP,
	protoNDRS:           cpriv1.Protocol_PROTOCOL_ND_RS,
}

// puntClassToCPRi maps the plugin's class to the contract's (v0.20, ADR
// 0099). A value this driver does not know is continuing, the class of
// a message nobody could read: neither first nor last to be dropped.
func puntClassToCPRi(class uint8) cpriv1.PuntClass {
	switch class {
	case puntClassNew:
		return cpriv1.PuntClass_PUNT_CLASS_NEW
	case puntClassEnding:
		return cpriv1.PuntClass_PUNT_CLASS_ENDING
	default:
		return cpriv1.PuntClass_PUNT_CLASS_CONTINUING
	}
}

const (
	etherTypeVLAN  = 0x8100
	etherTypeQinQ  = 0x88a8
	etherTypeQinQ2 = 0x9100
	etherTypeQinQ3 = 0x9200
)

// arrivalTags reads the arrival VLANs from the frame itself, outermost
// first and at most two, each with the TPID it carried. The plugin
// deliberately does not put them in the descriptor: the frame starts at
// its Ethernet header with tags intact, so reading them here means the
// metadata cannot disagree with the bytes.
func arrivalTags(frame []byte) []*cpriv1.ArrivalTag {
	var tags []*cpriv1.ArrivalTag
	for off := 12; len(tags) < 2 && len(frame) >= off+4; off += 4 {
		et := binary.BigEndian.Uint16(frame[off : off+2])
		if !isVLANEtherType(et) {
			break
		}
		tags = append(tags, &cpriv1.ArrivalTag{Vid: uint32(binary.BigEndian.Uint16(frame[off+2:off+4]) & 0x0fff), Tpid: uint32(et)})
	}
	return tags
}

// vlanTags is arrivalTags in the VlanArrival's two fields, zero where
// the frame carries no such tag.
func vlanTags(frame []byte) (outer, inner uint32) {
	tags := arrivalTags(frame)
	if len(tags) > 0 {
		outer = tags[0].GetVid()
	}
	if len(tags) > 1 {
		inner = tags[1].GetVid()
	}
	return outer, inner
}

// arrivalParent is the parent a subscriber's frame arrived on as this
// UP reported it, the name a group's logical ports list: a port, or a
// VXLAN terminator (design/vxlan.md "Arrival"). "" for an arrival that
// is no subscriber's (a core interface's) or none at all.
func arrivalParent(ref *cpriv1.CircuitRef) string {
	if vlan := ref.GetVlan(); vlan != nil {
		return vlan.GetPort()
	}
	return ref.GetHandover().GetVxlanTerminator()
}

// arrivalVids is the outer and inner tag of the arrival a frame
// carries, false when it carries neither shape this UP reports.
func arrivalVids(ref *cpriv1.CircuitRef) (outer, inner uint16, ok bool) {
	if vlan := ref.GetVlan(); vlan != nil {
		return uint16(vlan.GetOuterVlan()), uint16(vlan.GetInnerVlan()), true
	}
	h := ref.GetHandover()
	if h == nil {
		return 0, 0, false
	}
	if tags := h.GetTags(); len(tags) > 0 {
		outer = uint16(tags[0].GetVid())
		if len(tags) > 1 {
			inner = uint16(tags[1].GetVid())
		}
	}
	return outer, inner, true
}

func isVLANEtherType(et uint16) bool {
	return et == etherTypeVLAN || et == etherTypeQinQ || et == etherTypeQinQ2 || et == etherTypeQinQ3
}

// toUpFrame builds the contract frame from the registry's view of the
// handle. The port name is DataplanePort.name ("access0"), never a VPP
// interface name and never the index: indices are node-local
// (CLAUDE.md rule 5). ac_id rides along when the handle is a circuit
// this driver programmed, so established-circuit punts arrive
// pre-correlated and only trigger punts make the CP classify by
// port and VLANs. The payload is copied because the source is a ring
// slot the plugin reuses as soon as the tail advances.
func toUpFrame(d puntDesc, frame []byte, circuits *circuitRegistry) (*cpriv1.UpFrame, error) {
	protocol, ok := puntProtocolToCPRi[d.Protocol]
	if !ok {
		return nil, fmt.Errorf("unknown punt protocol %d", d.Protocol)
	}
	// An arrival inside a tunnel names a bng_l2tp object by a handle
	// (shm version 3) and is resolved by l2tpUpFrame before this; one
	// that reaches here is refused rather than read as an Ethernet
	// frame (rule 5; design/l2tp.md, "The driver").
	if d.Kind != puntKindInterface {
		return nil, fmt.Errorf("punt for an object this driver does not hold: kind %d handle %d",
			d.Kind, d.Handle)
	}

	// A frame received on a core interface is a server's control packet
	// redirected under CoreInterface.punt_protocols (ADR 0039 point 2,
	// TR-459 R-55): the arrival names the entity id, never the index,
	// and carries no circuit. Checked before the port lookup because an
	// untagged uplink IS its port.
	if ci, ok := circuits.coreIfByIndex(d.SwIfIndex); ok {
		payload := make([]byte, len(frame))
		copy(payload, frame)
		return &cpriv1.UpFrame{
			Circuit:  &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_CoreInterface{CoreInterface: ci.ID}},
			Protocol: protocol,
			Payload:  payload,
			RxNs:     d.Timestamp,
		}, nil
	}

	port, ok := circuits.PortName(d.SwIfIndex)
	if !ok {
		// A guess here would put a subscriber on the wrong circuit, and
		// an empty port would strand a trigger punt that has no AC yet.
		return nil, fmt.Errorf("no port name for sw_if_index %d", d.SwIfIndex)
	}
	acID, _ := circuits.ACID(d.SwIfIndex)
	// bng_l2gw punts a trigger on its parent, not on a circuit's
	// sub-interface: the circuit is the armed L2GW circuit whose S-VLANs
	// hold the frame's outer tag, and a trigger that resolves to none is
	// dropped (rule 5: never sent with a guessed or empty identity;
	// L2GW-17).
	if protocol == cpriv1.Protocol_PROTOCOL_TRIGGER {
		outer, _ := vlanTags(frame)
		id, ok := circuits.l2gwCircuitAt(port, uint16(outer))
		if !ok {
			return nil, fmt.Errorf("l2gw trigger on %s S-VLAN %d: no armed circuit holds it", port, outer)
		}
		acID = id
	}

	payload := make([]byte, len(frame))
	copy(payload, frame)

	// A frame inside a VXLAN terminator arrives as the composed arrival
	// naming the terminator, never as a port (design/vxlan.md
	// "Arrival"): the CP classifies an unmatched frame by its parent,
	// and a port arrival with a terminator's name would be a port no
	// member holds. The frame is the decapsulated one, so its tags are
	// the inner frame's.
	if circuits.isTerminator(port) {
		return &cpriv1.UpFrame{
			Circuit: &cpriv1.CircuitRef{
				AcId: acID,
				Arrival: &cpriv1.CircuitRef_Handover{Handover: &cpriv1.HandoverArrival{
					Parent: &cpriv1.HandoverArrival_VxlanTerminator{VxlanTerminator: port},
					Tags:   arrivalTags(frame),
				}},
			},
			Protocol: protocol,
			Payload:  payload,
			RxNs:     d.Timestamp,
		}, nil
	}

	// A port's arrival is the VlanArrival, which says the same as a
	// HandoverArrival with a port parent and stays until the v1.0
	// freeze (cpri.proto CircuitRef); a pseudowire's lands with it.
	outer, inner := vlanTags(frame)
	return &cpriv1.UpFrame{
		Circuit: &cpriv1.CircuitRef{
			AcId: acID,
			Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{
				Port:      port,
				OuterVlan: outer,
				InnerVlan: inner,
			}},
		},
		Protocol: protocol,
		Payload:  payload,
		RxNs:     d.Timestamp,
	}, nil
}

// buildEthernet materializes the L2 header for a CP-injected payload:
// dst from the client MAC (or broadcast when the IP destination is
// broadcast, the standard IP-to-L2 mapping), src from the circuit's
// local identity, the tags from the circuit encapsulation, tpid the
// outer one's type, the ethertype from CpFrame.protocol: a PPPoE payload
// starts at the PPPoE header and is 0x8863 or 0x8864 (rfc2516 section
// 4), anything else is an IP header typed by its version nibble. This is
// the other half of the L2-ignorant CP: L2 exists only below the driver
// boundary.
func buildEthernet(protocol cpriv1.Protocol, clientMAC string, srcMAC net.HardwareAddr,
	tpid, outer, inner uint16, payload []byte) ([]byte, error) {
	var etherType uint16
	var dst net.HardwareAddr
	switch protocol {
	case cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, cpriv1.Protocol_PROTOCOL_PPPOE_SESSION:
		// VER, TYPE, CODE, SESSION_ID and LENGTH: six octets before any
		// payload (rfc2516 section 4).
		if len(payload) < 6 {
			return nil, fmt.Errorf("inject pppoe payload too short: %d bytes", len(payload))
		}
		etherType = 0x8863
		if protocol == cpriv1.Protocol_PROTOCOL_PPPOE_SESSION {
			etherType = 0x8864
		}
	default:
		if len(payload) < 20 {
			return nil, fmt.Errorf("inject payload too short: %d bytes", len(payload))
		}
		switch payload[0] >> 4 {
		case 4:
			etherType = 0x0800
			if payload[16] == 0xff && payload[17] == 0xff &&
				payload[18] == 0xff && payload[19] == 0xff {
				dst = net.HardwareAddr{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
			}
		case 6:
			if len(payload) < 40 {
				return nil, fmt.Errorf("inject payload too short for ipv6: %d bytes", len(payload))
			}
			etherType = 0x86dd
			// rfc2464 7: an IPv6 multicast destination goes to the
			// Ethernet multicast address 33:33 followed by the last four
			// octets of the address (ff02::1:2 for a DHCPv6 relay's
			// frame toward the link, all-nodes for an injected RA).
			if payload[24] == 0xff {
				dst = net.HardwareAddr{0x33, 0x33, payload[36], payload[37], payload[38], payload[39]}
			}
		default:
			return nil, fmt.Errorf("inject payload is not IPv4 or IPv6")
		}
	}

	if dst == nil {
		mac, err := net.ParseMAC(clientMAC)
		if err != nil {
			return nil, fmt.Errorf("client mac %q: %w", clientMAC, err)
		}
		dst = mac
	}

	frame := make([]byte, 0, 22+len(payload))
	frame = append(frame, dst...)
	frame = append(frame, srcMAC...)
	if outer != 0 {
		frame = append(frame, byte(tpid>>8), byte(tpid), byte(outer>>8), byte(outer))
	}
	if inner != 0 {
		frame = append(frame, 0x81, 0x00, byte(inner>>8), byte(inner))
	}
	frame = append(frame, byte(etherType>>8), byte(etherType))
	return append(frame, payload...), nil
}
