// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// VXLAN terminators (ADR 0091 points 1 and 2; design/vxlan.md "The
// UP"). A VxlanTerminator is a VPP vxlan tunnel on osvbng-vpp's patched
// plugin whose decapsulated frames enter ethernet-input, registered as
// a parent under the terminator's id beside the ports. Everything that
// resolves a parent by name (a circuit's sub-interface, a group's
// logical ports and members, a punt's arrival, an inject) then treats
// it as a port, so IPoE, PPPoE and the LAC run inside one with no code
// of their own (VXL-9). An active group's virtual MAC reaches a circuit
// inside as bng_srg's secondary MAC on the circuit's sup hw (bng_srg.c
// vmac_ref), the tunnel's, which VPP's vxlan Ethernet interface takes
// as a port does, so ethernet-input accepts the subscribers' frames to
// it. The tunnel carries a tag with the terminator's id, as a circuit's
// sub-interface does, so a restarted agent finds it and the circuits on
// it before the mirror re-applies (ADR 0022).

// vxlanDecapEthernet is the decap next of osvbng-vpp's patch 0009 item 1:
// ethernet-input, index 2 for IPv4 and IPv6 alike. Stock VPP has only
// error-drop and l2-input and refuses it (INVALID_DECAP_NEXT).
const vxlanDecapEthernet = 2

// vxlanDefaultPort is the IANA port, the destination when the entity
// carries none (rfc7348 5).
const vxlanDefaultPort = 4789

// vxlanArgs is a tunnel as vxlan_add_del_tunnel_v3 takes it and
// vxlan_tunnel_v2_dump answers it: VPP's decap key (the remote, the
// local address, the local port, the encap table, the VNI), the port
// the encap sends to and the decap next. Comparable, so a re-assert
// compares it whole.
type vxlanArgs struct {
	// Src is the local address (the VTEP), Dst the remote, canonical.
	Src, Dst string
	// SrcPort is the port VPP receives on and keys the decap by (vxlan.h
	// vxlan4_tunnel_by_key, decap.c: the received datagram's
	// destination port), DstPort the one the encap sends to. Both are
	// the terminator's udp_port: a VTEP is reached on the port it sends
	// to, as rfc7348 5's one configurable port and a Linux VXLAN
	// device's dstport are.
	SrcPort, DstPort uint16
	// Table is the encap table, this node's number for the local
	// address's network instance (rule 5: it never leaves the driver).
	Table     uint32
	VNI       uint32
	DecapNext uint32
}

// terminator is one VXLAN terminator this VPP life holds: its tunnel's
// handle and the args it was made with or adoption read, the compare
// of a re-assert. The tunnel's MTU and admin state are its parent's,
// kept with the ports' (portMTU, observed).
type terminator struct {
	ID        string
	SwIfIndex uint32
	Tunnel    vxlanArgs
}

// vxlanEvpn is what the terminators learned by EVPN hold beside their
// entities (ADR 0091 points 3 and 4; design/vxlan.md "The dataplane"):
// the remote the agent gave each, the zero Addr for none, kept across
// re-applies and dataplane lives, and the entities applied, to rebuild
// a tunnel's args when only its remote changes. Its lock also serialises
// a terminator's apply and delete with SetVxlanRemote, which runs on the
// routing stack's callback.
type vxlanEvpn struct {
	mu       sync.Mutex
	remotes  map[string]netip.Addr
	entities map[string]*upv1.VxlanTerminator
}

