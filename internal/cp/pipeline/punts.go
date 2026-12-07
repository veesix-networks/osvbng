// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"context"
	"hash/fnv"
	"log/slog"
	"sync/atomic"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/logging"
)

// PuntWorkers runs a UP's punts on a fixed set of workers instead of
// the CPRi stream's one receive goroutine. A punt's exchange step is
// latency, not CPU (the shard's Redis lock, the journal, the SCi
// apply), so handling them one at a time per UP capped session setup
// at the inverse of that latency: about 200 sessions a second in osvbng
// #279's storm while the CP's CPU sat idle. The serialization the
// design asks for is per subscriber key (cp-admission-pipeline.md,
// the Identify stage), which Serialize already enforces; the workers
// add the concurrency across keys.
//
// A frame goes to the worker its source MAC hashes to, so one client's
// frames are handled in the order they arrived (the payload starts at
// the Ethernet header, cpri.proto), and a frame that arrived inside a
// session to the worker that session's arrival hashes to (worker). Each
// worker's queue is bounded and a full one drops the frame and counts
// it (ADR 0010's CPRi discipline: every punted protocol retransmits).
type PuntWorkers struct {
	handle  func(logicalUP string, frame *cpriv1.UpFrame)
	sample  *logging.Sampler
	shards  []chan punt
	dropped atomic.Uint64
}

type punt struct {
	logicalUP string
	frame     *cpriv1.UpFrame
}

// NewPuntWorkers builds workers queues of depth frames each over the
// handler (the pipeline's HandlePunt); Run starts them.
func NewPuntWorkers(log *slog.Logger, handle func(logicalUP string, frame *cpriv1.UpFrame), workers, depth int) *PuntWorkers {
	w := &PuntWorkers{handle: handle, sample: logging.NewSampler(log), shards: make([]chan punt, workers)}
	for i := range w.shards {
		w.shards[i] = make(chan punt, depth)
	}
	return w
}

// Run handles queued punts until ctx ends.
func (w *PuntWorkers) Run(ctx context.Context) {
	for _, ch := range w.shards {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case pt := <-ch:
					w.handle(pt.logicalUP, pt.frame)
				}
			}
		}()
	}
	<-ctx.Done()
}

// worker is the queue a frame goes to. A frame whose arrival names a
// session is one of that session's whatever its payload holds, so it
// is queued by the arrival's key (ADR 0087 point 3): its payload has
// no Ethernet header, and octets 6 to 12 of it are packet body that
// would spread one session's frames over the workers and reorder them.
// Every other frame is queued by its Ethernet source.
func (w *PuntWorkers) worker(frame *cpriv1.UpFrame) uint32 {
	h := fnv.New32a()
	if key, ok := contract.SessionArrivalKey(frame.GetCircuit()); ok {
		h.Write([]byte(key))
	} else if payload := frame.GetPayload(); len(payload) >= 12 {
		h.Write(payload[6:12])
	}
	return h.Sum32() % uint32(len(w.shards))
}

// Handle queues one punt on its client's worker without blocking.
func (w *PuntWorkers) Handle(logicalUP string, frame *cpriv1.UpFrame) {
	select {
	case w.shards[w.worker(frame)] <- punt{logicalUP, frame}:
	default:
		w.sample.Warn("punt queue full, frame dropped", "logical_up", logicalUP, "dropped", w.dropped.Add(1))
	}
}
