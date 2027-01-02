// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package kernelnet

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

// The connectivity derivation (TR-459 6.7.5.4, RT-13): a table is
// connected while a dynamic-protocol route is present; kernel and
// static routes and the local table never count; the change is
// reported on the edges only.
func TestTrackerConnectedWhileADynamicRouteIsPresent(t *testing.T) {
	tr := NewTracker()
	ev := func(table uint32, dst string, proto int, add bool) RouteEvent {
		return RouteEvent{Table: table, Dst: dst, Priority: 20, Protocol: proto, Add: add}
	}
	if tr.Apply(ev(MainTable, "10.0.0.0/24", unix.RTPROT_KERNEL, true)) {
		t.Fatal("a kernel route changed connectivity")
	}
	if tr.Apply(ev(MainTable, "0.0.0.0/0", unix.RTPROT_STATIC, true)) {
		t.Fatal("a static route changed connectivity")
	}
	// The agent's own subscriber routes (ADR 0118) are the UP's
	// sessions, nothing learned from the core.
	if tr.Apply(ev(MainTable, "198.51.100.7/32", SubscriberRouteProtocol, true)) {
		t.Fatal("a subscriber route changed connectivity")
	}
	if tr.Apply(ev(unix.RT_TABLE_LOCAL, "10.0.0.1/32", unix.RTPROT_BGP, true)) {
		t.Fatal("the local table counted")
	}
	if tr.Connected(MainTable) {
		t.Fatal("connected with no dynamic route")
	}
	if !tr.Apply(ev(MainTable, "10.1.0.0/16", unix.RTPROT_BGP, true)) {
		t.Fatal("the first bgp route did not connect the table")
	}
	if !tr.Apply(ev(2, "10.2.0.0/16", unix.RTPROT_OSPF, true)) {
		t.Fatal("a vrf table connects on its own")
	}
	if tr.Apply(ev(MainTable, "10.3.0.0/16", unix.RTPROT_OSPF, true)) {
		t.Fatal("a second route reported a change")
	}
	// A replace (an add for a known key) and a listing replayed after
	// a resubscribe land on the same entry.
	if tr.Apply(ev(MainTable, "10.3.0.0/16", unix.RTPROT_OSPF, true)) {
		t.Fatal("a replayed add reported a change")
	}
	if tr.Apply(ev(MainTable, "10.1.0.0/16", unix.RTPROT_BGP, false)) {
		t.Fatal("one of two routes going reported a change")
	}
	// The remaining route replaced by a static one is no longer
	// dynamic evidence.
	if !tr.Apply(ev(MainTable, "10.3.0.0/16", unix.RTPROT_STATIC, true)) {
		t.Fatal("the last dynamic route replaced by a static did not isolate the table")
	}
	if tr.Connected(MainTable) || !tr.Connected(2) {
		t.Fatal("wrong connectivity after the withdraws")
	}
	if tr.Apply(ev(MainTable, "10.9.0.0/16", unix.RTPROT_BGP, false)) {
		t.Fatal("an unmatched withdraw changed connectivity")
	}
	tr.Reset()
	if tr.Connected(2) {
		t.Fatal("reset kept a route")
	}
}

