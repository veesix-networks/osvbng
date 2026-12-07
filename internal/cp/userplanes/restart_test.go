// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package userplanes

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// fakeRestarter is up1 as the association server knows it, with what
// is placed on it; a restart it is sent reports the next epoch after a
// moment, as the UP's next StatusReport would.
type fakeRestarter struct {
	fakeSource
	mu       sync.Mutex
	placed   []*upv1.Entity
	sendErr  error
	silent   bool
	restarts int
}

func (f *fakeRestarter) UpStatus(up string) *upv1.StatusReport {
	f.mu.Lock()
	defer f.mu.Unlock()
	return proto.Clone(f.fakeSource.UpStatus(up)).(*upv1.StatusReport)
}

func (f *fakeRestarter) PlacedEntities(string) []*upv1.Entity { return f.placed }

func (f *fakeRestarter) RestartDataplane(string) error {
	if f.sendErr != nil {
		return f.sendErr
	}
	f.restarts++
	if !f.silent {
		go func() {
			time.Sleep(20 * time.Millisecond)
			f.mu.Lock()
			f.status = &upv1.StatusReport{DataplaneEpoch: f.status.GetDataplaneEpoch() + 1}
			f.mu.Unlock()
		}()
	}
	return nil
}

func circuitOn(id, port string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: &upv1.AttachmentCircuit{Id: id,
		Transport: &upv1.AttachmentCircuit_Handover{Handover: &upv1.Handover{Parent: &upv1.Handover_Port{Port: port}}}}}}
}

func groupOn(id string, ports ...string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{Id: id, LogicalPorts: ports}}}
}

// ADR 0049 (DPR-2, DPR-3, DPR-6): the restart is refused for a UP not
// associated, for one whose Hello lacks the bit, and without the
// acknowledgement for one that reports a group active or holds a
// circuit in no group; a drained member is restarted and the answer is
// its next epoch with that report's pending bit, checked against the
// schema's output; a UP that never reports a new life runs out the
// call.
func TestRestartActionRefusesAForwardingUPAndAnswersTheNewEpoch(t *testing.T) {
	restartPoll = 5 * time.Millisecond
	s, err := config.Load(append(config.BaseModules(), Module), config.WithConventions())
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeRestarter{fakeSource: fakeSource{caps: &upv1.Capabilities{}, status: &upv1.StatusReport{DataplaneEpoch: 4,
		Srgs: []*upv1.SrgStatus{{SrgId: "srg-1", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE}}}}}
	f.placed = []*upv1.Entity{groupOn("srg-1", "access0"), circuitOn("ac-1", "access0"), circuitOn("ac-9", "access9")}
	h := RestartAction(f)
	if h.Action().String() != "/user-planes/user-plane/restart-dataplane" {
		t.Fatalf("path %s", h.Action())
	}
	_, action, err := s.Action(config.MustParsePath("/user-planes/user-plane[name=up1]/restart-dataplane"), true)
	if err != nil {
		t.Fatal(err)
	}
	invoke := func(up string, in map[string]any) (map[string]any, error) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		return h.Invoke(ctx, config.ActionCall{Path: config.MustParsePath("/user-planes/user-plane[name=" + up + "]/restart-dataplane"), Input: in})
	}
	refused := func(what string, code codes.Code, want string, in map[string]any) {
		t.Helper()
		_, err := invoke("up1", in)
		if status.Code(err) != code || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", what, err)
		}
	}

	if _, err := invoke("up2", nil); status.Code(err) != codes.Unavailable {
		t.Fatalf("not associated: %v", err)
	}
	refused("no capability", codes.FailedPrecondition, "does not restart its dataplane", nil)
	f.caps = &upv1.Capabilities{DataplaneRestart: true}
	refused("active and ungrouped", codes.FailedPrecondition, "resilience groups active: srg-1; circuits in no group: ac-9", nil)
	f.placed = f.placed[:2]
	refused("active", codes.FailedPrecondition, "resilience groups active: srg-1", nil)
	if f.restarts != 0 {
		t.Fatal("a refused restart was sent")
	}

	// Drained: the group backup, every circuit in it.
	f.status = &upv1.StatusReport{DataplaneEpoch: 4, DataplaneRestartPending: true,
		Srgs: []*upv1.SrgStatus{{SrgId: "srg-1", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_BACKUP}}}
	out, err := invoke("up1", map[string]any{"message": "take the heap"})
	if err != nil || out["dataplane-epoch"] != uint64(5) || out["pending-dataplane-restart"] != false {
		t.Fatalf("drained: %v %v", out, err)
	}
	if _, err := s.ActionOutput(action, out); err != nil {
		t.Fatalf("output against the schema: %v", err)
	}

	// Forwarding but acknowledged.
	f.placed = append(f.placed, circuitOn("ac-9", "access9"))
	if out, err := invoke("up1", map[string]any{"acknowledge-disruption": "true"}); err != nil || out["dataplane-epoch"] != uint64(6) {
		t.Fatalf("acknowledged: %v %v", out, err)
	}

	f.silent = true
	refused("no new life", codes.DeadlineExceeded, "no new dataplane life after epoch 6", map[string]any{"acknowledge-disruption": "true"})
	f.sendErr = errors.New("up1 action channel full")
	refused("send failed", codes.Unavailable, "channel full", map[string]any{"acknowledge-disruption": "true"})
}
