// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package netinst owns the network-instances root of the configuration
// tree (ADR 0030 shape, context/design/access-handover-and-srg.md):
// the default instance and the L3 VRFs, and the network-side
// interfaces that belong to them. Its reconciler renders them into Vrf
// and CoreInterface entities: a VRF is placed on every UP of the shard,
// an interface on the UP it names, or on every UP for a loopback that
// names none (ADR 0029).
//
// Resilience contract (rule 10): nothing here is group-specific; the
// same instances and interfaces exist on every member, which is what
// lets a session's forwarding state be installed on each of them.
package netinst

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"google.golang.org/protobuf/proto"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

//go:embed yang/osvbng-network-instances.yang
var netinstYANG string

// Module is the network-instances YANG module as loaded into the schema.
var Module = config.Module{Name: "osvbng-network-instances", YANG: netinstYANG}

// Placer is what the reconciler renders into (cp.Server), plus the
// capability view the MPLS gate reads (ADR 0057 point 7).
type Placer interface {
	PlacedEntities(logicalUP string) []*upv1.Entity
	PlacedUPs() []string
	ApplyTo(logicalUP string, upserts []*upv1.Entity, deletions []*upv1.Deletion) (uint64, error)
	// Capabilities is what an associated UP advertised; false while the
	// UP has not associated, in which case the gate lets the placement
	// through and the UP's apply result says the rest.
	Capabilities(logicalUP string) (*upv1.Capabilities, bool)
}

// Registration is what main hands the config component.
func Registration(p Placer) config.Registration {
	return config.Registration{
		Component: "network-instances",
		Modules:   []config.Module{Module},
		Verifiers: map[string]config.Verifier{
			"network-instance-type": verifyTypes,
			"interface-user-plane":  verifyInterfaces,
		},
		Classifiers: []config.Classifier{classify},
		Reconcilers: []config.Reconciler{&reconciler{placer: p}},
	}
}

// The instance types and interface kinds, as the tree encodes
// identities without the module prefix (EncodeJSON, plain JSON).
const (
	typeDefault = "DEFAULT_INSTANCE"
	typeL3VRF   = "L3VRF"
	// vrfDeviceName is IFNAMSIZ less its terminator, the longest name
	// a Linux device takes (internal/kernelnet DeviceName, which this
	// package cannot import: it is the user plane's).
	vrfDeviceName = 15
	kindLoopback  = "LOOPBACK"
	kindUplink    = "UPLINK"
)

// The running tree's network-instances subtree, as RFC 7951 JSON
// decodes it in the ADR 0030 shape.
type niConfig struct {
	NetworkInstance []instanceConfig `json:"network-instance"`
}

type instanceConfig struct {
	Config struct {
		Name        string `json:"name"`
		Type        string `json:"type"`
		Description string `json:"description"`
	} `json:"config"`
	Interfaces struct {
		Interface []interfaceConfig `json:"interface"`
	} `json:"interfaces"`
}

type interfaceConfig struct {
	Config struct {
		ID          string   `json:"id"`
		UserPlane   string   `json:"user-plane"`
		Type        string   `json:"type"`
		Port        string   `json:"port"`
		Vlan        uint32   `json:"vlan"`
		Ipv4Address []string `json:"ipv4-address"`
		Ipv6Address []string `json:"ipv6-address"`
		Mtu         uint32   `json:"mtu"`
		Enabled     *bool    `json:"enabled"`
		MplsEnabled bool     `json:"mpls-enabled"`
	} `json:"config"`
}

var root = config.MustParsePath("/network-instances")

func decode(t *config.Tree) (niConfig, error) {
	var cfg niConfig
	v, err := t.EncodeJSON(root, false, true)
	if errors.Is(err, config.ErrNoNode) {
		return cfg, nil
	}
	if err != nil { // covskip: the only EncodeJSON failure on a schema path is the absent node handled above
		return cfg, err
	}
	raw, err := json.Marshal(v)
	if err != nil { // covskip: a value the tree encoded always marshals back to JSON
		return cfg, err
	}
	return cfg, json.Unmarshal(raw, &cfg)
}

// Interfaces lists every interface id with its kind, what the access
// module's unnumbered verifier asks.
func Interfaces(t *config.Tree) (map[string]string, error) {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return nil, err
	}
	out := map[string]string{}
	for _, ni := range cfg.NetworkInstance {
		for _, i := range ni.Interfaces.Interface {
			out[i.Config.ID] = i.Config.Type
		}
	}
	return out, nil
}

