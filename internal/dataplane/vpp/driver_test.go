// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"testing"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// A DHCPv4 discover as it arrives on a QinQ circuit: dst mac, src mac,
// 0x8100 outer 100, 0x8100 inner 200, then IPv4.
func qinqFrame() []byte {
	return []byte{
		0x02, 0xfe, 0x00, 0x00, 0x00, 0x01,
		0x02, 0x00, 0x00, 0x00, 0x00, 0x02,
		0x81, 0x00, 0x00, 0x64, // outer vlan 100
		0x81, 0x00, 0x00, 0xc8, // inner vlan 200
		0x08, 0x00, // ipv4
		0x45, 0x00, 0x01, 0x1e,
	}
}

func untaggedFrame() []byte {
	return []byte{
		0x02, 0xfe, 0x00, 0x00, 0x00, 0x01,
		0x02, 0x00, 0x00, 0x00, 0x00, 0x02,
		0x08, 0x00,
		0x45, 0x00, 0x01, 0x1e,
	}
}

func startDriver(t *testing.T, f *fakePlugin, ports map[uint32]string) *Driver {
	t.Helper()

	d := New(slog.Default(), f.config(), ports)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("driver did not stop on context cancel")
		}
	})

	// Attach happens inside Run; wait for it rather than racing it.
	waitFor(t, "attach", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.att != nil
	})
	return d
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func TestPuntedFrameBecomesCpriFrame(t *testing.T) {
	f := newFakePlugin(t, 2, 8, 8, 512)
	d := startDriver(t, f, map[uint32]string{1: "access0", 2: "access1"})

	frame := qinqFrame()
	f.punt(0, 1, protoDHCPv4, frame, 1234567890)

	var got *cpriv1.UpFrame
	select {
	case got = <-d.Punts():
	case <-time.After(5 * time.Second):
		t.Fatal("no frame arrived on the punt channel")
	}

	vlan := got.GetCircuit().GetVlan()
	if vlan.GetPort() != "access0" {
		t.Errorf("port = %q, want access0", vlan.GetPort())
	}
	if vlan.GetOuterVlan() != 100 || vlan.GetInnerVlan() != 200 {
		t.Errorf("vlans = %d/%d, want 100/200",
			vlan.GetOuterVlan(), vlan.GetInnerVlan())
	}
	if got.GetProtocol() != cpriv1.Protocol_PROTOCOL_DHCPV4 {
		t.Errorf("protocol = %v", got.GetProtocol())
	}
	if !bytes.Equal(got.GetPayload(), frame) {
		t.Errorf("payload = %x, want %x", got.GetPayload(), frame)
	}
	if got.GetRxNs() != 1234567890 {
		t.Errorf("rx_ns = %d", got.GetRxNs())
	}
	// The plugin named no class for it, which is its continuing.
	if got.GetPuntClass() != cpriv1.PuntClass_PUNT_CLASS_CONTINUING {
		t.Errorf("punt_class = %v", got.GetPuntClass())
	}
}

