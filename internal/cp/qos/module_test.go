// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package qos_test

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/qos"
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

func start(t testing.TB) *config.Datastore {
	t.Helper()
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(noPlacer{}), access.Registration(noPlacer{}), pipeline.Registration(), qos.Registration(noPlacer{}))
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

func commit(t testing.TB, ds *config.Datastore, js string) error {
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

func policers(entries ...string) string {
	return `{"qos": {"policers": {"policer": [` + strings.Join(entries, ",") + `]}}}`
}

// The verifier (QOS-18, QOS-29, QOS-31, QOS-33; ADR 0060 point 1): the
// committed rate and burst are mandatory, a two-rate policer needs
// pir at or above cir and be, a one-rate policer takes neither, both
// bursts hold the largest port MTU, and a dscp rides MARK_DSCP alone.
func TestPolicerVerifier(t *testing.T) {
	cases := []struct{ name, doc, want string }{
		{"two-rate complete", policers(`{"config": {"name": "gold", "cir": 8000000, "pir": 12000000, "bc": 16000, "be": 32000}}`), ""},
		{"one-rate complete", policers(`{"config": {"name": "basic", "type": "ONE_RATE_TWO_COLOR", "cir": 4000000, "bc": 16000}}`), ""},
		{"no cir", policers(`{"config": {"name": "a", "bc": 16000, "pir": 1, "be": 16000}}`), "cir is required"},
		{"no bc", policers(`{"config": {"name": "a", "cir": 1000, "pir": 1000, "be": 16000}}`), "bc is required"},
		{"bc below the mtu", policers(`{"config": {"name": "a", "cir": 1000, "pir": 1000, "bc": 1400, "be": 16000}}`), "bc 1400 bytes is below the largest port MTU 1500"},
		{"pir below cir", policers(`{"config": {"name": "a", "cir": 2000, "pir": 1000, "bc": 1500, "be": 1500}}`), "pir at or above cir"},
		{"no be", policers(`{"config": {"name": "a", "cir": 1000, "pir": 1000, "bc": 1500}}`), "needs be"},
		{"be below the mtu", policers(`{"config": {"name": "a", "cir": 1000, "pir": 1000, "bc": 1500, "be": 100}}`), "be 100 bytes is below"},
		{"one-rate with pir", policers(`{"config": {"name": "a", "type": "ONE_RATE_TWO_COLOR", "cir": 1000, "pir": 1000, "bc": 1500}}`), "takes no pir or be"},
		{"one-rate with an exceed action", policers(`{"config": {"name": "a", "type": "ONE_RATE_TWO_COLOR", "cir": 1000, "bc": 1500, "exceed-action": "DROP"}}`), "no exceed color"},
		{"mark without a dscp", policers(`{"config": {"name": "a", "cir": 1000, "pir": 1000, "bc": 1500, "be": 1500, "exceed-action": "MARK_DSCP"}}`), "exceed-action MARK_DSCP needs a dscp"},
		{"dscp without mark", policers(`{"config": {"name": "a", "cir": 1000, "pir": 1000, "bc": 1500, "be": 1500, "violate-dscp": 14}}`), "violate-action carries a dscp without MARK_DSCP"},
		{"mark with a dscp", policers(`{"config": {"name": "a", "cir": 1000, "pir": 1000, "bc": 1500, "be": 1500, "exceed-action": "MARK_DSCP", "exceed-dscp": 14}}`), ""},
		// The bound follows the largest port MTU in the tree.
		{"a jumbo port raises the bound", `{"user-planes": {"user-plane": [{"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0", "mtu": 9000}}]}}]},
		  "qos": {"policers": {"policer": [{"config": {"name": "a", "cir": 1000, "pir": 1000, "bc": 8000, "be": 9000}}]}}}`, "bc 8000 bytes is below the largest port MTU 9000"},
	}
	for _, c := range cases {
		ds := start(t)
		err := commit(t, ds, c.doc)
		if c.want == "" && err != nil {
			t.Errorf("%s: %v", c.name, err)
		} else if c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

// The service profile's container (ADR 0060 point 6): a leafref to the
// list, refused when it names no policer, and the decode the pipeline
// reads both halves through.
func TestProfileNamesAndPolicersDecode(t *testing.T) {
	ds := start(t)
	doc := `{"qos": {"policers": {"policer": [
	    {"config": {"name": "gold", "cir": 8000000, "pir": 12000000, "bc": 16000, "be": 32000, "violate-action": "MARK_DSCP", "violate-dscp": 14}},
	    {"config": {"name": "basic", "type": "ONE_RATE_TWO_COLOR", "cir": 4000000, "bc": 16000, "conform-action": "TRANSMIT", "violate-action": "DROP"}}]}},
	  "subscriber-management": {"service-profiles": {"service-profile": [
	    {"config": {"name": "policed"}, "qos": {"config": {"upstream-policer": "basic", "downstream-policer": "gold"}}},
	    {"config": {"name": "open"}}]}}}`
	if err := commit(t, ds, doc); err != nil {
		t.Fatal(err)
	}
	tree, _ := ds.Running()
	pol, err := qos.Policers(tree)
	if err != nil {
		t.Fatal(err)
	}
	gold, basic := pol["gold"], pol["basic"]
	if gold.GetType() != upv1.Policer_TYPE_TWO_RATE_THREE_COLOR || gold.GetCirBps() != 8000000 || gold.GetPirBps() != 12000000 || gold.GetBcBytes() != 16000 || gold.GetBeBytes() != 32000 ||
		gold.GetConform().GetType() != upv1.PolicerAction_TYPE_TRANSMIT || gold.GetExceed().GetType() != upv1.PolicerAction_TYPE_TRANSMIT ||
		gold.GetViolate().GetType() != upv1.PolicerAction_TYPE_MARK_DSCP || gold.GetViolate().GetDscp() != 14 {
		t.Fatalf("gold %v", gold)
	}
	if basic.GetType() != upv1.Policer_TYPE_ONE_RATE_TWO_COLOR || basic.GetCirBps() != 4000000 || basic.GetPirBps() != 0 || basic.GetBeBytes() != 0 || basic.GetViolate().GetType() != upv1.PolicerAction_TYPE_DROP {
		t.Fatalf("basic %v", basic)
	}
	names, err := qos.ProfileNames(tree)
	if err != nil {
		t.Fatal(err)
	}
	if names["policed"] != (qos.ProfileQos{Upstream: "basic", Downstream: "gold"}) || names["open"] != (qos.ProfileQos{}) {
		t.Fatalf("names %v", names)
	}
	if err := commit(t, ds, `{"subscriber-management": {"service-profiles": {"service-profile": [{"config": {"name": "open"}, "qos": {"config": {"upstream-policer": "nope"}}}]}}}`); err == nil {
		t.Fatal("a profile naming no policer committed")
	}
	// An empty tree decodes to nothing, not an error.
	empty := start(t)
	tree, _ = empty.Running()
	if pol, err := qos.Policers(tree); err != nil || len(pol) != 0 {
		t.Fatalf("empty: %v %v", pol, err)
	}
	if names, err := qos.ProfileNames(tree); err != nil || len(names) != 0 {
		t.Fatalf("empty profiles: %v %v", names, err)
	}
}

func schedulers(entries ...string) string {
	return `{"qos": {"scheduler-profiles": {"scheduler-profile": [` + strings.Join(entries, ",") + `]}}}`
}

// The verifier (QOS-17, QOS-22; ADR 0060 point 4): burst and
// queue-limit are mandatory and hold the largest port MTU, the CoDel
// target is below the interval (rfc8289 4.3), and a service profile
// names a downstream policer or a scheduler, never both, a scheduler
// with its rate and a rate with its scheduler.
func TestSchedulerVerifier(t *testing.T) {
	cases := []struct{ name, doc, want string }{
		{"complete", schedulers(`{"config": {"name": "shaped", "burst": 16000, "queue-limit": 64000}}`), ""},
		{"every leaf", schedulers(`{"config": {"name": "dsl", "class-mode": "BEST_EFFORT", "burst": 1500, "queue-limit": 1500, "overhead": -14, "mpu": 64, "atm": true, "codel-target": 1, "codel-interval": 2}}`), ""},
		{"no burst", schedulers(`{"config": {"name": "a", "queue-limit": 64000}}`), "burst is required"},
		{"burst below the mtu", schedulers(`{"config": {"name": "a", "burst": 1499, "queue-limit": 64000}}`), "burst 1499 bytes is below the largest port MTU 1500"},
		{"no limit", schedulers(`{"config": {"name": "a", "burst": 16000}}`), "queue-limit is required"},
		{"limit below the mtu", schedulers(`{"config": {"name": "a", "burst": 16000, "queue-limit": 100}}`), "queue-limit 100 bytes is below"},
		{"target at the interval", schedulers(`{"config": {"name": "a", "burst": 16000, "queue-limit": 64000, "codel-target": 100000}}`), "codel-target 100000 us is not below codel-interval 100000 us"},
		{"overhead out of range", schedulers(`{"config": {"name": "a", "burst": 16000, "queue-limit": 64000, "overhead": 300}}`), "overhead"},
		{"a jumbo port raises the bound", `{"user-planes": {"user-plane": [{"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0", "mtu": 9000}}]}}]},
		  "qos": {"scheduler-profiles": {"scheduler-profile": [{"config": {"name": "a", "burst": 8000, "queue-limit": 64000}}]}}}`, "burst 8000 bytes is below the largest port MTU 9000"},
		{"policer and scheduler", `{"qos": {"policers": {"policer": [{"config": {"name": "p", "cir": 1000, "pir": 1000, "bc": 1500, "be": 1500}}]},
		    "scheduler-profiles": {"scheduler-profile": [{"config": {"name": "s", "burst": 16000, "queue-limit": 64000}}]}},
		  "subscriber-management": {"service-profiles": {"service-profile": [{"config": {"name": "x"}, "qos": {"config": {"downstream-policer": "p", "downstream-scheduler": "s", "downstream-rate": 1000}}}]}}}`,
			"service-profile x: downstream-policer and downstream-scheduler together"},
		{"scheduler without a rate", `{"qos": {"scheduler-profiles": {"scheduler-profile": [{"config": {"name": "s", "burst": 16000, "queue-limit": 64000}}]}},
		  "subscriber-management": {"service-profiles": {"service-profile": [{"config": {"name": "x"}, "qos": {"config": {"downstream-scheduler": "s"}}}]}}}`,
			"downstream-scheduler s needs downstream-rate"},
		{"rate without a scheduler", `{"subscriber-management": {"service-profiles": {"service-profile": [{"config": {"name": "x"}, "qos": {"config": {"downstream-rate": 1000}}}]}}}`,
			"downstream-rate without a downstream-scheduler"},
		{"scheduler with its rate", `{"qos": {"scheduler-profiles": {"scheduler-profile": [{"config": {"name": "s", "burst": 16000, "queue-limit": 64000}}]}},
		  "subscriber-management": {"service-profiles": {"service-profile": [{"config": {"name": "x"}, "qos": {"config": {"downstream-scheduler": "s", "downstream-rate": 6000000}}}]}}}`, ""},
		{"unknown scheduler", `{"subscriber-management": {"service-profiles": {"service-profile": [{"config": {"name": "x"}, "qos": {"config": {"downstream-scheduler": "nope", "downstream-rate": 1000}}}]}}}`, "nope"},
	}
	for _, c := range cases {
		ds := start(t)
		err := commit(t, ds, c.doc)
		if c.want == "" && err != nil {
			t.Errorf("%s: %v", c.name, err)
		} else if c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

// The decode the reconciler and the pipeline read: the profile as the
// contract carries it with the schema's defaults (DIFFSERV4, rfc8289's
// 5 and 100 ms), each class mode's identity, and the service profile's
// scheduler and rate beside its policers.
func TestSchedulerProfilesDecode(t *testing.T) {
	ds := start(t)
	doc := `{"qos": {"scheduler-profiles": {"scheduler-profile": [
	    {"config": {"name": "shaped", "burst": 16000, "queue-limit": 64000}},
	    {"config": {"name": "three", "class-mode": "DIFFSERV3", "burst": 1500, "queue-limit": 1500, "overhead": -4, "mpu": 64, "atm": true, "codel-target": 8000, "codel-interval": 150000}},
	    {"config": {"name": "one", "class-mode": "osvbng-qos:BEST_EFFORT", "burst": 1500, "queue-limit": 1500}}]}},
	  "subscriber-management": {"service-profiles": {"service-profile": [
	    {"config": {"name": "home"}, "qos": {"config": {"downstream-scheduler": "shaped", "downstream-rate": 6000000}}},
	    {"config": {"name": "open"}}]}}}`
	if err := commit(t, ds, doc); err != nil {
		t.Fatal(err)
	}
	tree, _ := ds.Running()
	profiles, err := qos.SchedulerProfiles(tree)
	if err != nil {
		t.Fatal(err)
	}
	shaped := profiles["shaped"]
	if shaped.GetId() != "shaped" || shaped.GetClassMode() != upv1.SchedulerProfile_CLASS_MODE_DIFFSERV4 || shaped.GetBurstBytes() != 16000 || shaped.GetQueueLimitBytes() != 64000 ||
		shaped.GetOverheadBytes() != 0 || shaped.GetMpuBytes() != 0 || shaped.GetAtm() || shaped.GetCodelTargetUs() != 5000 || shaped.GetCodelIntervalUs() != 100000 {
		t.Fatalf("shaped %v", shaped)
	}
	three := profiles["three"]
	if three.GetClassMode() != upv1.SchedulerProfile_CLASS_MODE_DIFFSERV3 || three.GetOverheadBytes() != -4 || three.GetMpuBytes() != 64 || !three.GetAtm() ||
		three.GetCodelTargetUs() != 8000 || three.GetCodelIntervalUs() != 150000 {
		t.Fatalf("three %v", three)
	}
	if profiles["one"].GetClassMode() != upv1.SchedulerProfile_CLASS_MODE_BEST_EFFORT {
		t.Fatalf("one %v", profiles["one"])
	}
	names, err := qos.ProfileNames(tree)
	if err != nil {
		t.Fatal(err)
	}
	if names["home"] != (qos.ProfileQos{Scheduler: "shaped", DownstreamRate: 6000000}) || names["open"] != (qos.ProfileQos{}) {
		t.Fatalf("names %v", names)
	}
	empty := start(t)
	tree, _ = empty.Running()
	if profiles, err := qos.SchedulerProfiles(tree); err != nil || len(profiles) != 0 {
		t.Fatalf("empty: %v %v", profiles, err)
	}
}
