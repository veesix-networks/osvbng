// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package kernelnet

import (
	"bytes"
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/unix"
)

// An X710 keeps one table of tunnel ports for the whole card, and a port
// of it left on the kernel's driver takes into that table every VXLAN
// port of the namespace, the one RegisterL2TPPort makes among them. Its
// other port, DPDK's, then reads L2TP as a tunnel, and the flow rules
// that give each worker its calls match nothing (measured, osvbng #882).
// The kernel leaves a port out of it by one feature.

// tunnelPortFeature is that feature as `ethtool -k` names it.
const tunnelPortFeature = "rx-udp_tunnel-port-offload"

const (
	ethSSFeatures = 4  // ETH_SS_FEATURES
	ethGStringLen = 32 // ETH_GSTRING_LEN
)

// ethtoolRaw runs one ethtool command whose structure is a run of
// octets; a variable so a test proves the steps without a card.
var ethtoolRaw = func(ifname string, b []byte) error {
	return ethtoolIoctl(ifname, unsafe.Pointer(&b[0]))
}

// TunnelPortOffloadOff has the interface's driver give its card no UDP
// tunnel port. An interface without the feature, or one that has it off,
// is left as it is.
func TunnelPortOffloadOff(ifname string) error {
	// The feature's bit is its place among the kernel's feature names,
	// which changes from kernel to kernel.
	info := make([]byte, 4+4+8+4) // struct ethtool_sset_info and one count
	put32(info[0:], unix.ETHTOOL_GSSET_INFO)
	put64(info[8:], 1<<ethSSFeatures)
	if err := ethtoolRaw(ifname, info); err != nil {
		if errors.Is(err, unix.EOPNOTSUPP) {
			return nil
		}
		return fmt.Errorf("interface %s: counting its features: %w", ifname, err)
	}
	n := get32(info[16:])
	names := make([]byte, 12+int(n)*ethGStringLen) // struct ethtool_gstrings
	put32(names[0:], unix.ETHTOOL_GSTRINGS)
	put32(names[4:], ethSSFeatures)
	put32(names[8:], n)
	if err := ethtoolRaw(ifname, names); err != nil {
		return fmt.Errorf("interface %s: naming its features: %w", ifname, err)
	}
	bit := -1
	for i := range int(n) {
		name := names[12+i*ethGStringLen:][:ethGStringLen]
		if string(bytes.TrimRight(name, "\x00")) == tunnelPortFeature {
			bit = i
		}
	}
	if bit < 0 {
		return nil
	}
	// struct ethtool_sfeatures: a pair of words, valid and requested,
	// for each 32 features. Valid is this one bit, requested none.
	words := (int(n) + 31) / 32
	set := make([]byte, 8+8*words)
	put32(set[0:], unix.ETHTOOL_SFEATURES)
	put32(set[4:], uint32(words))
	put32(set[8+8*(bit/32):], 1<<(bit%32))
	if err := ethtoolRaw(ifname, set); err != nil && !errors.Is(err, unix.EOPNOTSUPP) {
		return fmt.Errorf("interface %s: %s off: %w", ifname, tunnelPortFeature, err)
	}
	return nil
}

// The kernel's structures are in the host's order.
func put32(b []byte, v uint32) { *(*uint32)(unsafe.Pointer(&b[0])) = v }
func put64(b []byte, v uint64) { *(*uint64)(unsafe.Pointer(&b[0])) = v }
func get32(b []byte) uint32    { return *(*uint32)(unsafe.Pointer(&b[0])) }
