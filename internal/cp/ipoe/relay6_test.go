// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"net"
	"strings"
	"testing"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The DHCPv6 relay lab (design/dhcpv6-ipoe.md, "RELAY and PROXY with
// the LDRA"): one UP with an uplink, the gateway 2001:db8:1::1 on a
// loopback, the group srg-1 whose virtual MAC gives the link-local
// fe80::5eff:fe00:101 to port access0 and a second, ungrouped port
// access1; two upstream servers behind the core; a RELAY circuit, a
// PROXY circuit, an untrusted circuit, one whose profile inserts the
// Remote-ID and Subscriber-ID, a SERVER circuit for the LDRA's
// termination, one on the ungrouped port and one whose local user
// carries a static IPv6 address (the framed address conflict).
const relay6Document = `{
  "user-planes": {"user-plane": [{"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "access1"}}, {"config": {"name": "core0"}}]}}]},
  "network-instances": {"network-instance": [
    {"config": {"name": "default", "type": "DEFAULT_INSTANCE"}, "interfaces": {"interface": [
      {"config": {"id": "ci-lo0", "type": "LOOPBACK", "ipv4-address": ["10.1.1.1/24"], "ipv6-address": ["2001:db8:1::1/64"]}},
      {"config": {"id": "ci-core-1", "user-plane": "up1", "type": "UPLINK", "port": "core0", "ipv4-address": ["10.100.1.1/24"], "ipv6-address": ["2001:db8:ffff:1::1/64"]}}
    ]}}
  ]},
  "subscriber-management": {
    "service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
    "ipv6-pools": {"ipv6-pool": [{"config": {"name": "homes6", "prefix": "2001:db8:1::/64"}}]},
    "pd-pools": {"pd-pool": [{"config": {"name": "pd", "prefix": "2001:db8:100::/40", "delegated-length": 56}}]},
    "aaa": {
      "policies": {"policy": [
        {"config": {"name": "mac", "authentication-provider": "ACCEPT_ALL", "username-format": "$mac-address$"}},
        {"config": {"name": "local-mac", "authentication-provider": "LOCAL", "username-format": "$mac-address$"}},
        {"config": {"name": "line", "authentication-provider": "ACCEPT_ALL", "username-format": "$circuit-id$"}}
      ]},
      "users": {"user": [{"config": {"username": "02:00:00:00:00:09", "ipv6-address": "2001:db8:2::99"}}]}
    },
    "subscriber-profiles": {"subscriber-profile": [
      {"config": {"name": "relayed", "aaa-policy": "mac", "service-profile": "basic"}},
      {"config": {"name": "served", "aaa-policy": "line", "service-profile": "basic", "ipv6-pool": ["homes6"], "pd-pool": ["pd"]}},
      {"config": {"name": "served-mac", "aaa-policy": "mac", "service-profile": "basic", "ipv6-pool": ["homes6"], "pd-pool": ["pd"]}},
      {"config": {"name": "statics", "aaa-policy": "local-mac", "service-profile": "basic"}}
    ]},
    "ipoe": {"profiles": {"profile": [
      {"config": {"name": "relay6", "mode": "RELAY"}, "ipv6": {"config": {"enabled": true, "server-duid": "lab-bng"}, "servers": {"server": [{"config": {"address": "2001:db8:fe:4::2"}}, {"config": {"address": "2001:db8:fe:5::2"}}]}}},
      {"config": {"name": "proxy6", "mode": "PROXY"}, "ipv6": {"config": {"enabled": true, "server-duid": "lab-bng", "client-lease": 60, "preferred-lifetime": 60, "valid-lifetime": 120, "renewal-time": 15, "rebinding-time": 45}, "servers": {"server": [{"config": {"address": "2001:db8:fe:4::2"}}, {"config": {"address": "2001:db8:fe:5::2"}}]}}},
      {"config": {"name": "relay6-insert", "mode": "RELAY"}, "ipv6": {"config": {"enabled": true, "server-duid": "lab-bng", "remote-id": "$mac-address$", "subscriber-id": "$port$:$svlan$", "client-link-layer-address": false}, "servers": {"server": [{"config": {"address": "2001:db8:fe:4::2"}}]}}},
      {"config": {"name": "server6", "mode": "SERVER"}, "ipv6": {"config": {"enabled": true, "server-duid": "lab-bng", "preferred-lifetime": 120, "valid-lifetime": 240, "dns-server": ["2001:db8::53"]}}}
    ]}}
  },
  "access": {
    "circuits": {"circuit": [
      {"config": {"id": "ac-relay6", "punt-protocol": ["DHCPV6"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "relayed", "ipoe-profile": "relay6"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 300}}]}}},
      {"config": {"id": "ac-proxy6", "punt-protocol": ["DHCPV6"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "relayed", "ipoe-profile": "proxy6"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 400}}]}}},
      {"config": {"id": "ac-untrusted6", "punt-protocol": ["DHCPV6"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "relayed", "ipoe-profile": "relay6", "untrusted": true},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 500}}]}}},
      {"config": {"id": "ac-insert6", "punt-protocol": ["DHCPV6"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "relayed", "ipoe-profile": "relay6-insert"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 600}}]}}},
      {"config": {"id": "ac-server6", "punt-protocol": ["DHCPV6"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "served", "ipoe-profile": "server6"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 700}}]}}},
      {"config": {"id": "ac-ungrouped6", "punt-protocol": ["DHCPV6"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "served-mac", "ipoe-profile": "server6"},
       "handover": {"config": {"parent-type": "PORT", "port": "access1"}, "tags": {"tag": [{"config": {"position": 1, "vid": 800}}]}}},
      {"config": {"id": "ac-static6", "punt-protocol": ["DHCPV6"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "statics", "ipoe-profile": "relay6"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 900}}]}}}
    ]},
    "resilience-groups": {"resilience-group": [
      {"config": {"name": "srg-1", "virtual-mac": "02:00:5e:00:01:01", "gateway-ipv4-address": ["10.1.1.1"], "gateway-ipv6-address": ["2001:db8:1::1"], "active-member": "up1"},
       "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}]}}
    ]}
  }
}`

var (
	gateway6  = net.ParseIP("2001:db8:1::1")
	groupLL   = net.ParseIP("fe80::5eff:fe00:101")
	kea1v6    = net.ParseIP("2001:db8:fe:4::2")
	kea2v6    = net.ParseIP("2001:db8:fe:5::2")
	keaDUID   = []byte{0, 2, 0, 0, 0, 1, 'k', 'e', 'a', '1'}
	kea2DUID  = []byte{0, 2, 0, 0, 0, 1, 'k', 'e', 'a', '2'}
	keaAddr   = net.ParseIP("2001:db8:1::100")
	keaPrefix = &net.IPNet{IP: net.ParseIP("2001:db8:100::"), Mask: net.CIDRMask(56, 128)}
	keyRelay6 = "ac-relay6/02:00:00:00:00:07"
	keyProxy6 = "ac-proxy6/02:00:00:00:00:07"
)

func relay6Rig(t *testing.T) *lab {
	t.Helper()
	return rigDoc(t, relay6Document)
}

// punt6On punts a client frame on a circuit with the tag the lab gives
// it, on the port named.
func (l *lab) punt6On(t *testing.T, acID, port string, vid uint32, c v6Frame) {
	t.Helper()
	l.p.HandlePunt("up", &cpriv1.UpFrame{
		Circuit:  &cpriv1.CircuitRef{AcId: acID, Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: port, OuterVlan: vid}}},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV6,
		Payload:  c.build(),
	})
}

// serverFrame6 is a server's Relay-reply as it reaches the uplink
// (rfc9915 18.3.10, 19.3): the inner Advertise or Reply with its IAs
// and statuses, wrapped in our level (hop, link-address the gateway,
// peer-address the client's link-local, the Interface-Id echoed) and,
// when the forward nested an LDRA, in the LDRA's level inside ours.
type serverFrame6 struct {
	typ       uint8
	src       net.IP
	serverID  []byte
	clientID  []byte
	xid       uint32
	na        bool
	pd        bool
	naAddr    net.IP
	pdPrefix  *net.IPNet
	preferred uint32
	valid     uint32
	t1, t2    uint32
	naStatus  uint16
	pdStatus  uint16
	status    *uint16
	link      net.IP
	peer      net.IP
	ldra      bool
	bare      bool
	// zero sends lifetimes 0 (18.3.4: the server ending the lease).
	zero  bool
	extra [][]byte
}

func (s serverFrame6) build() []byte {
	src := s.src
	if src == nil {
		src = kea1v6
	}
	sid := s.serverID
	if sid == nil {
		sid = keaDUID
	}
	cid := s.clientID
	if cid == nil {
		cid = duid7
	}
	xid := s.xid
	if xid == 0 {
		xid = 0xabcdef
	}
	preferred, valid := s.preferred, s.valid
	if preferred == 0 && valid == 0 && !s.zero {
		preferred, valid = 120, 180
	}
	var opts [][]byte
	if s.na {
		if s.naStatus != 0 {
			opts = append(opts, dhcpv6.IAOption(dhcpv6.OptIANA, 1, 0, 0, dhcpv6.StatusOption(s.naStatus, "none")))
		} else {
			a := s.naAddr
			if a == nil {
				a = keaAddr
			}
			opts = append(opts, dhcpv6.IAOption(dhcpv6.OptIANA, 1, s.t1, s.t2, dhcpv6.IAAddrOption(a, preferred, valid)))
		}
	}
	if s.pd {
		if s.pdStatus != 0 {
			opts = append(opts, dhcpv6.IAOption(dhcpv6.OptIAPD, 2, 0, 0, dhcpv6.StatusOption(s.pdStatus, "none")))
		} else {
			p := s.pdPrefix
			if p == nil {
				p = keaPrefix
			}
			opts = append(opts, dhcpv6.IAOption(dhcpv6.OptIAPD, 2, s.t1, s.t2, dhcpv6.IAPrefixOption(p, preferred, valid)))
		}
	}
	if s.status != nil {
		opts = append(opts, dhcpv6.StatusOption(*s.status, "status"))
	}
	if s.typ == dhcpv6.TypeAdvertise {
		opts = append(opts, dhcpv6.Option(dhcpv6.OptPreference, []byte{10}))
	}
	opts = append(opts, dhcpv6.DNSServersOption([]net.IP{net.ParseIP("2001:db8::53")}))
	opts = append(opts, s.extra...)
	inner := dhcpv6.Build(dhcpv6.Reply{Type: s.typ, XID: xid, ServerID: sid, ClientID: cid, Options: opts})
	msg := inner
	if !s.bare {
		hop := uint8(0)
		if s.ldra {
			msg = dhcpv6.RelayReply(dhcpv6.Relay{HopCount: 0, LinkAddress: net.IPv6unspecified, PeerAddress: clientLL, InterfaceID: []byte("olt 0/1")}, inner, nil)
			hop = 1
		}
		link, peer := s.link, s.peer
		if link == nil {
			link = gateway6
		}
		if peer == nil {
			peer = clientLL
		}
		msg = dhcpv6.RelayReply(dhcpv6.Relay{HopCount: hop, LinkAddress: link, PeerAddress: peer, InterfaceID: []byte("ac-relay6")}, msg, nil)
	}
	payload := dhcpv6.Datagram(src, gateway6, dhcpv6.ServerPort, dhcpv6.ServerPort, msg)
	frame := []byte{2, 0xfe, 0, 0, 0, 1, 2, 0xc0, 0, 0, 0, 1, 0x86, 0xdd}
	return append(frame, payload...)
}

