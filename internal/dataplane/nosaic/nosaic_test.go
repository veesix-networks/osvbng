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

func start(t *testing.T) (*Driver, *Fake) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sub.sock")
	fake, err := NewFake(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	kv, _ := settings.Parse("socket=" + path + ",ports=access0:swp1")
	epoch := make(chan string, 1)
	d, err := Open(slog.New(slog.DiscardHandler), kv, func(id string) { epoch <- id }, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go d.Run(ctx)
	if r := next(t, fake); r.Op != 'P' || r.Ifce != "swp1" {
		t.Fatalf("first request = %c %q, want P swp1", r.Op, r.Ifce)
	}
	select {
	case <-epoch:
	case <-time.After(2 * time.Second):
		t.Fatal("no epoch after the punts were asked for")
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

func circuit() *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: &upv1.AttachmentCircuit{
		Id: "ac1", Transport: &upv1.AttachmentCircuit_Vlan{Vlan: &upv1.VlanTransport{Port: "access0", OuterVlan: 100, InnerVlan: 200}},
	}}}
}

func session(ip string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "s1", AcId: "ac1", ClientMac: "02:00:00:00:00:02",
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: ip},
	}}}
}

func TestPuntNamesThePortByRoleAndCarriesBothTags(t *testing.T) {
	d, fake := start(t)
	if err := d.ApplyEntity("attachment_circuit", "ac1", circuit()); err != nil {
		t.Fatal(err)
	}
	frame := append([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 2, 0, 0, 0, 0, 2,
		0x81, 0x00, 0x00, 100, 0x81, 0x00, 0x00, 200, 0x08, 0x00}, make([]byte, 40)...)
	if err := fake.Punt("swp1", frame); err != nil {
		t.Fatal(err)
	}
	select {
	case up := <-d.Punts():
		v := up.GetCircuit().GetVlan()
		if v.GetPort() != "access0" || v.GetOuterVlan() != 100 || v.GetInnerVlan() != 200 {
			t.Fatalf("arrival = %v, want access0 100.200", v)
		}
		if up.GetCircuit().GetAcId() != "ac1" || !bytes.Equal(up.GetPayload(), frame) {
			t.Fatalf("ac_id %q or payload differs", up.GetCircuit().GetAcId())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no punt reached the driver's queue")
	}
}

func TestPuntFromAnInterfaceWithNoRoleIsDropped(t *testing.T) {
	d, fake := start(t)
	if err := fake.Punt("swp9", make([]byte, 60)); err != nil {
		t.Fatal(err)
	}
	select {
	case up := <-d.Punts():
		t.Fatalf("a punt with no port name was queued: %v", up)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestSessionIsOneAddAndAnUnchangedReassertIsNoCall(t *testing.T) {
	d, fake := start(t)
	if err := d.ApplyEntity("attachment_circuit", "ac1", circuit()); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("ipoe_session", "s1", session("10.4.21.238")); err != nil {
		t.Fatal(err)
	}
	r := next(t, fake)
	want := []byte{0, 100, 0, 200, 10, 4, 21, 238, 2, 0, 0, 0, 0, 2}
	if r.Op != 'A' || r.Ifce != "swp1" || !bytes.Equal(r.Rest, want) {
		t.Fatalf("request = %c %q % x, want A swp1 % x", r.Op, r.Ifce, r.Rest, want)
	}
	if err := d.ApplyEntity("ipoe_session", "s1", session("10.4.21.238")); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteEntity("ipoe_session", "s1"); err != nil {
		t.Fatal(err)
	}
	if r := next(t, fake); r.Op != 'D' || !bytes.Equal(r.Rest, want) {
		t.Fatalf("after an unchanged re-assert and a delete the next request = %c % x, want D", r.Op, r.Rest)
	}
}

func TestSessionWithNoAddressIsRefused(t *testing.T) {
	d, _ := start(t)
	if err := d.ApplyEntity("attachment_circuit", "ac1", circuit()); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("ipoe_session", "s1", session("")); err == nil {
		t.Fatal("a session with nothing to install was accepted")
	}
}

func TestInjectIsFramedWithTheArrivalsTagsAndAZeroSource(t *testing.T) {
	d, fake := start(t)
	ip := make([]byte, 28)
	ip[0] = 0x45
	copy(ip[16:], []byte{255, 255, 255, 255})
	err := d.Inject(&cpriv1.CpFrame{
		Target: &cpriv1.CpFrame_Circuit{Circuit: &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_Vlan{
			Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: 100, InnerVlan: 200}}}},
		Payload: ip, ClientMac: "02:00:00:00:00:02",
	})
	if err != nil {
		t.Fatal(err)
	}
	r := next(t, fake)
	head := []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0, 0, 0, 0, 0, 0,
		0x81, 0x00, 0, 100, 0x81, 0x00, 0, 200, 0x08, 0x00, 0x45}
	if r.Op != 'I' || r.Ifce != "swp1" || !bytes.HasPrefix(r.Rest, head) {
		t.Fatalf("inject = %c %q % x", r.Op, r.Ifce, r.Rest[:min(len(r.Rest), 24)])
	}
}
