// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package dhcpv6

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The codec's refusals of malformed options (16: a message a server
// considers invalid is discarded) and the readers' edges: a truncated
// IA_NA, IA Address, IA_PD or IA Prefix, a prefix length over 128, a
// short status, a truncated encapsulated option, a label over 63
// octets, an empty message, a relay header too short, an IA Address
// status and an IA Prefix status.
func TestParseRefusesMalformedOptions(t *testing.T) {
	bad := map[string][]byte{
		"ia_na short":      clientMessage(TypeSolicit, cid, Option(OptIANA, make([]byte, 8))),
		"ia_addr short":    clientMessage(TypeSolicit, cid, IAOption(OptIANA, 1, 0, 0, Option(OptIAAddr, make([]byte, 10)))),
		"ia_pd short":      clientMessage(TypeSolicit, cid, Option(OptIAPD, make([]byte, 4))),
		"ia_prefix short":  clientMessage(TypeSolicit, cid, IAOption(OptIAPD, 1, 0, 0, Option(OptIAPrefix, make([]byte, 20)))),
		"prefix over 128":  clientMessage(TypeSolicit, cid, IAOption(OptIAPD, 1, 0, 0, Option(OptIAPrefix, append([]byte{0, 0, 0, 0, 0, 0, 0, 0, 200}, make([]byte, 16)...)))),
		"sub option trunc": clientMessage(TypeSolicit, cid, IAOption(OptIANA, 1, 0, 0, []byte{0, 5, 0, 40, 1})),
		"sub header trunc": clientMessage(TypeSolicit, cid, IAOption(OptIANA, 1, 0, 0, []byte{0, 5})),
		"option header":    clientMessage(TypeSolicit, cid, []byte{0, 1}),
	}
	for name, msg := range bad {
		if _, err := Parse(multicastFrame(msg)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := ParseMessage(nil); err == nil {
		t.Error("empty message accepted")
	}
	// The frame walk's refusals: a frame shorter than an Ethernet
	// header, a tag cut short, a version other than 6, a payload length
	// past the frame, a UDP length past the payload; a double-tagged
	// frame parses with both tags; the relay-level options in a client
	// message are skipped (21.18, rfc6939 6).
	good := multicastFrame(clientMessage(TypeSolicit, cid, Option(OptRemoteID, []byte{0, 0, 0x0d, 0xe9, 'r'}), Option(OptSubscriberID, []byte("s")), Option(OptClientLinkLayer, []byte{0, 1, 2, 0, 0, 0, 0, 7})))
	if _, err := Parse(good[:10]); err == nil {
		t.Error("a frame shorter than the ethernet header accepted")
	}
	if _, err := Parse(good[:15]); err == nil {
		t.Error("a frame cut inside the tag accepted")
	}
	version := append([]byte{}, good...)
	version[18] = 0x45
	if _, err := Parse(version); err == nil {
		t.Error("ipv4 version in an ipv6 frame accepted")
	}
	long := append([]byte{}, good...)
	long[18+4], long[18+5] = 0xff, 0xff
	if _, err := Parse(long); err == nil {
		t.Error("a payload length past the frame accepted")
	}
	udpLong := append([]byte{}, good...)
	udpLong[18+40+4], udpLong[18+40+5] = 0xff, 0xff
	if _, err := Parse(udpLong); err == nil {
		t.Error("a udp length past the payload accepted")
	}
	qinq := append(append([]byte{}, good[:16]...), 0x81, 0x00, 0x00, 7)
	qinq = append(qinq, good[16:]...)
	qinq[12], qinq[13] = 0x88, 0xa8
	m2, err := Parse(qinq)
	if err != nil || m2.OuterVlan != 100 || m2.InnerVlan != 7 || m2.Relayed() || !bytes.Equal(m2.ClientID, clientDU) {
		t.Fatalf("double-tagged frame %+v %v", m2, err)
	}
	if names := decodeDomainList([]byte{3, 'a', 'b', 'c'}); len(names) != 1 || names[0] != "abc" {
		t.Fatalf("a partial name read as %v", names)
	}
	if _, err := ParseMessage([]byte{TypeSolicit, 1}); err == nil {
		t.Error("short client header accepted")
	}
	if _, err := ParseMessage([]byte{TypeRelayForw, 1, 2}); err == nil {
		t.Error("short relay header accepted")
	}
	// A short status option reads as none; statuses inside an IA
	// Address and an IA Prefix are read; the IA_TA count.
	m, err := Parse(multicastFrame(clientMessage(TypeSolicit, cid,
		Option(OptStatusCode, []byte{1}),
		IAOption(OptIANA, 1, 0, 0, append(IAAddrOption(net.ParseIP("2001:db8::1"), 0, 0)[:0:0], append(IAAddrOption(net.ParseIP("2001:db8::1"), 0, 0)[:4], append(IAAddrOption(net.ParseIP("2001:db8::1"), 0, 0)[4:], StatusOption(StatusNotOnLink, "x")...)...)...)),
		IAOption(OptIAPD, 2, 0, 0, append(IAPrefixOption(&net.IPNet{IP: net.ParseIP("2001:db8::"), Mask: net.CIDRMask(56, 128)}, 0, 0), StatusOption(StatusNoPrefixAvail, "y")...)),
	)))
	if err != nil {
		t.Fatal(err)
	}
	if m.Status != nil {
		t.Fatal("a short status was read")
	}
	// The IA Address with a status inside: the option length must cover
	// the status, so rebuild it properly.
	withStatus := Option(OptIAAddr, append(IAAddrOption(net.ParseIP("2001:db8::1"), 0, 0)[4:], StatusOption(StatusNotOnLink, "x")...))
	m, err = Parse(multicastFrame(clientMessage(TypeSolicit, cid, IAOption(OptIANA, 1, 0, 0, withStatus),
		IAOption(OptIAPD, 2, 0, 0, Option(OptIAPrefix, append(IAPrefixOption(&net.IPNet{IP: net.ParseIP("2001:db8::"), Mask: net.CIDRMask(56, 128)}, 0, 0)[4:], StatusOption(StatusNoPrefixAvail, "y")...))))))
	if err != nil {
		t.Fatal(err)
	}
	if m.IANA[0].Addresses[0].Status == nil || m.IANA[0].Addresses[0].Status.Code != StatusNotOnLink || m.IAPD[0].Prefixes[0].Status == nil || m.IAPD[0].Prefixes[0].Status.Code != StatusNoPrefixAvail {
		t.Fatalf("encapsulated statuses %+v %+v", m.IANA[0].Addresses[0].Status, m.IAPD[0].Prefixes[0].Status)
	}
	// Labels over 63 octets and a truncated label end the domain list
	// read; a vendor class and user class too short to hold their field
	// read as empty; a client FQDN with no name.
	if names := decodeDomainList(append([]byte{70}, make([]byte, 70)...)); len(names) != 0 {
		t.Fatalf("bad label read as %v", names)
	}
	if names := decodeDomainList([]byte{3, 'a', 'b'}); len(names) != 0 {
		t.Fatalf("truncated label read as %v", names)
	}
	m, err = Parse(multicastFrame(clientMessage(TypeSolicit, cid, Option(OptVendorClass, []byte{0, 0, 0, 1, 0, 9}), Option(OptUserClass, []byte{0, 9}), Option(OptClientFQDN, []byte{0}), Option(OptPreference, []byte{1, 2}), Option(OptElapsedTime, []byte{1}), Option(OptInfoRefreshTime, []byte{1}))))
	if err != nil || m.VendorClass != "" || m.UserClass != "" || m.ClientFQDN != "" || m.HasPreference || m.ElapsedTime != 0 || m.InfoRefreshTime != 0 {
		t.Fatalf("short fields %+v %v", m, err)
	}
	// Datagram: a checksum that computes to zero is sent as all ones
	// (rfc8200 8.1).
	for filler := 0; filler < 1<<16; filler++ {
		msg := []byte{TypeReply, 0, 0, 0, byte(filler >> 8), byte(filler)}
		udp := make([]byte, udpHeaderLen, udpHeaderLen+len(msg))
		binary.BigEndian.PutUint16(udp[0:2], ServerPort)
		binary.BigEndian.PutUint16(udp[2:4], ClientPort)
		binary.BigEndian.PutUint16(udp[4:6], uint16(udpHeaderLen+len(msg)))
		udp = append(udp, msg...)
		if udpChecksum(gateway, clientLL, udp) == 0 {
			dg := Datagram(gateway, clientLL, ServerPort, ClientPort, msg)
			if binary.BigEndian.Uint16(dg[46:48]) != 0xffff {
				t.Fatalf("a zero checksum was not sent as all ones: %x", dg[46:48])
			}
			return
		}
	}
	t.Fatal("no filler made the checksum zero")
}

// failingAlloc refuses what it is told to, over the real allocator.
type failingAlloc struct {
	pipeline.Allocator
	offerErr, bindErr bool
}

var errJournal = errors.New("journal full")

func (f *failingAlloc) Offer6(req pipeline.AddressRequest, want pipeline.IA6Want, until time.Time) (pipeline.Binding, pipeline.IA6Result, error) {
	if f.offerErr {
		return pipeline.Binding{}, pipeline.IA6Result{}, errJournal
	}
	return f.Allocator.Offer6(req, want, until)
}

func (f *failingAlloc) Bind6(key string, na, pd bool, l pipeline.Lifetimes6) (pipeline.Binding, error) {
	if f.bindErr {
		return pipeline.Binding{}, errJournal
	}
	return f.Allocator.Bind6(key, na, pd, l)
}

// RS-2 on the IPv6 side: a reservation or a commit the Address stage
// refuses announces nothing (the message is dropped with the reason);
// the Rebind's recreation falls back to NoBinding when the Address
// stage refuses and when the IA has no pool; a PD hint outside the
// pool under the recreation is answered with lifetimes 0 and a held
// one with NoPrefixAvail; a Release naming a prefix the key does not
// hold gets NoBinding; a Decline without an address gets NoBinding.
func TestAddressStageRefusalsDropTheMessage(t *testing.T) {
	r := newRig(t)
	fa := &failingAlloc{Allocator: r.a, offerErr: true}
	if res := r.s.Handle(t0, req("k1", "dual"), message(t, TypeSolicit, cid, Option(OptRapidCommit, nil), iaNA(1)), r.d, fa); res.Event != EventDrop {
		t.Fatalf("solicit with a refused reservation %v", res.Event)
	}
	if res := r.s.Handle(t0, req("k1", "dual"), message(t, TypeRequest, cid, sid, iaNA(1)), r.d, fa); res.Event != EventDrop {
		t.Fatalf("request with a refused reservation %v", res.Event)
	}
	rep := decode(t, r.s.Handle(t0, req("k1", "dual"), message(t, TypeRebind, cid, iaNA(1, net.ParseIP("2001:db8:1::2"))), r.d, fa))
	if rep.status(t, 0, false) != StatusNoBinding {
		t.Fatalf("rebind with a refused reservation %+v", rep.IANA)
	}
	fa.offerErr, fa.bindErr = false, true
	if res := r.s.Handle(t0, req("k1", "dual"), message(t, TypeSolicit, cid, Option(OptRapidCommit, nil), iaNA(1)), r.d, fa); res.Event != EventDrop {
		t.Fatalf("solicit with a refused commit %v", res.Event)
	}
	if res := r.s.Handle(t0, req("k1", "dual"), message(t, TypeRequest, cid, sid, iaNA(1)), r.d, fa); res.Event != EventDrop {
		t.Fatalf("request with a refused commit %v", res.Event)
	}
	if res := r.s.Handle(t0, req("k1", "dual"), message(t, TypeRenew, cid, sid, iaNA(1)), r.d, fa); res.Event != EventDrop {
		t.Fatalf("renew with a refused commit %v", res.Event)
	}
	// The recreation: no pool for the IA type falls back to NoBinding; a
	// PD hint outside the pool is lifetimes 0; a held prefix is
	// NoPrefixAvail; a Renew or Rebind with no IA is dropped.
	rep = decode(t, r.s.Handle(t0, req("k2", "pdonly"), message(t, TypeRebind, cid, iaNA(1, net.ParseIP("2001:db8:1::2"))), r.d, r.a))
	if rep.status(t, 0, false) != StatusNoBinding {
		t.Fatalf("recreation without a pool %+v", rep.IANA)
	}
	rep = decode(t, r.s.Handle(t0, req("k2", "dual"), message(t, TypeRebind, cid, iaPD(2, cidr("2001:db8:900::/57"))), r.d, r.a))
	if len(rep.IAPD[0].Prefixes) != 1 || rep.IAPD[0].Prefixes[0].Valid != 0 {
		t.Fatalf("pd recreation off link %+v", rep.IAPD)
	}
	res := r.s.Handle(t0, req("k3", "dual"), message(t, TypeSolicit, cid, Option(OptRapidCommit, nil), iaPD(2)), r.d, r.a)
	held := res.Binding.PD.Prefix
	rep = decode(t, r.s.Handle(t0, req("k4", "dual"), message(t, TypeRebind, cid, iaPD(2, held)), r.d, r.a))
	if rep.status(t, 0, true) != StatusNoPrefixAvail {
		t.Fatalf("pd recreation of a held prefix %+v", rep.IAPD)
	}
	if res := r.s.Handle(t0, req("k3", "dual"), message(t, TypeRenew, cid, sid), r.d, r.a); res.Event != EventDrop {
		t.Fatal("a renew with no IA was answered")
	}
	if res := r.s.Handle(t0, req("k3", "dual"), message(t, TypeRequest, cid, sid), r.d, r.a); res.Event != EventDrop {
		t.Fatal("a request with no IA was answered")
	}
	// The recreation of an IA_NA whose address is inside the pool but a
	// reserved identifier: the Address stage's NotOnLink, lifetimes 0.
	rep = decode(t, r.s.Handle(t0, req("k6", "dual"), message(t, TypeRebind, cid, iaNA(1, net.ParseIP("2001:db8:1::"))), r.d, r.a))
	if len(rep.IANA[0].Addresses) != 1 || rep.IANA[0].Addresses[0].Valid != 0 {
		t.Fatalf("recreation of a reserved identifier %+v", rep.IANA)
	}
	// A second IA_NA in a Release is NoBinding.
	rep = decode(t, r.s.Handle(t0, req("k3", "dual"), message(t, TypeRelease, cid, sid, iaNA(1), iaNA(9)), r.d, r.a))
	if len(rep.IANA) < 1 || rep.IANA[len(rep.IANA)-1].IAID != 9 || rep.status(t, len(rep.IANA)-1, false) != StatusNoBinding {
		t.Fatalf("second ia_na in a release %+v", rep.IANA)
	}
	// A Release naming another prefix, a Decline naming no address.
	rep = decode(t, r.s.Handle(t0, req("k3", "dual"), message(t, TypeRelease, cid, sid, iaPD(2, cidr("2001:db8:900::/57"))), r.d, r.a))
	if rep.status(t, 0, true) != StatusNoBinding {
		t.Fatalf("release of another prefix %+v", rep.IAPD)
	}
	rep = decode(t, r.s.Handle(t0, req("k3", "dual"), message(t, TypeDecline, cid, sid, iaNA(1)), r.d, r.a))
	if rep.status(t, 0, false) != StatusNoBinding {
		t.Fatalf("decline without an address %+v", rep.IANA)
	}
	if samePrefix(nil, held) || samePrefix(held, nil) || !samePrefix(held, held) {
		t.Fatal("samePrefix")
	}
	// A Request whose IA_NA hint is on link but not the reservation is
	// re-reserved (18.3.2 MAY assign another); one with a hint the pool
	// knows nothing about on a PD-only profile reserves nothing for NA.
	rep = decode(t, r.s.Handle(t0, req("k5", "dual"), message(t, TypeRequest, cid, sid, iaNA(1, net.ParseIP("2001:db8:1::3"))), r.d, r.a))
	if rep.status(t, 0, false) != StatusSuccess {
		t.Fatalf("request with an on-link hint %+v", rep.IANA)
	}
	if !bytes.Equal(rep.ServerID, serverDU) {
		t.Fatal("server identifier")
	}
}

// DH6-160 at the proxy (rfc9915 21.12: "The server MUST NOT send this
// option"): an upstream's Server Unicast option does not reach the
// client under our DUID, and the options beside it do.
func TestProxyRewriteRemovesTheServerUnicastOption(t *testing.T) {
	unicast := Option(OptUnicast, net.ParseIP("2001:db8:fe:4::2").To16())
	dns := Option(OptDNSServers, net.ParseIP("2001:db8::53").To16())
	reply := clientMessage(TypeReply, cid, Option(OptServerID, []byte{0, 2, 0, 0, 0, 1, 'k'}), unicast, dns)
	ours := Relay{LinkAddress: net.ParseIP("2001:db8:1::1"), PeerAddress: clientLL}
	m, err := ParseMessage(RelayReply(ours, reply, nil))
	if err != nil {
		t.Fatal(err)
	}
	out := ProxyRewrite(m, Delivery{ServerDUID: serverDU})
	if bytes.Contains(out, unicast) {
		t.Fatalf("the server unicast option reached the client: %x", out)
	}
	if !bytes.Contains(out, dns) || !bytes.Contains(out, sid) || !bytes.Contains(out, cid) {
		t.Fatalf("the rewrite lost an option beside it: %x", out)
	}
}
