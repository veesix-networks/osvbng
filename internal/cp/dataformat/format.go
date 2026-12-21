// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !e2elater

package dataformat

import "fmt"

// Current: see the list in dataformat.go.
const Current = 2

// StepBack is the way back from a format whose step belongs to no
// component's records. Every format of a release has one in the CP's
// convert path, so here none is known.
func StepBack(from int) error {
	return fmt.Errorf("this osvbng has no way back from data format %d", from)
}