// SetVxlanRemote gives a terminator learned by EVPN its remote, the
// zero Addr for none (EVPN-7, EVPN-8): one vxlan_tunnel_update of the
// held tunnel, the circuits and sessions inside kept (VXL-11), and no
// call when the tunnel has it already (rule 12). The remote is held by
// id, so a terminator applied later, or again in a new dataplane life,
// is made with it. A remote that is no unicast VTEP of the terminator's
// family is refused by name and not held.
func (d *Driver) SetVxlanRemote(id string, remote netip.Addr) error {
	d.evpn.mu.Lock()
	defer d.evpn.mu.Unlock()
	remote = remote.Unmap()
	vt := d.evpn.entities[id]
	if remote.IsValid() && vt != nil {
		if err := learnedRemoteFits(remote, vt); err != nil {
			return fmt.Errorf("vxlan_terminator %s: %w", id, err)
		}
	}
	if d.evpn.remotes == nil { // covskip: New makes the map and nothing sets it back to nil
		d.evpn.remotes = map[string]netip.Addr{}
	}
	d.evpn.remotes[id] = remote
	t, held := d.circuits.terminatorByID(id)
	if vt == nil || !held {
		return nil
	}
	want, _, err := d.vxlanWant(id, vt)
	if err != nil {
		return err
	}
	if t.Tunnel == want {
		return nil
	}
	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	if err := api.VxlanTunnelUpdate(ctx, t.SwIfIndex, want); err != nil {
		return fmt.Errorf("vxlan_terminator %s: remote %s: %w", id, remoteText(want.Dst), err)
	}
	d.circuits.setTunnel(t, want)
	d.log.Info("vxlan terminator remote changed in place", "terminator", id, "remote", remoteText(want.Dst))
	return nil
}

func remoteText(dst string) string {
	if dst == "" {
		return "none"
	}
	return dst
}

// learnedRemoteFits is the remote a terminator may be given: a unicast
// VTEP of its local address's family other than the local address
// itself, which a member of its group announces too (EVPN-10).
func learnedRemoteFits(remote netip.Addr, vt *upv1.VxlanTerminator) error {
	local, err := netip.ParseAddr(vt.GetLocalAddress())
	if err != nil { // covskip: both callers hold an entity whose local address vxlanWant already parsed
		return fmt.Errorf("local address %q: %v", vt.GetLocalAddress(), err)
	}
	local = local.Unmap()
	switch {
	case notUnicast(remote) != "":
		return fmt.Errorf("learned remote %s is %s, not a vtep's unicast address", remote, notUnicast(remote))
	case remote.Is4() != local.Is4():
		return fmt.Errorf("learned remote %s is not of the local address's family", remote)
	case remote == local:
		return fmt.Errorf("learned remote %s is the local address", remote)
	}
	return nil
}

// VxlanTerminatorStatuses is each terminator with the remote its tunnel
// has, empty for none (contract v0.17).
func (d *Driver) VxlanTerminatorStatuses() []*upv1.VxlanTerminatorStatus {
	return d.circuits.vxlanStatuses()
}

func (d *Driver) applyVxlanTerminator(id string, vt *upv1.VxlanTerminator) error {
	if vt == nil {
		return fmt.Errorf("vxlan_terminator %s: empty entity", id)
	}
	d.evpn.mu.Lock()
	defer d.evpn.mu.Unlock()
	if err := d.applyVxlanTerminatorLocked(id, vt); err != nil {
		return err
	}
	if d.evpn.entities == nil { // covskip: New makes the map and nothing sets it back to nil
		d.evpn.entities = map[string]*upv1.VxlanTerminator{}
	}
	if vt.GetEvpn() != nil {
		d.evpn.entities[id] = vt
	} else {
		delete(d.evpn.entities, id)
		delete(d.evpn.remotes, id)
	}
	return nil
}

