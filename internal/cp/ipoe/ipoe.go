// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package ipoe is the IPoE access-protocol component: v0's
// internal/ipoe carried into the osvbng CP (the admission doc calls these
// "protocol frontends"; the package follows v0's name because
// frontend reads as UI). It classifies DHCPv4 CPRi frames, runs the
// rfc2131 server engine (engine.go) against the pipeline's Address
// stage, renders the circuit's delivery parameters from the running
// tree (delivery.go) and owns the osvbng-ipoe module (module.go).
// Everything subscriber-generic (identity, auth, install, terminate)
// is a call into the pipeline core; the leakage test: nothing here
// changes when PPPoE grows a feature, nothing in the core changes when
// DHCPv6 joins this component.
package ipoe

import (
	"context"
	"log/slog"
	"sync"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv4"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/logging"
)

type Frontend struct {
	log *slog.Logger
	// sample carries the storm-shaped warnings and errors, one line per
	// message per interval (design/cp-performance-and-logging.md
	// logging rule 4).
	sample  *logging.Sampler
	ds      *config.Datastore
	engine  Engine
	engine6 dhcpv6.Server
	now     func() time.Time
	// core is the pipeline, for the family sweep (dhcpv6.go); nil until
	// SetCore, which main calls once the pipeline exists.
	core Core
	// tx is the relay's in-flight transactions in the shard's Redis
	// (design/dhcpv4-relay-and-proxy.md; ADR 0031 point 3); tx6 the
	// DHCPv6 relay's (design/dhcpv6-ipoe.md, "Client to server").
	tx  *txStore
	tx6 *txStore

	// The memory behind ipoe/statistics, ipoe/drops and the profiles'
	// servers/server[address]/state (ADR 0044 point 7, OS-38; design/
	// operational-state.md "The ipoe profile's servers, the frontends'
	// counters, the drops lists"): the closed set counted by the
	// schema's leaf name, the open-ended reasons as drops, the relay's
	// exchanges per server address. Read by the provider in state.go
	// and by nothing on the wire.
	mu      sync.Mutex
	counts  map[string]uint64
	drops   map[string]uint64
	servers map[string]*relayServer
	view    *deliveryView
	// The BFD discriminators in use, each with the subscriber key that
	// holds it (bfd.go; ADR 0109 point 4): nil until the first draw
	// derives it from the core's records. discriminator is the source
	// of a subscriber's value at an attempt (bfd.go keyedDiscriminator
	// outside a test).
	discriminators map[uint32]string
	discriminator  func(key string, attempt uint32) uint32
}

// relayServer is what the relay saw of one upstream server, both
// families alike, keyed by the address as net.IP prints it (DH4-64).
type relayServer struct {
	forwarded, replies, timeouts uint64
	lastReply                    time.Time
}

// New builds the frontend over the datastore it renders deliveries
// from and the shard's Redis, where the relay half keeps a forwarded
// request's transaction until the servers answer (the same Redis and
// shard as the lock; a replica reads the same records).
func New(log *slog.Logger, ds *config.Datastore, redisAddr, shard string) *Frontend {
	return &Frontend{log: log, sample: logging.NewSampler(log), ds: ds, now: time.Now, counts: map[string]uint64{}, drops: map[string]uint64{}, servers: map[string]*relayServer{}, discriminator: keyedDiscriminator(),
		tx: newTxStore(redisAddr, shard, "dhcp4tx"), tx6: newTxStore(redisAddr, shard, "dhcp6tx")}
}

// Close releases the transaction stores' connections.
func (f *Frontend) Close() error {
	err := f.tx.close()
	if err6 := f.tx6.close(); err == nil {
		err = err6
	}
	return err
}

// count increments one leaf of ipoe/statistics/state/counters by its
// schema name; a name the schema does not declare is refused by the
// view at read time and logged (OS-20), which the provider's test
// catches.
func (f *Frontend) count(leaf string) {
	f.mu.Lock()
	f.counts[leaf]++
	f.mu.Unlock()
}

// drop increments one reason of ipoe/drops: a refusal, a dropped
// message, a parse failure. A reason never embeds a profile, circuit
// or server name (the log line carries those), so the list stays the
// code's size.
func (f *Frontend) drop(reason string) {
	f.mu.Lock()
	f.drops[reason]++
	f.mu.Unlock()
}

