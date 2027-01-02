// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package kernelnet is the UP's hand on the Linux kernel's network state
// in the dataplane network namespace: the VRF devices the kernel mirror
// needs (ADR 0038 point 7), the enslaving of mirror interfaces to them,
// and the kernel RIB as the routing stack programs it (point 8). Two
// consumers share it: the VPP driver, which owns the mirror and numbers
// the tables, and the routing driver, which reads the RIB for the
// network instance status. Neither knows netlink.
//
// Everything here is node-local by nature (a device name, a table id)
// and nothing here is persisted or crosses the SCi (rule 5).
package kernelnet

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

// SubscriberRouteProtocol is the route protocol (rtm_protocol) of the
// kernel routes the agent writes for a group whose subscriber routes go
// to FRR (ADR 0118): FRR reads them as kernel routes, and linux-cp is
// told to leave them out of VPP's FIB, which already forwards for each
// prefix through the session's own source. Clear of the numbers the
// kernel and iproute2 assign (0 to 18, 42, 99) and of FRR's block
// (186 to 198).
const SubscriberRouteProtocol = 230

// DeviceName is the kernel device name of a CoreInterface mirror or a
// VRF device: the contract id itself, so an operator reading `show ip
// ospf neighbor` or `ip link` sees the name they configured, and so
// the dataplane driver that creates the device and the routing driver
// that names it in FRR agree without sharing state. Linux limits a
// device name to 15 bytes (IFNAMSIZ); a longer id is refused with the
// reason rather than shortened, because a shortened name could collide
// with another id's.
func DeviceName(id string) (string, error) {
	if id == "" || len(id) > unix.IFNAMSIZ-1 {
		return "", fmt.Errorf("%q cannot name a kernel device (1 to %d bytes)", id, unix.IFNAMSIZ-1)
	}
	for _, c := range id {
		if c == '/' || c == ':' || c <= ' ' || c > '~' {
			return "", fmt.Errorf("%q cannot name a kernel device (character %q)", id, c)
		}
	}
	return id, nil
}

// Handle is one namespace's netlink access.
type Handle struct {
	ns netns.NsHandle
	h  *netlink.Handle
}

// Open binds to a named network namespace under /var/run/netns, or to
// the caller's own when name is empty (tests). The namespace must
// already exist: the UP image's entrypoint creates it before the agent
// starts, and FRR's watchfrr runs its daemons in it.
func Open(name string) (*Handle, error) {
	ns := netns.None()
	if name != "" {
		var err error
		ns, err = netns.GetFromName(name)
		if err != nil {
			return nil, fmt.Errorf("netns %q: %w", name, err)
		}
	}
	h, err := netlink.NewHandleAt(ns)
	if err != nil {
		ns.Close()
		return nil, fmt.Errorf("netns %q: netlink: %w", name, err)
	}
	return &Handle{ns: ns, h: h}, nil
}

// Close releases the netlink sockets and the namespace handle.
func (k *Handle) Close() {
	k.h.Close()
	if k.ns.IsOpen() {
		k.ns.Close()
	}
}

// dump is a netlink listing read again when the kernel says the table
// changed under it (NLM_F_DUMP_INTR, netlink.ErrDumpInterrupted: "results
// may be incomplete or inconsistent"). A listing is read while FRR
// installs routes and interfaces come and go, and one interrupted read
// was an error to every caller: a VRF table not adopted at attach, a
// mirror not swept. Five reads, then the error as it came.
func dump[T any](list func() ([]T, error)) ([]T, error) {
	var out []T
	var err error
	for range 5 {
		if out, err = list(); !errors.Is(err, netlink.ErrDumpInterrupted) {
			break
		}
	}
	return out, err
}

// numberedVrf starts the name of a VRF device that is named for its
// table (VrfDevice). An operator's name starts with a letter or a
// digit (osvbng-types.yang, name), so no VRF id and no interface id is
// ever one of these.
const numberedVrf = "_vrf"

