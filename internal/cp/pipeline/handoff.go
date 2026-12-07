// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"errors"
	"fmt"
	"slices"

	"google.golang.org/protobuf/proto"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
)

// The handoff (ADR 0071 points 3 to 6; context/design/l2tp.md "The
// handoff"): a session whose AAA answer carries tunnel sets does not
// terminate here. The frontend that authenticated it hands it to the
// provider registered for a set's tunnel type, the core installs the
// session with no addressing first (TR-459 6.4), and the provider
// reports the far end through the Handoff it was given. Nothing here
// names a tunnelling protocol: a set is rfc2868 vocabulary, a provider
// is found by the number in it, and what the provider adds to the
// session it writes itself into its own arm of the record.

// TunnelSet is one tagged group of rfc2868 tunnel attributes (section
// 3: attributes with the same Tag are one tunnel), as the provider
// that read them hands them over.
type TunnelSet struct {
	// Tunnel-Type and Tunnel-Medium-Type (rfc2868 3.1, 3.2), the
	// values of their registries.
	Type   uint32
	Medium uint32
	// Tunnel-Server-Endpoint and Tunnel-Client-Endpoint (3.4, 3.3).
	ServerEndpoint string
	ClientEndpoint string
	// Tunnel-Password, decoded (3.5). Memory only: it is never written
	// to a record, the state tree or a log line (ADR 0074 point 6).
	Password string
	// Tunnel-Private-Group-ID and Tunnel-Assignment-ID (3.6, 3.7).
	PrivateGroupID string
	AssignmentID   string
	// Tunnel-Preference (3.8); HasPreference false when the set
	// carried none, which sorts after every set that did.
	Preference    uint32
	HasPreference bool
	// Tunnel-Client-Auth-ID and Tunnel-Server-Auth-ID (3.9, 3.10).
	ClientAuthID string
	ServerAuthID string
	// Connection is rfc2867 4.1's Acct-Tunnel-Connection, the session's
	// identifier within its tunnel. An answer never names it: it is set
	// only on a terminated session's Evidence.Tunnel.
	Connection string
}

// HandoffProvider is one tunnel type's way of taking a session the
// pipeline hands off (ADR 0071 point 3).
//
// Serves is asked before anything is installed: whether the circuit is
// one this provider takes sessions from (its own configuration says;
// the core holds none of it). Open is called after the session's
// entity is installed with no addressing, under the session's key, so
// it must not block and must not call the Handoff back before it
// returns: the provider answers later, from its own goroutine, with
// Established or Ended, and a handoff it cannot even start is an
// Ended with the cause it chooses. Release tells the provider of a
// session that ended from this side (a goodbye on the access side, a
// timeout, an operator); it is not called for a session the provider
// itself reported ended. Release of a key the provider does not hold
// is not an error.
type HandoffProvider interface {
	TunnelType() uint32 // rfc2868 3.1 Tunnel-Type
	Serves(circuit string) bool
	Open(h Handoff)
	Release(key string, cause journalv1.TerminateCause)
}

// Handoff is what a provider is given for one session and what it
// reports through.
//
// Tunnels is the answer's sets of the provider's own type, in the
// answer's order. Link is whatever the frontend passed to HandOff (the
// record of the link it negotiated); the core carries it and reads
// none of it. Established applies the session's entity again, a change
// in place, after fill has written what the provider's side of the
// session is into the record, which is where the frontend's Entity
// reads it from, at this apply and at every later one (a restored CP
// builds the same entity); the frontend is then told through
// HandedOff. fill writes the session's Tunnel (rfc2868 terms), and the
// session's accounting Start, held since Commit, leaves after it with
// the tunnel on it. Ended runs the one teardown routine with the cause. Both
// are refused for a session that is already over. ClientMAC and Vlans
// are the session's client address and arrival tags as the
// Authenticate stage was asked with them, which with Evidence is every
// variable a format of the tree expands over (osvbng-aaa
// username-format): a provider that builds a value from such a format
// reads them here.
type Handoff interface {
	Key() string
	Circuit() string
	ResilienceGroup() string
	Tunnels() []TunnelSet
	Link() any
	Evidence() Evidence
	ClientMAC() string
	Vlans() (outer, inner uint32)
	Established(fill func(*journalv1.SessionContext)) error
	Ended(cause journalv1.TerminateCause) error
}

