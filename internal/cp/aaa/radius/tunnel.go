// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"encoding/binary"
	"net/netip"
	"slices"

	"layeh.com/radius"
	"layeh.com/radius/rfc2867"
	"layeh.com/radius/rfc2868"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The rfc2868 tunnel attributes (ADR 0074; design/l2tp.md "The RADIUS
// provider's changes"). The Accept side decodes them into the tunnel
// sets of the AuthResult, one per Tag, and drops a set it cannot use;
// the request side names the tunnel a session runs through in an
// LNS's Access-Request and in the accounting records of both roles.
// Nothing here names a tunnel protocol: a set's Tunnel-Type is usable
// when the pipeline has a handoff provider for it, and what a record
// carries is the session's TunnelAttributes, which the provider of the
// tunnel wrote.

// The rfc2868 3.2 Tunnel-Medium-Type values the endpoints can be read
// in: an address family number (rfc2868 3.2's registry is IANA's).
const (
	mediumIPv4 = 1
	mediumIPv6 = 2
	// tagMax is the highest Tag that groups a tunnel (rfc2868 3.1 to
	// 3.10: 0x01 to 0x1F).
	tagMax = 0x1F
)

// tunnelAttribute is every rfc2868 type the decoder reads, for the
// Accept's known list (anything else is counted unknown, rfc2865 5).
var tunnelAttribute = map[radius.Type]bool{
	rfc2868.TunnelType_Type: true, rfc2868.TunnelMediumType_Type: true, rfc2868.TunnelClientEndpoint_Type: true,
	rfc2868.TunnelServerEndpoint_Type: true, rfc2868.TunnelPassword_Type: true, rfc2868.TunnelPrivateGroupID_Type: true,
	rfc2868.TunnelAssignmentID_Type: true, rfc2868.TunnelPreference_Type: true, rfc2868.TunnelClientAuthID_Type: true,
	rfc2868.TunnelServerAuthID_Type: true,
}

// rawSet is one Tag's attributes as read, before the usable test.
type rawSet struct {
	tag uint8
	set pipeline.TunnelSet
	// seen is which types the set already holds: a second of one type
	// in one set is not a tunnel the RFC describes, and the set is
	// refused rather than one of the two guessed (rule 8a).
	seen     map[radius.Type]bool
	repeated bool
	// hasType and hasMedium tell an absent attribute from a zero value.
	hasType, hasMedium bool
	// badPassword is a Tunnel-Password that did not decode (rfc2868
	// 3.5: a salt without its most significant bit, a Data-Length
	// beyond the value, a length that is no multiple of 16).
	badPassword bool
}

// decodeTunnels reads an Accept's tunnel attributes into sets by Tag
// (ADR 0074 point 2, rfc2868 3): one set per Tag from 0x01 to 0x1F, and
// the untagged attributes as one set of their own, never a default for
// the tagged ones. The Tunnel-Password is decoded with the server's
// secret and the Request Authenticator of the request the Accept
// answers (rfc2868 3.5). present is whether the Accept carried any
// tunnel attribute at all, which is what turns an empty result into a
// Reject (point 4). An attribute that cannot be read is counted and
// skipped; what a set then lacks is the usable test's to refuse.
func decodeTunnels(p *radius.Packet, secret, requestAuth []byte, count func(string)) (sets []*rawSet, present bool) {
	byTag := map[uint8]*rawSet{}
	of := func(tag uint8) *rawSet {
		s, ok := byTag[tag]
		if !ok {
			s = &rawSet{tag: tag, seen: map[radius.Type]bool{}}
			byTag[tag] = s
			sets = append(sets, s)
		}
		return s
	}
	for _, avp := range p.Attributes {
		if !tunnelAttribute[avp.Type] {
			continue
		}
		present = true
		v := avp.Attribute
		if len(v) == 0 {
			count("tunnel attribute empty")
			continue
		}
		var s *rawSet
		switch avp.Type {
		case rfc2868.TunnelType_Type, rfc2868.TunnelMediumType_Type, rfc2868.TunnelPreference_Type:
			// The integer form: a Tag octet and a three octet value
			// (rfc2868 3.1, 3.2, 3.8, Length always 6). The Tag is 0x00 or
			// 0x01 to 0x1F; anything else is not a Tag the RFC defines.
			if len(v) != 4 || v[0] > tagMax {
				count("tunnel attribute malformed")
				continue
			}
			s = of(v[0])
			value := binary.BigEndian.Uint32(append([]byte{0}, v[1:]...))
			if s.note(avp.Type) {
				continue
			}
			switch avp.Type {
			case rfc2868.TunnelType_Type:
				s.set.Type, s.hasType = value, true
			case rfc2868.TunnelMediumType_Type:
				s.set.Medium, s.hasMedium = value, true
			default:
				s.set.Preference, s.set.HasPreference = value, true
			}
		case rfc2868.TunnelPassword_Type:
			// rfc2868 3.5: the Tag octet is always there, and one outside
			// 0x01 to 0x1F "SHOULD be ignored", so the password is the
			// untagged set's (ADR 0074 point 2).
			tag := v[0]
			if tag > tagMax {
				tag = 0
			}
			s = of(tag)
			if s.note(avp.Type) {
				continue
			}
			password, _, err := radius.TunnelPassword(radius.Attribute(v[1:]), secret, requestAuth)
			if err != nil {
				s.badPassword = true
				continue
			}
			s.set.Password = string(password)
		default:
			// The string form (rfc2868 3.3, 3.4, 3.6, 3.7, 3.9, 3.10): a
			// first octet from 0x01 to 0x1F is the Tag, 0x00 an unused
			// Tag, and one above 0x1F is the string's own first octet.
			tag, text := uint8(0), string(v)
			if v[0] <= tagMax {
				tag, text = v[0], string(v[1:])
			}
			s = of(tag)
			if s.note(avp.Type) {
				continue
			}
			switch avp.Type {
			case rfc2868.TunnelClientEndpoint_Type:
				s.set.ClientEndpoint = text
			case rfc2868.TunnelServerEndpoint_Type:
				s.set.ServerEndpoint = text
			case rfc2868.TunnelPrivateGroupID_Type:
				s.set.PrivateGroupID = text
			case rfc2868.TunnelAssignmentID_Type:
				s.set.AssignmentID = text
			case rfc2868.TunnelClientAuthID_Type:
				s.set.ClientAuthID = text
			case rfc2868.TunnelServerAuthID_Type:
				s.set.ServerAuthID = text
			}
		}
	}
	return sets, present
}

// note records a type in the set and reports whether it was already
// there.
func (s *rawSet) note(t radius.Type) bool {
	if s.seen[t] {
		s.repeated = true
		return true
	}
	s.seen[t] = true
	return false
}

// unusable is ADR 0074 point 3's test, the reason a set cannot be used
// or "" when it can. handsOff is the pipeline's registry: a Tunnel-Type
// with no handoff provider is no tunnel this CP can start (rfc2868
// 3.1). The Tunnel-Client-Endpoint's own rule, the resilience group's
// local address in the tunnel's instance (ADR 0069 point 3), is the
// provider's, which alone knows that address; here it must at least
// be an address of the set's family.
func (s *rawSet) unusable(handsOff func(uint32) bool) string {
	switch {
	case s.repeated:
		return "an attribute repeated in one set"
	case !s.hasType:
		return "no tunnel-type"
	case handsOff == nil || !handsOff(s.set.Type):
		return "tunnel-type has no provider"
	case s.set.ServerEndpoint == "":
		return "no tunnel-server-endpoint"
	case s.badPassword:
		return "tunnel-password does not decode"
	}
	server, ok := literal(s.set.ServerEndpoint)
	if !ok {
		// rfc2868 3.4: dotted-decimal and the IPv6 text forms MUST be
		// supported and the FQDN SHOULD be; the FQDN is the recorded gap
		// of research/l2tp.md (L2TP-RAD-9, ADR 0074 points 3 and 11).
		return "tunnel-server-endpoint is not an address"
	}
	medium := uint32(mediumIPv4)
	if server.Is6() {
		medium = mediumIPv6
	}
	// rfc2868 3.3, 3.4: the endpoint's form depends on the medium. An
	// absent medium is taken from the literal (ADR 0074 point 3).
	if s.hasMedium && s.set.Medium != medium {
		return "tunnel-medium-type disagrees with the endpoint"
	}
	s.set.Medium = medium
	if s.set.ClientEndpoint != "" {
		client, ok := literal(s.set.ClientEndpoint)
		if !ok || client.Is6() != server.Is6() {
			return "tunnel-client-endpoint is not an address of the set's family"
		}
	}
	return ""
}

// literal parses a dotted-decimal IPv4 address or an IPv6 text form
// (rfc2868 3.3, 3.4; rfc4291 2.2), never a zone and never a name.
func literal(text string) (netip.Addr, bool) {
	a, err := netip.ParseAddr(text)
	if err != nil || a.Zone() != "" {
		return netip.Addr{}, false
	}
	return a.Unmap(), true
}

// readTunnels is the Accept's tunnel arm: the usable sets sorted by
// Tunnel-Preference, lowest first and an absent preference last (ADR
// 0074 point 5; the order among equals is the Accept's, and ADR 0076's
// selection takes it from there). Each dropped set is counted by its
// reason and logged without its password. present with no usable set
// is the Reject of point 4, which the caller turns into the "accept
// treated as a reject" path.
func (pr *Provider) readTunnels(p *radius.Packet, secret, requestAuth []byte) (sets []pipeline.TunnelSet, present bool) {
	raw, present := decodeTunnels(p, secret, requestAuth, pr.drop)
	for _, s := range raw {
		if reason := s.unusable(pr.handsOff); reason != "" {
			pr.drop("tunnel set dropped, " + reason)
			pr.sample.Warn("radius tunnel set dropped", "tag", s.tag, "reason", reason, "type", s.set.Type, "server_endpoint", s.set.ServerEndpoint)
			continue
		}
		sets = append(sets, s.set)
	}
	slices.SortStableFunc(sets, func(a, b pipeline.TunnelSet) int {
		switch {
		case a.HasPreference && !b.HasPreference:
			return -1
		case !a.HasPreference && b.HasPreference:
			return 1
		case a.Preference < b.Preference:
			return -1
		case a.Preference > b.Preference:
			return 1
		}
		return 0
	})
	return sets, present
}

// tunnelHints is ADR 0074 point 9: a tunnel terminator names the tunnel
// in use in its Access-Request so its server can authorise by it
// (rfc2868 3.1 to 3.4, 3.9; rfc2867 4.1), one set with Tag 0x00
// (reading 7), never the Private-Group-ID, the Assignment-ID or the
// Server-Auth-ID (reading 6). A session that arrived on no tunnel, a LAC
// session among them since it does not know its tunnel before the
// Accept, sends none.
func tunnelHints(p *radius.Packet, t pipeline.TunnelSet) {
	if t.Type == 0 {
		return
	}
	addTunnel(p, &journalv1.TunnelAttributes{Type: t.Type, Medium: t.Medium, ClientEndpoint: t.ClientEndpoint, ServerEndpoint: t.ServerEndpoint,
		Connection: t.Connection, ClientAuthId: t.ClientAuthID})
}

// tunnelAccounting is ADR 0074 point 10: the session's tunnel in a
// Start, Interim, Stop or Tunnel-Link record, each attribute at most
// once with Tag 0x00 (rfc2867 5; L2TP-RAD-31), every one when held.
// Tunnel-Password and Tunnel-Preference are never sent (rfc2867 5's
// "0"), and Acct-Tunnel-Packets-Lost is not either: nothing counts lost
// data packets with sequencing off.
func tunnelAccounting(p *radius.Packet, t *journalv1.TunnelAttributes) {
	if t.GetType() == 0 {
		return
	}
	addTunnel(p, t)
}

// addTunnel writes the attributes of t that are held, each untagged:
// the integer form with a zero Tag octet, the string form with a zero
// first octet so a string that starts above 0x1F is never misread
// (rfc2868 3.3).
func addTunnel(p *radius.Packet, t *journalv1.TunnelAttributes) {
	integer := func(typ radius.Type, v uint32) {
		b := make([]byte, 4)
		binary.BigEndian.PutUint32(b, v)
		b[0] = 0
		p.Add(typ, radius.Attribute(b))
	}
	text := func(typ radius.Type, v string) {
		if v != "" {
			p.Add(typ, radius.Attribute(append([]byte{0}, v...)))
		}
	}
	integer(rfc2868.TunnelType_Type, t.GetType())
	if t.GetMedium() != 0 {
		integer(rfc2868.TunnelMediumType_Type, t.GetMedium())
	}
	text(rfc2868.TunnelClientEndpoint_Type, t.GetClientEndpoint())
	text(rfc2868.TunnelServerEndpoint_Type, t.GetServerEndpoint())
	// rfc2867 4.1 has no Tag: the string as it is.
	if c := t.GetConnection(); c != "" {
		rfc2867.AcctTunnelConnection_AddString(p, c)
	}
	text(rfc2868.TunnelAssignmentID_Type, t.GetAssignmentId())
	text(rfc2868.TunnelPrivateGroupID_Type, t.GetPrivateGroupId())
	text(rfc2868.TunnelClientAuthID_Type, t.GetClientAuthId())
	text(rfc2868.TunnelServerAuthID_Type, t.GetServerAuthId())
}
