// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package contract

import "time"

// ReconnectCap bounds an agent connection's own retry while the CP is
// away: the first attempt a second after a failure (ADR 0010: the
// agents retry every second), then grpc's growth, never longer than
// this between attempts. grpc's default cap is 120 s, which is longer
// than the CP's takeover and the labs' fault window together.
//
// Both sides read it: the agent dials by it (agent.Dial), and a CP
// that has just started gives a UP this long to find it before the
// UP's absence means anything (cp.Server.WatchFaults, ADR 0046
// amendment of 2026-12-13).
const ReconnectCap = 4 * time.Second