// relayServer applies one update to a server's counters under the
// lock, creating the entry on first sight.
func (f *Frontend) relayServer(addr string, fn func(*relayServer)) {
	f.mu.Lock()
	s := f.servers[addr]
	if s == nil {
		s = &relayServer{}
		f.servers[addr] = s
	}
	fn(s)
	f.mu.Unlock()
}

// Protocols: both families' protocols belong to the one frontend (ADR
// 0040 point 1).
func (f *Frontend) Protocols() []cpriv1.Protocol {
	return []cpriv1.Protocol{cpriv1.Protocol_PROTOCOL_DHCPV4, cpriv1.Protocol_PROTOCOL_DHCPV6, cpriv1.Protocol_PROTOCOL_ND_RS}
}

// AccessProtocol is the identity this frontend's session-context
// records name (osvbng-ipoe IPOE), by which the core routes Entity and
// Ending (ADR 0032 point 1).
func (f *Frontend) AccessProtocol() string { return "IPOE" }

// ethernetMTU is the maximum data field of an Ethernet frame (rfc894),
// the IPoE subscriber's link: the protocol negotiates no MTU with the
// client, so this is what the core derives the MSS clamp from (ADR 0043
// point 4), never the access port's MTU, which an operator runs above
// 1500 for MPLS or SR in the access network while the CPE's LAN stays
// at 1500. A narrower path is the profile's explicit values.
const ethernetMTU = 1500

// LinkMTU is Ethernet's 1500 for every IPoE session.
func (f *Frontend) LinkMTU(*journalv1.SessionContext) uint32 { return ethernetMTU }

// LinkHeld: an IPoE session is its leases and ends with the last one
// (ADR 0040 point 2), but for one a Router Solicitation started, which
// never had a lease to end it: its subscriber's silence under the user
// plane's probe ends it, or a timeout (ADR 0105 point 4). A DHCP lease
// that joined such a session and left again leaves it as it was.
func (f *Frontend) LinkHeld(sc *journalv1.SessionContext) bool { return sc.GetIpoeRs() != nil }

// Narrowed drops the DHCPv6 evidence of a record whose IPv6 arms are
// gone (a Release on a dual-stack session, the leases' expiry).
func (f *Frontend) Narrowed(sc *journalv1.SessionContext) bool { return dhcpv6.TrimEvidence(sc) }

// Entity is the IpoeSession the core installs for an IPoE session (ADR
// 0032 point 1): the common fields, plus the client's link-local as the
// IPv6 next hop when the session holds an IPv6 member (ADR 0042 point
// 1: the delegated prefix's next hop and the unicast RA's destination),
// read from the DHCPv6 evidence the Solicit's source left. IPoE's
// session state is otherwise its addresses, which the binding carries;
// a renewal rebuilds the same entity.
func (f *Frontend) Entity(sc *journalv1.SessionContext, common pipeline.EntityCommon) *upv1.Entity {
	if a := common.Addressing; a != nil && (a.GetIpv6Address() != "" || a.GetDelegatedPrefix() != "") {
		if ll := sc.GetDhcpv6().GetLinkLocal(); linkLocal(ll) {
			a.Ipv6NextHop = ll
		}
	}
	// The session's SLAAC prefix is advertised to the subscriber alone
	// with the profile's lifetimes (ADR 0104, slaac.go); a profile that
	// has stopped serving IPv6 advertises none, and the commit's sweep
	// frees the prefix (OnCommitted).
	var slaac *upv1.Ipv6RaPrefix
	var probe *upv1.NeighborProbe
	if prefix := common.Addressing.GetSlaacPrefix(); prefix != "" {
		if d, reason := f.delivery(common.Circuit); reason == "" {
			slaac = slaacRA(d, prefix)
			// A session a Router Solicitation started (ADR 0105, rs.go)
			// has no lease to end it: the user plane probes the
			// subscriber's link-local, the solicitation's source, which
			// is also where the prefix is routed while no DHCPv6
			// exchange has named a next hop.
			if rs := sc.GetIpoeRs(); rs != nil && slaac != nil && linkLocal(rs.GetLinkLocal()) {
				if common.Addressing.GetIpv6NextHop() == "" {
					common.Addressing.Ipv6NextHop = rs.GetLinkLocal()
				}
				probe = &upv1.NeighborProbe{IntervalSeconds: d.ProbeInterval, MaxMissed: d.ProbeRetries}
			}
		}
	}
	return &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id:            common.ID,
		AcId:          common.Circuit,
		ClientMac:     common.ClientMAC,
		Addressing:    common.Addressing,
		Services:      common.Services,
		SrgId:         common.SrgID,
		Slaac:         slaac,
		NeighborProbe: probe,
		InnerVlan:     common.InnerVlan,
		// The session's BFD session, when BFD is enabled for it and the
		// frontend's rule allows one (bfd.go, ADR 0109).
		Bfd: f.bfdEntity(sc, common),
	}}}
}

