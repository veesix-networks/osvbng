// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// An IPoE session's SLAAC prefix on this dataplane (contract v0.21,
// ADR 0104; rfc8273). Two things make it:
//
//   - the prefix is routed to the session and admitted whole as its
//     source by bng_ipoe, as a framed route is (the subscriber forms
//     addresses in it with identifiers of its own, and may hold
//     several, rfc8273 section 5): applyIpoeSession adds it to the
//     routes the session's add carries, so a change is the one add;
//   - it is advertised to the one subscriber by an Ethernet link of
//     bng_srg's RA sender (api 1.9): the circuit's own RA parameters
//     with the prefix as their one Prefix Information option, sent at
//     the subscriber's link-layer address alone, so no other host of
//     the circuit learns it (rfc8273 section 4, rfc6085).
//
// A session with IPv6 on a circuit that matches any inner tag has such a
// link too, with a prefix or without (ADR 0129 point 4): the circuit's
// multicast RA has no one tag to leave with, and a host's default route
// ends with the Router Lifetime of the last RA it heard (rfc4861 6.3.4),
// half an hour at the defaults.
//
// The link is kept here by session id and not in the session, whose
// record is what an adoption compares with the plugin's dump: the
// plugin's dump of a session names the route and nothing of an RA, and
// a link re-asserted after an agent restart is one call the plugin
// answers without sending anything (its parameters are the ones held).

// slaacLink is the RA link a session's SLAAC prefix was programmed
// with: its target (the circuit, the subscriber's MAC, the tags, the
// group) and its parameters.
type slaacLink struct {
	target raTarget
	params *raParams
}

func (r *circuitRegistry) slaacLinkOf(sessionID string) (slaacLink, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	l, ok := r.slaacLinks[sessionID]
	return l, ok
}

func (r *circuitRegistry) putSlaacLink(sessionID string, l slaacLink) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.slaacLinks == nil {
		r.slaacLinks = make(map[string]slaacLink)
	}
	r.slaacLinks[sessionID] = l
}

func (r *circuitRegistry) deleteSlaacLink(sessionID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.slaacLinks, sessionID)
}

// slaacLinksOn lists the sessions of a circuit that have a link, for
// the circuit's RA parameters changing under them.
func (r *circuitRegistry) slaacLinksOn(acID string) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []string
	for id := range r.slaacLinks {
		if s, ok := r.sessions[id]; ok && s.ACID == acID {
			out = append(out, id)
		}
	}
	return out
}

// lineSessionsOn lists the IPv6 sessions of a circuit that matches any
// inner tag, each of which has a link while the circuit advertises: a
// circuit whose profile gains ipv6 gives them one.
func (r *circuitRegistry) lineSessionsOn(acID string) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if c, ok := r.byAC[acID]; !ok || !c.anyInner() {
		return nil
	}
	var out []string
	for id, s := range r.sessions {
		if s.ACID == acID && s.hasIPv6() {
			out = append(out, id)
		}
	}
	return out
}

// slaacRoutes is the session's framed routes with its SLAAC prefix
// among them, the list bng_ipoe's add is given. The prefix is checked
// as the option that advertises it will be: an IPv6 /64 (rfc4862
// 5.5.3: an autonomous prefix and a 64 bit interface identifier).
func slaacRoutes(framed []string, slaacPrefix string) ([]string, error) {
	if slaacPrefix == "" {
		return framed, nil
	}
	_, n, err := net.ParseCIDR(slaacPrefix)
	if err != nil || n.IP.To4() != nil {
		return nil, fmt.Errorf("slaac prefix %q is not an IPv6 prefix", slaacPrefix)
	}
	if ones, _ := n.Mask.Size(); ones != 64 {
		return nil, fmt.Errorf("slaac prefix %q is not a /64 (rfc4862 5.5.3)", slaacPrefix)
	}
	return append(append([]string(nil), framed...), n.String()), nil
}

