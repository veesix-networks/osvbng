// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"net"
	"strings"
	"testing"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

func (f *fakeAPI) L2gwArm(_ context.Context, a l2gwArmArgs, isAdd bool) error {
	op := "del"
	if isAdd {
		op = "add"
	}
	return f.record("l2gw arm %s sw=%d s=%d-%d two=%t mode=%d", op, a.SwIfIndex, a.OuterFirst, a.OuterLast, a.TwoTags, a.Mode)
}

func (f *fakeAPI) L2gwLineAdd(_ context.Context, a l2gwLineArgs) error {
	return f.record("l2gw line add sw=%d s=%d-%d c=%d tpid=%#x transparent=%t handoff=%d tags=%d %d.%d tpid=%#x group=%s mac=%s",
		a.SwIfIndex, a.OuterFirst, a.OuterLast, a.Inner, a.OuterTpid, a.Transparent,
		a.HandoffSwIfIndex, a.HandoffNTags, a.HandoffOuter, a.HandoffInner, a.HandoffOuterTpid, a.Group, a.ClientMAC)
}

func (f *fakeAPI) L2gwLineDel(_ context.Context, sw uint32, outer, inner uint16, transparent bool) error {
	return f.record("l2gw line del sw=%d s=%d c=%d transparent=%t", sw, outer, inner, transparent)
}

func (f *fakeAPI) L2gwGroupSet(_ context.Context, name string, active bool) error {
	return f.record("l2gw group %s active=%t", name, active)
}

func (f *fakeAPI) L2gwLineCounters(context.Context) ([]l2gwCounters, error) {
	return f.l2gwCounters, f.dump("l2gw_counters")
}

// withL2gw is an entity driver whose VPP answered for bng_l2gw, with a
// port "handoff0" beside "access0".
func withL2gw(t *testing.T) (*Driver, *fakeAPI) {
	t.Helper()
	d, api := newEntityDriver(t)
	d.caps.L2gw = &L2gwCapabilities{APIVersion: 1 << 16, Punt: true}
	d.circuits.addParent(9, "handoff0", net.HardwareAddr{2, 0, 0, 0, 0, 9})
	return d, api
}

func l2gwAC(mode upv1.L2GwMode, stack ...*upv1.Tag) *upv1.AttachmentCircuit {
	return &upv1.AttachmentCircuit{Enabled: true, L2Gw: &upv1.L2GwArming{Mode: mode},
		Transport: &upv1.AttachmentCircuit_Handover{Handover: &upv1.Handover{
			Parent: &upv1.Handover_Port{Port: "access0"}, Stack: stack}}}
}

func lastCalls(api *fakeAPI, n int) []string {
	if len(api.calls) < n {
		return api.calls
	}
	return api.calls[len(api.calls)-n:]
}

// An L2GW circuit is armed on its parent, never made a sub-interface;
// an unchanged re-assert makes no call and a new mode is one add in
// place (rule 12); the delete disarms (design/l2gw.md "The UP").
func TestAnL2gwCircuitIsArmedOnItsParent(t *testing.T) {
	d, api := withL2gw(t)
	ac := l2gwAC(upv1.L2GwMode_L2GW_MODE_PACKET, &upv1.Tag{Vid: 100, VidLast: 199}, &upv1.Tag{Any: true})
	if err := d.applyAttachmentCircuit("wh", ac); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(api.calls, "\n"); strings.Contains(got, "subif") || !strings.Contains(got, "l2gw arm add sw=1 s=100-199 two=true mode=2") {
		t.Fatalf("calls:\n%s", got)
	}
	n := len(api.calls)
	if err := d.applyAttachmentCircuit("wh", ac); err != nil || len(api.calls) != n {
		t.Fatalf("re-assert: err %v, calls %v", err, api.calls[n:])
	}
	ac.L2Gw.Mode = upv1.L2GwMode_L2GW_MODE_DHCP
	if err := d.applyAttachmentCircuit("wh", ac); err != nil {
		t.Fatal(err)
	}
	if got := api.calls[n:]; len(got) != 1 || got[0] != "l2gw arm add sw=1 s=100-199 two=true mode=1" {
		t.Fatalf("mode change: %v", got)
	}
	if err := d.deleteAttachmentCircuit("wh"); err != nil {
		t.Fatal(err)
	}
	if got := lastCalls(api, 1)[0]; got != "l2gw arm del sw=1 s=100-199 two=true mode=1" {
		t.Fatalf("delete: %s", got)
	}
}