// Names is every configured network instance's name, for the verifiers
// whose list keys name an instance without a leafref (the nat pool's
// inside prefixes, the group's advertised prefixes).
func Names(t *config.Tree) ([]string, error) {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return nil, err
	}
	var out []string
	for _, ni := range cfg.NetworkInstance {
		out = append(out, ni.Config.Name)
	}
	return out, nil
}

// DefaultInstance is the name of the DEFAULT_INSTANCE, empty when none
// is configured: what a pool that names no instance belongs to.
func DefaultInstance(t *config.Tree) (string, error) {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return "", err
	}
	for _, ni := range cfg.NetworkInstance {
		if ni.Config.Type == typeDefault {
			return ni.Config.Name, nil
		}
	}
	return "", nil
}

// verifyTypes (osvbng:validate "network-instance-type"): at most one
// DEFAULT_INSTANCE.
func verifyTypes(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	defaults := 0
	for _, ni := range cfg.NetworkInstance {
		if ni.Config.Type == typeDefault {
			defaults++
		}
		// An L3VRF is a VRF device of its own name in each user plane's
		// kernel, which the routing stack reads by that name, and Linux
		// holds a device's name to 15 bytes (IFNAMSIZ). The schema takes
		// 63, so a longer one committed and was then refused by every
		// user plane, with the instance in no table (osvbng #1079).
		// Never shortened here: two names could shorten to one.
		if name := ni.Config.Name; ni.Config.Type == typeL3VRF && len(name) > vrfDeviceName {
			return fmt.Errorf("network instance %s: an L3VRF's name is its kernel device's on every user plane, which Linux holds to %d bytes, and this one has %d", name, vrfDeviceName, len(name))
		}
	}
	if defaults > 1 {
		return fmt.Errorf("network-instances: %d instances of type DEFAULT_INSTANCE, at most one", defaults)
	}
	return nil
}

