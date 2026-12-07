// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !linux

package aaa

import (
	"fmt"
	"syscall"
)

// SO_BINDTODEVICE is Linux's (socket(7)); the CP ships as a Linux
// image and a build elsewhere refuses the leaf by name rather than
// binding nothing (rule 8a), so a laptop still builds and tests the
// rest of the package.
func BindToDevice(device string) func(network, address string, c syscall.RawConn) error {
	if device == "" {
		return nil
	}
	return func(_, _ string, _ syscall.RawConn) error {
		return fmt.Errorf("bind-interface %s: SO_BINDTODEVICE needs Linux", device)
	}
}
