// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// The remote of a VXLAN terminator learned by EVPN (ADR 0091 points 3
// and 4; design/vxlan.md "EVPN type-3", "The agent"). The routing stack
// announces the VNI and learns the remote VTEPs; the dataplane holds the
// tunnel; between them the agent keeps the one-remote rule (EVPN-8): one
// learned remote is the tunnel's remote, none or several is no remote,
// which decapsulates nothing and sends nothing, and the status says why.
// It is rule 8a's refusal, not a choice made for the operator: of two
// remotes neither is guessed.
//
// Resilience (rule 10): every member of the group runs this on its own
// stack's learning, so both hold the remote whatever their state, and a
// switchover changes nothing here. It runs on the stack's callback, not
// on the CP's stream, so a UP cut from its CP still follows the fabric.

type evpnState struct {
	mu sync.Mutex
	// ids is the terminators learned by EVPN the dataplane holds.
	ids map[string]bool
	// given is the remote each was last given, the zero Addr for none;
	// absent until the dataplane has taken one.
	given map[string]netip.Addr
	// retry is armed while a refused remote waits for its retry: a
	// fabric that is quiet calls nothing back.
	retry bool
}

// evpnTerminator follows a VxlanTerminator the dataplane accepted (vt)
// or deleted (nil): one learned by EVPN is announced by the stack, any
// other is not, and the remote it was given is forgotten either way so
// the next sync gives it again (a terminator made anew takes none).
func (a *Agent) evpnTerminator(id string, vt *upv1.VxlanTerminator) {
	learned := vt.GetEvpn() != nil
	a.evpn.mu.Lock()
	if learned {
		a.evpn.ids[id] = true
	} else {
		delete(a.evpn.ids, id)
	}
	if vt == nil || !learned {
		delete(a.evpn.given, id)
	}
	a.evpn.mu.Unlock()
	if a.routing != nil {
		if learned {
			a.routing.SetEvpnVni(id, vt)
		} else {
			a.routing.DeleteEvpnVni(id)
		}
	}
	if learned {
		a.syncEvpnRemotes()
	}
}

// evpnRemote is the one-remote rule: the remote in force for what the
// stack learned, and why there is none.
func evpnRemote(learned []netip.Addr) (netip.Addr, string) {
	switch len(learned) {
	case 1:
		return learned[0], ""
	case 0:
		return netip.Addr{}, "no remote learned"
	}
	return netip.Addr{}, fmt.Sprintf("%d remotes learned, forwarding to none (one remote per VNI, ADR 0091 point 4)", len(learned))
}

// syncEvpnRemotes gives each terminator learned by EVPN the remote the
// rule picks from what the stack learned, one dataplane call per change
// and none for an unchanged one (rule 12). A refusal is logged and
// retried after RetryInterval, whatever the fabric does meanwhile, as
// well as at the next callback.
//
// A UP with no terminator learned by EVPN does nothing here: the stack is
// not asked, on every routing callback, for what it cannot have.
func (a *Agent) syncEvpnRemotes() {
	if a.routing == nil {
		return
	}
	a.evpn.mu.Lock()
	defer a.evpn.mu.Unlock()
	if len(a.evpn.ids) == 0 {
		return
	}
	// Not read yet (an agent restarted under a running stack): the
	// tunnels keep what they hold until the stack has read its remotes.
	learned, known := a.routing.EvpnRemotes()
	if !known {
		return
	}
	changed := false
	for id := range a.evpn.ids {
		want, why := evpnRemote(learned[id])
		if have, ok := a.evpn.given[id]; ok && have == want {
			continue
		}
		if err := a.dp.SetVxlanRemote(id, want); err != nil {
			a.log.Warn("vxlan terminator remote not set", "terminator", id, "remote", want, "err", err)
			if !a.evpn.retry {
				a.evpn.retry = true
				time.AfterFunc(a.RetryInterval, func() {
					a.evpn.mu.Lock()
					a.evpn.retry = false
					a.evpn.mu.Unlock()
					a.syncEvpnRemotes()
				})
			}
			continue
		}
		a.evpn.given[id] = want
		changed = true
		if want.IsValid() {
			a.log.Info("vxlan terminator remote learned by evpn", "terminator", id, "remote", want)
		} else {
			a.log.Warn("vxlan terminator has no remote", "terminator", id, "why", why, "learned", learned[id])
		}
	}
	if changed {
		a.RequestStatus()
	}
}

// vxlanTerminatorStatuses is the dataplane's terminators with what the
// stack learned for each learned by EVPN, and why one forwards to none.
func (a *Agent) vxlanTerminatorStatuses() []*upv1.VxlanTerminatorStatus {
	out := a.dp.VxlanTerminatorStatuses()
	a.evpn.mu.Lock()
	defer a.evpn.mu.Unlock()
	if len(a.evpn.ids) == 0 || a.routing == nil {
		return out
	}
	learned, known := a.routing.EvpnRemotes()
	if !known {
		return out
	}
	for _, s := range out {
		if !a.evpn.ids[s.GetId()] {
			continue
		}
		l := slices.Clone(learned[s.GetId()])
		slices.SortFunc(l, func(x, y netip.Addr) int { return x.Compare(y) })
		for _, r := range l {
			s.LearnedRemoteAddresses = append(s.LearnedRemoteAddresses, r.String())
		}
		if _, why := evpnRemote(l); why != "" {
			s.Detail = why
		}
	}
	return out
}
