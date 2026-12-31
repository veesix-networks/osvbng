# User planes

`/user-planes` lists the user planes this control plane drives, the
ports each one holds, the settings its dataplane starts with, and the
rate at which it may punt control packets. Every circuit, uplink and
resilience group refers to a user plane and a port by the names given
here.

## Names and devices

A port has a role name, such as `access0` or `core0`. Circuits,
uplinks and resilience groups refer to the port by that name.

Bind each port to a device with `device`: a PCI address (runs under
DPDK) or a kernel interface name (runs under af_packet). To see the
devices a user plane has:

```text
$ osvbng show user-planes
...
device
user-plane  name          kernel-name  driver     mac                link-up  numa-node  port
up-1        0000:41:00.0  ens4f0       mlx5_core  b8:ce:f6:00:00:01  true     1          access0
up-1        0000:41:00.1  -            vfio-pci   -                  false    1          -
```

Under Kubernetes, leave `device` unset: the chart binds the ports
([Kubernetes](../deploy/kubernetes.md)).

## The tree

Trimmed of state; leafrefs written `leafref`:

```text
module: osvbng-user-planes
  +--rw user-planes
     +--rw user-plane* [name]
        +--rw name                leafref
        +--rw config
        |  +--rw name?          vt:name
        |  +--rw description?   string
        +---x restart-dataplane
        |  +---w input
        |  |  +--rw message?                  string
        |  |  +--rw acknowledge-disruption?   boolean
        |  +--ro output
        |     +--ro dataplane-epoch?             uint64
        |     +--ro pending-dataplane-restart?   boolean
        +--rw dataplane
        |  +--rw config
        |     +--rw workers?          uint16
        |     +--rw packet-buffers?   uint32
        |     +--rw rx-descriptors?   uint16
        |     +--rw tx-descriptors?   uint16
        |     +--rw heap-size?        uint32
        |     +--rw stats-size?       uint32
        |     +--rw jumbo-frames?     boolean
        |     +--rw profile?          enumeration
        +--rw ports
        |  +--rw port* [name]
        |     +--rw name             leafref
        |     +--rw config
        |     |  +--rw name?          vt:name
        |     |  +--rw description?   string
        |     |  +--rw mtu?           uint16
        |     |  +--rw flow-control?  boolean
        |     |  +--rw device*        string
        |     |  +--rw rx-descriptors? uint16
        |     |  +--rw tx-descriptors? uint16
        |     +--rw aggregation
        |     |  +--rw config
        |     |     +--rw lag-type?        enumeration
        |     |     +--rw hash?            enumeration
        |     |     +--rw lacp-interval?   enumeration
        |     |     +--rw lacp-mode?       enumeration
        |     |     +--rw min-links?       uint8
        |     +--rw osvbng-qos:qos
        |        ...
        +--rw punt-policers
           +--rw punt-policer* [protocol]
              +--rw protocol   leafref
              +--rw config
                 +--rw protocol   enumeration
                 +--rw rate-pps   uint32
                 +--rw burst?     uint32
```

The `qos` container on a port (a port rate and S-VLAN group
aggregates) is on [QoS](qos.md).

## Settings

### User plane

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `name` | name, 1 to 63 characters | - | The logical name the user plane's agent presents when it associates. |
| `description` | string, up to 255 | unset | Free text. |

### Dataplane

