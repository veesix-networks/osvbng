// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"bytes"
	"context"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/ipoe"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/ppp"
	"github.com/veesix-networks/osvbng/internal/cp/pppoe"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
	"github.com/veesix-networks/osvbng/internal/yangtree"
)

// noPlacer satisfies the access, network-instances and routing
// reconcilers, loaded here for their modules and never driven.
type noPlacer struct{}

func (noPlacer) PlacedEntities(string) []*upv1.Entity { return nil }
func (noPlacer) PlacedUPs() []string                  { return nil }
func (noPlacer) ApplyTo(string, []*upv1.Entity, []*upv1.Deletion) (uint64, error) {
	return 0, nil
}
func (noPlacer) Capabilities(string) (*upv1.Capabilities, bool) { return nil, false }
func (noPlacer) SrgOperational(string, string) (upv1.SrgStatus_OperationalState, bool) {
	return upv1.SrgStatus_OPERATIONAL_STATE_UNSPECIFIED, false
}

// The modules osvbng-l2tp imports and the two access protocols a tunnel
// group's circuit must not be bound to, each with its own
// registration.
func registrations() []config.Registration {
	return []config.Registration{userplanes.Registration(nil), netinst.Registration(noPlacer{}), access.Registration(noPlacer{}),
		routing.Registration(noPlacer{}), pipeline.Registration(), ipam.Registration(), aaa.Registration(), ipoe.Registration(), ppp.Registration(), pppoe.Registration(), Registration()}
}

func start(t *testing.T) *config.Datastore {
	t.Helper()
	return startComponent(t).Datastore()
}

// startComponent is start with the component itself, for a case that
// reads the state tree or invokes an action through it.
func startComponent(t *testing.T) *config.Component {
	t.Helper()
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)}, registrations()...)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { comp.Stop(context.Background()) })
	return comp
}

func commit(t *testing.T, ds *config.Datastore, js string) error {
	t.Helper()
	v, err := config.DecodeJSON([]byte(js))
	if err != nil {
		t.Fatalf("%v in %s", err, js)
	}
	_, err = ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.MergeJSON(config.Path{}, v, false)
	})
	return err
}

// world is one configuration document, each field the fragment a case
// changes: two user planes holding access0, two instances, the
// resilience groups srg-1 and srg-2 over that port, a PPPoE circuit
// ac-1 that is a LAC, and a tunnel group tg-1.
type world struct {
	tunnelProfile string // the leaves of tunnel profile "tp" after its name
	sets          string // the tunnel entries of tunnel set "lns-pair"
	profile       string // the leaves of l2tp profile "lns" after its name
	profileIPv6   string // the ipv6 config object of profile "lns"; empty for no container
	users         string // the LOCAL users
	locals        string // srg-1's local-address entries
	locals2       string // srg-2's
	acConfig      string // the leaves of circuit ac-1 after its id
	lac           string // the lac config object of ac-1; empty for no binding
	tgConfig      string // the leaves of circuit tg-1 after its id
	tgHandover    string // the handover config object of tg-1
	tgTags        string // the tag entries of tg-1
	tgPeers       string // the peer entries of tg-1
	circuits      string // further circuits, each led by a comma
}

// valid is a document every verifier accepts.
func valid() world {
	return world{
		tunnelProfile: `, "host-name": "osvbng-lac", "tx-connect-speed": 100000000, "rx-connect-speed": 20000000`,
		sets:          `{"config": {"name": "lns-a", "server-endpoint": "198.51.100.1"}}`,
		profile:       `, "tunnel-profile": "tp"`,
		locals:        `{"config": {"network-instance": "default", "address": "192.0.2.1"}}, {"config": {"network-instance": "default", "address": "2001:db8::1"}}`,
		acConfig:      `, "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "resilience-groups": ["srg-1"], "subscriber-profile": "homes", "pppoe-profile": "ppp-std"`,
		lac:           `"tunnel-profile": "tp", "network-instance": "default", "tunnel-set": "lns-pair"`,
		tgConfig:      `, "resilience-groups": ["srg-1"], "subscriber-profile": "homes", "l2tp-profile": "lns"`,
		tgHandover:    `"parent-type": "L2TP", "network-instance": "default"`,
		tgPeers:       `{"config": {"prefix": "198.51.100.0/24"}}`,
	}
}

func (w world) doc() string {
	group := func(name, mac, locals string) string {
		return `{"config": {"name": "` + name + `", "virtual-mac": "` + mac + `", "active-member": "up1"},
		  "local-addresses": {"local-address": [` + locals + `]},
		  "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}, {"config": {"user-plane": "up2", "logical-port": ["access0"]}}]}}`
	}
	ipv6 := ""
	if w.profileIPv6 != "" {
		ipv6 = `, "ipv6": {"config": ` + w.profileIPv6 + `}`
	}
	lac := ""
	if w.lac != "" {
		lac = `"lac": {"config": {` + w.lac + `}}, `
	}
	return `{
	  "user-planes": {"user-plane": [
	    {"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}]}},
	    {"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access0"}}]}}]},
	  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"}}, {"config": {"name": "wholesale", "type": "L3VRF"}}]},
	  "subscriber-management": {
	    "service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
	    "ipv4-pools": {"ipv4-pool": [{"config": {"name": "homes", "prefix": "10.0.0.0/24"}}]},
	    "aaa": {"policies": {"policy": [{"config": {"name": "any", "authentication-provider": "ACCEPT_ALL", "username-format": "$mac-address$"}}]},
	      "users": {"user": [` + w.users + `]}},
	    "subscriber-profiles": {"subscriber-profile": [{"config": {"name": "homes", "aaa-policy": "any", "service-profile": "basic", "ipv4-pool": ["homes"]}}]},
	    "ipoe": {"profiles": {"profile": [{"config": {"name": "dhcp-std", "mode": "SERVER"}, "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET"}}}]}},
	    "pppoe": {"profiles": {"profile": [{"config": {"name": "ppp-std", "ac-name": "vbng-lab"}}]}},
	    "l2tp": {
	      "tunnel-profiles": {"tunnel-profile": [{"config": {"name": "tp"` + w.tunnelProfile + `}}]},
	      "tunnel-sets": {"tunnel-set": [{"config": {"name": "lns-pair"}, "tunnels": {"tunnel": [` + w.sets + `]}}]},
	      "profiles": {"profile": [{"config": {"name": "lns"` + w.profile + `}` + ipv6 + `}]}}},
	  "access": {
	    "circuits": {"circuit": [
	      {"config": {"id": "ac-1"` + w.acConfig + `}, ` + lac + `"handover": {"config": {"parent-type": "PORT", "port": "access0"}}},
	      {"config": {"id": "tg-1"` + w.tgConfig + `}, "handover": {"config": {` + w.tgHandover + `}, "tags": {"tag": [` + w.tgTags + `]}, "peers": {"peer": [` + w.tgPeers + `]}}}` + w.circuits + `]},
	    "resilience-groups": {"resilience-group": [` + group("srg-1", "02:00:5e:00:01:01", w.locals) + `, ` + group("srg-2", "02:00:5e:00:01:02", w.locals2) + `]}}}`
}

