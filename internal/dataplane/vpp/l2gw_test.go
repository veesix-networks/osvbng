// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"log/slog"
	"net"
	"slices"
	"strings"
	"testing"

	"go.fd.io/govpp/api"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_l2gw"
	bngpunt "github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_punt"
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

func (f *fakeAPI) L2gwLineCounters(_ context.Context, k l2gwKey) (l2gwCounters, bool, error) {
	if err := f.dump("l2gw_counters"); err != nil {
		return l2gwCounters{}, false, err
	}
	for _, c := range f.l2gwCounters {
		if (l2gwKey{c.SwIfIndex, c.Outer, c.Inner, c.Transparent}) == k {
			return c, true, nil
		}
	}
	return l2gwCounters{}, false, nil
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
	c, ok := sessionCounters(d, "l2gw_circuit", "s1")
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

// reconnect ends the window disconnect opened: the next attachment's
// client is the same fake.
func reconnect(d *Driver, api *fakeAPI) {
	d.mu.Lock()
	d.client = api
	d.mu.Unlock()
}

func l2gwLineEntity(l *upv1.L2GwCircuit) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_L2GwCircuit{L2GwCircuit: l}}
}

// Every circuit the plugin could not arm as asked is refused by name
// before any call: no handover, a reversed or out of range S-VLAN
// range, a parent this UP does not hold, a mode the driver does not
// know, a static circuit with no map or a map that neither keeps each
// S-VLAN nor translates a one-S circuit's, a map toward a parent this
// UP does not hold, and a dataplane between attachments.
func TestL2gwCircuitRefusesWhatItCannotArm(t *testing.T) {
	static := func(stack []*upv1.Tag, handoff *upv1.Handover) *upv1.AttachmentCircuit {
		ac := l2gwAC(upv1.L2GwMode_L2GW_MODE_STATIC, stack...)
		ac.L2Gw.Handoff = handoff
		return ac
	}
	toPort := func(port string, stack ...*upv1.Tag) *upv1.Handover {
		return &upv1.Handover{Parent: &upv1.Handover_Port{Port: port}, Stack: stack}
	}
	noParent := l2gwAC(upv1.L2GwMode_L2GW_MODE_PACKET, &upv1.Tag{Vid: 100})
	noParent.GetHandover().Parent = &upv1.Handover_Port{Port: "nope"}
	for name, tc := range map[string]struct {
		ac   *upv1.AttachmentCircuit
		want string
	}{
		"no handover":       {&upv1.AttachmentCircuit{L2Gw: &upv1.L2GwArming{Mode: upv1.L2GwMode_L2GW_MODE_PACKET}}, "needs a handover"},
		"reversed range":    {l2gwAC(upv1.L2GwMode_L2GW_MODE_PACKET, &upv1.Tag{Vid: 200, VidLast: 100}), "S-VLAN range 200 to 100"},
		"range past 4094":   {l2gwAC(upv1.L2GwMode_L2GW_MODE_PACKET, &upv1.Tag{Vid: 100, VidLast: 4095}), "S-VLAN range 100 to 4095"},
		"unknown parent":    {noParent, `unknown parent "nope"`},
		"unspecified mode":  {l2gwAC(upv1.L2GwMode_L2GW_MODE_UNSPECIFIED, &upv1.Tag{Vid: 100}), "l2gw mode L2GW_MODE_UNSPECIFIED"},
		"static no handoff": {static([]*upv1.Tag{{Vid: 100}}, nil), "a static L2GW circuit needs its handoff"},
		"static two tags out": {static([]*upv1.Tag{{Vid: 100}}, toPort("handoff0", &upv1.Tag{Vid: 5}, &upv1.Tag{Vid: 6})),
			"a static map keeps each S-VLAN or translates a one-S circuit's"},
		"static range translated": {static([]*upv1.Tag{{Vid: 10, VidLast: 99}}, toPort("handoff0", &upv1.Tag{Vid: 5})),
			"a static map keeps each S-VLAN or translates a one-S circuit's"},
		"static unknown handoff": {static([]*upv1.Tag{{Vid: 100}}, toPort("nope")), `attachment_circuit x: unknown handoff parent "nope"`},
	} {
		d, api := withL2gw(t)
		mustFail(t, d.applyAttachmentCircuit("x", tc.ac), tc.want)
		if _, held := d.circuits.l2gwCircuitByAC("x"); held || len(api.calls) != 0 {
			t.Fatalf("%s: held %t, calls %v", name, held, api.calls)
		}
	}
	d, api := withL2gw(t)
	disconnect(d)
	mustFail(t, d.applyAttachmentCircuit("x", l2gwAC(upv1.L2GwMode_L2GW_MODE_PACKET, &upv1.Tag{Vid: 100})), "not connected")
	assertCalls(t, api.calls, nil)
}

