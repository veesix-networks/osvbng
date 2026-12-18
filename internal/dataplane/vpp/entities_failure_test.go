// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// Every programming call the entity layer makes can be refused by
// VPP, and every refusal has to surface as an entity error the CP
// sees with whatever was half-programmed rolled back (ADR 0027 closes
// these branches; the rollback rule is entities.go's own).

func mustFail(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

func mustApply(t *testing.T, d *Driver, typeName, id string, e *upv1.Entity) {
	t.Helper()
	if err := d.ApplyEntity(typeName, id, e); err != nil {
		t.Fatalf("apply %s %s: %v", typeName, id, err)
	}
}

// disconnect is the window between attachments: the registry still
// holds entities, the API client is gone.
func disconnect(d *Driver) {
	d.mu.Lock()
	d.client = nil
	d.mu.Unlock()
}

func untaggedAC(punts ...upv1.PuntProtocol) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: &upv1.AttachmentCircuit{
		Id: "ac-u", Transport: &upv1.AttachmentCircuit_Vlan{Vlan: &upv1.VlanTransport{Port: "access0"}},
		PuntProtocols: punts, Enabled: true,
	}}}
}

func vrfEntity(id string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: id, Name: id}}}
}

func uplinkCI(id, port string, vlan uint32, addrs ...string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_CoreInterface{CoreInterface: &upv1.CoreInterface{
		Id: id, Kind: &upv1.CoreInterface_Uplink{Uplink: &upv1.CoreUplink{Port: port, Vlan: vlan}},
		Ipv4Addresses: addrs, Enabled: true,
	}}}
}

func sessionEntity(id, ac, mac, ip string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: id, AcId: ac, ClientMac: mac, Addressing: &upv1.SubscriberAddressing{Ipv4Address: ip},
	}}}
}