// refusals commits each case's document to a datastore of its own and
// holds the outcome to the case: accepted for an empty want, refused
// with the text otherwise.
func refusals(t *testing.T, cases map[string]struct {
	change func(*world)
	want   string
}) {
	t.Helper()
	for name, c := range cases {
		w := valid()
		c.change(&w)
		err := commit(t, start(t), w.doc())
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: want %q, got %v", name, c.want, err)
		}
	}
}

type refusal = struct {
	change func(*world)
	want   string
}

// The document every other test changes one fragment of is accepted
// whole: a LAC binding beside a tunnel group, both on one group.
func TestALacBindingAndATunnelGroupCommitTogether(t *testing.T) {
	if err := commit(t, start(t), valid().doc()); err != nil {
		t.Fatal(err)
	}
}

// rfc2661 4.4.3 (L2TP-55): the Host Name is the operator's name on a
// partner's LNS and the product never picks one (ADR 0075 point 4), so
// a tunnel profile without it is refused at commit, as is an empty
// one: the AVP holds at least one octet.
func TestHostNameIsMandatory(t *testing.T) {
	refusals(t, map[string]refusal{
		"absent": {func(w *world) { w.tunnelProfile = `` }, "host-name"},
		"empty":  {func(w *world) { w.tunnelProfile = `, "host-name": ""` }, "host-name"},
		"set":    {func(w *world) { w.lac, w.tunnelProfile = ``, `, "host-name": "x"` }, ""},
	})
}

// ADR 0075 point 3 and design/l2tp.md "The tree": a profile that
// chooses nothing but its name runs on the protocol's values, Hello
// 60 s (rfc2661 6.5; L2TP-115, L2TP-139), retransmission 1 s capped at
// 16 s with both counts 5 (5.8), data checksum on (8.1; L2TP-187), and
// on the four product defaults: a dead time of 60 s, DF clear, hiding
// of the proxy authentication AVPs and a receive window of 16 (ADR
// 0075's amendment of 2026-12-10, LSC-8; 4.4.3's 4 is what a peer
// assumes of one that sends none). What has no default is unset: the limits
// are the protocol's 65535, an empty tunnel closes at once, no DS AVP,
// no rate level, no number AVP, no connect speed, every Access Line
// AVP. The ranges refuse what the specs forbid (a receive window of 0,
// rfc2661 5.8; a limit beyond the 16 bit id space; a codepoint beyond
// six bits; a connect speed beyond the AVP's four octets, 4.4.6) and
// the zeros no text gives a meaning to.
func TestTunnelProfileDefaultsAreTheSpecs(t *testing.T) {
	ds := start(t)
	w := valid()
	w.lac, w.tunnelProfile = ``, `, "host-name": "osvbng-lac"`
	if err := commit(t, ds, w.doc()); err != nil {
		t.Fatal(err)
	}
	tree, gen := ds.Running()
	got := renderView(tree, gen).tunnelProfiles["tp"]
	want := tunnelProfile{
		name: "tp", hostName: "osvbng-lac",
		helloInterval: 60e9, retransmissionInterval: 1e9, retransmissionCap: 16e9,
		maxRetransmissions: 5, maxRetransmissionsNotEstablished: 5,
		receiveWindow: 16, sessionLimit: sessionIDs, tunnelLimit: tunnelIDs,
		deadTime: 60e9, dataChecksum: true, hideProxyAuthentication: true,
		sendProxyLCP: true, sendProxyAuthentication: true, sendLCPOptions: true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("defaults:\n got %+v\nwant %+v", got, want)
	}

	for _, extra := range []string{
		`"hello-interval": 0`, `"retransmission-interval": 0`, `"receive-window": 0`,
		`"session-limit": 0`, `"session-limit": 65536`, `"tunnel-limit": 0`, `"tunnel-limit": 65536`,
		`"control-dscp": 64`, `"session-dscp": 64`, `"control-rate": 0, "control-burst": 1`, `"control-rate": 1, "control-burst": 0`,
		`"tx-connect-speed": 4294967296`, `"rx-connect-speed": 4294967296`,
		`"avp-hiding": "ALL"`, `"dscp-unsupported": "IGNORE"`, `"access-line-avps": ["LINE_RATE"]`,
		`"calling-number-format": ""`,
	} {
		w := valid()
		w.tunnelProfile += `, ` + extra
		if err := commit(t, start(t), w.doc()); err == nil {
			t.Errorf("%s: accepted", extra)
		}
	}
}

// rfc2661 5.8 (L2TP-125, L2TP-126): "if a cap is implemented, it MUST
// be no less than 8 seconds". The floor itself is accepted.
func TestACapBelowEightSecondsIsRefused(t *testing.T) {
	refusals(t, map[string]refusal{
		"seven": {func(w *world) { w.tunnelProfile += `, "retransmission-cap": 7` }, "l2tp tunnel profile tp: retransmission-cap 7 is below 8 seconds (rfc2661 5.8)"},
		"zero":  {func(w *world) { w.tunnelProfile += `, "retransmission-cap": 0` }, "retransmission-cap 0 is below 8 seconds"},
		"eight": {func(w *world) { w.tunnelProfile += `, "retransmission-cap": 8` }, ""},
	})
}

// ADR 0080 point 3: the per-tunnel limit is a rate and a burst or
// neither. No burst is derived from a rate and a burst alone limits
// nothing.
func TestAControlRateGoesWithItsBurst(t *testing.T) {
	refusals(t, map[string]refusal{
		"rate alone":  {func(w *world) { w.tunnelProfile += `, "control-rate": 100` }, "l2tp tunnel profile tp: control-rate and control-burst go together"},
		"burst alone": {func(w *world) { w.tunnelProfile += `, "control-burst": 50` }, "control-rate and control-burst go together"},
		"both":        {func(w *world) { w.tunnelProfile += `, "control-rate": 100, "control-burst": 50` }, ""},
	})
}

