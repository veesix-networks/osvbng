// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"context"
	"log/slog"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// The BFD half of the services stage (ADR 0109; research/
// ipoe-subscriber-bfd.md). The core owns what is subscriber-generic:
// the service profile's bfd container, the AAA layer's enable over it
// (an Accept's or a CoA's Veesix-BFD), the status a user plane reports
// and the profile's down-action. What a BFD session is on the wire is
// the frontend's: the discriminator, the gateway address and the
// capability its user planes advertise (the ipoe frontend's bfd.go).
// The leakage test of rule 6 holds both ways: a frontend that wants a
// BFD session implements BfdFrontend and reads EntityCommon.Bfd, and
// no file here names an access protocol.
//
// Resilience (rule 10): what is resolved here rides the session entity
// to every member like the rest of it. A status counts only from the
// session's forwarding member, a backup holding the session and
// running nothing (ADR 0109 point 4, R-108), and it stands only while
// its reporter still forwards: after a switchover the session reads
// "not reported" until the new forwarding member says. Nothing of a
// status is journaled, so a CP that restarts or takes over learns it
// from the next statistics report. There is no path here for one
// access protocol or one group state.

// Bfd is what the services stage resolved for a session whose BFD is
// enabled: the profile's timers and multiplier (BFD-68: every value is
// the operator's, none is built in). The frontend adds what only it
// knows and may still install none (BfdFrontend).
type Bfd struct {
	DesiredMinTxMs   uint32
	RequiredMinRxMs  uint32
	DetectMultiplier uint32
}

// BfdFrontend is implemented by a frontend whose sessions can hold a
// BFD session. BfdRefusal is why a session BFD is enabled for gets
// none, as a not-installed-reason of the subscriber's bfd state, or ""
// when it gets one; members is what each associated user plane the
// session is placed on advertised. It is the frontend's own rule, the
// one its Entity applies, asked again by the core when it renders the
// session's state. It runs under the core's lock: it reads the record
// and calls nothing. A frontend without it has no BFD and its sessions
// show none.
type BfdFrontend interface {
	BfdRefusal(sc *journalv1.SessionContext, members []*upv1.Capabilities) string
}

// bfdConfig is the service profile's bfd container as plain JSON
// renders it. The datastore materialises the schema's defaults for a
// container that is there; one that is absent decodes as zeros.
type bfdConfig struct {
	Enabled          bool   `json:"enabled"`
	DesiredMinTx     uint32 `json:"desired-min-tx"`
	RequiredMinRx    uint32 `json:"required-min-rx"`
	DetectMultiplier uint8  `json:"detect-multiplier"`
	DownAction       string `json:"down-action"`
}

// bfdProfile is the container as the services stage reads it.
type bfdProfile struct {
	enabled      bool
	params       Bfd
	clearBinding bool
}

// profile is the container with the schema's defaults in use for a
// profile that has none (rfc7950 7.6.1: a default is in use when its
// leaf's ancestors are non-presence containers), which is what the
// provider's Veesix-BFD turns on there. A zero multiplier is how an
// absent container reads, the leaf's range starting at 1; the three
// values are the module's defaults and TestBfdProfileDefaultsAreTheSchemas
// holds them to it.
func (c bfdConfig) profile() bfdProfile {
	if c.DetectMultiplier == 0 {
		c.DesiredMinTx, c.RequiredMinRx, c.DetectMultiplier = 1000, 1000, 3
	}
	return bfdProfile{enabled: c.Enabled, clearBinding: c.DownAction == "CLEAR_BINDING",
		params: Bfd{DesiredMinTxMs: c.DesiredMinTx, RequiredMinRxMs: c.RequiredMinRx, DetectMultiplier: uint32(c.DetectMultiplier)}}
}

// aaaBfd is the provider's answer as the context's AAA layer (ADR 0109
// point 5): absent, off or on.
func aaaBfd(v *bool) journalv1.AaaBfd {
	switch {
	case v == nil:
		return journalv1.AaaBfd_AAA_BFD_UNSPECIFIED
	case *v:
		return journalv1.AaaBfd_AAA_BFD_ON
	}
	return journalv1.AaaBfd_AAA_BFD_OFF
}

