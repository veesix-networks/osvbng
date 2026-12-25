// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package nat_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/nat"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

// memJournal is the shard journal in a map: records by kind and key, a
// deletion kept as its marker so Replay exercises the deleted branch,
// and a switch to refuse the next write.
type memJournal struct {
	mu      sync.Mutex
	recs    map[journalv1.Kind]map[string]*journalv1.Record
	meta    map[string][]byte
	appends int
	refuse  error // refuses every write (Append, Delete, SetMeta) while set
	// replayErr fails every cursor read (the exporter's) while set.
	replayErr error
}

func newMemJournal() *memJournal {
	return &memJournal{recs: map[journalv1.Kind]map[string]*journalv1.Record{}}
}

func (m *memJournal) Append(rec *journalv1.Record) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.refuse != nil {
		return 0, m.refuse
	}
	if m.recs[rec.Kind] == nil {
		m.recs[rec.Kind] = map[string]*journalv1.Record{}
	}
	m.recs[rec.Kind][rec.Key] = proto.Clone(rec).(*journalv1.Record)
	m.appends++
	return uint64(m.appends), nil
}

func (m *memJournal) Delete(kind journalv1.Kind, key string) (uint64, error) {
	return m.Append(&journalv1.Record{Kind: kind, Key: key, Deleted: true})
}

func (m *memJournal) Replay(kind journalv1.Kind, fn func(*journalv1.Record) error) error {
	m.mu.Lock()
	keys := make([]string, 0, len(m.recs[kind]))
	for k := range m.recs[kind] {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	recs := make([]*journalv1.Record, 0, len(keys))
	for _, k := range keys {
		recs = append(recs, proto.Clone(m.recs[kind][k]).(*journalv1.Record))
	}
	m.mu.Unlock()
	for _, r := range recs {
		if err := fn(r); err != nil {
			return err
		}
	}
	return nil
}

// ReplayAfter is the exporter's cursor read on the map: the live records
// of the kind with a key after the cursor, in key order, at most limit.
func (m *memJournal) ReplayAfter(kind journalv1.Kind, after string, limit int, fn func(*journalv1.Record) error) error {
	m.mu.Lock()
	if m.replayErr != nil {
		m.mu.Unlock()
		return m.replayErr
	}
	keys := make([]string, 0, len(m.recs[kind]))
	for k, r := range m.recs[kind] {
		if k > after && !r.GetDeleted() {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	recs := make([]*journalv1.Record, 0, len(keys))
	for _, k := range keys {
		recs = append(recs, proto.Clone(m.recs[kind][k]).(*journalv1.Record))
	}
	m.mu.Unlock()
	for i, r := range recs {
		if limit > 0 && i >= limit {
			return nil
		}
		if err := fn(r); err != nil {
			return err
		}
	}
	return nil
}

func (m *memJournal) SetMeta(name string, val []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.refuse != nil {
		return m.refuse
	}
	if m.meta == nil {
		m.meta = map[string][]byte{}
	}
	m.meta[name] = append([]byte(nil), val...)
	return nil
}

func (m *memJournal) GetMeta(name string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.meta[name]
	return v, ok, nil
}

// live is the kind's records that are not deletion markers.
func (m *memJournal) live(kind journalv1.Kind) map[string]*journalv1.Record {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]*journalv1.Record{}
	for k, r := range m.recs[kind] {
		if !r.GetDeleted() {
			out[k] = r
		}
	}
	return out
}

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

// fakePlacer holds what the reconciler placed per UP and what each UP
// advertised, the qos tests' shape.
type fakePlacer struct {
	mu     sync.Mutex
	placed map[string]map[string]*upv1.Entity
	caps   map[string]*upv1.Capabilities
	calls  int
	fail   error // every ApplyTo fails with it while set
}

func newFakePlacer(caps map[string]*upv1.Capabilities) *fakePlacer {
	if caps == nil {
		caps = map[string]*upv1.Capabilities{}
	}
	return &fakePlacer{placed: map[string]map[string]*upv1.Entity{}, caps: caps}
}

func (f *fakePlacer) Capabilities(up string) (*upv1.Capabilities, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.caps[up]
	return c, ok
}

func (f *fakePlacer) PlacedEntities(up string) []*upv1.Entity {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*upv1.Entity
	for _, e := range f.placed[up] {
		out = append(out, e)
	}
	return out
}

func (f *fakePlacer) ApplyTo(up string, upserts []*upv1.Entity, dels []*upv1.Deletion) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.fail != nil {
		return 0, f.fail
	}
	if f.placed[up] == nil {
		f.placed[up] = map[string]*upv1.Entity{}
	}
	for _, e := range upserts {
		typeName, id, _ := contract.EntityKey(e)
		f.placed[up][typeName+"/"+id] = e
	}
	for _, d := range dels {
		delete(f.placed[up], d.GetEntityType()+"/"+d.GetEntityId())
	}
	return 1, nil
}

func (f *fakePlacer) pool(up, id string) *upv1.NatPool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.placed[up]["nat_pool/"+id].GetNatPool()
}

