// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv4"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The relay lab (design/dhcpv4-relay-and-proxy.md): one UP with an
// uplink, the gateway 10.1.1.1 on a loopback, two upstream servers
// behind the core, a RELAY and a PROXY circuit, an untrusted circuit,
// one whose profile inserts option 82, one with a low hops threshold,
// one whose local user carries a static address (the DH4-63 conflict)
// and one in an L3VRF.
const relayDocument = `{
  "user-planes": {"user-plane": [{"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}}]},
  "network-instances": {"network-instance": [
    {"config": {"name": "default", "type": "DEFAULT_INSTANCE"}, "interfaces": {"interface": [
      {"config": {"id": "ci-lo0", "type": "LOOPBACK", "ipv4-address": ["10.1.1.1/24"]}},
      {"config": {"id": "ci-core-1", "user-plane": "up1", "type": "UPLINK", "port": "core0", "ipv4-address": ["10.100.1.1/24"]}}
    ]}},
    {"config": {"name": "blue", "type": "L3VRF"}, "interfaces": {"interface": [
      {"config": {"id": "ci-lo-blue", "type": "LOOPBACK", "ipv4-address": ["10.2.2.1/24"]}}
    ]}}
  ]},
  "subscriber-management": {
    "service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
    "aaa": {
      "policies": {"policy": [
        {"config": {"name": "mac", "authentication-provider": "ACCEPT_ALL", "username-format": "$mac-address$"}},
        {"config": {"name": "local-mac", "authentication-provider": "LOCAL", "username-format": "$mac-address$"}}
      ]},
      "users": {"user": [{"config": {"username": "02:00:00:00:00:09", "ipv4-address": "10.1.1.50", "ipv4-netmask": "255.255.255.0"}}]}
    },
    "subscriber-profiles": {"subscriber-profile": [
      {"config": {"name": "relayed", "aaa-policy": "mac", "service-profile": "basic"}},
      {"config": {"name": "statics", "aaa-policy": "local-mac", "service-profile": "basic"}}
    ]},
    "ipoe": {"profiles": {"profile": [
      {"config": {"name": "relay", "mode": "RELAY"}, "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET", "lease-grace": 30}, "servers": {"server": [{"config": {"address": "10.100.9.1"}}, {"config": {"address": "10.100.9.2"}}]}}},
      {"config": {"name": "proxy", "mode": "PROXY"}, "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET", "client-lease": 60, "renewal-time": 15, "rebinding-time": 45, "lease-grace": 30}, "servers": {"server": [{"config": {"address": "10.100.9.1"}}, {"config": {"address": "10.100.9.2"}}]}}},
      {"config": {"name": "relay-insert", "mode": "RELAY"}, "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET", "option-82-circuit-id": "$port$:$svlan$.$cvlan$", "option-82-remote-id": "$mac-address$"}, "servers": {"server": [{"config": {"address": "10.100.9.1"}}]}}},
      {"config": {"name": "relay-hops", "mode": "RELAY"}, "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET", "max-hops": 2}, "servers": {"server": [{"config": {"address": "10.100.9.1"}}]}}},
      {"config": {"name": "relay-blue", "mode": "RELAY"}, "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET"}, "servers": {"server": [{"config": {"address": "10.3.3.3"}}]}}}
    ]}}
  },
  "access": {"circuits": {"circuit": [
    {"config": {"id": "ac-relay", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "relayed", "ipoe-profile": "relay"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 300}}]}}},
    {"config": {"id": "ac-proxy", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "relayed", "ipoe-profile": "proxy"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 400}}]}}},
    {"config": {"id": "ac-untrusted", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "relayed", "ipoe-profile": "relay", "untrusted": true},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 500}}]}}},
    {"config": {"id": "ac-insert", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "relayed", "ipoe-profile": "relay-insert"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 600}}]}}},
    {"config": {"id": "ac-hops", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "relayed", "ipoe-profile": "relay-hops"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 700}}]}}},
    {"config": {"id": "ac-static", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "statics", "ipoe-profile": "relay"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 800}}]}}},
    {"config": {"id": "ac-blue", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "ci-lo-blue", "subscriber-profile": "relayed", "ipoe-profile": "relay-blue"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 900}}]}}}
  ]},
  "resilience-groups": {"resilience-group": [{"config": {"name": "srg-0", "virtual-mac": "02:00:5e:00:01:00", "active-member": "up1"},
    "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}]}}]}}
}`

var (
	gateway = net.ParseIP("10.1.1.1").To4()
	kea1    = net.ParseIP("10.100.9.1").To4()
	kea2    = net.ParseIP("10.100.9.2").To4()
	xid     = uint32(0xdeadbeef) // what clientFrame.build writes
)

// serverFrame is a BOOTREPLY as a server sends it to giaddr (rfc2131
// 4.1), punted from the uplink.
type serverFrame struct {
	typ      uint8
	src      net.IP
	mac      net.HardwareAddr
	yiaddr   net.IP
	ciaddr   net.IP
	giaddr   net.IP
	serverID net.IP
	lease    uint32
	t1, t2   uint32
	mask     []byte
	// router is option 3's value as the server sends it, one or more
	// addresses (rfc2132 3.5).
	router    []byte
	dns       []byte
	relay     []byte
	broadcast bool
	xid       uint32
	// noServerID leaves option 54 out, a malformed reply.
	noServerID bool
}

func (s serverFrame) build() []byte {
	dhcp := make([]byte, 236, 320)
	dhcp[0] = 2 // BOOTREPLY
	dhcp[1] = 1
	dhcp[2] = 6
	x := s.xid
	if x == 0 {
		x = xid
	}
	binary.BigEndian.PutUint32(dhcp[4:8], x)
	if s.broadcast {
		binary.BigEndian.PutUint16(dhcp[10:12], 0x8000)
	}
	if s.ciaddr != nil {
		copy(dhcp[12:16], s.ciaddr.To4())
	}
	if s.yiaddr != nil {
		copy(dhcp[16:20], s.yiaddr.To4())
	}
	gi := s.giaddr
	if gi == nil {
		gi = gateway
	}
	copy(dhcp[24:28], gi.To4())
	copy(dhcp[28:34], s.mac)
	dhcp = append(dhcp, dhcpv4.MagicCookie...)
	dhcp = append(dhcp, dhcpv4.OptMessageType, 1, s.typ)
	src := s.src
	if src == nil {
		src = kea1
	}
	sid := s.serverID
	if sid == nil {
		sid = src
	}
	if sid != nil && !s.noServerID {
		dhcp = append(dhcp, dhcpv4.OptServerID, 4)
		dhcp = append(dhcp, sid.To4()...)
	}
	if s.lease != 0 {
		dhcp = append(dhcp, dhcpv4.OptLeaseTime, 4)
		dhcp = append(dhcp, dhcpv4.U32(s.lease)...)
	}
	if s.t1 != 0 {
		dhcp = append(dhcp, dhcpv4.OptRenewalT1, 4)
		dhcp = append(dhcp, dhcpv4.U32(s.t1)...)
	}
	if s.t2 != 0 {
		dhcp = append(dhcp, dhcpv4.OptRebindingT2, 4)
		dhcp = append(dhcp, dhcpv4.U32(s.t2)...)
	}
	if s.mask != nil {
		dhcp = append(dhcp, dhcpv4.OptSubnetMask, 4)
		dhcp = append(dhcp, s.mask...)
	}
	if s.router != nil {
		dhcp = append(dhcp, dhcpv4.OptRouter, byte(len(s.router)))
		dhcp = append(dhcp, s.router...)
	}
	if s.dns != nil {
		dhcp = append(dhcp, dhcpv4.OptDNS, byte(len(s.dns)))
		dhcp = append(dhcp, s.dns...)
	}
	if s.relay != nil {
		dhcp = append(dhcp, dhcpv4.OptRelayAgent, byte(len(s.relay)))
		dhcp = append(dhcp, s.relay...)
	}
	dhcp = append(dhcp, dhcpv4.OptEnd)
	payload := dhcpv4.Datagram(src, gi, dhcpv4.ServerPort, dhcpv4.ServerPort, dhcp)
	frame := []byte{2, 0xfe, 0, 0, 0, 1, 2, 0xc0, 0, 0, 0, 1, 0x08, 0x00}
	return append(frame, payload...)
}

