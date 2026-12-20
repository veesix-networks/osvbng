// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"encoding/binary"
	"net"
	"time"

	"layeh.com/radius"
	"layeh.com/radius/rfc2865"
	"layeh.com/radius/rfc2866"
	"layeh.com/radius/rfc2867"
	"layeh.com/radius/rfc2869"
	"layeh.com/radius/rfc3162"
	"layeh.com/radius/rfc4818"
	"layeh.com/radius/rfc6911"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// The Accounting-Request (research/radius.md, "The Accounting-Request";
// rfc2866 4.1, 5.1 to 5.10, 5.13; rfc2869 2.1, 5.1 to 5.3): one
// encoder for Start, Interim-Update, Stop and Accounting-On. No
// User-Password, CHAP-Password, Reply-Message or State (rfc2866 4.1),
// no Message-Authenticator (rfc2869 5.14 scopes it to Access packets;
// the accounting Request Authenticator covers the whole packet,
// rfc2866 sec 3, which the codec computes).

// accountingUsername is the User-Name every Accounting-Request carries
// and the subscribers tree shows: the Accept's when it gave one
// (rfc2865 5.1), else the policy's.
func accountingUsername(sc *journalv1.SessionContext) string {
	if name := sc.GetAccountingUsername(); name != "" {
		return name
	}
	return sc.GetUsername()
}

// accountingRequest builds one Accounting-Request for a server at an
// instant: the delay is how long the record has been trying to go out
// (rfc2866 5.2, recomputed per send, which changes the packet and so
// the Identifier and Authenticator, 4.1), Event-Timestamp the instant
// of the event itself (rfc2869 5.3), never of the send.
func (pr *Provider) accountingRequest(g *group, s *server, portType uint32, sc *journalv1.SessionContext, status rfc2866.AcctStatusType, total *upv1.SessionCounters, event time.Time, delay time.Duration) ([]byte, error) {
	p := radius.New(radius.CodeAccountingRequest, s.secret)
	rfc2866.AcctStatusType_Add(p, status)
	rfc2866.AcctSessionID_AddString(p, sc.GetAccountingSessionId())
	rfc2865.UserName_AddString(p, accountingUsername(sc))
	nasAttributes(p, g, s, portType, sc.GetNasPortId())
	rfc2865.ServiceType_Add(p, rfc2865.ServiceType_Value_FramedUser)
	if sc.GetAccessProtocol() == "PPPOE" {
		rfc2865.FramedProtocol_Add(p, rfc2865.FramedProtocol_Value_PPP)
	}
	// The address actually bound (rfc2866 4.1), as the context captured
	// it at Commit.
	if ip := net.ParseIP(sc.GetIpv4Address()); ip != nil {
		rfc2865.FramedIPAddress_Add(p, ip.To4())
	}
	// The IPv6 addressing bound (RAD-73, RAD-74; rfc6911 3.1 and rfc3162
	// 2.3 for the IA_NA address as an address and as a /128 prefix, the
	// shape a server that keys on prefixes reads; rfc4818 3 for the
	// delegated prefix).
	if ip := net.ParseIP(sc.GetIpv6Address()); ip != nil {
		rfc6911.FramedIPv6Address_Add(p, ip)
		rfc3162.FramedIPv6Prefix_Add(p, &net.IPNet{IP: ip, Mask: net.CIDRMask(128, 128)})
	}
	if _, pfx, err := net.ParseCIDR(sc.GetDelegatedPrefix()); err == nil {
		rfc4818.DelegatedIPv6Prefix_Add(p, pfx)
	}
	// The session's SLAAC prefix, PPP or IPoE (ADR 0104), as
	// Framed-IPv6-Prefix (rfc6911 2.1: the attribute for addresses
	// assigned by SLAAC; research/pppoe.md PP-108).
	if _, pfx, err := net.ParseCIDR(sc.GetSlaacPrefix()); err == nil {
		rfc3162.FramedIPv6Prefix_Add(p, pfx)
	}
	// A session with no MAC, an LNS session, has no Calling-Station-Id
	// here as in its Access-Request (ADR 0087 point 5): the attribute is
	// the client MAC and is never sent empty.
	if mac := sc.GetMacAddress(); mac != "" {
		rfc2865.CallingStationID_AddString(p, mac)
	}
	for _, c := range sc.GetClass() {
		rfc2865.Class_Add(p, c)
	}
	switch sc.GetAcctAuthentic() {
	case journalv1.AcctAuthentic_ACCT_AUTHENTIC_RADIUS:
		rfc2866.AcctAuthentic_Add(p, rfc2866.AcctAuthentic_Value_RADIUS)
	case journalv1.AcctAuthentic_ACCT_AUTHENTIC_LOCAL:
		rfc2866.AcctAuthentic_Add(p, rfc2866.AcctAuthentic_Value_Local)
	case journalv1.AcctAuthentic_ACCT_AUTHENTIC_REMOTE:
		rfc2866.AcctAuthentic_Add(p, rfc2866.AcctAuthentic_Value_Remote)
	}
	rfc2866.AcctDelayTime_Add(p, rfc2866.AcctDelayTime(delay/time.Second))
	rfc2869.EventTimestamp_Add(p, event)
	pr.dslForum(p, sc.GetAuthEvidence().GetCircuitId(), sc.GetAuthEvidence().GetRemoteId())
	tunnelAccounting(p, sc.GetTunnel())
	l2gwAccounting(p, sc.GetL2Gw())
	// The group's accounting rules (ADR 0123, RAM-7) over the session
	// context's variables, in every record of the session.
	if g.attrMap != nil {
		pr.countAll(addRules(p, g.attrMap.accounting, lookupContext(sc)))
	}
	// A Tunnel-Link-Start is the Start's record (rfc2867 3.4) and a
	// Tunnel-Link-Stop the Stop's, counters and cause included (3.5).
	if status != rfc2866.AcctStatusType_Value_Start && status != rfc2867.AcctStatusType_Value_TunnelLinkStart {
		// Cumulative since the session's start (rfc2869 2.1): octets as
		// the low 32 bits with the gigawords always present (rfc2869
		// 5.1, 5.2), packets as the low 32 bits (no gigawords exist),
		// input what the UP received from the subscriber, both
		// families summed, and an L2GW line's frames of every ethertype
		// beside them (zero for any other session); the session time
		// from established_at.
		in := total.GetIpv4RxBytes() + total.GetIpv6RxBytes() + total.GetL2RxBytes()
		out := total.GetIpv4TxBytes() + total.GetIpv6TxBytes() + total.GetL2TxBytes()
		rfc2866.AcctInputOctets_Add(p, rfc2866.AcctInputOctets(in))
		rfc2866.AcctOutputOctets_Add(p, rfc2866.AcctOutputOctets(out))
		rfc2869.AcctInputGigawords_Add(p, rfc2869.AcctInputGigawords(in>>32))
		rfc2869.AcctOutputGigawords_Add(p, rfc2869.AcctOutputGigawords(out>>32))
		rfc2866.AcctInputPackets_Add(p, rfc2866.AcctInputPackets(total.GetIpv4RxPackets()+total.GetIpv6RxPackets()+total.GetL2RxPackets()))
		rfc2866.AcctOutputPackets_Add(p, rfc2866.AcctOutputPackets(total.GetIpv4TxPackets()+total.GetIpv6TxPackets()+total.GetL2TxPackets()))
		rfc2866.AcctSessionTime_Add(p, rfc2866.AcctSessionTime(event.Sub(sc.GetEstablishedAt().AsTime())/time.Second))
	}
	if status == rfc2866.AcctStatusType_Value_Stop || status == rfc2867.AcctStatusType_Value_TunnelLinkStop {
		rfc2866.AcctTerminateCause_Add(p, rfc2866.AcctTerminateCause(sc.GetTerminateCause()))
	}
	return p.Encode()
}

