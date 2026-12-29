// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"bytes"
	"encoding/binary"
	"net"
	"testing"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// DHCPv6 relayed and proxied from inside a PPPoE session (ADR 0106;
// research/ppp-dhcpv6-relay.md, the PPR ledger).

// relayDocument adds to the lab a loopback with an IPv6 address, a
// RELAY and a PROXY profile and their circuits on the grouped port,
// and a RELAY circuit whose loopback has no IPv6 address.
const relayDocument = `{
  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"}, "interfaces": {"interface": [
    {"config": {"id": "ci-lo6", "type": "LOOPBACK", "ipv4-address": ["10.1.9.1/24"], "ipv6-address": ["2001:db8:f::1/128"]}}
  ]}}]},
  "subscriber-management": {"pppoe": {"profiles": {"profile": [
    {"config": {"name": "v6relay", "ac-name": "vbng-lab", "authentication": "NONE"},
     "ipv6": {"config": {"enabled": true, "server-duid": "lab", "ra-interval": 6, "mode": "RELAY", "dhcpv6-server": ["2001:db8:ffff::547"],
       "remote-id": "$mac-address$", "subscriber-id": "$circuit$:$svlan$"}}},
    {"config": {"name": "v6proxy", "ac-name": "vbng-lab", "authentication": "NONE"},
     "ipv6": {"config": {"enabled": true, "server-duid": "lab", "ra-interval": 6, "mode": "PROXY", "dhcpv6-server": ["2001:db8:ffff::547"],
       "client-lease": 600, "preferred-lifetime": 300, "client-link-layer-address": false}}}
  ]}}},
  "access": {"circuits": {"circuit": [
    {"config": {"id": "ac-relay", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo6", "subscriber-profile": "dual6", "pppoe-profile": "v6relay"},
     "handover": {"config": {"parent-type": "PORT", "port": "access2"}, "tags": {"tag": [{"config": {"position": 1, "vid": 210}}]}}},
    {"config": {"id": "ac-proxy", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo6", "subscriber-profile": "dual6", "pppoe-profile": "v6proxy"},
     "handover": {"config": {"parent-type": "PORT", "port": "access2"}, "tags": {"tag": [{"config": {"position": 1, "vid": 211}}]}}},
    {"config": {"id": "ac-relaynogw", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "dual6", "pppoe-profile": "v6relay"},
     "handover": {"config": {"parent-type": "PORT", "port": "access2"}, "tags": {"tag": [{"config": {"position": 1, "vid": 212}}]}}}
  ]}}
}`

var (
	relayGateway = net.ParseIP("2001:db8:f::1")
	relayServer  = net.ParseIP("2001:db8:ffff::547")
	relayKeaDUID = []byte{0, 1, 0, 1, 1, 2, 3, 4, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}
	relayAddr    = net.ParseIP("2001:db8:aa::10")
	relayOurDUID = dhcpv6.DUID(dhcpv6.VeesixEnterprise, "lab")
)

func relayPrefix() *net.IPNet {
	_, n, _ := net.ParseCIDR("2001:db8:bb00::/56")
	return n
}

// relayRig is the lab with the relay circuits and a dual-stack session
// on one of them, IPv6CP and IPCP Opened.
func relayRig(t *testing.T, acID string) (*lab, *client) {
	t.Helper()
	l := rig(t)
	if err := commit(t, l.ds, relayDocument); err != nil {
		t.Fatal(err)
	}
	c := newClient(t, l, acID, 1)
	ipcpReq, ipv6cpReq := openDual(t, c)
	openIPv6CP(t, c, ipv6cpReq)
	c.ipcp(ipcpReq)
	return l, c
}

// clientMessage is a client's DHCPv6 message as it puts it on the
// link: its DUID, an IA_NA and an IA_PD (with the address and prefix
// when asked), and the Server Identifier when it names one.
func clientMessage(typ uint8, xid uint32, serverID []byte, named bool) []byte {
	m := []byte{typ, byte(xid >> 16), byte(xid >> 8), byte(xid)}
	m = append(m, dhcpv6.Option(dhcpv6.OptClientID, lifecycleDUID)...)
	if serverID != nil {
		m = append(m, dhcpv6.Option(dhcpv6.OptServerID, serverID)...)
	}
	if named {
		m = append(m, dhcpv6.IAOption(dhcpv6.OptIANA, 1, 0, 0, dhcpv6.IAAddrOption(relayAddr, 0, 0))...)
		return append(m, dhcpv6.IAOption(dhcpv6.OptIAPD, 2, 0, 0, dhcpv6.IAPrefixOption(relayPrefix(), 0, 0))...)
	}
	m = append(m, dhcpv6.IAOption(dhcpv6.OptIANA, 1, 0, 0)...)
	return append(m, dhcpv6.IAOption(dhcpv6.OptIAPD, 2, 0, 0)...)
}