// reply6 punts a server's Relay-reply as the uplink's core_interface
// arrival.
func (l *lab) reply6(t *testing.T, s serverFrame6) {
	t.Helper()
	l.p.HandlePunt("up", &cpriv1.UpFrame{
		Circuit:  &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_CoreInterface{CoreInterface: "ci-core-1"}},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV6,
		Payload:  s.build(),
	})
}

// datagram6 is an injected IPv6 payload taken apart: the addresses and
// ports, the message as parsed (its chain included) and where it went.
type datagram6 struct {
	src, dst     net.IP
	sport, dport uint16
	m            *dhcpv6.Message
	instance     string
	toCircuit    bool
	mac          string
	port         string
}

func decodeDatagram6(t *testing.T, f *cpriv1.CpFrame) datagram6 {
	t.Helper()
	p := f.GetPayload()
	if p[0]>>4 != 6 {
		t.Fatalf("payload does not start at IPv6: %x", p[0])
	}
	d := datagram6{src: net.IP(p[8:24]), dst: net.IP(p[24:40]), sport: binary.BigEndian.Uint16(p[40:42]), dport: binary.BigEndian.Uint16(p[42:44]), mac: f.GetClientMac()}
	if ni, ok := f.GetTarget().(*cpriv1.CpFrame_NetworkInstance); ok {
		d.instance = ni.NetworkInstance
	} else {
		d.toCircuit = true
		d.port = f.GetCircuit().GetVlan().GetPort()
	}
	m, err := dhcpv6.ParseMessage(p[48:])
	if err != nil {
		t.Fatalf("injected payload: %v", err)
	}
	d.m = m
	return d
}

// forwards6 is every DHCPv6 frame routed toward the core since the mark.
func (l *lab) forwards6(t *testing.T, mark int) []datagram6 {
	t.Helper()
	var out []datagram6
	for _, f := range l.inj.frames[mark:] {
		if _, ok := f.GetTarget().(*cpriv1.CpFrame_NetworkInstance); ok && f.GetProtocol() == cpriv1.Protocol_PROTOCOL_DHCPV6 {
			out = append(out, decodeDatagram6(t, f))
		}
	}
	return out
}

// toClient6 is every DHCPv6 frame injected toward a circuit since the mark.
func (l *lab) toClient6(t *testing.T, mark int) []datagram6 {
	t.Helper()
	var out []datagram6
	for _, f := range l.inj.frames[mark:] {
		if _, ok := f.GetTarget().(*cpriv1.CpFrame_Circuit); ok && f.GetProtocol() == cpriv1.Protocol_PROTOCOL_DHCPV6 {
			out = append(out, decodeDatagram6(t, f))
		}
	}
	return out
}

// bringRelayed6 brings the relayed client up: Solicit, Advertise,
// Request, Reply.
func bringRelayed6(t *testing.T, l *lab) {
	t.Helper()
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true, pd: true})
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeAdvertise, na: true, pd: true})
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRequest, mac: subMAC, serverID: keaDUID, na: true, naAddr: keaAddr, pd: true, pdPrefix: keaPrefix, xid: 0x000002})
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, na: true, pd: true, xid: 0x000002, t1: 60, t2: 96})
	if !sessionUp(l, keyRelay6) {
		t.Fatal("the relayed session did not come up")
	}
}

// bringProxied6 brings the proxied client up through kea1's offer.
func bringProxied6(t *testing.T, l *lab) {
	t.Helper()
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true, pd: true})
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeAdvertise, na: true, pd: true})
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeRequest, mac: subMAC, serverID: serverDU, na: true, naAddr: keaAddr, pd: true, pdPrefix: keaPrefix, xid: 0x000002})
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, na: true, pd: true, xid: 0x000002, t1: 60, t2: 96})
	if !sessionUp(l, keyProxy6) {
		t.Fatal("the proxied session did not come up")
	}
}

// DH6-5, DH6-138 to DH6-140, DH6-149, DH6-182, DH6-183, DH6-187,
// DH6-188, DH6-190, DH6-191, DH6-224, DH6-261 (rfc9915 19.1.1, rfc6939
// 5, rfc4649 4, rfc4580 3): our Relay-forward carries the Relay Message
// first with the client's bytes verbatim, hop-count 0, link-address and
// IP source the gateway, peer-address the client's source, the
// Interface-Id always (the circuit id), option 79 by default for a
// client's own message, Remote-ID with enterprise 66471 and
// Subscriber-ID only when their formats are set and option 79 off when
// the leaf says so; one datagram per server, 547 to 547, routed in the
// instance; never toward the circuit.
func TestRelayForwardCarriesTheGatewayAndOurOptions(t *testing.T) {
	l := relay6Rig(t)
	sol := v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true, pd: true, fqdn: "cpe.lab"}
	l.punt6On(t, "ac-relay6", "access0", 300, sol)
	fw := l.forwards6(t, 0)
	if len(fw) != 2 || len(l.toClient6(t, 0)) != 0 {
		t.Fatalf("%d forwards, %d to the client", len(fw), len(l.toClient6(t, 0)))
	}
	for i, server := range []net.IP{kea1v6, kea2v6} {
		d := fw[i]
		if !d.src.Equal(gateway6) || !d.dst.Equal(server) || d.sport != 547 || d.dport != 547 || d.instance != "" {
			t.Fatalf("forward %d addressing %+v", i, d)
		}
		if len(d.m.Relays) != 1 || d.m.Relays[0].Type != dhcpv6.TypeRelayForw || d.m.Relays[0].HopCount != 0 || !d.m.Relays[0].LinkAddress.Equal(gateway6) || !d.m.Relays[0].PeerAddress.Equal(clientLL) {
			t.Fatalf("forward %d header %+v", i, d.m.Relays[0])
		}
		r := d.m.Relays[0]
		if string(r.InterfaceID) != "ac-relay6" || !bytes.Equal(r.ClientLinkLayer, append([]byte{0, 1}, subMAC...)) || r.RemoteID != nil || r.SubscriberID != nil || len(r.Extra) != 0 {
			t.Fatalf("forward %d options %+v", i, r)
		}
		// The Relay Message is the client's bytes as received.
		inner, err := dhcpv6.Parse(sol.build())
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(r.Message, inner.Raw) || d.m.Type != dhcpv6.TypeSolicit || d.m.ClientFQDN != "cpe.lab" {
			t.Fatalf("forward %d relay message differs", i)
		}
		if binary.BigEndian.Uint16(d.m.Raw[34:36]) != dhcpv6.OptRelayMsg {
			t.Fatal("relay message not first")
		}
	}
	// The insert profile: Remote-ID and Subscriber-ID from the formats,
	// option 79 off.
	mark := len(l.inj.frames)
	l.punt6On(t, "ac-insert6", "access0", 600, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true})
	fw = l.forwards6(t, mark)
	if len(fw) != 1 {
		t.Fatalf("%d forwards from the insert circuit", len(fw))
	}
	r := fw[0].m.Relays[0]
	// The tags are the frame's own (the punt is the frame as received;
	// v6Frame tags 100 and 7).
	if binary.BigEndian.Uint32(r.RemoteID[:4]) != dhcpv6.VeesixEnterprise || string(r.RemoteIDText()) != subMAC.String() || string(r.SubscriberID) != "access0:100" || r.ClientLinkLayer != nil {
		t.Fatalf("insert options %+v", r)
	}
	if c := l.fe.counted(); c["dhcpv6-relay-options-inserted"] != 2 || l.fe.server("2001:db8:fe:4::2").forwarded != 2 || l.fe.server("2001:db8:fe:5::2").forwarded != 1 {
		t.Fatalf("counters %v", c)
	}
}

