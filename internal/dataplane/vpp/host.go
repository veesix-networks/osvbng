// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"slices"

	"github.com/veesix-networks/osvbng/internal/hostprep"
)

// hostKernel is the kernel the driver's VPP runs on; a variable so a
// test reads a tree of files.
var hostKernel = hostprep.Host{}

// pollingCPUs is the CPUs of a launch that poll the NIC and so must
// never be taken from their thread (ADR 0113 point 5): the workers', or
// with no worker the main thread's, which then forwards.
func pollingCPUs(cpus []int, mainCore int, workers []int) []int {
	if len(workers) == 0 && mainCore < len(cpus) {
		return []int{cpus[mainCore]}
	}
	return workers
}

// lifeWorkers is the CPUs the running dataplane's workers are on.
func (d *Driver) lifeWorkers(cpus []int, workers uint32) []int {
	d.launchMu.Lock()
	defer d.launchMu.Unlock()
	if ls := d.launched; ls != nil && ls.Workers == workers {
		return ls.workersOn(cpus, d.cfg.Launch.MainCore)
	}
	return firstWorkers(cpus, d.cfg.Launch.MainCore, int(workers))
}

// checkHost reads the kernel for the CPUs this dataplane life polls
// on and keeps what it lacks (HOST-13), one warning a finding. It is
// run once a life: the conditions are the boot's and do not change
// under a running VPP. The user plane runs whatever it finds; a lab
// and a guest on kernel interfaces are unprepared on purpose.
func (d *Driver) checkHost(workers uint32) {
	cpus, err := d.cfg.Launch.cpus()
	if err != nil { // covskip: agentAffinity fails only as marked there
		return
	}
	var codes []string
	polling := pollingCPUs(cpus, d.cfg.Launch.MainCore, d.lifeWorkers(cpus, workers))
	for _, f := range hostKernel.Check(polling) {
		d.log.Warn("host not prepared", "finding", f.Code, "detail", f.Detail, "fix", "osvbng host prepare, docs/deploy/host.md")
		codes = append(codes, f.Code)
	}
	var pci []string
	for _, p := range d.cfg.Launch.DPDK {
		if p.PCI != "" {
			pci = append(pci, p.PCI)
		}
	}
	for _, f := range hostKernel.Sockets(polling, pci) {
		d.log.Warn("workers and ports are on different sockets", "finding", f.Code, "detail", f.Detail, "fix", "give the user plane CPUs of its cards' sockets, docs/hardware/cpus.md")
		if !slices.Contains(codes, f.Code) {
			codes = append(codes, f.Code)
		}
	}
	d.launchMu.Lock()
	asked := uint32(0)
	if d.launched != nil {
		asked = d.launched.Asked
	}
	d.launchMu.Unlock()
	if asked > workers {
		d.log.Warn("fewer workers than configured", "finding", hostprep.FewerWorkers, "configured", asked, "running", workers, "cpus", formatCPUList(cpus),
			"fix", "give the user plane more CPUs of its cards' sockets, or set workers to AUTO")
		codes = append(codes, hostprep.FewerWorkers)
	}
	d.launchMu.Lock()
	d.hostFindings = codes
	d.launchMu.Unlock()
}

// HostFindings is what the host lacks for this dataplane life's
// polling CPUs, as hostprep's codes, carried in every StatusReport
// (contract v0.25). Empty on a prepared host, and for a VPP the
// driver did not launch and has no record of, whose CPUs it does not
// know.
func (d *Driver) HostFindings() []string {
	d.launchMu.Lock()
	defer d.launchMu.Unlock()
	return append([]string(nil), d.hostFindings...)
}