// ADR 0078 point 7: each DSCP leaf names a standard PHB by its
// recommended codepoint, which rfc3140 section 2 requires of the code
// the DS AVP carries. The Default PHB, a class selector, an Assured
// Forwarding codepoint and Expedited Forwarding are accepted on either
// leaf; a codepoint no standard PHB recommends is refused by name.
func TestADscpIsAStandardPhbsRecommendedCodepoint(t *testing.T) {
	refusals(t, map[string]refusal{
		"default":              {func(w *world) { w.tunnelProfile += `, "control-dscp": 0` }, ""},
		"class selector 6":     {func(w *world) { w.tunnelProfile += `, "control-dscp": 48` }, ""},
		"af41 and ef":          {func(w *world) { w.tunnelProfile += `, "control-dscp": 34, "session-dscp": 46` }, ""},
		"control, no phb":      {func(w *world) { w.tunnelProfile += `, "control-dscp": 1` }, "l2tp tunnel profile tp: control-dscp 1 is not a standard PHB's recommended codepoint"},
		"session, no phb":      {func(w *world) { w.tunnelProfile += `, "control-dscp": 48, "session-dscp": 47` }, "session-dscp 47 is not a standard PHB's recommended codepoint"},
		"af class 5 is no phb": {func(w *world) { w.tunnelProfile += `, "session-dscp": 42` }, "session-dscp 42"},
	})
	if len(standardPHBs) != 21 {
		t.Fatalf("%d codepoints, want the 8 class selectors, 12 AF and EF", len(standardPHBs))
	}
}

// ADR 0075 point 5 (L2TP-76, L2TP-77, L2TP-78): the three number
// formats are templates over the aaa component's variables and no
// other. A format naming an unknown variable, or with a lone $, is
// refused at commit, never sent as a number.
func TestAnUnknownFormatVariableIsRefused(t *testing.T) {
	refusals(t, map[string]refusal{
		"known": {func(w *world) {
			w.tunnelProfile += `, "calling-number-format": "$mac-address$", "called-number-format": "$circuit-id$/$remote-id$", "sub-address-format": "line-$svlan$.$cvlan$"`
		}, ""},
		"literal":      {func(w *world) { w.tunnelProfile += `, "called-number-format": "wholesale"` }, ""},
		"calling":      {func(w *world) { w.tunnelProfile += `, "calling-number-format": "$imsi$"` }, "l2tp tunnel profile tp: calling-number-format"},
		"called":       {func(w *world) { w.tunnelProfile += `, "called-number-format": "$dnis$"` }, "called-number-format"},
		"sub-address":  {func(w *world) { w.tunnelProfile += `, "sub-address-format": "$port$"` }, "sub-address-format"},
		"unterminated": {func(w *world) { w.tunnelProfile += `, "calling-number-format": "$mac-address"` }, "calling-number-format"},
	})
}

// A tunnel set's server endpoint is an address literal (ADR 0075
// point 6) of either family: the leaf's type refuses what is neither
// (config value.go, structure).
func TestATunnelSetsServerEndpointIsAnAddress(t *testing.T) {
	refusals(t, map[string]refusal{
		"ipv6":     {func(w *world) { w.sets = `{"config": {"name": "lns-a", "server-endpoint": "2001:db8:1::1"}}` }, ""},
		"not ipv6": {func(w *world) { w.sets = `{"config": {"name": "lns-a", "server-endpoint": ":::"}}` }, `server-endpoint: ::: is none of ipv4-address, ipv6-address`},
		"a name":   {func(w *world) { w.sets = `{"config": {"name": "lns-a", "server-endpoint": "lns.example.net"}}` }, "server-endpoint"},
		"absent":   {func(w *world) { w.sets = `{"config": {"name": "lns-a"}}` }, "server-endpoint"},
		"wide pref": {func(w *world) {
			w.sets = `{"config": {"name": "lns-a", "server-endpoint": "198.51.100.1", "preference": 16777216}}`
		}, "preference"},
	})
}

// ADR 0075 point 12, the list for a circuit whose handover parent is
// L2TP, one case per item: exactly one resilience group, an l2tp
// profile, a subscriber profile, at least one peer, no port, no tags,
// no punt protocol, no pppoe or ipoe profile, a local address of its
// group in the handover's instance for each family its peers use, and
// (ADR 0080 point 3) a setup rate with its burst. The instance is
// required: nothing says what an unset one means. A circuit on a port
// is held to none of it.
func TestATunnelGroupHoldsWhatAdr0075Point12Lists(t *testing.T) {
	refusals(t, map[string]refusal{
		"no group": {func(w *world) { w.tgConfig = `, "subscriber-profile": "homes", "l2tp-profile": "lns"` }, "circuit tg-1: an L2TP tunnel group names exactly one resilience group, not 0"},
		"two groups": {func(w *world) {
			w.tgConfig = `, "resilience-groups": ["srg-1", "srg-2"], "subscriber-profile": "homes", "l2tp-profile": "lns"`
		}, "names exactly one resilience group, not 2"},
		"no l2tp profile": {func(w *world) { w.tgConfig = `, "resilience-groups": ["srg-1"], "subscriber-profile": "homes"` }, "needs an l2tp-profile"},
		"no subscriber":   {func(w *world) { w.tgConfig = `, "resilience-groups": ["srg-1"], "l2tp-profile": "lns"` }, "needs a subscriber-profile"},
		"no peer":         {func(w *world) { w.tgPeers = `` }, "needs at least one peer"},
		"a port":          {func(w *world) { w.tgHandover += `, "port": "access0"` }, `has no port, it names "access0"`},
		"a tag":           {func(w *world) { w.tgTags = `{"config": {"position": 1, "vid": 100}}` }, "has no tags"},
		// L2TP itself is no punt protocol identity (ADR 0087 point 8):
		// the schema refuses it before any verifier runs.
		"a punt protocol": {func(w *world) { w.tgConfig += `, "punt-protocol": ["PPPOE_DISCOVERY"]` }, "has no punt-protocol"},
		"l2tp as a punt":  {func(w *world) { w.tgConfig += `, "punt-protocol": ["L2TP"]` }, "identity"},
		"a pppoe profile": {func(w *world) { w.tgConfig += `, "pppoe-profile": "ppp-std"` }, "has no pppoe-profile"},
		"an ipoe profile": {func(w *world) { w.tgConfig += `, "ipoe-profile": "dhcp-std"` }, "has no ipoe-profile"},
		"no instance":     {func(w *world) { w.tgHandover = `"parent-type": "L2TP"` }, "needs handover network-instance"},
		"rate alone":      {func(w *world) { w.tgHandover += `, "setup-rate": 100` }, "setup-rate and setup-burst go together"},
		"burst alone":     {func(w *world) { w.tgHandover += `, "setup-burst": 50` }, "setup-rate and setup-burst go together"},
		"rate and burst":  {func(w *world) { w.tgHandover += `, "setup-rate": 100, "setup-burst": 50` }, ""},
		"no ipv4 local": {func(w *world) {
			w.lac, w.locals = ``, `{"config": {"network-instance": "default", "address": "2001:db8::1"}}`
		}, "resilience-group srg-1 has no IPv4 local address in network-instance default for peer 198.51.100.0/24"},
		"no ipv6 local": {func(w *world) {
			w.locals, w.tgPeers = `{"config": {"network-instance": "default", "address": "192.0.2.1"}}`, `{"config": {"prefix": "2001:db8:f::/48"}}`
		}, "has no IPv6 local address in network-instance default for peer 2001:db8:f::/48"},
		"local elsewhere": {func(w *world) { w.tgHandover = `"parent-type": "L2TP", "network-instance": "wholesale"` }, "has no IPv4 local address in network-instance wholesale"},
		// ADR 0087 points 10 and 11.
		"both families": {func(w *world) {
			w.tgPeers = `{"config": {"prefix": "198.51.100.0/24"}}, {"config": {"prefix": "2001:db8:f::/48"}}`
		}, "peers 198.51.100.0/24 and 2001:db8:f::/48 are of both address families, a tunnel group has one local address"},
		"two peers of one family": {func(w *world) {
			w.tgPeers = `{"config": {"prefix": "198.51.100.0/24"}}, {"config": {"prefix": "203.0.113.0/24"}}`
		}, ""},
		"overlapping peers": {func(w *world) {
			w.tgPeers = `{"config": {"prefix": "198.51.100.0/24"}}, {"config": {"prefix": "198.51.100.64/26"}}`
		}, "peers 198.51.100.0/24 and 198.51.100.64/26 overlap, a source address has one peer entry"},
		"no prefix":      {func(w *world) { w.tgPeers = `{"config": {"prefix": ":::/64"}}` }, `prefix: :::/64 is none of ipv4-prefix, ipv6-prefix`},
		"a port circuit": {func(w *world) { w.acConfig += `, "l2tp-profile": "lns"` }, ""},
		"unknown l2tp profile": {func(w *world) {
			w.tgConfig = `, "resilience-groups": ["srg-1"], "subscriber-profile": "homes", "l2tp-profile": "nope"`
		}, "nope"},
	})
}

