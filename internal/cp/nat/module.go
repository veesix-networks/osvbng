// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package nat owns the nat root of the configuration tree (ADR 0062;
// context/design/cgnat.md "The nat component"): the CGNAT pools a
// service profile names, the profile's nat container, the pool's state
// and the subscriber's nat counters. It is a config component in the
// ADR 0019 shape with verifiers, a classifier and one reconciler, and,
// unlike qos, it holds per-session state of its own: the port blocks
// the allocator (allocator.go) hands every translated subscriber under
// TR-459.2's CP-centric model (3.3.1), and the per-pool port choice
// key (keys.go) the user planes pick an outside port with.
//
// Resilience contract (rule 10): a pool reaches every UP whose tree
// names an instance the pool names, so the backup of a group holds the
// pool exactly as the active does; the blocks are journal records (ADR
// 0022) a CP replica restores on failover while the UPs keep
// translating; the pool's outside prefixes are the group's SrgPrefix
// list beside ipam's (access.groupPrefixes), so the switchover moves
// the advertisement and nothing of what either member holds.
package nat

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

//go:embed yang/osvbng-nat.yang
var natYANG string

// Module is the nat YANG module as loaded into the schema.
var Module = config.Module{Name: "osvbng-nat", YANG: natYANG}

// Placer is what the reconciler renders into (cp.Server), the shape the
// qos reconciler takes: the placed entities per UP, the apply, and the
// capability view the CP-centric gate reads (ADR 0062 point 8).
type Placer interface {
	PlacedEntities(logicalUP string) []*upv1.Entity
	ApplyTo(logicalUP string, upserts []*upv1.Entity, deletions []*upv1.Deletion) (uint64, error)
	// Capabilities is what an associated UP advertised; false while the
	// UP has not associated, in which case the gate lets the placement
	// through and the UP's apply result says the rest.
	Capabilities(logicalUP string) (*upv1.Capabilities, bool)
}

// Registration is what main hands the config component. No State: the
// allocator's provider (state.go) is added once the allocator exists,
// after the journal, and the subscriber's nat block is the pipeline's
// (design/cgnat.md "The counters and the operational state"). The
// recorder writes rfc7422 3's configuration record on the commits that
// change a deterministic pool (record.go). The exporter and the static
// store (vbng #458) are optional: a test of another module's schema
// passes nil and gets the pools alone.
func Registration(p Placer, k *Keys, rec *Recorder, x *Exporter, s *Static) config.Registration {
	r := config.Registration{
		Component: "nat",
		Modules:   []config.Module{Module},
		Verifiers: map[string]config.Verifier{
			"nat-pool":            verifyPools,
			"nat-service-profile": verifyServiceProfiles,
			"nat-logging":         verifyLogging,
		},
		Classifiers: []config.Classifier{classify},
		Reconcilers: []config.Reconciler{&reconciler{placer: p, keys: k, rec: rec}},
	}
	if x != nil {
		r.Reconcilers = append(r.Reconcilers, &loggingReconciler{exporter: x, recorder: rec})
	}
	if s == nil {
		s = NewStatic()
	}
	r.Verifiers["nat-static-mapping"] = s.verify
	r.Reconcilers = append(r.Reconcilers, &staticReconciler{s: s})
	return r
}

// StateProvider serves /nat/logging's collector state.
func (x *Exporter) StateProvider() config.StateProvider { return loggingProvider{x: x} }

var (
	root          = config.MustParsePath("/nat")
	smPath        = config.MustParsePath("/subscriber-management")
	accessPath    = config.MustParsePath("/access")
	instancesPath = config.MustParsePath("/network-instances")
)

// The running tree's nat root, as plain JSON decodes it (identityrefs
// as bare names or prefixed, defaults materialised).
type tree struct {
	Pools struct {
		Pool []poolEntry `json:"pool"`
	} `json:"pools"`
}

type poolEntry struct {
	Config         poolConfig `json:"config"`
	InsidePrefixes struct {
		InsidePrefix []struct {
			Config struct {
				Prefix          string `json:"prefix"`
				NetworkInstance string `json:"network-instance"`
			} `json:"config"`
		} `json:"inside-prefix"`
	} `json:"inside-prefixes"`
	OutsidePrefixes struct {
		OutsidePrefix []struct {
			Config struct {
				Prefix   string   `json:"prefix"`
				Excluded []string `json:"excluded"`
			} `json:"config"`
		} `json:"outside-prefix"`
	} `json:"outside-prefixes"`
	Timeouts struct {
		Config struct {
			UDP            uint32 `json:"udp"`
			TCPEstablished uint32 `json:"tcp-established"`
			TCPTransitory  uint32 `json:"tcp-transitory"`
			ICMP           uint32 `json:"icmp"`
		} `json:"config"`
	} `json:"timeouts"`
	Deterministic struct {
		Config struct {
			// The two leaves with a default decode as values (0 and
			// SEQUENTIAL are the defaults the schema materialises);
			// max-ports has none and its absence means S.
			DynamicFactor uint32  `json:"dynamic-factor"`
			MaxPorts      *uint32 `json:"max-ports"`
			Algorithm     string  `json:"algorithm"`
		} `json:"config"`
	} `json:"deterministic"`
	NoTranslateDestinations struct {
		Destination []struct {
			Config struct {
				Prefix    string `json:"prefix"`
				PortStart uint32 `json:"port-start"`
				PortEnd   uint32 `json:"port-end"`
			} `json:"config"`
		} `json:"destination"`
	} `json:"no-translate-destinations"`
}

