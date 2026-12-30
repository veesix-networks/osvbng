// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

func srgEntity(state upv1.Srg_RequestedState, gateways ...string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{
		Id: "srg-1", VirtualMac: "02:00:5e:00:01:01", RequestedState: state,
		LogicalPorts: []string{"access0"}, BackupStrategy: upv1.Srg_BACKUP_STRATEGY_FULL,
		GatewayIpv4Addresses: gateways,
	}}}
}

// SRG-3, SRG-8, SRG-9 at the driver: an active group programs the
// plugin with its members and gateways and is active; backup is the
// same group flagged off; a state change alone is a flag flip
// (6.7.6.1); inject on a grouped port carries the virtual MAC only
// while active.
func TestSrgApplyStateAndVirtualMac(t *testing.T) {
	d, api := newEntityDriver(t)
	changes := 0
	d.cfg.OnSrgChange = func() { changes++ }
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)); err != nil {
		t.Fatal(err)
	}
	api.calls = nil

	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		"srg srg-1 vmac=02:00:5e:00:01:01 members=[101] add=true",
		"srg srg-1 gateway 10.1.1.1 add=true",
	})
	if mac, err := d.injectSourceMAC("access0", "srg-1"); err == nil {
		t.Fatalf("backup group lends its MAC: %s", mac)
	}
	st := d.SrgStatuses()
	if len(st) != 1 || st[0].GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_BACKUP || st[0].GetCondition() != upv1.SrgStatus_CONDITION_UP {
		t.Fatalf("status %v", st)
	}
	if changes != 1 {
		t.Fatalf("status change signalled %d times, want 1", changes)
	}

	// Switchover to active: one flag flip, nothing reinstalled.
	api.calls = nil
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"srg srg-1 active=true"})
	if mac, err := d.injectSourceMAC("access0", "srg-1"); err != nil || mac.String() != "02:00:5e:00:01:01" {
		t.Fatalf("active group MAC %v %v", mac, err)
	}
	if mac, err := d.injectSourceMAC("access0", ""); err != nil || mac.String() != "02:00:5e:00:01:01" {
		t.Fatalf("a frame naming no group on a port with one active group: %v %v", mac, err)
	}
	if d.SrgStatuses()[0].GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE || changes != 2 {
		t.Fatalf("status after activation %v, changes %d", d.SrgStatuses(), changes)
	}

	// Re-assert unchanged: nothing programmed, nothing signalled.
	api.calls = nil
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
	if changes != 2 {
		t.Fatalf("unchanged re-assert signalled a change")
	}

	// Gateway set changes in place (6.7.6 flags and state only).
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1", "10.1.2.1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"srg srg-1 gateway 10.1.2.1 add=true"})
}

// 6.7.6.1: a virtual MAC or logical port change is delete then create.
func TestSrgMacOrPortChangeRecreates(t *testing.T) {
	d, api := newEntityDriver(t)
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE)); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	changed := srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE)
	changed.GetSrg().VirtualMac = "02:00:5e:00:01:02"
	if err := d.ApplyEntity("srg", "srg-1", changed); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		"srg srg-1 vmac=02:00:5e:00:01:01 members=[] add=false",
		"srg srg-1 vmac=02:00:5e:00:01:02 members=[] add=true",
		"srg srg-1 active=true",
	})
	api.calls = nil
	if err := d.DeleteEntity("srg", "srg-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"srg srg-1 vmac=02:00:5e:00:01:02 members=[] add=false"})
	if len(d.SrgStatuses()) != 0 {
		t.Fatal("deleted group still reported")
	}
	if err := d.DeleteEntity("srg", "srg-1"); err != nil {
		t.Fatalf("second delete not idempotent: %v", err)
	}
}

