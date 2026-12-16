// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package dhcpv6

import (
	"encoding/hex"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// What a relay and the relay-proxy do that is no access type's own (ADR
// 0040 points 8 to 10; ADR 0106 point 8): the reading of a server's
// grant, the lifetimes the proxy hands its client, its two rewrites and
// the arms a server ended. The IPoE frontend's relay half and the PPP
// relay (ppprelay.go) both run on these, so a client is answered the
// same whatever link it sits on.

// ProxyFloor is the remaining upstream valid lifetime at or below
// which the proxy stops answering a silent upstream's lease with
// shrinking lifetimes and answers with lifetimes 0 instead (ADR 0040
// point 10; the design's mechanism constant: REN_TIMEOUT is 10 s and
// one retransmission doubles it, so a shorter lease could not be
// renewed before it ended).
const ProxyFloor = 30 * time.Second

// Requested is what a Request asks for, as the offers map keys it: the
// IA_NA address and the IA_PD prefix.
func Requested(m *Message) []string {
	var out []string
	if len(m.IANA) > 0 && len(m.IANA[0].Addresses) > 0 {
		out = append(out, m.IANA[0].Addresses[0].Address.String())
	}
	if len(m.IAPD) > 0 && len(m.IAPD[0].Prefixes) > 0 {
		out = append(out, m.IAPD[0].Prefixes[0].Prefix.String())
	}
	return out
}

// RewriteServerID replaces the Server Identifier of the innermost
// message, inside its chain when relayed: the proxy's swap to the
// upstream's DUID (ADR 0040 point 10). Only the Server Identifier
// changes; an LDRA's levels are rebuilt around the edited message with
// their options verbatim.
func RewriteServerID(raw []byte, duidHex string) []byte {
	duid, err := hex.DecodeString(duidHex)
	if err != nil { // covskip: the record holds what EncodeToString wrote
		return raw
	}
	m, err := ParseMessage(raw)
	if err != nil { // covskip: raw parsed once already
		return raw
	}
	inner := raw
	if m.Relayed() {
		inner = m.Relays[len(m.Relays)-1].Message
	}
	edited := Rewrite(inner, func(code uint16, _ []byte) ([]byte, bool) {
		if code == OptServerID {
			return duid, true
		}
		return nil, true
	}, nil)
	for i := len(m.Relays) - 1; i >= 0; i-- {
		level := m.Relays[i]
		edited = RelayForward(level.HopCount, level.LinkAddress, level.PeerAddress, edited, relayOptions(level)...)
	}
	return edited
}

// relayOptions is a received level's options other than the Relay
// Message, for rebuilding the level as received.
func relayOptions(level Relay) [][]byte {
	var opts [][]byte
	if level.InterfaceID != nil {
		opts = append(opts, Option(OptInterfaceID, level.InterfaceID))
	}
	if level.RemoteID != nil {
		opts = append(opts, Option(OptRemoteID, level.RemoteID))
	}
	if level.SubscriberID != nil {
		opts = append(opts, Option(OptSubscriberID, level.SubscriberID))
	}
	if level.ClientLinkLayer != nil {
		opts = append(opts, Option(OptClientLinkLayer, level.ClientLinkLayer))
	}
	if len(level.Extra) > 0 {
		opts = append(opts, level.Extra)
	}
	return opts
}

// UpstreamDUID is the upstream server's DUID held on the key's IPv6
// arms, nil when none.
func UpstreamDUID(b pipeline.Binding) []byte {
	if b.NA != nil && b.NA.UpstreamDUID != nil {
		return b.NA.UpstreamDUID
	}
	if b.PD != nil && b.PD.UpstreamDUID != nil {
		return b.PD.UpstreamDUID
	}
	return nil
}

// UpstreamRenewalAt is the earliest upstream T1 of the key's IPv6
// arms: before it a proxied renewal is answered locally.
func UpstreamRenewalAt(b pipeline.Binding) time.Time {
	var at time.Time
	for _, arm := range []*pipeline.Lease6{b.NA, b.PD} {
		if arm != nil && !arm.UpstreamRenewalAt.IsZero() && (at.IsZero() || arm.UpstreamRenewalAt.Before(at)) {
			at = arm.UpstreamRenewalAt
		}
	}
	return at
}

// ProxyDelivery is the engine's Delivery for a local answer under
// PROXY (ADR 0040 point 10): the client's valid lifetime is the
// profile's client-lease capped at the upstream's remaining valid
// lifetime, its preferred lifetime the profile's preferred-lifetime
// capped at the valid lifetime and at the upstream's remaining
// preferred lifetime, so the lifetimes shrink while the upstream stays
// silent; at or below the floor the arms are retired, so the engine
// answers with lifetimes 0 and frees them (18.3.4) and the client
// Solicits anew, never NoBinding and never UnspecFail. retired says
// the floor was met, for the caller's counter.
func ProxyDelivery(d6 Delivery, b pipeline.Binding, now time.Time, alloc pipeline.Allocator, key string) (out Delivery, retired bool) {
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
	if remValid >= 0 && remValid <= ProxyFloor {
		for _, arm := range []struct {
			l *pipeline.Lease6
			a pipeline.Arm
		}{{b.NA, pipeline.ArmNA}, {b.PD, pipeline.ArmPD}} {
			if arm.l != nil && arm.l.Bound {
				alloc.RetireArm(key, arm.a)
			}
		}
		return d6, true
	}
	d6.Preferred, d6.Valid = ProxyLifetimes(d6, remPreferred, remValid)
	return d6, false
}

// ProxyLifetimes is the cap of ADR 0040 point 10 in seconds: valid is
// client-lease capped at the upstream's remaining valid lifetime (a
// negative remainder means unknown), preferred the profile's preferred
// lifetime capped at valid and at the upstream's remaining preferred
// lifetime; never below one second, so a lease ending now is handed
// as a second rather than as the engine's "no lease".
func ProxyLifetimes(d6 Delivery, remPreferred, remValid time.Duration) (preferred, valid uint32) {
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

// ProxyCaps is the proxy's rewrite of an upstream IA's lifetimes (ADR
// 0040 point 10): the client's preferred and valid lifetimes against
// the upstream's, and T1, T2 as the profile's fractions of the capped
// preferred lifetime.
func ProxyCaps(d6 Delivery) func(p, v uint32) (uint32, uint32, uint32, uint32) {
	return func(p, v uint32) (uint32, uint32, uint32, uint32) {
		if p == 0 && v == 0 {
			// Lifetimes 0 are the upstream ending the lease (18.3.4):
			// passed through as they are.
			return 0, 0, 0, 0
		}
		cp, cv := ProxyLifetimes(d6, time.Duration(p)*time.Second, time.Duration(v)*time.Second)
		cd := d6
		cd.Preferred, cd.Valid = cp, cv
		_, _, t1, t2 := Timers(cd)
		return cp, cv, t1, t2
	}
}

// RetiredArms is the bound arms a Reply answers with lifetimes 0
// (18.3.4: the server ended the lease).
func RetiredArms(m *Message, alloc pipeline.Allocator, key string) []pipeline.Arm {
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

// GrantOf reads what an Advertise or Reply grants (21.4, 21.6, 21.21,
// 21.22): the first IA_NA's address and the first IA_PD's prefix when
// the IA carries no status and the lifetimes are not zero, with the
// upstream's instants (T1 half the preferred lifetime when 0 or past
// it, T2 0.8 of it likewise), the server's DUID and the circuit's
// instance.
func GrantOf(m *Message, networkInstance string, now time.Time) pipeline.Grant6 {
	g := pipeline.Grant6{Server: m.ServerID, NetworkInstance: networkInstance, DNS: m.DNS}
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

// GrantedKeys names a grant's arms as the offers map keys them.
func GrantedKeys(g pipeline.Grant6) []string {
	var out []string
	if g.NA != nil {
		out = append(out, g.NA.Address.String())
	}
	if g.PD != nil {
		out = append(out, g.PD.Prefix.String())
	}
	return out
}

// ClientLifetimes is what Bind6 commits for a granted key: under RELAY
// the upstream's own instants (19.2: the message is not modified), the
// release instant the valid lifetime's end; under PROXY the capped
// client lease with the profile's fractions (ADR 0040 point 10).
func ClientLifetimes(g pipeline.Grant6, d6 Delivery, proxy bool, now time.Time) pipeline.Lifetimes6 {
	arm := g.NA
	if arm == nil {
		arm = g.PD
	}
	if !proxy {
		return pipeline.Lifetimes6{PreferredUntil: arm.PreferredUntil, ExpiresAt: arm.ExpiresAt, ReleaseAt: arm.ExpiresAt, RenewalAt: arm.RenewalAt, RebindingAt: arm.RebindingAt}
	}
	preferred, valid := ProxyLifetimes(d6, arm.PreferredUntil.Sub(now), arm.ExpiresAt.Sub(now))
	cd := d6
	cd.Preferred, cd.Valid = preferred, valid
	_, _, t1, t2 := Timers(cd)
	sec := func(v uint32) time.Time { return now.Add(time.Duration(v) * time.Second) }
	return pipeline.Lifetimes6{PreferredUntil: sec(preferred), ExpiresAt: sec(valid), ReleaseAt: sec(valid), RenewalAt: sec(t1), RebindingAt: sec(t2)}
}

// ProxyRewrite is the proxy's view of an upstream Advertise or Reply
// (ADR 0040 point 10): our DUID as the Server Identifier, Preference
// 255 (ADR 0040 point 5), every IA's lifetimes capped and its T1, T2
// ours, the upstream's Server Unicast option removed (21.12); the
// transaction-id, the Client Identifier and every other option pass
// through (16.10 holds at the client). m is the Relay-reply
// as parsed, whose outermost level is ours.
func ProxyRewrite(m *Message, d6 Delivery) []byte {
	inner := m.Relays[len(m.Relays)-1].Message
	caps := ProxyCaps(d6)
	add := map[uint16][]byte{}
	if m.Type == TypeAdvertise {
		add[OptPreference] = []byte{255}
	}
	edited := Rewrite(inner, func(code uint16, value []byte) ([]byte, bool) {
		switch code {
		case OptServerID:
			return d6.ServerDUID, true
		case OptPreference:
			if m.Type == TypeAdvertise {
				return []byte{255}, true
			}
		case OptIANA, OptIAPD:
			return RewriteIA(value, caps), true
		case OptUnicast:
			// 21.12: "The server MUST NOT send this option", and the
			// proxy is the server toward the client. An upstream that
			// still sends it (rfc8415 21.12) names its own address,
			// where a client's Renew would pass the proxy by.
			return nil, false
		}
		return nil, true
	}, add)
	// The LDRA's levels inside ours are rebuilt around the rewritten
	// message with their options verbatim (the upstream server echoed
	// what it chose), so the client's LDRA sees the chain it expects.
	for i := len(m.Relays) - 1; i >= 1; i-- {
		edited = RelayReply(m.Relays[i], edited, m.Relays[i].Extra)
	}
	return edited
}