// VrfDevice is the name of a VRF's kernel device on this node: the VRF
// id where Linux can hold it (15 bytes, IFNAMSIZ), so an operator
// reading `ip vrf` or `show bgp vrf` sees the name they configured,
// and otherwise a name made from the VRF's table, which no other VRF
// of the node has (osvbng #1097). It is a handle of this node and
// never leaves it: another user plane numbers the same VRF's table,
// and so names its device, as it likes. The device of a numbered name
// carries the VRF id as its alias, which is how Vrfs finds whose it
// is after every program that knew has restarted.
func VrfDevice(id string, table uint32) string {
	if len(id) <= unix.IFNAMSIZ-1 {
		return id
	}
	return numberedVrf + strconv.FormatUint(uint64(table), 10)
}

// Vrfs lists the VRF devices in the namespace by VRF id (the device's
// name, or the alias of one named for its table, VrfDevice) with their
// kernel table id, what the VPP driver adopts its table numbering from
// at attach (a VRF device outlives a VPP life, so the table it was
// made with is the one to keep).
func (k *Handle) Vrfs() (map[string]uint32, error) {
	links, err := dump(k.h.LinkList)
	if err != nil {
		return nil, fmt.Errorf("link list: %w", err)
	}
	out := map[string]uint32{}
	for _, l := range links {
		if v, ok := l.(*netlink.Vrf); ok {
			id := v.Name
			if v.Alias != "" && id == VrfDevice(v.Alias, v.Table) {
				id = v.Alias
			}
			out[id] = v.Table
		}
	}
	return out, nil
}

// EnsureVrf makes a VRF's device (VrfDevice) exist with the table id
// and be up. An existing device with the same table is left alone; one
// with another table is refused, because the id is what binds the
// kernel's routes to VPP's table of the same number (linux-cp
// lcp_router_table_k2f) and silently renumbering would mirror the
// routes into the wrong FIB.
func (k *Handle) EnsureVrf(id string, table uint32) error {
	name := VrfDevice(id, table)
	link, err := k.h.LinkByName(name)
	var notFound netlink.LinkNotFoundError
	switch {
	case errors.As(err, &notFound):
		vrf := &netlink.Vrf{LinkAttrs: netlink.LinkAttrs{Name: name}, Table: table}
		if err := k.h.LinkAdd(vrf); err != nil {
			return fmt.Errorf("vrf %s: add: %w", name, err)
		}
		link = vrf
	case err != nil:
		return fmt.Errorf("vrf %s: %w", name, err)
	default:
		v, ok := link.(*netlink.Vrf)
		if !ok {
			return fmt.Errorf("vrf %s: a %s device holds the name", name, link.Type())
		}
		if v.Table != table {
			return fmt.Errorf("vrf %s: exists with table %d, wanted %d", name, v.Table, table)
		}
	}
	// The alias of a device named for its table, which is how Vrfs
	// knows whose it is. Its own request: the kernel takes no alias in
	// the one that makes a device (Linux 6.12 rtnl_create_link; the
	// device of tests/70 had none). A device found without it, made by
	// an agent that died between the two, is given it here: it has the
	// name and the table this VRF's device has.
	if name != id && link.Attrs().Alias != id {
		if err := k.h.LinkSetAlias(link, id); err != nil {
			return fmt.Errorf("vrf %s: alias %s: %w", name, id, err)
		}
	}
	if err := k.h.LinkSetUp(link); err != nil {
		return fmt.Errorf("vrf %s: up: %w", name, err)
	}
	return nil
}

// DeleteVrf removes a VRF's device; an absent one is success.
func (k *Handle) DeleteVrf(id string, table uint32) error {
	name := VrfDevice(id, table)
	link, err := k.h.LinkByName(name)
	var notFound netlink.LinkNotFoundError
	if errors.As(err, &notFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("vrf %s: %w", name, err)
	}
	if err := k.h.LinkDel(link); err != nil {
		return fmt.Errorf("vrf %s: del: %w", name, err)
	}
	return nil
}