// A circuit that joins or leaves a grouped port joins or leaves the
// group's membership in the plugin.
func TestSrgMembershipFollowsCircuits(t *testing.T) {
	d, api := newEntityDriver(t)
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC()); err != nil {
		t.Fatal(err)
	}
	var srgCalls []string
	for _, c := range api.calls {
		if strings.HasPrefix(c, "srg ") {
			srgCalls = append(srgCalls, c)
		}
	}
	// One add over the existing group (bng_srg 1.3's upsert, ADR 0047):
	// no delete, so the active group's virtual MAC never leaves the
	// circuits that stay, and nothing the plugin holds is re-sent.
	assertCalls(t, srgCalls, []string{"srg srg-1 vmac=02:00:5e:00:01:01 members=[101] add=true"})

	// A second circuit on the port: the same one call with both.
	second := qinqAC()
	second.GetAttachmentCircuit().Id = "ac-2"
	second.GetAttachmentCircuit().GetVlan().InnerVlan = 201
	api.calls = nil
	if err := d.ApplyEntity("attachment_circuit", "ac-2", second); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, filterCalls(api.calls, "srg "), []string{"srg srg-1 vmac=02:00:5e:00:01:01 members=[101 102] add=true"})

	// A circuit leaving with its sub-interface: no call, since the
	// plugin drops a deleted interface from its groups by itself.
	api.calls = nil
	if err := d.DeleteEntity("attachment_circuit", "ac-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, filterCalls(api.calls, "srg "), nil)

	// A retune is a new interface: the old circuit goes and the new one
	// comes, and the group hears of both in one call.
	retuned := qinqAC()
	retuned.GetAttachmentCircuit().Id = "ac-2"
	retuned.GetAttachmentCircuit().GetVlan().InnerVlan = 202
	api.calls = nil
	if err := d.ApplyEntity("attachment_circuit", "ac-2", retuned); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, filterCalls(api.calls, "srg "), []string{"srg srg-1 vmac=02:00:5e:00:01:01 members=[103] add=true"})

	// A bng_srg without replace has the change refused by name, never
	// realized as the delete and re-create.
	d.caps.Srg = &SrgCapabilities{APIVersion: 1<<16 | 2}
	api.calls = nil
	err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC())
	if err == nil || !strings.Contains(err.Error(), "no replace capability") {
		t.Fatalf("membership change without replace: %v", err)
	}
	if len(filterCalls(api.calls, "srg ")) != 0 {
		t.Fatalf("group programmed without replace: %v", api.calls)
	}
}

// VPP gives a new sub-interface the index the last deleted one had,
// and bng_srg drops a deleted interface from its groups. A circuit
// retuned on a grouped port so comes back with its old index and in
// no group: the group is told of it all the same, or its subscribers
// are answered by nobody (osvbng #1060).
func TestARetunedCircuitThatKeepsItsIndexIsPutBackInItsGroup(t *testing.T) {
	d, api := newEntityDriver(t)
	api.reuseIdx = true
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC()); err != nil {
		t.Fatal(err)
	}
	retuned := qinqAC()
	retuned.GetAttachmentCircuit().GetVlan().InnerVlan = 202
	api.calls = nil
	if err := d.ApplyEntity("attachment_circuit", "ac-1", retuned); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, filterCalls(api.calls, "srg "), []string{"srg srg-1 vmac=02:00:5e:00:01:01 members=[101] add=true"})

	// Unchanged after that: the re-assert sends nothing.
	api.calls = nil
	if err := d.ApplyEntity("attachment_circuit", "ac-1", retuned); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, filterCalls(api.calls, "srg "), nil)
}

// 6.7.6.1 for the logical ports: a changed port list is the delete
// and re-create, like the virtual MAC; an adopted group's list is not
// compared, since adoption knows only the ports its members sit on.
func TestSrgPortChangeRecreates(t *testing.T) {
	d, api := newEntityDriver(t)
	d.circuits.addParent(2, "access1", nil)
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE)); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	two := srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE)
	two.GetSrg().LogicalPorts = []string{"access0", "access1"}
	if err := d.ApplyEntity("srg", "srg-1", two); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		"srg srg-1 vmac=02:00:5e:00:01:01 members=[] add=false",
		"srg srg-1 vmac=02:00:5e:00:01:01 members=[] add=true",
		"srg srg-1 active=true",
	})
	// The same list in another order is the same ports.
	api.calls = nil
	two.GetSrg().LogicalPorts = []string{"access1", "access0"}
	if err := d.ApplyEntity("srg", "srg-1", two); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
	// Another port in place of one, the count the same: recreated.
	api.calls = nil
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE)); err != nil {
		t.Fatal(err)
	}
	other := srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE)
	other.GetSrg().LogicalPorts = []string{"access1"}
	api.calls = nil
	if err := d.ApplyEntity("srg", "srg-1", other); err != nil {
		t.Fatal(err)
	}
	if len(api.calls) == 0 || api.calls[0] != "srg srg-1 vmac=02:00:5e:00:01:01 members=[] add=false" {
		t.Fatalf("a changed port was not recreated: %v", api.calls)
	}
}

