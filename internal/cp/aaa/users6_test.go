// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package aaa

import (
	"log/slog"
	"net"
	"strings"
	"testing"

	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// ADR 0040 point 7, RAD-72 to RAD-74's local forms: a local user's
// ipv6-address, ipv6-pool, delegated-prefix, pd-pool and
// ipv6-dns-server ride the AuthResult ahead of the subscriber profile's
// choices; a pool reference must resolve.
func TestLocalUserIPv6Leaves(t *testing.T) {
	ds := start(t)
	doc := `{
	  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"}}]},
	  "subscriber-management": {
	    "service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
	    "ipv6-pools": {"ipv6-pool": [{"config": {"name": "homes6", "prefix": "2001:db8:2::/64"}}]},
	    "pd-pools": {"pd-pool": [{"config": {"name": "pd", "prefix": "2001:db8:100::/40", "delegated-length": 56}}, {"config": {"name": "slaac", "prefix": "2001:db8:3::/48", "delegated-length": 64}}]},
	    "aaa": {
	      "policies": {"policy": [{"config": {"name": "local", "authentication-provider": "LOCAL", "username-format": "$mac-address$"}}]},
	      "users": {"user": [{"config": {"username": "02:00:00:00:00:09", "ipv6-address": "2001:db8:2::99", "ipv6-pool": "homes6",
	        "delegated-prefix": "2001:db8:900::/48", "pd-pool": "pd", "slaac-prefix": "2001:db8:3:7::/64", "slaac-pool": "slaac", "ipv6-dns-server": ["2001:db8::99", "2001:db8::98"]}}]}
	    },
	    "subscriber-profiles": {"subscriber-profile": [{"config": {"name": "homes", "aaa-policy": "local", "service-profile": "basic"}}]}
	  }
	}`
	if err := commit(t, ds, doc); err != nil {
		t.Fatal(err)
	}
	s := New(slog.Default(), ds)
	res, err := s.Authenticate(pipeline.AuthRequest{SubscriberKey: "ac-1/02:00:00:00:00:09", Circuit: "ac-1", SubscriberProfile: "homes", ClientMAC: "02:00:00:00:00:09"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IPv6Address.Equal(net.ParseIP("2001:db8:2::99")) || res.IPv6Pool != "homes6" || res.DelegatedPrefix.String() != "2001:db8:900::/48" || res.PDPool != "pd" ||
		len(res.DNS6) != 2 || !res.DNS6[0].Equal(net.ParseIP("2001:db8::99")) || !res.DNS6[1].Equal(net.ParseIP("2001:db8::98")) {
		t.Fatalf("result %+v", res)
	}
	// The local Framed-IPv6-Prefix and Framed-IPv6-Pool (PP-108, PP-109).
	if res.SLAACPrefix == nil || res.SLAACPrefix.String() != "2001:db8:3:7::/64" || res.SLAACPool != "slaac" {
		t.Fatalf("slaac leaves %v %q", res.SLAACPrefix, res.SLAACPool)
	}
	if err := commit(t, ds, `{"subscriber-management": {"aaa": {"users": {"user": [{"config": {"username": "u2", "pd-pool": "nope"}}]}}}}`); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("dangling pd-pool accepted: %v", err)
	}
}