// SetMaster enslaves an interface to a VRF device, or frees it when
// vrf is empty. Linux moves the interface's connected routes into the
// VRF's table, and linux-nl binds the paired VPP interface to the
// table of the same id.
func (k *Handle) SetMaster(ifname, vrf string) error {
	link, err := k.h.LinkByName(ifname)
	if err != nil {
		return fmt.Errorf("interface %s: %w", ifname, err)
	}
	if vrf == "" {
		if err := k.h.LinkSetNoMaster(link); err != nil {
			return fmt.Errorf("interface %s: no master: %w", ifname, err)
		}
		return nil
	}
	master, err := k.h.LinkByName(vrf)
	if err != nil {
		return fmt.Errorf("vrf %s: %w", vrf, err)
	}
	if err := k.h.LinkSetMaster(link, master); err != nil {
		return fmt.Errorf("interface %s: master %s: %w", ifname, vrf, err)
	}
	return nil
}

// SetMTU sizes an interface; the kernel refuses an MTU beyond the
// device's range, and the error names the interface. The UP sizes the
// kernel interface under an af_packet port this way (ADR 0052 point 4,
// amended 2026-11-06).
func (k *Handle) SetMTU(ifname string, mtu int) error {
	link, err := k.h.LinkByName(ifname)
	if err != nil {
		return fmt.Errorf("interface %s: %w", ifname, err)
	}
	if err := k.h.LinkSetMTU(link, mtu); err != nil {
		return fmt.Errorf("interface %s: mtu %d: %w", ifname, mtu, err)
	}
	return nil
}

// TakeFromStack takes a kernel interface away from the kernel's own
// network stack, for a port that carries the interface's MAC (an
// af_packet port, a net_af_packet vdev; ADR 0052's amendment of
// 2026-12-06, vbng #608). With the port's MAC on both, the frames sent
// to the box are the kernel's own too: it would answer ARP and
// neighbour solicitations beside the dataplane, forward a subscriber's
// packets where the host routes (a box on the host's namespace), take
// addresses and a default route from a core router's advertisement,
// and send its own RS, MLD and DAD from the port's MAC. Three steps,
// each by netlink so a read-only /proc/sys (a container, an
// unprivileged UP on the host's network) does not matter, each a no-op
// when already done:
//
//   - IPv6 address generation off, so no link-local address returns
//     when the link comes up again, and with no address the kernel
//     sends nothing of its own;
//   - the link-local addresses it already made removed;
//   - a clsact qdisc with one ingress filter that drops everything. A
//     packet socket is served before the ingress hook
//     (__netif_receive_skb_core walks ptype_all first), so the
//     dataplane still receives every frame and the stack receives none.
//
// Egress is left alone: the dataplane's own frames leave through it.
//
// addrGenModeNone is IN6_ADDR_GEN_MODE_NONE of linux/if_link.h, which
// x/sys/unix does not carry.
const addrGenModeNone = 1

func (k *Handle) TakeFromStack(ifname string) error {
	if err := takeFromStack(k.h, ifname); err != nil {
		return err
	}
	// And the frames reach the dataplane as they came off the wire,
	// not coalesced past the port's MTU (offloads.go, osvbng #677).
	return k.inNamespace(func() error { return receiveOffloadsOff(ifname) })
}

// stackLink is the netlink calls the three steps make, which
// *netlink.Handle provides. Every one of them needs CAP_NET_ADMIN on a
// real interface, so the steps' own decisions (which addresses go, an
// existing filter is the drop in place, every refusal names the
// interface) are proven against a recording fake; the labs prove the
// kernel's side (tests/02, tests/22).
type stackLink interface {
	LinkByName(name string) (netlink.Link, error)
	LinkSetIP6AddrGenMode(link netlink.Link, mode int) error
	AddrList(link netlink.Link, family int) ([]netlink.Addr, error)
	AddrDel(link netlink.Link, addr *netlink.Addr) error
	QdiscReplace(qdisc netlink.Qdisc) error
	FilterReplace(filter netlink.Filter) error
}

