// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import "github.com/veesix-networks/osvbng/internal/cp/pipeline"

// onSessionsLine is the evidence an establishment authenticates with:
// what the message says, on the line of the session its key already
// holds where the message names none.
//
// A client that lost power sent no Release, so it comes back on the
// session it still holds and establishes each family again, which
// authenticates it again (ADR 0040 point 2). An access node may insert
// its line id into one family alone (DHCPv4 option 82 and no LDRA is
// the common case), so without this the other family's username
// rendered empty from a $remote-id$ or $circuit-id$ format, and every
// attempt was refused until the old session ended.
//
// The key is the circuit and the client's MAC, so the session's line is
// this subscriber's. With no session there is nothing to take, and a
// new subscriber with no line id is refused as before.
func onSessionsLine(fctx *pipeline.FrameContext, key string, said pipeline.Evidence) pipeline.Evidence {
	adm, ok := fctx.Admitted(key)
	if !ok {
		return said
	}
	return lineOf(said, adm.Evidence)
}

// lineOf takes the held line where the message names no part of one.
// The circuit id and the remote id name a line together, so one the
// message gives is never completed with the other from the session.
func lineOf(said, held pipeline.Evidence) pipeline.Evidence {
	if said.CircuitID == "" && said.RemoteID == "" {
		said.CircuitID, said.RemoteID = held.CircuitID, held.RemoteID
	}
	if said.Hostname == "" {
		said.Hostname = held.Hostname
	}
	return said
}
