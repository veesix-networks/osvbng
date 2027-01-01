// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"context"
	"crypto/hmac"
	"crypto/md5"
	"encoding/binary"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"layeh.com/radius"
	"layeh.com/radius/rfc2865"
	"layeh.com/radius/rfc2866"
	"layeh.com/radius/rfc2869"
	"layeh.com/radius/rfc3576"
	"layeh.com/radius/vendors/microsoft"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// mapsJSON is a map m on group g1 with the shipped Cisco-AVPair
// definition, an INTEGER vendor attribute of each kind, and one rule
// of every shape the tests below exercise.
const mapsJSON = `{"subscriber-management": {"aaa": {"radius": {
  "dictionary": {"attribute": [
    {"config": {"name": "Cisco-AVPair", "vendor-id": 9, "vendor-type": 1}},
    {"config": {"name": "ERX-Primary-Dns", "vendor-id": 4874, "vendor-type": 4, "format": "INTEGER"}},
    {"config": {"name": "Rate-Kbps", "vendor-id": 64999, "vendor-type": 1, "format": "INTEGER"}},
    {"config": {"name": "Svlan-Out", "vendor-id": 64999, "vendor-type": 2, "format": "INTEGER"}}]},
  "attribute-maps": {"attribute-map": [{"config": {"name": "m"}, "rules": {"rule": [
    {"config": {"id": 10, "direction": "REPLY", "attribute": "Cisco-AVPair", "prefix": "addr-pool=", "target": "IPV4_POOL"}},
    {"config": {"id": 11, "direction": "REPLY", "attribute": "Cisco-AVPair", "prefix": "ip:addr-pool=", "target": "IPV4_POOL"}},
    {"config": {"id": 12, "direction": "REPLY", "attribute": "Cisco-AVPair", "prefix": "subscriber:profile=", "target": "SERVICE_PROFILE"}},
    {"config": {"id": 20, "direction": "REPLY", "attribute": "Cisco-AVPair", "prefix": "primary-dns=", "target": "DNS_PRIMARY"}},
    {"config": {"id": 21, "direction": "REPLY", "attribute": "ERX-Primary-Dns", "target": "DNS_PRIMARY"}},
    {"config": {"id": 30, "direction": "REPLY", "attribute": "Cisco-AVPair", "prefix": "down=", "target": "DOWNSTREAM_RATE", "unit": "MBPS"}},
    {"config": {"id": 31, "direction": "REPLY", "attribute": "Rate-Kbps", "target": "UPSTREAM_RATE"}},
    {"config": {"id": 40, "direction": "REPLY", "attribute": "Cisco-AVPair", "prefix": "session-timeout=", "target": "SESSION_TIMEOUT"}},
    {"config": {"id": 100, "direction": "REQUEST", "attribute": "Cisco-AVPair", "value": "circuit-id-tag=$circuit-id$"}},
    {"config": {"id": 101, "direction": "REQUEST", "attribute": "Cisco-AVPair", "value": "hostname-tag=$hostname$"}},
    {"config": {"id": 102, "direction": "REQUEST", "attribute": "Cisco-AVPair", "value": "peer=$peer-id$"}},
    {"config": {"id": 103, "direction": "REQUEST", "attribute": "Svlan-Out", "value": "$svlan$"}},
    {"config": {"id": 200, "direction": "ACCOUNTING", "attribute": "Cisco-AVPair", "value": "remote-id-tag=$remote-id$"}}]}}]},
  "server-groups": {"server-group": [{"config": {"name": "g1", "attribute-map": "m"}}]}}}}}`

// mappedProvider is a provider over the lab configuration with map m
// on g1, answered by srv.
func mappedProvider(t *testing.T, srv *fakeServer) *Provider {
	t.Helper()
	pr, _, ds := newProvider(t, authJSON("", srv))
	if err := commit(t, ds, mapsJSON); err != nil {
		t.Fatal(err)
	}
	return pr
}

// mappedView is the view of the lab configuration with map m.
func mappedView(t *testing.T) (*Provider, *view) {
	t.Helper()
	pr, _, ds := newProvider(t, labJSON("RADIUS", `"authentication-group": "g1", "password": "secret"`, serverJSON("127.0.0.1", 1812, "")))
	if err := commit(t, ds, mapsJSON); err != nil {
		t.Fatal(err)
	}
	return pr, pr.current()
}

