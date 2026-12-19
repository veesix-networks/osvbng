// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
)

// A batch is applied configuration first, a session's supporting
// entities next and the session entities last, the sender's order kept
// within a rank (design/cgnat.md "As built": a session programmed
// before its NatMapping forwards its first packets untranslated).
func TestApplyOrderPutsAMappingBeforeItsSession(t *testing.T) {
	in := []*upv1.Entity{
		{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{Id: "s-1"}}},
		{Kind: &upv1.Entity_NatMapping{NatMapping: &upv1.NatMapping{Id: "s-1"}}},
		{Kind: &upv1.Entity_PppoeSession{PppoeSession: &upv1.PppoeSession{Id: "s-2"}}},
		{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-1"}}},
		{Kind: &upv1.Entity_NatMapping{NatMapping: &upv1.NatMapping{Id: "s-2"}}},
		{Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: &upv1.AttachmentCircuit{Id: "ac-1"}}},
	}
	var got []string
	for _, e := range applyOrdered(in) {
		typeName, id, _ := contract.EntityKey(e)
		got = append(got, typeName+"/"+id)
	}
	want := []string{"vrf/vrf-1", "attachment_circuit/ac-1", "nat_mapping/s-1", "nat_mapping/s-2", "ipoe_session/s-1", "pppoe_session/s-2"}
	if len(got) != len(want) {
		t.Fatalf("order %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order %v, want %v", got, want)
		}
	}
	// The sender's slice is left as sent.
	if typeName, _, _ := contract.EntityKey(in[0]); typeName != "ipoe_session" {
		t.Fatal("the batch was reordered in place")
	}
}

// design/vxlan.md "Order": a terminator after the Vrf of its underlay
// and before what names it as a parent, the groups that list it as a
// logical port and the circuits inside it, which keep the sender's
// order between them; the sessions last. Deletions run it in reverse.
func TestApplyOrderPutsATerminatorBetweenItsVrfAndWhatNamesIt(t *testing.T) {
	in := []*upv1.Entity{
		{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{Id: "s-1"}}},
		vxlanCircuit("ac-1"),
		{Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{Id: "srg-1"}}},
		terminator("vx-1"),
		{Kind: &upv1.Entity_CoreInterface{CoreInterface: &upv1.CoreInterface{Id: "ci-1"}}},
		{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-1"}}},
	}
	var got []string
	for _, e := range applyOrdered(in) {
		typeName, id, _ := contract.EntityKey(e)
		got = append(got, typeName+"/"+id)
	}
	want := []string{"vrf/vrf-1", "core_interface/ci-1", "vxlan_terminator/vx-1", "attachment_circuit/ac-1", "srg/srg-1", "ipoe_session/s-1"}
	if !slices.Equal(got, want) {
		t.Fatalf("order %v, want %v", got, want)
	}

	dels := []*upv1.Deletion{
		{EntityType: "vrf", EntityId: "vrf-1"}, {EntityType: "vxlan_terminator", EntityId: "vx-1"},
		{EntityType: "srg", EntityId: "srg-1"}, {EntityType: "attachment_circuit", EntityId: "ac-1"},
		{EntityType: "nat_mapping", EntityId: "s-1"}, {EntityType: "ipoe_session", EntityId: "s-1"},
	}
	got = got[:0]
	for _, d := range deleteOrdered(dels, func(typeName, _ string) int { return applyRank(typeName, nil) }) {
		got = append(got, d.GetEntityType())
	}
	want = []string{"ipoe_session", "nat_mapping", "srg", "attachment_circuit", "vxlan_terminator", "vrf"}
	if !slices.Equal(got, want) {
		t.Fatalf("deletion order %v, want %v", got, want)
	}
	if dels[0].GetEntityType() != "vrf" {
		t.Fatal("the deletions were reordered in place")
	}
}

func terminator(id string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_VxlanTerminator{VxlanTerminator: &upv1.VxlanTerminator{
		Id: id, Vni: 5001, LocalAddress: "192.0.2.1", RemoteAddress: "198.51.100.7"}}}
}

func vxlanCircuit(id string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: &upv1.AttachmentCircuit{
		Id: id, Transport: &upv1.AttachmentCircuit_Handover{Handover: &upv1.Handover{
			Parent: &upv1.Handover_VxlanTerminator{VxlanTerminator: "vx-1"}}}}}}
}

// orderedDataplane is the mock with the order of what it was asked kept,
// and the VPP driver's dependency between a group and the terminator it
// lists as a logical port: the group is refused until the terminator is
// held.
type orderedDataplane struct {
	*Mock
	mu  sync.Mutex
	ops []string
}

