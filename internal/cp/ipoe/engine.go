// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"math/rand/v2"
	"net"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/dhcpv4"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// Delivery is what the DHCPv4 server tells a client on one circuit
// beyond its address: rendered by the frontend from the running tree
// (the circuit's ipoe profile and its unnumbered interface) or, later,
// from an AAA reply: the engine's parameter policy (DH4-26). The
// address, its subnet and its DNS servers are the allocation's, since
// the pool is the Address stage's choice (design/subscriber-management
// .md, precedence). Nothing in it names a UP; every member of a group
// renders the same Delivery for the same circuit (DH4-29).
type Delivery struct {
	// Profile is the ipoe profile's name, captured on the session
	// context's dhcpv4 block.
	Profile string
	// Local is the unnumbered interface's addresses with their
	// prefixes: the gateway, server identifier and reply source for a
	// lease is the one inside the lease's pool prefix (rfc2131 4.1;
	// DH4-12), and under CONNECTED_SUBNET they are the local subnets an
	// INIT-REBOOT is tested against (4.3.2).
	Local []*net.IPNet
	// Unnumbered selects the UNNUMBERED_PTP model: a /32 and the default
	// route by classless static route (rfc3442), the router option
	// beside it (DH4-23); the first local address serves every lease.
	Unnumbered bool
	DomainName string
	// Seconds. Renewal and Rebinding zero mean the rfc2131 4.4.5
	// fractions.
	LeaseTime, RenewalTime, RebindingTime uint32
	OfferTimeout, DeclineHold, LeaseGrace time.Duration

	// The relay half (ADR 0039, design/dhcpv4-relay-and-proxy.md):
	// the profile's mode and, under RELAY and PROXY, the servers the
	// request fans out to, the hops threshold (rfc1542 4.1.1), the
	// transaction record's life, our own option 82 formats (rfc3046
	// 2.1) and the proxy's client lease (DH4-57).
	Mode               string
	Servers            []net.IP
	MaxHops            uint8
	TransactionTimeout time.Duration
	CircuitIDFormat    string
	RemoteIDFormat     string
	ClientLease        uint32
	// The circuit's own: rfc3046 2.1's trust (DH4-42), the port's role
	// name for the formats, and the network instance of its unnumbered
	// interface, the one the forward is routed in ("" is the default
	// instance, the entity's vrf_id convention).
	Untrusted       bool
	Port            string
	NetworkInstance string

	// The families (ADR 0040 point 3): which the profile serves now,
	// whether the ipv6 container exists at all (its leaves are rendered
	// for a retired arm's lifetimes-0 answer even when disabled), the
	// unnumbered interface's IPv6 addresses and the DHCPv6 engine's
	// Delivery with the first of them as its gateway.
	IPv4Enabled    bool
	IPv6Enabled    bool
	IPv6Configured bool
	Interface      string
	Local6         []net.IP
	V6             dhcpv6.Delivery
	// The neighbour probe of a session a Router Solicitation started
	// (ADR 0105 point 4): the interval in seconds and the misses in a
	// row that end it.
	ProbeInterval uint32
	ProbeRetries  uint32
}

// familyRefusal is why a frame of one family cannot be served on the
// circuit although the profile enables it: the unnumbered interface
// has no address of that family, so there is no gateway and no reply
// source (rule 8a: refused by name, never a default). "" when served.
func (d Delivery) familyRefusal(ipv6 bool) string {
	if ipv6 && d.V6.Gateway == nil {
		return "unnumbered interface " + d.Interface + " has no ipv6-address"
	}
	if !ipv6 && len(d.Local) == 0 {
		return "unnumbered interface " + d.Interface + " has no ipv4-address"
	}
	return ""
}

// relaying reports whether the circuit's clients are relayed or
// proxied rather than served (ADR 0039 point 4).
func (d Delivery) relaying() bool { return d.Mode == ModeRelay || d.Mode == ModeProxy }

// relayGateway is giaddr for a request relayed from the circuit: the
// first address of its unnumbered interface, one address used
// consistently for every message of every client on the circuit
// (rfc1542 4.1.1, DH4-33), the group's gateway on every member
// (DH4-29) and the proxy's server identifier (DH4-56).
func (d Delivery) relayGateway() net.IP { return d.Local[0].IP }

