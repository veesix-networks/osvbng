// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package access

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

type announcingPlacer struct {
	*fakePlacer
	sent []string
	fail error
}

func (a *announcingPlacer) Announce(up, srg string) error {
	if a.fail != nil {
		return a.fail
	}
	a.sent = append(a.sent, up+"/"+srg)
	return nil
}

// ADR 0083 (TR-459 4.5.47.2 steps 5 to 8; rule 10): a CP managed
// switchover is not over when the old member has been told to stand
// down. The run waits, naming the member, while that member still
// reports the group ACTIVE; once it reports BACKUP the new active
// member is asked to announce, once, and the run converges. A send
// that fails keeps the debt for the next run. A first placement, and a
// run that stands nobody down, announce nothing; a group that left the
// tree, or whose new member is not active after all, owes nothing.
func TestASwitchoverClosesWithTheActiveMembersAnnounce(t *testing.T) {
	comp, _ := start(t)
	if err := commit(t, comp.Datastore(), twoUPs); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	a := &announcingPlacer{fakePlacer: newFakePlacer()}
	r := &reconciler{placer: a}
	run := func() error {
		t.Helper()
		tree, _ := comp.Datastore().Running()
		_, err := r.Reconcile(ctx, tree)
		return err
	}
	move := func(active string) {
		t.Helper()
		if err := commit(t, comp.Datastore(), `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "`+active+`"}}]}}}`); err != nil {
			t.Fatal(err)
		}
	}
	const active, backup = upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE, upv1.SrgStatus_OPERATIONAL_STATE_BACKUP

	// The first placement: up1 active, nobody stood down.
	if err := run(); err != nil || len(a.sent) != 0 || len(r.owed) != 0 {
		t.Fatalf("first placement: %v, announced %v, owed %v", err, a.sent, r.owed)
	}
	a.report("up1", "srg-1", active)
	a.report("up2", "srg-1", backup)

	// To up2. Step 1: up2 is requested active and awaited.
	move("up2")
	if err := run(); !errors.Is(err, errSwitching) || len(r.owed) != 0 {
		t.Fatalf("waiting for the new member: %v, owed %v", err, r.owed)
	}
	// Step 5: up2 reports active, up1 is stood down and still reports
	// active: the run waits on it by name and announces nothing yet.
	a.report("up2", "srg-1", active)
	err := run()
	if !errors.Is(err, errSwitching) || !strings.Contains(err.Error(), "srg-1 on up1 to stand down") {
		t.Fatalf("waiting for the old member: %v", err)
	}
	if a.srg("up1", "srg-1").GetRequestedState() != upv1.Srg_REQUESTED_STATE_BACKUP || len(a.sent) != 0 {
		t.Fatalf("up1 requested %v, announced %v", a.srg("up1", "srg-1").GetRequestedState(), a.sent)
	}
	// Step 8: up1 reports backup. A send that fails is owed still.
	a.report("up1", "srg-1", backup)
	a.fail = errors.New("action channel full")
	if err := run(); !errors.Is(err, errSwitching) || !strings.Contains(err.Error(), "the closing announce on up2") || !r.owed["srg-1"] {
		t.Fatalf("a failed announce: %v, owed %v", err, r.owed)
	}
	a.fail = nil
	if err := run(); err != nil || !reflect.DeepEqual(a.sent, []string{"up2/srg-1"}) || len(r.owed) != 0 {
		t.Fatalf("the closing announce: %v, announced %v, owed %v", err, a.sent, r.owed)
	}
	// Converged: another run announces nothing more.
	if err := run(); err != nil || len(a.sent) != 1 {
		t.Fatalf("a run after the switchover: %v, announced %v", err, a.sent)
	}

	// Back to up1 with the old member's BACKUP report arriving before
	// the new member's ACTIVE one counts (the order overlap-switchover
	// allows): the announce waits for the member that will send it.
	move("up1")
	a.report("up1", "srg-1", active)
	if err := run(); !errors.Is(err, errSwitching) || !r.owed["srg-1"] {
		t.Fatalf("back to up1: %v, owed %v", err, r.owed)
	}
	a.report("up2", "srg-1", backup)
	a.report("up1", "srg-1", backup)
	if err := run(); !errors.Is(err, errSwitching) || !strings.Contains(err.Error(), "srg-1 on up1 to report active") || len(a.sent) != 1 || !r.owed["srg-1"] {
		t.Fatalf("the new member not active yet: %v, announced %v, owed %v", err, a.sent, r.owed)
	}
	a.report("up1", "srg-1", active)
	if err := run(); err != nil || !reflect.DeepEqual(a.sent, []string{"up2/srg-1", "up1/srg-1"}) || len(r.owed) != 0 {
		t.Fatalf("the closing announce back on up1: %v, announced %v, owed %v", err, a.sent, r.owed)
	}

	// A group that left the tree while it owed owes nothing.
	r.owed = map[string]bool{"srg-gone": true}
	if err := run(); err != nil && !errors.Is(err, errSwitching) {
		t.Fatal(err)
	}
	if len(r.owed) != 0 || len(a.sent) != 2 {
		t.Fatalf("a group that left: owed %v, announced %v", r.owed, a.sent)
	}
}

// OS-32 (ADR 0044 point 8, ADR 0037; rule 10): the announce goes to
// every member whose own last report holds the group ACTIVE and to no
// backup, by the reports and not the configured active member (across
// a 4.5.47.2 overlap both report active and both announce); a group no
// member holds active is FailedPrecondition; a send that fails on
// every active member is Unavailable.
func TestAnnounceActionGoesToTheActiveMembers(t *testing.T) {
	comp, p := start(t)
	if err := commit(t, comp.Datastore(), twoUPs); err != nil {
		t.Fatal(err)
	}
	a := &announcingPlacer{fakePlacer: p}
	h := AnnounceAction(a)
	waitFor(t, "placements", func() bool { return p.srg("up1", "srg-1") != nil && p.srg("up2", "srg-1") != nil })
	if h.Action().String() != "/access/resilience-groups/resilience-group/announce" {
		t.Fatalf("path %s", h.Action())
	}
	call := config.ActionCall{Path: config.MustParsePath("/access/resilience-groups/resilience-group[name=srg-1]/announce")}
	if _, err := h.Invoke(context.Background(), call); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("no report: %v", err)
	}
	p.report("up1", "srg-1", upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE)
	p.report("up2", "srg-1", upv1.SrgStatus_OPERATIONAL_STATE_BACKUP)
	out, err := h.Invoke(context.Background(), call)
	if err != nil || len(a.sent) != 1 || a.sent[0] != "up1/srg-1" {
		t.Fatalf("%v %v sent %v", out, err, a.sent)
	}
	if got := out["announced-to"].([]string); len(got) != 1 || got[0] != "up1" {
		t.Fatalf("output %v", out)
	}
	// Both active in the overlap: both announce.
	p.report("up2", "srg-1", upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE)
	a.sent = nil
	if _, err := h.Invoke(context.Background(), call); err != nil || len(a.sent) != 2 {
		t.Fatalf("overlap: %v sent %v", err, a.sent)
	}
	a.fail = errors.New("up1 is not associated")
	if _, err := h.Invoke(context.Background(), call); status.Code(err) != codes.Unavailable {
		t.Fatalf("every send failed: %v", err)
	}
	call.Path = config.MustParsePath("/access/resilience-groups/resilience-group[name=srg-9]/announce")
	if _, err := h.Invoke(context.Background(), call); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("a group no member reports: %v", err)
	}
}
