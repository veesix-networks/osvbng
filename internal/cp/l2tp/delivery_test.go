// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"net/netip"
	"reflect"
	"testing"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/ppp"
)

// view commits a document and renders the running tree.
func view(t *testing.T, w world) *configView {
	t.Helper()
	ds := start(t)
	if err := commit(t, ds, w.doc()); err != nil {
		t.Fatal(err)
	}
	tree, gen := ds.Running()
	v := renderView(tree, gen)
	if v.generation != gen {
		t.Fatalf("view of generation %d, running is %d", v.generation, gen)
	}
	return v
}

// A tunnel profile is rendered leaf for leaf as the operator set it:
// the timers as durations, the limits as given, the two codepoints
// and the two speeds present, the filter as the set of names it is
// (the tree keeps a leaf-list in its own order), and each enumeration
// as the one question its reader asks.
func TestATunnelProfileIsRenderedAsSet(t *testing.T) {
	w := valid()
	w.tunnelProfile = `, "host-name": "osvbng-lac", "hello-interval": 30, "retransmission-interval": 2, "retransmission-cap": 8,
	  "max-retransmissions": 7, "max-retransmissions-not-established": 2, "receive-window": 8, "session-limit": 1000, "tunnel-limit": 4,
	  "idle-timeout": 120, "dead-time": 0, "data-checksum": false, "df-bit": true, "avp-hiding": "NONE",
	  "control-dscp": 48, "session-dscp": 0, "dscp-unsupported": "STOP", "control-rate": 100, "control-burst": 50,
	  "calling-number-format": "$mac-address$", "called-number-format": "wholesale", "sub-address-format": "$circuit-id$",
	  "tx-connect-speed": 100000000, "rx-connect-speed": 0, "access-line-avps": ["AGENT_REMOTE_ID", "AGENT_CIRCUIT_ID"],
	  "send-proxy-lcp": false, "send-proxy-authentication": false, "proxy-authentication-cleartext": true, "send-lcp-options": false`
	got := view(t, w).tunnelProfiles["tp"]
	cs6, df, tx, rx := uint8(48), uint8(0), uint32(100000000), uint32(0)
	want := tunnelProfile{
		name: "tp", hostName: "osvbng-lac",
		helloInterval: 30 * time.Second, retransmissionInterval: 2 * time.Second, retransmissionCap: 8 * time.Second,
		maxRetransmissions: 7, maxRetransmissionsNotEstablished: 2, receiveWindow: 8,
		sessionLimit: 1000, tunnelLimit: 4, idleTimeout: 120 * time.Second,
		dfBit: true, controlDSCP: &cs6, sessionDSCP: &df, stopOnUnsupportedDSCP: true,
		controlRate: 100, controlBurst: 50,
		callingNumberFormat: "$mac-address$", calledNumberFormat: "wholesale", subAddressFormat: "$circuit-id$",
		txConnectSpeed: &tx, rxConnectSpeed: &rx, accessLineAVPs: []string{"AGENT_CIRCUIT_ID", "AGENT_REMOTE_ID"},
		proxyAuthenticationCleartext: true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rendered:\n got %+v\nwant %+v", got, want)
	}
}

// ADR 0075 point 6: a tunnel set is the local form of a RADIUS set, so
// it is rendered in the fields rfc2868 gives one (Tunnel-Type 3, the
// medium by the endpoint's family, the secret where Tunnel-Password
// sits, server-name and client-name as the two Auth-IDs) and in the
// order a RADIUS answer's sets are handed over (ADR 0074 point 5):
// preference lowest first, an entry with none last, the tree's order
// among equals. A set with no entry is an empty set, not an absent
// one.
func TestATunnelSetIsRenderedAsTheRadiusSetItStandsFor(t *testing.T) {
	w := valid()
	w.sets = `{"config": {"name": "a-last", "server-endpoint": "198.51.100.1"}},
	  {"config": {"name": "b-second", "server-endpoint": "198.51.100.2", "preference": 20, "secret": "s3cret", "server-name": "lns-2", "client-name": "lac-east", "assignment-id": "gold", "private-group-id": "vpn-7"}},
	  {"config": {"name": "c-first", "server-endpoint": "2001:db8:1::1", "preference": 0}},
	  {"config": {"name": "d-first-too", "server-endpoint": "198.51.100.4", "preference": 0}}`
	v := view(t, w)
	want := []pipeline.TunnelSet{
		{Type: 3, Medium: 2, ServerEndpoint: "2001:db8:1::1", HasPreference: true},
		{Type: 3, Medium: 1, ServerEndpoint: "198.51.100.4", HasPreference: true},
		{Type: 3, Medium: 1, ServerEndpoint: "198.51.100.2", Preference: 20, HasPreference: true, Password: "s3cret", ServerAuthID: "lns-2", ClientAuthID: "lac-east", AssignmentID: "gold", PrivateGroupID: "vpn-7"},
		{Type: 3, Medium: 1, ServerEndpoint: "198.51.100.1"},
	}
	if got := v.tunnelSets["lns-pair"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("set:\n got %+v\nwant %+v", got, want)
	}

	w = valid()
	w.lac, w.sets = `"tunnel-profile": "tp", "network-instance": "default"`, ``
	if got, ok := view(t, w).tunnelSets["lns-pair"]; !ok || len(got) != 0 {
		t.Fatalf("an empty set rendered as %+v, present %v", got, ok)
	}
}

