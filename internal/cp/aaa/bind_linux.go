// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package aaa

import (
	"fmt"
	"syscall"

	"golang.org/x/sys/unix"
)

// BindToDevice is the ListenConfig or Dialer control that sets
// SO_BINDTODEVICE to the configured device between socket(2) and
// bind(2), so a source-address bound after it is checked against a VRF
// device's own table (research/radius-vrf.md RVRF-1, Decisions 4;
// vrf.rst Applications; socket(7)). A device the namespace lacks is
// ENODEV here, which the caller reports as the socket error of that
// server or endpoint (Decisions 3; ADR 0054 point 5). No capability is
// needed on a socket not yet bound (Linux 5.7, commit c427bfec18f2),
// so the CP keeps the Restricted profile of ADR 0050 point 10. An
// empty device is no control at all: the unbound socket of every
// deployment without a management VRF. Shared by the RADIUS transport
// and the HTTP client, which is why it lives in the parent package.
func BindToDevice(device string) func(network, address string, c syscall.RawConn) error {
	if device == "" {
		return nil
	}
	return func(_, _ string, c syscall.RawConn) error {
		var setErr error
		if err := c.Control(func(fd uintptr) {
			setErr = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, device)
		}); err != nil { // covskip: Control fails only on a closed descriptor, which a socket just made is not
			return err
		}
		if setErr != nil {
			return fmt.Errorf("bind-interface %s: %w", device, setErr)
		}
		return nil
	}
}
