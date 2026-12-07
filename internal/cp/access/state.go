// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package access

import (
	"context"
	"errors"
	"slices"
	"strings"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The members' state (ADR 0044 point 6, OS-27; design/operational-
// state.md "The members' state"): every group's member[user-plane]/
// state carries requested-state from the Srg entity the server placed
// for the member and operational-state, condition and detail from the
// member's last StatusReport, requested versus operational side by
// side. The group's requested active member is the re-exported
// active-member the group already has.

// StateSource is what the provider reads: the placed entity and the
// last report, both cp.Server's memory. A Placer that is not one (a
// test's fake) registers no provider.
type StateSource interface {
	Statuses
	PlacedEntity(logicalUP, typeName, id string) (*upv1.Entity, bool)
	// PlacedUPs is every user-plane the server has placed on.
	PlacedUPs() []string
}

var (
	accessRoot = config.MustParsePath("/access")
	groupsList = config.MustParsePath("/access/resilience-groups/resilience-group")
)

// GroupEntry is the path of one group's list entry, what the
// state.changed of its members names.
func GroupEntry(name string) config.Path {
	return config.Path{{Name: "access"}, {Name: "resilience-groups"}, {Name: "resilience-group", Keys: map[string]string{"name": name}}}
}

type membersProvider struct{ src StateSource }

func (membersProvider) Prefix() config.Path { return accessRoot }

func (mp membersProvider) Provide(_ context.Context, _ config.Path, v *config.View) error {
	errs := mp.terminators(v)
	for _, group := range v.Entries(groupsList) {
		name := group[len(group)-1].Keys["name"]
		for _, member := range v.Entries(append(append(config.Path(nil), group...), config.Elem{Name: "members"}, config.Elem{Name: "member"})) {
			up := member[len(member)-1].Keys["user-plane"]
			obj := map[string]any{}
			if e, ok := mp.src.PlacedEntity(up, "srg", name); ok {
				if st := e.GetSrg().GetRequestedState(); st != upv1.Srg_REQUESTED_STATE_UNSPECIFIED {
					obj["requested-state"] = strings.TrimPrefix(st.String(), "REQUESTED_STATE_")
				}
			}
			if st := reported(mp.src.UpStatus(up), name); st != nil {
				if st.GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_UNSPECIFIED {
					obj["operational-state"] = strings.TrimPrefix(st.GetOperationalState().String(), "OPERATIONAL_STATE_")
				}
				if st.GetCondition() != upv1.SrgStatus_CONDITION_UNSPECIFIED {
					obj["condition"] = strings.TrimPrefix(st.GetCondition().String(), "CONDITION_")
				}
				if st.GetDetail() != "" {
					obj["detail"] = st.GetDetail()
				}
			}
			if len(obj) == 0 {
				continue // nothing placed, nothing reported: nothing in use
			}
			errs = append(errs, v.Merge(append(append(config.Path(nil), member...), config.Elem{Name: "state"}), obj))
		}
	}
	return errors.Join(errs...)
}

var terminatorsList = config.MustParsePath("/access/vxlan-terminators/vxlan-terminator")

// terminators fills each VXLAN terminator's state/member[user-plane]
// from the members' reports (contract v0.17; ADR 0091 point 4, EVPN-8):
// the remote in force and, learned by EVPN, what was learned and why
// the tunnel forwards to none. The user-planes it is placed on are the
// server's (PlacedUPs, PlacedEntity), never the groups' entries: a read
// of one terminator's state assembles that subtree alone. One placed
// there that does not report it (not associated) has no entry.
func (mp membersProvider) terminators(v *config.View) []error {
	ups := mp.src.PlacedUPs()
	slices.Sort(ups)
	var errs []error
	for _, entry := range v.Entries(terminatorsList) {
		name := entry[len(entry)-1].Keys["name"]
		var list []any
		for _, up := range ups {
			if _, placed := mp.src.PlacedEntity(up, "vxlan_terminator", name); !placed {
				continue
			}
			st := terminatorReported(mp.src.UpStatus(up), name)
			if st == nil {
				continue
			}
			obj := map[string]any{"user-plane": up}
			if st.GetRemoteAddress() != "" {
				obj["remote-address"] = st.GetRemoteAddress()
			}
			if l := st.GetLearnedRemoteAddresses(); len(l) > 0 {
				learned := make([]any, len(l))
				for i, a := range l {
					learned[i] = a
				}
				obj["learned-remote-address"] = learned
			}
			if st.GetDetail() != "" {
				obj["detail"] = st.GetDetail()
			}
			list = append(list, map[string]any{"user-plane": up, "state": obj})
		}
		if len(list) == 0 {
			continue
		}
		errs = append(errs, v.Merge(append(append(config.Path(nil), entry...), config.Elem{Name: "state"}),
			map[string]any{"members": map[string]any{"member": list}}))
	}
	return errs
}

// terminatorReported is the terminator's status in a member's report,
// nil when the report does not carry it.
func terminatorReported(r *upv1.StatusReport, id string) *upv1.VxlanTerminatorStatus {
	for _, st := range r.GetVxlanTerminators() {
		if st.GetId() == id {
			return st
		}
	}
	return nil
}

// reported is the group's status in a member's report, nil when the
// report does not carry it (or there is no report).
func reported(r *upv1.StatusReport, group string) *upv1.SrgStatus {
	for _, st := range r.GetSrgs() {
		if st.GetSrgId() == group {
			return st
		}
	}
	return nil
}
