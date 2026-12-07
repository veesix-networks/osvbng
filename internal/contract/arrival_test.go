// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package contract

import (
	"testing"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
)

// ADR 0087 point 3: only an arrival that names a session has an
// ordering key, and the key is the tunnel's and the session's ids
// together, so two sessions of one tunnel and one session id under two
// tunnels are told apart. A control message of a tunnel, a first SCCRQ
// on a tunnel group's circuit, a frame on a port or a core interface
// and a frame with no circuit at all have none.
func TestOnlyASessionArrivalHasAnOrderingKey(t *testing.T) {
	session := func(tunnel, id string) *cpriv1.CircuitRef {
		return &cpriv1.CircuitRef{AcId: "ac-lns", Arrival: &cpriv1.CircuitRef_L2Tp{L2Tp: &cpriv1.L2TpArrival{TunnelId: tunnel, SessionId: id}}}
	}
	key := func(c *cpriv1.CircuitRef) string {
		k, ok := SessionArrivalKey(c)
		if !ok || k == "" {
			t.Fatalf("no key for %v", c)
		}
		return k
	}
	a := key(session("t-1", "s-1"))
	if a != key(session("t-1", "s-1")) {
		t.Fatal("one session gave two keys")
	}
	for name, other := range map[string]*cpriv1.CircuitRef{
		"another session of the tunnel":       session("t-1", "s-2"),
		"the session id under another tunnel": session("t-2", "s-1"),
		"ids that concatenate to the same":    session("t-1s", "-1"),
	} {
		if key(other) == a {
			t.Fatalf("%s: the key of t-1 s-1", name)
		}
	}
	for name, c := range map[string]*cpriv1.CircuitRef{
		"no circuit":         nil,
		"a tunnel's control": {Arrival: &cpriv1.CircuitRef_L2Tp{L2Tp: &cpriv1.L2TpArrival{TunnelId: "t-1", PeerAddress: "192.0.2.1", PeerPort: 1701}}},
		"a first sccrq":      {AcId: "ac-lns", Arrival: &cpriv1.CircuitRef_L2Tp{L2Tp: &cpriv1.L2TpArrival{PeerAddress: "192.0.2.1", PeerPort: 1701}}},
		"a port and vlans":   {AcId: "ac-1", Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{}}},
		"a core interface":   {Arrival: &cpriv1.CircuitRef_CoreInterface{CoreInterface: "core0"}},
		"an empty reference": {},
	} {
		if k, ok := SessionArrivalKey(c); ok || k != "" {
			t.Fatalf("%s: key %q", name, k)
		}
	}
}
