// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

func portEntity(name string, mtu uint32) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_DataplanePort{DataplanePort: &upv1.DataplanePort{Id: name, Name: name, Mtu: mtu}}}
}

// newPortDriver is a driver whose node binds eth1 to access0, its port
// created this epoch (down, no MTU of ours) and its calls cleared.
func newPortDriver(t *testing.T) (*Driver, *fakeAPI, uint32) {
	t.Helper()
	d := New(slog.Default(), Config{HostPorts: map[string]string{"eth1": "access0"}}, nil)
	api := &fakeAPI{}
	d.mu.Lock()
	d.client = api
	d.mu.Unlock()
	if err := d.establishPorts(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	idx, _ := d.circuits.PortIndex("access0")
	api.calls = nil
	return d, api, idx
}

// portCalls is the admin and MTU calls among what the fake recorded.
func portCalls(api *fakeAPI) []string {
	var out []string
	for _, c := range api.calls {
		if strings.HasPrefix(c, "set_flags ") || strings.HasPrefix(c, "mtu ") {
			out = append(out, c)
		}
	}
	return out
}

// DPP-26, DPP-16, ADR 0052 point 5: a bound port is held down until
// its DataplanePort applies, which sets its MTU (unset is 1500) and
// brings it up; a re-assert programs nothing (rule 12), an MTU change
// is one call, a deletion takes the port down, and a deletion the
// epoch does not hold is done.
func TestPortNamedOrDown(t *testing.T) {
	d, api, idx := newPortDriver(t)
	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 0))
	assertCalls(t, portCalls(api), []string{fmt.Sprintf("mtu %d 1500", idx), fmt.Sprintf("set_flags %d up=true", idx)})

	api.calls = nil
	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 1500))
	assertCalls(t, portCalls(api), nil)

	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 1400))
	assertCalls(t, portCalls(api), []string{fmt.Sprintf("mtu %d 1400", idx)})

	api.calls = nil
	if err := d.DeleteEntity("dataplane_port", "access0"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, portCalls(api), []string{fmt.Sprintf("set_flags %d up=false", idx)})
	if err := d.DeleteEntity("dataplane_port", "core9"); err != nil {
		t.Fatalf("a port the epoch does not hold: %v", err)
	}
}

// ADR 0052 point 4 as amended 2026-11-06 and 2026-12-13: an af_packet
// port's kernel interface is sized to the port's MTU and two tags on
// every change and only then, growing before VPP and shrinking after
// it; VPP's interfaces keep the port's L3 MTU.
func TestPortSizesItsKernelInterface(t *testing.T) {
	d, api, idx := newPortDriver(t)
	saved := setHostInterfaceMTU
	defer func() { setHostInterfaceMTU = saved }()
	setHostInterfaceMTU = func(ifname string, mtu uint32) error {
		api.calls = append(api.calls, fmt.Sprintf("kernel %s %d", ifname, mtu))
		return nil
	}
	sized := func() []string {
		var out []string
		for _, c := range api.calls {
			if strings.HasPrefix(c, "kernel ") || strings.HasPrefix(c, "mtu ") {
				out = append(out, c)
			}
		}
		api.calls = nil
		return out
	}
	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 9000))
	assertCalls(t, sized(), []string{"kernel eth1 9008", fmt.Sprintf("mtu %d 9000", idx)})
	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 9000))
	assertCalls(t, sized(), nil)
	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 1500))
	assertCalls(t, sized(), []string{fmt.Sprintf("mtu %d 1500", idx), "kernel eth1 1508"})
}

