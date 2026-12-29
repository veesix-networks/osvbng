// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package dhcpv6

import (
	"context"
	"encoding/hex"
	"log/slog"
	"slices"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/ppp"
)

// DHCPv6 relayed or proxied from a PPP link (ADR 0106; research/
// ppp-dhcpv6-relay.md, the PPR ledger): relayPPP runs the
// client-to-server rules for a link whose profile says RELAY or PROXY,
// UpstreamPPP the server-to-client rules for a Relay-reply the frontend
// took from the core side. One implementation for every frontend that
// carries PPP, as the in-band server is. What differs from an IPoE
// circuit's relay half (internal/cp/ipoe/relay6.go) is what a PPP link
// is: the session is admitted and ended by PPP and never here, the
// client is the link's one peer and has no access node in front of it,
// and a reply is delivered into the session.

// The modes of a PPP profile's ipv6 container other than the default,
// which serves from the control plane's records.
const (
	ModeRelay = "RELAY"
	ModeProxy = "PROXY"
)

// relayPPP forwards one client message. The caller holds the key's
// serialization and the session's mutex; the source was checked to be
// the peer's link-local (ServePPP).
func (s *Server) relayPPP(now time.Time, m *Message, l PPPLink, sess PPPSession) {
	drop := func(reason string) {
		sess.Drop("dhcpv6 relay dropped: " + reason)
		if l.Log.Enabled(context.Background(), slog.LevelDebug) {
			l.Log.Debug("dhcpv6 over ppp relay dropped", "key", l.Key, "type", m.Type, "reason", reason)
		}
	}
	// 1. A Relay-forward from the peer (ADR 0106 point 2): nothing
	// between a PPP peer and us can be an LDRA (rfc6221 1: an access
	// node on the client's link), so the chain is not ours to nest.
	if m.Relayed() {
		drop("relay-forward on a ppp link")
		return
	}
	// 2. Validation (16.x): under RELAY a message naming another server
	// is forwarded (19.1.1); under PROXY the Server Identifier is ours
	// (ADR 0040 point 10).
	d := l.Delivery
	reason := ValidateRelay(m, d.Servers)
	if l.Mode == ModeProxy {
		reason = Validate(m, d.ServerDUID)
	}
	if reason != "" {
		drop(reason)
		return
	}
	// 3. The gateway (19.1.1: "a globally scoped unicast address"; PPR-3,
	// rule 8a): a circuit with none forwards nothing.
	if l.RelayGateway == nil || s.Tx == nil {
		drop("the circuit has no ipv6 gateway")
		l.Sample.Warn("dhcpv6 over ppp not relayed, the circuit's unnumbered interface has no ipv6 address", "key", l.Key, "circuit", l.Circuit)
		return
	}
	alloc := l.Allocator
	bind, held := alloc.Lookup(l.Key)
	held6 := held && (bind.NA != nil || bind.PD != nil)
	ctx := context.Background()
	// 4. The proxy's local answers (ADR 0040 point 10): an
	// Information-request, a Renew or Rebind for bound arms before the
	// upstream's T1, and a Renew, Rebind, Release or Decline for a key
	// holding no IPv6 arm (NoBinding from the engine).
	if l.Mode == ModeProxy {
		local := func(d Delivery) { s.servePPP(now, m, d, l, sess, false) }
		switch m.Type {
		case TypeInfoRequest:
			local(d)
			return
		case TypeRenew, TypeRebind:
			if !held6 {
				local(d)
				return
			}
			if now.Before(UpstreamRenewalAt(bind)) {
				sess.Count("dhcpv6-proxy-answered-locally")
				local(s.proxyDelivery(d, bind, now, l, sess))
				return
			}
			// After T1 the renewal goes upstream; when the upstream
			// stopped answering (the key's previous renewal timed out
			// unanswered) the client is answered locally as well, with
			// the shrinking lifetimes or, at the floor, lifetimes 0.
			if prev, err := s.Tx.byKey(ctx, l.Key); err == nil && prev.renewalTimedOut(now, d.TransactionTimeout) {
				sess.Count("dhcpv6-proxy-answered-locally")
				local(s.proxyDelivery(d, bind, now, l, sess))
			}
		case TypeRelease, TypeDecline:
			if !held6 {
				local(d)
				return
			}
		}
	}
	// 5. What the provider named (ADR 0040 point 7; ADR 0106 point 6;
	// PPR-7): the upstream allocates. Counted at the Solicit, never
	// applied nor sent upstream as a hint.
	if a := l.Admission; m.Type == TypeSolicit && (a.IPv6Address != nil || a.DelegatedPrefix != nil || a.IPv6Pool != "" || a.PDPool != "") {
		sess.Drop("framed address ignored under relay")
		l.Sample.Warn("framed ipv6 address from aaa ignored, the upstream allocates under "+l.Mode, "key", l.Key, "address", a.IPv6Address, "prefix", a.DelegatedPrefix, "pool", a.IPv6Pool, "pd_pool", a.PDPool)
	}
	// 6. The proxy's identifier (ADR 0040 point 10): the client names
	// our DUID; the forward names the upstream's, the one that
	// advertised the requested address or prefix for a Request, the
	// lease record's for a Renew, Rebind, Release or Decline.
	raw := m.Raw
	if l.Mode == ModeProxy {
		switch m.Type {
		case TypeRequest:
			upstream := ""
			if prev, err := s.Tx.byKey(ctx, l.Key); err == nil {
				for _, want := range Requested(m) {
					if u := prev.Offers[want]; u != "" {
						upstream = u
					}
				}
			}
			// A Request sent again after its Reply was lost on the way
			// to the client (18.2.2's retransmission): the offers went
			// with the record the Reply ended, and the upstream is the
			// one the bound arms name. An arm an Advertise only holds
			// names nothing: that Request is the offers' to place.
			bound := (bind.NA != nil && bind.NA.Bound) || (bind.PD != nil && bind.PD.Bound)
			if up := UpstreamDUID(bind); upstream == "" && bound && up != nil {
				upstream = hex.EncodeToString(up)
			}
			if upstream == "" {
				drop("request for an address no upstream advertised")
				return
			}
			raw = RewriteServerID(raw, upstream)
		case TypeRenew, TypeRebind, TypeRelease, TypeDecline:
			if up := UpstreamDUID(bind); up != nil && len(m.ServerID) > 0 {
				raw = RewriteServerID(raw, hex.EncodeToString(up))
			}
		}
	}
	// 7. The record, before the forward, for every message a server
	// answers, Release and Decline included (18.3.7, 18.3.8).
	tx := &pppTx{
		Key: l.Key, Access: l.Access, Mode: l.Mode, Gateway: l.RelayGateway.String(), Peer: l.Peer.String(), Xid: m.XID,
		DUID: hex.EncodeToString(m.ClientID), Type: m.Type, Hostname: m.ClientFQDN, VendorClass: m.VendorClass, Started: now,
	}
	// What the session keeps of a message a Reply may bind it on
	// (rfc8415 18.3), ADR 0128.
	switch m.Type {
	case TypeSolicit, TypeRequest, TypeRenew, TypeRebind:
		var cut bool
		if tx.Request, cut = pipeline.KeptRequest(m.Raw); cut {
			sess.Count("request-truncated")
		}
	}
	if err := s.Tx.begin(ctx, tx, RecordLife(m.Type, d.TransactionTimeout)); err != nil {
		drop("transaction store")
		l.Sample.Warn("dhcpv6 over ppp not relayed, transaction store", "key", l.Key, "err", err)
		return
	}
	// 8. The forward (19.1, 19.1.1, 21.10, 21.18; rfc6939 5; rfc4649 3;
	// rfc4580 2; PPR-1, PPR-2): hop-count 0, the link-address and the
	// source the gateway, the peer-address the link's peer (the
	// datagram's source, but for a message unicast from a leased
	// address, ADR 0145: the Reply returns to the link-local either
	// way), the message as received, the Interface-Id always.
	opts := [][]byte{Option(OptInterfaceID, []byte(l.Circuit))}
	if l.RemoteID != "" {
		opts = append(opts, RemoteIDOption(VeesixEnterprise, []byte(l.RemoteID)))
	}
	if l.SubscriberID != "" {
		opts = append(opts, Option(OptSubscriberID, []byte(l.SubscriberID)))
	}
	if d.ClientLinkLayer && len(l.ClientMAC) == 6 {
		opts = append(opts, ClientLinkLayerOption(l.ClientMAC))
	}
	fw := RelayForward(0, l.RelayGateway, l.Peer, raw, opts...)
	if len(fw) > RelayBudget {
		// rfc6221 5.3.1's rule for any relay of ours: what would exceed
		// the outgoing MTU is discarded and logged.
		drop("relay-forward too large")
		l.Sample.Warn("dhcpv6 relay-forward over the budget, dropped", "key", l.Key, "bytes", len(fw), "budget", RelayBudget)
		s.Tx.end(ctx, tx)
		return
	}
	for _, server := range d.Servers {
		if err := l.Route(l.NetworkInstance, Datagram(l.RelayGateway, server, ServerPort, ServerPort, fw)); err != nil {
			sess.Count("dhcpv6-forward-failures")
			l.Sample.Error("dhcpv6 over ppp forward failed", "key", l.Key, "server", server, "err", err)
			continue
		}
		sess.Count("dhcpv6-relay-forwards")
	}
	if l.Log.Enabled(context.Background(), slog.LevelDebug) {
		l.Log.Debug("dhcpv6 over ppp relayed", "key", l.Key, "type", m.Type, "mode", l.Mode, "link_address", l.RelayGateway.String(), "servers", len(d.Servers))
	}
	// 9. Endings on the way up (18.3.7, 18.3.8; TR-187 R-42; PPR-6): the
	// named arms are freed and the session narrowed; the link stays
	// (ADR 0040's amendment). The upstream's Reply is relayed when it
	// arrives.
	switch m.Type {
	case TypeRelease:
		if bind.NA != nil && len(m.IANA) > 0 {
			alloc.ReleaseArm(l.Key, pipeline.ArmNA)
		}
		if bind.PD != nil && len(m.IAPD) > 0 {
			alloc.ReleaseArm(l.Key, pipeline.ArmPD)
		}
		sess.Count("dhcpv6-releases")
		sess.NarrowDhcpv6(journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST, "release")
	case TypeDecline:
		if bind.NA != nil {
			alloc.ReleaseArm(l.Key, pipeline.ArmNA)
		}
		sess.Count("dhcpv6-declines")
		l.Sample.Error("ipv6 address declined by the peer, forwarded upstream", "key", l.Key)
		sess.NarrowDhcpv6(journalv1.TerminateCause_TERMINATE_CAUSE_USER_ERROR, "decline")
	}
}

