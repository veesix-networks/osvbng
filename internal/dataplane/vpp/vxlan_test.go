// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"go.fd.io/govpp/api"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ip_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/vxlan"
)

// VxlanTunnelAdd refuses a key a staged tunnel holds, as VPP does. With
// vxlanGone that tunnel is gone by the dump that follows, as one
// deleted between the two calls, and the other tunnels stay listed.
func (f *fakeAPI) VxlanTunnelAdd(_ context.Context, a vxlanArgs) (uint32, error) {
	for sw, held := range f.vxlanTunnels {
		if held.decapKey() == a.decapKey() {
			f.calls = append(f.calls, "vxlan add "+vxlanText(a)+" -> exists")
			if f.vxlanGone {
				delete(f.vxlanTunnels, sw)
			}
			return 0, fmt.Errorf("vxlan_add_del_tunnel_v3: %w", errTunnelExists)
		}
	}
	f.nextIdx++
	idx := 100 + f.nextIdx
	if err := f.record("vxlan add %s -> %d", vxlanText(a), idx); err != nil {
		return 0, err
	}
	return idx, nil
}

// VxlanTunnelDel fails on a context that is done, as a call on an
// expired deadline does.
func (f *fakeAPI) VxlanTunnelDel(ctx context.Context, a vxlanArgs) error {
	if ctx.Err() != nil {
		return f.record("vxlan del %s on a done context: %v", vxlanText(a), ctx.Err())
	}
	return f.record("vxlan del %s", vxlanText(a))
}

func (f *fakeAPI) VxlanTunnelUpdate(_ context.Context, swIfIndex uint32, a vxlanArgs) error {
	return f.record("vxlan update %d %s", swIfIndex, vxlanText(a))
}

// VxlanTunnelDump answers the staged tunnels.
func (f *fakeAPI) VxlanTunnelDump(context.Context) (map[uint32]vxlanArgs, error) {
	return f.vxlanTunnels, f.dump("vxlan_tunnels")
}

// vxlanText is a tunnel as the recorded calls print it.
func vxlanText(a vxlanArgs) string {
	return fmt.Sprintf("src=%s dst=%s ports=%d/%d table=%d vni=%d decap=%d",
		a.Src, a.Dst, a.SrcPort, a.DstPort, a.Table, a.VNI, a.DecapNext)
}

// withVxlan is an entity driver whose VPP answered for the vxlan
// plugin.
func withVxlan(t *testing.T) (*Driver, *fakeAPI) {
	t.Helper()
	d, api := newEntityDriver(t)
	d.caps.Vxlan = true
	return d, api
}

func terminatorEntity(edit ...func(*upv1.VxlanTerminator)) *upv1.Entity {
	vt := &upv1.VxlanTerminator{Id: "vx-1", Vni: 5001, LocalAddress: "192.0.2.1",
		RemoteAddress: "198.51.100.7", Mtu: 1500, SrgId: "srg-1"}
	for _, e := range edit {
		e(vt)
	}
	return &upv1.Entity{Kind: &upv1.Entity_VxlanTerminator{VxlanTerminator: vt}}
}

// vxlanAC is a circuit inside vx-1 by its stack, DHCPv4 punted.
func vxlanAC(id string, stack ...*upv1.Tag) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: &upv1.AttachmentCircuit{
		Id: id,
		Transport: &upv1.AttachmentCircuit_Handover{Handover: &upv1.Handover{
			Parent: &upv1.Handover_VxlanTerminator{VxlanTerminator: "vx-1"}, Stack: stack,
		}},
		PuntProtocols: []upv1.PuntProtocol{upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4},
		Enabled:       true,
	}}}
}

const tunnelArgs = "src=192.0.2.1 dst=198.51.100.7 ports=4789/4789 table=0 vni=5001 decap=2"

// design/vxlan.md "Create": one add with the patch's ethernet-input
// decap and the port both ways, the tag that finds it again, the
// circuits' MTU; VPP's add brought it up, so no admin call. The tunnel
// is a parent under the terminator's id, and a re-assert sends nothing
// (rule 12).
func TestVxlanTerminatorCreatesTheTunnelAsAParent(t *testing.T) {
	d, api := withVxlan(t)
	mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity())
	assertCalls(t, api.calls, []string{
		"vxlan add " + tunnelArgs + " -> 101",
		"tag 101 osvbng:vxlan_terminator:vx-1",
		"mtu 101 1500",
	})
	if idx, ok := d.circuits.PortIndex("vx-1"); !ok || idx != 101 || !d.circuits.isTerminator("vx-1") {
		t.Fatalf("vx-1 resolves to %d %v", idx, ok)
	}
	if mac, ok := d.circuits.PortMAC("vx-1"); !ok || mac.String() != "02:fe:00:00:00:65" {
		t.Fatalf("tunnel mac %v %v", mac, ok)
	}
	api.calls = nil
	mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity())
	assertCalls(t, api.calls, nil)

	// The underlay in a Vrf is the Vrf's table, a port that is not
	// 4789 is the port both ways (VXL-3), and a zero mtu is 1500.
	d, api = withVxlan(t)
	mustApply(t, d, "vrf", "core", vrfEntity("core"))
	api.calls = nil
	mustApply(t, d, "vxlan_terminator", "vx-2", terminatorEntity(func(vt *upv1.VxlanTerminator) {
		vt.Id, vt.NetworkInstance, vt.UdpPort, vt.Mtu = "vx-2", "core", 4790, 0
		vt.LocalAddress, vt.RemoteAddress = "2001:db8::1", "2001:db8::7"
	}))
	assertCalls(t, api.calls, []string{
		"vxlan add src=2001:db8::1 dst=2001:db8::7 ports=4790/4790 table=1 vni=5001 decap=2 -> 101",
		"tag 101 osvbng:vxlan_terminator:vx-2",
		"mtu 101 1500",
	})
}