func TestEntitiesRefuseEmptyAndDisconnected(t *testing.T) {
	d, _ := withIpoe(t)
	for _, typeName := range []string{"attachment_circuit", "vrf", "core_interface", "ipoe_session", "srg"} {
		mustFail(t, d.ApplyEntity(typeName, "x", &upv1.Entity{}), "empty entity")
	}

	// Entities already placed in VPP are still in the registry while
	// the API is away, so a delete must refuse rather than forget them.
	mustApply(t, d, "vrf", "vrf-1", vrfEntity("vrf-1"))
	mustApply(t, d, "core_interface", "ci-lo0", loopbackCI("vrf-1", "10.1.1.1/24"))
	mustApply(t, d, "attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4))
	mustApply(t, d, "ipoe_session", "sess-1", sessionEntity("sess-1", "ac-1", "02:00:00:00:00:07", "10.1.1.10"))
	mustApply(t, d, "srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP))
	disconnect(d)
	for _, tc := range []struct{ typeName, id string }{
		{"attachment_circuit", "ac-1"}, {"ipoe_session", "sess-1"}, {"core_interface", "ci-lo0"}, {"srg", "srg-1"},
	} {
		mustFail(t, d.DeleteEntity(tc.typeName, tc.id), "not connected")
	}
	// The VRF is still bound by the loopback, which is refused before
	// the connection is even consulted.
	mustFail(t, d.DeleteEntity("vrf", "vrf-1"), "still bound")
	d.circuits.deleteCoreIf("ci-lo0")
	mustFail(t, d.DeleteEntity("vrf", "vrf-1"), "not connected")

	mustFail(t, d.ApplyEntity("attachment_circuit", "ac-2", qinqAC()), "not connected")
	mustFail(t, d.ApplyEntity("vrf", "vrf-2", vrfEntity("vrf-2")), "not connected")
	mustFail(t, d.ApplyEntity("core_interface", "ci-2", loopbackCI("")), "not connected")
	mustFail(t, d.ApplyEntity("ipoe_session", "sess-2", sessionEntity("sess-2", "ac-1", "02:00:00:00:00:08", "10.1.1.11")), "not connected")
	mustFail(t, d.ApplyEntity("srg", "srg-2", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP)), "not connected")
}

func TestCircuitApplyFailures(t *testing.T) {
	longID := strings.Repeat("x", 64)

	t.Run("unsupported punt protocol", func(t *testing.T) {
		d, _ := newEntityDriver(t)
		mustFail(t, d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol(99))), "unsupported punt protocol")
	})
	t.Run("id too long to tag", func(t *testing.T) {
		d, api := newEntityDriver(t)
		mustFail(t, d.ApplyEntity("attachment_circuit", longID, qinqAC()), "too long")
		assertCalls(t, api.calls, nil)
	})
	// DPP-22, ADR 0052 point 10: a sub-interface the port's device
	// refuses (an Intel VF's "unsupported VLAN setup") is the circuit's
	// refusal, naming the port.
	t.Run("create_subif refused", func(t *testing.T) {
		d, api := newEntityDriver(t)
		api.failNext = "create_subif"
		mustFail(t, d.ApplyEntity("attachment_circuit", "ac-1", qinqAC()), "attachment_circuit ac-1: port access0 refuses the circuit's sub-interface: injected failure at create_subif")
	})
	t.Run("tag refused deletes the subif", func(t *testing.T) {
		d, api := newEntityDriver(t)
		api.failNext = "tag 101"
		mustFail(t, d.ApplyEntity("attachment_circuit", "ac-1", qinqAC()), "tag 101")
		assertCalls(t, api.calls, []string{
			"create_subif parent=1 sub=409800 flags=20 100/200 -> 101",
			"tag 101 osvbng:attachment_circuit:ac-1",
			"delete_subif 101",
		})
	})
	t.Run("set_flags refused rolls the circuit out", func(t *testing.T) {
		d, api := newEntityDriver(t)
		api.failNext = "set_flags 101"
		mustFail(t, d.ApplyEntity("attachment_circuit", "ac-1", qinqAC()), "set_flags")
		if _, ok := d.circuits.circuitByAC("ac-1"); ok {
			t.Fatal("failed circuit left in the registry")
		}
		if last := api.calls[len(api.calls)-1]; last != "delete_subif 101" {
			t.Fatalf("last call %q, want the rollback", last)
		}
	})
	t.Run("retune teardown refused", func(t *testing.T) {
		d, api := newEntityDriver(t)
		mustApply(t, d, "attachment_circuit", "ac-1", qinqAC())
		api.failNext = "delete_subif"
		retuned := qinqAC()
		retuned.GetAttachmentCircuit().GetVlan().InnerVlan = 300
		mustFail(t, d.ApplyEntity("attachment_circuit", "ac-1", retuned), "delete_subif")
	})
	t.Run("punt disable refused on update", func(t *testing.T) {
		d, api := newEntityDriver(t)
		mustApply(t, d, "attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4))
		api.failNext = "enable=false"
		mustFail(t, d.ApplyEntity("attachment_circuit", "ac-1", qinqAC()), "enable=false")
	})
	t.Run("borrow needs the loopback first", func(t *testing.T) {
		d, _ := newEntityDriver(t)
		ac := qinqAC()
		ac.GetAttachmentCircuit().UnnumberedCoreInterfaceId = "ci-missing"
		mustFail(t, d.ApplyEntity("attachment_circuit", "ac-1", ac), "not programmed")
	})
	t.Run("borrow refused", func(t *testing.T) {
		d, api := newEntityDriver(t)
		mustApply(t, d, "core_interface", "ci-lo0", loopbackCI("", "10.1.1.1/24"))
		ac := qinqAC()
		ac.GetAttachmentCircuit().UnnumberedCoreInterfaceId = "ci-lo0"
		api.failNext = "unnumbered"
		mustFail(t, d.ApplyEntity("attachment_circuit", "ac-1", ac), "unnumbered")
	})
	t.Run("unborrow refused on change and on teardown", func(t *testing.T) {
		d, api := newEntityDriver(t)
		mustApply(t, d, "core_interface", "ci-lo0", loopbackCI("", "10.1.1.1/24"))
		ac := qinqAC()
		ac.GetAttachmentCircuit().UnnumberedCoreInterfaceId = "ci-lo0"
		mustApply(t, d, "attachment_circuit", "ac-1", ac)
		api.failNext = "add=false"
		mustFail(t, d.ApplyEntity("attachment_circuit", "ac-1", qinqAC()), "unnumbered")
		api.failNext = "add=false"
		mustFail(t, d.DeleteEntity("attachment_circuit", "ac-1"), "unnumbered")
	})
	t.Run("table binding refused on borrow, unborrow and teardown", func(t *testing.T) {
		// A lender in a VRF, so the borrow binds tables.
		d, api := newEntityDriver(t)
		mustApply(t, d, "vrf", "customer-a", vrfEntity("customer-a"))
		mustApply(t, d, "core_interface", "ci-lo0", loopbackCI("customer-a", "10.1.1.1/24"))
		ac := qinqAC()
		ac.GetAttachmentCircuit().UnnumberedCoreInterfaceId = "ci-lo0"
		api.failNext = "set_table"
		mustFail(t, d.ApplyEntity("attachment_circuit", "ac-1", ac), "set_table")
		mustApply(t, d, "attachment_circuit", "ac-1", ac)
		api.failNext = "table=0"
		mustFail(t, d.ApplyEntity("attachment_circuit", "ac-1", qinqAC()), "table=0")
		api.failNext = "table=0"
		mustFail(t, d.DeleteEntity("attachment_circuit", "ac-1"), "table=0")
	})
	t.Run("teardown punt and subif refusals", func(t *testing.T) {
		d, api := newEntityDriver(t)
		mustApply(t, d, "attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4))
		api.failNext = "enable=false"
		mustFail(t, d.DeleteEntity("attachment_circuit", "ac-1"), "enable=false")
		api.failNext = "delete_subif"
		mustFail(t, d.DeleteEntity("attachment_circuit", "ac-1"), "delete_subif")
	})
}

// An untagged circuit riding a port adoption already saw starts from
// the port's observed state: admin up, punts and the lender it
// borrows from are not reprogrammed (UPS-12).
func TestUntaggedCircuitStartsFromObservedPort(t *testing.T) {
	d, api := newEntityDriver(t)
	mustApply(t, d, "core_interface", "ci-lo0", loopbackCI("", "10.1.1.1/24"))
	lo, _ := d.circuits.coreIfByID("ci-lo0")
	punts, _ := puntSet([]upv1.PuntProtocol{upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4})
	d.circuits.putObserved(1, &observedIf{AdminUp: true, Punts: punts, Addrs: map[string]bool{}, Lender: lo.SwIfIndex})
	api.calls = nil

	ac := untaggedAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)
	ac.GetAttachmentCircuit().UnnumberedCoreInterfaceId = "ci-lo0"
	mustApply(t, d, "attachment_circuit", "ac-u", ac)
	assertCalls(t, api.calls, nil)
	c, _ := d.circuits.circuitByAC("ac-u")
	if c.Unnumbered != "ci-lo0" || !c.AdminUp || len(c.Punts) != 1 {
		t.Fatalf("circuit %+v, want the observed state adopted", c)
	}
}

