// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"testing"

	"go.fd.io/govpp/api"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/lcp"
	"github.com/veesix-networks/osvbng/internal/kernelnet"
)

// LcpPairAdd refuses a sub-interface whose parent holds no pair, made
// here or found by adoption, as linux-cp does (VPP 26.06
// lcp_interface.c lcp_itf_pair_create; vbng #637).
func (f *fakeAPI) LcpPairAdd(_ context.Context, swIfIndex uint32, name string) error {
	if err := f.record("lcp_pair_add %d %s", swIfIndex, name); err != nil {
		return err
	}
	if parent, sub := f.subOf[swIfIndex]; sub && !f.paired[parent] &&
		!slices.ContainsFunc(f.pairs, func(p lcpPair) bool { return p.phy == parent }) {
		return fmt.Errorf("lcp_itf_pair_add_del_v3: sub-interface without an LCP on the parent")
	}
	if f.paired == nil {
		f.paired = map[uint32]bool{}
	}
	f.paired[swIfIndex] = true
	return nil
}

func (f *fakeAPI) LcpPairDel(_ context.Context, swIfIndex uint32) error {
	if err := f.record("lcp_pair_del %d", swIfIndex); err != nil {
		return err
	}
	delete(f.paired, swIfIndex)
	return nil
}

func (f *fakeAPI) LcpPairDump(context.Context) ([]lcpPair, error) {
	return f.pairs, f.dump("lcp_pairs")
}

func (f *fakeAPI) LcpKernelResync(context.Context) error {
	return f.record("lcp_kernel_resync")
}

func (f *fakeAPI) MplsTableAdd(context.Context) error {
	return f.record("mpls_table add")
}

func (f *fakeAPI) MplsTableDump(context.Context) ([]uint32, error) {
	return f.mplsTables, f.dump("mpls_tables")
}

func (f *fakeAPI) SetMplsEnable(_ context.Context, swIfIndex uint32, enable bool) error {
	return f.record("mpls_enable %d %v", swIfIndex, enable)
}

func (f *fakeAPI) MplsInterfaceDump(context.Context) ([]uint32, error) {
	return f.mplsIfs, f.dump("mpls_interfaces")
}

// fakeKernel is the dataplane namespace as the mirror sees it: VRF
// devices by name with their table, and what each tap is enslaved to.
type fakeKernel struct {
	calls    []string
	vrfs     map[string]uint32
	held     map[string]map[string]bool // the addresses each tap already holds
	failNext string
	failVrfs bool
	failAddr bool // the tap's addresses cannot be listed
	noMpls   bool // the label table cannot be sized here

	holding, devices, deleted         []string
	failHold, failDevices, failDelete bool
	macs                              map[string]net.HardwareAddr
	left                              map[string][]string // a device's addresses from its earlier life
	addrsGone                         []string
	failAddrDel                       bool
	// failHeld: the addresses a device holds cannot be listed, where
	// the ones configured on it can.
	failHeld bool
}

func (k *fakeKernel) record(format string, args ...any) error {
	call := fmt.Sprintf(format, args...)
	k.calls = append(k.calls, call)
	if k.failNext != "" && strings.Contains(call, k.failNext) {
		k.failNext = ""
		return fmt.Errorf("injected failure at %s", call)
	}
	return nil
}

// The VRF devices are kept by VRF id, as the kernel lists them
// (kernelnet Vrfs); a call is recorded with the device it names.
func (k *fakeKernel) EnsureVrf(id string, table uint32) error {
	if err := k.record("vrf %s table %d", kernelnet.VrfDevice(id, table), table); err != nil {
		return err
	}
	k.vrfs[id] = table
	return nil
}

func (k *fakeKernel) DeleteVrf(id string, table uint32) error {
	delete(k.vrfs, id)
	return k.record("vrf del %s", kernelnet.VrfDevice(id, table))
}

func (k *fakeKernel) SetMaster(ifname, vrf string) error {
	return k.record("master %s %q", ifname, vrf)
}

func (k *fakeKernel) Addresses(ifname string) (map[string]bool, error) {
	if k.failAddr || k.failHeld {
		return nil, fmt.Errorf("injected failure at addresses %s", ifname)
	}
	out := map[string]bool{}
	for a := range k.held[ifname] {
		out[a] = true
	}
	return out, nil
}

// ConfiguredAddresses is what a device that outlived the dataplane
// holds from its earlier life; removals are kept apart from calls,
// which the older cases read whole.
func (k *fakeKernel) ConfiguredAddresses(ifname string) ([]string, error) {
	if k.failAddr {
		return nil, fmt.Errorf("injected failure at addresses %s", ifname)
	}
	return slices.Clone(k.left[ifname]), nil
}

func (k *fakeKernel) DeleteAddress(ifname, cidr string) error {
	if k.failAddrDel {
		return fmt.Errorf("injected failure at address delete %s %s", ifname, cidr)
	}
	k.addrsGone = append(k.addrsGone, ifname+" "+cidr)
	return nil
}

func (k *fakeKernel) AddAddress(ifname, cidr string) error {
	return k.record("addr %s %s", ifname, cidr)
}

func (k *fakeKernel) SetMplsPlatformLabels(n uint32) error {
	return k.record("platform_labels %d", n)
}

func (k *fakeKernel) MplsWritable() bool { return !k.noMpls }

// The devices that outlive a dataplane are kept apart from calls, which
// the older cases read whole: the taps a queue is held on (open until
// closed), the devices the namespace holds and the ones removed.
type heldQueue struct {
	k    *fakeKernel
	name string
}

func (q heldQueue) Close() error {
	q.k.holding = slices.DeleteFunc(q.k.holding, func(n string) bool { return n == q.name })
	return nil
}

func (k *fakeKernel) HoldTap(name string) (io.Closer, error) {
	if k.failHold {
		return nil, fmt.Errorf("injected failure at hold %s", name)
	}
	k.holding = append(k.holding, name)
	return heldQueue{k, name}, nil
}

func (k *fakeKernel) LinkMAC(name string) (net.HardwareAddr, bool, error) {
	mac, ok := k.macs[name]
	return mac, ok, nil
}

func (k *fakeKernel) MirrorDevices() ([]string, error) {
	if k.failDevices {
		return nil, fmt.Errorf("injected failure at devices")
	}
	return slices.Clone(k.devices), nil
}

func (k *fakeKernel) DeleteLink(name string) error {
	k.deleted = append(k.deleted, name)
	k.devices = slices.DeleteFunc(k.devices, func(n string) bool { return n == name })
	if k.failDelete {
		return fmt.Errorf("injected failure at delete %s", name)
	}
	return nil
}

func (k *fakeKernel) Vrfs() (map[string]uint32, error) {
	if k.failVrfs {
		return nil, fmt.Errorf("injected failure at vrfs")
	}
	out := map[string]uint32{}
	for n, t := range k.vrfs {
		out[n] = t
	}
	return out, nil
}

