// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"fmt"
	"log/slog"
	"net/netip"
	"slices"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The L2tpTunnel entity (ADR 0069 point 4, ADR 0073 point 1;
// design/l2tp.md "The contract" and "Resilience contract"): its
// builder, its placement on every member of its group and what a
// member is refused for. A LAC session is no entity of this
// component: it is the pppoe frontend's PppoeSession, whose bridge
// member the frontend builds from the l2tp evidence the provider
// writes (lac.go, callEstablished). The L2tpSession of an LNS session
// is first applied here, when its ICCN is accepted, in the shape it
// has before any address (ADR 0087 point 1); from Commit on the
// pipeline applies it, built by the frontend's Entity.
//
// Nothing here is a member's own: the ids are the CP's and the peer's,
// the addresses the operator's and the peer's, the port the peer's,
// the instance and the group names of the tree (rule 5). The entity is
// applied shard-wide and names its group, so it reaches exactly the
// group's members whatever their requested state (contract
// .SessionGroup; rule 10: nothing in it changes at a switchover).

// The entities' type names in a Deletion (contract.EntityKey).
const (
	entityTypeTunnel  = "l2tp_tunnel"
	entityTypeSession = "l2tp_session"
)

// vrfOf is the Vrf entity id of a network instance as an entity names
// it: the instance's name, and empty for the default instance (the
// access module renders a group's local address the same way, and the
// driver resolves both to this node's table).
func vrfOf(v *configView, instance string) string {
	if instance == v.defaultInstance {
		return ""
	}
	return instance
}

// entity is the tunnel's L2tpTunnel with the facts the tunnel holds
// now: on a tunnel we open the peer's id and port are zero until its
// SCCRP is read (ADR 0073 point 1).
func (ht *heldTunnel) entity(f tunnelFacts) *upv1.Entity {
	cfg := ht.cfg
	t := &upv1.L2TpTunnel{
		Id:            cfg.id,
		SrgId:         cfg.resilienceGroup,
		VrfId:         ht.vrf,
		LocalIp:       cfg.localAddress.String(),
		PeerIp:        cfg.peerAddress.String(),
		LocalTunnelId: uint32(f.localTunnelID),
		PeerTunnelId:  uint32(f.peerTunnelID),
		PeerPort:      uint32(f.peerPort),
		DfBit:         cfg.profile.dfBit,
		// ADR 0079 point 9: the data checksum of an IPv4 tunnel; the UP
		// always checksums control and IPv6.
		DataChecksum: cfg.profile.dataChecksum,
		// ADR 0080 point 3: both zero when the profile sets no
		// per-tunnel level.
		ControlRate:  cfg.profile.controlRate,
		ControlBurst: cfg.profile.controlBurst,
	}
	// control_dscp is set only when the rfc3308 exchange agreed our
	// value (L2TP-DS-13), which diffserv.go runs with vbng #563; until
	// then no tunnel is marked.
	return &upv1.Entity{Kind: &upv1.Entity_L2TpTunnel{L2TpTunnel: t}}
}

// applyTunnel places the tunnel's entity on every member of its
// group, or changes it in place when the peer's id and port are
// learned: the same apply, one upsert the driver turns into one call
// (rule 12). The tunnel calls it before its SCCRQ leaves and before
// any session names it (ADR 0071 point 1; rfc2661 5.0, L2TP-95).
func (ht *heldTunnel) applyTunnel(f tunnelFacts) error {
	_, err := ht.c.store.Apply([]*upv1.Entity{ht.entity(f)}, nil)
	return err
}

// unplace deletes a tunnel's entity from every member.
func (c *Component) unplace(id string) {
	if _, err := c.store.Apply(nil, []*upv1.Deletion{{EntityType: entityTypeTunnel, EntityId: id}}); err != nil {
		// The entity stays in the desired state without its tunnel. A
		// UP redirects what arrives for it and the dispatch drops it.
		c.log.Error("l2tp: tunnel entity not deleted", "tunnel", id, "error", err)
	}
}

// sessionEntity is the L2tpSession of a peer's call as the component
// applies it when the ICCN is accepted (ADR 0087 point 1): "both
// session ids, its ac_id, no addressing and the echo offload off".
// Its id is the one the pipeline gives the session's entity at Commit
// (pipeline.SessionID of the subscriber key), so Commit's apply is the
// same entity changed in place (rule 12). send_sequence is set when
// the ICCN carried Sequencing Required and by nothing else (ADR 0069
// point 6, L2TP-109, L2TP-110).
func (ht *heldTunnel) sessionEntity(c connectedCall) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_L2TpSession{L2TpSession: &upv1.L2TpSession{
		Id:             pipeline.SessionID(c.key),
		TunnelId:       ht.cfg.id,
		LocalSessionId: uint32(c.localSessionID),
		PeerSessionId:  uint32(c.peerSessionID),
		AcId:           ht.cfg.circuit,
		SrgId:          ht.cfg.resilienceGroup,
		SendSequence:   c.sequencing,
	}}}
}