// Refused by name: a range on any other circuit, a stack that is not
// one S or an S and any C, and a UP without bng_l2gw.
func TestL2gwCircuitRefusals(t *testing.T) {
	d, _ := withL2gw(t)
	plain := l2gwAC(upv1.L2GwMode_L2GW_MODE_PACKET, &upv1.Tag{Vid: 100, VidLast: 110})
	plain.L2Gw = nil
	if err := d.applyAttachmentCircuit("x", plain); err == nil || !strings.Contains(err.Error(), "L2GW circuit's only") {
		t.Fatalf("range elsewhere: %v", err)
	}
	if err := d.applyAttachmentCircuit("x", l2gwAC(upv1.L2GwMode_L2GW_MODE_PACKET, &upv1.Tag{Vid: 100}, &upv1.Tag{Vid: 7})); err == nil {
		t.Fatal("an exact inner tag was accepted")
	}
	d.caps.L2gw = nil
	if err := d.applyAttachmentCircuit("x", l2gwAC(upv1.L2GwMode_L2GW_MODE_STATIC, &upv1.Tag{Vid: 100})); err == nil || !strings.Contains(err.Error(), "no bng_l2gw") {
		t.Fatalf("no plugin: %v", err)
	}
}

// A dynamic line is one add with its access tuple and its handoff's
// tags; the client MAC rides only toward a port (decision 2); a line
// whose tuple moved is deleted where it was; the counters are the
// plugin's per line, as L2 frames.
func TestAnL2gwLineIsOneAddKeyedByItsTuple(t *testing.T) {
	d, api := withL2gw(t)
	if err := d.applyAttachmentCircuit("wh", l2gwAC(upv1.L2GwMode_L2GW_MODE_DHCP, &upv1.Tag{Vid: 100, VidLast: 199}, &upv1.Tag{Any: true})); err != nil {
		t.Fatal(err)
	}
	line := &upv1.L2GwCircuit{Id: "s1", AccessAcId: "wh", Enabled: true, AccessOuterVlan: 150, AccessInnerVlan: 42,
		SrgId: "g1", ClientMac: "02:00:00:00:00:01",
		Handoff: &upv1.Handover{Parent: &upv1.Handover_Port{Port: "handoff0"},
			Stack: []*upv1.Tag{{Vid: 200, Tpid: upv1.Tpid_TPID_DOT1Q}, {Vid: 1}}}}
	if err := d.applyL2gwLine("s1", line); err != nil {
		t.Fatal(err)
	}
	want := "l2gw line add sw=1 s=150-150 c=42 tpid=0x88a8 transparent=false handoff=9 tags=2 200.1 tpid=0x8100 group=g1 mac=02:00:00:00:00:01"
	if got := lastCalls(api, 1)[0]; got != want {
		t.Fatalf("add:\n got %s\nwant %s", got, want)
	}
	line.AccessInnerVlan = 43
	if err := d.applyL2gwLine("s1", line); err != nil {
		t.Fatal(err)
	}
	if got := lastCalls(api, 2); got[0] != "l2gw line del sw=1 s=150 c=42 transparent=false" {
		t.Fatalf("moved tuple: %v", got)
	}
	api.l2gwCounters = []l2gwCounters{{SwIfIndex: 1, Outer: 150, Inner: 43, UpPackets: 5, UpBytes: 500, DownPackets: 7, DownBytes: 700}}
	c, ok := d.SessionCounters("l2gw_circuit", "s1")
	if !ok || c.GetL2RxPackets() != 5 || c.GetL2TxBytes() != 700 {
		t.Fatalf("counters %v %v", c, ok)
	}
	if err := d.DeleteEntity("l2gw_circuit", "s1"); err != nil {
		t.Fatal(err)
	}
	if got := lastCalls(api, 1)[0]; got != "l2gw line del sw=1 s=150 c=43 transparent=false" {
		t.Fatalf("delete: %s", got)
	}
}