// mirrorDriver is an entity driver with the mirror configured and the
// kernel faked.
func mirrorDriver(t *testing.T) (*Driver, *fakeAPI, *fakeKernel) {
	t.Helper()
	d, api := newEntityDriver(t)
	k := &fakeKernel{vrfs: map[string]uint32{}}
	d.cfg.Netns = "dataplane"
	d.kernel = k
	return d, api, k
}

func mirroredUplink(id, vrf string) *upv1.Entity {
	e := uplinkCI(id, "access0", 0, "10.100.1.1/24")
	e.GetCoreInterface().VrfId = vrf
	e.GetCoreInterface().GetUplink().KernelMirror = true
	return e
}

// RT-13's carrier and ADR 0038 point 7: a CoreInterface with the
// mirror flag gets a linux-cp pair named for its id after its table
// and before its addresses and admin state (lcp-sync copies only what
// changes on a paired interface), and the tap joins the VRF device
// that the Vrf entity made with the VPP table's own number. A
// re-assert changes nothing; dropping the flag removes the pair;
// deleting the VRF removes its device.
func TestKernelMirrorPairsAndVrfDevices(t *testing.T) {
	d, api, k := mirrorDriver(t)
	if err := d.ApplyEntity("vrf", "internet", &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "internet"}}}); err != nil {
		t.Fatal(err)
	}
	if k.vrfs["internet"] != 1 {
		t.Fatalf("vrf device not made with the vpp table: %v", k.vrfs)
	}
	api.calls, k.calls = nil, nil
	if err := d.ApplyEntity("core_interface", "core0", mirroredUplink("core0", "internet")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		"set_table 1 ip6=false table=1",
		"set_table 1 ip6=true table=1",
		"lcp_pair_add 1 core0",
		"addr 1 10.100.1.1/24 add=true",
		"set_flags 1 up=true",
	})
	assertCalls(t, k.calls, []string{`master core0 "internet"`})

	api.calls, k.calls = nil, nil
	if err := d.ApplyEntity("core_interface", "core0", mirroredUplink("core0", "internet")); err != nil {
		t.Fatal(err)
	}
	if len(api.calls)+len(k.calls) != 0 {
		t.Fatalf("re-assert reprogrammed: %q %q", api.calls, k.calls)
	}

	// The same interface leaves the VRF: the tap is freed.
	if err := d.ApplyEntity("core_interface", "core0", mirroredUplink("core0", "")); err != nil {
		t.Fatal(err)
	}
	if k.calls[len(k.calls)-1] != `master core0 ""` {
		t.Fatalf("tap not freed from the vrf: %q", k.calls)
	}

	api.calls = nil
	plain := uplinkCI("core0", "access0", 0, "10.100.1.1/24")
	if err := d.ApplyEntity("core_interface", "core0", plain); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"lcp_pair_del 1"})

	// The mirror turned on for the live uplink: the pair is the one VPP
	// call and the tap is given the address in the kernel, so VPP never
	// loses it (ADR 0047; it was a remove and a re-add in VPP).
	api.calls, k.calls = nil, nil
	if err := d.ApplyEntity("core_interface", "core0", mirroredUplink("core0", "")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"lcp_pair_add 1 core0"})
	assertCalls(t, k.calls, []string{`master core0 ""`, "addr core0 10.100.1.1/24"})

	// The kernel refusing the address is the interface's error.
	plainAgain := uplinkCI("core0", "access0", 0, "10.100.1.1/24")
	if err := d.ApplyEntity("core_interface", "core0", plainAgain); err != nil {
		t.Fatal(err)
	}
	// So is the kernel not saying what the tap holds: no address is
	// written on a guess, since a replace of one it holds stops the
	// punted path to it (vbng #473, ADR 0047).
	k.failAddr, k.calls = true, nil
	if err := d.ApplyEntity("core_interface", "core0", mirroredUplink("core0", "")); err == nil || !strings.Contains(err.Error(), "core_interface core0: injected failure at addresses core0") {
		t.Fatalf("the tap's addresses unreadable: %v", err)
	}
	assertCalls(t, filterCalls(k.calls, "addr"), nil)
	k.failAddr = false
	k.failNext = "addr core0"
	if err := d.ApplyEntity("core_interface", "core0", mirroredUplink("core0", "")); err == nil || !strings.Contains(err.Error(), "core_interface core0") {
		t.Fatalf("kernel address refused: %v", err)
	}
	// The next apply gives the tap its address; the pair stands.
	api.calls, k.calls = nil, nil
	if err := d.ApplyEntity("core_interface", "core0", mirroredUplink("core0", "")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
	assertCalls(t, k.calls, []string{"addr core0 10.100.1.1/24"})

	// A deleted interface takes its pair with it, first.
	api.calls = nil
	if err := d.DeleteEntity("core_interface", "core0"); err != nil {
		t.Fatal(err)
	}
	if len(api.calls) == 0 || api.calls[0] != "lcp_pair_del 1" {
		t.Fatalf("pair not deleted first: %q", api.calls)
	}
	if err := d.DeleteEntity("vrf", "internet"); err != nil {
		t.Fatal(err)
	}
	if _, ok := k.vrfs["internet"]; ok {
		t.Fatal("vrf device left behind")
	}
}

// A loopback mirrored in the default instance: the tap is enslaved to
// no VRF, and the loopback flag is the uplink flag's twin.
func TestKernelMirrorLoopback(t *testing.T) {
	d, api, k := mirrorDriver(t)
	lo := loopbackCI("", "10.255.0.1/32")
	lo.GetCoreInterface().GetLoopback().KernelMirror = true
	if err := d.ApplyEntity("core_interface", "ci-lo0", lo); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		"create_loopback -> 101",
		"tag 101 osvbng:core_interface:ci-lo0",
		// Up before its pair: linux-cp copies the state onto the
		// device, which may be one that outlived the last dataplane.
		"set_flags 101 up=true",
		"lcp_pair_add 101 ci-lo0",
		"addr 101 10.255.0.1/32 add=true",
	})
	assertCalls(t, k.calls, []string{`master ci-lo0 ""`})
}

