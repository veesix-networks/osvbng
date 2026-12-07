// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"testing"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
)

// The subscriber key is the circuit plus the client identity, and
// never the UP (rule 5, DH4-28): the same frame from either member of
// a group yields the same key. Without a matched circuit the raw
// arrival tuple stands in, in the transport's own vocabulary.
func TestSubscriberKeyNamesNoUP(t *testing.T) {
	cases := []struct {
		name string
		ref  *cpriv1.CircuitRef
		want string
	}{
		{"circuit", &cpriv1.CircuitRef{AcId: "ac-9", Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: 100}}}, "ac-9/02:00:00:00:00:01"},
		{"composed on a port", &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_Handover{Handover: &cpriv1.HandoverArrival{
			Parent: &cpriv1.HandoverArrival_Port{Port: "access0"},
			Tags:   []*cpriv1.ArrivalTag{{Vid: 100, Tpid: 0x88a8}, {Vid: 7}},
		}}}, "access0.100.7/02:00:00:00:00:01"},
		{"composed untagged", &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_Handover{Handover: &cpriv1.HandoverArrival{
			Parent: &cpriv1.HandoverArrival_Port{Port: "access0"},
		}}}, "access0/02:00:00:00:00:01"},
		{"legacy vlan", &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{
			Port: "access0", OuterVlan: 100, InnerVlan: 7,
		}}}, "access0.100.7/02:00:00:00:00:01"},
		{"vxlan", &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_Vxlan{Vxlan: &cpriv1.VxlanArrival{Vni: 42, OuterVlan: 1}}},
			"vni42.1.0/02:00:00:00:00:01"},
		{"nothing", &cpriv1.CircuitRef{}, "/02:00:00:00:00:01"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, up := range []string{"up-1", "up-2"} {
				got := subscriberKey(Trigger{LogicalUP: up, ACID: tc.ref.GetAcId(), Circuit: tc.ref}, "02:00:00:00:00:01")
				if got != tc.want {
					t.Fatalf("%s: got %q, want %q", up, got, tc.want)
				}
			}
		})
	}
	if SessionID("ac-1/02:00:00:00:00:07") != "sess-ac-1-020000000007" {
		t.Fatalf("session id %q", SessionID("ac-1/02:00:00:00:00:07"))
	}
}
