// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package access

import (
	"context"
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

const advertised = `{"access": {"resilience-groups": {"resilience-group": [
  {"config": {"name": "srg-1"},
   "advertised-prefixes": {"prefix": [
     {"config": {"network-instance": "default", "prefix": "0.0.0.0/0", "active-policy": "pref-high", "backup-policy": "pref-low"}},
     {"config": {"network-instance": "blue", "prefix": "198.51.100.0/24"}}]}}]}}}`

// ADR 0062 point 13, reading 2 (TR-459.2 R-25 to R-28): the group's
// advertised prefixes join its SrgPrefix list after the pools', in
// their instance ("" for the default), with their policies and
// advertise_only set, and reach every member in the Srg entity; the
// verifier refuses an unknown instance, one policy without the other,
// an unknown policy and a pool's own prefix.
func TestGroupPrefixesIncludeAdvertised(t *testing.T) {
	// The component with the nat module beside access, as the CP runs
	// it: the verifier reads the nat pools' prefixes too.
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
	// A NAT pool's outside prefix is a pool prefix too (design/cgnat.md,
	// the first section: the group advertises it with its blackhole).
	if err := commit(t, comp.Datastore(), `{"nat": {"pools": {"pool": [
	  {"config": {"name": "cgn", "id": 1, "outside-network-instance": "default", "block-size": 1024, "max-sessions-per-subscriber": 1000, "max-sessions": 100000, "resilience-group": "srg-1"},
	   "outside-prefixes": {"outside-prefix": [{"config": {"prefix": "203.0.113.0/24"}}]}}]}}}`); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ doc, want string }{
		"unknown instance":    {`{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1"}, "advertised-prefixes": {"prefix": [{"config": {"network-instance": "green", "prefix": "0.0.0.0/0"}}]}}]}}}`, `network-instance "green" does not exist`},
		"a nat pool's prefix": {`{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1"}, "advertised-prefixes": {"prefix": [{"config": {"network-instance": "default", "prefix": "203.0.113.0/24"}}]}}]}}}`, "a pool already advertises it"},
		"one policy":          {`{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1"}, "advertised-prefixes": {"prefix": [{"config": {"network-instance": "default", "prefix": "0.0.0.0/0", "active-policy": "pref-high"}}]}}]}}}`, "go together"},
		"unknown policy":      {`{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1"}, "advertised-prefixes": {"prefix": [{"config": {"network-instance": "default", "prefix": "0.0.0.0/0", "active-policy": "nope", "backup-policy": "pref-low"}}]}}]}}}`, `policy "nope" is no policy-definition`},
		"a pool's prefix":     {`{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1"}, "advertised-prefixes": {"prefix": [{"config": {"network-instance": "default", "prefix": "10.1.1.0/24"}}]}}]}}}`, "a pool already advertises it"},
	} {
		if err := commit(t, comp.Datastore(), c.doc); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := commit(t, comp.Datastore(), advertised); err != nil {
		t.Fatal(err)
	}
	tree, _ := comp.Datastore().Running()
	prefixes, err := groupPrefixes(tree)
	if err != nil {
		t.Fatal(err)
	}
	got := prefixes["srg-1"]
	if len(got) != 4 {
		t.Fatalf("srg-1's prefixes %v", got)
	}
	want := []*upv1.SrgPrefix{
		{Prefix: "10.1.1.0/24", ActivePolicy: "pref-high", BackupPolicy: "pref-low"},
		{Prefix: "203.0.113.0/24"},
		{Prefix: "198.51.100.0/24", VrfId: "blue", AdvertiseOnly: true},
		{Prefix: "0.0.0.0/0", ActivePolicy: "pref-high", BackupPolicy: "pref-low", AdvertiseOnly: true},
	}
	for i, w := range want {
		g := got[i]
		if g.GetPrefix() != w.Prefix || g.GetVrfId() != w.VrfId || g.GetActivePolicy() != w.ActivePolicy || g.GetBackupPolicy() != w.BackupPolicy || g.GetAdvertiseOnly() != w.AdvertiseOnly {
			t.Errorf("prefix %d: %v, want %v", i, g, w)
		}
	}
	waitFor(t, "advertised on both members", func() bool {
		for _, up := range []string{"up1", "up2"} {
			s := p.srg(up, "srg-1")
			if s == nil || len(s.GetPrefixes()) != 4 || !s.GetPrefixes()[3].GetAdvertiseOnly() || !s.GetPrefixes()[3].GetAdvertiseWhenBackup() {
				return false
			}
		}
		return true
	})
	// Dropping the list is hitless and withdraws the entries.
	_, err = comp.Datastore().Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.Delete(config.MustParsePath("/access/resilience-groups/resilience-group[name=srg-1]/advertised-prefixes"))
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "withdrawn", func() bool { return len(p.srg("up1", "srg-1").GetPrefixes()) == 2 })
}
