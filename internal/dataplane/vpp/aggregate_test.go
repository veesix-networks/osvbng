// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

func (f *fakeAPI) CreateBond(_ context.Context, s aggSettings, mac net.HardwareAddr) (uint32, error) {
	f.nextIdx++
	idx := 100 + f.nextIdx
	if err := f.record("bond %s mac=%s -> %d", s, mac, idx); err != nil {
		return 0, err
	}
	return idx, nil
}

func (f *fakeAPI) AddBondMember(_ context.Context, bondIdx, member uint32, passive, longTimeout bool) error {
	return f.record("bond_add %d member=%d passive=%v long=%v", bondIdx, member, passive, longTimeout)
}

func (f *fakeAPI) DumpBondMembers(_ context.Context, bondIdx uint32) (map[string]uint32, error) {
	return f.bondMembers[bondIdx], f.dump("bond_members")
}

func (f *fakeAPI) DumpLACP(context.Context) ([]lacpMember, error) {
	return f.lacp, f.dump("lacp")
}

func aggPortEntity(name string, a *upv1.PortAggregation) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_DataplanePort{DataplanePort: &upv1.DataplanePort{Id: name, Name: name, Mtu: 1500, Aggregation: a}}}
}

// hostAggDriver is a driver whose node binds eth1 and eth2 to access0
// and eth3 alone to core0, established in a new dataplane life.
func hostAggDriver(t *testing.T) (*Driver, *fakeAPI) {
	t.Helper()
	ports, aggs, err := parseHostPorts("eth1+eth2:access0;eth3:core0")
	if err != nil {
		t.Fatal(err)
	}
	d := New(slog.Default(), Config{HostPorts: ports, Aggregates: aggs}, nil)
	api := &fakeAPI{}
	d.client = api
	if _, err := d.adopt(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	return d, api
}

var both = uint8(lacpCollecting | lacpDistributing)

// AGG-1, AGG-3: the node's binding names the members. Several
// interfaces or devices for one role are its aggregate's members in
// the binding's order, named by the role and their position, and are
// ports of nothing else; a device or an interface bound twice, an
// empty member, and an aggregate of vdevs are refused; a member whose
// resource gives no single device leaves the whole role unbound, never
// an aggregate of the rest.
func TestAggregateBindings(t *testing.T) {
	ports, aggs, err := parseHostPorts("eth1+eth2:access0;eth3:core0")
	if err != nil || len(ports) != 1 || ports["eth3"] != "core0" || len(aggs) != 1 {
		t.Fatalf("ports %v aggregates %v: %v", ports, aggs, err)
	}
	want := aggregate{Role: "access0", Members: []aggMember{{Name: "access0-m0", HostIf: "eth1"}, {Name: "access0-m1", HostIf: "eth2"}}}
	if aggs[0].Role != want.Role || !slices.Equal(aggs[0].Members, want.Members) || aggs[0].DPDK {
		t.Fatalf("aggregate %+v", aggs[0])
	}
	for spec, why := range map[string]string{
		"eth1+eth1:access0":            `interface "eth1" is bound twice`,
		"eth1+eth2:access0;eth2:core0": `interface "eth2" is bound twice`,
		"eth1+:access0":                "want host-if+host-if:port-name",
	} {
		if _, _, err := parseHostPorts(spec); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: %v, want %q", spec, err, why)
		}
	}
	if _, err := parseDPDKVdevs("eth1+eth2:access0"); err == nil || !strings.Contains(err.Error(), "several vdevs for one port are not supported") {
		t.Fatalf("an aggregate of vdevs: %v", err)
	}

	t.Setenv("PCIDEVICE_VEESIX_NET_CORE0", "0000:3b:00.1")
	dpdk, unbound, err := parseDPDKPorts("access0:0000:3B:00.0+veesix.net/core0;core0:0000:5e:00.0;access1:0000:5e:00.1+veesix.net/none")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range dpdk {
		got = append(got, p.Role+"@"+p.PCI+"/"+p.Of)
	}
	if !slices.Equal(got, []string{"access0-m0@0000:3b:00.0/access0", "access0-m1@0000:3b:00.1/access0", "core0@0000:5e:00.0/"}) {
		t.Fatalf("dpdk ports %v", got)
	}
	if !strings.Contains(unbound["access1"], "gave this pod 0 devices") {
		t.Fatalf("a role with a member that resolves to nothing: %v", unbound)
	}
	da := dpdkAggregates(dpdk)
	if len(da) != 1 || da[0].Role != "access0" || !da[0].DPDK || !slices.Equal(da[0].Members, []aggMember{{Name: "access0-m0"}, {Name: "access0-m1"}}) {
		t.Fatalf("dpdk aggregates %+v", da)
	}
	if _, _, err := parseDPDKPorts("access0:0000:3b:00.0+"); err == nil {
		t.Fatal("an empty member parsed")
	}
	// The members are rendered under their own names, as ports are.
	var b strings.Builder
	renderDPDK(&b, dpdk, launchSettings{Workers: 2}, "p", nil)
	for _, line := range []string{"dev 0000:3b:00.0 { name access0-m0 num-rx-queues 2 }", "dev 0000:3b:00.1 { name access0-m1 num-rx-queues 2 }"} {
		if !strings.Contains(b.String(), line) {
			t.Fatalf("startup.conf lacks %q:\n%s", line, b.String())
		}
	}

	for settings, why := range map[string]string{
		"host-ports=eth1+eth2:access0;eth3:access0":                                                                       `port "access0" is bound twice`,
		"launch=true,hugepage-size=2M,hugepages=1G,dpdk-ports=access0:0000:3b:00.0+0000:3b:00.0":                          "device 0000:3b:00.0 is bound twice",
		"launch=true,hugepage-size=2M,hugepages=1G,host-ports=eth1+eth2:core0,dpdk-ports=core0:0000:3b:00.0+0000:3b:00.1": `port "core0" is bound twice`,
	} {
		if _, err := open(t, settings); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: %v, want %q", settings, err, why)
		}
	}
}

