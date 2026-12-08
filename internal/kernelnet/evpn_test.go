// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package kernelnet

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// fakeMirrorLink records the mirror's netlink calls over a set of
// devices by name; fail makes the named call fail, and lookupFail the
// lookup of the device named with an error other than its absence.
type fakeMirrorLink struct {
	links      map[string]netlink.Link
	calls      []string
	next       int
	fail       string
	lookupFail string
}

func newFakeMirrorLink() *fakeMirrorLink {
	return &fakeMirrorLink{links: map[string]netlink.Link{}, next: 10}
}

func (f *fakeMirrorLink) call(c string) error {
	f.calls = append(f.calls, c)
	if f.fail != "" && strings.HasPrefix(c, f.fail) {
		return errors.New("refused")
	}
	return nil
}

func (f *fakeMirrorLink) LinkByName(name string) (netlink.Link, error) {
	if name == f.lookupFail {
		return nil, unix.EIO
	}
	if l, ok := f.links[name]; ok {
		return l, nil
	}
	return nil, netlink.LinkNotFoundError{}
}

func (f *fakeMirrorLink) LinkAdd(l netlink.Link) error {
	if err := f.call("add " + l.Attrs().Name); err != nil {
		return err
	}
	f.next++
	l.Attrs().Index = f.next
	f.links[l.Attrs().Name] = l
	return nil
}

func (f *fakeMirrorLink) LinkDel(l netlink.Link) error {
	if err := f.call("del " + l.Attrs().Name); err != nil {
		return err
	}
	delete(f.links, l.Attrs().Name)
	return nil
}

func (f *fakeMirrorLink) LinkSetIP6AddrGenMode(l netlink.Link, mode int) error {
	if mode != addrGenModeNone {
		return errors.New("not none")
	}
	return f.call("ipv6-off " + l.Attrs().Name)
}

func (f *fakeMirrorLink) LinkSetMaster(l, master netlink.Link) error {
	if err := f.call("master " + l.Attrs().Name + " " + master.Attrs().Name); err != nil {
		return err
	}
	l.Attrs().MasterIndex = master.Attrs().Index
	return nil
}

func (f *fakeMirrorLink) LinkSetLearning(l netlink.Link, mode bool) error {
	if mode {
		return errors.New("learning on")
	}
	return f.call("learning-off " + l.Attrs().Name)
}

func (f *fakeMirrorLink) LinkSetUp(l netlink.Link) error { return f.call("up " + l.Attrs().Name) }

// EVPN-9, design/vxlan.md "The mirror": a VNI's mirror is a VXLAN device
// with no learning on the VTEP and port, enslaved to its own bridge with
// learning off on the port and IPv6 off on both; a second ensure of the
// same changes nothing but the idempotent steps, and one with another
// VTEP replaces the VXLAN device alone.
func TestEnsureEvpnMirror(t *testing.T) {
	f := newFakeMirrorLink()
	m := EvpnMirror{VNI: 10101, Local: netip.MustParseAddr("10.254.1.1"), Port: 4789}
	if err := ensureEvpnMirror(f, m); err != nil {
		t.Fatal(err)
	}
	want := []string{"add evbr10101", "add evpn10101", "ipv6-off evbr10101", "ipv6-off evpn10101",
		"master evpn10101 evbr10101", "learning-off evpn10101", "up evbr10101", "up evpn10101"}
	if !slices.Equal(f.calls, want) {
		t.Fatalf("calls %v, want %v", f.calls, want)
	}
	vx := f.links["evpn10101"].(*netlink.Vxlan)
	if vx.VxlanId != 10101 || !vx.SrcAddr.Equal(net.ParseIP("10.254.1.1")) || vx.Port != 4789 || vx.Learning {
		t.Fatalf("the device %+v", vx)
	}
	if f.links["evbr10101"].Type() != "bridge" {
		t.Fatal("no bridge")
	}

	f.calls = nil
	if err := ensureEvpnMirror(f, m); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "add") || strings.HasPrefix(c, "del") || strings.HasPrefix(c, "master") {
			t.Fatalf("an unchanged mirror was rebuilt: %v", f.calls)
		}
	}

	f.calls = nil
	m.Local = netip.MustParseAddr("10.254.1.2")
	if err := ensureEvpnMirror(f, m); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.calls, "del evpn10101") || !slices.Contains(f.calls, "add evpn10101") || slices.Contains(f.calls, "add evbr10101") ||
		!slices.Contains(f.calls, "master evpn10101 evbr10101") {
		t.Fatalf("a new VTEP: %v", f.calls)
	}
	for _, other := range []EvpnMirror{{VNI: 10101, Local: m.Local, Port: 4790}, {VNI: 10101, Local: netip.MustParseAddr("2001:db8::1"), Port: 4790}} {
		if mirrorMatches(f.links["evpn10101"], other) {
			t.Fatalf("%+v matched", other)
		}
	}
	if mirrorMatches(f.links["evbr10101"], m) {
		t.Fatal("a bridge matched a mirror")
	}
}

