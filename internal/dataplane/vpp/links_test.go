// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/kernelnet"
)

// hostPortDriver is a driver over one host port, the shape that has a
// link source, with the two status callbacks counted.
func hostPortDriver(t *testing.T) (*Driver, *fakeAPI, *int, *int) {
	t.Helper()
	d := New(slog.Default(), Config{HostPorts: map[string]string{"eth1": "access0"}}, nil)
	api := &fakeAPI{}
	d.mu.Lock()
	d.client = api
	d.mu.Unlock()
	if err := d.establishPorts(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	ports, groups := 0, 0
	d.cfg.OnPortChange = func() { ports++ }
	d.cfg.OnSrgChange = func() { groups++ }
	api.calls = nil
	return d, api, &ports, &groups
}

func trackedEntity() *upv1.Entity {
	return srgEntity(upv1.Srg_REQUESTED_STATE_TRACK_LOGICAL_PORT, "10.1.1.1")
}

func onlyStatus(t *testing.T, d *Driver) *upv1.SrgStatus {
	t.Helper()
	st := d.SrgStatuses()
	if len(st) != 1 {
		t.Fatalf("statuses %v", st)
	}
	return st[0]
}

// RT-10, SRG-19 (TR-459 6.7.6 Table 49 rules, 4.5.47.3 steps 2 and 6,
// 4.5.47.4; ADR 0038 point 9): a group under TRACK_LOGICAL_PORT is
// active while its port's link is up and backup otherwise, decided
// where the link event lands with no CP instruction; the port change
// is signalled before the group follows (R-117, 4.4.7), and the
// activation announces as a CP-managed one does (ADR 0037, ADR 0035).
func TestTrackedGroupFollowsItsPortLink(t *testing.T) {
	d, api, ports, groups := hostPortDriver(t)
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	// 4.5.47.3 step 2: the port is up when the group arrives, so the
	// member determines active by itself.
	if err := d.ApplyEntity("srg", "srg-1", trackedEntity()); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		"srg srg-1 vmac=02:00:5e:00:01:01 members=[102] add=true",
		"srg srg-1 gateway 10.1.1.1 add=true",
		"srg srg-1 active=true",
	})
	if st := onlyStatus(t, d); st.GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE || st.GetCondition() != upv1.SrgStatus_CONDITION_UP {
		t.Fatalf("tracked group with its port up: %v", st)
	}
	if ps := d.PortStatuses(); len(ps) != 1 || ps[0].GetPort() != "access0" || !ps[0].GetLinkUp() {
		t.Fatalf("port statuses %v", ps)
	}

	// The link goes: backup at once (4.5.47.4 step 1), the port
	// reported first, then the group.
	api.calls = nil
	d.portLinkChanged("access0", false)
	assertCalls(t, api.calls, []string{"srg srg-1 active=false"})
	if *ports != 1 || *groups != 2 {
		t.Fatalf("port change signalled %d times and group change %d, want 1 and 2", *ports, *groups)
	}
	if st := onlyStatus(t, d); st.GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_BACKUP || st.GetCondition() != upv1.SrgStatus_CONDITION_UP || st.GetDetail() != "" {
		t.Fatalf("tracked group with its port down is Up-backup: %v", st)
	}
	if d.PortStatuses()[0].GetLinkUp() {
		t.Fatal("port status still up")
	}
	if !d.allGroupsBackupOnPort("access0") {
		t.Fatal("the punt gate does not see the port's group as backup")
	}

	// The same event again changes nothing and signals nothing.
	api.calls = nil
	d.portLinkChanged("access0", false)
	assertCalls(t, api.calls, nil)
	if *ports != 1 || *groups != 2 {
		t.Fatalf("a repeated link event signalled: ports %d groups %d", *ports, *groups)
	}

	// The link returns: active again (4.5.47.4 steps 2 and 3), with the
	// announce from the virtual MAC (ADR 0037).
	api.calls = nil
	d.portLinkChanged("access0", true)
	if len(api.calls) < 1 || api.calls[0] != "srg srg-1 active=true" {
		t.Fatalf("activation calls %v", api.calls)
	}
	if st := onlyStatus(t, d); st.GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE {
		t.Fatalf("tracked group with its port back: %v", st)
	}
	if mac, err := d.injectSourceMAC("access0", "srg-1"); err != nil || mac.String() != "02:00:5e:00:01:01" {
		t.Fatalf("active group MAC %v %v", mac, err)
	}

	// A re-apply of the same entity while the port is down takes the
	// link's answer, not the request's absence of one.
	d.portLinkChanged("access0", false)
	api.calls = nil
	if err := d.ApplyEntity("srg", "srg-1", trackedEntity()); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
	if st := onlyStatus(t, d); st.GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_BACKUP {
		t.Fatalf("re-applied tracked group with its port down: %v", st)
	}
}

