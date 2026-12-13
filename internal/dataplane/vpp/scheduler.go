// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"sort"

	"google.golang.org/protobuf/proto"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// The SchedulerProfile entity (ADR 0060 points 4 and 8; context/design/
// qos.md, "The capability gate and the driver" of the scheduling
// section): a shape many sessions share, projected to this UP by the
// CP's qos reconciler and held here by id, because bng_qos knows no
// profile and takes the resolved values on each session's add. A
// session's downstream_scheduler resolves through it at apply; a
// change to the shape re-applies every session naming it, one plugin
// add each (the add is the upsert, the plugin rewrites the scheduler
// in place with its queues), bounded and local, rather than one
// session upsert per subscriber from the CP.

func (d *Driver) applySchedulerProfile(id string, p *upv1.SchedulerProfile) error {
	if p == nil {
		return fmt.Errorf("scheduler_profile %s: empty entity", id)
	}
	if p.GetId() != id {
		return fmt.Errorf("scheduler_profile %s: the entity names itself %q", id, p.GetId())
	}
	// The shape is checked now, so a profile this driver cannot program
	// is refused before a session names it, and so a change to a
	// profile with sessions is refused whole rather than re-applied in
	// part.
	if _, err := schedulerOfProfile(p, 1000); err != nil {
		return fmt.Errorf("scheduler_profile %s: %w", id, err)
	}
	prev, had := d.circuits.schedulerProfile(id)
	if had && proto.Equal(prev, p) {
		return nil
	}
	d.circuits.putSchedulerProfile(p)
	if !had {
		return nil
	}
	if err := d.reapplyShaped(id, p); err != nil {
		// The old shape stays the UP's until every session has the new
		// one, so the agent's retry of this entity re-applies them all
		// rather than finding the profile equal and stopping short.
		d.circuits.putSchedulerProfile(prev)
		return err
	}
	return nil
}

// deleteSchedulerProfile refuses a profile a session still names: the
// CP's leafref never asks it (a service profile holds the name), and
// the refusal is the honest answer to a CP that does. Deleting an
// absent profile succeeds.
func (d *Driver) deleteSchedulerProfile(id string) error {
	if _, ok := d.circuits.schedulerProfile(id); !ok {
		return nil
	}
	if n := len(d.circuits.ipoeNamingScheduler(id)) + len(d.circuits.pppoeNamingScheduler(id)); n > 0 {
		return fmt.Errorf("scheduler_profile %s is named by %d sessions", id, n)
	}
	d.circuits.deleteSchedulerProfile(id)
	return nil
}

// reapplyShaped re-programs every session of either plugin whose
// scheduler came from the profile, with the profile's new shape at the
// session's own rate: one add per session from the mirror, nothing
// else of the session touched. A session the plugin refuses stays as
// it was in the mirror and the error names it; the agent's retry
// re-applies the profile and reaches it again.
func (d *Driver) reapplyShaped(id string, p *upv1.SchedulerProfile) error {
	api, err := d.api()
	if err != nil { // covskip: the mirror holds sessions only while the client that programmed them is up, and a detach resets it with them
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	// The profile passed applySchedulerProfile's check and the rate is
	// the kbps the mirror holds, so the conversion cannot refuse here.
	for _, s := range d.circuits.ipoeNamingScheduler(id) {
		args, err := schedulerOfProfile(p, uint64(s.DownScheduler.RateKbps)*1000)
		if err != nil { // covskip: the profile was checked at its apply and the rate is a converted kbps
			return fmt.Errorf("scheduler_profile %s: %w", id, err)
		}
		next := *s
		next.DownScheduler = args
		if _, err := api.IpoeSessionAdd(ctx, ipoeDetailOf(&next)); err != nil {
			return fmt.Errorf("scheduler_profile %s: ipoe_session %s: %w", id, s.ID, err)
		}
		d.circuits.putSession(&next)
	}
	for _, s := range d.circuits.pppoeNamingScheduler(id) {
		args, err := schedulerOfProfile(p, uint64(s.DownScheduler.RateKbps)*1000)
		if err != nil { // covskip: as above
			return fmt.Errorf("scheduler_profile %s: %w", id, err)
		}
		next := *s
		next.DownScheduler = args
		if _, err := api.PppoeSessionAdd(ctx, &next.pppoeDetail); err != nil {
			return fmt.Errorf("scheduler_profile %s: pppoe_session %s: %w", id, s.ID, err)
		}
		d.circuits.putPppoe(&next)
	}
	return nil
}

// ipoeDetailOf is the mirror's session as the plugin's add takes it.
func ipoeDetailOf(s *ipoeSess) *ipoeDetail {
	return &ipoeDetail{
		ClientMAC: s.MAC, LocalMAC: s.LocalMAC, EncapSwIfIndex: s.SwIfIndex,
		Outer: s.Outer, Inner: s.Inner, TPID: s.TPID, IPv4: s.IPv4,
		IPv6: s.IPv6, DelegatedPrefix: s.DelegatedPrefix, LinkLocal: s.LinkLocal,
		TableID: s.TableID, MSS4: s.MSS4, MSS6: s.MSS6, FramedRoutes: s.FramedRoutes,
		UpPolicer: s.UpPolicer, DownPolicer: s.DownPolicer, DownScheduler: s.DownScheduler,
		Group: s.Srg, Bfd: s.Bfd,
	}
}

func (r *circuitRegistry) schedulerProfile(id string) (*upv1.SchedulerProfile, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.schedulers[id]
	return p, ok
}

func (r *circuitRegistry) putSchedulerProfile(p *upv1.SchedulerProfile) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.schedulers[p.GetId()] = p
}

func (r *circuitRegistry) deleteSchedulerProfile(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.schedulers, id)
}

// The sessions whose scheduler was resolved from the profile, by id
// order so a re-apply and its errors are deterministic.
func (r *circuitRegistry) ipoeNamingScheduler(id string) []*ipoeSess {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []*ipoeSess
	for _, s := range r.sessions {
		if s.SchedulerProfile == id {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (r *circuitRegistry) pppoeNamingScheduler(id string) []*pppoeSess {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []*pppoeSess
	for _, s := range r.pppoe {
		if s.SchedulerProfile == id {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