// slaacLinkWant is the link a session should have: none without the
// entity's option, unless the circuit matches any inner tag and the
// session has IPv6, and none on a circuit that advertises nothing (no
// RA parameters, or the ND node not on it), where the prefix is routed
// and the subscriber is told once the profile gains ipv6.
func (d *Driver) slaacLinkWant(s *ipoeSess, pio *upv1.Ipv6RaPrefix, probe *upv1.NeighborProbe) (slaacLink, bool, error) {
	c, ok := d.circuits.circuitByAC(s.ACID)
	if !ok || !c.NdEnabled || c.RA == nil {
		return slaacLink{}, false, nil
	}
	target := raTarget{swIfIndex: s.SwIfIndex, clientMAC: s.MAC, outer: s.Outer, inner: s.Inner, outerTPID: s.TPID, srg: s.Srg, ether: true}
	if pio == nil {
		if !c.anyInner() || !s.hasIPv6() {
			return slaacLink{}, false, nil
		}
		params := *c.RA
		return slaacLink{target: target, params: &params}, true, nil
	}
	_, n, err := net.ParseCIDR(pio.GetPrefix())
	if err != nil || n.IP.To4() != nil {
		return slaacLink{}, false, fmt.Errorf("slaac: prefix %q is not an IPv6 prefix", pio.GetPrefix())
	}
	if ones, _ := n.Mask.Size(); ones != 64 {
		return slaacLink{}, false, fmt.Errorf("slaac: prefix %q is not a /64 (rfc4862 5.5.3)", pio.GetPrefix())
	}
	if pio.GetPreferredLifetimeSeconds() > pio.GetValidLifetimeSeconds() {
		return slaacLink{}, false, fmt.Errorf("slaac: prefix %q preferred lifetime %d exceeds valid %d (rfc4861 4.6.2)",
			pio.GetPrefix(), pio.GetPreferredLifetimeSeconds(), pio.GetValidLifetimeSeconds())
	}
	// The circuit's parameters, copied: the link's prefix is its own.
	params := *c.RA
	params.Prefixes = []raPrefix{{Prefix: n.String(), OnLink: pio.GetOnLink(), Autonomous: pio.GetAutonomous(),
		Valid: pio.GetValidLifetimeSeconds(), Preferred: pio.GetPreferredLifetimeSeconds()}}
	// The unsolicited RA is all that extends the prefix's lifetimes, so
	// its interval "MUST, therefore, be lower than the preferred
	// lifetime" (rfc8273 section 5): the circuit's, and no more than a
	// third of the preferred lifetime (the control plane's rule for a
	// PPP link, dhcpv6.AdvertiseInterval), never under rfc4861 6.2.1's
	// floor of 4 s.
	if third := pio.GetPreferredLifetimeSeconds() / 3; third != 0 && third < uint32(params.MaxInterval) {
		params.MaxInterval = uint16(max(third, 4))
	}
	// The neighbour probe of a session no lease ends (contract v0.22,
	// ADR 0105): the link's, since the link is the plugin's record of
	// this one subscriber. Its target is the session's IPv6 next hop,
	// the subscriber's link-local.
	if probe != nil {
		if srg := d.PuntCapabilities().Srg; srg == nil || !srg.NdProbe {
			return slaacLink{}, false, fmt.Errorf("neighbor_probe on a bng_srg that probes no subscriber (no nd_probe capability)")
		}
		ll := net.ParseIP(s.LinkLocal)
		if ll == nil || !ll.IsLinkLocalUnicast() || ll.To4() != nil {
			return slaacLink{}, false, fmt.Errorf("neighbor_probe needs the subscriber's link-local as ipv6_next_hop, got %q", s.LinkLocal)
		}
		if probe.GetIntervalSeconds() == 0 || probe.GetIntervalSeconds() > 65535 || probe.GetMaxMissed() == 0 || probe.GetMaxMissed() > 255 {
			return slaacLink{}, false, fmt.Errorf("neighbor_probe interval %d s and max missed %d are outside 1 to 65535 and 1 to 255",
				probe.GetIntervalSeconds(), probe.GetMaxMissed())
		}
		params.ProbeInterval, params.ProbeMaxMissed, params.ProbeTarget = uint16(probe.GetIntervalSeconds()), uint8(probe.GetMaxMissed()), ll.String()
	} else {
		params.ProbeInterval, params.ProbeMaxMissed, params.ProbeTarget = 0, 0, ""
	}
	return slaacLink{target: target, params: &params}, true, nil
}

