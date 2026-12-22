// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"slices"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv4"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The relay half of the frontend (ADR 0039; design/dhcpv4-relay-and-
// proxy.md, "The frontend's relay half"): relay runs the client-to-
// server rules for a circuit whose profile says RELAY or PROXY, and
// upstream the server-to-client rules for a reply redirected from the
// core side. Every rule cites rfc1542 4.1, rfc3046 2.1 or rfc2131 and
// names its ledger row; the engine, the stages and the core are the
// same for every mode (DH4-61).

// relay forwards one client message under RELAY or PROXY: the steps in
// the design doc's order, each counted when it drops.
func (f *Frontend) relay(fctx *pipeline.FrameContext, m *dhcpv4.Message, d Delivery) {
	acID := fctx.Trigger().ACID
	mac := m.ClientMAC.String()
	key := fctx.Identify(mac)
	drop := func(reason string) {
		f.drop("relay dropped: " + reason)
		if f.log.Enabled(context.Background(), slog.LevelDebug) {
			f.log.Debug("dhcpv4 relay dropped", "ac", acID, "mac", mac, "type", m.Type, "reason", reason)
		}
	}

	// 1. Consistency (rfc1542 2.1, 4.1; DH4-36): Parse refused what
	// was not a BOOTREQUEST to the server port, with a complete fixed
	// header and cookie. rfc1542 2.1's other check, the 300-octet BOOTP
	// minimum, is a SHOULD this relay does not apply: rfc2131 clients
	// send shorter messages (bngblaster's DISCOVER is 274 octets on
	// tests/14's first run, 2026-10-23) and discarding them would refuse
	// real subscribers for a BOOTP-era padding rule. The IP source is
	// never checked (4.1: 0.0.0.0 MUST be accepted).
	// 2. Hops (rfc1542 4.1.1; DH4-32): over the threshold is discarded,
	// else incremented on the forwarded copy.
	if m.Hops > d.MaxHops {
		drop("hops over max-hops")
		return
	}
	raw := append([]byte{}, m.Raw...)
	raw[dhcpv4.RawHops]++
	// 3. giaddr (rfc1542 4.1.1, rfc3046 2.1.1; DH4-33, DH4-43): a
	// nonzero giaddr that is one of our own addresses is a spoof;
	// another agent's is left as it is; zero is filled with the
	// circuit's gateway.
	gw := d.relayGateway()
	preRelayed := m.GatewayIP != nil
	if preRelayed && f.ownsGateway(m.GatewayIP) {
		drop("giaddr spoofs our own address")
		return
	}
	if !preRelayed {
		copy(raw[dhcpv4.RawGiaddr:dhcpv4.RawGiaddr+4], gw.To4())
	}
	// 4. Option 82 (rfc3046 2.1; DH4-41, DH4-42, DH4-45, DH4-47,
	// DH4-48): a pre-relayed request gets nothing added (2.1.1); with
	// giaddr zero, an option already present is a discard on an
	// untrusted circuit and forwarded untouched on a trusted one; absent,
	// the configured sub-options are rendered and appended last, unless
	// the message would then exceed the client's maximum, or a
	// rendered sub-option or the option itself would not fit its one
	// length octet (rfc3046 2.0, 3.1, 3.2; #319): then the request is
	// forwarded without our option and counted, never with a truncated
	// id, which an exact-match server could take for another circuit's.
	inserted := false
	if !preRelayed {
		switch {
		case len(m.RelayAgent) > 0 && d.Untrusted:
			drop("option 82 on an untrusted circuit")
			return
		case len(m.RelayAgent) == 0 && (d.CircuitIDFormat != "" || d.RemoteIDFormat != ""):
			opt, fits := agentInformation(d, m, acID)
			if !fits {
				f.drop("relay agent information omitted: length")
			} else if len(raw)+2+len(opt) <= maxMessage(m) {
				raw = dhcpv4.Edit(raw, map[byte][]byte{dhcpv4.OptRelayAgent: opt}, nil)
				inserted = true
				f.count("dhcpv4-option-82-inserted")
			} else {
				f.drop("relay agent information omitted: size")
			}
		}
	}

	now := f.now()
	err := fctx.Serialize(key, func() {
		// Stage 2b (ADR 0065 point 3), before anything is forwarded.
		if !f.place(fctx, key) {
			return
		}
		alloc := fctx.Allocator()
		bind, held := lookup4(alloc, key)
		// 7. The proxy's local answers (DH4-58, DH4-60): a RENEWING or
		// REBINDING REQUEST for a bound lease before the upstream's T1,
		// and an INFORM, are the engine's from the lease record with
		// the client lease capped at the upstream's remaining lease
		// (DH4-57); after T1 the renewal goes upstream.
		if d.Mode == ModeProxy && held && bind.Bound {
			renewing := m.Type == dhcpv4.TypeRequest && m.ServerID == nil && m.RequestedIP == nil && m.ClientIP != nil
			if (renewing && now.Before(bind.UpstreamRenewalAt)) || m.Type == dhcpv4.TypeInform {
				f.proxyLocal(fctx, m, d, bind, key, now)
				return
			}
		}
		// 5. Admission at the DISCOVER (TR-459 4.5.6.1 steps 1 and 2;
		// DH4-53), the same rule as server mode: a refused subscriber
		// never reaches a server. Every member must advertise IPoE and
		// the server CPRi (ADR 0036 point 6, ADR 0039 point 2).
		admitted := m.Type == dhcpv4.TypeDiscover || (m.Type == dhcpv4.TypeRequest && !(held && bind.Bound && fctx.Installed(key)))
		var adm *pipeline.Admission
		if admitted {
			if !f.gate(fctx, acID, true, false) {
				return
			}
			ev := m.Evidence()
			var err error
			adm, err = fctx.Admit(key, mac, onSessionsLine(fctx, key, pipeline.Evidence{CircuitID: ev.AgentCircuitID, RemoteID: ev.AgentRemoteID, Hostname: ev.Hostname}), pipeline.Credentials{})
			if err != nil {
				f.drop("refused: authenticate")
				f.sample.Warn("dhcpv4 admission refused", "ac", acID, "key", key, "err", err)
				return
			}
			// DH4-63 (ADR 0039 point 9): the upstream allocates; an
			// address or pool the provider chose is a conflict, counted
			// and logged, never applied and never sent upstream as a
			// hint (rfc3527 1: a relay modifies giaddr and option 82
			// only).
			if adm.IPv4Address != nil || adm.IPv4Pool != "" {
				f.drop("framed address ignored under relay")
				f.sample.Warn("framed address from aaa ignored, the upstream allocates under "+d.Mode, "ac", acID, "key", key, "address", adm.IPv4Address, "pool", adm.IPv4Pool)
				adm.IPv4Address, adm.IPv4Pool, adm.IPv4Netmask, adm.DNS = nil, "", nil, nil
			}
		}
		// 6. The proxy's identifier (DH4-56; ADR 0039 point 10): a
		// SELECTING REQUEST names our gateway, so option 54 becomes
		// the upstream that offered the requested address; a RELEASE or
		// DECLINE carries the upstream from the lease record.
		if d.Mode == ModeProxy {
			switch m.Type {
			case dhcpv4.TypeRequest:
				if m.ServerID != nil && d.isOurs(m.ServerID) {
					server := ""
					if prev, err := f.tx.byKey(context.Background(), key); err == nil && m.RequestedIP != nil {
						server = prev.Offers[m.RequestedIP.String()]
					}
					if server == "" {
						drop("request for an address no upstream offered")
						f.abandon(fctx, key, admitted)
						return
					}
					raw = dhcpv4.Edit(raw, map[byte][]byte{dhcpv4.OptServerID: net.ParseIP(server).To4()}, nil)
				}
			case dhcpv4.TypeRelease, dhcpv4.TypeDecline:
				if held && bind.UpstreamServer != nil {
					raw = dhcpv4.Edit(raw, map[byte][]byte{dhcpv4.OptServerID: bind.UpstreamServer.To4()}, nil)
				}
			}
		}
		// 8. The transaction (DH4-35, DH4-59), before the forward, for
		// every message a server answers; a RELEASE or DECLINE draws no
		// reply (rfc2131 4.3.3, 4.3.4) and records nothing.
		if m.Type != dhcpv4.TypeRelease && m.Type != dhcpv4.TypeDecline {
			ref, _ := protojson.Marshal(fctx.Trigger().Circuit)
			tx := &transaction{
				Key: key, AC: acID, Mode: d.Mode, Gateway: gw.String(), MAC: mac, Xid: m.Xid, Identity: m.ClientIdentity(),
				Circuit: json.RawMessage(ref), Inserted82: inserted, Admitted: admitted, Admission: adm, Started: now,
			}
			for _, s := range d.Servers {
				tx.Servers = append(tx.Servers, s.String())
			}
			if m.Type == dhcpv4.TypeRequest {
				var cut bool
				if tx.Request, cut = pipeline.KeptRequest(m.RawOptions()); cut {
					f.count("request-truncated")
				}
			}
			timedOut, err := f.tx.begin(context.Background(), tx, recordLife(d.TransactionTimeout), d.TransactionTimeout)
			if err != nil {
				// Redis away: no forward, the client retransmits (the
				// stance of the lock, ADR 0016).
				f.drop("refused: transaction store")
				f.sample.Warn("dhcpv4 relay refused, transaction store", "ac", acID, "key", key, "err", err)
				f.abandon(fctx, key, admitted)
				return
			}
			for _, s := range timedOut {
				f.relayServer(s, func(r *relayServer) { r.timeouts++ })
			}
		}
		// 9. The forward (rfc1542 4.1.1, TR-459 A.5.1; DH4-35, DH4-37,
		// DH4-51, DH4-52): one datagram per configured server, every
		// time, from giaddr, routed in the circuit's instance; never
		// back on the circuit.
		for _, server := range d.Servers {
			if err := fctx.Route(d.NetworkInstance, dhcpv4.Datagram(gw, server, dhcpv4.ServerPort, dhcpv4.ServerPort, raw)); err != nil {
				f.count("dhcpv4-forward-failures")
				f.sample.Error("dhcpv4 relay forward failed", "ac", acID, "key", key, "server", server, "err", err)
				continue
			}
			f.relayServer(server.String(), func(r *relayServer) { r.forwarded++ })
		}
		if f.log.Enabled(context.Background(), slog.LevelDebug) {
			f.log.Debug("dhcpv4 relayed", "ac", acID, "key", key, "type", m.Type, "mode", d.Mode, "giaddr", gw, "servers", len(d.Servers), "inserted82", inserted)
		}
		// 10. Endings on the way up (TR-459 4.5.35; DH4-54, DH4-60): a
		// RELEASE ends the session after the forward (rfc2866 5.10 User
		// Request), a DECLINE abandons the attempt (User Error); the
		// upstream withholds the address.
		switch m.Type {
		case dhcpv4.TypeRelease:
			f.count("dhcpv4-releases")
			if f.log.Enabled(context.Background(), slog.LevelDebug) {
				f.log.Debug("dhcp release", "ac", acID, "key", key, "reason", "forwarded upstream under "+d.Mode)
			}
			alloc.ReleaseArm(key, pipeline.ArmIPv4)
			if _, err := fctx.Reinstall(key, journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST); err != nil {
				f.sample.Error("release narrow failed", "key", key, "err", err)
			}
		case dhcpv4.TypeDecline:
			f.count("dhcpv4-declines")
			f.sample.Error("address declined by subscriber, forwarded upstream", "ac", acID, "key", key)
			alloc.ReleaseArm(key, pipeline.ArmIPv4)
			if _, err := fctx.Reinstall(key, journalv1.TerminateCause_TERMINATE_CAUSE_USER_ERROR); err != nil {
				f.sample.Error("decline narrow failed", "key", key, "err", err)
			}
		}
	})
	if err != nil {
		f.drop("refused: lock")
		f.sample.Warn("dhcpv4 frame refused", "ac", acID, "key", key, "err", err)
	}
}