// Every way the mirror refuses or fails reaches the CP as an entity
// error naming the interface, and a failed pair on a created interface
// rolls the interface back.
func TestKernelMirrorFailures(t *testing.T) {
	d, api, k := mirrorDriver(t)
	long := mirroredUplink("core-interface-0", "")
	if err := d.ApplyEntity("core_interface", "core-interface-0", long); err == nil || !strings.Contains(err.Error(), "kernel device") {
		t.Fatalf("an id too long for a device name: %v", err)
	}

	api.failNext = "lcp_pair_add"
	lo := loopbackCI("", "10.255.0.1/32")
	lo.GetCoreInterface().GetLoopback().KernelMirror = true
	if err := d.ApplyEntity("core_interface", "ci-lo0", lo); err == nil {
		t.Fatal("a refused pair was accepted")
	}
	if _, ok := d.circuits.coreIfByID("ci-lo0"); ok {
		t.Fatal("the loopback stayed after its pair failed")
	}

	k.failNext = "master"
	if err := d.ApplyEntity("core_interface", "ci-lo0", lo); err == nil {
		t.Fatal("a refused enslave was accepted")
	}

	// A VRF that cannot name a device, and a kernel that refuses it.
	if err := d.ApplyEntity("vrf", "a:b", &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "a:b"}}}); err == nil {
		t.Fatal("an unnameable vrf device was accepted")
	}
	k.failNext = "vrf internet"
	if err := d.ApplyEntity("vrf", "internet", &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "internet"}}}); err == nil {
		t.Fatal("a refused vrf device was accepted")
	}
	// Re-asserted, the table exists and the device is made.
	if err := d.ApplyEntity("vrf", "internet", &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "internet"}}}); err != nil {
		t.Fatal(err)
	}
	k.failNext = "vrf del"
	if err := d.DeleteEntity("vrf", "internet"); err == nil {
		t.Fatal("a refused device delete was accepted")
	}

	// The pair delete failing on the way out.
	m := mirroredUplink("core0", "")
	if err := d.ApplyEntity("core_interface", "core0", m); err != nil {
		t.Fatal(err)
	}
	api.failNext = "lcp_pair_del"
	if err := d.DeleteEntity("core_interface", "core0"); err == nil {
		t.Fatal("a refused pair delete was accepted")
	}
	api.failNext = "lcp_pair_del"
	if err := d.ApplyEntity("core_interface", "core0", uplinkCI("core0", "access0", 0, "10.100.1.1/24")); err == nil {
		t.Fatal("a refused pair delete on a reconcile was accepted")
	}

	// The mirror turned on for an addressed uplink, the address
	// removal refused.
	if err := d.ApplyEntity("core_interface", "core1", uplinkCI("core1", "access0", 0, "10.100.9.1/24")); err != nil {
		t.Fatal(err)
	}
	api.failNext = "10.100.9.1/24 add=false"
	if err := d.ApplyEntity("core_interface", "core1", mirroredUplink("core1", "")); err == nil {
		t.Fatal("a refused address removal was accepted")
	}
}

// The namespace is opened once, on the first use.
// Every way the MPLS enable fails reaches the CP as the interface's
// error: the namespace that cannot be opened (no mpls advertised
// either), VPP refusing the enable, and the disable at teardown.
func TestMplsFailures(t *testing.T) {
	d, _ := newEntityDriver(t)
	d.cfg.Netns = "dataplane"
	prev := openKernel
	openKernel = func(string) (kernel, error) { return nil, fmt.Errorf("no such namespace") }
	t.Cleanup(func() { openKernel = prev })
	ci := mirroredUplink("core0", "")
	ci.GetCoreInterface().MplsEnabled = true
	if err := d.ApplyEntity("core_interface", "core0", ci); err == nil || !strings.Contains(err.Error(), "no such namespace") {
		t.Fatalf("an unopenable namespace: %v", err)
	}
	if d.Capabilities().GetMpls() {
		t.Fatal("mpls advertised with no namespace to hold the label table")
	}

	d2, api2, k := mirrorDriver(t)
	api2.failNext = "mpls_enable"
	if err := d2.ApplyEntity("core_interface", "core0", ci); err == nil || !strings.Contains(err.Error(), "core_interface core0") {
		t.Fatalf("VPP refusing the enable: %v", err)
	}
	if !d2.mplsLabelsSet || !d2.mplsTableSet || len(filterCalls(k.calls, "platform")) != 1 {
		t.Fatalf("the label table is sized and the VPP table made before the enable: %q", k.calls)
	}
	if err := d2.ApplyEntity("core_interface", "core0", ci); err != nil {
		t.Fatal(err)
	}
	api2.failNext = "mpls_enable 1 false"
	if err := d2.DeleteEntity("core_interface", "core0"); err == nil || !strings.Contains(err.Error(), "core_interface core0") {
		t.Fatalf("VPP refusing the disable at teardown: %v", err)
	}
}

func TestKernelOpenedOnce(t *testing.T) {
	d, _ := newEntityDriver(t)
	d.cfg.Netns = "dataplane"
	opens := 0
	k := &fakeKernel{vrfs: map[string]uint32{}}
	prev := openKernel
	openKernel = func(string) (kernel, error) { opens++; return k, nil }
	t.Cleanup(func() { openKernel = prev })
	for _, id := range []string{"a", "b"} {
		if err := d.ApplyEntity("vrf", id, &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: id}}}); err != nil {
			t.Fatal(err)
		}
	}
	if opens != 1 || len(k.vrfs) != 2 {
		t.Fatalf("opens=%d vrfs=%v", opens, k.vrfs)
	}
}

// Without the namespace the VRF is VPP's alone, and a namespace that
// does not exist is reported, not hidden.
// A VRF whose id Linux cannot hold as a device name keeps the id in
// VPP and everywhere else, and its kernel device is named for its
// table: what the tap is enslaved to and what is removed with the VRF
// (kernelnet.VrfDevice, osvbng #1097). A device that outlived VPP is
// found again by the id, so the VRF keeps its table and its device.
func TestAVrfOfALongNameHasADeviceNamedForItsTable(t *testing.T) {
	const long = "CUSTOMER-MPLS-MGMT-A"
	d, _, k := mirrorDriver(t)
	if err := d.ApplyEntity("vrf", long, &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: long}}}); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, k.calls, []string{"vrf _vrf1 table 1"})
	if tbl, ok := d.circuits.vrfTable(long); !ok || tbl != 1 {
		t.Fatalf("the vrf is not known by its id: %d %v", tbl, ok)
	}
	k.calls = nil
	if err := d.ApplyEntity("core_interface", "core0", mirroredUplink("core0", long)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, k.calls, []string{`master core0 "_vrf1"`})
	if err := d.ApplyEntity("core_interface", "core0", mirroredUplink("core0", "")); err != nil {
		t.Fatal(err)
	}
	k.calls = nil
	if err := d.DeleteEntity("vrf", long); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, k.calls, []string{"vrf del _vrf1"})

	r := newCircuitRegistry()
	r.preferTables(map[string]uint32{long: 9})
	if n, _ := r.allocVrf(long); n != 9 {
		t.Fatalf("the vrf got table %d, its device has 9", n)
	}
}