// AGG-2, AGG-3, AGG-4, AGG-6: in a new dataplane life the members are
// created under their names and brought up, the bond is made with what
// the life was launched with and the first member's MAC, named by the
// role, and its index is the role's port; the single-device port
// beside it is untouched. The port's link is down until a member is in
// the aggregate.
func TestAggregateMadeInANewLife(t *testing.T) {
	d, api := hostAggDriver(t)
	// eth3's port first (101), then eth1 (102), eth2 (103), the bond (104).
	var got []string
	for _, c := range api.calls {
		if !strings.HasPrefix(c, "host_if eth3") {
			got = append(got, c)
		}
	}
	assertCalls(t, got, []string{
		"host_if eth1 -> 102", "rename 102 access0-m0",
		"host_if eth2 -> 103", "rename 103 access0-m1",
		"bond LACP/L34/FAST/ACTIVE mac=" + testKernelMAC.String() + " -> 104", "rename 104 access0",
		"set_flags 102 up=true", "bond_add 104 member=102 passive=false long=false",
		"set_flags 103 up=true", "bond_add 104 member=103 passive=false long=false",
	})
	if idx, ok := d.circuits.PortIndex("access0"); !ok || idx != 104 {
		t.Fatalf("access0 = %d %v", idx, ok)
	}
	if idx, ok := d.circuits.PortIndex("core0"); !ok || idx != 101 {
		t.Fatalf("core0 = %d %v", idx, ok)
	}
	if _, ok := d.circuits.PortIndex("access0-m0"); ok {
		t.Fatal("a member is a port of its own")
	}
	if down := d.portsDown([]string{"access0"}); len(down) != 1 {
		t.Fatalf("an aggregate with no member agreed is up: %v", d.links)
	}

	// A life launched with other settings makes the bond with them.
	d.launchMu.Lock()
	d.launched = &launchSettings{Aggregations: "access0=LACP/L2/SLOW/PASSIVE"}
	d.launchMu.Unlock()
	d.circuits.reset()
	api.calls = nil
	if _, err := d.adopt(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(api.calls, ";")
	if !strings.Contains(joined, "bond LACP/L2/SLOW/PASSIVE") || !strings.Contains(joined, "passive=true long=true") {
		t.Fatalf("calls = %q", api.calls)
	}

	// A step that fails fails the epoch, naming the port.
	for _, step := range []string{"host_if eth1", "rename 1", "bond LACP", "set_flags", "bond_add"} {
		d.circuits.reset()
		api = &fakeAPI{failNext: step}
		if _, err := d.adopt(context.Background(), api); err == nil || !strings.Contains(err.Error(), "port access0") {
			t.Errorf("a failing %q: %v", step, err)
		}
	}
	d.circuits.reset()
	if _, err := d.adopt(context.Background(), &fakeAPI{failDump: "interfaces", failDumpSkip: 1}); err == nil || !strings.Contains(err.Error(), "aggregates") {
		t.Fatalf("the second interface dump failing: %v", err)
	}
	saved := hostInterfaceLink
	defer func() { hostInterfaceLink = saved }()
	hostInterfaceLink = func(string) (bool, error) { return false, fmt.Errorf("no such interface") }
	d2 := New(slog.Default(), Config{Aggregates: d.cfg.Aggregates}, nil)
	if _, err := d2.adopt(context.Background(), &fakeAPI{}); err == nil || !strings.Contains(err.Error(), "port access0 member 0 (eth1)") {
		t.Fatalf("a member with no kernel link: %v", err)
	}
	hostInterfaceLink = saved
	savedTake := takeHostInterface
	defer func() { takeHostInterface = savedTake }()
	takeHostInterface = func(string) (net.HardwareAddr, error) { return nil, fmt.Errorf("operation not permitted") }
	if _, err := d2.adopt(context.Background(), &fakeAPI{}); err == nil || !strings.Contains(err.Error(), "port access0 member 0 (eth1): operation not permitted") {
		t.Fatalf("a member the kernel still holds: %v", err)
	}
	if err := d2.establishPorts(context.Background(), nil); err == nil {
		t.Fatal("an aggregate with no api socket established")
	}
}

// AGG-18: a bond VPP already holds under the role's name with the
// binding's members is adopted as it is, nothing programmed. One with
// other members, or a name that is not a bond, is a fault of the port,
// and so is a DPDK member VPP does not hold; each is told when the
// port's entity comes and the other ports carry on.
func TestAggregateAdoptedAsItIs(t *testing.T) {
	mac := net.HardwareAddr{2, 0, 0, 0, 0, 9}
	ifs := []ifDetail{
		{Index: 1, Sup: 1, Name: "access0-m0", MAC: mac, LinkUp: true},
		{Index: 2, Sup: 2, Name: "access0-m1", MAC: mac, LinkUp: true},
		{Index: 3, Sup: 3, Name: "access0", DevType: "bond", MAC: mac, AdminUp: true, MTU: 1500},
	}
	_, aggs, _ := parseHostPorts("eth1+eth2:access0")
	held := map[uint32]map[string]uint32{3: {"access0-m0": 1, "access0-m1": 2}}
	d := New(slog.Default(), Config{Aggregates: aggs}, nil)
	api := &fakeAPI{ifs: ifs, bondMembers: held}
	d.client = api
	rep, err := d.adopt(context.Background(), api)
	// The members are the port's, not strangers the sweep reports.
	if err != nil || rep.PortsAdopted != 1 || rep.Unknown != 0 || len(api.calls) != 0 {
		t.Fatalf("report %+v calls %q: %v", rep, api.calls, err)
	}
	if idx, ok := d.circuits.PortIndex("access0"); !ok || idx != 3 || !d.circuits.isNamed("access0") || d.circuits.portMTUOf("access0") != 1500 {
		t.Fatalf("adopted port: %d %v", idx, ok)
	}

	for name, api := range map[string]*fakeAPI{
		"other members": {ifs: ifs, bondMembers: map[uint32]map[string]uint32{3: {"access0-m0": 1}}},
		"not a bond":    {ifs: []ifDetail{ifs[0], ifs[1], {Index: 3, Sup: 3, Name: "access0", DevType: "dpdk"}}, bondMembers: held},
	} {
		d := New(slog.Default(), Config{Aggregates: aggs}, nil)
		d.client = api
		if _, err := d.adopt(context.Background(), api); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		mustFail(t, d.ApplyEntity("dataplane_port", "access0", portEntity("access0", 1500)), "with other members than this node binds to it")
	}
	bad := New(slog.Default(), Config{Aggregates: aggs}, nil)
	if _, err := bad.adopt(context.Background(), &fakeAPI{ifs: ifs, failDump: "bond_members"}); err == nil {
		t.Fatal("a failing member dump adopted")
	}

	// A DPDK member that failed its setup at launch.
	dpdk := []dpdkPort{{Role: "core0-m0", Of: "core0", PCI: "0000:3b:00.0"}, {Role: "core0-m1", Of: "core0", PCI: "0000:3b:00.1"}}
	lc := defaultLaunchConfig()
	lc.DPDK = dpdk
	d2 := New(slog.Default(), Config{Launch: lc, Aggregates: dpdkAggregates(dpdk)}, nil)
	api2 := &fakeAPI{ifs: []ifDetail{{Index: 1, Sup: 1, Name: "core0-m0", DevType: "dpdk", MAC: mac, LinkUp: true}}}
	d2.client = api2
	if _, err := d2.adopt(context.Background(), api2); err != nil {
		t.Fatal(err)
	}
	mustFail(t, d2.ApplyEntity("dataplane_port", "core0", portEntity("core0", 1500)), "member 1 of the port is not in vpp")
	if !d2.isDPDK("core0") {
		t.Fatal("an aggregate of dpdk devices is not a dpdk port")
	}
}

// AGG-5, AGG-6, AGG-9: the entity's aggregation is held for the next
// dataplane start, pending while it differs from what this life was
// made with; every member's device is sized for the port's MTU; and
// what cannot be honoured is refused by name with nothing changed.
func TestAggregatePortEntity(t *testing.T) {
	d, api := hostAggDriver(t)
	d.cfg.LaunchVPP = true
	d.launchMu.Lock()
	d.launched = &launchSettings{Workers: 0, PacketBuffers: defaultPacketBuffers, HeapSizeMB: defaultHeapSizeMB(),
		StatsSizeMB: defaultStatsSizeMB, Profile: profileBNG, Aggregations: "access0=" + defaultAgg.String()}
	d.launchMu.Unlock()
	var sized []string
	saved := setHostInterfaceMTU
	defer func() { setHostInterfaceMTU = saved }()
	setHostInterfaceMTU = func(ifname string, mtu uint32) error {
		sized = append(sized, fmt.Sprintf("%s=%d", ifname, mtu))
		return nil
	}

	// No aggregation in the entity: the defaults the life started
	// with, nothing pending, both members' kernel interfaces sized.
	api.calls = nil
	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 1500))
	if d.RestartPending() || !slices.Equal(sized, []string{"eth1=1508", "eth2=1508"}) {
		t.Fatalf("pending %v sized %v", d.RestartPending(), sized)
	}
	assertCalls(t, portCalls(api), []string{"mtu 104 1500", "set_flags 104 up=true"})

	// Another hash is held, not applied: pending, nothing programmed.
	api.calls = nil
	mustApply(t, d, "dataplane_port", "access0", aggPortEntity("access0", &upv1.PortAggregation{
		Hash: upv1.PortAggregation_HASH_L23, LacpInterval: upv1.PortAggregation_LACP_INTERVAL_SLOW, LacpMode: upv1.PortAggregation_LACP_MODE_PASSIVE}))
	if !d.RestartPending() || len(api.calls) != 0 {
		t.Fatalf("pending %v calls %q", d.RestartPending(), api.calls)
	}
	d.launchMu.Lock()
	next := d.desiredSettings().Aggregations
	d.launchMu.Unlock()
	if next != "access0=LACP/L23/SLOW/PASSIVE" {
		t.Fatalf("the next launch's aggregation: %q", next)
	}
	mustApply(t, d, "dataplane_port", "access0", aggPortEntity("access0", &upv1.PortAggregation{Hash: upv1.PortAggregation_HASH_L2}))
	if s := aggSettingsOf(&upv1.PortAggregation{Hash: upv1.PortAggregation_HASH_L2, LagType: upv1.PortAggregation_LAG_TYPE_STATIC}); s.String() != "STATIC/L2/FAST/ACTIVE" {
		t.Fatalf("settings %s", s)
	}

	mustFail(t, d.ApplyEntity("dataplane_port", "access0", aggPortEntity("access0", &upv1.PortAggregation{LagType: upv1.PortAggregation_LAG_TYPE_STATIC})),
		"lag-type STATIC on kernel interfaces is refused")
	mustFail(t, d.ApplyEntity("dataplane_port", "access0", aggPortEntity("access0", &upv1.PortAggregation{MinLinks: 3})),
		"min-links 3 and this node binds 2 devices")
	mustFail(t, d.ApplyEntity("dataplane_port", "core0", aggPortEntity("core0", &upv1.PortAggregation{MinLinks: 1})),
		`an aggregation is set and this node binds one device to "core0"`)
	setHostInterfaceMTU = func(ifname string, mtu uint32) error { return fmt.Errorf("mtu %d: invalid argument", mtu) }
	mustFail(t, d.ApplyEntity("dataplane_port", "access0", portEntity("access0", 9000)), "member 0's kernel interface refuses mtu 9008")

	// DPDK members: each device sized, and one that refuses refuses
	// the port. STATIC is theirs to have.
	dpdk := []dpdkPort{{Role: "core0-m0", Of: "core0", PCI: "0000:3b:00.0"}, {Role: "core0-m1", Of: "core0", PCI: "0000:3b:00.1"}}
	lc := defaultLaunchConfig()
	lc.DPDK = dpdk
	d2 := New(slog.Default(), Config{Launch: lc, Aggregates: dpdkAggregates(dpdk)}, nil)
	mac := net.HardwareAddr{2, 0, 0, 0, 0, 9}
	api2 := &fakeAPI{ifs: []ifDetail{
		{Index: 1, Sup: 1, Name: "core0-m0", DevType: "dpdk", MAC: mac, LinkUp: true},
		{Index: 2, Sup: 2, Name: "core0-m1", DevType: "dpdk", MAC: mac, LinkUp: true}}}
	d2.client = api2
	if _, err := d2.adopt(context.Background(), api2); err != nil {
		t.Fatal(err)
	}
	api2.calls = nil
	mustApply(t, d2, "dataplane_port", "core0", aggPortEntity("core0", &upv1.PortAggregation{LagType: upv1.PortAggregation_LAG_TYPE_STATIC}))
	var hw []string
	for _, c := range api2.calls {
		if strings.HasPrefix(c, "hw_mtu ") {
			hw = append(hw, c)
		}
	}
	if !slices.Equal(hw, []string{"hw_mtu 1 1500", "hw_mtu 2 1500"}) {
		t.Fatalf("members sized: %q", api2.calls)
	}
	api2.failNext = "hw_mtu 2"
	mustFail(t, d2.ApplyEntity("dataplane_port", "core0", portEntity("core0", 9000)), "member 1's device refuses mtu 9000")
}

