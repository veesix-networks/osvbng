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
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv4"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The dual-stack lab (design/dhcpv6-ipoe.md, "The frontend"): the
// loopback with both families' gateways, an IPv4 pool, an ipv6-pool
// and a pd-pool, a dual-stack profile with a short preferred lifetime,
// a v4-only and a v6-only profile, a disabled-ipv6 profile whose
// container remains, and one circuit per profile.
const dualDocument = `{
  "user-planes": {"user-plane": [
    {"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "access9"}}]}},
    {"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access9"}}]}}
  ]},
  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"}, "interfaces": {"interface": [
    {"config": {"id": "ci-lo0", "type": "LOOPBACK", "ipv4-address": ["10.1.1.1/24"], "ipv6-address": ["2001:db8:1::1/64"]}},
    {"config": {"id": "ci-lo4", "type": "LOOPBACK", "ipv4-address": ["10.2.2.1/24"]}}
  ]}}]},
  "subscriber-management": {
    "service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
    "ipv4-pools": {"ipv4-pool": [{"config": {"name": "homes", "prefix": "10.1.1.0/24", "range-start": "10.1.1.10", "range-end": "10.1.1.12", "dns-server": ["9.9.9.9"]}}]},
    "ipv6-pools": {"ipv6-pool": [{"config": {"name": "homes6", "prefix": "2001:db8:2::/64"}}]},
    "pd-pools": {"pd-pool": [{"config": {"name": "pd", "prefix": "2001:db8:100::/40", "delegated-length": 56}}]},
    "aaa": {
      "policies": {"policy": [
        {"config": {"name": "mac", "authentication-provider": "ACCEPT_ALL", "username-format": "$mac-address$"}},
        {"config": {"name": "local-mac", "authentication-provider": "LOCAL", "username-format": "$mac-address$"}}
      ]},
      "users": {"user": [{"config": {"username": "02:00:00:00:00:09", "ipv6-address": "2001:db8:2::99", "delegated-prefix": "2001:db8:900::/48", "slaac-prefix": "2001:db8:7::/64", "ipv6-dns-server": ["2001:db8::99"]}}]}
    },
    "subscriber-profiles": {"subscriber-profile": [
      {"config": {"name": "homes", "aaa-policy": "mac", "service-profile": "basic", "ipv4-pool": ["homes"], "ipv6-pool": ["homes6"], "pd-pool": ["pd"]}},
      {"config": {"name": "locals", "aaa-policy": "local-mac", "service-profile": "basic", "ipv4-pool": ["homes"], "ipv6-pool": ["homes6"], "pd-pool": ["pd"]}}
    ]},
    "ipoe": {"profiles": {"profile": [
      {"config": {"name": "dual", "mode": "SERVER"},
       "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET", "lease-time": 300}},
       "ipv6": {"config": {"enabled": true, "server-duid": "lab-bng", "preferred-lifetime": 120, "valid-lifetime": 240, "dns-server": ["2001:db8::53"], "dns-search": ["lab.example"]}}},
      {"config": {"name": "v4", "mode": "SERVER"}, "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET", "lease-time": 300}}},
      {"config": {"name": "v6", "mode": "SERVER"}, "ipv6": {"config": {"enabled": true, "server-duid": "lab-bng", "rapid-commit": false}}},
      {"config": {"name": "v6-off", "mode": "SERVER"},
       "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET"}},
       "ipv6": {"config": {"enabled": false, "server-duid": "lab-bng"}}},
      {"config": {"name": "relay6", "mode": "RELAY"},
       "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET"}, "servers": {"server": [{"config": {"address": "10.100.9.1"}}]}},
       "ipv6": {"config": {"enabled": true, "server-duid": "lab-bng"}, "servers": {"server": [{"config": {"address": "2001:db8:fe::9"}}]}}}
    ]}}
  },
  "access": {"circuits": {"circuit": [
    {"config": {"id": "ac-1", "punt-protocol": ["DHCPV4", "DHCPV6"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "homes", "ipoe-profile": "dual"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 100}}, {"config": {"position": 2, "vid": 7}}]}}},
    {"config": {"id": "ac-v4", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "homes", "ipoe-profile": "v4"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 101}}]}}},
    {"config": {"id": "ac-v6", "punt-protocol": ["DHCPV6"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "homes", "ipoe-profile": "v6"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 102}}]}}},
    {"config": {"id": "ac-off", "punt-protocol": ["DHCPV4", "DHCPV6"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "homes", "ipoe-profile": "v6-off"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 103}}]}}},
    {"config": {"id": "ac-nolo6", "punt-protocol": ["DHCPV4", "DHCPV6"], "unnumbered-interface": "ci-lo4", "subscriber-profile": "homes", "ipoe-profile": "dual"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 104}}]}}},
    {"config": {"id": "ac-local", "punt-protocol": ["DHCPV4", "DHCPV6"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "locals", "ipoe-profile": "dual"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 105}}]}}},
    {"config": {"id": "ac-relay6", "punt-protocol": ["DHCPV4", "DHCPV6"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "homes", "ipoe-profile": "relay6"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 106}}]}}},
    {"config": {"id": "ac-g", "punt-protocol": ["DHCPV4", "DHCPV6"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "homes", "ipoe-profile": "dual"},
     "handover": {"config": {"parent-type": "PORT", "port": "access9"}, "tags": {"tag": [{"config": {"position": 1, "vid": 109}}]}}}
  ]},
  "resilience-groups": {"resilience-group": [{"config": {"name": "srg-g", "virtual-mac": "02:00:5e:00:01:09", "gateway-ipv4-address": ["10.1.1.1"], "gateway-ipv6-address": ["2001:db8:1::1"], "active-member": "up1"},
    "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access9"]}}, {"config": {"user-plane": "up2", "logical-port": ["access9"]}}]}},
    {"config": {"name": "srg-0", "virtual-mac": "02:00:5e:00:01:00", "active-member": "up1"},
    "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}]}}]}}
}`

