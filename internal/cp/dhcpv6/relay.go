// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package dhcpv6

import (
	"encoding/binary"
	"fmt"
	"net"
)

// The relay half of the codec (ADR 0040 points 8 to 10; design/
// dhcpv6-ipoe.md, "The codec's relay half"): the Relay-forward and
// Relay-reply levels a message travels in (rfc9915 9, 19), the options
// a relay adds at its own level (21.18, rfc4649, rfc4580, rfc6939) and
// the proxy's rewrite of a server's message. The frontend decides what
// each mode does with a chain; nothing here names a mode.

const (
	// HopCountLimit is HOP_COUNT_LIMIT (7.6): a Relay-forward whose
	// hop-count is at or above it is discarded by a relay (19.1.2).
	HopCountLimit = 8
	// RelayBudget is the largest UDP payload a Relay-forward of ours may
	// carry: the 1280 octet IPv6 minimum MTU (rfc8200 5) less the IPv6
	// and UDP headers. rfc6221 5.3.1 has a relay discard what would
	// exceed the outgoing MTU; the core's MTU is the UP's to know and
	// 1280 is what every link carries.
	RelayBudget = 1280 - ipv6HeaderLen - udpHeaderLen
)

// Relay is one level of a relay chain as received (9): the header
// fields, the relay options this design reads, the level's other
// options verbatim and the encapsulated message's bytes.
type Relay struct {
	Type        uint8 // TypeRelayForw or TypeRelayRepl
	HopCount    uint8
	LinkAddress net.IP
	PeerAddress net.IP
	// The relay options (21.18, rfc4649 3, rfc4580 2, rfc6939 4), nil
	// when absent. RemoteID keeps the enterprise number in its first
	// four octets.
	InterfaceID     []byte
	RemoteID        []byte
	SubscriberID    []byte
	ClientLinkLayer []byte
	// Extra is every option of the level other than the Relay Message
	// and the four above, as received (code, length, data), so a level
	// is rebuilt without re-encoding what its sender chose.
	Extra []byte
	// Message is the Relay Message option's content (21.10).
	Message []byte
}

// readOptions walks a relay level's options (21.1).
func (r *Relay) readOptions(opts []byte) error {
	return walkOptions(opts, func(code uint16, value []byte) error {
		switch code {
		case OptRelayMsg:
			r.Message = append([]byte{}, value...)
		case OptInterfaceID:
			r.InterfaceID = append([]byte{}, value...)
		case OptRemoteID:
			r.RemoteID = append([]byte{}, value...)
		case OptSubscriberID:
			r.SubscriberID = append([]byte{}, value...)
		case OptClientLinkLayer:
			r.ClientLinkLayer = append([]byte{}, value...)
		default:
			r.Extra = append(r.Extra, Option(code, value)...)
		}
		return nil
	})
}

// RemoteIDText is the remote-id field without its enterprise number
// (rfc4649 3), nil when the option is absent or too short.
func (r *Relay) RemoteIDText() []byte {
	if len(r.RemoteID) < 4 {
		return nil
	}
	return r.RemoteID[4:]
}

// relayHeader renders the 9 header: msg-type, hop-count, link-address,
// peer-address.
func relayHeader(typ, hop uint8, link, peer net.IP) []byte {
	out := make([]byte, relayHeaderLen)
	out[0], out[1] = typ, hop
	copy(out[2:18], link.To16())
	copy(out[18:34], peer.To16())
	return out
}

// RelayForward renders a Relay-forward (9.1, 19.1): the header, the
// Relay Message carrying the message as received (19.1.2, 19.4: never
// modified), then the options the relay adds at its level.
func RelayForward(hop uint8, link, peer net.IP, inner []byte, options ...[]byte) []byte {
	out := relayHeader(TypeRelayForw, hop, link, peer)
	out = append(out, Option(OptRelayMsg, inner)...)
	for _, o := range options {
		out = append(out, o...)
	}
	return out
}

// RelayReply renders the Relay-reply for one received level (9.2, 19.3,
// 18.3.10): hop-count, link-address and peer-address copied from the
// Relay-forward, the Interface-Id echoed when the level carried one
// (21.18, rfc6221 5.2: MUST), the Relay Message the inner bytes, and
// extra options verbatim (a proxy rebuilding an upstream server's
// level keeps what the server put there).
func RelayReply(level Relay, inner []byte, extra []byte) []byte {
	out := relayHeader(TypeRelayRepl, level.HopCount, level.LinkAddress, level.PeerAddress)
	if level.InterfaceID != nil {
		out = append(out, Option(OptInterfaceID, level.InterfaceID)...)
	}
	out = append(out, extra...)
	return append(out, Option(OptRelayMsg, inner)...)
}

