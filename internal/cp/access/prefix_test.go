// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package access

import (
	"context"
	"log/slog"
	"testing"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/nat"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

// BGP on both members in the default instance, two policies, and the
// pool "homes" bound to srg-1 with both policies; the VRF "blue" with
// BGP on up1 only and its own pool bound to the one-member group g2.
const routed = `{
  "user-planes": {"user-plane": [
    {"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}},
    {"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}}]},
  "routing-policy": {"policy-definitions": {"policy-definition": [
    {"config": {"name": "pref-high"}, "statements": {"statement": [{"config": {"sequence": 10, "set-local-preference": 200}}]}},
    {"config": {"name": "pref-low"}, "statements": {"statement": [{"config": {"sequence": 10, "set-local-preference": 50}}]}}]}},
  "network-instances": {"network-instance": [
    {"config": {"name": "default", "type": "DEFAULT_INSTANCE"},
     "interfaces": {"interface": [{"config": {"id": "ci-lo0", "type": "LOOPBACK", "ipv4-address": ["10.1.1.1/24"]}}]},
     "protocols": {"protocol": [{"config": {"identifier": "BGP", "name": "bgp"}, "bgp": {"global": {"config": {"as": 65000}},
       "user-planes": {"user-plane": [{"config": {"user-plane": "up1", "router-id": "10.254.0.1"}}, {"config": {"user-plane": "up2", "router-id": "10.254.0.2"}}]}}}]}},
    {"config": {"name": "blue", "type": "L3VRF"},
     "protocols": {"protocol": [{"config": {"identifier": "BGP", "name": "bgp"}, "bgp": {"global": {"config": {"as": 65000}},
       "user-planes": {"user-plane": [{"config": {"user-plane": "up1", "router-id": "10.254.0.1"}}]}}}]}}]},
  "subscriber-management": {"ipv4-pools": {"ipv4-pool": [
    {"config": {"name": "homes", "prefix": "10.1.1.0/24", "range-start": "10.1.1.10", "network-instance": "default", "resilience-group": "srg-1", "active-policy": "pref-high", "backup-policy": "pref-low"}},
    {"config": {"name": "blue-homes", "prefix": "10.2.0.0/16", "network-instance": "blue", "resilience-group": "g2"}},
    {"config": {"name": "unbound", "prefix": "10.3.0.0/16"}}]}},
  "access": {"resilience-groups": {"resilience-group": [
    {"config": {"name": "srg-1", "virtual-mac": "02:00:5e:00:01:01", "gateway-ipv4-address": ["10.1.1.1"], "active-member": "up1", "advertise-when-backup": true},
     "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}, {"config": {"user-plane": "up2", "logical-port": ["access0"]}}]}},
    {"config": {"name": "g2", "virtual-mac": "02:00:5e:00:02:01", "active-member": "up1"},
     "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["core0"]}}]}}]}}
}`

// RT-1, RT-8, SRG-7, RT-16: the pool bound to a group is the group's
// SrgPrefix on every member, in the pool's instance, with both policies
// and the group's advertise-when-backup flag; an unbound pool reaches
// no group; unbinding the pool removes the prefix.
func TestPoolPrefixesProjectToEveryMember(t *testing.T) {
	comp, p := start(t)
	if err := commit(t, comp.Datastore(), routed); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "groups placed", func() bool { return p.srg("up1", "srg-1") != nil && p.srg("up2", "srg-1") != nil })
	for _, up := range []string{"up1", "up2"} {
		prefixes := p.srg(up, "srg-1").GetPrefixes()
		if len(prefixes) != 1 {
			t.Fatalf("%s: prefixes %v", up, prefixes)
		}
		want := &upv1.SrgPrefix{Prefix: "10.1.1.0/24", AdvertiseWhenBackup: true, ActivePolicy: "pref-high", BackupPolicy: "pref-low"}
		if got := prefixes[0]; got.GetPrefix() != want.Prefix || got.GetVrfId() != "" || !got.GetAdvertiseWhenBackup() ||
			got.GetActivePolicy() != want.ActivePolicy || got.GetBackupPolicy() != want.BackupPolicy {
			t.Fatalf("%s: prefix %v", up, got)
		}
	}
	waitFor(t, "converged", comp.Converged)

	// Unbinding the pool (the group and the policies that only mean
	// something with it) removes the prefix from both members; the
	// change is hitless (RT-15).
	_, err := comp.Datastore().Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		for _, leaf := range []string{"resilience-group", "active-policy", "backup-policy"} {
			if err := tree.Delete(config.MustParsePath("/subscriber-management/ipv4-pools/ipv4-pool[name=homes]/config/" + leaf)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "prefix withdrawn", func() bool {
		return len(p.srg("up1", "srg-1").GetPrefixes()) == 0 && len(p.srg("up2", "srg-1").GetPrefixes()) == 0
	})
}

// RT-18: a one-member group advertises its pool from its lone member,
// in the pool's VRF, with no policy when the pool names none.
func TestOneMemberGroupAdvertises(t *testing.T) {
	comp, p := start(t)
	if err := commit(t, comp.Datastore(), routed); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "g2 placed", func() bool { return p.srg("up1", "g2") != nil })
	time.Sleep(20 * time.Millisecond)
	g2 := p.srg("up1", "g2")
	if g2.GetRequestedState() != upv1.Srg_REQUESTED_STATE_ACTIVE || len(g2.GetPrefixes()) != 1 {
		t.Fatalf("g2 %v", g2)
	}
	if pf := g2.GetPrefixes()[0]; pf.GetPrefix() != "10.2.0.0/16" || pf.GetVrfId() != "blue" || pf.GetAdvertiseWhenBackup() || pf.GetActivePolicy() != "" {
		t.Fatalf("prefix %v", pf)
	}
	if p.srg("up2", "g2") != nil {
		t.Fatal("a one-member group reached a non-member")
	}
}

