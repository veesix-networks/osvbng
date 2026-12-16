// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package sdnotify tells the service manager when a daemon is ready
// (sd_notify(3)'s protocol: one datagram to the socket named by
// NOTIFY_SOCKET). It is how a host tool learns a control plane is
// healthy without asking its management plane (ADR 0108): a CP that
// follows serves no gNMI, and one whose gNMI needs a credential
// refuses a tool that has none, so `osvbng update` reads the unit's
// state and the unit is active only once the CP said so here.
//
// Without NOTIFY_SOCKET (a container, a test, a shell) every call
// does nothing and succeeds.
package sdnotify

import (
	"context"
	"net"
	"os"
	"time"
)

// Ready reports the service ready, with a status line `systemctl
// status` shows.
func Ready(status string) error {
	name := os.Getenv("NOTIFY_SOCKET")
	if name == "" {
		return nil
	}
	// A leading @ names a socket in the abstract namespace, which the
	// kernel spells with a leading NUL.
	if name[0] == '@' {
		name = "\x00" + name[1:]
	}
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: name, Net: "unixgram"})
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = conn.Write([]byte("READY=1\nSTATUS=" + status))
	return err
}

// ReadyWhen reports the service ready once cond holds, asking every
// poll, and gives up when ctx ends first.
func ReadyWhen(ctx context.Context, cond func() bool, poll time.Duration, status string) error {
	t := time.NewTicker(poll)
	defer t.Stop()
	for !cond() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
	return Ready(status)
}