// The group's own re-apply finds its members changed (a refresh the
// plugin refused when the circuit came): the one add, refused by name
// on a plugin without replace and retried on the next apply.
func TestSrgReapplyChangesItsMembersInPlace(t *testing.T) {
	d, api := newEntityDriver(t)
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	d.caps.Srg = &SrgCapabilities{APIVersion: 1<<16 | 2}
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC()); err == nil {
		t.Fatal("membership change without replace accepted")
	}
	err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1"))
	if err == nil || !strings.Contains(err.Error(), "no replace capability") {
		t.Fatalf("re-apply without replace: %v", err)
	}
	d.caps.Srg = &SrgCapabilities{APIVersion: 1<<16 | 3, Replace: true}
	api.calls = nil
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"srg srg-1 vmac=02:00:5e:00:01:01 members=[101] add=true"})
}

// ADR 0069 point 8: a group with no logical port, one that holds only
// LNS tunnel groups, is programmed with no circuit, announces nothing
// and moves by the CP's request alone, each move one flag flip.
func TestSrgWithNoLogicalPortMovesByRequestAlone(t *testing.T) {
	d, api := newEntityDriver(t)
	portless := func(state upv1.Srg_RequestedState) *upv1.Entity {
		e := srgEntity(state)
		e.GetSrg().LogicalPorts = nil
		return e
	}
	mustApply(t, d, "srg", "srg-1", portless(upv1.Srg_REQUESTED_STATE_ACTIVE))
	assertCalls(t, api.calls, []string{
		"srg srg-1 vmac=02:00:5e:00:01:01 members=[] add=true",
		"srg srg-1 active=true",
	})
	if st := d.SrgStatuses(); len(st) != 1 || st[0].GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE ||
		st[0].GetCondition() != upv1.SrgStatus_CONDITION_UP {
		t.Fatalf("status %v", st)
	}

	api.calls = nil
	mustApply(t, d, "srg", "srg-1", portless(upv1.Srg_REQUESTED_STATE_ACTIVE))
	assertCalls(t, api.calls, nil)

	mustApply(t, d, "srg", "srg-1", portless(upv1.Srg_REQUESTED_STATE_BACKUP))
	assertCalls(t, api.calls, []string{"srg srg-1 active=false"})
	if st := d.SrgStatuses(); st[0].GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_BACKUP {
		t.Fatalf("status %v", st)
	}
}

