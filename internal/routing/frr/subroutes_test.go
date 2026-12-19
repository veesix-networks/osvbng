// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package frr

import (
	"fmt"
	"net/netip"
	"slices"
	"testing"

	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/kernelnet"
)

// kernelRoutes is the namespace's subscriber routes held in memory, with
// every write and delete recorded.
type kernelRoutes struct {
	vrfList
	held  map[subKey]uint32
	calls []string
}

func (k *kernelRoutes) SubscriberRoutes() ([]kernelnet.SubscriberRoute, error) {
	var out []kernelnet.SubscriberRoute
	for key, tag := range k.held {
		out = append(out, kernelnet.SubscriberRoute{Table: key.table, Prefix: key.prefix, Tag: tag})
	}
	return out, nil
}

func (k *kernelRoutes) SetSubscriberRoute(r kernelnet.SubscriberRoute) error {
	k.calls = append(k.calls, fmt.Sprintf("set %d %s %d", r.Table, r.Prefix, r.Tag))
	k.held[subKey{table: r.Table, prefix: r.Prefix}] = r.Tag
	return nil
}

func (k *kernelRoutes) DeleteSubscriberRoute(r kernelnet.SubscriberRoute) error {
	k.calls = append(k.calls, fmt.Sprintf("delete %d %s", r.Table, r.Prefix))
	delete(k.held, subKey{table: r.Table, prefix: r.Prefix})
	return nil
}

func (k *kernelRoutes) took(t *testing.T, want ...string) {
	t.Helper()
	slices.Sort(k.calls)
	slices.Sort(want)
	if !slices.Equal(k.calls, want) {
		t.Fatalf("calls %v, want %v", k.calls, want)
	}
	k.calls = nil
}

func route(instance, prefix string, tag uint32) contract.SubscriberRoute {
	return contract.SubscriberRoute{Instance: instance, Prefix: netip.MustParsePrefix(prefix), Tag: tag}
}

// ADR 0118 points 3, 6 and 7 (OFR-1, OFR-2, OFR-6, FR-15): the routes of
// a group with subscriber routes are the kernel's while the group is
// active here, in their instance's table, the tag as the realm; a
// change is the fewest calls, a tag change one replace; backup
// withdraws them (point 7 as amended); the decision is each session's
// own group's, so the sessions of a group active here are advertised
// beside none of a group backup here; the first sync of an agent life
// takes in what an earlier one left.
func TestSubscriberRouteKernelWrite(t *testing.T) {
	d, _, _ := testDriver(t)
	k := &kernelRoutes{vrfList: vrfList{vrfs: map[string]uint32{"cust": 10}}, held: map[subKey]uint32{
		{table: 254, prefix: netip.MustParsePrefix("198.51.100.7/32")}: 0,
		{table: 254, prefix: netip.MustParsePrefix("203.0.113.9/32")}:  0,
	}}
	d.kn = k
	d.SetSubscriberGroup("srg-1", true)
	d.SetGroupState("srg-1", true)
	d.SetSessionRoutes("s1", "srg-1", []contract.SubscriberRoute{route("", "198.51.100.7/32", 0), route("", "192.0.2.64/29", 100)})
	d.SetSessionRoutes("s2", "srg-1", []contract.SubscriberRoute{route("cust", "10.9.0.5/32", 0), route("cust", "2001:db8:9::/56", 0)})
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	// 198.51.100.7 an earlier life wrote stays without a call; the
	// stranger is removed.
	k.took(t, "delete 254 203.0.113.9/32", "set 254 192.0.2.64/29 100", "set 10 10.9.0.5/32 0", "set 10 2001:db8:9::/56 0")
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	k.took(t)

	d.SetSessionRoutes("s1", "srg-1", []contract.SubscriberRoute{route("", "198.51.100.7/32", 0), route("", "192.0.2.64/29", 200)})
	d.SetSessionRoutes("s2", "srg-1", nil)
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	k.took(t, "set 254 192.0.2.64/29 200", "delete 10 10.9.0.5/32", "delete 10 2001:db8:9::/56")

	// A second group, backup on this member: its session's /32 is
	// another member's to advertise.
	d.SetSubscriberGroup("srg-2", true)
	d.SetGroupState("srg-2", false)
	d.SetSessionRoutes("s3", "srg-2", []contract.SubscriberRoute{route("", "198.51.100.8/32", 0)})
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	k.took(t)

	d.SetGroupState("srg-1", false)
	d.SetGroupState("srg-2", true)
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	k.took(t, "delete 254 198.51.100.7/32", "delete 254 192.0.2.64/29", "set 254 198.51.100.8/32 0")

	d.SetSubscriberGroup("srg-2", false)
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	k.took(t, "delete 254 198.51.100.8/32")
}