type poolConfig struct {
	Name                     string `json:"name"`
	ID                       uint32 `json:"id"`
	Mode                     string `json:"mode"`
	OutsideNetworkInstance   string `json:"outside-network-instance"`
	BlockSize                uint32 `json:"block-size"`
	MaxBlocksPerSubscriber   uint32 `json:"max-blocks-per-subscriber"`
	MaxSessionsPerSubscriber uint32 `json:"max-sessions-per-subscriber"`
	SessionRateLimit         uint32 `json:"session-rate-limit"`
	MaxSessions              uint32 `json:"max-sessions"`
	PortReuseTimeout         uint32 `json:"port-reuse-timeout"`
	PortRangeStart           uint32 `json:"port-range-start"`
	PortRangeEnd             uint32 `json:"port-range-end"`
	Filtering                string `json:"filtering"`
	UtilisationAlarmPercent  uint32 `json:"utilisation-alarm-percent"`
	ResilienceGroup          string `json:"resilience-group"`
	ActivePolicy             string `json:"active-policy"`
	BackupPolicy             string `json:"backup-policy"`
}

func decode(t *config.Tree) (tree, error) {
	var cfg tree
	// The module is compiled in and the path is its own: an absent root
	// is no pools, a schema without the module (another component's
	// test, which reads the pools through access.groupPrefixes) is no
	// pools too, and any other decode failure would be a schema the
	// loader refused.
	if err := t.Decode(root, &cfg); err != nil && !errors.Is(err, config.ErrNoNode) && !errors.Is(err, config.ErrNoSchemaNode) { // covskip: the only decode failures on this path are the two handled here
		return cfg, err
	}
	// The tree lists entries in its own order; name order makes every
	// refusal and every placement stable across commits.
	slices.SortFunc(cfg.Pools.Pool, func(a, b poolEntry) int { return strings.Compare(a.Config.Name, b.Config.Name) })
	return cfg, nil
}

// What the verifier and the reconciler read beside the pools: the
// groups with their gateway addresses and members, and the instances
// with their interfaces' UPs and addresses. Decoded by path (ipam's
// precedent: the access package imports this one for groupPrefixes, so
// it cannot be imported here).
type accessConfig struct {
	ResilienceGroups struct {
		ResilienceGroup []struct {
			Config struct {
				Name               string   `json:"name"`
				GatewayIpv4Address []string `json:"gateway-ipv4-address"`
			} `json:"config"`
			Members struct {
				Member []struct {
					Config struct {
						UserPlane string `json:"user-plane"`
					} `json:"config"`
				} `json:"member"`
			} `json:"members"`
		} `json:"resilience-group"`
	} `json:"resilience-groups"`
}

type instancesConfig struct {
	NetworkInstance []struct {
		Config struct {
			Name string `json:"name"`
		} `json:"config"`
		Interfaces struct {
			Interface []struct {
				Config struct {
					ID          string   `json:"id"`
					UserPlane   string   `json:"user-plane"`
					Ipv4Address []string `json:"ipv4-address"`
				} `json:"config"`
			} `json:"interface"`
		} `json:"interfaces"`
	} `json:"network-instance"`
}

// identity reports whether a lexical names the identity, prefixed by
// its module or not.
func identity(lexical, name string) bool {
	return lexical == name || strings.HasSuffix(lexical, ":"+name)
}

// Pool is one committed pool as the pipeline, the allocator and the
// access reconciler read it: the contract's entity without its key
// (the reconciler fills PortKey from the key store), the instances it
// names, its bypass set, and the allocator's shape.
type Pool struct {
	Name string
	// Entity is the NatPool as the contract carries it, PortKey 0.
	Entity *upv1.NatPool
	// Instances is every network instance the pool names, the outside
	// one and every inside prefix's, "" for the default instance.
	Instances map[string]bool
	// Bypass is the pool's no-translate destinations, nil when none.
	Bypass *upv1.NatBypass
	// Addresses is the usable outside addresses, prefix then address
	// order, the excluded ones left out; Excluded the excluded list as
	// configured, for the deterministic record.
	Addresses []netip.Addr
	Excluded  []string
	// The block shape: block i of an address is PortRangeStart +
	// i*BlockSize to +BlockSize-1, BlocksPerAddress of them, MaxBlocks
	// per subscriber (under DETERMINISTIC the range and its overflow
	// blocks). FirstDynamicBlock is the first block the PBA allocator
	// may hand out: 0 under PBA, the dynamic range's first block under
	// DETERMINISTIC (the blocks below it are the deterministic ranges).
	BlockSize, BlocksPerAddress, MaxBlocks int
	PortRangeStart                         int
	FirstDynamicBlock                      int
	// Det is the deterministic shape (deterministic.go), nil under PBA.
	Det *detShape
	// AlarmPercent is utilisation-alarm-percent, 0 for no alarm.
	AlarmPercent int
	// PortReuseTimeout is how long a released block rests before the
	// allocator hands it out again (rfc6888 REQ-8 at the CP).
	PortReuseTimeout time.Duration
	// The group that advertises the outside prefixes with its policies
	// (ADR 0062 point 14), "" when nobody does.
	ResilienceGroup, ActivePolicy, BackupPolicy string
}

