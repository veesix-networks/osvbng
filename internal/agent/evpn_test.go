// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"errors"
	"net/netip"
	"slices"
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

func terminatorEntity(id string, evpn bool) *upv1.Entity {
	vt := &upv1.VxlanTerminator{Id: id, Vni: 10101, LocalAddress: "10.254.1.1", SrgId: "srg-1"}
	if evpn {
		vt.Evpn = &upv1.VxlanEvpn{RouteDistinguisher: "10.254.1.1:101"}
	} else {
		vt.RemoteAddress = "10.100.3.2"
	}
	return &upv1.Entity{Kind: &upv1.Entity_VxlanTerminator{VxlanTerminator: vt}}
}

// EVPN-7, EVPN-8; design/vxlan.md "The agent": a terminator learned by
// EVPN is announced by the stack; one learned remote is the tunnel's,
// none or several is none, each change one dataplane call and an
// unchanged callback none (rule 12); a refusal is retried at the next
// callback; the status names what was learned and why there is no
// remote; the delete withdraws the VNI.
func TestTheOneRemoteRule(t *testing.T) {
	a, dp, r := routedAgent(t)
	if err := a.applyEntity("vxlan_terminator", "vx1", terminatorEntity("vx1", true)); err != nil {
		t.Fatal(err)
	}
	if r.EvpnVni("vx1").GetEvpn().GetRouteDistinguisher() != "10.254.1.1:101" {
		t.Fatal("the vni was not announced")
	}
	if remote, sets := dp.VxlanRemote("vx1"); remote.IsValid() || sets != 1 {
		t.Fatalf("before any route: %v after %d sets, want none after 1", remote, sets)
	}
	status := func() *upv1.VxlanTerminatorStatus {
		for _, s := range a.vxlanTerminatorStatuses() {
			if s.GetId() == "vx1" {
				return s
			}
		}
		return nil
	}
	if s := status(); s.GetRemoteAddress() != "" || s.GetDetail() != "no remote learned" {
		t.Fatalf("status %v", s)
	}
	// A static terminator beside it is reported with its own remote and
	// nothing the stack learned, in id order.
	if err := a.applyEntity("vxlan_terminator", "vx0", terminatorEntity("vx0", false)); err != nil {
		t.Fatal(err)
	}
	if all := a.vxlanTerminatorStatuses(); len(all) != 2 || all[0].GetId() != "vx0" || all[1].GetId() != "vx1" ||
		all[0].GetRemoteAddress() == "" || len(all[0].GetLearnedRemoteAddresses()) != 0 || all[0].GetDetail() != "" {
		t.Fatalf("statuses with a static terminator %v", all)
	}
	if err := a.deleteEntity("vxlan_terminator", "vx0"); err != nil {
		t.Fatal(err)
	}

	leaf, leaf2 := netip.MustParseAddr("10.100.3.2"), netip.MustParseAddr("10.100.4.2")
	r.SetEvpnRemotes("vx1", leaf)
	a.RoutingChanged()
	if remote, sets := dp.VxlanRemote("vx1"); remote != leaf || sets != 2 {
		t.Fatalf("one remote: %v after %d sets", remote, sets)
	}
	a.RoutingChanged()
	if _, sets := dp.VxlanRemote("vx1"); sets != 2 {
		t.Fatalf("an unchanged callback set the remote again (%d sets)", sets)
	}
	if s := status(); s.GetRemoteAddress() != "10.100.3.2" || s.GetDetail() != "" || !slices.Equal(s.GetLearnedRemoteAddresses(), []string{"10.100.3.2"}) {
		t.Fatalf("status %v", s)
	}

	r.SetEvpnRemotes("vx1", leaf2, leaf)
	a.RoutingChanged()
	if remote, _ := dp.VxlanRemote("vx1"); remote.IsValid() {
		t.Fatalf("two remotes forward to %v", remote)
	}
	if s := status(); s.GetDetail() != "2 remotes learned, forwarding to none (one remote per VNI, ADR 0091 point 4)" ||
		!slices.Equal(s.GetLearnedRemoteAddresses(), []string{"10.100.3.2", "10.100.4.2"}) {
		t.Fatalf("status %v", s)
	}

	dp.FailVxlanRemote(errors.New("refused"))
	r.SetEvpnRemotes("vx1", leaf2)
	a.RoutingChanged()
	if remote, _ := dp.VxlanRemote("vx1"); remote.IsValid() {
		t.Fatal("a refused remote was recorded")
	}
	dp.FailVxlanRemote(nil)
	a.RoutingChanged()
	if remote, _ := dp.VxlanRemote("vx1"); remote != leaf2 {
		t.Fatalf("the refusal was not retried: %v", remote)
	}

	// A static terminator is not the stack's, and turning one to static
	// withdraws the VNI.
	if err := a.applyEntity("vxlan_terminator", "vx1", terminatorEntity("vx1", false)); err != nil {
		t.Fatal(err)
	}
	if r.EvpnVni("vx1") != nil {
		t.Fatal("a static terminator is announced")
	}
	if err := a.applyEntity("vxlan_terminator", "vx1", terminatorEntity("vx1", true)); err != nil {
		t.Fatal(err)
	}
	if err := a.deleteEntity("vxlan_terminator", "vx1"); err != nil {
		t.Fatal(err)
	}
	if r.EvpnVni("vx1") != nil || len(a.vxlanTerminatorStatuses()) != 0 {
		t.Fatal("a deleted terminator is still announced or reported")
	}
	if !touchesRouting("vxlan_terminator") {
		t.Fatal("a terminator commits no routing")
	}
}