// ADR 0075 point 9: an l2tp profile is rendered with its tunnel
// profile, its MRU ceiling (1500, PPP's default, when unset), the two
// proxy leaves as whether to adopt, and the shared PPP leaves as the
// engine takes them.
func TestAnL2tpProfileIsRenderedForTheLink(t *testing.T) {
	got := view(t, valid()).profiles["lns"]
	pppDefaults := ppp.Config{Authentication: "CHAP_THEN_PAP", EchoInterval: 30, EchoMisses: 3, RestartTimer: 3 * time.Second, MaxConfigure: 10, MaxTerminate: 2, MaxFailure: 5}
	if want := (l2tpProfile{name: "lns", tunnelProfile: "tp", maxMRU: 1500, ppp: pppDefaults}); got != want {
		t.Fatalf("defaults:\n got %+v\nwant %+v", got, want)
	}

	w := valid()
	w.profile += `, "max-mru": 1492, "proxy-lcp": "ADOPT", "proxy-authentication": "ADOPT", "authentication": "PAP_ONLY", "echo-interval": 0`
	got = view(t, w).profiles["lns"]
	want := l2tpProfile{name: "lns", tunnelProfile: "tp", maxMRU: 1492, adoptLCP: true, adoptAuthentication: true, ppp: pppDefaults}
	want.ppp.Authentication, want.ppp.EchoInterval = "PAP_ONLY", 0
	if got != want {
		t.Fatalf("set:\n got %+v\nwant %+v", got, want)
	}

	// The ipv6 container (ADR 0072 point 4): absent above, and here as
	// the operator set it, for the frontend to make the engine's and
	// the RA's inputs of.
	w = valid()
	w.profileIPv6 = `{"enabled": true, "server-duid": "osvbng-lns", "preferred-lifetime": 1800, "valid-lifetime": 3600, "rapid-commit": false,
	  "ra-interval": 300, "router-lifetime": 900, "hop-limit": 64, "mtu": 1400, "dns-server": ["2001:db8::53"]}`
	ipv6 := view(t, w).profiles["lns"].ipv6
	if ipv6 == nil || !ipv6.Enabled || ipv6.ServerDUID != "osvbng-lns" || ipv6.PreferredLifetime != 1800 || ipv6.ValidLifetime != 3600 ||
		ipv6.RapidCommit == nil || *ipv6.RapidCommit || ipv6.RaInterval != 300 || ipv6.RouterLifetime == nil || *ipv6.RouterLifetime != 900 ||
		ipv6.HopLimit != 64 || ipv6.MTU != 1400 || len(ipv6.DNSServer) != 1 || ipv6.DNSServer[0] != "2001:db8::53" {
		t.Fatalf("the ipv6 container: %+v", ipv6)
	}
}

// ADR 0075 points 7 and 8, ADR 0087 point 11: a tunnel group's entry
// for a source address is the one whose prefix holds it, and an
// address outside every prefix has none. No two entries overlap, so
// there is never a second.
func TestATunnelGroupsPeerEntryIsFoundBySourceAddress(t *testing.T) {
	w := valid()
	w.tgPeers = `{"config": {"prefix": "198.51.100.0/25", "host-name": "lac-1", "secret": "one"}}, {"config": {"prefix": "198.51.100.128/25", "secret": "two"}}`
	group := view(t, w).tunnelGroups["tg-1"]
	for addr, want := range map[string]string{"198.51.100.7": "one", "198.51.100.200": "two", "203.0.113.1": ""} {
		entry, ok := group.peer(netip.MustParseAddr(addr))
		if ok != (want != "") || entry.secret != want {
			t.Errorf("the entry of %s: %+v, %v", addr, entry, ok)
		}
		if addr == "198.51.100.7" && entry.hostName != "lac-1" {
			t.Errorf("the entry of %s: %+v", addr, entry)
		}
	}
}