The dataplane container holds launch settings: the dataplane reads them
only when it starts. A change is accepted and staged, never applied to a
running dataplane, and the user plane reports
`pending-dataplane-restart` until a dataplane started with it is
running. Core placement stays the node's.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `workers` | 0 to 1024, or `AUTO` | `AUTO` on a host set up by `osvbng install`, else 0 | Forwarding workers beside the main thread; with 0 the main thread forwards. `AUTO` is one for each core the user plane has on its cards' CPU sockets, counted when the dataplane starts, so a machine given more CPUs or fewer needs nothing set again. The user plane chooses the CPUs: see [Lay out the CPUs](../hardware/cpus.md). With fewer CPUs or hugepages than a number needs it runs with the workers it can, and `host-findings` has `fewer-workers-than-configured`. |
| `packet-buffers` | 1024 to 4194304 | 16384, plus the rings of the DPDK ports | Packet buffers per NUMA node. The default grows by what the rings of the user plane's DPDK ports hold: to receive, 8192 a port for each worker on a ConnectX port and 1024 on any other; to transmit, 1024 a port for each worker and one more. A box starts with nothing set whatever its cards and workers. A value set here is used as it is, and refused when those rings would fill it: a pool the rings fill stops forwarding. |
| `rx-descriptors` | a power of two, 64 to 32768 | 1024, and 8192 on a ConnectX port | The descriptors of one receive queue of every DPDK port of the user plane. A port's own `rx-descriptors` wins. See [Ring sizes](#ring-sizes). |
| `tx-descriptors` | a power of two, 64 to 32768 | 1024 | The same for one transmit queue. |
| `heap-size` | 64 to 1048576 MB | 4096, or half the machine's memory where that is less | The dataplane's main memory, which holds the subscribers and their routes. CGNAT's sessions have memory of their own. **The dataplane stops when it is full.** It is taken from the machine only as it fills, so room to spare costs nothing. See [How much memory?](../hardware/sizing.md#2-how-much-memory) |
| `stats-size` | 32 to 65536 MB | 256 | The dataplane's statistics memory. Every subscriber adds counters per thread for its adjacency, its FIB entries and its session, and the dataplane stops when this is full. 256 MB holds about 300,000 subscribers by the scale suite's measurement; 32 MB, VPP's own default, held about 46,600. |
| `jumbo-frames` | true, false | the ports decide | Whether the user plane's DPDK ports carry frames longer than one receive buffer. Without them the dataplane receives single-segment and a port takes its driver's fastest receive path: on a ConnectX-5, eight workers held 40.9 Gb/s of mixed traffic each way with none lost against 34 to 36 with them, and four held 35.9 against 29.5 ([throughput](../hardware/throughput.md)). False, a DPDK port's `mtu` over 2000 is refused. True, a port carries up to its device's MTU. Not set, the user plane carries jumbo frames exactly when one of its ports has an `mtu` over 2000. |
| `profile` | `BNG`, `CGNAT` | `BNG` | Which plugins the dataplane loads. `BNG` is every plugin: the session plugins (bng_ipoe, bng_pppoe), bng_punt, bng_srg, bng_qos and cgnat. `CGNAT` is the standalone translator: bng_punt, bng_srg, bng_qos and cgnat with no session plugin, see [CGNAT](cgnat.md). |