// WrapReply wraps a server's message for a whole chain, innermost
// level first (19.3, figure 10; rfc6221 5.2): the response travels
// back through the same relays in reverse order.
func WrapReply(relays []Relay, inner []byte) []byte {
	out := inner
	for i := len(relays) - 1; i >= 0; i-- {
		out = RelayReply(relays[i], out, nil)
	}
	return out
}

// RemoteIDOption: rfc4649 3, the enterprise number then the opaque
// remote-id.
func RemoteIDOption(enterprise uint32, id []byte) []byte {
	b := make([]byte, 4, 4+len(id))
	binary.BigEndian.PutUint32(b, enterprise)
	return Option(OptRemoteID, append(b, id...))
}

// ClientLinkLayerOption: rfc6939 4, the link-layer type (1 for
// Ethernet, rfc826's hardware type) then the address.
func ClientLinkLayerOption(mac net.HardwareAddr) []byte {
	return Option(OptClientLinkLayer, append([]byte{0, 1}, mac...))
}

// Rewrite is the proxy's edit of a server's Advertise or Reply (ADR
// 0040 point 10): the top-level options are walked and fn says per
// option what replaces it (keep false drops it; a nil value with keep
// true leaves it as it is); add holds options appended when the
// message lacks them. The msg-type and the transaction-id pass
// through, as does every option fn leaves alone (16.10 holds at the
// client: the transaction-id and the Client Identifier are its own).
func Rewrite(raw []byte, fn func(code uint16, value []byte) (newValue []byte, keep bool), add map[uint16][]byte) []byte {
	if len(raw) < clientHeaderLen {
		return raw
	}
	out := append([]byte{}, raw[:clientHeaderLen]...)
	seen := map[uint16]bool{}
	_ = walkOptions(raw[clientHeaderLen:], func(code uint16, value []byte) error {
		seen[code] = true
		nv, keep := fn(code, value)
		if !keep {
			return nil
		}
		if nv == nil {
			nv = value
		}
		out = append(out, Option(code, nv)...)
		return nil
	})
	for code, value := range add {
		if !seen[code] {
			out = append(out, Option(code, value)...)
		}
	}
	return out
}

// RewriteIA rewrites an IA_NA or IA_PD option's value (21.4, 21.21):
// T1 and T2 and the lifetimes of every IA Address or IA Prefix inside
// it (21.6, 21.22) through lf, which maps the server's preferred and
// valid lifetimes to the client's and the T1, T2 to send. An IA
// carrying a status alone is returned as it is.
func RewriteIA(value []byte, lf func(preferred, valid uint32) (p, v, t1, t2 uint32)) []byte {
	if len(value) < 12 {
		return value
	}
	out := append([]byte{}, value[:12]...)
	var t1, t2 uint32
	rewritten := false
	_ = walkOptions(value[12:], func(code uint16, sub []byte) error {
		switch {
		case code == OptIAAddr && len(sub) >= 24:
			p, v, a, b := lf(binary.BigEndian.Uint32(sub[16:20]), binary.BigEndian.Uint32(sub[20:24]))
			nv := append([]byte{}, sub...)
			binary.BigEndian.PutUint32(nv[16:20], p)
			binary.BigEndian.PutUint32(nv[20:24], v)
			t1, t2, rewritten = a, b, true
			out = append(out, Option(code, nv)...)
		case code == OptIAPrefix && len(sub) >= 25:
			p, v, a, b := lf(binary.BigEndian.Uint32(sub[0:4]), binary.BigEndian.Uint32(sub[4:8]))
			nv := append([]byte{}, sub...)
			binary.BigEndian.PutUint32(nv[0:4], p)
			binary.BigEndian.PutUint32(nv[4:8], v)
			t1, t2, rewritten = a, b, true
			out = append(out, Option(code, nv)...)
		default:
			out = append(out, Option(code, sub)...)
		}
		return nil
	})
	if rewritten {
		binary.BigEndian.PutUint32(out[4:8], t1)
		binary.BigEndian.PutUint32(out[8:12], t2)
	}
	return out
}

// LinkLocalOf is the modified EUI-64 link-local of a MAC (rfc4291
// 2.5.1, rfc2464 4): fe80:: with the universal/local bit inverted and
// ff:fe inserted. The group's link-local is this of the virtual MAC
// (ADR 0041 point 4), the Relay-reply's source toward an LDRA.
func LinkLocalOf(mac net.HardwareAddr) (net.IP, error) {
	if len(mac) != 6 {
		return nil, fmt.Errorf("link-local of a %d octet address", len(mac))
	}
	ip := make(net.IP, 16)
	ip[0], ip[1] = 0xfe, 0x80
	ip[8] = mac[0] ^ 0x02
	ip[9], ip[10] = mac[1], mac[2]
	ip[11], ip[12] = 0xff, 0xfe
	ip[13], ip[14], ip[15] = mac[3], mac[4], mac[5]
	return ip, nil
}
