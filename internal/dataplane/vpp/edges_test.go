// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"path/filepath"
	"testing"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface_types"
)

// The unary calls whose only reply is success.
func TestGovppClientUnaryCallsSucceed(t *testing.T) {
	c := newGovppClient(&fakeConn{})
	ctx := context.Background()
	mac := net.HardwareAddr{2, 0, 0, 0, 0, 1}
	for name, call := range map[string]func() error{
		"delete_subif":  func() error { return c.DeleteSubif(ctx, 5) },
		"set_flags":     func() error { return c.SetInterfaceUp(ctx, 5, true) },
		"punt":          func() error { return c.PuntEnableDisable(ctx, 5, 0, true) },
		"address":       func() error { return c.AddDelAddress(ctx, 3, "10.1.1.1/24", true) },
		"addresses del": func() error { return c.DelAllAddresses(ctx, 3) },
		"unnumbered":    func() error { return c.SetUnnumbered(ctx, 3, 5, true) },
		"ipoe add": func() error {
			return addIpoe(ctx, c, &ipoeDetail{ClientMAC: "02:00:00:00:00:07", LocalMAC: "02:fe:00:00:00:01", EncapSwIfIndex: 5, IPv4: "10.1.1.10"})
		},
		"ipoe del":       func() error { return c.IpoeSessionDel(ctx, ipoeKey{SwIfIndex: 5, IPv4: "10.1.1.10"}) },
		"ipoe filter":    func() error { return c.IpoeInterfaceEnableDisable(ctx, 5, true) },
		"tag":            func() error { return c.SetInterfaceTag(ctx, 5, "osvbng:x:y") },
		"srg add":        func() error { return c.SrgAddDel(ctx, "g", mac, []uint32{5}, true) },
		"srg state":      func() error { return c.SrgSetState(ctx, "g", true) },
		"srg gateway":    func() error { return c.SrgGatewayAddDel(ctx, "g", "10.1.1.1", true) },
		"srg local":      func() error { return c.SrgLocalAddressAddDel(ctx, "g", srgLocal{address: "2001:db8::1"}, true) },
		"srg announce":   func() error { return c.SrgAnnounce(ctx, "g", []srgAnnounceEntry{{swIfIndex: 5, address: "10.1.1.10"}}) },
		"srg announce 0": func() error { return c.SrgAnnounce(ctx, "g", nil) },
		"pppoe add": func() error {
			_, err := c.PppoeSessionAdd(ctx, &pppoeDetail{SessionID: 42, ClientMAC: "02:00:00:00:00:07", LocalMAC: "02:fe:00:00:00:01", IPv4: "10.1.1.10"})
			return err
		},
		"pppoe del":      func() error { return c.PppoeSessionDel(ctx, 42, "02:00:00:00:00:07") },
		"pppoe gate":     func() error { return c.PppoeSetGroupBackup(ctx, "g", true) },
		"pppoe announce": func() error { return c.PppoeGroupAnnounce(ctx, "g") },
	} {
		if err := call(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestVrfByTableUnknownIsDefault(t *testing.T) {
	r := newCircuitRegistry()
	if got := r.vrfByTable(99); got != "" {
		t.Fatalf("unknown table resolved to %q", got)
	}
}

// Run reports the dataplane's identity to the agent once adoption is
// done, and a quiet dataplane whose region and API both still answer
// keeps the epoch (the liveness tick that finds nothing wrong).
func TestRunReportsEpochAndKeepsAQuietDataplane(t *testing.T) {
	t.Parallel()
	f := newFakePlugin(t, 1, 8, 8, 512)
	cfg := f.config()
	epochs := make(chan string, 1)
	cfg.OnEpoch = func(id string) { epochs <- id }
	d := New(slog.Default(), cfg, map[uint32]string{1: "access0"})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	select {
	case id := <-epochs:
		if id == "" {
			t.Fatal("empty epoch identity")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no epoch reported")
	}
	// Past one liveness tick with nothing wrong, still attached.
	time.Sleep(livenessInterval + 500*time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("quiet dataplane ended the epoch: %v", err)
	default:
	}
	cancel()
	<-done
}

// A punt answered on its circuit carries the arrival's exact tags
// even when the circuit is known by id.
func TestInjectPrefersTheArrivalTags(t *testing.T) {
	f := newFakePlugin(t, 1, 8, 8, 512)
	d := startDriver(t, f, map[uint32]string{1: "access0"})
	d.circuits.addParent(1, "access0", net.HardwareAddr{2, 0xfe, 0, 0, 0, 1})
	d.circuits.put(&circuit{ACID: "ac-q", PortName: "access0", SwIfIndex: 101, OwnsSubif: true, SubID: 100<<12 | 200})
	frame := &cpriv1.CpFrame{
		Target: &cpriv1.CpFrame_Circuit{Circuit: &cpriv1.CircuitRef{AcId: "ac-q", Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{
			Port: "access0", OuterVlan: 100, InnerVlan: 7,
		}}}},
		ClientMac: "02:00:00:00:00:42", Payload: ipv4Payload(),
	}
	if err := d.Inject(frame); err != nil {
		t.Fatal(err)
	}
	out := f.readEgress()
	if outer, inner := vlanTags(out[0].Payload); outer != 100 || inner != 7 {
		t.Fatalf("tags %d/%d, want the arrival's 100/7", outer, inner)
	}
}

// What the CP sends on a circuit is behind the outer tag type the circuit
// has, as its sessions' packets are: 0x88a8 is the default of two tags
// (TR-459 R-139), and an arrival on a port does not say the type.
func TestInjectIsBehindTheCircuitsOuterTagType(t *testing.T) {
	f := newFakePlugin(t, 1, 8, 8, 512)
	d := startDriver(t, f, map[uint32]string{1: "access0"})
	d.circuits.addParent(1, "access0", net.HardwareAddr{2, 0xfe, 0, 0, 0, 1})
	d.circuits.put(&circuit{ACID: "ac-ad", PortName: "access0", SwIfIndex: 101, OwnsSubif: true, SubID: 100<<12 | 7,
		SubifFlags: uint32(interface_types.SUB_IF_API_FLAG_TWO_TAGS | interface_types.SUB_IF_API_FLAG_DOT1AD)})
	d.circuits.put(&circuit{ACID: "ac-q", PortName: "access0", SwIfIndex: 102, OwnsSubif: true, SubID: 200<<12 | 7,
		SubifFlags: uint32(interface_types.SUB_IF_API_FLAG_TWO_TAGS)})
	d.circuits.put(&circuit{ACID: "ac-91", PortName: "access0", SwIfIndex: 103, OwnsSubif: true, SubID: 44<<12 | 7, STag: 0x9100,
		SubifFlags: uint32(interface_types.SUB_IF_API_FLAG_TWO_TAGS | interface_types.SUB_IF_API_FLAG_DOT1AD)})
	for id, want := range map[string][]byte{
		"ac-ad": {0x88, 0xa8, 0, 100, 0x81, 0, 0, 7, 0x08, 0},
		"ac-91": {0x91, 0, 0, 44, 0x81, 0, 0, 7, 0x08, 0},
		"ac-q":  {0x81, 0, 0, 200, 0x81, 0, 0, 7, 0x08, 0},
	} {
		answer := &cpriv1.CircuitRef{AcId: id, Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{
			Port: "access0", OuterVlan: uint32(want[3]), InnerVlan: 7}}}
		for _, ref := range []*cpriv1.CircuitRef{answer, {AcId: id}} {
			if err := d.Inject(&cpriv1.CpFrame{Target: &cpriv1.CpFrame_Circuit{Circuit: ref},
				ClientMac: "02:00:00:00:00:42", Payload: ipv4Payload()}); err != nil {
				t.Fatal(err)
			}
			if got := f.readEgress()[0].Payload[12:22]; !bytes.Equal(got, want) {
				t.Fatalf("%s: tags % x, want % x", id, got, want)
			}
		}
	}
}

// An untagged uplink rides a port adoption saw: its addresses, MTU
// and admin state are the starting point and nothing is reprogrammed.
func TestUntaggedUplinkStartsFromObservedPort(t *testing.T) {
	d, api := newEntityDriver(t)
	d.circuits.putObserved(1, &observedIf{AdminUp: true, MTU: 1500, Punts: map[uint8]bool{},
		Addrs: map[string]bool{"192.0.2.1/30": true}})
	api.calls = nil
	mustApply(t, d, "core_interface", "ci-bare", uplinkCI("ci-bare", "access0", 0, "192.0.2.1/30"))
	assertCalls(t, api.calls, nil)
}

func TestCoreIfVrfMoveAndMtuRefusals(t *testing.T) {
	d, api := newEntityDriver(t)
	mustApply(t, d, "vrf", "vrf-1", vrfEntity("vrf-1"))
	mustApply(t, d, "core_interface", "ci-lo0", loopbackCI("", "10.1.1.1/24"))
	api.failNext = "addr 101 del_all"
	mustFail(t, d.ApplyEntity("core_interface", "ci-lo0", loopbackCI("vrf-1", "10.1.1.1/24")), "addr")
	jumbo := loopbackCI("", "10.1.1.1/24")
	jumbo.GetCoreInterface().Mtu = 9000
	api.failNext = "mtu"
	mustFail(t, d.ApplyEntity("core_interface", "ci-lo0", jumbo), "mtu")
	if err := d.DeleteEntity("ipoe_session", "never-programmed"); err != nil {
		t.Fatal(err)
	}
}

// A VPP already answering on the run dir's socket is attached to, not
// launched again; a launched one that opens its socket is left
// running on its own (ADR 0022).
func TestEnsureVPPAttachesOrLaunches(t *testing.T) {
	dir := t.TempDir()
	lc := defaultLaunchConfig()
	lc.RunDir = dir
	lis, err := net.Listen("unix", filepath.Join(dir, "api.sock"))
	if err != nil {
		t.Fatal(err)
	}
	d := New(slog.Default(), Config{Launch: lc}, nil)
	if err := d.ensureVPP(); err != nil {
		t.Fatalf("live vpp not attached to: %v", err)
	}
	lis.Close()

	lc.Binary = standInVPP(t, dir, "listen", 0)
	d = New(slog.Default(), Config{Launch: lc}, nil)
	if err := d.ensureVPP(); err != nil {
		t.Fatalf("launch: %v", err)
	}
}

func TestSrgRecreateTeardownRefused(t *testing.T) {
	d, api := newEntityDriver(t)
	mustApply(t, d, "attachment_circuit", "ac-1", qinqAC())
	mustApply(t, d, "srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP))
	moved := srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP)
	moved.GetSrg().VirtualMac = "02:00:5e:00:01:02"
	api.failNext = "add=false"
	mustFail(t, d.ApplyEntity("srg", "srg-1", moved), "srg srg-1")

	// A re-assert of a circuit on the group's port finds the members
	// unchanged and programs nothing.
	api.calls = nil
	mustApply(t, d, "attachment_circuit", "ac-1", qinqAC())
	assertCalls(t, api.calls, nil)
}