// DH6-234, DH6-237, DH6-141, DH6-142, DH6-259, DH6-260, DH6-6, DH6-131,
// DH6-164, DH6-239 (rfc6221 4, 5.2, 6.1, 6.2; rfc9915 19.1.2, 19.3):
// under SERVER an LDRA's Relay-forward is terminated: the zero
// link-address ignored, the client keyed by the frame's source MAC,
// the Reply wrapped in a Relay-reply with the header copied and the
// Interface-Id echoed, from the group's link-local to the datagram's
// source, 547 to 547, the session installed with the LDRA's
// peer-address as the client's link-local; a chain of two levels is
// wrapped twice. Under RELAY the chain is nested whole inside ours
// with hop-count plus one and the gateway as link-address (a link-local
// source), no option 79; from a GUA source the link-address is zero.
func TestLdraIsTerminatedUnderServerAndNestedUnderRelay(t *testing.T) {
	l := relay6Rig(t)
	l.punt6On(t, "ac-server6", "access0", 700, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true, pd: true, ldra: true})
	rep := l.toClient6(t, 0)
	if len(rep) != 1 || len(l.forwards6(t, 0)) != 0 {
		t.Fatalf("%d replies, %d forwards", len(rep), len(l.forwards6(t, 0)))
	}
	d := rep[0]
	if !d.src.Equal(groupLL) || !d.dst.Equal(clientLL) || d.sport != 547 || d.dport != 547 || d.mac != subMAC.String() {
		t.Fatalf("relay-reply addressing %+v", d)
	}
	if d.m.Type != dhcpv6.TypeReply || !d.m.RapidCommit || len(d.m.Relays) != 1 || d.m.Relays[0].Type != dhcpv6.TypeRelayRepl || d.m.Relays[0].HopCount != 0 || !d.m.Relays[0].LinkAddress.IsUnspecified() || !d.m.Relays[0].PeerAddress.Equal(clientLL) || string(d.m.Relays[0].InterfaceID) != "olt 0/1" || d.m.Relays[0].RemoteID != nil {
		t.Fatalf("relay-reply %+v %+v", d.m, d.m.Relays)
	}
	if !sessionUp(l, "ac-server6/02:00:00:00:00:07") || l.store.entities[0].GetIpoeSession().GetAddressing().GetIpv6NextHop() != clientLL.String() {
		t.Fatalf("session %+v", l.store.entities)
	}
	// A real LDRA sources from its own link-local: the reply goes to the
	// datagram's source, never to the peer-address.
	mark := len(l.inj.frames)
	ldraLL := net.ParseIP("fe80::1")
	served := net.ParseIP(l.store.entities[0].GetIpoeSession().GetAddressing().GetIpv6Address())
	l.punt6On(t, "ac-server6", "access0", 700, v6Frame{typ: dhcpv6.TypeRenew, mac: subMAC, serverID: serverDU, na: true, naAddr: served, ldra: true, srcIP: ldraLL})
	if rep := l.toClient6(t, mark); len(rep) != 1 || !rep[0].dst.Equal(ldraLL) || !rep[0].m.Relays[0].PeerAddress.Equal(clientLL) {
		t.Fatalf("reply to a real ldra %+v", rep)
	}
	// Two levels: a relay behind the LDRA's trusted port; the reply is
	// a Relay-reply inside a Relay-reply, outermost first.
	mark = len(l.inj.frames)
	other := net.HardwareAddr{2, 0, 0, 0, 0, 8}
	l.punt6On(t, "ac-server6", "access0", 700, v6Frame{typ: dhcpv6.TypeSolicit, mac: other, rapid: true, na: true, ldra: true, nested: 1})
	rep = l.toClient6(t, mark)
	if len(rep) != 1 || len(rep[0].m.Relays) != 2 || rep[0].m.Relays[0].HopCount != 1 || string(rep[0].m.Relays[0].InterfaceID) != "agg" || rep[0].m.Relays[1].HopCount != 0 || string(rep[0].m.Relays[1].InterfaceID) != "olt 0/1" || rep[0].m.Type != dhcpv6.TypeReply {
		t.Fatalf("nested relay-reply %+v", rep)
	}
	// RELAY: nested, hop-count plus one, our link-address and
	// Interface-Id, the LDRA's level verbatim inside, no option 79.
	mark = len(l.inj.frames)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true, ldra: true, hops: 2})
	fw := l.forwards6(t, mark)
	if len(fw) != 2 || len(fw[0].m.Relays) != 2 {
		t.Fatalf("nested forward %+v", fw)
	}
	o, i := fw[0].m.Relays[0], fw[0].m.Relays[1]
	if o.HopCount != 3 || !o.LinkAddress.Equal(gateway6) || !o.PeerAddress.Equal(clientLL) || string(o.InterfaceID) != "ac-relay6" || o.ClientLinkLayer != nil {
		t.Fatalf("our level %+v", o)
	}
	if i.HopCount != 2 || !i.LinkAddress.IsUnspecified() || string(i.InterfaceID) != "olt 0/1" || string(i.RemoteIDText()) != "DEV-1" {
		t.Fatalf("the ldra's level %+v", i)
	}
	// A GUA source: link-address zero at our level (19.1.2).
	mark = len(l.inj.frames)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeSolicit, mac: other, na: true, ldra: true, srcIP: net.ParseIP("2001:db8:9::9")})
	if fw := l.forwards6(t, mark); len(fw) != 2 || !fw[0].m.Relays[0].LinkAddress.IsUnspecified() || !fw[0].m.Relays[0].PeerAddress.Equal(net.ParseIP("2001:db8:9::9")) {
		t.Fatalf("gua source forward %+v", fw)
	}
	// The server copies the zero link-address back (9.2) and answers the
	// forward's source: the record is found by the datagram's
	// destination and the Advertise relayed to the relay's address.
	mark = len(l.inj.frames)
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeAdvertise, na: true, naStatus: dhcpv6.StatusNoAddrsAvail, clientID: append([]byte{0, 3, 0, 1}, other...), link: net.IPv6unspecified, peer: net.ParseIP("2001:db8:9::9"), ldra: true})
	if rep := l.toClient6(t, mark); len(rep) != 1 || !rep[0].dst.Equal(net.ParseIP("2001:db8:9::9")) || rep[0].dport != 547 || len(rep[0].m.Relays) != 1 {
		t.Fatalf("zero link-address reply %+v %v", rep, l.fe.counted())
	}
	if c := l.fe.counted(); c["dhcpv6-replies"] != 3 {
		t.Fatalf("counters %v", c)
	}
}

// DH6-141, DH6-186, DH6-253, DH6-259 (rfc9915 19.1.2, 7.6; rfc6221
// 6.1.2): a chain whose outermost hop-count is at the limit is dropped
// under RELAY and terminated under SERVER (no relay rule there); any
// Relay-forward on an untrusted circuit is dropped under every mode; a
// bare message on the untrusted circuit is relayed.
func TestRelayForwardAtTheHopLimitOrOnAnUntrustedCircuitIsDropped(t *testing.T) {
	l := relay6Rig(t)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true, ldra: true, hops: dhcpv6.HopCountLimit})
	l.punt6On(t, "ac-untrusted6", "access0", 500, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true, ldra: true})
	if n := len(l.inj.frames); n != 0 {
		t.Fatalf("%d frames for dropped chains", n)
	}
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true, ldra: true, hops: dhcpv6.HopCountLimit - 1})
	l.punt6On(t, "ac-untrusted6", "access0", 500, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true})
	if n := len(l.forwards6(t, 0)); n != 4 {
		t.Fatalf("%d forwards", n)
	}
	l.punt6On(t, "ac-server6", "access0", 700, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true, ldra: true, hops: dhcpv6.HopCountLimit})
	if rep := l.toClient6(t, 0); len(rep) != 1 || rep[0].m.Relays[0].HopCount != dhcpv6.HopCountLimit {
		t.Fatalf("server termination at the limit %+v", rep)
	}
	if c := l.fe.counted(); c["dhcpv6 relay dropped: hop-count at the limit"] != 1 || c["dhcpv6 relay dropped: relay-forward on an untrusted circuit"] != 1 {
		t.Fatalf("counters %v", c)
	}
}

// DH6-165, DH6-189, DH6-237, DH6-242 (rfc9915 21.18, rfc4649 5,
// rfc6221 5.3.2): the innermost relay level's Interface-Id and Remote-ID
// are the circuit id and remote id evidence of the Authenticate stage,
// opaque and exact, as text when printable and as hex otherwise; the
// username format $circuit-id$ names the subscriber by it; a bare
// message carries none.
func TestLdraIdsAreTheEvidence(t *testing.T) {
	l := relay6Rig(t)
	l.punt6On(t, "ac-server6", "access0", 700, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true, ldra: true, nested: 1})
	sc := l.sessionContext(t, "ac-server6/02:00:00:00:00:07")
	if sc.GetAuthEvidence().GetCircuitId() != "olt 0/1" || sc.GetAuthEvidence().GetRemoteId() != "DEV-1" || sc.GetUsername() != "olt 0/1" {
		t.Fatalf("evidence %+v username %q", sc.GetAuthEvidence(), sc.GetUsername())
	}
	if ev := relayEvidence(&dhcpv6.Message{ClientFQDN: "h"}); ev.CircuitID != "" || ev.Hostname != "h" {
		t.Fatalf("bare evidence %+v", ev)
	}
	m, _ := dhcpv6.ParseMessage(dhcpv6.RelayForward(0, net.IPv6unspecified, clientLL, []byte{1, 0, 0, 1}, dhcpv6.Option(dhcpv6.OptInterfaceID, []byte{0, 1, 0xff}), dhcpv6.RemoteIDOption(1, []byte{0x80})))
	if ev := relayEvidence(m); ev.CircuitID != "0001ff" || ev.RemoteID != "80" {
		t.Fatalf("hex evidence %+v", ev)
	}
	// A bare Solicit on the line-named circuit yields the empty-username
	// refusal (the #203 note).
	l.punt6On(t, "ac-server6", "access0", 700, v6Frame{typ: dhcpv6.TypeSolicit, mac: net.HardwareAddr{2, 0, 0, 0, 0, 8}, rapid: true, na: true})
	if l.fe.counted()["refused: authenticate"] != 1 {
		t.Fatalf("counters %v", l.fe.counted())
	}
}

// The Relay-reply toward an LDRA leaves from the group's link-local
// (DH6-254, DH6-257): a circuit on an ungrouped port has none the CP
// can name, so its LDRA chain is refused by name while a bare Solicit
// on it is served (rule 8a).
func TestRelayReplyNeedsAGroupLinkLocal(t *testing.T) {
	l := relay6Rig(t)
	l.punt6On(t, "ac-ungrouped6", "access1", 800, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true, ldra: true})
	if n := len(l.inj.frames); n != 0 {
		t.Fatalf("%d frames for an ungrouped ldra", n)
	}
	if l.fe.counted()["dhcpv6 relay dropped: no link-local source, the port is in no resilience group"] != 1 {
		t.Fatalf("counters %v", l.fe.counted())
	}
	l.punt6On(t, "ac-ungrouped6", "access1", 800, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true})
	if rep := l.toClient6(t, 0); len(rep) != 1 || rep[0].m.Relayed() || !rep[0].src.Equal(gateway6) {
		t.Fatalf("bare solicit on the ungrouped port %+v", rep)
	}
	// The group gone from the running tree after the forward: the
	// upstream's Relay-reply has no source and is dropped by name.
	bringRelayed6(t, l)
	mark := len(l.inj.frames)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRenew, mac: subMAC, serverID: keaDUID, na: true, naAddr: keaAddr, ldra: true, xid: 0x000003})
	if err := commitDelete(t, l.ds, "/access/resilience-groups"); err != nil {
		t.Fatal(err)
	}
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, na: true, xid: 0x000003, ldra: true})
	if len(l.toClient6(t, mark)) != 0 || l.fe.counted()["dhcpv6 relay dropped: no link-local source for the relay-reply"] != 1 {
		t.Fatalf("relay-reply without a group %v", l.fe.counted())
	}
}