func TestKernelVrfOnlyWithTheNamespace(t *testing.T) {
	d, _ := newEntityDriver(t)
	if err := d.ApplyEntity("vrf", "internet", &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "internet"}}}); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteEntity("vrf", "internet"); err != nil {
		t.Fatal(err)
	}
	d.cfg.Netns = "osvbng-no-such-netns"
	if err := d.ApplyEntity("vrf", "internet", &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "internet"}}}); err == nil {
		t.Fatal("a missing namespace was not reported")
	}
	if err := d.DeleteEntity("vrf", "internet"); err == nil {
		t.Fatal("a missing namespace was not reported on delete")
	}
}

// Table numbering keeps the kernel's tables apart (ADR 0038 point 7,
// research option 14): a VRF device that outlived VPP keeps its table
// in the new VPP, no VRF ever takes a number another VRF device holds,
// and the kernel's reserved tables are skipped.
func TestVrfTablesFollowTheKernel(t *testing.T) {
	r := newCircuitRegistry()
	r.preferTables(map[string]uint32{"internet": 7, "voice": 3})
	if t7, _ := r.allocVrf("internet"); t7 != 7 {
		t.Fatalf("internet got %d, its device has 7", t7)
	}
	if n, _ := r.allocVrf("mgmt"); n != 8 {
		t.Fatalf("a new vrf got %d, want the first free above the devices", n)
	}
	// voice's table was taken meanwhile (a stale device); it is moved.
	r.vrfs["other"] = 3
	if n, _ := r.allocVrf("voice"); n == 3 {
		t.Fatal("a taken table was handed out twice")
	}
	r.nextTable = 252
	if n, _ := r.allocVrf("a"); n != 252 {
		t.Fatalf("got %d", n)
	}
	if n, _ := r.allocVrf("b"); n != 256 {
		t.Fatalf("got %d, the kernel's tables must be skipped", n)
	}
}

// Adoption with the mirror: the kernel's VRF tables are preferred, the
// pairs are claimed onto the interfaces they mirror, and linux-cp's own
// taps are not counted as foreign objects.
func TestAdoptClaimsMirrors(t *testing.T) {
	k := &fakeKernel{vrfs: map[string]uint32{"internet": 5}}
	api := &fakeAPI{
		ifs: []ifDetail{
			{Index: 1, Name: "host-eth1"},
			{Index: 2, Name: "loop0", Tag: "osvbng:core_interface:lo0"},
			{Index: 3, Name: "tap0"},
		},
		pairs: []lcpPair{{phy: 2, host: 3, name: "lo0"}},
	}
	d := New(slog.Default(), Config{HostPorts: map[string]string{"eth1": "access0"}, Netns: "dataplane"}, nil)
	d.kernel = k
	rep, err := d.adopt(context.Background(), api)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Mirrors != 1 || rep.Unknown != 0 || rep.CoreIfs != 1 {
		t.Fatalf("adoption report %+v", rep)
	}
	c, _ := d.circuits.coreIfByID("lo0")
	if c.Mirror != "lo0" || c.MirrorEnslaved {
		t.Fatalf("adopted pair %+v", c)
	}
	if n, _ := d.circuits.allocVrf("internet"); n != 5 {
		t.Fatalf("internet got table %d after adoption, its device has 5", n)
	}

	// Each read failing fails the attach.
	for _, fail := range []func(){
		func() { k.failVrfs = true },
		func() { api.failDump = "lcp_pairs" },
	} {
		k.failVrfs, api.failDump = false, ""
		fail()
		if _, err := d.adopt(context.Background(), api); err == nil {
			t.Fatal("a failed mirror read did not fail the adoption")
		}
	}
	k.failVrfs, api.failDump = false, ""
	d.cfg.Netns, d.kernel = "osvbng-no-such-netns", nil
	if _, err := d.adopt(context.Background(), api); err == nil {
		t.Fatal("a missing namespace did not fail the adoption")
	}
}

// The linux-cp calls over a scripted connection: each refusal names the
// message, and the pair dump follows the plugin's paging until the
// cursor says done.
func TestGovppClientLcp(t *testing.T) {
	ctx := context.Background()
	c := newGovppClient(&fakeConn{invokeErr: errVPP})
	if err := c.LcpPairAdd(ctx, 2, "core0"); err == nil || !strings.Contains(err.Error(), "lcp_itf_pair_add_del_v3") {
		t.Fatalf("add: %v", err)
	}
	if err := c.LcpPairDel(ctx, 2); err == nil || !strings.Contains(err.Error(), "lcp_itf_pair_add_del_v3") {
		t.Fatalf("del: %v", err)
	}
	ok := newGovppClient(&fakeConn{})
	if err := ok.LcpPairAdd(ctx, 2, "core0"); err != nil {
		t.Fatal(err)
	}
	if err := ok.LcpPairDel(ctx, 2); err != nil {
		t.Fatal(err)
	}

	// VPP's paging (REPLY_AND_DETAILS_MACRO_END): EAGAIN with the
	// cursor to go on from, then a clean reply; an empty pool is a
	// clean reply with cursor 0.
	pages := &fakeConn{streams: []fakeStream{
		{msgs: []api.Message{&lcp.LcpItfPairDetails{PhySwIfIndex: 2, HostSwIfIndex: 3, HostIfName: "core0\x00"},
			&lcp.LcpItfPairGetReply{Retval: int32(api.EAGAIN), Cursor: 1}}},
		{msgs: []api.Message{&lcp.LcpItfPairDetails{PhySwIfIndex: 4, HostSwIfIndex: 5, HostIfName: "lo0"},
			&lcp.LcpItfPairGetReply{Cursor: ^uint32(0)}}},
	}}
	pairs, err := newGovppClient(pages).LcpPairDump(ctx)
	if err != nil || len(pairs) != 2 || pairs[0] != (lcpPair{2, 3, "core0"}) || pairs[1].name != "lo0" {
		t.Fatalf("dump = %+v, %v", pairs, err)
	}
	empty := &fakeConn{stream: fakeStream{msgs: []api.Message{&lcp.LcpItfPairGetReply{}}}}
	if pairs, err := newGovppClient(empty).LcpPairDump(ctx); err != nil || len(pairs) != 0 {
		t.Fatalf("empty dump = %+v, %v", pairs, err)
	}
	refusing := &fakeConn{stream: fakeStream{msgs: []api.Message{&lcp.LcpItfPairGetReply{Retval: -1}}}}
	if _, err := newGovppClient(refusing).LcpPairDump(ctx); err == nil {
		t.Fatal("a refused dump was accepted")
	}
	if _, err := newGovppClient(&fakeConn{streamErr: errVPP}).LcpPairDump(ctx); err == nil {
		t.Fatal("a refused stream was accepted")
	}
	if _, err := newGovppClient(&fakeConn{stream: fakeStream{recvErr: errVPP}}).LcpPairDump(ctx); err == nil {
		t.Fatal("a broken stream was accepted")
	}
}

