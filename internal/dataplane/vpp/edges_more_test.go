// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/veesix-networks/osvbng/internal/hostprep"
)

// ADR 0127 point 5 and ADR 0115: a port whose devices are held for the
// next dataplane start says so where this life has none bound to it,
// and a port whose flow control cannot be turned on is refused by the
// kernel's own words.
func TestAPortSaysWhatItWaitsForAndWhatTheKernelRefused(t *testing.T) {
	d, _, _ := newPortDriver(t)
	held := portEntity("core9", 1500)
	held.GetDataplanePort().Devices = []string{"ens9", "ens10"}
	mustFail(t, d.ApplyEntity("dataplane_port", "core9", held),
		`dataplane_port core9: ens9+ens10 is held for the next dataplane start, and this one has no device bound to "core9"`)

	pauseRecorder(t, nil, func(string, bool) error { return errors.New("operation not permitted") })
	paused := portEntity("access0", 1500)
	paused.GetDataplanePort().FlowControl = true
	mustFail(t, d.ApplyEntity("dataplane_port", "access0", paused), "operation not permitted")
	if d.circuits.isNamed("access0") {
		t.Fatal("a port whose flow control was refused is named")
	}

	// A kernel interface DPDK reads through a vdev is the port's too.
	v := &Driver{log: slog.Default(), cfg: Config{Launch: launchConfig{DPDK: []dpdkPort{{Role: "lan0", Iface: "veth9"}}}}}
	calls := pauseRecorder(t, nil, nil)
	if err := v.applyFlowControl("lan0", "lan0", true); err != nil || len(*calls) != 1 || (*calls)[0] != "veth9 true" {
		t.Fatalf("a vdev's flow control: %v %v", err, *calls)
	}
}

// ADR 0111 point 4: a role's bond is made with what its aggregation
// holds, the defaults where it holds none, and a life is read as what
// it was launched with: the defaults again where its record does not
// name the role or names it in a shape this agent does not write. A
// bond VPP will not name is the port's error.
func TestAnAggregatedRolesSettingsComeFromItsRecordOrTheDefaults(t *testing.T) {
	d, api := hostAggDriver(t)
	d.launchMu.Lock()
	want := d.desiredAggregations()
	d.launched = &launchSettings{Aggregations: "core7=STATIC/L2/SLOW/PASSIVE;access0=STATIC/L2"}
	d.launchMu.Unlock()
	if want != "access0="+defaultAgg.String() {
		t.Fatalf("the aggregations of a role that holds none: %q", want)
	}
	if got := d.launchedAgg("access0"); got != defaultAgg {
		t.Fatalf("a role its life's record names in another shape: %v", got)
	}
	if got := d.launchedAgg("core7"); got != (aggSettings{LagType: lagStatic, Hash: hashL2, Interval: "SLOW", Mode: "PASSIVE"}) {
		t.Fatalf("a role its life's record names: %v", got)
	}

	ports, aggs, err := parseHostPorts("eth1+eth2:access0")
	if err != nil {
		t.Fatal(err)
	}
	d = New(slog.Default(), Config{HostPorts: ports, Aggregates: aggs}, nil)
	api = &fakeAPI{failNext: "rename 103 access0"}
	d.client = api
	if _, err := d.adopt(context.Background(), api); err == nil || !strings.Contains(err.Error(), "port access0: ") {
		t.Fatalf("a bond VPP will not name: %v, calls %q", err, api.calls)
	}
	// A driver whose aggregates are all of kernel interfaces watches
	// their links, with no port of one interface beside them.
	d.watchLinks(context.Background())
}

// HOST-13: a dataplane that started with fewer workers than were
// asked for is a finding, with what to give it.
func TestFewerWorkersThanConfiguredIsAFinding(t *testing.T) {
	saved := hostKernel
	t.Cleanup(func() { hostKernel = saved })
	root := t.TempDir()
	for path, content := range map[string]string{"/sys/devices/system/cpu/isolated": "1-4", "/proc/cmdline": "ro isolcpus=1-4"} {
		full := filepath.Join(root, path)
		os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(content+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	hostKernel = hostprep.Host{Root: root}
	var logged bytes.Buffer
	lc := defaultLaunchConfig()
	lc.CPUs = []int{1, 2, 3, 4}
	d := New(slog.New(slog.NewJSONHandler(&logged, nil)), Config{LaunchVPP: true, Launch: lc}, nil)
	d.launched = &launchSettings{Asked: 4}
	d.checkHost(2)
	found := false
	for _, code := range d.HostFindings() {
		found = found || code == hostprep.FewerWorkers
	}
	if !found || !strings.Contains(logged.String(), `"configured":4,"running":2`) {
		t.Fatalf("findings %v, said %s", d.HostFindings(), logged.String())
	}
}

// Small rules of the driver's edge, each with the reason it has: a
// cgnat pool made with no session count asked is given the time of the
// largest the plugin makes unasked (ADR 0138); a PCI address that is
// none names no card's other ports; a device that is not there has no
// kernel interface; auto-workers is read as true; and an RA link's
// probe target reaches the plugin with its interval.
func TestTheDriversEdgeRules(t *testing.T) {
	if natPoolTimeout(0) != natPoolTimeout(8_000_000) || natPoolTimeout(40_000_000) <= natPoolTimeout(8_000_000) {
		t.Fatalf("a pool's time: %s unasked, %s for 8 million, %s for 40 million", natPoolTimeout(0), natPoolTimeout(8_000_000), natPoolTimeout(40_000_000))
	}
	if got := cardNetdevs("not-an-address"); got != nil {
		t.Fatalf("the ports of no card: %v", got)
	}
	if got := sysfsNetdev("0000:ff:1f.7"); got != "" {
		t.Fatalf("the interface of a device that is not there: %q", got)
	}
	// A network card of this host that the kernel holds has its
	// interface; a host with none proves only the first half.
	if nets, _ := filepath.Glob("/sys/bus/pci/devices/*/net/*"); len(nets) > 0 {
		addr := filepath.Base(filepath.Dir(filepath.Dir(nets[0])))
		if got := sysfsNetdev(addr); got == "" {
			t.Fatalf("%s has an interface the read did not find", addr)
		}
	}
	d, err := open(t, "launch=true,auto-workers=true")
	if err != nil || !d.cfg.Launch.AutoWorkers {
		t.Fatalf("auto-workers=true: %v", err)
	}
	conn := &fakeConn{}
	if err := newGovppClient(conn).SrgRaConfig(context.Background(), raTarget{swIfIndex: 5, clientMAC: "02:00:00:00:00:07", ether: true},
		&raParams{MaxInterval: 600, RouterLifetime: 1800, ProbeInterval: 30, ProbeMaxMissed: 3, ProbeTarget: "fe80::ff:fe00:7"}, true); err != nil || len(conn.requests) != 1 {
		t.Fatalf("an RA link with a probe: %v", err)
	}
}