func (f *fakePlacer) bypass(up, id string) *upv1.NatBypass {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.placed[up]["nat_bypass/"+id].GetNatBypass()
}

// startWith runs the datastore with every module the nat module's
// leafrefs reach, the nat component on a placer and key store of its
// own (the tests that drive a reconciler by hand use their own pair,
// so the started component never races them to the same placer).
func startWith(t testing.TB, p nat.Placer, k *nat.Keys) *config.Component {
	t.Helper()
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(noPlacer{}), access.Registration(noPlacer{}), routing.Registration(noPlacer{}),
		pipeline.Registration(), ipam.Registration(), nat.Registration(p, k, nat.NewRecorder(slog.Default()), nil, nil))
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

func start(t testing.TB) *config.Datastore {
	t.Helper()
	return startWith(t, noPlacer{}, nat.NewKeys(newMemJournal())).Datastore()
}

func commitAck(t testing.TB, ds *config.Datastore, js string, ack ...config.Impact) error {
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

func commit(t testing.TB, ds *config.Datastore, js string) error {
	t.Helper()
	return commitAck(t, ds, js)
}

func mustCommit(t testing.TB, ds *config.Datastore, js string) {
	t.Helper()
	if err := commit(t, ds, js); err != nil {
		t.Fatal(err)
	}
}

// base is the tree the pools live in: two UPs, two policies, the
// default instance with BGP on both and a loopback, the VRF blue with
// BGP and an uplink on up1 alone, and the group srg-1 over both UPs
// with the gateway 10.1.1.1.
const base = `{
  "user-planes": {"user-plane": [
    {"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}},
    {"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}}]},
  "routing-policy": {"policy-definitions": {"policy-definition": [
    {"config": {"name": "pref-high"}, "statements": {"statement": [{"config": {"sequence": 10, "set-local-preference": 200}}]}},
    {"config": {"name": "pref-low"}, "statements": {"statement": [{"config": {"sequence": 10, "set-local-preference": 50}}]}}]}},
  "network-instances": {"network-instance": [
    {"config": {"name": "default", "type": "DEFAULT_INSTANCE"},
     "interfaces": {"interface": [{"config": {"id": "ci-lo0", "type": "LOOPBACK", "ipv4-address": ["10.9.9.1/24"]}}]},
     "protocols": {"protocol": [{"config": {"identifier": "BGP", "name": "bgp"}, "bgp": {"global": {"config": {"as": 65000}},
       "user-planes": {"user-plane": [{"config": {"user-plane": "up1", "router-id": "10.254.0.1"}}, {"config": {"user-plane": "up2", "router-id": "10.254.0.2"}}]}}}]}},
    {"config": {"name": "blue", "type": "L3VRF"},
     "interfaces": {"interface": [{"config": {"id": "blue-up", "user-plane": "up1", "type": "UPLINK", "port": "core0", "vlan": 20, "ipv4-address": ["10.2.0.1/24"]}}]},
     "protocols": {"protocol": [{"config": {"identifier": "BGP", "name": "bgp"}, "bgp": {"global": {"config": {"as": 65000}},
       "user-planes": {"user-plane": [{"config": {"user-plane": "up1", "router-id": "10.254.0.1"}}]}}}]}}]},
  "access": {"resilience-groups": {"resilience-group": [
    {"config": {"name": "srg-1", "virtual-mac": "02:00:5e:00:01:01", "gateway-ipv4-address": ["10.1.1.1"], "active-member": "up1"},
     "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}, {"config": {"user-plane": "up2", "logical-port": ["access0"]}}]}}]}}
}`

func pools(entries ...string) string {
	return `{"nat": {"pools": {"pool": [` + strings.Join(entries, ",") + `]}}}`
}

// pool is one entry with the mandatory leaves beyond the case's own:
// cfg joins the config container, rest the entry.
func pool(name string, id int, cfg, rest string) string {
	return fmt.Sprintf(`{"config": {"name": %q, "id": %d, "outside-network-instance": "default", "max-sessions-per-subscriber": 1000, "max-sessions": 100000%s}%s}`, name, id, cfg, rest)
}

func inside(prefix, instance string) string {
	return fmt.Sprintf(`, "inside-prefixes": {"inside-prefix": [{"config": {"prefix": %q, "network-instance": %q}}]}`, prefix, instance)
}

func outside(prefix string, excluded ...string) string {
	ex := ""
	if len(excluded) > 0 {
		ex = `, "excluded": ["` + strings.Join(excluded, `", "`) + `"]`
	}
	return fmt.Sprintf(`, "outside-prefixes": {"outside-prefix": [{"config": {"prefix": %q%s}}]}`, prefix, ex)
}

const block1024 = `, "block-size": 1024`

// The verifier (design/cgnat.md "What the verifier refuses at commit";
// CGN-11, CGN-14, CGN-30, CGN-34, CGN-44): every refusal by its
// message, the leafrefs' own refusals, the type's floors, and the
// complete pools that commit.
func TestPoolVerifier(t *testing.T) {
	cases := []struct{ name, doc, want string }{
		{"complete", pools(pool("a", 1, block1024, inside("100.64.0.0/24", "default")+outside("203.0.113.0/24"))), ""},
		{"complete with a group", pools(pool("a", 1, block1024+`, "resilience-group": "srg-1", "active-policy": "pref-high", "backup-policy": "pref-low"`, inside("100.64.0.0/24", "default")+outside("203.0.113.0/24"))), ""},
		{"every leaf", pools(pool("a", 1, block1024+`, "description": "homes", "mode": "PBA", "filtering": "ADDRESS_DEPENDENT", "max-blocks-per-subscriber": 4, "session-rate-limit": 50, "port-reuse-timeout": 0, "port-range-start": 2048, "port-range-end": 32767`,
			inside("100.64.0.0/24", "default")+outside("203.0.113.0/24", "203.0.113.0", "203.0.113.255")+
				`, "timeouts": {"config": {"udp": 120, "tcp-established": 7440, "tcp-transitory": 240, "icmp": 60}}`+
				`, "no-translate-destinations": {"destination": [{"config": {"prefix": "198.51.100.0/24", "port-start": 80, "port-end": 80}}]}`)), ""},
		{"deterministic mode", pools(pool("a", 1, block1024+`, "mode": "DETERMINISTIC"`, inside("100.64.0.0/24", "default")+outside("203.0.113.0/24"))), ""},
		{"deterministic leaf under pba", pools(pool("a", 1, block1024, outside("203.0.113.0/24")+`, "deterministic": {"config": {"dynamic-factor": 4}}`)), "pool a: a deterministic leaf is set under mode PBA"},
		{"block does not divide", pools(pool("a", 1, `, "block-size": 1000`, outside("203.0.113.0/24"))), "pool a: block-size 1000 does not divide the port range 1024-65535"},
		{"end below start", pools(pool("a", 1, `, "block-size": 1, "port-range-start": 2000, "port-range-end": 1500`, outside("203.0.113.0/24"))), "pool a: port-range-end 1500 is below port-range-start 2000"},
		{"duplicate id", pools(pool("a", 7, block1024, outside("203.0.113.0/24")), pool("b", 7, block1024, outside("198.51.100.0/24"))), "pool b: id 7 is also pool a's"},
		{"outside prefix shared", pools(pool("a", 1, block1024, outside("203.0.113.0/24")), pool("b", 2, block1024, outside("203.0.113.128/25"))), "pool b: outside prefix 203.0.113.128/25 is also pool a's"},
		{"outside prefix holds a gateway", pools(pool("a", 1, block1024, outside("10.1.1.0/24"))), "pool a: outside prefix 10.1.1.0/24 holds resilience-group srg-1's gateway address 10.1.1.1"},
		{"outside prefix holds an interface", pools(pool("a", 1, block1024, outside("10.9.9.0/24"))), "pool a: outside prefix 10.9.9.0/24 holds interface ci-lo0's address 10.9.9.1 in network-instance default"},
		{"an interface of another instance", pools(pool("a", 1, block1024, outside("10.2.0.0/24"))), ""},
		{"excluded outside its prefix", pools(pool("a", 1, block1024, outside("203.0.113.0/24", "203.0.114.1"))), "pool a: excluded address 203.0.114.1 is outside 203.0.113.0/24"},
		{"nothing left", pools(pool("a", 1, block1024, outside("203.0.113.0/31", "203.0.113.0", "203.0.113.1"))), "pool a: the excluded addresses leave no usable address in 203.0.113.0/31"},
		// Two pools over one inside prefix are allowed: the pool is the
		// profile's or the Accept's, not the address's (the lab's
		// cgn-1 and cgn-small share the subscriber subnet).
		{"inside prefixes overlap in one instance", pools(pool("a", 1, block1024, inside("100.64.0.0/24", "default")+outside("203.0.113.0/24")), pool("b", 2, block1024, inside("100.64.0.0/16", "default")+outside("198.51.100.0/24"))), ""},
		{"inside prefixes overlap across instances", pools(pool("a", 1, block1024, inside("100.64.0.0/24", "default")+outside("203.0.113.0/24")), pool("b", 2, block1024, inside("100.64.0.0/16", "blue")+outside("198.51.100.0/24"))), ""},
		{"no bgp on a member", pools(pool("a", 1, block1024+`, "outside-network-instance": "blue", "resilience-group": "srg-1"`, outside("203.0.113.0/24"))),
			`pool a: outside-network-instance "blue" runs no bgp on member up2 of resilience-group srg-1`},
		{"policy without a group", pools(pool("a", 1, block1024+`, "active-policy": "pref-high"`, outside("203.0.113.0/24"))), "pool a: a policy without a resilience-group advertises nothing"},
		{"unknown group", pools(pool("a", 1, block1024+`, "resilience-group": "nope"`, outside("203.0.113.0/24"))), "nope"},
		{"unknown instance", pools(pool("a", 1, block1024, inside("100.64.0.0/24", "red")+outside("203.0.113.0/24"))), "red"},
		{"udp below the floor", pools(pool("a", 1, block1024, outside("203.0.113.0/24")+`, "timeouts": {"config": {"udp": 60}}`)), "udp"},
	}
	for _, c := range cases {
		ds := start(t)
		mustCommit(t, ds, base)
		err := commit(t, ds, c.doc)
		if c.want == "" && err != nil {
			t.Errorf("%s: %v", c.name, err)
		} else if c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
	// The service profile's pool is a leafref (CGN-9): a name no pool
	// holds is refused, a pool's name decodes through ProfilePools.
	ds := start(t)
	mustCommit(t, ds, base)
	mustCommit(t, ds, pools(pool("a", 1, block1024, outside("203.0.113.0/24"))))
	if err := commit(t, ds, `{"subscriber-management": {"service-profiles": {"service-profile": [{"config": {"name": "x"}, "nat": {"config": {"pool": "nope"}}}]}}}`); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("a profile naming no pool: %v", err)
	}
	mustCommit(t, ds, `{"subscriber-management": {"service-profiles": {"service-profile": [{"config": {"name": "x"}, "nat": {"config": {"pool": "a"}}}, {"config": {"name": "open"}}]}}}`)
	tree, _ := ds.Running()
	profiles, err := nat.ProfilePools(tree)
	if err != nil || profiles["x"] != "a" || profiles["open"] != "" || len(profiles) != 2 {
		t.Fatalf("profiles %v %v", profiles, err)
	}
	// A pool a profile names cannot be deleted (the leafref).
	if _, err := ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test", Acknowledge: []config.Impact{config.EntityDisruptive}}, func(tree *config.Tree) error {
		return tree.Delete(config.MustParsePath("/nat/pools/pool[name=a]"))
	}); err == nil {
		t.Fatal("a pool a profile names was deleted")
	}
}