// HandedOff is the optional interface of a frontend whose sessions can
// be handed off. A frontend without it never sees a tunnel set: Admit
// treats such an answer as a reject (L2TP-RAD-5). HandedOff is called
// once per handoff, after the record and the entity carry the
// provider's side, under the session's key: the frontend lets go of
// the link from here.
type HandedOff interface {
	HandedOff(sc *journalv1.SessionContext)
}

// ErrHandoffRefused is HandOff's refusal: nothing was installed, and
// the frontend answers its client as it answers a reject.
var ErrHandoffRefused = errors.New("handoff refused")

// errHandoffOver is what a provider reporting on a session that has
// ended, or was replaced by a later one of the same subscriber, gets.
var errHandoffOver = errors.New("handoff: the session is over")

// RegisterHandoff adds the provider of one tunnel type. Like Register
// it is wiring, done before Restore and before the first punt.
func (p *Pipeline) RegisterHandoff(provider HandoffProvider) {
	p.handoffs[provider.TunnelType()] = provider
}

// HandsOff is the registry's answer to an AAA provider's usable test
// (ADR 0074 point 3): whether a tunnel type has a provider. Read only
// after wiring, so it takes no lock.
func (p *Pipeline) HandsOff(tunnelType uint32) bool {
	_, ok := p.handoffs[tunnelType]
	return ok
}

// refuseTunnels is the Authenticate stage's rule for an answer with
// tunnel sets on a frontend that hands nothing off (rfc2868 3.1: an
// answer none of whose tunnel types is the protocol in use SHOULD be
// treated as an Access-Reject; ADR 0074 point 4 holds every such
// frontend to it, L2TP-RAD-5).
func (f *FrameContext) refuseTunnels(key string, res *AuthResult) error {
	if len(res.Tunnels) == 0 {
		return nil
	}
	if _, ok := f.fe.(HandedOff); ok {
		return nil
	}
	f.p.sample.Warn("admission refused, tunnel set on an access protocol that hands nothing off", "key", key, "ac", f.trigger.ACID, "access_protocol", f.accessProtocol(), "sets", len(res.Tunnels))
	return fmt.Errorf("the answer carries %d tunnel set(s) and %s sessions are not handed off", len(res.Tunnels), f.accessProtocol())
}

// provider picks the provider of an answer's sets for a circuit: the
// first set, in the answer's order, whose tunnel type has a provider
// that serves the circuit, with every set of that type. The error
// says which of the two refusals it is.
func (p *Pipeline) provider(circuit string, sets []TunnelSet) (HandoffProvider, []TunnelSet, error) {
	known := false
	for _, set := range sets {
		provider, ok := p.handoffs[set.Type]
		if !ok {
			continue
		}
		known = true
		if !provider.Serves(circuit) {
			continue
		}
		var mine []TunnelSet
		for _, s := range sets {
			if s.Type == set.Type {
				mine = append(mine, s)
			}
		}
		return provider, mine, nil
	}
	if known {
		return nil, nil, fmt.Errorf("circuit %s hands off to no provider of the answer's tunnel types", circuit)
	}
	return nil, nil, fmt.Errorf("no tunnel type of the answer's %d set(s) has a provider", len(sets))
}