// reply punts a server's reply as the uplink's core_interface arrival.
func (l *lab) reply(t *testing.T, s serverFrame) {
	t.Helper()
	l.p.HandlePunt("up", &cpriv1.UpFrame{
		Circuit:  &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_CoreInterface{CoreInterface: "ci-core-1"}},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4,
		Payload:  s.build(),
	})
}

// puntOn punts a client frame on a circuit with the tag the lab gives it.
func (l *lab) puntOn(t *testing.T, acID string, vid uint32, c clientFrame) {
	t.Helper()
	l.p.HandlePunt("up", &cpriv1.UpFrame{
		Circuit:  &cpriv1.CircuitRef{AcId: acID, Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: vid}}},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4,
		Payload:  c.build(t),
	})
}

// datagram is an injected IP-up payload taken apart.
type datagram struct {
	src, dst       net.IP
	sport, dport   uint16
	giaddr         net.IP
	hops           byte
	opts           map[byte][]byte
	codes          []byte
	raw            []byte
	instance       string
	toCircuit      bool
	mac            string
	yiaddr, ciaddr net.IP
	flags          uint16
}

func decodeDatagram(t *testing.T, f *cpriv1.CpFrame) datagram {
	t.Helper()
	p := f.GetPayload()
	if p[0]>>4 != 4 {
		t.Fatalf("payload does not start at IPv4: %x", p[0])
	}
	d := datagram{src: net.IP(p[12:16]), dst: net.IP(p[16:20]), sport: binary.BigEndian.Uint16(p[20:22]), dport: binary.BigEndian.Uint16(p[22:24]),
		opts: map[byte][]byte{}, mac: f.GetClientMac()}
	if ni, ok := f.GetTarget().(*cpriv1.CpFrame_NetworkInstance); ok {
		d.instance = ni.NetworkInstance
	} else {
		d.toCircuit = true
	}
	d.raw = p[28:]
	d.hops = d.raw[3]
	d.flags = binary.BigEndian.Uint16(d.raw[10:12])
	d.ciaddr = ipIfSet(d.raw[12:16])
	d.yiaddr = ipIfSet(d.raw[16:20])
	d.giaddr = ipIfSet(d.raw[24:28])
	o := d.raw[240:]
	for len(o) >= 1 && o[0] != dhcpv4.OptEnd {
		if o[0] == 0 {
			o = o[1:]
			continue
		}
		code, n := o[0], int(o[1])
		d.codes = append(d.codes, code)
		d.opts[code] = o[2 : 2+n]
		o = o[2+n:]
	}
	return d
}

// forwards is every frame routed toward the core since the mark.
func (l *lab) forwards(t *testing.T, mark int) []datagram {
	t.Helper()
	var out []datagram
	for _, f := range l.inj.frames[mark:] {
		if _, ok := f.GetTarget().(*cpriv1.CpFrame_NetworkInstance); ok {
			out = append(out, decodeDatagram(t, f))
		}
	}
	return out
}

// toClient is every frame injected toward a circuit since the mark.
func (l *lab) toClient(t *testing.T, mark int) []datagram {
	t.Helper()
	var out []datagram
	for _, f := range l.inj.frames[mark:] {
		if _, ok := f.GetTarget().(*cpriv1.CpFrame_Circuit); ok {
			out = append(out, decodeDatagram(t, f))
		}
	}
	return out
}

func relayRig(t *testing.T) *lab {
	t.Helper()
	return rigDoc(t, relayDocument)
}

const (
	keyRelay = "ac-relay/02:00:00:00:00:07"
	keyProxy = "ac-proxy/02:00:00:00:00:07"
)

// DH4-31 (rfc1542 4.1.1): relaying is configured per profile by a
// mandatory mode; a profile without one is refused at commit, a SERVER
// profile serves, a RELAY profile forwards and answers nothing itself.
func TestModeIsMandatoryAndSelectsTheEngine(t *testing.T) {
	ds := start(t)
	err := commit(t, ds, strings.Replace(labDocument, `{"name": "dhcp-std", "mode": "SERVER"}`, `{"name": "dhcp-std"}`, 1))
	if err == nil || !strings.Contains(err.Error(), "mode") {
		t.Fatalf("a profile without a mode committed: %v", err)
	}
	l := relayRig(t)
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	if n := len(l.forwards(t, 0)); n != 2 || len(l.toClient(t, 0)) != 0 {
		t.Fatalf("relay forwarded %d and answered %d", n, len(l.toClient(t, 0)))
	}
	served := rig(t)
	served.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	if served.inj.lastType(t) != dhcpv4.TypeOffer || len(served.forwards(t, 0)) != 0 {
		t.Fatal("the server mode did not serve")
	}
}

// DH4-32 (rfc1542 4.1.1): hops over max-hops is discarded; else the
// forwarded copy's hops is one more than the client's.
func TestHopsOverTheThresholdAreDroppedAndIncrementedOtherwise(t *testing.T) {
	l := relayRig(t)
	l.puntOn(t, "ac-hops", 700, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, hops: 3, giaddr: net.ParseIP("10.9.9.9")})
	if len(l.forwards(t, 0)) != 0 || l.fe.counted()["relay dropped: hops over max-hops"] != 1 {
		t.Fatalf("hops 3 over max-hops 2 was forwarded: %v", l.fe.counted())
	}
	l.puntOn(t, "ac-hops", 700, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, hops: 2, giaddr: net.ParseIP("10.9.9.9")})
	fw := l.forwards(t, 0)
	if len(fw) != 1 || fw[0].hops != 3 {
		t.Fatalf("hops at the threshold: %+v", fw)
	}
	// The default threshold is 4 (the SHOULD's own): 4 passes, 5 drops.
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, hops: 4})
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, hops: 5})
	if fw := l.forwards(t, 0); len(fw) != 3 || fw[2].hops != 5 || l.fe.counted()["relay dropped: hops over max-hops"] != 2 {
		t.Fatalf("default threshold: %d forwards, %v", len(fw), l.fe.counted())
	}
}

// DH4-33, DH4-43 (rfc1542 4.1.1, rfc3046 2.1.1): a zero giaddr becomes
// the circuit's gateway, a foreign nonzero giaddr is left as it is and
// nothing is added, one of our own addresses is a spoof and dropped.
func TestGiaddrIsFilledWithTheGatewayAndNeverModified(t *testing.T) {
	l := relayRig(t)
	l.puntOn(t, "ac-insert", 600, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	fw := l.forwards(t, 0)
	if len(fw) != 1 || !fw[0].giaddr.Equal(gateway) || fw[0].opts[dhcpv4.OptRelayAgent] == nil {
		t.Fatalf("zero giaddr: %+v", fw)
	}
	other := net.ParseIP("10.9.9.9")
	l.puntOn(t, "ac-insert", 600, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, giaddr: other})
	fw = l.forwards(t, 1)
	if len(fw) != 1 || !fw[0].giaddr.Equal(other) || fw[0].opts[dhcpv4.OptRelayAgent] != nil {
		t.Fatalf("foreign giaddr: %+v", fw)
	}
	l.puntOn(t, "ac-insert", 600, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, giaddr: net.ParseIP("10.2.2.1")})
	if len(l.forwards(t, 2)) != 0 || l.fe.counted()["relay dropped: giaddr spoofs our own address"] != 1 {
		t.Fatalf("our own giaddr forwarded: %v", l.fe.counted())
	}
}

// DH4-34 (rfc1542 4.1.1): every other field of the request is preserved
// intact: the fixed fields, the client's options in their order, the
// padding; only giaddr, hops and option 82 change.
func TestForwardPreservesEveryOtherField(t *testing.T) {
	l := relayRig(t)
	c := clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, broadcast: true, params: []byte{1, 3, 6}, hostname: "cpe-7", clientID: []byte{1, 2, 0, 0, 0, 0, 7}, requested: net.ParseIP("10.1.1.77")}
	frame := c.build(t)
	l.puntOn(t, "ac-relay", 300, c)
	fw := l.forwards(t, 0)
	if len(fw) != 2 {
		t.Fatalf("%d forwards", len(fw))
	}
	sent := frame[14+8+28:] // Ethernet, two tags, IP and UDP
	got := fw[0].raw
	if len(got) != len(sent) {
		t.Fatalf("length %d, sent %d", len(got), len(sent))
	}
	expect := append([]byte{}, sent...)
	expect[3]++
	copy(expect[24:28], gateway)
	if !bytes.Equal(got, expect) {
		t.Fatalf("forward differs beyond hops and giaddr:\n%x\n%x", got, expect)
	}
}

