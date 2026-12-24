// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package line is the frontend of access protocol L2GW (ADR 0091 point
// 5; context/design/l2gw.md "The CP"): a trigger frame on an armed
// circuit becomes a wholesale line, a session of the pipeline whose
// entity is an L2gwCircuit. Apart from package l2gw, whose module and
// arming the access render imports, so the pipeline's tests that load
// the access module form no cycle.
package line

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv4"
	"github.com/veesix-networks/osvbng/internal/cp/l2gw"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/logging"
)

// rejectBackoff is how long a refused line waits before its next
// trigger is admitted again (v0 l2gw.md "Teardown": 30 s; L2GW-5): a
// line refused by AAA or by its handoff retransmits at its protocol's
// pace and would otherwise send an Access-Request every time.
const rejectBackoff = 30 * time.Second

// Sessions is the core's list of a frontend's live sessions (the
// pipeline's Sessions), what the allocator is rebuilt from.
type Sessions interface {
	Sessions(accessProtocol string) []pipeline.SessionRef
}

// Frontend is the pipeline frontend of access protocol L2GW (ADR 0091
// point 5; design/l2gw.md "The CP"): a trigger frame on an armed
// circuit becomes a line, a session whose entity is an L2gwCircuit.
//
// Resilience contract (rule 10): the line is the core's session, placed
// in the circuit's group and projected to every member; the allocator
// is derived from the live records, rebuilt after a start or a
// takeover before its first use; nothing here acts on a switchover.
type Frontend struct {
	log      *slog.Logger
	sample   *logging.Sampler
	ds       *config.Datastore
	sessions Sessions
	now      func() time.Time

	mu   sync.Mutex
	view *frontendView
	// inUse is every egress pair a live line holds, by handoff parent
	// (a frame from the handoff names a line by parent, S and C,
	// L2GW-15); nil until rebuilt from the core's records.
	inUse map[string]map[pair]string
	// refused holds a refused line's key until it may trigger again.
	refused map[string]time.Time
}

type pair struct{ s, c uint32 }

type frontendView struct {
	generation uint64
	v          *l2gw.View
}

// New builds the frontend over the running configuration and the core.
func New(log *slog.Logger, ds *config.Datastore, sessions Sessions) *Frontend {
	return &Frontend{log: log, sample: logging.NewSampler(log), ds: ds, sessions: sessions, now: time.Now,
		refused: map[string]time.Time{}}
}

func (f *Frontend) Protocols() []cpriv1.Protocol {
	return []cpriv1.Protocol{cpriv1.Protocol_PROTOCOL_TRIGGER}
}
func (f *Frontend) AccessProtocol() string { return l2gw.AccessProtocol }

// LinkMTU: a line carries frames, no IP of ours, so no MSS clamp.
func (f *Frontend) LinkMTU(*journalv1.SessionContext) uint32 { return 0 }

// LinkHeld: a line holds no address and stands until it is ended.
func (f *Frontend) LinkHeld(*journalv1.SessionContext) bool { return true }

func (f *Frontend) Narrowed(*journalv1.SessionContext) bool { return false }

// Changeable: a line takes no policy change; its policy is the retail
// BNG's (v0, L2GW-8), so a CoA is refused with 405.
func (f *Frontend) Changeable() bool { return false }

// Entity is the line from its record alone (design/l2gw.md: a commit
// that re-points a handoff group leaves a live line where it was).
func (f *Frontend) Entity(sc *journalv1.SessionContext, common pipeline.EntityCommon) *upv1.Entity {
	e := sc.GetL2Gw()
	h := &upv1.Handover{Parent: &upv1.Handover_Port{Port: e.GetHandoffPort()}}
	if t := e.GetHandoffVxlanTerminator(); t != "" {
		h.Parent = &upv1.Handover_VxlanTerminator{VxlanTerminator: t}
	}
	tpid := upv1.Tpid_TPID_DOT1AD
	if e.GetEgressOuterDot1Q() {
		tpid = upv1.Tpid_TPID_DOT1Q
	}
	switch e.GetEgressOuterTpid() {
	case 0x9100:
		tpid = upv1.Tpid_TPID_QINQ_9100
	case 0x9200:
		tpid = upv1.Tpid_TPID_QINQ_9200
	}
	h.Stack = []*upv1.Tag{{Vid: e.GetEgressOuterVlan(), Tpid: tpid}}
	if c := e.GetEgressInnerVlan(); c != 0 {
		h.Stack = append(h.Stack, &upv1.Tag{Vid: c, Tpid: upv1.Tpid_TPID_DOT1Q})
	}
	return &upv1.Entity{Kind: &upv1.Entity_L2GwCircuit{L2GwCircuit: &upv1.L2GwCircuit{
		Id: common.ID, AccessAcId: common.Circuit, Enabled: true,
		AccessOuterVlan: sc.GetOuterVlan(), AccessInnerVlan: sc.GetInnerVlan(),
		Handoff: h, SrgId: common.SrgID, ClientMac: common.ClientMAC,
	}}}
}