// The schema's defaults for the leaves whose container may be absent
// from the tree (a non-presence container the operator never wrote has
// no node to materialise them on).
const (
	defaultUDP            = 300
	defaultTCPEstablished = 7440
	defaultTCPTransitory  = 240
	defaultICMP           = 60
	defaultPortRangeStart = 1024
	defaultPortRangeEnd   = 65535
	defaultPortReuse      = 120
	defaultMaxBlocks      = 1
)

func orDefault(v, d uint32) uint32 {
	if v == 0 {
		return d
	}
	return v
}

// Pools is the committed pool list by name. The pipeline's view reads
// it per generation, the allocator per generation, the reconciler per
// commit, access for the groups' prefixes. The verifier accepted the
// tree, so every prefix and address parses.
func Pools(t *config.Tree) (map[string]*Pool, error) {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the marked way
		return nil, err
	}
	defaultInstance, err := netinst.DefaultInstance(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return nil, err
	}
	instanceOf := func(name string) string {
		if name == defaultInstance {
			return ""
		}
		return name
	}
	out := make(map[string]*Pool, len(cfg.Pools.Pool))
	for _, p := range cfg.Pools.Pool {
		c := p.Config
		e := &upv1.NatPool{
			Id: c.Name, Mode: upv1.NatPool_MODE_PBA, Filtering: upv1.NatPool_FILTERING_ENDPOINT_INDEPENDENT,
			BlockSize: c.BlockSize, MaxBlocksPerSubscriber: orDefault(c.MaxBlocksPerSubscriber, defaultMaxBlocks),
			MaxSessionsPerSubscriber: c.MaxSessionsPerSubscriber,
			PortRangeStart:           orDefault(c.PortRangeStart, defaultPortRangeStart),
			PortRangeEnd:             orDefault(c.PortRangeEnd, defaultPortRangeEnd),
			PortReuseTimeoutSeconds:  c.PortReuseTimeout,
			Timeouts: &upv1.NatPool_Timeouts{
				UdpSeconds:            orDefault(p.Timeouts.Config.UDP, defaultUDP),
				TcpEstablishedSeconds: orDefault(p.Timeouts.Config.TCPEstablished, defaultTCPEstablished),
				TcpTransitorySeconds:  orDefault(p.Timeouts.Config.TCPTransitory, defaultTCPTransitory),
				IcmpSeconds:           orDefault(p.Timeouts.Config.ICMP, defaultICMP),
			},
			OutsideNetworkInstance: instanceOf(c.OutsideNetworkInstance),
			NatInstanceId:          c.ID, MaxSessions: c.MaxSessions, SessionRateLimit: c.SessionRateLimit,
		}
		if identity(c.Mode, "DETERMINISTIC") {
			e.Mode = upv1.NatPool_MODE_DETERMINISTIC
		}
		if identity(c.Filtering, "ADDRESS_DEPENDENT") {
			e.Filtering = upv1.NatPool_FILTERING_ADDRESS_DEPENDENT
		}
		if e.Mode == upv1.NatPool_MODE_DETERMINISTIC {
			d := p.Deterministic.Config
			e.Deterministic = &upv1.NatPool_Deterministic{DynamicFactor: d.DynamicFactor, Algorithm: orSequential(d.Algorithm)}
			if d.MaxPorts != nil {
				e.Deterministic.MaxPorts = *d.MaxPorts
			}
		}
		pool := &Pool{Name: c.Name, Entity: e, Instances: map[string]bool{e.OutsideNetworkInstance: true},
			BlockSize: int(c.BlockSize), MaxBlocks: int(e.MaxBlocksPerSubscriber), PortRangeStart: int(e.PortRangeStart),
			PortReuseTimeout: time.Duration(c.PortReuseTimeout) * time.Second, AlarmPercent: int(c.UtilisationAlarmPercent),
			ResilienceGroup: c.ResilienceGroup, ActivePolicy: c.ActivePolicy, BackupPolicy: c.BackupPolicy}
		// The port-reuse-timeout default is 120 and 0 is a value the
		// operator may choose (no rest), so the decode's 0 is kept only
		// when the leaf is in the tree; the config container always is
		// with the pool, so the default is materialised there.
		if c.BlockSize > 0 {
			pool.BlocksPerAddress = int(e.PortRangeEnd-e.PortRangeStart+1) / int(c.BlockSize)
		}
		for _, ip := range p.InsidePrefixes.InsidePrefix {
			inst := instanceOf(ip.Config.NetworkInstance)
			e.InsidePrefixesV2 = append(e.InsidePrefixesV2, &upv1.NatPool_InsidePrefix{Prefix: ip.Config.Prefix, NetworkInstance: inst})
			pool.Instances[inst] = true
		}
		for _, op := range p.OutsidePrefixes.OutsidePrefix {
			e.OutsidePrefixes = append(e.OutsidePrefixes, op.Config.Prefix)
			pool.Addresses = append(pool.Addresses, usable(op.Config.Prefix, op.Config.Excluded)...)
			pool.Excluded = append(pool.Excluded, op.Config.Excluded...)
		}
		if e.Mode == upv1.NatPool_MODE_DETERMINISTIC {
			// The verifier accepted the tree, so the derivation holds; a
			// shape it refused never reaches a generation.
			if det, err := deriveDet(detVariablesOf(p, pool)); err == nil { // covskip: the verifier refused every shape the derivation refuses
				pool.Det = det
				pool.FirstDynamicBlock = det.firstDynamicBlock
				pool.MaxBlocks = 1 + det.overflowBlocks
				// The UP bounds a mapping's blocks by the pool's
				// max_blocks_per_subscriber (cgnat_mapping_upsert refuses
				// more), so the entity carries the range plus the
				// overflow blocks M allows, not the PBA leaf the schema
				// defaulted (its description says it is not read here).
				e.MaxBlocksPerSubscriber = uint32(pool.MaxBlocks)
			}
		}
		for _, d := range p.NoTranslateDestinations.Destination {
			if pool.Bypass == nil {
				pool.Bypass = &upv1.NatBypass{Id: c.Name, PoolId: c.Name}
			}
			pool.Bypass.Destinations = append(pool.Bypass.Destinations, &upv1.NatBypass_Destination{
				Prefix: d.Config.Prefix, PortStart: d.Config.PortStart, PortEnd: d.Config.PortEnd})
		}
		out[c.Name] = pool
	}
	return out, nil
}

