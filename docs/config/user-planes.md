# User planes

`/user-planes` lists the user planes this control plane drives, the
ports each one holds, the settings its dataplane starts with, and the
rate at which it may punt control packets. Every circuit, uplink and
resilience group refers to a user plane and a port by the names given
here.

## Names, not devices

A user plane associates under its logical name, the `name` its agent
presents when it connects. A port is a role name such as `access0` or
`core0`, never a device or a PCI address. Which device carries a role
is the node's binding, set where the user plane is deployed
(`OSVBNG_DPDK_PORTS=access0:0000:01:00.0` under Docker Compose, see
[One box](../deploy/one-box.md)), and the user plane keeps that mapping
to itself. A user plane with no device bound to a role refuses the
port; a bound device the configuration does not name stays down. The
same role name on two user planes is what lets a resilience group span
them.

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
        |     +--rw heap-size?        uint32
        |     +--rw stats-size?       uint32
        |     +--rw profile?          enumeration
        +--rw ports
        |  +--rw port* [name]
        |     +--rw name             leafref
        |     +--rw config
        |     |  +--rw name?          vt:name
        |     |  +--rw description?   string
        |     |  +--rw mtu?           uint16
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
| `workers` | 0 to 1024 | 0 | Forwarding worker threads beside the main thread. 0, the main thread forwards. A user plane with fewer CPUs than the workers and the main thread need refuses it. |
| `packet-buffers` | 1024 to 4194304 | 16384 | Packet buffers per NUMA node. |
| `heap-size` | 64 to 1048576 MB | 512 | The dataplane's main memory. |
| `stats-size` | 32 to 65536 MB | 256 | The dataplane's statistics memory. Every subscriber adds counters per thread for its adjacency, its FIB entries and its session, and the dataplane stops when this is full. 256 MB holds about 300,000 subscribers by the scale suite's measurement; 32 MB, VPP's own default, held about 46,600. |
| `profile` | `BNG`, `CGNAT` | `BNG` | Which plugins the dataplane loads. `BNG` is every plugin: the session plugins (bng_ipoe, bng_pppoe), bng_punt, bng_srg, bng_qos and cgnat. `CGNAT` is the standalone translator: bng_punt, bng_srg, bng_qos and cgnat with no session plugin, see [CGNAT](cgnat.md). |

### Ports

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `name` | name, 1 to 63 characters | - | The port's role name. |
| `description` | string, up to 255 | unset | Free text. |
| `mtu` | 68 to 9216 | 1500 | The port's L3 MTU, taken by every interface on the port that sets none of its own. A change applies live. The members of a resilience group carry the same MTU on each of the group's ports. A user plane whose port cannot carry it refuses the port; an af_packet port's kernel interface is sized to it. |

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
full` reasons, one per kind of message.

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

Without `-acknowledge dataplane-restart` the commit is refused. After
the commit the user plane holds the new setting and reports
`pending-dataplane-restart: true` until its dataplane restarts.

### Restarting the dataplane

The `restart-dataplane` action restarts a user plane's dataplane so it
starts with the settings the user plane holds. It runs over NETCONF or
the management service's Action call; the `osvbng` CLI has no verb for
it. It is refused for a user plane whose agent does not launch its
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
name      associated  dataplane  applied-generation  mirror-generation  desired-generation  last-audit-clean  pending-dataplane-restart
```

`osvbng show /user-planes/user-plane[name=up-1]/state` adds:

- `association-epoch`, the control plane's epoch of this association;
- `capabilities`: the contract and agent versions, the access
  technologies, transports and routing protocols the user plane
  offers, and whether it has IPv6, ND and LCP echo offload, MPLS, a
  virtual MAC per group, VXLAN with EVPN and a dataplane restart, and
  `max-sessions`;
- `applied-generation`, `mirror-generation` and `desired-generation`:
  the generation it has applied, the newest it holds, and the
  generation every user plane of the shard is driven towards;
- `last-audit-clean` and `last-audit-at`, the last digest audit of the
  association;
- `dataplane-epoch`, a count of dataplane lives, and
  `last-dataplane-exit`, how the dataplane last ended (for example
  `vpp died (signal: aborted)`). A dataplane that keeps dying shows its
  epoch climbing; the user plane waits longer between each restart, up
  to 30 seconds.

A port's state adds `link-up` and `speed-mbps` (0 when the dataplane
does not say). `.../dataplane/state` and `.../punt-policers` echo the
committed settings.

## What is refused

| Check | Refusal |
| --- | --- |
| `dataplane-profile` | A `CGNAT` profile on a user plane that holds a port an access circuit rides, or a member of a resilience group a VXLAN terminator's circuits ride: `user-plane up-1: profile CGNAT loads no session plugin and circuit olt1 rides its port "access0"`. |
| `group-port-mtu` | A port of a resilience group with different MTUs on two members. |
| commit | A change under `dataplane` without `-acknowledge dataplane-restart`. |

Other modules refuse a circuit, uplink or group member that names a
port no user plane holds; those refusals are on their pages.

## Limitations

- `restart-dataplane` has no CLI verb.
- Which device carries a role, the CPUs and the hugepages are the
  node's, not the configuration's; see [One box](../deploy/one-box.md)
  and [Kubernetes](../deploy/kubernetes.md).