// send puts one client message on the session and returns what the
// frontend injected for it, undecoded: a forward leaves toward a
// network instance, an answer into the session.
func (c *client) send6(msg []byte) []injected {
	c.l.inj.frames = nil
	c.l.punt(c.acID, cpriv1.Protocol_PROTOCOL_PPPOE_SESSION, c.mac,
		BuildSession(c.id, protoIP6, dhcpv6.Datagram(lifecyclePeer, dhcpv6.AllRelayAgentsAndServers, dhcpv6.ClientPort, dhcpv6.ServerPort, msg)))
	out := c.l.inj.frames
	c.l.inj.frames = nil
	return out
}

// forward6 reads the one Relay-forward a client message drew: where it
// went and the chain as a server parses it.
func forward6(t *testing.T, frames []injected) (*dhcpv6.Message, string) {
	t.Helper()
	if len(frames) != 1 {
		t.Fatalf("%d frames injected, want the one forward", len(frames))
	}
	ni, routed := frames[0].frame.GetTarget().(*cpriv1.CpFrame_NetworkInstance)
	p := frames[0].frame.GetPayload()
	if !routed || len(p) < 48 || p[0]>>4 != 6 {
		t.Fatalf("not a datagram routed in an instance: %v", frames[0].frame)
	}
	if !net.IP(p[8:24]).Equal(relayGateway) || !net.IP(p[24:40]).Equal(relayServer) || binary.BigEndian.Uint16(p[40:42]) != dhcpv6.ServerPort || binary.BigEndian.Uint16(p[42:44]) != dhcpv6.ServerPort {
		t.Fatalf("forward addressed %s to %s", net.IP(p[8:24]), net.IP(p[24:40]))
	}
	m, err := dhcpv6.ParseMessage(p[48:])
	if err != nil {
		t.Fatal(err)
	}
	if !m.Relayed() || len(m.Relays) != 1 || m.Relays[0].Type != dhcpv6.TypeRelayForw {
		t.Fatalf("not one relay-forward level: %+v", m.Relays)
	}
	return m, ni.NetworkInstance
}

// serverMessage is an upstream server's Advertise or Reply for the
// client: the address and the prefix with the lifetimes given.
func serverMessage(typ uint8, xid uint32, clientID []byte, preferred, valid uint32) []byte {
	return dhcpv6.Build(dhcpv6.Reply{Type: typ, XID: xid, ServerID: relayKeaDUID, ClientID: clientID, Options: [][]byte{
		dhcpv6.IAOption(dhcpv6.OptIANA, 1, 0, 0, dhcpv6.IAAddrOption(relayAddr, preferred, valid)),
		dhcpv6.IAOption(dhcpv6.OptIAPD, 2, 0, 0, dhcpv6.IAPrefixOption(relayPrefix(), preferred, valid)),
	}})
}

// fromServer punts a server's message as the uplink's core_interface
// arrival, in the Relay-reply a server builds from our Relay-forward
// (rfc9915 9.2: the link-address and the peer-address copied, the
// Interface-Id echoed), and returns what was injected for it.
func (l *lab) fromServer(inner []byte, peer net.IP) []injected {
	l.inj.frames = nil
	msg := dhcpv6.RelayReply(dhcpv6.Relay{LinkAddress: relayGateway, PeerAddress: peer, InterfaceID: []byte("ac-relay")}, inner, nil)
	frame := append([]byte{2, 0xfe, 0, 0, 0, 1, 2, 0xc0, 0, 0, 0, 1, 0x86, 0xdd}, dhcpv6.Datagram(relayServer, relayGateway, dhcpv6.ServerPort, dhcpv6.ServerPort, msg)...)
	l.p.HandlePunt("up1", &cpriv1.UpFrame{
		Circuit:  &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_CoreInterface{CoreInterface: "ci-core-1"}},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV6,
		Payload:  frame,
	})
	out := l.inj.frames
	l.inj.frames = nil
	return out
}

// delivered6 reads the one message delivered into the session.
func delivered6(t *testing.T, frames []injected) *dhcpv6.Message {
	t.Helper()
	if len(frames) != 1 {
		t.Fatalf("%d frames injected, want the one delivery", len(frames))
	}
	r := decodeReply(t, frames[0])
	if r.protocol != cpriv1.Protocol_PROTOCOL_PPPOE_SESSION || r.ppp != protoIP6 || binary.BigEndian.Uint16(r.raw[40:42]) != dhcpv6.ServerPort || binary.BigEndian.Uint16(r.raw[42:44]) != dhcpv6.ClientPort {
		t.Fatalf("not a dhcpv6 datagram in the session: %+v", r)
	}
	return serverDatagram(t, r.raw)
}