// Ending frees the line's egress pair; nothing goes on the wire.
func (f *Frontend) Ending(sc *journalv1.SessionContext, _ journalv1.TerminateCause) {
	e := sc.GetL2Gw()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inUse != nil {
		delete(f.inUse[l2gw.ParentKey(e.GetHandoffPort(), e.GetHandoffVxlanTerminator())], pair{e.GetEgressOuterVlan(), e.GetEgressInnerVlan()})
	}
}

// current is the running configuration's view, decoded once per
// generation.
func (f *Frontend) current() *l2gw.View {
	gen := f.ds.RunningGeneration()
	f.mu.Lock()
	if f.view != nil && f.view.generation == gen {
		v := f.view.v
		f.mu.Unlock()
		return v
	}
	f.mu.Unlock()
	tree, gen := f.ds.Running()
	v, err := l2gw.Decode(tree)
	if err != nil { // covskip: decode only fails in its marked ways
		f.sample.Error("l2gw configuration unreadable", "err", err)
		return nil
	}
	f.mu.Lock()
	if f.view == nil || f.view.generation < gen {
		f.view = &frontendView{generation: gen, v: v}
	}
	f.mu.Unlock()
	return v
}

// trigger is what a frame says about its line.
type trigger struct {
	mac          string
	outer, inner uint32
	evidence     pipeline.Evidence
}

var errNotTrigger = errors.New("not a trigger")

// parse reads a trigger frame, Ethernet header first as received: its
// source, its tags, and on a DHCP circuit the message that makes a
// line (rfc2131 4.4.1 DISCOVER, 4.3.2 REQUEST; rfc8415 18.2.1
// SOLICIT, 18.2.2 REQUEST) with its evidence. Anything else on a DHCP
// circuit is no trigger: the line is made by its client's next one.
func parse(frame []byte, mode string) (trigger, error) {
	var t trigger
	if len(frame) < 18 {
		return t, fmt.Errorf("short frame: %d bytes", len(frame))
	}
	t.mac = net.HardwareAddr(frame[6:12]).String()
	off := 12
	for n := 0; n < 2 && len(frame) >= off+4; n++ {
		et := binary.BigEndian.Uint16(frame[off:])
		if et != 0x8100 && et != 0x88a8 && et != 0x9100 && et != 0x9200 {
			break
		}
		vid := uint32(binary.BigEndian.Uint16(frame[off+2:]) & 0xfff)
		if n == 0 {
			t.outer = vid
		} else {
			t.inner = vid
		}
		off += 4
	}
	if t.outer == 0 {
		return t, fmt.Errorf("untagged frame")
	}
	if mode != "DHCP" {
		return t, nil
	}
	if len(frame) < off+2 {
		return t, errNotTrigger
	}
	switch binary.BigEndian.Uint16(frame[off:]) {
	case 0x0800:
		m, err := dhcpv4.Parse(frame)
		if err != nil || (m.Type != dhcpv4.TypeDiscover && m.Type != dhcpv4.TypeRequest) {
			return t, errNotTrigger
		}
		ev := m.Evidence()
		t.evidence = pipeline.Evidence{CircuitID: ev.AgentCircuitID, RemoteID: ev.AgentRemoteID, Hostname: ev.Hostname}
		return t, nil
	case 0x86dd:
		ev, ok := dhcpv6Trigger(frame[off+2:])
		if !ok {
			return t, errNotTrigger
		}
		t.evidence = ev
		return t, nil
	}
	return t, errNotTrigger
}

// DHCPv6 message types and options (rfc8415 7.3, 21.10; rfc4649 3;
// rfc6221 5.3): a SOLICIT or REQUEST, directly or inside an LDRA's
// RELAY-FORW, whose Interface-Id and Remote-Id are the access line's
// evidence as v0 read them.
const (
	dhcp6Solicit    = 1
	dhcp6Request    = 3
	dhcp6RelayForw  = 12
	dhcp6OptRelay   = 9
	dhcp6OptIfID    = 18
	dhcp6OptRemote  = 37
	dhcp6ServerPort = 547
)