// linux-cp is loaded, with its namespace and lcp-sync, only when the
// driver has a namespace.
func TestStartupConfLoadsLinuxCpWithANamespace(t *testing.T) {
	lc := defaultLaunchConfig()
	if conf := renderStartupConf(lc, settingsOf(nil), "/dev/shm/x", "/run/x"); strings.Contains(conf, "linux") {
		t.Fatalf("linux-cp loaded without a namespace:\n%s", conf)
	}
	lc.Netns = "dataplane"
	conf := renderStartupConf(lc, settingsOf(nil), "/dev/shm/x", "/run/x")
	for _, want := range []string{"plugin tap_plugin.so { enable }", "plugin linux_cp_plugin.so { enable }", "plugin linux_nl_plugin.so { enable }",
		"linux-cp {\n  default netns dataplane\n  lcp-sync\n  persistent-taps\n  skip-route-protocol 230\n}"} {
		if !strings.Contains(conf, want) {
			t.Fatalf("missing %q:\n%s", want, conf)
		}
	}
}

// ADR 0057 points 4 and 5: mpls_enabled is one enable call per change,
// the label table sized once per life before the first enable, the
// disable on clear and on teardown before the pair goes.
func TestCoreInterfaceMplsEnabled(t *testing.T) {
	d, api, k := mirrorDriver(t)
	ci := mirroredUplink("core0", "")
	ci.GetCoreInterface().MplsEnabled = true
	if err := d.ApplyEntity("core_interface", "core0", ci); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, filterCalls(api.calls, "lcp_pair", "mpls"), []string{"lcp_pair_add 1 core0", "mpls_table add", "mpls_enable 1 true"})
	assertCalls(t, filterCalls(k.calls, "platform"), []string{"platform_labels 1048575"})

	// A re-assert makes no call; a second mpls interface sizes nothing
	// and creates no table.
	api.calls, k.calls = nil, nil
	if err := d.ApplyEntity("core_interface", "core0", ci); err != nil {
		t.Fatal(err)
	}
	if len(api.calls)+len(k.calls) != 0 {
		t.Fatalf("re-assert reprogrammed: %q %q", api.calls, k.calls)
	}
	lo := loopbackCI("", "10.254.0.1/32")
	lo.GetCoreInterface().GetLoopback().KernelMirror = true
	lo.GetCoreInterface().MplsEnabled = true
	if err := d.ApplyEntity("core_interface", "ci-lo0", lo); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, filterCalls(api.calls, "mpls"), []string{"mpls_enable 101 true"})
	assertCalls(t, filterCalls(k.calls, "platform"), nil)

	// The flag cleared is one disable.
	api.calls = nil
	ci.GetCoreInterface().MplsEnabled = false
	if err := d.ApplyEntity("core_interface", "core0", ci); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, filterCalls(api.calls, "mpls"), []string{"mpls_enable 1 false"})

	// Teardown disables before the pair is deleted.
	api.calls = nil
	if err := d.DeleteEntity("core_interface", "ci-lo0"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, filterCalls(api.calls, "mpls", "lcp_pair"), []string{"mpls_enable 101 false", "lcp_pair_del 101"})
}

// The kernel refusing the label table (a read-only /proc/sys) refuses the
// interface by name, and nothing is enabled in VPP; the next apply tries
// again. A namespace that cannot take the write advertises no mpls.
func TestMplsRefusedWhenNotWritable(t *testing.T) {
	d, api, k := mirrorDriver(t)
	ci := mirroredUplink("core0", "")
	ci.GetCoreInterface().MplsEnabled = true
	k.failNext = "platform_labels"
	err := d.ApplyEntity("core_interface", "core0", ci)
	if err == nil || !strings.Contains(err.Error(), "core_interface core0: mpls") {
		t.Fatalf("label table refused: %v", err)
	}
	assertCalls(t, filterCalls(api.calls, "mpls"), nil)
	// VPP refusing the table is the interface's error too, and the
	// enable never follows it.
	api.failNext = "mpls_table"
	if err := d.ApplyEntity("core_interface", "core0", ci); err == nil || !strings.Contains(err.Error(), "core_interface core0") {
		t.Fatalf("mpls table refused: %v", err)
	}
	assertCalls(t, filterCalls(api.calls, "mpls_enable"), nil)
	api.calls = nil
	if err := d.ApplyEntity("core_interface", "core0", ci); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, filterCalls(api.calls, "mpls"), []string{"mpls_table add", "mpls_enable 1 true"})

	if !d.Capabilities().GetMpls() {
		t.Fatal("a writable label table advertises mpls")
	}
	k.noMpls = true
	if d.Capabilities().GetMpls() {
		t.Fatal("an unwritable label table advertises mpls")
	}
	d2, _ := newEntityDriver(t)
	if d2.Capabilities().GetMpls() {
		t.Fatal("no namespace advertises mpls")
	}
}

// Adoption reads the flag from VPP: a re-asserted mpls_enabled on an
// adopted interface makes no call at all, in VPP or in the kernel (a
// namespace that holds a VPP with MPLS on had its label table sized by
// the life that enabled it; the namespace outlives both).
func TestAdoptClaimsMplsInterfaces(t *testing.T) {
	k := &fakeKernel{vrfs: map[string]uint32{}}
	api := &fakeAPI{
		ifs: []ifDetail{
			{Index: 1, Name: "host-eth1"},
			{Index: 2, Name: "loop0", Tag: "osvbng:core_interface:lo0", AdminUp: true},
			{Index: 3, Name: "tap0"},
		},
		pairs:      []lcpPair{{phy: 2, host: 3, name: "lo0"}},
		mplsTables: []uint32{0},
		mplsIfs:    []uint32{2},
	}
	d := New(slog.Default(), Config{HostPorts: map[string]string{"eth1": "access0"}, Netns: "dataplane"}, nil)
	d.kernel = k
	d.mu.Lock()
	d.client = api
	d.mu.Unlock()
	if _, err := d.adopt(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	c, _ := d.circuits.coreIfByID("lo0")
	if !c.Mpls {
		t.Fatalf("adopted interface without its mpls flag: %+v", c)
	}
	api.calls = nil
	lo := loopbackCI("")
	lo.GetCoreInterface().Id = "lo0"
	lo.GetCoreInterface().GetLoopback().KernelMirror = true
	lo.GetCoreInterface().MplsEnabled = true
	if err := d.ApplyEntity("core_interface", "lo0", lo); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, filterCalls(api.calls, "mpls"), nil)
	assertCalls(t, filterCalls(k.calls, "platform"), nil)

	for _, dump := range []string{"mpls_interfaces", "mpls_tables"} {
		api.failDump = dump
		if _, err := d.adopt(context.Background(), api); err == nil {
			t.Fatalf("a failed %s dump must fail the attach", dump)
		}
	}
}