func (l *lab) counter(leaf string) uint64 {
	l.fe.cmu.Lock()
	defer l.fe.cmu.Unlock()
	return l.fe.counts[leaf]
}

func (l *lab) dropped(reason string) uint64 {
	l.fe.cmu.Lock()
	defer l.fe.cmu.Unlock()
	return l.fe.drops[reason]
}

// PPR-1, PPR-2, PPR-4, PPR-5, PPR-6, PPR-7, PPR-9 (rfc9915 19.1.1,
// 19.2, 21.18; rfc6939 5; TR-187 R-41, R-42): under RELAY the client's
// messages leave as Relay-forwards from the circuit's gateway with the
// session's options, the server's answers are delivered into the
// session unmodified from our link-local, the Reply binds what the
// upstream granted and routes it by the peer's link-local, and the
// link outlives its leases.
func TestDhcpv6InsideAPppoeSessionIsRelayedAndTheReplyBindsTheSession(t *testing.T) {
	l, c := relayRig(t, "ac-relay")
	ourLL, _ := dhcpv6.LinkLocalOf(net.HardwareAddr{0x02, 0x00, 0x5e, 0x00, 0x01, 0x01})
	applied := len(l.store.entities)
	// The link's RA says M: the upstream is an address source the
	// subscriber profile does not show (it names no ipv6-pool).
	if ra := l.store.last(t).GetIpv6Ra(); !ra.GetManaged() || !ra.GetOther() {
		t.Fatalf("a relayed link's RA: M %v O %v", ra.GetManaged(), ra.GetOther())
	}

	// What RADIUS would have named is the upstream's to allocate under
	// a relay (ADR 0040 point 7): counted at the Solicit, never applied.
	l.session(c.key).adm.DelegatedPrefix = relayPrefix()

	solicit := clientMessage(dhcpv6.TypeSolicit, 0x000101, nil, false)
	fw, instance := forward6(t, c.send6(solicit))
	level := fw.Relays[0]
	if instance != "" || level.HopCount != 0 || !level.LinkAddress.Equal(relayGateway) || !level.PeerAddress.Equal(lifecyclePeer) || !bytes.Equal(level.Message, solicit) {
		t.Fatalf("relay-forward in %q: hop %d link %s peer %s message %x", instance, level.HopCount, level.LinkAddress, level.PeerAddress, level.Message)
	}
	if string(level.InterfaceID) != "ac-relay" || !bytes.Equal(level.ClientLinkLayer, append([]byte{0, 1}, c.mac...)) ||
		string(level.RemoteIDText()) != c.mac.String() || binary.BigEndian.Uint32(level.RemoteID[:4]) != dhcpv6.VeesixEnterprise || string(level.SubscriberID) != "ac-relay:100" {
		t.Fatalf("relay options: interface-id %q link-layer %x remote-id %q subscriber-id %q", level.InterfaceID, level.ClientLinkLayer, level.RemoteIDText(), level.SubscriberID)
	}
	if bind, _ := l.alloc.Lookup(c.key); bind.NA != nil || bind.PD != nil || l.dropped("framed address ignored under relay") != 1 || l.counter("dhcpv6-relay-forwards") != 1 {
		t.Fatalf("after the solicit: binding %+v, ignored %d, forwards %d", bind, l.dropped("framed address ignored under relay"), l.counter("dhcpv6-relay-forwards"))
	}

	// A reply whose Client Identifier is another client's is not this
	// transaction's, though its addressing matches (two links may share
	// a link-local).
	if out := l.fromServer(serverMessage(dhcpv6.TypeAdvertise, 0x000101, []byte{0, 3, 0, 1, 9, 9, 9, 9, 9, 9}, 3600, 7200), lifecyclePeer); len(out) != 0 || l.dropped("dhcpv6 relay dropped: client identifier is not the transaction's") != 1 {
		t.Fatalf("a foreign client's reply: %d frames, dropped %d", len(out), l.dropped("dhcpv6 relay dropped: client identifier is not the transaction's"))
	}
	// A reply that is nobody's transaction reaches no session.
	if out := l.fromServer(serverMessage(dhcpv6.TypeAdvertise, 0x0f0f0f, lifecycleDUID, 3600, 7200), lifecyclePeer); len(out) != 0 {
		t.Fatalf("an unknown transaction's reply drew %d frames", len(out))
	}

	adv := delivered6(t, l.fromServer(serverMessage(dhcpv6.TypeAdvertise, 0x000101, lifecycleDUID, 3600, 7200), lifecyclePeer))
	if adv.Type != dhcpv6.TypeAdvertise || !adv.SrcIP.Equal(ourLL) || !adv.DstIP.Equal(lifecyclePeer) || !bytes.Equal(adv.ServerID, relayKeaDUID) || adv.IANA[0].Addresses[0].Valid != 7200 {
		t.Fatalf("advertise delivered from %s to %s: %+v", adv.SrcIP, adv.DstIP, adv)
	}
	if len(l.store.entities) != applied || l.counter("dhcpv6-relayed-advertises") != 1 {
		t.Fatalf("an advertise re-asserted the session (%d applies) or was not counted", len(l.store.entities)-applied)
	}

	request := clientMessage(dhcpv6.TypeRequest, 0x000102, relayKeaDUID, true)
	if fw, _ = forward6(t, c.send6(request)); !bytes.Equal(fw.Relays[0].Message, request) {
		t.Fatalf("request forwarded modified: %x", fw.Relays[0].Message)
	}
	rep := delivered6(t, l.fromServer(serverMessage(dhcpv6.TypeReply, 0x000102, lifecycleDUID, 3600, 7200), lifecyclePeer))
	if rep.Type != dhcpv6.TypeReply || !bytes.Equal(rep.ServerID, relayKeaDUID) || rep.IAPD[0].Prefixes[0].Prefix.String() != relayPrefix().String() {
		t.Fatalf("reply delivered: %+v", rep)
	}
	e := l.store.last(t).GetAddressing()
	if e.GetIpv6Address() != relayAddr.String() || e.GetDelegatedPrefix() != relayPrefix().String() || e.GetIpv6NextHop() != lifecyclePeer.String() || e.GetSlaacPrefix() == "" || e.GetIpv4Address() == "" {
		t.Fatalf("entity after the reply %+v", e)
	}
	bind, _ := l.alloc.Lookup(c.key)
	if bind.NA == nil || !bind.NA.Bound || !bytes.Equal(bind.NA.UpstreamDUID, relayKeaDUID) || bind.PD == nil || !bind.PD.Bound || !bind.PD.ExpiresAt.Equal(l.now.Add(7200*time.Second)) {
		t.Fatalf("binding after the reply %+v", bind)
	}
	sc, _ := l.context(t, c.key)
	if ev := sc.GetDhcpv6(); ev.GetProfile() != "v6relay" || ev.GetLinkLocal() != lifecyclePeer.String() || ev.GetIaidNa() != 1 || ev.GetIaidPd() != 2 {
		t.Fatalf("evidence %+v", sc.GetDhcpv6())
	}

	// A Release of the prefix on the way up frees it and its route
	// (TR-187 R-42); the server's Reply is delivered when it comes.
	release := []byte{dhcpv6.TypeRelease, 0, 1, 3}
	release = append(release, dhcpv6.Option(dhcpv6.OptClientID, lifecycleDUID)...)
	release = append(release, dhcpv6.Option(dhcpv6.OptServerID, relayKeaDUID)...)
	release = append(release, dhcpv6.IAOption(dhcpv6.OptIAPD, 2, 0, 0, dhcpv6.IAPrefixOption(relayPrefix(), 0, 0))...)
	forward6(t, c.send6(release))
	if bind, _ = l.alloc.Lookup(c.key); bind.PD != nil || bind.NA == nil || l.store.last(t).GetAddressing().GetDelegatedPrefix() != "" || l.counter("dhcpv6-releases") != 1 {
		t.Fatalf("after the release: binding %+v entity %+v", bind, l.store.last(t).GetAddressing())
	}
	ack := dhcpv6.Build(dhcpv6.Reply{Type: dhcpv6.TypeReply, XID: 0x000103, ServerID: relayKeaDUID, ClientID: lifecycleDUID, Options: [][]byte{dhcpv6.StatusOption(0, "released")}})
	if m := delivered6(t, l.fromServer(ack, lifecyclePeer)); m.Type != dhcpv6.TypeReply {
		t.Fatalf("the release's reply %+v", m)
	}

	// The upstream ends the address at a Renew (lifetimes 0, 18.3.4):
	// the arm goes and the link stays with nothing bound (ADR 0040's
	// amendment of 2026-12-06).
	renew := []byte{dhcpv6.TypeRenew, 0, 1, 4}
	renew = append(renew, dhcpv6.Option(dhcpv6.OptClientID, lifecycleDUID)...)
	renew = append(renew, dhcpv6.Option(dhcpv6.OptServerID, relayKeaDUID)...)
	renew = append(renew, dhcpv6.IAOption(dhcpv6.OptIANA, 1, 0, 0, dhcpv6.IAAddrOption(relayAddr, 0, 0))...)
	forward6(t, c.send6(renew))
	ended := dhcpv6.Build(dhcpv6.Reply{Type: dhcpv6.TypeReply, XID: 0x000104, ServerID: relayKeaDUID, ClientID: lifecycleDUID, Options: [][]byte{
		dhcpv6.IAOption(dhcpv6.OptIANA, 1, 0, 0, dhcpv6.IAAddrOption(relayAddr, 0, 0))}})
	delivered6(t, l.fromServer(ended, lifecyclePeer))
	if bind, _ = l.alloc.Lookup(c.key); bind.NA != nil || bind.PD != nil || l.session(c.key) == nil || !l.session(c.key).link.IPv6Opened() {
		t.Fatalf("after the upstream ended the lease: binding %+v, session %v", bind, l.session(c.key))
	}
	if e := l.store.last(t).GetAddressing(); e.GetIpv6Address() != "" || e.GetSlaacPrefix() == "" || e.GetIpv4Address() == "" {
		t.Fatalf("entity after the upstream ended the lease %+v", e)
	}
	if sc, _ = l.context(t, c.key); sc.GetDhcpv6() != nil {
		t.Fatalf("evidence kept with nothing bound: %+v", sc.GetDhcpv6())
	}
}