// An adopted untagged circuit deleted and added again in the same agent
// life starts from what VPP holds after the delete, not from what
// adoption saw: the re-add makes the table bind, the borrow, the punt
// and the filter a fresh circuit makes. It claimed the removed punts,
// filter, borrow and table, and was applied with none of them.
func TestAdoptedUntaggedCircuitReaddedInTheSameLife(t *testing.T) {
	d, api := withIpoe(t)
	mustApply(t, d, "vrf", "vrf-1", vrfEntity("vrf-1"))
	mustApply(t, d, "core_interface", "ci-lo0", loopbackCI("vrf-1", "10.1.1.1/24"))
	lo, _ := d.circuits.coreIfByID("ci-lo0")
	punts, _ := puntSet([]upv1.PuntProtocol{upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4})
	var dhcp uint8
	for p := range punts {
		dhcp = p
	}
	d.circuits.putObserved(1, &observedIf{AdminUp: true, Punts: punts, Addrs: map[string]bool{},
		Lender: lo.SwIfIndex, Table: 1, IpoeFilter: true})
	ac := untaggedAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)
	ac.GetAttachmentCircuit().UnnumberedCoreInterfaceId = "ci-lo0"
	api.calls = nil
	mustApply(t, d, "attachment_circuit", "ac-u", ac)
	assertCalls(t, api.calls, nil)

	if err := d.DeleteEntity("attachment_circuit", "ac-u"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		"unnumbered 1 borrows-from 101 add=false",
		"set_table 1 ip6=false table=0",
		"set_table 1 ip6=true table=0",
		fmt.Sprintf("punt 1 proto=%d enable=false", dhcp),
		"ipoe filter 1 enable=false",
	})

	api.calls = nil
	mustApply(t, d, "attachment_circuit", "ac-u", ac)
	assertCalls(t, api.calls, []string{
		"set_table 1 ip6=false table=1",
		"set_table 1 ip6=true table=1",
		"unnumbered 1 borrows-from 101 add=true",
		fmt.Sprintf("punt 1 proto=%d enable=true", dhcp),
		"ipoe filter 1 enable=true",
	})
}