func (d *Driver) applyVxlanTerminatorLocked(id string, vt *upv1.VxlanTerminator) error {
	// The CP places a terminator only on a member that advertises
	// TRANSPORT_VXLAN (ADR 0091 point 2); this is the last line.
	if !d.PuntCapabilities().Vxlan {
		return fmt.Errorf("vxlan_terminator %s: this dataplane does not terminate vxlan (no vxlan plugin with osvbng-vpp's patch, TRANSPORT_VXLAN not advertised)", id)
	}
	// Parents are one namespace (design/vxlan.md T4): a terminator named
	// as a port of this node would take the port's place in the
	// registry.
	if _, ok := d.circuits.PortIndex(id); (ok && !d.circuits.isTerminator(id)) || d.circuits.portFault(id) != "" {
		return fmt.Errorf("vxlan_terminator %s: %q is a port of this UP; ports and terminators share one namespace", id, id)
	}
	want, mtu, err := d.vxlanWant(id, vt)
	if err != nil {
		return err
	}

	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()

	t, held := d.circuits.terminatorByID(id)
	if held && !updatable(t.Tunnel, want) {
		// A new address family, or a tunnel adopted with another decap
		// next, is no update the patch takes: the tunnel is deleted and
		// added, which deletes every sub-interface on it, so it is
		// refused while circuits are inside (the CP deletes them first).
		if circuits, _ := d.circuits.onPort(id); len(circuits) > 0 {
			return fmt.Errorf("vxlan_terminator %s: address family or decap next changed with %s still inside; the circuits go first",
				id, circuitIDs(circuits))
		}
		if err := api.VxlanTunnelDel(ctx, t.Tunnel); err != nil {
			return fmt.Errorf("vxlan_terminator %s: %w", id, err)
		}
		d.circuits.dropTerminator(t)
		held = false
	}
	if !held {
		if t, err = d.createTerminator(ctx, api, id, want, mtu); err != nil {
			return err
		}
	}
	if t.Tunnel != want {
		// VXL-11, rule 12: a new remote, local address, VNI, port or
		// instance is the patch's one in-place update of the key, which
		// keeps the tunnel, its sub-interfaces and their sessions,
		// whether circuits are inside or not; so a key changed while
		// this UP was away converges on the full sync, and a tunnel
		// adopted or claimed under another key is taken the same way. A
		// refusal (another tunnel holds the new key) leaves the
		// terminator as it was for the retry.
		if err := api.VxlanTunnelUpdate(ctx, t.SwIfIndex, want); err != nil {
			return fmt.Errorf("vxlan_terminator %s: %w", id, err)
		}
		t = d.circuits.setTunnel(t, want)
	}
	// The MTU and the admin state, compared and sent only on a change
	// (rule 12): an unchanged re-assert costs nothing.
	return d.reconcileTerminator(ctx, api, t, mtu)
}

// vxlanWant validates the entity and resolves it to the tunnel's args
// and the circuits' MTU. The CP's verifier is the first line (design/
// vxlan.md T1 to T3); a tunnel made from a bad entity would decapsulate
// someone else's traffic or none.
func (d *Driver) vxlanWant(id string, vt *upv1.VxlanTerminator) (vxlanArgs, uint32, error) {
	fail := func(format string, a ...any) (vxlanArgs, uint32, error) {
		return vxlanArgs{}, 0, fmt.Errorf("vxlan_terminator %s: "+format, append([]any{id}, a...)...)
	}
	// rfc7348 5: the VNI is 24 bits.
	if vni := vt.GetVni(); vni < 1 || vni > 0xffffff {
		return fail("vni %d outside 1 to 16777215 (rfc7348 5)", vni)
	}
	local, err := netip.ParseAddr(vt.GetLocalAddress())
	if err != nil {
		return fail("local address %q: %v", vt.GetLocalAddress(), err)
	}
	local = local.Unmap()
	if why := notUnicast(local); why != "" {
		return fail("local address %s is %s, not a vtep's unicast address", local, why)
	}
	// The remote is configured, or learned by EVPN and given by the agent
	// (ADR 0091 points 3 and 4), none until one is: the patch's tunnel
	// with no remote, which decapsulates nothing and sends nothing
	// (vxlan.api 2.3.0). Called with d.evpn.mu held.
	dst := ""
	switch {
	case vt.GetEvpn() != nil && vt.GetRemoteAddress() != "":
		return fail("a remote address and evpn both; one names the remote")
	case vt.GetEvpn() != nil:
		if r := d.evpn.remotes[id]; r.IsValid() {
			// Given for another shape of the terminator (a new local
			// address): none until the agent gives one again.
			if err := learnedRemoteFits(r, vt); err != nil {
				d.log.Warn("vxlan terminator's learned remote does not fit it, held with none", "terminator", id, "err", err)
			} else {
				dst = r.String()
			}
		}
	case vt.GetRemoteAddress() == "":
		return fail("no remote address, and not learned by evpn")
	default:
		remote, err := netip.ParseAddr(vt.GetRemoteAddress())
		if err != nil {
			return fail("remote address %q: %v", vt.GetRemoteAddress(), err)
		}
		remote = remote.Unmap()
		if why := notUnicast(remote); why != "" {
			return fail("remote address %s is %s, not a vtep's unicast address", remote, why)
		}
		switch {
		case local.Is4() != remote.Is4():
			return fail("remote %s is not of the local address's family", remote)
		case local == remote:
			return fail("remote %s is the local address", remote)
		}
		dst = remote.String()
	}
	port := vt.GetUdpPort()
	if port == 0 {
		port = vxlanDefaultPort
	}
	if port > 0xffff {
		return fail("udp port %d is not a port", port)
	}
	// The underlay is the local address's instance (design/vxlan.md "The
	// tree"); one this UP has no table for is refused and retried, as a
	// group's local address waits for its Vrf (srgLocals). The group
	// that holds the address (srg_id) is not waited for: a group lists
	// the terminator among its logical ports, so the group applies only
	// once the terminator is registered, and a terminator that waited
	// for it would never apply. Until the group holds the address it is
	// no receive entry, so nothing reaches the tunnel to decapsulate.
	table := uint32(0)
	if ni := vt.GetNetworkInstance(); ni != "" {
		t, ok := d.circuits.vrfTable(ni)
		if !ok {
			return fail("network instance %q is not on this UP", ni)
		}
		table = t
	}
	// The IP MTU of every circuit inside, 1500 when the wire carries none
	// (the leaf's default, as a DataplanePort's).
	mtu := vt.GetMtu()
	if mtu == 0 {
		mtu = defaultPortMTU
	}
	return vxlanArgs{Src: local.String(), Dst: dst, SrcPort: uint16(port), DstPort: uint16(port),
		Table: table, VNI: vt.GetVni(), DecapNext: vxlanDecapEthernet}, mtu, nil
}

