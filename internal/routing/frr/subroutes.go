// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package frr

import (
	"net/netip"
	"slices"

	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/kernelnet"
)

// Subscriber routes (ADR 0118, design/routing.md "Subscriber routes"):
// the routes of the sessions of a group with subscriber-routes set are
// kernel routes of their instance's table under
// kernelnet.SubscriberRouteProtocol, written while the group is active
// here and never while it is backup, with the RADIUS tag as the realm.
// One redistribution carries one policy, so a backup's copy could not
// be made worse than the active's, and a core that took it would send
// the subscribers' traffic to a member that must not forward it (ADR
// 0118 point 7 as amended). FRR reads them as kernel routes and the
// operator's redistribute SUBSCRIBER, rendered `redistribute kernel`,
// advertises them. They are no part of the rendered configuration:
// frr-reload never sees them, and an FRR restart reads them back from
// the kernel.

type subSession struct {
	group  string
	routes []contract.SubscriberRoute
}

type subKey struct {
	table  uint32
	prefix netip.Prefix
}

type subscriberRoutes struct {
	// groups is the groups with subscriber routes set.
	groups   map[string]bool
	sessions map[string]subSession
	// made is what the kernel holds under the protocol, as this agent
	// life wrote it or, before the first sweep, found it: what a
	// commit is computed against. swept is false until the first
	// listing, which takes in what an earlier life left.
	made  map[subKey]uint32
	swept bool
}

func newSubscriberRoutes() subscriberRoutes {
	return subscriberRoutes{groups: map[string]bool{}, sessions: map[string]subSession{}, made: map[subKey]uint32{}}
}

func (d *Driver) SetSubscriberGroup(group string, on bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.sub.groups[group] == on {
		return
	}
	if on {
		d.sub.groups[group] = true
	} else {
		delete(d.sub.groups, group)
	}
	d.dirty = true
}

// SetSessionRoutes stores a session's routes; the stack is dirty only
// when the session is or was in a group with subscriber routes, so a
// session of any other group costs its batch no commit.
func (d *Driver) SetSessionRoutes(session, group string, routes []contract.SubscriberRoute) {
	d.mu.Lock()
	defer d.mu.Unlock()
	old, had := d.sub.sessions[session]
	if routes == nil {
		if !had {
			return
		}
		delete(d.sub.sessions, session)
		d.dirty = d.dirty || d.sub.groups[old.group]
		return
	}
	if had && old.group == group && slices.Equal(old.routes, routes) {
		return
	}
	d.sub.sessions[session] = subSession{group: group, routes: slices.Clone(routes)}
	d.dirty = d.dirty || d.sub.groups[group] || (had && d.sub.groups[old.group])
}

// WithdrawSubscriberRoutes removes every subscriber route the kernel
// holds, whatever wrote it, at once (ADR 0118 point 8). With the
// namespace not open yet the next commit's sweep does it.
func (d *Driver) WithdrawSubscriberRoutes() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.kn == nil {
		d.sub.swept = false
		return nil
	}
	held, err := d.kn.SubscriberRoutes()
	if err != nil {
		d.sub.swept = false
		return err
	}
	for _, r := range held {
		if err := d.kn.DeleteSubscriberRoute(r); err != nil {
			d.sub.swept = false
			return err
		}
	}
	if len(held) > 0 {
		d.log.Info("subscriber routes withdrawn", "routes", len(held))
	}
	d.sub.made, d.sub.swept = map[subKey]uint32{}, true
	d.dirty = true
	return nil
}

// lostSubscriberRoute is the kernel route watch seeing a subscriber
// route leave. One this driver removed itself is gone from made
// already; one it still holds as written was removed by something else
// (an operator's `ip route del`, a flushed table), so it leaves made
// and the stack is dirty: the agent's tick commits, and the sync writes
// it back if it is still wanted (ADR 0118 point 8).
func (d *Driver) lostSubscriberRoute(ev kernelnet.RouteEvent) {
	pfx, err := netip.ParsePrefix(ev.Dst)
	if err != nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	key := subKey{table: ev.Table, prefix: pfx.Masked()}
	if _, ok := d.sub.made[key]; !ok {
		return
	}
	delete(d.sub.made, key)
	d.dirty = true
	d.log.Warn("subscriber route removed outside the agent, writing it back", "prefix", pfx, "table", ev.Table)
}

// wantedSubscriberRoutes is what the kernel should hold now: the routes
// of every session of a group with subscriber routes that is active
// here (a group whose state is not known yet advertises nothing), in
// its instance's table. waiting
// is true when an instance's VRF device is not in the namespace yet.
func (d *Driver) wantedSubscriberRoutes(tables map[string]uint32) (map[subKey]uint32, bool) {
	want := map[subKey]uint32{}
	waiting := false
	for _, s := range d.sub.sessions {
		if !d.sub.groups[s.group] {
			continue
		}
		// Per session, by the session's own group: sessions of groups
		// active on different members are each advertised from their
		// own (ADR 0065 balancing, an LNS's own group).
		gs := d.st.groups[s.group]
		if gs == nil || !gs.known || !gs.active {
			continue
		}
		for _, r := range s.routes {
			table, ok := tables[r.Instance]
			if !ok {
				waiting = true
				continue
			}
			want[subKey{table: table, prefix: r.Prefix}] = r.Tag
		}
	}
	return want, waiting
}

// syncSubscriberRoutes brings the kernel to wantedSubscriberRoutes,
// under d.mu: a route gone is deleted, a route new or with another tag
// is written in place (a replace; rule 12), an unchanged one costs no
// call. The first sync of an agent life takes in what the kernel holds,
// so an agent restart over a live FRR changes nothing.
func (d *Driver) syncSubscriberRoutes() (bool, error) {
	if len(d.sub.sessions) == 0 && len(d.sub.made) == 0 && d.sub.swept {
		return false, nil
	}
	if d.kn == nil {
		return len(d.sub.sessions) > 0, nil
	}
	tables := map[string]uint32{"": kernelnet.MainTable}
	vrfs, err := d.kn.Vrfs()
	if err != nil {
		return false, err
	}
	for name, t := range vrfs {
		tables[name] = t
	}
	if !d.sub.swept {
		held, err := d.kn.SubscriberRoutes()
		if err != nil {
			return false, err
		}
		d.sub.made = map[subKey]uint32{}
		for _, r := range held {
			d.sub.made[subKey{table: r.Table, prefix: r.Prefix}] = r.Tag
		}
		d.sub.swept = true
	}
	want, waiting := d.wantedSubscriberRoutes(tables)
	removed, written := 0, 0
	for k := range d.sub.made {
		if _, ok := want[k]; ok {
			continue
		}
		if err := d.kn.DeleteSubscriberRoute(kernelnet.SubscriberRoute{Table: k.table, Prefix: k.prefix}); err != nil {
			return false, err
		}
		delete(d.sub.made, k)
		removed++
	}
	for k, tag := range want {
		if have, ok := d.sub.made[k]; ok && have == tag {
			continue
		}
		if err := d.kn.SetSubscriberRoute(kernelnet.SubscriberRoute{Table: k.table, Prefix: k.prefix, Tag: tag}); err != nil {
			return false, err
		}
		d.sub.made[k] = tag
		written++
	}
	if removed+written > 0 {
		d.log.Info("subscriber routes synced", "written", written, "removed", removed, "held", len(d.sub.made))
	}
	return waiting, nil
}
