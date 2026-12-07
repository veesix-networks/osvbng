// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"bytes"
	"errors"
	"net"
	"strings"
	"testing"

	"layeh.com/radius"
	"layeh.com/radius/rfc2865"
	"layeh.com/radius/rfc2866"
	"layeh.com/radius/rfc2869"
	"layeh.com/radius/rfc4679"

	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/template"
)

func testGroup(source string) (*group, *server) {
	s := newServer("g1", "10.0.0.10")
	s.secret = []byte("testing123")
	if source != "" {
		s.source = net.ParseIP(source).To4()
	}
	return &group{name: "g1", nasIdentifier: "cp1", requireMA: true, servers: []*server{s}}, s
}

func defaultPolicy() policyView {
	return policyView{provider: "RADIUS", authGroup: "g1", password: "secret", nasPortType: 15, nasPortIDFormat: "$circuit$:$svlan$.$cvlan$"}
}

// counts returns the attribute types in a request, each with how many
// times it appears, for the once-only rules of rfc2865 5.44.
func counts(p *radius.Packet) map[radius.Type]int {
	out := map[radius.Type]int{}
	for _, a := range p.Attributes {
		out[a.Type]++
	}
	return out
}

func build(t *testing.T, pol policyView, source string, req pipeline.AuthRequest) (*radius.Packet, []byte) {
	t.Helper()
	pr := &Provider{counts: map[string]uint64{}, drops: map[string]uint64{}}
	g, s := testGroup(source)
	wire, err := pr.accessRequest(g, s, pol, "r-7", req)
	if err != nil {
		t.Fatal(err)
	}
	p, err := radius.Parse(wire, s.secret)
	if err != nil {
		t.Fatal(err)
	}
	return p, wire
}

// ADR 0087 point 5: a request with no client MAC, an LNS session's,
// carries no Calling-Station-Id (rfc2865 5.44: zero or one in an
// Access-Request), and every other attribute as before; a request
// with a MAC is TestAccessRequestPerArm's.
func TestCallingStationIdIsNotSentForASessionWithNoMac(t *testing.T) {
	req := ipoeRequest()
	req.ClientMAC = ""
	req.Credentials = pipeline.Credentials{Protocol: "PAP", Password: "pw"}
	p, _ := build(t, defaultPolicy(), "", req)
	c := counts(p)
	if c[rfc2865.CallingStationID_Type] != 0 {
		t.Fatalf("calling-station-id sent %d times, %q", c[rfc2865.CallingStationID_Type], rfc2865.CallingStationID_GetString(p))
	}
	for _, typ := range []radius.Type{rfc2865.UserName_Type, rfc2865.UserPassword_Type, rfc2865.NASIdentifier_Type, rfc2865.ServiceType_Type,
		rfc2865.FramedProtocol_Type, rfc2866.AcctSessionID_Type, rfc2869.MessageAuthenticator_Type} {
		if c[typ] != 1 {
			t.Errorf("type %d appears %d times", typ, c[typ])
		}
	}
}

