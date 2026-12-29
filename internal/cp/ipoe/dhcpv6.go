// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"context"
	"encoding/hex"
	"log/slog"
	"net"
	"slices"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The frontend's IPv6 half (ADR 0040; design/dhcpv6-ipoe.md, "The
// frontend"): the DHCPv6 engine driven under the same subscriber key as
// DHCPv4, the circuit plus the client MAC (point 2), so a dual-stack
// subscriber is one session with one admission and one accounting
// lifecycle. A family joins or leaves the session through the core's
// Reinstall; the frontend never ends a session for one family's sake
// while the other holds an address.

// Core is what the family sweep needs of the pipeline: the frontend's
// installed sessions, the Address stage and the narrowing routine.
type Core interface {
	Sessions(accessProtocol string) []pipeline.SessionRef
	Allocator() pipeline.Allocator
	Narrow(key string, cause journalv1.TerminateCause) (bool, error)
	Terminate(key string, cause journalv1.TerminateCause) error
}

// SetCore binds the pipeline for the sweep (main wiring).
func (f *Frontend) SetCore(c Core) { f.core = c }

// handleDhcpv6 runs one punted DHCPv6 frame: the family's enable and
// the circuit's IPv6 gateway, the rfc9915 16 validation, then under the
// key's serialization the admission, the engine and the outcome (an
// install at the Reply, a narrowing on a Release or Decline). Every
// drop is counted by reason (DH6-95: a Solicit the server is not
// permitted to answer is discarded silently).
func (f *Frontend) handleDhcpv6(fctx *pipeline.FrameContext) {
	m, err := dhcpv6.Parse(fctx.Payload())
	if err != nil {
		f.drop("dhcpv6 unparseable")
		f.sample.Warn("dhcpv6 punt not parseable", "err", err)
		return
	}
	acID := fctx.Trigger().ACID
	d, reason := f.delivery(acID)
	if reason != "" {
		f.drop("refused: " + reason)
		f.sample.Warn("dhcpv6 admission refused", "ac", acID, "mac", m.SrcMAC.String(), "reason", reason)
		return
	}
	mac := m.SrcMAC.String()
	key := fctx.Identify(mac)
	if !d.IPv6Enabled {
		// The family drop (ADR 0040 point 3), unless the key holds an
		// arm the server retired and this is the message that retires
		// it on the client's side (a Renew or Rebind answered with
		// lifetimes 0, a Release), which the rendered leaves of a
		// disabled container still answer.
		if !(d.IPv6Configured && f.retiring(fctx, key, m)) {
			f.drop("refused: profile serves no ipv6")
			if f.log.Enabled(context.Background(), slog.LevelDebug) {
				f.log.Debug("dhcpv6 message dropped, profile serves no ipv6", "ac", acID, "mac", mac, "type", m.Type, "profile", d.Profile)
			}
			return
		}
	}
	if reason := d.familyRefusal(true); reason != "" {
		f.drop("refused: " + reason)
		f.sample.Warn("dhcpv6 admission refused", "ac", acID, "mac", mac, "reason", reason)
		return
	}
	if len(d.V6.ServerDUID) == 0 { // covskip: the ipoe-families verifier holds server-duid whenever ipv6 is enabled
		f.drop("refused: profile has no server-duid")
		return
	}
	// The LDRA (ADR 0040 point 9; rfc6221 6.1.2, 6.2): on an untrusted
	// circuit any Relay-forward is dropped, the rule an LDRA applies on
	// its client-facing ports applied here where the access node did
	// not; a trusted circuit accepts the chain, whose Relay-reply must
	// leave from the group's link-local (DH6-254), so a circuit on an
	// ungrouped port refuses the chain by name (rule 8a).
	if m.Relayed() {
		switch {
		case d.Untrusted:
			f.drop("dhcpv6 relay dropped: relay-forward on an untrusted circuit")
			if f.log.Enabled(context.Background(), slog.LevelDebug) {
				f.log.Debug("dhcpv6 relay-forward dropped, untrusted circuit", "ac", acID, "mac", mac, "hops", m.Relays[0].HopCount)
			}
			return
		case d.V6.GatewayLinkLocal == nil:
			f.drop("dhcpv6 relay dropped: no link-local source, the port is in no resilience group")
			f.sample.Warn("dhcpv6 relay-forward refused, the circuit's port is in no resilience group so the relay-reply has no link-local source", "ac", acID, "mac", mac, "port", d.Port)
			return
		}
	}
	// The mode seam (ADR 0040 point 1; DH4-22's twin): a profile that
	// relays or proxies hands the message to the relay half (relay6.go);
	// nothing below changes for it.
	if d.relaying() {
		f.relay6(fctx, m, d)
		return
	}
	if reason := dhcpv6.Validate(m, d.V6.ServerDUID); reason != "" {
		f.drop("dhcpv6 dropped: " + reason)
		if f.log.Enabled(context.Background(), slog.LevelDebug) {
			f.log.Debug("dhcpv6 message dropped", "ac", acID, "mac", mac, "type", m.Type, "reason", reason)
		}
		return
	}
	err = fctx.Serialize(key, func() {
		// Stage 2b (ADR 0065 point 3): the session's group, before any
		// reply; the Relay-reply's link-local is that group's.
		if !f.place(fctx, key) {
			return
		}
		d.V6 = f.forGroup(d.V6, fctx.Group())
		installed := fctx.Installed(key)
		req := pipeline.AddressRequest{Key: key, Circuit: acID, SubscriberProfile: fctx.Trigger().SubscriberProfile}
		adm := &pipeline.Admission{SubscriberKey: key, ClientMAC: mac, Circuit: acID}
		// Stage 3 once per establishment (ADR 0040 point 2): a Solicit,
		// Request or Rebind on a key with no installed session admits
		// (the core reuses the attempt's answer for its retransmissions
		// and the other family); a key whose session is installed takes
		// the decisions the context captured, with no AAA exchange.
		bind, held := fctx.Allocator().Lookup(key)
		held6 := held && (bind.NA != nil || bind.PD != nil)
		admits := (m.Type == dhcpv6.TypeSolicit && !(installed && !held6)) ||
			((m.Type == dhcpv6.TypeRequest || m.Type == dhcpv6.TypeRebind) && !installed)
		switch {
		case admits:
			if !f.gate(fctx, acID, false, true) {
				return
			}
			// The evidence: the Client FQDN, and behind an LDRA the
			// innermost level's Interface-Id and Remote-ID as the
			// circuit id and remote id (ADR 0040 point 9; relay6.go).
			var err error
			adm, err = fctx.Admit(key, mac, onSessionsLine(fctx, key, relayEvidence(m)), pipeline.Credentials{})
			if err != nil {
				f.drop("refused: authenticate")
				f.sample.Warn("dhcpv6 admission refused", "ac", acID, "key", key, "err", err)
				return
			}
		case installed:
			if a, ok := fctx.Admitted(key); ok {
				adm = a
			}
		}
		req.Addressing6(adm.AuthResult)
		d6 := d.V6
		if len(adm.DNS6) > 0 {
			// DNS-Server-IPv6-Address or the local user's list over the
			// profile's (design/subscriber-management.md, precedence).
			d6.DNS = adm.DNS6
		}
		res := f.engine6.Handle(f.now(), req, m, d6, fctx.Allocator())
		f.act6(fctx, m, d, d6, adm, admits, key, res)
	})
	if err != nil {
		f.drop("refused: lock")
		f.sample.Warn("dhcpv6 frame refused", "ac", acID, "key", key, "err", err)
	}
}