// An adopted pair's tap holds the addresses its earlier life gave it,
// and the mirror writes only one it lacks: a replace of a held address
// is a netlink add linux-nl applies to the VPP interface again, which
// stopped the punted path to the loopback for five seconds on the lab
// and expired the core iBGP session's hold timer on every agent
// restart (2026-11-24, vbng #473).
func TestAdoptedMirrorKeepsItsAddresses(t *testing.T) {
	// VPP holds both addresses from the earlier life; the tap got only
	// the first (the second arrived while linux-cp was not syncing).
	k := &fakeKernel{vrfs: map[string]uint32{}, held: map[string]map[string]bool{"lo0": {"10.254.0.1/32": true}}}
	api := &fakeAPI{
		ifs: []ifDetail{
			{Index: 1, Name: "host-eth1"},
			{Index: 2, Name: "loop0", Tag: "osvbng:core_interface:lo0", AdminUp: true},
			{Index: 3, Name: "tap0"},
		},
		addrs: map[uint32][]string{2: {"10.254.0.1/32", "10.254.0.9/32"}},
		pairs: []lcpPair{{phy: 2, host: 3, name: "lo0"}},
	}
	d := New(slog.Default(), Config{HostPorts: map[string]string{"eth1": "access0"}, Netns: "dataplane"}, nil)
	d.kernel = k
	d.mu.Lock()
	d.client = api
	d.mu.Unlock()
	if _, err := d.adopt(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	lo := loopbackCI("", "10.254.0.1/32", "10.254.0.9/32")
	lo.GetCoreInterface().Id = "lo0"
	lo.GetCoreInterface().GetLoopback().KernelMirror = true
	if err := d.ApplyEntity("core_interface", "lo0", lo); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, filterCalls(k.calls, "addr"), []string{"addr lo0 10.254.0.9/32"})
	// The re-assert of the same entity writes nothing more.
	k.calls = nil
	if err := d.ApplyEntity("core_interface", "lo0", lo); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, filterCalls(k.calls, "addr"), nil)
}

func mirroredVlan(id, port string, vlan uint32, addrs ...string) *upv1.Entity {
	e := uplinkCI(id, port, vlan, addrs...)
	e.GetCoreInterface().GetUplink().KernelMirror = true
	return e
}