var (
	clientLL = net.ParseIP("fe80::ff:fe00:7")
	duid7    = []byte{0, 3, 0, 1, 2, 0, 0, 0, 0, 7}
	serverDU = dhcpv6.DUID(dhcpv6.VeesixEnterprise, "lab-bng")
)

// v6Frame is a client message as punted: tags intact, link-local to
// ff02::1:2, UDP 546 to 547, the checksum computed.
type v6Frame struct {
	typ      uint8
	mac      net.HardwareAddr
	duid     []byte
	serverID []byte
	rapid    bool
	na, pd   bool
	naAddr   net.IP
	pdPrefix *net.IPNet
	iaidNA   uint32
	iaidPD   uint32
	unicast  net.IP
	fqdn     string
	xid      uint32
	// The LDRA (rfc6221 6.1): ldra wraps the message in a Relay-forward
	// with link-address ::, peer-address the client's link-local,
	// Interface-Id "olt 0/1" and Remote-ID "DEV-1", hop-count hops;
	// nested adds that many further levels outside it (a relay behind
	// the LDRA's trusted port); srcIP is the datagram's source when not
	// the client's link-local (a real LDRA's own, or a GUA); pad adds
	// an option of that many octets (the budget case).
	ldra   bool
	hops   uint8
	nested int
	srcIP  net.IP
	pad    int
}

// ldraLevel is the LDRA's level as bngblaster and an access node build
// it (rfc6221 6.1): link-address ::, peer-address the client's
// link-local, the Interface-Id and the Remote-ID.
func ldraLevel(hop uint8, inner []byte) []byte {
	return dhcpv6.RelayForward(hop, net.IPv6unspecified, clientLL, inner,
		dhcpv6.Option(dhcpv6.OptInterfaceID, []byte("olt 0/1")), dhcpv6.RemoteIDOption(3561, []byte("DEV-1")))
}

