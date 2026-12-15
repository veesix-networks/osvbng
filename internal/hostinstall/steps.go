// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package hostinstall

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/veesix-networks/osvbng/internal/bundle"
	"github.com/veesix-networks/osvbng/internal/hostupdate"
)

// Installer holds what the steps act on. Root is prepended to every
// path the steps read or write ("" on a real host), and every command
// goes through Sys, so the steps run whole against a temporary tree
// and a scripted host.
type Installer struct {
	Sys    hostupdate.System
	Root   string
	Bundle string
	Keys   []ed25519.PublicKey
	// Base and Arch are this host's ("debian13", "amd64").
	Base, Arch string
	Updater    *hostupdate.Updater
	Answers    *Answers
	// RebootNeeded is set by the host preparation when the kernel
	// command line it wrote is not the one the host booted with.
	RebootNeeded bool
	// PackagesOnly is the run a machine image is made with (ADR 0098
	// point 10): there are no answers yet, and the package step
	// installs both roles' packages, since the image does not know
	// which the host started from it will take.
	PackagesOnly bool
}

func (in *Installer) path(p string) string { return filepath.Join(in.Root, p) }

// The limits of the steps. apt reaches the distribution's archive, so
// its steps get the longest; nothing waits without one (INS-1).
const (
	checkLimit    = 2 * time.Minute
	packagesLimit = 20 * time.Minute
	settingsLimit = time.Minute
	hostLimit     = 5 * time.Minute
	servicesLimit = 3 * time.Minute
	cmdLimit      = time.Minute
	aptLimit      = 15 * time.Minute
)

// stepPackages is the one step a packages-only run leaves done.
const stepPackages = "install the packages"

// Steps are the install, in order. Each is safe to run again. The
// first two are the packages-only run.
func (in *Installer) Steps() []Step {
	return []Step{
		{"check the host and the bundle", checkLimit, in.check},
		{stepPackages, packagesLimit, in.packages},
		{"write the node's settings", settingsLimit, in.settings},
		{"prepare the host", hostLimit, in.prepare},
		{"start the services", servicesLimit, in.services},
	}
}

func (in *Installer) run(ctx context.Context, limit time.Duration, name string, args ...string) error {
	out, err := in.Sys.Run(ctx, limit, name, args...)
	if err != nil {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if len(lines) > 6 {
			lines = lines[len(lines)-6:]
		}
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.Join(lines, "\n"))
	}
	return nil
}

// check refuses what the later steps would fail on, before anything
// is changed: not root, a bundle that does not verify or is for
// another distribution, a port the install cannot prepare.
func (in *Installer) check(ctx context.Context) error {
	out, err := in.Sys.Run(ctx, cmdLimit, "id", "-u")
	if err != nil || strings.TrimSpace(string(out)) != "0" {
		return errors.New("run `osvbng install` as root")
	}
	if err := bundle.Verify(in.Bundle, in.Keys); err != nil {
		return err
	}
	m, err := in.extract()
	if err != nil {
		return err
	}
	if m.Base != in.Base || m.Arch != in.Arch {
		return fmt.Errorf("the bundle is for %s %s, this host is %s %s", m.Base, m.Arch, in.Base, in.Arch)
	}
	for _, p := range in.Answers.Ports {
		if p.Kind != KindDPDK {
			if _, err := os.Stat(in.path("/sys/class/net/" + p.Device)); err != nil {
				return fmt.Errorf("port %s: this host has no interface %s", p.Role, p.Device)
			}
			continue
		}
		driver, err := os.Readlink(in.path("/sys/bus/pci/devices/" + p.Device + "/driver"))
		if err != nil {
			return fmt.Errorf("port %s: this host has no PCI device %s bound to a driver", p.Role, p.Device)
		}
		// A ConnectX port stays on its kernel driver, and the unit
		// binds an Intel one to vfio-pci at its start (one bound
		// already is taken as it is). Any other device is not one
		// osvbng runs under DPDK.
		if d := filepath.Base(driver); d != "vfio-pci" && !dpdkDrivers[d] {
			return fmt.Errorf("port %s: %s is on the %s driver, which osvbng does not run under DPDK; name it as a kernel interface",
				p.Role, p.Device, d)
		}
	}
	return nil
}

// extract unpacks the bundle under the updater's state directory and
// returns its manifest.
func (in *Installer) extract() (*bundle.Manifest, error) {
	c, err := in.contents()
	if err != nil {
		return nil, err
	}
	return c.Manifest, nil
}

func (in *Installer) contents() (*bundle.Contents, error) {
	dir := filepath.Join(in.Updater.StateDir, "install")
	os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return bundle.Extract(in.Bundle, dir)
}

