// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package hostvm

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// host records the commands run and answers them.
type host struct {
	calls []string
	addr  map[string]string // ip addr output by interface
	fail  string
}

func (h *host) Run(_ context.Context, _ time.Duration, name string, args ...string) ([]byte, error) {
	call := name + " " + strings.Join(args, " ")
	h.calls = append(h.calls, call)
	if h.fail != "" && strings.HasPrefix(call, h.fail) {
		return []byte("scripted failure"), errors.New("exit status 1")
	}
	switch name {
	case "id":
		return []byte("0\n"), nil
	case "ip":
		return []byte(h.addr[args[4]]), nil
	case "virsh":
		return []byte(" Interface   Type     Source   Model    MAC\n vnet0  bridge  br0  virtio  52:54:00:aa:bb:cc\n"), nil
	}
	return nil, nil
}

func (h *host) called(call string) bool {
	for _, c := range h.calls {
		if c == call {
			return true
		}
	}
	return false
}

// prepared is a KVM host made ready by osvbng host prepare: eight CPUs
// on two nodes, CPUs 2 and 3 kept from the host, sixteen free 1G pages
// on node 1, two NICs of node 1 alone in their IOMMU groups, a bridge,
// the image and a key.
func prepared(t *testing.T) (Env, *host, Plan) {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"/dev/kvm":                                    "",
		"/sys/class/net/br0/bridge/bridge_id":         "8000",
		"/sys/kernel/iommu_groups/0/type":             "DMA",
		"/srv/osvbng.qcow2":                           "image",
		"/root/.ssh/id.pub":                           "ssh-ed25519 AAAA operator",
		"/sys/devices/system/cpu/present":             "0-7",
		"/sys/devices/system/cpu/isolated":            "2-3",
		"/sys/devices/system/cpu/nohz_full":           "2-3",
		"/proc/cmdline":                               "ro isolcpus=2-3 nohz_full=2-3 rcu_nocbs=2-3",
		"/proc/irq/default_smp_affinity":              "f3",
		"/sys/bus/pci/devices/0000:41:00.0/class":     "0x020000",
		"/sys/bus/pci/devices/0000:41:02.0/class":     "0x020000",
		"/sys/bus/pci/devices/0000:40:00.0/class":     "0x060400",
		"/sys/bus/pci/devices/0000:41:00.0/numa_node": "1",
		"/sys/bus/pci/devices/0000:41:02.0/numa_node": "1",
		"/sys/devices/system/node/node1/hugepages/hugepages-1048576kB/free_hugepages": "16",
	}
	for c := 0; c < 8; c++ {
		n := "0"
		if c >= 2 && c < 6 {
			n = "1"
		}
		files["/sys/devices/system/cpu/cpu"+string(rune('0'+c))+"/topology/thread_siblings_list"] = string(rune('0' + c))
		files["/sys/devices/system/cpu/cpu"+string(rune('0'+c))+"/node"+n+"/x"] = ""
	}
	for p, content := range files {
		full := filepath.Join(root, p)
		os.MkdirAll(filepath.Dir(full), 0o755)
		os.WriteFile(full, []byte(content+"\n"), 0o644)
	}
	for _, d := range []string{"0000:41:00.0", "0000:41:02.0"} {
		group := filepath.Join(root, "sys/kernel/iommu_groups", d, "devices")
		os.MkdirAll(group, 0o755)
		os.WriteFile(filepath.Join(group, d), nil, 0o644)
		// A PCI bridge in a group is not taken with it.
		os.WriteFile(filepath.Join(group, "0000:40:00.0"), nil, 0o644)
		os.Symlink(filepath.Join(root, "sys/kernel/iommu_groups", d), filepath.Join(root, "sys/bus/pci/devices", d, "iommu_group"))
	}
	os.MkdirAll(filepath.Join(root, "sys/bus/pci/devices/0000:41:00.0/net/ens1f0"), 0o755)
	h := &host{addr: map[string]string{}}
	p := Plan{Name: "bng1", Image: "/srv/osvbng.qcow2", DiskDir: "/var/lib/libvirt/images", DiskGB: 20, CPUs: "2-3",
		MemoryGB: 8, HugepageSize: "1G", Devices: []string{"0000:41:00.0", "0000:41:02.0"}, Bridge: "br0", SSHKey: "/root/.ssh/id.pub"}
	return Env{Sys: h, Root: root}, h, p
}

