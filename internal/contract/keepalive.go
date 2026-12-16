// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package contract

import (
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"
)

// Keepalive is the transport keepalive of a UP's SCi and CPRi
// connections (ADR 0010, Heartbeats: the transport's keepalive beside
// the application's heartbeat). The heartbeat is how the CP finds a
// dead UP; nothing told a UP its CP was dead when the CP's host lost
// power, since a host that is off sends no FIN and no RST. The agent
// stayed on that connection, its stream waiting in Recv and its own
// heartbeats queued in the kernel, until TCP gave up many minutes
// later, and never dialled the CP that took over (tests/60-acceptance
// ACC-11: the surviving box's UP did not associate with the CP on its
// own box). With it gRPC pings a connection it has read nothing from
// for Time and closes one whose ping is not answered within Timeout;
// on Linux it also sets the socket's TCP_USER_TIMEOUT to Timeout, so
// a connection with a heartbeat unacknowledged that long is closed
// without waiting for the ping. The agent then dials its addresses in
// order again (agent.Dial). 10 s is the shortest Time gRPC's client
// honours.
var Keepalive = keepalive.ClientParameters{Time: 10 * time.Second, Timeout: 5 * time.Second, PermitWithoutStream: true}

// ServerKeepalive lets the UPs' pings through on the CP's SCi and CPRi
// servers: gRPC's default counts a ping sooner than five minutes after
// the last as a strike and ends the connection at the third, which a
// CPRi stream with nothing to punt would reach.
func ServerKeepalive() grpc.ServerOption {
	return grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: Keepalive.Time, PermitWithoutStream: true})
}
