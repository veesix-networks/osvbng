// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"sync"
	"time"
)

// sessionIDs is the SESSION_IDs in use by each host MAC, whatever
// circuit or C-VLAN it is on. The id with the two Ethernet addresses
// "defines a PPPoE session" (rfc2516 section 4), and a user plane finds
// a session by the host's MAC and the id alone, so two hosts with one
// MAC never hold one id at a time. One circuit for a whole S-VLAN makes
// that a case to expect: a batch of cloned routers is on one circuit,
// each on its own C-VLAN (ADR 0129).
type sessionIDs struct {
	once sync.Once
	held map[string]map[uint16]string // host MAC, id: the session's key
}

// loadIDs takes the ids of the sessions on record, once: those this
// process did not start itself, after a restart or a takeover (RS-7).
// Before the first id is drawn, and outside mu, since the core's index
// has its own lock.
func (f *Frontend) loadIDs() {
	f.ids.once.Do(func() {
		refs := f.core.Sessions(f.AccessProtocol())
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, r := range refs {
			if id := r.Context.GetPppoe().GetSessionId(); id != 0 {
				f.holdID(r.Context.GetMacAddress(), uint16(id), r.Key)
			}
		}
	})
}

// holdID and releaseID keep the table; an id another session holds by
// now is not released. Caller holds mu.
func (f *Frontend) holdID(mac string, id uint16, key string) {
	if f.ids.held == nil {
		f.ids.held = map[string]map[uint16]string{}
	}
	if f.ids.held[mac] == nil {
		f.ids.held[mac] = map[uint16]string{}
	}
	f.ids.held[mac][id] = key
}

func (f *Frontend) releaseID(mac string, id uint16, key string) {
	if f.ids.held[mac][id] != key {
		return
	}
	delete(f.ids.held[mac], id)
	if len(f.ids.held[mac]) == 0 {
		delete(f.ids.held, mac)
	}
}

// allocID picks the session's SESSION_ID and holds it for the key:
// random in 1 to 0xfffe (rfc2516 sec 4, 5.4; 0xffff reserved), one no
// session of the host MAC holds, and outside the quarantined ids of the
// circuit and MAC: a random pick first, then the first free id from a
// random start, so the space is refused only when there is none left.
// The key's own live id was ended before this is called.
func (f *Frontend) allocID(key, acID, mac string, now time.Time) (uint16, bool) {
	f.loadIDs()
	f.mu.Lock()
	defer f.mu.Unlock()
	free := func(id uint16) bool {
		if _, held := f.ids.held[mac][id]; held {
			return false
		}
		until, held := f.quarantine[pair(acID, mac, id)]
		return !held || !now.Before(until)
	}
	start := uint16(u32(randomBytes(4))%(sessionIDReserved-1)) + 1
	if free(start) {
		f.holdID(mac, start, key)
		return start, true
	}
	for id := start%(sessionIDReserved-1) + 1; id != start; id = id%(sessionIDReserved-1) + 1 {
		if free(id) {
			f.holdID(mac, id, key)
			return id, true
		}
	}
	return 0, false
}

func pair(acID, mac string, id uint16) string {
	return acID + "|" + mac + "|" + string(be16(id))
}