// Each refusal names what it refuses and programs nothing.
func TestVxlanTerminatorRefusals(t *testing.T) {
	cases := []struct {
		name string
		edit func(*upv1.VxlanTerminator)
		want string
	}{
		{"vni zero", func(vt *upv1.VxlanTerminator) { vt.Vni = 0 }, "vni 0 outside"},
		{"vni beyond 24 bits", func(vt *upv1.VxlanTerminator) { vt.Vni = 1 << 24 }, "outside 1 to 16777215"},
		{"no remote", func(vt *upv1.VxlanTerminator) { vt.RemoteAddress = "" }, "learned by evpn"},
		{"bad local", func(vt *upv1.VxlanTerminator) { vt.LocalAddress = "nope" }, "local address \"nope\""},
		{"bad remote", func(vt *upv1.VxlanTerminator) { vt.RemoteAddress = "nope" }, "remote address \"nope\""},
		{"families differ", func(vt *upv1.VxlanTerminator) { vt.RemoteAddress = "2001:db8::7" }, "not of the local address's family"},
		{"remote is local", func(vt *upv1.VxlanTerminator) { vt.RemoteAddress = "192.0.2.1" }, "is the local address"},
		{"multicast remote", func(vt *upv1.VxlanTerminator) { vt.RemoteAddress = "239.1.1.1" }, "remote address 239.1.1.1 is multicast"},
		{"multicast local", func(vt *upv1.VxlanTerminator) { vt.LocalAddress = "239.1.1.1" }, "local address 239.1.1.1 is multicast"},
		{"unspecified local", func(vt *upv1.VxlanTerminator) { vt.LocalAddress = "0.0.0.0" }, "local address 0.0.0.0 is unspecified"},
		{"broadcast remote", func(vt *upv1.VxlanTerminator) { vt.RemoteAddress = "255.255.255.255" }, "is the limited broadcast"},
		{"loopback local", func(vt *upv1.VxlanTerminator) { vt.LocalAddress = "127.0.0.1" }, "local address 127.0.0.1 is loopback"},
		{"link-local remote", func(vt *upv1.VxlanTerminator) { vt.LocalAddress, vt.RemoteAddress = "2001:db8::1", "fe80::7" },
			"remote address fe80::7 is link-local"},
		{"unspecified v6 remote", func(vt *upv1.VxlanTerminator) { vt.LocalAddress, vt.RemoteAddress = "2001:db8::1", "::" },
			"remote address :: is unspecified"},
		{"port beyond 16 bits", func(vt *upv1.VxlanTerminator) { vt.UdpPort = 70000 }, "udp port 70000"},
		{"instance not here", func(vt *upv1.VxlanTerminator) { vt.NetworkInstance = "core" }, "network instance \"core\" is not on this UP"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, api := withVxlan(t)
			mustFail(t, d.ApplyEntity("vxlan_terminator", "vx-1", terminatorEntity(tc.edit)), tc.want)
			assertCalls(t, api.calls, nil)
		})
	}
	t.Run("no vxlan plugin", func(t *testing.T) {
		d, api := newEntityDriver(t)
		mustFail(t, d.ApplyEntity("vxlan_terminator", "vx-1", terminatorEntity()), "does not terminate vxlan")
		assertCalls(t, api.calls, nil)
	})
	t.Run("named as a port", func(t *testing.T) {
		d, api := withVxlan(t)
		mustFail(t, d.ApplyEntity("vxlan_terminator", "access0", terminatorEntity()), "\"access0\" is a port of this UP")
		d.circuits.setPortFault("access1", "no device")
		mustFail(t, d.ApplyEntity("vxlan_terminator", "access1", terminatorEntity()), "\"access1\" is a port of this UP")
		assertCalls(t, api.calls, nil)
	})
	t.Run("empty entity", func(t *testing.T) {
		d, _ := withVxlan(t)
		mustFail(t, d.ApplyEntity("vxlan_terminator", "vx-1", &upv1.Entity{}), "empty entity")
	})
	t.Run("id too long to tag", func(t *testing.T) {
		d, api := withVxlan(t)
		mustFail(t, d.ApplyEntity("vxlan_terminator", strings.Repeat("x", 42), terminatorEntity()), "too long to tag")
		assertCalls(t, api.calls, nil)
	})
	t.Run("no api", func(t *testing.T) {
		d, _ := withVxlan(t)
		disconnect(d)
		mustFail(t, d.ApplyEntity("vxlan_terminator", "vx-1", terminatorEntity()), "not connected")
		// Never held: the delete is success with no dataplane to ask.
		mustDelete(t, d, "vxlan_terminator", "vx-9")
	})
}

// A step that fails after the add takes the tunnel back out, so VPP
// never holds a tunnel the CP was told failed.
func TestVxlanTerminatorRollsBackAFailedCreate(t *testing.T) {
	for _, step := range []string{"vxlan add", "tag 101", "mtu 101"} {
		t.Run(step, func(t *testing.T) {
			d, api := withVxlan(t)
			api.failNext = step
			mustFail(t, d.ApplyEntity("vxlan_terminator", "vx-1", terminatorEntity()), "vxlan_terminator vx-1")
			if step != "vxlan add" && api.calls[len(api.calls)-1] != "vxlan del "+tunnelArgs {
				t.Fatalf("calls %q, want the rollback delete last", api.calls)
			}
			if _, ok := d.circuits.PortIndex("vx-1"); ok || d.circuits.isTerminator("vx-1") {
				t.Fatal("failed terminator left registered")
			}
		})
	}
	t.Run("mac", func(t *testing.T) {
		d, api := withVxlan(t)
		api.failDump = "interface_mac"
		mustFail(t, d.ApplyEntity("vxlan_terminator", "vx-1", terminatorEntity()), "interface_mac")
		assertCalls(t, api.calls, []string{"vxlan add " + tunnelArgs + " -> 101", "tag 101 osvbng:vxlan_terminator:vx-1", "vxlan del " + tunnelArgs})
	})
	// The step that failed may have spent the apply's deadline: the
	// rollback has its own, so the tunnel still goes.
	t.Run("on a spent deadline", func(t *testing.T) {
		d, api := withVxlan(t)
		api.failNext = "tag 101"
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		want, mtu, err := d.vxlanWant("vx-1", terminatorEntity().GetVxlanTerminator())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.createTerminator(ctx, api, "vx-1", want, mtu); err == nil {
			t.Fatal("the failed tag was not reported")
		}
		if last := api.calls[len(api.calls)-1]; last != "vxlan del "+tunnelArgs {
			t.Fatalf("rollback %q, want the delete on a live context", last)
		}
	})
}

// A tunnel VPP holds under the key with no tag (an add whose reply was
// lost, an agent stopped between the add and the tag) is claimed by
// tagging it when the add is refused as existing, never left to stick
// the terminator on TUNNEL_EXIST. After an agent restart adoption read
// its state, so the claim is the tag alone; in the life that lost the
// reply the MTU and the admin state are each set once. A tunnel under
// another shape of the key is then updated to the entity's.
func TestVxlanTerminatorClaimsAnUntaggedTunnel(t *testing.T) {
	staged := vxlanArgs{Src: "192.0.2.1", Dst: "198.51.100.7", SrcPort: 4789, DstPort: 4789, VNI: 5001, DecapNext: vxlanDecapEthernet}

	d, api := withVxlan(t)
	api.vxlanTunnels = map[uint32]vxlanArgs{9: staged}
	d.circuits.putObserved(9, &observedIf{AdminUp: true, MTU: 1500, Punts: map[uint8]bool{}, Addrs: map[string]bool{}})
	mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity())
	assertCalls(t, api.calls, []string{"vxlan add " + tunnelArgs + " -> exists", "tag 9 osvbng:vxlan_terminator:vx-1"})
	if idx, ok := d.circuits.PortIndex("vx-1"); !ok || idx != 9 {
		t.Fatalf("vx-1 resolves to %d %v, want the claimed tunnel", idx, ok)
	}

	d, api = withVxlan(t)
	other := staged
	other.DstPort = 4790
	api.vxlanTunnels = map[uint32]vxlanArgs{9: other}
	mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity())
	assertCalls(t, api.calls, []string{
		"vxlan add " + tunnelArgs + " -> exists",
		"tag 9 osvbng:vxlan_terminator:vx-1",
		"vxlan update 9 " + tunnelArgs,
		"mtu 9 1500",
		"set_flags 9 up=true",
	})

	t.Run("held by another terminator", func(t *testing.T) {
		d, api := withVxlan(t)
		api.vxlanTunnels = map[uint32]vxlanArgs{9: staged}
		d.circuits.putTerminator(&terminator{ID: "vx-0", SwIfIndex: 9, Tunnel: staged}, nil)
		mustFail(t, d.ApplyEntity("vxlan_terminator", "vx-1", terminatorEntity()), "vxlan terminator vx-0 holds the key")
	})
	t.Run("not one this UP made", func(t *testing.T) {
		d, api := withVxlan(t)
		l2 := staged
		l2.DecapNext = 1
		api.vxlanTunnels = map[uint32]vxlanArgs{9: l2}
		mustFail(t, d.ApplyEntity("vxlan_terminator", "vx-1", terminatorEntity()), "a tunnel this UP did not make holds the key")
	})
	// A tunnel under another key is never the claim's: with the key's
	// own gone by the dump, the other tunnels the dump lists (another
	// VNI, another remote) are passed over and nothing is tagged.
	t.Run("dump refused or gone", func(t *testing.T) {
		d, api := withVxlan(t)
		otherVNI, otherRemote := staged, staged
		otherVNI.VNI, otherRemote.Dst = 5002, "198.51.100.8"
		api.vxlanTunnels = map[uint32]vxlanArgs{9: staged, 10: otherVNI, 11: otherRemote}
		api.failDump = "vxlan_tunnels"
		mustFail(t, d.ApplyEntity("vxlan_terminator", "vx-1", terminatorEntity()), "vxlan_tunnels")
		api.failDump = ""
		api.vxlanGone = true
		api.calls = nil
		mustFail(t, d.ApplyEntity("vxlan_terminator", "vx-1", terminatorEntity()), "the dump lists no tunnel under the key")
		assertCalls(t, api.calls, []string{"vxlan add " + tunnelArgs + " -> exists"})
		if d.circuits.isTerminator("vx-1") {
			t.Fatal("a refused claim registered the terminator")
		}
	})
	// In the life that lost the reply the claim's admin state is its own
	// call: refused, the apply fails naming the terminator, and the
	// retry sends that call alone, the tag and the MTU already held.
	t.Run("admin state refused", func(t *testing.T) {
		d, api := withVxlan(t)
		api.vxlanTunnels = map[uint32]vxlanArgs{9: staged}
		api.failNext = "set_flags 9"
		mustFail(t, d.ApplyEntity("vxlan_terminator", "vx-1", terminatorEntity()), "vxlan_terminator vx-1: injected failure at set_flags 9 up=true")
		assertCalls(t, api.calls, []string{
			"vxlan add " + tunnelArgs + " -> exists",
			"tag 9 osvbng:vxlan_terminator:vx-1",
			"mtu 9 1500",
			"set_flags 9 up=true",
		})
		api.calls = nil
		mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity())
		assertCalls(t, api.calls, []string{"set_flags 9 up=true"})
	})
}