// The handle on the test's own namespace: the VRF listing works
// unprivileged, device changes are refused by the kernel for a plain
// user and the refusal is reported, not hidden, and a missing
// namespace is an error at Open.
func TestHandleOnOwnNamespace(t *testing.T) {
	if _, err := Open("osvbng-no-such-netns"); err == nil || !strings.Contains(err.Error(), "osvbng-no-such-netns") {
		t.Fatalf("missing netns: %v", err)
	}
	k, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	if _, err := k.Vrfs(); err != nil {
		t.Fatal(err)
	}
	if err := k.DeleteVrf("osvbng-test-absent", 0); err != nil {
		t.Fatalf("deleting an absent vrf: %v", err)
	}
	if err := k.SetMaster("osvbng-test-absent", ""); err == nil {
		t.Fatal("an absent interface enslaved")
	}
	if err := k.SetMaster("lo", "osvbng-test-absent"); err == nil {
		t.Fatal("an absent vrf accepted as master")
	}
	if err := k.AddAddress("osvbng-test-absent", "10.9.9.9/32"); err == nil {
		t.Fatal("an address on an absent interface")
	}
	if err := k.AddAddress("lo", "not an address"); err == nil || !strings.Contains(err.Error(), "not an address") {
		t.Fatalf("a bad address: %v", err)
	}
	// lo holds 127.0.0.1/8 already: the replace is a no-op the kernel
	// accepts as root and refuses, by name, to a plain user.
	if err := k.AddAddress("lo", "127.0.0.1/8"); err != nil && !strings.Contains(err.Error(), "lo") {
		t.Fatalf("refusal without the name: %v", err)
	}
	// The read the mirror makes before it writes an address (osvbng
	// #473): lo's own prefix is listed, an absent interface is an
	// error naming it. No privilege is needed to list.
	have, err := k.Addresses("lo")
	if err != nil || !have["127.0.0.1/8"] {
		t.Fatalf("lo's addresses: %v %v", have, err)
	}
	if _, err := k.Addresses("osvbng-test-absent"); err == nil || !strings.Contains(err.Error(), "osvbng-test-absent") {
		t.Fatalf("the addresses of an absent interface: %v", err)
	}
	if err := k.SetMTU("osvbng-test-absent", 1500); err == nil {
		t.Fatal("an mtu on an absent interface")
	}
	if err := k.TakeFromStack("osvbng-test-absent"); err == nil || !strings.Contains(err.Error(), "osvbng-test-absent") {
		t.Fatalf("taking an absent interface: %v", err)
	}
	// The label table: writable as root with the mpls_router module
	// loaded, refused by the kernel to a plain user; the two agree, and
	// the write of the maximum is what the driver issues (ADR 0057
	// point 4).
	if err := k.SetMplsPlatformLabels(1048575); (err == nil) != k.MplsWritable() {
		t.Fatalf("platform_labels write %v while writable is %v", err, k.MplsWritable())
	}
	// lo at its own MTU is a no-op the kernel accepts as root and
	// refuses, by name, to a plain user.
	lo, err := net.InterfaceByName("lo")
	if err != nil {
		t.Fatal(err)
	}
	if err := k.SetMTU("lo", lo.MTU); err != nil && !strings.Contains(err.Error(), "lo") {
		t.Fatalf("refusal without the name: %v", err)
	}
	// lo holds the name of a non-vrf device.
	if err := k.EnsureVrf("lo", 1); err == nil || !strings.Contains(err.Error(), "holds the name") {
		t.Fatalf("a non-vrf device under the name: %v", err)
	}
	// Creating a device needs CAP_NET_ADMIN; as a plain user the kernel
	// refuses and the error names the device. As root (the lab image)
	// the device is created and removed again.
	if err := k.EnsureVrf("osvbng-test-vrf", 250); err != nil {
		if !strings.Contains(err.Error(), "osvbng-test-vrf") {
			t.Fatalf("refusal without the name: %v", err)
		}
		return
	}
	vrfs, err := k.Vrfs()
	if err != nil || vrfs["osvbng-test-vrf"] != 250 {
		t.Fatalf("created vrf not listed: %v %v", vrfs, err)
	}
	if err := k.EnsureVrf("osvbng-test-vrf", 251); err == nil || !strings.Contains(err.Error(), "exists with table 250") {
		t.Fatalf("a renumber was not refused: %v", err)
	}
	if err := k.EnsureVrf("osvbng-test-vrf", 250); err != nil {
		t.Fatalf("re-ensuring the same vrf: %v", err)
	}
	if err := k.SetMaster("lo", ""); err != nil {
		t.Fatalf("freeing an unenslaved interface: %v", err)
	}
	if err := k.DeleteVrf("osvbng-test-vrf", 250); err != nil {
		t.Fatal(err)
	}
	// A VRF whose id Linux cannot hold: its device is named for its
	// table, and listed under the id its alias carries.
	const long = "osvbng-test-vrf-of-a-long-name"
	if err := k.EnsureVrf(long, 251); err != nil {
		t.Fatal(err)
	}
	defer k.DeleteVrf(long, 251)
	vrfs, err = k.Vrfs()
	if err != nil || vrfs[long] != 251 {
		t.Fatalf("a vrf of a long id is not listed by it: %v %v", vrfs, err)
	}
	if _, byDevice := vrfs["_vrf251"]; byDevice {
		t.Fatalf("a vrf of a long id is listed by its device: %v", vrfs)
	}
	if err := k.EnsureVrf(long, 251); err != nil {
		t.Fatalf("re-ensuring the same vrf: %v", err)
	}
	if err := k.DeleteVrf(long, 251); err != nil {
		t.Fatal(err)
	}
	if vrfs, _ = k.Vrfs(); len(vrfs) != 0 && vrfs[long] != 0 {
		t.Fatalf("a deleted vrf is still listed: %v", vrfs)
	}
}