// gateway is the server identifier for a lease in the given pool
// prefix: under CONNECTED_SUBNET the client ARPs it, so it is the
// local address inside that prefix; under UNNUMBERED_PTP the client
// routes to it over a /32, so the first local address serves. Nil
// when the interface has no address the client could reach.
func (d Delivery) gateway(network *net.IPNet) net.IP {
	for _, l := range d.Local {
		if d.Unnumbered || network.Contains(l.IP) {
			return l.IP
		}
	}
	return nil
}

// ownGateway is the router a relayed server named for a client when it
// is one of the circuit's interface addresses, nil when it is another
// router's or absent: the only address a user plane can answer BFD
// from is one the BNG holds (ADR 0109 point 8).
func (d Delivery) ownGateway(router net.IP) net.IP {
	for _, l := range d.Local {
		if l.IP.Equal(router) {
			return l.IP
		}
	}
	return nil
}

// anyGateway is the server identifier for a reply to a client we hold
// no lease for (a NAK): the local address whose subnet holds the
// client's address, else the first.
func (d Delivery) anyGateway(ip net.IP) net.IP {
	for _, l := range d.Local {
		if subnet(l).Contains(ip) {
			return l.IP
		}
	}
	return d.Local[0].IP
}

// isOurs: the server identifier a client named is one of this
// circuit's local addresses.
func (d Delivery) isOurs(serverID net.IP) bool {
	for _, l := range d.Local {
		if l.IP.Equal(serverID) {
			return true
		}
	}
	return false
}

// wrongNetwork is rfc2131 4.3.2's INIT-REBOOT test: the requested
// address against the local subnet mask. Under UNNUMBERED_PTP there
// is no local subnet (the client's /32 is routed), so the test does
// not apply and the client's record alone decides.
func (d Delivery) wrongNetwork(ip net.IP) bool {
	if d.Unnumbered {
		return false
	}
	for _, l := range d.Local {
		if subnet(l).Contains(ip) {
			return false
		}
	}
	return true
}

func subnet(l *net.IPNet) *net.IPNet {
	return &net.IPNet{IP: l.IP.Mask(l.Mask), Mask: l.Mask}
}

// Event is what the engine did, for the frontend to act on: install a
// session on an ACK, end one on a release or a decline, count a drop.
type Event int

const (
	EventDrop    Event = iota // no reply; Reason says why
	EventOffer                // OFFER sent, address reserved
	EventAck                  // ACK sent, binding bound: install the session
	EventNak                  // NAK sent; Reason says why
	EventRelease              // binding freed, no reply: end the session
	EventDecline              // address withheld, no reply: end the session, warn
	EventInform               // ACK without a lease sent to a held client
)

// Result is one message's outcome.
type Result struct {
	Event     Event
	Reason    string
	Reply     []byte
	Binding   pipeline.Binding
	Dropped82 bool
	// Gateway is the address an ACK with a lease named as the client's
	// router and server identifier (serve), which is where the
	// subscriber sends BFD (ADR 0109 point 8; bfd.go). Nil otherwise.
	Gateway net.IP
}

// Engine is the DHCPv4 server's decision per message type and client
// state (rfc2131 4.3), against the Address stage's bindings and one
// circuit's Delivery. It holds no state of its own: the binding store
// is the server's "binding for that client", the frontend owns the
// session. Fuzz is the random source for T1 and T2 (4.4.5 SHOULD);
// nil is the default source, tests pin it.
type Engine struct {
	Fuzz func(n int64) int64
}

// Handle answers one client message. req names the subscriber key the
// Identify stage built and, on a DISCOVER, what the Authenticate stage
// decided for the Address stage; now is the server's clock.
func (e *Engine) Handle(now time.Time, req pipeline.AddressRequest, m *dhcpv4.Message, d Delivery, b pipeline.Allocator) Result {
	switch m.Type {
	case dhcpv4.TypeDiscover:
		return e.discover(now, req, m, d, b)
	case dhcpv4.TypeRequest:
		return e.request(now, req.Key, m, d, b)
	case dhcpv4.TypeDecline:
		// 4.3.3: the client found the address in use; mark it not
		// available (DH4-13). Table 5: the address is in option 50.
		if m.RequestedIP == nil {
			return Result{Reason: "decline without a requested address"}
		}
		// The address a client declines is the one it was given (4.4.1:
		// it declines after its own probe of the address in the ACK), and
		// the message names the server that gave it (Table 5). One that
		// names another address or another server's is not about a lease
		// of ours: acting on it would let one client withhold every free
		// address of a pool, a DECLINE at a time (#1048). A DECLINE that
		// names no server is judged by its address alone, as a RELEASE is.
		bind, held := lookup4(b, req.Key)
		if !held || !m.RequestedIP.Equal(bind.Address) {
			return Result{Reason: "decline of an address that is not the client's"}
		}
		if m.ServerID != nil && !d.isOurs(m.ServerID) {
			return Result{Reason: "decline names server " + m.ServerID.String()}
		}
		b.Decline(req.Key, m.RequestedIP, now.Add(d.DeclineHold))
		return Result{Event: EventDecline, Reason: "address " + m.RequestedIP.String() + " declined"}
	case dhcpv4.TypeRelease:
		return e.release(req.Key, m, d, b)
	default:
		return e.inform(req.Key, m, d, b)
	}
}

