// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"go.fd.io/govpp/api"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// localDriver is a driver whose bng_srg answered the local_address
// capability (api 1.6), with one circuit on access0.
func localDriver(t *testing.T) (*Driver, *fakeAPI) {
	t.Helper()
	d, api := newEntityDriver(t)
	d.caps.Srg.LocalAddress = true
	mustApply(t, d, "attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4))
	api.calls = nil
	return d, api
}

func srgWithLocals(state upv1.Srg_RequestedState, locals ...*upv1.SrgLocalAddress) *upv1.Entity {
	e := srgEntity(state)
	e.GetSrg().LocalAddresses = locals
	return e
}

// ADR 0069 point 2 at the driver: a group's local addresses are
// programmed with the group whatever its requested state, before the
// state, each in this node's table of its instance (0 for the default);
// a state change touches none of them; a re-assert is no call and a
// changed set is one call per address that came or went, the new one
// first (rule 12).
func TestSrgLocalAddressesAreHeldWhateverTheState(t *testing.T) {
	d, api := localDriver(t)
	mustApply(t, d, "vrf", "blue", vrfEntity("blue"))
	blue, ok := d.circuits.vrfTable("blue")
	if !ok || blue == 0 {
		t.Fatalf("blue's table %d %v", blue, ok)
	}
	api.calls = nil

	v4 := &upv1.SrgLocalAddress{Address: "192.0.2.1"}
	v6 := &upv1.SrgLocalAddress{Address: "2001:DB8:0::1", NetworkInstance: "blue"}
	mustApply(t, d, "srg", "srg-1", srgWithLocals(upv1.Srg_REQUESTED_STATE_BACKUP, v6, v4))
	assertCalls(t, api.calls, []string{
		"srg srg-1 vmac=02:00:5e:00:01:01 members=[101] add=true",
		"srg srg-1 local 192.0.2.1 table=0 add=true",
		"srg srg-1 local 2001:db8::1 table=" + fmt.Sprint(blue) + " add=true",
	})

	// The switchover is the one flag flip: the addresses stay.
	api.calls = nil
	mustApply(t, d, "srg", "srg-1", srgWithLocals(upv1.Srg_REQUESTED_STATE_ACTIVE, v4, v6))
	assertCalls(t, api.calls, []string{"srg srg-1 active=true"})

	// A re-assert in another order is nothing.
	api.calls = nil
	mustApply(t, d, "srg", "srg-1", srgWithLocals(upv1.Srg_REQUESTED_STATE_ACTIVE, v6, v4))
	assertCalls(t, api.calls, nil)

	// The IPv4 address moves: the new one is held before the old one
	// leaves, and the IPv6 one is not touched.
	moved := &upv1.SrgLocalAddress{Address: "192.0.2.9"}
	mustApply(t, d, "srg", "srg-1", srgWithLocals(upv1.Srg_REQUESTED_STATE_ACTIVE, moved, v6))
	assertCalls(t, api.calls, []string{
		"srg srg-1 local 192.0.2.9 table=0 add=true",
		"srg srg-1 local 192.0.2.1 table=0 add=false",
	})

	// The list dropped: each address leaves, the group stays active.
	api.calls = nil
	mustApply(t, d, "srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE))
	assertCalls(t, api.calls, []string{
		"srg srg-1 local 192.0.2.9 table=0 add=false",
		"srg srg-1 local 2001:db8::1 table=" + fmt.Sprint(blue) + " add=false",
	})
	if st := d.SrgStatuses(); len(st) != 1 || st[0].GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE {
		t.Fatalf("status %v", st)
	}
}

// ADR 0069 point 9 and rule 8a: a group with a local address is
// refused whole, by name, on a member whose bng_srg does not hold them,
// for an address that is none, and for an instance this UP has no
// table for; a refused add of an address takes the new group back out;
// a refused change leaves the group as it was.
func TestSrgLocalAddressRefusals(t *testing.T) {
	d, api := localDriver(t)
	v4 := &upv1.SrgLocalAddress{Address: "192.0.2.1"}

	d.caps.Srg.LocalAddress = false
	mustFail(t, d.ApplyEntity("srg", "srg-1", srgWithLocals(upv1.Srg_REQUESTED_STATE_ACTIVE, v4)),
		"srg srg-1: local addresses are not held by this UP (1 given, the first 192.0.2.1)")
	d.caps.Srg.LocalAddress = true
	mustFail(t, d.ApplyEntity("srg", "srg-1", srgWithLocals(upv1.Srg_REQUESTED_STATE_ACTIVE, &upv1.SrgLocalAddress{Address: "192.0.2.0/24"})),
		`srg srg-1: local address "192.0.2.0/24"`)
	mustFail(t, d.ApplyEntity("srg", "srg-1", srgWithLocals(upv1.Srg_REQUESTED_STATE_ACTIVE, &upv1.SrgLocalAddress{Address: "192.0.2.1", NetworkInstance: "green"})),
		`srg srg-1: local address 192.0.2.1: network instance "green" is not on this UP`)
	assertCalls(t, api.calls, nil)

	api.failNext = "local 192.0.2.1"
	mustFail(t, d.ApplyEntity("srg", "srg-1", srgWithLocals(upv1.Srg_REQUESTED_STATE_ACTIVE, v4)), "srg srg-1: ")
	assertCalls(t, api.calls, []string{
		"srg srg-1 vmac=02:00:5e:00:01:01 members=[101] add=true",
		"srg srg-1 local 192.0.2.1 table=0 add=true",
		"srg srg-1 vmac=02:00:5e:00:01:01 members=[101] add=false",
	})
	if len(d.SrgStatuses()) != 0 {
		t.Fatal("a group whose address was refused is held")
	}

	mustApply(t, d, "srg", "srg-1", srgWithLocals(upv1.Srg_REQUESTED_STATE_ACTIVE, v4))
	for _, fail := range []string{"local 192.0.2.9 table=0 add=true", "local 192.0.2.1 table=0 add=false"} {
		api.calls, api.failNext = nil, fail
		mustFail(t, d.ApplyEntity("srg", "srg-1", srgWithLocals(upv1.Srg_REQUESTED_STATE_ACTIVE, &upv1.SrgLocalAddress{Address: "192.0.2.9"})), "srg srg-1: ")
	}
}

// ADR 0022 applied to the group's addresses: adopted from bng_srg's
// own dump by table, so the mirror's re-apply sends nothing; a plugin
// without the capability is not asked.
func TestAdoptionKeepsGroupLocalAddresses(t *testing.T) {
	vmac, _ := net.ParseMAC("02:00:5e:00:01:01")
	stage := func() (*Driver, *fakeAPI) {
		d := New(slog.Default(), Config{HostPorts: map[string]string{"eth1": "access0"}}, nil)
		api := stagedDataplane(t)
		api.srgs = []srgDetail{{name: "srg-1", vmac: vmac, active: true}}
		api.srgMembers = map[string][]uint32{"srg-1": {5}}
		api.srgLocals = map[string][]srgLocal{"srg-1": {{table: 0, address: "2001:db8::1"}, {table: 0, address: "192.0.2.1"}}}
		d.mu.Lock()
		d.client = api
		d.caps.Srg = &SrgCapabilities{APIVersion: 1<<16 | 6, Replace: true, MultiGroup: true, LocalAddress: true}
		d.mu.Unlock()
		return d, api
	}
	d, api := stage()
	if _, err := d.adopt(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	mustApply(t, d, "srg", "srg-1", srgWithLocals(upv1.Srg_REQUESTED_STATE_ACTIVE,
		&upv1.SrgLocalAddress{Address: "192.0.2.1"}, &upv1.SrgLocalAddress{Address: "2001:db8::1"}))
	if len(api.calls) != 0 {
		t.Fatalf("re-apply after adoption programmed: %v", api.calls)
	}

	d, api = stage()
	api.failDump = "srg_locals"
	if _, err := d.adopt(context.Background(), api); err == nil || !strings.Contains(err.Error(), "adopt: ") {
		t.Fatalf("a failed dump of the addresses: %v", err)
	}
	d, api = stage()
	d.caps.Srg.LocalAddress = false
	if _, err := d.adopt(context.Background(), api); err != nil {
		t.Fatalf("a plugin without local addresses was asked for them: %v", err)
	}
}

// Contract v0.15 (ADR 0069 point 9): srg_local_addresses is bng_srg's
// own answer, false with the plugin absent.
func TestCapabilitiesAdvertiseSrgLocalAddressesFromThePlugin(t *testing.T) {
	d, _ := withIpoe(t)
	if d.Capabilities().GetSrgLocalAddresses() {
		t.Fatal("advertised without bng_srg's answer")
	}
	d.mu.Lock()
	d.caps.Srg = &SrgCapabilities{APIVersion: 1<<16 | 6, LocalAddress: true}
	d.mu.Unlock()
	if !d.Capabilities().GetSrgLocalAddresses() {
		t.Fatal("bng_srg's local_address is not advertised")
	}
	d.mu.Lock()
	d.caps.Srg = nil
	d.mu.Unlock()
	if d.Capabilities().GetSrgLocalAddresses() {
		t.Fatal("advertised with bng_srg absent")
	}
}

// silentConn is a VPP that takes a request and never sends a reply
// this build can read: govpp drops a message it has no id for, so the
// call returns only when its context ends.
type silentConn struct{ fakeConn }

func (c *silentConn) Invoke(ctx context.Context, _, _ api.Message) error {
	<-ctx.Done()
	return ctx.Err()
}

// A capability reply this build's bindings cannot read (a plugin older
// or newer than the agent) ends the query at its bound with an error,
// which the attachment reads as the plugin not being available; it
// waited for good before, and the agent never attached (vbng #556).
func TestCapabilityQueryIsBounded(t *testing.T) {
	capabilityTimeout = 20 * time.Millisecond
	t.Cleanup(func() { capabilityTimeout = applyTimeout })
	done := make(chan error, 1)
	go func() {
		_, err := queryBounded(context.Background(), &silentConn{}, querySrgCapabilities)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "bng_srg_capabilities_get") || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the capability query waits for a reply that cannot come")
	}
}
