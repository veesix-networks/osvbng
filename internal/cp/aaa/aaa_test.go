// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package aaa

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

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

func start(t *testing.T) *config.Datastore {
	t.Helper()
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(noPlacer{}), access.Registration(noPlacer{}),
		routing.Registration(noPlacer{}), pipeline.Registration(), ipam.Registration(), Registration())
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

func policy(format string) string {
	return `{"subscriber-management": {"aaa": {"policies": {"policy": [{"config": {"name": "p", "authentication-provider": "LOCAL", "username-format": "` + format + `"}}]}}}}`
}

// A username format expands v0's variables and nothing else; a lone
// dollar is an unterminated variable, never a literal.
func TestUsernameFormatVariablesAreChecked(t *testing.T) {
	cases := []struct{ format, want string }{
		{"$mac-address$", ""},
		{"$svlan$.$cvlan$@$circuit-id$-$remote-id$-$hostname$", ""},
		{"user@example.net", ""},
		{"$mac$", "unknown variable $mac$"},
		{"$mac-address", "unterminated variable"},
		{"", "username-format"},
	}
	for _, c := range cases {
		err := commit(t, start(t), policy(c.format))
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%q: refused: %v", c.format, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%q: want %q, got %v", c.format, c.want, err)
		}
	}
}

// A user's service profile and pool are leafrefs: a name nothing
// defines is refused at commit, never defaulted (YM-19), and a user
// change needs no acknowledgement.
func TestUserReferencesMustResolve(t *testing.T) {
	ds := start(t)
	user := func(extra string) string {
		return `{"subscriber-management": {"aaa": {"users": {"user": [{"config": {"username": "u1"` + extra + `}}]}}}}`
	}
	if err := commit(t, ds, user(`, "service-profile": "gold"`)); err == nil || !strings.Contains(err.Error(), "gold") {
		t.Fatalf("dangling service-profile accepted: %v", err)
	}
	if err := commit(t, ds, user(`, "ipv4-pool": "homes"`)); err == nil || !strings.Contains(err.Error(), "homes") {
		t.Fatalf("dangling ipv4-pool accepted: %v", err)
	}
	if err := commit(t, ds, `{"subscriber-management": {"service-profiles": {"service-profile": [{"config": {"name": "gold"}}]}}}`); err != nil {
		t.Fatal(err)
	}
	if err := commit(t, ds, user(`, "service-profile": "gold", "ipv4-address": "10.0.0.9", "enabled": false`)); err != nil {
		t.Fatalf("resolved user refused: %v", err)
	}
}