func avpair(s string) func(*radius.Packet) { return vsa(9, 1, s) }

func reply(fill ...func(*radius.Packet)) *radius.Packet {
	p := radius.New(radius.CodeAccessAccept, []byte("testing123"))
	for _, f := range fill {
		f(p)
	}
	return p
}

// vsaTriples is every vendor type, value pair of a vendor in a packet.
func vsaTriples(p *radius.Packet, vendor uint32) []string {
	var out []string
	for _, avp := range p.Attributes {
		if avp.Type != rfc2865.VendorSpecific_Type {
			continue
		}
		v, value, err := radius.VendorSpecific(avp.Attribute)
		if err != nil || v != vendor {
			continue
		}
		ts, _ := splitTriples(value)
		for _, tr := range ts {
			out = append(out, string(tr.body))
		}
	}
	return out
}

// RAM-1, RAM-10 (rfc2865 5, 5.26): every triple of a mapped vendor is
// offered, two sharing one Vendor-Specific included; the matched ones
// become their targets' native attributes, read by the reader as any
// Accept's; the unmatched one stays as a Cisco-AVPair; TEXT numbers and
// addresses and INTEGER octets are converted for their targets, MBPS
// into the kbit/s of the rate VSA.
func TestReplyTranslationReadsEveryTripleOfAMappedVendor(t *testing.T) {
	pr, v := mappedView(t)
	m := v.groups["g1"].attrMap
	two := func(p *radius.Packet) {
		body := append([]byte{1, byte(2 + len("addr-pool=homes"))}, "addr-pool=homes"...)
		body = append(body, append([]byte{1, byte(2 + len("ip:ipv4-mtu=1480"))}, "ip:ipv4-mtu=1480"...)...)
		a, _ := radius.NewVendorSpecific(9, body)
		p.Add(rfc2865.VendorSpecific_Type, a)
	}
	in := reply(two, avpair("primary-dns=192.0.2.53"), avpair("down=10"), avpair("session-timeout=3600"),
		vsa(64999, 1, string(binary.BigEndian.AppendUint32(nil, 512))))
	out, ev := m.translate(in)
	if ev.unusable {
		t.Fatalf("unusable: %v", ev.counts)
	}
	if got := vsaTriples(out, 9); !slices.Equal(got, []string{"ip:ipv4-mtu=1480"}) {
		t.Fatalf("cisco triples left %q", got)
	}
	res, err := pr.readAccept(out, nil, v.names, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.IPv4Pool != "homes" || len(res.DNS) != 1 || !res.DNS[0].Equal(net.IPv4(192, 0, 2, 53)) || res.DownstreamRateBps != 10_000_000 ||
		res.UpstreamRateBps != 512_000 || res.SessionTimeout != 3600 {
		t.Fatalf("%+v", res)
	}
	for _, k := range []string{"map/m/10/matched", "map/m/20/matched", "map/m/30/matched", "map/m/31/matched", "map/m/40/matched"} {
		if !slices.Contains(ev.counts, k) {
			t.Errorf("%s not counted: %v", k, ev.counts)
		}
	}
	// INTEGER octets feed an address target.
	out, _ = m.translate(reply(vsa(4874, 4, "\xc0\x00\x02\x35")))
	if dns, err := microsoft.MSPrimaryDNSServer_Lookup(out); err != nil || !dns.Equal(net.IPv4(192, 0, 2, 53)) {
		t.Fatalf("erx dns %v %v", dns, err)
	}
	// A packet with nothing mapped is the packet itself, and a group
	// with no map translates nothing.
	plain := reply(func(p *radius.Packet) { rfc2869.FramedPool_AddString(p, "homes") }, vsa(311, 99, "x"))
	if got, ev := m.translate(plain); got != plain || len(ev.counts) != 0 {
		t.Fatal("an untouched packet was copied")
	}
	if got, _ := (*attrMap)(nil).translate(in); got != in {
		t.Fatal("a nil map translated")
	}
}

// RAM-2, RAM-4 (rfc2865 5.26; rfc2869 5.18; rule 8a): through the
// fake server, a mapped pool and profile land on the AuthResult, a
// mapped pool or profile the configuration lacks refuses the admission
// by the native attribute's name, and a group without a map ignores
// the AVPairs as before.
func TestMappedAttributesTakeTheNativePath(t *testing.T) {
	srv := newFakeServer(t, "testing123", accept(avpair("addr-pool=homes"), avpair("subscriber:profile=gold")))
	pr := mappedProvider(t, srv)
	res, err := pr.Authenticate("p", "r-7", ipoeRequest())
	if err != nil || res.IPv4Pool != "homes" || res.ServiceProfile != "gold" {
		t.Fatalf("%+v %v", res, err)
	}
	srv.setHandler(accept(avpair("addr-pool=vip")))
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err == nil || !strings.Contains(err.Error(), `Framed-Pool "vip" names no configured pool`) {
		t.Fatalf("unknown mapped pool: %v", err)
	}
	srv.setHandler(accept(avpair("subscriber:profile=platinum")))
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err == nil || !strings.Contains(err.Error(), `Veesix-Service-Profile "platinum"`) {
		t.Fatalf("unknown mapped profile: %v", err)
	}
	plain, _, _ := newProvider(t, authJSON("", srv))
	srv.setHandler(accept(avpair("addr-pool=homes")))
	if res, err := plain.Authenticate("p", "r-7", ipoeRequest()); err != nil || res.IPv4Pool != "" {
		t.Fatalf("no map: %+v %v", res, err)
	}
}

// RAM-3, RAM-10 (rfc2865 5, 5.26): a matched value that cannot be read
// for its target is dropped, counted unusable on its rule, and the
// Accept is read without it.
func TestUnusableMappedValuesAreDroppedAndCounted(t *testing.T) {
	pr, v := mappedView(t)
	m := v.groups["g1"].attrMap
	for _, tc := range []struct {
		name string
		fill func(*radius.Packet)
		rule string
	}{
		{"an address that is not one", avpair("primary-dns=not-an-address"), "map/m/20/unusable"},
		{"an ipv6 address for an ipv4 target", avpair("primary-dns=::ffff:192.0.2.53"), "map/m/20/unusable"},
		{"integer octets that are not four", vsa(4874, 4, "\x01\x02\x03"), "map/m/21/unusable"},
		{"a rate that is not a number", avpair("down=fast"), "map/m/30/unusable"},
		{"a rate past 32 bits of kbit/s", avpair("down=5000000"), "map/m/30/unusable"},
		{"an empty name", avpair("addr-pool="), "map/m/10/unusable"},
		{"an integer target given four octets of text", vsa(64999, 1, "\x00\x00"), "map/m/31/unusable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, ev := m.translate(reply(tc.fill))
			if !ev.unusable || !slices.Equal(ev.counts, []string{tc.rule}) {
				t.Fatalf("events %+v", ev)
			}
			if vendor := vsaTriples(out, 9); len(vendor) != 0 {
				t.Fatalf("the unusable value stayed: %q", vendor)
			}
			res, err := pr.readAccept(out, nil, v.names, nil, 0)
			if err != nil || res.IPv4Pool != "" || res.DNS != nil || res.DownstreamRateBps != 0 || res.UpstreamRateBps != 0 {
				t.Fatalf("%+v %v", res, err)
			}
		})
	}
}

