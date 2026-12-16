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

// Ethernet flow control on a kernel interface a user plane's port
// rides (ADR 0115, context/research/port-flow-control.md). A ConnectX
// port's pause setting is its kernel interface's even while DPDK
// holds the port, and the kernel's driver brings it up sending and
// obeying pause frames: a user plane past what it can forward then
// pauses its neighbours instead of discarding. The load suite met it
// as 115 million pause frames that hid the box's own limit.

// ErrNoPause is an interface that has no pause parameters to read or
// set (a veth): there is nothing to turn off, and nothing to turn on.
var ErrNoPause = errors.New("the interface has no flow control")

// pauseParam is struct ethtool_pauseparam of linux/ethtool.h.
type pauseParam struct {
	cmd     uint32
	autoneg uint32
	rx      uint32
	tx      uint32
}

// ethtoolPause runs one pause command on the interface, in the
// caller's network namespace; a variable so a test proves the steps
// without a NIC.
var ethtoolPause = func(ifname string, p *pauseParam) error {
	return ethtoolIoctl(ifname, unsafe.Pointer(p))
}

// SetPause makes the interface send and obey pause frames, or neither,
// with pause autonegotiation off either way: a port that negotiates
// could have it turned back on by its neighbour. An interface that is
// already so is not written (rule 12). ErrNoPause is an interface
// without the setting; anything else names the interface.
func SetPause(ifname string, on bool) error {
	have := pauseParam{cmd: unix.ETHTOOL_GPAUSEPARAM}
	if err := ethtoolPause(ifname, &have); err != nil {
		if errors.Is(err, unix.EOPNOTSUPP) {
			return ErrNoPause
		}
		return fmt.Errorf("interface %s: reading its flow control: %w", ifname, err)
	}
	want := uint32(0)
	if on {
		want = 1
	}
	if have.autoneg == 0 && have.rx == want && have.tx == want {
		return nil
	}
	if err := ethtoolPause(ifname, &pauseParam{cmd: unix.ETHTOOL_SPAUSEPARAM, rx: want, tx: want}); err != nil {
		if errors.Is(err, unix.EOPNOTSUPP) {
			return ErrNoPause
		}
		return fmt.Errorf("interface %s: setting its flow control: %w", ifname, err)
	}
	return nil
}