// notUnicast says why an address cannot be a VTEP's, "" when it can:
// rfc7348 5's outer addresses are the VTEPs' own unicast addresses (a
// multicast remote is 4.2's learning, which the design does not have),
// and an IPv6 link-local one needs a zone a tunnel has no way to name.
func notUnicast(a netip.Addr) string {
	switch {
	case a.IsUnspecified():
		return "unspecified"
	case a == netip.AddrFrom4([4]byte{255, 255, 255, 255}):
		return "the limited broadcast"
	case a.IsMulticast():
		return "multicast"
	case a.IsLoopback():
		return "loopback"
	case a.Is6() && a.IsLinkLocalUnicast():
		return "link-local"
	}
	return ""
}

// updatable reports whether the patch's in-place update takes a held
// tunnel to want: it sets the whole unicast key (the addresses, the
// ports, the table, the VNI) and refuses a change of address family,
// and the decap next is no part of it.
func updatable(have, want vxlanArgs) bool {
	is4 := func(s string) bool {
		a, err := netip.ParseAddr(s)
		return err == nil && a.Unmap().Is4()
	}
	return have.DecapNext == want.DecapNext && is4(have.Src) == is4(want.Src)
}

// decapKey is the part of a tunnel VPP finds it by (vxlan.c, the
// tunnel_by_key bihash): an add under a key a tunnel already holds is
// refused TUNNEL_EXIST, whatever its destination port.
func (a vxlanArgs) decapKey() vxlanArgs {
	a.DstPort, a.DecapNext = 0, 0
	return a
}