// serve resolves what a reply with an address needs of the lease: its
// pool's prefix and the gateway inside it. A lease whose pool the
// operator removed, or whose prefix the circuit's interface has no
// address in, cannot be served and the message is dropped with the
// reason; the lease holds until its own instants end it.
func serve(bind pipeline.Binding, d Delivery) (net.IP, string) {
	if bind.Network == nil {
		return nil, "pool " + bind.Pool + " of the lease is not configured"
	}
	gw := d.gateway(bind.Network)
	if gw == nil {
		return nil, "unnumbered interface has no ipv4-address in " + bind.Network.String()
	}
	return gw, ""
}

// discover: 4.3.1. The allocator applies the address selection order;
// the lease is the binding's remaining time when the client already
// holds an address and asked for none, else the profile's (DH4-4: a
// requested lease is answered with the profile's, which is "select
// another lease" and the operator's policy, research note).
func (e *Engine) discover(now time.Time, req pipeline.AddressRequest, m *dhcpv4.Message, d Delivery, b pipeline.Allocator) Result {
	bind, err := b.Offer(req, m.RequestedIP, now.Add(d.OfferTimeout))
	if err != nil {
		return Result{Reason: "no address: " + err.Error()}
	}
	gw, reason := serve(bind, d)
	if reason != "" {
		return Result{Reason: reason, Binding: bind}
	}
	lease := d.LeaseTime
	if bind.Bound && m.LeaseTime == 0 && !bind.ExpiresAt.IsZero() {
		if rem := bind.ExpiresAt.Sub(now); rem > time.Second {
			lease = uint32(rem / time.Second)
		}
	}
	t1, t2 := e.timers(lease, d)
	reply, dropped := dhcpv4.Build(m, dhcpv4.Reply{
		Type:       dhcpv4.TypeOffer,
		YourIP:     bind.Address,
		ServerID:   gw,
		Options:    parameters(m, d, bind, gw, lease, t1, t2, true),
		RelayAgent: m.RelayAgent,
	})
	return Result{Event: EventOffer, Reply: reply, Binding: bind, Dropped82: dropped}
}

// request: 4.3.2, by the fields the client set (Table 4).
func (e *Engine) request(now time.Time, key string, m *dhcpv4.Message, d Delivery, b pipeline.Allocator) Result {
	bind, held := lookup4(b, key)
	switch {
	case m.ServerID != nil:
		// SELECTING. Another server's: the client declined our offer;
		// the reservation goes back at once and we stay silent (DH4-7).
		if !d.isOurs(m.ServerID) {
			b.ReleaseArm(key, pipeline.ArmIPv4)
			return Result{Event: EventRelease, Reason: "selected server " + m.ServerID.String()}
		}
		// Ours: the requested address MUST be the offered yiaddr.
		if !held || m.RequestedIP == nil || !m.RequestedIP.Equal(bind.Address) {
			return e.nak(m, d, m.ServerID, "requested address is not the one offered")
		}
	case m.RequestedIP != nil:
		// INIT-REBOOT: wrong network is a NAK whoever the client is;
		// on the right network, no record MUST stay silent, a wrong
		// notion of the address is a NAK (DH4-8).
		if d.wrongNetwork(m.RequestedIP) {
			return e.nak(m, d, d.anyGateway(m.RequestedIP), "requested address is on the wrong network")
		}
		if !held {
			return Result{Reason: "init-reboot from a client with no record"}
		}
		if !m.RequestedIP.Equal(bind.Address) {
			return e.nak(m, d, d.anyGateway(m.RequestedIP), "requested address is not the client's")
		}
	case m.ClientIP != nil:
		// RENEWING (unicast) or REBINDING (broadcast): ciaddr is the
		// client's address; a client we do not hold is NAKed back to
		// INIT rather than left on an address nobody routes (DH4-9).
		if !held || !m.ClientIP.Equal(bind.Address) {
			return e.nak(m, d, d.anyGateway(m.ClientIP), "no lease for "+m.ClientIP.String())
		}
	default:
		return Result{Reason: "request names no server, address or ciaddr"}
	}
	gw, reason := serve(bind, d)
	if reason != "" {
		return Result{Reason: reason, Binding: bind}
	}
	// Extension per policy (4.3.2): a full lease from now; T1 and T2
	// follow the lease (4.4.5, DH4-16).
	lease := d.LeaseTime
	t1, t2 := e.timers(lease, d)
	expires := now.Add(time.Duration(lease) * time.Second)
	bound, err := b.Bind(key, expires, expires.Add(d.LeaseGrace),
		now.Add(time.Duration(t1)*time.Second), now.Add(time.Duration(t2)*time.Second))
	if err != nil {
		// The record could not be written, so nothing is announced
		// (RS-2): the client retries and the reason is counted.
		return Result{Reason: "bind: " + err.Error()}
	}
	reply, dropped := dhcpv4.Build(m, dhcpv4.Reply{
		Type:       dhcpv4.TypeAck,
		YourIP:     bound.Address,
		ClientIP:   m.ClientIP,
		ServerID:   gw,
		Options:    parameters(m, d, bound, gw, lease, t1, t2, true),
		RelayAgent: m.RelayAgent,
	})
	return Result{Event: EventAck, Reply: reply, Binding: bound, Dropped82: dropped, Gateway: gw}
}