// A VRF's device carries its id where Linux can hold it, and otherwise
// a name of its table, which no operator's name can be: those start
// with a letter or a digit (osvbng #1097).
func TestVrfDevice(t *testing.T) {
	for _, tc := range []struct {
		id    string
		table uint32
		want  string
	}{
		{"internet", 7, "internet"},
		{"fifteen-bytes-x", 7, "fifteen-bytes-x"},
		{"sixteen-bytes-xy", 7, "_vrf7"},
		{"CUSTOMER-MPLS-MGMT-A", 1001, "_vrf1001"},
		{"CUSTOMER-MPLS-MGMT-B", 4294967295, "_vrf4294967295"},
	} {
		got := VrfDevice(tc.id, tc.table)
		if got != tc.want {
			t.Errorf("VrfDevice(%q, %d) = %q, want %q", tc.id, tc.table, got, tc.want)
		}
		if _, err := DeviceName(got); err != nil {
			t.Errorf("VrfDevice(%q, %d): %v", tc.id, tc.table, err)
		}
	}
}

// The route watch lists what the namespace holds first, keeps feeding
// changes, and resubscribes after the subscription ends.
func TestWatchRoutesListsExistingAndStopsWithContext(t *testing.T) {
	k, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	WatchRetry = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	resets := make(chan struct{}, 8)
	events := make(chan RouteEvent, 1024)
	done := make(chan struct{})
	go func() {
		k.WatchRoutes(ctx, func() { resets <- struct{}{} }, func(ev RouteEvent) {
			select {
			case events <- ev:
			default:
			}
		})
		close(done)
	}()
	select {
	case <-resets:
	case <-time.After(5 * time.Second):
		t.Fatal("the watch never started")
	}
	// Any box has a route; the local table's entries at least.
	select {
	case <-events:
	case <-time.After(5 * time.Second):
		t.Fatal("no existing route was listed")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the watch did not stop with the context")
	}
}

// The link watch lists what the namespace holds first (lo at least,
// running on any box), reads one link on demand and stops with the
// context.
func TestWatchLinksListsExistingAndStopsWithContext(t *testing.T) {
	k, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	up, err := k.LinkUp("lo")
	if err != nil || !up {
		t.Fatalf("lo link: up=%v err=%v", up, err)
	}
	if _, err := k.LinkUp("osvbng-no-such-link"); err == nil {
		t.Fatal("an absent link read")
	}
	WatchRetry = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan LinkEvent, 1024)
	done := make(chan struct{})
	go func() {
		k.WatchLinks(ctx, func(ev LinkEvent) {
			select {
			case events <- ev:
			default:
			}
		})
		close(done)
	}()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-events:
			if ev.Name == "lo" && ev.Up {
				goto stop
			}
		case <-deadline:
			t.Fatal("lo was not listed as up")
		}
	}
stop:
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the watch did not stop with the context")
	}
}

