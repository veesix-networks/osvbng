// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"log/slog"
	"net"
	"strings"
	"testing"
)

// Adoption reads the dataplane through a dozen dumps; a VPP that dies
// under any of them ends the epoch with the dump named, and the
// registry is rebuilt by the next attach rather than trusted half
// read (ADR 0022).
func TestAdoptionFailsOnAnyDump(t *testing.T) {
	vmac, _ := net.ParseMAC("02:00:5e:00:01:01")
	for _, dump := range []string{
		"interfaces", "tables", "unnumbered", "addresses", "interface_table",
		"punt_registrations", "ipoe_interfaces", "ipoe_sessions", "srg_dump", "srg_members", "srg_gateways",
	} {
		d := adoptingDriver(map[string]string{"eth1": "access0"})
		api := stagedDataplane(t)
		api.srgs = []srgDetail{{name: "srg-1", vmac: vmac, active: true}}
		api.failDump = dump
		_, err := d.adopt(context.Background(), api)
		if err == nil || !strings.Contains(err.Error(), "adopt: ") || !strings.Contains(err.Error(), dump) {
			t.Errorf("%s: err = %v", dump, err)
		}
	}
}

// A port the dumps do not show is created in this epoch, admin down
// and with no MTU of ours until its DataplanePort applies (ADR 0052
// point 5); each step of that creation can be refused, and the port's
// MAC is mandatory because injected frames are sourced from it.
func TestAdoptionCreatesMissingPortsOrFails(t *testing.T) {
	fresh := func() (*Driver, *fakeAPI) {
		d := New(slog.Default(), Config{HostPorts: map[string]string{"eth2": "access1"}}, nil)
		return d, stagedDataplane(t)
	}
	d, api := fresh()
	rep, err := d.adopt(context.Background(), api)
	if err != nil || rep.PortsCreated != 1 || rep.PortsAdopted != 0 {
		t.Fatalf("report %+v, %v", rep, err)
	}
	if idx, ok := d.circuits.PortIndex("access1"); !ok || idx == 0 {
		t.Fatalf("created port not registered: %d %v", idx, ok)
	}
	if d.circuits.isNamed("access1") || d.circuits.portMTUOf("access1") != 0 {
		t.Fatal("a created port is named or carries an mtu before its entity")
	}
	for _, c := range api.calls {
		if strings.HasPrefix(c, "set_flags") || strings.HasPrefix(c, "mtu") {
			t.Fatalf("a created port was programmed before its entity: %v", api.calls)
		}
	}

	for _, tc := range []struct{ failNext, failDump, want string }{
		{"host_if", "", "host_if"},
		{"", "interface_mac", "interface_mac"},
	} {
		d, api := fresh()
		api.failNext, api.failDump = tc.failNext, tc.failDump
		_, err := d.adopt(context.Background(), api)
		if err == nil || !strings.Contains(err.Error(), "host port eth2 (access1)") || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v", tc.want, err)
		}
	}
}

// Objects that are not ours are counted and left alone: a tag of an
// unknown type, a tagged circuit under something that is not a port,
// and a neighbor without a host route is no session at all. Tables
// seen in the dump, named or not, are never allocated again.
func TestAdoptionLeavesForeignObjectsAlone(t *testing.T) {
	d := adoptingDriver(map[string]string{"eth1": "access0"})
	api := stagedDataplane(t)
	api.ifs = append(api.ifs,
		ifDetail{Index: 11, Name: "loop1", Tag: "osvbng:gizmo:g-1"},
		ifDetail{Index: 12, Name: "memif0/0.5", Sup: 9, Tag: "osvbng:attachment_circuit:ac-9"},
	)
	api.tables = append(api.tables, tableDetail{ID: 9, Name: "unnamed"})
	// A session bng_ipoe holds on an interface that is not one of our
	// circuits is somebody else's.
	api.ipoeSessions = append(api.ipoeSessions, ipoeDetail{EncapSwIfIndex: 9, IPv4: "10.1.1.99", ClientMAC: "02:00:00:00:00:99"})
	rep, err := d.adopt(context.Background(), api)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Unknown != 4 || rep.Circuits != 1 || rep.Sessions != 1 {
		t.Fatalf("report %+v", rep)
	}
	if table, existed := d.circuits.allocVrf("vrf-2"); existed || table != 10 {
		t.Fatalf("next table %d existed=%v, want 10 above the unnamed table 9", table, existed)
	}
}
