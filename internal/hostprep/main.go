// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package hostprep

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const usage = `usage: osvbng host prepare --cpus <list> [--hugepages <n> --hugepage-size 2M|1G [--hugepage-node <n>]] [--iommu] [--guest] [--print]
       osvbng host check --cpus <list>
       osvbng host report
  prepare (as root) keeps the kernel's own work off the CPUs a user plane polls on and reserves
  its hugepages, on the kernel command line through GRUB. It serves every way of deploying:
  a box under compose, a Kubernetes node, the hypervisor under a guest (--guest, which also
  prints the pinning the guest is defined with); a packaged host gets the same from osvbng
  install. It changes nothing a second time and never reboots: it says when a reboot is
  needed. --print writes nothing and prints the parameters, for a host without GRUB.
  --cpus is the user plane's CPUs (a list like 2-5), never CPU 0; the hyperthreads that share
  their cores are isolated with them. --iommu is for a port bound to vfio-pci.
  check reads the running kernel and prints what it does not meet for those CPUs. It exits 0
  on a prepared host and 1 with findings.
  --hugepage-node reserves the pages on one NUMA node, the one a guest's NICs are on.
  report prints what this host is, a line a fact, and changes nothing: virtualisation and the
  IOMMU, hyperthreading, each NUMA node's CPUs, free memory and free hugepages, and the kernel's
  memory housekeeping that stalls a dataplane (transparent hugepages, KSM, NUMA balancing).
`

// DropIn is where the parameters are written and what GRUB reads
// them from: a file of its own, so nothing of the host's is edited.
const DropIn = "/etc/default/grub.d/osvbng.cfg"

// System runs a command; hostupdate's Exec on a host, a recorder in a
// test.
type System interface {
	Run(ctx context.Context, timeout time.Duration, name string, args ...string) ([]byte, error)
}

// Env is the host a command acts on.
type Env struct {
	Sys  System
	Root string
}

// DropInContent is the drop-in for a command line.
func DropInContent(params []string) string {
	return "# Written by osvbng: the user plane's CPUs and hugepages (osvbng host prepare).\n" +
		"GRUB_CMDLINE_LINUX_DEFAULT=\"$GRUB_CMDLINE_LINUX_DEFAULT " + strings.Join(params, " ") + "\"\n"
}