func orSequential(a string) string {
	if a == "" {
		return "SEQUENTIAL"
	}
	return a
}

// detVariablesOf is the deterministic derivation's input from a decoded
// pool whose Addresses, BlockSize and PortRangeStart are set: the
// variables of rfc7422 2 and the pool leaves they are read against.
// Shared by the verifier (on the candidate) and Pools (on the running
// generation), so both derive the same shape.
func detVariablesOf(p poolEntry, pool *Pool) detVariables {
	v := detVariables{name: pool.Name, dynamicFactor: p.Deterministic.Config.DynamicFactor, maxPorts: p.Deterministic.Config.MaxPorts,
		algorithm: p.Deterministic.Config.Algorithm, blockSize: pool.BlockSize, portRangeStart: pool.PortRangeStart,
		portRangeEnd: int(pool.Entity.GetPortRangeEnd()), usableOutsideAddrs: len(pool.Addresses),
		utilisationAlarmSet: pool.AlarmPercent > 0}
	for _, ip := range pool.Entity.GetInsidePrefixesV2() {
		if pfx, err := netip.ParsePrefix(ip.GetPrefix()); err == nil {
			v.insidePrefixes = append(v.insidePrefixes, detPrefix{instance: ip.GetNetworkInstance(), prefix: pfx})
		}
	}
	return v
}

// usable is every address of the prefix less the excluded ones, in
// address order. Every address of an outside prefix is a NAT address
// (the prefix is routed to the UP, not a LAN with a network and a
// broadcast address); an operator who wants one kept out excludes it
// (rule 8a: nothing is derived).
func usable(prefix string, excluded []string) []netip.Addr {
	pfx, err := netip.ParsePrefix(prefix)
	if err != nil { // covskip: vt:ipv4-prefix admits only what ParsePrefix parses
		return nil
	}
	skip := map[netip.Addr]bool{}
	for _, x := range excluded {
		if a, err := netip.ParseAddr(x); err == nil {
			skip[a] = true
		}
	}
	pfx = pfx.Masked()
	var out []netip.Addr
	for a := pfx.Addr(); pfx.Contains(a); a = a.Next() {
		if !skip[a] {
			out = append(out, a)
		}
	}
	return out
}

// ProfilePools is each service profile's nat pool name by profile name
// (the osvbng-nat augment's nat/config/pool), "" for a profile whose
// sessions are not translated; what the pipeline's services stage
// resolves the session's pool from (ADR 0062 point 8).
func ProfilePools(t *config.Tree) (map[string]string, error) {
	var sm struct {
		ServiceProfiles struct {
			ServiceProfile []struct {
				Config struct {
					Name string `json:"name"`
				} `json:"config"`
				Nat struct {
					Config struct {
						Pool string `json:"pool"`
					} `json:"config"`
				} `json:"nat"`
			} `json:"service-profile"`
		} `json:"service-profiles"`
	}
	if err := t.Decode(smPath, &sm); err != nil && !errors.Is(err, config.ErrNoNode) { // covskip: the only decode failure on a schema path is the absent node handled here
		return nil, err
	}
	out := make(map[string]string, len(sm.ServiceProfiles.ServiceProfile))
	for _, s := range sm.ServiceProfiles.ServiceProfile {
		out[s.Config.Name] = s.Nat.Config.Pool
	}
	return out, nil
}