// ADR 0075 point 12: a peer prefix of one instance and group belongs
// to one circuit, so the source of a first SCCRQ finds one tunnel
// group. Two spellings of one prefix are one prefix. The same prefix
// under another group or in another instance is another peer.
func TestAPeerPrefixBelongsToOneCircuit(t *testing.T) {
	second := func(group, instance, prefix string) string {
		return `, {"config": {"id": "tg-2", "resilience-groups": ["` + group + `"], "subscriber-profile": "homes", "l2tp-profile": "lns"},
		  "handover": {"config": {"parent-type": "L2TP", "network-instance": "` + instance + `"}, "peers": {"peer": [{"config": {"prefix": "` + prefix + `"}}]}}}`
	}
	both := `{"config": {"network-instance": "default", "address": "192.0.2.2"}}, {"config": {"network-instance": "wholesale", "address": "192.0.2.3"}}`
	refusals(t, map[string]refusal{
		"same":             {func(w *world) { w.circuits = second("srg-1", "default", "198.51.100.0/24") }, "circuit tg-2: an L2TP tunnel group: peer 198.51.100.0/24 of network-instance default and resilience-group srg-1 is already circuit tg-1's"},
		"another spelling": {func(w *world) { w.circuits = second("srg-1", "default", "198.51.100.7/24") }, "is already circuit tg-1's"},
		"within one":       {func(w *world) { w.tgPeers += `, {"config": {"prefix": "198.51.100.9/24"}}` }, "peers 198.51.100.0/24 and 198.51.100.0/24 overlap"},
		"another group":    {func(w *world) { w.locals2, w.circuits = both, second("srg-2", "default", "198.51.100.0/24") }, ""},
		"another instance": {func(w *world) { w.locals2, w.circuits = both, second("srg-2", "wholesale", "198.51.100.0/24") }, ""},
	})
}

// ADR 0087 point 18: the user plane keys a tunnel group's circuit by
// its table and local address, so two tunnel groups that resolve to
// one local address in one instance are refused, the refusal naming
// both circuits and the address. The address is the group's in the
// handover's instance of the peers' family: two tunnel groups of one
// group, instance and family always meet, and so do two groups
// configured with one address. Another family, another instance or
// another address is another endpoint.
func TestTwoTunnelGroupsAtOneLocalAddressInOneInstanceAreRefused(t *testing.T) {
	second := func(group, instance, prefix string) string {
		return `, {"config": {"id": "tg-2", "resilience-groups": ["` + group + `"], "subscriber-profile": "homes", "l2tp-profile": "lns"},
		  "handover": {"config": {"parent-type": "L2TP", "network-instance": "` + instance + `"}, "peers": {"peer": [{"config": {"prefix": "` + prefix + `"}}]}}}`
	}
	local := func(instance, address string) string {
		return `{"config": {"network-instance": "` + instance + `", "address": "` + address + `"}}`
	}
	refusals(t, map[string]refusal{
		"one group": {func(w *world) { w.circuits = second("srg-1", "default", "203.0.113.0/24") },
			"circuit tg-2: an L2TP tunnel group: its local address 192.0.2.1 in network-instance default is already circuit tg-1's, a user plane holds one tunnel group per local address (ADR 0087 point 18)"},
		"one group, ipv6": {func(w *world) {
			w.tgPeers, w.circuits = `{"config": {"prefix": "2001:db8:e::/48"}}`, second("srg-1", "default", "2001:db8:f::/48")
		}, "its local address 2001:db8::1 in network-instance default is already circuit tg-1's"},
		"two groups with one address": {func(w *world) {
			w.locals2, w.circuits = local("default", "192.0.2.1"), second("srg-2", "default", "203.0.113.0/24")
		}, "its local address 192.0.2.1 in network-instance default is already circuit tg-1's"},
		"the other family": {func(w *world) { w.circuits = second("srg-1", "default", "2001:db8:f::/48") }, ""},
		"another instance": {func(w *world) {
			w.locals += `, ` + local("wholesale", "192.0.2.1")
			w.circuits = second("srg-1", "wholesale", "203.0.113.0/24")
		}, ""},
		"another address": {func(w *world) {
			w.locals2, w.circuits = local("default", "192.0.2.2"), second("srg-2", "default", "203.0.113.0/24")
		}, ""},
	})
}