// RT-7 (TR-459 4.4.7, second paragraph): a member requested ACTIVE
// whose tagged port fails holds the group backup on its own, reported
// Down with the port named (6.9.18), the MAC and the responder off and
// the echo gate closed (the stack withdraws on the agent's callback);
// when the link returns and the CP still asks ACTIVE, it is active
// again. A member requested BACKUP is unmoved by its port.
func TestActiveMemberHoldsBackupWhileItsPortIsDown(t *testing.T) {
	d, api, _, groups := hostPortDriver(t)
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	d.portLinkChanged("access0", false)
	assertCalls(t, api.calls, []string{"srg srg-1 active=false"})
	st := onlyStatus(t, d)
	if st.GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_BACKUP || st.GetCondition() != upv1.SrgStatus_CONDITION_DOWN ||
		!strings.Contains(st.GetDetail(), "logical port access0 link down") {
		t.Fatalf("active member with its port down: %v", st)
	}
	if _, err := d.injectSourceMAC("access0", "srg-1"); err == nil {
		t.Fatal("a member whose port is down still lends the virtual MAC")
	}
	// The CP re-asserting ACTIVE meanwhile changes nothing: the link
	// decides until it returns.
	api.calls = nil
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
	// The CP demoting it (the promotion of the other member) is
	// recorded with no dataplane change and the Down clears: backup is
	// now what was asked.
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
	if st := onlyStatus(t, d); st.GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_BACKUP || st.GetCondition() != upv1.SrgStatus_CONDITION_UP {
		t.Fatalf("demoted member: %v", st)
	}
	before := *groups
	d.portLinkChanged("access0", true)
	assertCalls(t, api.calls, nil)
	if *groups != before {
		t.Fatal("a backup member's port returning signalled a group change")
	}

	// Requested ACTIVE again with the port up: active; the port fails
	// and returns with the request unchanged: backup, then active.
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	d.portLinkChanged("access0", false)
	api.calls = nil
	d.portLinkChanged("access0", true)
	assertCalls(t, api.calls, []string{"srg srg-1 active=true"})
	if st := onlyStatus(t, d); st.GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE || st.GetCondition() != upv1.SrgStatus_CONDITION_UP {
		t.Fatalf("active member with its port back: %v", st)
	}
}

// A group arriving while the port is already down is held backup from
// the start (an ACTIVE request) or determined backup (tracking,
// 4.5.47.3 step 6), and nothing is announced.
func TestGroupAppliedWithItsPortDown(t *testing.T) {
	d, api, _, _ := hostPortDriver(t)
	d.portLinkChanged("access0", false)
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		"srg srg-1 vmac=02:00:5e:00:01:01 members=[] add=true",
		"srg srg-1 gateway 10.1.1.1 add=true",
	})
	if st := onlyStatus(t, d); st.GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_BACKUP || st.GetCondition() != upv1.SrgStatus_CONDITION_DOWN {
		t.Fatalf("active request on a down port: %v", st)
	}
	if err := d.ApplyEntity("srg", "srg-1", trackedEntity()); err != nil {
		t.Fatal(err)
	}
	if st := onlyStatus(t, d); st.GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_BACKUP || st.GetCondition() != upv1.SrgStatus_CONDITION_UP {
		t.Fatalf("tracking on a down port: %v", st)
	}
}

// Rule 8a: a port with no link source cannot be tracked, and the
// refusal says so; an ACTIVE request on such a port is active as it
// always was, and no port status is reported for it.
func TestTrackingNeedsALinkSource(t *testing.T) {
	d, _ := newEntityDriver(t) // the static Parents stand-in
	err := d.ApplyEntity("srg", "srg-1", trackedEntity())
	if err == nil || !strings.Contains(err.Error(), "link source") {
		t.Fatalf("tracking a port without a link source: %v", err)
	}
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE)); err != nil {
		t.Fatal(err)
	}
	if st := onlyStatus(t, d); st.GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE {
		t.Fatalf("active on a port without a link source: %v", st)
	}
	if ps := d.PortStatuses(); len(ps) != 0 {
		t.Fatalf("port statuses without a source: %v", ps)
	}
}

// A transition the dataplane refuses leaves the group where it was,
// reported as an error with the reason, so the CP sees a member that
// could not follow its port rather than one that did.
func TestFollowFailureIsReported(t *testing.T) {
	d, api, _, groups := hostPortDriver(t)
	if err := d.ApplyEntity("srg", "srg-1", trackedEntity()); err != nil {
		t.Fatal(err)
	}
	api.failNext = "active=false"
	d.portLinkChanged("access0", false)
	st := onlyStatus(t, d)
	if st.GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE || st.GetCondition() != upv1.SrgStatus_CONDITION_ERROR {
		t.Fatalf("refused transition: %v", st)
	}
	if *groups != 2 {
		t.Fatalf("the error was not reported (%d group changes)", *groups)
	}
	// The next apply converges it.
	api.calls = nil
	if err := d.ApplyEntity("srg", "srg-1", trackedEntity()); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"srg srg-1 active=false"})
	if st := onlyStatus(t, d); st.GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_BACKUP || st.GetCondition() != upv1.SrgStatus_CONDITION_UP {
		t.Fatalf("converged after the refusal: %v", st)
	}

	// Without an API connection the event is logged and nothing moves.
	d.mu.Lock()
	d.client = nil
	d.mu.Unlock()
	d.portLinkChanged("access0", true)
	if st := onlyStatus(t, d); st.GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_BACKUP {
		t.Fatalf("moved without an api: %v", st)
	}
}