// act6 acts on the engine's outcome for a message served from the CP's
// own records, under SERVER or as the proxy's local answer (relay6.go):
// an Advertise or Reply injected, a session installed at a Reply with
// a bound arm, a narrowing on a Release or Decline, an admitted attempt
// that produced nothing abandoned.
func (f *Frontend) act6(fctx *pipeline.FrameContext, m *dhcpv6.Message, d Delivery, d6 dhcpv6.Delivery, adm *pipeline.Admission, admits bool, key string, res dhcpv6.Result) {
	acID := fctx.Trigger().ACID
	switch res.Event {
	case dhcpv6.EventDrop:
		f.drop("dhcpv6 dropped")
		if f.log.Enabled(context.Background(), slog.LevelDebug) {
			f.log.Debug("dhcpv6 message dropped", "ac", acID, "key", key, "type", m.Type, "reason", res.Reason)
		}
	case dhcpv6.EventAdvertise:
		f.reply6(fctx, m, d6, res, "advertise")
	case dhcpv6.EventReply:
		// The ipoe module's DHCPv6 arm of the session context (osvbng-
		// ipoe, journal Dhcpv6Evidence): the profile, the DUID (21.2,
		// opaque), the IAIDs (21.4, 21.21), the client's link-local (the
		// Solicit's source, or the innermost relay level's peer-address
		// behind an LDRA: the next hop, ADR 0042 point 1), the Client
		// FQDN and Vendor Class as evidence.
		ev := &journalv1.Dhcpv6Evidence{Profile: d.Profile, Duid: hex.EncodeToString(m.ClientID), LinkLocal: clientLinkLocal(m).String(), Hostname: m.ClientFQDN, VendorClass: m.VendorClass}
		// The message this Reply binds the session on (ADR 0128).
		var cut bool
		if ev.Request, cut = pipeline.KeptRequest(m.Raw); cut {
			f.count("request-truncated")
		}
		if res.Binding.NA != nil {
			ev.IaidNa = res.Binding.NA.IAID
		}
		if res.Binding.PD != nil {
			ev.IaidPd = res.Binding.PD.IAID
		}
		fill := func(sc *journalv1.SessionContext) {
			sc.AccessProtocol = "IPOE"
			sc.Dhcpv6 = ev
		}
		if err := fctx.Commit(adm, f.slaacArm(fctx, key, acID, adm, d, res.Binding), fill); err != nil {
			// Nothing is announced that the journal does not hold
			// (RS-2): the arms are bound but the session is not, so
			// the client retransmits and is admitted again.
			f.count("install-failures")
			f.sample.Error("session install failed", "key", key, "err", err)
			return
		}
		f.reply6(fctx, m, d6, res, "reply")
	case dhcpv6.EventReplyOnly:
		f.reply6(fctx, m, d6, res, "reply")
	case dhcpv6.EventRelease:
		// A Release, or a retired arm answered with lifetimes 0:
		// the client's own request (rfc2866 5.10 User Request).
		f.reply6(fctx, m, d6, res, "reply")
		f.count("dhcpv6-releases")
		if f.log.Enabled(context.Background(), slog.LevelDebug) {
			f.log.Debug("dhcpv6 release", "ac", acID, "key", key, "arms", armNames(res.Released))
		}
		// An ending (the last family released) reaches Ending through
		// the core's routine and is counted there, once.
		if _, err := fctx.Reinstall(key, journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST); err != nil {
			f.sample.Error("release narrow failed", "key", key, "err", err)
		}
	case dhcpv6.EventDecline:
		// Loud on purpose: a decline means something else holds that
		// address on the circuit (rfc9915 18.3.8's notification).
		f.reply6(fctx, m, d6, res, "reply")
		f.count("dhcpv6-declines")
		f.sample.Error("ipv6 address declined by subscriber, withheld", "ac", acID, "key", key)
		if _, err := fctx.Reinstall(key, journalv1.TerminateCause_TERMINATE_CAUSE_USER_ERROR); err != nil {
			f.sample.Error("decline narrow failed", "key", key, "err", err)
		}
	}
	// An attempt admitted on this frame that ended with neither a
	// reservation to wait for nor a session is over: its record goes.
	if admits && res.Event != dhcpv6.EventAdvertise && res.Event != dhcpv6.EventReply {
		fctx.Abandon(key)
	}
}