// VXL-8, VXL-9 at the driver: a circuit inside a terminator is a
// sub-interface of the tunnel by its stack with the terminator's MTU,
// programmed as on a port; an untagged one rides the tunnel itself. The
// parent's kind is the entity's and is checked against the name here.
func TestCircuitInsideATerminatorIsASubinterfaceOfTheTunnel(t *testing.T) {
	d, api := withVxlan(t)
	mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity(func(vt *upv1.VxlanTerminator) { vt.Mtu = 1450 }))
	api.calls = nil
	mustApply(t, d, "attachment_circuit", "ac-vx", vxlanAC("ac-vx", &upv1.Tag{Vid: 100}))
	assertCalls(t, api.calls, []string{
		fmt.Sprintf("create_subif parent=101 sub=%d flags=%d 100/0 -> 102", 100<<12,
			interface_types.SUB_IF_API_FLAG_EXACT_MATCH|interface_types.SUB_IF_API_FLAG_ONE_TAG),
		"tag 102 osvbng:attachment_circuit:ac-vx",
		"mtu 102 1450",
		"set_flags 102 up=true",
		"punt 102 proto=0 enable=true",
	})
	if port, _ := d.circuits.PortName(102); port != "vx-1" {
		t.Fatalf("circuit resolves to %q, want vx-1", port)
	}

	api.calls = nil
	mustApply(t, d, "attachment_circuit", "ac-flat", vxlanAC("ac-flat"))
	assertCalls(t, api.calls, []string{"punt 101 proto=0 enable=true"})

	port := composedAC(nil)
	port.GetAttachmentCircuit().GetHandover().Parent = &upv1.Handover_Port{Port: "vx-1"}
	mustFail(t, d.ApplyEntity("attachment_circuit", "ac-1", port), "\"vx-1\" is a vxlan terminator on this UP, not a port")
	inside := vxlanAC("ac-2")
	inside.GetAttachmentCircuit().GetHandover().Parent = &upv1.Handover_VxlanTerminator{VxlanTerminator: "access0"}
	mustFail(t, d.ApplyEntity("attachment_circuit", "ac-2", inside), "\"access0\" is a port on this UP, not a vxlan terminator")
}

// The terminator's mtu is every circuit's inside: a change is one call
// per interface, the tunnel's and each sub-interface's.
func TestVxlanTerminatorMtuChangeReachesTheCircuitsInside(t *testing.T) {
	d, api := withVxlan(t)
	mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity())
	mustApply(t, d, "attachment_circuit", "ac-vx", vxlanAC("ac-vx", &upv1.Tag{Vid: 100}))
	api.calls = nil
	mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity(func(vt *upv1.VxlanTerminator) { vt.Mtu = 1400 }))
	assertCalls(t, api.calls, []string{"mtu 101 1400", "mtu 102 1400"})
	api.failNext = "mtu 101"
	mustFail(t, d.ApplyEntity("vxlan_terminator", "vx-1", terminatorEntity()), "vxlan_terminator vx-1")
}

// VXL-11, rule 12: a new remote, local address, VNI, port or instance
// is the patch's one in-place update of the key with the circuits
// inside kept, an MTU changed with it is its own calls, a re-assert
// sends nothing, and a refusal leaves the terminator as it was so the
// retry asks again.
func TestVxlanTerminatorKeyChangeIsOneUpdateInPlace(t *testing.T) {
	d, api := withVxlan(t)
	mustApply(t, d, "vrf", "core", vrfEntity("core"))
	mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity())
	mustApply(t, d, "attachment_circuit", "ac-vx", vxlanAC("ac-vx", &upv1.Tag{Vid: 100}))
	for _, tc := range []struct {
		name string
		edit func(*upv1.VxlanTerminator)
		want string
	}{
		{"remote", func(vt *upv1.VxlanTerminator) { vt.RemoteAddress = "198.51.100.8" },
			"src=192.0.2.1 dst=198.51.100.8 ports=4789/4789 table=0 vni=5001 decap=2"},
		{"local address", func(vt *upv1.VxlanTerminator) { vt.LocalAddress = "192.0.2.2" },
			"src=192.0.2.2 dst=198.51.100.7 ports=4789/4789 table=0 vni=5001 decap=2"},
		{"vni", func(vt *upv1.VxlanTerminator) { vt.Vni = 5002 },
			"src=192.0.2.1 dst=198.51.100.7 ports=4789/4789 table=0 vni=5002 decap=2"},
		{"port", func(vt *upv1.VxlanTerminator) { vt.UdpPort = 4790 },
			"src=192.0.2.1 dst=198.51.100.7 ports=4790/4790 table=0 vni=5001 decap=2"},
		{"instance", func(vt *upv1.VxlanTerminator) { vt.NetworkInstance = "core" },
			"src=192.0.2.1 dst=198.51.100.7 ports=4789/4789 table=1 vni=5001 decap=2"},
		{"back", nil, tunnelArgs},
	} {
		api.calls = nil
		e := terminatorEntity()
		if tc.edit != nil {
			e = terminatorEntity(tc.edit)
		}
		mustApply(t, d, "vxlan_terminator", "vx-1", e)
		assertCalls(t, api.calls, []string{"vxlan update 101 " + tc.want})
		if tun, _ := d.circuits.terminatorByID("vx-1"); tun.SwIfIndex != 101 || vxlanText(tun.Tunnel) != tc.want {
			t.Fatalf("%s: terminator after the update %+v", tc.name, tun)
		}
	}
	if c, ok := d.circuits.circuitByAC("ac-vx"); !ok || c.SwIfIndex != 102 {
		t.Fatal("the circuit inside did not survive the updates")
	}
	api.calls = nil
	mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity())
	assertCalls(t, api.calls, nil)

	moved := terminatorEntity(func(vt *upv1.VxlanTerminator) { vt.RemoteAddress, vt.Mtu = "198.51.100.8", 1400 })
	mustApply(t, d, "vxlan_terminator", "vx-1", moved)
	assertCalls(t, api.calls, []string{
		"vxlan update 101 src=192.0.2.1 dst=198.51.100.8 ports=4789/4789 table=0 vni=5001 decap=2",
		"mtu 101 1400", "mtu 102 1400",
	})

	api.calls = nil
	api.failNext = "vxlan update"
	mustFail(t, d.ApplyEntity("vxlan_terminator", "vx-1", terminatorEntity()), "vxlan_terminator vx-1")
	if tun, _ := d.circuits.terminatorByID("vx-1"); tun.Tunnel.Dst != "198.51.100.8" {
		t.Fatalf("a refused update was recorded: %+v", tun)
	}
}

