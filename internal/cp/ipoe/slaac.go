// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The SLAAC prefix of an IPoE session (ADR 0104; rfc8273,
// research/ipoe-slaac.md): a /64 of the subscriber's own, advertised to
// it alone, beside whatever DHCP gave it. The session is started by
// DHCPv4 or DHCPv6 as before and takes the prefix at its install when
// one has a source: the Accept's Framed-IPv6-Prefix or Framed-IPv6-Pool
// (rfc3162 2.3, rfc6911 2.4), the local user's slaac leaves, else the
// subscriber profile's slaac-pool. It is the arm a PPP session has had
// since ADR 0041's amendment, from the same pools.
//
// The prefix has no lease (rfc8273 section 5: the router never knows
// when a subscriber stops using it), so it is bound with zero instants
// and lives and ends with the session: the last DHCP lease to go ends
// the session and the prefix with it (pipeline.Binding.Leased).

// slaacArm returns bind with the session's SLAAC arm, offered and bound
// when the key has a source and none yet, as it stands otherwise. It is
// called with the binding a Commit is about to install, under the key's
// serialization. A prefix that cannot be had (the pool exhausted, a
// static prefix another subscriber holds) is counted and logged and the
// session installs without it: the DHCP exchange that is being answered
// is not refused for the sake of a prefix it did not ask for.
func (f *Frontend) slaacArm(fctx *pipeline.FrameContext, key, acID string, adm *pipeline.Admission, d Delivery, bind pipeline.Binding) pipeline.Binding {
	if adm == nil {
		return bind
	}
	named := adm.AuthResult.SLAACPrefix != nil || adm.AuthResult.SLAACPool != ""
	if !d.IPv6Enabled {
		// The profile serves no IPv6, so nothing would advertise the
		// prefix; a source the AAA result names is counted, never
		// honoured as something else (rule 8a).
		if named {
			f.drop("slaac from aaa ignored: the ipoe profile serves no ipv6")
			f.sample.Warn("slaac prefix from aaa ignored, the ipoe profile serves no ipv6", "ac", acID, "key", key,
				"prefix", adm.AuthResult.SLAACPrefix, "pool", adm.AuthResult.SLAACPool)
		}
		return bind
	}
	alloc := fctx.Allocator()
	cur, _ := alloc.Lookup(key)
	if cur.SLAAC == nil {
		// Every member of the circuit's group must be able to advertise
		// it (rule 10: the prefix moves with the group).
		if up, ok := f.slaacUnadvertised(fctx); ok {
			if named {
				f.drop("slaac not offered: user plane does not advertise ipoe slaac")
				f.sample.Warn("slaac prefix not offered, user plane does not advertise ipoe slaac", "ac", acID, "key", key, "logical_up", up)
			}
			return bind
		}
		req := pipeline.AddressRequest{Key: key, Circuit: acID, SubscriberProfile: fctx.SubscriberProfileOf(acID)}
		req.Addressing6(adm.AuthResult)
		offered, err := alloc.OfferSLAAC(req, f.now().Add(d.V6.OfferTimeout))
		if err != nil {
			f.drop("slaac prefix refused")
			f.sample.Warn("ipoe slaac prefix refused, the session installs without it", "ac", acID, "key", key, "err", err)
			return bind
		}
		cur = offered
	}
	if cur.SLAAC == nil {
		// No source: the session is DHCP alone, as before ADR 0104.
		return bind
	}
	if !cur.SLAAC.Bound {
		bound, err := alloc.BindSLAAC(key)
		if err != nil {
			f.drop("slaac prefix refused")
			f.sample.Warn("ipoe slaac bind failed, the session installs without it", "ac", acID, "key", key, "err", err)
			return bind
		}
		cur = bound
		f.count("slaac-prefixes-bound")
	}
	bind.SLAAC = cur.SLAAC
	return bind
}

// slaacUnadvertised names a member of the frame's group that does not
// advertise ipoe_slaac, if there is one. A member that is absent
// advertises nothing and is not held against the others (the gate's
// stance, dhcpv6.go).
func (f *Frontend) slaacUnadvertised(fctx *pipeline.FrameContext) (string, bool) {
	for _, up := range fctx.Members() {
		if caps, ok := fctx.Capabilities(up); ok && !caps.GetIpoeSlaac() {
			return up, true
		}
	}
	return "", false
}

// slaacRA is the Prefix Information option the session's Router
// Advertisement carries for its SLAAC prefix (rfc8273 section 4): A
// set, so the subscriber forms addresses in it; L clear, so it sends
// everything to the router and never to another subscriber as if it
// were on the link; the profile's lifetimes, which the user plane's
// periodic RA to the subscriber keeps from running out (section 5).
func slaacRA(d Delivery, prefix string) *upv1.Ipv6RaPrefix {
	if prefix == "" || !d.IPv6Enabled {
		return nil
	}
	return &upv1.Ipv6RaPrefix{Prefix: prefix, OnLink: false, Autonomous: true,
		ValidLifetimeSeconds: d.V6.Valid, PreferredLifetimeSeconds: d.V6.Preferred}
}
