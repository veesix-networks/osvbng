// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"net/netip"
	"strconv"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// A session's tunnel as AAA names it (ADR 0074 points 9 and 10;
// rfc2868 3.1 to 3.4, 3.6, 3.7, 3.9, 3.10; rfc2867 4.1): what an LNS
// puts in its Access-Request and what both roles' accounting records
// carry. The RADIUS provider reads it and no L2TP evidence, so a second
// tunnel protocol writes the same view.

// tunnelView is the view of one session. The LAC is the tunnel's
// initiator, so its address is the client endpoint and the LNS's the
// server endpoint, whichever end this CP is (rfc2868 3.3, 3.4); the
// Auth-IDs are the two ends' Host Names the same way (3.9, 3.10). The
// connection is the Call Serial Number in decimal (rfc2867 2: it SHOULD
// be used for L2TP). An empty name is not held and is not sent.
type tunnelView struct {
	lac, lns                 netip.Addr
	lacName, lnsName         string
	assignmentID, privateGID string
	callSerialNumber         uint32
}

func (v tunnelView) attributes() *journalv1.TunnelAttributes {
	medium := uint32(tunnelMediumIPv4)
	if v.lns.Is6() {
		medium = tunnelMediumIPv6
	}
	return &journalv1.TunnelAttributes{
		Type:           tunnelTypeL2TP,
		Medium:         medium,
		ClientEndpoint: v.lac.String(),
		ServerEndpoint: v.lns.String(),
		Connection:     strconv.FormatUint(uint64(v.callSerialNumber), 10),
		AssignmentId:   v.assignmentID,
		PrivateGroupId: v.privateGID,
		ClientAuthId:   v.lacName,
		ServerAuthId:   v.lnsName,
	}
}

// hints is an LNS's Access-Request set (ADR 0074 point 9, reading 6):
// the type, the medium, both endpoints, the LAC's Host Name as
// Tunnel-Client-Auth-ID and the connection, never the Private Group
// ID, the Assignment-ID or our own name.
func hints(a *journalv1.TunnelAttributes) pipeline.TunnelSet {
	return pipeline.TunnelSet{Type: a.GetType(), Medium: a.GetMedium(), ClientEndpoint: a.GetClientEndpoint(), ServerEndpoint: a.GetServerEndpoint(),
		ClientAuthID: a.GetClientAuthId(), Connection: a.GetConnection()}
}

// lacView is a LAC session's tunnel: we are the LAC, under the Host
// Name we sent (the set's Tunnel-Client-Auth-ID or the profile's, ADR
// 0074 point 7). The LNS's name is held only when the tunnel was opened
// under a Tunnel-Server-Auth-ID, which its SCCRP's Host Name was then
// required to equal (row S8): the tunnel's, not the joining session's
// set, since the server name is no member of the tunnel key and a
// session joins a tunnel another set opened. The Assignment-ID only
// when the set named one.
func lacView(cfg tunnelConfig, c candidate, callSerialNumber uint32) tunnelView {
	name := cfg.clientName
	if name == "" {
		name = cfg.profile.hostName
	}
	return tunnelView{lac: cfg.localAddress, lns: cfg.peerAddress, lacName: name, lnsName: cfg.serverName,
		assignmentID: c.key.assignmentID, privateGID: c.set.PrivateGroupID, callSerialNumber: callSerialNumber}
}

// lnsView is an LNS session's tunnel: the peer is the LAC.
func lnsView(call lnsCall) tunnelView {
	return tunnelView{lac: call.peerAddress, lns: call.localAddress, lacName: call.peerHostName, lnsName: call.hostName,
		privateGID: call.privateGroupID, callSerialNumber: call.callSerialNumber}
}