// DH4-35, DH4-37, DH4-55 (rfc1542 4.1.1, TR-459 A.5.1): every request
// of a client goes to every configured server as a unicast from giaddr
// routed in the circuit's instance, never back on the circuit, so a
// REQUEST reaches the servers that saw its DISCOVER and every reply
// comes to giaddr.
func TestEveryRequestGoesToEveryServer(t *testing.T) {
	l := relayRig(t)
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.100"), serverID: kea1})
	fw := l.forwards(t, 0)
	if len(fw) != 4 || len(l.toClient(t, 0)) != 0 {
		t.Fatalf("%d forwards, %d toward the circuit", len(fw), len(l.toClient(t, 0)))
	}
	for i, d := range fw {
		want := kea1
		if i%2 == 1 {
			want = kea2
		}
		if !d.dst.Equal(want) || !d.src.Equal(gateway) || d.sport != 67 || d.dport != 67 || d.instance != "" || !d.giaddr.Equal(gateway) {
			t.Fatalf("forward %d: %+v", i, d)
		}
	}
	if l.fe.server("10.100.9.1").forwarded != 2 || l.fe.server("10.100.9.2").forwarded != 2 {
		t.Fatalf("servers %v %v", l.fe.server("10.100.9.1"), l.fe.server("10.100.9.2"))
	}
	// A circuit in an L3VRF forwards in that instance.
	l.puntOn(t, "ac-blue", 900, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	if fw := l.forwards(t, 4); len(fw) != 1 || fw[0].instance != "blue" || !fw[0].giaddr.Equal(net.ParseIP("10.2.2.1").To4()) {
		t.Fatalf("vrf forward: %+v", fw)
	}
}

// DH4-36 (rfc1542 2.1, 4.1): a message to the client port and a reply
// arriving on the circuit are discarded; 0.0.0.0 as the IP source is
// accepted (every client frame here has it); a message shorter than
// BOOTP's 300 octets is relayed, the SHOULD this relay does not apply
// because rfc2131 clients send them (bngblaster's 274-octet DISCOVER).
func TestRelayConsistencyChecks(t *testing.T) {
	l := relayRig(t)
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, short: true})
	if len(l.forwards(t, 0)) != 2 {
		t.Fatalf("a short message was not relayed: %v", l.fe.counted())
	}
	l.inj.frames = nil
	frame := clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC}.build(t)
	frame[14+8+20+3] = dhcpv4.ClientPort // destination port 68, past the two tags
	l.p.HandlePunt("up", &cpriv1.UpFrame{Circuit: &cpriv1.CircuitRef{AcId: "ac-relay"}, Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4, Payload: frame})
	l.p.HandlePunt("up", &cpriv1.UpFrame{Circuit: &cpriv1.CircuitRef{AcId: "ac-relay"}, Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4, Payload: serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180}.build()})
	if len(l.forwards(t, 0)) != 0 || l.fe.counted()["unparseable"] != 2 {
		t.Fatalf("port 68 or a reply on the circuit forwarded: %v", l.fe.counted())
	}
}

// DH4-38 (rfc1542 4.1.2): a reply whose giaddr is not one of our own
// is discarded; one for a transaction we do not hold (after a
// failover, or late) is dropped and counted; a reply before any
// request is both.
func TestReplyForAForeignGiaddrOrUnknownTransactionIsDropped(t *testing.T) {
	l := relayRig(t)
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180, giaddr: net.ParseIP("10.9.9.9")})
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
	c := l.fe.counted()
	if len(l.inj.frames) != 0 || c["relay dropped: reply for a foreign giaddr"] != 1 || c["reply for an unknown transaction"] != 1 {
		t.Fatalf("frames %d, counters %v", len(l.inj.frames), c)
	}
	// A reply after the transaction's timeout is dropped though the
	// record still stands (it outlives the timeout to be read as timed
	// out, recordLife); once the record is gone the reply is unknown.
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.pass(11 * time.Second)
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
	if len(l.toClient(t, 0)) != 0 || l.fe.counted()["reply after the transaction's timeout"] != 1 {
		t.Fatalf("a late reply was relayed: %v", l.fe.counted())
	}
	l.pass(20 * time.Second)
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
	if len(l.toClient(t, 0)) != 0 || l.fe.counted()["reply for an unknown transaction"] != 2 {
		t.Fatalf("a reply for a record that ended was relayed: %v", l.fe.counted())
	}
}

// pass moves the lab's clock and Redis's together. A case that moved
// one alone could not see a record that ends before it is read: the
// per-server timeouts and the proxy's answer to a silent upstream both
// read the previous record after its timeout.
func (l *lab) pass(d time.Duration) {
	l.now = l.now.Add(d)
	l.redisSrv.FastForward(d)
}

