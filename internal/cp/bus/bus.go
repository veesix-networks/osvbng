// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package bus is the event bus between CP components (ADR 0016,
// context/design/cp-component-architecture.md, Events).
//
// Two rules shape it. First, state transitions ride the journal and
// the event is the notification, never the record: losing an event
// must never lose a subscriber, so a slow subscriber is dropped on,
// counted, and never allowed to block a publisher. Second, every
// event crosses the bus as a protobuf message with a topic and a
// subject key, so pointing the bus at an external broker later (NATS
// or Redis Streams, ADR 0016's open decision) is a second transport
// behind this interface and not a change to any component.
//
// Ordering: each subscription has one delivery goroutine and one
// bounded FIFO, so a subscriber sees events in publish order. That is
// stronger than the per-key ordering the design asks for and costs
// nothing extra; a broker transport must preserve at least per-key
// order. A topic whose events say what is, not what happened, keeps the
// newest event of each subject instead and drops none (topics.go,
// subjects): it preserves the order of one subject's events and may
// leave out those a newer one replaced.
//
// Resilience contract (rule 10): the bus holds no durable state and
// projects nothing; a CP replica that takes over starts with an empty
// bus and rebuilds every subscriber's view from the journal.
package bus

import (
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/veesix-networks/osvbng/internal/cp/latest"
	"github.com/veesix-networks/osvbng/internal/logging"
)

// Event is one notification. Key is the subject the event is about
// (a subscriber key, a logical UP, a config generation) and is what a
// broker transport partitions on; empty means no subject.
type Event struct {
	Topic string
	Key   string
	At    time.Time
	Msg   proto.Message
}

// Handler receives events on the subscription's own goroutine; a slow
// handler fills that subscription's queue and nobody else's.
type Handler func(Event)

type Subscription interface {
	Unsubscribe()
}

type Stats struct {
	Published     uint64
	Dropped       uint64
	Subscriptions int
}

// Bus is the transport-neutral surface components program against.
type Bus interface {
	Publish(ev Event)
	Subscribe(topic string, h Handler) Subscription
	SubscribeAll(h Handler) Subscription
	Stats() Stats
	Close()
}

// Local is the in-process transport, the default deployment today.
type Local struct {
	// sample carries the storm-shaped warnings, one line per message
	// per interval (design/cp-performance-and-logging.md logging rule 4).
	sample *logging.Sampler
	queue  int
	// depths are the topics whose subscriptions buffer more than queue
	// (QueueFor).
	depths    map[string]int
	mu        sync.RWMutex
	byTopic   map[string][]*sub
	all       []*sub
	closed    bool
	published atomic.Uint64
	dropped   atomic.Uint64
	wg        sync.WaitGroup
}

type sub struct {
	bus     *Local
	topic   string // empty for SubscribeAll
	h       Handler
	ch      chan Event
	latest  *latest.Queue[Event] // in ch's place for a topic of subjects
	stop    chan struct{}
	once    sync.Once
	dropped atomic.Uint64
}

// NewLocal makes an in-process bus whose subscriptions each buffer up
// to queue events. The queue is per subscription on purpose: one slow
// consumer must not cost another its events.
func NewLocal(log *slog.Logger, queue int) *Local {
	if queue < 1 {
		queue = 1
	}
	return &Local{sample: logging.NewSampler(log), queue: queue, depths: map[string]int{}, byTopic: map[string][]*sub{}}
}

// QueueFor sets the buffer of the topic's subscriptions made after it,
// for a topic whose events arrive in waves larger than the default
// queue: every session's stats report comes from the UP within one
// push interval of a storm, and a final report dropped makes its
// accounting Stop wait out its bound (vbng #279's storm dropped
// thousands at 256). The topic stays drop-and-count past it.
func (b *Local) QueueFor(topic string, depth int) {
	b.mu.Lock()
	b.depths[topic] = depth
	b.mu.Unlock()
}