func TestEnsureEvpnMirrorRefusesByName(t *testing.T) {
	m := EvpnMirror{VNI: 7, Local: netip.MustParseAddr("2001:db8::1"), Port: 4789}
	for step, want := range map[string]string{
		"add evbr7":        "evpn mirror evbr7: add: refused",
		"add evpn7":        "evpn mirror evpn7: add: refused",
		"ipv6-off evpn7":   "evpn mirror evpn7: ipv6 off: refused",
		"master evpn7":     "evpn mirror evpn7: master evbr7: refused",
		"learning-off":     "evpn mirror evpn7: bridge port learning off: refused",
		"up evbr7":         "evpn mirror evbr7: up: refused",
		"del evpn7 (held)": "evpn mirror evpn7: replace: refused",
	} {
		f := newFakeMirrorLink()
		f.fail = step
		if step == "del evpn7 (held)" {
			f.fail = "del evpn7"
			f.links["evpn7"] = &netlink.Vxlan{LinkAttrs: netlink.LinkAttrs{Name: "evpn7"}, VxlanId: 8}
		}
		if err := ensureEvpnMirror(f, m); err == nil || err.Error() != want {
			t.Errorf("%s: %v, want %q", step, err, want)
		}
	}
	f := newFakeMirrorLink()
	f.links["evbr7"] = &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "evbr7"}}
	if err := ensureEvpnMirror(f, m); err == nil || !strings.Contains(err.Error(), "evpn mirror evbr7: a dummy device holds the name") {
		t.Fatalf("a dummy under the bridge's name: %v", err)
	}
	// A lookup that fails for a reason other than absence is no licence
	// to add a device: the mirror stops there, naming the device, and
	// nothing is made.
	for _, name := range []string{"evbr7", "evpn7"} {
		f := newFakeMirrorLink()
		f.lookupFail = name
		err := ensureEvpnMirror(f, m)
		if err == nil || !strings.HasPrefix(err.Error(), "evpn mirror "+name+": ") || !errors.Is(err, unix.EIO) {
			t.Errorf("a failed lookup of %s: %v", name, err)
		}
		if slices.Contains(f.calls, "add "+name) {
			t.Errorf("a failed lookup of %s added it: %v", name, f.calls)
		}
	}
}

func TestDeleteEvpnMirror(t *testing.T) {
	f := newFakeMirrorLink()
	if err := deleteEvpnMirror(f, 9); err != nil || len(f.calls) != 0 {
		t.Fatalf("an absent mirror: %v %v", err, f.calls)
	}
	if err := ensureEvpnMirror(f, EvpnMirror{VNI: 9, Local: netip.MustParseAddr("192.0.2.1"), Port: 4789}); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	if err := deleteEvpnMirror(f, 9); err != nil || !slices.Equal(f.calls, []string{"del evpn9", "del evbr9"}) {
		t.Fatalf("%v %v", err, f.calls)
	}
	f.links["evpn9"] = &netlink.Vxlan{LinkAttrs: netlink.LinkAttrs{Name: "evpn9"}}
	f.fail = "del"
	if err := deleteEvpnMirror(f, 9); err == nil || err.Error() != "evpn mirror evpn9: del: refused" {
		t.Fatalf("a refused delete: %v", err)
	}
	// A lookup that fails other than by absence is not taken for an
	// absent device: the removal reports it.
	f = newFakeMirrorLink()
	f.lookupFail = "evbr9"
	if err := deleteEvpnMirror(f, 9); err == nil || !strings.HasPrefix(err.Error(), "evpn mirror evbr9: ") || !errors.Is(err, unix.EIO) {
		t.Fatalf("a failed lookup: %v", err)
	}
}

