// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package nosaic

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/settings"
)

// start runs a driver against a fake daemon and returns once the driver
// has learned its port, asked for its traps and opened the resync.
func start(t *testing.T) (*Driver, *Fake) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "app.sock")
	fake, err := NewFake(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	kv, _ := settings.Parse("socket=" + path + ",ports=access0:swp1,arp-rate=200,dhcp-rate=500")
	epoch := make(chan string, 1)
	d, err := Open(slog.New(slog.DiscardHandler), kv, func(id string) { epoch <- id }, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go d.Run(ctx)
	if r := next(t, fake); r.Op != 'Q' || r.Ifce != "swp1" {
		t.Fatalf("first request = %c %q, want Q swp1", r.Op, r.Ifce)
	}
	traps := map[byte][]byte{}
	for range 2 {
		r := next(t, fake)
		if r.Op != 'T' || len(r.Rest) != 3 {
			t.Fatalf("request = %c % x, want a trap", r.Op, r.Rest)
		}
		traps[r.Rest[0]] = r.Rest[1:]
	}
	if !bytes.Equal(traps[classARP], []byte{0, 200}) || !bytes.Equal(traps[classDHCP], []byte{0x01, 0xf4}) {
		t.Fatalf("traps = %v, want ARP at 200 and DHCP at 500 packets a second", traps)
	}
	if r := next(t, fake); r.Op != 'G' {
		t.Fatalf("request = %c, want the resync opened before the epoch", r.Op)
	}
	select {
	case <-epoch:
	case <-time.After(2 * time.Second):
		t.Fatal("no epoch after the resync was opened")
	}
	return d, fake
}

func next(t *testing.T, f *Fake) Request {
	t.Helper()
	select {
	case r := <-f.Seen:
		return r
	case <-time.After(2 * time.Second):
		t.Fatal("the daemon saw no request")
		return Request{}
	}
}

func none(t *testing.T, f *Fake, why string) {
	t.Helper()
	select {
	case r := <-f.Seen:
		t.Fatalf("%s: the daemon was sent %c % x", why, r.Op, r.Rest)
	case <-time.After(150 * time.Millisecond):
	}
}

// anyInner is the usual circuit: a port, an outer tag, any inner tag.
func anyInner() *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: &upv1.AttachmentCircuit{
		Id: "ac1", UnnumberedCoreInterfaceId: "lo0",
		Transport: &upv1.AttachmentCircuit_Handover{Handover: &upv1.Handover{
			Parent: &upv1.Handover_Port{Port: "access0"},
			Stack:  []*upv1.Tag{{Vid: 100}, {Any: true}},
		}},
	}}}
}

func gateway() *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_CoreInterface{CoreInterface: &upv1.CoreInterface{
		Id: "lo0", Ipv4Addresses: []string{"10.1.1.1/24"},
	}}}
}

func session(ip string, inner uint32) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "s1", AcId: "ac1", ClientMac: "02:00:00:00:00:02", InnerVlan: inner,
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: ip},
	}}}
}

func apply(t *testing.T, d *Driver, typeName, id string, e *upv1.Entity) {
	t.Helper()
	if err := d.ApplyEntity(typeName, id, e); err != nil {
		t.Fatal(err)
	}
}

func TestACircuitThatTakesAnyInnerTagIsOneSubInterface(t *testing.T) {
	d, fake := start(t)
	apply(t, d, "attachment_circuit", "ac1", anyInner())
	if r := next(t, fake); r.Op != 'S' || r.Ifce != "swp1" || !bytes.Equal(r.Rest, []byte{0, 100, 0, 0}) {
		t.Fatalf("request = %c %q % x, want S swp1 with outer 100 and inner 0 for any", r.Op, r.Ifce, r.Rest)
	}
	apply(t, d, "attachment_circuit", "ac1", anyInner())
	none(t, fake, "an unchanged circuit applied again")
	if err := d.DeleteEntity("attachment_circuit", "ac1"); err != nil {
		t.Fatal(err)
	}
	if r := next(t, fake); r.Op != 's' || !bytes.Equal(r.Rest, []byte{0, 100, 0, 0}) {
		t.Fatalf("request = %c % x, want the sub-interface removed", r.Op, r.Rest)
	}
}