// nak carries the message type, the server identifier, the reason as
// the message option (rfc2132 9.9) and the echoed relay agent
// information: nothing of a lease (4.3.1 Table 3, DH4-5).
func (e *Engine) nak(m *dhcpv4.Message, d Delivery, serverID net.IP, reason string) Result {
	reply, dropped := dhcpv4.Build(m, dhcpv4.Reply{
		Type:       dhcpv4.TypeNak,
		ServerID:   serverID,
		Options:    []dhcpv4.Option{{Code: dhcpv4.OptMessage, Data: []byte(reason)}},
		RelayAgent: m.RelayAgent,
	})
	return Result{Event: EventNak, Reason: reason, Reply: reply, Dropped82: dropped}
}

// release: 4.3.4, no reply. The client identifies the lease by ciaddr
// and names the server (Table 5); a release for an address or a server
// that is not ours is someone else's and is ignored, which is also
// v0's spoof check.
func (e *Engine) release(key string, m *dhcpv4.Message, d Delivery, b pipeline.Allocator) Result {
	bind, held := lookup4(b, key)
	if !held {
		return Result{Reason: "release from a client with no binding"}
	}
	if m.ClientIP == nil || !m.ClientIP.Equal(bind.Address) {
		return Result{Reason: "release ciaddr is not the client's address"}
	}
	if m.ServerID != nil && !d.isOurs(m.ServerID) {
		return Result{Reason: "release names server " + m.ServerID.String()}
	}
	// The IPv4 arm alone: a dual-stack session keeps its IPv6 arms and
	// narrows (ADR 0040 point 2).
	b.ReleaseArm(key, pipeline.ArmIPv4)
	return Result{Event: EventRelease, Reason: "released", Binding: bind}
}

// lookup4 is the key's binding as the DHCPv4 engine sees it: held only
// when the IPv4 arm exists, since a key that holds IPv6 arms alone has
// no DHCPv4 binding (rfc2131 4.3.2's "no record of this client").
func lookup4(b pipeline.Allocator, key string) (pipeline.Binding, bool) {
	bind, held := b.Lookup(key)
	return bind, held && bind.Address != nil
}

// inform: 4.3.5, an ACK to ciaddr with the parameters, no lease and no
// yiaddr, for a client whose ciaddr is a session we hold (the research
// note's choice); silence otherwise.
func (e *Engine) inform(key string, m *dhcpv4.Message, d Delivery, b pipeline.Allocator) Result {
	bind, held := lookup4(b, key)
	if !held || !bind.Bound || m.ClientIP == nil || !m.ClientIP.Equal(bind.Address) {
		return Result{Reason: "inform from a client we do not hold"}
	}
	gw, reason := serve(bind, d)
	if reason != "" {
		return Result{Reason: reason, Binding: bind}
	}
	reply, dropped := dhcpv4.Build(m, dhcpv4.Reply{
		Type:       dhcpv4.TypeAck,
		ClientIP:   m.ClientIP,
		ServerID:   gw,
		Options:    parameters(m, d, bind, gw, 0, 0, 0, false),
		RelayAgent: m.RelayAgent,
	})
	return Result{Event: EventInform, Reply: reply, Binding: bind, Dropped82: dropped}
}

