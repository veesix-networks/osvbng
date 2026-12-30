// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package bus

import eventsv1 "github.com/veesix-networks/osvbng/gen/events/v1"

// Topics are namespaced so a broker transport can subscribe by
// prefix and so a v0 operator reading them recognizes the shape
// (v0: osvbng:events:<domain>:<event>). A component adds its topics
// here when it adds the event, with the message type it carries.
const (
	// TopicConfigCommitted: a configuration generation became running
	// (ADR 0019). Carries events.ConfigCommitted; Key is the generation.
	TopicConfigCommitted = "osvbng:events:config:committed"
	// TopicConfigConfirm: a confirmed commit took one step (RFC 6241
	// 8.4: start, extend, complete, cancel, timeout) and a frontend
	// publishes it to an EMS (rfc6470 netconf-confirmed-commit).
	// Carries events.ConfirmedCommit; Key is the generation.
	TopicConfigConfirm = "osvbng:events:config:confirm"
	// TopicSessionsDropped: the CP server deleted session class
	// entities on its own authority (a UP fault, a UP state loss) and
	// the pipeline must end those sessions through its one routine
	// (RS-12). Carries events.SessionsDropped; Key is the logical UP.
	TopicSessionsDropped = "osvbng:events:sessions:dropped"
	// TopicSessionEvents: a UP reported a session fact on the SCi (a
	// keepalive timeout, a quota crossed) and the pipeline must act on
	// it through its one routine (ADR 0032 point 4). Carries the
	// contract's up.SessionEvent as it arrived; Key is the reporting
	// logical UP, which the pipeline checks against placement.
	TopicSessionEvents = "osvbng:events:sessions:event"
	// TopicSessionRejected: a UP reported that it will not take a
	// session's entity (APPLY_RESULT_REJECTED naming a session-class
	// entity; ADR 0147) and the pipeline ends the session through its
	// one routine when that UP forwards for it. Carries the contract's
	// up.EntityStatus as it arrived; Key is the reporting logical UP,
	// which the pipeline checks against placement.
	TopicSessionRejected = "osvbng:events:sessions:rejected"
	// TopicSessionStats: a UP reported a session's counters on the SCi
	// (a push on the interval, the answer to a StatsQuery, the final
	// report before a deletion; TR-459 4.5.46) and the pipeline's
	// accounting lifecycle consumes it (ADR 0033 point 6). Carries the
	// contract's up.SessionStatsReport as it arrived; Key is the
	// reporting logical UP, which the pipeline attributes it to.
	TopicSessionStats = "osvbng:events:sessions:stats"
	// TopicUpStatus: a UP sent its StatusReport on the SCi (TR-459 R-33,
	// R-35, R-36: group, logical port and network instance status) and
	// a component derives a resilience decision from it (the access
	// component's promotion on port down, ADR 0038 point 9, and the
	// state.changed of its groups' members, ADR 0044 point 3). Carries
	// the contract's up.StatusReport as it arrived; Key is the
	// reporting logical UP. A nil report (a typed nil *StatusReport)
	// says the UP's association ended: nothing it reported is in use
	// any more.
	TopicUpStatus = "osvbng:events:up:status"
	// TopicUpLost: the CP server declared a UP gone or stateless (its
	// association down past the declaration time, a new state epoch,
	// its fault window; ADR 0046 point 2) and the access component
	// promotes away from it. Carries events.UpLost; Key is the logical
	// UP.
	TopicUpLost = "osvbng:events:up:lost"
	// TopicStateChanged: a component updated the operational state it
	// provides under one path prefix (ADR 0044 point 3) and the gNMI
	// frontend re-reads that prefix for its ON_CHANGE streams. Carries
	// events.StateChanged; Key is the owning component.
	TopicStateChanged = "osvbng:events:state:changed"
)

// subjects are the topics whose events say what is rather than what
// happened, and what each is about: a newer event about a subject
// replaces the one a subscription has not been handed yet, so none is
// ever dropped and none is delivered superseded (package latest).
//
// state.changed says only that a prefix is to be read again. A stats
// wave moves every session's entry at once, 3,795 notices in a few
// milliseconds at that many subscribers, and a notice lost is not made
// good by the next: each names one entry, and a stream re-reads that
// entry alone (#866).
//
// A StatusReport is the whole of a UP's status, and the UP sends one
// after every group of batches it applies. What a consumer decides (a
// promotion on a port down) it decides on the state reported last, and
// it must not wait for the reports before it to be worked through. A
// port that is up again by the time its report is read is up.
//
// Every other topic is a sequence of facts, each of which counts, and
// keeps the bounded FIFO.
var subjects = map[string]func(Event) string{
	TopicStateChanged: func(ev Event) string {
		msg, _ := ev.Msg.(*eventsv1.StateChanged)
		return msg.GetPath()
	},
	TopicUpStatus: func(ev Event) string { return ev.Key },
}

// StateChanged is the event an owner publishes after updating the
// memory behind one state prefix (the tree's path form), so every
// publisher builds the same message.
func StateChanged(component, path string) Event {
	return Event{Topic: TopicStateChanged, Key: component, Msg: &eventsv1.StateChanged{Path: path}}
}
