// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package dhcpv6

import (
	"context"
	"encoding/hex"
	"log/slog"
	"net"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/ppp"
	"github.com/veesix-networks/osvbng/internal/logging"
)

// DHCPv6 in-band over a PPP link (rfc5072 Appendix A; research/pppoe.md
// PP-105; design/pppoe-and-radius.md "In-band DHCPv6"; design/l2tp.md
// "IPv6 inside an LNS session"): the UP punts a session frame of
// protocol 0x0057 whose datagram is UDP to port 547 (every other IPv6
// datagram is the UP's), the frontend that runs the link hands the
// datagram here, and the Advertise or Reply leaves as a session frame
// to the peer from our link-local. One implementation for every
// frontend that carries PPP (the pppoe frontend and the l2tp LNS; ADR
// 0040 point 1: the engine is frontend-neutral), so a link is served
// the same whatever is under it. A Release or a Decline narrows the
// session to what is still bound, and the link stays whatever that is,
// nothing included: a PPP link is the authenticated link and not its
// addresses (rfc1661 3.7; ADR 0040's amendment of 2026-12-06), so a
// client that restarts and releases solicits again on the same link.
//
// Nothing here reads or makes a link-layer address. A PPP link has
// none, and the server needs none: the client is its DUID inside the
// session's binding (rfc9915 11: "Clients and servers MUST treat DUIDs
// as opaque values and MUST only compare DUIDs for equality"; 4.2: a
// binding "is indexed by the tuple <DUID, IA-type, IAID>"), and the
// Client Link-Layer Address option is a relay's, which "is not
// necessary in the case where the DHCPv6 server is connected to the
// same network link as the client" (rfc6939 sec 6; L2TP-V6-11,
// L2TP-V6-12).

// PPPSession is the session of one PPP link as the in-band server
// acts on it, implemented by each frontend's session.
type PPPSession interface {
	// Send, Count and Drop are the session's own as the PPP engine's
	// host (ppp.Host): a packet toward the peer from the Protocol
	// field, a counter of the frontend by its leaf, a drop by its
	// reason.
	Send(protocol uint16, info []byte)
	Count(leaf string)
	Drop(reason string)
	// BindDhcpv6 puts the DHCPv6 arm on the session's context and
	// re-asserts the entity with the binding (the delegated prefix's
	// route, the IA_NA /128). False when the journal does not hold it:
	// nothing is then announced (RS-2) and the client retransmits. The
	// failure is the session's to count and log, and the evidence is
	// not kept for a later Commit.
	BindDhcpv6(ev *journalv1.Dhcpv6Evidence, bind pipeline.Binding) bool
	// NarrowDhcpv6 narrows the session to the arms it still holds
	// after a Release or a Decline, which what names for the session's
	// log line. The link stays when none is left; the cause is the
	// narrow's for a session that is not held by its link.
	NarrowDhcpv6(cause journalv1.TerminateCause, what string)
}

// PPPLink is what a frontend says of the link a datagram arrived on.
type PPPLink struct {
	Log    *slog.Logger
	Sample *logging.Sampler
	// Key, Circuit and SubscriberProfile are the session's request to
	// the Address stage; Profile is the protocol profile the evidence
	// names, whose leaves Delivery was rendered from.
	Key, Circuit, SubscriberProfile, Profile string
	// Peer is the peer's link-local, formed from the identifier IPv6CP
	// negotiated (rfc5072 sec 5).
	Peer net.IP
	// Delivery is the profile's server leaves with our link-local as
	// the Gateway.
	Delivery Delivery
	// Admission is the session's, never nil: IPv6CP opens only on an
	// admitted session.
	Admission *pipeline.Admission
	Allocator pipeline.Allocator
}