func (o *orderedDataplane) ApplyEntity(typeName, id string, e *upv1.Entity) error {
	if typeName == "srg" && !o.Has("vxlan_terminator", "vx-1") {
		return errors.New("srg: unknown logical port \"vx-1\"")
	}
	if err := o.pairRefusal(typeName, id); err != nil && !o.Has(typeName, id) {
		return err
	}
	if err := o.Mock.ApplyEntity(typeName, id, e); err != nil {
		return err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.ops = append(o.ops, "apply "+typeName)
	return nil
}

// pairRefusal is the VPP driver's port pair (vbng #637) for the uplinks
// of TestUntaggedUplinkBeforeVlanUplink: the vlan uplink held first
// pairs the port under its role name, which then takes no untagged
// uplink, and an untagged uplink's pair does not go from under the vlan
// uplink's.
func (o *orderedDataplane) pairRefusal(typeName, id string) error {
	if typeName == "core_interface" && id == "ci-untagged" && o.Has("core_interface", "ci-core-10") {
		return errors.New("core_interface ci-untagged: the vlan uplink ci-core-10 holds port \"uplink0\"'s pair")
	}
	return nil
}

func (o *orderedDataplane) DeleteEntity(typeName, id string) error {
	if err := o.pairRefusal(typeName, id); err != nil {
		return err
	}
	o.mu.Lock()
	o.ops = append(o.ops, "delete "+typeName)
	o.mu.Unlock()
	return o.Mock.DeleteEntity(typeName, id)
}

func (o *orderedDataplane) taken() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := o.ops
	o.ops = nil
	return out
}

// A restore puts the mirror back in the batch's order, so a terminator,
// its group and its circuit land in one pass; a full sync that asserts
// none of them sweeps them in reverse, what names an entity before it.
func TestRestoreAndSweepFollowTheOrder(t *testing.T) {
	m := testMirror(t)
	for _, e := range []*upv1.Entity{vxlanCircuit("ac-1"), {Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{Id: "srg-1"}}},
		terminator("vx-1"), {Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-1"}}},
		{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{Id: "s-1"}}}} {
		typeName, id, _ := contract.EntityKey(e)
		if err := m.Put(typeName, id, e, 1, 1); err != nil {
			t.Fatal(err)
		}
	}
	dp := &orderedDataplane{Mock: NewMock()}
	a := New(slog.Default(), "node-1", "up-lab-1", dp, m)
	a.OnDataplaneEpoch("dp-1")
	if got, want := dp.taken(), []string{"apply vrf", "apply vxlan_terminator", "apply attachment_circuit", "apply srg", "apply ipoe_session"}; !slices.Equal(got, want) {
		t.Fatalf("restore %v, want %v", got, want)
	}
	if _, err := runScript(t, a, 0, cpScript()[:3]); err == nil {
		t.Fatal("serve did not end with the stream")
	}
	got := dp.taken()
	rank := func(op string) int { return applyRank(strings.TrimPrefix(op, "delete "), nil) }
	if len(got) != 5 || !slices.IsSortedFunc(got, func(x, y string) int { return rank(y) - rank(x) }) ||
		got[len(got)-2] != "delete vxlan_terminator" {
		t.Fatalf("sweep %v, want the session first, the terminator after its circuit and group, the vrf last", got)
	}
}

// A network instance removed with a loopback still in it, one commit:
// the batch names the Vrf's deletion first, and the agent deletes the
// interface before it, through the path a live batch takes.
func TestALiveBatchDeletesAnInterfaceBeforeItsVrf(t *testing.T) {
	dp := &orderedDataplane{Mock: NewMock()}
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	lo := &upv1.Entity{Kind: &upv1.Entity_CoreInterface{CoreInterface: &upv1.CoreInterface{
		Id: "ci-lo-x", VrfId: "blue", Kind: &upv1.CoreInterface_Loopback{Loopback: &upv1.CoreLoopback{KernelMirror: true}}}}}
	script := append(cpScript()[:3],
		&upv1.CpMessage{Kind: &upv1.CpMessage_Apply{Apply: &upv1.Apply{Generation: gen(2), Upserts: []*upv1.Entity{
			{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "blue"}}}, lo}}}},
		&upv1.CpMessage{Kind: &upv1.CpMessage_Apply{Apply: &upv1.Apply{Generation: gen(3), Deletions: []*upv1.Deletion{
			{EntityType: "vrf", EntityId: "blue"}, {EntityType: "core_interface", EntityId: "ci-lo-x"}}}}})
	if _, err := runScript(t, a, 0, script); err == nil {
		t.Fatal("serve did not end with the stream")
	}
	got := dp.taken()
	if want := []string{"apply vrf", "apply core_interface", "delete core_interface", "delete vrf"}; !slices.Equal(got, want) {
		t.Fatalf("order %v, want %v", got, want)
	}
}

func uplink(id string, vlan uint32) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_CoreInterface{CoreInterface: &upv1.CoreInterface{
		Id: id, Kind: &upv1.CoreInterface_Uplink{Uplink: &upv1.CoreUplink{Port: "uplink0", Vlan: vlan, KernelMirror: true}}}}}
}

