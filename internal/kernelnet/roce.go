// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package kernelnet

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// RDMA over Ethernet on a ConnectX device a user plane's port rides
// (osvbng #939). The kernel brings the card up with it on, and the card
// then keeps every UDP packet for port 4791, RoCE v2's: DPDK never has it
// and no counter says so. A subscriber whose outside port CGNAT made 4791
// had no answers, and a packet routed to that port was lost. With it off
// the device has raw Ethernet queues alone (kernel
// Documentation/networking/devlink/mlx5.rst, enable_roce), which is all
// DPDK takes of it.

// ErrRoCEInUse is a device whose RDMA is on and is not this user plane's to
// turn off, since doing so makes the device's interface again.
var ErrRoCEInUse = errors.New("the device is in use by more than this user plane")

const (
	roceParam = "enable_roce"
	// devlinkCmdReload is DEVLINK_CMD_RELOAD of linux/devlink.h.
	devlinkCmdReload = 37
)

// The kernel's side, variables so a test proves the steps without a card.
var (
	roceSysfs = "/sys/bus/pci/devices"

	roceGet = func(pci string) (bool, error) {
		p, err := netlink.DevlinkGetDeviceParamByName("pci", pci, roceParam)
		if err != nil {
			return false, err
		}
		for _, v := range p.Values {
			if on, ok := v.Data.(bool); ok && v.CMODE == nl.DEVLINK_PARAM_CMODE_DRIVERINIT {
				return on, nil
			}
		}
		return false, fmt.Errorf("no value of %s", roceParam)
	}
	roceSet = func(pci string, on bool) error {
		return netlink.DevlinkSetDeviceParam("pci", pci, roceParam, nl.DEVLINK_PARAM_CMODE_DRIVERINIT, on)
	}
	devlinkReload = func(pci string) error {
		f, err := netlink.GenlFamilyGet(nl.GENL_DEVLINK_NAME)
		if err != nil {
			return err
		}
		req := nl.NewNetlinkRequest(int(f.ID), unix.NLM_F_REQUEST|unix.NLM_F_ACK)
		req.AddData(&nl.Genlmsg{Command: devlinkCmdReload, Version: nl.GENL_DEVLINK_VERSION})
		req.AddData(nl.NewRtAttr(nl.DEVLINK_ATTR_BUS_NAME, nl.ZeroTerminated("pci")))
		req.AddData(nl.NewRtAttr(nl.DEVLINK_ATTR_DEV_NAME, nl.ZeroTerminated(pci)))
		_, err = req.Execute(unix.NETLINK_GENERIC, 0)
		return err
	}
	// netdevUse says what the host has on an interface, empty for nothing.
	// An address the kernel gives every interface itself is nothing.
	netdevUse = func(ifname string) (string, error) {
		link, err := netlink.LinkByName(ifname)
		if err != nil {
			return "", err
		}
		if link.Attrs().MasterIndex != 0 {
			return "the interface " + ifname + " is part of a bond or a bridge", nil
		}
		addrs, err := netlink.AddrList(link, netlink.FAMILY_ALL)
		if err != nil {
			return "", err
		}
		for _, a := range addrs {
			if !a.IP.IsLinkLocalUnicast() {
				return "the interface " + ifname + " has the address " + a.IP.String(), nil
			}
		}
		return "", nil
	}
	netdevUp = func(ifname string) error {
		link, err := netlink.LinkByName(ifname)
		if err != nil {
			return err
		}
		return netlink.LinkSetUp(link)
	}
)

// KeepsRoCE is whether the ConnectX device keeps UDP port 4791 for RDMA. An
// error is a kernel, or a container's, that does not say.
func KeepsRoCE(pci string) (bool, error) { return roceGet(pci) }

// GiveUpRoCE turns RDMA off on a ConnectX device that no program has open,
// and reports whether it had to: one that has it off already is not touched
// (rule 12). The setting is taken by a reload of the device's driver, some
// seconds in which the interface goes and comes back, so it is left alone
// where that would take something from somebody: ErrRoCEInUse, with what. The
// kernel forgets it at a reboot.
func GiveUpRoCE(pci string) (bool, error) {
	on, err := roceGet(pci)
	if err != nil || !on {
		return false, err
	}
	dev := filepath.Join(roceSysfs, pci)
	if n, err := os.ReadFile(filepath.Join(dev, "sriov_numvfs")); err == nil && strings.TrimSpace(string(n)) != "0" {
		return false, fmt.Errorf("%w: it has %s virtual functions", ErrRoCEInUse, strings.TrimSpace(string(n)))
	}
	nets, _ := os.ReadDir(filepath.Join(dev, "net"))
	for _, n := range nets {
		why, err := netdevUse(n.Name())
		if err != nil {
			return false, err
		}
		if why != "" {
			return false, fmt.Errorf("%w: %s", ErrRoCEInUse, why)
		}
	}
	if err := roceSet(pci, false); err != nil {
		return false, err
	}
	if err := devlinkReload(pci); err != nil {
		// The value is what the next reload will take, and reads as if it
		// were so already.
		return false, errors.Join(fmt.Errorf("reload: %w", err), roceSet(pci, true))
	}
	nets, _ = os.ReadDir(filepath.Join(dev, "net"))
	for _, n := range nets {
		if err := netdevUp(n.Name()); err != nil {
			return true, err
		}
	}
	return true, nil
}
