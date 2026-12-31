// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"context"
	"log/slog"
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
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

// noPlacer satisfies the access and network-instances reconcilers,
// loaded here for their modules and never driven.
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

// The product's modules beside this one, ipoe included: the test of
// rule 9 question 1 is one circuit carrying both protocols.
func start(t *testing.T) *config.Datastore { return startComponent(t).Datastore() }

func startComponent(t *testing.T) *config.Component {
	t.Helper()
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(noPlacer{}), access.Registration(noPlacer{}),
		routing.Registration(noPlacer{}), pipeline.Registration(), ipam.Registration(), aaa.Registration(), ipoe.Registration(), ppp.Registration(), Registration())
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
		t.Fatal(err)
	}
	_, err = ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.MergeJSON(config.Path{}, v, false)
	})
	return err
}

const (
	ups = `"user-planes": {"user-plane": [{"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}]}}]}`
	// One circuit, both protocols, one subscriber profile: who admits
	// and what they get is shared, only the delivery profiles differ.
	circuit = `"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-0", "virtual-mac": "02:00:5e:00:01:00", "active-member": "up1"}, "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}]}}]}, "circuits": {"circuit": [{"config": {"id": "ac-1", "punt-protocol": ["DHCPV4", "PPPOE_DISCOVERY", "PPPOE_SESSION"], "subscriber-profile": "homes", "ipoe-profile": "dhcp-std", "pppoe-profile": "ppp-std"}, "handover": {"config": {"parent-type": "PORT", "port": "access0"}}}]}}`
	backing = `"service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
	  "ipv4-pools": {"ipv4-pool": [{"config": {"name": "homes", "prefix": "10.0.0.0/24", "dns-server": ["10.0.0.53"]}}]},
	  "aaa": {"policies": {"policy": [{"config": {"name": "mac", "authentication-provider": "ACCEPT_ALL", "username-format": "$mac-address$"}}]}},
	  "subscriber-profiles": {"subscriber-profile": [{"config": {"name": "homes", "aaa-policy": "mac", "service-profile": "basic", "ipv4-pool": ["homes"]}}]},
	  "ipoe": {"profiles": {"profile": [{"config": {"name": "dhcp-std", "mode": "SERVER"}, "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET"}}}]}}`
)

// profile is a pppoe profile with the one mandatory leaf set; extra
// is appended inside its config.
func profile(extra string) string {
	return `{"subscriber-management": {` + backing + `, "pppoe": {"profiles": {"profile": [{"config": {"name": "ppp-std", "ac-name": "vbng-lab"` + extra + `}}]}}}}`
}

// A circuit reaches its pppoe profile by reference beside its ipoe
// profile, over one subscriber profile for both: a name nothing
// defines is a configuration error at commit, never a default (ADR
// 0030, YM-18, YM-19), and a PPPoE host on the circuit shares the
// policy, service profile and pool with a DHCPv4 client (rule 9
// question 1: the second protocol repeats nothing). Both bindings ride
// the circuit, so they are placed on every member of a group with it
// (rule 10). A profile change reaches new admissions only and is
// hitless.
func TestOneCircuitCarriesBothProtocolsOverOneSubscriberProfile(t *testing.T) {
	ds := start(t)
	if err := commit(t, ds, `{"subscriber-management": {`+backing+`}}`); err != nil {
		t.Fatal(err)
	}
	if err := commit(t, ds, `{`+ups+`, `+circuit+`}`); err == nil || !strings.Contains(err.Error(), "ppp-std") {
		t.Fatalf("circuit bound to an undefined pppoe profile accepted: %v", err)
	}
	if err := commit(t, ds, profile("")); err != nil {
		t.Fatal(err)
	}
	if err := commit(t, ds, `{`+ups+`, `+circuit+`}`); err != nil {
		t.Fatalf("resolved bindings refused: %v", err)
	}
	if err := commit(t, ds, profile(`, "description": "lab", "echo-interval": 0, "authentication": "NONE"`)); err != nil {
		t.Fatalf("pppoe profile change not hitless: %v", err)
	}
}

// rfc2516 App A: the AC-Name is the operator's and the product never
// picks one (Brandon, 2026-10-18), so a profile without it is refused
// at commit rather than answering PADIs with an invented name.
func TestAcNameIsMandatory(t *testing.T) {
	err := commit(t, start(t), `{"subscriber-management": {`+backing+`, "pppoe": {"profiles": {"profile": [{"config": {"name": "ppp-std"}}]}}}}`)
	if err == nil || !strings.Contains(err.Error(), "ac-name") {
		t.Fatalf("profile without ac-name accepted: %v", err)
	}
}