// resolveBfd is the session's BFD as the services stage resolves it
// (ADR 0109 point 5): the AAA layer's enable over the profile's, the
// timers and the multiplier always the profile's; nil when BFD is off
// for the session. A profile without a multiplier is one the view does
// not know (a session restored under a profile since removed): there
// are no timers to run a session with and none is made up (rule 8a).
func resolveBfd(sc *journalv1.SessionContext, sp serviceProfile) *Bfd {
	enabled := sp.bfd.enabled
	switch sc.GetAaaBfd() {
	case journalv1.AaaBfd_AAA_BFD_ON:
		enabled = true
	case journalv1.AaaBfd_AAA_BFD_OFF:
		enabled = false
	}
	if !enabled || sp.bfd.params.DetectMultiplier == 0 {
		return nil
	}
	params := sp.bfd.params
	return &params
}

// memberCapabilities is what each associated member of a placement
// advertised, for a frontend's capability rule; a member that is not
// associated is left out, as the admission gates leave it out (SGA-1
// to SGA-3: its absence is the fault the group absorbs). Never under
// p.mu: the store's lock is the SCi server's.
func (p *Pipeline) memberCapabilities(members []string) []*upv1.Capabilities {
	var out []*upv1.Capabilities
	for _, up := range members {
		if caps, ok := p.store.Capabilities(up); ok {
			out = append(out, caps)
		}
	}
	return out
}

// bfdSeen is a session's BFD status as a user plane last reported it
// and the member that did. Memory only, under p.mu.
type bfdSeen struct {
	status *upv1.BfdStatus
	from   string
}

// reported is the status that stands for the member forwarding now:
// the one its own report or event gave. A status from another member
// described that member's session, which went idle when its group left
// active there (ADR 0109 point 4), so a switchover reads as not
// reported until the new forwarding member says.
func (b bfdSeen) reported(forwarding string) *upv1.BfdStatus {
	if b.from == "" || b.from != forwarding {
		return nil
	}
	return b.status
}

// keepBfd folds the BFD status of a member's statistics report (ADR
// 0109 point 9): the forwarding member's replaces what is held, so a
// CP that missed an event (a restart, a takeover) reads the state at
// the next report, and a report without one clears it (a CoA turned
// BFD off). A member that reports while it is not forwarding clears
// what it had said itself: it is a backup now and its session is idle,
// which is how a switchover away and back never shows the status from
// before it. Caller holds p.mu.
func (s *session) keepBfd(member string, status *upv1.BfdStatus, forwarding bool) {
	switch {
	case forwarding && status != nil:
		s.bfd = bfdSeen{status: status, from: member}
	case forwarding, s.bfd.from == member:
		s.bfd = bfdSeen{}
	}
}

// rfc5880 4.1's diagnostics the down-action reads.
const (
	bfdDiagDetectionTimeExpired = 1
	bfdDiagNeighborSignaledDown = 3
)

// bfdClears is the CLEAR_BINDING decision for one reported change (ADR
// 0109 point 7; research/ipoe-subscriber-bfd.md options 7). A session
// is ended only when it left Up for Down, and only for one of two
// reasons: its own detection time expired (rfc5880 6.8.4, diagnostic
// 1), or the gateway said Down (6.8.6, diagnostic 3 with the gateway's
// state Down), which is the gateway no longer hearing osvbng. Never
// cleared: a session that was not Up (rfc5882 3.3, BFD-58: bringing a
// session up is no failure, and a gateway without BFD never comes Up),
// and a gateway's own AdminDown (rfc5882 3.2, BFD-57: it is alive and
// turned BFD off on purpose, and the lease is the session's other
// liveness signal). Any other diagnostic is the user plane's own event
// (a forwarding plane reset) and says nothing about the subscriber.
func bfdClears(st *upv1.BfdStatus) bool {
	if st.GetPreviousState() != upv1.BfdStatus_STATE_UP || st.GetState() != upv1.BfdStatus_STATE_DOWN {
		return false
	}
	switch st.GetLocalDiagnostic() {
	case bfdDiagDetectionTimeExpired:
		return true
	case bfdDiagNeighborSignaledDown:
		return st.GetRemoteState() == upv1.BfdStatus_STATE_DOWN
	}
	return false
}