// retiring: the key holds an IPv6 arm the server retired and the
// message is one that retires it on the client's side.
func (f *Frontend) retiring(fctx *pipeline.FrameContext, key string, m *dhcpv6.Message) bool {
	switch m.Type {
	case dhcpv6.TypeRenew, dhcpv6.TypeRebind, dhcpv6.TypeRelease:
	default:
		return false
	}
	bind, held := fctx.Allocator().Lookup(key)
	return held && ((bind.NA != nil && bind.NA.Retired) || (bind.PD != nil && bind.PD.Retired))
}

// reply6 injects the engine's Advertise or Reply: from the circuit's
// IPv6 gateway to the client's source address and MAC, ports 547 to 546
// (rfc9915 7.2, 18.3.10). A message that arrived in an LDRA's
// Relay-forward chain is answered through it (ADR 0040 point 9; rfc6221
// 5.2, 6.2; rfc9915 19.3): one Relay-reply per level with the headers
// copied and the Interface-Id echoed, from the group's link-local to the
// datagram's source, UDP 547 to 547, the frame toward the source MAC.
// reply6Leaf is the counter of a DHCPv6 reply by its kind under the
// prefix (the server's own, or a relayed one): an Advertise, or a
// Reply whether bare or inside a Relay-reply.
func reply6Leaf(prefix, name string) string {
	if name == "advertise" {
		return prefix + "advertises"
	}
	return prefix + "replies"
}

