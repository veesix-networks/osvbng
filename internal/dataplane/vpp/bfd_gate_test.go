// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// ADR 0109 point 4 under rule 12: the gate of a group's BFD sessions
// is one call a change and none for a group already where it is asked
// to be; a gate the plugin refuses is the group's error; a session
// installed in a group that is backup here reports nothing; and an
// adoption that cannot read the gates is refused.
func TestTheIpoeBfdGateIsOneCallAndItsRefusalTheGroups(t *testing.T) {
	d, api := withIpoeBfd(t)
	api.failNext = "ipoe gate"
	mustFail(t, d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP, "10.1.1.1")), "ipoe gate on srg-1")
	mustApply(t, d, "srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP, "10.1.1.1"))
	api.calls = nil
	d.groupMu.Lock()
	err := d.gateIpoeGroup(context.Background(), api, "srg-1", true)
	d.groupMu.Unlock()
	if err != nil || len(api.calls) != 0 {
		t.Fatalf("a gate already where it is asked to be: %v %q", err, api.calls)
	}

	var got []*upv1.SessionEvent
	d.cfg.OnSessionEvent = func(e *upv1.SessionEvent) { got = append(got, e) }
	mustApply(t, d, "ipoe_session", "sess-1", bfdSession("sess-1", "10.1.1.10", bfdOf(9, 1000)))
	if len(got) != 0 {
		t.Fatalf("a backup's session reported its install: %v", got)
	}

	// A change for a session that left between the plugin's report and
	// the read of it is forwarded with what the plugin said alone.
	d.circuits.mu.Lock()
	d.circuits.sessionsByBfd[bfdKey{101, "10.1.1.99"}] = "sess-gone"
	d.circuits.mu.Unlock()
	d.onIpoeBfd(ipoeBfdEvent{ipoeKey: ipoeKey{SwIfIndex: 101, IPv4: "10.1.1.99"}, State: 1, PreviousState: 3})
	if len(got) != 1 || got[0].GetSessionId() != "sess-gone" || got[0].GetBfd().GetState() != upv1.BfdStatus_STATE_DOWN || got[0].GetBfd().GetLocalDiscriminator() != 0 {
		t.Fatalf("the event of a session that left: %v", got)
	}

	adopting := adoptingDriver(map[string]string{"eth1": "access0"})
	adopting.caps.Ipoe.Bfd, adopting.caps.Ipoe.GroupGate = true, true
	staged := stagedDataplane(t)
	staged.failDump = "ipoe_groups"
	if _, err := adopting.adopt(context.Background(), staged); err == nil || !strings.Contains(err.Error(), "adopt: ") || !strings.Contains(err.Error(), "ipoe_groups") {
		t.Fatalf("an adoption that cannot read the gates: %v", err)
	}
}