// ADR 0075 points 4 and 12, ADR 0078 point 3 (L2TP-79, L2TP-80): the
// (Tx) Connect Speed is mandatory in the ICCN and a session whose
// PPPoE tag gave no rate has only the profile's leaves, so a tunnel
// profile a LAC binding names holds both. A profile no binding names
// needs neither.
func TestALacBindingNeedsTheConnectSpeeds(t *testing.T) {
	refusals(t, map[string]refusal{
		"neither":  {func(w *world) { w.tunnelProfile = `, "host-name": "osvbng-lac"` }, "circuit ac-1: lac: tunnel profile tp needs tx-connect-speed and rx-connect-speed"},
		"tx alone": {func(w *world) { w.tunnelProfile = `, "host-name": "osvbng-lac", "tx-connect-speed": 100000000` }, "needs tx-connect-speed and rx-connect-speed"},
		"rx alone": {func(w *world) { w.tunnelProfile = `, "host-name": "osvbng-lac", "rx-connect-speed": 20000000` }, "needs tx-connect-speed and rx-connect-speed"},
		"zero is set": {func(w *world) {
			w.tunnelProfile = `, "host-name": "osvbng-lac", "tx-connect-speed": 0, "rx-connect-speed": 0`
		}, ""},
		"no binding":   {func(w *world) { w.lac, w.tunnelProfile = ``, `, "host-name": "osvbng-lac"` }, ""},
		"an lns's own": {func(w *world) { w.lac, w.tunnelProfile = ``, `, "host-name": "osvbng-lns"` }, ""},
	})
}

// ADR 0075 points 10 and 12: a LAC binding has both tunnel-profile
// and network-instance, tunnel-set being optional, and each candidate
// group of the circuit has a local address in that instance, the
// source of its tunnels (ADR 0069 point 3). Without tunnel-profile the
// circuit is not a LAC, so another lac leaf there is read by nothing
// and is refused.
func TestALacBindingHasBothLeavesAndALocalAddressOfEachGroup(t *testing.T) {
	refusals(t, map[string]refusal{
		"no set":           {func(w *world) { w.lac = `"tunnel-profile": "tp", "network-instance": "default"` }, ""},
		"no instance":      {func(w *world) { w.lac = `"tunnel-profile": "tp", "tunnel-set": "lns-pair"` }, "circuit ac-1: lac needs network-instance with tunnel-profile"},
		"instance alone":   {func(w *world) { w.lac = `"network-instance": "default"` }, "circuit ac-1: lac needs tunnel-profile"},
		"set alone":        {func(w *world) { w.lac = `"tunnel-set": "lns-pair"` }, "lac needs tunnel-profile"},
		"unknown profile":  {func(w *world) { w.lac = `"tunnel-profile": "nope", "network-instance": "default"` }, "nope"},
		"unknown instance": {func(w *world) { w.lac = `"tunnel-profile": "tp", "network-instance": "nope"` }, "nope"},
		"unknown set":      {func(w *world) { w.lac = `"tunnel-profile": "tp", "network-instance": "default", "tunnel-set": "nope"` }, "nope"},
		"none in instance": {func(w *world) { w.lac = `"tunnel-profile": "tp", "network-instance": "wholesale"` }, "circuit ac-1: lac: resilience-group srg-1 has no local address in network-instance wholesale"},
		"ipv6 alone": {func(w *world) {
			w.tgPeers, w.locals = `{"config": {"prefix": "2001:db8:f::/48"}}`, `{"config": {"network-instance": "default", "address": "2001:db8::1"}}`
		}, ""},
		"a second group": {func(w *world) { w.acConfig = strings.Replace(w.acConfig, `["srg-1"]`, `["srg-1", "srg-2"]`, 1) }, "resilience-group srg-2 has no local address in network-instance default"},
		"both groups":    {func(w *world) { w.acConfig = strings.Replace(w.acConfig, `"resilience-groups": ["srg-1"], `, ``, 1) }, "resilience-group srg-2 has no local address"},
		"both groups, held": {func(w *world) {
			w.locals2, w.acConfig = `{"config": {"network-instance": "default", "address": "192.0.2.2"}}`, strings.Replace(w.acConfig, `"resilience-groups": ["srg-1"], `, ``, 1)
		}, ""},
	})
}

// ADR 0077 point 6 (L2TP-192): a renegotiated LCP voids the
// authentication that ran under the old one, so ADOPT of
// authentication without ADOPT of LCP is refused. The other three
// combinations stand, RENEGOTIATE of both being the default.
func TestAdoptOfAuthenticationWithoutAdoptOfLcpIsRefused(t *testing.T) {
	refusals(t, map[string]refusal{
		"authentication alone": {func(w *world) { w.profile += `, "proxy-authentication": "ADOPT"` }, "l2tp profile lns: proxy-authentication ADOPT needs proxy-lcp ADOPT (ADR 0077 point 6)"},
		"over renegotiate":     {func(w *world) { w.profile += `, "proxy-lcp": "RENEGOTIATE", "proxy-authentication": "ADOPT"` }, "needs proxy-lcp ADOPT"},
		"both":                 {func(w *world) { w.profile += `, "proxy-lcp": "ADOPT", "proxy-authentication": "ADOPT"` }, ""},
		"lcp alone":            {func(w *world) { w.profile += `, "proxy-lcp": "ADOPT"` }, ""},
		"no tunnel profile":    {func(w *world) { w.profile = `` }, "tunnel-profile"},
		"unknown value":        {func(w *world) { w.profile += `, "proxy-lcp": "REFUSE"` }, "proxy-lcp"},
	})
}

// The ipv6 container of an l2tp profile is the grouping a pppoe
// profile uses (ADR 0072 point 4) and is held to the same rules by
// this component: the DUID-EN identifier when the family is enabled
// (ADR 0040 point 4), the lifetimes' order (rfc9915 21.6) and the
// router lifetime against the RA interval (rfc4861 6.2.1).
func TestAnL2tpProfilesIpv6HoldsThePppRules(t *testing.T) {
	refusals(t, map[string]refusal{
		"disabled":        {func(w *world) { w.profileIPv6 = `{"enabled": false}` }, ""},
		"enabled":         {func(w *world) { w.profileIPv6 = `{"enabled": true, "server-duid": "osvbng-lns"}` }, ""},
		"no duid":         {func(w *world) { w.profileIPv6 = `{"enabled": true}` }, "l2tp profile lns: ipv6 is enabled without a server-duid"},
		"lifetimes":       {func(w *world) { w.profileIPv6 = `{"preferred-lifetime": 7200, "valid-lifetime": 3600}` }, "l2tp profile lns: preferred-lifetime 7200 exceeds valid-lifetime 3600"},
		"router lifetime": {func(w *world) { w.profileIPv6 = `{"ra-interval": 600, "router-lifetime": 300}` }, "l2tp profile lns: router-lifetime 300"},
	})
}

