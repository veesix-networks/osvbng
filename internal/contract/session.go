// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package contract

import upv1 "github.com/veesix-networks/osvbng/gen/up/v1"

// SessionClass is the per-subscriber state TR-459 calls session
// contexts: what the UP deletes on CP state loss or a long
// connectivity fault (R-173) and the CP deletes for a UP that lost its
// state (R-174), per ADR 0026. Everything else in the contract is
// configuration, re-asserted by the next sync and kept so new sessions
// establish the moment the peer is back.
var SessionClass = map[string]bool{
	"ipoe_session":  true,
	"pppoe_session": true,
	"l2tp_tunnel":   true,
	"l2tp_session":  true,
	"nat_mapping":   true,
	// A dynamic L2GW line (ADR 0091 point 5); a static map is its
	// circuit's configuration and is no entity of its own.
	"l2gw_circuit": true,
}

// IsSessionClass reports whether an entity type is session state.
func IsSessionClass(typeName string) bool { return SessionClass[typeName] }

// SessionTechnology is the access technology a session entity needs
// its UP to have advertised (ADR 0036 point 6, ADR 0032 point 5 as
// amended 2026-11-10): the CP keeps such an entity out of the desired
// state of a member whose Hello lacks it, rather than have the member
// refuse it one by one (research/srg-admission-with-a-member-absent
// .md, SGA-6). An L2tpSession is the LNS's session and nothing else
// (ADR 0073 point 2: a LAC's is a PppoeSession with its member), so it
// needs the LNS. UNSPECIFIED means the type names no technology (an
// L2tpTunnel, which is either role's and whose members the l2tp
// component tests itself before placing it; NAT mappings) and reaches
// every member as before.
func SessionTechnology(typeName string) upv1.AccessTechnology {
	switch typeName {
	case "ipoe_session":
		return upv1.AccessTechnology_ACCESS_TECHNOLOGY_IPOE
	case "pppoe_session":
		return upv1.AccessTechnology_ACCESS_TECHNOLOGY_PPPOE
	case "l2tp_session":
		return upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2TP_LNS
	case "l2gw_circuit":
		return upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2GW
	}
	return upv1.AccessTechnology_ACCESS_TECHNOLOGY_UNSPECIFIED
}

// HandoffTechnology is the access technology a session entity's
// handoff member needs its UP to have advertised, beside the session's
// own (session.proto, PppoeSession.handoff: "A session with a member is
// placed only on a UP that advertises what the member needs (for l2tp,
// ACCESS_TECHNOLOGY_L2TP_LAC)"). UNSPECIFIED for an entity with no
// member, which needs nothing more.
func HandoffTechnology(e *upv1.Entity) upv1.AccessTechnology {
	if e.GetPppoeSession().GetL2Tp() != nil {
		return upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2TP_LAC
	}
	return upv1.AccessTechnology_ACCESS_TECHNOLOGY_UNSPECIFIED
}

// StatsInterval is the session entity's stats push period (ServiceBundle
// .stats_interval_seconds, TR-459 4.5.46): zero for no push and for an
// entity that is not a subscriber session.
func StatsInterval(e *upv1.Entity) uint32 {
	switch k := e.GetKind().(type) {
	case *upv1.Entity_IpoeSession:
		return k.IpoeSession.GetServices().GetStatsIntervalSeconds()
	case *upv1.Entity_PppoeSession:
		return k.PppoeSession.GetServices().GetStatsIntervalSeconds()
	case *upv1.Entity_L2TpSession:
		// Counted and reported like the other two kinds
		// (SessionStatsReport, reports.proto).
		return k.L2TpSession.GetServices().GetStatsIntervalSeconds()
	}
	return 0
}