// ADR 0052 points 4 and 5: the refusals, each by name.
func TestPortRefusals(t *testing.T) {
	d, api, idx := newPortDriver(t)
	mustFail(t, d.ApplyEntity("dataplane_port", "core9", portEntity("core9", 1500)), `dataplane_port core9: no device is bound to "core9" on this node`)
	mustFail(t, d.ApplyEntity("dataplane_port", "x", portEntity("", 1500)), "no name")
	mustFail(t, d.ApplyEntity("dataplane_port", "x", portEntity("access0", 1500)), `id and name "access0" differ`)
	saved := setHostInterfaceMTU
	defer func() { setHostInterfaceMTU = saved }()
	setHostInterfaceMTU = func(_ string, mtu uint32) error { return fmt.Errorf("interface eth1: mtu %d: invalid argument", mtu) }
	mustFail(t, d.ApplyEntity("dataplane_port", "access0", portEntity("access0", 9000)), "the kernel interface refuses mtu 9008 (the port's 9000 and two tags)")
	assertCalls(t, portCalls(api), nil)
	if d.circuits.isNamed("access0") {
		t.Fatal("a refused port is named")
	}
	// Shrinking, the kernel follows VPP, and its refusal still fails
	// the entity.
	setHostInterfaceMTU = func(string, uint32) error { return nil }
	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 1500))
	setHostInterfaceMTU = func(_ string, mtu uint32) error { return fmt.Errorf("interface eth1: mtu %d: invalid argument", mtu) }
	mustFail(t, d.ApplyEntity("dataplane_port", "access0", portEntity("access0", 1400)), "the kernel interface refuses mtu 1408 (the port's 1400 and two tags)")
	setHostInterfaceMTU = func(string, uint32) error { return nil }

	// VPP refusing either call fails the entity.
	api.failNext = fmt.Sprintf("mtu %d", idx)
	mustFail(t, d.ApplyEntity("dataplane_port", "access0", portEntity("access0", 1300)), "mtu")
	if err := d.DeleteEntity("dataplane_port", "access0"); err != nil {
		t.Fatal(err)
	}
	api.failNext = "set_flags"
	mustFail(t, d.ApplyEntity("dataplane_port", "access0", portEntity("access0", 1500)), "set_flags")
	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 1500))
	api.failNext = "set_flags"
	mustFail(t, d.DeleteEntity("dataplane_port", "access0"), "set_flags")

	disconnect(d)
	mustFail(t, d.ApplyEntity("dataplane_port", "access0", portEntity("access0", 1500)), "not connected")
	mustFail(t, d.DeleteEntity("dataplane_port", "access0"), "not connected")
}

// An untagged circuit rides the port's own interface: applied before
// the port's entity (apply order is not a contract) it does not bring
// the port up. An uplink is refused until the port is named, so its
// mirror pair is never made on a port still down. The port comes up
// when named, a disabled rider holds it down whatever the port's
// entity says, and a rider leaving returns the port to its naming.
func TestRidersWaitForThePort(t *testing.T) {
	d, api, idx := newPortDriver(t)
	mustApply(t, d, "attachment_circuit", "ac-u", untaggedAC())
	mustFail(t, d.ApplyEntity("core_interface", "ci-bare", uplinkCI("ci-bare", "access0", 0, "192.0.2.1/30")), `port "access0" is not named yet`)
	mustFail(t, d.ApplyEntity("core_interface", "ci-10", uplinkCI("ci-10", "access0", 10)), `port "access0" is not named yet`)
	assertCalls(t, portCalls(api), nil)

	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 1500))
	assertCalls(t, portCalls(api), []string{fmt.Sprintf("mtu %d 1500", idx), fmt.Sprintf("set_flags %d up=true", idx)})
	mustApply(t, d, "core_interface", "ci-bare", uplinkCI("ci-bare", "access0", 0, "192.0.2.1/30"))

	api.calls = nil
	off := untaggedAC()
	off.GetAttachmentCircuit().Enabled = false
	mustApply(t, d, "attachment_circuit", "ac-u", off)
	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 1500))
	assertCalls(t, portCalls(api), []string{fmt.Sprintf("set_flags %d up=false", idx)})

	api.calls = nil
	if err := d.DeleteEntity("attachment_circuit", "ac-u"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, portCalls(api), []string{fmt.Sprintf("set_flags %d up=true", idx)})

	api.calls = nil
	if err := d.DeleteEntity("dataplane_port", "access0"); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteEntity("core_interface", "ci-bare"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, portCalls(api), []string{fmt.Sprintf("set_flags %d up=false", idx)})
}