func (c v6Frame) build() []byte {
	duid := c.duid
	if duid == nil {
		duid = append([]byte{0, 3, 0, 1}, c.mac...)
	}
	xid := c.xid
	if xid == 0 {
		xid = 0xabcdef
	}
	msg := []byte{c.typ, byte(xid >> 16), byte(xid >> 8), byte(xid)}
	msg = append(msg, dhcpv6.Option(dhcpv6.OptClientID, duid)...)
	if c.serverID != nil {
		msg = append(msg, dhcpv6.Option(dhcpv6.OptServerID, c.serverID)...)
	}
	msg = append(msg, dhcpv6.Option(dhcpv6.OptElapsedTime, []byte{0, 0})...)
	msg = append(msg, dhcpv6.Option(dhcpv6.OptORO, []byte{0, dhcpv6.OptDNSServers, 0, dhcpv6.OptDomainList})...)
	if c.rapid {
		msg = append(msg, dhcpv6.Option(dhcpv6.OptRapidCommit, nil)...)
	}
	if c.na {
		iaid := c.iaidNA
		if iaid == 0 {
			iaid = 1
		}
		var sub [][]byte
		if c.naAddr != nil {
			sub = append(sub, dhcpv6.IAAddrOption(c.naAddr, 0, 0))
		}
		msg = append(msg, dhcpv6.IAOption(dhcpv6.OptIANA, iaid, 0, 0, sub...)...)
	}
	if c.pd {
		iaid := c.iaidPD
		if iaid == 0 {
			iaid = 2
		}
		var sub [][]byte
		if c.pdPrefix != nil {
			sub = append(sub, dhcpv6.IAPrefixOption(c.pdPrefix, 0, 0))
		}
		msg = append(msg, dhcpv6.IAOption(dhcpv6.OptIAPD, iaid, 0, 0, sub...)...)
	}
	if c.fqdn != "" {
		dl, _ := dhcpv6.EncodeDomainList([]string{c.fqdn})
		msg = append(msg, dhcpv6.Option(dhcpv6.OptClientFQDN, append([]byte{0}, dl...))...)
	}
	if c.pad > 0 {
		msg = append(msg, dhcpv6.Option(9999, make([]byte, c.pad))...)
	}
	if c.ldra {
		msg = ldraLevel(c.hops, msg)
		for i := 0; i < c.nested; i++ {
			msg = dhcpv6.RelayForward(c.hops+1+uint8(i), net.IPv6unspecified, clientLL, msg, dhcpv6.Option(dhcpv6.OptInterfaceID, []byte("agg")))
		}
	}
	dst, dstMAC := dhcpv6.AllRelayAgentsAndServers, net.HardwareAddr{0x33, 0x33, 0, 1, 0, 2}
	if c.unicast != nil {
		dst, dstMAC = c.unicast, net.HardwareAddr{2, 0, 0x5e, 0, 1, 1}
	}
	src := clientLL
	if c.srcIP != nil {
		src = c.srcIP
	}
	ip := dhcpv6.Datagram(src, dst, dhcpv6.ClientPort, dhcpv6.ServerPort, msg)
	frame := append([]byte{}, dstMAC...)
	frame = append(frame, c.mac...)
	frame = append(frame, 0x81, 0x00, 0x00, 100, 0x81, 0x00, 0x00, 7, 0x86, 0xdd)
	return append(frame, ip...)
}

func (l *lab) punt6(t *testing.T, acID string, c v6Frame) {
	t.Helper()
	l.p.HandlePunt("up", &cpriv1.UpFrame{
		Circuit:  &cpriv1.CircuitRef{AcId: acID, Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: 100, InnerVlan: 7}}},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV6,
		Payload:  c.build(),
	})
}

// last6 is the last injected DHCPv6 reply taken apart.
func (f *fakeInjector) last6(t *testing.T) (*cpriv1.CpFrame, *dhcpv6.Message) {
	t.Helper()
	if len(f.frames) == 0 {
		t.Fatal("no reply injected")
	}
	fr := f.frames[len(f.frames)-1]
	p := fr.GetPayload()
	if p[0]>>4 != 6 {
		t.Fatalf("payload does not start at IPv6: %x", p[0])
	}
	m, err := dhcpv6.ParseMessage(p[48:])
	if err != nil {
		t.Fatal(err)
	}
	m.SrcIP, m.DstIP = net.IP(p[8:24]), net.IP(p[24:40])
	m.SrcPort, m.DstPort = binary.BigEndian.Uint16(p[40:42]), binary.BigEndian.Uint16(p[42:44])
	return fr, m
}

// ADR 0040 point 11 as amended 2026-11-10 (SGA-1 to SGA-3): a member of
// the circuit's group that is not associated does not refuse the
// Solicit; the Reply goes out, the admission is logged and counted,
// and the absent member gets the session from its full sync at its
// return. A member there without ipv6 or the ND offload still refuses
// by name (SGA-5).
func TestSolicitAdmittedWithAMemberNotAssociated(t *testing.T) {
	l := rigDoc(t, dualDocument)
	l.store.away = map[string]bool{"up2": true}
	l.punt6(t, "ac-g", v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true})
	if _, rep := l.inj.last6(t); rep.Type != dhcpv6.TypeReply || iaStatus(rep.IANA) != dhcpv6.StatusSuccess {
		t.Fatalf("reply with a member away: %+v", rep)
	}
	if c := l.fe.counted(); c["admitted: member absent"] != 1 || c["refused: ipv6 or nd offload not advertised"] != 0 {
		t.Fatalf("counters %v", c)
	}
	l.store.away = nil
	l.store.noIpv6 = true
	l.punt6(t, "ac-g", v6Frame{typ: dhcpv6.TypeSolicit, mac: net.HardwareAddr{2, 0, 0, 0, 0, 8}, rapid: true, na: true})
	if l.fe.counted()["refused: ipv6 or nd offload not advertised"] != 1 {
		t.Fatalf("a present member without ipv6 admitted: %v", l.fe.counted())
	}
}

func iaStatus(ia []dhcpv6.IANA) uint16 {
	if len(ia) == 0 || ia[0].Status == nil {
		return dhcpv6.StatusSuccess
	}
	return ia[0].Status.Code
}