func (f *Frontend) reply6(fctx *pipeline.FrameContext, m *dhcpv6.Message, d dhcpv6.Delivery, res dhcpv6.Result, name string) {
	payload := dhcpv6.Datagram(d.ReplySource(m.SrcIP), m.SrcIP, dhcpv6.ServerPort, dhcpv6.ClientPort, res.Reply)
	if m.Relayed() {
		payload = dhcpv6.Datagram(d.GatewayLinkLocal, m.SrcIP, dhcpv6.ServerPort, dhcpv6.ServerPort, dhcpv6.WrapReply(m.Relays, res.Reply))
		name = "relay-reply"
	}
	if err := fctx.Reply(payload, m.SrcMAC.String()); err != nil {
		f.count("inject-failures")
		f.sample.Error("dhcpv6 reply inject failed", "err", err)
		return
	}
	f.count(reply6Leaf("dhcpv6-", name))
	if f.log.Enabled(context.Background(), slog.LevelDebug) {
		attrs := []any{"type", name, "mac", m.SrcMAC.String(), "ac", fctx.Trigger().ACID}
		if res.Binding.NA != nil && res.Binding.NA.Address != nil {
			attrs = append(attrs, "ipv6", res.Binding.NA.Address.String())
		}
		if res.Binding.PD != nil && res.Binding.PD.Prefix != nil {
			attrs = append(attrs, "prefix", res.Binding.PD.Prefix.String())
		}
		f.log.Debug("dhcpv6 reply", attrs...)
	}
}

func armNames(arms []pipeline.Arm) []string {
	var out []string
	for _, a := range arms {
		out = append(out, a.String())
	}
	return out
}

// OnCommitted is the bus handler for a configuration generation
// becoming running: the family sweep. A profile that stopped serving a
// family (its enabled leaf cleared, its container removed, a circuit
// rebound to a profile without it) ends that family's arms on the
// profile's live sessions, and the sessions narrow to what they still
// hold or end with Admin Reset (ADR 0040 point 3; design/dhcpv6-ipoe.md,
// "The frontend"). An IPv6 arm whose container still exists is retired,
// so the client's next Renew is answered with lifetimes 0; one whose
// container is gone is freed outright, nothing being left to answer
// with. Enabling a family changes nothing here: the next Solicit or
// DISCOVER is served.
func (f *Frontend) OnCommitted(bus.Event) {
	if f.core == nil {
		return
	}
	alloc := f.core.Allocator()
	for _, s := range f.core.Sessions(f.AccessProtocol()) {
		d, reason := f.delivery(s.Circuit)
		if reason != "" {
			continue
		}
		bind, held := alloc.Lookup(s.Key)
		// A session a Router Solicitation started that holds nothing
		// on a profile that serves no IPv6: an earlier pass freed its
		// prefix and its ending was refused then (the store, the
		// lock). The pass that freed the prefix found the session by
		// what it held, so nothing found it again and it stayed for
		// good; it is ended at this commit, as a removed circuit's
		// session is at the commit after (pipeline.OnCommitted).
		if s.Context.GetIpoeRs() != nil && !d.IPv6Enabled && (!held || !bind.Held()) {
			f.endRsSession(s.Key)
			continue
		}
		if !held {
			continue
		}
		changed := false
		if bind.Address != nil && !d.IPv4Enabled {
			alloc.ReleaseArm(s.Key, pipeline.ArmIPv4)
			f.count("ipv4-families-ended")
			changed = true
		}
		if !d.IPv6Enabled {
			for _, arm := range []struct {
				l *pipeline.Lease6
				a pipeline.Arm
			}{{bind.NA, pipeline.ArmNA}, {bind.PD, pipeline.ArmPD}} {
				if arm.l == nil || (!arm.l.Bound && arm.l.Retired) {
					continue
				}
				if d.IPv6Configured && arm.l.Bound {
					alloc.RetireArm(s.Key, arm.a)
				} else {
					alloc.ReleaseArm(s.Key, arm.a)
				}
				changed = true
			}
			// The SLAAC prefix is the IPv6 family's too (ADR 0104): the
			// profile no longer advertises it, and no Renew will come
			// to be answered with lifetimes 0, so it is freed outright;
			// the user plane withdraws it as its RA link is deleted.
			if bind.SLAAC != nil {
				alloc.ReleaseArm(s.Key, pipeline.ArmSLAAC)
				changed = true
			}
			if changed && (bind.NA != nil || bind.PD != nil || bind.SLAAC != nil) {
				f.count("ipv6-families-ended")
			}
		}
		if !changed {
			continue
		}
		// A session a Router Solicitation started is held by its link
		// and not by a lease (LinkHeld), so narrowing would keep it
		// with nothing: its prefix gone and no lease beside it, it
		// ends here (ADR 0105 point 4).
		if left, held := alloc.Lookup(s.Key); s.Context.GetIpoeRs() != nil && (!held || !left.Leased()) {
			f.endRsSession(s.Key)
			continue
		}
		ended, err := f.core.Narrow(s.Key, journalv1.TerminateCause_TERMINATE_CAUSE_ADMIN_RESET)
		if err != nil {
			f.sample.Error("family sweep narrow failed", "key", s.Key, "err", err)
			continue
		}
		if f.log.Enabled(context.Background(), slog.LevelDebug) {
			f.log.Debug("family ended by the profile", "key", s.Key, "ac", s.Circuit, "profile", d.Profile, "ipv4", d.IPv4Enabled, "ipv6", d.IPv6Enabled, "session_ended", ended)
		}
	}
}