// A handle bound to a namespace enters it for the procfs sysctls
// netlink does not reach. Bound to the caller's own namespace by its
// handle, the answer is the plain handle's: as root the thread enters
// and leaves it, as a plain user setns is refused by name, which is the
// capability answer a pod without privilege gives.
// The agent's own procfs (ADR 0057 amendment of 2026-11-15): mounted
// once where it is allowed, skipped where it already is, and every
// refusal named. Pointed at directories the test owns, since /run is
// root's; the lab runs the mount itself.
func TestOwnProcfsMountedOnceOrRefused(t *testing.T) {
	saved := procDir
	defer func() { procDir = saved }()
	k, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()

	// A procfs already there (its "self" present) is not mounted
	// again; what it lacks is then the write's own refusal.
	procDir = t.TempDir()
	if err := os.WriteFile(procDir+"/self", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := k.SetMplsPlatformLabels(1048575); err == nil || !strings.Contains(err.Error(), "platform_labels") {
		t.Fatalf("write through a procfs without the sysctl: %v", err)
	}
	if k.MplsWritable() {
		t.Fatal("writable through a procfs without the sysctl")
	}

	// A directory that cannot be made: the refusal names procfs.
	procDir = t.TempDir() + "/file/proc"
	if err := os.WriteFile(filepath.Dir(procDir), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := k.SetMplsPlatformLabels(1048575); err == nil || !strings.Contains(err.Error(), "procfs") {
		t.Fatalf("mkdir under a file: %v", err)
	}

	// A fresh directory: the mount succeeds as root (and the sysctl is
	// then writable when mpls_router is loaded) or is refused by name
	// to a plain user; the write and the probe agree either way.
	procDir = t.TempDir() + "/proc"
	err = k.SetMplsPlatformLabels(1048575)
	if (err == nil) != k.MplsWritable() {
		t.Fatalf("write %v while writable is %v", err, k.MplsWritable())
	}
	if err != nil && !strings.Contains(err.Error(), "procfs") && !strings.Contains(err.Error(), "platform_labels") {
		t.Fatalf("refusal without a name: %v", err)
	}
	if err == nil {
		if err := unix.Unmount(procDir, 0); err != nil {
			t.Fatal(err)
		}
	}
}

func TestInNamespaceEntersOrRefuses(t *testing.T) {
	own, err := netns.Get()
	if err != nil {
		t.Fatal(err)
	}
	// A netlink handle in the own namespace needs no setns, which a
	// plain user may not do even into the namespace it is in.
	h, err := netlink.NewHandle()
	if err != nil {
		t.Fatal(err)
	}
	bound := &Handle{ns: own, h: h}
	defer bound.Close()
	plain, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	if bound.MplsWritable() != plain.MplsWritable() {
		t.Fatalf("bound %v, plain %v", bound.MplsWritable(), plain.MplsWritable())
	}
	if err := bound.inNamespace(func() error { return nil }); err != nil && !strings.Contains(err.Error(), "enter netns") {
		t.Fatalf("entering the own namespace: %v", err)
	}
}

// fakeStackLink records what takeFromStack asks of netlink and fails
// the call named in fail.
type fakeStackLink struct {
	addrs   []netlink.Addr
	fail    string
	failErr error
	calls   []string
	deleted []string
	qdisc   netlink.Qdisc
	filter  netlink.Filter
}

func (f *fakeStackLink) step(name string) error {
	f.calls = append(f.calls, name)
	if f.fail == name {
		if f.failErr != nil {
			return f.failErr
		}
		return unix.EPERM
	}
	return nil
}

func (f *fakeStackLink) LinkByName(string) (netlink.Link, error) {
	return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Index: 7}}, f.step("link")
}

func (f *fakeStackLink) LinkSetIP6AddrGenMode(_ netlink.Link, mode int) error {
	if mode != addrGenModeNone {
		return unix.EINVAL
	}
	return f.step("genmode")
}

func (f *fakeStackLink) AddrList(_ netlink.Link, family int) ([]netlink.Addr, error) {
	if family != netlink.FAMILY_V6 {
		return nil, unix.EINVAL
	}
	return f.addrs, f.step("list")
}

func (f *fakeStackLink) AddrDel(_ netlink.Link, a *netlink.Addr) error {
	f.deleted = append(f.deleted, a.IPNet.String())
	return f.step("del")
}

func (f *fakeStackLink) QdiscReplace(q netlink.Qdisc) error {
	f.qdisc = q
	return f.step("qdisc")
}

func (f *fakeStackLink) FilterReplace(fl netlink.Filter) error {
	f.filter = fl
	return f.step("filter")
}

