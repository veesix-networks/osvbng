// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package frr

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/kernelnet"
)

// refusingKernel is kernelRoutes with one call the kernel refuses.
type refusingKernel struct {
	*kernelRoutes
	vrfs, list, set, del error
}

func (r *refusingKernel) Vrfs() (map[string]uint32, error) {
	if r.vrfs != nil {
		return nil, r.vrfs
	}
	return r.kernelRoutes.Vrfs()
}

func (r *refusingKernel) SubscriberRoutes() ([]kernelnet.SubscriberRoute, error) {
	if r.list != nil {
		return nil, r.list
	}
	return r.kernelRoutes.SubscriberRoutes()
}

func (r *refusingKernel) SetSubscriberRoute(route kernelnet.SubscriberRoute) error {
	if r.set != nil {
		return r.set
	}
	return r.kernelRoutes.SetSubscriberRoute(route)
}

func (r *refusingKernel) DeleteSubscriberRoute(route kernelnet.SubscriberRoute) error {
	if r.del != nil {
		return r.del
	}
	return r.kernelRoutes.DeleteSubscriberRoute(route)
}

// ADR 0118: the subscriber routes are brought to the groups' states at
// each commit. A kernel that refuses a step fails the commit with its
// reason, at whichever step: the VRFs' tables, the first sweep of what
// an earlier life left, a removal, a write. The commit after a kernel
// that answers again does what was owed.
func TestACommitFailsOnAKernelThatRefusesASubscriberRouteStep(t *testing.T) {
	stranger := subKey{table: 254, prefix: netip.MustParsePrefix("203.0.113.9/32")}
	for step, refuse := range map[string]func(*refusingKernel){
		"the vrf listing": func(k *refusingKernel) { k.vrfs = errors.New("netlink: vrfs") },
		"the first sweep": func(k *refusingKernel) { k.list = errors.New("netlink: dump") },
		"a removal":       func(k *refusingKernel) { k.del = errors.New("netlink: del") },
		"a write":         func(k *refusingKernel) { k.set = errors.New("netlink: add") },
	} {
		d, _, _ := testDriver(t)
		k := &refusingKernel{kernelRoutes: &kernelRoutes{vrfList: vrfList{vrfs: map[string]uint32{}}, held: map[subKey]uint32{stranger: 0}}}
		d.kn = k
		d.SetSubscriberGroup("srg-1", true)
		d.SetGroupState("srg-1", true)
		d.SetSessionRoutes("s1", "srg-1", []contract.SubscriberRoute{route("", "192.0.2.64/29", 100)})
		refuse(k)
		if err := d.Commit(); err == nil || !strings.Contains(err.Error(), "netlink: ") {
			t.Fatalf("%s refused: %v", step, err)
		}
		*k = refusingKernel{kernelRoutes: k.kernelRoutes}
		if err := d.Commit(); err != nil {
			t.Fatalf("%s, then a kernel that answers: %v", step, err)
		}
		if _, there := k.held[stranger]; there {
			t.Errorf("%s: the stranger is still in the table", step)
		}
		if tag, ok := k.held[subKey{table: 254, prefix: netip.MustParsePrefix("192.0.2.64/29")}]; !ok || tag != 100 {
			t.Errorf("%s: the session's route is not in the table: %v", step, k.held)
		}
	}
}

// What changes nothing asks for nothing: a group told the state it has,
// a session with no routes losing them, and a route event whose prefix
// is no prefix.
func TestSubscriberRouteChangesThatChangeNothing(t *testing.T) {
	d, _, _ := testDriver(t)
	k := &kernelRoutes{vrfList: vrfList{vrfs: map[string]uint32{}}, held: map[subKey]uint32{}}
	d.kn = k
	d.SetSubscriberGroup("srg-1", true)
	d.SetGroupState("srg-1", true)
	d.SetSessionRoutes("s1", "srg-1", []contract.SubscriberRoute{route("", "192.0.2.64/29", 100)})
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	k.took(t, "set 254 192.0.2.64/29 100")

	d.SetSubscriberGroup("srg-1", true)
	d.SetSessionRoutes("never-seen", "srg-1", nil)
	d.onRoute(kernelnet.RouteEvent{Table: 254, Dst: "not a prefix", Protocol: kernelnet.SubscriberRouteProtocol})
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	k.took(t)
}

