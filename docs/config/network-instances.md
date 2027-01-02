# Network instances

`/network-instances` holds the default routing instance, the VRFs, and
the network-side interfaces of each: loopbacks that lend their
addresses to subscriber circuits, and uplinks toward the core. Address
pools, circuits and routing protocols name an instance to say which
table they live in.

## The tree

Trimmed of state; leafrefs written `leafref`:

```text
module: osvbng-network-instances
  +--rw network-instances
     +--rw network-instance* [name]
        +--rw name                  leafref
        +--rw config
        |  +--rw name?          vt:name
        |  +--rw type           identityref
        |  +--rw description?   string
        +--rw interfaces
        |  +--rw interface* [id]
        |     +--rw id       leafref
        |     +--rw config
        |        +--rw id?             vt:name
        |        +--rw user-plane?     vt:name
        |        +--rw type            identityref
        |        +--rw port?           vt:name
        |        +--rw vlan?           vt:vlan-id
        |        +--rw ipv4-address*   vt:ipv4-prefix
        |        +--rw ipv6-address*   vt:ipv6-prefix
        |        +--rw mtu?            uint16
        |        +--rw enabled?        boolean
        |        +--rw mpls-enabled?   boolean
        +--rw osvbng-rt:protocols
           ...
```

The `protocols` list (static routes, BGP, OSPF, OSPFv3, LDP) is
osvbng-routing's and is on [Routing](routing.md).

## Placement

An instance is placed on every user plane of the shard; each user
plane numbers its own tables under the instance's name. An `UPLINK`
lives on the one user plane that holds its port. A `LOOPBACK` names a
user plane, or names none and is placed on every user plane: the shape
a resilience group's gateway address needs, since every member of the
group must hold it.

## Settings

### Network instance

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `name` | name, 1 to 63 characters | - | The instance name, the VRF's id on every user plane. |
| `type` | `DEFAULT_INSTANCE`, `L3VRF` | mandatory | `DEFAULT_INSTANCE` is the global table, at most one. `L3VRF` is a VRF with its own IPv4 and IPv6 tables on every user plane. |
| `description` | string, up to 255 | unset | Free text. |

### Interface

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `id` | name, 1 to 63 characters | - | The interface id. Circuits name a loopback by it in `unnumbered-interface`; routing protocols name interfaces by it. Unique across all instances. |
| `type` | `LOOPBACK`, `UPLINK` | mandatory | A loopback that lends addressing to circuits, or an uplink on a port, untagged or single-tagged. |
| `user-plane` | name | unset | The user plane that holds the interface. Required for an `UPLINK`. Unset on a `LOOPBACK`, the loopback is on every user plane. |
| `port` | name | unset | The port role name an `UPLINK` rides; a port of `user-plane`. A `LOOPBACK` takes none. |
| `vlan` | 1 to 4094 | unset | The 802.1Q tag of an `UPLINK`. Unset, untagged. |
| `ipv4-address` | list of IPv4 prefixes | - | Addresses with prefix length. |
| `ipv6-address` | list of IPv6 prefixes | - | Addresses with prefix length. |
| `mtu` | 68 to 9216 | see text | The L3 MTU. Unset, an `UPLINK` takes its port's `mtu` and a `LOOPBACK` the user plane's default. A tagged `UPLINK`'s may not exceed its port's. An untagged `UPLINK` is its port's own interface, so its `mtu`, when set, is the port's. |
| `enabled` | boolean | true | Admin state. |
| `mpls-enabled` | boolean | false | MPLS on the interface. Required on every LDP interface, legal on an `UPLINK` or a `LOOPBACK`. A user plane that does not advertise the MPLS capability refuses the interface by name. See [Routing](routing.md). |

The circuits that borrow a loopback's address are bound to the
loopback's instance: a circuit and the loopback it names are always in
the same table.

## Example

A default instance with a subscriber loopback on every user plane, a
router loopback and an uplink on `up-1`, and a VRF for business
subscribers with its own loopback and a tagged uplink on the same port:

```json
{
  "user-planes": {
    "user-plane": [
      {
        "config": {"name": "up-1"},
        "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0", "mtu": 9000}}]}
      }
    ]
  },
  "network-instances": {
    "network-instance": [
      {
        "config": {"name": "default", "type": "DEFAULT_INSTANCE"},
        "interfaces": {
          "interface": [
            {"config": {"id": "lo-subs", "type": "LOOPBACK", "ipv4-address": ["100.64.0.1/22"], "ipv6-address": ["2001:db8:1::1/64"]}},
            {"config": {"id": "lo-router", "user-plane": "up-1", "type": "LOOPBACK", "ipv4-address": ["192.0.2.1/32"]}},
            {"config": {"id": "core0", "user-plane": "up-1", "type": "UPLINK", "port": "core0", "ipv4-address": ["198.51.100.1/31"], "ipv6-address": ["2001:db8:ffff::1/127"]}}
          ]
        }
      },
      {
        "config": {"name": "business", "type": "L3VRF", "description": "business subscribers"},
        "interfaces": {
          "interface": [
            {"config": {"id": "lo-business", "type": "LOOPBACK", "ipv4-address": ["10.20.0.1/24"]}},
            {"config": {"id": "core0-business", "user-plane": "up-1", "type": "UPLINK", "port": "core0", "vlan": 20, "mtu": 1500, "ipv4-address": ["198.51.100.3/31"]}}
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
osvbng commit -m "default instance and the business VRF"
```

The untagged `core0` uplink takes the port's 9000; the tagged
`core0-business` sets 1500, below it. Subscriber pools name the
instance they are routed in, see [Address pools](address-pools.md); a
worked VRF is in the [VRF-lite guide](../guides/vrf-lite.md).

### A VRF name longer than 15 characters

An `L3VRF` keeps its name whatever its length. The name is what pools,
circuits, routing, RADIUS and every `osvbng show` use.

Each user plane also makes a Linux VRF device for the instance, and
Linux holds a device's name to 15 characters. A name that fits is the
device's name. A longer one gets a device named for its routing table
on that user plane, for example `_vrf1001`: no other VRF there has
that table, and no name you can configure starts with `_`. Nothing is
configured for it.

The device's name matters only when you read the user plane's own
tools: `ip vrf`, and FRR's `show bgp vrf _vrf1001 summary`. The device
carries the instance's name as its alias:

```bash
ip -n dataplane -d link show type vrf
```

```text
7: _vrf1001: <NOARP,MASTER,UP,LOWER_UP> mtu 65575 ...
    vrf table 1001 ...
    alias CUSTOMER-MPLS-MGMT-A
```

The number is the user plane's own, so two user planes can name the
same instance's device differently. A user plane running 1.3 or
earlier refuses a VRF whose name is longer than 15 characters, so
update the user planes before committing one.

### Impact of a change

Changing an interface's `type`, `port`, `vlan` or `user-plane`, or
moving it to another instance, rebuilds the interface: the commit is
classed `entity-disruptive` and must be acknowledged
(`-acknowledge entity-disruptive`). Addresses, `mtu` and `enabled`
apply in place.

## State

`osvbng show /network-instances/network-instance` lists the instances;
`osvbng show /network-instances/network-instance[name=default]/interfaces/interface`
lists an instance's interfaces with their applied settings. Whether
the user planes have applied them is `osvbng show user-planes`
(`last-audit-clean`) and `osvbng show components` (the
`network-instances` row).

## What is refused

| Check | Refusal |
| --- | --- |
| `network-instance-type` | More than one `DEFAULT_INSTANCE`. |
| `interface-user-plane` | The same interface id in two instances. An `UPLINK` without a `user-plane` and a `port`, or whose port that user plane does not hold. A `LOOPBACK` with a `port` or a `vlan`. An untagged `UPLINK` whose `mtu` is not its port's, and a tagged one whose `mtu` is above its port's, for example: `interface core0: an untagged UPLINK is its port's own interface, so its mtu 1500 must be the port's 9000 or unset`. |
| user plane | An interface with `mpls-enabled` on a user plane that does not advertise MPLS is not placed there; the user plane's refusal names it. |

A circuit whose `unnumbered-interface` is not a `LOOPBACK` is refused
on the circuit, see [Circuits](circuits.md).