// DH6-15, DH6-130, DH6-267 to DH6-271, DH6-273 to DH6-275, DH6-290,
// DH6-297, DH6-298, DH6-300 (ADR 0040 point 2): one subscriber key for
// both families, the circuit plus the MAC; a Solicit with Rapid Commit
// installs the session with both IPv6 members and the client's
// link-local as the next hop, the Dhcpv6Evidence arm on the context,
// the reply from the gateway to the client's source and MAC, 547 to
// 546, with the shared DNS lists; the DHCPv4 exchange then joins the
// same session with no second admission and the entity carries all
// three addresses; a DHCPv4 RELEASE narrows the session to IPv6, an
// IPv6 Release of the last arms ends it.
func TestDhcpv6SessionComesUpUnified(t *testing.T) {
	l := rigDoc(t, dualDocument)
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true, pd: true, fqdn: "cpe.lab"})
	fr, rep := l.inj.last6(t)
	if rep.Type != dhcpv6.TypeReply || !rep.RapidCommit || !bytes.Equal(rep.ServerID, serverDU) || !bytes.Equal(rep.ClientID, duid7) || iaStatus(rep.IANA) != dhcpv6.StatusSuccess || len(rep.IAPD) != 1 || rep.IAPD[0].Status != nil {
		t.Fatalf("reply %+v", rep)
	}
	// From the link-local of the circuit's group, which every circuit
	// has (ADR 0149).
	if !rep.SrcIP.Equal(net.ParseIP("fe80::5eff:fe00:100")) || !rep.DstIP.Equal(clientLL) || rep.SrcPort != 547 || rep.DstPort != 546 || fr.GetClientMac() != subMAC.String() || fr.GetProtocol() != cpriv1.Protocol_PROTOCOL_DHCPV6 {
		t.Fatalf("addressing %v %v %d %d %s", rep.SrcIP, rep.DstIP, rep.SrcPort, rep.DstPort, fr.GetClientMac())
	}
	if len(rep.DNS) != 1 || !rep.DNS[0].Equal(net.ParseIP("2001:db8::53")) || len(rep.DomainList) != 1 || rep.DomainList[0] != "lab.example" || rep.IANA[0].Addresses[0].Valid != 240 || rep.IANA[0].T1 != 60 {
		t.Fatalf("parameters %+v", rep)
	}
	addr, pfx := rep.IANA[0].Addresses[0].Address, rep.IAPD[0].Prefixes[0].Prefix
	if len(l.store.entities) != 1 {
		t.Fatalf("%d entities", len(l.store.entities))
	}
	a := l.store.entities[0].GetIpoeSession().GetAddressing()
	if a.GetIpv6Address() != addr.String() || a.GetDelegatedPrefix() != pfx.String() || a.GetIpv6NextHop() != clientLL.String() || a.GetIpv4Address() != "" || l.store.entities[0].GetIpoeSession().GetId() != pipeline.SessionID(key7) {
		t.Fatalf("entity %+v", a)
	}
	sc, ok := l.p.Sessions("IPOE"), true
	if !ok || len(sc) != 1 || sc[0].Key != key7 {
		t.Fatalf("sessions %+v", sc)
	}
	ev := l.sessionContext(t, key7)
	if ev.GetDhcpv6().GetDuid() != hex.EncodeToString(duid7) || ev.GetDhcpv6().GetLinkLocal() != clientLL.String() || ev.GetDhcpv6().GetIaidNa() != 1 || ev.GetDhcpv6().GetIaidPd() != 2 || ev.GetDhcpv6().GetHostname() != "cpe.lab" || ev.GetDhcpv6().GetProfile() != "dual" || ev.GetIpv6Address() != addr.String() || ev.GetDelegatedPrefix() != pfx.String() {
		t.Fatalf("context %+v", ev)
	}
	// The IPv4 family joins: a DISCOVER and REQUEST on the same MAC
	// re-use the session, no second admission record, the entity
	// re-asserted with all three addresses and the dhcpv4 evidence
	// beside the dhcpv6 one.
	admissions := len(l.live(t, journalv1.Kind_KIND_ADMISSION))
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	if l.inj.lastType(t) != dhcpv4.TypeOffer {
		t.Fatal("no offer for the joining family")
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: l.inj.last(t).yiaddr, serverID: serverIP})
	if l.inj.lastType(t) != dhcpv4.TypeAck {
		t.Fatal("no ack for the joining family")
	}
	if n := len(l.live(t, journalv1.Kind_KIND_ADMISSION)); n != admissions {
		t.Fatalf("the joining family left %d admission records", n)
	}
	e := l.store.entities[len(l.store.entities)-1].GetIpoeSession()
	if e.GetAddressing().GetIpv4Address() == "" || e.GetAddressing().GetIpv6Address() != addr.String() || e.GetAddressing().GetDelegatedPrefix() != pfx.String() || e.GetId() != pipeline.SessionID(key7) {
		t.Fatalf("dual-stack entity %+v", e.GetAddressing())
	}
	ev = l.sessionContext(t, key7)
	if ev.GetDhcpv4() == nil || ev.GetDhcpv6() == nil || ev.GetIpv4Address() == "" {
		t.Fatalf("context after the join %+v", ev)
	}
	if n := len(l.p.Sessions("IPOE")); n != 1 || len(l.store.deletions) != 0 {
		t.Fatalf("%d sessions, %d deletions after the join", n, len(l.store.deletions))
	}
	// The IPv6 Renew is answered from the binding through the same key.
	l.now = l.now.Add(time.Minute)
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeRenew, mac: subMAC, serverID: serverDU, na: true, naAddr: addr, pd: true, pdPrefix: pfx})
	if _, rep := l.inj.last6(t); rep.Type != dhcpv6.TypeReply || iaStatus(rep.IANA) != dhcpv6.StatusSuccess || !rep.IANA[0].Addresses[0].Address.Equal(addr) {
		t.Fatalf("renew %+v", rep)
	}
	// A DHCPv4 RELEASE narrows: the IPv6 arms stay, the entity loses
	// its IPv4 address, nothing is deleted.
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRelease, mac: subMAC, ciaddr: net.ParseIP(e.GetAddressing().GetIpv4Address()), serverID: serverIP})
	e = l.store.entities[len(l.store.entities)-1].GetIpoeSession()
	if e.GetAddressing().GetIpv4Address() != "" || e.GetAddressing().GetIpv6Address() != addr.String() || len(l.store.deletions) != 0 {
		t.Fatalf("narrowed entity %+v, deletions %d", e.GetAddressing(), len(l.store.deletions))
	}
	// The IPv6 Release of both IAs ends the session with User Request.
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeRelease, mac: subMAC, serverID: serverDU, na: true, naAddr: addr, pd: true, pdPrefix: pfx})
	if _, rep := l.inj.last6(t); rep.Type != dhcpv6.TypeReply || rep.Status == nil || rep.Status.Code != dhcpv6.StatusSuccess {
		t.Fatalf("release reply %+v", rep)
	}
	if len(l.store.deletions) != 1 || len(l.p.Sessions("IPOE")) != 0 {
		t.Fatalf("release did not end the session: %+v", l.store.deletions)
	}
	if c := l.fe.counted(); c["sessions-ended"] != 1 || c["dhcpv6-replies"] != 3 || c["dhcpv4-releases"] != 1 || c["dhcpv6-releases"] != 1 {
		t.Fatalf("counters %v", c)
	}
}