// A session in a group without subscriber routes leaves the stack as it
// was, so its batch commits nothing; a group whose state is not known
// yet writes nothing; an instance whose VRF device is not in the
// namespace yet leaves the stack dirty until it is.
func TestSubscriberRoutesOnlyWhereAsked(t *testing.T) {
	d, _, _ := testDriver(t)
	k := &kernelRoutes{held: map[subKey]uint32{}}
	d.kn = k
	d.SetSessionRoutes("s1", "srg-2", []contract.SubscriberRoute{route("", "198.51.100.7/32", 0)})
	if d.Dirty() {
		t.Fatal("a session of a group without subscriber routes dirtied the stack")
	}
	d.SetSubscriberGroup("srg-1", true)
	d.SetSessionRoutes("s2", "srg-1", []contract.SubscriberRoute{route("cust", "10.9.0.5/32", 0)})
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	k.took(t)
	d.SetGroupState("srg-1", true)
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	k.took(t)
	if !d.Dirty() {
		t.Fatal("clean with the session's VRF device missing")
	}
	k.vrfs = map[string]uint32{"cust": 10}
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	k.took(t, "set 10 10.9.0.5/32 0")
	if d.Dirty() {
		t.Fatal("dirty once written")
	}
}

// ADR 0118 point 8: a subscriber route removed outside the agent is
// written back at the next commit; the removals the driver made itself
// ask for nothing.
func TestSubscriberRouteRemovedOutsideIsWrittenBack(t *testing.T) {
	d, _, _ := testDriver(t)
	k := &kernelRoutes{held: map[subKey]uint32{}}
	d.kn = k
	d.SetSubscriberGroup("srg-1", true)
	d.SetGroupState("srg-1", true)
	d.SetSessionRoutes("s1", "srg-1", []contract.SubscriberRoute{route("", "192.0.2.64/29", 100)})
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	k.took(t, "set 254 192.0.2.64/29 100")

	delete(k.held, subKey{table: 254, prefix: netip.MustParsePrefix("192.0.2.64/29")})
	d.onRoute(kernelnet.RouteEvent{Table: 254, Dst: "192.0.2.64/29", Protocol: kernelnet.SubscriberRouteProtocol})
	if !d.Dirty() {
		t.Fatal("a route removed outside left the stack clean")
	}
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	k.took(t, "set 254 192.0.2.64/29 100")

	d.SetSessionRoutes("s1", "", nil)
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	k.took(t, "delete 254 192.0.2.64/29")
	d.onRoute(kernelnet.RouteEvent{Table: 254, Dst: "192.0.2.64/29", Protocol: kernelnet.SubscriberRouteProtocol})
	if d.Dirty() {
		t.Fatal("the driver's own removal dirtied the stack")
	}
}

// ADR 0120 point 6 (it replaces ADR 0118 point 8's withdrawal): a new
// dataplane life hands the same sessions over again and the kernel is
// not touched for a route that did not change; the one session that
// did not come back loses its route at the restore's commit.
func TestSubscriberRoutesSurviveADataplaneRestart(t *testing.T) {
	d, _, _ := testDriver(t)
	k := &kernelRoutes{held: map[subKey]uint32{}}
	d.kn = k
	d.SetSubscriberGroup("srg-1", true)
	d.SetGroupState("srg-1", true)
	d.SetSessionRoutes("s1", "srg-1", []contract.SubscriberRoute{route("", "198.51.100.7/32", 0)})
	d.SetSessionRoutes("s2", "srg-1", []contract.SubscriberRoute{route("", "198.51.100.8/32", 0)})
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	k.calls = nil
	// The restore: s1 is handed over again as it was, s2 failed to
	// restore and the agent took its routes away.
	d.SetSessionRoutes("s1", "srg-1", []contract.SubscriberRoute{route("", "198.51.100.7/32", 0)})
	d.SetSessionRoutes("s2", "", nil)
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	k.took(t, "delete 254 198.51.100.8/32")
}