func TestAPreparedHostMakesTheVMWhereItsNICsAre(t *testing.T) {
	env, h, p := prepared(t)
	node, problems := env.Check(p)
	if node != 1 || len(problems) != 0 {
		t.Fatalf("node %d problems %v", node, problems)
	}
	var out bytes.Buffer
	if err := env.Create(context.Background(), p, &out); err != nil {
		t.Fatal(err)
	}
	var install string
	for _, c := range h.calls {
		if strings.HasPrefix(c, "virt-install ") {
			install = c
		}
	}
	for _, want := range []string{
		"--name bng1", "--import", "--memory 8192",
		"--memorybacking hugepages=on,hugepages.page.size=1,hugepages.page.unit=G",
		"--vcpus 2", "--cputune vcpupin0.vcpu=0,vcpupin0.cpuset=2,vcpupin1.vcpu=1,vcpupin1.cpuset=3",
		"--cpu host-passthrough", "--network bridge=br0,model=virtio",
		"--numatune memory.nodeset=1,memory.mode=strict",
		"--hostdev 0000:41:00.0", "--hostdev 0000:41:02.0",
		"--machine q35", "--iommu model=intel,driver.intremap=on,driver.caching_mode=on",
		"--disk path=/var/lib/libvirt/images/bng1-seed.iso,device=cdrom,readonly=on",
		"--serial pty,log.file=/var/log/libvirt/qemu/bng1-console.log",
		"--graphics none --video vga",
	} {
		if !strings.Contains(install, want) {
			t.Fatalf("virt-install lacks %q: %s", want, install)
		}
	}
	// No install phase: its first boot's reboot would end the VM.
	if strings.Contains(install, "--cloud-init") {
		t.Fatalf("virt-install's cloud-init install phase: %s", install)
	}
	if !h.called("xorriso -as mkisofs -quiet -o /var/lib/libvirt/images/bng1-seed.iso -V cidata -J -R /var/lib/libvirt/images/bng1-seed/user-data /var/lib/libvirt/images/bng1-seed/meta-data") {
		t.Fatalf("the seed ISO: %v", h.calls)
	}
	if got, _ := os.ReadFile(filepath.Join(env.Root, "/var/lib/libvirt/images/bng1.qcow2")); string(got) != "image\n" {
		t.Fatalf("disk %q", got)
	}
	ud, _ := os.ReadFile(filepath.Join(env.Root, "/var/lib/libvirt/images/bng1-seed/user-data"))
	if !strings.Contains(string(ud), "ssh-ed25519 AAAA operator") || !strings.Contains(string(ud), "hostname: bng1") {
		t.Fatalf("user-data %s", ud)
	}
	if !strings.Contains(out.String(), "MAC 52:54:00:aa:bb:cc") || !strings.Contains(out.String(), "sudo osvbng install") {
		t.Fatalf("output %s", out.String())
	}
	// A second VM of the name is refused: its disk exists.
	if err := env.Create(context.Background(), p, &out); err == nil || !strings.Contains(err.Error(), "bng1.qcow2 exists") {
		t.Fatalf("a second create: %v", err)
	}
}