// A one-S static circuit may translate its S-VLAN: its line leaves
// with the one tag, 802.1ad unless the map says 802.1Q.
func TestAStaticCircuitTranslatesItsOneSVlan(t *testing.T) {
	d, api := withL2gw(t)
	ac := l2gwAC(upv1.L2GwMode_L2GW_MODE_STATIC, &upv1.Tag{Vid: 10})
	ac.L2Gw.Handoff = &upv1.Handover{Parent: &upv1.Handover_Port{Port: "handoff0"}, Stack: []*upv1.Tag{{Vid: 20}}}
	if err := d.applyAttachmentCircuit("st", ac); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"l2gw line add sw=1 s=10-10 c=0 tpid=0x8100 transparent=true handoff=9 tags=1 20.0 tpid=0x88a8 group= mac="})
}

// A circuit on a VXLAN terminator is armed on the tunnel, the
// terminator's id its parent's name (design/l2gw.md "The UP").
func TestAnL2gwCircuitInsideATerminatorIsArmedOnTheTunnel(t *testing.T) {
	d, api := withL2gw(t)
	d.circuits.addParent(12, "t-isp", net.HardwareAddr{2, 0, 0, 0, 0, 12})
	ac := l2gwAC(upv1.L2GwMode_L2GW_MODE_PACKET, &upv1.Tag{Vid: 100})
	ac.GetHandover().Parent = &upv1.Handover_VxlanTerminator{VxlanTerminator: "t-isp"}
	if err := d.applyAttachmentCircuit("wh", ac); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"l2gw arm add sw=12 s=100-100 two=false mode=2"})
	if c, _ := d.circuits.l2gwCircuitByAC("wh"); c.Parent != "t-isp" {
		t.Fatalf("parent %q", c.Parent)
	}
}

// The outer TPID a circuit's frames arrive with: the tag's own, else
// 802.1ad for the outer of two and 802.1Q for one (TR-459 R-139).
func TestL2gwOuterTpid(t *testing.T) {
	for _, tc := range []struct {
		stack []*upv1.Tag
		want  uint16
	}{
		{[]*upv1.Tag{{Vid: 100}}, tpidDot1q},
		{[]*upv1.Tag{{Vid: 100}, {Any: true}}, tpidDot1ad},
		{[]*upv1.Tag{{Vid: 100, Tpid: upv1.Tpid_TPID_DOT1Q}, {Any: true}}, tpidDot1q},
		{[]*upv1.Tag{{Vid: 100, Tpid: upv1.Tpid_TPID_DOT1AD}}, tpidDot1ad},
	} {
		if got := outerTpid(tc.stack); got != tc.want {
			t.Errorf("%v: %#x, want %#x", tc.stack, got, tc.want)
		}
	}
}