// DH6-32 to DH6-44, DH6-137, DH6-223, DH6-266 (rfc9915 16, 16.13,
// 16.14, 19.1.1): under RELAY a Request naming another server is
// forwarded and under PROXY dropped; a unicast client message, a
// Relay-reply from the access side and a Request without a Server
// Identifier are dropped under both; from the core side a bare Reply
// and a Relay-forward are dropped.
func TestRelay6ValidatesByMode(t *testing.T) {
	l := relay6Rig(t)
	foreign := dhcpv6.DUID(dhcpv6.VeesixEnterprise, "other")
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRequest, mac: subMAC, serverID: foreign, na: true, naAddr: keaAddr})
	if n := len(l.forwards6(t, 0)); n != 2 {
		t.Fatalf("a request for another server was not forwarded under RELAY: %d", n)
	}
	mark := len(l.inj.frames)
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeRequest, mac: subMAC, serverID: foreign, na: true, naAddr: keaAddr})
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true, unicast: gateway6})
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRequest, mac: subMAC, na: true, naAddr: keaAddr})
	l.p.HandlePunt("up", &cpriv1.UpFrame{
		Circuit:  &cpriv1.CircuitRef{AcId: "ac-relay6", Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: 300}}},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV6,
		Payload:  serverFrame6{typ: dhcpv6.TypeReply, na: true}.build(),
	})
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, na: true, bare: true})
	l.p.HandlePunt("up", &cpriv1.UpFrame{
		Circuit:  &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_CoreInterface{CoreInterface: "ci-core-1"}},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV6,
		Payload:  v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true, ldra: true}.build(),
	})
	if n := len(l.inj.frames); n != mark {
		t.Fatalf("%d frames for dropped messages", n-mark)
	}
	want := map[string]uint64{
		"dhcpv6 relay dropped: foreign server identifier": 1,
		"dhcpv6 relay dropped: unicast client message":    1,
		"dhcpv6 relay dropped: no server identifier":      1,
		"dhcpv6 relay dropped: not a relay-reply":         2,
	}
	got := l.fe.counted()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%q counted %d, want %d (all: %v)", k, got[k], v, got)
		}
	}
	// A Relay-reply from the access side is dropped before any state
	// (the Parse accepts it: it is addressed to 547).
	payload := serverFrame6{typ: dhcpv6.TypeReply, na: true}.build()
	// Re-address the frame from the client's link-local to the group.
	copy(payload[14+8:14+24], clientLL.To16())
	copy(payload[14+24:14+40], dhcpv6.AllRelayAgentsAndServers.To16())
	msg := payload[14+48:]
	dg := dhcpv6.Datagram(clientLL, dhcpv6.AllRelayAgentsAndServers, dhcpv6.ClientPort, dhcpv6.ServerPort, msg)
	l.p.HandlePunt("up", &cpriv1.UpFrame{
		Circuit:  &cpriv1.CircuitRef{AcId: "ac-relay6", Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: 300}}},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV6,
		Payload:  append(append(append([]byte{0x33, 0x33, 0, 1, 0, 2}, subMAC...), 0x86, 0xdd), dg...),
	})
	// Two: the one above to the group's address (Parse accepts a
	// datagram to 547) and this multicast one.
	if l.fe.counted()["dhcpv6 relay dropped: relay-reply from the client side"] != 2 {
		t.Fatalf("a relay-reply from the access side: %v", l.fe.counted())
	}
}

// DH6-272, DH6-277, DH6-280, DH6-281, DH6-143 (TR-459 R-45, R-50,
// R-55, R-56; rfc9915 19.1.3): every forwarded message goes to every
// server, the Advertise is relayed to the client as a bare message from
// the gateway with the upstream's own identifier, its arms recorded as
// offered until the transaction's timeout and nothing installed; the
// Reply grants the arms with their upstream instants, binds them with
// the upstream's lifetimes under RELAY, installs the session with the
// address, the delegated prefix and the client's link-local, records the
// Dhcpv6Evidence, then relays the Reply unchanged; the same Reply again
// is an unknown transaction; the lease expires on the upstream's clock
// and the session with it; a Rebind through the new member after a
// failover is relayed from the record.
func TestRelayedReplyInstallsTheIPv6Session(t *testing.T) {
	l := relay6Rig(t)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true, pd: true, fqdn: "cpe.lab"})
	if len(l.forwards6(t, 0)) != 2 || admissions(t, l, keyRelay6) == 0 {
		t.Fatal("solicit not admitted and forwarded")
	}
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeAdvertise, na: true, pd: true})
	adv := l.toClient6(t, 2)
	if len(adv) != 1 || !adv[0].toCircuit || adv[0].mac != subMAC.String() || adv[0].m.Type != dhcpv6.TypeAdvertise || adv[0].m.Relayed() ||
		!bytes.Equal(adv[0].m.ServerID, keaDUID) || adv[0].m.Preference != 10 || !adv[0].src.Equal(groupLL) || !adv[0].dst.Equal(clientLL) || adv[0].sport != 547 || adv[0].dport != 546 {
		t.Fatalf("advertise to the client: %+v", adv)
	}
	b, held := l.alloc.Lookup(keyRelay6)
	if !held || b.NA == nil || b.NA.Bound || !b.NA.Address.Equal(keaAddr) || !bytes.Equal(b.NA.UpstreamDUID, keaDUID) || !b.NA.ReleaseAt.Equal(t0.Add(10*time.Second)) || b.PD == nil || b.PD.Prefix.String() != keaPrefix.String() {
		t.Fatalf("offered arms %+v %+v", b.NA, b.PD)
	}
	if len(l.store.entities) != 0 {
		t.Fatal("a session was installed at the advertise")
	}
	l.now = t0.Add(time.Second)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRequest, mac: subMAC, serverID: keaDUID, na: true, naAddr: keaAddr, pd: true, pdPrefix: keaPrefix, xid: 0x000002, fqdn: "cpe.lab"})
	fw := l.forwards6(t, 3)
	if len(fw) != 2 || !bytes.Equal(fw[0].m.ServerID, keaDUID) || fw[0].m.XID != 0x000002 {
		t.Fatalf("request forwards: %+v", fw)
	}
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, na: true, pd: true, xid: 0x000002, preferred: 120, valid: 180, t1: 60, t2: 96})
	rep := l.toClient6(t, 5)
	if len(rep) != 1 || rep[0].m.Type != dhcpv6.TypeReply || !bytes.Equal(rep[0].m.ServerID, keaDUID) || rep[0].m.IANA[0].Addresses[0].Valid != 180 || rep[0].m.IANA[0].T1 != 60 || len(rep[0].m.DNS) != 1 {
		t.Fatalf("reply to the client: %+v", rep)
	}
	b, _ = l.alloc.Lookup(keyRelay6)
	if !b.NA.Bound || !b.NA.ExpiresAt.Equal(l.now.Add(180*time.Second)) || !b.NA.PreferredUntil.Equal(l.now.Add(120*time.Second)) || !b.NA.RenewalAt.Equal(l.now.Add(60*time.Second)) || !b.NA.RebindingAt.Equal(l.now.Add(96*time.Second)) ||
		!b.NA.UpstreamExpiresAt.Equal(l.now.Add(180*time.Second)) || !b.NA.UpstreamRenewalAt.Equal(l.now.Add(60*time.Second)) || !b.NA.UpstreamPreferredUntil.Equal(l.now.Add(120*time.Second)) || !b.PD.Bound || b.NA.Pool != "" {
		t.Fatalf("bound arms %+v %+v", b.NA, b.PD)
	}
	if len(l.store.entities) != 1 {
		t.Fatalf("session %+v", l.store.entities)
	}
	a := l.store.entities[0].GetIpoeSession().GetAddressing()
	if a.GetIpv6Address() != keaAddr.String() || a.GetDelegatedPrefix() != keaPrefix.String() || a.GetIpv6NextHop() != clientLL.String() || a.GetIpv4Address() != "" {
		t.Fatalf("entity %+v", a)
	}
	sc := contextOf(t, l, keyRelay6)
	if sc == nil || sc.GetDhcpv6().GetProfile() != "relay6" || sc.GetDhcpv6().GetDuid() != hex.EncodeToString(duid7) || sc.GetDhcpv6().GetIaidNa() != 1 || sc.GetDhcpv6().GetIaidPd() != 2 || sc.GetDhcpv6().GetLinkLocal() != clientLL.String() || sc.GetDhcpv6().GetHostname() != "cpe.lab" || sc.GetAccessProtocol() != "IPOE" {
		t.Fatalf("context %v", sc)
	}
	// ADR 0128: the session keeps the client's message whole, its DUID
	// in it.
	if req := sc.GetDhcpv6().GetRequest(); len(req) == 0 || !bytes.Contains(req, duid7) {
		t.Fatalf("kept request %x", req)
	}
	rec := l.leaseRecords(t)[keyRelay6]
	if !bytes.Equal(rec.GetIaNa().GetUpstreamDuid(), keaDUID) || rec.GetIaPd().GetAddress() != keaPrefix.String() {
		t.Fatalf("lease record %v", rec)
	}
	// The Reply closed the transaction: the same again is unknown.
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, na: true, pd: true, xid: 0x000002})
	if l.fe.counted()["dhcpv6 reply for an unknown transaction"] != 1 {
		t.Fatalf("counters %v", l.fe.counted())
	}
	// A renewal through the record after a CP restart: the record and
	// the arms replay, the Renew is relayed with the identifier intact.
	l2 := rigOver(t, l.ds, l.j, l.redis, l.store)
	l2.now = l.now.Add(70 * time.Second)
	b2, held := l2.alloc.Lookup(keyRelay6)
	if !held || !b2.NA.Bound || !bytes.Equal(b2.NA.UpstreamDUID, keaDUID) {
		t.Fatalf("restored arms %+v", b2.NA)
	}
	l2.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRenew, mac: subMAC, serverID: keaDUID, na: true, naAddr: keaAddr, pd: true, pdPrefix: keaPrefix, xid: 0x000003})
	if fw := l2.forwards6(t, 0); len(fw) != 2 || !bytes.Equal(fw[0].m.ServerID, keaDUID) {
		t.Fatalf("renew after restart %+v", fw)
	}
	l2.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, na: true, pd: true, xid: 0x000003, t1: 60, t2: 96})
	if len(l2.toClient6(t, 2)) != 1 || len(l2.store.deletions) != 0 {
		t.Fatalf("renewal reply %d deletions", len(l2.store.deletions))
	}
	// The lease expires on the upstream's clock and the session ends.
	l2.p.Tick(l2.now.Add(181 * time.Second))
	if len(l2.store.deletions) != 1 {
		t.Fatalf("deletions %v", l2.store.deletions)
	}
}