// verifyPools (osvbng:validate "nat-pool") refuses at commit what the
// types do not and what could never translate (design/cgnat.md "What
// the verifier refuses at commit", first and third sections): a
// deterministic leaf beyond its default under PBA (a value that would
// be ignored is a contradiction, ADR 0062 point 2), a deterministic
// pool whose variables contradict (deterministic.go: no inside prefix,
// a ratio leaving no whole block, D and M at odds, the alarm with no
// dynamic range), a block that does not tile the port range (TR-459.2
// Appendix I), an id or an outside address two pools would both claim,
// an outside prefix holding a gateway or an interface address the DPO
// would shadow, an excluded address outside its prefix or an exclusion
// that leaves nothing, an inside prefix naming no instance, a
// no-translate destination inside an outside prefix or with half a
// port range, and osvbng-ipam's binding rule: a group's outside instance
// runs BGP on every member, a policy rides a group. The leafrefs refuse
// the rest (an unknown group, policy or pool). Two pools may share an
// inside prefix in one instance (Brandon, 2026-11-23).
func verifyPools(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the marked way
		return err
	}
	if len(cfg.Pools.Pool) == 0 {
		return nil
	}
	defaultInstance, err := netinst.DefaultInstance(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return err
	}
	var acc accessConfig
	if err := t.Decode(accessPath, &acc); err != nil { // covskip: the path is a compiled-in module's
		return err
	}
	var instances instancesConfig
	if err := t.Decode(instancesPath, &instances); err != nil { // covskip: the path is a compiled-in module's
		return err
	}
	bgpUPs, err := routing.BgpUserPlanes(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return err
	}
	groupMembers := map[string][]string{}
	for _, g := range acc.ResilienceGroups.ResilienceGroup {
		for _, m := range g.Members.Member {
			groupMembers[g.Config.Name] = append(groupMembers[g.Config.Name], m.Config.UserPlane)
		}
	}
	instanceOf := func(name string) string {
		if name == "" {
			return defaultInstance
		}
		return name
	}
	type owned struct {
		pool   string
		prefix netip.Prefix
	}
	var outside []owned
	inside := map[string][]owned{} // instance -> prefixes
	ids := map[uint32]string{}
	known := map[string]bool{}
	for _, ni := range instances.NetworkInstance {
		known[ni.Config.Name] = true
	}
	for _, p := range cfg.Pools.Pool {
		c := p.Config
		deterministic := identity(c.Mode, "DETERMINISTIC")
		// The schema materialises dynamic-factor 0 and algorithm
		// SEQUENTIAL as defaults under either mode; a value beyond the
		// defaults under PBA would be ignored, which is a contradiction
		// (ADR 0062 point 2, the username-format stance).
		if d := p.Deterministic.Config; !deterministic && (d.DynamicFactor != 0 || d.MaxPorts != nil || (d.Algorithm != "" && d.Algorithm != "SEQUENTIAL")) {
			return fmt.Errorf("pool %s: a deterministic leaf is set under mode PBA, a value that would be ignored (ADR 0062 point 2)", c.Name)
		}
		start, end := orDefault(c.PortRangeStart, defaultPortRangeStart), orDefault(c.PortRangeEnd, defaultPortRangeEnd)
		if end < start {
			return fmt.Errorf("pool %s: port-range-end %d is below port-range-start %d", c.Name, end, start)
		}
		if c.BlockSize == 0 || (end-start+1)%c.BlockSize != 0 {
			return fmt.Errorf("pool %s: block-size %d does not divide the port range %d-%d", c.Name, c.BlockSize, start, end)
		}
		if other, dup := ids[c.ID]; dup {
			return fmt.Errorf("pool %s: id %d is also pool %s's", c.Name, c.ID, other)
		}
		ids[c.ID] = c.Name
		outsideInstance := instanceOf(c.OutsideNetworkInstance)
		usableOutside := 0
		var ownOutside []netip.Prefix
		for _, op := range p.OutsidePrefixes.OutsidePrefix {
			pfx, err := netip.ParsePrefix(op.Config.Prefix)
			if err != nil { // covskip: vt:ipv4-prefix admits only what ParsePrefix parses
				return fmt.Errorf("pool %s: outside prefix %q: %w", c.Name, op.Config.Prefix, err)
			}
			pfx = pfx.Masked()
			ownOutside = append(ownOutside, pfx)
			for _, o := range outside {
				if o.prefix.Overlaps(pfx) {
					if o.pool == c.Name {
						return fmt.Errorf("pool %s: outside prefix %s overlaps its own %s", c.Name, pfx, o.prefix)
					}
					return fmt.Errorf("pool %s: outside prefix %s is also pool %s's", c.Name, pfx, o.pool)
				}
			}
			outside = append(outside, owned{c.Name, pfx})
			for _, g := range acc.ResilienceGroups.ResilienceGroup {
				for _, gw := range g.Config.GatewayIpv4Address {
					if a, err := netip.ParseAddr(gw); err == nil && pfx.Contains(a) {
						return fmt.Errorf("pool %s: outside prefix %s holds resilience-group %s's gateway address %s", c.Name, pfx, g.Config.Name, a)
					}
				}
			}
			for _, ni := range instances.NetworkInstance {
				if ni.Config.Name != outsideInstance {
					continue
				}
				for _, i := range ni.Interfaces.Interface {
					for _, addr := range i.Config.Ipv4Address {
						if ap, err := netip.ParsePrefix(addr); err == nil && pfx.Contains(ap.Addr()) {
							return fmt.Errorf("pool %s: outside prefix %s holds interface %s's address %s in network-instance %s", c.Name, pfx, i.Config.ID, ap.Addr(), ni.Config.Name)
						}
					}
				}
			}
			for _, x := range op.Config.Excluded {
				if a, err := netip.ParseAddr(x); err != nil || !pfx.Contains(a) {
					return fmt.Errorf("pool %s: excluded address %s is outside %s", c.Name, x, pfx)
				}
			}
			n := len(usable(op.Config.Prefix, op.Config.Excluded))
			if n == 0 {
				return fmt.Errorf("pool %s: the excluded addresses leave no usable address in %s", c.Name, pfx)
			}
			usableOutside += n
		}
		var detPrefixes []detPrefix
		for _, ip := range p.InsidePrefixes.InsidePrefix {
			pfx, err := netip.ParsePrefix(ip.Config.Prefix)
			if err != nil { // covskip: vt:ipv4-prefix admits only what ParsePrefix parses
				return fmt.Errorf("pool %s: inside prefix %q: %w", c.Name, ip.Config.Prefix, err)
			}
			pfx = pfx.Masked()
			// The instance is a list key and so a name, not a leafref
			// (the datastore keys through one leafref only): the
			// existence check the leafref would have made is this one.
			if !known[ip.Config.NetworkInstance] {
				return fmt.Errorf("pool %s: inside prefix %s names network-instance %q, which does not exist", c.Name, pfx, ip.Config.NetworkInstance)
			}
			inst := instanceOf(ip.Config.NetworkInstance)
			// Two pools may share an inside prefix in one instance
			// (Brandon, 2026-11-23, design/cgnat.md reading 1 of the
			// third section): the pool a session draws from is its
			// profile's or the Accept's (ADR 0062 point 8), never the
			// address's, issue 4's static mapping names its pool, and
			// the lab puts two pools over one subscriber subnet.
			inside[inst] = append(inside[inst], owned{c.Name, pfx})
			detPrefixes = append(detPrefixes, detPrefix{instance: inst, prefix: pfx})
		}
		// The no-translate destinations (rfc6888 REQ-6): a destination
		// inside the pool's outside prefixes would be hairpinned and
		// bypassed at once; a port range is both ends or neither, in
		// order; the plugin holds 32.
		if n := len(p.NoTranslateDestinations.Destination); n > 32 {
			return fmt.Errorf("pool %s: %d no-translate destinations, the user plane holds 32", c.Name, n)
		}
		for _, d := range p.NoTranslateDestinations.Destination {
			pfx, err := netip.ParsePrefix(d.Config.Prefix)
			if err != nil { // covskip: vt:ipv4-prefix admits only what ParsePrefix parses
				return fmt.Errorf("pool %s: no-translate destination %q: %w", c.Name, d.Config.Prefix, err)
			}
			for _, o := range ownOutside {
				if o.Overlaps(pfx.Masked()) {
					return fmt.Errorf("pool %s: no-translate destination %s overlaps outside prefix %s: a packet there is hairpinned, not bypassed", c.Name, pfx, o)
				}
			}
			if (d.Config.PortStart == 0) != (d.Config.PortEnd == 0) {
				return fmt.Errorf("pool %s: no-translate destination %s: port-start %d and port-end %d must both be set or both 0", c.Name, pfx, d.Config.PortStart, d.Config.PortEnd)
			}
			if d.Config.PortEnd < d.Config.PortStart {
				return fmt.Errorf("pool %s: no-translate destination %s: port-end %d is below port-start %d", c.Name, pfx, d.Config.PortEnd, d.Config.PortStart)
			}
		}
		if deterministic {
			// rfc7422 2 steps 1 and 2 on the candidate: the shape the
			// allocator will derive, refused here with the reason.
			if _, err := deriveDet(detVariables{name: c.Name, dynamicFactor: p.Deterministic.Config.DynamicFactor, maxPorts: p.Deterministic.Config.MaxPorts,
				algorithm: p.Deterministic.Config.Algorithm, blockSize: int(c.BlockSize), portRangeStart: int(start), portRangeEnd: int(end),
				insidePrefixes: detPrefixes, usableOutsideAddrs: usableOutside, utilisationAlarmSet: c.UtilisationAlarmPercent > 0}); err != nil {
				return err
			}
		}
		// A pool's group is what advertises its outside prefixes, and a
		// pool that names none is advertised by nothing of ours. That
		// is not a standalone mode (ADR 0149): the sessions that draw
		// from the pool are on circuits, whose ports are in a group.
		if c.ResilienceGroup == "" {
			if c.ActivePolicy != "" || c.BackupPolicy != "" {
				return fmt.Errorf("pool %s: a policy without a resilience-group advertises nothing", c.Name)
			}
			continue
		}
		for _, m := range groupMembers[c.ResilienceGroup] {
			if !slices.Contains(bgpUPs[outsideInstance], m) {
				return fmt.Errorf("pool %s: outside-network-instance %q runs no bgp on member %s of resilience-group %s, which would advertise the outside prefixes", c.Name, outsideInstance, m, c.ResilienceGroup)
			}
		}
	}
	return nil
}