// createTerminator makes the tunnel, tags it with the terminator's id,
// sets the circuits' MTU on it and registers it as a parent, rolled back
// out when a step fails. VPP's add brings the tunnel up itself
// (vnet_vxlan_add_del_tunnel), which is the state a named parent with
// no circuit wants, so the admin state costs no call; an untagged
// circuit applied on it later syncs it as on a port (syncPortAdmin).
//
// An add refused because a tunnel holds the key already is a tunnel
// this UP made and never tagged: an add whose reply was lost, or an
// agent stopped between the add and the tag (adoption leaves an
// untagged tunnel to this claim, since only the entity says whose it
// is). It is claimed by tagging it, with the shape the dump reads,
// which the caller then updates to the entity's.
func (d *Driver) createTerminator(ctx context.Context, api apiClient, id string, want vxlanArgs, mtu uint32) (*terminator, error) {
	tag, err := tagFor("vxlan_terminator", id)
	if err != nil {
		return nil, err
	}
	tun, fresh := want, true
	sw, err := api.VxlanTunnelAdd(ctx, want)
	if errors.Is(err, errTunnelExists) {
		sw, tun, err = d.untaggedTunnel(ctx, api, want)
		fresh = false
	}
	if err != nil {
		return nil, fmt.Errorf("vxlan_terminator %s: %w", id, err)
	}
	fail := func(err error) (*terminator, error) {
		// Its own deadline: the step that failed may have spent the
		// apply's, and a tunnel left behind untagged is what the claim
		// above is for, not a state to leave on purpose.
		rctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
		defer cancel()
		_ = api.VxlanTunnelDel(rctx, tun)
		return nil, fmt.Errorf("vxlan_terminator %s: %w", id, err)
	}
	if err := api.SetInterfaceTag(ctx, sw, tag); err != nil {
		return fail(err)
	}
	// The tunnel's MAC is the local identity of a circuit inside it with
	// no group, as a port's is (PortMAC, injectSourceMAC).
	mac, err := api.InterfaceMAC(ctx, sw)
	if err != nil {
		return fail(err)
	}
	if fresh {
		// VPP gives the tunnel the default 9000; the operator's mtu is the
		// IP MTU inside, which an untagged circuit takes from the tunnel
		// and a tagged one from inheritParentMTU (portMTU below).
		if err := api.SetMTU(ctx, sw, mtu); err != nil {
			return fail(err)
		}
		d.circuits.putObserved(sw, &observedIf{AdminUp: true, MTU: mtu, Punts: map[uint8]bool{}, Addrs: map[string]bool{}})
		d.circuits.setPortMTU(id, mtu)
	} else if obs := d.circuits.observe(sw); obs != nil {
		// Claimed after an agent restart: adoption read its state, which
		// reconcileTerminator compares.
		d.circuits.setPortMTU(id, obs.MTU)
	} else {
		// Claimed in the life that lost the reply: its state is unknown,
		// so the MTU and the admin state are each set once, idempotent.
		d.circuits.putObserved(sw, &observedIf{Punts: map[uint8]bool{}, Addrs: map[string]bool{}})
	}
	t := &terminator{ID: id, SwIfIndex: sw, Tunnel: tun}
	d.circuits.putTerminator(t, mac)
	d.circuits.setNamed(id, true)
	return t, nil
}

// untaggedTunnel finds the tunnel holding want's key for the claim: one
// a held terminator has is that terminator's, and one decapsulating
// elsewhere than ethernet-input is no tunnel this UP made; both are
// refused by name and left as they are.
func (d *Driver) untaggedTunnel(ctx context.Context, api apiClient, want vxlanArgs) (uint32, vxlanArgs, error) {
	tunnels, err := api.VxlanTunnelDump(ctx)
	if err != nil {
		return 0, vxlanArgs{}, err
	}
	for sw, tun := range tunnels {
		if tun.decapKey() != want.decapKey() {
			continue
		}
		if other := d.circuits.terminatorAt(sw); other != "" {
			return 0, vxlanArgs{}, fmt.Errorf("vxlan terminator %s holds the key (local %s, remote %s, vni %d)", other, want.Src, want.Dst, want.VNI)
		}
		if tun.DecapNext != want.DecapNext {
			return 0, vxlanArgs{}, fmt.Errorf("a tunnel this UP did not make holds the key (local %s, remote %s, vni %d, decap next %d)",
				want.Src, want.Dst, want.VNI, tun.DecapNext)
		}
		return sw, tun, nil
	}
	return 0, vxlanArgs{}, fmt.Errorf("the add was refused as existing and the dump lists no tunnel under the key (local %s, remote %s, vni %d)",
		want.Src, want.Dst, want.VNI)
}