// accountingOn is rfc2866 5.1's Accounting-On for one group, once per
// CP state epoch (ADR 0033 point 8): the NAS identity, the status and
// an Acct-Session-Id (5.5 asks one of every Accounting-Request; the
// NAS-Identifier stands in, nothing on the server keys an On by it).
func accountingOn(g *group, s *server, delay time.Duration, event time.Time) ([]byte, error) {
	p := radius.New(radius.CodeAccountingRequest, s.secret)
	rfc2866.AcctStatusType_Add(p, rfc2866.AcctStatusType_Value_AccountingOn)
	rfc2866.AcctSessionID_AddString(p, g.nasIdentifier)
	rfc2865.NASIdentifier_AddString(p, g.nasIdentifier)
	if s.source != nil {
		rfc2865.NASIPAddress_Add(p, s.source)
	}
	rfc2866.AcctDelayTime_Add(p, rfc2866.AcctDelayTime(delay/time.Second))
	rfc2869.EventTimestamp_Add(p, event)
	return p.Encode()
}

// l2gwAccounting reports a wholesale line's resolution in every
// accounting record, so the OSS learns what the allocator gave (ADR
// 0091 point 5, L2GW-7): Veesix-L2GW-Handoff-Group, -SVLAN and, for a
// two-tag egress, -CVLAN. Nothing for a session that is no line.
func l2gwAccounting(p *radius.Packet, e *journalv1.L2GwEvidence) {
	if e.GetHandoffGroup() == "" {
		return
	}
	veesixAdd(p, veesixL2gwHandoffGroup, []byte(e.GetHandoffGroup()))
	veesixAdd(p, veesixL2gwSvlan, binary.BigEndian.AppendUint32(nil, e.GetEgressOuterVlan()))
	if e.GetEgressInnerVlan() != 0 {
		veesixAdd(p, veesixL2gwCvlan, binary.BigEndian.AppendUint32(nil, e.GetEgressInnerVlan()))
	}
}

// veesixAdd adds one vendor 66471 sub-attribute in its own
// Vendor-Specific attribute (rfc2865 5.26).
func veesixAdd(p *radius.Packet, typ byte, body []byte) {
	if attr, err := radius.NewVendorSpecific(veesixVendorID, append([]byte{typ, byte(len(body) + 2)}, body...)); err == nil {
		p.Add(rfc2865.VendorSpecific_Type, attr)
	}
}