// rfc2516 sec 9: the service-names list is the ACCEPT_LISTED policy's
// (an empty list being the section's second policy); under ACCEPT_ANY
// nothing reads it, so a list there is told at commit.
func TestServiceNamesAreReadUnderAcceptListedOnly(t *testing.T) {
	cases := []struct{ extra, want string }{
		{``, ""},
		{`, "service-name-policy": "ACCEPT_LISTED"`, ""},
		{`, "service-name-policy": "ACCEPT_LISTED", "service-names": ["internet", "voip"]`, ""},
		{`, "service-names": ["internet"]`, "read under ACCEPT_LISTED only"},
		{`, "service-name-policy": "ACCEPT_ANY", "service-names": ["internet"]`, "read under ACCEPT_LISTED only"},
	}
	for _, c := range cases {
		err := commit(t, start(t), profile(c.extra))
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", c.extra, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: want %q, got %v", c.extra, c.want, err)
		}
	}
}

// Every default is the spec's or the note's value (rfc1661 4.6 for the
// four automaton leaves, rfc2516 sec 9 for the policy, rfc1334 sec 2
// for CHAP first, rfc2516 sec 7 for 1492, v0's and bngblaster's 30 s
// and 3 misses for the echo) and a profile that chooses nothing gets
// them; the ranges refuse what the specs forbid (a zero Restart timer
// or counter, a payload below the rfc2516 constraint or above 9000).
func TestProfileDefaultsAndRangesAreTheSpecs(t *testing.T) {
	ds := start(t)
	if err := commit(t, ds, profile("")); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Profile []struct {
			Config struct {
				ServiceNamePolicy string `json:"service-name-policy"`
				Authentication    string `json:"authentication"`
				MaxPayload        uint16 `json:"max-payload"`
				EchoInterval      uint32 `json:"echo-interval"`
				EchoMisses        uint32 `json:"echo-misses"`
				RestartTimer      uint32 `json:"restart-timer"`
				MaxConfigure      uint32 `json:"max-configure"`
				MaxTerminate      uint32 `json:"max-terminate"`
				MaxFailure        uint32 `json:"max-failure"`
			} `json:"config"`
		} `json:"profile"`
	}
	tree, _ := ds.Running()
	if err := tree.Decode(profilesPath, &got); err != nil {
		t.Fatal(err)
	}
	c := got.Profile[0].Config
	if c.ServiceNamePolicy != "ACCEPT_ANY" || c.Authentication != "CHAP_THEN_PAP" || c.MaxPayload != 1492 ||
		c.EchoInterval != 30 || c.EchoMisses != 3 ||
		c.RestartTimer != 3 || c.MaxConfigure != 10 || c.MaxTerminate != 2 || c.MaxFailure != 5 {
		t.Fatalf("defaults: %+v", c)
	}
	for _, extra := range []string{
		`, "max-payload": 1491`, `, "max-payload": 9001`,
		`, "echo-misses": 0`, `, "restart-timer": 0`, `, "max-configure": 0`, `, "max-terminate": 0`, `, "max-failure": 0`,
		`, "authentication": "MSCHAP"`,
	} {
		if err := commit(t, start(t), profile(extra)); err == nil {
			t.Errorf("%s: accepted", extra)
		}
	}
	for _, extra := range []string{`, "max-payload": 1500`, `, "max-payload": 9000`, `, "echo-interval": 0`} {
		if err := commit(t, start(t), profile(extra)); err != nil {
			t.Errorf("%s: refused: %v", extra, err)
		}
	}
}