// verifyInterfaces (osvbng:validate "interface-user-plane"): an uplink
// names a port of one UP, so it must say which, and the port must be
// that UP's; a loopback may leave the UP out and is then placed
// shard-wide (ADR 0029). Interface ids are unique across instances,
// since circuits refer to them by id alone.
func verifyInterfaces(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	ports, err := userplanes.DecodePorts(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	mtus, err := userplanes.MTUs(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	seen := map[string]bool{}
	for _, ni := range cfg.NetworkInstance {
		for _, i := range ni.Interfaces.Interface {
			c := i.Config
			if seen[c.ID] {
				return fmt.Errorf("interface %s: id used in more than one network instance", c.ID)
			}
			seen[c.ID] = true
			switch c.Type {
			case kindUplink:
				if c.UserPlane == "" || c.Port == "" {
					return fmt.Errorf("interface %s: an UPLINK names its user-plane and port", c.ID)
				}
				if !slices.Contains(ports[c.Port], c.UserPlane) {
					return fmt.Errorf("interface %s: port %q is not a port of user-plane %q", c.ID, c.Port, c.UserPlane)
				}
				if err := verifyUplinkMTU(c.ID, c.Mtu, c.Vlan, mtus[c.Port][c.UserPlane]); err != nil {
					return err
				}
			case kindLoopback:
				if c.Port != "" || c.Vlan != 0 {
					return fmt.Errorf("interface %s: a LOOPBACK has no port or vlan", c.ID)
				}
			}
		}
	}
	return nil
}

// verifyUplinkMTU: an uplink's own mtu is an L3 MTU on its port, so a
// tagged one may not exceed the port's (the port drops the rest) and
// an untagged one, which is the port's own interface, may only repeat
// it: one interface cannot carry two MTUs, and a UP restarting could
// not tell which was meant (Brandon, 2026-11-06, ADR 0052 point 4).
// An unset mtu takes the port's.
func verifyUplinkMTU(id string, mtu, vlan, port uint32) error {
	switch {
	case mtu == 0:
		return nil
	case vlan == 0 && mtu != port:
		return fmt.Errorf("interface %s: an untagged UPLINK is its port's own interface, so its mtu %d must be the port's %d or unset", id, mtu, port)
	case mtu > port:
		return fmt.Errorf("interface %s: mtu %d is above its port's %d", id, mtu, port)
	}
	return nil
}

// classify: an instance rebind, or a different kind, port or tag,
// rebuilds the interface (addresses are removed and re-added,
// intended-state-and-recovery.md); addresses, MTU and admin state
// apply in place.
func classify(c config.Change) (config.Impact, string) {
	p := c.Path
	if len(p) >= 5 && p[0].Name == "network-instances" && p[2].Name == "interfaces" && p[4].Name == "config" {
		if len(p) == 5 {
			return config.EntityDisruptive, "interface " + p[3].Keys["id"]
		}
		switch p[5].Name {
		case "type", "port", "vlan", "user-plane":
			return config.EntityDisruptive, "interface " + p[3].Keys["id"]
		}
	}
	return config.Hitless, ""
}

var ownedTypes = map[string]bool{"vrf": true, "core_interface": true}

type reconciler struct{ placer Placer }

func (r *reconciler) Name() string  { return "sci-render" }
func (r *reconciler) Priority() int { return 0 }

// The ipoe profiles' modes and the circuits' bindings, read by path for
// the server CPRi's redirect rule (ADR 0039 point 3): the CoreInterface
// is this package's entity, and the ipoe package cannot be imported
// here (the same reason access.go reads the pools by path for the
// SrgPrefix: the dependency would run the wrong way).
type ipoeProfilesConfig struct {
	Profile []struct {
		Config struct {
			Name string `json:"name"`
			Mode string `json:"mode"`
		} `json:"config"`
		// The family enables (ADR 0040 point 3): a relaying profile
		// redirects the protocol of each family it serves.
		IPv4 *struct {
			Config struct {
				Enabled bool `json:"enabled"`
			} `json:"config"`
		} `json:"ipv4"`
		IPv6 *struct {
			Config struct {
				Enabled bool `json:"enabled"`
			} `json:"config"`
		} `json:"ipv6"`
	} `json:"profile"`
}

// pppProfilesConfig is the profiles of a frontend whose sessions are
// PPP links, with what the redirect rule reads of the shared ipv6
// grouping (osvbng-ppp; ADR 0106 points 1 and 3): a profile relays
// DHCPv6 when its ipv6 is enabled under RELAY or PROXY. It has no
// DHCPv4 to relay: IPv4 is IPCP's.
type pppProfilesConfig struct {
	Profile []struct {
		Config struct {
			Name string `json:"name"`
		} `json:"config"`
		IPv6 *struct {
			Config struct {
				Enabled bool   `json:"enabled"`
				Mode    string `json:"mode"`
			} `json:"config"`
		} `json:"ipv6"`
	} `json:"profile"`
}

// relaying is the profiles that relay DHCPv6, by name.
func (c pppProfilesConfig) relaying() map[string]bool {
	out := map[string]bool{}
	for _, p := range c.Profile {
		if p.IPv6 != nil && p.IPv6.Config.Enabled && (p.IPv6.Config.Mode == "RELAY" || p.IPv6.Config.Mode == "PROXY") {
			out[p.Config.Name] = true
		}
	}
	return out
}

type circuitsConfig struct {
	Circuits struct {
		Circuit []struct {
			Config struct {
				UnnumberedInterface string `json:"unnumbered-interface"`
				IpoeProfile         string `json:"ipoe-profile"`
				PppoeProfile        string `json:"pppoe-profile"`
				L2tpProfile         string `json:"l2tp-profile"`
			} `json:"config"`
		} `json:"circuit"`
	} `json:"circuits"`
}

var (
	ipoeProfilesPath  = config.MustParsePath("/subscriber-management/ipoe/profiles")
	pppoeProfilesPath = config.MustParsePath("/subscriber-management/pppoe/profiles")
	l2tpProfilesPath  = config.MustParsePath("/subscriber-management/l2tp/profiles")
	accessPath        = config.MustParsePath("/access")
)

// relayingInstances is, per network instance in which some circuit is
// bound to an ipoe profile whose mode is RELAY or PROXY (the instance
// of the circuit's unnumbered interface), the protocols to redirect:
// DHCPV4 when such a profile serves IPv4, DHCPV6 when one serves IPv6
// (ADR 0040 point 11). Every uplink of such an instance redirects the
// server-originated messages of those protocols to the CP (TR-459
// R-55, R-56 are per network instance and name both; ADR 0039 point
// 3). An absent subtree is an empty set, as every by-path decode here.
func relayingInstances(t *config.Tree, cfg niConfig) (map[string][]upv1.PuntProtocol, error) {
	// A schema assembled without the ipoe or the access module (a test
	// of this package alone) has nothing relaying; the CP compiles both
	// in, so there the paths always exist.
	var profiles ipoeProfilesConfig
	if err := t.Decode(ipoeProfilesPath, &profiles); err != nil && !errors.Is(err, config.ErrNoSchemaNode) { // covskip: the path is a compiled-in module's
		return nil, err
	}
	var circuits circuitsConfig
	if err := t.Decode(accessPath, &circuits); err != nil && !errors.Is(err, config.ErrNoSchemaNode) { // covskip: the path is a compiled-in module's
		return nil, err
	}
	relaying := map[string][2]bool{}
	for _, p := range profiles.Profile {
		if p.Config.Mode == "RELAY" || p.Config.Mode == "PROXY" {
			relaying[p.Config.Name] = [2]bool{p.IPv4 != nil && p.IPv4.Config.Enabled, p.IPv6 != nil && p.IPv6.Config.Enabled}
		}
	}
	instanceOf := map[string]string{}
	for _, ni := range cfg.NetworkInstance {
		for _, i := range ni.Interfaces.Interface {
			instanceOf[i.Config.ID] = ni.Config.Name
		}
	}
	// A circuit whose sessions are PPP links relays their in-band
	// DHCPv6 from the same interface (ADR 0106 point 3): its pppoe
	// profile's ipv6 mode, or its l2tp profile's on an LNS tunnel group.
	var pppoe, l2tp pppProfilesConfig
	if err := t.Decode(pppoeProfilesPath, &pppoe); err != nil && !errors.Is(err, config.ErrNoSchemaNode) { // covskip: the path is a compiled-in module's
		return nil, err
	}
	if err := t.Decode(l2tpProfilesPath, &l2tp); err != nil && !errors.Is(err, config.ErrNoSchemaNode) { // covskip: the path is a compiled-in module's
		return nil, err
	}
	pppoeRelaying, l2tpRelaying := pppoe.relaying(), l2tp.relaying()
	families := map[string][2]bool{}
	for _, c := range circuits.Circuits.Circuit {
		fam := relaying[c.Config.IpoeProfile]
		if pppoeRelaying[c.Config.PppoeProfile] || l2tpRelaying[c.Config.L2tpProfile] {
			fam[1] = true
		}
		if !fam[0] && !fam[1] {
			continue
		}
		if name, ok := instanceOf[c.Config.UnnumberedInterface]; ok {
			cur := families[name]
			families[name] = [2]bool{cur[0] || fam[0], cur[1] || fam[1]}
		}
	}
	out := map[string][]upv1.PuntProtocol{}
	for name, fam := range families {
		var protos []upv1.PuntProtocol
		if fam[0] {
			protos = append(protos, upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)
		}
		if fam[1] {
			protos = append(protos, upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV6)
		}
		if len(protos) > 0 {
			out[name] = protos
		}
	}
	return out, nil
}

func (r *reconciler) Reconcile(_ context.Context, committed *config.Tree) (int, error) {
	cfg, err := decode(committed)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return 0, err
	}
	relaying, err := relayingInstances(committed, cfg)
	if err != nil { // covskip: the by-path decodes only fail as decode does
		return 0, err
	}
	desired := map[string][]*upv1.Entity{"": nil}
	for _, ni := range cfg.NetworkInstance {
		vrfID := ""
		if ni.Config.Type == typeL3VRF {
			vrfID = ni.Config.Name
			desired[""] = append(desired[""], &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{
				Id: ni.Config.Name, Name: ni.Config.Name, Description: ni.Config.Description,
			}}})
		}
		for _, i := range ni.Interfaces.Interface {
			c := i.Config
			e := &upv1.CoreInterface{
				Id: c.ID, Name: c.ID, VrfId: vrfID, Mtu: c.Mtu,
				Ipv4Addresses: append([]string(nil), c.Ipv4Address...),
				Ipv6Addresses: append([]string(nil), c.Ipv6Address...),
				Enabled:       c.Enabled == nil || *c.Enabled,
				// ADR 0057 point 5: the leaf is the interface's, never
				// derived from LDP membership (v0 derived it from the
				// IGP's interface set and paid for it).
				MplsEnabled: c.MplsEnabled,
			}
			// Every interface of an instance is mirrored into the UP's
			// kernel (ADR 0038 point 7): the routing stack peers over
			// the uplinks, sources iBGP from the loopbacks and sees the
			// instance's connected routes. A UP with no routing stack
			// refuses the mirror by name.
			if c.Type == kindUplink {
				e.Kind = &upv1.CoreInterface_Uplink{Uplink: &upv1.CoreUplink{Port: c.Port, Vlan: c.Vlan, KernelMirror: true}}
				// The server CPRi's redirect rule (ADR 0039 point 3,
				// design/dhcpv4-relay-and-proxy.md; ADR 0040 point 11
				// for DHCPv6): a server's reply to the gateway arrives on
				// an uplink of the instance and is punted to the CP as a
				// core_interface arrival. Set on every uplink of a
				// relaying instance for the families its profiles serve,
				// the default instance included; never on a loopback,
				// nothing arrives there.
				if protos := relaying[ni.Config.Name]; len(protos) > 0 {
					e.PuntProtocols = append([]upv1.PuntProtocol(nil), protos...)
				}
			} else {
				e.Kind = &upv1.CoreInterface_Loopback{Loopback: &upv1.CoreLoopback{KernelMirror: true}}
			}
			desired[c.UserPlane] = append(desired[c.UserPlane], &upv1.Entity{Kind: &upv1.Entity_CoreInterface{CoreInterface: e}})
		}
	}
	for _, up := range r.placer.PlacedUPs() {
		if _, ok := desired[up]; !ok {
			desired[up] = nil
		}
	}
	ups := make([]string, 0, len(desired))
	for up := range desired {
		ups = append(ups, up)
	}
	slices.Sort(ups)
	// The shard-wide set (the "" key, first of the sorted names) holds
	// the Vrfs and each user plane's own set the interfaces bound into
	// them, and each set is its own batch on the wire. So what is new
	// goes shard-wide first, a Vrf before an interface in it, and what
	// is gone goes shard-wide last, the interface before its Vrf. One
	// pass did both for each set in turn: a network instance removed
	// with an interface still in it sent the Vrf's deletion first, the
	// user plane refused it ("still bound by a core interface") and
	// held the Vrf until the audit found it, seven seconds on the lab.
	applied := 0
	var errs []error
	gated := map[string]bool{}
	for _, up := range ups {
		if r.needsMpls(up, desired[up]) {
			errs = append(errs, fmt.Errorf("user-plane %s does not advertise mpls; its interfaces are not placed", up))
			gated[up] = true
			continue
		}
		n, err := r.place(up, desired[up], false)
		applied += n
		if err != nil {
			return applied, err
		}
	}
	for _, up := range slices.Backward(ups) {
		if gated[up] {
			continue
		}
		n, err := r.place(up, desired[up], true)
		applied += n
		if err != nil {
			return applied, err
		}
	}
	return applied, errors.Join(errs...)
}

