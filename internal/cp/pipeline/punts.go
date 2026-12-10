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
// worker's queue is bounded and never blocks the CPRi stream (ADR
// 0010): what it cannot take is dropped and counted.
//
// What is dropped first is decided by the frame's class (ADR 0099
// point 5; cpri.proto PuntClass). Not every punted message is sent
// again: a DHCPRELEASE and a PADT are sent once (rfc2131 4.4.6, rfc2516
// 5.5), and when a full queue dropped whatever arrived, a mass release
// left a fifth of its sessions on record with their subscribers gone
// (research/control-overload.md, M5). So a queue takes a new frame only
// while it is under an eighth of its depth and a continuing one under a
// quarter, and keeps the rest for the frames that end a session. It is
// one queue all the same, so one client's frames stay in order, which a
// queue per class would not keep (a release overtaking the REQUEST
// before it). A frame with no class, from a UP that names none, is
// taken until the queue is full, as every frame was.
type PuntWorkers struct {
	handle func(logicalUP string, frame *cpriv1.UpFrame)
	sample *logging.Sampler
	shards []chan punt
	// room is how deep a queue may be and still take a frame of each
	// class; dropped counts what was refused, by class.
	room    [puntClasses]int
	dropped [puntClasses]atomic.Uint64
}

// puntClasses is the number of PuntClass values, the unspecified one
// included: the arrays above are indexed by the enum.
const puntClasses = 4

// The share of a queue's depth each class may fill (ADR 0099 point 5).
const (
	newShare        = 8
	continuingShare = 4
)

// puntDropReasons are the reasons the drops are counted under in
// subscriber-management/drops, by class.
var puntDropReasons = [puntClasses]string{
	cpriv1.PuntClass_PUNT_CLASS_UNSPECIFIED: "punt queue full: frame without a class",
	cpriv1.PuntClass_PUNT_CLASS_NEW:         "punt queue full: new",
	cpriv1.PuntClass_PUNT_CLASS_CONTINUING:  "punt queue full: continuing",
	cpriv1.PuntClass_PUNT_CLASS_ENDING:      "punt queue full: ending",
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
	w.room = [puntClasses]int{
		cpriv1.PuntClass_PUNT_CLASS_UNSPECIFIED: depth,
		cpriv1.PuntClass_PUNT_CLASS_NEW:         max(depth/newShare, 1),
		cpriv1.PuntClass_PUNT_CLASS_CONTINUING:  max(depth/continuingShare, 1),
		cpriv1.PuntClass_PUNT_CLASS_ENDING:      depth,
	}
	return w
}

// CountPuntDrops puts what the punt workers refuse into the core's
// subscriber-management/drops, a reason per class. Called once at
// wiring, before the first punt.
func (p *Pipeline) CountPuntDrops(w *PuntWorkers) { p.puntDrops = w.Drops }

// injectDropReason is the reason a frame the CPRi server shed on its
// way to a UP is counted under in subscriber-management/drops.
const injectDropReason = "frame to the user plane dropped: send queue full"

// CountInjectDrops puts the frames the CPRi server shed toward a UP
// (cpri.Server.Dropped) into the core's subscriber-management/drops.
// Called once at wiring, before the first frame.
func (p *Pipeline) CountInjectDrops(dropped func() uint64) { p.injectDrops = dropped }

// Drops is what the workers refused, by reason. Only reasons that
// happened are returned.
func (w *PuntWorkers) Drops() map[string]uint64 {
	out := map[string]uint64{}
	for class := range w.dropped {
		if n := w.dropped[class].Load(); n > 0 {
			out[puntDropReasons[class]] = n
		}
	}
	return out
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
// A frame redirected from the core side is a server's (ADR 0039 point
// 2), and its Ethernet source is the next hop's, one address for every
// reply of every server: by it they shared one worker, which answered
// 44 relayed subscribers a second and shed the rest (ADR 0010's
// amendment of 2026-12-10, point 17). It is queued by the hash of the
// whole packet. Two replies for one client may then run on two
// workers: the per-subscriber lock serializes them, and a server's
// replies to one client follow each other by cause, an ACK only after
// the REQUEST its OFFER drew. Every other frame is queued by its
// Ethernet source.
func (w *PuntWorkers) worker(frame *cpriv1.UpFrame) uint32 {
	h := fnv.New32a()
	if key, ok := contract.SessionArrivalKey(frame.GetCircuit()); ok {
		h.Write([]byte(key))
	} else if frame.GetCircuit().GetCoreInterface() != "" {
		h.Write(frame.GetPayload())
	} else if payload := frame.GetPayload(); len(payload) >= 12 {
		h.Write(payload[6:12])
	}
	return h.Sum32() % uint32(len(w.shards))
}

// Handle queues one punt on its client's worker without blocking, or
// drops it when the queue is past what its class may fill. The depth
// read is not exact with several streams queueing at once, and need
// not be: the shares are far apart. A class this build does not know
// is served as continuing.
func (w *PuntWorkers) Handle(logicalUP string, frame *cpriv1.UpFrame) {
	class := frame.GetPuntClass()
	if class < 0 || int(class) >= puntClasses {
		class = cpriv1.PuntClass_PUNT_CLASS_CONTINUING
	}
	ch := w.shards[w.worker(frame)]
	if len(ch) < w.room[class] {
		select {
		case ch <- punt{logicalUP, frame}:
			return
		default:
		}
	}
	w.sample.Warn(puntDropReasons[class], "logical_up", logicalUP, "dropped", w.dropped[class].Add(1))
}