// The bgpd that runs is read from its pid file and its process: none
// when there is no file, none when the process the file names is gone
// (bgpd died between the two reads), and whether it was started to
// take over preserved forwarding, which this test's own process was
// not.
func TestTheBgpdThatRunsIsReadFromItsPidFile(t *testing.T) {
	was := bgpdPidFile
	t.Cleanup(func() { bgpdPidFile = was })
	bgpdPidFile = filepath.Join(t.TempDir(), "bgpd.pid")
	if _, ok := readBgpd(); ok {
		t.Fatal("a bgpd with no pid file")
	}
	os.WriteFile(bgpdPidFile, []byte("4194999\n"), 0o644)
	if _, ok := readBgpd(); ok {
		t.Fatal("a bgpd whose process is gone")
	}
	os.WriteFile(bgpdPidFile, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o644)
	if l, ok := readBgpd(); !ok || l.pid != fmt.Sprint(os.Getpid()) || l.preserved {
		t.Fatalf("this process as bgpd: %+v, %v", l, ok)
	}
}

// A table that empties before the neighbors were ever read has nothing
// to forget: the instance still says they have not been read.
func TestATableThatEmptiesBeforeAnyReadForgetsNothing(t *testing.T) {
	d, _, _ := testDriver(t)
	d.st = labState(t)
	d.kn = vrfList{vrfs: map[string]uint32{"internet": 3}}
	ev := kernelnet.RouteEvent{Table: kernelnet.MainTable, Dst: "10.100.0.0/24", Protocol: unix.RTPROT_OSPF, Add: true}
	d.onRoute(ev)
	ev.Add = false
	d.onRoute(ev)
	ev.Add = true
	d.onRoute(ev)
	for _, s := range d.InstanceStatuses() {
		if s.GetVrfId() == "" && (s.GetHealthy() || s.GetDetail() != "the routing protocols' neighbors have not been read yet") {
			t.Fatalf("default instance: %v", s)
		}
	}
}

// LDP with two address families is written a family at a time, and a
// family with no interface has no interface block.
func TestAnLdpFamilyWithNoInterfaceHasNoInterfaceBlock(t *testing.T) {
	s := newState()
	mustApply(t, s, "ldp_instance", "default", &upv1.LdpInstance{Id: "default", RouterId: "10.254.0.1",
		AddressFamilies: []*upv1.LdpAddressFamily{
			{Family: upv1.AddressFamily_ADDRESS_FAMILY_IPV4_UNICAST, TransportAddress: "10.254.0.1", InterfaceIds: []string{"core0"}},
			{Family: upv1.AddressFamily_ADDRESS_FAMILY_IPV6_UNICAST, TransportAddress: "2001:db8:fe::1"}}})
	placed, _ := s.placePrefixes()
	conf := render(s, placed).conf
	if n := strings.Count(conf, "\n  interface "); n != 1 {
		t.Fatalf("%d interface blocks, want the IPv4 family's one:\n%s", n, conf)
	}
	if !strings.Contains(conf, "discovery transport-address 2001:db8:fe::1") {
		t.Fatalf("the IPv6 family's transport address is not written:\n%s", conf)
	}
}

// A host with no bgpd running has no bgpd to note: nothing is held for
// one and nothing said of a new one.
func TestNoBgpdIsNoNewBgpd(t *testing.T) {
	d, _, _ := testDriver(t)
	d.bgpd = func() (bgpdLife, bool) { return bgpdLife{}, false }
	if d.noteBgpd() {
		t.Fatal("no bgpd was noted as a new one")
	}
}