// design/l2tp.md "The tree": every change in the module is hitless to
// what exists, a tunnel running under the leaves it was opened with.
// A commit that changes a leaf of each list, removes a peer and
// rebinds the circuit needs no acknowledgement, the tunnel group's
// leaves on the handover included, and the classifier says so for
// every path it is asked about.
func TestEveryChangeIsHitless(t *testing.T) {
	ds := start(t)
	if err := commit(t, ds, valid().doc()); err != nil {
		t.Fatal(err)
	}
	w := valid()
	w.tunnelProfile += `, "hello-interval": 30, "dead-time": 0, "control-dscp": 48`
	w.sets = `{"config": {"name": "lns-a", "server-endpoint": "198.51.100.2", "secret": "s3cret"}}, {"config": {"name": "lns-b", "server-endpoint": "198.51.100.3"}}`
	w.profile += `, "proxy-lcp": "ADOPT", "max-mru": 1492`
	w.lac = `"tunnel-profile": "tp", "network-instance": "default"`
	w.tgHandover += `, "setup-rate": 100, "setup-burst": 50`
	w.tgPeers = `{"config": {"prefix": "198.51.100.0/24", "host-name": "lac-1", "secret": "s3cret"}}, {"config": {"prefix": "203.0.113.0/24"}}`
	if err := commit(t, ds, w.doc()); err != nil {
		t.Fatalf("a change of every list needed an acknowledgement: %v", err)
	}
	// The key holds a slash, which a path's text form cannot carry.
	peer := append(config.MustParsePath("/access/circuits/circuit[id=tg-1]/handover/peers"), config.Elem{Name: "peer", Keys: map[string]string{"prefix": "203.0.113.0/24"}})
	if _, err := ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.Delete(peer)
	}); err != nil {
		t.Fatalf("removing a peer: %v", err)
	}
	for _, s := range []string{
		"/subscriber-management/l2tp/tunnel-profiles/tunnel-profile[name=tp]/config/host-name",
		"/subscriber-management/l2tp/tunnel-sets/tunnel-set[name=lns-pair]",
		"/access/circuits/circuit[id=ac-1]/lac/config/tunnel-profile",
		"/access/circuits/circuit[id=tg-1]/handover/config/network-instance",
	} {
		for _, op := range []config.ChangeOp{config.ChangeCreate, config.ChangeUpdate, config.ChangeDelete} {
			if impact, entity := classify(config.Change{Path: config.MustParsePath(s), Op: op}); impact != config.Hitless || entity != "" {
				t.Errorf("%s %s classified %v %q", op, s, impact, entity)
			}
		}
	}
}

// The module's tree is design/l2tp.md "The tree" as the datastore
// takes it. The design prints each list entry's state container and
// the profile's ipv6 container without their leaves and leaves out the
// augments of state beside each config augment; designShape folds the
// printed module the same way after holding every state to its
// config, leaf for leaf. Where the tree here is not the design's
// print, the datastore refused the design's form and the neighbouring
// lists' form is used:
//
//   - a leafref names the config leaf of a list entry, never its key,
//     which is itself a leafref ("leafref to a leafref is not
//     supported"); the subscriber's tunnel names the tunnel's
//     state/id for the same reason;
//   - addresses and prefixes are unions of the osvbng-types pair, a
//     port is a uint16, a DSCP the module's own typedef and a time
//     vt:timestamp: no product module imports the IETF type modules;
//   - the LAC binding is a container with config and state on the
//     circuit, and the peers a list with config and state on the
//     handover: "config holds leaves only" (YM-11);
//   - the access line attributes are a list in a wrapper with its key
//     in state (YM-10, YM-11);
//   - the LOCAL user sits under the aaa container.
//
// One more is no refusal: the nine counters after inject-failures are
// the LNS's (vbng #561), the PPP engine's own, which are the same for
// every frontend and counted by leaf name, and the installs. The
// design's print predates the frontend that counts them. The six
// after dhcpv6-declines are the PPP relay's (ADR 0106), and so are the
// mode and the relay leaves of a profile's ipv6 container.
func TestTheModulePrintsTheDesignsTree(t *testing.T) {
	mods := config.BaseModules()
	for _, r := range registrations() {
		mods = append(mods, r.Modules...)
	}
	var sources []yangtree.Source
	for _, m := range mods {
		sources = append(sources, yangtree.Source{Name: m.Name, Text: m.YANG})
	}
	var printed bytes.Buffer
	if err := yangtree.Render(&printed, sources, []string{"osvbng-l2tp"}); err != nil {
		t.Fatal(err)
	}
	got, problems := designShape(printed.String())
	for _, p := range problems {
		t.Error(p)
	}
	want, _ := designShape(designTree)
	for i := 0; i < len(got) || i < len(want); i++ {
		var g, w string
		if i < len(got) {
			g = got[i]
		}
		if i < len(want) {
			w = want[i]
		}
		if g != w {
			t.Fatalf("line %d of the folded tree:\n got %q\nwant %q", i+1, g, w)
		}
	}
}

// node is one line of a printed tree: how deep its marker sits and
// what follows the marker, with the column padding collapsed.
type node struct {
	depth int
	text  string
}

// designShape folds a printed module into the shape the design prints
// and reports every state container, and every augment of a state,
// that does not mirror its config.
func designShape(printed string) (lines []string, problems []string) {
	var nodes []node
	for _, l := range strings.Split(printed, "\n") {
		switch i := strings.Index(l, "+--"); {
		case strings.TrimSpace(l) == "":
		case i < 0:
			nodes = append(nodes, node{0, strings.TrimSpace(l)})
		default:
			nodes = append(nodes, node{i, strings.Join(strings.Fields(l[i+3:]), " ")})
		}
	}
	// below is the run of nodes under nodes[i].
	below := func(i int) []node {
		j := i + 1
		for j < len(nodes) && nodes[j].depth > nodes[i].depth {
			j++
		}
		return nodes[i+1 : j]
	}
	mirrors := func(config, state []node) bool {
		if len(config) != len(state) {
			return false
		}
		for i := range config {
			if config[i].depth != state[i].depth || strings.Replace(config[i].text, "rw ", "ro ", 1) != state[i].text {
				return false
			}
		}
		return true
	}
	configOf := map[string]int{} // an augment of a config container, by its target
	for i, n := range nodes {
		if n.depth == 0 && strings.HasSuffix(n.text, ":config:") {
			configOf[strings.TrimSuffix(n.text, ":config:")] = i
		}
	}
	var out []node
	for i := 0; i < len(nodes); i++ {
		n := nodes[i]
		kids := below(i)
		switch {
		case n.depth == 0 && strings.HasSuffix(n.text, ":state:"):
			c, twin := configOf[strings.TrimSuffix(n.text, ":state:")]
			if !twin {
				break
			}
			if !mirrors(below(c), kids) {
				problems = append(problems, n.text+" does not mirror its config augment")
			}
			i += len(kids)
			continue
		case n.text == "rw ipv6":
			i += len(kids)
		case n.text == "ro state" && len(out) > 0:
			// The config container is the sibling printed just above.
			c := i - 1
			for c >= 0 && nodes[c].depth > n.depth {
				c--
			}
			if c < 0 || nodes[c].depth != n.depth || nodes[c].text != "rw config" {
				break
			}
			if !mirrors(below(c), kids) {
				owner := c
				for owner > 0 && nodes[owner].depth >= n.depth {
					owner--
				}
				problems = append(problems, "the state of "+nodes[owner].text+" does not mirror its config")
			}
			i += len(kids)
		}
		out = append(out, n)
	}
	for _, n := range out {
		lines = append(lines, strings.Repeat(" ", n.depth)+n.text)
	}
	return lines, problems
}