func TestEachProblemIsSaidAndNothingIsWritten(t *testing.T) {
	for name, c := range map[string]struct {
		change func(Env, *host, *Plan)
		want   string
	}{
		"no kvm":            {func(e Env, _ *host, _ *Plan) { os.Remove(filepath.Join(e.Root, "dev/kvm")) }, "no /dev/kvm"},
		"no bridge":         {func(_ Env, _ *host, p *Plan) { p.Bridge = "br9" }, "no bridge br9"},
		"no image":          {func(_ Env, _ *host, p *Plan) { p.Image = "/srv/none.qcow2" }, "no image"},
		"no iommu":          {func(e Env, _ *host, _ *Plan) { os.RemoveAll(filepath.Join(e.Root, "sys/kernel/iommu_groups/0")) }, "the IOMMU is off"},
		"not an address":    {func(_ Env, _ *host, p *Plan) { p.Devices = []string{"ens1f0"} }, "is not a PCI address"},
		"no such device":    {func(_ Env, _ *host, p *Plan) { p.Devices = []string{"0000:99:00.0"} }, "no PCI device 0000:99:00.0"},
		"cpus off the node": {func(_ Env, _ *host, p *Plan) { p.CPUs = "6-7" }, "CPU 6 is on NUMA node 0"},
		"cpus not kept":     {func(_ Env, _ *host, p *Plan) { p.CPUs = "4-5" }, "prepare the host: osvbng host prepare --cpus 4-5"},
		"too few pages":     {func(_ Env, _ *host, p *Plan) { p.MemoryGB = 32 }, "has 16 free 1G hugepages, the VM needs 32"},
		"bad page size":     {func(_ Env, _ *host, p *Plan) { p.HugepageSize = "4K" }, `hugepage size "4K"`},
		"host uses it":      {func(_ Env, h *host, _ *Plan) { h.addr["ens1f0"] = "2: ens1f0 inet 192.0.2.1/24" }, "ens1f0, which has an address"},
		"a shared group": {func(e Env, _ *host, _ *Plan) {
			os.WriteFile(filepath.Join(e.Root, "sys/kernel/iommu_groups/0000:41:00.0/devices/0000:41:00.1"), nil, 0o644)
		}, "shares its IOMMU group with 0000:41:00.1"},
		"two nodes": {func(e Env, _ *host, _ *Plan) {
			os.WriteFile(filepath.Join(e.Root, "sys/bus/pci/devices/0000:41:02.0/numa_node"), []byte("0\n"), 0o644)
		}, "give the VM devices of one node"},
	} {
		env, h, p := prepared(t)
		c.change(env, h, &p)
		_, problems := env.Check(p)
		if !strings.Contains(strings.Join(problems, "\n"), c.want) {
			t.Errorf("%s: %v", name, problems)
			continue
		}
		var out bytes.Buffer
		if err := env.Create(context.Background(), p, &out); err == nil {
			t.Errorf("%s: created", name)
		}
		if _, err := os.Stat(filepath.Join(env.Root, "/var/lib/libvirt/images/bng1.qcow2")); err == nil {
			t.Errorf("%s: a disk was written", name)
		}
	}
}

func TestTheCommand(t *testing.T) {
	env, h, p := prepared(t)
	run := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := Main(context.Background(), env, args, &out, &errb)
		return code, out.String(), errb.String()
	}
	base := []string{"--name", p.Name, "--image", p.Image, "--cpus", p.CPUs, "--memory", "8", "--bridge", "br0",
		"--device", "0000:41:00.0", "--device", "0000:41:02.0"}
	if code, out, _ := run(append([]string{"check"}, base...)...); code != 0 || !strings.Contains(out, "can run bng1 on NUMA node 1") {
		t.Fatalf("check %d: %s", code, out)
	}
	if code, out, _ := run("check", "--name", "x", "--image", p.Image, "--cpus", "6-7", "--memory", "8", "--bridge", "br0", "--device", "0000:41:00.0"); code != 1 || !strings.Contains(out, "CPU 6") {
		t.Fatalf("a check with a problem %d: %s", code, out)
	}
	for _, bad := range [][]string{nil, {"start"}, {"create", "--name", "x"}, append([]string{"create"}, base...), {"check", "--nope"}} {
		if code, _, _ := run(bad...); code != 2 {
			t.Errorf("%v: exit %d", bad, code)
		}
	}
	if code, _, errw := run(append([]string{"create", "--ssh-key", p.SSHKey}, base...)...); code != 0 {
		t.Fatalf("create: %s", errw)
	}
	h.fail = "virt-install"
	if code, _, errw := run(append([]string{"create", "--ssh-key", p.SSHKey, "--name", "bng2"}, base[2:]...)...); code != 1 || !strings.Contains(errw, "virt-install") {
		t.Fatalf("a failed virt-install: %d %s", code, errw)
	}
	// What the failed attempt made is gone, so the next one is not
	// refused as a VM made before.
	if _, err := os.Stat(filepath.Join(env.Root, p.DiskDir, "bng2.qcow2")); !os.IsNotExist(err) {
		t.Errorf("the failed VM's disk is left: %v", err)
	}
	if !h.called("virsh undefine bng2") {
		t.Errorf("the failed VM was not undefined: %v", h.calls)
	}
}