// ADR 0040 point 2, DH6-46: the first family admits once; the other
// family's Solicit while the attempt is in flight sends no second
// request to the provider, and a Solicit on an installed session with
// no IPv6 arm joins without AAA; a Solicit on an installed session
// that already holds IPv6 re-admits (the client re-establishing).
func TestSecondFamilyJoinsWithoutAccessRequest(t *testing.T) {
	l := rigDoc(t, dualDocument)
	// IPv4 first, stopped at the OFFER: the attempt is in flight.
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	offered := l.inj.last(t).yiaddr
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true})
	if _, rep := l.inj.last6(t); rep.Type != dhcpv6.TypeReply {
		t.Fatalf("solicit while the ipv4 attempt is in flight: %+v", rep)
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: offered, serverID: serverIP})
	if l.inj.lastType(t) != dhcpv4.TypeAck {
		t.Fatal("the request after the join was not acked")
	}
	if n := l.fe.counted()["refused: authenticate"]; n != 0 {
		t.Fatalf("%d refusals", n)
	}
	// One admission record was ever written for the key and it is gone.
	if n := len(l.live(t, journalv1.Kind_KIND_ADMISSION)); n != 0 {
		t.Fatalf("%d admissions in flight", n)
	}
	e := l.store.entities[len(l.store.entities)-1].GetIpoeSession().GetAddressing()
	if e.GetIpv4Address() != offered.String() || e.GetIpv6Address() == "" {
		t.Fatalf("entity %+v", e)
	}
	// The local user's IPv6 leaves ride the one admission: the IPv4
	// family first, then the Solicit takes the static address, prefix
	// and DNS without asking the provider again (a provider that would
	// refuse a second time is the proof).
	user := net.HardwareAddr{2, 0, 0, 0, 0, 9}
	l.punt(t, "ac-local", clientFrame{msgType: dhcpv4.TypeDiscover, mac: user})
	l.punt(t, "ac-local", clientFrame{msgType: dhcpv4.TypeRequest, mac: user, requested: l.inj.last(t).yiaddr, serverID: serverIP})
	// The user's slaac-prefix is the session's own /64 (ADR 0104,
	// SLA-1): bound at the install the ACK made and advertised to this
	// subscriber alone, with A set and L clear.
	local := l.store.entities[len(l.store.entities)-1].GetIpoeSession()
	if local.GetAddressing().GetSlaacPrefix() != "2001:db8:7::/64" || local.GetSlaac().GetPrefix() != "2001:db8:7::/64" ||
		!local.GetSlaac().GetAutonomous() || local.GetSlaac().GetOnLink() || l.fe.counted()["slaac-prefixes-bound"] != 1 {
		t.Fatalf("the user's slaac prefix at the install: %+v, counters %v", local, l.fe.counted())
	}
	if err := commit(t, l.ds, `{"subscriber-management": {"aaa": {"users": {"user": [{"config": {"username": "02:00:00:00:00:09", "enabled": false}}]}}}}`); err != nil {
		t.Fatal(err)
	}
	l.punt6(t, "ac-local", v6Frame{typ: dhcpv6.TypeSolicit, mac: user, rapid: true, na: true, pd: true})
	_, rep := l.inj.last6(t)
	if rep.Type != dhcpv6.TypeReply || !rep.IANA[0].Addresses[0].Address.Equal(net.ParseIP("2001:db8:2::99")) || rep.IAPD[0].Prefixes[0].Prefix.String() != "2001:db8:900::/48" || len(rep.DNS) != 1 || !rep.DNS[0].Equal(net.ParseIP("2001:db8::99")) {
		t.Fatalf("the joining family did not take the admission's ipv6 decisions: %+v %+v %v", rep.IANA, rep.IAPD, rep.DNS)
	}
}