// The plugin keys an arming by its parent and first S-VLAN, so a
// circuit that moves is disarmed where it was before it is armed where
// it is; one turned static is disarmed and becomes its line, one turned
// dynamic again has the line taken. A refusal at any step is the
// entity's error, and an add VPP refused leaves nothing held.
func TestAnL2gwCircuitThatMovesIsDisarmedWhereItWas(t *testing.T) {
	d, api := withL2gw(t)
	d.circuits.addParent(12, "t-isp", net.HardwareAddr{2, 0, 0, 0, 0, 12})
	ac := l2gwAC(upv1.L2GwMode_L2GW_MODE_PACKET, &upv1.Tag{Vid: 100, VidLast: 199}, &upv1.Tag{Any: true})
	if err := d.applyAttachmentCircuit("wh", ac); err != nil {
		t.Fatal(err)
	}

	ac.GetHandover().Parent = &upv1.Handover_Port{Port: "handoff0"}
	api.calls, api.failNext = nil, "l2gw arm del"
	mustFail(t, d.applyAttachmentCircuit("wh", ac), "attachment_circuit wh: injected failure")
	assertCalls(t, api.calls, []string{"l2gw arm del sw=1 s=100-199 two=true mode=2"})
	api.calls = nil
	if err := d.applyAttachmentCircuit("wh", ac); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"l2gw arm del sw=1 s=100-199 two=true mode=2", "l2gw arm add sw=9 s=100-199 two=true mode=2"})

	ac.L2Gw = &upv1.L2GwArming{Mode: upv1.L2GwMode_L2GW_MODE_STATIC,
		Handoff: &upv1.Handover{Parent: &upv1.Handover_VxlanTerminator{VxlanTerminator: "t-isp"}}}
	api.calls = nil
	if err := d.applyAttachmentCircuit("wh", ac); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"l2gw arm del sw=9 s=100-199 two=true mode=2",
		"l2gw line add sw=9 s=100-199 c=0 tpid=0x88a8 transparent=true handoff=12 tags=0 0.0 tpid=0x0 group= mac="})

	ac.L2Gw = &upv1.L2GwArming{Mode: upv1.L2GwMode_L2GW_MODE_DHCP}
	api.calls, api.failNext = nil, "l2gw line del"
	mustFail(t, d.applyAttachmentCircuit("wh", ac), "l2gw_circuit static/wh: injected failure")
	api.calls = nil
	if err := d.applyAttachmentCircuit("wh", ac); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"l2gw arm add sw=9 s=100-199 two=true mode=1", "l2gw line del sw=9 s=100 c=0 transparent=true"})

	api.calls, api.failNext = nil, "l2gw arm add"
	mustFail(t, d.applyAttachmentCircuit("wh2", l2gwAC(upv1.L2GwMode_L2GW_MODE_PACKET, &upv1.Tag{Vid: 300})), "attachment_circuit wh2: injected failure")
	if _, held := d.circuits.l2gwCircuitByAC("wh2"); held {
		t.Fatal("a circuit VPP refused to arm is held")
	}
}

// A circuit's delete that VPP refuses, or that finds no dataplane,
// keeps the circuit for the retry: a static one's line, a dynamic one's
// arming.
func TestAnL2gwCircuitDeleteRefusedKeepsIt(t *testing.T) {
	d, api := withL2gw(t)
	st := l2gwAC(upv1.L2GwMode_L2GW_MODE_STATIC, &upv1.Tag{Vid: 10})
	st.L2Gw.Handoff = &upv1.Handover{Parent: &upv1.Handover_Port{Port: "handoff0"}}
	if err := d.applyAttachmentCircuit("st", st); err != nil {
		t.Fatal(err)
	}
	if err := d.applyAttachmentCircuit("wh", l2gwAC(upv1.L2GwMode_L2GW_MODE_PACKET, &upv1.Tag{Vid: 100})); err != nil {
		t.Fatal(err)
	}
	held := func(id string) bool { _, ok := d.circuits.l2gwCircuitByAC(id); return ok }

	api.failNext = "l2gw line del"
	mustFail(t, d.DeleteEntity("attachment_circuit", "st"), "attachment_circuit st: l2gw_circuit static/st: injected failure")
	if !held("st") {
		t.Fatal("a static circuit whose line VPP kept was forgotten")
	}

	disconnect(d)
	mustFail(t, d.DeleteEntity("attachment_circuit", "wh"), "not connected")
	reconnect(d, api)
	api.failNext = "l2gw arm del"
	mustFail(t, d.DeleteEntity("attachment_circuit", "wh"), "attachment_circuit wh: injected failure")
	if !held("wh") {
		t.Fatal("a circuit VPP kept armed was forgotten")
	}

	api.calls = nil
	for _, id := range []string{"st", "wh"} {
		if err := d.DeleteEntity("attachment_circuit", id); err != nil {
			t.Fatal(err)
		}
		if held(id) {
			t.Fatalf("%s held after its delete", id)
		}
	}
	assertCalls(t, api.calls, []string{"l2gw line del sw=1 s=10 c=0 transparent=true", "l2gw arm del sw=1 s=100-100 two=false mode=2"})
}