// The decode the reconciler, the allocator and the pipeline read: the
// pool as the contract carries it with the schema's defaults, the
// identities bare or prefixed, the instances "" for the default, the
// usable addresses without the excluded ones, the bypass from the
// destinations, the group binding.
func TestPoolsDecode(t *testing.T) {
	ds := start(t)
	mustCommit(t, ds, base)
	mustCommit(t, ds, pools(
		pool("a", 1, block1024+`, "resilience-group": "srg-1", "active-policy": "pref-high", "backup-policy": "pref-low"`, inside("100.64.0.0/24", "default")+outside("203.0.113.0/30", "203.0.113.1")+
			`, "no-translate-destinations": {"destination": [{"config": {"prefix": "198.51.100.0/24", "port-start": 80, "port-end": 80}}]}`),
		pool("b", 2, `, "block-size": 32256, "outside-network-instance": "blue", "mode": "osvbng-nat:PBA", "filtering": "osvbng-nat:ADDRESS_DEPENDENT", "max-blocks-per-subscriber": 3, "session-rate-limit": 50, "port-reuse-timeout": 10`,
			inside("100.64.0.0/24", "blue")+`, "outside-prefixes": {"outside-prefix": [{"config": {"prefix": "198.51.100.0/31"}}, {"config": {"prefix": "198.51.100.8/31"}}]}`+
				`, "timeouts": {"config": {"udp": 600, "tcp-established": 9000, "tcp-transitory": 300, "icmp": 90}}`)))
	tree, _ := ds.Running()
	ps, err := nat.Pools(tree)
	if err != nil || len(ps) != 2 {
		t.Fatalf("pools %v %v", ps, err)
	}
	a := ps["a"]
	wantA := &upv1.NatPool{Id: "a", Mode: upv1.NatPool_MODE_PBA, Filtering: upv1.NatPool_FILTERING_ENDPOINT_INDEPENDENT, BlockSize: 1024, MaxBlocksPerSubscriber: 1,
		MaxSessionsPerSubscriber: 1000, PortRangeStart: 1024, PortRangeEnd: 65535, PortReuseTimeoutSeconds: 120,
		Timeouts:        &upv1.NatPool_Timeouts{UdpSeconds: 300, TcpEstablishedSeconds: 7440, TcpTransitorySeconds: 240, IcmpSeconds: 60},
		OutsidePrefixes: []string{"203.0.113.0/30"}, InsidePrefixesV2: []*upv1.NatPool_InsidePrefix{{Prefix: "100.64.0.0/24"}},
		NatInstanceId: 1, MaxSessions: 100000}
	if !proto.Equal(a.Entity, wantA) {
		t.Fatalf("a: %v\nwant %v", a.Entity, wantA)
	}
	if len(a.Addresses) != 3 || a.Addresses[0].String() != "203.0.113.0" || a.Addresses[1].String() != "203.0.113.2" || a.Addresses[2].String() != "203.0.113.3" {
		t.Fatalf("a addresses %v", a.Addresses)
	}
	if a.BlockSize != 1024 || a.BlocksPerAddress != 63 || a.MaxBlocks != 1 || a.PortRangeStart != 1024 || a.PortReuseTimeout.Seconds() != 120 {
		t.Fatalf("a shape %+v", a)
	}
	if !a.Instances[""] || len(a.Instances) != 1 || a.ResilienceGroup != "srg-1" || a.ActivePolicy != "pref-high" || a.BackupPolicy != "pref-low" {
		t.Fatalf("a instances %v binding %s %s %s", a.Instances, a.ResilienceGroup, a.ActivePolicy, a.BackupPolicy)
	}
	wantBypass := &upv1.NatBypass{Id: "a", PoolId: "a", Destinations: []*upv1.NatBypass_Destination{{Prefix: "198.51.100.0/24", PortStart: 80, PortEnd: 80}}}
	if !proto.Equal(a.Bypass, wantBypass) {
		t.Fatalf("a bypass %v", a.Bypass)
	}
	b := ps["b"]
	wantB := &upv1.NatPool{Id: "b", Mode: upv1.NatPool_MODE_PBA, Filtering: upv1.NatPool_FILTERING_ADDRESS_DEPENDENT, BlockSize: 32256, MaxBlocksPerSubscriber: 3,
		MaxSessionsPerSubscriber: 1000, PortRangeStart: 1024, PortRangeEnd: 65535, PortReuseTimeoutSeconds: 10, SessionRateLimit: 50,
		Timeouts:               &upv1.NatPool_Timeouts{UdpSeconds: 600, TcpEstablishedSeconds: 9000, TcpTransitorySeconds: 300, IcmpSeconds: 90},
		OutsidePrefixes:        []string{"198.51.100.0/31", "198.51.100.8/31"},
		OutsideNetworkInstance: "blue", InsidePrefixesV2: []*upv1.NatPool_InsidePrefix{{Prefix: "100.64.0.0/24", NetworkInstance: "blue"}},
		NatInstanceId: 2, MaxSessions: 100000}
	if !proto.Equal(b.Entity, wantB) {
		t.Fatalf("b: %v\nwant %v", b.Entity, wantB)
	}
	if len(b.Addresses) != 4 || b.Addresses[3].String() != "198.51.100.9" || b.BlocksPerAddress != 2 || b.MaxBlocks != 3 || b.Bypass != nil || !b.Instances["blue"] || len(b.Instances) != 1 {
		t.Fatalf("b %+v", b)
	}
	empty := start(t)
	tree, _ = empty.Running()
	if ps, err := nat.Pools(tree); err != nil || len(ps) != 0 {
		t.Fatalf("empty: %v %v", ps, err)
	}
}

