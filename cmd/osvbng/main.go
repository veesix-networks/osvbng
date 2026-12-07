// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Command osvbng is the operator's CLI, a gNMI and mi client of the CP
// over the schema built into osvbng-cp. Everything it does lives in
// internal/cli.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/veesix-networks/osvbng/internal/cli"
	"github.com/veesix-networks/osvbng/internal/cp/builtin"
)

func main() {
	s, err := builtin.Schema()
	if err != nil { // covskip: the modules are compiled in and the builtin package tests their load
		fmt.Fprintln(os.Stderr, "osvbng:", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Run(ctx, s, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
