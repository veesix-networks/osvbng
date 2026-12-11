// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net"
	"slices"
	"time"
	"unicode"

	"google.golang.org/protobuf/encoding/protojson"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The DHCPv6 relay half of the frontend (ADR 0040 points 8 to 10;
// design/dhcpv6-ipoe.md, "RELAY and PROXY with the LDRA"): relay6 runs
// the client-to-server rules for a circuit whose profile says RELAY or
// PROXY, upstream6 the server-to-client rules for a Relay-reply
// redirected from the core side. Every rule cites rfc9915 19, rfc6221,
// rfc6939, rfc4649 or rfc4580 and names its ledger row; the engine,
// the stages and the core are the same for every mode (rule 6).

// proxyFloor is the remaining upstream valid lifetime at or below
// which the proxy stops answering a silent upstream's lease with
// shrinking lifetimes and answers with lifetimes 0 instead (ADR 0040
// point 10; the design's mechanism constant: REN_TIMEOUT is 10 s and
// one retransmission doubles it, so a shorter lease could not be
// renewed before it ended).
const proxyFloor = 30 * time.Second

// relay6 forwards one client message under RELAY or PROXY: the steps in
// the design doc's order, each counted when it drops. The trust and
// the family checks ran in handleDhcpv6.
func (f *Frontend) relay6(fctx *pipeline.FrameContext, m *dhcpv6.Message, d Delivery) {
	acID := fctx.Trigger().ACID
	mac := m.SrcMAC.String()
	key := fctx.Identify(mac)
	drop := func(reason string) {
		f.drop("dhcpv6 relay dropped: " + reason)
		if f.log.Enabled(context.Background(), slog.LevelDebug) {
			f.log.Debug("dhcpv6 relay dropped", "ac", acID, "mac", mac, "type", m.Type, "reason", reason)
		}
	}
	// 1. The chain (rfc9915 19.1.2, 7.6; DH6-141, DH6-259): a
	// Relay-forward whose hop-count is at or above HOP_COUNT_LIMIT is
	// discarded by a relay.
	if m.Relayed() && m.Relays[0].HopCount >= dhcpv6.HopCountLimit {
		drop("hop-count at the limit")
		return
	}
	// 2. Validation (16.x; DH6-32 to DH6-44, DH6-223): under RELAY a
	// message naming another server is forwarded (19.1.1); under PROXY
	// the Server Identifier is ours (ADR 0040 point 10).
	reason := dhcpv6.ValidateRelay(m)
	if d.Mode == ModeProxy {
		reason = dhcpv6.Validate(m, d.V6.ServerDUID)
	}
	if reason != "" {
		drop(reason)
		return
	}
	d6 := d.V6
	now := f.now()
	err := fctx.Serialize(key, func() {
		// Stage 2b (ADR 0065 point 3), before anything is forwarded.
		if !f.place(fctx, key) {
			return
		}
		d6 = f.forGroup(d6, fctx.Group())
		alloc := fctx.Allocator()
		bind, held := alloc.Lookup(key)
		held6 := held && (bind.NA != nil || bind.PD != nil)
		installed := fctx.Installed(key)
		// 5. The proxy's local answers (ADR 0040 point 10): a Renew or
		// Rebind for bound arms before the upstream's T1, an
		// Information-request, a Renew, Release or Decline for a key
		// holding no IPv6 arm (NoBinding from the engine, which the
		// client answers with a Request or a new Solicit).
		if d.Mode == ModeProxy {
			switch m.Type {
			case dhcpv6.TypeInfoRequest:
				f.proxyLocal6(fctx, m, d, d6, key)
				return
			case dhcpv6.TypeRenew, dhcpv6.TypeRebind:
				if !held6 {
					f.proxyLocal6(fctx, m, d, d6, key)
					return
				}
				if now.Before(upstreamRenewalAt(bind)) {
					f.count("dhcpv6-proxy-answered-locally")
					f.proxyLocal6(fctx, m, d, f.proxyDelivery(d6, bind, now, alloc, key), key)
					return
				}
				// After T1 the renewal goes upstream; when the
				// upstream stopped answering (the key's previous
				// renewal timed out unanswered) the client is answered
				// locally as well, with the shrinking lifetimes or,
				// at the floor, lifetimes 0.
				if prev, err := f.tx6.byKey(context.Background(), key); err == nil && prev.renewalTimedOut(now, d6.TransactionTimeout) {
					f.count("dhcpv6-proxy-answered-locally")
					f.proxyLocal6(fctx, m, d, f.proxyDelivery(d6, bind, now, alloc, key), key)
				}
			case dhcpv6.TypeRelease, dhcpv6.TypeDecline:
				if !held6 {
					f.proxyLocal6(fctx, m, d, d6, key)
					return
				}
			}
		}
		// 4. Admission (ADR 0040 points 2, 7 and 11; DH4-53's twin): a
		// Solicit, Request or Rebind on a key with no installed session,
		// once per establishment; the gate on every member.
		adm := &pipeline.Admission{SubscriberKey: key, ClientMAC: mac, Circuit: acID}
		admits := (m.Type == dhcpv6.TypeSolicit && !(installed && !held6)) ||
			((m.Type == dhcpv6.TypeRequest || m.Type == dhcpv6.TypeRebind) && !installed)
		switch {
		case admits:
			if !f.gate(fctx, acID, true, true) {
				return
			}
			var err error
			adm, err = fctx.Admit(key, mac, relayEvidence(m), pipeline.Credentials{})
			if err != nil {
				f.drop("refused: authenticate")
				f.sample.Warn("dhcpv6 admission refused", "ac", acID, "key", key, "err", err)
				return
			}
			// ADR 0040 point 7 (DH4-63's twin): the upstream allocates;
			// an address, prefix or pool the provider chose is counted
			// and never applied nor sent upstream as a hint.
			if adm.IPv6Address != nil || adm.DelegatedPrefix != nil || adm.IPv6Pool != "" || adm.PDPool != "" {
				f.drop("framed address ignored under relay")
				f.sample.Warn("framed ipv6 address from aaa ignored, the upstream allocates under "+d.Mode, "ac", acID, "key", key, "address", adm.IPv6Address, "prefix", adm.DelegatedPrefix, "pool", adm.IPv6Pool, "pd_pool", adm.PDPool)
				adm.IPv6Address, adm.DelegatedPrefix, adm.IPv6Pool, adm.PDPool = nil, nil, "", ""
			}
		case installed:
			if a, ok := fctx.Admitted(key); ok {
				adm = a
			}
		}
		// 6. The proxy's identifier (ADR 0040 point 10; DH4-56's twin):
		// the client names our DUID; the forward names the upstream's,
		// the one that advertised the requested address or prefix for a
		// Request, the lease record's for a Renew, Release or Decline.
		raw := m.Raw
		if d.Mode == ModeProxy {
			switch m.Type {
			case dhcpv6.TypeRequest:
				upstream := ""
				if prev, err := f.tx6.byKey(context.Background(), key); err == nil {
					for _, want := range requested6(m) {
						if s := prev.Offers6[want]; s != "" {
							upstream = s
						}
					}
				}
				if upstream == "" {
					drop("request for an address no upstream advertised")
					f.abandon(fctx, key, admits)
					return
				}
				raw = rewriteServerID(raw, upstream)
			case dhcpv6.TypeRenew, dhcpv6.TypeRebind, dhcpv6.TypeRelease, dhcpv6.TypeDecline:
				if up := upstreamDUID(bind); up != nil && len(m.ServerID) > 0 {
					raw = rewriteServerID(raw, hex.EncodeToString(up))
				}
			}
		}
		// 7. The transaction, before the forward, for every message a
		// server answers, Release and Decline included (18.3.7, 18.3.8).
		ref, _ := protojson.Marshal(fctx.Trigger().Circuit)
		tx := &transaction{
			Key: key, AC: acID, Mode: d.Mode, Gateway: d6.Gateway.String(), MAC: mac, Xid: m.XID, Peer: m.SrcIP.String(),
			DUID: hex.EncodeToString(m.ClientID), LinkLocal: clientLinkLocal(m).String(), Type: m.Type, Relayed: m.Relayed(),
			Hostname: m.ClientFQDN, VendorClass: m.VendorClass,
			Circuit: json.RawMessage(ref), Admitted: admits, Admission: adm, Started: now,
		}
		if !admits {
			tx.Admission = nil
		}
		for _, s := range d6.Servers {
			tx.Servers = append(tx.Servers, s.String())
		}
		timedOut, err := f.tx6.begin(context.Background(), tx, d6.TransactionTimeout, d6.TransactionTimeout)
		if err != nil {
			f.drop("refused: transaction store")
			f.sample.Warn("dhcpv6 relay refused, transaction store", "ac", acID, "key", key, "err", err)
			f.abandon(fctx, key, admits)
			return
		}
		for _, s := range timedOut {
			f.relayServer(s, func(r *relayServer) { r.timeouts++ })
		}
		// 8. The forward (19.1, 19.1.1, 19.1.2, 21.10, 21.18; rfc6939 5;
		// rfc4649 4; rfc4580 3; DH6-5, DH6-138 to DH6-140, DH6-142,
		// DH6-149, DH6-182, DH6-183, DH6-187, DH6-190, DH6-224, DH6-260,
		// DH6-261, DH6-263; TR-459 R-45, R-50, R-55).
		fw, link := f.relayForward(m, d, acID, raw)
		if len(fw) > dhcpv6.RelayBudget {
			// rfc6221 5.3.1 (DH6-240): what would exceed the outgoing
			// MTU is discarded and logged.
			f.drop("dhcpv6 relay-forward too large")
			f.sample.Warn("dhcpv6 relay-forward over the budget, dropped", "ac", acID, "key", key, "bytes", len(fw), "budget", dhcpv6.RelayBudget)
			f.tx6.end(context.Background(), tx)
			f.abandon(fctx, key, admits)
			return
		}
		for _, server := range d6.Servers {
			if err := fctx.Route(d.NetworkInstance, dhcpv6.Datagram(d6.Gateway, server, dhcpv6.ServerPort, dhcpv6.ServerPort, fw)); err != nil {
				f.count("dhcpv6-forward-failures")
				f.sample.Error("dhcpv6 relay forward failed", "ac", acID, "key", key, "server", server, "err", err)
				continue
			}
			f.relayServer(server.String(), func(r *relayServer) { r.forwarded++ })
		}
		if f.log.Enabled(context.Background(), slog.LevelDebug) {
			f.log.Debug("dhcpv6 relayed", "ac", acID, "key", key, "type", m.Type, "mode", d.Mode, "link_address", link.String(), "servers", len(d6.Servers), "ldra", m.Relayed())
		}
		// 9. Endings on the way up (18.3.7, 18.3.8; DH6-121, DH6-123): the
		// named arms are freed and the session narrowed or ended; the
		// upstream's Reply is relayed when it arrives.
		switch m.Type {
		case dhcpv6.TypeRelease:
			f.count("dhcpv6-releases")
			if f.log.Enabled(context.Background(), slog.LevelDebug) {
				f.log.Debug("dhcpv6 release", "ac", acID, "key", key, "reason", "forwarded upstream under "+d.Mode)
			}
			f.freeNamedArms(alloc, key, bind, m)
			if _, err := fctx.Reinstall(key, journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST); err != nil {
				f.sample.Error("release narrow failed", "key", key, "err", err)
			}
		case dhcpv6.TypeDecline:
			f.count("dhcpv6-declines")
			f.sample.Error("ipv6 address declined by subscriber, forwarded upstream", "ac", acID, "key", key)
			if held && bind.NA != nil {
				alloc.ReleaseArm(key, pipeline.ArmNA)
			}
			if _, err := fctx.Reinstall(key, journalv1.TerminateCause_TERMINATE_CAUSE_USER_ERROR); err != nil {
				f.sample.Error("decline narrow failed", "key", key, "err", err)
			}
		}
	})
	if err != nil {
		f.drop("refused: lock")
		f.sample.Warn("dhcpv6 frame refused", "ac", acID, "key", key, "err", err)
	}
}

// relayForward renders our Relay-forward (19.1.1, 19.1.2): hop-count 0
// for a client message, the received hop-count plus one for a chain;
// link-address the group's IPv6 gateway, or the unspecified address
// when the received Relay-forward's source is itself a GUA or ULA
// (19.1.2's first branch); peer-address the datagram's source; the
// Relay Message the message as received; Interface-Id always, the
// portable circuit id; Remote-ID and Subscriber-ID by format; option
// 79 by the leaf, for a client's own message only (rfc6939 5). The
// link-address used is returned for the log.
func (f *Frontend) relayForward(m *dhcpv6.Message, d Delivery, acID string, raw []byte) ([]byte, net.IP) {
	d6 := d.V6
	var hop uint8
	link := d6.Gateway
	if m.Relayed() {
		hop = m.Relays[0].HopCount + 1
		if m.SrcIP.IsGlobalUnicast() {
			link = net.IPv6unspecified
		}
	}
	opts := [][]byte{dhcpv6.Option(dhcpv6.OptInterfaceID, []byte(acID))}
	v := formatVars{circuit: acID, port: d.Port, mac: m.SrcMAC.String(), svlan: uint32(m.OuterVlan), cvlan: uint32(m.InnerVlan)}
	inserted := false
	if d6.RemoteIDFormat != "" {
		opts = append(opts, dhcpv6.RemoteIDOption(dhcpv6.VeesixEnterprise, []byte(renderFormat(d6.RemoteIDFormat, v))))
		inserted = true
	}
	if d6.SubscriberIDFormat != "" {
		opts = append(opts, dhcpv6.Option(dhcpv6.OptSubscriberID, []byte(renderFormat(d6.SubscriberIDFormat, v))))
		inserted = true
	}
	if d6.ClientLinkLayer && !m.Relayed() {
		opts = append(opts, dhcpv6.ClientLinkLayerOption(m.SrcMAC))
		inserted = true
	}
	if inserted {
		f.count("dhcpv6-relay-options-inserted")
	}
	return dhcpv6.RelayForward(hop, link, m.SrcIP, raw, opts...), link
}

// relayEvidence is the Authenticate stage's evidence from the relay
// level closest to the client (rfc6939 6's reading, Kea's
// RELAY_GET_FIRST): its Interface-Id as the circuit id and the
// remote-id field of its Remote-ID (rfc4649 3) as the remote id, each
// opaque, as text when printable and as hex otherwise (21.18, rfc4649
// 5, rfc6221 5.3.2: never parsed); the Client FQDN as the hostname. A
// bare message carries no line id.
func relayEvidence(m *dhcpv6.Message) pipeline.Evidence {
	ev := pipeline.Evidence{Hostname: m.ClientFQDN}
	if !m.Relayed() {
		return ev
	}
	inner := m.Relays[len(m.Relays)-1]
	ev.CircuitID = opaqueText(inner.InterfaceID)
	ev.RemoteID = opaqueText(inner.RemoteIDText())
	return ev
}

// opaqueText renders an opaque identifier for a username format: the
// bytes as text when every one is printable ASCII, else as hex.
func opaqueText(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	for _, c := range b {
		if c > unicode.MaxASCII || !unicode.IsPrint(rune(c)) {
			return hex.EncodeToString(b)
		}
	}
	return string(b)
}

// clientLinkLocal is the client's own link-local: the datagram's
// source for a bare message, the innermost relay level's peer-address
// behind an LDRA (rfc6221 6.1 copies the client's source there).
func clientLinkLocal(m *dhcpv6.Message) net.IP {
	if m.Relayed() {
		return m.Relays[len(m.Relays)-1].PeerAddress
	}
	return m.SrcIP
}

// requested6 is what a Request asks for, as the offers map keys it:
// the IA_NA address and the IA_PD prefix.
func requested6(m *dhcpv6.Message) []string {
	var out []string
	if len(m.IANA) > 0 && len(m.IANA[0].Addresses) > 0 {
		out = append(out, m.IANA[0].Addresses[0].Address.String())
	}
	if len(m.IAPD) > 0 && len(m.IAPD[0].Prefixes) > 0 {
		out = append(out, m.IAPD[0].Prefixes[0].Prefix.String())
	}
	return out
}

// rewriteServerID replaces the Server Identifier of the innermost
// message, inside its chain when relayed: the proxy's swap to the
// upstream's DUID (ADR 0040 point 10). Only the Server Identifier
// changes; an LDRA's levels are rebuilt around the edited message with
// their options verbatim.
func rewriteServerID(raw []byte, duidHex string) []byte {
	duid, err := hex.DecodeString(duidHex)
	if err != nil { // covskip: the record holds what EncodeToString wrote
		return raw
	}
	m, err := dhcpv6.ParseMessage(raw)
	if err != nil { // covskip: raw parsed once already
		return raw
	}
	inner := raw
	if m.Relayed() {
		inner = m.Relays[len(m.Relays)-1].Message
	}
	edited := dhcpv6.Rewrite(inner, func(code uint16, _ []byte) ([]byte, bool) {
		if code == dhcpv6.OptServerID {
			return duid, true
		}
		return nil, true
	}, nil)
	for i := len(m.Relays) - 1; i >= 0; i-- {
		level := m.Relays[i]
		edited = dhcpv6.RelayForward(level.HopCount, level.LinkAddress, level.PeerAddress, edited, relayOptions(level)...)
	}
	return edited
}

// relayOptions is a received level's options other than the Relay
// Message, for rebuilding the level as received.
func relayOptions(level dhcpv6.Relay) [][]byte {
	var opts [][]byte
	if level.InterfaceID != nil {
		opts = append(opts, dhcpv6.Option(dhcpv6.OptInterfaceID, level.InterfaceID))
	}
	if level.RemoteID != nil {
		opts = append(opts, dhcpv6.Option(dhcpv6.OptRemoteID, level.RemoteID))
	}
	if level.SubscriberID != nil {
		opts = append(opts, dhcpv6.Option(dhcpv6.OptSubscriberID, level.SubscriberID))
	}
	if level.ClientLinkLayer != nil {
		opts = append(opts, dhcpv6.Option(dhcpv6.OptClientLinkLayer, level.ClientLinkLayer))
	}
	if len(level.Extra) > 0 {
		opts = append(opts, level.Extra)
	}
	return opts
}

// upstreamDUID is the upstream server's DUID held on the key's IPv6
// arms, nil when none.
func upstreamDUID(b pipeline.Binding) []byte {
	if b.NA != nil && b.NA.UpstreamDUID != nil {
		return b.NA.UpstreamDUID
	}
	if b.PD != nil && b.PD.UpstreamDUID != nil {
		return b.PD.UpstreamDUID
	}
	return nil
}

// upstreamRenewalAt is the earliest upstream T1 of the key's IPv6
// arms: before it a proxied renewal is answered locally.
func upstreamRenewalAt(b pipeline.Binding) time.Time {
	var at time.Time
	for _, arm := range []*pipeline.Lease6{b.NA, b.PD} {
		if arm != nil && !arm.UpstreamRenewalAt.IsZero() && (at.IsZero() || arm.UpstreamRenewalAt.Before(at)) {
			at = arm.UpstreamRenewalAt
		}
	}
	return at
}

// renewalTimedOut: the record is a renewal's that no server answered
// within the timeout, the upstream being silent.
func (tx *transaction) renewalTimedOut(now time.Time, timeout time.Duration) bool {
	return (tx.Type == dhcpv6.TypeRenew || tx.Type == dhcpv6.TypeRebind) && len(tx.Replied) == 0 && !now.Before(tx.Started.Add(timeout))
}

// proxyDelivery is the engine's Delivery for a local answer under
// PROXY (ADR 0040 point 10): the client's valid lifetime is the
// profile's client-lease capped at the upstream's remaining valid
// lifetime, its preferred lifetime the profile's preferred-lifetime
// capped at the valid lifetime and at the upstream's remaining
// preferred lifetime, so the lifetimes shrink while the upstream stays
// silent; at or below the floor the arms are retired, so the engine
// answers with lifetimes 0 and frees them (18.3.4) and the client
// Solicits anew, never NoBinding and never UnspecFail.
func (f *Frontend) proxyDelivery(d6 dhcpv6.Delivery, b pipeline.Binding, now time.Time, alloc pipeline.Allocator, key string) dhcpv6.Delivery {
	remValid, remPreferred := time.Duration(-1), time.Duration(-1)
	for _, arm := range []*pipeline.Lease6{b.NA, b.PD} {
		if arm == nil || !arm.Bound {
			continue
		}
		if !arm.UpstreamExpiresAt.IsZero() {
			if r := arm.UpstreamExpiresAt.Sub(now); remValid < 0 || r < remValid {
				remValid = r
			}
		}
		if !arm.UpstreamPreferredUntil.IsZero() {
			if r := arm.UpstreamPreferredUntil.Sub(now); remPreferred < 0 || r < remPreferred {
				remPreferred = r
			}
		}
	}
	if remValid >= 0 && remValid <= proxyFloor {
		f.count("dhcpv6-proxy-retired")
		for _, arm := range []struct {
			l *pipeline.Lease6
			a pipeline.Arm
		}{{b.NA, pipeline.ArmNA}, {b.PD, pipeline.ArmPD}} {
			if arm.l != nil && arm.l.Bound {
				alloc.RetireArm(key, arm.a)
			}
		}
		return d6
	}
	d6.Preferred, d6.Valid = proxyLifetimes(d6, remPreferred, remValid)
	return d6
}

// proxyLifetimes is the cap of ADR 0040 point 10 in seconds: valid is
// client-lease capped at the upstream's remaining valid lifetime (a
// negative remainder means unknown), preferred the profile's preferred
// lifetime capped at valid and at the upstream's remaining preferred
// lifetime; never below one second, so a lease ending now is handed
// as a second rather than as the engine's "no lease".
func proxyLifetimes(d6 dhcpv6.Delivery, remPreferred, remValid time.Duration) (preferred, valid uint32) {
	valid = d6.ClientLease
	if remValid >= 0 && uint32(remValid/time.Second) < valid {
		valid = uint32(remValid / time.Second)
	}
	preferred = d6.Preferred
	if preferred > valid {
		preferred = valid
	}
	if remPreferred >= 0 && uint32(remPreferred/time.Second) < preferred {
		preferred = uint32(remPreferred / time.Second)
	}
	if valid == 0 {
		valid = 1
	}
	if preferred == 0 {
		preferred = 1
	}
	return preferred, valid
}

// proxyCaps is the proxy's rewrite of an upstream IA's lifetimes (ADR
// 0040 point 10): the client's preferred and valid lifetimes against
// the upstream's, and T1, T2 as the profile's fractions of the capped
// preferred lifetime.
func proxyCaps(d6 dhcpv6.Delivery) func(p, v uint32) (uint32, uint32, uint32, uint32) {
	return func(p, v uint32) (uint32, uint32, uint32, uint32) {
		if p == 0 && v == 0 {
			// Lifetimes 0 are the upstream ending the lease (18.3.4):
			// passed through as they are.
			return 0, 0, 0, 0
		}
		cp, cv := proxyLifetimes(d6, time.Duration(p)*time.Second, time.Duration(v)*time.Second)
		cd := d6
		cd.Preferred, cd.Valid = cp, cv
		_, _, t1, t2 := dhcpv6.Timers(cd)
		return cp, cv, t1, t2
	}
}

// proxyLocal6 answers a message from the lease record under PROXY: the
// server engine with our DUID and the capped lifetimes; the outcome is
// the SERVER path's (an install, a narrowing).
func (f *Frontend) proxyLocal6(fctx *pipeline.FrameContext, m *dhcpv6.Message, d Delivery, d6 dhcpv6.Delivery, key string) {
	req := pipeline.AddressRequest{Key: key, Circuit: fctx.Trigger().ACID, SubscriberProfile: fctx.Trigger().SubscriberProfile}
	adm := &pipeline.Admission{SubscriberKey: key, ClientMAC: m.SrcMAC.String(), Circuit: fctx.Trigger().ACID}
	if a, ok := fctx.Admitted(key); ok {
		adm = a
	}
	res := f.engine6.Handle(f.now(), req, m, d6, fctx.Allocator())
	f.act6(fctx, m, d, d6, adm, false, key, res)
}

// freeNamedArms frees the arms a Release names (18.3.7) on the way up.
func (f *Frontend) freeNamedArms(alloc pipeline.Allocator, key string, b pipeline.Binding, m *dhcpv6.Message) {
	if b.NA != nil && len(m.IANA) > 0 {
		alloc.ReleaseArm(key, pipeline.ArmNA)
	}
	if b.PD != nil && len(m.IAPD) > 0 {
		alloc.ReleaseArm(key, pipeline.ArmPD)
	}
}

// upstream6 relays one server's Relay-reply redirected from the core
// side to its client (19.2, 19.3): the record it belongs to, then under
// the key's serialization the arms it grants, the session it installs
// or ends, and the delivery one level down.
func (f *Frontend) upstream6(fctx *pipeline.FrameContext) {
	// The punt is the frame as the uplink received it; a server answers
	// a relay on 547 (7.2), which is what Parse accepts.
	m, err := dhcpv6.Parse(fctx.Payload())
	if err != nil {
		f.drop("dhcpv6 unparseable reply")
		f.sample.Warn("dhcpv6 reply not parseable", "err", err, "core_interface", fctx.Trigger().Circuit.GetCoreInterface())
		return
	}
	src := m.SrcIP
	drop := func(reason string) {
		f.drop("dhcpv6 relay dropped: " + reason)
		if f.log.Enabled(context.Background(), slog.LevelDebug) {
			f.log.Debug("dhcpv6 reply dropped", "type", m.Type, "server", src, "reason", reason)
		}
	}
	// 1. Addressing (9.2, 16.14, 19.2; DH6-6, DH6-146, DH6-264,
	// DH6-266): a Relay-reply whose outermost link-address is one of
	// our gateways, then the record by link-address, peer-address and
	// the inner transaction-id, whose DUID the inner Client Identifier
	// must match.
	if !m.Relayed() || m.Relays[0].Type != dhcpv6.TypeRelayRepl {
		drop("not a relay-reply")
		return
	}
	outer := m.Relays[0]
	// The record's gateway is the forward's source, which is also the
	// link-address we set, except when the received Relay-forward came
	// from a global source and 19.1.2 had us set link-address 0: the
	// server copies the zero back (9.2) and answers the forward's
	// source (18.3.10), so the datagram's destination names the gateway
	// then.
	gateway := outer.LinkAddress
	if gateway.IsUnspecified() {
		gateway = m.DstIP
	}
	if !f.ownsGateway(gateway) {
		drop("relay-reply for a foreign link-address")
		return
	}
	lookup := func() (*transaction, bool) {
		tx, err := f.tx6.get6(context.Background(), gateway, outer.PeerAddress, m.XID)
		if err != nil {
			if err == errNoTransaction {
				f.drop("dhcpv6 reply for an unknown transaction")
				if f.log.Enabled(context.Background(), slog.LevelDebug) {
					f.log.Debug("dhcpv6 reply for an unknown transaction", "type", m.Type, "xid", m.XID, "peer", outer.PeerAddress, "server", src)
				}
				return nil, false
			}
			f.drop("refused: transaction store")
			f.sample.Warn("dhcpv6 reply refused, transaction store", "err", err)
			return nil, false
		}
		if hex.EncodeToString(m.ClientID) != tx.DUID {
			drop("client identifier is not the transaction's")
			return nil, false
		}
		return tx, true
	}
	tx, ok := lookup()
	if !ok {
		return
	}
	key := tx.Key
	server := src.String()
	now := f.now()
	err = fctx.Serialize(key, func() {
		// The record again, as the key's one holder: the read above was
		// for the key alone, and another server's reply to the same
		// request may have written the record since (relay.go, upstream).
		if tx, ok = lookup(); !ok {
			return
		}
		d, reason := f.delivery(tx.AC)
		if reason != "" {
			f.drop("refused: " + reason)
			f.sample.Warn("dhcpv6 reply refused", "ac", tx.AC, "reason", reason)
			return
		}
		// Stage 2b for a reply from the core side: the group from the
		// record, whose active member the reply leaves through and
		// whose link-local a Relay-reply is sourced from. An attempt
		// whose group left its circuit since the request went out is
		// placed afresh, by intent (pipeline.Place, the record's order).
		if !f.place(fctx, key) {
			return
		}
		d6 := f.forGroup(d.V6, fctx.Group())
		// 2. Counters per server.
		f.relayServer(server, func(r *relayServer) { r.replies++; r.lastReply = now })
		if !slices.Contains(tx.Replied, server) {
			tx.Replied = append(tx.Replied, server)
		}
		alloc := fctx.Allocator()
		req := pipeline.AddressRequest{Key: key, Circuit: tx.AC}
		inner := outer.Message
		switch {
		case m.Type == dhcpv6.TypeAdvertise:
			// 3. Advertise (18.2.9; ADR 0040 point 10): the offered arms
			// recorded until the transaction's timeout; under PROXY the
			// offers kept and the message rewritten; every Advertise
			// relayed.
			if g := grant6Of(m, d, now); g.NA != nil || g.PD != nil {
				if _, err := alloc.Grant6(req, g, now.Add(d6.TransactionTimeout)); err != nil {
					f.count("grant-failures")
					f.sample.Error("grant record failed", "key", key, "err", err)
					return
				}
				if tx.Mode == ModeProxy {
					if tx.Offers6 == nil {
						tx.Offers6 = map[string]string{}
					}
					for _, k := range grantedKeys(g) {
						tx.Offers6[k] = hex.EncodeToString(m.ServerID)
					}
				}
			}
			if tx.Mode == ModeProxy {
				inner = f.proxyRewrite6(m, d6)
			}
			if err := f.tx6.update(context.Background(), tx); err != nil { // covskip: Redis dying between the get and this write under the same lock
				f.drop("refused: transaction store")
				f.sample.Warn("dhcpv6 reply refused, transaction store", "key", key, "err", err)
				return
			}
			f.deliver6(fctx, tx, d6, inner, "advertise")
		case m.Type == dhcpv6.TypeReply && (tx.Type == dhcpv6.TypeSolicit || tx.Type == dhcpv6.TypeRequest || tx.Type == dhcpv6.TypeRenew || tx.Type == dhcpv6.TypeRebind):
			// 4. Reply with IAs (18.3.1, 18.3.2, 18.3.4, 18.3.5; TR-459
			// 4.5.6.1 step 15): the grant with its upstream arm, bound
			// with the client's instants, the session installed, then
			// relayed; an arm answered with lifetimes 0 is freed and the
			// session narrowed or ended with Lost Service.
			g := grant6Of(m, d, now)
			if tx.Mode == ModeProxy {
				inner = f.proxyRewrite6(m, d6)
			}
			retired := retiredArms(m, alloc, key)
			if g.NA == nil && g.PD == nil {
				f.deliver6(fctx, tx, d6, inner, "reply")
				f.tx6.end(context.Background(), tx)
				f.retire6(fctx, alloc, key, retired, tx)
				if len(retired) == 0 && tx.Admitted {
					// A Reply granting nothing to an attempt: abandoned.
					bind, held := alloc.Lookup(key)
					if !held || (bind.NA == nil && bind.PD == nil) {
						fctx.Abandon(key)
					}
				}
				return
			}
			if _, err := alloc.Grant6(req, g, now.Add(d6.TransactionTimeout)); err != nil {
				f.count("grant-failures")
				f.sample.Error("grant record failed", "key", key, "err", err)
				return
			}
			l := clientLifetimes(g, d6, tx.Mode, now)
			bound, err := alloc.Bind6(key, g.NA != nil, g.PD != nil, l)
			if err != nil {
				f.count("bind-failures")
				f.sample.Error("bind record failed", "key", key, "err", err)
				return
			}
			adm := tx.Admission
			if adm == nil {
				if a, ok := fctx.Admitted(key); ok {
					adm = a
				} else {
					// A bound client's renewal: the Commit re-asserts the
					// same entity (idempotent), nothing is re-admitted.
					adm = &pipeline.Admission{SubscriberKey: key, ClientMAC: tx.MAC, Circuit: tx.AC}
				}
			}
			ev := &journalv1.Dhcpv6Evidence{Profile: d.Profile, Duid: tx.DUID, LinkLocal: tx.LinkLocal, Hostname: tx.Hostname, VendorClass: tx.VendorClass}
			if bound.NA != nil {
				ev.IaidNa = bound.NA.IAID
			}
			if bound.PD != nil {
				ev.IaidPd = bound.PD.IAID
			}
			fill := func(sc *journalv1.SessionContext) {
				sc.AccessProtocol = "IPOE"
				sc.Dhcpv6 = ev
			}
			if err := fctx.Commit(adm, f.slaacArm(fctx, key, tx.AC, adm, d, bound), fill); err != nil {
				f.count("install-failures")
				f.sample.Error("session install failed", "key", key, "err", err)
				return
			}
			f.tx6.end(context.Background(), tx)
			f.deliver6(fctx, tx, d6, inner, "reply")
			f.retire6(fctx, alloc, key, retired, tx)
			if f.log.Enabled(context.Background(), slog.LevelDebug) {
				attrs := []any{"type", "reply", "mac", tx.MAC, "ac", tx.AC, "upstream", hex.EncodeToString(m.ServerID), "mode", tx.Mode}
				if bound.NA != nil {
					attrs = append(attrs, "ipv6", bound.NA.Address.String())
				}
				if bound.PD != nil {
					attrs = append(attrs, "prefix", bound.PD.Prefix.String())
				}
				f.log.Debug("dhcpv6 reply", attrs...)
			}
		case m.Type == dhcpv6.TypeReply:
			// 5. The Reply to a Release, Decline, Confirm or
			// Information-request (18.3.3, 18.3.6 to 18.3.8): relayed,
			// the record ended, nothing granted.
			if tx.Mode == ModeProxy {
				inner = f.proxyRewrite6(m, d6)
			}
			f.deliver6(fctx, tx, d6, inner, "reply")
			f.tx6.end(context.Background(), tx)
		default:
			drop("unexpected message type from the server side")
		}
	})
	if err != nil {
		f.drop("refused: lock")
		f.sample.Warn("dhcpv6 reply refused", "key", key, "err", err)
	}
}

// retire6 frees the arms the upstream ended (lifetimes 0, 18.3.4) and
// narrows or ends the session with Lost Service; nothing when none.
func (f *Frontend) retire6(fctx *pipeline.FrameContext, alloc pipeline.Allocator, key string, arms []pipeline.Arm, tx *transaction) {
	if len(arms) == 0 {
		return
	}
	for _, a := range arms {
		alloc.ReleaseArm(key, a)
	}
	if f.log.Enabled(context.Background(), slog.LevelDebug) {
		f.log.Debug("dhcpv6 lease ended by the upstream", "key", key, "ac", tx.AC, "arms", armNames(arms))
	}
	if fctx.Installed(key) {
		if _, err := fctx.Reinstall(key, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE); err != nil {
			f.sample.Error("lost service narrow failed", "key", key, "err", err)
		}
		return
	}
	f.abandon(fctx, key, tx.Admitted)
}

// retiredArms is the bound arms a Reply answers with lifetimes 0
// (18.3.4: the server ended the lease).
func retiredArms(m *dhcpv6.Message, alloc pipeline.Allocator, key string) []pipeline.Arm {
	b, held := alloc.Lookup(key)
	if !held {
		return nil
	}
	var out []pipeline.Arm
	if b.NA != nil && b.NA.Bound && len(m.IANA) > 0 && len(m.IANA[0].Addresses) > 0 && m.IANA[0].Addresses[0].Valid == 0 && m.IANA[0].Addresses[0].Address.Equal(b.NA.Address) {
		out = append(out, pipeline.ArmNA)
	}
	if b.PD != nil && b.PD.Bound && len(m.IAPD) > 0 && len(m.IAPD[0].Prefixes) > 0 && m.IAPD[0].Prefixes[0].Valid == 0 && b.PD.Prefix != nil && m.IAPD[0].Prefixes[0].Prefix.String() == b.PD.Prefix.String() {
		out = append(out, pipeline.ArmPD)
	}
	return out
}

// grant6Of reads what an Advertise or Reply grants (21.4, 21.6, 21.21,
// 21.22): the first IA_NA's address and the first IA_PD's prefix when
// the IA carries no status and the lifetimes are not zero, with the
// upstream's instants (T1 half the preferred lifetime when 0 or past
// it, T2 0.8 of it likewise), the server's DUID and the circuit's
// instance.
func grant6Of(m *dhcpv6.Message, d Delivery, now time.Time) pipeline.Grant6 {
	g := pipeline.Grant6{Server: m.ServerID, NetworkInstance: d.NetworkInstance, DNS: m.DNS}
	instants := func(iaid, t1, t2, preferred, valid uint32) pipeline.Grant6Arm {
		if t1 == 0 || t1 >= preferred {
			t1 = preferred / 2
		}
		if t2 == 0 || t2 >= preferred || t2 < t1 {
			t2 = uint32(uint64(preferred) * 4 / 5)
		}
		sec := func(v uint32) time.Time { return now.Add(time.Duration(v) * time.Second) }
		return pipeline.Grant6Arm{IAID: iaid, DUID: m.ClientID, PreferredUntil: sec(preferred), ExpiresAt: sec(valid), RenewalAt: sec(t1), RebindingAt: sec(t2)}
	}
	if len(m.IANA) > 0 && m.IANA[0].Status == nil && len(m.IANA[0].Addresses) > 0 {
		a := m.IANA[0].Addresses[0]
		if a.Status == nil && a.Valid > 0 {
			arm := instants(m.IANA[0].IAID, m.IANA[0].T1, m.IANA[0].T2, a.Preferred, a.Valid)
			arm.Address = a.Address
			g.NA = &arm
		}
	}
	if len(m.IAPD) > 0 && m.IAPD[0].Status == nil && len(m.IAPD[0].Prefixes) > 0 {
		p := m.IAPD[0].Prefixes[0]
		if p.Status == nil && p.Valid > 0 {
			arm := instants(m.IAPD[0].IAID, m.IAPD[0].T1, m.IAPD[0].T2, p.Preferred, p.Valid)
			arm.Prefix = p.Prefix
			g.PD = &arm
		}
	}
	return g
}

// grantedKeys names a grant's arms as the offers map keys them.
func grantedKeys(g pipeline.Grant6) []string {
	var out []string
	if g.NA != nil {
		out = append(out, g.NA.Address.String())
	}
	if g.PD != nil {
		out = append(out, g.PD.Prefix.String())
	}
	return out
}

// clientLifetimes is what Bind6 commits for a granted key: under RELAY
// the upstream's own instants (19.2: the message is not modified), the
// release instant the valid lifetime's end; under PROXY the capped
// client lease with the profile's fractions (ADR 0040 point 10).
func clientLifetimes(g pipeline.Grant6, d6 dhcpv6.Delivery, mode string, now time.Time) pipeline.Lifetimes6 {
	arm := g.NA
	if arm == nil {
		arm = g.PD
	}
	if mode != ModeProxy {
		return pipeline.Lifetimes6{PreferredUntil: arm.PreferredUntil, ExpiresAt: arm.ExpiresAt, ReleaseAt: arm.ExpiresAt, RenewalAt: arm.RenewalAt, RebindingAt: arm.RebindingAt}
	}
	preferred, valid := proxyLifetimes(d6, arm.PreferredUntil.Sub(now), arm.ExpiresAt.Sub(now))
	cd := d6
	cd.Preferred, cd.Valid = preferred, valid
	_, _, t1, t2 := dhcpv6.Timers(cd)
	sec := func(v uint32) time.Time { return now.Add(time.Duration(v) * time.Second) }
	return pipeline.Lifetimes6{PreferredUntil: sec(preferred), ExpiresAt: sec(valid), ReleaseAt: sec(valid), RenewalAt: sec(t1), RebindingAt: sec(t2)}
}

// proxyRewrite6 is the proxy's view of an upstream Advertise or Reply
// (ADR 0040 point 10): our DUID as the Server Identifier, Preference
// 255 (ADR 0040 point 5), every IA's lifetimes capped and its T1, T2
// ours; the transaction-id, the Client Identifier and every other
// option pass through (16.10 holds at the client).
func (f *Frontend) proxyRewrite6(m *dhcpv6.Message, d6 dhcpv6.Delivery) []byte {
	inner := m.Relays[len(m.Relays)-1].Message
	caps := proxyCaps(d6)
	add := map[uint16][]byte{}
	if m.Type == dhcpv6.TypeAdvertise {
		add[dhcpv6.OptPreference] = []byte{255}
	}
	edited := dhcpv6.Rewrite(inner, func(code uint16, value []byte) ([]byte, bool) {
		switch code {
		case dhcpv6.OptServerID:
			return d6.ServerDUID, true
		case dhcpv6.OptPreference:
			if m.Type == dhcpv6.TypeAdvertise {
				return []byte{255}, true
			}
		case dhcpv6.OptIANA, dhcpv6.OptIAPD:
			return dhcpv6.RewriteIA(value, caps), true
		}
		return nil, true
	}, add)
	// The LDRA's levels inside ours are rebuilt around the rewritten
	// message with their options verbatim (the upstream server echoed
	// what it chose), so the client's LDRA sees the chain it expects.
	for i := len(m.Relays) - 1; i >= 1; i-- {
		edited = dhcpv6.RelayReply(m.Relays[i], edited, m.Relays[i].Extra)
	}
	return edited
}

// deliver6 sends a reply's content one level unwrapped (19.2) to the
// record's circuit through its active member with the record's client
// MAC (rfc6221 6.2: the LDRA forwards by the destination MAC or the
// Interface-Id): a Relay-reply for an LDRA chain from the group's
// link-local to our level's peer-address, UDP 547 to 547 (rfc6221 6.2,
// DH6-254, DH6-257, DH6-147); a bare Advertise or Reply from the
// gateway's global address, 547 to 546 (7.2, 18.3.10).
func (f *Frontend) deliver6(fctx *pipeline.FrameContext, tx *transaction, d6 dhcpv6.Delivery, inner []byte, name string) {
	src, dport := d6.Gateway, uint16(dhcpv6.ClientPort)
	if tx.Relayed {
		if d6.GatewayLinkLocal == nil {
			f.drop("dhcpv6 relay dropped: no link-local source for the relay-reply")
			f.sample.Warn("dhcpv6 relay-reply dropped, the circuit's port is in no resilience group", "ac", tx.AC, "key", tx.Key)
			return
		}
		src, dport = d6.GatewayLinkLocal, dhcpv6.ServerPort
	}
	if err := fctx.Send(tx.circuitRef(), tx.MAC, dhcpv6.Datagram(src, net.ParseIP(tx.Peer), dhcpv6.ServerPort, dport, inner)); err != nil {
		f.count("inject-failures")
		f.sample.Error("dhcpv6 relayed reply inject failed", "err", err)
		return
	}
	f.count(reply6Leaf("dhcpv6-relayed-", name))
}