// reconcileSlaacLink makes the session's RA link what the entity says
// (rule 12): nothing for a link that is unchanged, one call for a new
// one or a change of its parameters (the plugin applies it in place),
// and the old link's delete first only when the link itself is another
// (the subscriber's MAC, the circuit or the tags), which the plugin
// keys it by.
func (d *Driver) reconcileSlaacLink(ctx context.Context, api apiClient, s *ipoeSess, pio *upv1.Ipv6RaPrefix, probe *upv1.NeighborProbe) error {
	if pio == nil && probe != nil {
		return fmt.Errorf("ipoe_session %s: neighbor_probe without a slaac prefix: the probe is the prefix's link's", s.ID)
	}
	want, has, err := d.slaacLinkWant(s, pio, probe)
	if err != nil {
		return fmt.Errorf("ipoe_session %s: %w", s.ID, err)
	}
	if has {
		srg := d.PuntCapabilities().Srg
		if srg == nil || !srg.RaSender || !srg.RaEtherLink {
			// The CP gates the prefix on Capabilities.ipoe_slaac; this is
			// a CP that ignored the Hello, refused by name.
			return fmt.Errorf("ipoe_session %s: a slaac prefix on a bng_srg that advertises to no single subscriber (no ra_ether_link capability)", s.ID)
		}
		if c, ok := d.circuits.circuitByAC(s.ACID); ok && c.anyInner() && !srg.RaLinkInnerVlan {
			return fmt.Errorf("ipoe_session %s: circuit %q matches any inner tag on a bng_srg that tells no two lines of one MAC apart (no ra_link_inner_vlan capability)", s.ID, s.ACID)
		}
	}
	return d.setSlaacLink(ctx, api, s, want, has)
}

// setSlaacLink is the calls that make the session's link the one given,
// or none.
func (d *Driver) setSlaacLink(ctx context.Context, api apiClient, s *ipoeSess, want slaacLink, has bool) error {
	cur, had := d.circuits.slaacLinkOf(s.ID)
	if had && (!has || cur.target != want.target) {
		if err := api.SrgRaConfig(ctx, cur.target, nil, false); err != nil {
			return fmt.Errorf("ipoe_session %s: slaac link: %w", s.ID, err)
		}
		d.circuits.deleteSlaacLink(s.ID)
		had = false
	}
	if has && (!had || !raEqual(cur.params, want.params)) {
		if err := api.SrgRaConfig(ctx, want.target, want.params, true); err != nil {
			return fmt.Errorf("ipoe_session %s: slaac link: %w", s.ID, err)
		}
		d.circuits.putSlaacLink(s.ID, want)
	}
	return nil
}

// dropUnheldSlaacLink deletes the RA link the plugin may hold for a
// session this process never programmed one for: a session adopted
// after an agent restart, as the entity that claims it is applied
// (applyIpoeSession calls it when that entity names no prefix or
// another session). The plugin's dump of a session names its routes and no link,
// so a session that has an IPv6 /64 routed to it, or IPv6 and a line of
// its own on a circuit that matches any inner tag, is taken to have had
// one, and the delete is tried; the plugin refusing a link it never
// held is not a failure of the teardown. Without it the link would
// advertise the prefix to that subscriber for as long as the dataplane
// ran, after the prefix went to somebody else.
func (d *Driver) dropUnheldSlaacLink(ctx context.Context, api apiClient, s *ipoeSess) {
	if _, held := d.circuits.slaacLinkOf(s.ID); held {
		return
	}
	if srg := d.PuntCapabilities().Srg; srg == nil || !srg.RaEtherLink {
		return
	}
	c, ok := d.circuits.circuitByAC(s.ACID)
	line := ok && c.anyInner() && s.hasIPv6()
	if !line && (!strings.Contains(s.FramedRoutes, ":") || !strings.Contains(s.FramedRoutes, "/64")) {
		return
	}
	t := raTarget{swIfIndex: s.SwIfIndex, clientMAC: s.MAC, outer: s.Outer, inner: s.Inner, outerTPID: s.TPID, srg: s.Srg, ether: true}
	if err := api.SrgRaConfig(ctx, t, nil, false); err != nil {
		d.log.Debug("ipoe session had no slaac link", "session", s.ID, "err", err)
	}
}

