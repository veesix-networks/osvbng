// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cpri

import (
	"fmt"
	"strings"
	"testing"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
)

func TestPuntAttrsNameTheArrival(t *testing.T) {
	render := func(arrival any) string {
		var ref *cpriv1.CircuitRef
		switch a := arrival.(type) {
		case *cpriv1.CircuitRef_Vlan:
			ref = &cpriv1.CircuitRef{AcId: "ac-1", Arrival: a}
		case *cpriv1.CircuitRef_Vxlan:
			ref = &cpriv1.CircuitRef{AcId: "ac-1", Arrival: a}
		case *cpriv1.CircuitRef_Pseudowire:
			ref = &cpriv1.CircuitRef{AcId: "ac-1", Arrival: a}
		}
		return strings.TrimSpace(fmt.Sprintln(PuntAttrs("up-1", &cpriv1.UpFrame{Circuit: ref, Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4, Payload: []byte{1, 2}})...))
	}
	cases := map[string]any{
		"port access0 outer_vlan 100 inner_vlan 7": &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: 100, InnerVlan: 7}},
		"vni 5001":                      &cpriv1.CircuitRef_Vxlan{Vxlan: &cpriv1.VxlanArrival{Vni: 5001}},
		"pw_neighbor 10.0.0.1 pw_id 42": &cpriv1.CircuitRef_Pseudowire{Pseudowire: &cpriv1.PseudowireArrival{Neighbor: "10.0.0.1", PwId: 42}},
	}
	for want, arrival := range cases {
		got := render(arrival)
		if !strings.HasPrefix(got, "logical_up up-1 ac ac-1 protocol PROTOCOL_DHCPV4 bytes 2") || !strings.HasSuffix(got, want) {
			t.Errorf("%s: %s", want, got)
		}
	}
	if got := strings.TrimSpace(fmt.Sprintln(PuntAttrs("up-1", &cpriv1.UpFrame{})...)); !strings.HasSuffix(got, "bytes 0") {
		t.Errorf("no circuit: %s", got)
	}
}
