// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"bytes"
	"strings"
	"testing"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// The server CPRi's punt half (ADR 0039 points 2 and 3, DH4-52;
// design/dhcpv4-relay-and-proxy.md "The punt"): an uplink with
// punt_protocols enables bng_punt on its own index, a frame punted
// from that index arrives as a core_interface arrival naming the
// entity id and no circuit, deleting the uplink disables the punt
// before the interface goes, and a loopback with punts is refused.
func TestCoreInterfacePuntsRegisterAndResolveToTheId(t *testing.T) {
	d, api := newEntityDriver(t)

	// A VLAN uplink owns its subif (index 101) and the punt rides it.
	e := uplinkCI("ci-core", "access0", 50, "192.0.2.1/30")
	e.GetCoreInterface().PuntProtocols = []upv1.PuntProtocol{upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4}
	mustApply(t, d, "core_interface", "ci-core", e)
	if !containsCall(api.calls, "punt 101 proto=0 enable=true") {
		t.Fatalf("dhcpv4 punt not enabled on the uplink: %q", api.calls)
	}
	ci, ok := d.circuits.coreIfByID("ci-core")
	if !ok || !ci.Punts[protoDHCPv4] {
		t.Fatalf("registry does not hold the punt: %+v", ci)
	}

	// A re-apply with the same set programs no punt call; dropping the
	// set disables it (the delta, as a circuit's).
	api.calls = nil
	mustApply(t, d, "core_interface", "ci-core", e)
	for _, c := range api.calls {
		if strings.HasPrefix(c, "punt ") {
			t.Fatalf("re-apply touched the punt: %q", api.calls)
		}
	}

	// Dropping the set disables the punt and keeps the interface.
	api.calls = nil
	mustApply(t, d, "core_interface", "ci-core", uplinkCI("ci-core", "access0", 50, "192.0.2.1/30"))
	assertCalls(t, api.calls, []string{"punt 101 proto=0 enable=false"})
	api.calls = nil
	mustApply(t, d, "core_interface", "ci-core", e)
	assertCalls(t, api.calls, []string{"punt 101 proto=0 enable=true"})

	// The descriptor's index resolves to the entity id at the edge:
	// no ac_id, no port, the id the CP placed (rule 5).
	frame := qinqFrame()
	up, err := toUpFrame(puntDesc{SwIfIndex: 101, Protocol: protoDHCPv4, Timestamp: 7}, frame, d.circuits)
	if err != nil {
		t.Fatal(err)
	}
	if up.GetCircuit().GetCoreInterface() != "ci-core" || up.GetCircuit().GetAcId() != "" || up.GetCircuit().GetVlan() != nil {
		t.Fatalf("arrival = %v", up.GetCircuit())
	}
	if up.GetProtocol() != cpriv1.Protocol_PROTOCOL_DHCPV4 || !bytes.Equal(up.GetPayload(), frame) || up.GetRxNs() != 7 {
		t.Fatalf("frame = %v", up)
	}

	// Delete: the punt is cleared before the subif is deleted.
	api.calls = nil
	if err := d.DeleteEntity("core_interface", "ci-core"); err != nil {
		t.Fatal(err)
	}
	punt, del := indexOf(api.calls, "punt 101 proto=0 enable=false"), indexOf(api.calls, "delete_subif 101")
	if punt < 0 || del < 0 || punt > del {
		t.Fatalf("teardown order: %q", api.calls)
	}

	// A loopback never receives a frame: punts there are refused by
	// name, and nothing is created for it.
	lo := loopbackCI("", "10.1.1.1/24")
	lo.GetCoreInterface().PuntProtocols = []upv1.PuntProtocol{upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4}
	api.calls = nil
	if err := d.ApplyEntity("core_interface", "ci-lo0", lo); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("loopback with punts: %v", err)
	}
	if len(api.calls) != 0 {
		t.Fatalf("refused loopback touched the dataplane: %q", api.calls)
	}

	// An unknown protocol is refused as the circuit's would be.
	bad := uplinkCI("ci-bad", "access0", 60)
	bad.GetCoreInterface().PuntProtocols = []upv1.PuntProtocol{upv1.PuntProtocol(99)}
	if err := d.ApplyEntity("core_interface", "ci-bad", bad); err == nil {
		t.Fatal("unknown punt protocol must be refused")
	}
}

// An untagged uplink adopted from a live VPP starts from the observed
// registrations: a punt already enabled there is neither re-enabled
// nor forgotten at teardown.
func TestCoreInterfacePuntsStartFromTheObservedPort(t *testing.T) {
	d, api := newEntityDriver(t)
	d.circuits.putObserved(1, &observedIf{AdminUp: true, MTU: 1500, Punts: map[uint8]bool{protoDHCPv4: true},
		Addrs: map[string]bool{"192.0.2.1/30": true}})
	api.calls = nil
	e := uplinkCI("ci-bare", "access0", 0, "192.0.2.1/30")
	e.GetCoreInterface().PuntProtocols = []upv1.PuntProtocol{upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4}
	mustApply(t, d, "core_interface", "ci-bare", e)
	assertCalls(t, api.calls, nil)
	api.calls = nil
	if err := d.DeleteEntity("core_interface", "ci-bare"); err != nil {
		t.Fatal(err)
	}
	if !containsCall(api.calls, "punt 1 proto=0 enable=false") {
		t.Fatalf("adopted punt not cleared at teardown: %q", api.calls)
	}
}