// designTree is the printed tree of design/l2tp.md "The tree", with
// the differences TestTheModulePrintsTheDesignsTree lists.
const designTree = `
module: osvbng-l2tp

  augment /osvbng-sm:subscriber-management:
    +--rw l2tp
       +--ro statistics
       |  +--ro state
       |     +--ro counters
       |        +--ro tunnels-opened?              uint64
       |        +--ro tunnels-accepted?            uint64
       |        +--ro tunnels-refused?             uint64
       |        +--ro tunnels-cleared?             uint64
       |        +--ro tunnels-restored?            uint64
       |        +--ro tunnels-resynchronised?      uint64
       |        +--ro calls-opened?                uint64
       |        +--ro calls-accepted?              uint64
       |        +--ro calls-refused?               uint64
       |        +--ro calls-cleared?               uint64
       |        +--ro retransmissions?             uint64
       |        +--ro retransmissions-exhausted?   uint64
       |        +--ro duplicates-received?         uint64
       |        +--ro out-of-order-received?       uint64
       |        +--ro hellos-sent?                 uint64
       |        +--ro hellos-received?             uint64
       |        +--ro authentication-failures?     uint64
       |        +--ro handoffs-failed?             uint64
       |        +--ro peers-marked-dead?           uint64
       |        +--ro inject-failures?             uint64
       |        +--ro sessions-installed?          uint64
       |        +--ro sessions-rebuilt?            uint64
       |        +--ro install-failures?            uint64
       |        +--ro request-truncated?           uint64
       |        +--ro protocol-rejects?            uint64
       |        +--ro terminate-requests-received? uint64
       |        +--ro ipcp-rejected-by-peer?       uint64
       |        +--ro ipv6cp-rejected-by-peer?     uint64
       |        +--ro ipv6cp-opened?               uint64
       |        +--ro dhcpv6-advertises?           uint64
       |        +--ro dhcpv6-replies?              uint64
       |        +--ro ncp-finished?                uint64
       |        +--ro dhcpv6-releases?             uint64
       |        +--ro dhcpv6-declines?             uint64
       |        +--ro dhcpv6-relay-forwards?       uint64
       |        +--ro dhcpv6-forward-failures?     uint64
       |        +--ro dhcpv6-relayed-advertises?   uint64
       |        +--ro dhcpv6-relayed-replies?      uint64
       |        +--ro dhcpv6-proxy-answered-locally? uint64
       |        +--ro dhcpv6-proxy-retired?        uint64
       +--ro drops
       |  +--ro drop* [reason]
       |     +--ro reason   -> ../state/reason
       |     +--ro state
       |        +--ro reason?   string
       |        +--ro count?    uint64
       +--rw tunnel-profiles
       |  +--rw tunnel-profile* [name]
       |     +--rw name     -> ../config/name
       |     +--rw config
       |     |  +--rw name?                                vt:name
       |     |  +--rw description?                         string
       |     |  +--rw host-name                            string
       |     |  +--rw hello-interval?                      uint32
       |     |  +--rw retransmission-interval?             uint32
       |     |  +--rw retransmission-cap?                  uint32
       |     |  +--rw max-retransmissions?                 uint32
       |     |  +--rw max-retransmissions-not-established? uint32
       |     |  +--rw receive-window?                      uint16
       |     |  +--rw session-limit?                       uint32
       |     |  +--rw tunnel-limit?                        uint32
       |     |  +--rw idle-timeout?                        uint32
       |     |  +--rw dead-time?                           uint32
       |     |  +--rw data-checksum?                       boolean
       |     |  +--rw df-bit?                              boolean
       |     |  +--rw avp-hiding?                          enumeration
       |     |  +--rw control-dscp?                        dscp
       |     |  +--rw session-dscp?                        dscp
       |     |  +--rw dscp-unsupported?                    enumeration
       |     |  +--rw control-rate?                        uint32
       |     |  +--rw control-burst?                       uint32
       |     |  +--rw calling-number-format?               string
       |     |  +--rw called-number-format?                string
       |     |  +--rw sub-address-format?                  string
       |     |  +--rw tx-connect-speed?                    uint64
       |     |  +--rw rx-connect-speed?                    uint64
       |     |  +--rw access-line-avps*                    enumeration
       |     |  +--rw send-proxy-lcp?                      boolean
       |     |  +--rw send-proxy-authentication?           boolean
       |     |  +--rw proxy-authentication-cleartext?      boolean
       |     |  +--rw send-lcp-options?                    boolean
       |     +--ro state
       +--rw tunnel-sets
       |  +--rw tunnel-set* [name]
       |     +--rw name     -> ../config/name
       |     +--rw config
       |     |  +--rw name?          vt:name
       |     |  +--rw description?   string
       |     +--ro state
       |     +--rw tunnels
       |        +--rw tunnel* [name]
       |           +--rw name     -> ../config/name
       |           +--rw config
       |           |  +--rw name?               vt:name
       |           |  +--rw server-endpoint     union
       |           |  +--rw preference?         uint32
       |           |  +--rw secret?             string
       |           |  +--rw server-name?        string
       |           |  +--rw client-name?        string
       |           |  +--rw assignment-id?      string
       |           |  +--rw private-group-id?   string
       |           +--ro state
       +--rw profiles
       |  +--rw profile* [name]
       |     +--rw name     -> ../config/name
       |     +--rw config
       |     |  +--rw name?                   vt:name
       |     |  +--rw description?            string
       |     |  +--rw tunnel-profile          -> /osvbng-sm:subscriber-management/osvbng-l2tp:l2tp/osvbng-l2tp:tunnel-profiles/osvbng-l2tp:tunnel-profile/osvbng-l2tp:config/osvbng-l2tp:name
       |     |  +--rw max-mru?                uint16
       |     |  +--rw proxy-lcp?              enumeration
       |     |  +--rw proxy-authentication?   enumeration
       |     |  +--rw authentication?         identityref
       |     |  +--rw echo-interval?          uint32
       |     |  +--rw echo-misses?            uint32
       |     |  +--rw restart-timer?          uint32
       |     |  +--rw max-configure?          uint32
       |     |  +--rw max-terminate?          uint32
       |     |  +--rw max-failure?            uint32
       |     +--ro state
       |     +--rw ipv6
       +--ro tunnels
       |  +--ro tunnel* [id]
       |     +--ro id       -> ../state/id
       |     +--ro state
       |     |  +--ro id?                     string
       |     |  +--ro role?                   enumeration
       |     |  +--ro network-instance?       vt:name
       |     |  +--ro resilience-group?       vt:name
       |     |  +--ro circuit?                vt:name
       |     |  +--ro tunnel-profile?         vt:name
       |     |  +--ro local-address?          union
       |     |  +--ro peer-address?           union
       |     |  +--ro peer-port?              uint16
       |     |  +--ro local-tunnel-id?        uint16
       |     |  +--ro peer-tunnel-id?         uint16
       |     |  +--ro assignment-id?          string
       |     |  +--ro local-host-name?        string
       |     |  +--ro peer-host-name?         string
       |     |  +--ro peer-vendor-name?       string
       |     |  +--ro peer-receive-window?    uint16
       |     |  +--ro authenticated?          boolean
       |     |  +--ro state?                  enumeration
       |     |  +--ro established-at?         vt:timestamp
       |     |  +--ro sessions?               uint32
       |     |  +--ro control-dscp-agreed?    boolean
       |     |  +--ro resynchronised?         boolean
       |     |  +--ro counters
       |     |     +--ro control-sent?          uint64
       |     |     +--ro control-received?      uint64
       |     |     +--ro retransmissions?       uint64
       |     |     +--ro duplicates?            uint64
       |     |     +--ro out-of-order?          uint64
       |     |     +--ro hellos-sent?           uint64
       |     |     +--ro hellos-received?       uint64
       |     +---x clear
       |        +--ro output
       |           +--ro sessions-ended?   uint32
       +--ro dead-peers
          +--ro dead-peer* [network-instance address]
             +--ro network-instance   -> ../state/network-instance
             +--ro address            -> ../state/address
             +--ro state
                +--ro network-instance?   vt:name
                +--ro address?            union
                +--ro reason?             enumeration
                +--ro seconds-left?       uint32

  augment /osvbng-access:access/osvbng-access:circuits/osvbng-access:circuit/osvbng-access:config:
    +--rw l2tp-profile?   -> /osvbng-sm:subscriber-management/osvbng-l2tp:l2tp/osvbng-l2tp:profiles/osvbng-l2tp:profile/osvbng-l2tp:config/osvbng-l2tp:name
  augment /osvbng-access:access/osvbng-access:circuits/osvbng-access:circuit:
    +--rw lac
       +--rw config
       |  +--rw tunnel-profile?     -> /osvbng-sm:subscriber-management/osvbng-l2tp:l2tp/osvbng-l2tp:tunnel-profiles/osvbng-l2tp:tunnel-profile/osvbng-l2tp:config/osvbng-l2tp:name
       |  +--rw network-instance?   -> /osvbng-ni:network-instances/osvbng-ni:network-instance/osvbng-ni:config/osvbng-ni:name
       |  +--rw tunnel-set?         -> /osvbng-sm:subscriber-management/osvbng-l2tp:l2tp/osvbng-l2tp:tunnel-sets/osvbng-l2tp:tunnel-set/osvbng-l2tp:config/osvbng-l2tp:name
       +--ro state
  augment /osvbng-access:access/osvbng-access:circuits/osvbng-access:circuit/osvbng-access:handover/osvbng-access:config:
    +--rw network-instance?   -> /osvbng-ni:network-instances/osvbng-ni:network-instance/osvbng-ni:config/osvbng-ni:name
    +--rw setup-rate?         uint32
    +--rw setup-burst?        uint32
  augment /osvbng-access:access/osvbng-access:circuits/osvbng-access:circuit/osvbng-access:handover:
    +--rw peers
       +--rw peer* [prefix]
          +--rw prefix   -> ../config/prefix
          +--rw config
          |  +--rw prefix?      union
          |  +--rw host-name?   string
          |  +--rw secret?      string
          +--ro state
  augment /osvbng-sm:subscriber-management/osvbng-aaa:aaa/osvbng-aaa:users/osvbng-aaa:user/osvbng-aaa:config:
    +--rw tunnel-set?   -> /osvbng-sm:subscriber-management/osvbng-l2tp:l2tp/osvbng-l2tp:tunnel-sets/osvbng-l2tp:tunnel-set/osvbng-l2tp:config/osvbng-l2tp:name
  augment /osvbng-sm:subscriber-management/osvbng-sm:subscribers/osvbng-sm:subscriber/osvbng-sm:state:
    +--ro l2tp
       +--ro role?                     enumeration
       +--ro tunnel?                   -> /osvbng-sm:subscriber-management/osvbng-l2tp:l2tp/osvbng-l2tp:tunnels/osvbng-l2tp:tunnel/osvbng-l2tp:state/osvbng-l2tp:id
       +--ro local-session-id?         uint16
       +--ro peer-session-id?          uint16
       +--ro call-serial-number?       uint32
       +--ro calling-number?           string
       +--ro called-number?            string
       +--ro sub-address?              string
       +--ro tx-connect-speed?         uint64
       +--ro rx-connect-speed?         uint64
       +--ro sequencing?               boolean
       +--ro session-dscp-agreed?      boolean
       +--ro proxy-lcp?                enumeration
       +--ro proxy-authentication?     enumeration
       +--ro peer-lcp-options?         string
       +--ro disconnect-cause-code?    uint16
       +--ro disconnect-cause-text?    string
       +--ro private-group-id?         string
       +--ro access-line
          +--ro agent-circuit-id?   string
          +--ro agent-remote-id?    string
          +--ro attributes
             +--ro attribute* [type]
                +--ro type    -> ../state/type
                +--ro state
                   +--ro type?    uint16
                   +--ro value?   string
`