// A static circuit is its one transparent line over its whole range,
// programmed with it and arming nothing (configuration, not a session:
// R-173); its delete takes the line; a dynamic line outside its
// circuit's range, or on a static circuit, is refused.
func TestAStaticCircuitIsItsTransparentLine(t *testing.T) {
	d, api := withL2gw(t)
	d.circuits.addParent(12, "t-isp", net.HardwareAddr{2, 0, 0, 0, 0, 12})
	ac := l2gwAC(upv1.L2GwMode_L2GW_MODE_STATIC, &upv1.Tag{Vid: 10, VidLast: 99})
	ac.L2Gw.Handoff = &upv1.Handover{Parent: &upv1.Handover_VxlanTerminator{VxlanTerminator: "t-isp"}}
	ac.L2Gw.SrgId = "g1"
	if err := d.applyAttachmentCircuit("st", ac); err != nil {
		t.Fatal(err)
	}
	for _, c := range api.calls {
		if strings.HasPrefix(c, "l2gw arm") {
			t.Fatalf("a static circuit armed triggers: %s", c)
		}
	}
	if got := lastCalls(api, 1)[0]; !strings.Contains(got, "s=10-99 c=0 tpid=0x8100 transparent=true handoff=12 tags=0") || !strings.HasSuffix(got, "group=g1 mac=") {
		t.Fatalf("static add: %s", got)
	}
	n := len(api.calls)
	if err := d.applyAttachmentCircuit("st", ac); err != nil || len(api.calls) != n {
		t.Fatalf("re-assert: %v %v", err, api.calls[n:])
	}
	if err := d.applyL2gwLine("x", &upv1.L2GwCircuit{AccessAcId: "st", AccessOuterVlan: 10,
		Handoff: &upv1.Handover{Parent: &upv1.Handover_Port{Port: "handoff0"}, Stack: []*upv1.Tag{{Vid: 5}}}}); err == nil {
		t.Fatal("a dynamic line on a static circuit was accepted")
	}
	if err := d.deleteAttachmentCircuit("st"); err != nil {
		t.Fatal(err)
	}
	if got := lastCalls(api, 1)[0]; got != "l2gw line del sw=1 s=10 c=0 transparent=true" {
		t.Fatalf("delete: %s", got)
	}
	if err := d.applyAttachmentCircuit("wh", l2gwAC(upv1.L2GwMode_L2GW_MODE_DHCP, &upv1.Tag{Vid: 100})); err != nil {
		t.Fatal(err)
	}
	bad := &upv1.L2GwCircuit{Id: "x", AccessAcId: "wh", AccessOuterVlan: 5,
		Handoff: &upv1.Handover{Parent: &upv1.Handover_Port{Port: "handoff0"}, Stack: []*upv1.Tag{{Vid: 5}}}}
	if err := d.applyL2gwLine("x", bad); err == nil {
		t.Fatal("a line outside its circuit's range was accepted")
	}
}

// A trigger is named by the armed circuit whose parent and range hold
// it, and dropped when none does (rule 5, L2GW-17).
func TestATriggerIsNamedByItsArmedCircuit(t *testing.T) {
	d, _ := withL2gw(t)
	if err := d.applyAttachmentCircuit("wh", l2gwAC(upv1.L2GwMode_L2GW_MODE_PACKET, &upv1.Tag{Vid: 100, VidLast: 199}, &upv1.Tag{Any: true})); err != nil {
		t.Fatal(err)
	}
	frame := func(s, c uint16) []byte {
		f := make([]byte, 64)
		copy(f[12:], []byte{0x88, 0xa8, byte(s >> 8), byte(s), 0x81, 0x00, byte(c >> 8), byte(c), 0x08, 0x06})
		return f
	}
	up, err := toUpFrame(puntDesc{SwIfIndex: 1, Protocol: protoL2GWTrigger}, frame(150, 42), d.circuits)
	if err != nil {
		t.Fatal(err)
	}
	if up.GetCircuit().GetAcId() != "wh" || up.GetProtocol() != cpriv1.Protocol_PROTOCOL_TRIGGER ||
		up.GetCircuit().GetVlan().GetOuterVlan() != 150 || up.GetCircuit().GetVlan().GetInnerVlan() != 42 {
		t.Fatalf("frame %v", up)
	}
	if _, err := toUpFrame(puntDesc{SwIfIndex: 1, Protocol: protoL2GWTrigger}, frame(300, 42), d.circuits); err == nil {
		t.Fatal("a trigger outside every armed range was named")
	}
}