// EVPN-7, design/vxlan.md "The watch": a remote VTEP is a flood entry,
// the all-zeros MAC with a destination, on a mirror's VXLAN device.
func TestFloodEvent(t *testing.T) {
	zero := net.HardwareAddr{0, 0, 0, 0, 0, 0}
	entry := func(mac net.HardwareAddr, ip string) netlink.Neigh {
		return netlink.Neigh{Family: unix.AF_BRIDGE, HardwareAddr: mac, IP: net.ParseIP(ip)}
	}
	ev, ok := floodEvent(entry(zero, "10.100.3.2"), "evpn10101", true)
	if !ok || ev != (FloodEvent{VNI: 10101, Remote: netip.MustParseAddr("10.100.3.2"), Add: true}) {
		t.Fatalf("%+v %v", ev, ok)
	}
	if ev, ok := floodEvent(entry(zero, "2001:db8::2"), "evpn7", false); !ok || ev.Remote.String() != "2001:db8::2" || ev.Add {
		t.Fatalf("an IPv6 remote leaving: %+v %v", ev, ok)
	}
	for name, c := range map[string]struct {
		n   netlink.Neigh
		dev string
	}{
		"a MAC entry, a type-2 route's": {entry(net.HardwareAddr{2, 0, 0, 0, 0, 1}, "10.100.3.2"), "evpn10101"},
		"another device":                {entry(zero, "10.100.3.2"), "vxlan-acc"},
		"no destination":                {netlink.Neigh{Family: unix.AF_BRIDGE, HardwareAddr: zero}, "evpn10101"},
		"not the bridge's":              {netlink.Neigh{Family: unix.AF_INET, HardwareAddr: zero, IP: net.ParseIP("10.0.0.1")}, "evpn10101"},
		"a destination of no family":    {netlink.Neigh{Family: unix.AF_BRIDGE, HardwareAddr: zero, IP: net.IP{10, 0, 0}}, "evpn10101"},
	} {
		if _, ok := floodEvent(c.n, c.dev, true); ok {
			t.Errorf("%s read as a remote", name)
		}
	}
}

func TestEvpnMirrorNames(t *testing.T) {
	vx, br := EvpnMirrorNames(16777215)
	if vx != "evpn16777215" || br != "evbr16777215" || len(vx) > unix.IFNAMSIZ-1 {
		t.Fatalf("%s %s", vx, br)
	}
	for name, want := range map[string]bool{"evpn100": true, "evpn0": false, "evpn16777216": false, "evpn07": false, "evpnx": false, "evbr100": false, "eth0": false} {
		if _, ok := evpnMirrorVNI(name); ok != want {
			t.Errorf("%s: %v", name, ok)
		}
	}
}

// The mirror on the test's own namespace, as TestHandleOnOwnNamespace
// treats a VRF: listing the mirrors needs no privilege; making one needs
// CAP_NET_ADMIN, so a plain user's refusal names the device, and as root
// (the lab image) the mirror is made, listed by its VNI and removed
// again. Removing an absent mirror is success either way.
func TestEvpnMirrorOnOwnNamespace(t *testing.T) {
	k, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	const vni = 16777001
	_, brName := EvpnMirrorNames(vni)
	if vnis, err := k.EvpnMirrorVNIs(); err != nil || slices.Contains(vnis, vni) {
		t.Fatalf("mirrors before the test: %v %v", vnis, err)
	}
	if err := k.DeleteEvpnMirror(vni); err != nil {
		t.Fatalf("removing an absent mirror: %v", err)
	}
	if err := k.EnsureEvpnMirror(EvpnMirror{VNI: vni, Local: netip.MustParseAddr("192.0.2.1"), Port: 4789}); err != nil {
		if !strings.Contains(err.Error(), brName) {
			t.Fatalf("refusal without the name: %v", err)
		}
		return
	}
	defer k.DeleteEvpnMirror(vni)
	if vnis, err := k.EvpnMirrorVNIs(); err != nil || !slices.Contains(vnis, vni) {
		t.Fatalf("the mirror made is not listed: %v %v", vnis, err)
	}
	if err := k.DeleteEvpnMirror(vni); err != nil {
		t.Fatal(err)
	}
	if vnis, err := k.EvpnMirrorVNIs(); err != nil || slices.Contains(vnis, vni) {
		t.Fatalf("the mirror removed is still listed: %v %v", vnis, err)
	}
}

// EVPN-7, design/vxlan.md "The watch": the flood watch resets its
// consumer, lists what the namespace's bridges hold, says the listing is
// done, and stops with the context. Every event it feeds is a remote of
// a mirror device; any other bridge's entries are not one.
func TestWatchFloodEntriesListsAndStopsWithContext(t *testing.T) {
	k, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	WatchRetry = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	steps := make(chan string, 1024)
	done := make(chan struct{})
	go func() {
		k.WatchFloodEntries(ctx, func() { steps <- "reset" }, func(ev FloodEvent) {
			if ev.VNI == 0 || !ev.Remote.IsValid() {
				steps <- "bad event"
			}
		}, func() { steps <- "listed" })
		close(done)
	}()
	var got []string
	for len(got) < 2 {
		select {
		case s := <-steps:
			got = append(got, s)
		case <-time.After(5 * time.Second):
			t.Fatalf("the watch stalled after %v", got)
		}
	}
	if !slices.Equal(got, []string{"reset", "listed"}) {
		t.Fatalf("steps %v, want a reset then the listing's end", got)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the watch did not stop with the context")
	}
}