// applySession places a peer's call's session on every member of the
// tunnel's group, through the store the tunnel's entity went through.
func (ht *heldTunnel) applySession(c connectedCall) error {
	_, err := ht.c.store.Apply([]*upv1.Entity{ht.sessionEntity(c)}, nil)
	return err
}

// unplaceSession deletes an L2tpSession the component applied, from
// every member. It is asked for only while the pipeline holds no
// session for the call (ADR 0087, Consequences: "Two writers apply
// one entity").
func (c *Component) unplaceSession(id string) {
	if _, err := c.store.Apply(nil, []*upv1.Deletion{{EntityType: entityTypeSession, EntityId: id}}); err != nil {
		c.log.Error("l2tp: session entity not deleted", "session", id, "error", err)
	}
}

// sequences says whether every member of a group that is associated
// advertised l2tp_data_sequencing: an LNS session whose ICCN carried
// Sequencing Required is one a member without it could not take over
// (rule 10; row S24). A member that is away is the fault the group
// absorbs, as in refuse.
func (c *Component) sequences(v *configView, group string) bool {
	for _, up := range v.groupMembers[group] {
		if caps, ok := c.store.Capabilities(up); ok && !caps.GetL2TpDataSequencing() {
			return false
		}
	}
	return true
}

// refuse holds a tunnel that is about to be opened, by us as a LAC or
// by a peer on a tunnel group, to what every member of its group
// advertised, before anything is written or placed (design "The
// contract", "What a UP is refused for, by name"): the technology of
// the role and the L2TP transport, the endpoint's family, the marking
// bit for a profile with a DSCP and the rate limit bit for one with a
// control rate. A LAC also needs data sequencing, without which its
// member "cannot follow the LNS, so a LAC binding on such a member is
// refused at placement" (rfc2661 5.4, L2TP-111, L2TP-112); an LNS
// needs the echo offload (design reading 12: "A tunnel group whose
// member lacks it is refused by name with the L2TP transport, not
// discovered per call"; L2TP-TR-8), which the L2TP_LNS technology
// says by itself: a user plane advertises it only when its dataplane
// terminates sessions and offloads their LCP echo, and the Hello's
// lcp_echo_offload keeps its PPPoE meaning (ADR 0087 point 12). An LNS
// is held to sequencing per call (row S24). A backup that lacks any of
// it could not take the tunnel over (rule 10), so every member is
// asked.
//
// A member with no association is the fault the group absorbs: it is
// skipped and counted, and gets the tunnel from its full sync when it
// returns (research/srg-admission-with-a-member-absent.md, SGA-1 to
// SGA-3, as the pppoe frontend's gate has it).
func (c *Component) refuse(v *configView, group string, role journalv1.L2TpTunnelRecord_Role, profile tunnelProfile, peer netip.Addr) error {
	family, name := upv1.IpFamily_IP_FAMILY_IPV4, "IPv4"
	if peer.Is6() {
		family, name = upv1.IpFamily_IP_FAMILY_IPV6, "IPv6"
	}
	lns := role == journalv1.L2TpTunnelRecord_ROLE_LNS
	technology := upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2TP_LAC
	if lns {
		// With the LNS's keepalive offload (ADR 0087 point 12).
		technology = upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2TP_LNS
	}
	for _, up := range v.groupMembers[group] {
		caps, ok := c.store.Capabilities(up)
		if !ok {
			c.drop(dropMemberAbsent)
			c.sample.Log(slog.LevelInfo, "l2tp: tunnel opened with a member absent", "resilience_group", group, "logical_up", up)
			continue
		}
		var lacks string
		switch {
		case !slices.Contains(caps.GetAccessTechnologies(), technology):
			lacks = "does not advertise " + technology.String()
		// The transport is the tunnel group's circuit, which only an
		// LNS has: a LAC's tunnel rides no circuit of its own (ADR 0087
		// point 12).
		case lns && !slices.Contains(caps.GetTransports(), upv1.Transport_TRANSPORT_L2TP):
			lacks = "does not advertise TRANSPORT_L2TP"
		case !slices.Contains(caps.GetL2TpUnderlayFamilies(), family):
			lacks = "does not list " + name + " in l2tp_underlay_families"
		case !lns && !caps.GetL2TpDataSequencing():
			lacks = "lacks l2tp_data_sequencing, which a LAC needs to follow its LNS"
		case (profile.controlDSCP != nil || profile.sessionDSCP != nil) && !caps.GetL2TpDscpMarking():
			lacks = "lacks l2tp_dscp_marking and tunnel profile " + profile.name + " sets a DSCP"
		case profile.controlRate != 0 && !caps.GetL2TpControlRateLimit():
			lacks = "lacks l2tp_control_rate_limit and tunnel profile " + profile.name + " sets a control-rate"
		default:
			continue
		}
		return fmt.Errorf("user plane %s of resilience group %s %s", up, group, lacks)
	}
	return nil
}