// reconcileTerminator brings a held tunnel's MTU and admin state to the
// entity: the MTU on the tunnel and every circuit inside, one call per
// interface and only on a change (propagatePortMTU, a port's rule), the
// admin state as a port's. A claimed tunnel whose MTU and state match
// costs nothing.
func (d *Driver) reconcileTerminator(ctx context.Context, api apiClient, t *terminator, mtu uint32) error {
	if d.circuits.portMTUOf(t.ID) != mtu {
		if err := d.propagatePortMTU(ctx, api, t.ID, t.SwIfIndex, mtu); err != nil {
			return fmt.Errorf("vxlan_terminator %s: %w", t.ID, err)
		}
	}
	d.circuits.setNamed(t.ID, true)
	if err := d.syncPortAdmin(ctx, api, t.ID); err != nil {
		return fmt.Errorf("vxlan_terminator %s: %w", t.ID, err)
	}
	return nil
}

// deleteVxlanTerminator deletes the tunnel. Deleting it deletes every
// sub-interface on it in VPP, out from under their circuits' punts,
// filters and sessions, so it is refused while a circuit is inside
// (the agent deletes in reverse order, circuits first). A tunnel VPP no
// longer holds is deleted already (VxlanTunnelDel, rule 12).
func (d *Driver) deleteVxlanTerminator(id string) error {
	d.evpn.mu.Lock()
	defer d.evpn.mu.Unlock()
	t, ok := d.circuits.terminatorByID(id)
	if !ok {
		delete(d.evpn.entities, id)
		delete(d.evpn.remotes, id)
		return nil // idempotent, same as circuits
	}
	if circuits, _ := d.circuits.onPort(id); len(circuits) > 0 {
		return fmt.Errorf("vxlan_terminator %s: %s still inside; the circuits go first", id, circuitIDs(circuits))
	}
	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	if err := api.VxlanTunnelDel(ctx, t.Tunnel); err != nil {
		return fmt.Errorf("vxlan_terminator %s: %w", id, err)
	}
	d.circuits.dropTerminator(t)
	delete(d.evpn.entities, id)
	delete(d.evpn.remotes, id)
	return nil
}

// adoptTerminators registers the tunnels an earlier agent made, found
// by the tag carrying the terminator's id, with their args as the vxlan
// dump reads them (ADR 0022). The mirror's re-apply then claims a
// tunnel whose (local, remote, ports, table, VNI) match the entity with
// no call, and one under another key with the one update. A tagged
// interface the dump does not list is not a tunnel and is left to the
// tagged loop, which counts it unknown; an untagged tunnel is left to
// the claim of the terminator whose add it refuses (createTerminator).
func (d *Driver) adoptTerminators(ctx context.Context, api apiClient, ifs []ifDetail, rep *adoptReport) error {
	if !d.PuntCapabilities().Vxlan {
		return nil
	}
	tunnels, err := api.VxlanTunnelDump(ctx)
	if err != nil {
		return fmt.Errorf("adopt: %w", err)
	}
	for _, det := range ifs {
		typeName, id, ok := parseTag(det.Tag)
		if !ok || typeName != "vxlan_terminator" {
			continue
		}
		tun, ok := tunnels[det.Index]
		if !ok {
			continue
		}
		d.circuits.putTerminator(&terminator{ID: id, SwIfIndex: det.Index, Tunnel: tun}, det.MAC)
		d.circuits.setPortMTU(id, det.MTU)
		d.circuits.setNamed(id, true)
		// The remote the tunnel holds is the last one the agent gave a
		// terminator learned by EVPN: the mirror's re-apply keeps it rather
		// than taking it away until the routing stack has read its remotes
		// again (an agent restart is hitless, rule 10). A static terminator
		// takes its entity's remote whatever this holds.
		if dst, err := netip.ParseAddr(tun.Dst); err == nil {
			d.evpn.mu.Lock()
			if d.evpn.remotes == nil { // covskip: New makes the map and nothing sets it back to nil
				d.evpn.remotes = map[string]netip.Addr{}
			}
			if _, given := d.evpn.remotes[id]; !given {
				d.evpn.remotes[id] = dst.Unmap()
			}
			d.evpn.mu.Unlock()
		}
		rep.Terminators++
		d.log.Info("vxlan terminator adopted", "terminator", id, "sw_if_index", det.Index,
			"vni", tun.VNI, "remote", tun.Dst)
	}
	return nil
}