// verifyServiceProfiles (osvbng:validate "nat-service-profile"): the
// pool a service profile names is a leafref, so a name no pool holds
// is the schema's refusal; the module names this verifier so the rule
// has an owner when the container grows a second leaf (design/cgnat.md
// "What the verifier refuses at commit").
func verifyServiceProfiles(t *config.Tree) error {
	_, err := ProfilePools(t)
	return err
}

// classify (design/cgnat.md "Impact classes"): max-sessions re-creates
// the per-worker session pools on every UP holding the pool (ADR 0062
// point 11), so its text says what the operator acknowledges; the
// outside instance, the block shape, the port range, the mode and the
// deterministic variables, an inside prefix joining or leaving (its
// instance is part of its key, so a changed instance is a leave and a
// join), an outside prefix leaving and the pool leaving invalidate the
// blocks allocated under the old shape, so they are disruptive for the
// pool; every other leaf (the timeouts, the filtering, the limits, the
// reuse timeout, the alarm, an outside prefix joining, a destination
// joining or leaving, the policies, the description) the UP takes in
// place on the upsert. An inside prefix joining a PBA pool changes no
// block, but the classifier sees the path alone and the acknowledgement
// is the honest answer for the deterministic pool it may be.
func classify(c config.Change) (config.Impact, string) {
	p := c.Path
	if len(p) < 3 || p[0].Name != "nat" || p[1].Name != "pools" || p[2].Name != "pool" {
		return config.Hitless, ""
	}
	entity := "pool " + p[2].Keys["name"]
	if len(p) == 3 && c.Op == config.ChangeDelete {
		return config.EntityDisruptive, entity
	}
	if len(p) == 5 && p[3].Name == "config" {
		switch p[4].Name {
		case "max-sessions":
			return config.EntityDisruptive, entity + ": max-sessions changes the per-worker session pools on every user plane: the pool's translation sessions are cleared and re-created by traffic, every flow resuming with the same outside port (ADR 0062 point 11)"
		case "outside-network-instance", "block-size", "port-range-start", "port-range-end", "mode":
			return config.EntityDisruptive, entity
		}
	}
	if len(p) == 5 && p[3].Name == "deterministic" && p[4].Name == "config" {
		return config.EntityDisruptive, entity
	}
	if len(p) == 6 && p[3].Name == "deterministic" && p[4].Name == "config" {
		return config.EntityDisruptive, entity
	}
	if len(p) == 5 && p[3].Name == "inside-prefixes" && p[4].Name == "inside-prefix" {
		return config.EntityDisruptive, entity
	}
	if len(p) == 5 && p[3].Name == "outside-prefixes" && p[4].Name == "outside-prefix" && c.Op == config.ChangeDelete {
		return config.EntityDisruptive, entity
	}
	return config.Hitless, ""
}