// onBfdState handles a BFD_STATE event (ADR 0109 points 7 and 8): the
// forwarding member's status replaces the session's, and under the
// profile's CLEAR_BINDING a change bfdClears names ends the session
// through the routine a keepalive timeout takes, with Lost Carrier
// (rfc2866 5.10). One from a member that does not forward the session
// is stale or the member misbehaves (BFD-73: a backup reports nothing)
// and is dropped and counted, as is one for a session not on record.
func (p *Pipeline) onBfdState(e *upv1.SessionEvent, member string) {
	id, st := e.GetSessionId(), e.GetBfd()
	p.mu.Lock()
	s := p.sessions[id]
	p.mu.Unlock()
	if s == nil {
		p.discard("bfd state for a session not on record")
		return
	}
	if !p.forwards(s, member) {
		p.discard("bfd state from a non-active member")
		p.sample.Warn("bfd state dropped, member is not the circuit's active", "logical_up", member, "key", s.key, "ac", s.circuit)
		return
	}
	if st == nil {
		p.discard("bfd state without a status")
		return
	}
	v := p.view()
	p.mu.Lock()
	s.bfd = bfdSeen{status: st, from: member}
	clear := v.services[s.sc.GetServiceProfile()].bfd.clearBinding && bfdClears(st)
	p.mu.Unlock()
	p.changed(id)
	if !clear {
		return
	}
	if err := p.Terminate(s.key, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_CARRIER); err != nil {
		p.discard("bfd clear-binding refused")
		p.sample.Error("bfd clear-binding terminate failed", "key", s.key, "err", err)
		return
	}
	p.count("bfd-clear-bindings")
	if p.log.Enabled(context.Background(), slog.LevelDebug) {
		p.log.Debug("session ended on bfd down, clear-binding", "key", s.key, "logical_up", member,
			"bfd_local_diagnostic", bfdDiagnostic(st.GetLocalDiagnostic()), "bfd_remote_state", bfdState(st.GetRemoteState()), "detail", e.GetDetail())
	}
}

// bfdState is a state as the model's bfd-state enumeration names it,
// "" for one not reported.
func bfdState(s upv1.BfdStatus_State) string {
	switch s {
	case upv1.BfdStatus_STATE_ADMIN_DOWN:
		return "ADMIN_DOWN"
	case upv1.BfdStatus_STATE_DOWN:
		return "DOWN"
	case upv1.BfdStatus_STATE_INIT:
		return "INIT"
	case upv1.BfdStatus_STATE_UP:
		return "UP"
	}
	return ""
}

// bfdDiagnostics are rfc5880 4.1's Diag values by number, as the
// model's bfd-diagnostic enumeration names them.
var bfdDiagnostics = [...]string{
	"NONE", "CONTROL_DETECTION_TIME_EXPIRED", "ECHO_FUNCTION_FAILED", "NEIGHBOR_SIGNALED_SESSION_DOWN", "FORWARDING_PLANE_RESET",
	"PATH_DOWN", "CONCATENATED_PATH_DOWN", "ADMINISTRATIVELY_DOWN", "REVERSE_CONCATENATED_PATH_DOWN",
}

// bfdDiagnostic is a Diag value's name, "" for one rfc5880 reserves
// (9 to 31): the leaf then stays absent rather than carry a name the
// model lacks.
func bfdDiagnostic(d uint32) string {
	if int(d) >= len(bfdDiagnostics) {
		return ""
	}
	return bfdDiagnostics[d]
}

// bfdInstall is whether a session holds a BFD session and, when BFD is
// enabled for it and it holds none, why: the services stage's answer
// and then the frontend's. enabled is false for a session BFD is off
// for and for one whose frontend has none, which show no bfd state.
// Caller holds p.mu; caps is memberCapabilities per user plane, read
// before the lock.
func (p *Pipeline) bfdInstall(sc *journalv1.SessionContext, pv *profilesView, caps map[string][]*upv1.Capabilities) (enabled bool, refusal string) {
	if resolveBfd(sc, pv.services[sc.GetServiceProfile()]) == nil {
		return false, ""
	}
	fe, ok := p.byAccess[sc.GetAccessProtocol()].(BfdFrontend)
	if !ok {
		return false, ""
	}
	var members []*upv1.Capabilities
	for _, up := range pv.placementFor(sc).members {
		members = append(members, caps[up]...)
	}
	return true, fe.BfdRefusal(sc, members)
}