// AGG-7, AGG-8, AGG-11, AGG-17: the port's link is the count of
// members in the aggregate against min-links. With LACP a member is in
// it when its link is up and its actor collects and distributes; a
// member's link falling takes it out at once; min-links applies live;
// and the status carries each member by position with the partner it
// heard. A change of the port's link is told once, through the path a
// single port's takes.
func TestAggregateLinkIsTheMembersAgainstMinLinks(t *testing.T) {
	changes := 0
	_, aggs, _ := parseHostPorts("eth1+eth2:access0")
	d := New(slog.Default(), Config{Aggregates: aggs, OnPortChange: func() { changes++ }}, nil)
	api := &fakeAPI{}
	d.client = api
	if _, err := d.adopt(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	up := func() bool { return len(d.portsDown([]string{"access0"})) == 0 }
	partner := net.HardwareAddr{2, 0, 0, 0, 0, 9}

	// Members 101 and 102. One agrees: up with min-links 1.
	api.lacp = []lacpMember{{SwIfIndex: 101, ActorState: both, PartnerSystem: partner, PartnerKey: 15},
		{SwIfIndex: 102, ActorState: lacpCollecting, PartnerSystem: make(net.HardwareAddr, 6)}}
	d.readLACP(context.Background(), api)
	if !up() || changes != 1 {
		t.Fatalf("one member in the aggregate: up %v, %d changes", up(), changes)
	}
	st := d.PortStatuses()
	if len(st) != 1 || len(st[0].Members) != 2 || !st[0].LinkUp {
		t.Fatalf("status %v", st)
	}
	m0, m1 := st[0].Members[0], st[0].Members[1]
	if m0.Index != 0 || !m0.LinkUp || !m0.InAggregate || m0.PartnerSystemId != partner.String() || m0.PartnerKey != 15 ||
		m1.Index != 1 || !m1.LinkUp || m1.InAggregate || m1.PartnerSystemId != "" {
		t.Fatalf("members %v %v", m0, m1)
	}

	// min-links 2 applies live: down, told once; the second member
	// agreeing brings it back.
	mustApply(t, d, "dataplane_port", "access0", aggPortEntity("access0", &upv1.PortAggregation{MinLinks: 2}))
	if up() || changes != 2 {
		t.Fatalf("min-links 2 with one member: up %v, %d changes", up(), changes)
	}
	api.lacp[1].ActorState = both
	d.readLACP(context.Background(), api)
	d.readLACP(context.Background(), api)
	if !up() || changes != 3 {
		t.Fatalf("both members: up %v, %d changes", up(), changes)
	}

	// A member's carrier falls: out at once, by the kernel's event; an
	// interface that is no member's is not ours.
	if !d.aggHostLink("eth2", false) || up() || changes != 4 {
		t.Fatalf("a member's link down: up %v, %d changes", up(), changes)
	}
	// With min-links 1 the same loss leaves the port up, and is still
	// told: the status names each member. A repeat of it is not news.
	d.aggHostLink("eth2", true)
	mustApply(t, d, "dataplane_port", "access0", aggPortEntity("access0", &upv1.PortAggregation{MinLinks: 1}))
	before1 := changes
	d.aggHostLink("eth2", false)
	d.aggHostLink("eth2", false)
	d.readLACP(context.Background(), api)
	if !up() || changes != before1+1 || d.PortStatuses()[0].Members[1].InAggregate {
		t.Fatalf("a member lost under a port that stays up: up %v, %d changes since", up(), changes-before1)
	}
	mustApply(t, d, "dataplane_port", "access0", aggPortEntity("access0", &upv1.PortAggregation{MinLinks: 2}))
	if d.aggHostLink("eth9", false) || d.aggMemberLink(102, true) {
		t.Fatal("an interface that is no member's, or a kernel member by a dataplane event, was taken")
	}
	d.aggHostLink("eth2", true)
	// A member the dump no longer lists is out; a dump that fails
	// keeps the last link.
	api.lacp = api.lacp[:1]
	d.readLACP(context.Background(), api)
	if up() {
		t.Fatal("a member lacp does not list is in the aggregate")
	}
	api.failDump = "lacp"
	before := changes
	d.readLACP(context.Background(), api)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	d.readLACP(ctx, api)
	if changes != before {
		t.Fatal("a failed read moved the link")
	}
	if d.aggMembers("core0") != nil {
		t.Fatal("a port that is not aggregated has members")
	}

	// A DPDK aggregate made STATIC: a member is in it by its link
	// alone, from the dataplane's events, and the bond's own flag is
	// not the port's link.
	dpdk := []dpdkPort{{Role: "core0-m0", Of: "core0", PCI: "0000:3b:00.0"}, {Role: "core0-m1", Of: "core0", PCI: "0000:3b:00.1"}}
	lc := defaultLaunchConfig()
	lc.DPDK = dpdk
	d2 := New(slog.Default(), Config{Launch: lc, Aggregates: dpdkAggregates(dpdk)}, nil)
	d2.launched = &launchSettings{Aggregations: "core0=STATIC/L34/FAST/ACTIVE;junk"}
	api2 := &fakeAPI{ifs: []ifDetail{
		{Index: 1, Sup: 1, Name: "core0-m0", DevType: "dpdk", MAC: partner, LinkUp: true},
		{Index: 2, Sup: 2, Name: "core0-m1", DevType: "dpdk", MAC: partner}}}
	d2.client = api2
	if _, err := d2.adopt(context.Background(), api2); err != nil {
		t.Fatal(err)
	}
	mustApply(t, d2, "dataplane_port", "core0", aggPortEntity("core0", &upv1.PortAggregation{LagType: upv1.PortAggregation_LAG_TYPE_STATIC, MinLinks: 2}))
	if len(d2.portsDown([]string{"core0"})) != 1 {
		t.Fatal("a static aggregate with one link of two and min-links 2 is up")
	}
	d2.dpdkLinkEvent(2, true)
	if len(d2.portsDown([]string{"core0"})) != 0 {
		t.Fatal("the second member's link did not bring the port up")
	}
	bondIdx, _ := d2.circuits.PortIndex("core0")
	d2.dpdkLinkEvent(bondIdx, false)
	if len(d2.portsDown([]string{"core0"})) != 0 {
		t.Fatal("the bond's own flag moved the port's link")
	}
}

// The tick reads until its attachment ends; a driver with no
// aggregate, or no API, starts none.
func TestAggregateWatch(t *testing.T) {
	saved := lacpTickInterval
	defer func() { lacpTickInterval = saved }()
	lacpTickInterval = 1
	d, api := hostAggDriver(t)
	api.lacp = []lacpMember{{SwIfIndex: 102, ActorState: both}}
	ctx, cancel := context.WithCancel(context.Background())
	d.watchAggregates(ctx, api)
	waitFor(t, "the tick brings the port up", func() bool { return len(d.portsDown([]string{"access0"})) == 0 })
	cancel()
	d.watchAggregates(context.Background(), nil)
	New(slog.Default(), Config{}, nil).watchAggregates(context.Background(), api)
}