// nilJournal is the nat key store's journal for a test that never
// reads the keys back: every write is accepted, nothing is replayed.
type nilJournal struct{}

func (nilJournal) Append(*journalv1.Record) (uint64, error) { return 1, nil }
func (nilJournal) ReplayAfter(journalv1.Kind, string, int, func(*journalv1.Record) error) error {
	return nil
}
func (nilJournal) SetMeta(string, []byte) error                               { return nil }
func (nilJournal) GetMeta(string) ([]byte, bool, error)                       { return nil, false, nil }
func (nilJournal) Delete(journalv1.Kind, string) (uint64, error)              { return 1, nil }
func (nilJournal) Replay(journalv1.Kind, func(*journalv1.Record) error) error { return nil }

// CGN-16, CGN-17, CGN-18 (ADR 0062 point 14): a nat pool bound to a
// group puts one SrgPrefix per outside prefix on the group's list, in
// the pool's outside instance ("" for the default) with the pool's
// policies, after the ipam pools, in pool name order; a pool without a
// group adds nothing.
func TestGroupPrefixesIncludeNatPools(t *testing.T) {
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(newFakePlacer()), Registration(newFakePlacer()),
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
	if err := commit(t, comp.Datastore(), `{"nat": {"pools": {"pool": [
	  {"config": {"name": "cgn-blue", "id": 2, "outside-network-instance": "blue", "block-size": 1024, "max-sessions-per-subscriber": 1000, "max-sessions": 100000, "resilience-group": "g2"},
	   "outside-prefixes": {"outside-prefix": [{"config": {"prefix": "192.0.2.0/24"}}]}},
	  {"config": {"name": "cgn", "id": 1, "outside-network-instance": "default", "block-size": 1024, "max-sessions-per-subscriber": 1000, "max-sessions": 100000, "resilience-group": "srg-1", "active-policy": "pref-high", "backup-policy": "pref-low"},
	   "outside-prefixes": {"outside-prefix": [{"config": {"prefix": "203.0.113.0/24"}}, {"config": {"prefix": "198.51.100.0/25"}}]}},
	  {"config": {"name": "unbound", "id": 3, "outside-network-instance": "default", "block-size": 1024, "max-sessions-per-subscriber": 1000, "max-sessions": 100000},
	   "outside-prefixes": {"outside-prefix": [{"config": {"prefix": "198.51.100.128/25"}}]}}]}}}`); err != nil {
		t.Fatal(err)
	}
	tree, _ := comp.Datastore().Running()
	prefixes, err := groupPrefixes(tree)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]*upv1.SrgPrefix{
		"srg-1": {
			{Prefix: "10.1.1.0/24", ActivePolicy: "pref-high", BackupPolicy: "pref-low"},
			// The tree holds the outside prefixes in key order.
			{Prefix: "198.51.100.0/25", ActivePolicy: "pref-high", BackupPolicy: "pref-low"},
			{Prefix: "203.0.113.0/24", ActivePolicy: "pref-high", BackupPolicy: "pref-low"},
		},
		"g2": {
			{Prefix: "10.2.0.0/16", VrfId: "blue"},
			{Prefix: "192.0.2.0/24", VrfId: "blue"},
		},
	}
	if len(prefixes) != len(want) {
		t.Fatalf("groups %v", prefixes)
	}
	for group, list := range want {
		got := prefixes[group]
		if len(got) != len(list) {
			t.Fatalf("%s: %v, want %v", group, got, list)
		}
		for i, p := range list {
			if got[i].GetPrefix() != p.Prefix || got[i].GetVrfId() != p.VrfId || got[i].GetActivePolicy() != p.ActivePolicy || got[i].GetBackupPolicy() != p.BackupPolicy {
				t.Fatalf("%s[%d]: %v, want %v", group, i, got[i], p)
			}
		}
	}
	// The reconciler carries them to every member of the group.
	p := newFakePlacer()
	r := &reconciler{placer: p}
	if _, err := r.Reconcile(context.Background(), tree); err != nil {
		t.Fatal(err)
	}
	for _, up := range []string{"up1", "up2"} {
		if srg := p.srg(up, "srg-1"); len(srg.GetPrefixes()) != 3 || srg.GetPrefixes()[2].GetPrefix() != "203.0.113.0/24" {
			t.Fatalf("%s: %v", up, srg.GetPrefixes())
		}
	}
}
