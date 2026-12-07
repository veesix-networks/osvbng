// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package access

import (
	"fmt"
	"strings"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// notReady is the one rule every writer of a group's active role reads
// before it moves the role onto a member (ADR 0066 point 3; research/
// switchover-readiness.md SWR-3, SWR-7; context/design/
// access-handover-and-srg.md "Readiness"): why the member cannot take
// the group, empty when it can. A member is ready for a group when it
// is associated (it has a report), every logical port it holds for the
// group is reported up (TR-459 R-35), and its condition for the group
// is UP (R-33, 6.9.18).
//
// The condition is the member's own word. NOT_READY with its detail is
// what a UP says while it could not serve the group if made active: a
// network instance of the group's prefixes not connected, its
// dataplane's restore unfinished (the agent's notReady). ERROR and
// DOWN are a member that cannot hold the group as asked. A UP that
// never produces NOT_READY (a dataplane with no routing stack, the
// mock) is ready whenever it reports the group UP, so nothing here
// depends on what kind of UP the member is (SWR-10). A member that
// does not report the group at all does not hold it yet.
//
// The CP derives nothing from NetworkInstanceStatus itself (ADR 0038
// point 8 stands): the member folds its instances into the condition,
// one definition with two reports.
func notReady(st *upv1.StatusReport, ports []string, group string) string {
	if st == nil {
		return "not associated"
	}
	if !portsUp(st, ports) {
		return fmt.Sprintf("logical port %s not reported up", strings.Join(ports, ","))
	}
	for _, s := range st.GetSrgs() {
		if s.GetSrgId() != group {
			continue
		}
		if s.GetCondition() == upv1.SrgStatus_CONDITION_UP {
			return ""
		}
		why := strings.TrimPrefix(s.GetCondition().String(), "CONDITION_")
		if s.GetDetail() != "" {
			why += " (" + s.GetDetail() + ")"
		}
		return why
	}
	return "the group is not in its report"
}

// notReadyMembers names each member of a group other than skip that is
// not ready, with its reason, for a log line and a waiting list:
// "up2: NOT_READY (the default network instance is not connected:
// ...)".
func notReadyMembers(status Statuses, g groupConfig, skip string) string {
	var parts []string
	for _, m := range g.Members.Member {
		mc := m.Config
		if mc.UserPlane == skip {
			continue
		}
		if why := notReady(status.UpStatus(mc.UserPlane), mc.LogicalPort, g.Config.Name); why != "" {
			parts = append(parts, mc.UserPlane+": "+why)
		}
	}
	return strings.Join(parts, "; ")
}