// PPR-3 (rfc9915 19.1.1: "a globally scoped unicast address"; rule
// 8a): a circuit whose unnumbered interface has no IPv6 address
// forwards nothing and counts it, as does a Relay-forward from the
// peer, which no LDRA can stand behind on a PPP link.
func TestAPppoeRelayWithoutAGatewayOrFromAChainForwardsNothing(t *testing.T) {
	l, c := relayRig(t, "ac-relaynogw")
	if out := c.send6(clientMessage(dhcpv6.TypeSolicit, 0x000201, nil, false)); len(out) != 0 || l.dropped("dhcpv6 relay dropped: the circuit has no ipv6 gateway") != 1 {
		t.Fatalf("without a gateway: %d frames, dropped %d", len(out), l.dropped("dhcpv6 relay dropped: the circuit has no ipv6 gateway"))
	}
	chain := dhcpv6.RelayForward(0, net.IPv6unspecified, lifecyclePeer, clientMessage(dhcpv6.TypeSolicit, 0x000202, nil, false), dhcpv6.Option(dhcpv6.OptInterfaceID, []byte("olt")))
	if out := c.send6(chain); len(out) != 0 || l.dropped("dhcpv6 relay dropped: relay-forward on a ppp link") != 1 {
		t.Fatalf("a chain from the peer: %d frames, dropped %d", len(out), l.dropped("dhcpv6 relay dropped: relay-forward on a ppp link"))
	}
}