// DH4-51, DH4-52, DH4-53, DH4-54, DH4-59: the relayed exchange end to
// end. The DISCOVER is admitted then forwarded; the OFFER is the key's
// offered lease and is relayed unchanged; the REQUEST is forwarded;
// the ACK grants the address with its upstream arm, binds it with the
// upstream's instants, installs the session and is relayed to the
// client with the upstream as its server identifier.
func TestRelayedExchangeInstallsTheSessionFromTheAck(t *testing.T) {
	l := relayRig(t)
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, params: []byte{1, 3, 6}})
	if len(l.forwards(t, 0)) != 2 || admissions(t, l, keyRelay) == 0 {
		t.Fatal("discover not admitted and forwarded")
	}
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, src: kea1, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180, t1: 60, t2: 150, mask: []byte{255, 255, 255, 0}, dns: []byte{9, 9, 9, 9}})
	offers := l.toClient(t, 2)
	if len(offers) != 1 || !offers[0].toCircuit || offers[0].mac != subMAC.String() || !offers[0].yiaddr.Equal(net.ParseIP("10.1.1.100")) ||
		!bytes.Equal(offers[0].opts[dhcpv4.OptServerID], kea1) || !offers[0].src.Equal(gateway) || !offers[0].dst.Equal(net.ParseIP("10.1.1.100")) || offers[0].dport != 68 {
		t.Fatalf("offer to the client: %+v", offers)
	}
	b, held := l.alloc.Lookup(keyRelay)
	if !held || b.Bound || !b.Address.Equal(net.ParseIP("10.1.1.100")) || !b.UpstreamServer.Equal(kea1) || !b.ReleaseAt.Equal(t0.Add(10*time.Second)) {
		t.Fatalf("offered lease %+v", b)
	}
	if len(l.store.entities) != 0 {
		t.Fatal("a session was installed at the offer")
	}
	l.now = t0.Add(time.Second)
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.100"), serverID: kea1, params: []byte{1, 3, 6}})
	fw := l.forwards(t, 3)
	if len(fw) != 2 || !bytes.Equal(fw[0].opts[dhcpv4.OptServerID], kea1) {
		t.Fatalf("request forwards: %+v", fw)
	}
	l.reply(t, serverFrame{typ: dhcpv4.TypeAck, src: kea1, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180, t1: 60, t2: 150, mask: []byte{255, 255, 255, 0}, dns: []byte{9, 9, 9, 9}})
	acks := l.toClient(t, 5)
	if len(acks) != 1 || acks[0].opts[dhcpv4.OptMessageType][0] != dhcpv4.TypeAck || !bytes.Equal(acks[0].opts[dhcpv4.OptServerID], kea1) || u32(acks[0].opts[dhcpv4.OptLeaseTime]) != 180 {
		t.Fatalf("ack to the client: %+v", acks)
	}
	b, _ = l.alloc.Lookup(keyRelay)
	if !b.Bound || !b.ExpiresAt.Equal(l.now.Add(180*time.Second)) || !b.ReleaseAt.Equal(l.now.Add(210*time.Second)) ||
		!b.RenewalAt.Equal(l.now.Add(60*time.Second)) || !b.UpstreamExpiresAt.Equal(l.now.Add(180*time.Second)) || !b.UpstreamRenewalAt.Equal(l.now.Add(60*time.Second)) ||
		b.Network.String() != "10.1.1.0/24" || len(b.DNS) != 1 || !b.DNS[0].Equal(net.ParseIP("9.9.9.9")) {
		t.Fatalf("bound lease %+v", b)
	}
	if len(l.store.entities) != 1 || l.store.entities[0].GetIpoeSession().GetAddressing().GetIpv4Address() != "10.1.1.100" {
		t.Fatalf("session %+v", l.store.entities)
	}
	sc := contextOf(t, l, keyRelay)
	if sc == nil || sc.GetDhcpv4().GetProfile() != "relay" || sc.GetAccessProtocol() != "IPOE" {
		t.Fatalf("context %v", sc)
	}
	// ADR 0128: the session keeps the REQUEST's options as they arrived,
	// its parameter request list among them.
	if req := sc.GetDhcpv4().GetRequest(); !bytes.Contains(req, []byte{dhcpv4.OptMessageType, 1, dhcpv4.TypeRequest}) || !bytes.Contains(req, []byte{55, 3, 1, 3, 6}) {
		t.Fatalf("kept request %x", req)
	}
	// The ACK closed the transaction: the same reply again is unknown.
	l.reply(t, serverFrame{typ: dhcpv4.TypeAck, src: kea1, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
	if l.fe.counted()["reply for an unknown transaction"] != 1 {
		t.Fatalf("counters %v", l.fe.counted())
	}
	// The lease expires on the upstream's clock plus the grace and the
	// session with it (DH4-17).
	l.p.Tick(l.now.Add(211 * time.Second))
	if len(l.store.deletions) != 1 {
		t.Fatalf("deletions %v", l.store.deletions)
	}
}

// DH4-53, DH4-63, ADR 0039 point 2: a refused subscriber never reaches
// a server, nor does one on a group with a member without the server
// CPRi; an address the provider chose is counted and not applied, the
// ACK's is the session's.
func TestARefusedSubscriberNeverReachesTheServer(t *testing.T) {
	l := relayRig(t)
	l.store.noServerCpri = true
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	if len(l.forwards(t, 0)) != 0 || l.fe.counted()["refused: server cpri not advertised"] != 1 {
		t.Fatalf("forwarded without the server cpri: %v", l.fe.counted())
	}
	l.store.noServerCpri = false
	// The LOCAL provider knows no user for this MAC: refused.
	l.puntOn(t, "ac-static", 800, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	if len(l.forwards(t, 0)) != 0 || l.fe.counted()["refused: authenticate"] != 1 {
		t.Fatalf("a refused subscriber reached the server: %v", l.fe.counted())
	}
}

func TestFramedAddressIsCountedAndTheUpstreamsKept(t *testing.T) {
	l := relayRig(t)
	mac := net.HardwareAddr{2, 0, 0, 0, 0, 9}
	l.puntOn(t, "ac-static", 800, clientFrame{msgType: dhcpv4.TypeDiscover, mac: mac})
	fw := l.forwards(t, 0)
	if len(fw) != 2 || fw[0].opts[dhcpv4.OptRequestedIP] != nil || l.fe.counted()["framed address ignored under relay"] != 1 {
		t.Fatalf("forwards %+v, counters %v", fw, l.fe.counted())
	}
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: mac, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
	l.puntOn(t, "ac-static", 800, clientFrame{msgType: dhcpv4.TypeRequest, mac: mac, requested: net.ParseIP("10.1.1.100"), serverID: kea1})
	l.reply(t, serverFrame{typ: dhcpv4.TypeAck, mac: mac, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
	if len(l.store.entities) != 1 || l.store.entities[0].GetIpoeSession().GetAddressing().GetIpv4Address() != "10.1.1.100" {
		t.Fatalf("session %+v", l.store.entities)
	}
}

// DH4-39, DH4-40 (rfc1542 4.1.2, rfc2131 4.3.2): a relayed reply goes
// to the limited broadcast when the BROADCAST flag is set and to
// yiaddr otherwise, UDP 67 to 68, from giaddr, with no field modified;
// a NAK carries the flag the server set and ends a bound session.
func TestRelayedReplyFollowsTheBroadcastFlag(t *testing.T) {
	l := relayRig(t)
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, broadcast: true})
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180, broadcast: true})
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, src: kea2, mac: subMAC, yiaddr: net.ParseIP("10.1.1.150"), lease: 180})
	out := l.toClient(t, 2)
	if len(out) != 2 || !out[0].dst.Equal(net.IPv4bcast) || out[0].flags&0x8000 == 0 || !out[1].dst.Equal(net.ParseIP("10.1.1.150")) || out[1].flags != 0 ||
		out[0].sport != 67 || out[0].dport != 68 || !out[0].src.Equal(gateway) || !out[0].giaddr.Equal(gateway) {
		t.Fatalf("deliveries %+v", out)
	}
}

func TestUpstreamNakIsBroadcastAndEndsTheSession(t *testing.T) {
	l := relayRig(t)
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.100"), serverID: kea1})
	l.reply(t, serverFrame{typ: dhcpv4.TypeAck, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
	if len(l.store.entities) != 1 {
		t.Fatal("no session")
	}
	// The renewal is NAKed by the upstream: relayed as a broadcast, the
	// session ends with Lost Service.
	l.now = t0.Add(100 * time.Second)
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, ciaddr: net.ParseIP("10.1.1.100")})
	l.reply(t, serverFrame{typ: dhcpv4.TypeNak, mac: subMAC, broadcast: true})
	naks := l.toClient(t, len(l.inj.frames)-1)
	if len(naks) != 1 || naks[0].opts[dhcpv4.OptMessageType][0] != dhcpv4.TypeNak || !naks[0].dst.Equal(net.IPv4bcast) {
		t.Fatalf("nak delivery %+v", naks)
	}
	if len(l.store.deletions) != 1 || l.fe.counted()["sessions-ended"] != 1 {
		t.Fatalf("deletions %v, counters %v", l.store.deletions, l.fe.counted())
	}
	if _, held := l.alloc.Lookup(keyRelay); held {
		t.Fatal("the lease outlived the nak")
	}
	// A NAK on a first REQUEST abandons the attempt and frees the offer.
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
	l.reply(t, serverFrame{typ: dhcpv4.TypeNak, mac: subMAC})
	if _, held := l.alloc.Lookup(keyRelay); held || inFlight(t, l, keyRelay) {
		t.Fatal("the attempt survived the nak")
	}
}

// contextOf is the key's session-context record as the journal holds
// it, nil when none is live.
func contextOf(t *testing.T, l *lab, key string) *journalv1.SessionContext {
	t.Helper()
	var sc *journalv1.SessionContext
	_ = l.j.Replay(journalv1.Kind_KIND_SESSION_CONTEXT, func(rec *journalv1.Record) error {
		if rec.GetKey() != pipeline.SessionID(key) {
			return nil
		}
		if rec.GetDeleted() {
			sc = nil
		} else {
			sc = rec.GetSessionContext()
		}
		return nil
	})
	return sc
}

// inFlight reports whether the key has a live admission record.
func inFlight(t *testing.T, l *lab, key string) bool {
	t.Helper()
	live := false
	_ = l.j.Replay(journalv1.Kind_KIND_ADMISSION, func(rec *journalv1.Record) error {
		if rec.GetKey() == key {
			live = !rec.GetDeleted()
		}
		return nil
	})
	return live
}

// admissions counts the key's admission-record writes: two per
// Authenticate stage run (identified, then authenticated).
func admissions(t *testing.T, l *lab, key string) int {
	t.Helper()
	n := 0
	_ = l.j.Replay(journalv1.Kind_KIND_ADMISSION, func(rec *journalv1.Record) error {
		if rec.GetKey() == key && !rec.GetDeleted() {
			n++
		}
		return nil
	})
	return n
}

func installed(l *lab, key string) bool {
	return l.store.HasEntity("ipoe_session", pipeline.SessionID(key))
}