// A line the plugin could not take as asked is refused by name before
// any call: an empty entity, a UP without bng_l2gw, a handoff of no or
// three tags, tags not its circuit's shape, a handoff parent this UP
// does not hold, a client MAC that does not parse, and a dataplane
// between attachments; an add VPP refused leaves nothing held.
func TestL2gwLineRefusals(t *testing.T) {
	d, api := withL2gw(t)
	if err := d.applyAttachmentCircuit("wh", l2gwAC(upv1.L2GwMode_L2GW_MODE_DHCP, &upv1.Tag{Vid: 100, VidLast: 199}, &upv1.Tag{Any: true})); err != nil {
		t.Fatal(err)
	}
	line := func(edit func(*upv1.L2GwCircuit)) *upv1.Entity {
		l := &upv1.L2GwCircuit{Id: "s1", AccessAcId: "wh", Enabled: true, AccessOuterVlan: 150, AccessInnerVlan: 42,
			ClientMac: "02:00:00:00:00:01", Handoff: &upv1.Handover{Parent: &upv1.Handover_Port{Port: "handoff0"},
				Stack: []*upv1.Tag{{Vid: 200}, {Vid: 1}}}}
		edit(l)
		return l2gwLineEntity(l)
	}
	api.calls = nil
	mustFail(t, d.ApplyEntity("l2gw_circuit", "s1", &upv1.Entity{}), "l2gw_circuit s1: empty entity")
	for want, edit := range map[string]func(*upv1.L2GwCircuit){
		"a line leaves with one or two tags":  func(l *upv1.L2GwCircuit) { l.Handoff.Stack = nil },
		"leaves with one or two tags":         func(l *upv1.L2GwCircuit) { l.Handoff.Stack = append(l.Handoff.Stack, &upv1.Tag{Vid: 2}) },
		"its tags are not circuit wh's shape": func(l *upv1.L2GwCircuit) { l.AccessInnerVlan = 0 },
		`unknown handoff parent "nope"`: func(l *upv1.L2GwCircuit) {
			l.Handoff.Parent = &upv1.Handover_Port{Port: "nope"}
		},
		"l2gw_circuit s1: client_mac": func(l *upv1.L2GwCircuit) { l.ClientMac = "nope" },
	} {
		mustFail(t, d.ApplyEntity("l2gw_circuit", "s1", line(edit)), want)
	}
	d.caps.L2gw = nil
	mustFail(t, d.ApplyEntity("l2gw_circuit", "s1", line(func(*upv1.L2GwCircuit) {})), "l2gw_circuit s1: this UP has no bng_l2gw")
	d.caps.L2gw = &L2gwCapabilities{APIVersion: 1 << 16, Punt: true}
	disconnect(d)
	mustFail(t, d.ApplyEntity("l2gw_circuit", "s1", line(func(*upv1.L2GwCircuit) {})), "not connected")
	reconnect(d, api)
	assertCalls(t, api.calls, nil)

	api.failNext = "l2gw line add"
	mustFail(t, d.ApplyEntity("l2gw_circuit", "s1", line(func(*upv1.L2GwCircuit) {})), "l2gw_circuit s1: injected failure")
	d.circuits.mu.RLock()
	_, held := d.circuits.l2gwLines["s1"]
	d.circuits.mu.RUnlock()
	if held {
		t.Fatal("a line VPP refused is held")
	}
}

// A line whose tuple moved and VPP refused the delete of where it was
// stays keyed where it was, so the retry deletes it there; the client
// MAC is not sent toward a terminator (design/l2gw.md, decision 2); a
// delete refused or with no dataplane keeps the line, and one of a line
// gone makes no call.
func TestAnL2gwLineChangeOrDeleteRefusedKeepsItsKey(t *testing.T) {
	d, api := withL2gw(t)
	d.circuits.addParent(12, "t-isp", net.HardwareAddr{2, 0, 0, 0, 0, 12})
	if err := d.applyAttachmentCircuit("wh", l2gwAC(upv1.L2GwMode_L2GW_MODE_DHCP, &upv1.Tag{Vid: 100, VidLast: 199}, &upv1.Tag{Any: true})); err != nil {
		t.Fatal(err)
	}
	l := &upv1.L2GwCircuit{Id: "s1", AccessAcId: "wh", Enabled: true, AccessOuterVlan: 150, AccessInnerVlan: 42,
		ClientMac: "02:00:00:00:00:01", Handoff: &upv1.Handover{Parent: &upv1.Handover_Port{Port: "handoff0"},
			Stack: []*upv1.Tag{{Vid: 200}}}}
	mustApply(t, d, "l2gw_circuit", "s1", l2gwLineEntity(l))

	l.AccessInnerVlan = 43
	api.calls, api.failNext = nil, "l2gw line del"
	mustFail(t, d.ApplyEntity("l2gw_circuit", "s1", l2gwLineEntity(l)), "l2gw_circuit s1: injected failure")
	api.calls = nil
	l.Handoff = &upv1.Handover{Parent: &upv1.Handover_VxlanTerminator{VxlanTerminator: "t-isp"}, Stack: []*upv1.Tag{{Vid: 200}}}
	mustApply(t, d, "l2gw_circuit", "s1", l2gwLineEntity(l))
	assertCalls(t, api.calls, []string{"l2gw line del sw=1 s=150 c=42 transparent=false",
		"l2gw line add sw=1 s=150-150 c=43 tpid=0x88a8 transparent=false handoff=12 tags=1 200.0 tpid=0x88a8 group= mac="})

	disconnect(d)
	mustFail(t, d.DeleteEntity("l2gw_circuit", "s1"), "not connected")
	reconnect(d, api)
	api.failNext = "l2gw line del"
	mustFail(t, d.DeleteEntity("l2gw_circuit", "s1"), "l2gw_circuit s1: injected failure")
	api.calls = nil
	for range 2 {
		if err := d.DeleteEntity("l2gw_circuit", "s1"); err != nil {
			t.Fatal(err)
		}
	}
	assertCalls(t, api.calls, []string{"l2gw line del sw=1 s=150 c=43 transparent=false"})
}

