// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package hostvm

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/veesix-networks/osvbng/internal/hostprep"
)

const usage = `usage: osvbng vm check  --name <name> --image <qcow2> --cpus <list> --memory <GB> --bridge <bridge> [--device <pci>]...
       osvbng vm create --name <name> --image <qcow2> --cpus <list> --memory <GB> --bridge <bridge> --ssh-key <file.pub> [--device <pci>]...
  On a KVM host prepared by osvbng host prepare, as root. check says what the host lacks for the
  VM and changes nothing; create checks the same, then makes and starts the VM from the release's
  image: one vCPU pinned to each of --cpus, its memory on hugepages of the NUMA node its devices are
  on, each --device (a NIC or a virtual function) passed through, its management interface on
  --bridge, and --ssh-key on its osvbng user.
  --hugepage-size 1G|2M (1G)   --disk <GB> (20)   --disk-dir <dir> (/var/lib/libvirt/images)
       osvbng vm devices
       osvbng vm cpus [--device <pci>]... [--count <n>]
  devices lists the host's network devices: address, interface, driver, NUMA node, link, the
  virtual functions made of those it offers, the function a virtual one is of, and whether the
  host uses it. cpus proposes the CPUs a VM with those devices is pinned to: the CPUs of their
  NUMA node, without CPU 0's core, the first --count of them when one is given.
`

type devices []string

func (d *devices) String() string     { return strings.Join(*d, ",") }
func (d *devices) Set(v string) error { *d = append(*d, strings.ToLower(v)); return nil }

// discover is `osvbng vm devices` and `osvbng vm cpus`: what the host
// has, for an operator or the host's setup script to choose from.
func discover(ctx context.Context, env Env, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("osvbng vm "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	var devs devices
	count := fs.Int("count", 0, "")
	fs.Var(&devs, "device", "")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 || (args[0] == "devices" && (len(devs) > 0 || *count != 0)) {
		fmt.Fprint(stderr, usage)
		return 2
	}
	if args[0] == "devices" {
		printDevices(stdout, env.Devices(ctx))
		return 0
	}
	node, cpus, err := env.Propose(devs, *count)
	if err != nil {
		fmt.Fprintln(stderr, "osvbng vm cpus:", err)
		return 1
	}
	fmt.Fprintf(stdout, "node=%d cpus=%s\n", node, hostprep.FormatCPUs(cpus))
	return 0
}

// Main is `osvbng vm`.
func Main(ctx context.Context, env Env, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && (args[0] == "devices" || args[0] == "cpus") {
		return discover(ctx, env, args, stdout, stderr)
	}
	if len(args) == 0 || (args[0] != "check" && args[0] != "create") {
		fmt.Fprint(stderr, usage)
		return 2
	}
	fs := flag.NewFlagSet("osvbng vm "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	p := Plan{}
	var devs devices
	fs.StringVar(&p.Name, "name", "", "")
	fs.StringVar(&p.Image, "image", "", "")
	fs.StringVar(&p.CPUs, "cpus", "", "")
	fs.IntVar(&p.MemoryGB, "memory", 0, "")
	fs.StringVar(&p.HugepageSize, "hugepage-size", "1G", "")
	fs.StringVar(&p.Bridge, "bridge", "", "")
	fs.StringVar(&p.SSHKey, "ssh-key", "", "")
	fs.IntVar(&p.DiskGB, "disk", 20, "")
	fs.StringVar(&p.DiskDir, "disk-dir", "/var/lib/libvirt/images", "")
	fs.Var(&devs, "device", "")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	p.Devices = devs
	if fs.NArg() != 0 || p.Name == "" || p.Image == "" || p.CPUs == "" || p.MemoryGB < 1 || p.Bridge == "" ||
		(args[0] == "create" && p.SSHKey == "") {
		fmt.Fprint(stderr, usage)
		return 2
	}
	if args[0] == "check" {
		node, problems := env.Check(p)
		if len(problems) == 0 {
			fmt.Fprintf(stdout, "This host can run %s on NUMA node %d.\n", p.Name, node)
			return 0
		}
		for _, pr := range problems {
			fmt.Fprintln(stdout, pr)
		}
		return 1
	}
	if out, err := env.Sys.Run(ctx, 10*time.Second, "id", "-u"); err != nil || strings.TrimSpace(string(out)) != "0" {
		fmt.Fprintln(stderr, "osvbng vm create: run as root")
		return 1
	}
	if err := env.Create(ctx, p, stdout); err != nil {
		fmt.Fprintln(stderr, "osvbng vm create:", err)
		return 1
	}
	return 0
}