// DH4-41, DH4-47, DH4-48 (rfc3046 2.1, 3.1, 3.2; rfc5010): each
// sub-option is added only when its format is set, from portable
// variables, as the last option before End, and never a flags
// sub-option; a profile without formats adds nothing.
func TestOption82IsAddedPerSubOptionOnlyWhenConfigured(t *testing.T) {
	l := relayRig(t)
	l.p.HandlePunt("up", &cpriv1.UpFrame{
		Circuit:  &cpriv1.CircuitRef{AcId: "ac-insert", Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: 600, InnerVlan: 7}}},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4,
		Payload:  clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, params: []byte{1, 3}}.build(t),
	})
	fw := l.forwards(t, 0)
	if len(fw) != 1 {
		t.Fatalf("%d forwards", len(fw))
	}
	// The tags are the frame's own (100.7 as clientFrame builds them),
	// never the descriptor's.
	want := append([]byte{1, 13}, "access0:100.7"...)
	want = append(want, 2, 17)
	want = append(want, "02:00:00:00:00:07"...)
	if got := fw[0].opts[dhcpv4.OptRelayAgent]; !bytes.Equal(got, want) || fw[0].codes[len(fw[0].codes)-1] != dhcpv4.OptRelayAgent {
		t.Fatalf("option 82 %q, codes %v", got, fw[0].codes)
	}
	if bytes.Contains(fw[0].opts[dhcpv4.OptRelayAgent], []byte{10, 1}) {
		t.Fatal("a flags sub-option was added")
	}
	if l.fe.counted()["dhcpv4-option-82-inserted"] != 1 {
		t.Fatalf("counters %v", l.fe.counted())
	}
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	if fw := l.forwards(t, 1); fw[0].opts[dhcpv4.OptRelayAgent] != nil {
		t.Fatal("a profile without formats added option 82")
	}
}

// #316: the option-82 formats render under the shared separator rule
// (template.Expand), so the documented $port$:$svlan$.$cvlan$ carries
// no dangling separator on an untagged or single-tagged circuit, and
// the remote id beside it is the same on every shape. The sub-options
// are read off the wire bytes agentInformation builds (rfc3046 3.1,
// 3.2: code, length, value).
func TestOption82FormatsCarryNoDanglingSeparatorPerCircuitShape(t *testing.T) {
	d := Delivery{CircuitIDFormat: "$port$:$svlan$.$cvlan$", RemoteIDFormat: "$mac-address$/$svlan$"}
	d.Port = "access0"
	cases := []struct {
		name          string
		outer, inner  uint16
		circuit, rmid string
	}{
		{"untagged", 0, 0, "access0", "02:00:00:00:00:07"},
		{"single-tagged", 300, 0, "access0:300", "02:00:00:00:00:07/300"},
		{"double-tagged", 100, 7, "access0:100.7", "02:00:00:00:00:07/100"},
	}
	for _, c := range cases {
		m := &dhcpv4.Message{ClientMAC: subMAC, OuterVlan: c.outer, InnerVlan: c.inner}
		want := append([]byte{subCircuitID, byte(len(c.circuit))}, c.circuit...)
		want = append(want, subRemoteID, byte(len(c.rmid)))
		want = append(want, c.rmid...)
		if got, fits := agentInformation(d, m, "ac-1"); !fits || !bytes.Equal(got, want) {
			t.Errorf("%s: option 82 %q, want %q", c.name, got, want)
		}
	}
}

// #319 (rfc3046 2.0, 3.1, 3.2; DH4-45, DH4-48): a format within the
// YANG's 255 characters can render past a sub-option's one length
// octet, and two that each fit can together pass option 82's own. The
// request is forwarded without our option and counted beside the size
// omission, never with a wrapped length or a truncated id; at exactly
// 255 octets the option is added.
func TestOption82IsOmittedWhenARenderedValueOverflowsItsLength(t *testing.T) {
	macs := func(n int) string { return strings.Repeat("$mac-address$", n) }
	cases := []struct {
		name            string
		circuit, remote string
		added           bool
	}{
		// 19 variables are 247 characters at commit and 323 octets on
		// the wire.
		{"one sub-option over 255", macs(19), macs(1), false},
		// A lone 255-octet value fits its sub-option, not the field:
		// 2+255 is 257.
		{"a lone sub-option at 255", macs(15), "", false},
		// 2+119 and 2+136: each sub-option fits, the field is 259.
		{"a pair over 255", macs(7), macs(8), false},
		// 2+238 and 2+13 ("ac-insert" and four): exactly 255.
		{"a pair at 255", macs(14), "$circuit$xxxx", true},
	}
	for _, c := range cases {
		formats := `"option-82-circuit-id": "` + c.circuit + `"`
		if c.remote != "" {
			formats += `, "option-82-remote-id": "` + c.remote + `"`
		}
		doc := strings.Replace(relayDocument, `"option-82-circuit-id": "$port$:$svlan$.$cvlan$", "option-82-remote-id": "$mac-address$"`, formats, 1)
		l := rigDoc(t, doc)
		l.puntOn(t, "ac-insert", 600, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, maxSize: 1400})
		fw := l.forwards(t, 0)
		if len(fw) != 1 {
			t.Fatalf("%s: %d forwards", c.name, len(fw))
		}
		opt, omitted := fw[0].opts[dhcpv4.OptRelayAgent], l.fe.counted()["relay agent information omitted: length"]
		switch {
		case c.added && (len(opt) != dhcpv4.MaxOptionLen || omitted != 0):
			t.Errorf("%s: option 82 of %d octets, omitted %d", c.name, len(opt), omitted)
		case !c.added && (opt != nil || omitted != 1 || l.fe.counted()["relay agent information omitted: size"] != 0):
			t.Errorf("%s: option 82 %q, counters %v", c.name, opt, l.fe.counted())
		}
	}
}

func TestFormatVariablesArePortableOnly(t *testing.T) {
	v := formatVars{circuit: "ac-1", port: "access0", mac: "02:00:00:00:00:07", svlan: 100}
	if got := renderFormat("$circuit$|$port$|$svlan$|$cvlan$|$mac-address$", v); got != "ac-1|access0|100|02:00:00:00:00:07" {
		t.Fatalf("rendered %q", got)
	}
	for _, bad := range []string{"$interface$", "$sw_if_index$", "eth$", "$svlan"} {
		if err := verifyFormat(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
	if err := verifyFormat(""); err != nil {
		t.Fatal(err)
	}
}

func TestOption82FormatsAreVerified(t *testing.T) {
	ds := start(t)
	doc := strings.Replace(relayDocument, `"option-82-remote-id": "$mac-address$"`, `"option-82-remote-id": "$interface$"`, 1)
	if err := commit(t, ds, doc); err == nil || !strings.Contains(err.Error(), "unknown variable $interface$") {
		t.Fatalf("a node-local variable committed: %v", err)
	}
	for _, bad := range []struct{ from, to, want string }{
		{`"max-hops": 2}, "servers": {"server": [{"config": {"address": "10.100.9.1"}}]}`, `"max-hops": 2}`, "needs at least one server"},
		{`"mode": "SERVER"}, "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET", "lease-time": 300`, `"mode": "SERVER"}, "ipv4": {"servers": {"server": [{"config": {"address": "10.1.1.9"}}]}, "config": {"enabled": true, "address-model": "CONNECTED_SUBNET", "lease-time": 300`, "never relays"},
		{`"client-lease": 60, `, ``, "needs client-lease"},
		{`"max-hops": 2`, `"max-hops": 2, "client-lease": 60`, "applies to mode PROXY only"},
		{`"client-lease": 60, "renewal-time": 15`, `"client-lease": 60, "renewal-time": 61`, "not earlier than client-lease"},
	} {
		src := relayDocument
		if strings.Contains(bad.from, "SERVER") {
			src = labDocument
		}
		doc := strings.Replace(src, bad.from, bad.to, 1)
		if doc == src {
			t.Fatalf("replacement %q not applied", bad.from)
		}
		if err := commit(t, start(t), doc); err == nil || !strings.Contains(err.Error(), bad.want) {
			t.Fatalf("%q: %v", bad.want, err)
		}
	}
}

// DH4-42 (rfc3046 2.1): with giaddr zero, a request already carrying
// option 82 is discarded and counted on an untrusted circuit and
// forwarded untouched, with no second option, on a trusted one, even
// where the profile would insert.
func TestOption82OnAnUntrustedCircuitIsDiscardedAndKeptOnATrustedOne(t *testing.T) {
	l := relayRig(t)
	node := append([]byte{1, 5}, "olt-1"...)
	l.puntOn(t, "ac-untrusted", 500, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, relay: node})
	if len(l.forwards(t, 0)) != 0 || l.fe.counted()["relay dropped: option 82 on an untrusted circuit"] != 1 {
		t.Fatalf("untrusted: %v", l.fe.counted())
	}
	l.puntOn(t, "ac-insert", 600, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, relay: node})
	fw := l.forwards(t, 0)
	if len(fw) != 1 || !bytes.Equal(fw[0].opts[dhcpv4.OptRelayAgent], node) || bytes.Count(fw[0].raw, []byte{82, 7}) != 1 || !fw[0].giaddr.Equal(gateway) {
		t.Fatalf("trusted: %+v", fw)
	}
	// A pre-relayed request keeps its option whatever the circuit.
	l.puntOn(t, "ac-untrusted", 500, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, relay: node, giaddr: net.ParseIP("10.9.9.9")})
	if fw := l.forwards(t, 1); len(fw) != 2 || !bytes.Equal(fw[0].opts[dhcpv4.OptRelayAgent], node) {
		t.Fatalf("pre-relayed on untrusted: %+v", fw)
	}
}