func TestVrfFailures(t *testing.T) {
	d, api := newEntityDriver(t)
	api.failNext = "ip_table"
	mustFail(t, d.ApplyEntity("vrf", "vrf-1", vrfEntity("vrf-1")), "ip_table")
	if _, ok := d.circuits.vrfTable("vrf-1"); ok {
		t.Fatal("failed vrf kept its table")
	}
	mustApply(t, d, "vrf", "vrf-1", vrfEntity("vrf-1"))
	api.failNext = "add=false"
	mustFail(t, d.DeleteEntity("vrf", "vrf-1"), "ip_table")
}

func TestCoreInterfaceFailures(t *testing.T) {
	t.Run("no kind", func(t *testing.T) {
		d, _ := newEntityDriver(t)
		e := &upv1.Entity{Kind: &upv1.Entity_CoreInterface{CoreInterface: &upv1.CoreInterface{Id: "ci-0"}}}
		mustFail(t, d.ApplyEntity("core_interface", "ci-0", e), "no kind")
	})
	t.Run("id too long to tag", func(t *testing.T) {
		d, _ := newEntityDriver(t)
		mustFail(t, d.ApplyEntity("core_interface", strings.Repeat("x", 64), loopbackCI("")), "too long")
	})
	t.Run("loopback refusals roll back", func(t *testing.T) {
		d, api := newEntityDriver(t)
		api.failNext = "create_loopback"
		mustFail(t, d.ApplyEntity("core_interface", "ci-lo0", loopbackCI("")), "create_loopback")
		api.calls, api.failNext = nil, "tag"
		mustFail(t, d.ApplyEntity("core_interface", "ci-lo0", loopbackCI("")), "tag")
		if last := api.calls[len(api.calls)-1]; !strings.HasPrefix(last, "delete_loopback") {
			t.Fatalf("last call %q, want the loopback deleted", last)
		}
		api.calls, api.failNext = nil, "addr"
		mustFail(t, d.ApplyEntity("core_interface", "ci-lo0", loopbackCI("", "10.1.1.1/24")), "addr")
		if last := api.calls[len(api.calls)-1]; !strings.HasPrefix(last, "delete_loopback") {
			t.Fatalf("last call %q, want the half-configured loopback deleted", last)
		}
		if _, ok := d.circuits.coreIfByID("ci-lo0"); ok {
			t.Fatal("failed core interface left in the registry")
		}
	})
	t.Run("uplink refusals", func(t *testing.T) {
		d, api := newEntityDriver(t)
		mustFail(t, d.ApplyEntity("core_interface", "ci-up", uplinkCI("ci-up", "ghost", 0)), "unknown port")
		api.failNext = "create_subif"
		mustFail(t, d.ApplyEntity("core_interface", "ci-up", uplinkCI("ci-up", "access0", 10)), "create_subif")
		api.calls, api.failNext = nil, "tag"
		mustFail(t, d.ApplyEntity("core_interface", "ci-up", uplinkCI("ci-up", "access0", 10)), "tag")
		if last := api.calls[len(api.calls)-1]; !strings.HasPrefix(last, "delete_subif") {
			t.Fatalf("last call %q, want the subif deleted", last)
		}
	})
	t.Run("rebuild teardown refused", func(t *testing.T) {
		d, api := newEntityDriver(t)
		mustApply(t, d, "core_interface", "ci-x", loopbackCI(""))
		api.failNext = "delete_loopback"
		mustFail(t, d.ApplyEntity("core_interface", "ci-x", uplinkCI("ci-x", "access0", 10)), "delete_loopback")
	})
	t.Run("reconcile refusals", func(t *testing.T) {
		d, api := newEntityDriver(t)
		mustApply(t, d, "vrf", "vrf-1", vrfEntity("vrf-1"))
		mustApply(t, d, "core_interface", "ci-lo0", loopbackCI("", "10.1.1.1/24"))

		// A VRF move strips the addresses first (VPP refuses to rebind
		// an addressed interface), rebinds both families and re-adds;
		// IPv6 addresses, an MTU and an admin toggle are each a delta.
		api.calls = nil
		moved := loopbackCI("vrf-1", "10.1.1.1/24")
		moved.GetCoreInterface().Ipv6Addresses = []string{"2001:db8::1/64"}
		moved.GetCoreInterface().Mtu = 9000
		moved.GetCoreInterface().Enabled = false
		mustApply(t, d, "core_interface", "ci-lo0", moved)
		want := []string{
			"addr 101 del_all",
			"set_table 101 ip6=false table=1",
			"set_table 101 ip6=true table=1",
		}
		for i, w := range want {
			if api.calls[i] != w {
				t.Fatalf("call %d = %q, want %q (all: %v)", i, api.calls[i], w, api.calls)
			}
		}
		rest := strings.Join(api.calls[3:], "\n")
		for _, w := range []string{"addr 101 10.1.1.1/24 add=true", "addr 101 2001:db8::1/64 add=true", "mtu 101 9000", "set_flags 101 up=false"} {
			if !strings.Contains(rest, w) {
				t.Fatalf("missing %q in %v", w, api.calls)
			}
		}

		api.failNext = "set_table"
		mustFail(t, d.ApplyEntity("core_interface", "ci-lo0", loopbackCI("", "10.1.1.1/24")), "set_table")
		d.circuits.putCoreIf(&coreIf{ID: "ci-lo0", SwIfIndex: 101, OwnsIf: true, IsLoopback: true, VrfID: "vrf-1",
			Addrs: map[string]bool{"10.1.1.1/24": true}, MTU: 9000})
		// The admin state comes before the addresses now.
		api.failNext = "set_flags"
		mustFail(t, d.ApplyEntity("core_interface", "ci-lo0", loopbackCI("vrf-1", "10.1.1.1/24")), "set_flags")
		api.failNext = "add=true"
		mustFail(t, d.ApplyEntity("core_interface", "ci-lo0", loopbackCI("vrf-1", "10.1.1.1/24", "10.1.2.1/24")), "addr")
		api.failNext = "add=false"
		mustFail(t, d.ApplyEntity("core_interface", "ci-lo0", loopbackCI("vrf-1")), "addr")
	})
	t.Run("teardown refusals", func(t *testing.T) {
		d, api := newEntityDriver(t)
		if err := d.DeleteEntity("core_interface", "never-programmed"); err != nil {
			t.Fatal(err)
		}
		mustApply(t, d, "core_interface", "ci-lo0", loopbackCI("", "10.1.1.1/24"))
		api.failNext = "addr"
		mustFail(t, d.DeleteEntity("core_interface", "ci-lo0"), "addr")
		api.failNext = "delete_loopback"
		mustFail(t, d.DeleteEntity("core_interface", "ci-lo0"), "delete_loopback")

		mustApply(t, d, "core_interface", "ci-up", uplinkCI("ci-up", "access0", 10))
		api.failNext = "delete_subif"
		mustFail(t, d.DeleteEntity("core_interface", "ci-up"), "delete_subif")

		// The port goes down with the uplink only when it is not named;
		// that call refused fails the teardown.
		mustApply(t, d, "core_interface", "ci-bare", uplinkCI("ci-bare", "access0", 0))
		d.circuits.setNamed("access0", false)
		api.failNext = "set_flags"
		mustFail(t, d.DeleteEntity("core_interface", "ci-bare"), "set_flags")
	})
}

