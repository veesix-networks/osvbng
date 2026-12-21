// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"

// RequestCap is the most a session keeps of the request it was admitted
// or last renewed on, per protocol (ADR 0128 point 2): with one copy per
// protocol, replaced and never appended, and written only once a
// session exists, what the journal holds of requests is bounded by the
// session limit whatever a subscriber sends.
const RequestCap = 1024

// KeptRequest is the copy of a request a session keeps: its first
// RequestCap bytes, in a slice of its own so the frame's buffer can be
// reused, and whether anything was cut, which the frontend counts. The
// bytes are the protocol frontend's to read (rule 6); the core reads
// none of them.
func KeptRequest(b []byte) (kept []byte, truncated bool) {
	if len(b) > RequestCap {
		b, truncated = b[:RequestCap], true
	}
	if len(b) == 0 {
		return nil, false
	}
	return append([]byte(nil), b...), truncated
}

// RequestProbes is empty in every build but one made with the
// requestprobe tag, in which each frontend reads fields of a restored
// session's kept request with its own parser and the restore logs
// them. That build plays the later release of ADR 0128 point 5 in
// tests/20-restart-survival and tests/46-l2tp-lns: one that reads a
// field the running one never did, for sessions it did not admit.
var RequestProbes = map[string]func(*journalv1.SessionContext) []any{}