// abandon ends an attempt this frame admitted and that produced
// nothing to wait for.
func (f *Frontend) abandon(fctx *pipeline.FrameContext, key string, admitted bool) {
	if admitted {
		fctx.Abandon(key)
	}
}

// agentInformation renders our option 82 (rfc3046 2.0, 3.1, 3.2): the
// sub-options with a format, from portable names only (DH4-48); never
// the flags sub-option (rfc5010 is not claimed, DH4-47). fits is false
// when a sub-option's value or the whole field is longer than its one
// length octet carries (rfc3046 2.0): the YANG bounds a format, not
// what it renders, and port and circuit names vary in length, so the
// commit cannot refuse it.
func agentInformation(d Delivery, m *dhcpv4.Message, acID string) (opt []byte, fits bool) {
	v := formatVars{circuit: acID, port: d.Port, mac: m.ClientMAC.String(), svlan: uint32(m.OuterVlan), cvlan: uint32(m.InnerVlan)}
	for _, sub := range []struct {
		code   byte
		format string
	}{{subCircuitID, d.CircuitIDFormat}, {subRemoteID, d.RemoteIDFormat}} {
		if sub.format == "" {
			continue
		}
		s := renderFormat(sub.format, v)
		if len(s) > dhcpv4.MaxOptionLen {
			return nil, false
		}
		opt = append(opt, sub.code, byte(len(s)))
		opt = append(opt, s...)
	}
	return opt, len(opt) <= dhcpv4.MaxOptionLen
}