// A new address family is no update the patch takes: refused by name
// while circuits are inside, otherwise the delete and the add.
func TestVxlanTerminatorFamilyChangeIsADeleteAndAnAdd(t *testing.T) {
	d, api := withVxlan(t)
	mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity())
	mustApply(t, d, "attachment_circuit", "ac-vx", vxlanAC("ac-vx", &upv1.Tag{Vid: 100}))
	api.calls = nil
	v6 := terminatorEntity(func(vt *upv1.VxlanTerminator) { vt.LocalAddress, vt.RemoteAddress = "2001:db8::1", "2001:db8::7" })
	mustFail(t, d.ApplyEntity("vxlan_terminator", "vx-1", v6), "address family or decap next changed with attachment_circuit ac-vx still inside")
	assertCalls(t, api.calls, nil)

	mustDelete(t, d, "attachment_circuit", "ac-vx")
	api.calls = nil
	mustApply(t, d, "vxlan_terminator", "vx-1", v6)
	assertCalls(t, api.calls, []string{
		"vxlan del " + tunnelArgs,
		"vxlan add src=2001:db8::1 dst=2001:db8::7 ports=4789/4789 table=0 vni=5001 decap=2 -> 103",
		"tag 103 osvbng:vxlan_terminator:vx-1",
		"mtu 103 1500",
	})
	if idx, _ := d.circuits.PortIndex("vx-1"); idx != 103 {
		t.Fatalf("vx-1 resolves to %d after the rebuild", idx)
	}
	if _, ok := d.circuits.PortName(101); ok {
		t.Fatal("the old tunnel's index still resolves")
	}
	api.failNext = "vxlan del"
	mustFail(t, d.ApplyEntity("vxlan_terminator", "vx-1", terminatorEntity()), "vxlan_terminator vx-1")
	api.failNext = "vxlan add"
	mustFail(t, d.ApplyEntity("vxlan_terminator", "vx-1", terminatorEntity()), "vxlan_terminator vx-1")
	if d.circuits.isTerminator("vx-1") {
		t.Fatal("a terminator whose add failed after its delete is still held")
	}
}

func mustDelete(t *testing.T, d *Driver, typeName, id string) {
	t.Helper()
	if err := d.DeleteEntity(typeName, id); err != nil {
		t.Fatalf("delete %s %s: %v", typeName, id, err)
	}
}

// A terminator goes after the circuits inside it: refused by name while
// one is there, then one delete by the decap key, the parent forgotten,
// and a delete of what is gone is success.
func TestVxlanTerminatorDelete(t *testing.T) {
	d, api := withVxlan(t)
	mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity())
	mustApply(t, d, "attachment_circuit", "ac-vx", vxlanAC("ac-vx", &upv1.Tag{Vid: 100}))
	mustFail(t, d.DeleteEntity("vxlan_terminator", "vx-1"), "attachment_circuit ac-vx still inside")
	mustDelete(t, d, "attachment_circuit", "ac-vx")
	api.calls = nil
	api.failNext = "vxlan del"
	mustFail(t, d.DeleteEntity("vxlan_terminator", "vx-1"), "vxlan_terminator vx-1")
	mustDelete(t, d, "vxlan_terminator", "vx-1")
	assertCalls(t, api.calls, []string{"vxlan del " + tunnelArgs, "vxlan del " + tunnelArgs})
	if _, ok := d.circuits.PortIndex("vx-1"); ok || d.circuits.isTerminator("vx-1") || d.circuits.observe(101) != nil {
		t.Fatal("deleted terminator still registered")
	}
	api.calls = nil
	mustDelete(t, d, "vxlan_terminator", "vx-1")
	assertCalls(t, api.calls, nil)

	mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity())
	disconnect(d)
	mustFail(t, d.DeleteEntity("vxlan_terminator", "vx-1"), "not connected")
}

// The names are one namespace: a DataplanePort, an uplink or a port
// tree naming a terminator is refused by name (a tree on one is ADR
// 0091 point 6), and a DataplanePort's delete leaves the tunnel alone.
func TestATerminatorIsNotAPort(t *testing.T) {
	d, api := withVxlan(t)
	mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity())
	api.calls = nil
	mustFail(t, d.ApplyEntity("dataplane_port", "vx-1",
		&upv1.Entity{Kind: &upv1.Entity_DataplanePort{DataplanePort: &upv1.DataplanePort{Name: "vx-1", Mtu: 9000}}}),
		"\"vx-1\" is a vxlan terminator on this UP, not a port")
	mustDelete(t, d, "dataplane_port", "vx-1")
	mustFail(t, d.ApplyEntity("core_interface", "ci-vx", uplinkCI("ci-vx", "vx-1", 0, "192.0.2.9/30")),
		"\"vx-1\" is a vxlan terminator, not a port")
	mustFail(t, d.ApplyEntity("port_scheduler", "vx-1",
		&upv1.Entity{Kind: &upv1.Entity_PortScheduler{PortScheduler: &upv1.PortScheduler{Id: "vx-1"}}}),
		"ADR 0091 point 6")
	assertCalls(t, api.calls, nil)
	if !d.circuits.isNamed("vx-1") {
		t.Fatal("a port's delete unnamed the terminator")
	}
}

// design/vxlan.md "The backup gate": a group lists the terminator as a
// logical port like a port, so the circuits inside are its members
// (the virtual MAC and the responder run on them) and the gates that
// go by the group's ports cover the tunnel.
func TestAGroupListsATerminatorAsALogicalPort(t *testing.T) {
	d, api := withVxlan(t)
	mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity())
	mustApply(t, d, "attachment_circuit", "ac-vx", vxlanAC("ac-vx", &upv1.Tag{Vid: 100}))
	api.calls = nil
	g := srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP)
	g.GetSrg().LogicalPorts = []string{"vx-1"}
	mustApply(t, d, "srg", "srg-1", g)
	if api.calls[0] != "srg srg-1 vmac=02:00:5e:00:01:01 members=[102] add=true" {
		t.Fatalf("calls %q, want the circuit inside as the group's member", api.calls)
	}
	if !d.allGroupsBackupOnPort("vx-1") {
		t.Fatal("the terminator's group is backup and the gate is open")
	}
	// A terminator has no link to track (Brandon, 2026-12-07: no
	// track-logical-port with one): refused by the link-source rule.
	tracked := srgEntity(upv1.Srg_REQUESTED_STATE_TRACK_LOGICAL_PORT)
	tracked.GetSrg().Id, tracked.GetSrg().LogicalPorts = "srg-2", []string{"vx-1"}
	mustFail(t, d.ApplyEntity("srg", "srg-2", tracked), "track logical port needs a port with a link source")
}