func TestASessionIsOneNeighbourWithTheInnerTagItArrivedOn(t *testing.T) {
	d, fake := start(t)
	apply(t, d, "attachment_circuit", "ac1", anyInner())
	next(t, fake)
	apply(t, d, "ipoe_session", "s1", session("10.1.1.10", 207))
	r := next(t, fake)
	want := []byte{0, 100, 0, 207, 10, 1, 1, 10, 2, 0, 0, 0, 0, 2}
	if r.Op != 'N' || r.Ifce != "swp1" || !bytes.Equal(r.Rest, want) {
		t.Fatalf("request = %c %q % x, want N swp1 % x", r.Op, r.Ifce, r.Rest, want)
	}
	apply(t, d, "ipoe_session", "s1", session("10.1.1.10", 207))
	none(t, fake, "an unchanged session applied again")

	// The same address behind another inner tag is one call: its new
	// shape, never a remove and an add.
	apply(t, d, "ipoe_session", "s1", session("10.1.1.10", 208))
	if r := next(t, fake); r.Op != 'N' || r.Rest[3] != 208 {
		t.Fatalf("a session that moved tag was sent as %c % x, want one N", r.Op, r.Rest)
	}
	if err := d.DeleteEntity("ipoe_session", "s1"); err != nil {
		t.Fatal(err)
	}
	if r := next(t, fake); r.Op != 'n' || !bytes.Equal(r.Rest, []byte{0, 100, 0, 208, 10, 1, 1, 10}) {
		t.Fatalf("request = %c % x, want the neighbour removed", r.Op, r.Rest)
	}
}

func TestASessionThatCannotBeProgrammedIsRefused(t *testing.T) {
	d, fake := start(t)
	apply(t, d, "attachment_circuit", "ac1", anyInner())
	next(t, fake)
	for why, e := range map[string]*upv1.Entity{
		"no address":   session("", 207),
		"no inner tag": session("10.1.1.10", 0),
	} {
		if err := d.ApplyEntity("ipoe_session", "s1", e); err == nil {
			t.Errorf("a session with %s was accepted", why)
		}
	}
	none(t, fake, "refused sessions")
}

func TestTheResyncIsClosedOnceTheMirrorIsBack(t *testing.T) {
	d, fake := start(t)
	d.SweepMirrorDevices()
	if r := next(t, fake); r.Op != 'g' {
		t.Fatalf("request = %c, want the resync closed", r.Op)
	}
}

func dhcpFrame(outer, inner byte) []byte {
	return append([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 2, 0, 0, 0, 0, 2,
		0x81, 0x00, 0x00, outer, 0x81, 0x00, 0x00, inner, 0x08, 0x00}, make([]byte, 40)...)
}

func TestTrappedDHCPIsPuntedByRoleNameWithBothTags(t *testing.T) {
	d, fake := start(t)
	apply(t, d, "attachment_circuit", "ac1", anyInner())
	next(t, fake)
	frame := dhcpFrame(100, 207)
	if err := fake.Punt("swp1", frame); err != nil {
		t.Fatal(err)
	}
	select {
	case up := <-d.Punts():
		v := up.GetCircuit().GetVlan()
		if v.GetPort() != "access0" || v.GetOuterVlan() != 100 || v.GetInnerVlan() != 207 {
			t.Fatalf("arrival = %v, want access0 100.207", v)
		}
		if up.GetCircuit().GetAcId() != "ac1" || !bytes.Equal(up.GetPayload(), frame) {
			t.Fatalf("ac_id %q or payload differs", up.GetCircuit().GetAcId())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no punt reached the driver's queue")
	}
}

func TestAFrameFromAnInterfaceWithNoRoleIsDropped(t *testing.T) {
	d, fake := start(t)
	if err := fake.Punt("swp9", dhcpFrame(100, 207)); err != nil {
		t.Fatal(err)
	}
	select {
	case up := <-d.Punts():
		t.Fatalf("a punt with no port name was queued: %v", up)
	case <-time.After(200 * time.Millisecond):
	}
}

// arpRequest is who-has target tell 10.1.1.10, from 02:00:00:00:00:02 on
// tags 100.207.
func arpRequest(target [4]byte, op byte) []byte {
	f := []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 2, 0, 0, 0, 0, 2,
		0x81, 0x00, 0, 100, 0x81, 0x00, 0, 207, 0x08, 0x06,
		0, 1, 0x08, 0x00, 6, 4, 0, op,
		2, 0, 0, 0, 0, 2, 10, 1, 1, 10,
		0, 0, 0, 0, 0, 0}
	return append(f, target[:]...)
}

