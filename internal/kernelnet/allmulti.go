// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package kernelnet

import (
	"fmt"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// SetAllMulticast puts a kernel interface in all-multicast and reports
// whether it had to: one that is in it already is not touched (rule 12).
//
// It is for a ConnectX port a user plane drives through DPDK (osvbng
// #992). The port stays on the kernel's driver, and the card's own
// switch, which it runs once the port has virtual functions, delivers
// a multicast frame by what each function and the port itself asked
// the kernel for. All-multicast asked through DPDK is a rule of the
// port's own receive tables, behind that switch. So when a function of
// the port is in all-multicast, the switch gives a group nobody joined
// to that function alone, and the user plane on the port never sees an
// IPv6 neighbour solicitation for its own address: measured on a
// ConnectX-5 with eight functions, one of them up in all-multicast,
// 0 of 100 frames to 33:33:ff:00:00:01 reached VPP with this off and
// 100 of 100 with it on, while frames to the all-nodes group, which
// the kernel interface joins by itself, arrived either way.
func SetAllMulticast(ifname string) (bool, error) {
	link, err := netlink.LinkByName(ifname)
	if err != nil {
		return false, fmt.Errorf("interface %s: %w", ifname, err)
	}
	if link.Attrs().RawFlags&unix.IFF_ALLMULTI != 0 {
		return false, nil
	}
	if err := netlink.LinkSetAllmulticastOn(link); err != nil {
		return false, fmt.Errorf("interface %s: all-multicast: %w", ifname, err)
	}
	return true, nil
}