func takeFromStack(h stackLink, ifname string) error {
	link, err := h.LinkByName(ifname)
	if err != nil {
		return fmt.Errorf("interface %s: %w", ifname, err)
	}
	if err := h.LinkSetIP6AddrGenMode(link, addrGenModeNone); err != nil {
		return fmt.Errorf("interface %s: ipv6 address generation off: %w", ifname, err)
	}
	addrs, err := dump(func() ([]netlink.Addr, error) { return h.AddrList(link, netlink.FAMILY_V6) })
	if err != nil {
		return fmt.Errorf("interface %s: addresses: %w", ifname, err)
	}
	for i := range addrs {
		if addrs[i].IP.IsLinkLocalUnicast() {
			if err := h.AddrDel(link, &addrs[i]); err != nil {
				return fmt.Errorf("interface %s: removing %s: %w", ifname, addrs[i].IPNet, err)
			}
		}
	}
	idx := link.Attrs().Index
	if err := h.QdiscReplace(&netlink.Clsact{QdiscAttrs: netlink.QdiscAttrs{
		LinkIndex: idx,
		Handle:    netlink.MakeHandle(0xffff, 0),
		Parent:    netlink.HANDLE_CLSACT,
	}}); err != nil {
		return fmt.Errorf("interface %s: clsact qdisc: %w", ifname, err)
	}
	// A fixed priority and handle name the one filter: without them
	// every call adds another. matchall holds one filter per priority
	// and refuses a second with EEXIST even as a replace (cls_matchall
	// mall_change), which here means the drop is already in place.
	if err := h.FilterReplace(&netlink.MatchAll{
		FilterAttrs: netlink.FilterAttrs{
			LinkIndex: idx,
			Parent:    netlink.HANDLE_MIN_INGRESS,
			Priority:  1,
			Handle:    1,
			Protocol:  unix.ETH_P_ALL,
		},
		Actions: []netlink.Action{&netlink.GenericAction{
			ActionAttrs: netlink.ActionAttrs{Action: netlink.TC_ACT_SHOT},
		}},
	}); err != nil && !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("interface %s: ingress drop: %w", ifname, err)
	}
	return nil
}

// Addresses lists an interface's addresses as prefixes, the set the
// mirror checks before it writes one: a replace of an address a tap
// already holds is not a no-op on the VPP side (AddAddress).
func (k *Handle) Addresses(ifname string) (map[string]bool, error) {
	link, err := k.h.LinkByName(ifname)
	if err != nil {
		return nil, fmt.Errorf("interface %s: %w", ifname, err)
	}
	addrs, err := dump(func() ([]netlink.Addr, error) { return k.h.AddrList(link, netlink.FAMILY_ALL) })
	if err != nil {
		return nil, fmt.Errorf("interface %s: addresses: %w", ifname, err)
	}
	have := make(map[string]bool, len(addrs))
	for _, a := range addrs {
		if a.IPNet != nil {
			have[a.IPNet.String()] = true
		}
	}
	return have, nil
}

// AddAddress puts an address on an interface (a replace). The mirror
// uses it for a tap paired with an interface that held its addresses
// before the pair, which lcp-sync does not copy. It is never a no-op
// for an address the tap already holds: the kernel still raises
// RTM_NEWADDR, linux-nl applies it to the VPP interface as an add
// (lcp_router_link_addr_add_del), and the punted path to that address
// stopped for five seconds on the lab (2026-11-24: an agent restart's
// re-assert of the loopback's address expired the core iBGP session's
// hold timer, vbng #473). Callers check Addresses first.
func (k *Handle) AddAddress(ifname, cidr string) error {
	link, err := k.h.LinkByName(ifname)
	if err != nil {
		return fmt.Errorf("interface %s: %w", ifname, err)
	}
	addr, err := netlink.ParseAddr(cidr)
	if err != nil {
		return fmt.Errorf("address %q: %w", cidr, err)
	}
	if err := k.h.AddrReplace(link, addr); err != nil {
		return fmt.Errorf("interface %s: address %s: %w", ifname, cidr, err)
	}
	return nil
}