// refreshSlaacLinks re-applies the links of a circuit's sessions after
// the circuit's RA parameters changed: each link is the circuit's
// parameters around its own prefix. A link whose circuit stopped
// advertising says so and is deleted, and the sessions of a circuit that
// matches any inner tag gain theirs when it starts.
func (d *Driver) refreshSlaacLinks(ctx context.Context, api apiClient, acID string) error {
	c, ok := d.circuits.circuitByAC(acID)
	advertises := ok && c.NdEnabled && c.RA != nil
	for _, id := range d.circuits.lineSessionsOn(acID) {
		if _, had := d.circuits.slaacLinkOf(id); had || !advertises {
			continue
		}
		if s, ok := d.circuits.sessionByID(id); ok {
			if err := d.reconcileSlaacLink(ctx, api, s, nil, nil); err != nil {
				return err
			}
		}
	}
	for _, id := range d.circuits.slaacLinksOn(acID) {
		s, ok := d.circuits.sessionByID(id)
		cur, had := d.circuits.slaacLinkOf(id)
		if !ok || !had { // covskip: slaacLinksOn lists a session that has a link, and nothing changes the registry inside one apply
			continue
		}
		if !advertises {
			if err := finalRA(ctx, api, cur); err != nil {
				return fmt.Errorf("ipoe_session %s: slaac link: %w", id, err)
			}
		}
		var pio *upv1.Ipv6RaPrefix
		if len(cur.params.Prefixes) > 0 {
			p := cur.params.Prefixes[0]
			pio = &upv1.Ipv6RaPrefix{Prefix: p.Prefix, OnLink: p.OnLink, Autonomous: p.Autonomous,
				ValidLifetimeSeconds: p.Valid, PreferredLifetimeSeconds: p.Preferred}
		}
		var probe *upv1.NeighborProbe
		if cur.params.ProbeInterval != 0 {
			probe = &upv1.NeighborProbe{IntervalSeconds: uint32(cur.params.ProbeInterval), MaxMissed: uint32(cur.params.ProbeMaxMissed)}
		}
		if err := d.reconcileSlaacLink(ctx, api, s, pio, probe); err != nil {
			return err
		}
	}
	return nil
}

// finalRA tells a link's subscriber that the router is going, ahead of
// the link's delete when the circuit stops advertising (rfc4861 6.2.5: a
// Router Lifetime of zero), as the circuit's own final RA tells its
// listeners. Not for a session's end, where the router stays.
func finalRA(ctx context.Context, api apiClient, l slaacLink) error {
	params := *l.params
	params.RouterLifetime = 0
	return api.SrgRaConfig(ctx, l.target, &params, true)
}

// slaacSessionAt is the session whose link is one subscriber of one
// circuit, as the plugin names a link in its reports.
func (r *circuitRegistry) slaacSessionAt(swIfIndex uint32, mac string, inner uint16) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for id, l := range r.slaacLinks {
		if l.target.swIfIndex == swIfIndex && l.target.inner == inner && strings.EqualFold(l.target.clientMAC, mac) {
			return id, true
		}
	}
	return "", false
}

// watchUnreachable turns bng_srg's reports of a subscriber that missed
// its probes into the contract's SessionEvent for the agent, for as
// long as the attachment lives (watchKeepalives' shape; ADR 0105). The
// plugin names the link by its circuit, MAC and inner tag; a report for a link
// this driver does not hold (deleted since) is counted and dropped,
// never guessed (rule 5).
func (d *Driver) watchUnreachable(ctx context.Context, api apiClient) {
	events, err := api.WatchSrgUnreachable(ctx)
	if err != nil {
		d.log.Error("bng_srg unreachable events unavailable, a silent subscriber will not reach the cp", "err", err)
		return
	}
	go func() {
		for ev := range events {
			d.onUnreachable(ev)
		}
	}()
}

func (d *Driver) onUnreachable(ev srgUnreachable) {
	id, ok := d.circuits.slaacSessionAt(ev.SwIfIndex, ev.ClientMAC, ev.InnerVlan)
	if !ok {
		d.eventsUnknown.Add(1)
		d.sample.Warn("neighbour probe timeout for a session this driver does not hold, dropped",
			"sw_if_index", ev.SwIfIndex, "client_mac", ev.ClientMAC)
		return
	}
	d.eventsForwarded.Add(1)
	if d.cfg.OnSessionEvent == nil {
		return
	}
	d.cfg.OnSessionEvent(&upv1.SessionEvent{
		SessionId:     id,
		Type:          upv1.SessionEvent_TYPE_KEEPALIVE_TIMEOUT,
		Detail:        fmt.Sprintf("%d neighbour probes missed", ev.Missed),
		UpLocalTimeNs: uint64(time.Now().UnixNano()),
	})
}
