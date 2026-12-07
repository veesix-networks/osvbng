// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"net/netip"
	"testing"

	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// ADR 0074 point 9, reading 6 (L2TP-RAD-13, 18, 20): what an LNS hands
// its AAA for the Access-Request is the tunnel in use, the LAC's Host
// Name as the client's name and the Call Serial Number, never the
// Private Group ID or its own name; over an IPv6 underlay the medium is
// IPv6.
func TestAnLnsSessionsAaaHintsAreItsTunnelWithoutThePrivateNames(t *testing.T) {
	call := lnsCall{localAddress: netip.MustParseAddr("2001:db8::1"), peerAddress: netip.MustParseAddr("2001:db8::77"), peerHostName: "lac.example", hostName: "lns.example"}
	call.callSerialNumber, call.privateGroupID = 9, "vpn-blue"
	got := hints(lnsView(call).attributes())
	want := pipeline.TunnelSet{Type: 3, Medium: 2, ClientEndpoint: "2001:db8::77", ServerEndpoint: "2001:db8::1", ClientAuthID: "lac.example", Connection: "9"}
	if got != want {
		t.Fatalf("hints %+v", got)
	}
	if a := lnsView(call).attributes(); a.GetPrivateGroupId() != "vpn-blue" || a.GetServerAuthId() != "lns.example" {
		t.Fatalf("the record's view %+v", a)
	}
}