// ADR 0040 point 3, DH6-95: a Solicit on a profile without ipv6 and a
// DISCOVER on one without ipv4 are dropped and counted by name; a
// circuit whose unnumbered interface has no IPv6 address refuses the
// IPv6 family by name and serves IPv4; the gate refuses a DHCPv6
// admission when a member lacks ipv6 or the ND offload.
func TestFamilyDropsAreCounted(t *testing.T) {
	l := rigDoc(t, dualDocument)
	l.punt6(t, "ac-v4", v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true})
	l.punt(t, "ac-v6", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.punt6(t, "ac-off", v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true})
	l.punt6(t, "ac-nolo6", v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true})
	if len(l.inj.frames) != 0 {
		t.Fatalf("%d replies on refused families", len(l.inj.frames))
	}
	// The IPv4 family of the same circuit reaches the engine (its
	// loopback is outside the pool, so the engine drops it by that
	// reason; the point is that the IPv6 refusal is per family).
	l.punt(t, "ac-nolo6", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	if c := l.fe.counted(); c["dropped"] != 1 || c["refused: profile serves no ipv4"] != 1 {
		t.Fatalf("the served family on ac-nolo6 was refused: %v", c)
	}
	// The unicast Solicit and the foreign server id are dropped before
	// any state (rfc9915 16).
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true, unicast: net.ParseIP("2001:db8:1::1")})
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeRequest, mac: subMAC, serverID: dhcpv6.DUID(dhcpv6.VeesixEnterprise, "other"), na: true})
	want := map[string]uint64{
		"refused: profile serves no ipv6":                          2,
		"refused: profile serves no ipv4":                          1,
		"refused: unnumbered interface ci-lo4 has no ipv6-address": 1,
		"dhcpv6 dropped: unicast client message":                   1,
		"dhcpv6 dropped: foreign server identifier":                1,
	}
	got := l.fe.counted()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%q counted %d, want %d (all: %v)", k, got[k], v, got)
		}
	}
	// The gate: a member without ipv6 and the ND offload refuses the
	// Solicit by name before any address is reserved.
	l.store.noIpv6 = true
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true})
	if l.fe.counted()["refused: ipv6 or nd offload not advertised"] != 1 {
		t.Fatalf("gate %v", l.fe.counted())
	}
	if _, held := l.alloc.Lookup(key7); held {
		t.Fatal("a refused solicit reserved an address")
	}
	l.store.noIpv6 = false
	// The v6-only profile without Rapid Commit: Advertise then Request.
	l.punt6(t, "ac-v6", v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true, pd: true})
	_, adv := l.inj.last6(t)
	if adv.Type != dhcpv6.TypeAdvertise || !adv.HasPreference || adv.Preference != 255 || len(l.store.entities) != 0 {
		t.Fatalf("advertise %+v, %d entities", adv, len(l.store.entities))
	}
	l.punt6(t, "ac-v6", v6Frame{typ: dhcpv6.TypeRequest, mac: subMAC, serverID: serverDU, na: true, naAddr: adv.IANA[0].Addresses[0].Address, pd: true})
	if _, rep := l.inj.last6(t); rep.Type != dhcpv6.TypeReply || len(l.store.entities) != 1 || l.store.entities[0].GetIpoeSession().GetAddressing().GetIpv4Address() != "" {
		t.Fatalf("v6-only request %+v, %d entities", rep, len(l.store.entities))
	}
}

