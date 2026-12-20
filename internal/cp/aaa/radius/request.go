// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"fmt"
	"strconv"
	"strings"

	"layeh.com/radius"
	"layeh.com/radius/rfc2865"
	"layeh.com/radius/rfc2866"
	"layeh.com/radius/rfc2869"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/template"
)

// The Access-Request per arm (research/radius.md, "The Access-Request
// per protocol"): the frontend's credentials arm decides the password
// attribute, the protocol identity decides the hints, and the rest is
// the same table in every request. Nothing node-local is named (rule
// 5): no NAS-Port, and NAS-Port-Id is the policy's template over the
// operator's circuit id and the arrival tags.

// The DSL Forum Vendor-Specific attribute (rfc4679 3.1, 3.3.1, 3.3.2):
// vendor 3561, Agent-Circuit-Id 1 and Agent-Remote-Id 2 as strings of
// at most 63 octets (Vendor-Length at most 65).
const (
	dslForumVendorID  = 3561
	agentCircuitID    = 1
	agentRemoteID     = 2
	dslForumStringMax = 63
)

// nasAttributes is the identity and port set every request carries
// (rfc2865 4.1, rfc2866 4.1): NAS-Identifier always (5.32), the
// mandatory group leaf; NAS-IP-Address only when the server's
// source-address is configured, carrying exactly that address (5.4,
// research/radius.md Decisions 2); NAS-Port-Type (5.41) and NAS-Port-Id
// (rfc2869 5.17) from the policy, the SHOULD of rfc2865 4.1 note 2 met
// by the port id and type, never by a NAS-Port number.
func nasAttributes(p *radius.Packet, g *group, s *server, portType uint32, portID string) {
	rfc2865.NASIdentifier_AddString(p, g.nasIdentifier)
	if s.source != nil {
		rfc2865.NASIPAddress_Add(p, s.source)
	}
	rfc2865.NASPortType_Add(p, rfc2865.NASPortType(portType))
	rfc2869.NASPortID_AddString(p, portID)
}

// dslForum adds the Agent-Circuit-Id and Agent-Remote-Id the access
// node supplied (rfc4679 3.3.1, 3.3.2: one each, in Access-Request
// and Accounting-Request) as one Vendor-Specific attribute carrying
// both sub-attributes (rfc2865 5.26: several MAY share one), each
// truncated at 63 octets with a counter; an empty one is omitted
// (rfc2865 sec 5: a zero-length string is never sent) and none means
// no attribute at all.
func (pr *Provider) dslForum(p *radius.Packet, circuitID, remoteID string) {
	var vendor []byte
	for _, sub := range []struct {
		typ   byte
		value string
	}{{agentCircuitID, circuitID}, {agentRemoteID, remoteID}} {
		if sub.value == "" {
			continue
		}
		if len(sub.value) > dslForumStringMax {
			pr.drop("dsl forum attribute truncated")
			sub.value = sub.value[:dslForumStringMax]
		}
		vendor = append(append(vendor, sub.typ, byte(2+len(sub.value))), sub.value...)
	}
	if vendor == nil {
		return
	}
	vsa, err := radius.NewVendorSpecific(dslForumVendorID, vendor)
	if err != nil { // covskip: two sub-attributes of at most 65 octets each never exceed the attribute's length
		return
	}
	p.Add(rfc2865.VendorSpecific_Type, vsa)
}

