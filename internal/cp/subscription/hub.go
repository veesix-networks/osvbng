// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package subscription is the machinery every publishing frontend
// shares (ADR 0061 point 12; research/netconf.md "The shared
// subscription abstraction"; design/cp-config-and-reconcile.md
// "Publication"): the fan-out of the two bus events a stream reacts
// to, a commit (the running tree changed, gNMI 3.5.2.3, CFG-29,
// CFG-33) and an owner's state.changed with the prefix it re-read
// (ADR 0044 point 3, OS-11, OS-13), and the per-stream loop that
// keeps a view, diffs it against a fresh read on each trigger,
// samples on a timer, heartbeats and dampens. gNMI Subscribe and the
// NETCONF publication (rfc5277, rfc8641) are two sinks over it; a
// third frontend (RESTCONF with rfc8650) would be a third. The
// package imports config and bus and nothing of any frontend, and
// encodes nothing: a Sink does.
//
// Resilience contract (rule 10): a stream is the memory of the
// instance and the connection that hold it; nothing here projects to
// a UP or is per subscriber group, and a client re-subscribes to the
// instance that serves after a failover.
package subscription

import (
	"log/slog"
	"sync"

	eventsv1 "github.com/veesix-networks/osvbng/gen/events/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// Event is what a stream is told: a commit, or the prefix an owner's
// state.changed named. It carries no values; each stream diffs its own
// view against a fresh read, so a slow stream costs nobody else
// anything.
type Event struct {
	Commit bool
	Prefix config.Path
}

// Hub fans the two events out to every registered stream.
type Hub struct {
	log     *slog.Logger
	mu      sync.Mutex
	streams map[*Stream]bool
	subs    []bus.Subscription
}

// NewHub subscribes to the bus; a nil bus is a hub nothing ever
// triggers (tests of Get and Set).
func NewHub(log *slog.Logger, b bus.Bus) *Hub {
	h := &Hub{log: log, streams: map[*Stream]bool{}}
	if b != nil {
		h.subs = append(h.subs,
			b.Subscribe(bus.TopicConfigCommitted, func(bus.Event) { h.fan(Event{Commit: true}) }),
			b.Subscribe(bus.TopicStateChanged, h.onStateChanged))
	}
	return h
}

// Close stops watching the bus.
func (h *Hub) Close() {
	for _, sub := range h.subs {
		sub.Unsubscribe()
	}
}

func (h *Hub) onStateChanged(ev bus.Event) {
	msg, ok := ev.Msg.(*eventsv1.StateChanged)
	if !ok {
		return
	}
	p, err := config.ParsePath(msg.GetPath())
	if err != nil {
		h.log.Warn("state.changed with an unparseable path", "path", msg.GetPath(), "err", err)
		return
	}
	h.fan(Event{Prefix: p})
}

func (h *Hub) fan(ev Event) {
	h.mu.Lock()
	streams := make([]*Stream, 0, len(h.streams))
	for st := range h.streams {
		streams = append(streams, st)
	}
	h.mu.Unlock()
	// Telemetry must never block a commit or an owner (bus rule, ADR
	// 0016; OS-35), and a trigger must never be lost: it names the one
	// prefix the stream re-reads for it, so no later trigger makes good
	// a missing one. A stream that cannot keep up holds one trigger a
	// prefix, reads each once when it gets there, and nothing is
	// missing from its records (rfc8641 3.11.1 needs no
	// incomplete-update).
	for _, st := range streams {
		st.events.Put(ev.subject(), ev)
	}
}

// subject is what a trigger is about: a prefix, or, for a commit, the
// whole tree, which no prefix names.
func (ev Event) subject() string {
	if ev.Commit {
		return ""
	}
	return ev.Prefix.String()
}

func (h *Hub) register(st *Stream) {
	h.mu.Lock()
	h.streams[st] = true
	h.mu.Unlock()
}

func (h *Hub) unregister(st *Stream) {
	h.mu.Lock()
	delete(h.streams, st)
	h.mu.Unlock()
}