// PPR-8 (ADR 0040 point 10): under PROXY the client sees our DUID with
// Preference 255 and lifetimes capped at client-lease, its Request
// naming us is forwarded naming the upstream that advertised, and a
// Renew before the upstream's T1 is answered from the record with
// nothing forwarded.
func TestDhcpv6InsideAPppoeSessionIsProxiedWithOurIdentifierAndACappedLease(t *testing.T) {
	l, c := relayRig(t, "ac-proxy")
	fw, _ := forward6(t, c.send6(clientMessage(dhcpv6.TypeSolicit, 0x000301, nil, false)))
	if fw.Relays[0].ClientLinkLayer != nil || fw.Relays[0].RemoteID != nil || fw.Relays[0].SubscriberID != nil {
		t.Fatalf("options the profile did not ask for: %+v", fw.Relays[0])
	}
	adv := delivered6(t, l.fromServer(serverMessage(dhcpv6.TypeAdvertise, 0x000301, lifecycleDUID, 3600, 7200), lifecyclePeer))
	if !bytes.Equal(adv.ServerID, relayOurDUID) || !adv.HasPreference || adv.Preference != 255 || adv.IANA[0].Addresses[0].Valid != 600 || adv.IANA[0].Addresses[0].Preferred != 300 {
		t.Fatalf("advertise as the proxy presents it: %+v", adv)
	}
	// A Request for what no upstream advertised is not forwarded.
	other := []byte{dhcpv6.TypeRequest, 0, 3, 9}
	other = append(other, dhcpv6.Option(dhcpv6.OptClientID, lifecycleDUID)...)
	other = append(other, dhcpv6.Option(dhcpv6.OptServerID, relayOurDUID)...)
	other = append(other, dhcpv6.IAOption(dhcpv6.OptIANA, 1, 0, 0, dhcpv6.IAAddrOption(net.ParseIP("2001:db8:aa::99"), 0, 0))...)
	if out := c.send6(other); len(out) != 0 || l.dropped("dhcpv6 relay dropped: request for an address no upstream advertised") != 1 {
		t.Fatalf("a request for an unadvertised address: %d frames", len(out))
	}
	// The Advertise's record went with that Request's; the client
	// solicits again, as it does when a Request draws nothing.
	forward6(t, c.send6(clientMessage(dhcpv6.TypeSolicit, 0x000303, nil, false)))
	delivered6(t, l.fromServer(serverMessage(dhcpv6.TypeAdvertise, 0x000303, lifecycleDUID, 3600, 7200), lifecyclePeer))

	fw, _ = forward6(t, c.send6(clientMessage(dhcpv6.TypeRequest, 0x000302, relayOurDUID, true)))
	inner, err := dhcpv6.ParseMessage(fw.Relays[0].Message)
	if err != nil || !bytes.Equal(inner.ServerID, relayKeaDUID) {
		t.Fatalf("the forwarded request names %x (%v), want the upstream", inner.ServerID, err)
	}
	rep := delivered6(t, l.fromServer(serverMessage(dhcpv6.TypeReply, 0x000302, lifecycleDUID, 3600, 7200), lifecyclePeer))
	if !bytes.Equal(rep.ServerID, relayOurDUID) || rep.IAPD[0].Prefixes[0].Valid != 600 || rep.IAPD[0].T1 != 150 {
		t.Fatalf("reply as the proxy presents it: %+v", rep)
	}
	bind, _ := l.alloc.Lookup(c.key)
	if bind.NA == nil || !bind.NA.ExpiresAt.Equal(l.now.Add(600*time.Second)) || !bind.NA.UpstreamExpiresAt.Equal(l.now.Add(7200*time.Second)) {
		t.Fatalf("binding under the proxy %+v", bind.NA)
	}
	// The Reply was lost on the way to the client and the Request comes
	// again (18.2.2): the offers went with the record, and the forward
	// names the upstream the bound arms are from.
	fw, _ = forward6(t, c.send6(clientMessage(dhcpv6.TypeRequest, 0x000302, relayOurDUID, true)))
	if inner, _ = dhcpv6.ParseMessage(fw.Relays[0].Message); !bytes.Equal(inner.ServerID, relayKeaDUID) {
		t.Fatalf("the request sent again names %x", inner.ServerID)
	}
	delivered6(t, l.fromServer(serverMessage(dhcpv6.TypeReply, 0x000302, lifecycleDUID, 3600, 7200), lifecyclePeer))

	// A Renew before the upstream's T1 (1800 s): answered here.
	l.now = l.now.Add(200 * time.Second)
	renew := clientMessage(dhcpv6.TypeRenew, 0x000304, relayOurDUID, true)
	out := c.send6(renew)
	if m := delivered6(t, out); m.Type != dhcpv6.TypeReply || !bytes.Equal(m.ServerID, relayOurDUID) || m.IANA[0].Addresses[0].Valid != 600 || l.counter("dhcpv6-proxy-answered-locally") != 1 {
		t.Fatalf("a renew before the upstream's T1: %+v, answered locally %d", m, l.counter("dhcpv6-proxy-answered-locally"))
	}
	// After it the Renew goes upstream, naming the upstream.
	l.now = l.now.Add(1700 * time.Second)
	fw, _ = forward6(t, c.send6(clientMessage(dhcpv6.TypeRenew, 0x000305, relayOurDUID, true)))
	if inner, _ = dhcpv6.ParseMessage(fw.Relays[0].Message); !bytes.Equal(inner.ServerID, relayKeaDUID) {
		t.Fatalf("the forwarded renew names %x", inner.ServerID)
	}
	// The upstream is silent. The client's retransmission, REN_TIMEOUT
	// later, finds the unanswered Renew's record, which outlives the
	// transaction's timeout for this, and is answered from the record
	// as well as forwarded. Redis's own clock moves with the lab's: a
	// record that ended with its timeout would not be there to find.
	l.now = l.now.Add(11 * time.Second)
	l.redisSrv.FastForward(11 * time.Second)
	// And a server's answer to that first Renew, past its timeout, is
	// not taken though the record still stands.
	late := dhcpv6.Build(dhcpv6.Reply{Type: dhcpv6.TypeReply, XID: 0x000305, ServerID: relayKeaDUID, ClientID: lifecycleDUID, Options: [][]byte{
		dhcpv6.IAOption(dhcpv6.OptIANA, 1, 0, 0, dhcpv6.IAAddrOption(relayAddr, 3600, 7200))}})
	if out := l.fromServer(late, lifecyclePeer); len(out) != 0 || l.dropped("dhcpv6 relay dropped: reply after the transaction's timeout") != 1 {
		t.Fatalf("a reply past the timeout: %d frames, dropped %d", len(out), l.dropped("dhcpv6 relay dropped: reply after the transaction's timeout"))
	}
	out = c.send6(clientMessage(dhcpv6.TypeRenew, 0x000305, relayOurDUID, true))
	if len(out) != 2 || l.counter("dhcpv6-proxy-answered-locally") != 2 {
		t.Fatalf("a renew retransmitted to a silent upstream: %d frames, answered locally %d", len(out), l.counter("dhcpv6-proxy-answered-locally"))
	}
	if m := delivered6(t, out[:1]); m.Type != dhcpv6.TypeReply || !bytes.Equal(m.ServerID, relayOurDUID) || m.IANA[0].Addresses[0].Valid == 0 {
		t.Fatalf("the local answer under a silent upstream: %+v", m)
	}
	forward6(t, out[1:])
}