// RecordLife is how long a forwarded message's record stays in Redis.
// A reply is taken only within the transaction's timeout (the frontend
// checks the record's start), but a renewal's record outlives it: the
// proxy learns that the upstream is silent from the unanswered record
// of the key's previous Renew or Rebind (ADR 0040 point 10), which the
// client's retransmission finds REN_TIMEOUT or more later (rfc9915
// 7.6: 10 s, doubling). A record that ended with its timeout was never
// there to be found, and the client heard nothing until its lease
// ended.
func RecordLife(msgType uint8, timeout time.Duration) time.Duration {
	if msgType == TypeRenew || msgType == TypeRebind {
		return 3 * timeout
	}
	return timeout
}

// proxyDelivery is ProxyDelivery with the retirement counted.
func (s *Server) proxyDelivery(d Delivery, bind pipeline.Binding, now time.Time, l PPPLink, sess PPPSession) Delivery {
	out, retired := ProxyDelivery(d, bind, now, l.Allocator, l.Key)
	if retired {
		sess.Count("dhcpv6-proxy-retired")
	}
	return out
}

// UpstreamPPP offers a server's Relay-reply redirected from the core
// side to the PPP relay on behalf of one frontend (pipeline.ReplyTaker;
// ADR 0106 point 3). It reports false, having done nothing, unless the
// reply matches a record that frontend's forward wrote. For one that
// does, with calls the frontend back with the record's key; the
// frontend finds the session, takes the key's serialization and the
// session's mutex, and calls serve with the link's facts as it would
// hand them to ServePPP. A session that is gone is the frontend's to
// count.
func (s *Server) UpstreamPPP(now time.Time, frame []byte, access string, with func(key string, serve func(PPPLink, PPPSession))) bool {
	if s.Tx == nil {
		return false
	}
	// The punt is the frame as the uplink received it; a server answers
	// a relay on 547 (7.2), which is what Parse accepts.
	m, err := Parse(frame)
	if err != nil || !m.Relayed() || m.Relays[0].Type != TypeRelayRepl {
		return false
	}
	outer := m.Relays[0]
	tx, err := s.Tx.get(context.Background(), outer.LinkAddress, outer.PeerAddress, m.XID)
	if err != nil || tx.Access != access {
		return false
	}
	with(tx.Key, func(l PPPLink, sess PPPSession) { s.upstreamPPP(now, m, l, sess) })
	return true
}