// ServePPP handles one IPv6 datagram a PPP link handed over, which it
// does with IPv6CP Opened only (rfc5072 sec 2, PP-89). The caller holds
// the key's serialization and the session's mutex.
func (s *Server) ServePPP(now time.Time, info []byte, l PPPLink, sess PPPSession) {
	m, err := ParseDatagram(info)
	if err != nil {
		sess.Drop("dhcpv6 unparseable")
		l.Sample.Warn("dhcpv6 over ppp not parseable", "key", l.Key, "err", err)
		return
	}
	// rfc9915 13.1: a message received directly from the client with a
	// link-local source is on the link it arrived on, which is this
	// session (L2TP-V6-10). The peer speaks from the link-local its
	// identifier forms (rfc5072 sec 5); any other source is not this
	// link's peer (v0 defect 19).
	if !m.SrcIP.Equal(l.Peer) {
		sess.Drop("dhcpv6 dropped: source is not the peer's link-local")
		return
	}
	d := l.Delivery
	if reason := Validate(m, d.ServerDUID); reason != "" {
		sess.Drop("dhcpv6 dropped: " + reason)
		if l.Log.Enabled(context.Background(), slog.LevelDebug) {
			l.Log.Debug("dhcpv6 over ppp dropped", "key", l.Key, "type", m.Type, "reason", reason)
		}
		return
	}
	req := pipeline.AddressRequest{Key: l.Key, Circuit: l.Circuit, SubscriberProfile: l.SubscriberProfile}
	req.Addressing6(l.Admission.AuthResult)
	if len(l.Admission.DNS6) > 0 {
		// DNS-Server-IPv6-Address or the local user's list over the
		// profile's (design/subscriber-management.md, precedence).
		d.DNS = l.Admission.DNS6
	}
	res := s.Handle(now, req, m, d, l.Allocator)
	switch res.Event {
	case EventDrop:
		sess.Drop("dhcpv6 dropped")
		if l.Log.Enabled(context.Background(), slog.LevelDebug) {
			l.Log.Debug("dhcpv6 over ppp dropped", "key", l.Key, "type", m.Type, "reason", res.Reason)
		}
	case EventAdvertise:
		l.reply(sess, m, res, "advertise")
	case EventReply:
		// The DHCPv6 arm of the context beside the link's own (journal
		// Dhcpv6Evidence): the DUID (21.2, opaque), the IAIDs (21.4,
		// 21.21), the peer's link-local, the Client FQDN and Vendor
		// Class as evidence. A DUID or IAID the session did not hold
		// before takes the binding over in the engine (DH6-14), and the
		// evidence follows it.
		ev := &journalv1.Dhcpv6Evidence{Profile: l.Profile, Duid: hex.EncodeToString(m.ClientID), LinkLocal: m.SrcIP.String(), Hostname: m.ClientFQDN, VendorClass: m.VendorClass}
		if res.Binding.NA != nil {
			ev.IaidNa = res.Binding.NA.IAID
		}
		if res.Binding.PD != nil {
			ev.IaidPd = res.Binding.PD.IAID
		}
		if !sess.BindDhcpv6(ev, res.Binding) {
			return
		}
		l.reply(sess, m, res, "reply")
	case EventReplyOnly:
		l.reply(sess, m, res, "reply")
	case EventRelease:
		l.reply(sess, m, res, "reply")
		sess.Count("dhcpv6-releases")
		sess.NarrowDhcpv6(journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST, "release")
	case EventDecline:
		l.reply(sess, m, res, "reply")
		sess.Count("dhcpv6-declines")
		l.Sample.Error("ipv6 address declined by the peer, withheld", "key", l.Key)
		sess.NarrowDhcpv6(journalv1.TerminateCause_TERMINATE_CAUSE_USER_ERROR, "decline")
	}
}

// reply frames the engine's Advertise or Reply in the session toward
// the peer: UDP 547 to 546 from our link-local to the message's source
// (rfc9915 7.2; 18.3.10: unicast "using the address in the source
// address field from the IP datagram in which the original message was
// received" and "through the interface on which the original message
// was received", which is the session; PP-105, L2TP-V6-13).
func (l *PPPLink) reply(sess PPPSession, m *Message, res Result, name string) {
	sess.Send(ppp.ProtoIPv6, Datagram(l.Delivery.Gateway, m.SrcIP, ServerPort, ClientPort, res.Reply))
	if name == "advertise" {
		sess.Count("dhcpv6-advertises")
	} else {
		sess.Count("dhcpv6-replies")
	}
	if l.Log.Enabled(context.Background(), slog.LevelDebug) {
		attrs := []any{"type", name, "key", l.Key}
		if res.Binding.NA != nil && res.Binding.NA.Address != nil {
			attrs = append(attrs, "ipv6", res.Binding.NA.Address.String())
		}
		if res.Binding.PD != nil && res.Binding.PD.Prefix != nil {
			attrs = append(attrs, "prefix", res.Binding.PD.Prefix.String())
		}
		l.Log.Debug("dhcpv6 over ppp reply", attrs...)
	}
}
