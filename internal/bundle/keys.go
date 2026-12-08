// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package bundle

import "crypto/ed25519"

// releaseKeys are the project's release public keys (ADR 0098 point
// 8), one base64 line each, compiled in so the binary an operator
// downloads can verify the bundle it is about to install before
// anything of osvbng is on the host. A rotation adds the new key here
// a release before the old one is removed. The private half is a
// secret of the repository that only the release workflow reads.
var releaseKeys = []string{
	// 2026-12-08, the first release key.
	"I3f1LaLPEhGKCSYq9w60FXBA04cYSmXEgILHoAK4Fbk=",
}

// ReleaseKeys returns the keys built into this binary.
func ReleaseKeys() []ed25519.PublicKey {
	keys := make([]ed25519.PublicKey, 0, len(releaseKeys))
	for _, line := range releaseKeys {
		key, err := ParsePublicKey(line)
		if err != nil { // covskip: TestTheBuiltInKeysParse fails the build's tests on a bad line
			continue
		}
		keys = append(keys, key)
	}
	return keys
}