// Rule 10: an agent restarted under a running stack gives the tunnel no
// remote, none, until the stack has read what it holds; then the remote
// it read.
func TestNoRemoteIsGivenBeforeTheStackHasRead(t *testing.T) {
	a, dp, r := routedAgent(t)
	r.SetEvpnRemotesUnread(true)
	if err := a.applyEntity("vxlan_terminator", "vx1", terminatorEntity("vx1", true)); err != nil {
		t.Fatal(err)
	}
	a.RoutingChanged()
	if _, sets := dp.VxlanRemote("vx1"); sets != 0 {
		t.Fatalf("%d remotes set before the stack read its own", sets)
	}
	if s := a.vxlanTerminatorStatuses(); len(s) != 1 || s[0].GetDetail() != "" {
		t.Fatalf("status before the read %v", s)
	}
	leaf := netip.MustParseAddr("10.100.3.2")
	r.SetEvpnRemotes("vx1", leaf)
	r.SetEvpnRemotesUnread(false)
	a.RoutingChanged()
	if remote, sets := dp.VxlanRemote("vx1"); remote != leaf || sets != 1 {
		t.Fatalf("after the read: %v after %d sets", remote, sets)
	}
}

// A refused remote is retried after RetryInterval with no callback from
// the stack: a quiet fabric sends none.
func TestARefusedRemoteIsRetriedWithoutACallback(t *testing.T) {
	a, dp, r := routedAgent(t)
	a.RetryInterval = 10 * time.Millisecond
	leaf := netip.MustParseAddr("10.100.3.2")
	r.SetEvpnRemotes("vx1", leaf)
	dp.FailVxlanRemote(errors.New("refused"))
	if err := a.applyEntity("vxlan_terminator", "vx1", terminatorEntity("vx1", true)); err != nil {
		t.Fatal(err)
	}
	dp.FailVxlanRemote(nil)
	deadline := time.Now().Add(2 * time.Second)
	for {
		if remote, _ := dp.VxlanRemote("vx1"); remote == leaf {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the refused remote was not retried")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Contract v0.17: vxlan_evpn is the dataplane's tunnel with no remote
// and the stack's learning together; either alone advertises nothing.
func TestVxlanEvpnCapability(t *testing.T) {
	a, dp, r := routedAgent(t)
	dp.SetCapabilities(&upv1.Capabilities{VxlanEvpn: true})
	if a.capabilities().GetVxlanEvpn() {
		t.Fatal("advertised without bgp among the hello's protocols")
	}
	r.SetProtocols([]upv1.RoutingProtocol{upv1.RoutingProtocol_ROUTING_PROTOCOL_BGP})
	if !a.capabilities().GetVxlanEvpn() {
		t.Fatal("not advertised with all three")
	}
	dp.SetCapabilities(&upv1.Capabilities{})
	if a.capabilities().GetVxlanEvpn() {
		t.Fatal("advertised without the dataplane's half")
	}
	b, bdp, _ := routedAgent(t)
	bdp.SetCapabilities(&upv1.Capabilities{VxlanEvpn: true, Transports: []upv1.Transport{upv1.Transport_TRANSPORT_VXLAN}})
	b.routing = nil
	if b.capabilities().GetVxlanEvpn() {
		t.Fatal("advertised with no routing stack")
	}
	// A UP without a stack follows nothing and reports what it holds.
	b.syncEvpnRemotes()
	if err := b.applyEntity("vxlan_terminator", "vx2", terminatorEntity("vx2", false)); err != nil {
		t.Fatal(err)
	}
	if s := b.vxlanTerminatorStatuses(); len(s) != 1 || s[0].GetRemoteAddress() != "10.100.3.2" {
		t.Fatalf("status %v", s)
	}
}
