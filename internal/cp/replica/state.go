// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package replica

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// State is the replica as the operator reads it (ADR 0055 point 8):
// the system module serves it at /system/state/replica, the metrics
// below are the same values on a scrape.
type State struct {
	// Leading is true while this replica holds the Lease.
	Leading bool
	// Name is this replica's identity; Holder the Lease's holder as
	// last observed, empty when released or never read.
	Name, Holder string
	// Term is the Lease's transitions count at this replica's
	// acquisition (ADR 0055 point 4); Transitions the count as last
	// observed, whoever holds it.
	Term, Transitions int32
	// AcquiredAt is the local instant of the acquisition; zero while
	// following.
	AcquiredAt time.Time
}

// Following is true while another replica is known to hold the Lease.
// A candidate that has just started knows no holder, and one whose
// first round was granted is about to lead: neither follows, which is
// what the service manager is told (ADR 0108), since a control plane
// restarted where it led takes the lead back within milliseconds and
// is ready only once it has converged.
func (s State) Following() bool {
	return !s.Leading && s.Holder != "" && s.Holder != s.Name
}

// State is a snapshot under the candidate's lock.
func (c *Candidate) State() State {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := State{Leading: c.leading, Name: c.opts.Identity}
	if c.observed != nil {
		st.Holder, st.Transitions = holder(c.observed), transitions(c.observed)
	}
	if c.leading {
		st.Term, st.AcquiredAt = c.term, c.acquiredAt
	}
	return st
}

var (
	leaderDesc      = prometheus.NewDesc("osvbng_cp_leader", "1 while this replica holds the shard's Lease, else 0.", nil, nil)
	transitionsDesc = prometheus.NewDesc("osvbng_cp_lease_transitions_total", "The Lease's transitions between holders, as last observed.", nil, nil)
)

// Collector is the replica's metrics (ADR 0055 point 8): the leader
// gauge and the transitions counter. It is the same on a follower and
// a leader, which is why it reads the candidate and not the state
// tree: a follower has no state assembly to read (point 2) and serves
// nothing but these.
func (c *Candidate) Collector() prometheus.Collector { return collector{c} }

type collector struct{ c *Candidate }

func (collector) Describe(chan<- *prometheus.Desc) {}

func (m collector) Collect(ch chan<- prometheus.Metric) {
	st := m.c.State()
	leader := 0.0
	if st.Leading {
		leader = 1
	}
	ch <- prometheus.MustNewConstMetric(leaderDesc, prometheus.GaugeValue, leader)
	ch <- prometheus.MustNewConstMetric(transitionsDesc, prometheus.CounterValue, float64(st.Transitions))
}