// The entity types the reconciler owns on a UP: what it diffs against
// and deletes when the tree no longer holds them.
const (
	poolType   = "nat_pool"
	bypassType = "nat_bypass"
)

type reconciler struct {
	placer Placer
	keys   *Keys
	rec    *Recorder
}

func (r *reconciler) Name() string  { return "nat-pools" }
func (r *reconciler) Priority() int { return 0 }

// Reconcile projects every pool as a NatPool entity carrying its port
// key, and its destinations as a NatBypass, to every user plane of the
// committed tree whose network instances hold one the pool names: the
// default instance is on every UP, an L3VRF on the UPs the tree gives
// an interface in it (netinst's interfaceConfig.UserPlane). The qos
// reconciler's diff shape: an unchanged entity sends nothing
// (CGN-99), one gone from the tree is deleted, and a pool gone from
// the tree loses its key (a re-created pool gets a new one: its blocks
// were released with it). A UP that has associated without
// NAT_MODE_CP_CENTRIC receives none and the component stays
// unconverged naming it (ADR 0057 point 7's shape); a UP that has not
// associated is placed and its apply result says the rest.
func (r *reconciler) Reconcile(_ context.Context, committed *config.Tree) (int, error) {
	pools, err := Pools(committed)
	if err != nil { // covskip: decode only fails in the marked way
		return 0, err
	}
	// rfc7422 3's record at the commit that changes a deterministic
	// pool's variables (record.go), before anything is placed: the
	// line is what applies from this generation on.
	if r.rec != nil {
		r.rec.Commit(pools)
	}
	names := sortedNames(pools)
	var errs []error
	for _, name := range r.keys.known() {
		if _, ok := pools[name]; !ok {
			if err := r.keys.Forget(name); err != nil {
				errs = append(errs, fmt.Errorf("pool %s: forget its key: %w", name, err))
			}
		}
	}
	entities := map[string][]*upv1.Entity{}
	for _, name := range names {
		p := pools[name]
		key, err := r.keys.Key(name)
		if err != nil {
			return 0, fmt.Errorf("pool %s: port key: %w", name, err)
		}
		e := proto.Clone(p.Entity).(*upv1.NatPool)
		e.PortKey = key
		entities[name] = append(entities[name], &upv1.Entity{Kind: &upv1.Entity_NatPool{NatPool: e}})
		if p.Bypass != nil {
			entities[name] = append(entities[name], &upv1.Entity{Kind: &upv1.Entity_NatBypass{NatBypass: p.Bypass}})
		}
	}
	ups, err := userplanes.Names(committed)
	if err != nil { // covskip: the user-planes decode only fails in its marked ways
		return 0, err
	}
	slices.Sort(ups)
	instancesByUP, err := instanceUPs(committed)
	if err != nil { // covskip: the path is a compiled-in module's
		return 0, err
	}
	applied := 0
	for _, up := range ups {
		var desired []*upv1.Entity
		for _, name := range names {
			for inst := range pools[name].Instances {
				if inst == "" || instancesByUP[inst][up] {
					desired = append(desired, entities[name]...)
					break
				}
			}
		}
		if len(desired) > 0 {
			if caps, known := r.placer.Capabilities(up); known && !slices.Contains(caps.GetNatModes(), upv1.NatMode_NAT_MODE_CP_CENTRIC) {
				errs = append(errs, fmt.Errorf("user-plane %s does not advertise nat_mode CP_CENTRIC; its nat pools are not placed", up))
				continue
			}
		}
		n, err := r.place(up, desired)
		applied += n
		if err != nil {
			return applied, err
		}
	}
	return applied, errors.Join(errs...)
}

