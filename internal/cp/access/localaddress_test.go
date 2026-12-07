// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package access

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/nat"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

// localAddresses is a resilience-groups document that sets one group's
// local-addresses list to the given config objects.
func localAddresses(group string, configs ...string) string {
	entries := make([]string, len(configs))
	for i, c := range configs {
		entries[i] = `{"config": ` + c + `}`
	}
	return fmt.Sprintf(`{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": %q}, "local-addresses": {"local-address": [%s]}}]}}}`,
		group, strings.Join(entries, ","))
}

// ADR 0069 points 2 and 3: a group's local-addresses reach every
// member in the Srg entity whatever the member's requested state, the
// instance as the Vrf entity id ("" for the default), with the flag and
// both policies; the verifier refuses an unknown instance, one policy
// without the other, an unknown policy, a second address of one family
// in one instance of a group, and an address another group holds in
// the same instance. Dropping the list is hitless and takes the
// addresses off both members.
func TestGroupLocalAddressesReachEveryMember(t *testing.T) {
	p := newFakePlacer()
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(newFakePlacer()), Registration(p),
		routing.Registration(newFakePlacer()), pipeline.Registration(), ipam.Registration(), nat.Registration(newFakePlacer(), nat.NewKeys(nilJournal{}), nat.NewRecorder(slog.Default()), nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { comp.Stop(context.Background()) })
	if err := commit(t, comp.Datastore(), routed); err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct{ doc, want string }{
		"unknown instance": {localAddresses("srg-1", `{"network-instance": "green", "address": "192.0.2.1"}`), `network-instance "green" does not exist`},
		"one policy":       {localAddresses("srg-1", `{"network-instance": "default", "address": "192.0.2.1", "active-policy": "pref-high"}`), "go together"},
		"unknown policy":   {localAddresses("srg-1", `{"network-instance": "default", "address": "192.0.2.1", "active-policy": "nope", "backup-policy": "pref-low"}`), `policy "nope" is no policy-definition`},
		"two of a family": {localAddresses("srg-1", `{"network-instance": "default", "address": "192.0.2.1"}`, `{"network-instance": "default", "address": "192.0.2.2"}`),
			"one address per group, instance and family"},
		"two of the other family": {localAddresses("srg-1", `{"network-instance": "blue", "address": "2001:db8::1"}`, `{"network-instance": "blue", "address": "2001:db8::2"}`),
			"one address per group, instance and family"},
	} {
		if err := commit(t, comp.Datastore(), c.doc); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}

	// One address per family in each of two instances is the most a
	// group holds.
	if err := commit(t, comp.Datastore(), localAddresses("srg-1",
		`{"network-instance": "default", "address": "192.0.2.1", "advertise-when-backup": true, "active-policy": "pref-high", "backup-policy": "pref-low"}`,
		`{"network-instance": "default", "address": "2001:db8::1"}`,
		`{"network-instance": "blue", "address": "192.0.2.1"}`)); err != nil {
		t.Fatal(err)
	}
	if err := commit(t, comp.Datastore(), localAddresses("g2", `{"network-instance": "default", "address": "192.0.2.1"}`)); err == nil ||
		!strings.Contains(err.Error(), "holds it, an address belongs to one group") {
		t.Errorf("an address in two groups of one instance: %v", err)
	}
	// The same digits written another way are the same address.
	if err := commit(t, comp.Datastore(), localAddresses("g2", `{"network-instance": "default", "address": "2001:DB8:0::1"}`)); err == nil ||
		!strings.Contains(err.Error(), "holds it, an address belongs to one group") {
		t.Errorf("an address in two groups, written differently: %v", err)
	}

	want := []*upv1.SrgLocalAddress{
		{Address: "192.0.2.1", NetworkInstance: "blue"},
		{Address: "192.0.2.1", AdvertiseWhenBackup: true, ActivePolicy: "pref-high", BackupPolicy: "pref-low"},
		{Address: "2001:db8::1"},
	}
	waitFor(t, "the addresses on both members", func() bool {
		for _, up := range []string{"up1", "up2"} {
			s := p.srg(up, "srg-1")
			if s == nil || len(s.GetLocalAddresses()) != len(want) {
				return false
			}
		}
		return true
	})
	for _, up := range []string{"up1", "up2"} {
		for i, w := range want {
			g := p.srg(up, "srg-1").GetLocalAddresses()[i]
			if g.GetAddress() != w.Address || g.GetNetworkInstance() != w.NetworkInstance || g.GetAdvertiseWhenBackup() != w.AdvertiseWhenBackup ||
				g.GetActivePolicy() != w.ActivePolicy || g.GetBackupPolicy() != w.BackupPolicy {
				t.Errorf("%s local address %d: %v, want %v", up, i, g, w)
			}
		}
	}
	if s := p.srg("up1", "g2"); len(s.GetLocalAddresses()) != 0 {
		t.Errorf("g2 carries %v", s.GetLocalAddresses())
	}

	_, err = comp.Datastore().Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.Delete(config.MustParsePath("/access/resilience-groups/resilience-group[name=srg-1]/local-addresses"))
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "withdrawn", func() bool {
		return len(p.srg("up1", "srg-1").GetLocalAddresses()) == 0 && len(p.srg("up2", "srg-1").GetLocalAddresses()) == 0
	})
}
