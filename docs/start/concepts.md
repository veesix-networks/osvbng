# Concepts

The model an operator works with: the two programs, the objects the
configuration names, and how a change reaches the dataplane. Each
section links to the reference page that holds the settings.

## The control plane and the user plane

osvbng is two programs, following TR-459's control and user plane
separation:

- `osvbng-cp`, the control plane (CP). It runs every subscriber
  protocol exchange (DHCPv4, DHCPv6, PPPoE and PPP, L2TP), AAA and
  address allocation, holds the configuration and the record of every
  session, and serves the management interfaces: the `osvbng` CLI,
  gNMI, NETCONF and Prometheus metrics.
- `osvbng-up`, a user plane (UP): an agent beside VPP, which forwards,
  and FRR, which runs the routing protocols toward the core. The agent
  programs what the CP asks for and reports back.

They talk over two gRPC connections, the same whether the UP is on the
same host or at another site:

| Interface | Default port | What it carries |
| --- | --- | --- |
| SCi, the state control interface | 9500 | The CP's desired state as entities (ports, circuits, sessions, groups, routing), the UP's status reports, counters, heartbeats |
| CPRi, the control packet redirect interface | 9501 | The control packets a UP punts to the CP (DHCP, PPPoE discovery, PPP control, L2TP control) and the replies the CP sends back out |

The CP asserts desired state and the UP converges on it. The UP keeps
what it applied in a local mirror, so it keeps forwarding while the CP
is away and restores its dataplane from the mirror after a VPP or node
restart. A CP restart leaves the dataplane forwarding. One CP serves
one UP or many: on one box, as a pair of boxes, or with UPs at other
sites. The shapes are in [One box](../deploy/one-box.md),
[A pair of boxes](../deploy/pair.md) and
[Kubernetes](../deploy/kubernetes.md); how the parts fit is in
[Design overview](../design/overview.md).

## User planes and ports

A user plane is a name in the configuration (`/user-planes/user-plane`,
for example `up-1`), not a machine. The host or the Kubernetes node
that runs the UP is bound to that name when it starts
(`OSVBNG_LOGICAL_UP` under Docker Compose, `logicalUp` in the Helm
values), so replacing the hardware means starting the new one under
the same name.

A UP's ports are named by role, `access0` or `core0`, never by a
device or a PCI address. The host binds each role to a device (a DPDK
port or a kernel interface); the configuration names roles only, so
the same configuration means the same thing on any machine. A port
forwards only once the configuration names it under the user plane.
The dataplane's launch settings (workers, buffers, heap, statistics
memory, punt policers) are per user plane too. See
[User planes](../config/user-planes.md).

## Network instances

`/network-instances` holds the default routing table and any VRFs
(`L3VRF`). Each instance has its network-side interfaces: an `UPLINK`
on a port of one UP, toward the core, and a `LOOPBACK` that lends its
address to subscriber circuits (unnumbered). A loopback with no
`user-plane` is placed on every UP, which is the shape a resilience
group's gateway address needs. BGP, OSPF, OSPFv3, static routes and
LDP are configured per instance under `protocols`, with a router id
per UP. See
[Network instances](../config/network-instances.md) and
[Routing](../config/routing.md).

## Circuits

An attachment circuit (`/access/circuits/circuit`) is where
subscribers arrive: a parent (a port by role name, or a VXLAN
terminator) and a stack of up to two VLAN tags, the inner one
optionally `any`. The circuit names what happens to the subscribers on
it: which control protocols are punted to the CP, the loopback it
borrows its address from, and its profiles. The access part of the
example on [Configuration](../manage/configuration.md):

```json
"circuits": {"circuit": [
  {"config": {"id": "ac-1", "punt-protocol": ["DHCPV4", "DHCPV6"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "homes", "ipoe-profile": "dhcp-std"},
   "handover": {"config": {"parent-type": "PORT", "port": "access0"},
                "tags": {"tag": [{"config": {"position": 1, "vid": 100, "tpid": "DOT1Q"}}, {"config": {"position": 2, "vid": 7}}]}}}
]}
```

See [Circuits](../config/circuits.md).

## Profiles

Three kinds of profile shape a subscriber, all under
`/subscriber-management`:

- A protocol profile, attached to the circuit: an IPoE profile (DHCPv4
  and DHCPv6 server, relay or proxy, router advertisements) or a PPPoE
  profile (the AC name, LCP echo, IPv6 for PPP). See
  [IPoE](../config/ipoe.md) and [PPPoE and PPP](../config/pppoe.md).
- A subscriber profile, attached to the circuit: the AAA policy that
  authenticates the subscriber and the pools its addresses come from.
- A service profile, named by the subscriber profile or by the AAA
  answer (a local user, a RADIUS Access-Accept): what the session gets
  once it is up, such as timeouts, accounting intervals, QoS, CGNAT
  and TCP MSS clamping.

See [Subscriber and service profiles](../config/subscriber-profiles.md)
and [AAA](../config/aaa.md).

## Pools

Address pools are `ipv4-pools`, `ipv6-pools` (IA_NA) and `pd-pools`
(delegated prefixes, and the prefixes SLAAC subscribers are given).
The CP allocates from them and records every lease in its journal. A
pool belongs to a network instance, and to a resilience group when
its subscribers sit on grouped circuits; the group's active member
advertises the pool's prefix to the core. See
[Address pools](../config/address-pools.md).

## Resilience groups

A resilience group (`/access/resilience-groups`) is TR-459's
subscriber group: a set of member UPs holding the same circuits on
their access ports, a virtual MAC and gateway addresses that the
active member answers for, and a requested state per member. Every
session on the group's circuits is installed on every member, so a
switchover moves forwarding without touching the sessions. The CP
decides which member is active: the operator's choice, by load, or on
a member's failure. See [Resilience groups](../resilience/groups.md).

The CP itself can run as a pair, one leading and one following with
the journal shipped to it. See [CP failover](../resilience/cp-failover.md).

## The configuration datastore

Configuration is a YANG datastore in the CP. The CLI, gNMI and NETCONF
all edit it. A change is made in a candidate, checked as a whole
against the schema and every component's rules, and committed as a new
numbered generation; nothing is applied from a candidate that fails.
Each change carries an impact class: `hitless`, `entity-disruptive`
(named circuits or sessions drop and re-establish) or
`dataplane-restart` (a launch setting, staged until the dataplane
restarts). A disruptive commit needs the operator's acknowledgement.
Each CP component then converges its part of the running tree on what
is live, and reports the generation it applied. See
[Configuration](../manage/configuration.md) and the module map in
[Configuration reference](../config/index.md).