// A line's counters are read by its access tuple, one line per read
// (ADR 0097): a line not held or one the plugin does not hold has
// none, a failed read or a missing dataplane reports none rather than
// zeros, and every read is the plugin's count at that moment.
func TestL2gwLineCountersAreReadByLine(t *testing.T) {
	d, api := withL2gw(t)
	if err := d.applyAttachmentCircuit("wh", l2gwAC(upv1.L2GwMode_L2GW_MODE_DHCP, &upv1.Tag{Vid: 100})); err != nil {
		t.Fatal(err)
	}
	mustApply(t, d, "l2gw_circuit", "s1", l2gwLineEntity(&upv1.L2GwCircuit{AccessAcId: "wh", AccessOuterVlan: 100,
		Handoff: &upv1.Handover{Parent: &upv1.Handover_Port{Port: "handoff0"}, Stack: []*upv1.Tag{{Vid: 200}}}}))
	none := func(why string) {
		t.Helper()
		if c, ok := sessionCounters(d, "l2gw_circuit", "s1"); ok {
			t.Fatalf("%s reported counters %v", why, c)
		}
	}

	if _, ok := sessionCounters(d, "l2gw_circuit", "nope"); ok {
		t.Fatal("a line not held reported counters")
	}
	api.failDump = "l2gw_counters"
	none("a failed dump")
	api.failDump = ""
	api.l2gwCounters = []l2gwCounters{{SwIfIndex: 1, Outer: 101, UpPackets: 1}}
	none("a line the plugin does not hold")
	api.l2gwCounters = []l2gwCounters{{SwIfIndex: 1, Outer: 100, UpPackets: 5, UpBytes: 500, DownPackets: 7, DownBytes: 700}}
	if c, ok := sessionCounters(d, "l2gw_circuit", "s1"); !ok || c.GetL2RxPackets() != 5 || c.GetL2RxBytes() != 500 ||
		c.GetL2TxPackets() != 7 || c.GetL2TxBytes() != 700 {
		t.Fatalf("counters %v %v", c, ok)
	}
	api.l2gwCounters[0].UpPackets = 6
	if c, _ := sessionCounters(d, "l2gw_circuit", "s1"); c.GetL2RxPackets() != 6 {
		t.Fatalf("a second read answered an older count: %v", c)
	}
	disconnect(d)
	none("no dataplane")
}

