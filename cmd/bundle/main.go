// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Command bundle writes and signs a release bundle (ADR 0098 point 4)
// for release.yml, and makes a release key pair. Everything it does
// lives in internal/bundle.
package main

import (
	"os"

	"github.com/veesix-networks/osvbng/internal/bundle"
)

func main() { os.Exit(bundle.Main(os.Args[1:], os.Stdout, os.Stderr)) }