// ADR 0075 points 7, 8 and 10: the view names each tunnel group by
// its circuit with its one resilience group, instance, profiles,
// setup limit and peers (the prefix masked, the Host Name and the
// secret per peer), and each LAC binding by its circuit. A circuit
// with no tunnel-profile is not a LAC and has no binding; a circuit on
// a port is not a tunnel group.
func TestTunnelGroupsAndLacBindingsAreKeyedByCircuit(t *testing.T) {
	w := valid()
	w.tgHandover += `, "setup-rate": 100, "setup-burst": 50`
	w.tgPeers = `{"config": {"prefix": "198.51.100.7/24", "host-name": "lac-1", "secret": "s3cret"}}, {"config": {"prefix": "203.0.113.0/24"}}`
	v := view(t, w)
	wantGroup := tunnelGroup{
		circuit: "tg-1", resilienceGroup: "srg-1", networkInstance: "default", profile: "lns", subscriberProfile: "homes",
		setupRate: 100, setupBurst: 50,
		peers: []groupPeer{
			{prefix: netip.MustParsePrefix("198.51.100.0/24"), hostName: "lac-1", secret: "s3cret"},
			{prefix: netip.MustParsePrefix("203.0.113.0/24")},
		},
	}
	if got := v.tunnelGroups["tg-1"]; !reflect.DeepEqual(got, wantGroup) {
		t.Fatalf("tunnel group:\n got %+v\nwant %+v", got, wantGroup)
	}
	if len(v.tunnelGroups) != 1 {
		t.Fatalf("tunnel groups: %+v", v.tunnelGroups)
	}
	if got, want := v.lacBindings, map[string]lacBinding{"ac-1": {tunnelProfile: "tp", networkInstance: "default", tunnelSet: "lns-pair"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("lac bindings: %+v", got)
	}

	w = valid()
	w.lac = `"tunnel-profile": "tp", "network-instance": "default"`
	if got := view(t, w).lacBindings["ac-1"]; got.tunnelSet != "" || got.tunnelProfile != "tp" {
		t.Fatalf("a binding with no set: %+v", got)
	}
	w.lac = ``
	if got := view(t, w).lacBindings; len(got) != 0 {
		t.Fatalf("a circuit with no binding is a LAC: %+v", got)
	}
}

// ADR 0075 point 6 and ADR 0074 point 12: a LOCAL user names its
// tunnel set by leafref, and the view holds the name for each user
// that has one. A set nothing defines is refused at commit.
func TestALocalUserNamesItsTunnelSet(t *testing.T) {
	w := valid()
	w.users = `{"config": {"username": "alice", "tunnel-set": "lns-pair"}}, {"config": {"username": "bob"}}`
	if got, want := view(t, w).userTunnelSets, map[string]string{"alice": "lns-pair"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("user tunnel sets: %+v", got)
	}
	w.users = `{"config": {"username": "alice", "tunnel-set": "nope"}}`
	if err := commit(t, start(t), w.doc()); err == nil {
		t.Fatal("a user naming an undefined tunnel set was accepted")
	}
}

// ADR 0069 point 3: a tunnel's source is its group's local address in
// the tunnel's instance, of the peer's family, so the view holds each
// group's addresses by group, instance and family.
func TestAGroupsLocalAddressIsFoundByGroupInstanceAndFamily(t *testing.T) {
	w := valid()
	w.locals2 = `{"config": {"network-instance": "wholesale", "address": "192.0.2.9"}}`
	got := view(t, w).localAddresses
	want := map[localAddressKey]netip.Addr{
		{group: "srg-1", instance: "default"}:             netip.MustParseAddr("192.0.2.1"),
		{group: "srg-1", instance: "default", ipv6: true}: netip.MustParseAddr("2001:db8::1"),
		{group: "srg-2", instance: "wholesale"}:           netip.MustParseAddr("192.0.2.9"),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("local addresses:\n got %+v\nwant %+v", got, want)
	}
}