// An active group's circuits carry its virtual MAC: bng_srg adds it as
// a secondary MAC on each member's sup hw (bng_srg.c vmac_ref), which
// for a circuit inside a terminator is the tunnel's, an Ethernet
// interface VPP takes it on as on a port (it has a hw address and its
// device class no MAC filter, vnet_hw_interface_add_del_mac_address),
// so ethernet-input accepts the subscribers' frames to it. The driver's
// part is to hand bng_srg a circuit inside a terminator exactly as a
// port's: the one membership upsert naming its sub-interface.
func TestATerminatorCircuitJoinsAGroupAsAPortCircuitDoes(t *testing.T) {
	d, api := withVxlan(t)
	mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity())
	g := srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")
	g.GetSrg().LogicalPorts = []string{"access0", "vx-1"}
	mustApply(t, d, "srg", "srg-1", g)
	srgCalls := func() []string {
		var out []string
		for _, c := range api.calls {
			if strings.HasPrefix(c, "srg ") {
				out = append(out, c)
			}
		}
		api.calls = nil
		return out
	}
	srgCalls()
	mustApply(t, d, "attachment_circuit", "ac-1", qinqAC())
	assertCalls(t, srgCalls(), []string{"srg srg-1 vmac=02:00:5e:00:01:01 members=[102] add=true"})
	mustApply(t, d, "attachment_circuit", "ac-vx", vxlanAC("ac-vx", &upv1.Tag{Vid: 100}, &upv1.Tag{Vid: 200}))
	assertCalls(t, srgCalls(), []string{"srg srg-1 vmac=02:00:5e:00:01:01 members=[102 103] add=true"})
	// Its sub-interface goes with it, and the plugin drops a deleted
	// interface from its groups by itself: no call.
	mustDelete(t, d, "attachment_circuit", "ac-vx")
	assertCalls(t, srgCalls(), nil)
}

// design/vxlan.md "Arrival": a punt from a circuit inside a terminator,
// or an unmatched frame on the tunnel itself, names the terminator in
// the composed arrival with the inner frame's tags and TPIDs, never a
// port; a backup member's are dropped at the edge as a port's are.
func TestVxlanArrivalNamesTheTerminator(t *testing.T) {
	f := newFakePlugin(t, 1, 8, 8, 512)
	d := startDriver(t, f, map[uint32]string{1: "access0"})
	d.circuits.putTerminator(&terminator{ID: "vx-1", SwIfIndex: 4}, net.HardwareAddr{2, 0xfe, 0, 0, 0, 4})
	d.circuits.put(&circuit{ACID: "ac-vx", PortName: "vx-1", SwIfIndex: 6, OwnsSubif: true, SubID: 100 << 12})

	frame := qinqFrame()
	frame[12], frame[13] = 0x88, 0xa8 // an 802.1ad outer tag, as the wire carried it
	f.punt(0, 6, protoDHCPv4, frame, 1)
	up := waitPunt(t, d)
	h := up.GetCircuit().GetHandover()
	if up.GetCircuit().GetAcId() != "ac-vx" || h.GetVxlanTerminator() != "vx-1" || len(h.GetTags()) != 2 ||
		h.GetTags()[0].GetVid() != 100 || h.GetTags()[0].GetTpid() != 0x88a8 ||
		h.GetTags()[1].GetVid() != 200 || h.GetTags()[1].GetTpid() != 0x8100 {
		t.Fatalf("arrival %v", up.GetCircuit())
	}

	f.punt(0, 4, protoDHCPv4, untaggedFrame(), 2)
	up = waitPunt(t, d)
	if up.GetCircuit().GetAcId() != "" || up.GetCircuit().GetHandover().GetVxlanTerminator() != "vx-1" ||
		len(up.GetCircuit().GetHandover().GetTags()) != 0 || up.GetCircuit().GetVlan() != nil {
		t.Fatalf("unmatched arrival %v", up.GetCircuit())
	}

	d.putSrg(&srgState{id: "srg-1", ports: []string{"vx-1"}, active: false})
	f.punt(0, 6, protoDHCPv4, qinqFrame(), 3)
	waitFor(t, "backup drop", func() bool { return d.Stats().BackupDrops == 1 })
	select {
	case frame := <-d.Punts():
		t.Fatalf("punt inside a backup terminator reached the CP: %v", frame)
	case <-time.After(200 * time.Millisecond):
	}
}

func waitPunt(t *testing.T, d *Driver) *cpriv1.UpFrame {
	t.Helper()
	select {
	case up := <-d.Punts():
		return up
	case <-time.After(5 * time.Second):
		t.Fatal("no punt")
		return nil
	}
}

// The CP answers with the arrival it was given: the frame leaves on the
// tunnel with the arrival's tags (an inner-any circuit's inner tag is
// only there), with or without the circuit's id.
func TestInjectInsideATerminator(t *testing.T) {
	f := newFakePlugin(t, 1, 8, 8, 512)
	d := startDriver(t, f, map[uint32]string{1: "access0"})
	d.circuits.putTerminator(&terminator{ID: "vx-1", SwIfIndex: 4}, net.HardwareAddr{2, 0xfe, 0, 0, 0, 4})
	d.circuits.put(&circuit{ACID: "ac-vx", PortName: "vx-1", SwIfIndex: 6, OwnsSubif: true, SubID: 100 << 12,
		SubifFlags: uint32(interface_types.SUB_IF_API_FLAG_TWO_TAGS | interface_types.SUB_IF_API_FLAG_INNER_VLAN_ID_ANY)})
	arrival := &cpriv1.CircuitRef_Handover{Handover: &cpriv1.HandoverArrival{
		Parent: &cpriv1.HandoverArrival_VxlanTerminator{VxlanTerminator: "vx-1"},
		Tags:   []*cpriv1.ArrivalTag{{Vid: 100, Tpid: 0x8100}, {Vid: 7, Tpid: 0x8100}},
	}}
	for _, acID := range []string{"ac-vx", ""} {
		if err := d.Inject(&cpriv1.CpFrame{
			Target:    &cpriv1.CpFrame_Circuit{Circuit: &cpriv1.CircuitRef{AcId: acID, Arrival: arrival}},
			ClientMac: "02:00:00:00:00:42", Payload: ipv4Payload(),
		}); err != nil {
			t.Fatal(err)
		}
		out := f.readEgress()
		if len(out) != 1 || out[0].SwIfIndex != 4 || !bytes.Equal(out[0].Payload[6:12], []byte{2, 0xfe, 0, 0, 0, 4}) {
			t.Fatalf("egress %+v", out)
		}
		if outer, inner := vlanTags(out[0].Payload); outer != 100 || inner != 7 {
			t.Fatalf("tags %d/%d, want the arrival's 100/7", outer, inner)
		}
	}
	mustFail(t, d.Inject(&cpriv1.CpFrame{Target: &cpriv1.CpFrame_Circuit{Circuit: &cpriv1.CircuitRef{
		Arrival: &cpriv1.CircuitRef_Handover{Handover: &cpriv1.HandoverArrival{
			Parent: &cpriv1.HandoverArrival_VxlanTerminator{VxlanTerminator: "vx-9"}}}}},
		ClientMac: "02:00:00:00:00:42", Payload: ipv4Payload()}), "unknown port \"vx-9\"")
}

// Rule 10: after an agent restart under a running VPP, a terminator
// learned by EVPN is re-applied with the remote its adopted tunnel
// holds, so the re-apply sends nothing and takes no remote away before
// the routing stack has read its own; an adopted tunnel with no remote
// stays with none.
func TestAdoptKeepsTheRemoteLearnedByEvpn(t *testing.T) {
	for _, held := range []string{"198.51.100.7", ""} {
		d := adoptingDriver(map[string]string{"eth1": "access0"})
		d.caps.Vxlan = true
		api := &fakeAPI{
			ifs: []ifDetail{
				{Index: 1, Name: "host-eth1", AdminUp: true, MAC: net.HardwareAddr{2, 0xfe, 0, 0, 0, 1}, MTU: 1500},
				{Index: 4, Name: "vxlan_tunnel0", Tag: "osvbng:vxlan_terminator:vx-1", AdminUp: true,
					MAC: net.HardwareAddr{2, 0xfe, 0, 0, 0, 4}, MTU: 1500},
			},
			vxlanTunnels: map[uint32]vxlanArgs{4: {Src: "192.0.2.1", Dst: held, SrcPort: 4789, DstPort: 4789,
				VNI: 5001, DecapNext: vxlanDecapEthernet}},
		}
		d.mu.Lock()
		d.client = api
		d.mu.Unlock()
		if _, err := d.adopt(context.Background(), api); err != nil {
			t.Fatal(err)
		}
		api.calls = nil
		mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity(func(vt *upv1.VxlanTerminator) { vt.RemoteAddress, vt.Evpn = "", &upv1.VxlanEvpn{} }))
		assertCalls(t, api.calls, nil)
		if s := d.VxlanTerminatorStatuses(); len(s) != 1 || s[0].GetRemoteAddress() != held {
			t.Fatalf("held %q: status %v", held, s)
		}
	}
}

