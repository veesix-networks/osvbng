// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package system

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The system component through the config component: a committed name
// becomes the applied identity and the driver converges on its own
// (CFG-46), without waiting for a periodic resync.
func TestIdentityFollowsRunningAndConverges(t *testing.T) {
	id := &Identity{}
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)}, Registration(id, nil))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer comp.Stop(context.Background())
	waitFor(t, "converged on the empty tree", comp.Converged)
	if id.Name() != "" {
		t.Fatalf("name before commit: %q", id.Name())
	}

	ds := comp.Datastore()
	_, err = ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		if err := tree.SetLexical(namePath, "bng1"); err != nil {
			return err
		}
		return tree.SetLexical(descriptionPath, "lab")
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "identity applied", func() bool { return id.Name() == "bng1" && id.Description() == "lab" })
	waitFor(t, "converged at generation 1", func() bool {
		return comp.Converged() && comp.Statuses()["system"].Generation == 1
	})

	// Removing the name applies the empty identity again.
	if _, err := ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.Delete(namePath)
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "name cleared", func() bool { return id.Name() == "" && id.Description() == "lab" })
}

func TestNamePatternRefused(t *testing.T) {
	id := &Identity{}
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)}, Registration(id, nil))
	if err != nil {
		t.Fatal(err)
	}
	_, err = comp.Datastore().Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.SetLexical(namePath, "-bad name")
	})
	if err == nil {
		t.Fatal("a name outside vt:name was accepted")
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
