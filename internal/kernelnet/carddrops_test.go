// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package kernelnet

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"
)

// fakeStats answers for an interface with these statistics, refusing one
// command when it is told to.
func fakeStats(t *testing.T, names []string, values []uint64, refuse uint32) {
	t.Helper()
	was := ethtoolRaw
	t.Cleanup(func() { ethtoolRaw = was })
	ethtoolRaw = func(_ string, b []byte) error {
		cmd := get32(b)
		if cmd == refuse {
			return errors.New("no")
		}
		switch cmd {
		case unix.ETHTOOL_GSSET_INFO:
			put32(b[16:], uint32(len(names)))
		case unix.ETHTOOL_GSTRINGS:
			for i, n := range names {
				copy(b[12+i*ethGStringLen:], n)
			}
		case unix.ETHTOOL_GSTATS:
			for i, v := range values {
				put64(b[8+8*i:], v)
			}
		}
		return nil
	}
}

// The counter is found by its name, wherever the driver has it.
func TestPortBufferDropsIsReadByItsName(t *testing.T) {
	fakeStats(t, []string{"rx_packets", "rx_discards_phy_other", portBufferDrops, "tx_packets"}, []uint64{1, 2, 100738, 4}, 0)
	if n, ok, err := PortBufferDrops("ens1f0np0"); n != 100738 || !ok || err != nil {
		t.Fatalf("%d %v %v", n, ok, err)
	}
	fakeStats(t, []string{"rx_packets"}, []uint64{1}, 0)
	if n, ok, err := PortBufferDrops("eno1"); n != 0 || ok || err != nil {
		t.Fatalf("a driver without it: %d %v %v", n, ok, err)
	}
	for _, refuse := range []uint32{unix.ETHTOOL_GSSET_INFO, unix.ETHTOOL_GSTRINGS, unix.ETHTOOL_GSTATS} {
		fakeStats(t, []string{portBufferDrops}, []uint64{1}, refuse)
		if _, ok, err := PortBufferDrops("ens1f0np0"); ok || err == nil {
			t.Errorf("command %#x refused and nothing said", refuse)
		}
	}
}