// bng_l2gw's wire forms: the capability answer without a version is
// the plugin's absence; the arming, the line (its client MAC only when
// one is given), the delete, the group state and the punt policer go
// out as the driver built them, and the counters dump decodes per line.
func TestGovppClientL2gw(t *testing.T) {
	ctx := context.Background()
	if _, err := queryL2gwCapabilities(ctx, &fakeConn{}); err == nil || !strings.Contains(err.Error(), "no api version") {
		t.Fatalf("zero answer: %v", err)
	}
	caps, err := queryL2gwCapabilities(ctx, &fakeConn{reply: func(_, reply api.Message) {
		r := reply.(*bng_l2gw.BngL2gwCapabilitiesGetReply)
		r.APIVersion, r.Punt = 1<<16|1, true
	}})
	if err != nil || *caps != (L2gwCapabilities{APIVersion: 1<<16 | 1, Punt: true}) {
		t.Fatalf("capabilities = %+v, %v", caps, err)
	}

	conn := &fakeConn{}
	c := newGovppClient(conn)
	mac := net.HardwareAddr{2, 0, 0, 0, 0, 1}
	for name, call := range map[string]func() error{
		"arm": func() error {
			return c.L2gwArm(ctx, l2gwArmArgs{SwIfIndex: 1, OuterFirst: 100, OuterLast: 199, TwoTags: true, Mode: 2}, false)
		},
		"line with mac": func() error {
			return c.L2gwLineAdd(ctx, l2gwLineArgs{SwIfIndex: 1, OuterFirst: 150, Group: "g", ClientMAC: mac})
		},
		"line":    func() error { return c.L2gwLineAdd(ctx, l2gwLineArgs{SwIfIndex: 1, OuterFirst: 150}) },
		"del":     func() error { return c.L2gwLineDel(ctx, 1, 150, 42, true) },
		"group":   func() error { return c.L2gwGroupSet(ctx, "g", true) },
		"policer": func() error { return c.PuntPolicerConfigure(ctx, protoPPP, 15000, 300) },
	} {
		if err := call(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	var adds []*bng_l2gw.BngL2gwLineAdd
	for _, req := range conn.requests {
		switch r := req.(type) {
		case *bng_l2gw.BngL2gwArmAddDel:
			if r.IsAdd || r.SwIfIndex != 1 || r.OuterFirst != 100 || r.OuterLast != 199 || !r.TwoTags || r.Mode != 2 {
				t.Errorf("arm %+v", r)
			}
		case *bng_l2gw.BngL2gwLineAdd:
			adds = append(adds, r)
		case *bng_l2gw.BngL2gwLineDel:
			if r.SwIfIndex != 1 || r.Outer != 150 || r.Inner != 42 || !r.Transparent {
				t.Errorf("del %+v", r)
			}
		case *bng_l2gw.BngL2gwGroupSet:
			if r.Name != "g" || !r.IsActive {
				t.Errorf("group %+v", r)
			}
		case *bngpunt.BngPuntPolicerConfigure:
			if r.Protocol != protoPPP || r.Rate != 15000 || r.Burst != 300 {
				t.Errorf("policer %+v", r)
			}
		}
	}
	withMAC, without := 0, 0
	for _, a := range adds {
		switch {
		case a.HasClientMac && net.HardwareAddr(a.ClientMac[:]).String() == mac.String() && a.Group == "g":
			withMAC++
		case !a.HasClientMac:
			without++
		}
	}
	if len(conn.requests) != 6 || withMAC != 1 || without != 1 {
		t.Fatalf("requests %+v", conn.requests)
	}

	got, found, err := newGovppClient(&fakeConn{stream: fakeStream{msgs: []api.Message{&bng_l2gw.BngL2gwLineCountersDetails{
		SwIfIndex: 1, Outer: 150, Inner: 42, Transparent: true, UpPackets: 5, UpBytes: 500, DownPackets: 7, DownBytes: 700,
	}}}}).L2gwLineCounters(ctx, l2gwKey{SwIfIndex: 1, Outer: 150, Inner: 42, Transparent: true})
	if err != nil || !found || got != (l2gwCounters{SwIfIndex: 1, Outer: 150, Inner: 42, Transparent: true,
		UpPackets: 5, UpBytes: 500, DownPackets: 7, DownBytes: 700}) {
		t.Fatalf("L2gwLineCounters = %+v, %v, %v", got, found, err)
	}
	// A tuple the plugin holds no line at answers nothing.
	if _, found, err := newGovppClient(&fakeConn{}).L2gwLineCounters(ctx, l2gwKey{SwIfIndex: 1, Outer: 150, Inner: 42, Transparent: true}); found || err != nil {
		t.Fatalf("L2gwLineCounters of no line = %v, %v", found, err)
	}
}

// The Hello names bng_l2gw's version whenever it answered, and earns
// L2GW only when its trigger reaches bng_punt: an armed tuple's frames
// would otherwise drop (contract v0.18).
func TestL2gwIsAdvertisedOnlyWithItsPunt(t *testing.T) {
	d := New(slog.Default(), Config{}, nil)
	d.caps.L2gw = &L2gwCapabilities{APIVersion: 1<<16 | 3}
	adv := d.Capabilities()
	if adv.GetPluginVersions()["bng_l2gw"] != "1.3" || slices.Contains(adv.GetAccessTechnologies(), upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2GW) {
		t.Fatalf("without its punt: %v", adv)
	}
	d.caps.L2gw.Punt = true
	if got := d.Capabilities().GetAccessTechnologies(); !slices.Contains(got, upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2GW) {
		t.Fatalf("with its punt: %v", got)
	}
}
