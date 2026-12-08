// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

func policerEntity(p *upv1.PuntPolicer) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_PuntPolicer{PuntPolicer: p}}
}

// Contract v0.19: a PuntPolicer is one configure call in the plugin's
// numbering, a re-assert the same one call (rule 12), the LNS's PPP
// mapped though no circuit punts it, and a delete one call with a
// negative rate, which restores the plugin's default; a protocol the
// dataplane does not police and a negative rate are refused.
func TestPuntPolicerApplyAndDelete(t *testing.T) {
	d, api := newEntityDriver(t)
	sess := &upv1.PuntPolicer{Id: "PPPOE_SESSION", Protocol: upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION, RatePps: 30000, Burst: 3000}
	if err := d.ApplyEntity("punt_policer", "PPPOE_SESSION", policerEntity(sess)); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("punt_policer", "PPPOE_SESSION", policerEntity(sess)); err != nil {
		t.Fatal(err)
	}
	ppp := &upv1.PuntPolicer{Id: "PPP", Protocol: upv1.PuntProtocol_PUNT_PROTOCOL_PPP, RatePps: 15000}
	if err := d.ApplyEntity("punt_policer", "PPP", policerEntity(ppp)); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteEntity("punt_policer", "PPP"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		"punt_policer proto=3 rate=30000 burst=3000",
		"punt_policer proto=3 rate=30000 burst=3000",
		"punt_policer proto=6 rate=15000 burst=0",
		"punt_policer proto=6 rate=-1 burst=0",
	})

	if err := d.ApplyEntity("punt_policer", "X", policerEntity(&upv1.PuntPolicer{Id: "X"})); err == nil {
		t.Fatal("an unspecified protocol was applied")
	}
	if err := d.ApplyEntity("punt_policer", "DHCPV4", policerEntity(&upv1.PuntPolicer{Id: "DHCPV4", Protocol: upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4, RatePps: -5})); err == nil {
		t.Fatal("a negative rate was applied")
	}
	if err := d.DeleteEntity("punt_policer", "NOT_A_PROTOCOL"); err == nil {
		t.Fatal("a delete of no protocol succeeded")
	}
	if err := d.DeleteEntity("punt_policer", "UNSPECIFIED"); err == nil {
		t.Fatal("a delete of an unpoliced protocol succeeded")
	}
}

// Between attachments a policer's apply and its delete fail for the
// retry, naming the missing API, rather than reporting a rate no
// plugin was given.
func TestPuntPolicerWaitsForTheAPI(t *testing.T) {
	d, api := newEntityDriver(t)
	disconnect(d)
	ppp := &upv1.PuntPolicer{Id: "PPP", Protocol: upv1.PuntProtocol_PUNT_PROTOCOL_PPP, RatePps: 15000}
	mustFail(t, d.ApplyEntity("punt_policer", "PPP", policerEntity(ppp)), "not connected")
	mustFail(t, d.DeleteEntity("punt_policer", "PPP"), "not connected")
	assertCalls(t, api.calls, nil)
}