// capabilitiesByUP is every user plane the view places a circuit on
// with what it advertised, for the read side's bfdInstall; a user
// plane that is not associated has no entry. Never under p.mu.
func (p *Pipeline) capabilitiesByUP(pv *profilesView) map[string][]*upv1.Capabilities {
	out := map[string][]*upv1.Capabilities{}
	add := func(pl placement) {
		for _, up := range pl.members {
			if _, seen := out[up]; !seen {
				out[up] = p.memberCapabilities([]string{up})
			}
		}
	}
	for _, pl := range pv.groups {
		add(pl)
	}
	for _, pl := range pv.holders {
		add(pl)
	}
	return out
}

// bfdBlock adds the subscriber's bfd container (ADR 0109 point 9,
// BFD-71): absent for a session BFD is off for; the reason alone for
// one enabled and not installed; else what the forwarding member last
// reported, and nothing but the fact of the session while it has not.
func (p *Pipeline) bfdBlock(obj map[string]any, s *session, pv *profilesView, forwarding string, caps map[string][]*upv1.Capabilities) {
	enabled, refusal := p.bfdInstall(s.sc, pv, caps)
	if !enabled {
		return
	}
	if refusal != "" {
		obj["bfd"] = map[string]any{"not-installed-reason": refusal}
		return
	}
	block := map[string]any{}
	obj["bfd"] = block
	st := s.bfd.reported(forwarding)
	if st == nil {
		return
	}
	set := func(name, val string) {
		if val != "" {
			block[name] = val
		}
	}
	set("state", bfdState(st.GetState()))
	set("remote-state", bfdState(st.GetRemoteState()))
	set("local-diagnostic", bfdDiagnostic(st.GetLocalDiagnostic()))
	set("remote-diagnostic", bfdDiagnostic(st.GetRemoteDiagnostic()))
	block["local-discriminator"] = st.GetLocalDiscriminator()
	if d := st.GetRemoteDiscriminator(); d != 0 {
		// rfc5880 6.8.1: zero is "not yet heard", never a discriminator.
		block["remote-discriminator"] = d
	}
	block["transmit-interval"] = st.GetTransmitIntervalUs()
	block["detection-time"] = st.GetDetectionTimeUs()
	block["detect-multiplier"] = st.GetDetectMultiplier()
	if m := st.GetRemoteDetectMultiplier(); m != 0 {
		block["remote-detect-multiplier"] = m
	}
	if at := st.GetLastChangeNs(); at != 0 {
		block["last-change"] = at
	}
	block["rx-packets"] = st.GetRxPackets()
	block["tx-packets"] = st.GetTxPackets()
	block["rx-dropped"] = st.GetRxDropped()
	block["down-count"] = st.GetDownCount()
}

// The bfd-session-count keys beside the four states: a session whose
// forwarding member has not reported, and one BFD is enabled for that
// holds none.
const (
	bfdNotReported  = "NOT_REPORTED"
	bfdNotInstalled = "NOT_INSTALLED"
)

// bfdSessionCounts groups the established sessions BFD is enabled for
// by the state of their BFD session, the scrape's gauge (ADR 0109
// point 9; ADR 0044 point 9: a count by a closed set, never a series
// per session). One pass under the mutex, as sessionCounts.
func (p *Pipeline) bfdSessionCounts() map[string]uint32 {
	pv := p.view()
	caps := p.capabilitiesByUP(pv)
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]uint32{}
	for _, s := range p.sessions {
		enabled, refusal := p.bfdInstall(s.sc, pv, caps)
		switch st := s.bfd.reported(pv.placementFor(s.sc).forwarding()); {
		case !enabled:
		case refusal != "":
			out[bfdNotInstalled]++
		case bfdState(st.GetState()) == "":
			out[bfdNotReported]++
		default:
			out[bfdState(st.GetState())]++
		}
	}
	return out
}