// rfc4638 5.1 caps the MRU at the lesser of the tag and the interface
// MTU minus 8; the frontend caps at the lesser of the tag and
// max-payload, so the commit refuses a max-payload whose PPPoE frame a
// port of one of its circuits cannot carry, from either side: the
// profile raised over the port, the port lowered under the profile, on
// any user-plane holding the port. The refusal names the profile, the
// circuit, the port and the user-plane. An unset mtu is 1500 (ADR 0052
// point 4), which the default 1492 fills exactly; a circuit with no
// pppoe binding is not read.
func TestMaxPayloadFitsThePortMtuOfEveryCircuit(t *testing.T) {
	port := func(up, mtu string) string {
		if mtu != "" {
			mtu = `, "mtu": ` + mtu
		}
		return `{"config": {"name": "` + up + `"}, "ports": {"port": [{"config": {"name": "access0"` + mtu + `}}]}}`
	}
	planes := func(mtu1, mtu2 string) string {
		return `"user-planes": {"user-plane": [` + port("up1", mtu1) + `, ` + port("up2", mtu2) + `]}`
	}
	// The second user plane's port is in a group of its own (ADR 0149),
	// so the two need not agree on the port's MTU as members of one
	// group must.
	circuit := strings.Replace(circuit, `"resilience-groups": {"resilience-group": [`,
		`"resilience-groups": {"resilience-group": [{"config": {"name": "srg-9", "virtual-mac": "02:00:5e:00:01:09", "active-member": "up2"}, "members": {"member": [{"config": {"user-plane": "up2", "logical-port": ["access0"]}}]}}, `, 1)
	setup := func(t *testing.T, maxPayload, mtu1, mtu2 string) (*config.Datastore, error) {
		ds := start(t)
		if err := commit(t, ds, profile(`, "max-payload": `+maxPayload)); err != nil {
			t.Fatal(err)
		}
		return ds, commit(t, ds, `{`+planes(mtu1, mtu2)+`, `+circuit+`}`)
	}
	refused := func(err error, want string) bool {
		return err != nil && strings.Contains(err.Error(), want)
	}

	cases := []struct{ maxPayload, mtu1, mtu2, want string }{
		{"1492", "", "", ""}, // 1492 plus 8 is the unset 1500
		{"1493", "", "", `pppoe profile ppp-std: max-payload 1493 needs an mtu of at least 1501 on port "access0", which circuit ac-1 rides on user-plane "up1" at mtu 1500`},
		{"1500", "1508", "1508", ""},
		{"1501", "1508", "1508", "max-payload 1501 needs an mtu of at least 1509"},
		{"9000", "9008", "9008", ""},
		{"9000", "9216", "9007", `on user-plane "up2" at mtu 9007`},
	}
	for _, c := range cases {
		_, err := setup(t, c.maxPayload, c.mtu1, c.mtu2)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("max-payload %s over %q/%q: refused: %v", c.maxPayload, c.mtu1, c.mtu2, err)
		case c.want != "" && !refused(err, c.want):
			t.Errorf("max-payload %s over %q/%q: want %q, got %v", c.maxPayload, c.mtu1, c.mtu2, c.want, err)
		}
	}

	// The profile raised over a port that carried it.
	ds, err := setup(t, "1500", "1508", "1508")
	if err != nil {
		t.Fatal(err)
	}
	if err := commit(t, ds, profile(`, "max-payload": 1501`)); !refused(err, "max-payload 1501 needs an mtu of at least 1509") {
		t.Fatalf("profile raised over the port: %v", err)
	}
	// The port lowered under the profile, on one user-plane only.
	if err := commit(t, ds, `{`+planes("1508", "1507")+`}`); !refused(err, `circuit ac-1 rides on user-plane "up2" at mtu 1507`) {
		t.Fatalf("port lowered under the profile: %v", err)
	}
	// Neither refusal changed the running tree.
	tree, _ := ds.Running()
	mtus, err := userplanes.MTUs(tree)
	if err != nil || mtus["access0"]["up2"] != 1508 {
		t.Fatalf("running mtus after the refusals: %v %v", mtus, err)
	}
	var got profilesConfig
	if err := tree.Decode(profilesPath, &got); err != nil || got.Profile[0].Config.MaxPayload != 1500 {
		t.Fatalf("running max-payload after the refusals: %+v %v", got, err)
	}

	// A circuit without a pppoe binding is not held to any profile.
	ds = start(t)
	if err := commit(t, ds, profile(`, "max-payload": 9000`)); err != nil {
		t.Fatal(err)
	}
	ipoeOnly := strings.Replace(circuit, `, "pppoe-profile": "ppp-std"`, ``, 1)
	if err := commit(t, ds, `{`+planes("1400", "1400")+`, `+ipoeOnly+`}`); err != nil {
		t.Fatalf("circuit without a pppoe profile held to one: %v", err)
	}
}

// design/vxlan.md "The tree": a VXLAN terminator's mtu is the IP MTU of
// the circuits inside it, as a port's mtu is of the circuits on it, so
// a PPPoE circuit inside one is held to it on every member of the
// terminator's group, whatever the ports' MTUs.
func TestMaxPayloadFitsTheMtuOfATerminatorsCircuits(t *testing.T) {
	world := func(mtu string) string {
		return `{"user-planes": {"user-plane": [{"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0", "mtu": 9000}}]}},
		    {"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access0", "mtu": 9000}}]}}]},
		  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"}}]},
		  "access": {
		    "vxlan-terminators": {"vxlan-terminator": [{"config": {"name": "vx1", "vni": 100, "resilience-group": "g", "local-address": "192.0.2.1", "remote-address": "203.0.113.9", "mtu": ` + mtu + `}}]},
		    "circuits": {"circuit": [{"config": {"id": "ac-vx", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "subscriber-profile": "homes", "pppoe-profile": "ppp-std"},
		      "handover": {"config": {"parent-type": "VXLAN_TERMINATOR", "vxlan-terminator": "vx1"}}}]},
		    "resilience-groups": {"resilience-group": [{"config": {"name": "g", "virtual-mac": "02:00:5e:00:01:01", "active-member": "up1"},
		      "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["vx1"]}}, {"config": {"user-plane": "up2", "logical-port": ["vx1"]}}]},
		      "local-addresses": {"local-address": [{"config": {"network-instance": "default", "address": "192.0.2.1"}}]}}]}}}`
	}
	ds := start(t)
	if err := commit(t, ds, profile("")); err != nil {
		t.Fatal(err)
	}
	err := commit(t, ds, world("1450"))
	if err == nil || !strings.Contains(err.Error(), `max-payload 1492 needs an mtu of at least 1500 on port "vx1", which circuit ac-vx rides on user-plane "up1" at mtu 1450`) {
		t.Fatalf("a terminator below the profile: %v", err)
	}
	if err := commit(t, ds, world("1500")); err != nil {
		t.Fatalf("a terminator that carries the profile: %v", err)
	}
}