const (
	subCircuitID = 1
	subRemoteID  = 2
)

// maxMessage is the largest DHCP payload the client accepts (rfc2132
// 9.10, else the 576 of rfc2131 2) less the IP and UDP headers: the
// budget option 82 must fit in (rfc3046 2.1, DH4-45), the same one
// Build applies to the echo.
func maxMessage(m *dhcpv4.Message) int {
	budget := int(m.MaxMessageSize)
	if budget < 576 {
		budget = 576
	}
	return budget - 28
}

// proxyLocal answers a renewal or an INFORM from the lease record under
// PROXY (DH4-58, DH4-15): the server engine with the client lease
// capped at the upstream's remaining lease (DH4-57). The reply goes
// back through the circuit as a served one does.
func (f *Frontend) proxyLocal(fctx *pipeline.FrameContext, m *dhcpv4.Message, d Delivery, bind pipeline.Binding, key string, now time.Time) {
	d.LeaseTime = cappedClientLease(d, bind, now)
	req := pipeline.AddressRequest{Key: key, Circuit: fctx.Trigger().ACID, ClientIdentity: m.ClientIdentity()}
	res := f.engine.Handle(now, req, m, d, fctx.Allocator())
	switch res.Event {
	case EventAck, EventInform:
		f.count("dhcpv4-proxy-answered-locally")
		f.reply(fctx, m, dhcpv4.TypeAck, res)
	case EventNak:
		f.reply(fctx, m, dhcpv4.TypeNak, res)
	default:
		f.drop("dropped")
		if f.log.Enabled(context.Background(), slog.LevelDebug) {
			f.log.Debug("dhcpv4 message dropped", "ac", fctx.Trigger().ACID, "key", key, "type", m.Type, "reason", res.Reason)
		}
	}
}

