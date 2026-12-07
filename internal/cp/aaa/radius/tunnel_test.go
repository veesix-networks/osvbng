// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"bytes"
	"net"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"layeh.com/radius"
	"layeh.com/radius/rfc2865"
	"layeh.com/radius/rfc2866"
	"layeh.com/radius/rfc2867"
	"layeh.com/radius/rfc2868"
	"layeh.com/radius/rfc2869"
	"layeh.com/radius/vendors/microsoft"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// tunnelReader is reader() with a registry that hands off L2TP (3).
func tunnelReader() (*Provider, names) {
	pr, n := reader()
	pr.handsOff = func(t uint32) bool { return t == 3 }
	return pr, n
}

// tagged adds one rfc2868 attribute in its integer form (Tag and a
// three octet value) or its string form (Tag then the string).
func integer(typ radius.Type, tag byte, v uint32) func(*radius.Packet) {
	return func(p *radius.Packet) {
		p.Add(typ, radius.Attribute{tag, byte(v >> 16), byte(v >> 8), byte(v)})
	}
}

func text(typ radius.Type, tag byte, v string) func(*radius.Packet) {
	return func(p *radius.Packet) {
		if tag == 0xFF {
			// No Tag octet at all: the string starts above 0x1F.
			p.Add(typ, radius.Attribute(v))
			return
		}
		p.Add(typ, radius.Attribute(append([]byte{tag}, v...)))
	}
}

// l2tpSet is a usable set's attributes under one Tag.
func l2tpSet(tag byte, server string) []func(*radius.Packet) {
	return []func(*radius.Packet){
		integer(rfc2868.TunnelType_Type, tag, 3),
		integer(rfc2868.TunnelMediumType_Type, tag, 1),
		text(rfc2868.TunnelServerEndpoint_Type, tag, server),
	}
}

func read(t *testing.T, fill ...func(*radius.Packet)) (pipeline.AuthResult, error, *Provider) {
	t.Helper()
	pr, n := tunnelReader()
	res, err := pr.readAccept(acceptPacket(fill...), nil, n, nil, 0)
	return res, err, pr
}

