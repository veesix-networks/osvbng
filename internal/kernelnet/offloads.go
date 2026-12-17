// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package kernelnet

import (
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Receive offload on a kernel interface the dataplane takes as a port
// (osvbng #677). The kernel's generic receive offload, and a NIC's
// large receive offload, glue several TCP segments into one frame
// before a packet socket sees it. The dataplane then holds a frame
// larger than the port's MTU: it drops it as "MTU exceeded and DF set"
// or fragments it, and the flow it belonged to all but stops. A real
// client behind a 1G Broadcom access port read 0.43 Mbit/s up until
// the two were turned off. A veth does not coalesce, so no container
// lab showed it.
//
// The interface is the dataplane's whole once taken (TakeFromStack),
// so nothing of the host's is slowed by turning them off. Transmit
// offloads are left alone: what the dataplane sends is already at or
// under the MTU.

// lroFlag is ETH_FLAG_LRO of linux/ethtool.h, which x/sys/unix does
// not carry.
const lroFlag = 1 << 15

// ethtoolValue is struct ethtool_value: a command and its one value.
type ethtoolValue struct {
	cmd  uint32
	data uint32
}

// ethtoolIfreq is struct ifreq as SIOCETHTOOL reads it: the interface
// name and a pointer to the command's structure, padded to the
// union's size.
type ethtoolIfreq struct {
	name [unix.IFNAMSIZ]byte
	data unsafe.Pointer
	_    [16]byte
}

// ethtool runs one ethtool_value command on the interface, in the
// caller's network namespace; a variable so a test proves the steps
// without an interface that has the features.
var ethtool = func(ifname string, v *ethtoolValue) error {
	return ethtoolIoctl(ifname, unsafe.Pointer(v))
}

// ethtoolIoctl hands one ethtool command structure to the interface's
// driver.
func ethtoolIoctl(ifname string, data unsafe.Pointer) error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil { // covskip: a datagram socket in the caller's own namespace always opens
		return err
	}
	defer unix.Close(fd)
	ifr := ethtoolIfreq{data: data}
	copy(ifr.name[:unix.IFNAMSIZ-1], ifname)
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), unix.SIOCETHTOOL, uintptr(unsafe.Pointer(&ifr))); errno != 0 {
		return errno
	}
	return nil
}

// receiveOffloadsOff turns generic and large receive offload off on
// the interface. A feature the device does not have, or cannot change
// (EOPNOTSUPP, EINVAL: "off [fixed]"), is off already or is the
// device's to keep, and is not a failure; anything else, a missing
// interface or a missing capability, is, and names the interface.
func receiveOffloadsOff(ifname string) error {
	fixed := func(err error) bool {
		return errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EINVAL)
	}
	if err := ethtool(ifname, &ethtoolValue{cmd: unix.ETHTOOL_SGRO}); err != nil && !fixed(err) {
		return fmt.Errorf("interface %s: generic receive offload off: %w", ifname, err)
	}
	// LRO is one bit of the device's flags, written back with the
	// others as they are.
	flags := ethtoolValue{cmd: unix.ETHTOOL_GFLAGS}
	if err := ethtool(ifname, &flags); err != nil {
		if fixed(err) {
			return nil
		}
		return fmt.Errorf("interface %s: reading its offload flags: %w", ifname, err)
	}
	if flags.data&lroFlag == 0 {
		return nil
	}
	if err := ethtool(ifname, &ethtoolValue{cmd: unix.ETHTOOL_SFLAGS, data: flags.data &^ lroFlag}); err != nil && !fixed(err) {
		return fmt.Errorf("interface %s: large receive offload off: %w", ifname, err)
	}
	return nil
}