// RAM-5 (ADR 0123 point 4): the native attribute wins over a mapped
// one, the lower rule over the higher, and the loser is counted
// shadowed.
func TestNativeWinsAndTheLowerIdWins(t *testing.T) {
	pr, v := mappedView(t)
	m := v.groups["g1"].attrMap
	out, ev := m.translate(reply(func(p *radius.Packet) { rfc2869.FramedPool_AddString(p, "homes") }, avpair("addr-pool=other")))
	if pools, _ := rfc2869.FramedPool_GetStrings(out); !slices.Equal(pools, []string{"homes"}) || !slices.Equal(ev.counts, []string{"map/m/10/shadowed"}) {
		t.Fatalf("native: %q %v", pools, ev.counts)
	}
	out, ev = m.translate(reply(avpair("ip:addr-pool=other"), avpair("addr-pool=homes")))
	if pools, _ := rfc2869.FramedPool_GetStrings(out); !slices.Equal(pools, []string{"homes"}) {
		t.Fatalf("lower id: %q %v", pools, ev.counts)
	}
	if !slices.Contains(ev.counts, "map/m/10/matched") || !slices.Contains(ev.counts, "map/m/11/shadowed") {
		t.Fatalf("lower id counts %v", ev.counts)
	}
	out, ev = m.translate(reply(vsa(4874, 4, "\x0a\x00\x00\x01"), avpair("primary-dns=192.0.2.53")))
	res, err := pr.readAccept(out, nil, v.names, nil, 0)
	if err != nil || len(res.DNS) != 1 || !res.DNS[0].Equal(net.IPv4(192, 0, 2, 53)) {
		t.Fatalf("dns %+v %v %v", res.DNS, err, ev.counts)
	}
	// A native Microsoft DNS attribute shadows both.
	native := func(p *radius.Packet) { microsoft.MSPrimaryDNSServer_Add(p, net.IPv4(198, 51, 100, 1)) }
	out, ev = m.translate(reply(native, avpair("primary-dns=192.0.2.53")))
	if dns, _ := microsoft.MSPrimaryDNSServer_Lookup(out); !dns.Equal(net.IPv4(198, 51, 100, 1)) || !slices.Equal(ev.counts, []string{"map/m/20/shadowed"}) {
		t.Fatalf("native dns %v %v", dns, ev.counts)
	}
}