// The live toggle (design/dhcpv6-ipoe.md, "The frontend"; Brandon,
// 2026-10-24): clearing a family's enabled leaf on a profile with
// sessions up retires that family's arms at the commit and leaves the
// other family forwarding; the retired arm's Renew is answered with
// lifetimes 0 and the address freed; a new Solicit is dropped; setting
// the leaf again serves the next Solicit; clearing ipv4 frees the IPv4
// lease and the next renewal is NAKed; removing the container frees
// outright; a profile whose last family goes ends the session.
func TestFamilyToggleEndsTheArm(t *testing.T) {
	l := rigDoc(t, dualDocument)
	l.fe.SetCore(l.p)
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true, pd: true})
	_, rep := l.inj.last6(t)
	addr, pfx := rep.IANA[0].Addresses[0].Address, rep.IAPD[0].Prefixes[0].Prefix
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	v4 := l.inj.last(t).yiaddr
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: v4, serverID: serverIP})
	entities := len(l.store.entities)
	// ipv6 off: the sweep retires the IPv6 arms and the entity drops
	// them; IPv4 stays; nothing is deleted.
	if err := commit(t, l.ds, `{"subscriber-management": {"ipoe": {"profiles": {"profile": [{"config": {"name": "dual"}, "ipv6": {"config": {"enabled": false}}}]}}}}`); err != nil {
		t.Fatal(err)
	}
	l.fe.OnCommitted(bus.Event{})
	e := l.store.entities[len(l.store.entities)-1].GetIpoeSession().GetAddressing()
	if len(l.store.entities) != entities+1 || e.GetIpv6Address() != "" || e.GetDelegatedPrefix() != "" || e.GetIpv4Address() != v4.String() || len(l.store.deletions) != 0 {
		t.Fatalf("after ipv6 off: %+v, %d deletions", e, len(l.store.deletions))
	}
	b, _ := l.alloc.Lookup(key7)
	if b.NA == nil || !b.NA.Retired || b.NA.Bound || b.PD == nil || !b.PD.Retired {
		t.Fatalf("arms not retired %+v %+v", b.NA, b.PD)
	}
	if c := l.fe.counted(); c["ipv6-families-ended"] != 1 {
		t.Fatalf("counters %v", c)
	}
	// The retired arm's Renew: lifetimes 0 and freed; a new Solicit is
	// dropped and counted.
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeRenew, mac: subMAC, serverID: serverDU, na: true, naAddr: addr, pd: true, pdPrefix: pfx})
	if _, rep := l.inj.last6(t); rep.Type != dhcpv6.TypeReply || rep.IANA[0].Addresses[0].Valid != 0 || rep.IAPD[0].Prefixes[0].Valid != 0 {
		t.Fatalf("retired renew %+v", rep)
	}
	if b, _ := l.alloc.Lookup(key7); b.NA != nil || b.PD != nil || b.Address == nil {
		t.Fatalf("after the lifetimes-0 reply %+v", b)
	}
	replies := len(l.inj.frames)
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true})
	if len(l.inj.frames) != replies || l.fe.counted()["refused: profile serves no ipv6"] != 1 {
		t.Fatalf("a solicit on the disabled family was answered: %v", l.fe.counted())
	}
	// ipv6 on again: the next Solicit joins the session.
	if err := commit(t, l.ds, `{"subscriber-management": {"ipoe": {"profiles": {"profile": [{"config": {"name": "dual"}, "ipv6": {"config": {"enabled": true}}}]}}}}`); err != nil {
		t.Fatal(err)
	}
	l.fe.OnCommitted(bus.Event{})
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true, pd: true})
	if _, rep := l.inj.last6(t); rep.Type != dhcpv6.TypeReply {
		t.Fatalf("solicit after re-enable %+v", rep)
	}
	e = l.store.entities[len(l.store.entities)-1].GetIpoeSession().GetAddressing()
	if e.GetIpv6Address() == "" || e.GetIpv4Address() != v4.String() || len(l.store.deletions) != 0 {
		t.Fatalf("after re-enable %+v", e)
	}
	// ipv4 off: the IPv4 lease is freed at the commit, the entity keeps
	// IPv6, the client's renewal is NAKed and its DISCOVER dropped.
	if err := commit(t, l.ds, `{"subscriber-management": {"ipoe": {"profiles": {"profile": [{"config": {"name": "dual"}, "ipv4": {"config": {"enabled": false}}}]}}}}`); err != nil {
		t.Fatal(err)
	}
	l.fe.OnCommitted(bus.Event{})
	e = l.store.entities[len(l.store.entities)-1].GetIpoeSession().GetAddressing()
	if e.GetIpv4Address() != "" || e.GetIpv6Address() == "" || len(l.store.deletions) != 0 || l.fe.counted()["ipv4-families-ended"] != 1 {
		t.Fatalf("after ipv4 off %+v %v", e, l.fe.counted())
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, ciaddr: v4})
	if l.fe.counted()["refused: profile serves no ipv4"] != 1 {
		t.Fatalf("a renewal on the disabled family was served: %v", l.fe.counted())
	}
	// The ipv6 container removed outright: the arms go with no
	// retirement, the session has nothing left and ends with Admin Reset.
	if err := commit(t, l.ds, `{"subscriber-management": {"ipoe": {"profiles": {"profile": [{"config": {"name": "dual"}, "ipv4": {"config": {"enabled": true}}}]}}}}`); err != nil {
		t.Fatal(err)
	}
	l.fe.OnCommitted(bus.Event{})
	if err := commitDelete(t, l.ds, "/subscriber-management/ipoe/profiles/profile[name=dual]/ipv6"); err != nil {
		t.Fatal(err)
	}
	l.fe.OnCommitted(bus.Event{})
	if len(l.store.deletions) != 1 || l.fe.counted()["sessions-ended"] != 1 {
		t.Fatalf("the last family's removal did not end the session: %+v %v", l.store.deletions, l.fe.counted())
	}
	if _, held := l.alloc.Lookup(key7); held {
		t.Fatal("the lease survived")
	}
}