func TestARPForTheCircuitsGatewayIsAnsweredHereAndNeverPunted(t *testing.T) {
	d, fake := start(t)
	apply(t, d, "core_interface", "lo0", gateway())
	apply(t, d, "attachment_circuit", "ac1", anyInner())
	next(t, fake)
	if err := fake.Punt("swp1", arpRequest([4]byte{10, 1, 1, 1}, 1)); err != nil {
		t.Fatal(err)
	}
	r := next(t, fake)
	want := append([]byte{2, 0, 0, 0, 0, 2}, FakeMAC...) // to the requester, from the port
	want = append(want, 0x81, 0x00, 0, 100, 0x81, 0x00, 0, 207, 0x08, 0x06,
		0, 1, 0x08, 0x00, 6, 4, 0, 2)
	want = append(want, FakeMAC...)
	want = append(want, 10, 1, 1, 1, 2, 0, 0, 0, 0, 2, 10, 1, 1, 10)
	if r.Op != 'I' || r.Ifce != "swp1" || !bytes.HasPrefix(r.Rest, want) {
		t.Fatalf("reply = %c %q\n got % x\nwant % x", r.Op, r.Ifce, r.Rest, want)
	}
	select {
	case up := <-d.Punts():
		t.Fatalf("ARP was sent to the CP: %v", up)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestARPThisUPIsNotTheTargetOfIsNotAnswered(t *testing.T) {
	d, fake := start(t)
	apply(t, d, "core_interface", "lo0", gateway())
	apply(t, d, "attachment_circuit", "ac1", anyInner())
	next(t, fake)
	fake.Punt("swp1", arpRequest([4]byte{10, 1, 1, 77}, 1)) // another subscriber's address
	none(t, fake, "ARP for an address that is not a gateway of the circuit")
	fake.Punt("swp1", arpRequest([4]byte{10, 1, 1, 1}, 2)) // a reply, not a request
	none(t, fake, "an ARP reply")
}

func TestInjectIsFramedWithTheArrivalsTagsAndAZeroSource(t *testing.T) {
	d, fake := start(t)
	ip := make([]byte, 28)
	ip[0] = 0x45
	copy(ip[16:], []byte{255, 255, 255, 255})
	err := d.Inject(&cpriv1.CpFrame{
		Target: &cpriv1.CpFrame_Circuit{Circuit: &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_Vlan{
			Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: 100, InnerVlan: 207}}}},
		Payload: ip, ClientMac: "02:00:00:00:00:02",
	})
	if err != nil {
		t.Fatal(err)
	}
	r := next(t, fake)
	head := []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0, 0, 0, 0, 0, 0,
		0x81, 0x00, 0, 100, 0x81, 0x00, 0, 207, 0x08, 0x00, 0x45}
	if r.Op != 'I' || r.Ifce != "swp1" || !bytes.HasPrefix(r.Rest, head) {
		t.Fatalf("inject = %c %q % x", r.Op, r.Ifce, r.Rest[:min(len(r.Rest), 24)])
	}
}