// Publish stamps the event if it carries no time and hands it to every
// matching subscription without blocking. A full subscription queue
// drops this event for that subscriber only, counted per subscription
// and logged through the sampler (one line per interval with the count
// held back), so a chronically slow subscriber is visible without
// flooding the log.
func (b *Local) Publish(ev Event) {
	if ev.At.IsZero() {
		ev.At = time.Now()
	}
	b.mu.RLock()
	subs := append(append([]*sub(nil), b.byTopic[ev.Topic]...), b.all...)
	closed := b.closed
	b.mu.RUnlock()
	if closed {
		return
	}
	b.published.Add(1)
	for _, s := range subs {
		if s.latest != nil {
			s.latest.Put(subjects[ev.Topic](ev), ev)
			continue
		}
		select {
		case s.ch <- ev:
		default:
			b.dropped.Add(1)
			n := s.dropped.Add(1)
			b.sample.Warn("bus subscriber queue full, event dropped",
				"topic", ev.Topic, "subscriber_topic", s.topic, "dropped", n)
		}
	}
}

func (b *Local) Subscribe(topic string, h Handler) Subscription {
	return b.subscribe(topic, h)
}

// SubscribeAll receives every topic; for debugging and for the
// operational event log, never for domain logic.
func (b *Local) SubscribeAll(h Handler) Subscription {
	return b.subscribe("", h)
}

func (b *Local) subscribe(topic string, h Handler) *sub {
	b.mu.Lock()
	depth := b.queue
	if d, ok := b.depths[topic]; ok {
		depth = d
	}
	s := &sub{bus: b, topic: topic, h: h, stop: make(chan struct{})}
	if subjects[topic] != nil {
		s.latest = latest.New[Event]()
	} else {
		s.ch = make(chan Event, depth)
	}
	if b.closed {
		b.mu.Unlock()
		// Through once, like every other stop, so a later Unsubscribe on
		// this dead subscription is a no-op rather than a double close.
		s.once.Do(func() { close(s.stop) })
		return s
	}
	if topic == "" {
		b.all = append(b.all, s)
	} else {
		b.byTopic[topic] = append(b.byTopic[topic], s)
	}
	b.wg.Add(1)
	b.mu.Unlock()
	go s.run()
	return s
}

func (s *sub) run() {
	defer s.bus.wg.Done()
	// One of the two is nil and never ready.
	var ready <-chan struct{}
	if s.latest != nil {
		ready = s.latest.Ready()
	}
	for {
		select {
		case <-s.stop:
			return
		case ev := <-s.ch:
			s.h(ev)
		case <-ready:
			if ev, ok := s.latest.Take(); ok {
				s.h(ev)
			}
		}
	}
}

// Unsubscribe removes the subscription and stops its goroutine; events
// still queued are discarded, which is the journal rule applied: the
// subscriber chose to stop listening.
func (s *sub) Unsubscribe() {
	s.once.Do(func() {
		s.bus.mu.Lock()
		if s.topic == "" {
			s.bus.all = remove(s.bus.all, s)
		} else {
			s.bus.byTopic[s.topic] = remove(s.bus.byTopic[s.topic], s)
		}
		s.bus.mu.Unlock()
		close(s.stop)
	})
}

func remove(list []*sub, s *sub) []*sub {
	out := list[:0]
	for _, x := range list {
		if x != s {
			out = append(out, x)
		}
	}
	return out
}

func (b *Local) Stats() Stats {
	b.mu.RLock()
	n := len(b.all)
	for _, l := range b.byTopic {
		n += len(l)
	}
	b.mu.RUnlock()
	return Stats{Published: b.published.Load(), Dropped: b.dropped.Load(), Subscriptions: n}
}

// Close refuses further publishes, unsubscribes everything and waits
// for every delivery goroutine to exit.
func (b *Local) Close() {
	b.mu.Lock()
	b.closed = true
	var subs []*sub
	for _, l := range b.byTopic {
		subs = append(subs, l...)
	}
	subs = append(subs, b.all...)
	b.byTopic = map[string][]*sub{}
	b.all = nil
	b.mu.Unlock()
	for _, s := range subs {
		s.once.Do(func() { close(s.stop) })
	}
	b.wg.Wait()
}