// vbng #637 (Brandon, 2026-12-07): a port with an untagged and a vlan
// uplink keeps the untagged uplink's pair as the port's, which the VPP
// driver gives it only when the untagged uplink comes first. A batch, a
// restore and a retry tick apply it first, whatever the order sent,
// listed (the mirror lists ci-core-10 first) or held in, and a batch's
// deletions and a sweep delete it last, the deletion's entity read from
// the mirror; one the mirror does not hold ranks as configuration.
func TestUntaggedUplinkBeforeVlanUplink(t *testing.T) {
	vrf1 := &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-1"}}}
	var got []string
	for _, e := range applyOrdered([]*upv1.Entity{uplink("ci-core-10", 10), terminator("vx-1"), uplink("ci-untagged", 0), vrf1}) {
		typeName, id, _ := contract.EntityKey(e)
		got = append(got, typeName+"/"+id)
	}
	// The Vrf first of all: every interface may be bound into it.
	if want := []string{"vrf/vrf-1", "core_interface/ci-untagged", "core_interface/ci-core-10", "vxlan_terminator/vx-1"}; !slices.Equal(got, want) {
		t.Fatalf("order %v, want %v", got, want)
	}

	m := testMirror(t)
	for _, e := range []*upv1.Entity{uplink("ci-core-10", 10), uplink("ci-untagged", 0)} {
		_, id, _ := contract.EntityKey(e)
		if err := m.Put("core_interface", id, e, 1, 1); err != nil {
			t.Fatal(err)
		}
	}
	dp := &orderedDataplane{Mock: NewMock()}
	a := New(slog.Default(), "node-1", "up-lab-1", dp, m)

	got = got[:0]
	for _, d := range deleteOrdered([]*upv1.Deletion{
		{EntityType: "core_interface", EntityId: "ci-untagged"}, {EntityType: "vrf", EntityId: "vrf-1"},
		{EntityType: "core_interface", EntityId: "ci-core-10"}, {EntityType: "core_interface", EntityId: "ci-gone"},
	}, a.deletionRank) {
		got = append(got, d.GetEntityId())
	}
	// The Vrf last of all, after every interface, the one the mirror
	// does not hold included: a network instance removed with an
	// interface still in it deleted the Vrf first when the two shared
	// a rank, and the dataplane refused it ("still bound by a core
	// interface") until the CP's audit sent it again.
	if want := []string{"ci-core-10", "ci-untagged", "ci-gone", "vrf-1"}; !slices.Equal(got, want) {
		t.Fatalf("deletion order %v, want %v", got, want)
	}

	a.OnDataplaneEpoch("dp-1")
	a.mu.Lock()
	left := len(a.pending)
	a.mu.Unlock()
	if left != 0 || !dp.Has("core_interface", "ci-untagged") || !dp.Has("core_interface", "ci-core-10") {
		t.Fatalf("restore left %d pending: %v", left, dp.taken())
	}
	if _, err := runScript(t, a, 0, cpScript()[:3]); err == nil {
		t.Fatal("serve did not end with the stream")
	}
	if dp.Has("core_interface", "ci-untagged") || dp.Has("core_interface", "ci-core-10") {
		t.Fatal("the sweep left an uplink: the untagged one went first")
	}

	dp2 := &orderedDataplane{Mock: NewMock()}
	a2 := New(slog.Default(), "node-1", "up-lab-1", dp2, testMirror(t))
	a2.mu.Lock()
	a2.pending[[2]string{"core_interface", "ci-core-10"}] = &pendingEntity{entity: uplink("ci-core-10", 10), gen: gen(1)}
	a2.pending[[2]string{"core_interface", "ci-untagged"}] = &pendingEntity{entity: uplink("ci-untagged", 0), gen: gen(1)}
	a2.mu.Unlock()
	if !a2.retryPending(&scriptedStream{ctx: context.Background()}) {
		t.Fatal("nothing converged")
	}
	a2.mu.Lock()
	left = len(a2.pending)
	a2.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d left pending after one tick", left)
	}
}

// A retry tick applies what is pending in the batch's order, so a group
// that waited on its terminator converges in the tick the terminator
// does.
func TestRetryFollowsTheOrder(t *testing.T) {
	dp := &orderedDataplane{Mock: NewMock()}
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	a.mu.Lock()
	a.pending[[2]string{"srg", "srg-1"}] = &pendingEntity{entity: &upv1.Entity{Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{Id: "srg-1"}}}, gen: gen(1)}
	a.pending[[2]string{"vxlan_terminator", "vx-1"}] = &pendingEntity{entity: terminator("vx-1"), gen: gen(1)}
	a.mu.Unlock()
	st := &scriptedStream{ctx: context.Background()}
	if !a.retryPending(st) {
		t.Fatal("nothing converged")
	}
	a.mu.Lock()
	left := len(a.pending)
	a.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d left pending after one tick: %v", left, dp.taken())
	}
}