// procDir is the procfs the agent mounts for itself to write a sysctl
// of its dataplane namespace (ADR 0057 amendment of 2026-11-15). An
// unprivileged container's own /proc/sys is a read-only bind the
// runtime makes over every unprivileged container's view of its proc,
// without regard to which sysctl is written; the kernel's own rule for
// a network sysctl is CAP_NET_ADMIN over the user namespace that owns
// the network namespace (net/sysctl_net.c net_ctl_permissions), which
// the UP holds for a namespace it created, and a fresh procfs mounted
// under the CAP_SYS_ADMIN it already holds for `ip netns add` shows
// that sysctl writable. The mount is made on every host alike, the
// privileged lab node and bare metal included, so one path is proved
// everywhere; it lives in the container's mount namespace and dies
// with it. Where the mounts are locked (a user-namespaced pod, a
// sandboxed runtime) the fresh procfs keeps the masks, the write
// fails and the interface is refused by name (point 4).
//
// A variable so the tests can point it at a directory they own; the
// agent never changes it.
var procDir = "/run/osvbng/proc"

// mplsPlatformLabelsPath is the per-namespace label table size
// (mpls-sysctl.md): 0 disables MPLS, the maximum is 1048575. It is a
// sysctl alone, with no netlink equivalent, and /proc/sys/net reads as
// the opener's namespace, so the write enters the handle's namespace
// on a locked thread through the one procfs mounted above.
func mplsPlatformLabelsPath() string { return procDir + "/sys/net/mpls/platform_labels" }

// mountProc makes procDir a procfs once per container: an agent
// respawned in the same container finds the mount in place and stacks
// nothing. A failure (no CAP_SYS_ADMIN, a read-only root) is reported
// to the caller, who refuses by name.
func mountProc() error {
	if _, err := os.Stat(procDir + "/self"); err == nil {
		return nil
	}
	if err := os.MkdirAll(procDir, 0o755); err != nil {
		return fmt.Errorf("procfs: %w", err)
	}
	if err := unix.Mount("proc", procDir, "proc", 0, ""); err != nil {
		return fmt.Errorf("procfs: mount %s: %w", procDir, err)
	}
	return nil
}

// SetMplsPlatformLabels sizes the namespace's label table (ADR 0057
// point 4); writing the value it already holds changes nothing.
func (k *Handle) SetMplsPlatformLabels(n uint32) error {
	if err := mountProc(); err != nil {
		return err
	}
	return k.inNamespace(func() error {
		if err := os.WriteFile(mplsPlatformLabelsPath(), []byte(strconv.FormatUint(uint64(n), 10)), 0); err != nil {
			return fmt.Errorf("platform_labels: %w", err)
		}
		return nil
	})
}

