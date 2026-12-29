// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package dhcpv6

import (
	"bytes"
	"fmt"
	"net"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// Delivery is what the DHCPv6 server tells a client on one circuit
// beyond its addresses: rendered by the frontend from the running tree
// (the ipoe profile's ipv6 container and the circuit's unnumbered
// interface). The addresses and prefixes are the Address stage's. Nothing
// in it names a UP; every member of a group renders the same Delivery
// for the same circuit (rule 10).
type Delivery struct {
	// ServerDUID is the DUID-EN of ADR 0040 point 4, the Server
	// Identifier of every Advertise and Reply (21.3) and what a
	// Request, Renew, Release or Decline must name (16.4 to 16.9).
	ServerDUID []byte
	// Gateway is the reply's IPv6 source: the circuit's unnumbered
	// interface's address (DH4-12's twin).
	Gateway net.IP
	// Seconds (21.6, 21.22). RenewalTime and RebindingTime zero mean
	// the 21.4 fractions, 0.5 and 0.8 of the preferred lifetime.
	Preferred, Valid           uint32
	RenewalTime, RebindingTime uint32
	// RapidCommit: the server answers a Solicit carrying the option
	// with a committed Reply (18.3.1) and creates bindings on a Rebind
	// (18.3.5, ADR 0040 point 6).
	RapidCommit bool
	// OfferTimeout holds an Advertise's reservations; DeclineHold
	// withholds a declined address (18.3.8).
	OfferTimeout, DeclineHold time.Duration
	// The DNS options (rfc3646), the profile's lists the RA shares.
	DNS        []net.IP
	DomainList []string

	// The relay half (ADR 0040 points 8 to 10; design/dhcpv6-ipoe.md
	// "RELAY and PROXY with the LDRA"): the upstream servers, the
	// transaction record's life, our Remote-ID and Subscriber-ID
	// formats as rendered text per message (empty: not added), whether
	// option 79 is added for a client's own message, the proxy's client
	// lease, and the group's link-local the Relay-reply toward an LDRA
	// is sourced from (nil on an ungrouped port: the LDRA is refused by
	// name).
	Servers            []net.IP
	TransactionTimeout time.Duration
	RemoteIDFormat     string
	SubscriberIDFormat string
	ClientLinkLayer    bool
	ClientLease        uint32
	GatewayLinkLocal   net.IP
}

// ReplySource is the address an Advertise or a Reply to a client that
// is not behind an LDRA leaves from (18.3.10 says where it goes, not
// where from): the group's link-local for a link-local destination,
// which is every client's but one that unicast from its lease (ADR
// 0145), and the gateway's global address otherwise. A reply to a
// link-local destination from a global source is one no host's own
// address selection sends, and a CPE's firewall may accept DHCPv6 from
// fe80::/10 alone: MikroTik's default does, and such a client was
// given nothing (osvbng #1041). The link-local is the one the
// circuit's Router Advertisements come from. A circuit on a port in no
// resilience group has none the control plane can name, and keeps the
// global address.
func (d Delivery) ReplySource(dst net.IP) net.IP {
	if d.GatewayLinkLocal != nil && dst.IsLinkLocalUnicast() {
		return d.GatewayLinkLocal
	}
	return d.Gateway
}

// Event is what the engine did, for the frontend to act on.
type Event int

const (
	EventDrop      Event = iota // no reply; Reason says why
	EventAdvertise              // Advertise sent, the IAs reserved
	EventReply                  // Reply sent with a bound arm: install the session
	EventReplyOnly              // Reply sent that binds nothing: a Confirm, an Information-request, statuses alone
	EventRelease                // arms freed and the Reply sent: narrow or end the session (User Request)
	EventDecline                // the address withheld and the Reply sent: narrow or end (User Error)
)

// Result is one message's outcome.
type Result struct {
	Event   Event
	Reason  string
	Reply   []byte
	Binding pipeline.Binding
	// Released names the arms a Release or Decline freed, or a Renew or
	// Rebind retired with lifetimes 0.
	Released []pipeline.Arm
}

// Server is the DHCPv6 server's decision per message type and client
// state (rfc9915 18.3) against the Address stage's bindings and one
// circuit's Delivery. It holds no state of its own: the binding store
// is the server's "binding for that client", the frontend owns the
// session (ADR 0040 point 6).
//
// Tx is the PPP relay's transaction records (ppprelay.go, ADR 0106),
// nil for a server that relays nothing from a PPP link: the IPoE
// frontend's, whose relay half keeps its own.
type Server struct {
	Tx *Transactions
}

// Handle answers one client message. req names the subscriber key the
// frontend built and what the Authenticate stage decided for the
// Address stage; now is the server's clock. The 16.x validation is the
// frontend's (Validate), run before the lock is taken.
func (s *Server) Handle(now time.Time, req pipeline.AddressRequest, m *Message, d Delivery, alloc pipeline.Allocator) Result {
	switch m.Type {
	case TypeSolicit:
		return s.solicit(now, req, m, d, alloc)
	case TypeRequest:
		return s.request(now, req, m, d, alloc)
	case TypeConfirm:
		return s.confirm(req, m, d, alloc)
	case TypeRenew:
		return s.renew(now, req, m, d, alloc)
	case TypeRebind:
		return s.rebind(now, req, m, d, alloc)
	case TypeRelease:
		return s.release(req, m, d, alloc)
	case TypeDecline:
		return s.decline(now, req, m, d, alloc)
	case TypeInfoRequest:
		return s.infoRequest(m, d)
	}
	return Result{Reason: fmt.Sprintf("unhandled message type %d", m.Type)}
}

// Validate is the server's receipt check of 16: the reason a message is
// discarded before any state is read, or "" when it is processed.
// Unicast client messages are not accepted (16, the Server Unicast
// option being obsoleted, 21.12); a message type the server never
// receives is discarded (16.3, 16.10, 16.11, 16.14); a Solicit, Confirm
// or Rebind needs a Client Identifier and must not carry a Server
// Identifier (16.2, 16.5, 16.7); a Request, Renew, Release or Decline
// needs both and the Server Identifier must be ours (16.4, 16.6, 16.8,
// 16.9); an Information-request must not carry an IA nor another
// server's identifier (16.12). The innermost message of a relay chain
// is what is checked (an LDRA's Relay-forward is terminated or
// nested by the frontend, ADR 0040 point 9); a Relay-reply from the
// client side is a server message there (16.14).
func Validate(m *Message, serverDUID []byte) string {
	return validate(m, serverDUID, false, nil)
}

// ValidateRelay is Validate for a relay (19.1.1): a message naming
// another server is forwarded, not dropped ("a recognized message type
// for which it is not the intended target"), so the Server Identifier
// is only required where 16.x requires one; everything else holds.
//
// One unicast message is accepted, against 16's "Relay agents SHOULD
// NOT accept unicast messages from clients" (ADR 0145): a Request,
// Renew, Release or Decline, the four rfc8415 21.12 has a client send
// by unicast, whose destination is one of servers, the circuit's own.
// An upstream that still sends the Server Unicast option is relayed
// whole (19.2), a client that honours it speaks to that address, and
// the user plane hands the datagram here whatever its destination, so
// a message dropped here reaches nobody: a Renew waits for T2 and a
// Release is never heard, the session staying until its lease ends.
// It is forwarded as a multicast one is. Any other unicast message is
// discarded.
func ValidateRelay(m *Message, servers []net.IP) string {
	return validate(m, nil, true, servers)
}

// relayedUnicast reports the unicast message a relay forwards (ADR
// 0145).
func relayedUnicast(m *Message, servers []net.IP) bool {
	switch m.Type {
	case TypeRequest, TypeRenew, TypeRelease, TypeDecline:
		for _, s := range servers {
			if s.Equal(m.DstIP) {
				return true
			}
		}
	}
	return false
}

func validate(m *Message, serverDUID []byte, anyServer bool, servers []net.IP) string {
	for _, r := range m.Relays {
		if r.Type == TypeRelayRepl {
			return "relay-reply from the client side"
		}
	}
	if m.Unicast() && !(anyServer && relayedUnicast(m, servers)) {
		return "unicast client message"
	}
	switch m.Type {
	case TypeSolicit, TypeConfirm, TypeRebind:
		if len(m.ClientID) == 0 {
			return "no client identifier"
		}
		if len(m.ServerID) > 0 {
			return "server identifier in a message that must not carry one"
		}
	case TypeRequest, TypeRenew, TypeRelease, TypeDecline:
		if len(m.ClientID) == 0 {
			return "no client identifier"
		}
		if len(m.ServerID) == 0 {
			return "no server identifier"
		}
		if !anyServer && !bytes.Equal(m.ServerID, serverDUID) {
			return "foreign server identifier"
		}
	case TypeInfoRequest:
		if !anyServer && len(m.ServerID) > 0 && !bytes.Equal(m.ServerID, serverDUID) {
			return "foreign server identifier"
		}
		if len(m.IANA) > 0 || len(m.IAPD) > 0 || m.IATA > 0 {
			return "ia option in an information-request"
		}
	case TypeAdvertise, TypeReply, TypeReconfigure:
		return "server message from the client side"
	default:
		return fmt.Sprintf("unknown message type %d", m.Type)
	}
	return ""
}

// wants reads the first IA_NA and IA_PD of a message (ADR 0040 point
// 7: one of each per session; a second of a type is answered inside
// that IA) with their hints: the first IA Address, the first IA Prefix
// or its length alone (21.22, rfc8168).
func wants(m *Message) pipeline.IA6Want {
	w := pipeline.IA6Want{DUID: m.ClientID}
	if len(m.IANA) > 0 {
		w.NA, w.NAIAID = true, m.IANA[0].IAID
		if len(m.IANA[0].Addresses) > 0 && !m.IANA[0].Addresses[0].Address.IsUnspecified() {
			w.NAHint = m.IANA[0].Addresses[0].Address
		}
	}
	if len(m.IAPD) > 0 {
		w.PD, w.PDIAID = true, m.IAPD[0].IAID
		if len(m.IAPD[0].Prefixes) > 0 {
			p := m.IAPD[0].Prefixes[0].Prefix
			ones, _ := p.Mask.Size()
			if !p.IP.IsUnspecified() {
				w.PDHint = p
			}
			w.PDHintLen = uint8(ones)
		}
	}
	return w
}

// timers: the lifetimes and T1, T2 in seconds (21.4, 21.6, 21.21,
// 21.22): the profile's values, T1 and T2 the configured ones when set
// and inside the preferred lifetime, else 0.5 and 0.8 of it (the
// recommended values), always T1 at or before T2 (a client discards an
// IA with T1 > T2) and T2 at or before the preferred lifetime.
func timers(d Delivery) (preferred, valid, t1, t2 uint32) {
	return Timers(d)
}

// Timers is timers for the proxy's rewrite of an upstream's IA (ADR
// 0040 point 10): the same fractions over the capped lifetimes.
func Timers(d Delivery) (preferred, valid, t1, t2 uint32) {
	preferred, valid = d.Preferred, d.Valid
	if valid < preferred {
		valid = preferred
	}
	t1, t2 = d.RenewalTime, d.RebindingTime
	if t1 == 0 || t1 > preferred {
		t1 = preferred / 2
	}
	if t2 == 0 || t2 > preferred || t2 < t1 {
		t2 = uint32(uint64(preferred) * 4 / 5)
	}
	if t2 < t1 {
		t2 = t1
	}
	return preferred, valid, t1, t2
}

func lifetimes(now time.Time, d Delivery) (pipeline.Lifetimes6, uint32, uint32, uint32, uint32) {
	preferred, valid, t1, t2 := timers(d)
	sec := func(v uint32) time.Time { return now.Add(time.Duration(v) * time.Second) }
	return pipeline.Lifetimes6{PreferredUntil: sec(preferred), ExpiresAt: sec(valid), ReleaseAt: sec(valid), RenewalAt: sec(t1), RebindingAt: sec(t2)}, preferred, valid, t1, t2
}

// solicit: 18.3.1. The IAs the client asked for are reserved; with the
// Rapid Commit option on both sides the reservations are committed and
// a Reply carrying the option is sent "as though it had received a
// Request message", else an Advertise (18.3.9) with Preference 255
// (21.8; ADR 0040 point 5). A refused admission never reaches here
// (18.3.1: "the server discards the Solicit message").
func (s *Server) solicit(now time.Time, req pipeline.AddressRequest, m *Message, d Delivery, alloc pipeline.Allocator) Result {
	want := wants(m)
	if !want.NA && !want.PD {
		return Result{Reason: "solicit with no IA_NA or IA_PD"}
	}
	bind, res, err := alloc.Offer6(req, want, now.Add(d.OfferTimeout))
	if err != nil {
		return Result{Reason: "no address: " + err.Error()}
	}
	preferred, valid, t1, t2 := timers(d)
	reserved := (want.NA && res.NA == pipeline.IA6Reserved) || (want.PD && res.PD == pipeline.IA6Reserved)
	if m.RapidCommit && d.RapidCommit && reserved {
		l, _, _, _, _ := lifetimes(now, d)
		bound, err := alloc.Bind6(req.Key, want.NA && res.NA == pipeline.IA6Reserved, want.PD && res.PD == pipeline.IA6Reserved, l)
		if err != nil {
			return Result{Reason: "bind: " + err.Error()}
		}
		opts := [][]byte{Option(OptRapidCommit, nil)}
		opts = append(opts, s.iaOptions(m, bound, res, preferred, valid, t1, t2)...)
		opts = append(opts, parameters(m, d)...)
		return Result{Event: EventReply, Reply: Build(Reply{Type: TypeReply, XID: m.XID, ServerID: d.ServerDUID, ClientID: m.ClientID, Options: opts}), Binding: bound}
	}
	opts := [][]byte{Option(OptPreference, []byte{255})}
	// The advertised lifetimes are what a Request will be granted;
	// nothing is committed (18.3.9).
	opts = append(opts, s.iaOptions(m, bind, res, preferred, valid, t1, t2)...)
	opts = append(opts, parameters(m, d)...)
	ev := EventAdvertise
	if !reserved {
		// 18.3.9: the IAs with their status alone; the client ignores an
		// Advertise with nothing in it (18.2.9) and keeps Soliciting.
		ev = EventReplyOnly
	}
	return Result{Event: ev, Reply: Build(Reply{Type: TypeAdvertise, XID: m.XID, ServerID: d.ServerDUID, ClientID: m.ClientID, Options: opts}), Binding: bind}
}

// iaOptions renders the IA_NA and IA_PD the client asked for from the
// binding's arms and the Address stage's verdicts (18.3.2, 18.3.9): the
// address or prefix with its lifetimes, or a Status Code inside the IA
// (NoAddrsAvail, NoPrefixAvail; NotOnLink for a hint outside the link
// on a Request). A second IA of the same type is answered with the
// status inside it (ADR 0040 point 7). T1 and T2 are the same on every
// IA (18.3.2).
func (s *Server) iaOptions(m *Message, bind pipeline.Binding, res pipeline.IA6Result, preferred, valid, t1, t2 uint32) [][]byte {
	var opts [][]byte
	for i, ia := range m.IANA {
		if i == 0 && bind.NA != nil && res.NA == pipeline.IA6Reserved {
			opts = append(opts, IAOption(OptIANA, ia.IAID, t1, t2, IAAddrOption(bind.NA.Address, preferred, valid)))
			continue
		}
		code, text := uint16(StatusNoAddrsAvail), "no address available"
		if i > 0 {
			text = "one IA_NA per client"
		} else if res.NA == pipeline.IA6NotOnLink {
			code, text = StatusNotOnLink, "the address is not on this link"
		}
		opts = append(opts, IAOption(OptIANA, ia.IAID, 0, 0, StatusOption(code, text)))
	}
	for i, ia := range m.IAPD {
		if i == 0 && bind.PD != nil && res.PD == pipeline.IA6Reserved {
			opts = append(opts, IAOption(OptIAPD, ia.IAID, t1, t2, IAPrefixOption(bind.PD.Prefix, preferred, valid)))
			continue
		}
		text := "no prefix available"
		if i > 0 {
			text = "one IA_PD per client"
		}
		opts = append(opts, IAOption(OptIAPD, ia.IAID, 0, 0, StatusOption(StatusNoPrefixAvail, text)))
	}
	return opts
}

// parameters renders the options the client asked for in its ORO
// (18.3: "the server includes options in the response message
// containing configuration parameters for all of the options identified
// in the Option Request option that the server has been configured to
// return"): the DNS servers and the domain search list (rfc3646 3, 4).
func parameters(m *Message, d Delivery) [][]byte {
	var opts [][]byte
	for _, code := range m.ORO {
		switch code {
		case OptDNSServers:
			if len(d.DNS) > 0 {
				opts = append(opts, DNSServersOption(d.DNS))
			}
		case OptDomainList:
			if b, err := EncodeDomainList(d.DomainList); err == nil && len(b) > 0 {
				opts = append(opts, Option(OptDomainList, b))
			}
		}
	}
	return opts
}

// request: 18.3.2. The reservations the Advertise made are bound; an
// IA the key holds nothing for is allocated now ("creates the bindings
// for that client"); an IA_NA whose address is not on the link is
// returned with NotOnLink; exhaustion answers inside the IA; the T1
// and T2 are the same across the IAs; the response is generated anew,
// never cached.
func (s *Server) request(now time.Time, req pipeline.AddressRequest, m *Message, d Delivery, alloc pipeline.Allocator) Result {
	want := wants(m)
	if !want.NA && !want.PD {
		return Result{Reason: "request with no IA_NA or IA_PD"}
	}
	bind, held := alloc.Lookup(req.Key)
	res := pipeline.IA6Result{NA: pipeline.IA6Reserved, PD: pipeline.IA6Reserved}
	// 18.3.2: an IA_NA whose addresses are not appropriate for the link
	// is NotOnLink, whatever the key holds.
	if want.NA && want.NAHint != nil && (!held || bind.NA == nil || !bind.NA.Address.Equal(want.NAHint)) {
		if onLink, known := alloc.OnLink6(req, want.NAHint); known && !onLink {
			res.NA = pipeline.IA6NotOnLink
		}
	}
	needNA := want.NA && res.NA == pipeline.IA6Reserved && (!held || bind.NA == nil)
	needPD := want.PD && (!held || bind.PD == nil)
	if needNA || needPD {
		w := want
		w.NA, w.PD = needNA, needPD
		b, r, err := alloc.Offer6(req, w, now.Add(d.OfferTimeout))
		if err != nil {
			return Result{Reason: "no address: " + err.Error()}
		}
		bind = b
		if needNA {
			res.NA = r.NA
		}
		if needPD {
			res.PD = r.PD
		}
	}
	na := want.NA && res.NA == pipeline.IA6Reserved && bind.NA != nil
	pd := want.PD && res.PD == pipeline.IA6Reserved && bind.PD != nil
	l, preferred, valid, t1, t2 := lifetimes(now, d)
	if na || pd {
		bound, err := alloc.Bind6(req.Key, na, pd, l)
		if err != nil {
			return Result{Reason: "bind: " + err.Error()}
		}
		bind = bound
	}
	opts := s.iaOptions(m, bind, res, preferred, valid, t1, t2)
	opts = append(opts, parameters(m, d)...)
	ev := EventReply
	if !na && !pd {
		ev = EventReplyOnly
	}
	return Result{Event: ev, Reply: Build(Reply{Type: TypeReply, XID: m.XID, ServerID: d.ServerDUID, ClientID: m.ClientID, Options: opts}), Binding: bind}
}

// confirm: 18.3.3. Every address in the IA_NAs is tested against the
// link (the prefix the key allocates from): all pass, Success; any
// fails, NotOnLink; the server cannot test, or the message carries no
// address, no Reply. The T1, T2 and lifetimes of the message are
// ignored.
func (s *Server) confirm(req pipeline.AddressRequest, m *Message, d Delivery, alloc pipeline.Allocator) Result {
	var addresses []net.IP
	for _, ia := range m.IANA {
		for _, a := range ia.Addresses {
			addresses = append(addresses, a.Address)
		}
	}
	if len(addresses) == 0 {
		return Result{Reason: "confirm with no addresses"}
	}
	code, text := uint16(StatusSuccess), "all addresses are on link"
	for _, a := range addresses {
		onLink, known := alloc.OnLink6(req, a)
		if !known {
			return Result{Reason: "confirm cannot be tested, no prefix information for the link"}
		}
		if !onLink {
			code, text = StatusNotOnLink, a.String()+" is not on this link"
		}
	}
	return Result{Event: EventReplyOnly, Reply: Build(Reply{Type: TypeReply, XID: m.XID, ServerID: d.ServerDUID, ClientID: m.ClientID, Options: [][]byte{StatusOption(code, text)}})}
}

// renew: 18.3.4. A bound arm is extended with new lifetimes; an arm the
// server retired (the operator ended the family) is returned with
// lifetimes 0, the only way a client discards a lease (18.2.10.1), and
// freed; an IA the key holds no arm for gets NoBinding, so the client
// falls back to a Request (18.2.10.1; ADR 0040 point 6: the server
// does not create bindings on Renew).
func (s *Server) renew(now time.Time, req pipeline.AddressRequest, m *Message, d Delivery, alloc pipeline.Allocator) Result {
	return s.extend(now, req, m, d, alloc, false)
}

// rebind: 18.3.5, the Renew's rules with the creation choice: a key
// with no binding whose addresses lie inside the circuit's pools gets
// its binding back through the Address stage when the profile allows
// Rapid Commit ("SHOULD only create new bindings during processing of a
// Rebind message if the server is configured to respond with a Reply
// message to a Solicit message containing the Rapid Commit option"),
// the hitless return after a CP failover with a lost lease; an address
// outside the pools is returned with lifetimes 0 ("an explicit
// notification to the client that the specific addresses ... are no
// longer valid"); one another client holds gets NoAddrsAvail; with
// Rapid Commit off, NoBinding.
func (s *Server) rebind(now time.Time, req pipeline.AddressRequest, m *Message, d Delivery, alloc pipeline.Allocator) Result {
	return s.extend(now, req, m, d, alloc, true)
}

func (s *Server) extend(now time.Time, req pipeline.AddressRequest, m *Message, d Delivery, alloc pipeline.Allocator, rebind bool) Result {
	if len(m.IANA) == 0 && len(m.IAPD) == 0 {
		return Result{Reason: "renew or rebind with no IA"}
	}
	bind, held := alloc.Lookup(req.Key)
	if !held {
		bind = pipeline.Binding{}
	}
	l, preferred, valid, t1, t2 := lifetimes(now, d)
	var opts [][]byte
	var released []pipeline.Arm
	extendNA, extendPD := false, false
	// One pass per IA type; a second IA of a type is answered NoBinding
	// (the key holds one arm per type).
	for i, ia := range m.IANA {
		arm := bind.NA
		switch {
		case i > 0 || arm == nil:
			if rebind && i == 0 {
				o, r, b, ok := s.recreate(now, req, m.ClientID, ia.IAID, ia.Addresses, nil, d, alloc, t1, t2, preferred, valid)
				if ok {
					bind = b
					if r == pipeline.IA6Reserved {
						extendNA = true
					}
					opts = append(opts, o)
					continue
				}
			}
			opts = append(opts, IAOption(OptIANA, ia.IAID, 0, 0, StatusOption(StatusNoBinding, "no binding for this IA_NA")))
		case arm.Retired:
			opts = append(opts, IAOption(OptIANA, ia.IAID, 0, 0, IAAddrOption(arm.Address, 0, 0)))
			alloc.ReleaseArm(req.Key, pipeline.ArmNA)
			released = append(released, pipeline.ArmNA)
		default:
			extendNA = true
			opts = append(opts, IAOption(OptIANA, ia.IAID, t1, t2, IAAddrOption(arm.Address, preferred, valid)))
		}
	}
	for i, ia := range m.IAPD {
		arm := bind.PD
		switch {
		case i > 0 || arm == nil:
			if rebind && i == 0 {
				o, r, b, ok := s.recreate(now, req, m.ClientID, ia.IAID, nil, ia.Prefixes, d, alloc, t1, t2, preferred, valid)
				if ok {
					bind = b
					if r == pipeline.IA6Reserved {
						extendPD = true
					}
					opts = append(opts, o)
					continue
				}
			}
			opts = append(opts, IAOption(OptIAPD, ia.IAID, 0, 0, StatusOption(StatusNoBinding, "no binding for this IA_PD")))
		case arm.Retired:
			opts = append(opts, IAOption(OptIAPD, ia.IAID, 0, 0, IAPrefixOption(arm.Prefix, 0, 0)))
			alloc.ReleaseArm(req.Key, pipeline.ArmPD)
			released = append(released, pipeline.ArmPD)
		default:
			extendPD = true
			opts = append(opts, IAOption(OptIAPD, ia.IAID, t1, t2, IAPrefixOption(arm.Prefix, preferred, valid)))
		}
	}
	if extendNA || extendPD {
		bound, err := alloc.Bind6(req.Key, extendNA, extendPD, l)
		if err != nil {
			return Result{Reason: "bind: " + err.Error()}
		}
		bind = bound
	}
	opts = append(opts, parameters(m, d)...)
	ev := EventReplyOnly
	if extendNA || extendPD {
		ev = EventReply
	}
	if len(released) > 0 && ev == EventReplyOnly {
		ev = EventRelease
	}
	return Result{Event: ev, Reply: Build(Reply{Type: TypeReply, XID: m.XID, ServerID: d.ServerDUID, ClientID: m.ClientID, Options: opts}), Binding: bind, Released: released}
}

// recreate is the Rebind's creation path for one IA with no arm
// (18.3.5). It returns the IA option to send, the Address stage's
// verdict, the binding and whether the path applied (false means the
// Rebind falls back to NoBinding).
func (s *Server) recreate(now time.Time, req pipeline.AddressRequest, duid []byte, iaid uint32, addrs []IAAddress, prefixes []IAPrefix, d Delivery, alloc pipeline.Allocator, t1, t2, preferred, valid uint32) ([]byte, pipeline.IA6Status, pipeline.Binding, bool) {
	if !d.RapidCommit {
		return nil, 0, pipeline.Binding{}, false
	}
	na := prefixes == nil
	code := uint16(OptIANA)
	if !na {
		code = OptIAPD
	}
	want := pipeline.IA6Want{DUID: duid, Exact: true}
	if na {
		want.NA, want.NAIAID = true, iaid
		if len(addrs) > 0 {
			want.NAHint = addrs[0].Address
			if onLink, known := alloc.OnLink6(req, want.NAHint); known && !onLink {
				// 18.3.5: lifetimes 0 for an address not appropriate for
				// the link.
				return IAOption(OptIANA, iaid, 0, 0, IAAddrOption(want.NAHint, 0, 0)), pipeline.IA6NotOnLink, pipeline.Binding{}, true
			}
		}
	} else {
		want.PD, want.PDIAID = true, iaid
		if len(prefixes) > 0 {
			want.PDHint = prefixes[0].Prefix
			ones, _ := prefixes[0].Prefix.Mask.Size()
			want.PDHintLen = uint8(ones)
		}
	}
	bind, res, err := alloc.Offer6(req, want, now.Add(d.OfferTimeout))
	if err != nil {
		return nil, 0, pipeline.Binding{}, false
	}
	status := res.NA
	if !na {
		status = res.PD
	}
	switch status {
	case pipeline.IA6Reserved:
		if na {
			return IAOption(code, iaid, t1, t2, IAAddrOption(bind.NA.Address, preferred, valid)), status, bind, true
		}
		return IAOption(code, iaid, t1, t2, IAPrefixOption(bind.PD.Prefix, preferred, valid)), status, bind, true
	case pipeline.IA6NotOnLink:
		if na {
			return IAOption(code, iaid, 0, 0, IAAddrOption(want.NAHint, 0, 0)), status, bind, true
		}
		return IAOption(code, iaid, 0, 0, IAPrefixOption(want.PDHint, 0, 0)), status, bind, true
	case pipeline.IA6NoPool:
		return nil, status, bind, false
	}
	if na {
		return IAOption(code, iaid, 0, 0, StatusOption(StatusNoAddrsAvail, "no address available")), status, bind, true
	}
	return IAOption(code, iaid, 0, 0, StatusOption(StatusNoPrefixAvail, "no prefix available")), status, bind, true
}

// release: 18.3.7. The arms the client names are freed and made
// available; the Reply carries Success at the top level and NoBinding
// inside any IA the key held nothing for ("No other options are
// included in the IA option"). The frontend narrows or ends the
// session.
func (s *Server) release(req pipeline.AddressRequest, m *Message, d Delivery, alloc pipeline.Allocator) Result {
	bind, held := alloc.Lookup(req.Key)
	var opts [][]byte
	var released []pipeline.Arm
	for i, ia := range m.IANA {
		if i == 0 && held && bind.NA != nil && (len(ia.Addresses) == 0 || bind.NA.Address.Equal(ia.Addresses[0].Address)) {
			alloc.ReleaseArm(req.Key, pipeline.ArmNA)
			released = append(released, pipeline.ArmNA)
			continue
		}
		opts = append(opts, IAOption(OptIANA, ia.IAID, 0, 0, StatusOption(StatusNoBinding, "no binding for this IA_NA")))
	}
	for i, ia := range m.IAPD {
		if i == 0 && held && bind.PD != nil && (len(ia.Prefixes) == 0 || samePrefix(bind.PD.Prefix, ia.Prefixes[0].Prefix)) {
			alloc.ReleaseArm(req.Key, pipeline.ArmPD)
			released = append(released, pipeline.ArmPD)
			continue
		}
		opts = append(opts, IAOption(OptIAPD, ia.IAID, 0, 0, StatusOption(StatusNoBinding, "no binding for this IA_PD")))
	}
	opts = append([][]byte{StatusOption(StatusSuccess, "released")}, opts...)
	ev := EventRelease
	if len(released) == 0 {
		ev = EventReplyOnly
	}
	return Result{Event: ev, Reason: "released", Reply: Build(Reply{Type: TypeReply, XID: m.XID, ServerID: d.ServerDUID, ClientID: m.ClientID, Options: opts}), Binding: bind, Released: released}
}

// decline: 18.3.8. The declined addresses are marked so they are not
// assigned to another client for the hold, the IA_NA arm goes, and the
// Reply is Success with NoBinding per IA the key held nothing for. An
// IA_PD is not declined (18.2.8: "The Decline message is not used in
// prefix delegation") and is ignored.
func (s *Server) decline(now time.Time, req pipeline.AddressRequest, m *Message, d Delivery, alloc pipeline.Allocator) Result {
	bind, held := alloc.Lookup(req.Key)
	var opts [][]byte
	var released []pipeline.Arm
	for i, ia := range m.IANA {
		if i == 0 && held && bind.NA != nil && len(ia.Addresses) > 0 && bind.NA.Address.Equal(ia.Addresses[0].Address) {
			alloc.Decline6(req.Key, bind.NA.Address, now.Add(d.DeclineHold))
			released = append(released, pipeline.ArmNA)
			continue
		}
		opts = append(opts, IAOption(OptIANA, ia.IAID, 0, 0, StatusOption(StatusNoBinding, "no binding for this IA_NA")))
	}
	opts = append([][]byte{StatusOption(StatusSuccess, "declined")}, opts...)
	ev := EventDecline
	if len(released) == 0 {
		ev = EventReplyOnly
	}
	return Result{Event: ev, Reason: "declined", Reply: Build(Reply{Type: TypeReply, XID: m.XID, ServerID: d.ServerDUID, ClientID: m.ClientID, Options: opts}), Binding: bind, Released: released}
}

// infoRequest: 18.3.6. The Reply carries the Server Identifier, the
// Client Identifier when the client sent one, the parameters requested
// and the Information Refresh Time when requested (21.23: IRT_DEFAULT,
// never below IRT_MINIMUM). The circuit is the identity: no admission,
// no binding, nothing installed.
func (s *Server) infoRequest(m *Message, d Delivery) Result {
	opts := parameters(m, d)
	for _, code := range m.ORO {
		if code == OptInfoRefreshTime {
			opts = append(opts, U32Option(OptInfoRefreshTime, IRTDefault))
		}
	}
	return Result{Event: EventReplyOnly, Reply: Build(Reply{Type: TypeReply, XID: m.XID, ServerID: d.ServerDUID, ClientID: m.ClientID, Options: opts})}
}

func samePrefix(a, b *net.IPNet) bool {
	if a == nil || b == nil {
		return false
	}
	ao, _ := a.Mask.Size()
	bo, _ := b.Mask.Size()
	return ao == bo && a.IP.Equal(b.IP)
}