// rfc2868 3.1 (ADR 0074 point 4 as amended 2026-12-06): on a tunnel
// terminator an Accept that names the protocol in use, the hint echoed
// back, admits the session with its tunnel attributes ignored and
// counted and its addresses kept; one naming only other protocols is a
// reject.
func TestATerminatorAcceptsTheProtocolInUseAndIgnoresTheTunnel(t *testing.T) {
	pr, n := tunnelReader()
	res, err := pr.readAccept(acceptPacket(integer(rfc2868.TunnelType_Type, 0, 3), integer(rfc2868.TunnelMediumType_Type, 0, 1),
		text(rfc2868.TunnelServerEndpoint_Type, 0, "192.0.2.1"), func(p *radius.Packet) { rfc2869.FramedPool_AddString(p, "homes") }), nil, n, nil, 3)
	if err != nil || res.Tunnels != nil || res.IPv4Pool != "homes" || pr.drops["tunnel attributes ignored on a tunnel terminator"] != 1 {
		t.Fatalf("result %+v err %v drops %v", res, err, pr.drops)
	}
	// The hint echoed with no endpoint is no unusable set either.
	if _, err := pr.readAccept(acceptPacket(integer(rfc2868.TunnelType_Type, 0, 3)), nil, n, nil, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := pr.readAccept(acceptPacket(integer(rfc2868.TunnelType_Type, 1, 1)), nil, n, nil, 3); err == nil || !strings.Contains(err.Error(), "rfc2868 3.1") {
		t.Fatalf("another protocol: %v", err)
	}
}

// rfc2868 3 (ADR 0074 point 2, L2TP-RAD-1): attributes with one Tag
// from 0x01 to 0x1F are one set, two Tags two sets.
func TestTunnelAttributesWithOneTagAreOneSet(t *testing.T) {
	fill := append(l2tpSet(1, "192.0.2.1"), l2tpSet(2, "192.0.2.2")...)
	fill = append(fill, text(rfc2868.TunnelPrivateGroupID_Type, 2, "pg-2"), text(rfc2868.TunnelAssignmentID_Type, 1, "t1"))
	res, err, _ := read(t, fill...)
	if err != nil {
		t.Fatal(err)
	}
	want := []pipeline.TunnelSet{
		{Type: 3, Medium: 1, ServerEndpoint: "192.0.2.1", AssignmentID: "t1"},
		{Type: 3, Medium: 1, ServerEndpoint: "192.0.2.2", PrivateGroupID: "pg-2"},
	}
	if !reflect.DeepEqual(res.Tunnels, want) {
		t.Fatalf("sets %+v", res.Tunnels)
	}
}

// rfc2868 3.3 to 3.10 (L2TP-RAD-8): a string attribute's first octet
// above 0x1F is the string's own first octet, and the attribute is the
// untagged set's.
func TestAFirstOctetAbove0x1FIsTheStringsFirstOctet(t *testing.T) {
	res, err, _ := read(t, integer(rfc2868.TunnelType_Type, 0, 3), text(rfc2868.TunnelServerEndpoint_Type, 0xFF, "192.0.2.9"),
		text(rfc2868.TunnelClientAuthID_Type, 0xFF, "lac.example"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tunnels) != 1 || res.Tunnels[0].ServerEndpoint != "192.0.2.9" || res.Tunnels[0].ClientAuthID != "lac.example" {
		t.Fatalf("sets %+v", res.Tunnels)
	}
}

// ADR 0074 point 2: the untagged attributes are a set of their own and
// never a default for a tagged one.
func TestUntaggedAttributesAreASetOfTheirOwn(t *testing.T) {
	fill := append(l2tpSet(1, "192.0.2.1"), l2tpSet(0, "192.0.2.5")...)
	fill = append(fill, text(rfc2868.TunnelServerAuthID_Type, 0, "lns.example"))
	res, err, _ := read(t, fill...)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tunnels) != 2 || res.Tunnels[0].ServerAuthID != "" || res.Tunnels[1].ServerAuthID != "lns.example" {
		t.Fatalf("sets %+v", res.Tunnels)
	}
}

// ADR 0074 point 5 (L2TP-RAD-2, rfc2868 3.8): lowest Tunnel-Preference
// first, an absent one last, equals in the Accept's order.
func TestSetsAreSortedByPreferenceWithAbsentLast(t *testing.T) {
	var fill []func(*radius.Packet)
	for i, pref := range []int{-1, 20, 10, 20} {
		tag := byte(i + 1)
		fill = append(fill, l2tpSet(tag, "192.0.2."+string(rune('1'+i)))...)
		if pref >= 0 {
			fill = append(fill, integer(rfc2868.TunnelPreference_Type, tag, uint32(pref)))
		}
	}
	res, err, _ := read(t, fill...)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range res.Tunnels {
		got = append(got, s.ServerEndpoint)
	}
	if want := []string{"192.0.2.3", "192.0.2.2", "192.0.2.4", "192.0.2.1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("order %v", got)
	}
}

// rfc2868 3.8 (ADR 0074 point 5): the order holds whatever order the
// Accept carried the sets in, a set with no preference after one that
// has it and a higher preference after a lower.
func TestSetsSortWhenTheAcceptListsThemOutOfOrder(t *testing.T) {
	fill := append(l2tpSet(1, "192.0.2.1"), integer(rfc2868.TunnelPreference_Type, 1, 10))
	fill = append(fill, l2tpSet(2, "192.0.2.2")...)
	fill = append(fill, l2tpSet(3, "192.0.2.3")...)
	fill = append(fill, integer(rfc2868.TunnelPreference_Type, 3, 20))
	res, err, _ := read(t, fill...)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range res.Tunnels {
		got = append(got, s.ServerEndpoint)
	}
	if want := []string{"192.0.2.1", "192.0.2.3", "192.0.2.2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("order %v", got)
	}
}

// rfc2865 5 and rfc2868 3: a tunnel attribute with no value has no Tag
// to place it in a set, so it is dropped and counted and the set it sat
// beside still serves.
func TestAnEmptyTunnelAttributeIsDroppedAndCounted(t *testing.T) {
	fill := append(l2tpSet(1, "192.0.2.1"), func(p *radius.Packet) { p.Add(rfc2868.TunnelAssignmentID_Type, radius.Attribute{}) })
	res, err, pr := read(t, fill...)
	if err != nil || len(res.Tunnels) != 1 || pr.drops["tunnel attribute empty"] != 1 {
		t.Fatalf("result %+v err %v drops %v", res, err, pr.drops)
	}
}

// rfc2868 3 (ADR 0074 point 2): a set is one tunnel, so one attribute
// type twice under one Tag makes the set ambiguous, for the integer
// attributes and the Tunnel-Password alike; the set is dropped and
// counted while another set still serves.
func TestAnAttributeRepeatedInOneSetDropsTheSet(t *testing.T) {
	for name, repeat := range map[string]func(*radius.Packet){
		"tunnel type": integer(rfc2868.TunnelType_Type, 1, 3),
		"password":    func(p *radius.Packet) { p.Add(rfc2868.TunnelPassword_Type, radius.Attribute{1, 0, 0, 0}) },
	} {
		t.Run(name, func(t *testing.T) {
			fill := append(l2tpSet(1, "192.0.2.1"), l2tpSet(2, "192.0.2.2")...)
			if name == "password" {
				fill = append(fill, func(p *radius.Packet) { p.Add(rfc2868.TunnelPassword_Type, radius.Attribute{1, 0, 0, 0}) })
			}
			fill = append(fill, repeat)
			res, err, pr := read(t, fill...)
			if err != nil || len(res.Tunnels) != 1 || res.Tunnels[0].ServerEndpoint != "192.0.2.2" || len(pr.drops) == 0 {
				t.Fatalf("result %+v err %v drops %v", res, err, pr.drops)
			}
		})
	}
}

// ADR 0074 point 3 (L2TP-RAD-3, rfc2868 3.1): a set is usable only when
// its Tunnel-Type has a handoff provider; a set without one is dropped
// and counted, and the good set beside it still serves.
func TestUsableSetNeedsATunnelTypeWithAProvider(t *testing.T) {
	fill := append(l2tpSet(1, "192.0.2.1"), integer(rfc2868.TunnelType_Type, 2, 1), text(rfc2868.TunnelServerEndpoint_Type, 2, "192.0.2.2"))
	fill = append(fill, text(rfc2868.TunnelServerEndpoint_Type, 3, "192.0.2.3"))
	res, err, pr := read(t, fill...)
	if err != nil || len(res.Tunnels) != 1 || res.Tunnels[0].ServerEndpoint != "192.0.2.1" {
		t.Fatalf("sets %+v err %v", res.Tunnels, err)
	}
	if pr.drops["tunnel set dropped, tunnel-type has no provider"] != 1 || pr.drops["tunnel set dropped, no tunnel-type"] != 1 {
		t.Fatalf("drops %v", pr.drops)
	}
}

// ADR 0074 point 3 (L2TP-RAD-6, rfc2868 3.2 to 3.4): a medium that does
// not agree with the endpoint's literal drops the set; an absent one is
// taken from the literal.
func TestMediumTypeMustAgreeWithTheEndpointLiteral(t *testing.T) {
	res, err, pr := read(t,
		integer(rfc2868.TunnelType_Type, 1, 3), integer(rfc2868.TunnelMediumType_Type, 1, 1), text(rfc2868.TunnelServerEndpoint_Type, 1, "2001:db8::1"),
		integer(rfc2868.TunnelType_Type, 2, 3), text(rfc2868.TunnelServerEndpoint_Type, 2, "2001:db8::2"))
	if err != nil || len(res.Tunnels) != 1 || res.Tunnels[0].Medium != 2 || res.Tunnels[0].ServerEndpoint != "2001:db8::2" {
		t.Fatalf("sets %+v err %v", res.Tunnels, err)
	}
	if pr.drops["tunnel set dropped, tunnel-medium-type disagrees with the endpoint"] != 1 {
		t.Fatalf("drops %v", pr.drops)
	}
}

// ADR 0074 point 3 (L2TP-RAD-7, rfc2868 3.4: the endpoint MUST be in an
// Accept that wants a tunnel).
func TestASetWithoutAServerEndpointIsDroppedAndCounted(t *testing.T) {
	_, err, pr := read(t, append(l2tpSet(1, "192.0.2.1"), integer(rfc2868.TunnelType_Type, 2, 3))...)
	if err != nil || pr.drops["tunnel set dropped, no tunnel-server-endpoint"] != 1 {
		t.Fatalf("err %v drops %v", err, pr.drops)
	}
}

// ADR 0074 point 3 (L2TP-RAD-9): an endpoint is a dotted-decimal IPv4
// address or an IPv6 literal; an FQDN is the recorded gap, dropped and
// counted. A client endpoint must be an address of the set's family;
// whether it is the group's local address is the provider's test.
func TestAnFqdnServerEndpointDropsTheSet(t *testing.T) {
	_, err, pr := read(t, append(l2tpSet(1, "lns.example.net"), append(l2tpSet(2, "192.0.2.2"), text(rfc2868.TunnelClientEndpoint_Type, 2, "2001:db8::9"))...)...)
	if err == nil || pr.drops["tunnel set dropped, tunnel-server-endpoint is not an address"] != 1 ||
		pr.drops["tunnel set dropped, tunnel-client-endpoint is not an address of the set's family"] != 1 {
		t.Fatalf("err %v drops %v", err, pr.drops)
	}
}

// ADR 0074 point 4 (L2TP-RAD-4): tunnel attributes and no usable set is
// the provider's "accept treated as a reject"; an Accept with no tunnel
// attribute at all is a plain Accept.
func TestAnAcceptWithNoUsableSetIsAReject(t *testing.T) {
	if _, err, _ := read(t, integer(rfc2868.TunnelType_Type, 1, 3)); err == nil || !strings.Contains(err.Error(), "no usable tunnel set") {
		t.Fatalf("err %v", err)
	}
	if res, err, _ := read(t); err != nil || res.Tunnels != nil {
		t.Fatalf("plain accept %+v %v", res, err)
	}
	// A set repeating an attribute is not a tunnel the RFC describes.
	if _, err, pr := read(t, append(l2tpSet(1, "192.0.2.1"), text(rfc2868.TunnelServerEndpoint_Type, 1, "192.0.2.2"))...); err == nil ||
		pr.drops["tunnel set dropped, an attribute repeated in one set"] != 1 {
		t.Fatalf("err %v", err)
	}
	// An integer attribute whose Tag is above 0x1F is no Tag the RFC
	// defines: counted, and its set lacks it.
	if _, err, pr := read(t, integer(rfc2868.TunnelType_Type, 0x20, 3), text(rfc2868.TunnelServerEndpoint_Type, 0, "192.0.2.1")); err == nil ||
		pr.drops["tunnel attribute malformed"] != 1 {
		t.Fatalf("err %v", err)
	}
}

// rfc2809 9 (L2TP-RAD-51): with a usable set the address assignment
// attributes are ignored and counted, even one naming a pool this CP
// lacks, which without a tunnel is a reject.
func TestAddressAttributesAreIgnoredAndCountedWithAUsableSet(t *testing.T) {
	fill := append(l2tpSet(1, "192.0.2.1"),
		func(p *radius.Packet) {
			rfc2865.FramedIPAddress_Add(p, net.IPv4(10, 1, 1, 50))
			rfc2869.FramedPool_AddString(p, "no-such-pool")
			microsoft.MSPrimaryDNSServer_Add(p, net.IPv4(9, 9, 9, 9))
			rfc2865.SessionTimeout_Add(p, 600)
		})
	res, err, pr := read(t, fill...)
	if err != nil {
		t.Fatal(err)
	}
	if res.IPv4Address != nil || res.IPv4Pool != "" || res.DNS != nil || res.SessionTimeout != 600 || len(res.Tunnels) != 1 {
		t.Fatalf("result %+v", res)
	}
	if pr.drops["address attribute ignored with a tunnel set"] != 3 {
		t.Fatalf("drops %v", pr.drops)
	}
	// ADR 0079 point 14: no L3 service for a handed-off session, so a
	// NAT pool this CP lacks is ignored, never a refusal.
	res, err, pr = read(t, append(l2tpSet(1, "192.0.2.1"), func(p *radius.Packet) {
		p.Add(rfc2865.VendorSpecific_Type, veesixVSA(veesixNatPool, "no-such-pool"))
	})...)
	if err != nil || res.NatPool != "" || pr.drops["veesix-nat-pool ignored with a tunnel set"] != 1 {
		t.Fatalf("nat pool: %+v %v %v", res, err, pr.drops)
	}
}

// rfc2868 3.5 (L2TP-RAD-11): Tunnel-Password is hidden with the secret
// and the Request Authenticator of the request the Accept answers; a
// Tag outside 0x01 to 0x1F puts it in the untagged set.
func TestTunnelPasswordDecodesWithTheSecretAndTheRequestAuthenticator(t *testing.T) {
	pr, n := tunnelReader()
	reqAuth := bytes.Repeat([]byte{7}, 16)
	hidden, err := radius.NewTunnelPassword([]byte("tunnel-secret"), []byte{0x80, 0x01}, []byte("testing123"), reqAuth)
	if err != nil {
		t.Fatal(err)
	}
	p := acceptPacket(append(l2tpSet(0, "192.0.2.1"), func(p *radius.Packet) {
		p.Add(rfc2868.TunnelPassword_Type, append(radius.Attribute{0x40}, hidden...))
	})...)
	res, err := pr.readAccept(p, &server{secret: []byte("testing123"), counters: map[string]uint64{}}, n, reqAuth, 0)
	if err != nil || len(res.Tunnels) != 1 || res.Tunnels[0].Password != "tunnel-secret" {
		t.Fatalf("sets %+v err %v", res.Tunnels, err)
	}
	// Another Request Authenticator never yields the password.
	if res, err := pr.readAccept(p, &server{secret: []byte("testing123"), counters: map[string]uint64{}}, n, bytes.Repeat([]byte{8}, 16), 0); err == nil && res.Tunnels[0].Password == "tunnel-secret" {
		t.Fatal("decoded without the request's authenticator")
	}
}

// ADR 0074 point 3 (L2TP-RAD-12): a salt without its most significant
// bit, or a value that is no multiple of 16, drops the set.
func TestATunnelPasswordThatDoesNotDecodeDropsItsSet(t *testing.T) {
	pr, n := tunnelReader()
	reqAuth := bytes.Repeat([]byte{7}, 16)
	hidden, _ := radius.NewTunnelPassword([]byte("pw"), []byte{0x80, 0x01}, []byte("testing123"), reqAuth)
	hidden[0] = 0x01
	p := acceptPacket(append(l2tpSet(1, "192.0.2.1"), func(p *radius.Packet) {
		p.Add(rfc2868.TunnelPassword_Type, append(radius.Attribute{1}, hidden...))
	})...)
	if _, err := pr.readAccept(p, &server{secret: []byte("testing123"), counters: map[string]uint64{}}, n, reqAuth, 0); err == nil ||
		pr.drops["tunnel set dropped, tunnel-password does not decode"] != 1 {
		t.Fatalf("err %v drops %v", err, pr.drops)
	}
}

// ADR 0074 points 1 and 6 end to end: the provider keeps the Request
// Authenticator of the request a server answered and decodes the
// password with it, and the set reaches the AuthResult.
func TestAuthenticateDecodesTheTunnelPasswordOfTheReply(t *testing.T) {
	srv := newFakeServer(t, "testing123", accept(func(p *radius.Packet) {
		for _, f := range l2tpSet(1, "192.0.2.1") {
			f(p)
		}
		hidden, _ := radius.NewTunnelPassword([]byte("from-aaa"), []byte{0x81, 0x02}, p.Secret, p.Authenticator[:])
		p.Add(rfc2868.TunnelPassword_Type, append(radius.Attribute{1}, hidden...))
	}))
	pr, _, _ := newProvider(t, labJSON("RADIUS", `"authentication-group": "g1", "password": "pw"`, serverJSON("127.0.0.1", srv.port, "")))
	pr.handsOff = func(t uint32) bool { return t == 3 }
	res, err := pr.Authenticate("p", "r-7", ipoeRequest())
	if err != nil || len(res.Tunnels) != 1 || res.Tunnels[0].Password != "from-aaa" {
		t.Fatalf("sets %+v err %v", res.Tunnels, err)
	}
}

// lnsRequest is an LNS session's request: no MAC, the peer's name and
// the tunnel it arrived through.
func lnsRequest() pipeline.AuthRequest {
	req := ipoeRequest()
	req.ClientMAC = ""
	req.Credentials = pipeline.Credentials{Protocol: "PAP", Password: "pw"}
	req.Evidence = pipeline.Evidence{PeerID: "user@isp", Tunnel: pipeline.TunnelSet{Type: 3, Medium: 1, ClientEndpoint: "198.51.100.7",
		ServerEndpoint: "198.51.100.1", ClientAuthID: "lac.example", Connection: "4242"}}
	return req
}

// ADR 0074 point 9 (L2TP-RAD-2, 18, 20, readings 6 and 7): an LNS's
// Access-Request names its tunnel once with Tag 0x00: type, medium,
// both endpoints, the LAC's Host Name and the connection.
func TestLnsAccessRequestCarriesOneTunnelSetWithTagZero(t *testing.T) {
	p, _ := build(t, defaultPolicy(), "", lnsRequest())
	c := counts(p)
	for _, typ := range []radius.Type{rfc2868.TunnelType_Type, rfc2868.TunnelMediumType_Type, rfc2868.TunnelClientEndpoint_Type,
		rfc2868.TunnelServerEndpoint_Type, rfc2868.TunnelClientAuthID_Type, rfc2867.AcctTunnelConnection_Type} {
		if c[typ] != 1 {
			t.Fatalf("attribute %d appears %d times", typ, c[typ])
		}
	}
	if v, _ := p.Lookup(rfc2868.TunnelClientAuthID_Type); string(v) != "\x00lac.example" {
		t.Fatalf("client auth id %q", v)
	}
	if v, _ := rfc2867.AcctTunnelConnection_LookupString(p); v != "4242" {
		t.Fatalf("connection %q", v)
	}
}

// Reading 6 (L2TP-RAD-13, 14, 20): Tunnel-Assignment-ID MUST NOT be in
// an Access-Request, and an LNS sends no Private-Group-ID and no
// Server-Auth-ID there.
func TestLnsAccessRequestCarriesNoPrivateGroupId(t *testing.T) {
	req := lnsRequest()
	req.Evidence.Tunnel.PrivateGroupID, req.Evidence.Tunnel.AssignmentID, req.Evidence.Tunnel.ServerAuthID = "pg", "t1", "lns.example"
	p, _ := build(t, defaultPolicy(), "", req)
	c := counts(p)
	if c[rfc2868.TunnelPrivateGroupID_Type]+c[rfc2868.TunnelAssignmentID_Type]+c[rfc2868.TunnelServerAuthID_Type]+c[rfc2868.TunnelPassword_Type]+c[rfc2868.TunnelPreference_Type] != 0 {
		t.Fatalf("attributes %v", c)
	}
}

// ADR 0074 point 9 (L2TP-RAD-20): a LAC does not know its tunnel before
// the Accept, and no session that arrived on no tunnel names one.
func TestLacAccessRequestCarriesNoTunnelAttribute(t *testing.T) {
	req := ipoeRequest()
	req.Credentials = pipeline.Credentials{Protocol: "PAP", Password: "pw"}
	p, _ := build(t, defaultPolicy(), "", req)
	for typ := range counts(p) {
		if tunnelAttribute[typ] || typ == rfc2867.AcctTunnelConnection_Type {
			t.Fatalf("tunnel attribute %d sent", typ)
		}
	}
}

func tunnelled() *journalv1.SessionContext {
	sc := acctContext()
	sc.Tunnel = &journalv1.TunnelAttributes{Type: 3, Medium: 1, ClientEndpoint: "198.51.100.1", ServerEndpoint: "198.51.100.7", Connection: "77",
		AssignmentId: "t1", PrivateGroupId: "pg", ClientAuthId: "lac.example", ServerAuthId: "lns.example"}
	return sc
}

// ADR 0074 point 10 (L2TP-RAD-7, 13, 14, 18, 19, 22, 29; rfc2867 5):
// Start, Interim and Stop carry every tunnel attribute held, once each;
// a session with no tunnel carries none.
func TestAccountingRecordsCarryTheTunnelAttributesWhenHeld(t *testing.T) {
	pr := &Provider{counts: map[string]uint64{}, drops: map[string]uint64{}}
	at := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	for _, status := range []rfc2866.AcctStatusType{rfc2866.AcctStatusType_Value_Start, rfc2866.AcctStatusType_Value_InterimUpdate, rfc2866.AcctStatusType_Value_Stop} {
		c := counts(encode(t, pr, tunnelled(), status, &upv1.SessionCounters{}, at, 0))
		for _, typ := range []radius.Type{rfc2868.TunnelType_Type, rfc2868.TunnelMediumType_Type, rfc2868.TunnelClientEndpoint_Type, rfc2868.TunnelServerEndpoint_Type,
			rfc2867.AcctTunnelConnection_Type, rfc2868.TunnelAssignmentID_Type, rfc2868.TunnelPrivateGroupID_Type, rfc2868.TunnelClientAuthID_Type, rfc2868.TunnelServerAuthID_Type} {
			if c[typ] != 1 {
				t.Fatalf("%v: attribute %d appears %d times", status, typ, c[typ])
			}
		}
	}
	for typ := range counts(encode(t, pr, acctContext(), rfc2866.AcctStatusType_Value_Start, nil, at, 0)) {
		if tunnelAttribute[typ] || typ == rfc2867.AcctTunnelConnection_Type {
			t.Fatalf("tunnel attribute %d on an untunnelled session", typ)
		}
	}
}

// rfc2867 2 (L2TP-RAD-22, L2TP-69): Acct-Tunnel-Connection is the
// string the session's provider wrote, the Call Serial Number.
func TestAcctTunnelConnectionIsTheCallSerialNumber(t *testing.T) {
	p := encode(t, &Provider{counts: map[string]uint64{}, drops: map[string]uint64{}}, tunnelled(), rfc2866.AcctStatusType_Value_Start, nil, time.Now(), 0)
	if v, _ := rfc2867.AcctTunnelConnection_LookupString(p); v != "77" {
		t.Fatalf("connection %q", v)
	}
}

// rfc2867 5 and reading 7 (L2TP-RAD-3, 31): every tunnel attribute we
// send has Tag 0x00, in a request and in a record.
func TestEveryTunnelAttributeWeSendHasTagZero(t *testing.T) {
	req, _ := build(t, defaultPolicy(), "", lnsRequest())
	rec := encode(t, &Provider{counts: map[string]uint64{}, drops: map[string]uint64{}}, tunnelled(), rfc2866.AcctStatusType_Value_Stop, &upv1.SessionCounters{}, time.Now(), 0)
	for _, p := range []*radius.Packet{req, rec} {
		for _, a := range p.Attributes {
			if tunnelAttribute[a.Type] && a.Attribute[0] != 0 {
				t.Fatalf("attribute %d has tag %d", a.Type, a.Attribute[0])
			}
		}
	}
}

// rfc2867 5 (L2TP-RAD-30, 31): no record carries Tunnel-Password,
// Tunnel-Preference or Acct-Tunnel-Packets-Lost.
func TestNoAccountingRecordCarriesPasswordPreferenceOrPacketsLost(t *testing.T) {
	c := counts(encode(t, &Provider{counts: map[string]uint64{}, drops: map[string]uint64{}}, tunnelled(), rfc2866.AcctStatusType_Value_Stop, &upv1.SessionCounters{}, time.Now(), 0))
	if c[rfc2868.TunnelPassword_Type]+c[rfc2868.TunnelPreference_Type]+c[rfc2867.AcctTunnelPacketsLost_Type] != 0 {
		t.Fatalf("attributes %v", c)
	}
}

// statuses is every Acct-Status-Type the server received, in order.
func statuses(srv *fakeServer) []rfc2866.AcctStatusType {
	var out []rfc2866.AcctStatusType
	for _, p := range srv.received() {
		if s, err := rfc2866.AcctStatusType_Lookup(p); err == nil {
			out = append(out, s)
		}
	}
	return out
}

func waitStatuses(t *testing.T, srv *fakeServer, n int) []rfc2866.AcctStatusType {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(statuses(srv)) < n {
		if time.Now().After(deadline) {
			t.Fatalf("waited for %d records, have %v", n, statuses(srv))
		}
		time.Sleep(10 * time.Millisecond)
	}
	return statuses(srv)
}

// ADR 0074 point 10 (L2TP-RAD-26, 27; rfc2867 3.4, 3.5): under the
// policy's tunnel-link-records a tunnelled session's Start and Stop
// each have a Tunnel-Link record beside them, to the same group; the
// core is acknowledged for its own records only.
func TestTunnelLinkRecordsAreSentBesideStartAndStopWhenTheLeafIsTrue(t *testing.T) {
	srv := newFakeServer(t, "testing123", answer(radius.CodeAccountingResponse))
	pr, a, _ := newProvider(t, labJSON("RADIUS", `"authentication-group": "g1", "accounting-group": "g1", "tunnel-link-records": true`, serverJSON("127.0.0.1", srv.port, "")))
	run(t, pr)
	sc := tunnelled()
	pr.Start(sc)
	waitAcks(t, a, 1)
	got := waitStatuses(t, srv, 2)
	has := map[rfc2866.AcctStatusType]int{}
	for _, s := range got {
		has[s]++
	}
	if has[rfc2866.AcctStatusType_Value_Start] != 1 || has[rfc2867.AcctStatusType_Value_TunnelLinkStart] != 1 {
		t.Fatalf("records %v", got)
	}
	pr.Stop(sc, &upv1.SessionCounters{Ipv4RxBytes: 10})
	waitStatuses(t, srv, 4)
	for _, p := range srv.received() {
		if s, _ := rfc2866.AcctStatusType_Lookup(p); s == rfc2867.AcctStatusType_Value_TunnelLinkStop {
			if _, err := rfc2866.AcctTerminateCause_Lookup(p); err != nil {
				t.Fatal("tunnel-link-stop without its cause")
			}
			if v, _ := rfc2867.AcctTunnelConnection_LookupString(p); v != "77" {
				t.Fatalf("tunnel-link-stop connection %q", v)
			}
		}
	}
	waitQueueEmpty(t, pr)
	if n := len(a.all()); n != 2 {
		t.Fatalf("core acknowledged %d records, want the Start and the Stop", n)
	}
}

// A Tunnel-Link record rides on the session's own: one the server does
// not answer is retried alone, the session's Start is not sent again,
// and the core hears of the Start only once both are through, so its
// journal's pending state covers the link record across a restart.
func TestALostTunnelLinkRecordIsRetriedAloneAndHoldsTheAcknowledgement(t *testing.T) {
	var dropped atomic.Bool
	srv := newFakeServer(t, "testing123", func(req *radius.Packet, raw []byte) *radius.Packet {
		if s, _ := rfc2866.AcctStatusType_Lookup(req); s == rfc2867.AcctStatusType_Value_TunnelLinkStart && !dropped.Swap(true) {
			return nil
		}
		return answer(radius.CodeAccountingResponse)(req, raw)
	})
	pr, a, _ := newProvider(t, labJSON("RADIUS", `"authentication-group": "g1", "accounting-group": "g1", "tunnel-link-records": true`, serverJSON("127.0.0.1", srv.port, "")))
	run(t, pr)
	pr.Start(tunnelled())
	waitAcks(t, a, 1)
	waitQueueEmpty(t, pr)
	has := map[rfc2866.AcctStatusType]int{}
	for _, s := range statuses(srv) {
		has[s]++
	}
	if has[rfc2866.AcctStatusType_Value_Start] != 1 || has[rfc2867.AcctStatusType_Value_TunnelLinkStart] < 2 || len(a.all()) != 1 {
		t.Fatalf("records %v, acknowledgements %d", has, len(a.all()))
	}
}

// rfc2867 3.4 and 3.5 define a Tunnel-Link record for a link's start and
// stop only, so an interim of a tunnelled session under the leaf goes
// alone.
func TestAnInterimCarriesNoTunnelLinkRecord(t *testing.T) {
	srv := newFakeServer(t, "testing123", answer(radius.CodeAccountingResponse))
	pr, a, _ := newProvider(t, labJSON("RADIUS", `"authentication-group": "g1", "accounting-group": "g1", "tunnel-link-records": true`, serverJSON("127.0.0.1", srv.port, "")))
	run(t, pr)
	sc := tunnelled()
	pr.Start(sc)
	waitAcks(t, a, 1)
	waitStatuses(t, srv, 2)
	pr.Interim(sc, &upv1.SessionCounters{Ipv4RxBytes: 10})
	waitStatuses(t, srv, 3)
	waitQueueEmpty(t, pr)
	has := map[rfc2866.AcctStatusType]int{}
	for _, s := range statuses(srv) {
		has[s]++
	}
	if len(statuses(srv)) != 3 || has[rfc2866.AcctStatusType_Value_InterimUpdate] != 1 {
		t.Fatalf("records %v", has)
	}
}

// ADR 0074 point 10: the leaf defaults to false, and no record is sent
// for a session with no tunnel whatever it says.
func TestNoTunnelLinkRecordByDefault(t *testing.T) {
	srv := newFakeServer(t, "testing123", answer(radius.CodeAccountingResponse))
	pr, a, _ := newProvider(t, labJSON("RADIUS", `"authentication-group": "g1", "accounting-group": "g1"`, serverJSON("127.0.0.1", srv.port, "")))
	run(t, pr)
	pr.Start(tunnelled())
	waitAcks(t, a, 1)
	waitQueueEmpty(t, pr)
	if got := statuses(srv); len(got) != 1 || got[0] != rfc2866.AcctStatusType_Value_Start {
		t.Fatalf("records %v", got)
	}
}