// Contract v0.20 (ADR 0099 point 2, OVL-2): the class the plugin read
// from the message type reaches the CP on the frame, each of the three
// as the contract's, and a value this driver does not know as
// continuing, never as a frame without a class, which the CP would
// drop last.
func TestThePluginsClassRidesTheCpriFrame(t *testing.T) {
	f := newFakePlugin(t, 1, 8, 8, 512)
	d := startDriver(t, f, map[uint32]string{1: "access0"})
	for class, want := range map[uint8]cpriv1.PuntClass{
		puntClassContinuing: cpriv1.PuntClass_PUNT_CLASS_CONTINUING,
		puntClassNew:        cpriv1.PuntClass_PUNT_CLASS_NEW,
		puntClassEnding:     cpriv1.PuntClass_PUNT_CLASS_ENDING,
		9:                   cpriv1.PuntClass_PUNT_CLASS_CONTINUING,
	} {
		f.class = class
		f.punt(0, 1, protoDHCPv4, untaggedFrame(), 1)
		select {
		case got := <-d.Punts():
			if got.GetPuntClass() != want {
				t.Errorf("class %d arrived as %v, want %v", class, got.GetPuntClass(), want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no frame arrived for class %d", class)
		}
	}
}

// Every VPP thread has its own ring; the driver must drain all of them,
// not just the one that happened to signal.
func TestAllPuntRingsAreDrained(t *testing.T) {
	f := newFakePlugin(t, 4, 8, 8, 512)
	d := startDriver(t, f, map[uint32]string{1: "access0"})

	for ringIdx := uint32(0); ringIdx < 4; ringIdx++ {
		f.punt(ringIdx, 1, protoPPPoEDiscovery, untaggedFrame(), uint64(ringIdx))
	}

	seen := map[uint64]bool{}
	for i := 0; i < 4; i++ {
		select {
		case frame := <-d.Punts():
			seen[frame.GetRxNs()] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d of 4 frames arrived", len(seen))
		}
	}
	for ringIdx := uint64(0); ringIdx < 4; ringIdx++ {
		if !seen[ringIdx] {
			t.Errorf("frame from ring %d never arrived", ringIdx)
		}
	}
}

// An index with no port name is a frame the CP could only misplace.
func TestUnknownInterfaceIsDroppedNotGuessed(t *testing.T) {
	f := newFakePlugin(t, 1, 8, 8, 512)
	d := startDriver(t, f, map[uint32]string{1: "access0"})

	f.punt(0, 99, protoDHCPv4, untaggedFrame(), 1)
	waitFor(t, "translate failure", func() bool { return d.Stats().TranslateFail == 1 })

	select {
	case frame := <-d.Punts():
		t.Fatalf("frame with unknown interface reached the CP: %v", frame)
	case <-time.After(200 * time.Millisecond):
	}

	// The ring must still have drained, or one bad frame would wedge it.
	f.punt(0, 1, protoDHCPv4, untaggedFrame(), 2)
	select {
	case <-d.Punts():
	case <-time.After(5 * time.Second):
		t.Fatal("ring stalled after a rejected descriptor")
	}
}

func TestUnknownProtocolIsDropped(t *testing.T) {
	f := newFakePlugin(t, 1, 8, 8, 512)
	d := startDriver(t, f, map[uint32]string{1: "access0"})

	f.punt(0, 1, protoCount+7, untaggedFrame(), 1)
	waitFor(t, "translate failure", func() bool { return d.Stats().TranslateFail == 1 })
}

// The punt leg sheds instead of blocking: a stalled CP must never stop
// the rings draining, and what it sheds is the OLDEST frame, counted
// (ADR 0010, amendment of 2026-10-30; vbng #301).
func TestFullPuntQueueShedsTheOldestAndKeepsDraining(t *testing.T) {
	f := newFakePlugin(t, 1, 64, 8, 512)
	d := startDriver(t, f, map[uint32]string{1: "access0"})

	for i := 0; i < 32; i++ {
		f.punt(0, 1, protoDHCPv4, untaggedFrame(), uint64(i))
	}

	r := f.puntRing(0)
	waitFor(t, "ring fully drained", func() bool { return r.loadTail() == r.loadHead() })

	s := d.Stats()
	if s.Punted != 32 || s.QueueDrops != 24 || s.QueueDepth != 8 || s.QueueCapacity != 8 || s.QueueHighWater != 8 {
		t.Fatalf("stats %+v, want 32 punted, 24 shed, the queue full at 8", s)
	}
	for want := uint64(24); want < 32; want++ {
		if got := (<-d.Punts()).GetRxNs(); got != want {
			t.Fatalf("queued frame %d, want %d: the newest are kept in order", got, want)
		}
	}
}

// Inject receives an L3-up payload and the DRIVER builds the Ethernet
// header from identity only it holds: the CP-is-L2-ignorant contract,
// verified byte by byte here.
func TestInjectBuildsEthernetFromLocalIdentity(t *testing.T) {
	f := newFakePlugin(t, 1, 8, 8, 512)
	d := startDriver(t, f, map[uint32]string{7: "access0"})
	portMAC := net.HardwareAddr{0x02, 0xfe, 0, 0, 0, 7}
	d.circuits.addParent(7, "access0", portMAC)

	// A minimal IPv4 payload unicast to 10.1.1.10.
	payload := make([]byte, 28)
	payload[0] = 0x45
	copy(payload[16:20], []byte{10, 1, 1, 10})

	err := d.Inject(&cpriv1.CpFrame{
		Target: &cpriv1.CpFrame_Circuit{Circuit: &cpriv1.CircuitRef{
			Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{
				Port: "access0", OuterVlan: 100, InnerVlan: 7,
			}},
		}},
		ClientMac: "02:00:00:00:00:42",
		Payload:   payload,
	})
	if err != nil {
		t.Fatal(err)
	}

	frames := f.readEgress()
	if len(frames) != 1 {
		t.Fatalf("egress frames = %d, want 1", len(frames))
	}
	if frames[0].SwIfIndex != 7 {
		t.Errorf("sw_if_index = %d, want 7", frames[0].SwIfIndex)
	}
	got := frames[0].Payload
	want := []byte{
		0x02, 0x00, 0x00, 0x00, 0x00, 0x42, // dst = client
		0x02, 0xfe, 0x00, 0x00, 0x00, 0x07, // src = port's own MAC
		0x81, 0x00, 0x00, 100, // outer 100
		0x81, 0x00, 0x00, 7, // inner 7
		0x08, 0x00, // ipv4
	}
	if !bytes.Equal(got[:22], want) {
		t.Errorf("l2 header = % x, want % x", got[:22], want)
	}
	if !bytes.Equal(got[22:], payload) {
		t.Errorf("payload mangled")
	}
	if f.egressSignals() == 0 {
		t.Error("egress eventfd was never signalled")
	}

	// IP broadcast destination becomes L2 broadcast, untagged circuit
	// gets no tags.
	bcast := make([]byte, 28)
	bcast[0] = 0x45
	copy(bcast[16:20], []byte{255, 255, 255, 255})
	if err := d.Inject(&cpriv1.CpFrame{
		Target: &cpriv1.CpFrame_Circuit{Circuit: &cpriv1.CircuitRef{
			Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0"}},
		}},
		ClientMac: "02:00:00:00:00:42",
		Payload:   bcast,
	}); err != nil {
		t.Fatal(err)
	}
	got = f.readEgress()[0].Payload
	for i := 0; i < 6; i++ {
		if got[i] != 0xff {
			t.Fatalf("broadcast dst = % x", got[:6])
		}
	}
	if got[12] != 0x08 || got[13] != 0x00 {
		t.Fatalf("untagged frame has unexpected tags: % x", got[12:14])
	}
}

func TestInjectRejectsWhatItCannotPlace(t *testing.T) {
	f := newFakePlugin(t, 1, 8, 8, 64)
	d := startDriver(t, f, map[uint32]string{7: "access0"})
	d.circuits.addParent(7, "access0", net.HardwareAddr{0x02, 0xfe, 0, 0, 0, 7})

	cases := []struct {
		name  string
		frame *cpriv1.CpFrame
	}{
		{"unknown circuit", &cpriv1.CpFrame{Target: &cpriv1.CpFrame_Circuit{Circuit: &cpriv1.CircuitRef{AcId: "ac-x"}}}},
		{"no arrival at all", &cpriv1.CpFrame{Target: &cpriv1.CpFrame_Circuit{Circuit: &cpriv1.CircuitRef{}}}},
		{"unknown port", &cpriv1.CpFrame{
			Target: &cpriv1.CpFrame_Circuit{Circuit: &cpriv1.CircuitRef{
				Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access9"}},
			}},
			Payload: []byte{1, 2, 3},
		}},
		{"no client mac on a unicast payload", &cpriv1.CpFrame{
			Target: &cpriv1.CpFrame_Circuit{Circuit: &cpriv1.CircuitRef{
				Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0"}},
			}},
			Payload: append([]byte{0x45}, make([]byte, 27)...),
		}},
		{"larger than a slot", &cpriv1.CpFrame{
			Target: &cpriv1.CpFrame_Circuit{Circuit: &cpriv1.CircuitRef{
				Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0"}},
			}},
			ClientMac: "02:00:00:00:00:42",
			Payload: func() []byte {
				p := make([]byte, 65) // 65 + 14B ethernet > 64B slot
				p[0] = 0x45
				return p
			}(),
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := d.Inject(tc.frame); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
	if got := len(f.readEgress()); got != 0 {
		t.Fatalf("%d frames reached the egress ring", got)
	}
}

func TestAttachRefusesAForeignRegion(t *testing.T) {
	f := newFakePlugin(t, 1, 8, 8, 512)
	f.corruptVersion(shmVersion + 1)

	d := New(slog.Default(), f.config(), map[uint32]string{1: "access0"})
	err := d.Run(context.Background())
	if err == nil {
		t.Fatal("attached to a region with the wrong protocol version")
	}
}

func TestVlanTags(t *testing.T) {
	cases := []struct {
		name         string
		frame        []byte
		outer, inner uint32
	}{
		{"untagged", untaggedFrame(), 0, 0},
		{"qinq", qinqFrame(), 100, 200},
		{"single tag", []byte{
			0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 2,
			0x81, 0x00, 0x00, 0x64,
			0x08, 0x00, 0x45, 0x00,
		}, 100, 0},
		{"802.1ad outer", []byte{
			0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 2,
			0x88, 0xa8, 0x00, 0x64,
			0x81, 0x00, 0x00, 0xc8,
		}, 100, 200},
		{"runt", []byte{1, 2, 3}, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outer, inner := vlanTags(tc.frame)
			if outer != tc.outer || inner != tc.inner {
				t.Fatalf("vlans = %d/%d, want %d/%d", outer, inner, tc.outer, tc.inner)
			}
		})
	}
}

func TestUnimplementedEntitiesFailLoudly(t *testing.T) {
	d := New(slog.Default(), Config{}, map[uint32]string{})
	// Implemented type, no API connection: a real error, not silence.
	if err := d.ApplyEntity("vrf", "vrf-1",
		&upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-1"}}}); err == nil {
		t.Fatal("apply without a vpp connection must fail")
	}
	// Unimplemented type: refused, never silently accepted.
	if err := d.ApplyEntity("acl", "acl-1", &upv1.Entity{}); err == nil {
		t.Fatal("unimplemented apply must fail loudly")
	}
	if err := d.DeleteEntity("acl", "acl-1"); err == nil {
		t.Fatal("unimplemented delete must fail loudly")
	}
	// Deleting something never programmed is idempotent success.
	if err := d.DeleteEntity("vrf", "vrf-1"); err != nil {
		t.Fatal(err)
	}
}

// SRG-10 (TR-459 R-108): a backup member answers nothing for the
// subscribers on its group's ports, so their punts stop at this edge,
// counted; the same port punts again once the group is active, and a
// port in no group is never gated.
func TestBackupGroupPuntsAreDropped(t *testing.T) {
	f := newFakePlugin(t, 1, 8, 8, 512)
	d := startDriver(t, f, map[uint32]string{1: "access0", 2: "access1"})
	d.putSrg(&srgState{id: "srg-1", ports: []string{"access0"}, active: false})

	f.punt(0, 1, protoDHCPv4, untaggedFrame(), 1)
	waitFor(t, "backup drop", func() bool { return d.Stats().BackupDrops == 1 })
	select {
	case frame := <-d.Punts():
		t.Fatalf("punt from a backup member reached the CP: %v", frame)
	case <-time.After(200 * time.Millisecond):
	}

	f.punt(0, 2, protoDHCPv4, untaggedFrame(), 2)
	select {
	case <-d.Punts():
	case <-time.After(5 * time.Second):
		t.Fatal("ungrouped port gated")
	}

	d.putSrg(&srgState{id: "srg-1", ports: []string{"access0"}, active: true})
	f.punt(0, 1, protoDHCPv4, untaggedFrame(), 3)
	select {
	case <-d.Punts():
	case <-time.After(5 * time.Second):
		t.Fatal("active member gated")
	}
	if d.Stats().BackupDrops != 1 {
		t.Fatalf("backup drops %d, want 1", d.Stats().BackupDrops)
	}
}
