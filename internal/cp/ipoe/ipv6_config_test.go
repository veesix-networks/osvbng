// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

// recordingPlacer keeps what the access reconciler places, so a test
// here can read the circuit entity the ipoe profile's ipv6 container
// renders into (the access package cannot load the ipoe module in its
// own tests: the dependency runs this way).
type recordingPlacer struct {
	noPlacer
	mu     sync.Mutex
	placed map[string]map[string]*upv1.Entity
}

func (p *recordingPlacer) PlacedEntities(up string) []*upv1.Entity {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []*upv1.Entity
	for _, e := range p.placed[up] {
		out = append(out, e)
	}
	return out
}

func (p *recordingPlacer) PlacedUPs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for up := range p.placed {
		out = append(out, up)
	}
	return out
}

func (p *recordingPlacer) ApplyTo(up string, upserts []*upv1.Entity, dels []*upv1.Deletion) (uint64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.placed == nil {
		p.placed = map[string]map[string]*upv1.Entity{}
	}
	if p.placed[up] == nil {
		p.placed[up] = map[string]*upv1.Entity{}
	}
	for _, e := range upserts {
		typeName, id, _ := contract.EntityKey(e)
		p.placed[up][typeName+"/"+id] = e
	}
	for _, d := range dels {
		delete(p.placed[up], d.GetEntityType()+"/"+d.GetEntityId())
	}
	return 1, nil
}

func (p *recordingPlacer) entity(up, key string) *upv1.Entity {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.placed[up][key]
}

func startRecording(t *testing.T) (*config.Datastore, *recordingPlacer) {
	t.Helper()
	p := &recordingPlacer{}
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(noPlacer{}), access.Registration(p),
		routing.Registration(noPlacer{}), pipeline.Registration(), ipam.Registration(), aaa.Registration(), Registration())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { comp.Stop(context.Background()) })
	return comp.Datastore(), p
}

// A profile document with the two family containers as given (JSON
// object bodies, "" for absent).
func families(ipv4, ipv6 string) string {
	doc := `{"subscriber-management": {` + backing + `, "ipoe": {"profiles": {"profile": [{"config": {"name": "dhcp-std", "mode": "SERVER"}`
	if ipv4 != "" {
		doc += `, "ipv4": {"config": {` + ipv4 + `}}`
	}
	if ipv6 != "" {
		// The DUID-EN identifier is required whenever ipv6 is enabled
		// (ADR 0040 point 4); the cases that test its absence say so.
		if !strings.Contains(ipv6, "server-duid") && !strings.Contains(ipv6, "no-duid") {
			ipv6 += `, "server-duid": "lab-bng"`
		}
		ipv6 = strings.ReplaceAll(ipv6, `, "no-duid": true`, "")
		doc += `, "ipv6": {"config": {` + ipv6 + `}}`
	}
	return doc + `}]}}}}`
}

// TestIpoeFamiliesAreVerified: ADR 0040 point 3 as YM-14 models it: a
// profile serves at least one family (its enabled leaf), ipv4 enabled
// needs its address-model (no default, rule 8a), and a v6-only profile
// commits with no ipv4 container at all.
func TestIpoeFamiliesAreVerified(t *testing.T) {
	cases := []struct{ name, ipv4, ipv6, want string }{
		{"neither container", "", "", "neither ipv4 nor ipv6 is enabled"},
		{"both disabled", `"enabled": false, "address-model": "CONNECTED_SUBNET"`, `"enabled": false`, "neither ipv4 nor ipv6 is enabled"},
		{"ipv4 without address-model", `"enabled": true`, "", "ipv4 is enabled without an address-model"},
		{"ipv4 alone", `"enabled": true, "address-model": "CONNECTED_SUBNET"`, "", ""},
		{"ipv6 alone", "", `"enabled": true`, ""},
		{"ipv6 without server-duid", "", `"enabled": true, "no-duid": true`, "ipv6 is enabled without a server-duid"},
		{"ipv6 disabled without server-duid", `"enabled": true, "address-model": "CONNECTED_SUBNET"`, `"enabled": false, "no-duid": true`, ""},
		{"both", `"enabled": true, "address-model": "CONNECTED_SUBNET"`, `"enabled": true, "ra-interval": 30`, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := commit(t, start(t), families(c.ipv4, c.ipv6))
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("want %q, got %v", c.want, err)
			}
		})
	}
}

// TestIpv6RaLeavesAndRanges: rfc4861 6.2.1's bounds (DH6-337, DH6-344),
// rfc8106 5.1 and 5.2's option limits (DH6-437, DH6-440, DH6-441): the
// YANG ranges refuse what they can, the verifier the rest.
func TestIpv6RaLeavesAndRanges(t *testing.T) {
	cases := []struct{ ipv6, want string }{
		{`"enabled": true, "ra-interval": 3`, "ra-interval"},
		{`"enabled": true, "ra-interval": 1801`, "ra-interval"},
		{`"enabled": true, "ra-interval": 600, "router-lifetime": 9001`, "router-lifetime"},
		{`"enabled": true, "ra-interval": 600, "router-lifetime": 100`, "neither zero nor at least ra-interval"},
		{`"enabled": true, "ra-interval": 600, "router-lifetime": 0`, ""},
		{`"enabled": true, "mtu": 1000`, "mtu"},
		{`"enabled": true, "dns-server": ["10.1.1.1"]`, "dns-server"},
		{`"enabled": true, "dns-search": ["a..b"]`, "dns-search"},
		{`"enabled": true, "dns-search": ["` + strings.Repeat("x", 64) + `.example"]`, "1 to 63"},
		{`"enabled": true, "dns-search": ["."]`, "empty name"},
		{`"enabled": true, "dns-search": ["` + strings.Join(func() []string {
			// Thirty distinct eight-octet names (a leaf-list holds a
			// value once): 300 octets encoded.
			names := make([]string, 30)
			for i := range names {
				names[i] = "yyyyyy" + string(rune('a'+i/10)) + string(rune('0'+i%10))
			}
			return names
		}(), `", "`) + `"]`, "at most 240"},
		{`"enabled": true, "dns-server": ["2001:db8::53", "2001:db8::54"], "dns-search": ["lab.example", "corp.example"]`, ""},
	}
	for _, c := range cases {
		err := commit(t, start(t), families("", c.ipv6))
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", c.ipv6, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: want %q, got %v", c.ipv6, c.want, err)
		}
	}
}