func TestNonzeroGiaddrIsForwardedWithoutInsertionAndOurOwnIsDropped(t *testing.T) {
	l := relayRig(t)
	l.puntOn(t, "ac-insert", 600, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, giaddr: net.ParseIP("10.9.9.9"), hops: 1})
	fw := l.forwards(t, 0)
	if len(fw) != 1 || fw[0].opts[dhcpv4.OptRelayAgent] != nil || !fw[0].giaddr.Equal(net.ParseIP("10.9.9.9")) || fw[0].hops != 2 {
		t.Fatalf("pre-relayed: %+v", fw)
	}
	l.puntOn(t, "ac-insert", 600, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, giaddr: gateway})
	if len(l.forwards(t, 1)) != 0 || l.fe.counted()["relay dropped: giaddr spoofs our own address"] != 1 {
		t.Fatalf("spoof: %v", l.fe.counted())
	}
}

// DH4-44 (rfc3046 2.1): the echo of the option we added is removed
// before the reply reaches the client; an access node's option we
// forwarded is left in place for the access node.
func TestOurEchoedOption82IsStrippedAndTheAccessNodesKept(t *testing.T) {
	l := relayRig(t)
	l.puntOn(t, "ac-insert", 600, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	ours := l.forwards(t, 0)[0].opts[dhcpv4.OptRelayAgent]
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180, relay: ours})
	out := l.toClient(t, 1)
	if len(out) != 1 || out[0].opts[dhcpv4.OptRelayAgent] != nil {
		t.Fatalf("our echo reached the client: %+v", out)
	}
	node := append([]byte{1, 5}, "olt-1"...)
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, relay: node})
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, yiaddr: net.ParseIP("10.1.1.101"), lease: 180, relay: node})
	out = l.toClient(t, len(l.inj.frames)-1)
	if len(out) != 1 || !bytes.Equal(out[0].opts[dhcpv4.OptRelayAgent], node) || out[0].codes[len(out[0].codes)-1] != dhcpv4.OptRelayAgent {
		t.Fatalf("the access node's option was stripped: %+v", out)
	}
}

// DH4-45 (rfc3046 2.1): a request that would exceed the client's
// maximum after the option is appended is forwarded without it and
// counted.
func TestOption82IsOmittedWhenTheMessageWouldExceedTheMaximum(t *testing.T) {
	l := relayRig(t)
	// The budget is 576 less 28 of headers: a message of 240 plus a
	// 255-octet hostname and a 200-octet client identifier is over it
	// once the 35 octets of option 82 are appended, and under a raised
	// maximum it is not.
	long := strings.Repeat("h", 255)
	id := bytes.Repeat([]byte{1}, 200)
	l.puntOn(t, "ac-insert", 600, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, hostname: long, clientID: id, maxSize: 576})
	fw := l.forwards(t, 0)
	if len(fw) != 1 || fw[0].opts[dhcpv4.OptRelayAgent] != nil || l.fe.counted()["relay agent information omitted: size"] != 1 {
		t.Fatalf("over the maximum: %d options, counters %v", len(fw[0].opts), l.fe.counted())
	}
	l.puntOn(t, "ac-insert", 600, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, hostname: long, clientID: id, maxSize: 1400})
	if fw := l.forwards(t, 1); fw[0].opts[dhcpv4.OptRelayAgent] == nil {
		t.Fatal("not added within a raised maximum")
	}
}

// DH4-46 (rfc3046 2.1, TR-459 A.5.1): a unicast RENEWING REQUEST
// punted on the circuit is relayed under the same rules as a
// broadcast, and the upstream's ACK refreshes the lease and
// re-asserts the session without re-admitting it.
func TestUnicastRenewalIsRelayedUnderTheSameRules(t *testing.T) {
	l := relayRig(t)
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.100"), serverID: kea1})
	l.reply(t, serverFrame{typ: dhcpv4.TypeAck, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
	admitted := admissions(t, l, keyRelay)
	mark := len(l.inj.frames)
	l.now = t0.Add(90 * time.Second)
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, ciaddr: net.ParseIP("10.1.1.100")})
	fw := l.forwards(t, mark)
	if len(fw) != 2 || !fw[0].giaddr.Equal(gateway) || fw[0].hops != 1 || !fw[0].ciaddr.Equal(net.ParseIP("10.1.1.100")) {
		t.Fatalf("renewal forwards: %+v", fw)
	}
	l.reply(t, serverFrame{typ: dhcpv4.TypeAck, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), ciaddr: net.ParseIP("10.1.1.100"), lease: 180})
	b, _ := l.alloc.Lookup(keyRelay)
	if !b.ExpiresAt.Equal(l.now.Add(180*time.Second)) || len(l.store.entities) != 2 || admissions(t, l, keyRelay) != admitted {
		t.Fatalf("renewal: lease %+v, entities %d, admissions %d", b, len(l.store.entities), admissions(t, l, keyRelay))
	}
	if out := l.toClient(t, mark+2); len(out) != 1 || !out[0].dst.Equal(net.ParseIP("10.1.1.100")) {
		t.Fatalf("renewal ack: %+v", out)
	}
}

// DH4-54, DH4-60 (TR-459 4.5.35, rfc2131 4.3.3, 4.3.4): a RELEASE is
// forwarded then the session ends with User Request; a DECLINE is
// forwarded then the attempt ends with User Error; under PROXY both
// carry the upstream's identifier restored.
func TestReleaseAndDeclineAreForwardedThenEnded(t *testing.T) {
	l := relayRig(t)
	bring := func(ac string, vid uint32, key string) {
		l.puntOn(t, ac, vid, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
		l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
		l.puntOn(t, ac, vid, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.100"), serverID: kea1})
		l.reply(t, serverFrame{typ: dhcpv4.TypeAck, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
		if _, held := l.alloc.Lookup(key); !held || !installed(l, key) {
			t.Fatalf("%s not online", key)
		}
	}
	bring("ac-relay", 300, keyRelay)
	mark := len(l.inj.frames)
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeRelease, mac: subMAC, ciaddr: net.ParseIP("10.1.1.100"), serverID: kea1})
	if fw := l.forwards(t, mark); len(fw) != 2 || !bytes.Equal(fw[0].opts[dhcpv4.OptServerID], kea1) {
		t.Fatalf("release forwards: %+v", fw)
	}
	if _, held := l.alloc.Lookup(keyRelay); held || installed(l, keyRelay) || l.fe.counted()["sessions-ended"] != 1 {
		t.Fatalf("release did not end the session with user request: %v", l.fe.counted())
	}
	// Under PROXY the client names our gateway; the forward names the
	// upstream from the lease record.
	l.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, src: kea2, mac: subMAC, yiaddr: net.ParseIP("10.1.1.150"), lease: 180})
	l.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.150"), serverID: gateway})
	l.reply(t, serverFrame{typ: dhcpv4.TypeAck, src: kea2, mac: subMAC, yiaddr: net.ParseIP("10.1.1.150"), lease: 180})
	mark = len(l.inj.frames)
	l.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeDecline, mac: subMAC, requested: net.ParseIP("10.1.1.150"), serverID: gateway})
	if fw := l.forwards(t, mark); len(fw) != 2 || !bytes.Equal(fw[0].opts[dhcpv4.OptServerID], kea2) {
		t.Fatalf("decline forwards: %+v", fw)
	}
	if _, held := l.alloc.Lookup(keyProxy); held || l.fe.counted()["sessions-ended"] != 2 {
		t.Fatalf("decline did not end the session with user error: %v", l.fe.counted())
	}
}