// ADR 0062 point 11 (design/cgnat.md "Impact classes"): max-sessions
// is entity-disruptive with the text that says what the operator
// acknowledges; the block shape, the port range, the outside instance,
// an inside prefix's instance, an outside prefix leaving and the pool
// leaving are disruptive for the pool; the rest is hitless.
func TestClassifyMaxSessionsEntityDisruptive(t *testing.T) {
	ds := start(t)
	mustCommit(t, ds, base)
	mustCommit(t, ds, pools(pool("a", 1, block1024, inside("100.64.0.0/24", "default")+`, "outside-prefixes": {"outside-prefix": [{"config": {"prefix": "203.0.113.0/24"}}, {"config": {"prefix": "198.51.100.0/24"}}]}`)))
	disruptive := func(name, doc, want string) {
		t.Helper()
		err := commit(t, ds, doc)
		var impact *config.ErrImpact
		if !errors.As(err, &impact) || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s without acknowledgement: %v, want %q", name, err, want)
		}
		if err := commitAck(t, ds, doc, config.EntityDisruptive); err != nil {
			t.Fatalf("%s acknowledged: %v", name, err)
		}
	}
	disruptive("max-sessions", pools(pool("a", 1, block1024+`, "max-sessions": 50000`, "")),
		"pool a: max-sessions changes the per-worker session pools on every user plane: the pool's translation sessions are cleared and re-created by traffic, every flow resuming with the same outside port (ADR 0062 point 11)")
	disruptive("block-size", pools(pool("a", 1, `, "block-size": 4032`, "")), "entity-disruptive: pool a")
	disruptive("port-range-start", pools(pool("a", 1, `, "block-size": 4032, "port-range-start": 5056, "port-range-end": 65535`, "")), "entity-disruptive: pool a")
	disruptive("outside-network-instance", pools(pool("a", 1, `, "block-size": 4032, "outside-network-instance": "blue"`, "")), "entity-disruptive: pool a")
	disruptive("inside prefix instance", pools(pool("a", 1, `, "block-size": 4032, "outside-network-instance": "blue"`, inside("100.64.0.0/24", "blue"))), "entity-disruptive: pool a")
	disruptive("mode", pools(pool("a", 1, `, "block-size": 4032, "outside-network-instance": "blue", "mode": "DETERMINISTIC"`, "")), "entity-disruptive: pool a")
	disruptive("a deterministic variable", pools(pool("a", 1, `, "block-size": 4032, "outside-network-instance": "blue", "mode": "DETERMINISTIC"`, `, "deterministic": {"config": {"dynamic-factor": 1, "max-ports": 64512}}`)), "entity-disruptive: pool a")
	disruptive("an inside prefix joining", pools(pool("a", 1, `, "block-size": 4032, "outside-network-instance": "blue", "mode": "DETERMINISTIC"`, `, "inside-prefixes": {"inside-prefix": [{"config": {"prefix": "100.64.0.0/24", "network-instance": "blue"}}, {"config": {"prefix": "100.64.1.0/24", "network-instance": "blue"}}]}`)), "entity-disruptive: pool a")
	for _, hitless := range []string{
		pools(pool("a", 1, `, "block-size": 4032, "outside-network-instance": "blue", "description": "homes", "port-reuse-timeout": 30, "filtering": "ADDRESS_DEPENDENT", "max-blocks-per-subscriber": 2, "session-rate-limit": 10`, "")),
		pools(pool("a", 1, `, "block-size": 4032, "outside-network-instance": "blue"`, `, "timeouts": {"config": {"udp": 600}}`)),
		pools(pool("a", 1, `, "block-size": 4032, "outside-network-instance": "blue"`, `, "outside-prefixes": {"outside-prefix": [{"config": {"prefix": "192.0.2.0/24"}}]}`)),
	} {
		if err := commit(t, ds, hitless); err != nil {
			t.Fatalf("hitless change refused: %v", err)
		}
	}
	poolA := config.MustParsePath("/nat/pools/pool[name=a]")
	// The prefix key holds a slash, which the path syntax cannot carry.
	prefix := append(append(config.Path(nil), poolA...), config.Elem{Name: "outside-prefixes"}, config.Elem{Name: "outside-prefix", Keys: map[string]string{"prefix": "192.0.2.0/24"}})
	for _, c := range []struct {
		name string
		path config.Path
	}{{"an outside prefix leaving", prefix}, {"the pool leaving", poolA}} {
		name, path := c.name, c.path
		del := func(ack ...config.Impact) error {
			_, err := ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test", Acknowledge: ack}, func(tree *config.Tree) error {
				return tree.Delete(path)
			})
			return err
		}
		var impact *config.ErrImpact
		if err := del(); !errors.As(err, &impact) || !strings.Contains(err.Error(), "entity-disruptive: pool a") {
			t.Fatalf("%s without acknowledgement: %v", name, err)
		}
		if err := del(config.EntityDisruptive); err != nil {
			t.Fatalf("%s acknowledged: %v", name, err)
		}
	}
}