// Ending sends nothing (ADR 0032 point 2): DHCP has no wire-level
// goodbye a server sends; a client whose lease the server ended
// learns it at its next renewal, which is NAKed (rfc2131 4.3.2) or
// answered with lifetimes 0 (rfc9915 18.3.4). The ending is counted;
// its cause is the session's accounting block and the routine's log
// line. The session's BFD discriminator is free again (bfd.go); the
// user plane tells a listening gateway AdminDown as it deletes the
// session (ADR 0109 point 6), which needs nothing from here.
func (f *Frontend) Ending(sc *journalv1.SessionContext, _ journalv1.TerminateCause) {
	f.count("sessions-ended")
	f.releaseDiscriminator(sc.GetIpoeBfd().GetLocalDiscriminator(), sc.GetSubscriberKey())
}

// HandleFrame dispatches one punted frame by its protocol: DHCPv6 to
// the IPv6 half (dhcpv6.go), a server's reply redirected from the core
// side to the relay half, DHCPv4 to the rfc2131 engine under the
// subscriber key's serialization, then acts on the outcome: an ACK
// installs the session (stage 6, delayed timing), a release or a
// decline narrows or ends it (stage 8), every reply goes back through
// the circuit it arrived on.
func (f *Frontend) HandleFrame(fctx *pipeline.FrameContext) {
	if fctx.Trigger().Protocol == cpriv1.Protocol_PROTOCOL_ND_RS {
		f.handleRS(fctx)
		return
	}
	if fctx.Trigger().Protocol == cpriv1.Protocol_PROTOCOL_DHCPV6 {
		if fctx.Trigger().Circuit.GetCoreInterface() != "" {
			// A server's Relay-reply redirected from the core side
			// (ADR 0040 point 11): the relay half (relay6.go).
			f.upstream6(fctx)
			return
		}
		f.handleDhcpv6(fctx)
		return
	}
	// A frame redirected from the core side is a server's reply to a
	// relayed request (contract v0.4, ADR 0039 point 2): the relay half.
	if fctx.Trigger().Circuit.GetCoreInterface() != "" {
		f.upstream(fctx)
		return
	}
	m, err := dhcpv4.Parse(fctx.Payload())
	if err != nil {
		f.drop("unparseable")
		f.sample.Warn("dhcpv4 punt not parseable", "err", err)
		return
	}
	acID := fctx.Trigger().ACID
	d, reason := f.delivery(acID)
	if reason != "" {
		// Rule 8a: a circuit the configuration does not fully describe
		// refuses every admission, counted, never a default.
		f.drop("refused: " + reason)
		f.sample.Warn("dhcpv4 admission refused", "ac", acID, "mac", m.ClientMAC.String(), "reason", reason)
		return
	}
	// The family drop (ADR 0040 point 3): a profile whose ipv4 is not
	// enabled serves no DHCPv4; the message is dropped and counted.
	if !d.IPv4Enabled {
		f.drop("refused: profile serves no ipv4")
		if f.log.Enabled(context.Background(), slog.LevelDebug) {
			f.log.Debug("dhcpv4 message dropped, profile serves no ipv4", "ac", acID, "mac", m.ClientMAC.String(), "type", m.Type, "profile", d.Profile)
		}
		return
	}
	if reason := d.familyRefusal(false); reason != "" {
		f.drop("refused: " + reason)
		f.sample.Warn("dhcpv4 admission refused", "ac", acID, "mac", m.ClientMAC.String(), "reason", reason)
		return
	}
	// The mode seam (ADR 0039 point 4, DH4-22, DH4-61): a profile that
	// relays or proxies hands the message to the relay half; nothing
	// below changes for it.
	if d.relaying() {
		f.relay(fctx, m, d)
		return
	}
	// The subscriber key is the circuit plus the client MAC for both
	// families (ADR 0040 point 2, TR-459 6.8.1.5); the DHCPv4 client
	// identity (option 61 else chaddr, rfc2131 4.2) names the lease arm
	// on the record, never the session.
	mac := m.ClientMAC.String()
	key := fctx.Identify(mac)
	err = fctx.Serialize(key, func() {
		// Stage 2b (ADR 0065 point 3): the session's group, before the
		// OFFER, whose gateway and server are that group's.
		if !f.place(fctx, key) {
			return
		}
		// Stage 3 before any address is offered or bound (a DISCOVER
		// admits, an ACK commits): the DISCOVER and the REQUEST that
		// binds are admitted, once per establishment (the core reuses
		// the attempt's answer); a key whose session is installed (a
		// renewal, an INIT-REBOOT after a restart, the IPv4 family
		// joining an IPv6 session) is not re-admitted and takes the
		// decisions the context captured, because a session is never
		// re-read against its profiles once admitted
		// (design/subscriber-management.md: a disabled user keeps its
		// session until the operator clears it).
		req := pipeline.AddressRequest{Key: key, Circuit: acID, ClientIdentity: m.ClientIdentity(), SubscriberProfile: fctx.Trigger().SubscriberProfile}
		adm := &pipeline.Admission{SubscriberKey: key, ClientMAC: mac, Circuit: acID}
		installed := fctx.Installed(key)
		_, held4 := lookup4(fctx.Allocator(), key)
		// A DISCOVER is the family's establishment: admitted, a rebooted
		// client re-authenticating as before, unless the session is
		// installed without an IPv4 arm, when the family is joining and
		// AAA already ran for the session (ADR 0040 point 2). A REQUEST
		// admits whenever nothing is installed, a bound lease included:
		// that is the retransmission after an install the core refused
		// (a NAT pool with no block for the subscriber, tests/41), and
		// it runs the admission again rather than committing the
		// subscriber profile's defaults with no AAA behind them, which
		// a bound lease alone once did (the relay path's rule, relay.go).
		admitted := (m.Type == dhcpv4.TypeDiscover && !(installed && !held4)) ||
			(m.Type == dhcpv4.TypeRequest && !installed)
		switch {
		case admitted:
			// The capability gate (ADR 0036 point 6), as the pppoe
			// frontend's at the PADI (ADR 0032 point 5): every member
			// of the circuit's group must have advertised IPoE, which
			// is the user plane saying it forwards and counts such a
			// session; a member without it refuses the admission by
			// name rather than installing a session nothing forwards.
			if !f.gate(fctx, acID, false, false) {
				return
			}
			ev := m.Evidence()
			// DHCP carries no credential: the Credentials arm stays empty
			// and the policy's provider decides on the identity alone.
			adm, err = fctx.Admit(key, mac, onSessionsLine(fctx, key, pipeline.Evidence{CircuitID: ev.AgentCircuitID, RemoteID: ev.AgentRemoteID, Hostname: ev.Hostname}), pipeline.Credentials{})
			if err != nil {
				f.drop("refused: authenticate")
				f.sample.Warn("dhcpv4 admission refused", "ac", acID, "key", key, "err", err)
				return
			}
		case installed:
			if a, ok := fctx.Admitted(key); ok {
				adm = a
			}
		}
		req.Address, req.Pool, req.Netmask, req.DNS = adm.IPv4Address, adm.IPv4Pool, adm.IPv4Netmask, adm.DNS
		res := f.engine.Handle(f.now(), req, m, d, fctx.Allocator())
		if res.Dropped82 {
			f.drop("relay agent information dropped")
		}
		switch res.Event {
		case EventDrop:
			f.drop("dropped")
			if f.log.Enabled(context.Background(), slog.LevelDebug) {
				f.log.Debug("dhcpv4 message dropped", "ac", acID, "key", key, "type", m.Type, "reason", res.Reason)
			}
		case EventOffer:
			f.reply(fctx, m, dhcpv4.TypeOffer, res)
		case EventAck:
			// The ipoe module's arm of the session context: the
			// IPOE identity and the dhcpv4 evidence block (osvbng-ipoe,
			// journal Dhcpv4Evidence), what the client said and what
			// the relay added (rfc2131 4.2, rfc2132 9.14, 3.14, 9.13,
			// rfc3046 3.1, 3.2).
			ev := m.Evidence()
			// The request the lease is bound or renewed on, kept
			// whole (ADR 0128): every ACK replaces it.
			request, cut := pipeline.KeptRequest(m.RawOptions())
			if cut {
				f.count("request-truncated")
			}
			var drew uint32
			fill := func(sc *journalv1.SessionContext) {
				sc.AccessProtocol = "IPOE"
				sc.Evidence = &journalv1.SessionContext_Dhcpv4{Dhcpv4: &journalv1.Dhcpv4Evidence{
					Profile:          d.Profile,
					ClientIdentifier: ev.ClientIdentifier,
					Hostname:         ev.Hostname,
					VendorClass:      ev.VendorClass,
					AgentCircuitId:   ev.AgentCircuitID,
					AgentRemoteId:    ev.AgentRemoteID,
					Request:          request,
				}}
				// The gateway this ACK names as the router is where the
				// subscriber sends BFD (bfd.go).
				drew = f.bfdIdentity(sc, res.Gateway)
			}
			if err := fctx.Commit(adm, f.slaacArm(fctx, key, acID, adm, d, res.Binding), fill); err != nil {
				f.bfdUnclaim(fctx, key, drew)
				// Nothing is announced that the journal does not hold
				// (RS-2): the lease is bound but the session is not,
				// so the client retransmits its REQUEST and is
				// admitted again.
				f.count("install-failures")
				f.sample.Error("session install failed", "key", key, "err", err)
				return
			}
			f.reply(fctx, m, dhcpv4.TypeAck, res)
		case EventNak:
			if f.log.Enabled(context.Background(), slog.LevelDebug) {
				f.log.Debug("dhcp nak", "ac", acID, "key", key, "reason", res.Reason)
			}
			f.reply(fctx, m, dhcpv4.TypeNak, res)
		case EventRelease:
			f.count("dhcpv4-releases")
			if f.log.Enabled(context.Background(), slog.LevelDebug) {
				f.log.Debug("dhcp release", "ac", acID, "key", key, "reason", res.Reason)
			}
			// A RELEASE is the client's own request (rfc2866 5.10 User
			// Request, ADR 0032 point 3); the IPv4 arm is gone and the
			// session keeps its IPv6 arms or ends (ADR 0040 point 2).
			if _, err := fctx.Reinstall(key, journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST); err != nil {
				f.sample.Error("release narrow failed", "key", key, "err", err)
			}
		case EventDecline:
			// Loud on purpose: a decline means something else answers
			// that address on the circuit (rfc2131 4.3.3 SHOULD notify
			// the administrator).
			f.count("dhcpv4-declines")
			f.sample.Error("address declined by subscriber, withheld", "ac", acID, "key", key, "reason", res.Reason)
			// A DECLINE is the client reporting the address unusable
			// (rfc2866 5.10 User Error, research/radius.md's map).
			if _, err := fctx.Reinstall(key, journalv1.TerminateCause_TERMINATE_CAUSE_USER_ERROR); err != nil {
				f.sample.Error("decline narrow failed", "key", key, "err", err)
			}
		case EventInform:
			f.reply(fctx, m, dhcpv4.TypeAck, res)
		}
		// An attempt admitted on this frame that ended with neither an
		// offer to wait for nor a session is over: its record goes
		// (the endings above ended it already; this is idempotent).
		if admitted && res.Event != EventOffer && res.Event != EventAck {
			fctx.Abandon(key)
		}
	})
	if err != nil {
		// The shard's lock refused the key (held elsewhere too long,
		// Redis away): nothing ran, the client retransmits (ADR 0016's
		// stance: no admissions and no endings without Redis, forwarding
		// unaffected).
		f.drop("refused: lock")
		f.sample.Warn("dhcpv4 frame refused", "ac", acID, "key", key, "err", err)
	}
}

// reply injects the engine's reply. The UP frames it toward the
// client's MAC, or toward the relay agent that forwarded the request
// when giaddr is set (rfc2131 4.1): the frame's own source.
func (f *Frontend) reply(fctx *pipeline.FrameContext, m *dhcpv4.Message, msgType uint8, res Result) {
	dst := m.ClientMAC
	if m.GatewayIP != nil {
		dst = m.SourceMAC
	}
	if err := fctx.Reply(res.Reply, dst.String()); err != nil {
		f.count("inject-failures")
		f.sample.Error("dhcp reply inject failed", "err", err)
		return
	}
	f.count("dhcpv4-" + replyLeaf[msgType])
	if f.log.Enabled(context.Background(), slog.LevelDebug) {
		f.log.Debug("dhcp reply", "type", msgType, "mac", m.ClientMAC.String(),
			"ip", res.Binding.Address.String(), "ac", fctx.Trigger().ACID)
	}
}

// replyLeaf is the counter suffix of each reply type: the server's
// own under dhcpv4-, a relayed one under dhcpv4-relayed-.
var replyLeaf = map[uint8]string{dhcpv4.TypeOffer: "offers", dhcpv4.TypeAck: "acks", dhcpv4.TypeNak: "naks"}
