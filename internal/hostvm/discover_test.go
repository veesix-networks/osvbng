// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package hostvm

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// put writes files under the host's root.
func put(t *testing.T, env Env, files map[string]string) {
	t.Helper()
	for p, content := range files {
		full := filepath.Join(env.Root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTheHostsNetworkDevicesAreListedWithWhatAnOperatorChoosesBy(t *testing.T) {
	env, h, _ := prepared(t)
	dev := "/sys/bus/pci/devices/"
	put(t, env, map[string]string{
		dev + "0000:41:00.0/sriov_numvfs":   "1",
		dev + "0000:41:00.0/sriov_totalvfs": "63",
		"/sys/class/net/ens1f0/operstate":   "up",
		// A device with no NUMA node named, the host's own link.
		dev + "0000:02:00.0/class":            "0x020000",
		dev + "0000:02:00.0/numa_node":        "x",
		"/sys/class/net/eno1/operstate":       "up",
		"/sys/bus/pci/drivers/ixgbe/x":        "",
		"/sys/bus/pci/drivers/ixgbevf/x":      "",
		"/sys/bus/pci/devices/0000:41:02.0/x": "",
	})
	link := func(target, name string) {
		if err := os.Symlink(filepath.Join(env.Root, target), filepath.Join(env.Root, name)); err != nil {
			t.Fatal(err)
		}
	}
	os.MkdirAll(filepath.Join(env.Root, dev, "0000:02:00.0/net/eno1"), 0o755)
	link("/sys/bus/pci/drivers/ixgbe", dev+"0000:41:00.0/driver")
	link("/sys/bus/pci/drivers/ixgbevf", dev+"0000:41:02.0/driver")
	link(dev+"0000:41:00.0", dev+"0000:41:02.0/physfn")
	h.addr["eno1"] = "2: eno1    inet 192.0.2.10/24 scope global eno1"

	got := env.Devices(context.Background())
	want := []Device{
		{Address: "0000:02:00.0", Net: "eno1", Node: -1, Link: "up", InUse: true},
		{Address: "0000:41:00.0", Net: "ens1f0", Driver: "ixgbe", Node: 1, Link: "up", VFs: 1, MaxVFs: 63},
		{Address: "0000:41:02.0", Driver: "ixgbevf", Node: 1, Parent: "0000:41:00.0"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("devices\n got %+v\nwant %+v", got, want)
	}

	var out, errb bytes.Buffer
	if code := Main(context.Background(), env, []string{"devices"}, &out, &errb); code != 0 {
		t.Fatalf("devices: %d %s", code, errb.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 || strings.Fields(lines[0])[0] != "address" {
		t.Fatalf("the list:\n%s", out.String())
	}
	// A script reads a line by column: every cell is there.
	if got := strings.Fields(lines[1]); !reflect.DeepEqual(got, []string{"0000:02:00.0", "eno1", "-", "-1", "up", "0/0", "-", "true"}) {
		t.Errorf("the host's link: %q", got)
	}
	if got := strings.Fields(lines[3]); !reflect.DeepEqual(got, []string{"0000:41:02.0", "-", "ixgbevf", "1", "-", "0/0", "0000:41:00.0", "false"}) {
		t.Errorf("the virtual function: %q", got)
	}
}

func TestTheCPUsProposedAreTheDevicesNodesWithoutTheHostsOwnCore(t *testing.T) {
	env, _, _ := prepared(t)
	// prepared's nodes: CPUs 2 to 5 on node 1, the rest on node 0.
	for _, c := range []struct {
		name    string
		devices []string
		count   int
		node    int
		cpus    []int
		err     string
	}{
		{name: "the devices' node whole", devices: []string{"0000:41:00.0", "0000:41:02.0"}, node: 1, cpus: []int{2, 3, 4, 5}},
		{name: "a count of them", devices: []string{"0000:41:00.0"}, count: 2, node: 1, cpus: []int{2, 3}},
		{name: "no device is node 0, without CPU 0", node: 0, cpus: []int{1, 6, 7}},
		{name: "more than the node has", devices: []string{"0000:41:00.0"}, count: 5, err: "has 4 CPUs for a VM, 5 were asked for"},
		{name: "not an address", devices: []string{"eth0"}, err: "is not a PCI address"},
	} {
		node, cpus, err := env.Propose(c.devices, c.count)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: err %v, want %q", c.name, err, c.err)
			}
			continue
		}
		if err != nil || node != c.node || !reflect.DeepEqual(cpus, c.cpus) {
			t.Errorf("%s: node %d cpus %v err %v", c.name, node, cpus, err)
		}
	}

	// Devices of two nodes are refused, and one that names no node is
	// passed over.
	put(t, env, map[string]string{
		"/sys/bus/pci/devices/0000:05:00.0/numa_node": "0",
		"/sys/bus/pci/devices/0000:06:00.0/numa_node": "-1",
	})
	if _, _, err := env.Propose([]string{"0000:41:00.0", "0000:05:00.0"}, 0); err == nil || !strings.Contains(err.Error(), "devices of one node") {
		t.Errorf("two nodes: %v", err)
	}
	if node, _, err := env.Propose([]string{"0000:06:00.0", "0000:41:00.0"}, 0); err != nil || node != 1 {
		t.Errorf("a device on no node: node %d err %v", node, err)
	}

	// CPU 0's other thread stays the host's with it.
	put(t, env, map[string]string{"/sys/devices/system/cpu/cpu0/topology/thread_siblings_list": "0-1"})
	if _, cpus, _ := env.Propose(nil, 0); !reflect.DeepEqual(cpus, []int{6, 7}) {
		t.Errorf("the host's core kept: %v", cpus)
	}
	// A node the host's core fills has nothing for a VM.
	put(t, env, map[string]string{"/sys/devices/system/cpu/cpu0/topology/thread_siblings_list": "0-1,6-7"})
	if _, _, err := env.Propose(nil, 0); err == nil || !strings.Contains(err.Error(), "no CPU for a VM") {
		t.Errorf("a full node: %v", err)
	}
	put(t, env, map[string]string{"/sys/devices/system/cpu/present": "not a list"})
	if _, _, err := env.Propose(nil, 0); err == nil || !strings.Contains(err.Error(), "the host's CPUs") {
		t.Errorf("an unreadable CPU list: %v", err)
	}
}

func TestTheCPUsCommandPrintsWhatAScriptAssigns(t *testing.T) {
	env, _, _ := prepared(t)
	run := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := Main(context.Background(), env, args, &out, &errb)
		return code, out.String(), errb.String()
	}
	if code, out, _ := run("cpus", "--device", "0000:41:00.0", "--count", "2"); code != 0 || out != "node=1 cpus=2-3\n" {
		t.Errorf("cpus: %d %q", code, out)
	}
	if code, _, errw := run("cpus", "--device", "0000:41:00.0", "--count", "9"); code != 1 || !strings.Contains(errw, "osvbng vm cpus:") {
		t.Errorf("a refusal: %d %q", code, errw)
	}
	for _, bad := range [][]string{{"cpus", "--nope"}, {"cpus", "extra"}, {"devices", "--device", "0000:41:00.0"}, {"devices", "--count", "1"}} {
		if code, _, errw := run(bad...); code != 2 || !strings.Contains(errw, "usage:") {
			t.Errorf("%v: exit %d", bad, code)
		}
	}
}