// ADR 0065 point 4, TR-459 6.7.6 at the driver for IPoE: on a port in
// two groups a session that names none, or one this dataplane does not
// hold, is refused by name with nothing programmed, and a frame
// injected for a group not held is refused the same way (ADR 0065
// point 3). The session that names its group speaks from that group's
// virtual MAC whatever the group's state here (ADR 0036 point 4;
// TR-459 4.4.6).
func TestIpoeSessionAndInjectRefusedWithoutAGroupHeldHere(t *testing.T) {
	d, api := withIpoe(t)
	mustApply(t, d, "attachment_circuit", "ac-1", qinqAC())
	mustApply(t, d, "srg", "srg-1", srgOn("srg-1", upv1.Srg_REQUESTED_STATE_BACKUP, []string{"access0"}, "10.1.1.1"))
	mustApply(t, d, "srg", "srg-2", srgOn("srg-2", upv1.Srg_REQUESTED_STATE_ACTIVE, []string{"access0"}, "10.1.2.1"))
	sess := func(srg string) *upv1.Entity {
		e := sessionEntity("s", "ac-1", "02:00:00:00:00:07", "10.1.1.10")
		e.GetIpoeSession().SrgId = srg
		return e
	}
	api.calls = nil
	mustFail(t, d.ApplyEntity("ipoe_session", "s", sess("")),
		`ipoe_session s: port "access0" is in groups srg-1,srg-2 and the session names none (ADR 0065 point 4)`)
	mustFail(t, d.ApplyEntity("ipoe_session", "s", sess("srg-9")), `ipoe_session s: srg "srg-9" is not held by this dataplane`)
	assertCalls(t, api.calls, nil)
	if _, held := d.circuits.sessionByID("s"); held {
		t.Fatal("a refused session is in the registry")
	}
	mac, err := d.injectSourceMAC("access0", "srg-9")
	mustFail(t, err, `srg "srg-9" is not held by this dataplane`)
	if mac != nil {
		t.Fatalf("a refused inject was given a source MAC: %s", mac)
	}

	mustApply(t, d, "ipoe_session", "s", sess("srg-1"))
	if add := filterCalls(api.calls, "ipoe add"); len(add) != 1 || !strings.Contains(add[0], "local=02:00:5e:00:01:01") {
		t.Fatalf("the session of the backup group: %q", api.calls)
	}
}