// The verifiers (ADR 0040 points 4 and 5): server-duid required with
// ipv6 enabled, the lifetimes and timers ordered, the circuit punting
// each family it serves.
func TestIpv6ServerLeavesAndVerifiers(t *testing.T) {
	cases := []struct{ name, ipv6, want string }{
		{"ordered", `"enabled": true, "server-duid": "x", "preferred-lifetime": 600, "valid-lifetime": 1200, "renewal-time": 300, "rebinding-time": 480`, ""},
		{"preferred over valid", `"enabled": true, "server-duid": "x", "preferred-lifetime": 1200, "valid-lifetime": 600`, "preferred-lifetime 1200 exceeds valid-lifetime"},
		{"t1 at preferred", `"enabled": true, "server-duid": "x", "preferred-lifetime": 600, "valid-lifetime": 1200, "renewal-time": 600`, "renewal-time 600 is not earlier"},
		{"t2 at preferred", `"enabled": true, "server-duid": "x", "preferred-lifetime": 600, "valid-lifetime": 1200, "rebinding-time": 600`, "rebinding-time 600 is not earlier"},
		{"t1 after t2", `"enabled": true, "server-duid": "x", "preferred-lifetime": 600, "valid-lifetime": 1200, "renewal-time": 400, "rebinding-time": 300`, "renewal-time 400 is later than rebinding-time"},
		{"duid too long", `"enabled": true, "server-duid": "` + strings.Repeat("x", 129) + `"`, "server-duid"},
		{"lifetime under a minute", `"enabled": true, "server-duid": "x", "preferred-lifetime": 30`, "preferred-lifetime"},
	}
	for _, c := range cases {
		err := commit(t, start(t), families("", c.ipv6))
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: want %q, got %v", c.name, c.want, err)
		}
	}
	// ipoe-punt: a circuit bound to a dual-stack profile punts both.
	ds := start(t)
	if err := commit(t, ds, dualDocument); err != nil {
		t.Fatal(err)
	}
	err := commitDelete(t, ds, "/access/circuits/circuit[id=ac-1]/config/punt-protocol")
	if err == nil || !strings.Contains(err.Error(), "punt-protocol lists no DHCPV") {
		t.Fatalf("ipoe-punt: %v", err)
	}
	err = commit(t, ds, `{"access": {"circuits": {"circuit": [{"config": {"id": "ac-v6", "ipoe-profile": "dual"}}]}}}`)
	if err == nil || !strings.Contains(err.Error(), "serves ipv4 but punt-protocol lists no DHCPV4") {
		t.Fatalf("ipoe-punt on a rebind: %v", err)
	}
}