// DH4-56, DH4-57, ADR 0039 point 10: under PROXY every OFFER is passed
// through with our gateway as the server identifier and the capped
// client lease; the client's SELECTING REQUEST, naming our gateway, is
// forwarded with option 54 restored to the upstream that offered the
// requested address; the ACK is rewritten the same way and the lease
// record holds the upstream's identity and instants.
func TestProxyPresentsTheGatewayAndRestoresTheUpstreamIdentifier(t *testing.T) {
	l := relayRig(t)
	l.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, src: kea1, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180, t1: 60})
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, src: kea2, mac: subMAC, yiaddr: net.ParseIP("10.1.1.150"), lease: 30})
	offers := l.toClient(t, 2)
	if len(offers) != 2 || !bytes.Equal(offers[0].opts[dhcpv4.OptServerID], gateway) || u32(offers[0].opts[dhcpv4.OptLeaseTime]) != 60 ||
		u32(offers[0].opts[dhcpv4.OptRenewalT1]) != 15 || u32(offers[0].opts[dhcpv4.OptRebindingT2]) != 45 ||
		!bytes.Equal(offers[1].opts[dhcpv4.OptServerID], gateway) || u32(offers[1].opts[dhcpv4.OptLeaseTime]) != 30 {
		t.Fatalf("offers %+v", offers)
	}
	mark := len(l.inj.frames)
	l.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.150"), serverID: gateway})
	fw := l.forwards(t, mark)
	if len(fw) != 2 || !bytes.Equal(fw[0].opts[dhcpv4.OptServerID], kea2) || !bytes.Equal(fw[1].opts[dhcpv4.OptServerID], kea2) {
		t.Fatalf("request forwards: %+v", fw)
	}
	l.reply(t, serverFrame{typ: dhcpv4.TypeAck, src: kea2, mac: subMAC, yiaddr: net.ParseIP("10.1.1.150"), lease: 180, t1: 60, t2: 150})
	acks := l.toClient(t, mark+2)
	if len(acks) != 1 || !bytes.Equal(acks[0].opts[dhcpv4.OptServerID], gateway) || u32(acks[0].opts[dhcpv4.OptLeaseTime]) != 60 || u32(acks[0].opts[dhcpv4.OptRenewalT1]) != 15 {
		t.Fatalf("ack %+v", acks)
	}
	b, _ := l.alloc.Lookup(keyProxy)
	if !b.Bound || !b.UpstreamServer.Equal(kea2) || !b.UpstreamExpiresAt.Equal(t0.Add(180*time.Second)) || !b.UpstreamRenewalAt.Equal(t0.Add(60*time.Second)) ||
		!b.ExpiresAt.Equal(t0.Add(60*time.Second)) || !b.RenewalAt.Equal(t0.Add(15*time.Second)) {
		t.Fatalf("lease %+v", b)
	}
	// A REQUEST for an address no upstream offered is dropped: no server
	// would answer it.
	l.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	mark = len(l.inj.frames)
	l.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.200"), serverID: gateway})
	if len(l.forwards(t, mark)) != 0 || l.fe.counted()["relay dropped: request for an address no upstream offered"] != 1 {
		t.Fatalf("unknown offer: %v", l.fe.counted())
	}
}

// RLS-7 (ADR 0010's amendment of 2026-12-10, point 17; ADR 0039 point
// 10): two servers answer one DISCOVER at once and their OFFERs are
// handled on two punt workers, so each is recorded in the transaction
// as the key's one holder: a REQUEST for either offered address finds
// the upstream that offered it. Read before the lock, the later reply
// wrote the record without the earlier one's offer, and under PROXY
// the client's REQUEST for that address went nowhere.
func TestOffersOfTwoServersHandledAtOnceAreBothRecorded(t *testing.T) {
	for round := 0; round < 10; round++ {
		l := relayRig(t)
		l.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
		var wg sync.WaitGroup
		for _, offer := range []serverFrame{
			{typ: dhcpv4.TypeOffer, src: kea1, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180, t1: 60},
			{typ: dhcpv4.TypeOffer, src: kea2, mac: subMAC, yiaddr: net.ParseIP("10.1.1.150"), lease: 180, t1: 60},
		} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				l.reply(t, offer)
			}()
		}
		wg.Wait()
		for address, upstream := range map[string]net.IP{"10.1.1.100": kea1, "10.1.1.150": kea2} {
			mark := len(l.inj.frames)
			l.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP(address), serverID: gateway})
			fw := l.forwards(t, mark)
			if len(fw) != 2 || !bytes.Equal(fw[0].opts[dhcpv4.OptServerID], upstream) {
				t.Fatalf("round %d: the request for %s was forwarded as %+v, want it to name %s: %v", round, address, fw, upstream, l.fe.counted())
			}
		}
	}
}

func TestProxyClientLeaseIsCappedAtTheUpstreamsRemainingLease(t *testing.T) {
	l := relayRig(t)
	l.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 40})
	l.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.100"), serverID: gateway})
	l.reply(t, serverFrame{typ: dhcpv4.TypeAck, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 40})
	acks := l.toClient(t, len(l.inj.frames)-1)
	// The profile's renewal-time (15) stands under the capped lease; its
	// rebinding-time (45) does not fit and gives way to the fraction.
	if u32(acks[0].opts[dhcpv4.OptLeaseTime]) != 40 || u32(acks[0].opts[dhcpv4.OptRenewalT1]) != 15 || u32(acks[0].opts[dhcpv4.OptRebindingT2]) != 35 {
		t.Fatalf("ack %+v", acks[0].opts)
	}
	// A local renewal later in the upstream's lease is capped at what
	// remains of it.
	l.now = t0.Add(10 * time.Second)
	l.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, ciaddr: net.ParseIP("10.1.1.100")})
	r := l.inj.last(t)
	if r.typ != dhcpv4.TypeAck || u32(r.opts[dhcpv4.OptLeaseTime]) != 30 || len(l.forwards(t, len(l.inj.frames)-1)) != 0 {
		t.Fatalf("local renewal %+v", r)
	}
}

