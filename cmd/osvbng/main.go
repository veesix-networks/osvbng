// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Command osvbng is the operator's CLI, a gNMI and mi client of the CP
// over the schema built into osvbng-cp. Everything it does lives in
// internal/cli.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/veesix-networks/osvbng/internal/cli"
	"github.com/veesix-networks/osvbng/internal/cp/builtin"
	"github.com/veesix-networks/osvbng/internal/hostinstall"
	"github.com/veesix-networks/osvbng/internal/hostprep"
	"github.com/veesix-networks/osvbng/internal/hostupdate"
	"github.com/veesix-networks/osvbng/internal/hostvm"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// update, install, host and vm are not clients of the CP: they act
	// on this host (ADR 0098 point 5, ADR 0113, ADR 0126).
	var code int
	if len(os.Args) > 1 && os.Args[1] == "update" {
		code = hostupdate.Main(ctx, hostupdate.Host(), os.Args[2:], os.Stdout, os.Stderr)
	} else if len(os.Args) > 1 && os.Args[1] == "install" {
		code = hostinstall.Main(ctx, hostinstall.HostEnv(), os.Args[2:], os.Stdin, os.Stdout, os.Stderr)
	} else if len(os.Args) > 1 && os.Args[1] == "host" {
		code = hostprep.Main(ctx, hostprep.Env{Sys: hostupdate.Exec{}}, os.Args[2:], os.Stdout, os.Stderr)
	} else if len(os.Args) > 1 && os.Args[1] == "vm" {
		code = hostvm.Main(ctx, hostvm.Env{Sys: hostupdate.Exec{}}, os.Args[2:], os.Stdout, os.Stderr)
	} else {
		// The schema is built by the command that needs it: the host's
		// commands above and a show of a list the CP sends as cells
		// need none, and it is most of the CLI's start (cli.RunLazy).
		code = cli.RunLazy(ctx, builtin.Schema, os.Args[1:], os.Stdout, os.Stderr)
	}
	stop()
	os.Exit(code)
}
