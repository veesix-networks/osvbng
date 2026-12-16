// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package kernelnet

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// PFC-1, PFC-2, PFC-4 (ADR 0115): an interface that sends and obeys
// pause frames is set to do neither, with autonegotiation off; one
// that already is so is not written; on is both directions; and an
// interface without the setting is ErrNoPause, not a failure of the
// call.
func TestSetPause(t *testing.T) {
	saved := ethtoolPause
	defer func() { ethtoolPause = saved }()
	have := pauseParam{autoneg: 1, rx: 1, tx: 1}
	var writes []pauseParam
	fail := map[uint32]error{}
	ethtoolPause = func(ifname string, p *pauseParam) error {
		if ifname != "ens1f0np0" {
			t.Fatalf("interface %q", ifname)
		}
		if err := fail[p.cmd]; err != nil {
			return err
		}
		switch p.cmd {
		case unix.ETHTOOL_GPAUSEPARAM:
			p.autoneg, p.rx, p.tx = have.autoneg, have.rx, have.tx
		case unix.ETHTOOL_SPAUSEPARAM:
			writes = append(writes, *p)
			have = *p
		}
		return nil
	}
	off := pauseParam{cmd: unix.ETHTOOL_SPAUSEPARAM}
	on := pauseParam{cmd: unix.ETHTOOL_SPAUSEPARAM, rx: 1, tx: 1}

	if err := SetPause("ens1f0np0", false); err != nil || !slices.Equal(writes, []pauseParam{off}) {
		t.Fatalf("turning it off: %v, wrote %+v", err, writes)
	}
	if err := SetPause("ens1f0np0", false); err != nil || len(writes) != 1 {
		t.Fatalf("off already and written again: %v, %+v", err, writes)
	}
	if err := SetPause("ens1f0np0", true); err != nil || !slices.Equal(writes, []pauseParam{off, on}) {
		t.Fatalf("turning it on: %v, wrote %+v", err, writes)
	}
	// Obeying but not sending is neither state: it is written.
	have = pauseParam{rx: 1}
	if err := SetPause("ens1f0np0", false); err != nil || len(writes) != 3 {
		t.Fatalf("half on left alone: %v, %+v", err, writes)
	}

	// A veth has no pause parameters at all.
	fail[unix.ETHTOOL_GPAUSEPARAM] = unix.EOPNOTSUPP
	if err := SetPause("ens1f0np0", false); !errors.Is(err, ErrNoPause) {
		t.Fatalf("no parameters to read: %v", err)
	}
	// A device that reports them and cannot change them.
	delete(fail, unix.ETHTOOL_GPAUSEPARAM)
	have = pauseParam{rx: 1, tx: 1}
	fail[unix.ETHTOOL_SPAUSEPARAM] = unix.EOPNOTSUPP
	if err := SetPause("ens1f0np0", false); !errors.Is(err, ErrNoPause) {
		t.Fatalf("parameters that cannot be set: %v", err)
	}
	// Anything else names the interface and what was being done.
	fail[unix.ETHTOOL_SPAUSEPARAM] = unix.EPERM
	if err := SetPause("ens1f0np0", false); err == nil || !strings.Contains(err.Error(), "interface ens1f0np0: setting its flow control") {
		t.Fatalf("a refused write: %v", err)
	}
	fail[unix.ETHTOOL_GPAUSEPARAM] = unix.ENODEV
	if err := SetPause("ens1f0np0", false); err == nil || !strings.Contains(err.Error(), "reading its flow control") {
		t.Fatalf("a missing interface: %v", err)
	}
	// The real ioctl on an interface that is not there.
	ethtoolPause = saved
	if err := SetPause("no-such-if0", false); err == nil {
		t.Fatal("an interface that does not exist was set")
	}
}