// Write puts the parameters in GRUB's drop-in and regenerates its
// configuration, and reports whether anything changed. A drop-in that
// already says the same is left alone (HOST-11).
func (e Env) Write(ctx context.Context, params []string) (changed bool, err error) {
	full := filepath.Join(e.Root, DropIn)
	want := DropInContent(params)
	if have, err := os.ReadFile(full); err == nil && string(have) == want {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return false, err
	}
	if err := os.WriteFile(full, []byte(want), 0o644); err != nil {
		return false, err
	}
	if out, err := e.Sys.Run(ctx, time.Minute, "update-grub"); err != nil {
		return false, fmt.Errorf("update-grub: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return true, nil
}

// Main is `osvbng host`.
func Main(ctx context.Context, env Env, args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 && args[0] == "report" {
		for _, line := range (Host{Root: env.Root}).Report() {
			fmt.Fprintln(stdout, line)
		}
		return 0
	}
	if len(args) == 0 || (args[0] != "prepare" && args[0] != "check") {
		fmt.Fprint(stderr, usage)
		return 2
	}
	fs := flag.NewFlagSet("osvbng host "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	plan := Plan{}
	fs.StringVar(&plan.CPUs, "cpus", "", "")
	var guest, print bool
	if args[0] == "prepare" {
		fs.IntVar(&plan.Hugepages, "hugepages", 0, "")
		fs.StringVar(&plan.HugepageSize, "hugepage-size", "2M", "")
		fs.Func("hugepage-node", "", func(v string) error {
			node, err := strconv.Atoi(v)
			if err != nil || node < 0 {
				return fmt.Errorf("not a NUMA node: %q", v)
			}
			plan.HugepageNode = &node
			return nil
		})
		fs.BoolVar(&plan.IOMMU, "iommu", false, "")
		fs.BoolVar(&guest, "guest", false, "")
		fs.BoolVar(&print, "print", false, "")
	}
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() != 0 || plan.CPUs == "" || (plan.HugepageSize != "2M" && plan.HugepageSize != "1G" && args[0] == "prepare") {
		fmt.Fprint(stderr, usage)
		return 2
	}
	h := Host{Root: env.Root}
	if args[0] == "check" {
		cpus, err := ParseCPUs(plan.CPUs)
		if err != nil {
			fmt.Fprintln(stderr, "osvbng host check:", err)
			return 2
		}
		findings := h.Check(cpus)
		if len(findings) == 0 {
			fmt.Fprintf(stdout, "CPUs %s are prepared for a user plane.\n", FormatCPUs(cpus))
			return 0
		}
		for _, f := range findings {
			fmt.Fprintf(stdout, "%s: %s\n", f.Code, f.Detail)
		}
		fmt.Fprintf(stdout, "Prepare this host: osvbng host prepare --cpus %s\n", plan.CPUs)
		return 1
	}
	if err := prepare(ctx, env, h, plan, guest, print, stdout); err != nil {
		fmt.Fprintln(stderr, "osvbng host prepare:", err)
		return 1
	}
	return 0
}

func prepare(ctx context.Context, env Env, h Host, plan Plan, guest, print bool, out io.Writer) error {
	params, err := h.Params(plan)
	if err != nil {
		return err
	}
	line := strings.Join(params, " ")
	// HOST-12: only GRUB is written. Any other boot loader gets the
	// line to add by its own means; guessing at one is how a host
	// stops booting.
	if _, err := os.Stat(filepath.Join(env.Root, "/etc/default/grub")); err != nil && !print {
		return fmt.Errorf("this host has no /etc/default/grub, so nothing was written: add these to its kernel command line by its own boot loader's means, then reboot\n  %s", line)
	}
	if print {
		fmt.Fprintln(out, line)
	} else {
		changed, err := env.Write(ctx, params)
		if err != nil {
			return err
		}
		if changed {
			fmt.Fprintf(out, "Wrote %s: %s\n", DropIn, line)
		} else {
			fmt.Fprintf(out, "%s already says: %s\n", DropIn, line)
		}
		if missing := h.Booted(params); len(missing) > 0 {
			fmt.Fprintf(out, "Reboot this host: the running kernel was started without %s.\n", strings.Join(missing, " "))
		} else {
			fmt.Fprintln(out, "The running kernel was started with all of it: nothing more to do.")
		}
	}
	if guest {
		cpus, _ := ParseCPUs(plan.CPUs) // Params accepted the list
		fmt.Fprint(out, guestStanza(h, cpus, plan))
	}
	return nil
}

// guestStanza is the part of a libvirt domain that puts a guest's
// virtual CPUs on the CPUs prepared, one each, and its memory on
// hugepages that are never swapped or shared (HOST-9; libvirt's
// domain format, "CPU Tuning" and "Memory Backing"). The emulator's
// own threads go to the host's CPUs. It is printed, never applied:
// the guest is defined by whoever runs the hypervisor.
func guestStanza(h Host, cpus []int, plan Plan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\nDefine the guest with %d virtual CPUs and, in its libvirt domain:\n\n", len(cpus))
	fmt.Fprintf(&b, "  <vcpu placement='static'>%d</vcpu>\n  <cputune>\n", len(cpus))
	for i, c := range cpus {
		fmt.Fprintf(&b, "    <vcpupin vcpu='%d' cpuset='%d'/>\n", i, c)
	}
	taken := map[int]bool{}
	for _, c := range h.WithSiblings(cpus) {
		taken[c] = true
	}
	var rest []int
	for _, c := range h.cpus("/sys/devices/system/cpu/present") {
		if !taken[c] {
			rest = append(rest, c)
		}
	}
	if len(rest) > 0 {
		fmt.Fprintf(&b, "    <emulatorpin cpuset='%s'/>\n", FormatCPUs(rest))
	}
	b.WriteString("  </cputune>\n")
	if plan.Hugepages > 0 {
		unit := map[string]string{"2M": "2048", "1G": "1048576"}[plan.HugepageSize]
		fmt.Fprintf(&b, "  <memoryBacking>\n    <hugepages><page size='%s' unit='KiB'/></hugepages>\n    <locked/>\n    <nosharepages/>\n  </memoryBacking>\n", unit)
	}
	b.WriteString("  <cpu mode='host-passthrough'/>\n\nInside the guest, prepare its own kernel the same way for the CPUs VPP runs on.\n")
	return b.String()
}
