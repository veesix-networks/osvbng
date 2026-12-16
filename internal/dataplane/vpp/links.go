// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/kernelnet"
)

// The link state of a logical port is what TR-459 4.4.7 and 4.5.47.4
// let a member act on without the CP, and what R-35 and R-117 make it
// report as soon as it changes (ADR 0038 point 9). This driver's ports
// are af_packet interfaces over kernel interfaces, and VPP's own link
// flag on such an interface is its admin state (af_packet device.c
// sets LINK_UP from admin up and never reads the carrier), so the
// kernel is the one truth: the port's link is the kernel interface's
// IFF_RUNNING, read once when the port is established and followed
// over netlink for the life of the attachment. A port with no kernel
// interface under it (the static Parents stand-in) has no link source;
// it is reported as nothing and a group that must track it is refused.
// A port VPP owns outright (a DPDK device) takes its link from VPP's
// interface events the day such a port exists; the table below is
// where that second source lands.

// linkSource is the kernel side of the host ports, in the agent's own
// namespace (where af_packet opened them, not the mirror's).
type linkSource interface {
	WatchLinks(ctx context.Context, fn func(kernelnet.LinkEvent))
	Close()
}

// openLinks is a variable so a test drives portLinkChanged without a
// netlink socket.
var openLinks = func() (linkSource, error) { return kernelnet.Open("") }

// hostInterfaceLink reads the kernel interface's link once; a variable
// so a test establishes a host port without the interface.
var hostInterfaceLink = func(ifname string) (bool, error) {
	ifi, err := net.InterfaceByName(ifname)
	if err != nil {
		return false, fmt.Errorf("kernel link: %w", err)
	}
	return ifi.Flags&net.FlagRunning != 0, nil
}

// seedLink records a host port's link as it is when the port is
// established, before the watch delivers a change; the groups are not
// adopted yet at that point, so nothing follows it.
func (d *Driver) seedLink(ifname, role string) error {
	up, err := hostInterfaceLink(ifname)
	if err != nil {
		return fmt.Errorf("host port %s (%s): %w", ifname, role, err)
	}
	d.linkMu.Lock()
	d.links[role] = up
	d.linkMu.Unlock()
	return nil
}

// watchLinks follows the host ports' kernel links for the life of the
// attachment. A change reaches portLinkChanged on the watch's own
// goroutine; the listing the watch starts with re-seeds every port, so
// a change between the seed and the subscription is not missed.
func (d *Driver) watchLinks(ctx context.Context) {
	hostMembers := slices.ContainsFunc(d.cfg.Aggregates, func(a aggregate) bool { return !a.DPDK })
	if len(d.cfg.HostPorts) == 0 && !hostMembers {
		return
	}
	src, err := openLinks()
	if err != nil {
		d.log.Error("port links cannot be followed, port status and tracking are off", "err", err)
		return
	}
	go func() {
		defer src.Close()
		src.WatchLinks(ctx, func(ev kernelnet.LinkEvent) {
			if role, ok := d.cfg.HostPorts[ev.Name]; ok {
				d.portLinkChanged(role, ev.Up)
				return
			}
			// A kernel interface that is a member of an aggregated
			// role: its carrier feeds the port's link (aggregate.go).
			d.aggHostLink(ev.Name, ev.Up)
		})
	}()
}

// portLinkChanged is where a port event lands (ADR 0038 point 9). The
// CP is told first (R-117; 4.4.7: the member notifies the CP before
// it acts), then every group on the port is brought to the state the
// link now dictates.
func (d *Driver) portLinkChanged(port string, up bool) {
	d.linkMu.Lock()
	prev, known := d.links[port]
	d.links[port] = up
	d.linkMu.Unlock()
	if known && prev == up {
		return
	}
	d.log.Info("port link", "port", port, "up", up)
	if d.cfg.OnPortChange != nil {
		d.cfg.OnPortChange()
	}
	d.followPort(port)
}

// portsDown is the subset of ports whose link is known to be down; a
// port with no link source counts as up, as it always has.
func (d *Driver) portsDown(ports []string) []string {
	d.linkMu.RLock()
	defer d.linkMu.RUnlock()
	var down []string
	for _, p := range ports {
		if up, ok := d.links[p]; ok && !up {
			down = append(down, p)
		}
	}
	return down
}

// linkKnown reports whether every port has a link source.
func (d *Driver) linkKnown(ports []string) bool {
	d.linkMu.RLock()
	defer d.linkMu.RUnlock()
	for _, p := range ports {
		if _, ok := d.links[p]; !ok {
			return false
		}
	}
	return true
}

// PortStatuses is the link of every port this driver has a source for
// (TR-459 R-35, R-117), carried in StatusReport, and every terminator
// under its id the same way, since a group's logical port may be one
// and the CP reads every logical port of a group before it promotes
// (ADR 0067 point 2; terminatorStatuses).
func (d *Driver) PortStatuses() []*upv1.PortStatus {
	d.linkMu.RLock()
	out := make([]*upv1.PortStatus, 0, len(d.links))
	for p, up := range d.links {
		out = append(out, &upv1.PortStatus{Port: p, LinkUp: up})
	}
	d.linkMu.RUnlock()
	// An aggregated port's members, by position (ADR 0111, AGG-11).
	for _, ps := range out {
		ps.Members = d.aggMembers(ps.Port)
	}
	out = append(out, d.circuits.terminatorStatuses(d.evpnIDs())...)
	slices.SortFunc(out, func(a, b *upv1.PortStatus) int { return strings.Compare(a.Port, b.Port) })
	return out
}