// parentDriver is a mirror driver whose one port is role at index idx,
// named as the static stand-in names it.
func parentDriver(t *testing.T, role string, idx uint32) (*Driver, *fakeAPI) {
	t.Helper()
	d := New(slog.Default(), Config{Netns: "dataplane"}, map[uint32]string{idx: role})
	api := &fakeAPI{}
	d.mu.Lock()
	d.client = api
	d.mu.Unlock()
	d.kernel = &fakeKernel{vrfs: map[string]uint32{}}
	if err := d.establishPorts(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	return d, api
}

// vbng #637 (Brandon, 2026-12-07): linux-cp pairs a vlan only under a
// paired port, so the first mirrored vlan uplink on a port no untagged
// uplink rides pairs the port under its role name before its own pair.
// A second shares it, a re-assert makes no call, and the port's pair
// goes after the last one's own and before its sub-interface; the next
// vlan uplink pairs the port again.
func TestVlanUplinkPairsItsPortAsTheParent(t *testing.T) {
	d, api, k := mirrorDriver(t)
	mustApply(t, d, "core_interface", "ci-core-1", mirroredVlan("ci-core-1", "access0", 10, "192.0.2.1/30"))
	assertCalls(t, filterCalls(api.calls, "create_subif", "lcp_pair", "addr", "set_flags"), []string{
		"create_subif parent=1 sub=40960 flags=18 10/0 -> 101",
		"set_flags 101 up=true",
		"lcp_pair_add 1 access0",
		"lcp_pair_add 101 ci-core-1",
		"addr 101 192.0.2.1/30 add=true",
	})
	if !d.circuits.parentHeld("access0") {
		t.Fatal("the port's pair is not held")
	}

	api.calls, k.calls = nil, nil
	mustApply(t, d, "core_interface", "ci-core-1", mirroredVlan("ci-core-1", "access0", 10, "192.0.2.1/30"))
	if len(api.calls)+len(k.calls) != 0 {
		t.Fatalf("re-assert reprogrammed: %q %q", api.calls, k.calls)
	}

	mustApply(t, d, "core_interface", "ci-core-2", mirroredVlan("ci-core-2", "access0", 20))
	assertCalls(t, filterCalls(api.calls, "lcp_pair"), []string{"lcp_pair_add 102 ci-core-2"})

	api.calls = nil
	if err := d.DeleteEntity("core_interface", "ci-core-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, filterCalls(api.calls, "lcp_pair", "delete_subif"), []string{"lcp_pair_del 101", "delete_subif 101"})
	if !d.circuits.parentHeld("access0") {
		t.Fatal("the port's pair went with a vlan uplink still under it")
	}

	api.calls = nil
	if err := d.DeleteEntity("core_interface", "ci-core-2"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, filterCalls(api.calls, "lcp_pair", "delete_subif"), []string{"lcp_pair_del 102", "lcp_pair_del 1", "delete_subif 102"})
	if d.circuits.parentHeld("access0") {
		t.Fatal("the port's pair is still held")
	}

	api.calls = nil
	mustApply(t, d, "core_interface", "ci-core-3", mirroredVlan("ci-core-3", "access0", 30))
	assertCalls(t, filterCalls(api.calls, "lcp_pair"), []string{"lcp_pair_add 1 access0", "lcp_pair_add 103 ci-core-3"})
}

// A port with an untagged uplink keeps today's naming: the uplink's pair
// is the vlans' parent and the driver makes none of its own. That pair
// cannot go from under the vlans' (linux-cp would delete the tap their
// devices sit on), so deleting the untagged uplink or clearing its
// mirror is refused by name with nothing undone, and goes once the vlan
// uplink has.
func TestUntaggedUplinkPairIsTheVlansParent(t *testing.T) {
	d, api, _ := mirrorDriver(t)
	mustApply(t, d, "core_interface", "core0", mirroredUplink("core0", ""))
	api.calls = nil
	mustApply(t, d, "core_interface", "ci-core-1", mirroredVlan("ci-core-1", "access0", 10))
	assertCalls(t, filterCalls(api.calls, "lcp_pair"), []string{"lcp_pair_add 101 ci-core-1"})
	if d.circuits.parentHeld("access0") {
		t.Fatal("a port an untagged uplink pairs was paired again")
	}

	api.calls = nil
	mustFail(t, d.DeleteEntity("core_interface", "core0"),
		`core_interface core0: its kernel mirror is the parent of the mirrors of the vlan uplinks on port "access0" (ci-core-1)`)
	mustFail(t, d.ApplyEntity("core_interface", "core0", uplinkCI("core0", "access0", 0, "10.100.1.1/24")), "(ci-core-1)")
	assertCalls(t, api.calls, nil)

	if err := d.DeleteEntity("core_interface", "ci-core-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, filterCalls(api.calls, "lcp_pair"), []string{"lcp_pair_del 101"})
	api.calls = nil
	if err := d.DeleteEntity("core_interface", "core0"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, filterCalls(api.calls, "lcp_pair"), []string{"lcp_pair_del 1"})
}

// What the decision refuses is refused by name before anything is made:
// a role name that cannot name the port's pair, and a mirrored vlan
// uplink beside an untagged one that holds no mirror. A vlan uplink
// turning its mirror on is refused the same, in place.
func TestParentPairRefusals(t *testing.T) {
	d, api := parentDriver(t, "uplink-port-zero", 1)
	mustFail(t, d.ApplyEntity("core_interface", "ci-core-1", mirroredVlan("ci-core-1", "uplink-port-zero", 10)),
		`core_interface ci-core-1: kernel_mirror: port "uplink-port-zero" is paired under its role name as the vlan's parent: "uplink-port-zero" cannot name a kernel device`)
	assertCalls(t, api.calls, nil)
	mustApply(t, d, "core_interface", "ci-core-1", uplinkCI("ci-core-1", "uplink-port-zero", 10))
	api.calls = nil
	mustFail(t, d.ApplyEntity("core_interface", "ci-core-1", mirroredVlan("ci-core-1", "uplink-port-zero", 10)), "cannot name a kernel device")
	assertCalls(t, filterCalls(api.calls, "lcp_pair", "delete_subif"), nil)

	d2, api2, _ := mirrorDriver(t)
	mustApply(t, d2, "core_interface", "core0", uplinkCI("core0", "access0", 0, "10.100.1.1/24"))
	api2.calls = nil
	mustFail(t, d2.ApplyEntity("core_interface", "ci-core-1", mirroredVlan("ci-core-1", "access0", 10)),
		`core_interface ci-core-1: the untagged uplink core0 on port "access0" holds no kernel mirror`)
	assertCalls(t, api2.calls, nil)
}

// An untagged uplink added to a port paired for its vlan uplinks is
// refused by name, mirrored or not, with no call (Brandon, 2026-12-07).
// One whose id is the role name takes the pair over with no call, the
// pair its own mirror would make; it is then the vlans' parent like any
// untagged uplink's, and the vlan uplink's delete leaves it.
func TestLaterUntaggedUplinkOnAPairedPort(t *testing.T) {
	d, api, _ := mirrorDriver(t)
	mustApply(t, d, "core_interface", "ci-core-1", mirroredVlan("ci-core-1", "access0", 10))
	api.calls = nil
	const refused = `port "access0" is paired under its own name as the parent of its vlan uplinks' mirrors`
	mustFail(t, d.ApplyEntity("core_interface", "core0", mirroredUplink("core0", "")), refused)
	mustFail(t, d.ApplyEntity("core_interface", "core0", uplinkCI("core0", "access0", 0, "10.100.1.1/24")), refused)
	mustFail(t, d.ApplyEntity("core_interface", "access0", uplinkCI("access0", "access0", 0, "10.100.1.1/24")), refused)
	assertCalls(t, api.calls, nil)

	mustApply(t, d, "core_interface", "access0", mirroredUplink("access0", ""))
	assertCalls(t, filterCalls(api.calls, "lcp_pair"), nil)
	if c, _ := d.circuits.coreIfByID("access0"); c.Mirror != "access0" || d.circuits.parentHeld("access0") {
		t.Fatalf("the pair was not taken over: %+v held=%v", c, d.circuits.parentHeld("access0"))
	}
	api.calls = nil
	if err := d.DeleteEntity("core_interface", "ci-core-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, filterCalls(api.calls, "lcp_pair"), []string{"lcp_pair_del 101"})
}

// The port's pair failing either way is the uplink's error: a refused
// add rolls the sub-interface back and holds nothing, the uplink's own
// pair refused after the port's takes the port's with it, and a refused
// removal keeps the sub-interface for the next delete, which takes the
// port's pair then the sub-interface.
func TestParentPairFailures(t *testing.T) {
	d, api := parentDriver(t, "core0", 7)
	api.failNext = "lcp_pair_add 7"
	mustFail(t, d.ApplyEntity("core_interface", "ci-core-1", mirroredVlan("ci-core-1", "core0", 10)), `port "core0"'s pair`)
	assertCalls(t, filterCalls(api.calls, "lcp_pair", "delete_subif"), []string{"lcp_pair_add 7 core0", "delete_subif 101"})
	if d.circuits.parentHeld("core0") {
		t.Fatal("a refused pair is held")
	}

	api.calls = nil
	api.failNext = "lcp_pair_add 102"
	mustFail(t, d.ApplyEntity("core_interface", "ci-core-1", mirroredVlan("ci-core-1", "core0", 10)), "core_interface ci-core-1")
	assertCalls(t, filterCalls(api.calls, "lcp_pair", "delete_subif"), []string{
		"lcp_pair_add 7 core0", "lcp_pair_add 102 ci-core-1", "lcp_pair_del 7", "delete_subif 102"})

	mustApply(t, d, "core_interface", "ci-core-1", mirroredVlan("ci-core-1", "core0", 10))
	api.calls = nil
	api.failNext = "lcp_pair_del 7"
	mustFail(t, d.DeleteEntity("core_interface", "ci-core-1"), `core_interface ci-core-1: port "core0"'s pair`)
	assertCalls(t, filterCalls(api.calls, "lcp_pair", "delete_subif"), []string{"lcp_pair_del 103", "lcp_pair_del 7"})
	api.calls = nil
	if err := d.DeleteEntity("core_interface", "ci-core-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, filterCalls(api.calls, "lcp_pair", "delete_subif"), []string{"lcp_pair_del 7", "delete_subif 103"})
	if d.circuits.parentHeld("core0") {
		t.Fatal("the port's pair is still held")
	}
}

// After an agent restart under a running VPP the port's pair under its
// role name is held again with no call (ADR 0022): the vlan uplink's
// re-assert makes no VPP call, a second one only its own pair, and the
// last one's delete takes the port's. linux-cp's taps are not foreign
// objects.
func TestAdoptClaimsAHeldParentPair(t *testing.T) {
	api := &fakeAPI{
		ifs: []ifDetail{
			{Index: 1, Name: "host-eth1", AdminUp: true, MTU: 1500},
			{Index: 2, Name: "host-eth1.10", Sup: 1, Tag: "osvbng:core_interface:ci-core-1", AdminUp: true, MTU: 1500,
				SubID: 10 << 12, NTags: 1, Outer: 10},
			{Index: 3, Name: "tap4096"},
			{Index: 4, Name: "tap4096.10", Sup: 3},
		},
		addrs: map[uint32][]string{2: {"192.0.2.1/30"}},
		pairs: []lcpPair{{phy: 1, host: 3, name: "core0"}, {phy: 2, host: 4, name: "ci-core-1"}},
	}
	d := New(slog.Default(), Config{HostPorts: map[string]string{"eth1": "core0"}, Netns: "dataplane"}, nil)
	d.kernel = &fakeKernel{vrfs: map[string]uint32{}}
	d.mu.Lock()
	d.client = api
	d.mu.Unlock()
	rep, err := d.adopt(context.Background(), api)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Mirrors != 2 || rep.Unknown != 0 || rep.CoreIfs != 1 || !d.circuits.parentHeld("core0") {
		t.Fatalf("adoption report %+v, held %v", rep, d.circuits.parentHeld("core0"))
	}

	api.calls = nil
	mustApply(t, d, "core_interface", "ci-core-1", mirroredVlan("ci-core-1", "core0", 10, "192.0.2.1/30"))
	assertCalls(t, api.calls, nil)
	mustApply(t, d, "core_interface", "ci-core-2", mirroredVlan("ci-core-2", "core0", 20))
	assertCalls(t, filterCalls(api.calls, "lcp_pair"), []string{"lcp_pair_add 101 ci-core-2"})

	for _, id := range []string{"ci-core-2", "ci-core-1"} {
		if err := d.DeleteEntity("core_interface", id); err != nil {
			t.Fatal(err)
		}
	}
	assertCalls(t, filterCalls(api.calls, "lcp_pair"), []string{"lcp_pair_add 101 ci-core-2", "lcp_pair_del 101", "lcp_pair_del 2", "lcp_pair_del 1"})
}

// Adoption cannot tell a held pair from the pair of an untagged uplink
// whose id is the role name: the uplink's re-assert takes it over with
// no call, where one of any other id is refused.
func TestAdoptedPairUnderTheRoleNameTakenByItsUplink(t *testing.T) {
	api := &fakeAPI{
		ifs: []ifDetail{
			{Index: 1, Name: "host-eth1", AdminUp: true, MTU: 1500},
			{Index: 3, Name: "tap4096"},
		},
		addrs: map[uint32][]string{1: {"10.100.1.1/24"}},
		pairs: []lcpPair{{phy: 1, host: 3, name: "core0"}},
	}
	k := &fakeKernel{vrfs: map[string]uint32{}, held: map[string]map[string]bool{"core0": {"10.100.1.1/24": true}}}
	d := New(slog.Default(), Config{HostPorts: map[string]string{"eth1": "core0"}, Netns: "dataplane"}, nil)
	d.kernel = k
	d.mu.Lock()
	d.client = api
	d.mu.Unlock()
	if _, err := d.adopt(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	mustFail(t, d.ApplyEntity("core_interface", "ci-core-0", mirroredVlan("ci-core-0", "core0", 0, "10.100.1.1/24")), "takes no untagged uplink")
	mustApply(t, d, "core_interface", "core0", mirroredVlan("core0", "core0", 0, "10.100.1.1/24"))
	assertCalls(t, api.calls, nil)
	assertCalls(t, filterCalls(k.calls, "addr"), nil)
	if c, _ := d.circuits.coreIfByID("core0"); c.Mirror != "core0" || d.circuits.parentHeld("core0") {
		t.Fatalf("the pair was not taken over: %+v", c)
	}
}

// An adopted untagged uplink deleted and added again in the same agent
// life starts from what VPP holds after the delete, not from what
// adoption saw: the re-add makes the pair, the MPLS enable, the address
// and the punt a fresh uplink makes, all but the table binding, which
// the port kept. It claimed the removed pair, addresses and punts, and
// a live tap's enslave was refused until the next epoch.
func TestAdoptedUntaggedUplinkReaddedInTheSameLife(t *testing.T) {
	punts, err := puntSet([]upv1.PuntProtocol{upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4})
	if err != nil {
		t.Fatal(err)
	}
	var dhcp uint8
	for p := range punts {
		dhcp = p
	}
	api := &fakeAPI{
		ifs: []ifDetail{
			{Index: 1, Name: "host-eth1", AdminUp: true, MTU: 1500},
			{Index: 3, Name: "tap4096"},
		},
		tables:     []tableDetail{{ID: 7, Name: "osvbng:vrf:internet"}, {ID: 7, IP6: true, Name: "osvbng:vrf:internet"}},
		ifTables:   map[uint32]uint32{1: 7},
		addrs:      map[uint32][]string{1: {"10.100.1.1/24"}},
		punts:      map[uint32][]uint8{1: {dhcp}},
		pairs:      []lcpPair{{phy: 1, host: 3, name: "core0"}},
		mplsTables: []uint32{0},
		mplsIfs:    []uint32{1},
	}
	k := &fakeKernel{vrfs: map[string]uint32{"internet": 7}, held: map[string]map[string]bool{"core0": {"10.100.1.1/24": true}}}
	d := New(slog.Default(), Config{HostPorts: map[string]string{"eth1": "access0"}, Netns: "dataplane"}, nil)
	d.kernel = k
	d.mu.Lock()
	d.client = api
	d.mu.Unlock()
	if _, err := d.adopt(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	uplink := mirroredUplink("core0", "internet")
	uplink.GetCoreInterface().MplsEnabled = true
	uplink.GetCoreInterface().PuntProtocols = []upv1.PuntProtocol{upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4}
	mustApply(t, d, "vrf", "internet", &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "internet"}}})
	api.calls = nil
	mustApply(t, d, "core_interface", "core0", uplink)
	assertCalls(t, api.calls, nil)

	if err := d.DeleteEntity("core_interface", "core0"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		fmt.Sprintf("punt 1 proto=%d enable=false", dhcp),
		"mpls_enable 1 false",
		"lcp_pair_del 1",
		"addr 1 del_all",
		// The port is handed back in the default table (osvbng #1080).
		"set_table 1 ip6=false table=0",
		"set_table 1 ip6=true table=0",
	})

	api.calls, k.calls = nil, nil
	delete(k.held, "core0") // the pair took its tap with it
	mustApply(t, d, "core_interface", "core0", uplink)
	assertCalls(t, api.calls, []string{
		"set_table 1 ip6=false table=7",
		"set_table 1 ip6=true table=7",
		"lcp_pair_add 1 core0",
		"mpls_enable 1 true",
		"addr 1 10.100.1.1/24 add=true",
		fmt.Sprintf("punt 1 proto=%d enable=true", dhcp),
	})
	assertCalls(t, filterCalls(k.calls, "master", "addr"), []string{`master core0 "internet"`})
}