// HandOff is what a frontend calls after Admit when the admission
// carries tunnel sets, instead of the Address stage and its own
// network protocols (ADR 0071 points 3 and 4). link is the frontend's
// record of the link for the provider; fill is Commit's.
//
// With no provider for any set's tunnel type, or a circuit the
// provider does not serve, the admission ends and the error is
// ErrHandoffRefused: the frontend answers as to a reject (rfc2868 3.1,
// L2TP-RAD-4). Otherwise Commit installs the session with no
// addressing and no NAT, the frontend's Entity finding nothing of the
// provider on the record yet, and only then is the provider's Open
// called (TR-459 6.4: the session exists on the user plane before the
// tunnel is identified or created, L2TP-TR-24). An error from Commit
// is returned as it is and nothing was handed off. After Open the
// session's fate arrives through Ending (the handoff failed or ended)
// or HandedOff.
//
// A repeat for a session already installed (a retransmitted frame) is
// a no-op: the provider has it.
func (f *FrameContext) HandOff(adm *Admission, link any, fill func(*journalv1.SessionContext)) error {
	p := f.p
	// The admission's circuit is the frame's it was admitted on: every
	// path of Admit sets it, so there is no frame to fall back to.
	circuit := adm.Circuit
	if f.Installed(adm.SubscriberKey) {
		return nil
	}
	provider, sets, err := p.provider(circuit, adm.Tunnels)
	if err != nil {
		p.sample.Warn("handoff refused", "key", adm.SubscriberKey, "ac", circuit, "err", err)
		p.endAdmission(adm.SubscriberKey)
		return fmt.Errorf("%w: %v", ErrHandoffRefused, err)
	}
	tunnelType := provider.TunnelType()
	if err := f.Commit(adm, Binding{}, func(sc *journalv1.SessionContext) {
		fill(sc)
		sc.HandoffTunnelType = tunnelType
	}); err != nil {
		return err
	}
	provider.Open(&handoff{p: p, key: adm.SubscriberKey, circuit: circuit, group: adm.ResilienceGroup,
		acctID: adm.AccountingSessionID, tunnels: sets, link: link, evidence: adm.Evidence,
		clientMAC: adm.ClientMAC, outerVlan: adm.OuterVlan, innerVlan: adm.InnerVlan})
	return nil
}

// CircuitTunnels is the optional interface of a provider whose own
// configuration names the tunnel sets of a circuit's sessions (ADR
// 0075 points 10 and 11: every admitted session on such a circuit for
// which the answer named no set is handed off by the circuit's). The
// core holds none of that configuration, so it asks: nil means the
// provider names none for the circuit.
type CircuitTunnels interface {
	CircuitTunnels(circuit string) []TunnelSet
}

// circuitTunnels is the sets a circuit's own configuration names for
// an answer that carried none (ADR 0075 point 11: the answer's sets,
// else the circuit's, never both, which is why it is asked only then).
// The providers are asked lowest tunnel type first, so two that both
// name sets for one circuit give the same answer on every admission.
func (p *Pipeline) circuitTunnels(circuit string) []TunnelSet {
	types := make([]uint32, 0, len(p.handoffs))
	for tunnelType := range p.handoffs {
		types = append(types, tunnelType)
	}
	slices.Sort(types)
	for _, tunnelType := range types {
		if source, ok := p.handoffs[tunnelType].(CircuitTunnels); ok {
			if sets := source.CircuitTunnels(circuit); len(sets) > 0 {
				return sets
			}
		}
	}
	return nil
}

// handoff is the Handoff of one session. acctID is the session's
// Acct-Session-Id, unique per session (admission): what tells this
// session from a later one of the same subscriber, so a provider
// reporting late cannot change or end the wrong one.
type handoff struct {
	p        *Pipeline
	key      string
	circuit  string
	group    string
	acctID   string
	tunnels  []TunnelSet
	link     any
	evidence Evidence
	// The client address and the arrival's tags of the admission.
	clientMAC string
	outerVlan uint32
	innerVlan uint32
}

func (h *handoff) Key() string             { return h.key }
func (h *handoff) Circuit() string         { return h.circuit }
func (h *handoff) ResilienceGroup() string { return h.group }
func (h *handoff) Tunnels() []TunnelSet    { return h.tunnels }
func (h *handoff) Link() any               { return h.link }
func (h *handoff) Evidence() Evidence      { return h.evidence }
func (h *handoff) ClientMAC() string       { return h.clientMAC }
func (h *handoff) Vlans() (uint32, uint32) { return h.outerVlan, h.innerVlan }

// session is the handoff's installed session, under mu; nil when it
// is over.
func (h *handoff) session() *session {
	s, ok := h.p.sessions[SessionID(h.key)]
	if !ok || s.sc.GetAccountingSessionId() != h.acctID {
		return nil
	}
	return s
}