// dhcpv6Trigger reads an IPv6 datagram toward a server's port: a client
// message that makes a line, and the relay's evidence when an LDRA
// wrapped it. A datagram with extension headers before UDP is not one
// (a client's SOLICIT and REQUEST carry none).
func dhcpv6Trigger(ip []byte) (pipeline.Evidence, bool) {
	var ev pipeline.Evidence
	if len(ip) < 48 || ip[6] != 17 || binary.BigEndian.Uint16(ip[42:]) != dhcp6ServerPort {
		return ev, false
	}
	msg := ip[48:]
	if len(msg) == 0 {
		return ev, false
	}
	switch msg[0] {
	case dhcp6Solicit, dhcp6Request:
		return ev, true
	case dhcp6RelayForw:
		// msg-type, hop-count, link-address, peer-address, then options
		// (rfc8415 9).
		if len(msg) < 34 {
			return ev, false
		}
		var inner []byte
		for opts := msg[34:]; len(opts) >= 4; {
			code, n := binary.BigEndian.Uint16(opts), int(binary.BigEndian.Uint16(opts[2:]))
			if len(opts) < 4+n {
				break
			}
			v := opts[4 : 4+n]
			switch code {
			case dhcp6OptRelay:
				inner = v
			case dhcp6OptIfID:
				ev.CircuitID = string(v)
			case dhcp6OptRemote:
				// enterprise-number, then the remote-id (rfc4649 3).
				if len(v) > 4 {
					ev.RemoteID = string(v[4:])
				}
			}
			opts = opts[4+n:]
		}
		return ev, len(inner) > 0 && (inner[0] == dhcp6Solicit || inner[0] == dhcp6Request)
	}
	return ev, false
}

// HandleFrame makes a line of a trigger: Identify on the circuit and
// its tags, Admit, resolve the handoff, Commit. The trigger frame
// itself is dropped (ADR 0091's amendment for vbng #634, point 3): the
// protocol's next frame crosses the installed line.
func (f *Frontend) HandleFrame(fctx *pipeline.FrameContext) {
	tr := fctx.Trigger()
	v := f.current()
	if v == nil { // covskip: current fails only where decode does
		return
	}
	c, ok := v.Circuit(tr.ACID)
	if !ok || (c.Mode() != "DHCP" && c.Mode() != "PACKET") {
		f.sample.Warn("l2gw trigger on no dhcp or packet circuit", "ac", tr.ACID)
		return
	}
	t, err := parse(fctx.Payload(), c.Mode())
	if errors.Is(err, errNotTrigger) {
		return
	}
	if err != nil {
		f.sample.Warn("l2gw trigger unreadable", "ac", tr.ACID, "err", err)
		return
	}
	if c.TwoTags() != (t.inner != 0) {
		f.sample.Warn("l2gw trigger not of its circuit's tag shape", "ac", tr.ACID, "outer", t.outer, "inner", t.inner)
		return
	}
	// L2GW-3: the line is its circuit and tags, never its MAC.
	key := fctx.IdentifyLine()
	if f.backingOff(key) {
		return
	}
	if err := fctx.Serialize(key, func() { f.admit(fctx, v, c, key, t) }); err != nil {
		f.sample.Warn("l2gw trigger not serialized", "key", key, "err", err)
	}
}

func (f *Frontend) admit(fctx *pipeline.FrameContext, v *l2gw.View, c l2gw.Circuit, key string, t trigger) {
	if fctx.Installed(key) {
		return // the punt raced the install; the line forwards its next frame
	}
	adm, err := fctx.Admit(key, t.mac, t.evidence, pipeline.Credentials{})
	if err != nil {
		f.refuse(key, "admission refused", err)
		return
	}
	// L2GW-4: AAA's group, else the circuit's, else refused.
	name := adm.L2gwHandoffGroup
	if name == "" {
		name = c.HandoffGroup()
	}
	g, ok := v.Group(name)
	if !ok {
		fctx.Abandon(key)
		f.refuse(key, "no handoff group", fmt.Errorf("handoff group %q is not configured (AAA named %q, circuit %s's default %q)",
			name, adm.L2gwHandoffGroup, c.ID(), c.HandoffGroup()))
		return
	}
	// A group AAA named is held to what the verifier holds a circuit's
	// default to (L6, L7): where the line's group is active, the handoff
	// must be there too.
	if why := v.HeldFor(g, fctx.Group()); why != "" {
		fctx.Abandon(key)
		f.refuse(key, "handoff not held", fmt.Errorf("handoff group %s: %s", g.Name, why))
		return
	}
	// AAA's S on the handoff is held to the S-VLANs nothing else takes
	// there, as the verifier holds the allocator's range (L2GW-15).
	if adm.L2gwSvlan != 0 {
		if owner, taken := v.Claimed(g.ParentKey(), adm.L2gwSvlan); taken {
			fctx.Abandon(key)
			f.refuse(key, "no egress", fmt.Errorf("Veesix-L2GW-SVLAN %d on handoff group %s is %s's", adm.L2gwSvlan, g.Name, owner))
			return
		}
	}
	// keep-cvlan (decision 4, the L2BSA model): the line leaves with its
	// own access C unless AAA named one.
	cvlan := adm.L2gwCvlan
	if cvlan == 0 && g.KeepCvlan {
		cvlan = t.inner
	}
	p, err := f.allocate(g, key, adm.L2gwSvlan, cvlan)
	if err != nil {
		fctx.Abandon(key)
		f.refuse(key, "no egress", err)
		return
	}
	trig := "PACKET"
	if c.Mode() == "DHCP" {
		trig = "DHCP"
	}
	ev := &journalv1.L2GwEvidence{Trigger: trig, HandoffGroup: g.Name, EgressOuterVlan: p.s, EgressInnerVlan: p.c,
		EgressOuterDot1Q: g.OuterTpid == "DOT1Q",
		EgressOuterTpid:  map[string]uint32{"QINQ_9100": 0x9100, "QINQ_9200": 0x9200}[g.OuterTpid]}
	if g.IsVXLAN() {
		ev.HandoffVxlanTerminator = g.VxlanTerminator
	} else {
		ev.HandoffPort = g.Port
	}
	fill := func(sc *journalv1.SessionContext) {
		sc.AccessProtocol = l2gw.AccessProtocol
		sc.L2Gw = ev
	}
	if err := fctx.Commit(adm, pipeline.Binding{}, fill); err != nil {
		f.release(g.ParentKey(), p, key)
		f.sample.Error("l2gw line install failed", "key", key, "err", err)
	}
}

