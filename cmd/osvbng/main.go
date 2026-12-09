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
	"github.com/veesix-networks/osvbng/internal/hostinstall"
	"github.com/veesix-networks/osvbng/internal/hostupdate"
)

func main() {
	s, err := builtin.Schema()
	if err != nil { // covskip: the modules are compiled in and the builtin package tests their load
		fmt.Fprintln(os.Stderr, "osvbng:", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// update is the one command that is not a client of the CP: it
	// acts on this host's packages (ADR 0098 point 5).
	var code int
	if len(os.Args) > 1 && os.Args[1] == "update" {
		code = hostupdate.Main(ctx, hostupdate.Host(), os.Args[2:], os.Stdout, os.Stderr)
	} else if len(os.Args) > 1 && os.Args[1] == "install" {
		code = hostinstall.Main(ctx, hostinstall.HostEnv(), os.Args[2:], os.Stdin, os.Stdout, os.Stderr)
	} else {
		code = cli.Run(ctx, s, os.Args[1:], os.Stdout, os.Stderr)
	}
	stop()
	os.Exit(code)
}
