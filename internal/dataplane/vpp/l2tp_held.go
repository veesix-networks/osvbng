// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"errors"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
)

// A frame for an L2TP tunnel or session this driver does not hold yet
// is held for the entity, not refused (ADR 0087's amendment of
// 2026-12-14; osvbng #666).
//
// The control plane sends a frame into a tunnel or a session the
// moment it has applied the entity: an SCCRP to the SCCRQ that made the
// tunnel, an LNS link's first Configure-Request at the ICCN that made
// the session (ADR 0087 point 1). The entity travels on the SCi and is
// applied through this driver's queue; the frame travels on the CPRi
// and arrived first, every time. Refused by name, the SCCRP cost the
// LAC its one second retransmission of the SCCRQ, and the
// Configure-Request cost every LNS call PPP's Restart timer, three
// seconds (rfc1661 4.6), before the link could open: 159 frames refused
// for 200 calls, and a wave of calls bounded at about 150 a second by
// that wait alone (tests/55-scale-mlx5's LNS wave).
//
// The hold is bounded three ways, so a frame for an entity that never
// arrives costs a slot for two seconds and is then counted with the
// drops it would have been: l2tpHoldFor, under the Restart timer, so a
// held frame leaves before its sender repeats it; l2tpHoldPerEntity,
// since a link speaks once or twice before it is answered; and
// l2tpHoldTotal, the punt queue's depth.
const (
	l2tpHoldFor       = 2 * time.Second
	l2tpHoldPerEntity = 4
	l2tpHoldTotal     = defaultPuntQueue
)

// errL2tpNotHeld is l2tpInject's refusal of a target this driver has
// not been handed, which Inject holds the frame on; any other refusal
// (a protocol the target does not carry) drops.
var errL2tpNotHeld = errors.New("not held by this UP")

type heldFrame struct {
	frame *cpriv1.CpFrame
	until time.Time
}

// l2tpTargetID is the entity a frame is addressed to.
func l2tpTargetID(frame *cpriv1.CpFrame) string {
	switch t := frame.GetTarget().(type) {
	case *cpriv1.CpFrame_TunnelEntity:
		return t.TunnelEntity
	case *cpriv1.CpFrame_SessionEntity:
		return t.SessionEntity
	}
	return ""
}

// hold keeps a frame for the entity it names. Called by Inject with
// d.mu held, after l2tpInject refused the target; heldMu comes after
// d.mu and before l2tpMu. It reports false when the frame is not kept:
// the entity arrived between the refusal and here (retry says so, and
// Inject resolves it again), or a bound is reached and the frame drops.
// The second look under heldMu is what closes the race with heldAfter,
// which takes heldMu after the apply has put the entity: a frame is
// either seen held here or is in the map before heldAfter reads it.
func (d *Driver) hold(frame *cpriv1.CpFrame, now time.Time) (kept, retry bool) {
	id := l2tpTargetID(frame)
	d.heldMu.Lock()
	defer d.heldMu.Unlock()
	if _, _, err := d.l2tpInject(frame); !errors.Is(err, errL2tpNotHeld) {
		return false, true
	}
	if now.Sub(d.heldSwept) >= l2tpHoldFor || d.heldCount >= l2tpHoldTotal {
		d.sweepHeld(now)
	}
	if d.heldCount >= l2tpHoldTotal || len(d.held[id]) >= l2tpHoldPerEntity {
		return false, false
	}
	if d.held == nil {
		d.held = map[string][]heldFrame{}
	}
	d.held[id] = append(d.held[id], heldFrame{frame: frame, until: now.Add(l2tpHoldFor)})
	d.heldCount++
	d.injectHeld.Add(1)
	return true, false
}

// sweepHeld drops every frame held past its bound and counts it as the
// inject drop it would have been. Called with heldMu held.
func (d *Driver) sweepHeld(now time.Time) {
	d.heldSwept = now
	for id, frames := range d.held {
		kept := frames[:0]
		for _, f := range frames {
			if now.Before(f.until) {
				kept = append(kept, f)
				continue
			}
			d.heldCount--
			d.injectDrops.Add(1)
		}
		if len(kept) == 0 {
			delete(d.held, id)
			continue
		}
		d.held[id] = kept
	}
}

// heldAfter sends what was held for an entity once its apply has
// returned, in the order it arrived, and passes the apply's error
// through. A failed apply leaves the frames to their bound: the server
// applies the entity again or deletes it. Called with no lock held,
// since Inject takes d.mu.
func (d *Driver) heldAfter(id string, err error) error {
	if err != nil {
		return err
	}
	d.heldMu.Lock()
	frames := d.held[id]
	delete(d.held, id)
	d.heldCount -= len(frames)
	d.heldMu.Unlock()
	now := time.Now()
	for _, f := range frames {
		if !now.Before(f.until) {
			d.injectDrops.Add(1)
			continue
		}
		if err := d.Inject(f.frame); err != nil {
			d.sample.Warn("held frame not sent after its entity was applied", "entity", id, "err", err)
		}
	}
	return nil
}
