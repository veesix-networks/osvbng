// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package userplanes

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// loadTimeout is how long a read of the state waits for a user plane's
// load (ADR 0134): the answer is a read of memory, and the rest of the
// state is not held up for one that does not come.
const loadTimeout = 2 * time.Second

// provideLoad fills user-plane[name]/load for a read that covers it; one
// of anything else asks no user plane.
func (p provider) provideLoad(ctx context.Context, prefix config.Path, v *config.View) error {
	if p.src == nil || (len(prefix) > 2 && prefix[2].Name != "load") {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, loadTimeout)
	defer cancel()
	type answer struct {
		at   config.Path
		load map[string]any
	}
	var (
		answers []answer
		wg      sync.WaitGroup
		mu      sync.Mutex
	)
	for _, entry := range v.Entries(listPath) {
		name := entry[len(entry)-1].Keys["name"]
		if len(prefix) > 1 && prefix[1].Keys["name"] != "" && prefix[1].Keys["name"] != name || !p.src.Associated(name) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			l, err := p.src.Load(ctx, name)
			obj := map[string]any{}
			if err != nil {
				obj["state"] = map[string]any{"error": err.Error()}
			} else {
				obj = renderLoad(l)
			}
			mu.Lock()
			defer mu.Unlock()
			answers = append(answers, answer{append(append(config.Path(nil), entry...), config.Elem{Name: "load"}), obj})
		}()
	}
	wg.Wait()
	var errs []error
	for _, a := range answers {
		errs = append(errs, v.Merge(a.at, a.load))
	}
	return errors.Join(errs...)
}

// renderLoad is a dataplane's load as the model has it.
func renderLoad(l *upv1.DataplaneLoad) map[string]any {
	var workers, queues, spreads, losses, pools []any
	for _, w := range l.GetWorkers() {
		workers = append(workers, map[string]any{"index": w.GetIndex(), "state": map[string]any{
			"index": w.GetIndex(), "cpu": w.GetCpu(), "packets-per-poll": w.GetPacketsPerPoll(), "polls-per-second": w.GetPollsPerSecond(),
			"counters": map[string]any{"handed-over": w.GetHandedOver(), "hand-over-drops": w.GetHandOverDrops()}}})
	}
	for _, q := range l.GetReceiveQueues() {
		st := map[string]any{"port": q.GetPort(), "member": q.GetMember(), "queue": q.GetQueue(), "worker": q.GetWorker()}
		if q.RxPackets != nil {
			st["counters"] = map[string]any{"in-packets": q.GetRxPackets(), "in-octets": q.GetRxOctets()}
		}
		queues = append(queues, map[string]any{"port": q.GetPort(), "member": q.GetMember(), "queue": q.GetQueue(), "state": st})
	}
	for _, s := range l.GetReceiveSpreads() {
		st := map[string]any{"port": s.GetPort(), "member": s.GetMember(), "counters": map[string]any{"rules-refused": s.GetRulesRefused()}}
		if kinds := enumNames(len(s.GetSoftware()), func(i int) string { return s.GetSoftware()[i].String() }, "KIND_"); len(kinds) > 0 {
			st["software"] = kinds
		}
		spreads = append(spreads, map[string]any{"port": s.GetPort(), "member": s.GetMember(), "state": st})
	}
	for _, p := range l.GetPortLosses() {
		counters := map[string]any{
			"queue-full-drops": p.GetRxMissed(), "no-buffer-drops": p.GetRxNoBuffer(), "in-errors": p.GetRxErrors(), "out-errors": p.GetTxErrors()}
		if p.RxPortBuffer != nil {
			counters["port-buffer-drops"] = p.GetRxPortBuffer()
		}
		losses = append(losses, map[string]any{"port": p.GetPort(), "member": p.GetMember(), "state": map[string]any{
			"port": p.GetPort(), "member": p.GetMember(), "counters": counters}})
	}
	for _, b := range l.GetBufferPools() {
		pools = append(pools, map[string]any{"numa-node": b.GetNumaNode(), "state": map[string]any{
			"numa-node": b.GetNumaNode(), "used": b.GetUsed(), "available": b.GetAvailable()}})
	}
	out := map[string]any{"state": map[string]any{"control-answer-microseconds": l.GetControlAnswerUs()}}
	for name, list := range map[string][]any{"workers/worker": workers, "receive-queues/receive-queue": queues,
		"receive-spreads/receive-spread": spreads, "port-losses/port-loss": losses, "buffer-pools/buffer-pool": pools} {
		if len(list) > 0 {
			outer, inner, _ := strings.Cut(name, "/")
			out[outer] = map[string]any{inner: list}
		}
	}
	return out
}