// DH6-144 to DH6-147, DH6-263, DH6-264 (rfc9915 19.2, 7.2): the
// Relay-reply is unwrapped one level, our own, and its content sent to
// the peer-address unmodified: a Relay-reply for the LDRA from the
// group's link-local, 547 to 547, with the LDRA's level as the server
// built it; a Release's Reply and a status-only Advertise are relayed
// whatever they carry.
func TestRelayReplyIsUnwrappedOneLevelAndSentToThePeer(t *testing.T) {
	l := relay6Rig(t)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true, ldra: true})
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeAdvertise, na: true, naStatus: dhcpv6.StatusNoAddrsAvail, ldra: true})
	rep := l.toClient6(t, 0)
	if len(rep) != 1 || !rep[0].src.Equal(groupLL) || !rep[0].dst.Equal(clientLL) || rep[0].sport != 547 || rep[0].dport != 547 || rep[0].mac != subMAC.String() {
		t.Fatalf("relay-reply addressing %+v", rep)
	}
	if len(rep[0].m.Relays) != 1 || rep[0].m.Relays[0].Type != dhcpv6.TypeRelayRepl || rep[0].m.Relays[0].HopCount != 0 || string(rep[0].m.Relays[0].InterfaceID) != "olt 0/1" || rep[0].m.Type != dhcpv6.TypeAdvertise || iaStatus(rep[0].m.IANA) != dhcpv6.StatusNoAddrsAvail {
		t.Fatalf("relay-reply content %+v %+v", rep[0].m, rep[0].m.Relays)
	}
	if _, held := l.alloc.Lookup(keyRelay6); held {
		t.Fatal("a status-only advertise recorded an arm")
	}
	// The bytes between our level's Relay Message and the client are
	// the server's own.
	raw := serverFrame6{typ: dhcpv6.TypeAdvertise, na: true, naStatus: dhcpv6.StatusNoAddrsAvail, ldra: true}.build()
	outer, _ := dhcpv6.ParseMessage(raw[14+48:])
	if !bytes.Equal(rep[0].m.Raw, outer.Relays[0].Message) {
		t.Fatal("the content was modified")
	}
	// A Release's Reply: relayed, the transaction ended.
	bringRelayed6(t, l)
	mark := len(l.inj.frames)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRelease, mac: subMAC, serverID: keaDUID, na: true, naAddr: keaAddr, pd: true, pdPrefix: keaPrefix, xid: 0x000004})
	ok := uint16(dhcpv6.StatusSuccess)
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, status: &ok, xid: 0x000004})
	rep = l.toClient6(t, mark)
	if len(rep) != 1 || rep[0].m.Type != dhcpv6.TypeReply || rep[0].m.Status == nil || rep[0].m.Relayed() || rep[0].dport != 546 {
		t.Fatalf("release reply %+v", rep)
	}
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, status: &ok, xid: 0x000004})
	if l.fe.counted()["dhcpv6 reply for an unknown transaction"] != 1 {
		t.Fatalf("the release's transaction was not ended: %v", l.fe.counted())
	}
}

// ADR 0040 point 10 (DH4-56's twin): the proxy presents its own DUID
// and Preference 255 on every Advertise with the lifetimes capped and
// T1, T2 the profile's fractions, keeps which server advertised what, a
// Request naming our DUID goes upstream with that server's DUID, the
// Reply comes down under ours with the capped lease, a Renew after the
// upstream's T1 and a Release carry the lease record's upstream DUID; a
// Request for an address nobody advertised is dropped; a proxied
// binding restores across a CP restart with its upstream DUID.
func TestProxy6PresentsItsDuidAndRestoresTheUpstreams(t *testing.T) {
	l := relay6Rig(t)
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true, pd: true})
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeAdvertise, na: true, pd: true, preferred: 120, valid: 180, t1: 60, t2: 96})
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeAdvertise, src: kea2v6, serverID: kea2DUID, na: true, naAddr: net.ParseIP("2001:db8:1::150"), preferred: 120, valid: 180})
	adv := l.toClient6(t, 2)
	if len(adv) != 2 {
		t.Fatalf("%d advertises relayed", len(adv))
	}
	for _, a := range adv {
		if !bytes.Equal(a.m.ServerID, serverDU) || !a.m.HasPreference || a.m.Preference != 255 || a.m.IANA[0].Addresses[0].Valid != 60 || a.m.IANA[0].Addresses[0].Preferred != 60 || a.m.IANA[0].T1 != 15 || a.m.IANA[0].T2 != 45 {
			t.Fatalf("proxied advertise %+v %+v", a.m, a.m.IANA)
		}
	}
	if adv[0].m.IAPD[0].Prefixes[0].Valid != 60 || adv[0].m.IAPD[0].T1 != 15 {
		t.Fatalf("proxied ia_pd %+v", adv[0].m.IAPD)
	}
	// The client selects kea2's address: the Request names our DUID and
	// goes up with kea2's.
	mark := len(l.inj.frames)
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeRequest, mac: subMAC, serverID: serverDU, na: true, naAddr: net.ParseIP("2001:db8:1::150"), xid: 0x000002})
	fw := l.forwards6(t, mark)
	if len(fw) != 2 || !bytes.Equal(fw[0].m.ServerID, kea2DUID) || !bytes.Equal(fw[0].m.ClientID, duid7) {
		t.Fatalf("request forwards %+v", fw)
	}
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, src: kea2v6, serverID: kea2DUID, na: true, naAddr: net.ParseIP("2001:db8:1::150"), xid: 0x000002, preferred: 120, valid: 180, t1: 60, t2: 96})
	rep := l.toClient6(t, mark+2)
	if len(rep) != 1 || !bytes.Equal(rep[0].m.ServerID, serverDU) || rep[0].m.HasPreference || rep[0].m.IANA[0].Addresses[0].Valid != 60 || rep[0].m.IANA[0].T1 != 15 {
		t.Fatalf("proxied reply %+v", rep)
	}
	// kea1's offered prefix stays offered until the transaction's
	// timeout (the client asked for the address alone).
	b, _ := l.alloc.Lookup(keyProxy6)
	if !b.NA.Bound || !bytes.Equal(b.NA.UpstreamDUID, kea2DUID) || !b.NA.ExpiresAt.Equal(t0.Add(60*time.Second)) || !b.NA.RenewalAt.Equal(t0.Add(15*time.Second)) || !b.NA.UpstreamRenewalAt.Equal(t0.Add(60*time.Second)) || b.PD == nil || b.PD.Bound {
		t.Fatalf("proxied arm %+v %+v", b.NA, b.PD)
	}
	if !sessionUp(l, keyProxy6) {
		t.Fatal("the proxied session did not install")
	}
	// A Request for an address nobody advertised: dropped.
	mark = len(l.inj.frames)
	other := net.HardwareAddr{2, 0, 0, 0, 0, 8}
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeRequest, mac: other, serverID: serverDU, na: true, naAddr: net.ParseIP("2001:db8:1::199")})
	if len(l.inj.frames) != mark || l.fe.counted()["dhcpv6 relay dropped: request for an address no upstream advertised"] != 1 {
		t.Fatalf("an unadvertised request %v", l.fe.counted())
	}
	// After the restart: the arm with its upstream DUID; a Release goes
	// up under kea2's DUID.
	l2 := rigOver(t, l.ds, l.j, l.redis, l.store)
	l2.now = t0.Add(5 * time.Second)
	b2, held := l2.alloc.Lookup(keyProxy6)
	if !held || !b2.NA.Bound || !bytes.Equal(b2.NA.UpstreamDUID, kea2DUID) {
		t.Fatalf("restored arm %+v", b2.NA)
	}
	l2.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeRelease, mac: subMAC, serverID: serverDU, na: true, naAddr: net.ParseIP("2001:db8:1::150"), xid: 0x000005})
	fw = l2.forwards6(t, 0)
	if len(fw) != 2 || !bytes.Equal(fw[0].m.ServerID, kea2DUID) || fw[0].m.Type != dhcpv6.TypeRelease {
		t.Fatalf("release after restart %+v", fw)
	}
	if len(l2.store.deletions) != 1 {
		t.Fatalf("the release did not end the session: %v", l2.store.deletions)
	}
	// Its Reply comes down under our DUID.
	ok := uint16(dhcpv6.StatusSuccess)
	l2.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, src: kea2v6, serverID: kea2DUID, status: &ok, xid: 0x000005})
	if rep := l2.toClient6(t, 2); len(rep) != 1 || !bytes.Equal(rep[0].m.ServerID, serverDU) {
		t.Fatalf("release reply %+v", rep)
	}
}