// RAM-6 (rfc5176 3.5, 3.6; ADR 0123 point 5): a CoA from a client of
// g1 is translated by g1's map: a mapped profile is the change, an
// AVPair no rule matches is still 401, a value the map cannot read is
// 407, a mapped pool is 401 as Framed-Pool is; a client of g2, which
// has no map, gets 401 for the same AVPair.
func TestCoAIsTranslatedByTheClientGroupsMap(t *testing.T) {
	ds := start(t)
	for _, js := range []string{dasJSON(3799, "", ""), mapsJSON} {
		if err := commit(t, ds, js); err != nil {
			t.Fatal(err)
		}
	}
	v := NewProvider(slog.Default(), ds, newAcks()).current()
	one, two := v.das.Clients.Client[0], v.das.Clients.Client[1]
	r, cause := readRequest(v, one, coa(dacSecret, acctID("s1"), avpair("subscriber:profile=gold"), avpair("session-timeout=60")))
	if cause != 0 || r.change.ServiceProfile != "gold" || r.change.SessionTimeout == nil || *r.change.SessionTimeout != 60 {
		t.Fatalf("mapped profile: %d %+v", cause, r.change)
	}
	if !slices.Contains(r.mapCounts, "map/m/12/matched") {
		t.Fatalf("counts %v", r.mapCounts)
	}
	for _, tc := range []struct {
		name  string
		fill  func(*radius.Packet)
		cause rfc3576.ErrorCause
	}{
		{"an avpair no rule matches", avpair("ip:ipv4-mtu=1480"), 401},
		{"a value the map cannot read", avpair("down=fast"), 407},
		{"a mapped pool, as Framed-Pool", avpair("addr-pool=homes"), 401},
	} {
		if _, cause := readRequest(v, one, coa(dacSecret, acctID("s1"), tc.fill)); cause != tc.cause {
			t.Errorf("%s: cause %d, want %d", tc.name, cause, tc.cause)
		}
	}
	if _, cause := readRequest(v, two, coa("othersecret", acctID("s1"), avpair("subscriber:profile=gold"))); cause != 401 {
		t.Fatalf("a group without a map: cause %d", cause)
	}
}