// The port's MTU reaches every interface riding it that sets none of
// its own: circuit sub-interfaces created before the port is named,
// uplink sub-interfaces created after; an uplink's own mtu wins on its
// interface and returns to the port's when cleared.
func TestPortMTUReachesItsInterfaces(t *testing.T) {
	d, api, idx := newPortDriver(t)
	mustApply(t, d, "attachment_circuit", "ac-1", qinqAC())
	ac, _ := d.circuits.circuitByAC("ac-1")
	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 1400))
	if got := portCalls(api); !slices.Contains(got, fmt.Sprintf("mtu %d 1400", ac.SwIfIndex)) {
		t.Fatalf("a circuit made before the port did not take its mtu: %v", got)
	}

	api.calls = nil
	mustApply(t, d, "core_interface", "ci-10", uplinkCI("ci-10", "access0", 10))
	own := uplinkCI("ci-20", "access0", 20)
	own.GetCoreInterface().Mtu = 1300
	mustApply(t, d, "core_interface", "ci-20", own)
	mustApply(t, d, "core_interface", "ci-bare", uplinkCI("ci-bare", "access0", 0))
	ci10, _ := d.circuits.coreIfByID("ci-10")
	ci20, _ := d.circuits.coreIfByID("ci-20")
	got := portCalls(api)
	for _, want := range []string{fmt.Sprintf("mtu %d 1400", ci10.SwIfIndex), fmt.Sprintf("mtu %d 1300", ci20.SwIfIndex)} {
		if !slices.Contains(got, want) {
			t.Fatalf("missing %q in %v", want, got)
		}
	}
	if slices.Contains(got, fmt.Sprintf("mtu %d 1400", idx)) {
		t.Fatalf("the untagged uplink re-set the port's own mtu: %v", got)
	}

	api.calls = nil
	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 1450))
	got = portCalls(api)
	for _, want := range []string{fmt.Sprintf("mtu %d 1450", idx), fmt.Sprintf("mtu %d 1450", ac.SwIfIndex), fmt.Sprintf("mtu %d 1450", ci10.SwIfIndex)} {
		if !slices.Contains(got, want) {
			t.Fatalf("missing %q in %v", want, got)
		}
	}
	if slices.Contains(got, fmt.Sprintf("mtu %d 1450", ci20.SwIfIndex)) {
		t.Fatalf("an uplink's own mtu was overridden: %v", got)
	}

	// Clearing the uplink's own mtu returns it to the port's.
	api.calls = nil
	mustApply(t, d, "core_interface", "ci-20", uplinkCI("ci-20", "access0", 20))
	assertCalls(t, portCalls(api), []string{fmt.Sprintf("mtu %d 1450", ci20.SwIfIndex)})

	// A sub-interface refusing the MTU fails the port's entity.
	api.failNext = fmt.Sprintf("mtu %d", ac.SwIfIndex)
	mustFail(t, d.ApplyEntity("dataplane_port", "access0", portEntity("access0", 1500)), "circuit ac-1")
	api.failNext = fmt.Sprintf("mtu %d", ci10.SwIfIndex)
	mustFail(t, d.ApplyEntity("dataplane_port", "access0", portEntity("access0", 1500)), "core_interface ci-10")
	api.failNext = fmt.Sprintf("mtu %d", idx)
	mustFail(t, d.ApplyEntity("dataplane_port", "access0", portEntity("access0", 1500)), "dataplane_port access0")
}

// Every write a rider makes to the port's interface can be refused,
// and the refusal fails that rider's entity.
func TestPortWritersRefused(t *testing.T) {
	d, api, idx := newPortDriver(t)
	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 1500))

	off := untaggedAC()
	off.GetAttachmentCircuit().Enabled = false
	api.failNext = "set_flags"
	mustFail(t, d.ApplyEntity("attachment_circuit", "ac-u", off), "attachment_circuit ac-u")
	mustApply(t, d, "attachment_circuit", "ac-u", off)
	api.failNext = "set_flags"
	mustFail(t, d.DeleteEntity("attachment_circuit", "ac-u"), "attachment_circuit ac-u")
	// The circuit is gone; the port's re-assert brings it back up.
	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 1500))

	bare := uplinkCI("ci-bare", "access0", 0)
	bare.GetCoreInterface().Enabled = false
	api.failNext = "set_flags"
	mustFail(t, d.ApplyEntity("core_interface", "ci-bare", bare), "core_interface ci-bare")
	mustApply(t, d, "core_interface", "ci-bare", bare)
	if obs := d.circuits.observe(idx); obs.AdminUp {
		t.Fatal("a disabled untagged uplink left the port up")
	}
	api.failNext = "set_flags"
	mustFail(t, d.DeleteEntity("core_interface", "ci-bare"), "core_interface ci-bare")
}

// A hand-pointed VPP's interface (the Parents stand-in) has no kernel
// interface of the node's to size: its DataplanePort sets the MTU it
// carries.
func TestStandInPortTakesItsEntity(t *testing.T) {
	d, api := newEntityDriver(t)
	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 9000))
	if !slices.Contains(api.calls, "mtu 1 9000") {
		t.Fatalf("stand-in port mtu: %v", api.calls)
	}
}

// Adoption keeps a running port's state (ADR 0052 point 5): a port
// found up counts as named, so the mirror's re-apply of an uplink
// before the port's entity neither waits nor takes it down, and the
// entity itself then programs nothing.
func TestAdoptedPortKeepsItsState(t *testing.T) {
	d, api, _ := newAdoptedDriver(t)
	api.calls = nil
	mustApply(t, d, "core_interface", "ci-bare", uplinkCI("ci-bare", "access0", 0))
	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 1500))
	assertCalls(t, portCalls(api), nil)
}
