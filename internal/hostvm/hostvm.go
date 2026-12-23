// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package hostvm is `osvbng vm create`: an osvbng VM made on a KVM host
// from the release's image, the supported way to run osvbng outside
// containers (ADR 0126 point 1, osvbng #853). The host is prepared by
// `osvbng host prepare` (hostprep), which keeps the VM's CPUs from the
// host and reserves its hugepages; this checks that it was, and that
// the devices handed to the VM can be, and defines the VM with
// virt-install so that it runs where its NICs are: every vCPU pinned
// to one of the CPUs given, its memory on hugepages of the NICs' NUMA
// node, the NICs passed through, management on a bridge, and a
// cloud-init seed with the operator's SSH key. Which device carries
// which port is not asked: that is osvbng's configuration (ADR 0127).
package hostvm

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/veesix-networks/osvbng/internal/hostprep"
)

// Plan is what the operator asked for.
type Plan struct {
	Name string
	// Image is the release's qcow2; the VM's disk is a copy of it in
	// DiskDir, grown to DiskGB.
	Image   string
	DiskDir string
	DiskGB  int
	// CPUs are the host CPUs the vCPUs are pinned to, one each, all on
	// the NICs' NUMA node.
	CPUs string
	// MemoryGB is the VM's memory, on hugepages of HugepageSize.
	MemoryGB     int
	HugepageSize string
	// Devices are the PCI functions passed through: physical NICs or
	// virtual functions.
	Devices []string
	Bridge  string
	// SSHKey is a public key file for the image's osvbng user.
	SSHKey string
}

// Env is the host: a kernel read under Root and commands run by Sys.
type Env struct {
	Sys  hostprep.System
	Root string
}

func (e Env) path(p string) string { return filepath.Join(e.Root, p) }

func (e Env) read(p string) string {
	b, _ := os.ReadFile(e.path(p))
	return strings.TrimSpace(string(b))
}

func (e Env) exists(p string) bool {
	_, err := os.Stat(e.path(p))
	return err == nil
}

var pciAddress = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$`)

// pageKB is a hugepage size as sysfs names its directory.
var pageKB = map[string]int{"1G": 1048576, "2M": 2048}

// Check reads the host for what creating the VM needs and returns the
// NUMA node the VM is placed on and every problem found, each with
// what to do about it. It changes nothing.
func (e Env) Check(p Plan) (node int, problems []string) {
	add := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }
	if !e.exists("/dev/kvm") {
		add("no /dev/kvm: enable virtualisation (VT-x or AMD-V) in the firmware and install qemu-system-x86")
	}
	if !e.exists("/sys/class/net/" + p.Bridge + "/bridge") {
		add("no bridge %s: make the bridge the VM's management interface joins (see the KVM host guide)", p.Bridge)
	}
	if !e.exists(p.Image) {
		add("no image %s: download the release's qcow2", p.Image)
	}
	if disk := filepath.Join(p.DiskDir, p.Name+".qcow2"); e.exists(disk) {
		add("%s exists: a VM of that name was made before; remove it or choose another name", disk)
	}
	if _, ok := pageKB[p.HugepageSize]; !ok {
		add("hugepage size %q is not 1G or 2M", p.HugepageSize)
	}
	cpus, err := hostprep.ParseCPUs(p.CPUs)
	if err != nil {
		add("cpus: %v", err)
	}

	// The NICs decide the node; the CPUs and the memory follow them.
	node = -1
	if len(p.Devices) > 0 && !e.exists("/sys/kernel/iommu_groups/0") {
		add("the IOMMU is off: run osvbng host prepare with --iommu, enable VT-d or AMD-Vi in the firmware, and reboot")
	}
	for _, d := range p.Devices {
		if !pciAddress.MatchString(d) {
			add("device %q is not a PCI address like 0000:41:00.0", d)
			continue
		}
		dir := "/sys/bus/pci/devices/" + d
		if !e.exists(dir) {
			add("no PCI device %s on this host", d)
			continue
		}
		if n, err := strconv.Atoi(e.read(dir + "/numa_node")); err == nil && n >= 0 {
			if node >= 0 && n != node {
				add("device %s is on NUMA node %d and another on node %d: give the VM devices of one node", d, n, node)
			}
			node = n
		}
		e.checkGroup(d, p.Devices, add)
		e.checkUnused(d, add)
	}
	if node < 0 && len(cpus) > 0 {
		node = e.nodeOf(cpus[0])
	}
	for _, c := range cpus {
		if n := e.nodeOf(c); node >= 0 && n >= 0 && n != node {
			add("CPU %d is on NUMA node %d, the NICs on node %d: pin the VM to CPUs of node %d", c, n, node, node)
		}
	}
	// What osvbng host prepare fixes: the CPUs kept from the host and
	// the hugepages, both on the kernel command line.
	unprepared := false
	if len(cpus) > 0 {
		for _, f := range (hostprep.Host{Root: e.Root}).Check(cpus) {
			add("%s: %s", f.Code, f.Detail)
			unprepared = true
		}
	}
	if kb, ok := pageKB[p.HugepageSize]; ok && node >= 0 {
		want := p.MemoryGB * 1048576 / kb
		free, _ := strconv.Atoi(e.read(fmt.Sprintf("/sys/devices/system/node/node%d/hugepages/hugepages-%dkB/free_hugepages", node, kb)))
		if free < want {
			add("NUMA node %d has %d free %s hugepages, the VM needs %d", node, free, p.HugepageSize, want)
			unprepared = true
		}
	}
	if unprepared {
		add("prepare the host: osvbng host prepare --cpus %s --hugepage-size %s --hugepages <count> --iommu, then reboot", p.CPUs, p.HugepageSize)
	}
	return node, problems
}

func (e Env) nodeOf(cpu int) int {
	nodes, _ := filepath.Glob(e.path(fmt.Sprintf("/sys/devices/system/cpu/cpu%d/node*", cpu)))
	for _, n := range nodes {
		if v, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(n), "node")); err == nil {
			return v
		}
	}
	return -1
}

// checkGroup refuses a device whose IOMMU group holds a device that is
// not passed through with it: VFIO takes a group whole, so the other
// device would be taken from the host too. A PCI bridge in the group
// is not taken.
func (e Env) checkGroup(dev string, all []string, add func(string, ...any)) {
	members, err := os.ReadDir(e.path("/sys/bus/pci/devices/" + dev + "/iommu_group/devices"))
	if err != nil {
		return
	}
	given := map[string]bool{}
	for _, d := range all {
		given[d] = true
	}
	for _, m := range members {
		name := m.Name()
		if given[name] || strings.HasPrefix(e.read("/sys/bus/pci/devices/"+name+"/class"), "0x0604") {
			continue
		}
		add("device %s shares its IOMMU group with %s, which would be taken from the host too: pass both, or use another device", dev, name)
	}
}

// checkUnused refuses a device whose kernel interface the host uses: one
// with an address of its own, the host's management link at worst.
func (e Env) checkUnused(dev string, add func(string, ...any)) {
	nets, _ := os.ReadDir(e.path("/sys/bus/pci/devices/" + dev + "/net"))
	for _, n := range nets {
		out, _ := e.Sys.Run(context.Background(), 10*time.Second, "ip", "-o", "addr", "show", "dev", n.Name(), "scope", "global")
		if strings.TrimSpace(string(out)) != "" {
			add("device %s is %s, which has an address: the host uses it", dev, n.Name())
		}
	}
}

// UserData is the cloud-init seed's user-data: the hostname, and the
// key on the image's osvbng user, which may sudo with it. The image's
// console password, expired until changed (ADR 0100), is not needed
// to log in over SSH with the key, so its expiry is lifted, in
// bootcmd and on the first boot only: runcmd runs last, and a login in
// the seconds before it was asked to change a password nobody was
// given (#853).
func UserData(name, key string) string {
	return fmt.Sprintf(`#cloud-config