// ADR 0022 for terminators: after an agent restart under a running VPP
// the tunnel is found by its tag with its args from the vxlan dump,
// the circuit inside is adopted on it and the group's ports name it;
// the mirror's re-apply of the same terminator and circuit sends
// nothing. A tunnel whose args differ from the entity is the change
// path's.
func TestAdoptClaimsATerminatorByItsTag(t *testing.T) {
	d := adoptingDriver(map[string]string{"eth1": "access0"})
	d.caps.Vxlan = true
	flags, subID := subifSpec(handover{stack: []tag{{vid: 100}}})
	api := &fakeAPI{
		ifs: []ifDetail{
			{Index: 1, Name: "host-eth1", AdminUp: true, MAC: net.HardwareAddr{2, 0xfe, 0, 0, 0, 1}, MTU: 1500},
			{Index: 4, Name: "vxlan_tunnel0", Tag: "osvbng:vxlan_terminator:vx-1", AdminUp: true,
				MAC: net.HardwareAddr{2, 0xfe, 0, 0, 0, 4}, MTU: 1500},
			{Index: 6, Name: "vxlan_tunnel0.100", Sup: 4, Tag: "osvbng:attachment_circuit:ac-vx", AdminUp: true,
				SubID: subID, NTags: 1, Outer: 100, SubFlags: uint32(flags), MTU: 1500},
			{Index: 7, Name: "vxlan_tunnel1", Tag: "osvbng:vxlan_terminator:vx-gone", AdminUp: true},
		},
		punts:   map[uint32][]uint8{6: {protoDHCPv4}},
		ipoeIfs: []uint32{6},
		vxlanTunnels: map[uint32]vxlanArgs{4: {Src: "192.0.2.1", Dst: "198.51.100.7", SrcPort: 4789, DstPort: 4789,
			VNI: 5001, DecapNext: vxlanDecapEthernet}},
		srgs:       []srgDetail{{name: "srg-1", vmac: net.HardwareAddr{2, 0, 0x5e, 0, 1, 1}}},
		srgMembers: map[string][]uint32{"srg-1": {6}},
	}
	d.mu.Lock()
	d.client = api
	d.mu.Unlock()
	rep, err := d.adopt(context.Background(), api)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Terminators != 1 || rep.Circuits != 1 || rep.Unknown != 1 {
		t.Fatalf("report %+v, want one terminator, its circuit, the untunneled tag unknown", rep)
	}
	if c, ok := d.circuits.circuitByAC("ac-vx"); !ok || c.PortName != "vx-1" {
		t.Fatalf("circuit inside adopted as %+v", c)
	}
	if g := d.groupsOnPort("vx-1"); len(g) != 1 {
		t.Fatalf("the group's ports %v do not name the terminator", g)
	}
	api.calls = nil
	mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity())
	mustApply(t, d, "attachment_circuit", "ac-vx", vxlanAC("ac-vx", &upv1.Tag{Vid: 100}))
	assertCalls(t, api.calls, nil)

	// The key edited while the agent was away, its remote and its VNI,
	// is the one update on the adopted tunnel, the circuit inside kept.
	mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity(func(vt *upv1.VxlanTerminator) {
		vt.RemoteAddress, vt.Vni = "198.51.100.8", 5002
	}))
	assertCalls(t, api.calls, []string{"vxlan update 4 src=192.0.2.1 dst=198.51.100.8 ports=4789/4789 table=0 vni=5002 decap=2"})

	// A tunnel adopted decapsulating into l2-input is no update: with a
	// circuit inside it is refused rather than deleted with the circuit.
	d = adoptingDriver(map[string]string{"eth1": "access0"})
	d.caps.Vxlan = true
	l2 := api.vxlanTunnels[4]
	l2.DecapNext = 1
	api.vxlanTunnels = map[uint32]vxlanArgs{4: l2}
	d.mu.Lock()
	d.client = api
	d.mu.Unlock()
	if _, err := d.adopt(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	mustFail(t, d.ApplyEntity("vxlan_terminator", "vx-1", terminatorEntity()),
		"address family or decap next changed with attachment_circuit ac-vx still inside")

	// A VPP without the plugin adopts no terminator, and a dump that
	// fails fails the adoption.
	d = adoptingDriver(map[string]string{"eth1": "access0"})
	if rep, err := d.adopt(context.Background(), api); err != nil || rep.Terminators != 0 {
		t.Fatalf("adopted %+v %v without the plugin", rep, err)
	}
	d = adoptingDriver(map[string]string{"eth1": "access0"})
	d.caps.Vxlan = true
	api.failDump = "vxlan_tunnels"
	if _, err := d.adopt(context.Background(), api); err == nil || !strings.Contains(err.Error(), "vxlan_tunnels") {
		t.Fatalf("adopt = %v, want the dump's failure", err)
	}
}

// ADR 0067 point 2 reads every logical port of a group: a terminator is
// reported under its id, up while its tunnel is admin up with a
// remote; an untagged circuit inside that is disabled takes it down.
func TestPortStatusesReportTerminators(t *testing.T) {
	d, _ := withVxlan(t)
	mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity())
	if got := d.PortStatuses(); len(got) != 1 || got[0].GetPort() != "vx-1" || !got[0].GetLinkUp() {
		t.Fatalf("port statuses %v", got)
	}
	flat := vxlanAC("ac-flat")
	flat.GetAttachmentCircuit().Enabled = false
	mustApply(t, d, "attachment_circuit", "ac-flat", flat)
	if got := d.PortStatuses(); len(got) != 1 || got[0].GetLinkUp() {
		t.Fatalf("port statuses %v, want vx-1 down", got)
	}
}

// TRANSPORT_VXLAN is advertised only when the patched vxlan plugin
// answered, which is the patch's own message in VPP's message table: a
// stock plugin, with every other vxlan message, is not enough.
func TestVxlanCapability(t *testing.T) {
	d, _ := newEntityDriver(t)
	if slices.Contains(d.Capabilities().GetTransports(), upv1.Transport_TRANSPORT_VXLAN) {
		t.Fatal("vxlan advertised without the plugin")
	}
	d.caps.Vxlan = true
	if !slices.Contains(d.Capabilities().GetTransports(), upv1.Transport_TRANSPORT_VXLAN) {
		t.Fatal("vxlan not advertised with the plugin")
	}

	mustFail(t, queryVxlan(&fakeConn{}), "cannot say which messages")
	stock := &tableConn{known: []string{"vxlan_add_del_tunnel_v3", "vxlan_tunnel_v2_dump"}}
	mustFail(t, queryVxlan(stock), "vxlan_tunnel_update")
	if err := queryVxlan(&tableConn{known: append(stock.known, "vxlan_tunnel_update")}); err != nil {
		t.Fatal(err)
	}
}

// tableConn is a connection whose message table knows the messages
// named.
type tableConn struct {
	fakeConn
	known []string
}

