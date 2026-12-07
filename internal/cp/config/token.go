// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"crypto/rand"
	"encoding/hex"
)

// newToken is the persist token of a confirmed commit (RFC 6241
// 8.4.5.1): random so no other session can guess it, short enough to
// type into a CLI.
func newToken() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil { // covskip: crypto/rand does not fail on a working kernel and cannot be injected
		// crypto/rand failing means the process has bigger problems;
		// a predictable token is still better than a panic in a commit.
		return "deadbeef"
	}
	return hex.EncodeToString(b[:])
}
