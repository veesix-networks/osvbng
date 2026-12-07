// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package replica

import "fmt"

// Enabled reads the -lease flag: none leads at once with no API (the
// compose rig and every suite but the takeover suite), kubernetes runs
// the candidate. A Lease with the file configuration store is refused
// (ADR 0055 point 5, CPT-18): two replicas on the file store each own
// a store under their own volume, so a follower that took over would
// load an empty running tree and reconcile every UP to nothing; the
// generations must be where every replica reads them (ADR 0019, ADR
// 0050 point 2).
//
// pair is the two of three voters of ADR 0090 and needs the journal
// store, whose generations the shipping carries (point 6, CPP-10).
func Enabled(mode, configStore string) (bool, error) {
	switch mode {
	case "none":
		return false, nil
	case "kubernetes":
		if configStore != "kubernetes" {
			return false, fmt.Errorf("-lease kubernetes needs -config-store kubernetes, not %q: a follower must read the leader's configuration generations (ADR 0055 point 5)", configStore)
		}
		return true, nil
	case "pair":
		if configStore != "journal" {
			return false, fmt.Errorf("-lease pair needs -config-store journal, not %q: a follower must read the leader's configuration generations (ADR 0090 point 6)", configStore)
		}
		return true, nil
	}
	return false, fmt.Errorf("lease %q: none, kubernetes or pair", mode)
}