// ADR 0040 point 10 (DH4-57, DH4-58's twins): under PROXY the client
// lease is client-lease capped at the upstream's remaining valid
// lifetime and the preferred lifetime at both the valid one and the
// upstream's remaining preferred lifetime; a Renew before the
// upstream's T1 is answered locally from the record with the capped,
// shrinking lifetimes and nothing goes upstream; after T1 it is
// forwarded with the upstream's DUID and the Reply refreshes the
// binding; an Information-request is answered locally under PROXY and
// forwarded under RELAY, a Confirm forwarded under both.
func TestProxy6CapsTheClientLeaseAndRenewsLocallyUntilT1(t *testing.T) {
	l := relay6Rig(t)
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true})
	// The upstream grants 40 s valid, 30 s preferred: both under the
	// client lease, so they cap it.
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeAdvertise, na: true, preferred: 30, valid: 40})
	adv := l.toClient6(t, 2)
	if adv[0].m.IANA[0].Addresses[0].Valid != 40 || adv[0].m.IANA[0].Addresses[0].Preferred != 30 || adv[0].m.IANA[0].T1 != 15 || adv[0].m.IANA[0].T2 != 24 {
		t.Fatalf("capped advertise %+v", adv[0].m.IANA)
	}
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeRequest, mac: subMAC, serverID: serverDU, na: true, naAddr: keaAddr, xid: 0x000002})
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, na: true, xid: 0x000002, preferred: 120, valid: 180, t1: 60})
	b, _ := l.alloc.Lookup(keyProxy6)
	if !b.NA.ExpiresAt.Equal(t0.Add(60*time.Second)) || !b.NA.PreferredUntil.Equal(t0.Add(60*time.Second)) || !b.NA.UpstreamRenewalAt.Equal(t0.Add(60*time.Second)) {
		t.Fatalf("bound arm %+v", b.NA)
	}
	// Before T1: local, capped at the remaining upstream lifetimes.
	l.now = t0.Add(20 * time.Second)
	mark := len(l.inj.frames)
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeRenew, mac: subMAC, serverID: serverDU, na: true, naAddr: keaAddr, xid: 0x000003})
	rep := l.toClient6(t, mark)
	if len(rep) != 1 || len(l.forwards6(t, mark)) != 0 || rep[0].m.Type != dhcpv6.TypeReply || !bytes.Equal(rep[0].m.ServerID, serverDU) {
		t.Fatalf("local renew %+v, %d forwards", rep, len(l.forwards6(t, mark)))
	}
	if rep[0].m.IANA[0].Addresses[0].Valid != 60 || rep[0].m.IANA[0].Addresses[0].Preferred != 60 || rep[0].m.IANA[0].T1 != 15 {
		t.Fatalf("local renew lifetimes %+v", rep[0].m.IANA)
	}
	// Near the upstream's preferred end the preferred cap shrinks.
	l.now = t0.Add(50 * time.Second)
	mark = len(l.inj.frames)
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeRenew, mac: subMAC, serverID: serverDU, na: true, naAddr: keaAddr, xid: 0x000004})
	rep = l.toClient6(t, mark)
	if len(rep) != 1 || rep[0].m.IANA[0].Addresses[0].Valid != 60 || rep[0].m.IANA[0].Addresses[0].Preferred != 60 {
		t.Fatalf("local renew near T1 %+v", rep[0].m.IANA)
	}
	if c := l.fe.counted(); c["dhcpv6-proxy-answered-locally"] != 2 {
		t.Fatalf("counters %v", c)
	}
	// After T1: forwarded with the upstream's DUID, the Reply refreshes.
	l.now = t0.Add(61 * time.Second)
	mark = len(l.inj.frames)
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeRenew, mac: subMAC, serverID: serverDU, na: true, naAddr: keaAddr, xid: 0x000005})
	fw := l.forwards6(t, mark)
	if len(fw) != 2 || !bytes.Equal(fw[0].m.ServerID, keaDUID) || len(l.toClient6(t, mark)) != 0 {
		t.Fatalf("renew after T1 %+v", fw)
	}
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, na: true, xid: 0x000005, preferred: 120, valid: 180, t1: 60})
	rep = l.toClient6(t, mark)
	b, _ = l.alloc.Lookup(keyProxy6)
	if len(rep) != 1 || !bytes.Equal(rep[0].m.ServerID, serverDU) || !b.NA.UpstreamRenewalAt.Equal(l.now.Add(60*time.Second)) || !b.NA.ExpiresAt.Equal(l.now.Add(60*time.Second)) {
		t.Fatalf("refreshed %+v %+v", rep, b.NA)
	}
	// Information-request: local under PROXY, forwarded under RELAY;
	// Confirm forwarded under both.
	mark = len(l.inj.frames)
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeInfoRequest, mac: subMAC, xid: 0x000006})
	if rep := l.toClient6(t, mark); len(rep) != 1 || len(l.forwards6(t, mark)) != 0 || rep[0].m.Type != dhcpv6.TypeReply {
		t.Fatalf("proxied information-request %+v", rep)
	}
	mark = len(l.inj.frames)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeInfoRequest, mac: subMAC, xid: 0x000007})
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeConfirm, mac: subMAC, na: true, naAddr: keaAddr, xid: 0x000008})
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeConfirm, mac: subMAC, na: true, naAddr: keaAddr, xid: 0x000009})
	if fw := l.forwards6(t, mark); len(fw) != 6 || len(l.toClient6(t, mark)) != 0 {
		t.Fatalf("information-request and confirm forwards %d", len(fw))
	}
}

// ADR 0040 point 10: when the upstream stops answering renewals after
// its T1, the retransmitted Renew is answered locally with the
// shrinking lifetimes as well as forwarded, until the remaining
// upstream lifetime is at or below the floor, when the arm is answered
// with lifetimes 0, freed, and the session narrows or ends; an upstream
// Reply with lifetimes 0 ends the arm with Lost Service.
func TestProxy6ShrinksThenRetiresWhenTheUpstreamIsSilent(t *testing.T) {
	l := relay6Rig(t)
	bringProxied6(t, l)
	// Redis's clock moves with the lab's throughout (pass): the silence
	// is read from a record after its timeout, which a record that
	// ended with the timeout never showed.
	at := func(s int) { l.pass(t0.Add(time.Duration(s) * time.Second).Sub(l.now)) }
	// After T1, forwarded and unanswered.
	at(61)
	mark := len(l.inj.frames)
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeRenew, mac: subMAC, serverID: serverDU, na: true, naAddr: keaAddr, pd: true, pdPrefix: keaPrefix, xid: 0x000005})
	if len(l.forwards6(t, mark)) != 2 || len(l.toClient6(t, mark)) != 0 {
		t.Fatal("the first renew after T1 was answered locally")
	}
	// The retransmission after the timeout: local with the remaining
	// lifetimes, and forwarded again.
	at(72)
	mark = len(l.inj.frames)
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeRenew, mac: subMAC, serverID: serverDU, na: true, naAddr: keaAddr, pd: true, pdPrefix: keaPrefix, xid: 0x000005})
	rep := l.toClient6(t, mark)
	if len(rep) != 1 || len(l.forwards6(t, mark)) != 2 || rep[0].m.IANA[0].Addresses[0].Valid != 60 || rep[0].m.IANA[0].Addresses[0].Preferred != 48 {
		t.Fatalf("shrinking renew %+v, %d forwards", rep, len(l.forwards6(t, mark)))
	}
	// The client's next renewal, at its new T1: the silence is no
	// longer on record, so it is forwarded and not answered. Its
	// retransmission, REN_TIMEOUT later, is: the remaining valid
	// lifetime (180 s from t0) now drives the cap below the client
	// lease.
	at(130)
	mark = len(l.inj.frames)
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeRenew, mac: subMAC, serverID: serverDU, na: true, naAddr: keaAddr, pd: true, pdPrefix: keaPrefix, xid: 0x000006})
	if len(l.forwards6(t, mark)) != 2 || len(l.toClient6(t, mark)) != 0 {
		t.Fatal("a new renewal was answered locally from a record that had ended")
	}
	at(141)
	mark = len(l.inj.frames)
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeRenew, mac: subMAC, serverID: serverDU, na: true, naAddr: keaAddr, pd: true, pdPrefix: keaPrefix, xid: 0x000006})
	if rep := l.toClient6(t, mark); len(rep) != 1 || rep[0].m.IANA[0].Addresses[0].Valid != 39 || rep[0].m.IANA[0].Addresses[0].Preferred != 39 || rep[0].m.IAPD[0].Prefixes[0].Valid != 39 {
		t.Fatalf("capped renew %+v", rep)
	}
	// At the floor: lifetimes 0, the arms freed, the session ends.
	at(155)
	mark = len(l.inj.frames)
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeRenew, mac: subMAC, serverID: serverDU, na: true, naAddr: keaAddr, pd: true, pdPrefix: keaPrefix, xid: 0x000007})
	rep = l.toClient6(t, mark)
	if len(rep) != 1 || rep[0].m.IANA[0].Addresses[0].Valid != 0 || rep[0].m.IAPD[0].Prefixes[0].Valid != 0 {
		t.Fatalf("retired renew %+v", rep)
	}
	if _, held := l.alloc.Lookup(keyProxy6); held || len(l.store.deletions) != 1 {
		t.Fatalf("arms held %v, deletions %d", held, len(l.store.deletions))
	}
	if c := l.fe.counted(); c["dhcpv6-proxy-retired"] != 1 || l.fe.server("2001:db8:fe:4::2").timeouts == 0 {
		t.Fatalf("counters %v", c)
	}
	// An upstream Reply with lifetimes 0 for a bound arm: Lost Service.
	bringRelayed6(t, l)
	mark = len(l.inj.frames)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRenew, mac: subMAC, serverID: keaDUID, na: true, naAddr: keaAddr, pd: true, pdPrefix: keaPrefix, xid: 0x000008})
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, na: true, pd: true, xid: 0x000008, zero: true})
	if rep := l.toClient6(t, mark); len(rep) != 1 || rep[0].m.IANA[0].Addresses[0].Valid != 0 {
		t.Fatalf("lifetimes 0 reply %+v", rep)
	}
	// The second ending of the test (the Release above was the first);
	// the cause is the routine's log line and the accounting block.
	if _, held := l.alloc.Lookup(keyRelay6); held || len(l.store.deletions) != 2 || l.fe.counted()["sessions-ended"] != 2 {
		t.Fatalf("lost service: held %v, deletions %d, %v", held, len(l.store.deletions), l.fe.counted())
	}
}

// DH6-121, DH6-123 (rfc9915 18.3.7, 18.3.8; TR-459 4.5.35): a Release
// is forwarded to every server and the named arms freed, the session
// ending with User Request when none remains; a Decline is forwarded
// and the IA_NA arm freed, User Error; under PROXY both carry the
// upstream's DUID; the upstream's Reply to either is relayed.
func TestRelay6ReleaseAndDeclineAreForwardedThenEnded(t *testing.T) {
	l := relay6Rig(t)
	bringRelayed6(t, l)
	mark := len(l.inj.frames)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRelease, mac: subMAC, serverID: keaDUID, na: true, naAddr: keaAddr, xid: 0x000005})
	if fw := l.forwards6(t, mark); len(fw) != 2 || fw[0].m.Type != dhcpv6.TypeRelease {
		t.Fatalf("release forwards %+v", fw)
	}
	b, held := l.alloc.Lookup(keyRelay6)
	if !held || b.NA != nil || b.PD == nil || len(l.store.deletions) != 0 {
		t.Fatalf("release of the IA_NA alone: %+v %+v %d deletions", b.NA, b.PD, len(l.store.deletions))
	}
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRelease, mac: subMAC, serverID: keaDUID, pd: true, pdPrefix: keaPrefix, xid: 0x000006})
	if _, held := l.alloc.Lookup(keyRelay6); held || len(l.store.deletions) != 1 || l.fe.counted()["sessions-ended"] != 1 {
		t.Fatalf("the last release did not end the session: %v", l.fe.counted())
	}
	bringProxied6(t, l)
	mark = len(l.inj.frames)
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeDecline, mac: subMAC, serverID: serverDU, na: true, naAddr: keaAddr, xid: 0x000007})
	fw := l.forwards6(t, mark)
	if len(fw) != 2 || fw[0].m.Type != dhcpv6.TypeDecline || !bytes.Equal(fw[0].m.ServerID, keaDUID) {
		t.Fatalf("decline forwards %+v", fw)
	}
	b, held = l.alloc.Lookup(keyProxy6)
	if !held || b.NA != nil || b.PD == nil || l.fe.counted()["dhcpv6-declines"] != 1 {
		t.Fatalf("decline narrowed %+v %+v", b.NA, b.PD)
	}
	ok := uint16(dhcpv6.StatusSuccess)
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, status: &ok, xid: 0x000007})
	if rep := l.toClient6(t, mark); len(rep) != 1 || !bytes.Equal(rep[0].m.ServerID, serverDU) {
		t.Fatalf("decline reply %+v", rep)
	}
}