// RAM-7, RAM-8, RAM-9 (rfc2865 5, 5.44; rfc2866 5.13; rfc2869 5.14):
// the request rules ride every Access-Request, signed with them, a
// rule whose variable has no value is omitted, an INTEGER attribute
// carries four octets; the accounting rules ride the records; a value
// past 253 octets is omitted, never truncated.
func TestRequestAndAccountingRulesAddTheirAttributes(t *testing.T) {
	srv := newFakeServer(t, "testing123", accept())
	pr := mappedProvider(t, srv)
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	got := srv.received()
	req := got[len(got)-1]
	if triples := vsaTriples(req, 9); !slices.Equal(triples, []string{"circuit-id-tag=dslam1/7", "hostname-tag=cpe-a"}) {
		t.Fatalf("request avpairs %q", triples)
	}
	if svlan := vsaTriples(req, 64999); !slices.Equal(svlan, []string{"\x00\x00\x00\x64"}) {
		t.Fatalf("svlan %q", svlan)
	}
	if adsl := vsaTriples(req, dslForumVendorID); len(adsl) != 2 {
		t.Fatalf("the native dsl forum pair is gone: %q", adsl)
	}
	// The Message-Authenticator is the last attribute and its HMAC-MD5
	// covers the whole Access-Request, the mapped attributes included
	// (rfc2869 5.14: over the packet with the field zeroed).
	if req.Attributes[len(req.Attributes)-1].Type != rfc2869.MessageAuthenticator_Type {
		t.Fatal("an attribute follows the Message-Authenticator")
	}
	raw := srv.rawReceived()
	wire := slices.Clone(raw[len(raw)-1])
	ma, at := messageAuthenticator(wire)
	ma = slices.Clone(ma)
	clear(wire[at : at+messageAuthenticatorLen])
	mac := hmac.New(md5.New, []byte("testing123"))
	mac.Write(wire)
	if !hmac.Equal(mac.Sum(nil), ma) {
		t.Fatal("the Message-Authenticator does not cover the mapped attributes")
	}
	c := pr.counted()
	if c["map/m/100/matched"] != 1 || c["map/m/101/matched"] != 1 || c["map/m/102/omitted"] != 1 || c["map/m/103/matched"] != 1 {
		t.Fatalf("counters %v", c)
	}
	v := pr.current()
	g := v.groups["g1"]
	b, err := pr.accountingRequest(g, g.servers[0], 15, contextOf(ipoeRequest()), rfc2866.AcctStatusType_Value_Start, nil, contextOf(ipoeRequest()).GetEstablishedAt().AsTime(), 0)
	if err != nil {
		t.Fatal(err)
	}
	acct, err := radius.Parse(b, []byte("testing123"))
	if err != nil {
		t.Fatal(err)
	}
	if triples := vsaTriples(acct, 9); !slices.Equal(triples, []string{"remote-id-tag=r-7"}) {
		t.Fatalf("accounting avpairs %q", triples)
	}
	// Past 253 octets the attribute is omitted.
	long := strings.Repeat("x", 250)
	p := radius.New(radius.CodeAccessRequest, nil)
	counts := addRules(p, g.attrMap.request[:1], func(name string) string {
		if name == "circuit-id" {
			return long
		}
		return ""
	})
	if len(p.Attributes) != 0 || !slices.Equal(counts, []string{"map/m/100/omitted"}) {
		t.Fatalf("long value: %d attributes, %v", len(p.Attributes), counts)
	}
	// An INTEGER attribute whose value renders no number is unusable.
	counts = addRules(p, []*mapRule{{attr: dictEntry{vendor: 64999, typ: 2, format: formatInteger}, value: "$svlan$", key: "k/"}}, func(string) string { return "not-a-vlan" })
	if len(p.Attributes) != 0 || !slices.Equal(counts, []string{"k/unusable"}) {
		t.Fatalf("integer: %v", counts)
	}
}