// MplsWritable reports whether the namespace's label table can be
// sized: the mpls_router module is loaded on the node and the agent
// holds what the mount and the write need. It is the Capabilities.mpls
// answer (ADR 0057 point 7).
func (k *Handle) MplsWritable() bool {
	if err := mountProc(); err != nil {
		return false
	}
	return k.inNamespace(func() error {
		f, err := os.OpenFile(mplsPlatformLabelsPath(), os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		return f.Close()
	}) == nil
}

// inNamespace runs fn with the calling thread in the handle's
// namespace, for the kernel state netlink does not reach (procfs
// sysctls). The thread is locked for the duration and returned to its
// own namespace after; a handle on the caller's own namespace runs fn
// in place.
func (k *Handle) inNamespace(fn func() error) error {
	if !k.ns.IsOpen() {
		return fn()
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	orig, err := netns.Get()
	if err != nil {
		return fmt.Errorf("current netns: %w", err)
	}
	defer orig.Close()
	if err := netns.Set(k.ns); err != nil {
		return fmt.Errorf("enter netns: %w", err)
	}
	defer netns.Set(orig) //nolint:errcheck // the thread is unlocked and discarded on failure
	return fn()
}

// RouteEvent is one kernel route coming or going, reduced to what the
// connectivity derivation needs. Dst and Priority identify the route
// within its table the way the kernel does (one prefix can carry
// several routes at different metrics), so a replace, which the kernel
// announces as a new route with no delete, lands on the same entry.
type RouteEvent struct {
	Table    uint32
	Dst      string
	Priority int
	Protocol int
	Add      bool
}

func routeEvent(r *netlink.Route, add bool) RouteEvent {
	dst := ""
	if r.Dst != nil {
		dst = r.Dst.String()
	}
	return RouteEvent{Table: uint32(r.Table), Dst: dst, Priority: r.Priority,
		Protocol: int(r.Protocol), Add: add}
}

// MainTable is the kernel's main table, where routes of an interface in
// no VRF live; linux-cp maps it (and the local table) onto VPP table 0.
const MainTable = unix.RT_TABLE_MAIN

// IsDynamic reports whether a route's protocol is a dynamic routing
// protocol's. The line is linux-cp's own (lcp_router.c
// lcp_router_proto_fib_source: a protocol at or below RTPROT_STATIC is
// the static FIB source, anything above it the dynamic one), so what
// VPP calls dynamic and what the status report calls connected agree.
// The subscriber routes the agent writes are not: they are the UP's own
// sessions, which linux-cp skips (ADR 0118), and a table holding only
// them has learned nothing from the core.
func IsDynamic(protocol int) bool {
	return protocol > unix.RTPROT_STATIC && protocol != SubscriberRouteProtocol
}

// Tracker derives the connectivity of each kernel table from the route
// events it is fed: a table is connected while it holds at least one
// route from a dynamic protocol (TR-459 6.7.5.4 offers BGP neighbor
// state or BFD as examples of the signal; a route learned from a
// neighbor is the evidence that the neighbor delivers). It keeps the
// dynamic routes as a set keyed the kernel's way rather than a count,
// because a replace arrives as an add with no delete and a listing
// replayed after a resubscribe repeats what is already known. Safe for
// concurrent use.
type Tracker struct {
	mu     sync.Mutex
	tables map[uint32]map[routeKey]struct{}
}

type routeKey struct {
	dst      string
	priority int
}

func NewTracker() *Tracker { return &Tracker{tables: map[uint32]map[routeKey]struct{}{}} }

// Apply folds one event in and reports whether the table's connectivity
// changed. The local table never counts (lcp_router.c skips it too);
// a route replaced by a kernel or static one leaves the set.
func (t *Tracker) Apply(ev RouteEvent) (changed bool) {
	if ev.Table == unix.RT_TABLE_LOCAL {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	set := t.tables[ev.Table]
	before := len(set) > 0
	key := routeKey{ev.Dst, ev.Priority}
	if ev.Add && IsDynamic(ev.Protocol) {
		if set == nil {
			set = map[routeKey]struct{}{}
			t.tables[ev.Table] = set
		}
		set[key] = struct{}{}
	} else {
		delete(set, key)
	}
	return before != (len(set) > 0)
}

// Connected reports the table's current connectivity.
func (t *Tracker) Connected(table uint32) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.tables[table]) > 0
}

// Reset forgets every route, for a fresh listing.
func (t *Tracker) Reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.tables = map[uint32]map[routeKey]struct{}{}
}

// WatchRetry is the pause before a subscription that could not be
// taken is tried again: it protects the kernel and this process from a
// loop that is already failing (the namespace is going away, the
// process is out of descriptors). It never delays a subscription that
// was up and then dropped; tests shorten it.
var WatchRetry = 2 * time.Second

// rewatch keeps a subscription until ctx ends. once takes it, lists
// what exists and feeds the changes, and reports whether it got as far
// as the changes. One that did and was then dropped by the kernel (a
// receive buffer overrun in a full-table flood) is taken again at once:
// what the kernel sent meanwhile is lost until the next listing, and a
// member's readiness and a group's move read these events (rule 15,
// osvbng #1012, where every drop waited WatchRetry first). Only one
// that could not be taken or listed waits.
func rewatch(ctx context.Context, once func() bool) {
	for ctx.Err() == nil {
		if once() {
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(WatchRetry):
		}
	}
}

// WatchRoutes feeds every route of the namespace, the existing ones
// first and then each change, to fn until ctx ends. A dropped
// subscription is reopened with the existing routes listed again
// (rewatch), and reset is called before each listing so the consumer
// can start its counts over. Blocks; run it in a goroutine.
func (k *Handle) WatchRoutes(ctx context.Context, reset func(), fn func(RouteEvent)) {
	rewatch(ctx, func() bool { return k.watchOnce(ctx, reset, fn) })
}