// instanceUPs is, per non-default instance, the UPs the tree gives an
// interface in it (the default instance is every UP's and has no row).
func instanceUPs(t *config.Tree) (map[string]map[string]bool, error) {
	var instances instancesConfig
	if err := t.Decode(instancesPath, &instances); err != nil { // covskip: the path is a compiled-in module's
		return nil, err
	}
	defaultInstance, err := netinst.DefaultInstance(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return nil, err
	}
	out := map[string]map[string]bool{}
	for _, ni := range instances.NetworkInstance {
		if ni.Config.Name == defaultInstance {
			continue
		}
		ups := map[string]bool{}
		for _, i := range ni.Interfaces.Interface {
			if i.Config.UserPlane != "" {
				ups[i.Config.UserPlane] = true
			}
		}
		out[ni.Config.Name] = ups
	}
	return out, nil
}

func (r *reconciler) place(up string, desired []*upv1.Entity) (int, error) {
	type key struct{ typeName, id string }
	want := map[key]*upv1.Entity{}
	for _, e := range desired {
		typeName, id, _ := contract.EntityKey(e)
		want[key{typeName, id}] = e
	}
	have := map[key]*upv1.Entity{}
	for _, e := range r.placer.PlacedEntities(up) {
		typeName, id, _ := contract.EntityKey(e)
		if typeName == poolType || typeName == bypassType {
			have[key{typeName, id}] = e
		}
	}
	var upserts []*upv1.Entity
	var dels []*upv1.Deletion
	keys := make([]key, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b key) int {
		if c := strings.Compare(a.typeName, b.typeName); c != 0 {
			return c
		}
		return strings.Compare(a.id, b.id)
	})
	for _, k := range keys {
		if cur, ok := have[k]; !ok || !proto.Equal(cur, want[k]) {
			upserts = append(upserts, want[k])
		}
	}
	for k := range have {
		if _, ok := want[k]; !ok {
			dels = append(dels, &upv1.Deletion{EntityType: k.typeName, EntityId: k.id})
		}
	}
	if len(upserts) == 0 && len(dels) == 0 {
		return 0, nil
	}
	if _, err := r.placer.ApplyTo(up, upserts, dels); err != nil {
		return 0, fmt.Errorf("place on %q: %w", up, err)
	}
	return len(upserts) + len(dels), nil
}