// ADR 0040 point 7 under PROXY: a Rebind for an arm the key does not
// hold is answered here and creates nothing from the subscriber
// profile's own pools, though the profile has a pd-pool: the leases of
// a proxied link are the upstream's.
func TestAProxiedRebindForNoArmBindsNothingFromALocalPool(t *testing.T) {
	l, c := relayRig(t, "ac-proxy")
	// The prefix named is one the profile's own pd-pool could hand out.
	_, local, _ := net.ParseCIDR("2001:db8:100:100::/56")
	rebind := []byte{dhcpv6.TypeRebind, 0, 5, 1}
	rebind = append(rebind, dhcpv6.Option(dhcpv6.OptClientID, lifecycleDUID)...)
	rebind = append(rebind, dhcpv6.IAOption(dhcpv6.OptIAPD, 2, 0, 0, dhcpv6.IAPrefixOption(local, 0, 0))...)
	c.send6(rebind)
	if bind, _ := l.alloc.Lookup(c.key); bind.NA != nil || bind.PD != nil || l.store.last(t).GetAddressing().GetDelegatedPrefix() != "" {
		t.Fatalf("a rebind under the proxy bound %+v", bind)
	}
}

// PPR-11 (ADR 0106 point 1): the mode is held to its companions at
// commit.
func TestAPppoeProfilesRelayLeavesAreHeldToItsMode(t *testing.T) {
	for name, tc := range map[string]struct{ ipv6, want string }{
		"relay without a server":      {`"mode": "RELAY"`, "ipv6 mode RELAY needs at least one dhcpv6-server"},
		"server with a server":        {`"dhcpv6-server": ["2001:db8::1"]`, "names dhcpv6 servers it never relays to"},
		"server with a remote-id":     {`"remote-id": "$circuit$"`, "remote-id and subscriber-id apply to ipv6 mode RELAY and PROXY only"},
		"proxy without client-lease":  {`"mode": "PROXY", "dhcpv6-server": ["2001:db8::1"]`, "ipv6 mode PROXY needs client-lease"},
		"relay with client-lease":     {`"mode": "RELAY", "dhcpv6-server": ["2001:db8::1"], "client-lease": 600`, "client-lease applies to ipv6 mode PROXY only"},
		"a format's unknown variable": {`"mode": "RELAY", "dhcpv6-server": ["2001:db8::1"], "subscriber-id": "$username$"`, "names unknown variable $username$"},
		"a valid relay":               {`"mode": "RELAY", "dhcpv6-server": ["2001:db8::1"], "subscriber-id": "$circuit$"`, ""},
		"a valid proxy":               {`"mode": "PROXY", "dhcpv6-server": ["2001:db8::1"], "client-lease": 600`, ""},
	} {
		l := rig(t)
		err := commit(t, l.ds, `{"subscriber-management": {"pppoe": {"profiles": {"profile": [{"config": {"name": "held", "ac-name": "x"},
			"ipv6": {"config": {"enabled": true, "server-duid": "lab", `+tc.ipv6+`}}}]}}}}`)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: refused: %v", name, err)
		case tc.want != "" && (err == nil || !bytes.Contains([]byte(err.Error()), []byte(tc.want))):
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
		}
	}
}