// needsMpls is the capability gate of ADR 0057 point 7, the shape the
// routing reconciler's gate has (ADR 0038 point 3): true when the UP
// has associated, advertises no mpls and the desired entities hold an
// mpls-enabled interface, so none of its interfaces are placed and the
// component stays unconverged with the reason. A UP that has not
// associated is placed; its apply result decides. The shard-wide set
// (the "" key) names no UP and is never gated.
func (r *reconciler) needsMpls(up string, desired []*upv1.Entity) bool {
	caps, known := r.placer.Capabilities(up)
	if !known || caps.GetMpls() {
		return false
	}
	for _, e := range desired {
		if e.GetCoreInterface().GetMplsEnabled() {
			return true
		}
	}
	return false
}

// place brings one set, a user plane's or the shard-wide one, to the
// desired entities, in two calls: what is new or changed (removals
// false), and what is gone (removals true). Reconcile says why.
func (r *reconciler) place(up string, desired []*upv1.Entity, removals bool) (int, error) {
	want := map[string]*upv1.Entity{}
	for _, e := range desired {
		typeName, id, _ := contract.EntityKey(e)
		want[typeName+"/"+id] = e
	}
	have := map[string]*upv1.Entity{}
	for _, e := range r.placer.PlacedEntities(up) {
		typeName, id, _ := contract.EntityKey(e)
		if ownedTypes[typeName] {
			have[typeName+"/"+id] = e
		}
	}
	var upserts []*upv1.Entity
	var dels []*upv1.Deletion
	keys := make([]string, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if cur, ok := have[k]; !ok || !proto.Equal(cur, want[k]) {
			upserts = append(upserts, want[k])
		}
	}
	for k, e := range have {
		if _, ok := want[k]; !ok {
			typeName, id, _ := contract.EntityKey(e)
			dels = append(dels, &upv1.Deletion{EntityType: typeName, EntityId: id})
		}
	}
	if removals {
		upserts = nil
	} else {
		dels = nil
	}
	if len(upserts) == 0 && len(dels) == 0 {
		return 0, nil
	}
	if _, err := r.placer.ApplyTo(up, upserts, dels); err != nil {
		return 0, fmt.Errorf("place on %q: %w", up, err)
	}
	return len(upserts) + len(dels), nil
}