// Honest refusals: what this UP does not implement is an error the
// CP sees, never a silent degrade.
func TestSrgRefusals(t *testing.T) {
	d, _ := newEntityDriver(t)
	cases := []struct {
		name string
		mut  func(s *upv1.Srg)
		want string
	}{
		{"track logical port", func(s *upv1.Srg) { s.RequestedState = upv1.Srg_REQUESTED_STATE_TRACK_LOGICAL_PORT }, "track logical port"},
		{"partial state", func(s *upv1.Srg) { s.BackupStrategy = upv1.Srg_BACKUP_STRATEGY_PARTIAL }, "partial state"},
		{"no mac", func(s *upv1.Srg) { s.VirtualMac = "" }, "virtual mac"},
		{"unknown port", func(s *upv1.Srg) { s.LogicalPorts = []string{"access9"} }, "unknown logical port"},
		{"track with no port", func(s *upv1.Srg) {
			s.LogicalPorts, s.RequestedState = nil, upv1.Srg_REQUESTED_STATE_TRACK_LOGICAL_PORT
		}, "track logical port on a group with no logical port"},
		{"ipv6 gateway", func(s *upv1.Srg) { s.GatewayIpv6Addresses = []string{"2001:db8::1"} }, "ipv6"},
		{"no state", func(s *upv1.Srg) { s.RequestedState = upv1.Srg_REQUESTED_STATE_UNSPECIFIED }, "no requested state"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE)
			tc.mut(e.GetSrg())
			err := d.ApplyEntity("srg", "srg-1", e)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

// SRG-16 at the driver, the activation burst (TR-459 4.5.47.2): a
// member becoming active announces every session on the group's
// ports from the virtual MAC with the circuit's exact tags, whether
// it is created active or flipped in place; a member with no sessions
// sends nothing; becoming backup never announces; a failed announce
// is logged, not a failed apply, because the state is already active.
func TestSrgActivationAnnouncesSessions(t *testing.T) {
	d, api := withIpoe(t)
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)); err != nil {
		t.Fatal(err)
	}
	// Created active before any session: the state flip, and nothing
	// to announce (the announce is the group's sessions', ADR 0065
	// point 4; a session installed on an ungrouped port stays the
	// port's, ADR 0034's recorded gap).
	api.calls = nil
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		"srg srg-1 vmac=02:00:5e:00:01:01 members=[101] add=true",
		"srg srg-1 gateway 10.1.1.1 add=true",
		"srg srg-1 active=true",
	})
	sess := &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "sess-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:07",
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.10"},
	}}}
	if err := d.ApplyEntity("ipoe_session", "sess-1", sess); err != nil {
		t.Fatal(err)
	}
	if s, ok := d.circuits.sessionByID("sess-1"); !ok || s.Srg != "srg-1" || s.LocalMAC != "02:00:5e:00:01:01" {
		t.Fatalf("session on a grouped port: %+v", s)
	}

	// To backup: no announce. Back to active in place: announced, and
	// a failed announce does not fail the apply.
	api.calls = nil
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"srg srg-1 active=false"})
	api.calls = nil
	api.failNext = "announce"
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")); err != nil {
		t.Fatalf("a failed announce failed the apply: %v", err)
	}
	assertCalls(t, api.calls, []string{"srg srg-1 active=true", "srg srg-1 announce 101:100/200/8100:10.1.1.1"})
	if d.SrgStatuses()[0].GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE {
		t.Fatal("not active after the flip")
	}

	// A session on an inner-any circuit has no exact tags for its
	// frames and is refused at the install (ADR 0036 point 4), so the
	// burst carries the other session only.
	innerAny := &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: &upv1.AttachmentCircuit{
		Id: "ac-2", Enabled: true,
		Transport: &upv1.AttachmentCircuit_Handover{Handover: &upv1.Handover{
			Parent: &upv1.Handover_Port{Port: "access0"}, Stack: []*upv1.Tag{{Vid: 300}, {Any: true}},
		}},
	}}}
	if err := d.ApplyEntity("attachment_circuit", "ac-2", innerAny); err != nil {
		t.Fatal(err)
	}
	sess2 := &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "sess-2", AcId: "ac-2", ClientMac: "02:00:00:00:00:08",
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.11"},
	}}}
	if err := d.ApplyEntity("ipoe_session", "sess-2", sess2); err == nil || !strings.Contains(err.Error(), "any inner tag") {
		t.Fatalf("a session on an inner-any circuit: %v", err)
	}
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"srg srg-1 active=true", "srg srg-1 announce 101:100/200/8100:10.1.1.1"})

	// With no session to announce, no call at all.
	for _, id := range []string{"sess-1", "sess-2"} {
		if err := d.DeleteEntity("ipoe_session", id); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"srg srg-1 active=true"})
}

// ADR 0067 amendment point 1 (TR-459 6.9.18 value 2): between a VPP's
// death and the next attachment's adoption the groups are the last
// life's memory and are reported NOT_READY with the reason, the state
// as it was held, so a dataplane that is restarting is a member
// starting and never a lost core. A death the liveness watch has not
// noticed yet is seen by the API socket. A driver that never attached
// reports its groups as they are.
func TestGroupsAreNotReadyWhileTheDataplaneIsDetached(t *testing.T) {
	d, _ := newEntityDriver(t)
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	one := func() *upv1.SrgStatus {
		t.Helper()
		st := d.SrgStatuses()
		if len(st) != 1 {
			t.Fatalf("statuses %v", st)
		}
		return st[0]
	}
	if s := one(); s.GetCondition() != upv1.SrgStatus_CONDITION_UP || s.GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE {
		t.Fatalf("attached: %v", s)
	}
	d.mu.Lock()
	d.detached = true
	d.mu.Unlock()
	if s := one(); s.GetCondition() != upv1.SrgStatus_CONDITION_NOT_READY || s.GetDetail() != "the dataplane is not attached" ||
		s.GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE {
		t.Fatalf("detached: %v", s)
	}
	d.mu.Lock()
	d.detached = false
	d.mu.Unlock()

	// The socket is asked only of a standing attachment with one.
	dead := func(string) bool { return false }
	if d.detachedNow(dead) {
		t.Fatal("a driver that never attached counts as detached")
	}
	d.mu.Lock()
	d.att = &attachment{}
	d.mu.Unlock()
	if d.detachedNow(dead) {
		t.Fatal("a driver with no api socket counts as detached")
	}
	d.cfg.APISocket = "/run/vpp/api.sock"
	if !d.detachedNow(dead) || d.detachedNow(func(string) bool { return true }) {
		t.Fatal("the api socket's answer is not what decides for a standing attachment")
	}
}
