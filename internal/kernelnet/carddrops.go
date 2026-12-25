// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package kernelnet

import (
	"bytes"
	"fmt"
	"unsafe"

	"golang.org/x/sys/unix"
)

// portBufferDrops is what the mlx5 driver calls the frames a port took
// from the wire and had no room to keep until a queue could take them.
// Nothing in the host sees one, DPDK's driver included: 9,000 octet
// packets in bursts to a port with one receive queue lost one in eight
// with every counter of the dataplane at zero (measured, osvbng #910).
const portBufferDrops = "rx_discards_phy"

const ethSSStats = 1 // ETH_SS_STATS

// PortBufferDrops reads that counter of an interface, false where its
// driver has none by that name.
func PortBufferDrops(ifname string) (uint64, bool, error) {
	info := make([]byte, 4+4+8+4) // struct ethtool_sset_info and one count
	put32(info[0:], unix.ETHTOOL_GSSET_INFO)
	put64(info[8:], 1<<ethSSStats)
	if err := ethtoolRaw(ifname, info); err != nil {
		return 0, false, fmt.Errorf("interface %s: counting its statistics: %w", ifname, err)
	}
	n := int(get32(info[16:]))
	names := make([]byte, 12+n*ethGStringLen) // struct ethtool_gstrings
	put32(names[0:], unix.ETHTOOL_GSTRINGS)
	put32(names[4:], ethSSStats)
	put32(names[8:], uint32(n))
	if err := ethtoolRaw(ifname, names); err != nil {
		return 0, false, fmt.Errorf("interface %s: naming its statistics: %w", ifname, err)
	}
	for i := range n {
		if string(bytes.TrimRight(names[12+i*ethGStringLen:][:ethGStringLen], "\x00")) != portBufferDrops {
			continue
		}
		stats := make([]byte, 8+8*n) // struct ethtool_stats
		put32(stats[0:], unix.ETHTOOL_GSTATS)
		put32(stats[4:], uint32(n))
		if err := ethtoolRaw(ifname, stats); err != nil {
			return 0, false, fmt.Errorf("interface %s: reading its statistics: %w", ifname, err)
		}
		return get64(stats[8+8*i:]), true, nil
	}
	return 0, false, nil
}

func get64(b []byte) uint64 { return *(*uint64)(unsafe.Pointer(&b[0])) }
