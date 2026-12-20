// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"fmt"

	"google.golang.org/protobuf/proto"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// The QoS half of the services stage (ADR 0060 points 4, 6 to 8;
// context/design/qos.md "The services stage and the AAA rate layer"
// and "The services stage" of the scheduling section). A service
// profile names a policer per direction, or a downstream scheduler
// with its rate; the AAA layer of the session context (an Accept's or
// a CoA's Veesix-Upstream-Rate and -Downstream-Rate, in bits per
// second) overrides that policer's or scheduler's rate for the
// session alone, a policer's cir and pir together, keeping the
// profile's type, bursts and actions. The resolved values ride the
// entity's ServiceBundle inline, the same on every member (rule 10).

// policers is the entity's two policers: the profile's, with the AAA
// layer's rate over each, nil for a direction the profile leaves
// unpoliced. A rate for an unpoliced direction applies to nothing:
// there is no type, burst or action to put under it and nothing is
// derived (rule 8a); the caller counts it.
func policers(sc *journalv1.SessionContext, sp serviceProfile) (up, down *upv1.Policer) {
	rates := sc.GetAaaRates()
	return withRate(sp.upstream, rates.GetUpstreamBps()), withRate(sp.downstream, rates.GetDownstreamBps())
}

// withRate is the profile's policer with the AAA rate over its cir and
// pir, a clone so the view's policer is never written; nil stays nil.
func withRate(p *upv1.Policer, bps uint64) *upv1.Policer {
	if p == nil {
		return nil
	}
	out := proto.Clone(p).(*upv1.Policer)
	if bps != 0 {
		out.CirBps = bps
		if out.Type == upv1.Policer_TYPE_TWO_RATE_THREE_COLOR {
			out.PirBps = bps
		}
	}
	return out
}

// aaaRates is the Accept's rates as the context's AAA layer (ADR 0060
// point 7); nil when the provider gave none. Zero is "none" in an
// Accept (the profile's rate applies), as a zero timer is.
func aaaRates(r AuthResult) *journalv1.AaaRates {
	if r.UpstreamRateBps == 0 && r.DownstreamRateBps == 0 {
		return nil
	}
	return &journalv1.AaaRates{UpstreamBps: r.UpstreamRateBps, DownstreamBps: r.DownstreamRateBps}
}

// sessionQos is the service profile with the session's AAA QoS layer
// over it (ADR 0124 point 4): a named upstream policer replaces the
// profile's, and a named downstream policer or scheduler replaces the
// profile's downstream treatment whichever it was, the profile's
// downstream-rate kept for a scheduler; the rate layer then applies
// over the result as it does over the profile's (ADR 0060 point 7).
// Every consumer of a session's QoS reads it through here (the
// bundle, the gate, the subscriber state), so they agree. A name the
// configuration no longer holds resolves to no policer, as a removed
// profile's would.
func (v *profilesView) sessionQos(q *journalv1.AaaQos, sp serviceProfile) serviceProfile {
	if n := q.GetUpstreamPolicer(); n != "" {
		sp.upstream, sp.upstreamName = v.policers[n], n
	}
	switch n := q.GetDownstreamPolicer(); {
	case n != "":
		sp.downstream, sp.downstreamName, sp.scheduler = v.policers[n], n, ""
	case q.GetDownstreamScheduler() != "":
		sp.scheduler, sp.downstream, sp.downstreamName = q.GetDownstreamScheduler(), nil, ""
	}
	return sp
}

// aaaQos is the Accept's QoS policy as the context's AAA layer; nil
// when the provider named none.
func aaaQos(r AuthResult) *journalv1.AaaQos {
	if r.UpstreamPolicer == "" && r.DownstreamPolicer == "" && r.DownstreamScheduler == "" {
		return nil
	}
	return &journalv1.AaaQos{UpstreamPolicer: r.UpstreamPolicer, DownstreamPolicer: r.DownstreamPolicer, DownstreamScheduler: r.DownstreamScheduler}
}

// refuseAaaQos holds the provider's QoS policy to the configuration
// (ADR 0124 point 4; rule 8a): a policer or scheduler the
// configuration lacks is refused by name; a downstream policer and a
// downstream scheduler together are two answers for one direction;
// a scheduler needs a rate, the profile's downstream-rate or the
// provider's, as the profile's own scheduler does (ADR 0060 point 4).
func (v *profilesView) refuseAaaQos(subscriberProfile string, res *AuthResult) error {
	for _, n := range []struct{ leaf, name string }{{"upstream policer", res.UpstreamPolicer}, {"downstream policer", res.DownstreamPolicer}} {
		if n.name != "" && v.policers[n.name] == nil {
			return fmt.Errorf("%s %s names no configured policer", n.leaf, n.name)
		}
	}
	if res.DownstreamScheduler == "" {
		return nil
	}
	if !v.schedulers[res.DownstreamScheduler] {
		return fmt.Errorf("downstream scheduler %s names no configured scheduler profile", res.DownstreamScheduler)
	}
	if res.DownstreamPolicer != "" {
		return fmt.Errorf("downstream policer %s and downstream scheduler %s are two answers for one direction", res.DownstreamPolicer, res.DownstreamScheduler)
	}
	profile := res.ServiceProfile
	if profile == "" {
		profile = v.service[subscriberProfile]
	}
	if v.services[profile].downstreamRate == 0 && res.DownstreamRateBps == 0 {
		return fmt.Errorf("downstream scheduler %s has no rate: service profile %s has no downstream-rate and the provider sent none", res.DownstreamScheduler, profile)
	}
	return nil
}