// An adopted group whose request the mirror has not re-applied yet is
// left alone by a link event; a port in no group changes nothing but
// the port status.
func TestLinkEventsLeaveUnrequestedGroupsAlone(t *testing.T) {
	d, api, ports, groups := hostPortDriver(t)
	d.putSrg(&srgState{id: "srg-adopted", ports: []string{"access0"}, active: true, condition: upv1.SrgStatus_CONDITION_UP})
	d.portLinkChanged("access0", false)
	assertCalls(t, api.calls, nil)
	if *ports != 1 || *groups != 0 {
		t.Fatalf("ports %d groups %d", *ports, *groups)
	}
	if st := onlyStatus(t, d); st.GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE {
		t.Fatalf("adopted group moved: %v", st)
	}
	d.portLinkChanged("core0", false)
	if ps := d.PortStatuses(); len(ps) != 2 || ps[1].GetPort() != "core0" || ps[1].GetLinkUp() {
		t.Fatalf("port statuses %v", ps)
	}
}

type fakeLinks struct {
	events chan kernelnet.LinkEvent
	// Set by the watch goroutine, read by the test's wait.
	closed atomic.Bool
}

func (f *fakeLinks) WatchLinks(ctx context.Context, fn func(kernelnet.LinkEvent)) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-f.events:
			fn(ev)
		}
	}
}

func (f *fakeLinks) Close() { f.closed.Store(true) }

// The watch maps kernel interface names to port names and ignores the
// rest; it is not opened without host ports, and a source that cannot
// be opened is logged, not fatal.
func TestWatchLinksMapsHostInterfacesToPorts(t *testing.T) {
	d, _, ports, _ := hostPortDriver(t)
	src := &fakeLinks{events: make(chan kernelnet.LinkEvent)}
	prev := openLinks
	openLinks = func() (linkSource, error) { return src, nil }
	defer func() { openLinks = prev }()
	ctx, cancel := context.WithCancel(context.Background())
	d.watchLinks(ctx)
	src.events <- kernelnet.LinkEvent{Name: "eth9", Up: false}
	src.events <- kernelnet.LinkEvent{Name: "eth1", Up: false}
	src.events <- kernelnet.LinkEvent{Name: "eth1", Up: false}
	cancel()
	waitFor(t, "the watch to close its source", func() bool { return src.closed.Load() })
	if *ports != 1 || d.PortStatuses()[0].GetLinkUp() {
		t.Fatalf("ports signalled %d, statuses %v", *ports, d.PortStatuses())
	}

	openLinks = func() (linkSource, error) { return nil, errors.New("no netlink here") }
	d.watchLinks(context.Background())
	parents := New(slog.Default(), Config{}, map[uint32]string{1: "access0"})
	parents.watchLinks(context.Background())
}

// A host port whose kernel link cannot be read fails the epoch, created
// or adopted: a group on a port with an unknown link is a state nobody
// decides (rule 8a), and a port with a kernel interface under it always
// has a readable link.
func TestHostPortWithoutAKernelLinkFailsTheEpoch(t *testing.T) {
	saved := hostInterfaceLink
	hostInterfaceLink = func(string) (bool, error) { return false, errors.New("no such interface") }
	defer func() { hostInterfaceLink = saved }()

	created := New(slog.Default(), Config{HostPorts: map[string]string{"eth1": "access0"}}, nil)
	if err := created.establishPorts(context.Background(), &fakeAPI{}); err == nil || !strings.Contains(err.Error(), "no such interface") {
		t.Fatalf("an unreadable kernel link must fail the created port, got %v", err)
	}

	adopted := adoptingDriver(map[string]string{"eth1": "access0"})
	api := stagedDataplane(t)
	adopted.mu.Lock()
	adopted.client = api
	adopted.mu.Unlock()
	if _, err := adopted.adopt(context.Background(), api); err == nil || !strings.Contains(err.Error(), "no such interface") {
		t.Fatalf("an unreadable kernel link must fail the adopted port, got %v", err)
	}
}

// The real link source opens on the agent's own namespace, which needs
// no privilege, as the lab's host ports are.
func TestRealLinkSourceOpens(t *testing.T) {
	src, err := openLinks()
	if err != nil {
		t.Fatal(err)
	}
	src.Close()
}