func (k *Handle) watchOnce(ctx context.Context, reset func(), fn func(RouteEvent)) bool {
	updates := make(chan netlink.RouteUpdate, 1024)
	done := make(chan struct{})
	defer close(done)
	// The library opens the subscription socket inside the namespace
	// and switches the thread back. Its own "list existing" option
	// sends the dump as a multicast request, which the kernel allows
	// only with CAP_NET_ADMIN; the listing goes through the handle
	// instead, after the subscription is up, so nothing between the
	// two is missed (a change replayed from the queue after the
	// listing lands on the same keyed entry).
	err := netlink.RouteSubscribeWithOptions(updates, done, netlink.RouteSubscribeOptions{
		Namespace: &k.ns,
	})
	if err != nil {
		return false
	}
	reset()
	routes, err := dump(func() ([]netlink.Route, error) {
		return k.h.RouteListFiltered(netlink.FAMILY_ALL,
			&netlink.Route{Table: unix.RT_TABLE_UNSPEC}, netlink.RT_FILTER_TABLE)
	})
	if err != nil {
		return false
	}
	for i := range routes {
		fn(routeEvent(&routes[i], true))
	}
	for {
		select {
		case <-ctx.Done():
			return true
		case u, ok := <-updates:
			if !ok {
				// The library closes the channel when the socket
				// errors; the caller resubscribes.
				return true
			}
			fn(routeEvent(&u.Route, u.Type == unix.RTM_NEWROUTE))
		}
	}
}

// LinkEvent is one interface's link state as the kernel reports it:
// Up is RFC 2863's operational up (IFF_RUNNING: the carrier is present
// and the interface is admin up), the one bit the resilience model
// tracks a logical port by (TR-459 4.4.7, ADR 0038 point 9). A veth
// whose peer is set down, a bridge port set down and a DPDK-free host
// port's cable all land here the same way: NO-CARRIER on the interface
// clears IFF_RUNNING.
type LinkEvent struct {
	Name string
	Up   bool
}

func linkEvent(l netlink.Link) LinkEvent {
	a := l.Attrs()
	return LinkEvent{Name: a.Name, Up: a.RawFlags&unix.IFF_RUNNING != 0}
}

// LinkUp reads one interface's link state once, for seeding a watch
// before the subscription delivers a change.
func (k *Handle) LinkUp(name string) (bool, error) {
	l, err := k.h.LinkByName(name)
	if err != nil {
		return false, fmt.Errorf("link %s: %w", name, err)
	}
	return linkEvent(l).Up, nil
}

// WatchLinks feeds every interface of the namespace, the existing ones
// first and then each change, to fn until ctx ends; a dropped
// subscription is reopened as WatchRoutes does it. The consumer keeps
// the last state per name and acts on the edges, so the listing after
// a resubscribe costs nothing when nothing moved. Blocks; run it in a
// goroutine.
func (k *Handle) WatchLinks(ctx context.Context, fn func(LinkEvent)) {
	rewatch(ctx, func() bool { return k.watchLinksOnce(ctx, fn) })
}

func (k *Handle) watchLinksOnce(ctx context.Context, fn func(LinkEvent)) bool {
	updates := make(chan netlink.LinkUpdate, 256)
	done := make(chan struct{})
	defer close(done)
	// Subscribe first, list second, for the reason WatchRoutes gives:
	// nothing between the two is missed.
	err := netlink.LinkSubscribeWithOptions(updates, done, netlink.LinkSubscribeOptions{
		Namespace: &k.ns,
	})
	if err != nil {
		return false
	}
	links, err := dump(k.h.LinkList)
	if err != nil {
		return false
	}
	for _, l := range links {
		fn(linkEvent(l))
	}
	for {
		select {
		case <-ctx.Done():
			return true
		case u, ok := <-updates:
			if !ok {
				return true
			}
			fn(linkEvent(u.Link))
		}
	}
}
