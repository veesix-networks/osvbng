// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/nat"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

// nilNatJournal is the nat module's key store journal here: the module
// is loaded for its schema (a service profile naming a pool) and never
// restored.
type nilNatJournal struct{}

func (nilNatJournal) Append(*journalv1.Record) (uint64, error) { return 1, nil }
func (nilNatJournal) ReplayAfter(journalv1.Kind, string, int, func(*journalv1.Record) error) error {
	return nil
}
func (nilNatJournal) SetMeta(string, []byte) error                               { return nil }
func (nilNatJournal) GetMeta(string) ([]byte, bool, error)                       { return nil, false, nil }
func (nilNatJournal) Delete(journalv1.Kind, string) (uint64, error)              { return 1, nil }
func (nilNatJournal) Replay(journalv1.Kind, func(*journalv1.Record) error) error { return nil }

// noPlacer satisfies the access, network-instances and nat reconcilers,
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

func start(t *testing.T) *config.Datastore { return startComponent(t).Datastore() }

// startComponent is the config component over this module and the
// ones its documents name; the state tests read the assembly through
// it.
func startComponent(t *testing.T) *config.Component {
	t.Helper()
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(noPlacer{}), access.Registration(noPlacer{}),
		routing.Registration(noPlacer{}), pipeline.Registration(), ipam.Registration(), aaa.Registration(), Registration(),
		nat.Registration(noPlacer{}, nat.NewKeys(nilNatJournal{}), nat.NewRecorder(slog.Default()), nil, nil))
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
	// The circuit binds a subscriber profile (who admits, what they get,
	// shared by every protocol) and a DHCPv4 delivery profile.
	circuit = `"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-0", "virtual-mac": "02:00:5e:00:01:00", "active-member": "up1"}, "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}]}}]}, "circuits": {"circuit": [{"config": {"id": "ac-1", "punt-protocol": ["DHCPV4"], "subscriber-profile": "homes", "ipoe-profile": "dhcp-std"}, "handover": {"config": {"parent-type": "PORT", "port": "access0"}}}]}}`
	backing = `"service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
	  "ipv4-pools": {"ipv4-pool": [{"config": {"name": "homes", "prefix": "10.0.0.0/24", "dns-server": ["10.0.0.53"]}}]},
	  "aaa": {"policies": {"policy": [{"config": {"name": "mac", "authentication-provider": "ACCEPT_ALL", "username-format": "$mac-address$"}}]}}`
)

func subscriberProfile(policy string) string {
	return `"subscriber-profiles": {"subscriber-profile": [{"config": {"name": "homes", "aaa-policy": "` + policy + `", "service-profile": "basic", "ipv4-pool": ["homes"]}}]}`
}

func profile(extra string) string {
	return `{"subscriber-management": {` + backing + `, "ipoe": {"profiles": {"profile": [{"config": {"name": "dhcp-std", "mode": "SERVER"}, "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET"` + extra + `}}}]}}}}`
}

// A circuit reaches its subscriber profile and its DHCPv4 profile by
// reference, and the subscriber profile reaches its policy, service
// profile and pool the same way: a name nothing defines is a
// configuration error at commit, never a default (ADR 0030, YM-18,
// YM-19). The DHCPv4 profile holds delivery only; the subscriber
// profile is what a PPPoE session on the same circuit shares. Both
// bindings ride the circuit, so they are placed on every member of a
// group with it (rule 10).
func TestCircuitProfileReferenceMustResolve(t *testing.T) {
	ds := start(t)
	if err := commit(t, ds, `{`+ups+`, `+circuit+`}`); err == nil || !strings.Contains(err.Error(), "homes") {
		t.Fatalf("circuit bound to an undefined subscriber profile accepted: %v", err)
	}
	if err := commit(t, ds, `{"subscriber-management": {`+backing+`, `+subscriberProfile("radius")+`}}`); err == nil || !strings.Contains(err.Error(), "radius") {
		t.Fatalf("subscriber profile naming an undefined policy accepted: %v", err)
	}
	if err := commit(t, ds, `{"subscriber-management": {`+backing+`, `+subscriberProfile("mac")+`}}`); err != nil {
		t.Fatal(err)
	}
	if err := commit(t, ds, `{`+ups+`, `+circuit+`}`); err == nil || !strings.Contains(err.Error(), "dhcp-std") {
		t.Fatalf("circuit bound to an undefined dhcpv4 profile accepted: %v", err)
	}
	if err := commit(t, ds, profile("")); err != nil {
		t.Fatal(err)
	}
	if err := commit(t, ds, `{`+ups+`, `+circuit+`}`); err != nil {
		t.Fatalf("resolved bindings refused: %v", err)
	}
	// The profiles are in use; a change to either is hitless (captured
	// at admission), with no acknowledgement.
	if err := commit(t, ds, profile(`, "lease-time": 7200, "domain-name": "example.net"`)); err != nil {
		t.Fatalf("dhcpv4 profile change not hitless: %v", err)
	}
	if err := commit(t, ds, `{"subscriber-management": {"subscriber-profiles": {"subscriber-profile": [{"config": {"name": "homes", "description": "homes"}}]}}}`); err != nil {
		t.Fatalf("subscriber profile change not hitless: %v", err)
	}
}

// rfc2131 4.4.5: T1 before T2 before the lease's end; unset timers
// take the section's fractions and always comply.
func TestDhcpv4TimersAreOrdered(t *testing.T) {
	cases := []struct{ extra, want string }{
		{``, ""},
		{`, "renewal-time": 1800, "rebinding-time": 3150`, ""},
		{`, "renewal-time": 3600`, "renewal-time 3600 is not earlier than lease-time 3600"},
		{`, "lease-time": 600, "rebinding-time": 600`, "rebinding-time 600 is not earlier than lease-time 600"},
		{`, "renewal-time": 3000, "rebinding-time": 2000`, "renewal-time 3000 is not earlier than rebinding-time 2000"},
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

// A profile without a family container names no servers for it.
func TestServersOfAnAbsentFamily(t *testing.T) {
	p := &profileEntry{}
	if p.servers4() != nil || p.servers6() != nil {
		t.Fatalf("servers %v %v", p.servers4(), p.servers6())
	}
}

// design/vxlan.md, VXL-9: a circuit inside a VXLAN terminator is an
// ordinary circuit of the terminator, whose name is the port the relay
// formats read, as a port's circuit reads its port.
func TestTheParentOfACircuitInsideATerminatorIsTheTerminator(t *testing.T) {
	var h handoverView
	h.Config.Port = "access0"
	if h.parent() != "access0" {
		t.Fatalf("a port's circuit: %q", h.parent())
	}
	h.Config.Port, h.Config.VxlanTerminator = "", "vx1"
	if h.parent() != "vx1" {
		t.Fatalf("a terminator's circuit: %q", h.parent())
	}
}
