// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build e2elater

package dataformat

import "fmt"

// The later release of tests/56-host-packages (#860) raises the format
// as a release that changes what it keeps on disk would: format 3
// keeps nothing format 2 does not, so its way back is the stamp alone.
const Current = 3

func StepBack(from int) error {
	if from == 3 {
		return nil
	}
	return fmt.Errorf("this osvbng has no way back from data format %d", from)
}