// endRsSession ends a session a Router Solicitation started whose
// profile no longer serves IPv6 (ADR 0105 point 4). An ending that is
// refused is logged and left for the next commit's sweep.
func (f *Frontend) endRsSession(key string) {
	if err := f.core.Terminate(key, journalv1.TerminateCause_TERMINATE_CAUSE_ADMIN_RESET); err != nil {
		f.sample.Error("family sweep terminate failed", "key", key, "err", err)
	}
}

// gate is the capability gate of ADR 0036 point 6 and ADR 0040 point
// 11: every associated member of the circuit's group must have
// advertised IPoE and, for a relayed admission, the server CPRi (ADR
// 0039 point 2) and, for a DHCPv6 admission, ipv6 forwarding and the
// ND offload (ADR 0041, ADR 0042), because a backup without any of
// them could not take the session over (rule 10). A member that is
// not associated is skipped, logged and counted (the amendments of
// 2026-11-10, SGA-1 to SGA-3): its absence is the fault the group
// absorbs, TR-459 4.5.47.1 establishes on the members that are there,
// and the member gets the session from its full sync when it returns.
// A member associated without the capability refuses by name, a Hello
// that advertises nothing yet included (SGA-5).
func (f *Frontend) gate(fctx *pipeline.FrameContext, acID string, serverCpri, ipv6 bool) bool {
	for _, up := range fctx.Members() {
		caps, ok := fctx.Capabilities(up)
		if !ok {
			f.drop("admitted: member absent")
			f.sample.Log(slog.LevelInfo, "admission with a member absent", "ac", acID, "logical_up", up)
			continue
		}
		if !slices.Contains(caps.GetAccessTechnologies(), upv1.AccessTechnology_ACCESS_TECHNOLOGY_IPOE) {
			f.drop("refused: ipoe not advertised")
			f.sample.Warn("admission refused, user plane does not advertise ipoe", "ac", acID, "logical_up", up)
			return false
		}
		if serverCpri && !caps.GetServerCpri() {
			f.drop("refused: server cpri not advertised")
			f.sample.Warn("admission refused, user plane does not advertise the server cpri", "ac", acID, "logical_up", up)
			return false
		}
		if ipv6 && (!caps.GetIpv6() || !caps.GetNdOffload()) {
			f.drop("refused: ipv6 or nd offload not advertised")
			f.sample.Warn("dhcpv6 admission refused, user plane does not advertise ipv6 forwarding and the nd offload", "ac", acID, "logical_up", up, "ipv6", caps.GetIpv6(), "nd_offload", caps.GetNdOffload())
			return false
		}
	}
	return true
}

// linkLocal reports whether an address is link-local, for the next
// hop the entity carries.
func linkLocal(s string) bool {
	ip := net.ParseIP(s)
	return ip != nil && ip.IsLinkLocalUnicast()
}
