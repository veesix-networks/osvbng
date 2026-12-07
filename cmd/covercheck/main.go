// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Command covercheck gates the coverage ratchet (ADR 0027). Driven by
// scripts/cover.sh; everything it does lives in internal/coverage.
package main

import (
	"os"

	"github.com/veesix-networks/osvbng/internal/coverage"
)

func main() { os.Exit(coverage.Main(os.Args[1:], os.Stdout, os.Stderr)) }