func (c *tableConn) GetMessageID(m api.Message) (uint16, error) {
	if !slices.Contains(c.known, m.GetMessageName()) {
		return 0, fmt.Errorf("unknown message: %s", m.GetMessageName())
	}
	return 7, nil
}

// The govpp side: the add and the delete carry the args with VPP's
// numbering asked for and the Ethernet mode, a refusal names the
// message, TUNNEL_EXIST is the add's errTunnelExists and NO_SUCH_ENTRY
// the delete's success (rule 12), the update carries the whole key to
// the tunnel's index, and the dump reads back the args the add took.
func TestGovppClientVxlan(t *testing.T) {
	ctx := context.Background()
	args := vxlanArgs{Src: "192.0.2.1", Dst: "198.51.100.7", SrcPort: 4789, DstPort: 4789, Table: 7, VNI: 5001, DecapNext: 2}
	conn := &fakeConn{reply: func(_, reply api.Message) {
		if r, ok := reply.(*vxlan.VxlanAddDelTunnelV3Reply); ok {
			r.SwIfIndex = 9
		}
	}}
	c := newGovppClient(conn)
	if sw, err := c.VxlanTunnelAdd(ctx, args); err != nil || sw != 9 {
		t.Fatalf("add = %d, %v", sw, err)
	}
	if err := c.VxlanTunnelDel(ctx, args); err != nil {
		t.Fatal(err)
	}
	add, del := conn.requests[0].(*vxlan.VxlanAddDelTunnelV3), conn.requests[1].(*vxlan.VxlanAddDelTunnelV3)
	if !add.IsAdd || del.IsAdd || add.Instance != ^uint32(0) || add.IsL3 || add.EncapVrfID != 7 || add.Vni != 5001 ||
		add.DecapNextIndex != 2 || add.SrcPort != 4789 || add.DstPort != 4789 || add.SrcAddress.String() != "192.0.2.1" ||
		add.DstAddress.String() != "198.51.100.7" {
		t.Fatalf("add %+v del %+v", add, del)
	}
	moved := args
	moved.Src, moved.Dst, moved.SrcPort, moved.DstPort, moved.Table, moved.VNI = "192.0.2.2", "198.51.100.8", 4790, 4790, 8, 5002
	if err := c.VxlanTunnelUpdate(ctx, 9, moved); err != nil {
		t.Fatal(err)
	}
	if u := conn.requests[2].(*vxlan.VxlanTunnelUpdate); u.SwIfIndex != 9 || u.SrcAddress.String() != "192.0.2.2" ||
		u.DstAddress.String() != "198.51.100.8" || u.SrcPort != 4790 || u.DstPort != 4790 || u.EncapVrfID != 8 || u.Vni != 5002 {
		t.Fatalf("update %+v", u)
	}

	c = newGovppClient(&fakeConn{invokeErr: errVPP})
	if err := c.VxlanTunnelUpdate(ctx, 9, args); !errors.Is(err, errVPP) || !strings.Contains(err.Error(), "vxlan_tunnel_update") {
		t.Fatalf("update = %v", err)
	}
	for _, bad := range []vxlanArgs{{Src: "nope", Dst: "198.51.100.7"}, {Src: "192.0.2.1", Dst: "nope"}} {
		if err := c.VxlanTunnelUpdate(ctx, 9, bad); err == nil || !strings.Contains(err.Error(), "\"nope\"") {
			t.Fatalf("update %+v = %v", bad, err)
		}
	}

	c = newGovppClient(&fakeConn{invokeErr: api.TUNNEL_EXIST})
	if _, err := c.VxlanTunnelAdd(ctx, args); !errors.Is(err, errTunnelExists) {
		t.Fatalf("add over a held key = %v", err)
	}
	c = newGovppClient(&fakeConn{invokeErr: api.NO_SUCH_ENTRY})
	if err := c.VxlanTunnelDel(ctx, args); err != nil {
		t.Fatalf("delete of a tunnel vpp does not hold = %v", err)
	}

	c = newGovppClient(&fakeConn{invokeErr: errVPP})
	if _, err := c.VxlanTunnelAdd(ctx, args); !errors.Is(err, errVPP) || !strings.Contains(err.Error(), "vxlan_add_del_tunnel_v3") {
		t.Fatalf("add = %v", err)
	}
	if err := c.VxlanTunnelDel(ctx, args); !errors.Is(err, errVPP) || !strings.Contains(err.Error(), "vxlan_add_del_tunnel_v3 delete") {
		t.Fatalf("del = %v", err)
	}
	for _, bad := range []vxlanArgs{{Src: "nope", Dst: "198.51.100.7"}, {Src: "192.0.2.1", Dst: "nope"}} {
		if _, err := c.VxlanTunnelAdd(ctx, bad); err == nil || !strings.Contains(err.Error(), "\"nope\"") {
			t.Fatalf("add %+v = %v", bad, err)
		}
		if err := c.VxlanTunnelDel(ctx, bad); err == nil || !strings.Contains(err.Error(), "\"nope\"") {
			t.Fatalf("del %+v = %v", bad, err)
		}
	}

	src, _ := ip_types.ParseAddress("192.0.2.1")
	dst, _ := ip_types.ParseAddress("198.51.100.7")
	tunnels, err := newGovppClient(&fakeConn{stream: fakeStream{msgs: []api.Message{&vxlan.VxlanTunnelV2Details{
		SwIfIndex: 9, SrcAddress: src, DstAddress: dst, SrcPort: 4789, DstPort: 4789, EncapVrfID: 7, Vni: 5001, DecapNextIndex: 2,
	}}}}).VxlanTunnelDump(ctx)
	if err != nil || tunnels[9] != args {
		t.Fatalf("dump = %+v, %v", tunnels, err)
	}
	if _, err := newGovppClient(&fakeConn{streamErr: errVPP}).VxlanTunnelDump(ctx); !errors.Is(err, errVPP) {
		t.Fatalf("dump open = %v", err)
	}
	if _, err := newGovppClient(&fakeConn{stream: fakeStream{recvErr: errVPP}}).VxlanTunnelDump(ctx); !errors.Is(err, errVPP) {
		t.Fatalf("dump recv = %v", err)
	}

	// No remote (vxlan.api 2.3.0): the zero address of the local's
	// family on the add and the update, and read back as none.
	for _, local := range []string{"192.0.2.1", "2001:db8::1"} {
		none := vxlanArgs{Src: local, SrcPort: 4789, DstPort: 4789, VNI: 5001, DecapNext: 2}
		conn := &fakeConn{}
		c := newGovppClient(conn)
		if _, err := c.VxlanTunnelAdd(ctx, none); err != nil {
			t.Fatal(err)
		}
		if err := c.VxlanTunnelUpdate(ctx, 9, none); err != nil {
			t.Fatal(err)
		}
		add, upd := conn.requests[0].(*vxlan.VxlanAddDelTunnelV3), conn.requests[1].(*vxlan.VxlanTunnelUpdate)
		srcAf := add.SrcAddress.Af
		if add.DstAddress.Af != srcAf || upd.DstAddress.Af != srcAf || !add.DstAddress.ToIP().IsUnspecified() || !upd.DstAddress.ToIP().IsUnspecified() {
			t.Fatalf("%s: no remote sent as %v and %v", local, add.DstAddress, upd.DstAddress)
		}
		src, _ := ip_types.ParseAddress(local)
		tunnels, err := newGovppClient(&fakeConn{stream: fakeStream{msgs: []api.Message{&vxlan.VxlanTunnelV2Details{
			SwIfIndex: 9, SrcAddress: src, DstAddress: ip_types.Address{Af: src.Af}, SrcPort: 4789, DstPort: 4789, Vni: 5001, DecapNextIndex: 2,
		}}}}).VxlanTunnelDump(ctx)
		if err != nil || tunnels[9] != none {
			t.Fatalf("%s: dump = %+v, %v", local, tunnels, err)
		}
	}
}