// RAM-11 (ADR 0123 point 6): what the schema cannot say is refused at
// commit, by name.
func TestAttributeMapVerifierRefusals(t *testing.T) {
	dict := func(entries string) string {
		return `{"subscriber-management": {"aaa": {"radius": {"dictionary": {"attribute": [` + entries + `]}}}}}`
	}
	rule := func(body string) string {
		return `{"subscriber-management": {"aaa": {"radius": {
		  "dictionary": {"attribute": [{"config": {"name": "Cisco-AVPair", "vendor-id": 9, "vendor-type": 1}},
		    {"config": {"name": "Int", "vendor-id": 64999, "vendor-type": 1, "format": "INTEGER"}}]},
		  "attribute-maps": {"attribute-map": [{"config": {"name": "m"}, "rules": {"rule": [{"config": {"id": 1, ` + body + `}}]}}]}}}}}`
	}
	for _, tc := range []struct {
		name, js, want string
	}{
		{"the veesix vendor", dict(`{"config": {"name": "V", "vendor-id": 66471, "vendor-type": 1}}`), "osvbng's own"},
		{"the dsl forum circuit id", dict(`{"config": {"name": "A", "vendor-id": 3561, "vendor-type": 1}}`), "Agent-Circuit-Id"},
		{"the microsoft dns", dict(`{"config": {"name": "D", "vendor-id": 311, "vendor-type": 29}}`), "MS-Secondary-DNS-Server"},
		{"one vendor and type twice", dict(`{"config": {"name": "A", "vendor-id": 9, "vendor-type": 1}}, {"config": {"name": "B", "vendor-id": 9, "vendor-type": 1}}`), "already"},
		{"a reply rule without a target", rule(`"direction": "REPLY", "attribute": "Cisco-AVPair"`), "needs a target"},
		{"a reply rule with a value", rule(`"direction": "REPLY", "attribute": "Cisco-AVPair", "target": "IPV4_POOL", "value": "x"`), "not a value"},
		{"a unit on a pool", rule(`"direction": "REPLY", "attribute": "Cisco-AVPair", "target": "IPV4_POOL", "unit": "MBPS"`), "rate target"},
		{"a prefix on an integer", rule(`"direction": "REPLY", "attribute": "Int", "target": "BFD", "prefix": "x="`), "TEXT attribute"},
		{"a name from an integer", rule(`"direction": "REPLY", "attribute": "Int", "target": "PD_POOL"`), "is a name"},
		{"a request rule without a value", rule(`"direction": "REQUEST", "attribute": "Cisco-AVPair"`), "needs a value"},
		{"a request rule with a target", rule(`"direction": "ACCOUNTING", "attribute": "Cisco-AVPair", "value": "x", "target": "BFD"`), "not a target"},
		{"an unknown variable", rule(`"direction": "REQUEST", "attribute": "Cisco-AVPair", "value": "x=$nope$"`), "unknown variable $nope$"},
		{"an undefined attribute", rule(`"direction": "REQUEST", "attribute": "Nope", "value": "x"`), "Nope"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := commit(t, start(t), tc.js)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%v, want %q", err, tc.want)
			}
		})
	}
	if err := commit(t, start(t), rule(`"direction": "REPLY", "attribute": "Int", "target": "DOWNSTREAM_RATE", "unit": "MBPS"`)); err != nil {
		t.Fatalf("a valid rule: %v", err)
	}
}