func (h *handoff) Established(fill func(*journalv1.SessionContext)) error {
	p := h.p
	unlock, err := p.lockKey(h.key)
	if err != nil {
		return fmt.Errorf("handoff: %w", err)
	}
	defer unlock()
	id := SessionID(h.key)
	// The record first, then the entity built from it (RS-2), under jmu
	// as every rewrite of a live context is (the Pipeline's jmu
	// comment).
	var w journalWrites
	p.jmu.Lock()
	p.mu.Lock()
	s := h.session()
	if s == nil {
		p.mu.Unlock()
		p.jmu.Unlock()
		return errHandoffOver
	}
	next := proto.Clone(s.sc).(*journalv1.SessionContext)
	p.mu.Unlock()
	fill(next)
	p.mu.Lock()
	s.sc = next
	w.context(id, next)
	told := proto.Clone(next).(*journalv1.SessionContext)
	p.mu.Unlock()
	err = p.write(&w)
	p.jmu.Unlock()
	if err != nil {
		return fmt.Errorf("handoff: session context record: %w", err)
	}
	// The same entity again with the provider's side on it: a change
	// in place downstream (rule 12), still with no addressing.
	if err := p.install(s, Binding{}); err != nil {
		return fmt.Errorf("handoff: %w", err)
	}
	if fe, ok := p.byAccess[told.GetAccessProtocol()].(HandedOff); ok {
		fe.HandedOff(told)
	}
	// The Start Commit held for the tunnel (startAccounting).
	p.startAccounting(told)
	p.changed(id)
	return nil
}

func (h *handoff) Ended(cause journalv1.TerminateCause) error {
	p := h.p
	unlock, err := p.lockKey(h.key)
	if err != nil {
		return fmt.Errorf("handoff: %w", err)
	}
	defer unlock()
	p.mu.Lock()
	s := h.session()
	if s != nil {
		s.providerEnded = true
	}
	p.mu.Unlock()
	if s == nil {
		return errHandoffOver
	}
	return p.terminate(h.key, cause)
}

// release tells a handed-off session's provider that the session
// ended from this side. The provider is found by the record's tunnel
// type, so a session restored after a restart releases as one handed
// off in this process does; a type no provider is registered for (a
// build without it) has nobody to tell.
func (p *Pipeline) release(s *session, cause journalv1.TerminateCause) {
	tunnelType := s.sc.GetHandoffTunnelType()
	if tunnelType == 0 || s.providerEnded {
		return
	}
	if provider, ok := p.handoffs[tunnelType]; ok {
		provider.Release(s.key, cause)
	}
}

// EntityKind says which kind of entity an inject is addressed to: the
// two entity targets of the contract's CpFrame (contract v0.15, ADR
// 0073 point 6).
type EntityKind int

const (
	// TunnelEntity: the payload is a control message of the tunnel.
	TunnelEntity EntityKind = iota + 1
	// SessionEntity: the payload is a frame of the session's link.
	SessionEntity
)

// InjectEntity sends a payload to an entity a group's members hold, by
// its id, through the member that serves the group now (ADR 0071 point
// 6, ADR 0067): what a timer has for a tunnel or a session that has no
// circuit and no client MAC to address. The UP builds everything
// outside the payload from the entity, so the caller carries no outer
// header. A group the tree does not hold is refused by name; a group
// the tree holds has a member (osvbng-access: `member` has min-elements
// 1), so it always has one to send through.
func (p *Pipeline) InjectEntity(kind EntityKind, entityID, group string, protocol cpriv1.Protocol, payload []byte) error {
	pl, ok := p.view().groups[group]
	if !ok {
		return fmt.Errorf("inject: no resilience group %q for entity %s", group, entityID)
	}
	up := pl.forwarding()
	frame := &cpriv1.CpFrame{Payload: payload, Protocol: protocol}
	switch kind {
	case TunnelEntity:
		frame.Target = &cpriv1.CpFrame_TunnelEntity{TunnelEntity: entityID}
	case SessionEntity:
		frame.Target = &cpriv1.CpFrame_SessionEntity{SessionEntity: entityID}
	default:
		return fmt.Errorf("inject: entity kind %d of %s is not one a frame can address", kind, entityID)
	}
	return p.injector.Inject(up, frame)
}