// EVPN-7, EVPN-8, VXL-11; design/vxlan.md "The dataplane": a terminator
// learned by EVPN is made with no remote; a remote given is one in-place
// update, an unchanged one no call (rule 12), none again one update;
// the remote is held across a delete of nothing and re-apply, and a
// terminator applied after its remote was given is made with it; the
// status reads the remote in force; a remote that is no unicast VTEP of
// the terminator's family is refused and not held.
func TestVxlanRemoteLearnedByEvpn(t *testing.T) {
	d, api := withVxlan(t)
	evpn := func(vt *upv1.VxlanTerminator) { vt.RemoteAddress, vt.Evpn = "", &upv1.VxlanEvpn{} }
	if !d.Capabilities().GetVxlanEvpn() {
		t.Fatal("vxlan_evpn not advertised with the patched plugin")
	}
	api.calls = nil
	mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity(evpn))
	none := "src=192.0.2.1 dst= ports=4789/4789 table=0 vni=5001 decap=2"
	assertCalls(t, api.calls, []string{"vxlan add " + none + " -> 101", "tag 101 osvbng:vxlan_terminator:vx-1", "mtu 101 1500"})
	// No remote is the terminator's own state; its link reads its admin
	// state (Brandon, 2026-12-07), so the group does not move on it.
	if s := d.VxlanTerminatorStatuses(); len(s) != 1 || s[0].GetRemoteAddress() != "" || !d.PortStatuses()[0].GetLinkUp() {
		t.Fatalf("no remote reads %v, %v", s, d.PortStatuses())
	}

	api.calls = nil
	leaf := netip.MustParseAddr("198.51.100.9")
	if err := d.SetVxlanRemote("vx-1", leaf); err != nil {
		t.Fatal(err)
	}
	learned := "src=192.0.2.1 dst=198.51.100.9 ports=4789/4789 table=0 vni=5001 decap=2"
	assertCalls(t, api.calls, []string{"vxlan update 101 " + learned})
	if s := d.VxlanTerminatorStatuses(); s[0].GetRemoteAddress() != "198.51.100.9" || !d.PortStatuses()[0].GetLinkUp() {
		t.Fatalf("a remote reads %v", s)
	}
	api.calls = nil
	if err := d.SetVxlanRemote("vx-1", leaf); err != nil {
		t.Fatal(err)
	}
	mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity(evpn))
	assertCalls(t, api.calls, nil)
	if err := d.SetVxlanRemote("vx-1", netip.Addr{}); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"vxlan update 101 " + none})

	for _, bad := range []string{"2001:db8::9", "192.0.2.1", "224.0.0.1"} {
		if err := d.SetVxlanRemote("vx-1", netip.MustParseAddr(bad)); err == nil || !strings.Contains(err.Error(), "vxlan_terminator vx-1: learned remote "+bad) {
			t.Fatalf("%s: %v", bad, err)
		}
	}
	api.failNext = "vxlan update"
	if err := d.SetVxlanRemote("vx-1", leaf); err == nil || !strings.Contains(err.Error(), "vxlan_terminator vx-1: remote 198.51.100.9: injected failure") {
		t.Fatalf("a refused update: %v", err)
	}
	api.calls = nil
	if err := d.SetVxlanRemote("vx-1", leaf); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"vxlan update 101 " + learned})

	// A remote given before the terminator is applied, in this life or
	// across a delete and an add, is the one it is made with.
	d2, api2 := withVxlan(t)
	if err := d2.SetVxlanRemote("vx-1", leaf); err != nil {
		t.Fatal(err)
	}
	mustApply(t, d2, "vxlan_terminator", "vx-1", terminatorEntity(evpn))
	assertCalls(t, api2.calls[:1], []string{"vxlan add " + learned + " -> 101"})
	mustDelete(t, d2, "vxlan_terminator", "vx-1")
	api2.calls = nil
	mustApply(t, d2, "vxlan_terminator", "vx-1", terminatorEntity(evpn))
	assertCalls(t, api2.calls[:1], []string{"vxlan add " + none + " -> 102"})

	// Turned static, the entity's remote is the tunnel's and a learned one
	// changes nothing.
	api2.calls = nil
	mustApply(t, d2, "vxlan_terminator", "vx-1", terminatorEntity())
	if err := d2.SetVxlanRemote("vx-1", leaf); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api2.calls, []string{"vxlan update 102 " + tunnelArgs})
	mustFail(t, d2.ApplyEntity("vxlan_terminator", "vx-1", terminatorEntity(func(vt *upv1.VxlanTerminator) { vt.Evpn = &upv1.VxlanEvpn{} })),
		"a remote address and evpn both")
	mustFail(t, d2.ApplyEntity("vxlan_terminator", "vx-1", terminatorEntity(func(vt *upv1.VxlanTerminator) { vt.RemoteAddress = "" })),
		"no remote address, and not learned by evpn")
}

// A learned remote that cannot reach the tunnel now is an error for the
// routing stack's retry, and is held for when it can: a terminator
// whose Vrf left this UP, a dataplane between attachments. A terminator
// re-applied in a shape its held remote does not fit (the remote is now
// its local address) is made with none rather than refused (EVPN-10).
func TestVxlanRemoteThatCannotReachTheTunnel(t *testing.T) {
	evpn := func(vt *upv1.VxlanTerminator) { vt.RemoteAddress, vt.Evpn = "", &upv1.VxlanEvpn{} }
	leaf := netip.MustParseAddr("198.51.100.9")

	d, api := withVxlan(t)
	mustApply(t, d, "vrf", "core", vrfEntity("core"))
	mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity(evpn, func(vt *upv1.VxlanTerminator) { vt.NetworkInstance = "core" }))
	mustDelete(t, d, "vrf", "core")
	api.calls = nil
	mustFail(t, d.SetVxlanRemote("vx-1", leaf), `vxlan_terminator vx-1: network instance "core" is not on this UP`)
	assertCalls(t, api.calls, nil)

	d, api = withVxlan(t)
	mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity(evpn))
	disconnect(d)
	mustFail(t, d.SetVxlanRemote("vx-1", leaf), "not connected")
	reconnect(d, api)
	api.calls = nil
	mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity(evpn))
	assertCalls(t, api.calls, []string{"vxlan update 101 src=192.0.2.1 dst=198.51.100.9 ports=4789/4789 table=0 vni=5001 decap=2"})

	api.calls = nil
	mustApply(t, d, "vxlan_terminator", "vx-1", terminatorEntity(evpn, func(vt *upv1.VxlanTerminator) { vt.LocalAddress = "198.51.100.9" }))
	assertCalls(t, api.calls, []string{"vxlan update 101 src=198.51.100.9 dst= ports=4789/4789 table=0 vni=5001 decap=2"})
}

// The status lists no terminator as none at all, and several sorted by
// id whatever order they were applied in.
func TestVxlanTerminatorStatusesAreSortedById(t *testing.T) {
	d, _ := withVxlan(t)
	if s := d.VxlanTerminatorStatuses(); s != nil {
		t.Fatalf("no terminator reads %v", s)
	}
	for _, id := range []string{"vx-2", "vx-1", "vx-3"} {
		mustApply(t, d, "vxlan_terminator", id, terminatorEntity(func(vt *upv1.VxlanTerminator) {
			vt.Id, vt.Vni = id, 5000+uint32(id[3]-'0')
		}))
	}
	var ids []string
	for _, s := range d.VxlanTerminatorStatuses() {
		ids = append(ids, s.GetId())
	}
	if strings.Join(ids, ",") != "vx-1,vx-2,vx-3" {
		t.Fatalf("statuses in order %v", ids)
	}
}
