// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipam

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

// noPlacer satisfies the network-instances reconciler, which these
// tests load for its module and never drive.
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

func start(t testing.TB) *config.Datastore {
	t.Helper()
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(noPlacer{}), access.Registration(noPlacer{}),
		routing.Registration(noPlacer{}), pipeline.Registration(), Registration())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { comp.Stop(context.Background()) })
	return comp.Datastore()
}

func commit(t testing.TB, ds *config.Datastore, js string, ack ...config.Impact) error {
	t.Helper()
	v, err := config.DecodeJSON([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	_, err = ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test", Acknowledge: ack}, func(tree *config.Tree) error {
		return tree.MergeJSON(config.Path{}, v, false)
	})
	return err
}

const instances = `"network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"}}, {"config": {"name": "blue", "type": "L3VRF"}}]}`

func pools(entries ...string) string {
	return `{` + instances + `, "subscriber-management": {"ipv4-pools": {"ipv4-pool": [` + strings.Join(entries, ",") + `]}}}`
}

// withLoopback is pools with a loopback at 10.0.0.1/24 in the named
// instance.
func withLoopback(instance string, entries ...string) string {
	return `{"network-instances": {"network-instance": [
	  {"config": {"name": "default", "type": "DEFAULT_INSTANCE"}` + ifLoopback(instance == "default") + `},
	  {"config": {"name": "blue", "type": "L3VRF"}` + ifLoopback(instance == "blue") + `}]},
	  "subscriber-management": {"ipv4-pools": {"ipv4-pool": [` + strings.Join(entries, ",") + `]}}}`
}

func ifLoopback(yes bool) string {
	if !yes {
		return ""
	}
	return `, "interfaces": {"interface": [{"config": {"id": "lo", "type": "LOOPBACK", "ipv4-address": ["10.0.0.1/24"]}}]}`
}

// The range verifier: a range lies inside its prefix in order, pools
// of one instance never overlap, pools of two instances may, and a
// pool naming no instance belongs to the default one.
func TestPoolRangesAreInsideThePrefixAndDisjointPerInstance(t *testing.T) {
	cases := []struct{ name, doc, want string }{
		{"start outside", pools(`{"config": {"name": "a", "prefix": "10.0.0.0/24", "range-start": "10.0.1.5"}}`), "range-start 10.0.1.5 is outside"},
		{"end outside", pools(`{"config": {"name": "a", "prefix": "10.0.0.0/24", "range-end": "10.0.1.5"}}`), "range-end 10.0.1.5 is outside"},
		{"end before start", pools(`{"config": {"name": "a", "prefix": "10.0.0.0/24", "range-start": "10.0.0.50", "range-end": "10.0.0.20"}}`), "before range-start"},
		{"network address", pools(`{"config": {"name": "a", "prefix": "10.0.0.0/24", "range-start": "10.0.0.0"}}`), "range-start 10.0.0.0 is outside"},
		{"overlap in one instance", pools(`{"config": {"name": "a", "prefix": "10.0.0.0/24", "network-instance": "blue"}}`, `{"config": {"name": "b", "prefix": "10.0.0.128/25", "network-instance": "blue"}}`), "overlaps pool a"},
		{"overlap with the default instance unnamed", pools(`{"config": {"name": "a", "prefix": "10.0.0.0/24"}}`, `{"config": {"name": "b", "prefix": "10.0.0.0/24", "network-instance": "default"}}`), "overlaps pool a"},
		{"unknown instance", pools(`{"config": {"name": "a", "prefix": "10.0.0.0/24", "network-instance": "red"}}`), "red"},
		{"across instances", pools(`{"config": {"name": "a", "prefix": "10.0.0.0/24"}}`, `{"config": {"name": "b", "prefix": "10.0.0.0/24", "network-instance": "blue"}}`), ""},
		{"adjacent ranges", pools(`{"config": {"name": "a", "prefix": "10.0.0.0/24", "range-end": "10.0.0.100"}}`, `{"config": {"name": "b", "prefix": "10.0.0.0/24", "range-start": "10.0.0.101"}}`), ""},
		{"a /31 is all hosts", pools(`{"config": {"name": "a", "prefix": "10.0.0.0/31", "range-start": "10.0.0.0", "range-end": "10.0.0.1"}}`), ""},
		// The gateway's address stays out of the range it lends to:
		// inside the range it is refused, outside it or in another
		// instance it is fine.
		{"interface inside the range", withLoopback("default", `{"config": {"name": "a", "prefix": "10.0.0.0/24"}}`), "ipv4-pool a: range holds interface lo address 10.0.0.1"},
		{"interface outside the range", withLoopback("default", `{"config": {"name": "a", "prefix": "10.0.0.0/24", "range-start": "10.0.0.10"}}`), ""},
		{"interface in another instance", withLoopback("blue", `{"config": {"name": "a", "prefix": "10.0.0.0/24"}}`), ""},
	}
	for _, c := range cases {
		ds := start(t)
		err := commit(t, ds, c.doc)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: want %q, got %v", c.name, c.want, err)
		}
	}
}

// Moving a pool's addresses or deleting it drops its leases, so those
// changes need the entity-disruptive acknowledgement; a new pool and
// a description do not.
func TestPoolAddressChangesAreDisruptive(t *testing.T) {
	ds := start(t)
	if err := commit(t, ds, pools(`{"config": {"name": "a", "prefix": "10.0.0.0/24"}}`)); err != nil {
		t.Fatalf("new pool not hitless: %v", err)
	}
	if err := commit(t, ds, pools(`{"config": {"name": "a", "description": "homes"}}`)); err != nil {
		t.Fatalf("description change not hitless: %v", err)
	}
	err := commit(t, ds, pools(`{"config": {"name": "a", "range-end": "10.0.0.100"}}`))
	var impact *config.ErrImpact
	if !errors.As(err, &impact) || !strings.Contains(err.Error(), "ipv4-pool a") {
		t.Fatalf("range change without acknowledgement: %v", err)
	}
	if err := commit(t, ds, pools(`{"config": {"name": "a", "range-end": "10.0.0.100"}}`), config.EntityDisruptive); err != nil {
		t.Fatal(err)
	}
	remove := func(ack ...config.Impact) error {
		_, err := ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test", Acknowledge: ack}, func(tree *config.Tree) error {
			return tree.Delete(config.MustParsePath("/subscriber-management/ipv4-pools/ipv4-pool[name=a]"))
		})
		return err
	}
	if err := remove(); !errors.As(err, &impact) {
		t.Fatalf("pool deletion without acknowledgement: %v", err)
	}
	if err := remove(config.EntityDisruptive); err != nil {
		t.Fatal(err)
	}
}