hostname: %s
ssh_pwauth: false
users:
  - name: osvbng
    groups: sudo
    shell: /bin/bash
    sudo: "ALL=(ALL) NOPASSWD:ALL"
    ssh_authorized_keys:
      - %s
bootcmd:
  - [cloud-init-per, instance, osvbng-console-password, chage, -d, "-1", osvbng]
`, name, strings.TrimSpace(key))
}

// ConsoleLog is where the VM's serial console is kept, beside
// libvirt's own log of the VM, so a boot that went wrong can be read
// after the fact.
func ConsoleLog(name string) string { return "/var/log/libvirt/qemu/" + name + "-console.log" }

// Args is the virt-install command line for the plan on the node. The
// cloud-init seed is a NoCloud ISO (volume cidata) of the VM's own, on
// a CD-ROM, and not virt-install's --cloud-init: that one makes the
// first boot an install phase, a reboot in which ends the VM (its
// on_reboot is destroy until virt-install, which --noautoconsole has
// already ended, restarts it), so the reboot `osvbng install` asks for
// would leave the VM stopped (tests/80-host-kvm).
func Args(p Plan, node int, disk, seed string) ([]string, error) {
	cpus, err := hostprep.ParseCPUs(p.CPUs)
	if err != nil {
		return nil, err
	}
	pins := make([]string, len(cpus))
	for i, c := range cpus {
		pins[i] = fmt.Sprintf("vcpupin%d.vcpu=%d,vcpupin%d.cpuset=%d", i, i, i, c)
	}
	page := map[string]string{"1G": "hugepages.page.size=1,hugepages.page.unit=G", "2M": "hugepages.page.size=2,hugepages.page.unit=M"}[p.HugepageSize]
	args := []string{
		"--name", p.Name,
		"--import",
		"--osinfo", "detect=on,require=off",
		"--disk", "path=" + disk + ",format=qcow2,bus=virtio",
		"--disk", "path=" + seed + ",device=cdrom,readonly=on",
		"--memory", strconv.Itoa(p.MemoryGB * 1024),
		"--memorybacking", "hugepages=on," + page,
		"--vcpus", strconv.Itoa(len(cpus)),
		"--cputune", strings.Join(pins, ","),
		"--cpu", "host-passthrough",
		"--network", "bridge=" + p.Bridge + ",model=virtio",
		// No graphical console, but a VGA adapter all the same: with
		// none, the kernel's real-mode setup resets the guest the
		// moment GRUB hands over (its BIOS video call has no video
		// BIOS behind it), every boot (#853, proven on the lab's
		// libvirt with and without it).
		"--graphics", "none",
		"--video", "vga",
		"--serial", "pty,log.file=" + ConsoleLog(p.Name),
		"--noautoconsole",
	}
	if node >= 0 {
		args = append(args, "--numatune", fmt.Sprintf("memory.nodeset=%d,memory.mode=strict", node))
	}
	if len(p.Devices) > 0 {
		// An IOMMU inside the guest: osvbng binds an Intel device there
		// to vfio-pci, which needs one, as on any host. The q35
		// machine with interrupt remapping and caching mode, which
		// VFIO needs to map a passed-through device's memory (as
		// tests/lib/host-vm.sh gives its guests).
		args = append(args, "--machine", "q35", "--features", "ioapic.driver=qemu",
			"--iommu", "model=intel,driver.intremap=on,driver.caching_mode=on,driver.aw_bits=48")
	}
	for _, d := range p.Devices {
		args = append(args, "--hostdev", d)
	}
	return args, nil
}

// Create checks the host, copies the image to the VM's disk, grows it
// and defines and starts the VM. A host with a problem is refused
// before anything is written.
func (e Env) Create(ctx context.Context, p Plan, out io.Writer) error {
	node, problems := e.Check(p)
	if len(problems) > 0 {
		return fmt.Errorf("this host cannot run the VM yet:\n  %s", strings.Join(problems, "\n  "))
	}
	key, err := os.ReadFile(e.path(p.SSHKey))
	if err != nil {
		return fmt.Errorf("the SSH key: %w", err)
	}
	disk := filepath.Join(p.DiskDir, p.Name+".qcow2")
	fmt.Fprintf(out, "copying %s to %s\n", p.Image, disk)
	if err := copyFile(e.path(p.Image), e.path(disk)); err != nil {
		return err
	}
	if out, err := e.Sys.Run(ctx, time.Minute, "qemu-img", "resize", disk, fmt.Sprintf("%dG", p.DiskGB)); err != nil {
		return fmt.Errorf("qemu-img resize: %w: %s", err, strings.TrimSpace(string(out)))
	}
	seed := filepath.Join(p.DiskDir, p.Name+"-seed")
	if err := os.MkdirAll(e.path(seed), 0o700); err != nil {
		return err
	}
	ud, md := filepath.Join(seed, "user-data"), filepath.Join(seed, "meta-data")
	if err := os.WriteFile(e.path(ud), []byte(UserData(p.Name, string(key))), 0o600); err != nil {
		return err
	}
	meta := fmt.Sprintf("instance-id: %s\nlocal-hostname: %s\n", p.Name, p.Name)
	if err := os.WriteFile(e.path(md), []byte(meta), 0o600); err != nil {
		return err
	}
	// The NoCloud seed (cloud-init's datasource NoCloud: a filesystem
	// labelled cidata holding user-data and meta-data), made with the
	// xorriso virt-install itself depends on.
	iso := seed + ".iso"
	if o, err := e.Sys.Run(ctx, time.Minute, "xorriso", "-as", "mkisofs", "-quiet", "-o", iso, "-V", "cidata", "-J", "-R", ud, md); err != nil {
		return fmt.Errorf("xorriso: %w: %s", err, strings.TrimSpace(string(o)))
	}
	args, err := Args(p, node, disk, iso)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "creating %s on NUMA node %d\n", p.Name, node)
	if o, err := e.Sys.Run(ctx, 5*time.Minute, "virt-install", args...); err != nil {
		// A VM that was not made leaves nothing of its own: the disk
		// left behind refused the next attempt as a VM made before
		// (osvbng #890). virt-install may have defined the domain
		// before it failed to start it.
		_, _ = e.Sys.Run(ctx, 30*time.Second, "virsh", "undefine", p.Name)
		os.Remove(e.path(disk))
		os.Remove(e.path(iso))
		os.RemoveAll(e.path(seed))
		return fmt.Errorf("virt-install: %w: %s", err, strings.TrimSpace(string(o)))
	}
	mac := ""
	if o, err := e.Sys.Run(ctx, 30*time.Second, "virsh", "domiflist", p.Name); err == nil {
		for _, line := range strings.Split(string(o), "\n") {
			if f := strings.Fields(line); len(f) == 5 && f[2] == p.Bridge {
				mac = f[4]
			}
		}
	}
	fmt.Fprintf(out, "%s is running. Its management interface is on %s with MAC %s and takes its address by DHCP.\n", p.Name, p.Bridge, mac)
	fmt.Fprintf(out, "Log in with your key: ssh osvbng@<its address>, then: sudo osvbng install\n")
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	o, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(o, in); err != nil {
		o.Close()
		return err
	}
	return o.Close()
}
