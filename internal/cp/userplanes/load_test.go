// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package userplanes

import (
	"context"
	"errors"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// ADR 0134: the load is asked of an associated user plane when a read covers
// it, for all of them or for the one the request names, and never for a read
// of something else; one that gives none says why.
func TestLoadIsAskedForWhenItIsRead(t *testing.T) {
	packets, octets := uint64(20), uint64(2000)
	src := &fakeSource{load: &upv1.DataplaneLoad{
		Workers: []*upv1.WorkerLoad{{Index: 1, Cpu: 5, PacketsPerPoll: 200, PollsPerSecond: 90000, HandedOver: 55, HandOverDrops: 2}},
		ReceiveQueues: []*upv1.ReceiveQueue{{Port: "access0", Queue: 3, Worker: 1, RxPackets: &packets, RxOctets: &octets},
			{Port: "core0", Member: 1, Queue: 0, Worker: 1}},
		ControlAnswerUs: 90,
		ReceiveSpreads:  []*upv1.ReceiveSpread{{Port: "access0", Software: []upv1.ReceiveSpread_Kind{upv1.ReceiveSpread_KIND_MPLS, upv1.ReceiveSpread_KIND_L2_LINES}, RulesRefused: 2}, {Port: "core0"}},
		PortLosses:      []*upv1.PortLoss{{Port: "access0", RxMissed: 4, RxErrors: 1, RxPortBuffer: &packets}, {Port: "core0"}},
		BufferPools:     []*upv1.BufferPool{{NumaNode: 1, Used: 100, Available: 900}}}}
	comp, ctx := start(t, src)
	up1 := "/user-planes/user-plane[name=up1]"
	for _, asked := range []string{"/user-planes", up1, up1 + "/load"} {
		src.asked = 0
		tree, err := comp.State(ctx, nil, []config.Path{config.MustParsePath(asked)})
		if err != nil {
			t.Fatal(err)
		}
		for p, want := range map[string]string{
			"/workers/worker[index=1]/state/cpu":                                                       "5",
			"/workers/worker[index=1]/state/packets-per-poll":                                          "200",
			"/workers/worker[index=1]/state/counters/hand-over-drops":                                  "2",
			"/receive-queues/receive-queue[port=access0][member=0][queue=3]/state/worker":              "1",
			"/receive-queues/receive-queue[port=access0][member=0][queue=3]/state/counters/in-packets": "20",
			"/receive-queues/receive-queue[port=core0][member=1][queue=0]/state/counters":              "<absent>",
			"/port-losses/port-loss[port=access0][member=0]/state/counters/queue-full-drops":           "4",
			"/port-losses/port-loss[port=access0][member=0]/state/counters/port-buffer-drops":          "20",
			"/port-losses/port-loss[port=core0][member=0]/state/counters/port-buffer-drops":            "<absent>",
			"/buffer-pools/buffer-pool[numa-node=1]/state/available":                                   "900",
			"/state/control-answer-microseconds":                                                       "90",
			"/receive-spreads/receive-spread[port=access0][member=0]/state/software":                   "L2_LINES MPLS",
			"/receive-spreads/receive-spread[port=access0][member=0]/state/counters/rules-refused":     "2",
			"/receive-spreads/receive-spread[port=core0][member=0]/state/software":                     "<absent>",
			"/state/error": "<absent>",
		} {
			if got := leaf(t, tree, up1+"/load"+p); got != want {
				t.Errorf("read of %s: %s = %q, want %q", asked, p, got, want)
			}
		}
		if src.asked != 1 {
			t.Errorf("read of %s asked %d times, want the one associated user plane once", asked, src.asked)
		}
	}
	src.asked = 0
	for _, other := range []string{up1 + "/state", "/user-planes/user-plane[name=up2]"} {
		if _, err := comp.State(ctx, nil, []config.Path{config.MustParsePath(other)}); err != nil {
			t.Fatal(err)
		}
	}
	if src.asked != 0 {
		t.Errorf("a read of something else asked for the load %d times", src.asked)
	}
	src.loadErr = errors.New("up1 did not answer")
	tree, err := comp.State(context.Background(), nil, []config.Path{root})
	if err != nil {
		t.Fatal(err)
	}
	if got := leaf(t, tree, up1+"/load/state/error"); got != "up1 did not answer" {
		t.Errorf("error %q", got)
	}
}