// RAM-12 (ADR 0123 point 7): each rule's counters are under its state,
// zero for a rule that never acted.
func TestRuleCountersAreInTheStateTree(t *testing.T) {
	srv := newFakeServer(t, "testing123", accept(avpair("addr-pool=homes"), avpair("addr-pool=again")))
	comp := startComponent(t)
	for _, js := range []string{authJSON("", srv), mapsJSON} {
		if err := commit(t, comp.Datastore(), js); err != nil {
			t.Fatal(err)
		}
	}
	pr := NewProvider(slog.Default(), comp.Datastore(), newAcks())
	if err := comp.AddProviders(pr.StateProvider()); err != nil {
		t.Fatal(err)
	}
	waitConverged(t, comp)
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	tree, err := comp.State(context.Background(), nil, []config.Path{aaaRoot})
	if err != nil {
		t.Fatal(err)
	}
	leaf := func(p string) string {
		n, err := tree.Get(config.MustParsePath(p))
		if err != nil {
			return "<absent>"
		}
		return n.Lexical()
	}
	rule := "/subscriber-management/aaa/radius/attribute-maps/attribute-map[name=m]/rules/rule[id=%s]/state/counters/"
	for p, want := range map[string]string{
		strings.Replace(rule, "%s", "10", 1) + "matched":  "1",
		strings.Replace(rule, "%s", "10", 1) + "shadowed": "1",
		strings.Replace(rule, "%s", "100", 1) + "matched": "1",
		strings.Replace(rule, "%s", "102", 1) + "omitted": "1",
		strings.Replace(rule, "%s", "20", 1) + "matched":  "0",
		strings.Replace(rule, "%s", "20", 1) + "unusable": "0",
	} {
		if got := leaf(p); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
}

// RAM-14 (ADR 0123 point 8): each shipped file merges at aaa/radius
// over the lab configuration, passes the verifier, and its map, once a
// group selects it, compiles every rule the file holds.
func TestShippedAttributeMapFilesLoad(t *testing.T) {
	files, err := filepath.Glob("../../../../docs/config/radius/*.json")
	if err != nil || len(files) < 2 {
		t.Fatalf("shipped files %v %v", files, err)
	}
	for _, f := range files {
		t.Run(filepath.Base(f), func(t *testing.T) {
			body, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			name := strings.TrimSuffix(filepath.Base(f), ".json")
			pr, _, ds := newProvider(t, labJSON("RADIUS", `"authentication-group": "g1", "password": "secret"`, serverJSON("127.0.0.1", 1812, "")))
			js := `{"subscriber-management": {"aaa": {"radius": ` + string(body) + `}}}`
			if err := commit(t, ds, js); err != nil {
				t.Fatalf("%s does not load: %v", f, err)
			}
			if err := commit(t, ds, `{"subscriber-management": {"aaa": {"radius": {"server-groups": {"server-group": [{"config": {"name": "g1", "attribute-map": "`+name+`"}}]}}}}}`); err != nil {
				t.Fatalf("selecting %s: %v", name, err)
			}
			m := pr.current().groups["g1"].attrMap
			rules := strings.Count(string(body), `"direction"`)
			n := len(m.request) + len(m.accounting)
			for _, rs := range m.reply {
				n += len(rs)
			}
			if m == nil || n != rules {
				t.Fatalf("%s compiled %d of %d rules", name, n, rules)
			}
			if name != "cisco" {
				return
			}
			// osvbng #1077: IOS XE sends the instance and the policies
			// with the `ip:` protocol prefix an ASR9K leaves out, as it
			// does the pool. A rule matches from the start of the
			// value, so each form has its own.
			for _, form := range []string{"", "ip:"} {
				out, ev := m.translate(reply(avpair(form+"vrf-id=CUSTOMER-A"), avpair(form+"sub-qos-policy-in=police_in"), avpair(form+"sub-qos-policy-out=police_out")))
				matched := 0
				for _, c := range ev.counts {
					if strings.HasSuffix(c, "/matched") {
						matched++
					}
				}
				if matched != 3 || len(vsaTriples(out, veesixVendorID)) != 3 || len(vsaTriples(out, 9)) != 0 {
					t.Fatalf("%q: %v, veesix %q, cisco %q", form, ev.counts, vsaTriples(out, veesixVendorID), vsaTriples(out, 9))
				}
			}
		})
	}
}

// rfc2865 5.26 says a Vendor-Specific's String SHOULD be vendor type,
// length, value triples and does not require it. One of a mapped
// vendor that is not is nothing a rule can match and is handed on as
// it came: a length below the two octets a triple takes, one past the
// attribute's end, or a body too short to hold a triple at all.
func TestAMappedVendorsAttributeThatIsNotTriplesIsKept(t *testing.T) {
	_, v := mappedView(t)
	m := v.groups["g1"].attrMap
	for name, body := range map[string][]byte{
		"a length below a triple's own": {1, 1, 'x'},
		"a length past the end":         {1, 9, 'x'},
		"one octet":                     {1},
	} {
		a, err := radius.NewVendorSpecific(9, body)
		if err != nil {
			t.Fatal(err)
		}
		in := reply(func(p *radius.Packet) { p.Add(rfc2865.VendorSpecific_Type, a) }, avpair("addr-pool=homes"))
		out, ev := m.translate(in)
		if ev.unusable {
			t.Fatalf("%s: unusable: %v", name, ev.counts)
		}
		var kept bool
		for _, avp := range out.Attributes {
			if avp.Type != rfc2865.VendorSpecific_Type {
				continue
			}
			if vendor, value, err := radius.VendorSpecific(avp.Attribute); err == nil && vendor == 9 && string(value) == string(body) {
				kept = true
			}
		}
		if !kept {
			t.Errorf("%s: the attribute was not handed on as it came", name)
		}
	}
}