// CGN-1 to CGN-3 (design/cgnat.md "The reconciler"): a pool in the
// default instance reaches every UP, a pool whose instances are on one
// UP reaches that one, each as a NatPool carrying the pool's key and a
// NatBypass when it has destinations; an unchanged commit sends
// nothing; a pool gone from the tree is deleted and loses its key; a
// UP advertising no CP_CENTRIC gets none and the error names it, a UP
// that has not associated is placed.
func TestPoolReconcilerProjectsToInstanceUPs(t *testing.T) {
	p := newFakePlacer(map[string]*upv1.Capabilities{"up1": {NatModes: []upv1.NatMode{upv1.NatMode_NAT_MODE_CP_CENTRIC}}})
	j := newMemJournal()
	keys := nat.NewKeys(j)
	comp := startWith(t, newFakePlacer(nil), nat.NewKeys(newMemJournal()))
	ds := comp.Datastore()
	r := nat.Registration(p, keys, nat.NewRecorder(slog.Default()), nil, nil).Reconcilers[0]
	if r.Name() != "nat-pools" || r.Priority() != 0 {
		t.Fatal("reconciler identity")
	}
	mustCommit(t, ds, base)
	mustCommit(t, ds, pools(
		pool("a", 1, block1024, inside("100.64.0.0/24", "default")+outside("203.0.113.0/24")+`, "no-translate-destinations": {"destination": [{"config": {"prefix": "198.51.100.0/24"}}]}`),
		pool("b", 2, `, "block-size": 32256, "outside-network-instance": "blue"`, inside("100.64.1.0/24", "blue")+outside("192.0.2.0/24"))))
	tree, _ := ds.Running()
	// a with its bypass on both UPs, b on up1 alone: five entities.
	n, err := r.Reconcile(context.Background(), tree)
	if err != nil || n != 5 {
		t.Fatalf("placed %d, %v", n, err)
	}
	keyA, _ := keys.Key("a")
	keyB, _ := keys.Key("b")
	if keyA == 0 || keyB == 0 || keyA == keyB || len(j.live(journalv1.Kind_KIND_NAT_POOL)) != 2 {
		t.Fatalf("keys %d %d, records %d", keyA, keyB, len(j.live(journalv1.Kind_KIND_NAT_POOL)))
	}
	for _, up := range []string{"up1", "up2"} {
		a := p.pool(up, "a")
		if a.GetPortKey() != keyA || a.GetBlockSize() != 1024 || a.GetNatInstanceId() != 1 || p.bypass(up, "a").GetDestinations()[0].GetPrefix() != "198.51.100.0/24" {
			t.Fatalf("%s holds %v %v", up, a, p.bypass(up, "a"))
		}
	}
	if p.pool("up1", "b").GetPortKey() != keyB || p.pool("up1", "b").GetOutsideNetworkInstance() != "blue" || p.pool("up2", "b") != nil || p.bypass("up1", "b") != nil {
		t.Fatalf("b: up1 %v up2 %v", p.pool("up1", "b"), p.pool("up2", "b"))
	}
	// Unchanged: nothing placed, no call, no new record.
	calls := p.calls
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n != 0 || p.calls != calls || len(j.live(journalv1.Kind_KIND_NAT_POOL)) != 2 {
		t.Fatalf("re-placed %d, %v", n, err)
	}
	// A hitless change is one upsert per UP holding the pool, the key
	// unchanged.
	mustCommit(t, ds, pools(pool("a", 1, block1024+`, "port-reuse-timeout": 30`, "")))
	tree, _ = ds.Running()
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n != 2 || p.pool("up2", "a").GetPortReuseTimeoutSeconds() != 30 || p.pool("up2", "a").GetPortKey() != keyA {
		t.Fatalf("after the change: %d %v %v", n, err, p.pool("up2", "a"))
	}
	// A pool gone from the tree is deleted where it was and its key
	// forgotten; the key store refusing the forget is the reconciler's
	// error with the deletion placed all the same, the key kept for the
	// next pass to forget.
	if _, err := ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test", Acknowledge: []config.Impact{config.EntityDisruptive}}, func(tree *config.Tree) error {
		return tree.Delete(config.MustParsePath("/nat/pools/pool[name=b]"))
	}); err != nil {
		t.Fatal(err)
	}
	tree, _ = ds.Running()
	j.refuse = errors.New("disk full")
	if n, err := r.Reconcile(context.Background(), tree); err == nil || !strings.Contains(err.Error(), "pool b: forget its key") || n != 1 || p.pool("up1", "b") != nil || !keys.Set("b") {
		t.Fatalf("forget refused: %d %v, key set %v", n, err, keys.Set("b"))
	}
	j.refuse = nil
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n != 0 || p.pool("up1", "a") == nil || keys.Set("b") || len(j.live(journalv1.Kind_KIND_NAT_POOL)) != 1 {
		t.Fatalf("after the deletion: %d %v, key set %v", n, err, keys.Set("b"))
	}
	// up2 associates without the CP-centric mode: its pool is deleted
	// nowhere and placed nowhere; the error names it; up1 is untouched.
	gated := newFakePlacer(map[string]*upv1.Capabilities{"up1": {NatModes: []upv1.NatMode{upv1.NatMode_NAT_MODE_CP_CENTRIC}}, "up2": {NatModes: []upv1.NatMode{upv1.NatMode_NAT_MODE_UP_CENTRIC}}})
	r = nat.Registration(gated, keys, nat.NewRecorder(slog.Default()), nil, nil).Reconcilers[0]
	n, err = r.Reconcile(context.Background(), tree)
	if err == nil || !strings.Contains(err.Error(), "user-plane up2 does not advertise nat_mode CP_CENTRIC") || n != 2 {
		t.Fatalf("gated: %d %v", n, err)
	}
	if gated.pool("up1", "a") == nil || gated.pool("up2", "a") != nil {
		t.Fatalf("gated placed %v", gated.placed)
	}
	// An empty tree converges on a UP without the mode: nothing to
	// refuse.
	empty := startWith(t, newFakePlacer(nil), nat.NewKeys(newMemJournal())).Datastore()
	mustCommit(t, empty, base)
	tree, _ = empty.Running()
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n != 2 {
		t.Fatalf("an empty tree: %d %v", n, err)
	}
	// A pool whose key cannot be journaled is refused by name before
	// anything is placed (the empty tree above forgot every key, so a's
	// is the first asked again); a user plane refusing the placement is
	// named with the pool's.
	mustCommit(t, ds, pools(pool("c", 3, block1024, outside("192.0.2.0/24"))))
	tree, _ = ds.Running()
	j.refuse = errors.New("disk full")
	if _, err := r.Reconcile(context.Background(), tree); err == nil || !strings.Contains(err.Error(), "pool a: port key") {
		t.Fatalf("key refused: %v", err)
	}
	j.refuse = nil
	gated.fail = errors.New("the user plane is away")
	if _, err := r.Reconcile(context.Background(), tree); err == nil || !strings.Contains(err.Error(), `place on "up1"`) {
		t.Fatalf("placement refused: %v", err)
	}
}