// cappedClientLease is the lease the proxy's client is given: the
// profile's client-lease, never past the upstream's expiry (DH4-57).
// At least one second, so a lease ending now is handed as a second
// rather than as the engine's "no lease".
func cappedClientLease(d Delivery, bind pipeline.Binding, now time.Time) uint32 {
	lease := d.ClientLease
	if !bind.UpstreamExpiresAt.IsZero() {
		if rem := bind.UpstreamExpiresAt.Sub(now); rem < time.Duration(lease)*time.Second {
			lease = uint32(rem / time.Second)
		}
	}
	if lease == 0 { // covskip: a local renewal runs before the upstream's T1, which grantOf keeps under its expiry
		lease = 1
	}
	return lease
}

// upstream relays one server reply redirected from the core side to
// its client (rfc1542 4.1.2): the transaction it belongs to, then under
// the key's serialization the lease it grants, the session it installs
// or ends, and the delivery per the broadcast flag.
func (f *Frontend) upstream(fctx *pipeline.FrameContext) {
	m, err := dhcpv4.ParseReply(fctx.Payload())
	if err != nil {
		f.drop("unparseable reply")
		f.sample.Warn("dhcpv4 reply not parseable", "err", err, "core_interface", fctx.Trigger().Circuit.GetCoreInterface())
		return
	}
	drop := func(reason string) {
		f.drop("relay dropped: " + reason)
		if f.log.Enabled(context.Background(), slog.LevelDebug) {
			f.log.Debug("dhcpv4 reply dropped", "mac", m.ClientMAC.String(), "type", m.Type, "giaddr", m.GatewayIP, "server", m.SourceIP, "reason", reason)
		}
	}
	// 1. Addressing (rfc1542 4.1.2; DH4-38): giaddr must be one of our
	// own, then the transaction by giaddr, chaddr and xid.
	if m.GatewayIP == nil || !f.ownsGateway(m.GatewayIP) {
		drop("reply for a foreign giaddr")
		return
	}
	lookup := func() (*transaction, bool) {
		tx, err := f.tx.get(context.Background(), m.GatewayIP, m.ClientMAC, m.Xid)
		if err == nil {
			return tx, true
		}
		if err == errNoTransaction {
			f.drop("reply for an unknown transaction")
			if f.log.Enabled(context.Background(), slog.LevelDebug) {
				f.log.Debug("dhcpv4 reply for an unknown transaction", "mac", m.ClientMAC.String(), "type", m.Type, "xid", m.Xid, "server", m.SourceIP)
			}
			return nil, false
		}
		f.drop("refused: transaction store")
		f.sample.Warn("dhcpv4 reply refused, transaction store", "err", err)
		return nil, false
	}
	tx, ok := lookup()
	if !ok {
		return
	}
	key := tx.Key
	server := m.SourceIP.String()
	now := f.now()
	err = fctx.Serialize(key, func() {
		// The record again, as the key's one holder. The read above was
		// for the key alone: two servers answer one request at once and
		// their replies run on two punt workers (ADR 0010's amendment of
		// 2026-12-10, point 17), so each read the record before the
		// other wrote its offer into it, and the later write took the
		// earlier offer out (tests/14, the proxied sessions).
		if tx, ok = lookup(); !ok {
			return
		}
		// Stage 2b for a reply from the core side: the attempt's or the
		// session's group from the record, so the reply leaves through
		// that group's active member (ADR 0065 point 3). An attempt
		// whose group left its circuit since the request went out is
		// placed afresh, by intent (pipeline.Place, the record's order).
		if !f.place(fctx, key) {
			return
		}
		d, reason := f.delivery(tx.AC)
		if reason != "" {
			f.drop("refused: " + reason)
			f.sample.Warn("dhcpv4 reply refused", "ac", tx.AC, "reason", reason)
			return
		}
		// The record outlives its timeout to be read as timed out
		// (recordLife); a reply does not.
		if tx.late(now, d.TransactionTimeout) {
			f.drop("reply after the transaction's timeout")
			return
		}
		// 2. Counters per server (DH4-64).
		f.relayServer(server, func(r *relayServer) { r.replies++; r.lastReply = now })
		if !slices.Contains(tx.Replied, server) {
			tx.Replied = append(tx.Replied, server)
		}
		gw := m.GatewayIP
		set := map[byte][]byte{}
		var strip map[byte]bool
		if tx.Inserted82 {
			// DH4-44: the echo of the option we added is ours to remove;
			// the access node's, forwarded untouched, stays for it.
			strip = map[byte]bool{dhcpv4.OptRelayAgent: true}
		}
		alloc := fctx.Allocator()
		req := pipeline.AddressRequest{Key: key, Circuit: tx.AC, ClientIdentity: tx.Identity}
		switch m.Type {
		case dhcpv4.TypeOffer:
			// 3. OFFER: under RELAY the offered address is the key's
			// offered lease until the transaction's timeout; under PROXY
			// the offer is recorded against its server and the reply
			// rewritten (ADR 0039 point 10, DH4-56, DH4-57).
			g, reason := grantOf(m, d, now)
			if reason != "" {
				drop(reason)
				return
			}
			if _, err := alloc.Grant(req, g, now.Add(d.TransactionTimeout)); err != nil {
				f.count("grant-failures")
				f.sample.Error("grant record failed", "key", key, "err", err)
				return
			}
			if tx.Mode == ModeProxy {
				if tx.Offers == nil {
					tx.Offers = map[string]string{}
				}
				tx.Offers[m.YourIP.String()] = g.Server.String()
				f.proxyRewrite(set, d, gw, cappedLease(d.ClientLease, m.LeaseTime))
			}
			if err := f.tx.update(context.Background(), tx); err != nil { // covskip: Redis dying between the get and this write under the same lock
				f.drop("refused: transaction store")
				f.sample.Warn("dhcpv4 reply refused, transaction store", "key", key, "err", err)
				return
			}
			f.deliver(fctx, tx, m, dhcpv4.Edit(m.Raw, set, strip), gw)
		case dhcpv4.TypeAck:
			if m.YourIP == nil {
				// 5. An INFORM's ACK (rfc2131 4.3.5): relayed to ciaddr.
				f.deliver(fctx, tx, m, dhcpv4.Edit(m.Raw, set, strip), gw)
				f.tx.end(context.Background(), tx)
				return
			}
			// 4. ACK: the grant with its upstream arm, bound with the
			// client's instants, the session installed (TR-459 4.5.6.1
			// step 15; DH4-54, DH4-59), then relayed.
			g, reason := grantOf(m, d, now)
			if reason != "" {
				drop(reason)
				return
			}
			if _, err := alloc.Grant(req, g, now.Add(d.TransactionTimeout)); err != nil {
				f.count("grant-failures")
				f.sample.Error("grant record failed", "key", key, "err", err)
				return
			}
			lease, t1, t2 := m.LeaseTime, m.RenewalT1, m.RebindingT2
			if tx.Mode == ModeProxy {
				lease = cappedLease(d.ClientLease, m.LeaseTime)
				t1, t2 = f.engine.timers(lease, d)
				f.proxyRewrite(set, d, gw, lease)
			} else if t1 == 0 || t2 == 0 {
				t1, t2 = f.engine.timers(lease, d)
			}
			expires := now.Add(time.Duration(lease) * time.Second)
			bound, err := alloc.Bind(key, expires, expires.Add(d.LeaseGrace), now.Add(time.Duration(t1)*time.Second), now.Add(time.Duration(t2)*time.Second))
			if err != nil {
				f.count("bind-failures")
				f.sample.Error("bind record failed", "key", key, "err", err)
				return
			}
			adm := tx.Admission
			if adm == nil {
				// A bound client's renewal: the Commit re-asserts the
				// same entity (idempotent), nothing is re-admitted.
				adm = &pipeline.Admission{SubscriberKey: key, ClientMAC: tx.MAC, Circuit: tx.AC}
			}
			ev := dhcpv4.Evidence{}
			if adm.Evidence.CircuitID != "" || adm.Evidence.RemoteID != "" {
				ev.AgentCircuitID, ev.AgentRemoteID, ev.Hostname = adm.Evidence.CircuitID, adm.Evidence.RemoteID, adm.Evidence.Hostname
			}
			var drew uint32
			fill := func(sc *journalv1.SessionContext) {
				sc.AccessProtocol = "IPOE"
				sc.Evidence = &journalv1.SessionContext_Dhcpv4{Dhcpv4: &journalv1.Dhcpv4Evidence{
					Profile: d.Profile, Hostname: ev.Hostname, AgentCircuitId: ev.AgentCircuitID, AgentRemoteId: ev.AgentRemoteID,
					// The client's REQUEST this ACK answers (ADR 0128).
					Request: tx.Request,
				}}
				// The router is the server's to name (rfc2132 3.5), and
				// the proxy rewrites none of it: the session can hold a
				// BFD session only when the one the client will use is
				// an address of this circuit's interface (bfd.go).
				drew = f.bfdIdentity(sc, d.ownGateway(m.Router))
			}
			if err := fctx.Commit(adm, f.slaacArm(fctx, key, tx.AC, adm, d, bound), fill); err != nil {
				f.bfdUnclaim(fctx, key, drew)
				f.count("install-failures")
				f.sample.Error("session install failed", "key", key, "err", err)
				return
			}
			f.tx.end(context.Background(), tx)
			f.deliver(fctx, tx, m, dhcpv4.Edit(m.Raw, set, strip), gw)
			if f.log.Enabled(context.Background(), slog.LevelDebug) {
				f.log.Debug("dhcp reply", "type", m.Type, "mac", tx.MAC, "ip", bound.Address.String(), "ac", tx.AC, "upstream", g.Server.String(), "mode", tx.Mode)
			}
		case dhcpv4.TypeNak:
			// 6. NAK (rfc2131 4.3.2; DH4-40, DH4-60): relayed as the
			// server addressed it, under PROXY with our identifier; a
			// bound session ends with Lost Service, an attempt is
			// abandoned and its offer released.
			if tx.Mode == ModeProxy {
				set[dhcpv4.OptServerID] = gw.To4()
			}
			f.deliver(fctx, tx, m, dhcpv4.Edit(m.Raw, set, strip), gw)
			f.tx.end(context.Background(), tx)
			if f.log.Enabled(context.Background(), slog.LevelDebug) {
				f.log.Debug("dhcp nak from upstream", "key", key, "ac", tx.AC, "server", server)
			}
			alloc.ReleaseArm(key, pipeline.ArmIPv4)
			if fctx.Installed(key) {
				if _, err := fctx.Reinstall(key, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE); err != nil {
					f.sample.Error("nak narrow failed", "key", key, "err", err)
				}
				return
			}
			f.abandon(fctx, key, tx.Admitted)
		}
	})
	if err != nil {
		f.drop("refused: lock")
		f.sample.Warn("dhcpv4 reply refused", "key", key, "err", err)
	}
}