// circuitIDs names circuits for a refusal, sorted.
func circuitIDs(circuits []*circuit) string {
	ids := make([]string, len(circuits))
	for i, c := range circuits {
		ids[i] = c.ACID
	}
	slices.Sort(ids)
	return "attachment_circuit " + strings.Join(ids, ",")
}

// putTerminator registers a terminator and its tunnel as a parent.
func (r *circuitRegistry) putTerminator(t *terminator, mac net.HardwareAddr) {
	r.addParent(t.SwIfIndex, t.ID, mac)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.terminators[t.ID] = t
}

// dropTerminator forgets a deleted terminator's parent and what was
// held about its tunnel: the index is VPP's to reuse.
func (r *circuitRegistry) dropTerminator(t *terminator) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.terminators, t.ID)
	delete(r.portByName, t.ID)
	delete(r.portByIndex, t.SwIfIndex)
	delete(r.portMAC, t.ID)
	delete(r.named, t.ID)
	delete(r.portMTU, t.ID)
	delete(r.observed, t.SwIfIndex)
}

// setTunnel records a held tunnel changed in place. The terminator is
// replaced, never written: the status report reads it under the lock.
func (r *circuitRegistry) setTunnel(t *terminator, tun vxlanArgs) *terminator {
	next := &terminator{ID: t.ID, SwIfIndex: t.SwIfIndex, Tunnel: tun}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.terminators[t.ID] = next
	return next
}

func (r *circuitRegistry) terminatorByID(id string) (*terminator, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.terminators[id]
	return t, ok
}

// terminatorAt is the id of the held terminator whose tunnel is the
// handle, "" for none.
func (r *circuitRegistry) terminatorAt(swIfIndex uint32) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for id, t := range r.terminators {
		if t.SwIfIndex == swIfIndex {
			return id
		}
	}
	return ""
}

// isTerminator reports whether a parent name is a terminator's.
func (r *circuitRegistry) isTerminator(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.terminators[name]
	return ok
}

// setAdminUp records a parent's admin state as programmed, under the
// lock terminatorStatuses reads it with: the status report runs on the
// agent's goroutines, the writer on the apply path.
func (r *circuitRegistry) setAdminUp(o *observedIf, up bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	o.AdminUp = up
}

// vxlanStatuses is each terminator with the remote its tunnel has
// (contract v0.17).
func (r *circuitRegistry) vxlanStatuses() []*upv1.VxlanTerminatorStatus {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.terminators) == 0 {
		return nil
	}
	out := make([]*upv1.VxlanTerminatorStatus, 0, len(r.terminators))
	for id, t := range r.terminators {
		out = append(out, &upv1.VxlanTerminatorStatus{Id: id, RemoteAddress: t.Tunnel.Dst})
	}
	slices.SortFunc(out, func(a, b *upv1.VxlanTerminatorStatus) int { return strings.Compare(a.GetId(), b.GetId()) })
	return out
}

// terminatorStatuses is each terminator as a logical port's status
// (PortStatuses): up when its tunnel is admin up and has a remote, the
// two things that make it forward. It has no link of its own; its
// underlay is the core, whose loss the group reports (ADR 0067 point
// 1). A terminator learned by EVPN (evpn) reads its admin state alone
// (Brandon, 2026-12-07): no remote is the fabric's state, the same on
// every member, so as a link event it would promote the group to
// whichever member learns the remote first, at every start and after
// every withdrawal. The terminator's own state reports it instead.
func (r *circuitRegistry) terminatorStatuses(evpn map[string]bool) []*upv1.PortStatus {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*upv1.PortStatus, 0, len(r.terminators))
	for id, t := range r.terminators {
		obs := r.observed[t.SwIfIndex]
		out = append(out, &upv1.PortStatus{Port: id, LinkUp: obs != nil && obs.AdminUp && (t.Tunnel.Dst != "" || evpn[id])})
	}
	return out
}

// evpnIDs is the terminators learned by EVPN this driver holds.
func (d *Driver) evpnIDs() map[string]bool {
	d.evpn.mu.Lock()
	defer d.evpn.mu.Unlock()
	out := make(map[string]bool, len(d.evpn.entities))
	for id := range d.evpn.entities {
		out[id] = true
	}
	return out
}