// timers: T1 and T2 in seconds for a lease (4.4.5): the profile's
// values when set and inside the lease, else 0.5 and 0.875 of the
// lease with two percent fuzz (the research note's choice), always
// T1 before T2 before expiry.
func (e *Engine) timers(lease uint32, d Delivery) (uint32, uint32) {
	t1, t2 := d.RenewalTime, d.RebindingTime
	if t1 == 0 || t1 >= lease {
		t1 = e.fuzz(lease / 2)
	}
	if t2 == 0 || t2 >= lease || t2 <= t1 {
		t2 = e.fuzz(uint32(uint64(lease) * 7 / 8))
	}
	// The fuzzed fractions never reach the lease (0.875 plus 0.02),
	// but on a lease of a few seconds they meet each other.
	if t1 >= t2 && t2 > 0 {
		t1 = t2 - 1
	}
	return t1, t2
}

func (e *Engine) fuzz(v uint32) uint32 {
	span := int64(v) / 50
	if span == 0 {
		return v
	}
	src := e.Fuzz
	if src == nil {
		src = rand.Int64N
	}
	return uint32(int64(v) + src(2*span+1) - span)
}

// parameters renders the options after message type and server
// identifier (4.3.1): with an address, the lease, T1, T2 and the
// subnet mask first (rfc2132 3.3: the mask precedes the router); then
// the parameters the client listed in option 55, in its order, each
// once, from configuration only (DH4-6), or the whole configured set
// when it listed none. The mask, broadcast address and DNS servers
// are the lease's pool's; the router is the gateway. Under
// UNNUMBERED_PTP the default route is option 121; the router option
// goes beside it unless the client asked for 121, when rfc3442 says
// the router option SHOULD NOT be sent (DH4-23). An INFORM's ACK
// carries no lease (4.3.5).
func parameters(m *dhcpv4.Message, d Delivery, bind pipeline.Binding, gw net.IP, lease, t1, t2 uint32, withAddress bool) []dhcpv4.Option {
	mask := net.IP(bind.Network.Mask).To4()
	if d.Unnumbered {
		mask = net.IPv4bcast.To4()
	}
	available := map[byte][]byte{
		dhcpv4.OptSubnetMask: mask,
		dhcpv4.OptRouter:     gw.To4(),
	}
	if len(bind.DNS) > 0 {
		available[dhcpv4.OptDNS] = dhcpv4.IPs(bind.DNS)
	}
	if d.DomainName != "" {
		available[dhcpv4.OptDomainName] = []byte(d.DomainName)
	}
	if d.Unnumbered {
		available[dhcpv4.OptClasslessRoute] = dhcpv4.ClasslessRoute(&net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}, gw)
	} else {
		bcast := make(net.IP, 4)
		for i := range bcast {
			bcast[i] = bind.Network.IP.To4()[i] | ^bind.Network.Mask[i]
		}
		available[dhcpv4.OptBroadcast] = bcast
	}

	var opts []dhcpv4.Option
	sent := map[byte]bool{}
	emit := func(code byte) {
		if data, ok := available[code]; ok && !sent[code] {
			opts = append(opts, dhcpv4.Option{Code: code, Data: data})
			sent[code] = true
		}
	}
	if withAddress {
		opts = append(opts,
			dhcpv4.Option{Code: dhcpv4.OptLeaseTime, Data: dhcpv4.U32(lease)},
			dhcpv4.Option{Code: dhcpv4.OptRenewalT1, Data: dhcpv4.U32(t1)},
			dhcpv4.Option{Code: dhcpv4.OptRebindingT2, Data: dhcpv4.U32(t2)})
		emit(dhcpv4.OptSubnetMask)
	}
	requested := m.ParamRequest
	if len(requested) == 0 {
		requested = []byte{dhcpv4.OptSubnetMask, dhcpv4.OptRouter, dhcpv4.OptDNS, dhcpv4.OptDomainName, dhcpv4.OptBroadcast, dhcpv4.OptClasslessRoute}
	} else if d.Unnumbered {
		for _, code := range requested {
			if code == dhcpv4.OptClasslessRoute {
				sent[dhcpv4.OptRouter] = true
			}
		}
	}
	for _, code := range requested {
		emit(code)
	}
	return opts
}
