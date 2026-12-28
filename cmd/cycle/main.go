// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Command cycle reads the release cycle's digests and records (ADR
// 0141, internal/cycle).
package main

import (
	"os"

	"github.com/veesix-networks/osvbng/internal/cycle"
)

func main() { os.Exit(cycle.Main(os.Args[1:], os.Stdout, os.Stderr)) }
