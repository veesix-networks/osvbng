// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package contract

import cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"

// SessionArrivalKey is the ordering key of a punt whose arrival names
// a session, and whether it names one (ADR 0087 point 3). Frames with
// the same key are one session's and must be handled in the order
// they arrived; the key is the tunnel's and the session's entity ids,
// which mean the same on every member (rule 5). Such a punt's payload
// starts at the PPP Protocol field (cpri.proto, L2tpArrival), so
// nothing in it tells one session from another the way an Ethernet
// source does.
//
// Every other arrival has no key: a frame on a port, a core interface
// or a pseudowire, and an L2TP control message, which names a tunnel
// or a circuit and no session and whose order is the control channel's
// own Ns (rfc2661 5.8).
//
// It lives here because the pipeline core queues by it and may not
// read an arrival in a protocol's vocabulary (internal/arch,
// TestPipelineCoreNamesNoProtocol).
func SessionArrivalKey(c *cpriv1.CircuitRef) (string, bool) {
	a := c.GetL2Tp()
	if a.GetSessionId() == "" {
		return "", false
	}
	// The separator keeps ("ab", "c") and ("a", "bc") apart; an entity
	// id holds no NUL.
	return a.GetTunnelId() + "\x00" + a.GetSessionId(), true
}