// scheduler is the entity's downstream scheduler (ADR 0060 point 4):
// the profile's scheduler by name with its rate, the AAA layer's
// downstream rate over the rate for this session alone (point 7: the
// VSA overrides the named policer's rate or the scheduler's), the
// profile's shape kept; nil for a profile that names none.
func scheduler(sc *journalv1.SessionContext, sp serviceProfile) *upv1.DownstreamScheduler {
	if sp.scheduler == "" {
		return nil
	}
	rate := sp.downstreamRate
	if bps := sc.GetAaaRates().GetDownstreamBps(); bps != 0 {
		rate = bps
	}
	return &upv1.DownstreamScheduler{ProfileId: sp.scheduler, RateBps: rate}
}

// discardUnpolicedRates counts a rate the AAA layer carries for a
// direction the session's profile leaves unpoliced and unshaped: the
// attribute was valid and the layer holds it, but nothing in the
// dataplane changes, which the operator reads from the drops list
// rather than wondering.
func (p *Pipeline) discardUnpolicedRates(sc *journalv1.SessionContext, sp serviceProfile) {
	rates := sc.GetAaaRates()
	if rates.GetUpstreamBps() != 0 && sp.upstream == nil {
		p.discard("aaa upstream rate without a policer in the profile")
	}
	if rates.GetDownstreamBps() != 0 && sp.downstream == nil && sp.scheduler == "" {
		p.discard("aaa downstream rate without a policer or scheduler in the profile")
	}
}

// refuseQos is the capability gate's fourth question (ADR 0060 point
// 8, ADR 0032 point 5's pattern), asked after the provider answered,
// when the session's service profile is known: a profile that names a
// policer in either direction is admitted only when every associated
// member placement names advertises qos_policer, and one naming a
// downstream scheduler only when every one advertises qos_scheduler,
// because a backup without the bit could not take the session over
// unpoliced or unshaped (rule 10). A shaped session whose circuit's
// logical port carries a tree on a member (ADR 0060 point 5) needs
// qos_hierarchy there too, since a backup without it would shape the
// session outside the tree the operator configured. A member that is
// not associated is skipped, as the frontends' gates skip it (SGA-1 to
// SGA-3): its absence is the fault the group absorbs. A profile
// without QoS is admitted on any member.
func (p *Pipeline) refuseQos(key, acID string, members []string, subscriberProfile string, res *AuthResult) error {
	v := p.view()
	profile := res.ServiceProfile
	if profile == "" {
		profile = v.service[subscriberProfile]
	}
	if err := v.refuseAaaQos(subscriberProfile, res); err != nil {
		p.count("aaa-qos-refused")
		p.sample.Warn("admission refused, aaa qos policy", "key", key, "ac", acID, "err", err)
		return err
	}
	sp := v.sessionQos(aaaQos(*res), v.services[profile])
	policed := sp.upstream != nil || sp.downstream != nil
	shaped := sp.scheduler != ""
	if !policed && !shaped {
		return nil
	}
	port := v.portOf[acID]
	for _, up := range members {
		caps, ok := p.store.Capabilities(up)
		if !ok {
			continue
		}
		if policed && !caps.GetQosPolicer() {
			p.count("qos-policer-refused")
			p.sample.Warn("admission refused, user plane does not advertise qos_policer", "key", key, "ac", acID, "service_profile", profile, "logical_up", up)
			return fmt.Errorf("service profile %s names a policer and user plane %s does not advertise qos_policer", profile, up)
		}
		if shaped && !caps.GetQosScheduler() {
			p.count("qos-scheduler-refused")
			p.sample.Warn("admission refused, user plane does not advertise qos_scheduler", "key", key, "ac", acID, "service_profile", profile, "logical_up", up)
			return fmt.Errorf("service profile %s names a scheduler and user plane %s does not advertise qos_scheduler", profile, up)
		}
		if shaped && v.trees[up][port] && !caps.GetQosHierarchy() {
			p.count("qos-hierarchy-refused")
			p.sample.Warn("admission refused, user plane does not advertise qos_hierarchy", "key", key, "ac", acID, "port", port, "service_profile", profile, "logical_up", up)
			return fmt.Errorf("service profile %s names a scheduler, port %s carries a tree and user plane %s does not advertise qos_hierarchy", profile, port, up)
		}
	}
	return nil
}