// PPR-4: a server's reply for a session this table no longer holds is
// taken and dropped, never delivered and never another frontend's.
func TestARelayedReplyForASessionThatEndedIsDropped(t *testing.T) {
	l, c := relayRig(t, "ac-relay")
	forward6(t, c.send6(clientMessage(dhcpv6.TypeSolicit, 0x000401, nil, false)))
	if err := l.p.Terminate(c.key, 1); err != nil {
		t.Fatal(err)
	}
	l.inj.frames = nil
	if out := l.fromServer(serverMessage(dhcpv6.TypeAdvertise, 0x000401, lifecycleDUID, 3600, 7200), lifecyclePeer); len(out) != 0 || l.dropped("dhcpv6 relay dropped: reply for no session") != 1 {
		t.Fatalf("a reply for an ended session: %d frames, dropped %d", len(out), l.dropped("dhcpv6 relay dropped: reply for no session"))
	}
	var _ pipeline.ReplyTaker = l.fe
}

// ADR 0145 (rfc9915 16, 19.1.1; rfc8415 18.2.4, 18.2.7, 21.12): a
// client that honours an upstream's Server Unicast option speaks from
// its leased address to the server's own, inside its session. Under
// RELAY that message is forwarded with the link's peer as the
// peer-address, as every other is, so the Reply finds the session and
// its next hop stays the peer's link-local; a Release frees what it
// names. To an address that is not the circuit's server it is not this
// link's peer's, as before.
func TestAMessageUnicastToTheRelaysServerInsideAPppoeSessionIsForwarded(t *testing.T) {
	l, c := relayRig(t, "ac-relay")
	forward6(t, c.send6(clientMessage(dhcpv6.TypeSolicit, 0x000501, nil, false)))
	delivered6(t, l.fromServer(serverMessage(dhcpv6.TypeAdvertise, 0x000501, lifecycleDUID, 3600, 7200), lifecyclePeer))
	forward6(t, c.send6(clientMessage(dhcpv6.TypeRequest, 0x000502, relayKeaDUID, true)))
	delivered6(t, l.fromServer(serverMessage(dhcpv6.TypeReply, 0x000502, lifecycleDUID, 3600, 7200), lifecyclePeer))
	unicast := func(dst net.IP, msg []byte) []injected {
		l.inj.frames = nil
		l.punt(c.acID, cpriv1.Protocol_PROTOCOL_PPPOE_SESSION, c.mac,
			BuildSession(c.id, protoIP6, dhcpv6.Datagram(relayAddr, dst, dhcpv6.ClientPort, dhcpv6.ServerPort, msg)))
		out := l.inj.frames
		l.inj.frames = nil
		return out
	}

	renew := clientMessage(dhcpv6.TypeRenew, 0x000503, relayKeaDUID, true)
	fw, _ := forward6(t, unicast(relayServer, renew))
	if level := fw.Relays[0]; !level.PeerAddress.Equal(lifecyclePeer) || !bytes.Equal(level.Message, renew) {
		t.Fatalf("a renew unicast to the server: peer-address %s, message %x", level.PeerAddress, level.Message)
	}
	rep := delivered6(t, l.fromServer(serverMessage(dhcpv6.TypeReply, 0x000503, lifecycleDUID, 3600, 7200), lifecyclePeer))
	if rep.Type != dhcpv6.TypeReply || !rep.DstIP.Equal(lifecyclePeer) {
		t.Fatalf("the renew's reply: %+v", rep)
	}
	if e := l.store.last(t).GetAddressing(); e.GetIpv6Address() != relayAddr.String() || e.GetIpv6NextHop() != lifecyclePeer.String() {
		t.Fatalf("entity after a unicast renewal %+v", e)
	}

	if out := unicast(net.ParseIP("2001:db8:ffff::9"), clientMessage(dhcpv6.TypeRenew, 0x000504, relayKeaDUID, true)); len(out) != 0 || l.dropped("dhcpv6 dropped: source is not the peer's link-local") != 1 {
		t.Fatalf("a renew unicast to another address: %d frames, dropped %d", len(out), l.dropped("dhcpv6 dropped: source is not the peer's link-local"))
	}

	forward6(t, unicast(relayServer, clientMessage(dhcpv6.TypeRelease, 0x000505, relayKeaDUID, true)))
	if bind, _ := l.alloc.Lookup(c.key); bind.NA != nil || bind.PD != nil || l.counter("dhcpv6-releases") != 1 {
		t.Fatalf("after the unicast release: binding %+v, releases %d", bind, l.counter("dhcpv6-releases"))
	}
}