// proxyRewrite is the proxy's view of a reply (DH4-56, DH4-57): our
// gateway as the server identifier, the capped client lease and the
// engine's timers over it (DH4-16).
func (f *Frontend) proxyRewrite(set map[byte][]byte, d Delivery, gw net.IP, lease uint32) {
	t1, t2 := f.engine.timers(lease, d)
	set[dhcpv4.OptServerID] = gw.To4()
	set[dhcpv4.OptLeaseTime] = dhcpv4.U32(lease)
	set[dhcpv4.OptRenewalT1] = dhcpv4.U32(t1)
	set[dhcpv4.OptRebindingT2] = dhcpv4.U32(t2)
}

// cappedLease is the client lease against an upstream's grant.
func cappedLease(clientLease, upstreamLease uint32) uint32 {
	if upstreamLease != 0 && upstreamLease < clientLease {
		return upstreamLease
	}
	return clientLease
}

// grantOf reads what an OFFER or ACK granted (rfc2131 4.3.1 Table 3):
// the address, its mask from option 1 (else the local subnet holding
// it, else a /32), the DNS servers, the circuit's instance, the server
// identifier and the lease instants, T1 from option 58 else half the
// lease (rfc2131 4.4.5).
func grantOf(m *dhcpv4.Message, d Delivery, now time.Time) (pipeline.Grant, string) {
	switch {
	case m.YourIP == nil:
		return pipeline.Grant{}, "reply without yiaddr"
	case m.ServerID == nil:
		return pipeline.Grant{}, "reply without a server identifier"
	case m.LeaseTime == 0:
		return pipeline.Grant{}, "reply without a lease time"
	}
	mask := m.SubnetMask
	if mask == nil {
		mask = net.CIDRMask(32, 32)
		for _, l := range d.Local {
			if subnet(l).Contains(m.YourIP) {
				mask = l.Mask
			}
		}
	}
	t1 := m.RenewalT1
	if t1 == 0 || t1 >= m.LeaseTime {
		t1 = m.LeaseTime / 2
	}
	return pipeline.Grant{
		Address: m.YourIP, Netmask: mask, DNS: m.DNS, NetworkInstance: d.NetworkInstance, Server: m.ServerID,
		ExpiresAt: now.Add(time.Duration(m.LeaseTime) * time.Second), RenewalAt: now.Add(time.Duration(t1) * time.Second),
	}, ""
}

// deliver relays a reply to its client (rfc1542 4.1.2; DH4-39): from
// giaddr, to the limited broadcast when the BROADCAST flag is set,
// else to yiaddr (ciaddr for an INFORM's ACK), UDP 67 to 68, through
// the circuit's active member with chaddr as the client MAC; the UP
// maps an IP broadcast to the link broadcast.
func (f *Frontend) deliver(fctx *pipeline.FrameContext, tx *transaction, m *dhcpv4.Message, raw []byte, gw net.IP) {
	dst := net.IPv4bcast
	switch {
	case m.Broadcast():
	case m.YourIP != nil:
		dst = m.YourIP
	case m.ClientIP != nil:
		dst = m.ClientIP
	}
	if err := fctx.Send(tx.circuitRef(), tx.MAC, dhcpv4.Datagram(gw, dst, dhcpv4.ServerPort, dhcpv4.ClientPort, raw)); err != nil {
		f.count("inject-failures")
		f.sample.Error("dhcp relayed reply inject failed", "err", err)
		return
	}
	f.count("dhcpv4-relayed-" + replyLeaf[m.Type])
}