// ADR 0040 point 7 (DH4-63's twin): a static IPv6 address the local
// user carries is counted and never applied under RELAY; the forward is
// the client's bytes and the Reply's address is the upstream's.
func TestFramedIPv6IsCountedAndTheUpstreamsKept(t *testing.T) {
	l := relay6Rig(t)
	user := net.HardwareAddr{2, 0, 0, 0, 0, 9}
	l.punt6On(t, "ac-static6", "access0", 900, v6Frame{typ: dhcpv6.TypeSolicit, mac: user, na: true})
	if fw := l.forwards6(t, 0); len(fw) != 2 || len(fw[0].m.IANA[0].Addresses) != 0 {
		t.Fatalf("forwards %+v", fw)
	}
	if l.fe.counted()["framed address ignored under relay"] != 1 {
		t.Fatalf("counters %v", l.fe.counted())
	}
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeAdvertise, clientID: append([]byte{0, 3, 0, 1}, user...), na: true})
	l.punt6On(t, "ac-static6", "access0", 900, v6Frame{typ: dhcpv6.TypeRequest, mac: user, serverID: keaDUID, na: true, naAddr: keaAddr, xid: 0x000002})
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, clientID: append([]byte{0, 3, 0, 1}, user...), na: true, xid: 0x000002})
	if len(l.store.entities) != 1 || l.store.entities[0].GetIpoeSession().GetAddressing().GetIpv6Address() != keaAddr.String() {
		t.Fatalf("session %+v", l.store.entities)
	}
}

// DH6-266, DH4-38's twin: a Relay-reply whose link-address is not one
// of our gateways, one for no transaction and one whose Client
// Identifier is not the record's are dropped and counted; a reply the
// codec cannot read is counted.
func TestRelay6RefusesAForeignOrUnknownReply(t *testing.T) {
	l := relay6Rig(t)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true})
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeAdvertise, na: true, link: net.ParseIP("2001:db8:9::1")})
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeAdvertise, na: true, xid: 0x000099})
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeAdvertise, na: true, clientID: []byte{0, 3, 0, 1, 1, 1, 1, 1, 1, 1}})
	l.p.HandlePunt("up", &cpriv1.UpFrame{Circuit: &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_CoreInterface{CoreInterface: "ci-core-1"}}, Protocol: cpriv1.Protocol_PROTOCOL_DHCPV6, Payload: []byte{1, 2, 3}})
	if n := len(l.toClient6(t, 0)); n != 0 {
		t.Fatalf("%d replies relayed", n)
	}
	want := map[string]uint64{
		"dhcpv6 relay dropped: relay-reply for a foreign link-address":       1,
		"dhcpv6 reply for an unknown transaction":                            1,
		"dhcpv6 relay dropped: client identifier is not the transaction's":   1,
		"dhcpv6 unparseable reply":                                           1,
		"dhcpv6 relay dropped: unexpected message type from the server side": 0,
	}
	got := l.fe.counted()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%q counted %d, want %d (all: %v)", k, got[k], v, got)
		}
	}
	// A Reconfigure from the server side is dropped by type.
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReconfigure})
	if l.fe.counted()["dhcpv6 relay dropped: unexpected message type from the server side"] != 1 {
		t.Fatalf("counters %v", l.fe.counted())
	}
}

// The per-server counters (DH4-64's twin): the forwards, the replies,
// the instant of the last reply and the timeouts, the last counted when
// a key's next transaction finds the previous one unanswered past the
// timeout.
func TestRelay6PerServerCounters(t *testing.T) {
	l := relay6Rig(t)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true})
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeAdvertise, na: true})
	l.pass(11 * time.Second)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true})
	s4, s5 := l.fe.server("2001:db8:fe:4::2"), l.fe.server("2001:db8:fe:5::2")
	if s4.forwarded != 2 || s5.forwarded != 2 || s4.replies != 1 || !s4.lastReply.Equal(t0) || s5.timeouts != 1 || s4.timeouts != 0 || l.fe.counted()["dhcpv6-relayed-advertises"] != 1 {
		t.Fatalf("servers %+v %+v, counters %v", s4, s5, l.fe.counted())
	}
	tree, err := l.state(t, ipoeRoot)
	if err != nil {
		t.Fatal(err)
	}
	if got := leafOf(tree, "/subscriber-management/ipoe/profiles/profile[name=relay6]/ipv6/servers/server[address=2001:db8:fe:5::2]/state/counters/timeouts"); got != "1" {
		t.Fatalf("the ipv6 server's timeouts in the tree: %q", got)
	}
}

// DH6-240 (rfc6221 5.3.1): a Relay-forward whose UDP payload would
// exceed the 1232 octet budget is dropped and logged, the attempt
// abandoned.
func TestRelayForwardOverTheBudgetIsDropped(t *testing.T) {
	l := relay6Rig(t)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true, pad: 1200})
	if len(l.inj.frames) != 0 || l.fe.counted()["dhcpv6 relay-forward too large"] != 1 || inFlight(t, l, keyRelay6) {
		t.Fatalf("budget: %d frames, %v", len(l.inj.frames), l.fe.counted())
	}
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true, pad: 1100})
	if len(l.forwards6(t, 0)) != 2 {
		t.Fatal("a forward inside the budget was dropped")
	}
}

// The ipv6 container's relay leaves and the dhcpv6-mode verifier (ADR
// 0040 points 8 and 10): a RELAY or PROXY profile needs a server, a
// SERVER profile none; client-lease under PROXY only; the formats
// expand to portable variables; a disabled ipv6 container is not held
// to any of it.
func TestIpv6RelayLeavesAndVerifiers(t *testing.T) {
	cases := []struct {
		name, mode, ipv6, want string
		servers                bool
	}{
		{"relay without a server", "RELAY", `"enabled": true, "server-duid": "x"`, "needs at least one dhcpv6 server", false},
		{"server with a server", "SERVER", `"enabled": true, "server-duid": "x"`, "names dhcpv6 servers it never relays to", true},
		{"proxy without a client lease", "PROXY", `"enabled": true, "server-duid": "x"`, "needs client-lease under ipv6", true},
		{"relay with a client lease", "RELAY", `"enabled": true, "server-duid": "x", "client-lease": 60`, "client-lease applies to mode PROXY only", true},
		{"bad format", "RELAY", `"enabled": true, "server-duid": "x", "remote-id": "$nope$"`, "unknown variable", true},
		{"disabled is not held", "RELAY", `"enabled": false, "server-duid": "x"`, "", false},
		{"proxy", "PROXY", `"enabled": true, "server-duid": "x", "client-lease": 60, "subscriber-id": "$circuit$", "client-link-layer-address": false, "transaction-timeout": 3`, "", true},
	}
	for _, c := range cases {
		doc := strings.Replace(families(`"enabled": true, "address-model": "CONNECTED_SUBNET"`, c.ipv6), `"mode": "SERVER"`, `"mode": "`+c.mode+`"`, 1)
		if c.servers {
			// The servers list sits beside the family's config (the
			// list that replaced the leaf-list, osvbng-ipoe 0.9.0).
			doc = strings.Replace(doc, `"ipv6": {"config": {`+c.ipv6+`}}`, `"ipv6": {"config": {`+c.ipv6+`}, "servers": {"server": [{"config": {"address": "2001:db8::9"}}]}}`, 1)
		}
		if c.mode != "SERVER" {
			ipv4 := `"address-model": "CONNECTED_SUBNET"`
			if c.mode == "PROXY" {
				ipv4 += `, "client-lease": 60`
			}
			doc = strings.Replace(doc, `"address-model": "CONNECTED_SUBNET"}}`, ipv4+`}, "servers": {"server": [{"config": {"address": "10.9.9.9"}}]}}`, 1)
		}
		err := commit(t, start(t), doc)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: want %q, got %v", c.name, c.want, err)
		}
	}
	// The rendered Delivery: the servers, the timeout, the formats, the
	// leaf's default and the group's link-local per port.
	l := relay6Rig(t)
	d, reason := l.fe.delivery("ac-insert6")
	if reason != "" || len(d.V6.Servers) != 1 || d.V6.TransactionTimeout != 10*time.Second || d.V6.RemoteIDFormat != "$mac-address$" || d.V6.ClientLinkLayer || !d.V6.GatewayLinkLocal.Equal(groupLL) {
		t.Fatalf("delivery %+v %q", d.V6, reason)
	}
	d, _ = l.fe.delivery("ac-proxy6")
	if !d.V6.ClientLinkLayer || d.V6.ClientLease != 60 {
		t.Fatalf("proxy delivery %+v", d.V6)
	}
	d, _ = l.fe.delivery("ac-ungrouped6")
	if d.V6.GatewayLinkLocal != nil {
		t.Fatalf("ungrouped delivery has a link-local %v", d.V6.GatewayLinkLocal)
	}
	if !l.fe.ownsGateway(gateway6) || l.fe.ownsGateway(net.ParseIP("2001:db8:9::1")) {
		t.Fatal("ownsGateway for ipv6")
	}
}