// TestCircuitRendersIpv6RaAndGroupIPv6Gateways: a circuit bound to a
// profile with ipv6 is placed with the profile's RA parameters (ADR
// 0041 point 3: the leaves, Router Lifetime 3 x the interval when
// unset, M and O set, no prefixes); a group's gateway-ipv6-address
// reaches the Srg; a gateway that is not a loopback's address is
// refused (ADR 0041 point 4); clearing ipv6 removes the parameters.
func TestCircuitRendersIpv6RaAndGroupIPv6Gateways(t *testing.T) {
	ds, p := startRecording(t)
	doc := `{` + ups + `,
	  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"},
	    "interfaces": {"interface": [{"config": {"id": "ci-lo0", "type": "LOOPBACK", "ipv4-address": ["10.1.1.1/24"], "ipv6-address": ["2001:db8:1::1/64"]}}]}}]},
	  "subscriber-management": {` + backing + `, ` + subscriberProfile("mac") + `,
	    "ipoe": {"profiles": {"profile": [{"config": {"name": "dhcp-std", "mode": "SERVER"},
	      "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET"}},
	      "ipv6": {"config": {"enabled": true, "server-duid": "lab-bng", "ra-interval": 60, "dns-server": ["2001:db8::53"], "dns-search": ["lab.example"]}}}]}}},
	  "access": {
	    "circuits": {"circuit": [{"config": {"id": "ac-1", "punt-protocol": ["DHCPV4", "DHCPV6"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "homes", "ipoe-profile": "dhcp-std"},
	      "handover": {"config": {"parent-type": "PORT", "port": "access0"}}}]},
	    "resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "virtual-mac": "02:00:5e:00:01:01",
	      "gateway-ipv4-address": ["10.1.1.1"], "gateway-ipv6-address": ["2001:db8:1::1"], "active-member": "up1"},
	      "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}]}}]}}}`
	if err := commit(t, ds, doc); err != nil {
		t.Fatal(err)
	}
	var ac *upv1.AttachmentCircuit
	var srg *upv1.Srg
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if e := p.entity("up1", "attachment_circuit/ac-1"); e != nil && e.GetAttachmentCircuit().GetIpv6Ra() != nil {
			ac = e.GetAttachmentCircuit()
		}
		if e := p.entity("up1", "srg/srg-1"); e != nil {
			srg = e.GetSrg()
		}
		if ac != nil && srg != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if ac == nil || srg == nil {
		t.Fatal("the circuit with its RA parameters and the group were not placed")
	}
	ra := ac.GetIpv6Ra()
	if ra.GetMaxIntervalSeconds() != 60 || ra.GetRouterLifetimeSeconds() != 180 || ra.GetHopLimit() != 64 ||
		ra.GetMtu() != 0 || !ra.GetManaged() || !ra.GetOther() || len(ra.GetPrefixes()) != 0 ||
		len(ra.GetDnsServers()) != 1 || ra.GetDnsServers()[0] != "2001:db8::53" ||
		len(ra.GetDnsSearch()) != 1 || ra.GetDnsSearch()[0] != "lab.example" {
		t.Fatalf("rendered RA %v", ra)
	}
	if len(srg.GetGatewayIpv6Addresses()) != 1 || srg.GetGatewayIpv6Addresses()[0] != "2001:db8:1::1" {
		t.Fatalf("group gateways %v", srg)
	}

	bad := `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "gateway-ipv6-address": ["2001:db8:9::1"]}}]}}}`
	if err := commit(t, ds, bad); err == nil || !strings.Contains(err.Error(), "not an address of a LOOPBACK") {
		t.Fatalf("a gateway that is not a loopback's committed: %v", err)
	}
	// vt:ipv6-address admits the character set only; the verifier
	// checks the structure.
	bad = `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "gateway-ipv6-address": ["10.1.1.1"]}}]}}}`
	if err := commit(t, ds, bad); err == nil || !strings.Contains(err.Error(), "not an IPv6 address") {
		t.Fatalf("an IPv4 gateway committed as IPv6: %v", err)
	}

	off := `{"subscriber-management": {"ipoe": {"profiles": {"profile": [{"config": {"name": "dhcp-std"}, "ipv6": {"config": {"enabled": false}}}]}}}}`
	if err := commit(t, ds, off); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if e := p.entity("up1", "attachment_circuit/ac-1"); e != nil && e.GetAttachmentCircuit().GetIpv6Ra() == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("ipv6 disabled, the circuit still carries RA parameters")
}