// upstreamPPP relays one Relay-reply to its client (19.2): the record
// again under the key's serialization, the arms it grants, the session
// re-asserted with them, and the message into the session.
func (s *Server) upstreamPPP(now time.Time, m *Message, l PPPLink, sess PPPSession) {
	drop := func(reason string) {
		sess.Drop("dhcpv6 relay dropped: " + reason)
		if l.Log.Enabled(context.Background(), slog.LevelDebug) {
			l.Log.Debug("dhcpv6 over ppp reply dropped", "key", l.Key, "type", m.Type, "server", m.SrcIP, "reason", reason)
		}
	}
	ctx := context.Background()
	outer := m.Relays[0]
	// 1. The record, as the key's one holder: the read in UpstreamPPP
	// was for the key alone, and another server's reply to the same
	// message may have written or ended the record since.
	tx, err := s.Tx.get(ctx, outer.LinkAddress, outer.PeerAddress, m.XID)
	if err != nil {
		drop("reply for an unknown transaction")
		return
	}
	// 2. Addressing (9.2, 19.2; PPR-4): one level, ours, since we
	// forward no chain; the Client Identifier the record's, since two
	// links may share a link-local; the peer the session's now, since
	// IPv6CP may have been renegotiated between the two.
	switch {
	case !now.Before(tx.Started.Add(l.Delivery.TransactionTimeout)):
		// A renewal's record outlives the timeout (RecordLife); a reply
		// does not.
		drop("reply after the transaction's timeout")
		return
	case len(m.Relays) != 1:
		drop("relay-reply with more than our level")
		return
	case hex.EncodeToString(m.ClientID) != tx.DUID:
		drop("client identifier is not the transaction's")
		return
	case !outer.PeerAddress.Equal(l.Peer):
		drop("peer-address is not the link's peer")
		return
	}
	d := l.Delivery
	proxy := tx.Mode == ModeProxy
	server := m.SrcIP.String()
	if !slices.Contains(tx.Replied, server) {
		tx.Replied = append(tx.Replied, server)
	}
	alloc := l.Allocator
	req := pipeline.AddressRequest{Key: l.Key, Circuit: l.Circuit}
	inner := outer.Message
	if proxy {
		inner = ProxyRewrite(m, d)
	}
	deliver := func(name string) {
		// 19.2: "relays it to the address contained in the peer-address
		// field", inside the session, as the in-band server's reply
		// leaves: our link-local, UDP 547 to 546 (7.2; PPR-4).
		sess.Send(ppp.ProtoIPv6, Datagram(d.Gateway, outer.PeerAddress, ServerPort, ClientPort, inner))
		sess.Count("dhcpv6-relayed-" + name)
	}
	// retire frees the arms the upstream ended (lifetimes 0, 18.3.4)
	// and narrows the session; the link stays (PPR-6).
	retire := func(arms []pipeline.Arm) {
		if len(arms) == 0 {
			return
		}
		for _, a := range arms {
			alloc.ReleaseArm(l.Key, a)
		}
		sess.NarrowDhcpv6(journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE, "lease ended by the upstream")
	}
	switch {
	case m.Type == TypeAdvertise:
		// 3. Advertise (18.2.9): the offered arms held until the
		// transaction's timeout; under PROXY the offers kept; every
		// Advertise relayed.
		if g := GrantOf(m, l.NetworkInstance, now); g.NA != nil || g.PD != nil {
			if _, err := alloc.Grant6(req, g, now.Add(d.TransactionTimeout)); err != nil {
				sess.Count("install-failures")
				l.Sample.Error("grant record failed", "key", l.Key, "err", err)
				return
			}
			if proxy {
				if tx.Offers == nil {
					tx.Offers = map[string]string{}
				}
				for _, k := range GrantedKeys(g) {
					tx.Offers[k] = hex.EncodeToString(m.ServerID)
				}
			}
		}
		if err := s.Tx.update(ctx, tx); err != nil { // covskip: Redis dying between the get and this write under the same lock
			drop("transaction store")
			return
		}
		deliver("advertises")
	case m.Type == TypeReply && (tx.Type == TypeSolicit || tx.Type == TypeRequest || tx.Type == TypeRenew || tx.Type == TypeRebind):
		// 4. Reply with IAs (18.3.1, 18.3.2, 18.3.4, 18.3.5): the grant
		// bound with the client's instants and the session re-asserted
		// with it, the delegated prefix routed by the peer's link-local
		// (TR-187 R-41; PPR-5), then relayed.
		g := GrantOf(m, l.NetworkInstance, now)
		retired := RetiredArms(m, alloc, l.Key)
		if g.NA == nil && g.PD == nil {
			deliver("replies")
			s.Tx.end(ctx, tx)
			retire(retired)
			return
		}
		if _, err := alloc.Grant6(req, g, now.Add(d.TransactionTimeout)); err != nil {
			sess.Count("install-failures")
			l.Sample.Error("grant record failed", "key", l.Key, "err", err)
			return
		}
		if _, err := alloc.Bind6(l.Key, g.NA != nil, g.PD != nil, ClientLifetimes(g, d, proxy, now)); err != nil {
			sess.Count("install-failures")
			l.Sample.Error("bind record failed", "key", l.Key, "err", err)
			return
		}
		bound, _ := alloc.Lookup(l.Key)
		ev := &journalv1.Dhcpv6Evidence{Profile: l.Profile, Duid: tx.DUID, LinkLocal: tx.Peer, Hostname: tx.Hostname, VendorClass: tx.VendorClass,
			Request: tx.Request}
		if bound.NA != nil {
			ev.IaidNa = bound.NA.IAID
		}
		if bound.PD != nil {
			ev.IaidPd = bound.PD.IAID
		}
		if !sess.BindDhcpv6(ev, bound) {
			return
		}
		s.Tx.end(ctx, tx)
		deliver("replies")
		retire(retired)
		if l.Log.Enabled(context.Background(), slog.LevelDebug) {
			attrs := []any{"type", "reply", "key", l.Key, "upstream", hex.EncodeToString(m.ServerID), "mode", tx.Mode}
			if bound.NA != nil {
				attrs = append(attrs, "ipv6", bound.NA.Address.String())
			}
			if bound.PD != nil {
				attrs = append(attrs, "prefix", bound.PD.Prefix.String())
			}
			l.Log.Debug("dhcpv6 over ppp relayed reply", attrs...)
		}
	case m.Type == TypeReply:
		// 5. The Reply to a Release, Decline, Confirm or
		// Information-request (18.3.3, 18.3.6 to 18.3.8): relayed, the
		// record ended, nothing granted.
		deliver("replies")
		s.Tx.end(ctx, tx)
	default:
		drop("unexpected message type from the server side")
	}
}