// The request per arm (rfc2865 2.2, 4.1, 5.1 to 5.3, 5.40; rfc2869
// 5.14): IPoE sends the policy's password template hidden; PAP the
// Peer-ID's password hidden and Framed-Protocol PPP; CHAP the Ident
// and Response as CHAP-Password with the explicit CHAP-Challenge;
// exactly one password attribute, NAS-Identifier always, Service-Type
// Framed, Calling-Station-Id the MAC, Acct-Session-Id, Message-
// Authenticator last, each once (5.44), and no NAS-Port, Called-
// Station-Id or Event-Timestamp.
func TestAccessRequestPerArm(t *testing.T) {
	req := ipoeRequest()
	p, wire := build(t, defaultPolicy(), "", req)
	if got := rfc2865.UserPassword_GetString(p); got != "secret" {
		t.Fatalf("ipoe password %q", got)
	}
	c := counts(p)
	for _, typ := range []radius.Type{rfc2865.UserName_Type, rfc2865.UserPassword_Type, rfc2865.NASIdentifier_Type, rfc2865.NASPortType_Type,
		rfc2869.NASPortID_Type, rfc2865.ServiceType_Type, rfc2865.CallingStationID_Type, rfc2866.AcctSessionID_Type, rfc2869.MessageAuthenticator_Type, rfc2865.VendorSpecific_Type} {
		if c[typ] != 1 {
			t.Errorf("type %d appears %d times", typ, c[typ])
		}
	}
	for _, typ := range []radius.Type{rfc2865.CHAPPassword_Type, rfc2865.CHAPChallenge_Type, rfc2865.FramedProtocol_Type, rfc2865.NASPort_Type, rfc2865.CalledStationID_Type, rfc2869.EventTimestamp_Type, rfc2865.NASIPAddress_Type, rfc2865.State_Type} {
		if c[typ] != 0 {
			t.Errorf("type %d sent in an ipoe request", typ)
		}
	}
	if rfc2865.UserName_GetString(p) != "r-7" || rfc2865.ServiceType_Get(p) != rfc2865.ServiceType_Value_FramedUser ||
		rfc2865.CallingStationID_GetString(p) != "02:00:00:00:00:07" || rfc2866.AcctSessionID_GetString(p) != req.AccountingSessionID {
		t.Fatalf("ipoe request %v", p.Attributes)
	}
	if p.Attributes[len(p.Attributes)-1].Type != rfc2869.MessageAuthenticator_Type {
		t.Fatal("message-authenticator is not the last attribute")
	}
	if _, err := verify(wire, wire, []byte("x"), false); !errors.Is(err, errNotAuthentic) {
		t.Fatal("sanity: verify is not a no-op")
	}

	pap := req
	pap.Credentials = pipeline.Credentials{Protocol: "PAP", Password: "pw"}
	pap.Evidence.PeerID = "user1"
	p, _ = build(t, defaultPolicy(), "", pap)
	if rfc2865.UserPassword_GetString(p) != "pw" || rfc2865.FramedProtocol_Get(p) != rfc2865.FramedProtocol_Value_PPP || counts(p)[rfc2865.CHAPPassword_Type] != 0 {
		t.Fatalf("pap request %v", p.Attributes)
	}

	chap := req
	challenge := bytes.Repeat([]byte{0xab}, 16)
	response := bytes.Repeat([]byte{0xcd}, 16)
	chap.Credentials = pipeline.Credentials{Protocol: "CHAP", ChapID: 22, ChapChallenge: challenge, ChapResponse: response}
	p, _ = build(t, defaultPolicy(), "", chap)
	if !bytes.Equal(rfc2865.CHAPPassword_Get(p), append([]byte{22}, response...)) || !bytes.Equal(rfc2865.CHAPChallenge_Get(p), challenge) ||
		counts(p)[rfc2865.UserPassword_Type] != 0 || rfc2865.FramedProtocol_Get(p) != rfc2865.FramedProtocol_Value_PPP {
		t.Fatalf("chap request %v", p.Attributes)
	}
	if bytes.Equal(p.Authenticator[:], challenge) {
		t.Fatal("the challenge rode in the request authenticator")
	}

	// A credential protocol nothing here knows is refused, never sent
	// with a guessed password; a credential the codec cannot carry (a
	// password over 128 octets, rfc2865 5.2; a CHAP value over an
	// attribute's length) is refused with the attribute named.
	pr := &Provider{counts: map[string]uint64{}, drops: map[string]uint64{}}
	g, s := testGroup("")
	long := strings.Repeat("p", 200)
	cases := map[string]pipeline.Credentials{
		"unsupported credential protocol": {Protocol: "EAP"},
		"pap password":                    {Protocol: "PAP", Password: long},
		"chap password":                   {Protocol: "CHAP", ChapResponse: []byte(strings.Repeat("r", 260))},
		"chap challenge":                  {Protocol: "CHAP", ChapResponse: response, ChapChallenge: []byte(strings.Repeat("c", 260))},
	}
	for want, cred := range cases {
		odd := req
		odd.Credentials = cred
		if _, err := pr.accessRequest(g, s, defaultPolicy(), "r-7", odd); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	pol := defaultPolicy()
	pol.password = long
	if _, err := pr.accessRequest(g, s, pol, "r-7", req); err == nil || !strings.Contains(err.Error(), "password template") {
		t.Errorf("long template: %v", err)
	}
}

// rfc2865 4.1 under rule 8a: DHCP carries no credential, so a policy
// whose password template is unset or expands to nothing refuses the
// IPoE admission rather than sending a request without a User-Password.
func TestIpoeWithoutAPasswordTemplateIsRefused(t *testing.T) {
	pr := &Provider{counts: map[string]uint64{}, drops: map[string]uint64{}}
	g, s := testGroup("")
	for _, template := range []string{"", "$hostname$"} {
		pol := defaultPolicy()
		pol.password = template
		req := ipoeRequest()
		req.Evidence.Hostname = ""
		if _, err := pr.accessRequest(g, s, pol, "r-7", req); !errors.Is(err, errNoPassword) {
			t.Fatalf("template %q: %v", template, err)
		}
	}
	pol := defaultPolicy()
	pol.password = "$remote-id$-$hostname$"
	p, _ := build(t, pol, "", ipoeRequest())
	if got := rfc2865.UserPassword_GetString(p); got != "r-7-cpe-a" {
		t.Fatalf("templated password %q", got)
	}
}

// rfc2865 5.4, 5.32 (research/radius.md Decisions 2): NAS-Identifier
// is the group's in every request; NAS-IP-Address only when the
// server's source-address is set, carrying exactly that address.
func TestNasIdentifierAlwaysAndNasIpAddressWithSource(t *testing.T) {
	p, _ := build(t, defaultPolicy(), "", ipoeRequest())
	if rfc2865.NASIdentifier_GetString(p) != "cp1" || counts(p)[rfc2865.NASIPAddress_Type] != 0 {
		t.Fatalf("without source: %v", p.Attributes)
	}
	p, _ = build(t, defaultPolicy(), "172.31.100.10", ipoeRequest())
	if !rfc2865.NASIPAddress_Get(p).Equal(net.IPv4(172, 31, 100, 10)) {
		t.Fatalf("with source: %v", rfc2865.NASIPAddress_Get(p))
	}
	g, s := testGroup("172.31.100.10")
	wire, err := statusServer(g, s)
	if err != nil {
		t.Fatal(err)
	}
	probe, _ := radius.Parse(wire, s.secret)
	if probe.Code != radius.CodeStatusServer || rfc2865.NASIdentifier_GetString(probe) != "cp1" || !rfc2865.NASIPAddress_Get(probe).Equal(net.IPv4(172, 31, 100, 10)) || len(probe.Attributes) != 3 {
		t.Fatalf("status-server %v", probe.Attributes)
	}
}

// rfc2865 5.41, rfc2869 5.17 under rule 5: NAS-Port-Type and
// NAS-Port-Id come from the policy, the id rendered from the circuit
// and the arrival tags with the username-format variables, and the
// same template renders the same value from the session context.
func TestNasPortIdAndTypeFromThePolicy(t *testing.T) {
	pol := defaultPolicy()
	pol.nasPortType = 33
	pol.nasPortIDFormat = "$circuit$:$svlan$.$cvlan$ $mac-address$ $circuit-id$ $remote-id$ $hostname$ $peer-id$"
	req := ipoeRequest()
	req.Evidence.PeerID = "alice"
	p, _ := build(t, pol, "", req)
	want := "ac-1:100.7 02:00:00:00:00:07 dslam1/7 r-7 cpe-a alice"
	if rfc2865.NASPortType_Get(p) != 33 || rfc2869.NASPortID_GetString(p) != want {
		t.Fatalf("port type %d id %q", rfc2865.NASPortType_Get(p), rfc2869.NASPortID_GetString(p))
	}
	sc := contextOf(req)
	if got := lookupContext(sc)("circuit") + ":" + lookupContext(sc)("svlan") + "." + lookupContext(sc)("cvlan") + " " + lookupContext(sc)("mac-address") + " " +
		lookupContext(sc)("circuit-id") + " " + lookupContext(sc)("remote-id") + " " + lookupContext(sc)("hostname") + " " + lookupContext(sc)("peer-id"); got != want {
		t.Fatalf("context render %q", got)
	}
	if lookupContext(sc)("nope") != "" || lookupRequest(req)("nope") != "" || tag(0) != "" {
		t.Fatal("unknown variable or zero tag rendered")
	}
}

// rfc2869 5.17 text naming the port, #295: the default template
// renders no dangling separator for an untagged or single-tagged
// circuit, in the Access-Request and in the value captured for the
// session's Accounting-Requests alike.
func TestDefaultNasPortIdPerCircuitShape(t *testing.T) {
	for _, c := range []struct {
		outer, inner uint32
		want         string
	}{{0, 0, "ac-1"}, {300, 0, "ac-1:300"}, {100, 7, "ac-1:100.7"}} {
		req := ipoeRequest()
		req.OuterVlan, req.InnerVlan = c.outer, c.inner
		p, _ := build(t, defaultPolicy(), "", req)
		if got := rfc2869.NASPortID_GetString(p); got != c.want {
			t.Errorf("tags %d.%d: request %q, want %q", c.outer, c.inner, got, c.want)
		}
		if got := template.Expand(defaultPolicy().nasPortIDFormat, lookupContext(contextOf(req))); got != c.want {
			t.Errorf("tags %d.%d: context %q, want %q", c.outer, c.inner, got, c.want)
		}
	}
}

// rfc4679 3.3.1, 3.3.2 (RAD-64): Agent-Circuit-Id and Agent-Remote-Id
// under vendor 3561, one each when the evidence has them, none when
// it has none, each truncated at 63 octets with a counter; another
// vendor's VSA in a request is never built.
func TestDslForumVsaCarriesTheEvidence(t *testing.T) {
	p, _ := build(t, defaultPolicy(), "", ipoeRequest())
	if rfc4679.ADSLAgentCircuitID_GetString(p) != "dslam1/7" || rfc4679.ADSLAgentRemoteID_GetString(p) != "r-7" {
		t.Fatalf("vsa %q %q", rfc4679.ADSLAgentCircuitID_GetString(p), rfc4679.ADSLAgentRemoteID_GetString(p))
	}
	req := ipoeRequest()
	req.Evidence.CircuitID = ""
	p, _ = build(t, defaultPolicy(), "", req)
	if rfc4679.ADSLAgentCircuitID_GetString(p) != "" || rfc4679.ADSLAgentRemoteID_GetString(p) != "r-7" || counts(p)[rfc2865.VendorSpecific_Type] != 1 {
		t.Fatalf("one of two: %v", p.Attributes)
	}
	req.Evidence.RemoteID = ""
	p, _ = build(t, defaultPolicy(), "", req)
	if counts(p)[rfc2865.VendorSpecific_Type] != 0 {
		t.Fatal("vsa without evidence")
	}
	pr := &Provider{counts: map[string]uint64{}, drops: map[string]uint64{}}
	g, s := testGroup("")
	long := ipoeRequest()
	long.Evidence.CircuitID = strings.Repeat("c", 70)
	wire, err := pr.accessRequest(g, s, defaultPolicy(), "r-7", long)
	if err != nil {
		t.Fatal(err)
	}
	p, _ = radius.Parse(wire, s.secret)
	if len(rfc4679.ADSLAgentCircuitID_GetString(p)) != 63 || pr.drops["dsl forum attribute truncated"] != 1 {
		t.Fatalf("truncation: %d %v", len(rfc4679.ADSLAgentCircuitID_GetString(p)), pr.counts)
	}
}
