// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"net"
	"strings"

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
// entity's option, and none on a circuit that advertises nothing (no
// RA parameters, or the ND node not on it), where the prefix is routed
// and the subscriber is told once the profile gains ipv6.
func (d *Driver) slaacLinkWant(s *ipoeSess, pio *upv1.Ipv6RaPrefix) (slaacLink, bool, error) {
	if pio == nil {
		return slaacLink{}, false, nil
	}
	c, ok := d.circuits.circuitByAC(s.ACID)
	if !ok || !c.NdEnabled || c.RA == nil {
		return slaacLink{}, false, nil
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
	return slaacLink{
		target: raTarget{swIfIndex: s.SwIfIndex, clientMAC: s.MAC, outer: s.Outer, inner: s.Inner, outerTPID: s.TPID, srg: s.Srg, ether: true},
		params: &params,
	}, true, nil
}

// reconcileSlaacLink makes the session's RA link what the entity says
// (rule 12): nothing for a link that is unchanged, one call for a new
// one or a change of its parameters (the plugin applies it in place),
// and the old link's delete first only when the link itself is another
// (the subscriber's MAC, the circuit or the tags), which the plugin
// keys it by.
func (d *Driver) reconcileSlaacLink(ctx context.Context, api apiClient, s *ipoeSess, pio *upv1.Ipv6RaPrefix) error {
	want, has, err := d.slaacLinkWant(s, pio)
	if err != nil {
		return fmt.Errorf("ipoe_session %s: %w", s.ID, err)
	}
	cur, had := d.circuits.slaacLinkOf(s.ID)
	if has {
		if srg := d.PuntCapabilities().Srg; srg == nil || !srg.RaSender || !srg.RaEtherLink {
			// The CP gates the prefix on Capabilities.ipoe_slaac; this is
			// a CP that ignored the Hello, refused by name.
			return fmt.Errorf("ipoe_session %s: a slaac prefix on a bng_srg that advertises to no single subscriber (no ra_ether_link capability)", s.ID)
		}
	}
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
// so a session that has an IPv6 /64 routed to it is taken to have had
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
	if !strings.Contains(s.FramedRoutes, ":") || !strings.Contains(s.FramedRoutes, "/64") {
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
// advertising is deleted.
func (d *Driver) refreshSlaacLinks(ctx context.Context, api apiClient, acID string) error {
	for _, id := range d.circuits.slaacLinksOn(acID) {
		s, ok := d.circuits.sessionByID(id)
		cur, had := d.circuits.slaacLinkOf(id)
		if !ok || !had || len(cur.params.Prefixes) == 0 {
			continue
		}
		p := cur.params.Prefixes[0]
		pio := &upv1.Ipv6RaPrefix{Prefix: p.Prefix, OnLink: p.OnLink, Autonomous: p.Autonomous,
			ValidLifetimeSeconds: p.Valid, PreferredLifetimeSeconds: p.Preferred}
		if err := d.reconcileSlaacLink(ctx, api, s, pio); err != nil {
			return err
		}
	}
	return nil
}