// The relay refuses the frame when the transaction store or the CPRi
// is away, counts an install the server refuses and a forward the UP
// refuses, and holds the key's lock as the SERVER path does.
func TestRelay6RefusesWhenTheStoreOrTheCpriIsAway(t *testing.T) {
	l := relay6Rig(t)
	live := l.fe.tx6
	l.fe.tx6 = deadStore()
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true})
	if len(l.inj.frames) != 0 || l.fe.counted()["refused: transaction store"] != 1 || inFlight(t, l, keyRelay6) {
		t.Fatalf("store away: %d frames %v", len(l.inj.frames), l.fe.counted())
	}
	l.fe.tx6 = live
	l.inj.err = errNoTransaction
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true})
	if l.fe.counted()["dhcpv6-forward-failures"] != 2 {
		t.Fatalf("cpri away: %v", l.fe.counted())
	}
	l.inj.err = nil
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeAdvertise, na: true})
	l.inj.err = errNoTransaction
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeAdvertise, na: true})
	if l.fe.counted()["inject-failures"] != 1 {
		t.Fatalf("delivery refused: %v", l.fe.counted())
	}
	l.inj.err = nil
	l.fe.tx6 = deadStore()
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeAdvertise, na: true})
	if l.fe.counted()["refused: transaction store"] != 2 {
		t.Fatalf("reply with the store away: %v", l.fe.counted())
	}
	l.fe.tx6 = live
	// The server's journal refusing the install.
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRequest, mac: subMAC, serverID: keaDUID, na: true, naAddr: keaAddr, xid: 0x000002})
	l.store.applyErr = errNoTransaction
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, na: true, xid: 0x000002})
	if l.fe.counted()["install-failures"] != 1 {
		t.Fatalf("install refused: %v", l.fe.counted())
	}
	l.store.applyErr = nil
	// A Reply for a profile whose circuit lost its profile meanwhile.
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRequest, mac: subMAC, serverID: keaDUID, na: true, naAddr: keaAddr, xid: 0x000003})
	if err := commitDelete(t, l.ds, "/access/circuits/circuit[id=ac-relay6]/config/ipoe-profile"); err != nil {
		t.Fatal(err)
	}
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, na: true, xid: 0x000003})
	if l.fe.counted()["refused: circuit has no ipoe-profile"] != 1 {
		t.Fatalf("reply without a profile: %v", l.fe.counted())
	}
}

// The gate on a relayed DHCPv6 admission (ADR 0040 point 11): a member
// without the server CPRi or without ipv6 refuses the Solicit by name
// before any forward.
func TestRelay6GateRefusesByName(t *testing.T) {
	l := relay6Rig(t)
	l.store.noServerCpri = true
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true})
	l.store.noServerCpri, l.store.noIpv6 = false, true
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true})
	if n := len(l.inj.frames); n != 0 {
		t.Fatalf("%d forwards past the gate", n)
	}
	if c := l.fe.counted(); c["refused: server cpri not advertised"] != 1 || c["refused: ipv6 or nd offload not advertised"] != 1 {
		t.Fatalf("counters %v", c)
	}
	// The pipeline core names no protocol: the Allocator's IPv6 grant
	// is the one addition (internal/arch holds the rule).
	var _ pipeline.Allocator = l.alloc
}

// sessionUp reports the key's session as the pipeline holds it (the
// fake store's HasEntity lets a past deletion outweigh a later apply,
// which the reinstall cases here produce).
func sessionUp(l *lab, key string) bool {
	for _, s := range l.p.Sessions("IPOE") {
		if s.Key == key {
			return true
		}
	}
	return false
}

// DH6-272, DH6-277, DH6-280 (TR-459 R-45, R-50, R-55; ADR 0039 point 5
// carried over): every forwarded message, a Solicit, a Request, a
// Renew and a Release alike, goes to every configured server as one
// datagram from the gateway routed in the circuit's instance, and
// nothing goes back on the circuit.
func TestEveryRelay6RequestGoesToEveryServer(t *testing.T) {
	l := relay6Rig(t)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true})
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRequest, mac: subMAC, serverID: keaDUID, na: true, naAddr: keaAddr, xid: 2})
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRenew, mac: subMAC, serverID: keaDUID, na: true, naAddr: keaAddr, xid: 3})
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRelease, mac: subMAC, serverID: keaDUID, na: true, naAddr: keaAddr, xid: 4})
	fw := l.forwards6(t, 0)
	if len(fw) != 8 || len(l.toClient6(t, 0)) != 0 {
		t.Fatalf("%d forwards, %d to the circuit", len(fw), len(l.toClient6(t, 0)))
	}
	for i, d := range fw {
		want := kea1v6
		if i%2 == 1 {
			want = kea2v6
		}
		if !d.dst.Equal(want) || !d.src.Equal(gateway6) || d.instance != "" || d.m.Type != []uint8{dhcpv6.TypeSolicit, dhcpv6.TypeRequest, dhcpv6.TypeRenew, dhcpv6.TypeRelease}[i/2] {
			t.Fatalf("forward %d: %+v", i, d)
		}
	}
	if l.fe.server("2001:db8:fe:4::2").forwarded != 4 || l.fe.server("2001:db8:fe:5::2").forwarded != 4 {
		t.Fatalf("servers %+v %+v", l.fe.server("2001:db8:fe:4::2"), l.fe.server("2001:db8:fe:5::2"))
	}
}

// DH6-137 (rfc9915 19, 19.1.1): a relay forwards a message it is not
// the target of, whatever its type: an Information-request and a
// Confirm under RELAY, a Request naming another server's DUID; nothing
// is answered locally under RELAY.
func TestRelay6ForwardsWhatItIsNotTheTargetOf(t *testing.T) {
	l := relay6Rig(t)
	ok := uint16(dhcpv6.StatusSuccess)
	// One exchange at a time: a key holds one transaction (a new one
	// replaces the previous), as a client runs one at a time.
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeInfoRequest, mac: subMAC, xid: 1})
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, xid: 1})
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeConfirm, mac: subMAC, na: true, naAddr: keaAddr, xid: 2})
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, status: &ok, xid: 2})
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRequest, mac: subMAC, serverID: dhcpv6.DUID(dhcpv6.VeesixEnterprise, "other"), na: true, naAddr: keaAddr, xid: 3})
	fw := l.forwards6(t, 0)
	if len(fw) != 6 || fw[0].m.Type != dhcpv6.TypeInfoRequest || fw[2].m.Type != dhcpv6.TypeConfirm || fw[4].m.Type != dhcpv6.TypeRequest {
		t.Fatalf("%d forwards: %+v", len(fw), fw)
	}
	// Their Replies came back and were relayed as they are; nothing was
	// answered locally.
	if rep := l.toClient6(t, 0); len(rep) != 2 || rep[0].m.XID != 1 || rep[1].m.Status == nil || l.fe.counted()["dhcpv6-relayed-replies"] != 2 {
		t.Fatalf("relayed replies %+v %v", rep, l.fe.counted())
	}
}

// ADR 0145 (rfc9915 16, 19.1.1; rfc8415 18.2.4, 18.2.7, 21.12): a bound
// client that honours an upstream's Server Unicast option renews and
// releases from its leased address to the server's own. Under RELAY
// the message is forwarded to every server with the datagram's source
// as the peer-address, the Reply returns to that address, the
// session's next hop stays the link-local it was bound with, and a
// Release ends the session. To an address that is none of the
// circuit's servers, and under PROXY, it is discarded.
func TestRelay6ForwardsAMessageUnicastToOneOfItsServers(t *testing.T) {
	l := relay6Rig(t)
	bringRelayed6(t, l)
	nextHop := func() string {
		return l.store.entities[len(l.store.entities)-1].GetIpoeSession().GetAddressing().GetIpv6NextHop()
	}
	if nextHop() != clientLL.String() {
		t.Fatalf("next hop before the renewal %q", nextHop())
	}
	mark := len(l.inj.frames)
	renew := v6Frame{typ: dhcpv6.TypeRenew, mac: subMAC, serverID: keaDUID, na: true, naAddr: keaAddr, pd: true, pdPrefix: keaPrefix, xid: 0x000010, unicast: kea1v6, srcIP: keaAddr}
	l.punt6On(t, "ac-relay6", "access0", 300, renew)
	fw := l.forwards6(t, mark)
	if len(fw) != 2 || fw[0].m.Type != dhcpv6.TypeRenew || !fw[0].m.Relays[0].PeerAddress.Equal(keaAddr) || !fw[0].dst.Equal(kea1v6) || !fw[1].dst.Equal(kea2v6) {
		t.Fatalf("a renew unicast to kea1 was not forwarded to both servers from the leased address: %+v", fw)
	}
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, na: true, pd: true, xid: 0x000010, t1: 60, t2: 96, peer: keaAddr})
	rep := l.toClient6(t, mark)
	if len(rep) != 1 || rep[0].m.Type != dhcpv6.TypeReply || !rep[0].dst.Equal(keaAddr) || rep[0].mac != subMAC.String() {
		t.Fatalf("the renew's reply was not delivered to the leased address: %+v", rep)
	}
	// To a global destination the source is the gateway's global
	// address, not the group's link-local (Delivery.ReplySource).
	if !rep[0].src.Equal(gateway6) {
		t.Fatalf("a reply to the leased address left from %s", rep[0].src)
	}
	if nextHop() != clientLL.String() {
		t.Fatalf("a unicast renewal moved the session's next hop to %q", nextHop())
	}

	// None of the circuit's servers, and a proxied circuit: discarded.
	mark = len(l.inj.frames)
	stray := renew
	stray.unicast, stray.xid = net.ParseIP("2001:db8:fe:9::2"), 0x000011
	l.punt6On(t, "ac-relay6", "access0", 300, stray)
	proxied := renew
	proxied.serverID, proxied.xid = serverDU, 0x000012
	l.punt6On(t, "ac-proxy6", "access0", 400, proxied)
	if n := len(l.inj.frames) - mark; n != 0 || l.fe.counted()["dhcpv6 relay dropped: unicast client message"] != 2 {
		t.Fatalf("%d frames for unicast messages nobody relays, counted %v", n, l.fe.counted())
	}

	// The Release, by unicast: forwarded, and the session ends now.
	mark = len(l.inj.frames)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRelease, mac: subMAC, serverID: keaDUID, na: true, naAddr: keaAddr, pd: true, pdPrefix: keaPrefix, xid: 0x000013, unicast: kea1v6, srcIP: keaAddr})
	if fw := l.forwards6(t, mark); len(fw) != 2 || fw[0].m.Type != dhcpv6.TypeRelease {
		t.Fatalf("a release unicast to kea1 was not forwarded: %+v", fw)
	}
	if _, held := l.alloc.Lookup(keyRelay6); held || sessionUp(l, keyRelay6) {
		t.Fatal("the unicast release left the session")
	}
}
