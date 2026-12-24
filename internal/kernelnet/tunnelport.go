// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package kernelnet

import (
	"errors"
	"fmt"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// A ConnectX card reads the L2TP header (ADR 0131, context/research/
// l2tp-one-tunnel-every-worker.md). Every call of one L2TPv2 tunnel
// has the tunnel's addresses and ports, so a card gives one receive
// queue the tunnel; what differs is the session id, whose top bits
// say which worker a call's data is for. A ConnectX matches nothing
// in a UDP payload by offset, but it parses a VXLAN header behind a
// UDP port its firmware holds as a VXLAN port, and a VXLAN header's
// VNI is the octets the ids are in, which the dataplane's rules then
// match. The kernel gives the firmware a port when a vxlan device
// with that destination port comes up, so this makes one: it carries
// no traffic and has no address, and exists for its port alone.
// Without it the card's rules match nothing and the dataplane hands
// each call to its worker itself.

// L2TPPortDevice is the vxlan device's name.
const L2TPPortDevice = "osvbng-l2tp"

// l2tpPort is rfc2661 8.1's UDP port.
const l2tpPort = 1701

// The netlink calls, variables so a test proves the steps without a
// kernel.
var (
	linkByName = netlink.LinkByName
	linkAdd    = netlink.LinkAdd
	linkSetUp  = netlink.LinkSetUp
)

// RegisterL2TPPort has the kernel give UDP port 1701 to every card of
// this network namespace that takes VXLAN ports, by a vxlan device
// held up. The device outlives the caller, as the dataplane it serves
// does; one already there is brought up and left. The kernel's own
// vxlan receive opens a socket on the port, so a host on which
// something else has UDP 1701 refuses it, and the caller goes on
// without.
func RegisterL2TPPort() error {
	link, err := linkByName(L2TPPortDevice)
	if err != nil {
		var missing netlink.LinkNotFoundError
		if !errors.As(err, &missing) {
			return fmt.Errorf("interface %s: %w", L2TPPortDevice, err)
		}
		// FlowBased: a device of no one VNI, which is all a device
		// made for its port needs.
		link = &netlink.Vxlan{
			LinkAttrs: netlink.LinkAttrs{Name: L2TPPortDevice},
			Port:      l2tpPort,
			FlowBased: true,
		}
		if err := linkAdd(link); err != nil && !errors.Is(err, unix.EEXIST) {
			return fmt.Errorf("interface %s: a vxlan device on UDP port %d: %w", L2TPPortDevice, l2tpPort, err)
		}
	}
	if err := linkSetUp(link); err != nil {
		return fmt.Errorf("interface %s: up: %w", L2TPPortDevice, err)
	}
	return nil
}
