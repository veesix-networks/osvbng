// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"strings"
	"testing"

	"layeh.com/radius"
	"layeh.com/radius/rfc2865"
	"layeh.com/radius/rfc3576"
)

// RAM-18 (ADR 0124 points 2 and 4; rule 8a): an Accept's
// Veesix-Network-Instance and QoS policy land on the AuthResult; a name
// the configuration lacks is a reject naming the attribute; with a
// usable tunnel set they are ignored and counted (ADR 0079 point 14).
func TestAcceptReadsTheInstanceAndTheQosPolicy(t *testing.T) {
	pr, n := reader()
	res, err := pr.readAccept(acceptPacket(func(p *radius.Packet) {
		p.Add(rfc2865.VendorSpecific_Type, veesixVSA(veesixNetworkInstance, "biz"))
		p.Add(rfc2865.VendorSpecific_Type, veesixVSA(veesixUpstreamPolicer, "pol-up"))
		p.Add(rfc2865.VendorSpecific_Type, veesixVSA(veesixDownstreamPolicer, "pol-down"))
		p.Add(rfc2865.VendorSpecific_Type, veesixVSA(veesixDownstreamScheduler, "shaper"))
	}), nil, n, nil, 0)
	if err != nil || res.NetworkInstance != "biz" || res.UpstreamPolicer != "pol-up" || res.DownstreamPolicer != "pol-down" || res.DownstreamScheduler != "shaper" {
		t.Fatalf("%+v %v", res, err)
	}
	for _, tc := range []struct {
		sub  byte
		want string
	}{
		{veesixNetworkInstance, "Veesix-Network-Instance"},
		{veesixUpstreamPolicer, "Veesix-Upstream-Policer"},
		{veesixDownstreamPolicer, "Veesix-Downstream-Policer"},
		{veesixDownstreamScheduler, "Veesix-Downstream-Scheduler"},
	} {
		_, err := pr.readAccept(acceptPacket(func(p *radius.Packet) { p.Add(rfc2865.VendorSpecific_Type, veesixVSA(tc.sub, "nope")) }), nil, n, nil, 0)
		if err == nil || !strings.Contains(err.Error(), tc.want+` "nope" names nothing configured`) {
			t.Errorf("%s: %v", tc.want, err)
		}
	}
	res, err, tr := read(t, append(l2tpSet(1, "192.0.2.1"), func(p *radius.Packet) {
		p.Add(rfc2865.VendorSpecific_Type, veesixVSA(veesixNetworkInstance, "nope"))
		p.Add(rfc2865.VendorSpecific_Type, veesixVSA(veesixDownstreamPolicer, "nope"))
	})...)
	if err != nil || res.NetworkInstance != "" || res.DownstreamPolicer != "" || tr.drops["veesix-network-instance ignored with a tunnel set"] != 1 ||
		tr.drops["veesix-downstream-policer ignored with a tunnel set"] != 1 {
		t.Fatalf("with a tunnel set: %+v %v %v", res, err, tr.drops)
	}
}

// RAM-19 (rfc5176 3.5, 3.6; ADR 0124 points 3 and 4): in a CoA the QoS
// policy is a change and the instance identifies; in a Disconnect the
// instance identifies and the policy is 401; an empty name is 407 in a
// CoA and 404 as an identification.
func TestTheRequestTablesTakeTheInstanceAndTheQosPolicy(t *testing.T) {
	v, one, _ := tableView(t)
	r, cause := readRequest(v, one, coa(dacSecret, acctID("s1"), vsa(veesixVendorID, veesixNetworkInstance, "biz"),
		vsa(veesixVendorID, veesixUpstreamPolicer, "pol-up"), vsa(veesixVendorID, veesixDownstreamScheduler, "shaper")))
	if cause != 0 || r.m.NetworkInstance != "biz" || r.change.UpstreamPolicer != "pol-up" || r.change.DownstreamScheduler != "shaper" {
		t.Fatalf("coa: %d %+v %+v", cause, r.m, r.change)
	}
	r, cause = readRequest(v, one, coa(dacSecret, acctID("s1"), vsa(veesixVendorID, veesixDownstreamPolicer, "pol-down")))
	if cause != 0 || r.change.DownstreamPolicer != "pol-down" {
		t.Fatalf("coa downstream policer: %d %+v", cause, r.change)
	}
	for _, tc := range []struct {
		name  string
		p     *radius.Packet
		cause rfc3576.ErrorCause
	}{
		{"an empty policer in a coa", coa(dacSecret, acctID("s1"), vsa(veesixVendorID, veesixUpstreamPolicer, "")), 407},
		{"a policer twice", coa(dacSecret, acctID("s1"), vsa(veesixVendorID, veesixUpstreamPolicer, "a"), vsa(veesixVendorID, veesixUpstreamPolicer, "b")), 407},
		{"an empty instance", coa(dacSecret, acctID("s1"), vsa(veesixVendorID, veesixNetworkInstance, ""), vsa(veesixVendorID, veesixUpstreamPolicer, "a")), 404},
		{"a policer in a disconnect", dm(dacSecret, acctID("s1"), vsa(veesixVendorID, veesixUpstreamPolicer, "pol-up")), 401},
	} {
		if _, cause := readRequest(v, one, tc.p); cause != tc.cause {
			t.Errorf("%s: cause %d, want %d", tc.name, cause, tc.cause)
		}
	}
	r, cause = readRequest(v, one, dm(dacSecret, acctID("s1"), vsa(veesixVendorID, veesixNetworkInstance, "biz")))
	if cause != 0 || r.m.NetworkInstance != "biz" {
		t.Fatalf("disconnect by instance: %d %+v", cause, r.m)
	}
}

// RAM-20 (ADR 0124 point 5): the maps' new targets land on the native
// attributes, so a Cisco vrf-id and sub-qos-policy-out reach the
// AuthResult as Veesix-Network-Instance and -Downstream-Policer would.
func TestTheInstanceAndQosTargetsTranslate(t *testing.T) {
	am := &attrMap{name: "c", reply: map[vendorType][]*mapRule{{9, 1}: {
		{id: 1, attr: dictEntry{vendor: 9, typ: 1, format: formatText}, prefix: "vrf-id=", target: "NETWORK_INSTANCE", key: "a/"},
		{id: 2, attr: dictEntry{vendor: 9, typ: 1, format: formatText}, prefix: "sub-qos-policy-in=", target: "UPSTREAM_POLICER", key: "b/"},
		{id: 3, attr: dictEntry{vendor: 9, typ: 1, format: formatText}, prefix: "sub-qos-policy-out=", target: "DOWNSTREAM_POLICER", key: "c/"},
		{id: 4, attr: dictEntry{vendor: 9, typ: 1, format: formatText}, prefix: "shape-out=", target: "DOWNSTREAM_SCHEDULER", key: "d/"},
	}}}
	pr, n := reader()
	out, ev := am.translate(acceptPacket(avpair("vrf-id=biz"), avpair("sub-qos-policy-in=pol-up"), avpair("sub-qos-policy-out=pol-down"), avpair("shape-out=shaper")))
	if len(ev.counts) != 4 {
		t.Fatalf("events %v", ev.counts)
	}
	res, err := pr.readAccept(out, nil, n, nil, 0)
	if err != nil || res.NetworkInstance != "biz" || res.UpstreamPolicer != "pol-up" || res.DownstreamPolicer != "pol-down" || res.DownstreamScheduler != "shaper" {
		t.Fatalf("%+v %v", res, err)
	}
}