// backingOff reports whether a refused line's key is still within its
// backoff (L2GW-5); a key past it is forgotten.
func (f *Frontend) backingOff(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	until, held := f.refused[key]
	if held && f.now().Before(until) {
		return true
	}
	delete(f.refused, key)
	return false
}

// refuse records a refused line's backoff and says why.
func (f *Frontend) refuse(key, what string, err error) {
	f.mu.Lock()
	f.refused[key] = f.now().Add(rejectBackoff)
	f.mu.Unlock()
	f.sample.Warn("l2gw line refused: "+what, "key", key, "err", err)
}

// allocate gives a line its egress pair on the group's handoff (L2GW-4,
// L2GW-15): AAA's S and C as given, refused when another line holds
// them; else AAA's S with the lowest free C of the group's range (none
// without one); else the lowest free S of the group's range, then C.
// The pair is held for the key before the commit, released if it fails.
func (f *Frontend) allocate(g l2gw.HandoffGroup, key string, aaaS, aaaC uint32) (pair, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rebuildLocked()
	held := f.inUse[g.ParentKey()]
	if held == nil {
		held = map[pair]string{}
		f.inUse[g.ParentKey()] = held
	}
	take := func(p pair) (pair, error) {
		if other, ok := held[p]; ok && other != key {
			return p, fmt.Errorf("egress %d.%d on handoff group %s is held by %s", p.s, p.c, g.Name, other)
		}
		held[p] = key
		return p, nil
	}
	sf, sl, cf, cl := g.Ranges()
	if aaaS != 0 && (aaaC != 0 || cf == 0) {
		return take(pair{aaaS, aaaC})
	}
	if aaaS != 0 {
		sf, sl = aaaS, aaaS
	}
	if sf == 0 {
		return pair{}, fmt.Errorf("handoff group %s has no S-VLAN range and AAA gave no Veesix-L2GW-SVLAN", g.Name)
	}
	for s := sf; s <= sl; s++ {
		// A C fixed by AAA, or the access C a keep-cvlan group keeps:
		// the lowest S with that C free.
		if aaaC != 0 {
			if _, ok := held[pair{s, aaaC}]; !ok {
				return take(pair{s, aaaC})
			}
			continue
		}
		if cf == 0 {
			if _, ok := held[pair{s, 0}]; !ok {
				return take(pair{s, 0})
			}
			continue
		}
		for c := cf; c <= cl; c++ {
			if _, ok := held[pair{s, c}]; !ok {
				return take(pair{s, c})
			}
		}
	}
	return pair{}, fmt.Errorf("handoff group %s has no free egress pair", g.Name)
}

func (f *Frontend) release(parent string, p pair, key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inUse != nil && f.inUse[parent][p] == key {
		delete(f.inUse[parent], p)
	}
}

// rebuildLocked derives the pairs in use from the core's live records,
// once after a start or a takeover (RS-7): the journal is the truth.
func (f *Frontend) rebuildLocked() {
	if f.inUse != nil {
		return
	}
	f.inUse = map[string]map[pair]string{}
	for _, s := range f.sessions.Sessions(l2gw.AccessProtocol) {
		e := s.Context.GetL2Gw()
		k := l2gw.ParentKey(e.GetHandoffPort(), e.GetHandoffVxlanTerminator())
		if f.inUse[k] == nil {
			f.inUse[k] = map[pair]string{}
		}
		f.inUse[k][pair{e.GetEgressOuterVlan(), e.GetEgressInnerVlan()}] = s.Key
	}
}