### Ports

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `name` | name, 1 to 63 characters | - | The port's role name. |
| `description` | string, up to 255 | unset | Free text. |
| `mtu` | 68 to 9216 | 1500 | The port's L3 MTU, taken by every interface on the port that sets none of its own. A change applies live, except one that takes a DPDK port past 2000 on a user plane running without jumbo frames: that is refused until the dataplane restarts with them (`jumbo-frames`, and `pending-dataplane-restart` says so). The members of a resilience group carry the same MTU on each of the group's ports. VLAN tags are not counted in it: a port's device carries the MTU behind two tags, so a QinQ subscriber's full-size packet passes with nothing set. A user plane whose port cannot carry it refuses the port; the kernel interface of an af_packet port and of a ConnectX port is sized for it. |
| `flow-control` | true, false | false | Whether the port sends and obeys Ethernet pause frames. Off, a user plane past what it can forward discards and counts it; on, it pauses its neighbours instead. A ConnectX port comes up with it on, and the user plane turns it off when it takes the port. It is set on the port's kernel interface and applies live. A ConnectX card cuts a port's receive buffer to a thirteenth when pause frames are turned off, so the user plane also sets the buffer back to the port's whole (`dcb buffer show dev <interface>`), unless priority flow control or more than one buffer has been configured on the port, which it leaves alone. An Intel port under DPDK has it off from its driver and is refused when true. |
| `device` | PCI address or interface name, one or more | unset | The devices that carry the port. Several make it an [aggregate](#aggregation). Takes effect at the next dataplane restart. |
| `rx-descriptors` | a power of two, 64 to 32768 | the user plane's | The descriptors of one receive queue of this port, in place of the user plane's. Refused on a port whose `device` is a kernel interface. Takes effect at the next dataplane restart. |
| `tx-descriptors` | a power of two, 64 to 32768 | the user plane's | The same for one transmit queue. |

### Ring sizes

Each queue of a DPDK port has a ring of descriptors, one for each
packet it can hold between two visits of its worker. A burst longer
than the receive ring is lost at the card, and counted in the port's
`rx-miss`. A larger ring holds a longer burst and costs memory: every
receive descriptor of every queue owns a packet buffer.

Set a size for every port of a user plane under `dataplane`, and for
one port under the port, which wins:

```json
"dataplane": {"config": {"rx-descriptors": 2048, "tx-descriptors": 2048}},
"ports": {"port": [
  {"config": {"name": "access0", "device": ["0000:01:00.0"], "rx-descriptors": 4096}},
  {"config": {"name": "core0", "device": ["0000:01:00.1"]}}
]}
```

Here `access0` receives into 4096 descriptors a queue and `core0`
into 2048; both transmit from 2048. A port with no size keeps the
default.

- A change is a launch setting: it needs `-acknowledge
  dataplane-restart` and waits for the dataplane to restart.
- `packet-buffers`, left unset, grows with the rings. One you set is
  yours, and is refused when the rings would fill it.
- A size past the largest ring a card takes is cut to that. An Intel
  X520 takes 8192, an Intel X710 and E810 8160, and an Intel virtual
  function 4096. What a port was given is in VPP: `show hardware-interfaces`
  prints `desc` for `rx` and `tx`.
- On a ConnectX port carrying jumbo frames the driver uses several
  descriptors for each packet, which is why its default is 8192. A
  smaller number set there is a much shorter ring.
- A port on a kernel interface has no such ring. The user plane's
  size passes it by, and a size on the port itself is refused.

### Aggregation

A port is a link aggregate when its node binds its role to several
devices (`access0:0000:01:00.0+0000:01:00.1`, see
[One box](../deploy/one-box.md)). The devices are the node's, as one
device is; what is set here is what both ends of the links must agree
and how many of them the port needs. To everything else the port is
one port: circuits, uplinks, resilience groups, QoS and counters name
`access0` as before.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `lag-type` | `LACP`, `STATIC` | `LACP` | `LACP` negotiates each link with the far end, and a link that has not agreed carries nothing. `STATIC` hashes over the links that are up with no negotiation; it is refused on kernel interfaces, whose link the dataplane cannot see. |
| `hash` | `L2`, `L23`, `L34` | `L34` | What a frame is hashed on to pick the link it leaves by: MAC addresses, MAC and IP addresses, or IP addresses and ports. |
| `lacp-interval` | `FAST`, `SLOW` | `FAST` | `FAST` asks the far end for a PDU a second and gives a link up after three; `SLOW` one every thirty seconds and ninety. |
| `lacp-mode` | `ACTIVE`, `PASSIVE` | `ACTIVE` | `PASSIVE` waits for the far end to speak first. |
| `min-links` | 1 to 32 | 1 | The port's link is down while fewer links than this are in the aggregate. A resilience group that tracks the port then moves to its other member. The aggregate itself goes on forwarding with what it has. |

`lag-type`, `hash`, `lacp-interval` and `lacp-mode` are fixed when the
dataplane makes the aggregate, so they are launch settings like the
ones above: a change needs `-acknowledge dataplane-restart`, the user
plane reports `pending-dataplane-restart`, and it takes effect when
the dataplane restarts. `min-links` applies live. A port bound to
several devices with none of these set runs with the defaults.

The aggregate's MAC is its first device's, the same after every
restart; with LACP it is the system id the far end sees. LACP's
system and port priorities are not settable.

### Punt policers

The punt policers bound the control packets a user plane's dataplane
sends to the control plane, one node-wide rate per protocol. A protocol
not listed keeps the dataplane's default: DHCPv4, DHCPv6, PPPoE
discovery and L2TP control 20000 packets a second, PPPoE session and
PPP 40000, packet triggers 500. A dual-stack PPPoE setup is about 10 session
frames and 3 discovery frames, a DHCP setup about 2 frames a family,
so the rate bounds the setups a second the user plane passes on. It
bounds them well below half of itself when more is offered: a client
that was turned away asks again, and its second request is policed
with the rest. At 5000 a wave of 50,000 IPoE subscribers set up at
about 1000 a second; the defaults are set so that the control plane's
own rate, about 2500 a second on one box, is the limit.

When more arrives than a protocol's rate, the user plane does not drop
at random. It reads each message's type and drops in this order:

1. messages that start an exchange (DHCPDISCOVER, DHCPv6 Solicit,
   PADI, a first L2TP SCCRQ, a packet trigger);
2. messages from a subscriber the BNG has already answered
   (DHCPREQUEST, DHCPv6 Request, Renew and Rebind, PADR, PPP inside a
   session);
3. messages that end a session (DHCPRELEASE, DHCPDECLINE, DHCPv6
   Release and Decline, PADT), which a client sends once.

So in a mass reconnect the requests for offers already made get
through and the rate left over goes to new subscribers, and in a mass
disconnect the releases get through. The control plane's own queues
drop in the same order. The limit is per protocol, not per subscriber:
a flood of one kind of message from one source still takes the room
of the kinds listed above it.

What was dropped is counted. `osvbng show
"osvbng-show:/errors[user-plane=<name>]"` lists the user plane's
`policed (new)`, `policed (continuing)`, `policed (ending)` and `punt
ring full` counters per protocol, and `osvbng show
/subscriber-management/drops` lists the control plane's `punt queue
full` reasons, one per kind of message. The other way, frames the
control plane sends a user plane wait in a queue of 4,096, and one that
finds it full is counted there as `frame to the user plane dropped: send
queue full`.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `protocol` | `DHCPV4`, `DHCPV6`, `PPPOE_DISCOVERY`, `PPPOE_SESSION`, `L2TP`, `ANY_TRIGGER`, `PPP`, `ND_RS` | mandatory | The punted protocol. `PPPOE_SESSION` is PPP control inside PPPoE sessions (LCP, authentication, NCPs); `ANY_TRIGGER` is the first frame of an L2GW line; `PPP` is PPP control of sessions an L2TP LNS terminates; `ND_RS` is Router Solicitations on circuits that punt them. |
| `rate-pps` | 1 to 10000000 | mandatory | The protocol's rate in packets a second, across all of the user plane's workers. |
| `burst` | 1 to 1000000 packets | the protocol's own | The burst a worker passes above the rate. |

## Example

```json
{
  "user-planes": {
    "user-plane": [
      {
        "config": {"name": "up-1", "description": "rack 4"},
        "dataplane": {
          "config": {
            "workers": 2,
            "packet-buffers": 65536,
            "heap-size": 1024,
            "stats-size": 512,
            "profile": "BNG"
          }
        },
        "ports": {
          "port": [
            {"config": {"name": "access0", "description": "OLT aggregation", "mtu": 1508}},
            {"config": {"name": "core0", "description": "core router", "mtu": 9000}}
          ]
        },
        "punt-policers": {
          "punt-policer": [
            {"config": {"protocol": "DHCPV4", "rate-pps": 8000}},
            {"config": {"protocol": "PPPOE_DISCOVERY", "rate-pps": 8000, "burst": 256}}
          ]
        }
      }
    ]
  }
}
```

```bash
osvbng configure
osvbng set / "$(cat config.json)"
osvbng commit -m "user plane up-1"
```

A user plane may be configured before it exists: under Docker Compose
the configuration is committed first and the user plane started after,
so it starts with its launch settings.

### Changing a launch setting

A change under `dataplane` is classed `dataplane-restart`, and a commit
that carries one must acknowledge it:

```bash
osvbng configure
osvbng set '/user-planes/user-plane[name=up-1]/dataplane/config/stats-size' 1024
osvbng diff
osvbng commit -m "stats-size" -acknowledge dataplane-restart
```

`diff` names the class and the user plane:

```text
update /user-planes/user-plane[name=up-1]/dataplane/config/stats-size = 1024 (was 512)  [dataplane-restart: user-plane up-1]
```

Without `-acknowledge dataplane-restart` the commit is refused. The same
holds for a commit that adds or removes a whole user plane, or one of
its ports, with such a setting in it, while the user plane is
associated: its dataplane already runs, without the setting. A user
plane that is configured before it first starts needs no
acknowledgement, since its dataplane starts with the settings. After
the commit the user plane holds the new setting and reports
`pending-dataplane-restart: true` until its dataplane restarts.

### Restarting the dataplane

The `restart-dataplane` action restarts a user plane's dataplane so it
starts with the settings the user plane holds:

```bash
osvbng request user-planes user-plane up-1 restart-dataplane -m "stats-size"
```

It is refused for a user plane whose agent does not launch its
dataplane and, without `acknowledge-disruption`, for a user plane that
forwards: one active for a resilience group, or holding a circuit
outside every group. Switch its groups to another member first. With
`acknowledge-disruption` true, what the user plane carries stops
forwarding until the new dataplane is programmed. The action answers
when the user plane reports its new dataplane life, with the new
`dataplane-epoch` and the pending bit, false when the settings took.

Without an action, the dataplane takes the settings the next time it
starts for any reason.

## State

A user plane that is not associated has no state container. Once it
is, `osvbng show user-planes` prints one row a user plane:

```text
name      associated  dataplane  applied-generation  mirror-generation  desired-generation  last-audit-clean  pending-dataplane-restart  refused-entities  host-findings
```

Under it is a row for each thing the user plane refuses of what the
configuration and the sessions placed on it, with its latest reason and
since when:

```text
user-plane  type            id      reason                                                        since
up-1        dataplane_port  spare0  dataplane_port spare0: this node has no interface ens9        2026-12-26T09:59:00Z
```

The user plane tries each again by itself. A row goes when the user
plane takes the thing, or when the configuration no longer has it.

`osvbng show /user-planes/user-plane[name=up-1]/state` adds:

- `association-epoch`, the control plane's epoch of this association;
- `capabilities`: the contract and agent versions, the access
  technologies, transports and routing protocols the user plane
  offers, and whether it has IPv6, ND and LCP echo offload, MPLS, a
  virtual MAC per group, VXLAN with EVPN, port aggregation and a
  dataplane restart, and `max-sessions`;
- `applied-generation`, `mirror-generation` and `desired-generation`:
  the generation it has applied, the one its stored copy of what
  the control plane placed has reached (equal to the applied one
  once it has converged, ahead of it while a change is being
  applied), and the generation every user plane of the shard is
  driven towards;
- `last-audit-clean` and `last-audit-at`, the last digest audit of the
  association;
- `dataplane-epoch`, a count of dataplane lives, and
  `last-dataplane-exit`, how the dataplane last ended (for example
  `vpp died (signal: aborted)`). A dataplane that keeps dying shows its
  epoch climbing; the user plane waits longer between each restart, up
  to 30 seconds;
- `refused-entities`, how many things it refuses, and `refusals`, each
  with its reason. A refusal that waits for something (a circuit or a
  table not there yet) clears by itself. A subscriber session the
  dataplane will not take at all, or has no room for, is ended by the
  control plane when the user plane that refuses it is the one that
  forwards for it: the subscriber gets a Stop with Lost Service and
  can connect again, where it would otherwise sit online with nothing
  forwarded. A backup member's refusal alone ends nothing and stays
  listed here;
- `host-findings`, what the host under the user plane lacks for the
  CPUs its dataplane polls on, read when the dataplane started and
  empty on a [prepared host](../deploy/host.md). A user plane with a
  finding runs, and loses frames under load;
- `devices`, the network devices the user plane can bind a port to
  (see [Names and devices](#names-and-devices)).

A port's state adds `link-up` and `speed-mbps` (0 when the dataplane
does not say). For an aggregate, `link-up` is whether `min-links`
links are in it, and `.../aggregation/members/member[index=N]/state`
has each link by its position in the node's binding: `link-up`,
`in-aggregate` and, with LACP, the `partner-system-id` and
`partner-key` it heard. `.../dataplane/state` and `.../punt-policers` echo the
committed settings.

## What is refused

| Check | Refusal |
| --- | --- |
| `dataplane-profile` | A `CGNAT` profile on a user plane that holds a port an access circuit rides, or a member of a resilience group a VXLAN terminator's circuits ride: `user-plane up-1: profile CGNAT loads no session plugin and circuit olt1 rides its port "access0"`. |
| `group-port-mtu` | A port of a resilience group with different MTUs on two members. |
| `ring-descriptors` | A ring size that is not a power of two: `user-plane up-1: rx-descriptors 3000 is not a power of two`. A port's own ring size where its `device` is a kernel interface. |
| commit | A change under `dataplane`, or of a port's `device`, `rx-descriptors`, `tx-descriptors`, `lag-type`, `hash`, `lacp-interval` or `lacp-mode`, without `-acknowledge dataplane-restart`. |

A user plane refuses a port, with the reason in the control plane's
log as an entity status: a `device` it does not have, or cannot bind
(the host uses it, or the IOMMU is off); an aggregation set on a port
of one device; `STATIC` on kernel interfaces; and `min-links` above
the number of devices.

Other modules refuse a circuit, uplink or group member that names a
port no user plane holds; those refusals are on their pages.

## Limitations

- `restart-dataplane` has no CLI verb.
- A user plane holds 65,536 sessions of each access protocol: IPoE,
  PPPoE and L2TP each have a table of that size, which its
  `max-sessions` says. A subscriber that would be the next on any
  member of its resilience group, a backup member included, is not
  answered and is counted `place-refused`; the subscribers online go
  on, and it is admitted when one of them leaves. Before 1.2.1 an IPoE
  subscriber past the limit was given its address and not forwarded
  ([#1002](https://github.com/veesix-networks/osvbng/issues/1002)).
- Aggregation: the links are physical ports, not virtual functions.
  It is proven against the Linux kernel's 802.3ad bond: with kernel
  interfaces as the links
  ([tests/61-port-aggregation](https://github.com/veesix-networks/osvbng/tree/main/tests/61-port-aggregation))
  and with two Intel X520 ports under DPDK against an X710
  ([tests/62-hw-lag](https://github.com/veesix-networks/osvbng/tree/main/tests/62-hw-lag)).
  Under Kubernetes the charts take a role's links as members
  ([Kubernetes](../deploy/kubernetes.md)), proven with kernel
  interfaces
  ([tests/65-k3s-lag](https://github.com/veesix-networks/osvbng/tree/main/tests/65-k3s-lag)).
  Not proven yet: DPDK links under Kubernetes, a ConnectX pair, the
  i40e family as the DPDK end, and a vendor switch as the far end.
- Which device carries a role, the CPUs and the hugepages are the
  node's, not the configuration's; see [One box](../deploy/one-box.md)
  and [Kubernetes](../deploy/kubernetes.md).