func TestIpoeSessionFailures(t *testing.T) {
	d, api := withIpoe(t)
	mustApply(t, d, "attachment_circuit", "ac-1", qinqAC())

	mustFail(t, d.ApplyEntity("ipoe_session", "s", sessionEntity("s", "ac-1", "02:00:00:00:00:07", "")), "no address in either family")
	inVrf := sessionEntity("s", "ac-1", "02:00:00:00:00:07", "10.1.1.10")
	inVrf.GetIpoeSession().GetAddressing().VrfId = "vrf-missing"
	mustFail(t, d.ApplyEntity("ipoe_session", "s", inVrf), "not programmed")

	api.calls, api.failNext = nil, "ipoe add"
	mustFail(t, d.ApplyEntity("ipoe_session", "s", sessionEntity("s", "ac-1", "02:00:00:00:00:07", "10.1.1.10")), "ipoe add")
	assertCalls(t, api.calls, []string{
		"ipoe add client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.10 table=0",
	})
	if _, held := d.circuits.sessionByID("s"); held {
		t.Fatal("a refused add left a session in the registry")
	}

	// A changed session is the one add; a refusal there stops it and
	// keeps what the plugin still holds.
	mustApply(t, d, "ipoe_session", "s", sessionEntity("s", "ac-1", "02:00:00:00:00:07", "10.1.1.10"))
	api.failNext = "ipoe add client=02:00:00:00:00:08"
	mustFail(t, d.ApplyEntity("ipoe_session", "s", sessionEntity("s", "ac-1", "02:00:00:00:00:08", "10.1.1.10")), "ipoe add")
	if held, _ := d.circuits.sessionByID("s"); held == nil || held.MAC != "02:00:00:00:00:07" {
		t.Fatalf("a refused change moved the registry: %+v", held)
	}
	// A change of address has no identity in common, so the old session
	// is deleted first; a refusal there stops it.
	api.failNext = "ipoe del"
	mustFail(t, d.ApplyEntity("ipoe_session", "s", sessionEntity("s", "ac-1", "02:00:00:00:00:07", "10.1.1.12")), "ipoe del")
	api.failNext = "ipoe del"
	mustFail(t, d.DeleteEntity("ipoe_session", "s"), "ipoe del")

	// A plugin without the upsert cannot change a session: refused by
	// name, nothing called, never the delete and add with its gap.
	d.caps.Ipoe.Replace = false
	api.calls = nil
	mustFail(t, d.ApplyEntity("ipoe_session", "s", sessionEntity("s", "ac-1", "02:00:00:00:00:08", "10.1.1.10")), "no replace capability")
	assertCalls(t, api.calls, nil)
	d.caps.Ipoe.Replace = true

	// An adopted orphan of another shape is reshaped by the add; a
	// refusal of the add can stop it too.
	d.circuits.putOrphan(&ipoeSess{ACID: "ac-1", SwIfIndex: 101, IPv4: "10.1.1.11", MAC: "02:00:00:00:00:09"})
	api.failNext = "ipoe add client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.11"
	mustFail(t, d.ApplyEntity("ipoe_session", "s2", sessionEntity("s2", "ac-1", "02:00:00:00:00:07", "10.1.1.11")), "ipoe add")

	// A circuit matching any inner tag has no exact tags for the frame:
	// refused with the reason, as a PPPoE session is.
	any := qinqAC()
	any.GetAttachmentCircuit().Id = "ac-any"
	any.GetAttachmentCircuit().GetVlan().InnerVlan = 0
	any.GetAttachmentCircuit().GetVlan().InnerVlanAny = true
	mustApply(t, d, "attachment_circuit", "ac-any", any)
	mustFail(t, d.ApplyEntity("ipoe_session", "s3", sessionEntity("s3", "ac-any", "02:00:00:00:00:07", "10.1.1.12")), "any inner tag")

	// The filter the plugin refuses to run fails the circuit, and a
	// filter it refuses to stop fails the teardown.
	filtered := qinqAC()
	filtered.GetAttachmentCircuit().Id = "ac-f"
	filtered.GetAttachmentCircuit().GetVlan().InnerVlan = 201
	api.failNext = "ipoe filter"
	mustFail(t, d.ApplyEntity("attachment_circuit", "ac-f", filtered), "ipoe filter")
	mustApply(t, d, "attachment_circuit", "ac-f", filtered)
	api.failNext = "enable=false"
	mustFail(t, d.DeleteEntity("attachment_circuit", "ac-f"), "ipoe filter")

	// Counters need the API; without it nothing is reported.
	mustApply(t, d, "ipoe_session", "s", sessionEntity("s", "ac-1", "02:00:00:00:00:07", "10.1.1.10"))
	disconnect(d)
	if _, ok := sessionCounters(d, "ipoe_session", "s"); ok {
		t.Fatal("counters without an api")
	}

	// A port whose MAC the dataplane did not give has no local
	// identity for the downstream frame.
	bare := New(slog.Default(), Config{}, map[uint32]string{1: "access0"})
	bare.mu.Lock()
	bare.caps.Ipoe = ipoeCaps()
	bare.mu.Unlock()
	if err := bare.establishPorts(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	bare.mu.Lock()
	bare.client = api
	bare.mu.Unlock()
	mustApply(t, bare, "attachment_circuit", "ac-u", untaggedAC())
	mustFail(t, bare.ApplyEntity("ipoe_session", "s-u", sessionEntity("s-u", "ac-u", "02:00:00:00:00:07", "10.1.1.10")), `no local MAC for port "access0"`)
}

// A driver that never attached has no client: every apply is refused
// with the same honest reason rather than a nil dereference.
func TestNeverAttachedDriverRefusesEverything(t *testing.T) {
	d := New(slog.Default(), Config{}, nil)
	d.circuits.addParent(1, "access0", nil)
	mustFail(t, d.ApplyEntity("attachment_circuit", "ac-1", qinqAC()), "not connected")
}

// A tagged sub-interface carries its parent port's MTU from creation:
// VPP answers 9000 for an unset one, which the RA's MTU option and
// bng_ipoe's fragmentation read (#203, tests/03's RA case).
func TestSubInterfaceInheritsThePortMTU(t *testing.T) {
	hasCall := func(calls []string, want string) bool {
		for _, c := range calls {
			if c == want {
				return true
			}
		}
		return false
	}
	// The test driver's port 1 has no MTU until a DataplanePort or an
	// adoption gives it one; one is staged by hand.
	measured := func(d *Driver) {
		d.circuits.setPortMTU("access0", 1500)
	}
	t.Run("circuit and uplink sub-interfaces take the port's mtu", func(t *testing.T) {
		d, api := newEntityDriver(t)
		measured(d)
		mustApply(t, d, "attachment_circuit", "ac-1", qinqAC())
		if !hasCall(api.calls, "mtu 101 1500") {
			t.Fatalf("circuit sub-interface mtu not set from the port: %v", api.calls)
		}
		mustApply(t, d, "core_interface", "ci-up", uplinkCI("ci-up", "access0", 10))
		if !hasCall(api.calls, "mtu 102 1500") {
			t.Fatalf("uplink sub-interface mtu not set from the port: %v", api.calls)
		}
	})
	t.Run("mtu refused rolls the sub-interface out", func(t *testing.T) {
		d, api := newEntityDriver(t)
		measured(d)
		api.failNext = "mtu 101"
		mustFail(t, d.ApplyEntity("attachment_circuit", "ac-1", qinqAC()), "mtu 101")
		assertCalls(t, api.calls, []string{
			"create_subif parent=1 sub=409800 flags=20 100/200 -> 101",
			"tag 101 osvbng:attachment_circuit:ac-1",
			"mtu 101 1500",
			"delete_subif 101",
		})
		d, api = newEntityDriver(t)
		measured(d)
		api.failNext = "mtu 101"
		mustFail(t, d.ApplyEntity("core_interface", "ci-up", uplinkCI("ci-up", "access0", 10)), "mtu 101")
		if !hasCall(api.calls, "delete_subif 101") {
			t.Fatalf("refused uplink sub-interface not deleted: %v", api.calls)
		}
	})
	t.Run("a port with no mtu yet leaves the sub-interface to its DataplanePort", func(t *testing.T) {
		d, api := newEntityDriver(t)
		mustApply(t, d, "attachment_circuit", "ac-1", qinqAC())
		mustApply(t, d, "core_interface", "ci-up", uplinkCI("ci-up", "access0", 10))
		for _, c := range api.calls {
			if strings.HasPrefix(c, "mtu ") {
				t.Fatalf("an unknown port mtu was copied: %v", api.calls)
			}
		}
	})
}