// The server CPRi's inject half (ADR 0039 point 2, DH4-52;
// design/dhcpv4-relay-and-proxy.md "The inject"): a network_instance
// target writes a routed descriptor carrying the instance's table id
// and the route flag, the default instance is table 0, and an unknown
// instance or a payload that is not IPv4 is dropped and counted.
func TestRoutedInjectWritesTheTableDescriptor(t *testing.T) {
	f := newFakePlugin(t, 1, 8, 8, 512)
	d := startDriver(t, f, map[uint32]string{7: "access0"})
	table, _ := d.circuits.allocVrf("vrf-blue")
	if table == 0 {
		t.Fatal("the named instance must not be table 0")
	}

	packet := make([]byte, 28)
	packet[0] = 0x45
	copy(packet[12:16], []byte{10, 1, 1, 1})
	copy(packet[16:20], []byte{10, 200, 0, 5})

	for _, tc := range []struct {
		instance string
		table    uint32
	}{{"vrf-blue", table}, {"", 0}} {
		if err := d.Inject(&cpriv1.CpFrame{
			Target:  &cpriv1.CpFrame_NetworkInstance{NetworkInstance: tc.instance},
			Payload: packet,
		}); err != nil {
			t.Fatalf("inject in %q: %v", tc.instance, err)
		}
		frames := f.readEgress()
		if len(frames) != 1 {
			t.Fatalf("egress frames = %d, want 1", len(frames))
		}
		if frames[0].Flags != egressFlagRoute || frames[0].SwIfIndex != tc.table {
			t.Errorf("instance %q: descriptor flags=%d table=%d, want flags=%d table=%d",
				tc.instance, frames[0].Flags, frames[0].SwIfIndex, egressFlagRoute, tc.table)
		}
		if !bytes.Equal(frames[0].Payload, packet) {
			t.Errorf("instance %q: the packet is not the payload as given", tc.instance)
		}
	}
	if f.egressSignals() == 0 {
		t.Error("egress eventfd was never signalled")
	}
	// An IPv6 payload rides the same descriptor (ADR 0040 point 11):
	// the plugin reads the version nibble for the table's family.
	packet6 := append([]byte{0x60}, make([]byte, 39)...)
	if err := d.Inject(&cpriv1.CpFrame{
		Target:  &cpriv1.CpFrame_NetworkInstance{NetworkInstance: "vrf-blue"},
		Payload: packet6,
	}); err != nil {
		t.Fatalf("inject ipv6: %v", err)
	}
	if frames := f.readEgress(); len(frames) != 1 || frames[0].Flags != egressFlagRoute ||
		frames[0].SwIfIndex != table || !bytes.Equal(frames[0].Payload, packet6) {
		t.Fatalf("ipv6 inject frames = %+v, want one routed in table %d", frames, table)
	}

	drops := d.Stats().InjectDrops
	for name, frame := range map[string]*cpriv1.CpFrame{
		"unknown instance": {Target: &cpriv1.CpFrame_NetworkInstance{NetworkInstance: "vrf-red"}, Payload: packet},
		"not ip":           {Target: &cpriv1.CpFrame_NetworkInstance{NetworkInstance: ""}, Payload: append([]byte{0x50}, make([]byte, 39)...)},
		"short ipv6":       {Target: &cpriv1.CpFrame_NetworkInstance{NetworkInstance: ""}, Payload: append([]byte{0x60}, make([]byte, 20)...)},
		"short":            {Target: &cpriv1.CpFrame_NetworkInstance{NetworkInstance: ""}, Payload: []byte{0x45, 0, 0}},
	} {
		if err := d.Inject(frame); err == nil {
			t.Errorf("%s: inject succeeded", name)
		}
		drops++
		if got := d.Stats().InjectDrops; got != drops {
			t.Errorf("%s: inject drops = %d, want %d", name, got, drops)
		}
	}
	if frames := f.readEgress(); len(frames) != 0 {
		t.Fatalf("a refused inject reached the ring: %+v", frames)
	}
}

// A punt call the dataplane refuses surfaces as the entity's error on
// the apply, the re-apply that drops the set, and the teardown, each
// named after the interface (the circuit's failure rules).
func TestCoreInterfacePuntFailuresAreNamed(t *testing.T) {
	d, api := newEntityDriver(t)
	withPunt := func(id string, vlan uint32) *upv1.Entity {
		e := uplinkCI(id, "access0", vlan)
		e.GetCoreInterface().PuntProtocols = []upv1.PuntProtocol{upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4}
		return e
	}

	api.failNext = "enable=true"
	mustFail(t, d.ApplyEntity("core_interface", "ci-a", withPunt("ci-a", 50)), "ci-a")
	if _, ok := d.circuits.coreIfByID("ci-a"); ok {
		t.Fatal("a refused apply left the interface in the registry")
	}

	mustApply(t, d, "core_interface", "ci-b", withPunt("ci-b", 60))
	api.failNext = "enable=false"
	mustFail(t, d.ApplyEntity("core_interface", "ci-b", uplinkCI("ci-b", "access0", 60)), "ci-b")

	api.failNext = "enable=false"
	mustFail(t, d.DeleteEntity("core_interface", "ci-b"), "ci-b")
	if _, ok := d.circuits.coreIfByID("ci-b"); !ok {
		t.Fatal("a refused teardown forgot the interface")
	}
}

func containsCall(calls []string, want string) bool { return indexOf(calls, want) >= 0 }

func indexOf(calls []string, want string) int {
	for i, c := range calls {
		if c == want {
			return i
		}
	}
	return -1
}
