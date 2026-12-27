// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"strings"
	"testing"
)

// ADR 0062 point 10: the view names the committed nat pools, which an
// Accept's or a CoA's Veesix-Nat-Pool is checked against; a pool the
// configuration does not hold is refused by name (accept_test.go).
func TestViewNamesTheNatPools(t *testing.T) {
	js := labJSON("RADIUS", `"authentication-group": "g1", "password": "secret"`, serverJSON("127.0.0.1", 1, ""))
	js = strings.TrimSuffix(strings.TrimSpace(js), "}") + `,
	  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"}}]},
	  "nat": {"pools": {"pool": [
	    {"config": {"name": "cgn-1", "id": 1, "outside-network-instance": "default", "block-size": 256, "max-blocks-per-subscriber": 2, "max-sessions-per-subscriber": 2000, "max-sessions": 100000},
	     "inside-prefixes": {"inside-prefix": [{"config": {"prefix": "10.1.1.0/24", "network-instance": "default"}}]},
	     "outside-prefixes": {"outside-prefix": [{"config": {"prefix": "100.64.0.0/30"}}]}}]}}}`
	pr, _, _ := newProvider(t, js)
	if names := pr.current().names; !names.natPools["cgn-1"] || names.natPools["cgn-9"] {
		t.Fatalf("nat pools in the view: %v", names.natPools)
	}
}

// ADR 0060 point 8: the view names the committed policers and
// scheduler profiles, which an Accept's or a CoA's are checked
// against; one the configuration does not hold is refused by name
// (accept_test.go).
func TestViewNamesThePolicersAndSchedulerProfiles(t *testing.T) {
	js := labJSON("RADIUS", `"authentication-group": "g1", "password": "secret"`, serverJSON("127.0.0.1", 1, ""))
	js = strings.TrimSuffix(strings.TrimSpace(js), "}") + `,
	  "qos": {"policers": {"policer": [{"config": {"name": "gold", "cir": 8000000, "pir": 12000000, "bc": 16000, "be": 32000}}]},
	    "scheduler-profiles": {"scheduler-profile": [{"config": {"name": "shaped", "burst": 16000, "queue-limit": 64000}}]}}}`
	pr, _, _ := newProvider(t, js)
	names := pr.current().names
	if !names.policers["gold"] || names.policers["silver"] || !names.schedulers["shaped"] || names.schedulers["plain"] {
		t.Fatalf("policers %v and scheduler profiles %v in the view", names.policers, names.schedulers)
	}
}