// accessRequest builds the Access-Request for one server (the secret
// and the source address are the server's), per the arm the frontend
// handed over: PAP sends the Peer-ID as User-Name and the password
// hidden as User-Password (rfc2865 2.2, 5.1, 5.2); CHAP sends the CHAP
// Name as User-Name, the Identifier and the 16-octet Response as
// CHAP-Password (5.3) and the Challenge we generated as CHAP-Challenge
// (5.40, always the attribute, never the Request Authenticator:
// research/radius.md "CHAP challenge placement"); a protocol without a
// credential (DHCP) sends the policy's password template hidden, and
// a policy whose template is unset or empty refuses the admission
// (rfc2865 4.1 admits no Access-Request without a password; rule 8a).
// Service-Type Framed (5.6) in every request, Framed-Protocol PPP (5.7)
// for PPP, Calling-Station-Id the client MAC (5.31) of a session that
// has one, Acct-Session-Id
// (rfc2866 5.5), the DSL Forum pair, then the Message-Authenticator
// over the finished packet (rfc2869 5.14).
func (pr *Provider) accessRequest(g *group, s *server, pol policyView, username string, req pipeline.AuthRequest) ([]byte, error) {
	p := radius.New(radius.CodeAccessRequest, s.secret)
	rfc2865.UserName_AddString(p, username)
	switch req.Credentials.Protocol {
	case "PAP":
		if err := rfc2865.UserPassword_AddString(p, req.Credentials.Password); err != nil {
			return nil, fmt.Errorf("pap password: %w", err)
		}
		rfc2865.FramedProtocol_Add(p, rfc2865.FramedProtocol_Value_PPP)
	case "CHAP":
		if err := rfc2865.CHAPPassword_Add(p, append([]byte{req.Credentials.ChapID}, req.Credentials.ChapResponse...)); err != nil {
			return nil, fmt.Errorf("chap password: %w", err)
		}
		if err := rfc2865.CHAPChallenge_Add(p, req.Credentials.ChapChallenge); err != nil {
			return nil, fmt.Errorf("chap challenge: %w", err)
		}
		rfc2865.FramedProtocol_Add(p, rfc2865.FramedProtocol_Value_PPP)
	case "":
		password := template.Expand(pol.password, lookupRequest(req))
		if password == "" {
			return nil, errNoPassword
		}
		if err := rfc2865.UserPassword_AddString(p, password); err != nil {
			return nil, fmt.Errorf("password template: %w", err)
		}
	default:
		return nil, fmt.Errorf("unsupported credential protocol %q", req.Credentials.Protocol)
	}
	rfc2865.ServiceType_Add(p, rfc2865.ServiceType_Value_FramedUser)
	nasAttributes(p, g, s, pol.nasPortType, template.Expand(pol.nasPortIDFormat, lookupRequest(req)))
	// A session with no MAC, an LNS session (ADR 0071 point 2), has
	// no Calling-Station-Id: the ICRQ's Calling Number makes no
	// attribute until an operator names one (ADR 0087 point 5).
	if req.ClientMAC != "" {
		rfc2865.CallingStationID_AddString(p, req.ClientMAC)
	}
	rfc2866.AcctSessionID_AddString(p, req.AccountingSessionID)
	pr.dslForum(p, req.Evidence.CircuitID, req.Evidence.RemoteID)
	tunnelHints(p, req.Evidence.Tunnel)
	// The group's request rules (ADR 0123, RAM-7), after the native
	// attributes and before the Message-Authenticator is computed over
	// the whole packet (rfc2869 5.14).
	if g.attrMap != nil {
		pr.countAll(addRules(p, g.attrMap.request, lookupRequest(req)))
	}
	return sign(p)
}

// errNoPassword is the IPoE refusal: the policy's password template is
// unset or expands to nothing (research/radius.md, "The IPoE password").
var errNoPassword = fmt.Errorf("the policy's radius/password template is unset or empty, an Access-Request needs a User-Password (rfc2865 4.1)")

// lookupRequest is the template variable source over an AuthRequest:
// the username-format variables plus $circuit$ (the operator's
// circuit id, for NAS-Port-Id).
func lookupRequest(req pipeline.AuthRequest) func(string) string {
	return func(name string) string {
		switch name {
		case "circuit":
			return req.Circuit
		case "mac-address":
			return req.ClientMAC
		case "svlan":
			return tag(req.OuterVlan)
		case "cvlan":
			return tag(req.InnerVlan)
		case "circuit-id":
			return req.Evidence.CircuitID
		case "remote-id":
			return req.Evidence.RemoteID
		case "hostname":
			return req.Evidence.Hostname
		case "peer-id":
			return req.Evidence.PeerID
		}
		return ""
	}
}

// lookupContext is the same source over a session context, for the
// NAS-Port-Id rendered at Commit of a session another provider
// authenticated (LOCAL with an accounting group).
func lookupContext(sc *journalv1.SessionContext) func(string) string {
	ev := sc.GetAuthEvidence()
	return func(name string) string {
		switch name {
		case "circuit":
			return sc.GetCircuit()
		case "mac-address":
			return sc.GetMacAddress()
		case "svlan":
			return tag(sc.GetOuterVlan())
		case "cvlan":
			return tag(sc.GetInnerVlan())
		case "circuit-id":
			return ev.GetCircuitId()
		case "remote-id":
			return ev.GetRemoteId()
		case "hostname":
			return ev.GetHostname()
		case "peer-id":
			return ev.GetPeerId()
		}
		return ""
	}
}

func tag(vid uint32) string {
	if vid == 0 {
		return ""
	}
	return strconv.FormatUint(uint64(vid), 10)
}

// statusServer builds the probe of rfc5997 sec 3: a random Request
// Authenticator, NAS-Identifier (and NAS-IP-Address under the usual
// rule), Message-Authenticator, nothing else; a new Identifier every
// send and never retransmitted (4.1).
func statusServer(g *group, s *server) ([]byte, error) {
	p := radius.New(radius.CodeStatusServer, s.secret)
	rfc2865.NASIdentifier_AddString(p, g.nasIdentifier)
	if s.source != nil {
		rfc2865.NASIPAddress_Add(p, s.source)
	}
	return sign(p)
}

// replyMessages renders the Reply-Messages of a reply for the log, in
// packet order (rfc2865 5.18: MAY be shown, MUST NOT affect protocol
// operation).
func replyMessages(p *radius.Packet) string {
	msgs, _ := rfc2865.ReplyMessage_Gets(p)
	parts := make([]string, 0, len(msgs))
	for _, m := range msgs {
		parts = append(parts, string(m))
	}
	return strings.Join(parts, " | ")
}