// packages installs this role's debs with apt, which takes their
// dependencies from the distribution. VPP's and FRR's own units are
// masked first so their packages start nothing (ADR 0098 point 2),
// and the bundle is kept as the host's current one.
func (in *Installer) packages(ctx context.Context) error {
	c, err := in.contents()
	if err != nil {
		return err
	}
	hasCP, hasUP := in.Answers.hasCP(), in.Answers.hasUP()
	if in.PackagesOnly {
		hasCP, hasUP = true, true
	}
	if hasUP {
		if err := in.run(ctx, cmdLimit, "systemctl", "mask", "vpp.service", "frr.service"); err != nil {
			return err
		}
	}
	args := []string{"install", "-y", "--no-install-recommends"}
	for _, p := range c.Manifest.Packages {
		if mine(p.Name, hasCP, hasUP) {
			args = append(args, c.Deb(p))
		}
	}
	if err := in.run(ctx, aptLimit, "apt-get", "update"); err != nil {
		return err
	}
	if err := in.run(ctx, aptLimit, "apt-get", args...); err != nil {
		return err
	}
	if err := in.run(ctx, cmdLimit, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	return in.Updater.KeepInstalled(in.Bundle)
}

// mine says whether a package of the bundle belongs on a host with
// these roles: the command always, the control plane's own package,
// and everything else for a user plane.
func mine(name string, hasCP, hasUP bool) bool {
	switch name {
	case "osvbng":
		return true
	case "osvbng-cp":
		return hasCP
	}
	return hasUP
}

// shed removes the program a host does not run. A host started from
// a machine image holds both roles' packages, and `osvbng update`
// reads a host's role from which of the two dpkg holds: a control
// plane alone that kept osvbng-up would be told to restart an agent
// it never ran, and the reverse. VPP's and FRR's packages stay, masked
// and never started. On a host installed from the bundle there is
// nothing to remove and no command runs.
func (in *Installer) shed(ctx context.Context) error {
	a := in.Answers
	var gone []string
	for _, name := range []string{"osvbng-cp", "osvbng-up", "osvbng-dataplane"} {
		if mine(name, a.hasCP(), a.hasUP()) {
			continue
		}
		out, _ := in.Sys.Run(ctx, cmdLimit, "dpkg-query", "-W", "-f", "${db:Status-Status}", name)
		if strings.TrimSpace(string(out)) == "installed" {
			gone = append(gone, name)
		}
	}
	if len(gone) == 0 {
		return nil
	}
	return in.run(ctx, aptLimit, "apt-get", append([]string{"remove", "-y"}, gone...)...)
}

// settings writes the two environment files and the user plane's CPU
// affinity from the answers. The files are written whole: they are
// this command's, and a rerun writes the same thing.
func (in *Installer) settings(ctx context.Context) error {
	if err := in.shed(ctx); err != nil {
		return err
	}
	a := in.Answers
	if a.Role == RoleCP {
		// A control plane with its user planes elsewhere listens where
		// they reach it. The SCi and the CPRi carry no TLS yet, which
		// the question said; gNMI stays on loopback.
		env := fmt.Sprintf("OSVBNG_CP_ARGS=\"-listen=%s:9500 -cpri-listen=%s:9501 -gnmi-listen=127.0.0.1:9339 -gnmi-insecure-loopback -data=/var/lib/osvbng-cp -shard=shard-0 -redis=127.0.0.1:6379 -log-level=info\"\n", a.CP, a.CP)
		if err := in.write("/etc/osvbng/cp.env", env); err != nil {
			return err
		}
	}
	if !a.hasUP() {
		return nil
	}
	cp := "127.0.0.1"
	if a.Role == RoleUP {
		cp = a.CP
	}
	// One binding a role, its devices joined by "+" when it has
	// several (ADR 0111 point 1), in the order the answers give them.
	var roles []string
	devices := map[string][]string{}
	kindOf := map[string]string{}
	for _, p := range a.Ports {
		if _, ok := devices[p.Role]; !ok {
			roles = append(roles, p.Role)
		}
		devices[p.Role] = append(devices[p.Role], p.Device)
		kindOf[p.Role] = p.Kind
	}
	var dpdk, kernel []string
	for _, role := range roles {
		joined := strings.Join(devices[role], "+")
		if kindOf[role] == KindDPDK {
			dpdk = append(dpdk, role+":"+joined)
		} else {
			kernel = append(kernel, joined+":"+role)
		}
	}
	size, bytes := "", ""
	if a.Hugepages > 0 {
		unit := map[string]int{"2M": 2 << 20, "1G": 1 << 30}[a.HugepageSize]
		size, bytes = a.HugepageSize, fmt.Sprint(a.Hugepages*unit)
	}
	env := fmt.Sprintf("# Written by `osvbng install`; deploy/box/env.example describes each.\n"+
		"OSVBNG_CP=%s:9500\nOSVBNG_CPRI=%s:9501\nOSVBNG_NODE_ID=%s\nOSVBNG_LOGICAL_UP=%s\n"+
		"OSVBNG_DPDK_PORTS=%s\nOSVBNG_HOST_PORTS=%s\nOSVBNG_HUGEPAGE_SIZE=%s\nOSVBNG_HUGEPAGES=%s\nOSVBNG_LOG_LEVEL=info\n",
		cp, cp, a.NodeID, a.LogicalUP, strings.Join(dpdk, ";"), strings.Join(kernel, ";"), size, bytes)
	if err := in.write("/etc/osvbng/up.env", env); err != nil {
		return err
	}
	// systemd's CPUAffinity takes the list with spaces or commas and
	// ranges as written.
	return in.write("/etc/systemd/system/osvbng-up.service.d/cpus.conf", "[Service]\nCPUAffinity="+a.CPUs+"\n")
}

func (in *Installer) write(path, content string) error {
	full := in.path(path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	return os.WriteFile(full, []byte(content), 0o644)
}

// modules are the kernel modules the DPDK ports need loaded, now and
// at boot: the verbs modules for a ConnectX port, vfio-pci for every
// other, in that order and each once.
func (in *Installer) modules() []string {
	var verbs, vfio bool
	for _, p := range in.Answers.Ports {
		if p.Kind != KindDPDK {
			continue
		}
		driver, _ := os.Readlink(in.path("/sys/bus/pci/devices/" + p.Device + "/driver"))
		if filepath.Base(driver) == mlx5 {
			verbs = true
		} else {
			vfio = true
		}
	}
	var out []string
	if verbs {
		out = append(out, "mlx5_ib", "ib_uverbs")
	}
	if vfio {
		out = append(out, "vfio-pci")
	}
	return out
}

// prepare does what a user plane needs of the host (deploy/box
// README): its CPUs kept from the host and hugepages reserved, on the
// kernel command line through a GRUB drop-in, and the modules its
// DPDK ports need. A port on vfio-pci also needs the IOMMU on, in
// passthrough mode so the host's own drivers keep their speed (as
// osvbng-dut sets up a lab node; intel_iommu is ignored where the
// IOMMU is AMD's, which is on by default). The binding itself is the unit's,
// at every start (deploy/deb/bind-dpdk-ports.sh). A command line that
// is not the booted one needs a reboot, which the summary says.
//
// isolcpus keeps the scheduler's tasks off the CPUs and not the
// kernel's own work: a polling worker never idles, so the timers of
// the idle CPUs expire on its CPU and their chores run there, 4 ms at
// a time, longer than a receive queue lasts. nohz_full and rcu_nocbs
// on the same CPUs take that work away (ADR 0098's amendment of
// 2026-12-15, measured in context/design/load.md).
func (in *Installer) prepare(ctx context.Context) error {
	a := in.Answers
	if !a.hasUP() {
		return nil
	}
	want := []string{"isolcpus=" + a.CPUs, "nohz_full=" + a.CPUs, "rcu_nocbs=" + a.CPUs}
	if a.Hugepages > 0 {
		want = append(want, "default_hugepagesz="+a.HugepageSize, "hugepagesz="+a.HugepageSize, fmt.Sprintf("hugepages=%d", a.Hugepages))
	}
	modules := in.modules()
	if len(modules) > 0 && modules[len(modules)-1] == "vfio-pci" {
		want = append(want, "intel_iommu=on", "iommu=pt")
	}
	drop := "# Written by `osvbng install`: the user plane's CPUs and hugepages.\n" +
		"GRUB_CMDLINE_LINUX_DEFAULT=\"$GRUB_CMDLINE_LINUX_DEFAULT " + strings.Join(want, " ") + "\"\n"
	if err := in.write("/etc/default/grub.d/osvbng.cfg", drop); err != nil {
		return err
	}
	if err := in.run(ctx, hostLimit, "update-grub"); err != nil {
		return err
	}
	booted, _ := os.ReadFile(in.path("/proc/cmdline"))
	have := map[string]bool{}
	for _, f := range strings.Fields(string(booted)) {
		have[f] = true
	}
	for _, w := range want {
		if !have[w] {
			in.RebootNeeded = true
		}
	}
	if len(modules) == 0 {
		return nil
	}
	if err := in.write("/etc/modules-load.d/osvbng.conf", strings.Join(modules, "\n")+"\n"); err != nil {
		return err
	}
	return in.run(ctx, cmdLimit, "modprobe", append([]string{"-a"}, modules...)...)
}

// services starts the control plane and waits for it to be healthy.
// The user plane is enabled and not started: VPP is launched with the
// workers and buffers of the configuration, so its first start
// follows the first commit (or the reboot the preparation asked for).
func (in *Installer) services(ctx context.Context) error {
	a := in.Answers
	if a.hasCP() {
		if err := in.run(ctx, servicesLimit, "systemctl", "enable", "--now", "redis-server.service", "osvbng-cp.service"); err != nil {
			return err
		}
		if err := in.Updater.WaitControlPlane(ctx); err != nil {
			return err
		}
	}
	if a.hasUP() {
		return in.run(ctx, cmdLimit, "systemctl", "enable", "osvbng-up.service")
	}
	return nil
}