// CGN-40, CGN-67 (design/cgnat.md "The key store"): the key is
// generated once, journaled once and the same on every ask; a replay
// restores it without a new record; a forgotten pool has none; a
// refused append keeps nothing.
func TestPoolKeyGeneratedOnceAndJournaled(t *testing.T) {
	j := newMemJournal()
	k := nat.NewKeys(j)
	if k.Set("a") {
		t.Fatal("a key before the first ask")
	}
	k1, err := k.Key("a")
	if err != nil || k1 == 0 {
		t.Fatalf("first ask: %d %v", k1, err)
	}
	k2, err := k.Key("a")
	if err != nil || k2 != k1 || j.appends != 1 || !k.Set("a") {
		t.Fatalf("second ask: %d %v, appends %d", k2, err, j.appends)
	}
	rec := j.live(journalv1.Kind_KIND_NAT_POOL)["a"].GetNatPool()
	if rec.GetName() != "a" || rec.GetPortKey() != k1 || rec.GetCreatedAt() == nil {
		t.Fatalf("record %v", rec)
	}
	restored := nat.NewKeys(j)
	if err := restored.Restore(); err != nil {
		t.Fatal(err)
	}
	if k3, err := restored.Key("a"); err != nil || k3 != k1 || j.appends != 1 {
		t.Fatalf("restored: %d %v, appends %d", k3, err, j.appends)
	}
	if err := restored.Forget("a"); err != nil || restored.Set("a") || len(j.live(journalv1.Kind_KIND_NAT_POOL)) != 0 {
		t.Fatalf("forget: %v, set %v", err, restored.Set("a"))
	}
	again := nat.NewKeys(j)
	if err := again.Restore(); err != nil || again.Set("a") {
		t.Fatalf("after the deletion: %v, set %v", err, again.Set("a"))
	}
	j.refuse = errors.New("journal down")
	if _, err := again.Key("b"); err == nil || !strings.Contains(err.Error(), "journal down") || again.Set("b") {
		t.Fatalf("refused append: %v, set %v", err, again.Set("b"))
	}
}

// ADR 0139: what an operator has to say of a pool is its addresses and its
// blocks. The user plane sizes it (0 on the wire), and a subscriber's limit is
// 2000.
func TestAPoolNeedsNoSessionNumbers(t *testing.T) {
	ds := start(t)
	mustCommit(t, ds, base)
	if err := commit(t, ds, `{"nat": {"pools": {"pool": [{"config": {"name": "a", "id": 1, "outside-network-instance": "default", "block-size": 1024}`+
		inside("100.64.0.0/24", "default")+`, "outside-prefixes": {"outside-prefix": [{"config": {"prefix": "203.0.113.0/30"}}]}}]}}}`); err != nil {
		t.Fatal(err)
	}
	tree, _ := ds.Running()
	ps, err := nat.Pools(tree)
	if err != nil || ps["a"].Entity.GetMaxSessions() != 0 || ps["a"].Entity.GetMaxSessionsPerSubscriber() != 2000 {
		t.Fatalf("%v %v", ps["a"].Entity, err)
	}
}