// vbng #608, ADR 0052's amendment of 2026-12-06: the take turns IPv6
// address generation off, removes the link-local addresses and no
// other, and puts one drop-all filter on a clsact ingress hook of the
// interface, at a fixed priority and handle; a filter already there
// (EEXIST) is the drop in place; any other refusal names the interface
// and stops the steps after it.
func TestTakeFromStackSteps(t *testing.T) {
	addr := func(cidr string) netlink.Addr {
		a, err := netlink.ParseAddr(cidr)
		if err != nil {
			t.Fatal(err)
		}
		return *a
	}
	addrs := []netlink.Addr{addr("fe80::1/64"), addr("2001:db8::1/64"), addr("fe80::2/64")}

	f := &fakeStackLink{addrs: addrs}
	if err := takeFromStack(f, "eth9"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.calls, " "); got != "link genmode list del del qdisc filter" {
		t.Fatalf("steps: %s", got)
	}
	if got := strings.Join(f.deleted, " "); got != "fe80::1/64 fe80::2/64" {
		t.Fatalf("addresses removed: %s", got)
	}
	q, ok := f.qdisc.(*netlink.Clsact)
	if !ok || q.LinkIndex != 7 || q.Parent != netlink.HANDLE_CLSACT {
		t.Fatalf("qdisc: %#v", f.qdisc)
	}
	m, ok := f.filter.(*netlink.MatchAll)
	if !ok || m.LinkIndex != 7 || m.Parent != netlink.HANDLE_MIN_INGRESS || m.Priority != 1 || m.Handle != 1 || m.Protocol != unix.ETH_P_ALL {
		t.Fatalf("filter: %#v", f.filter)
	}
	act, ok := m.Actions[0].(*netlink.GenericAction)
	if len(m.Actions) != 1 || !ok || act.Action != netlink.TC_ACT_SHOT {
		t.Fatalf("filter action: %#v", m.Actions)
	}

	// The second take of an interface: the filter is there already.
	f = &fakeStackLink{fail: "filter", failErr: unix.EEXIST}
	if err := takeFromStack(f, "eth9"); err != nil {
		t.Fatalf("an existing drop filter refused the take: %v", err)
	}

	for step, after := range map[string]string{
		"link":    "link",
		"genmode": "link genmode",
		"list":    "link genmode list",
		"del":     "link genmode list del",
		"qdisc":   "link genmode list del del qdisc",
		"filter":  "link genmode list del del qdisc filter",
	} {
		f := &fakeStackLink{addrs: addrs, fail: step}
		err := takeFromStack(f, "eth9")
		if err == nil || !strings.Contains(err.Error(), "eth9") || !errors.Is(err, unix.EPERM) {
			t.Fatalf("a refused %s: %v", step, err)
		}
		if got := strings.Join(f.calls, " "); got != after {
			t.Fatalf("a refused %s went on: %s", step, got)
		}
	}
}

// osvbng #677: a kernel interface taken as a port has generic receive
// offload turned off and, when the device has it on, large receive
// offload, the device's other flags written back as they were. A
// feature the device cannot change is not a failure; any other
// refusal names the interface.
func TestReceiveOffloadsOff(t *testing.T) {
	saved := ethtool
	defer func() { ethtool = saved }()
	var calls []string
	flags := uint32(lroFlag | 0x5)
	fail := map[uint32]error{}
	ethtool = func(ifname string, v *ethtoolValue) error {
		calls = append(calls, fmt.Sprintf("%s %#x %#x", ifname, v.cmd, v.data))
		if err := fail[v.cmd]; err != nil {
			return err
		}
		if v.cmd == unix.ETHTOOL_GFLAGS {
			v.data = flags
		}
		return nil
	}
	if err := receiveOffloadsOff("eth9"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		fmt.Sprintf("eth9 %#x 0x0", unix.ETHTOOL_SGRO),
		fmt.Sprintf("eth9 %#x 0x0", unix.ETHTOOL_GFLAGS),
		fmt.Sprintf("eth9 %#x 0x5", unix.ETHTOOL_SFLAGS),
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls %q, want %q", calls, want)
	}
	// LRO already off: nothing is written.
	calls, flags = nil, 0x5
	if err := receiveOffloadsOff("eth9"); err != nil || len(calls) != 2 {
		t.Fatalf("calls %q: %v", calls, err)
	}
	// A device with no such feature, or one it cannot change.
	flags = lroFlag
	for _, cmd := range []uint32{unix.ETHTOOL_SGRO, unix.ETHTOOL_GFLAGS, unix.ETHTOOL_SFLAGS} {
		for _, errno := range []error{unix.EOPNOTSUPP, unix.EINVAL} {
			fail = map[uint32]error{cmd: errno}
			if err := receiveOffloadsOff("eth9"); err != nil {
				t.Errorf("command %#x answering %v failed the port: %v", cmd, errno, err)
			}
		}
		fail = map[uint32]error{cmd: unix.EPERM}
		if err := receiveOffloadsOff("eth9"); err == nil || !strings.Contains(err.Error(), "interface eth9") {
			t.Errorf("command %#x refused: %v", cmd, err)
		}
	}
	// The real call against an interface that is not there.
	ethtool = saved
	if err := receiveOffloadsOff("osvbng-test-absent"); err == nil || !strings.Contains(err.Error(), "osvbng-test-absent") {
		t.Fatalf("a missing interface: %v", err)
	}
}