// DH4-58, DH4-15 (ADR 0039 point 7): the proxy answers a renewal from
// the lease record before the upstream's T1, nothing reaching a
// server, and forwards one at or after T1, whose ACK refreshes the
// upstream arm; an INFORM is answered locally under PROXY and relayed
// under RELAY.
func TestProxyAnswersRenewalsLocallyUntilTheUpstreamsT1(t *testing.T) {
	l := relayRig(t)
	l.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180, t1: 60})
	l.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.100"), serverID: gateway})
	l.reply(t, serverFrame{typ: dhcpv4.TypeAck, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180, t1: 60})
	mark := len(l.inj.frames)
	l.now = t0.Add(15 * time.Second)
	l.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, ciaddr: net.ParseIP("10.1.1.100")})
	r := l.inj.last(t)
	if len(l.forwards(t, mark)) != 0 || r.typ != dhcpv4.TypeAck || !bytes.Equal(r.opts[dhcpv4.OptServerID], gateway) || u32(r.opts[dhcpv4.OptLeaseTime]) != 60 || l.fe.counted()["dhcpv4-proxy-answered-locally"] != 1 {
		t.Fatalf("before t1: %+v, %v", r, l.fe.counted())
	}
	b, _ := l.alloc.Lookup(keyProxy)
	if !b.ExpiresAt.Equal(l.now.Add(60*time.Second)) || !b.UpstreamServer.Equal(kea1) || !b.UpstreamRenewalAt.Equal(t0.Add(60*time.Second)) {
		t.Fatalf("lease after the local renewal %+v", b)
	}
	mark = len(l.inj.frames)
	l.now = t0.Add(60 * time.Second)
	l.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, ciaddr: net.ParseIP("10.1.1.100")})
	if fw := l.forwards(t, mark); len(fw) != 2 || fw[0].opts[dhcpv4.OptServerID] != nil {
		t.Fatalf("at t1: %+v", fw)
	}
	l.reply(t, serverFrame{typ: dhcpv4.TypeAck, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), ciaddr: net.ParseIP("10.1.1.100"), lease: 180, t1: 60})
	b, _ = l.alloc.Lookup(keyProxy)
	if !b.UpstreamExpiresAt.Equal(l.now.Add(180*time.Second)) || !b.UpstreamRenewalAt.Equal(l.now.Add(60*time.Second)) || !b.ExpiresAt.Equal(l.now.Add(60*time.Second)) {
		t.Fatalf("lease after the upstream renewal %+v", b)
	}
	if r := l.inj.last(t); r.typ != dhcpv4.TypeAck || !bytes.Equal(r.opts[dhcpv4.OptServerID], gateway) || u32(r.opts[dhcpv4.OptLeaseTime]) != 60 {
		t.Fatalf("forwarded renewal's ack %+v", r)
	}
}

func TestInformIsAnsweredLocallyUnderProxyAndForwardedUnderRelay(t *testing.T) {
	l := relayRig(t)
	for _, c := range []struct {
		ac  string
		vid uint32
		sid net.IP
		key string
	}{{"ac-proxy", 400, gateway, keyProxy}, {"ac-relay", 300, kea1, keyRelay}} {
		l.puntOn(t, c.ac, c.vid, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
		l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
		l.puntOn(t, c.ac, c.vid, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.100"), serverID: c.sid})
		l.reply(t, serverFrame{typ: dhcpv4.TypeAck, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
	}
	mark := len(l.inj.frames)
	l.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeInform, mac: subMAC, ciaddr: net.ParseIP("10.1.1.100"), params: []byte{3, 6}})
	r := l.inj.last(t)
	if len(l.forwards(t, mark)) != 0 || r.typ != dhcpv4.TypeAck || r.opts[dhcpv4.OptLeaseTime] != nil || !r.ciaddr.Equal(net.ParseIP("10.1.1.100")) {
		t.Fatalf("proxy inform %+v", r)
	}
	mark = len(l.inj.frames)
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeInform, mac: subMAC, ciaddr: net.ParseIP("10.1.1.100"), params: []byte{3, 6}})
	if fw := l.forwards(t, mark); len(fw) != 2 || !fw[0].ciaddr.Equal(net.ParseIP("10.1.1.100")) {
		t.Fatalf("relay inform forwards %+v", fw)
	}
	l.reply(t, serverFrame{typ: dhcpv4.TypeAck, mac: subMAC, ciaddr: net.ParseIP("10.1.1.100")})
	out := l.toClient(t, mark+2)
	if len(out) != 1 || !out[0].dst.Equal(net.ParseIP("10.1.1.100")) || out[0].opts[dhcpv4.OptLeaseTime] != nil {
		t.Fatalf("relayed inform ack %+v", out)
	}
}

// DH4-59, DH4-62: a CP restart replays the proxy binding with its
// upstream arm, so the next renewal is answered from it before T1 and
// a RELEASE restores the upstream identifier; a reply for a
// transaction the restart lost is dropped and counted.
func TestRestoreReplaysProxyBindingsAndDropsInFlightReplies(t *testing.T) {
	l := relayRig(t)
	l.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, src: kea2, mac: subMAC, yiaddr: net.ParseIP("10.1.1.150"), lease: 180, t1: 60})
	l.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.150"), serverID: gateway})
	l.reply(t, serverFrame{typ: dhcpv4.TypeAck, src: kea2, mac: subMAC, yiaddr: net.ParseIP("10.1.1.150"), lease: 180, t1: 60})
	// A second client's transaction is in flight at the restart.
	other := net.HardwareAddr{2, 0, 0, 0, 0, 8}
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: other})
	l.redisSrv.FlushAll()
	l2 := rigOver(t, l.ds, l.j, l.redis, l.store)
	l2.now = t0.Add(20 * time.Second)
	b, held := l2.alloc.Lookup(keyProxy)
	if !held || !b.Bound || !b.UpstreamServer.Equal(kea2) || !b.UpstreamRenewalAt.Equal(t0.Add(60*time.Second)) {
		t.Fatalf("restored lease %+v", b)
	}
	l2.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, ciaddr: net.ParseIP("10.1.1.150")})
	if r := l2.inj.last(t); r.typ != dhcpv4.TypeAck || len(l2.forwards(t, 0)) != 0 {
		t.Fatalf("renewal after restart %+v", r)
	}
	l2.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: other, yiaddr: net.ParseIP("10.1.1.101"), lease: 180})
	if l2.fe.counted()["reply for an unknown transaction"] != 1 {
		t.Fatalf("counters %v", l2.fe.counted())
	}
	mark := len(l2.inj.frames)
	l2.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeRelease, mac: subMAC, ciaddr: net.ParseIP("10.1.1.150"), serverID: gateway})
	if fw := l2.forwards(t, mark); len(fw) != 2 || !bytes.Equal(fw[0].opts[dhcpv4.OptServerID], kea2) {
		t.Fatalf("release after restart %+v", fw)
	}
}

// DH4-64: per server, the forwards, the replies, the instant of the
// last reply and the timeouts, the last counted when a key's next
// transaction finds the previous one unanswered past the timeout.
func TestPerServerCountersAndTimeouts(t *testing.T) {
	l := relayRig(t)
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, src: kea1, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
	l.pass(11 * time.Second)
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	s1, s2 := l.fe.server("10.100.9.1"), l.fe.server("10.100.9.2")
	if s1.forwarded != 2 || s2.forwarded != 2 || s1.replies != 1 || !s1.lastReply.Equal(t0) || s2.timeouts != 1 || s1.timeouts != 0 {
		t.Fatalf("servers %+v %+v", s1, s2)
	}
}

// OS-38 (ADR 0044 point 7): the per-server figures in the tree, under
// the profile's servers/server[address]/state (the list that replaced
// the leaf-list): forwarded, replies, timeouts and last-reply-at; the
// relay counts per address, so both profiles naming a server show the
// same; a server never forwarded to has no state.
func TestRelayServersState(t *testing.T) {
	l := relayRig(t)
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, src: kea1, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
	l.pass(11 * time.Second)
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	tree, err := l.state(t, ipoeRoot)
	if err != nil {
		t.Fatal(err)
	}
	server := "/subscriber-management/ipoe/profiles/profile[name=relay]/ipv4/servers/server[address=10.100.9.1]/state/"
	for p, want := range map[string]string{
		server + "address": "10.100.9.1", server + "counters/forwarded": "2", server + "counters/replies": "1", server + "counters/timeouts": "0",
		server + "last-reply-at": fmt.Sprint(t0.UnixNano()),
		"/subscriber-management/ipoe/profiles/profile[name=relay]/ipv4/servers/server[address=10.100.9.2]/state/counters/timeouts":     "1",
		"/subscriber-management/ipoe/profiles/profile[name=relay]/ipv4/servers/server[address=10.100.9.2]/state/last-reply-at":         "<absent>",
		"/subscriber-management/ipoe/profiles/profile[name=proxy]/ipv4/servers/server[address=10.100.9.1]/state/counters/forwarded":    "2",
		"/subscriber-management/ipoe/profiles/profile[name=relay-blue]/ipv4/servers/server[address=10.3.3.3]/state/counters/forwarded": "<absent>",
	} {
		if got := leafOf(tree, p); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
}

func ipIfSet(b []byte) net.IP {
	if b[0] == 0 && b[1] == 0 && b[2] == 0 && b[3] == 0 {
		return nil
	}
	return net.IP(append([]byte{}, b...))
}
