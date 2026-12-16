# Address pools

The control plane holds every subscriber address it gives out: user
planes hold no pool and no lease. Three kinds of pool sit under
`/subscriber-management`: IPv4 pools, IPv6 address pools for DHCPv6
IA_NA, and prefix delegation pools for IA_PD and for the SLAAC prefix of
a session. A subscriber profile names the pools its sessions
allocate from; a local user or an AAA reply may name another pool, or an
address, instead.

## The tree

Trimmed of state; leafrefs written `leafref`:

```text
module: osvbng-ipam
  augment /osvbng-sm:subscriber-management:
    +--rw ipv4-pools
    |  +--rw ipv4-pool* [name]
    |     +--rw name     leafref
    |     +--rw config
    |        +--rw name?               vt:name
    |        +--rw description?        string
    |        +--rw network-instance?   leafref
    |        +--rw prefix              vt:ipv4-prefix
    |        +--rw range-start?        vt:ipv4-address
    |        +--rw range-end?          vt:ipv4-address
    |        +--rw dns-server*         vt:ipv4-address
    |        +--rw resilience-group?   leafref
    |        +--rw active-policy?      leafref
    |        +--rw backup-policy?      leafref
    +--rw ipv6-pools
    |  +--rw ipv6-pool* [name]
    |     +--rw name     leafref
    |     +--rw config
    |        +--rw name?               vt:name
    |        +--rw description?        string
    |        +--rw prefix              vt:ipv6-prefix
    |        +--rw network-instance?   leafref
    |        +--rw resilience-group?   leafref
    |        +--rw active-policy?      leafref
    |        +--rw backup-policy?      leafref
    +--rw pd-pools
       +--rw pd-pool* [name]
          +--rw name     leafref
          +--rw config
             +--rw name?               vt:name
             +--rw description?        string
             +--rw prefix              vt:ipv6-prefix
             +--rw delegated-length    uint8
             +--rw network-instance?   leafref
             +--rw resilience-group?   leafref
             +--rw active-policy?      leafref
             +--rw backup-policy?      leafref
  augment .../subscriber-profiles/subscriber-profile/config:
    +--rw ipv4-pool*    leafref
    +--rw ipv6-pool*    leafref
    +--rw pd-pool*      leafref
    +--rw slaac-pool*   leafref
```

## Settings

### IPv4 pool

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `name` | name, 1 to 63 characters | - | The name a subscriber profile, a local user or an AAA attribute selects the pool by. |
| `description` | string, up to 255 | unset | Free text. |
| `network-instance` | instance name | the default instance | The instance the pool's addresses are routed in. A session's instance is its address's, so a pool per VRF is the whole of per-VRF addressing. |
| `prefix` | IPv4 prefix | mandatory | The subnet the pool allocates inside. Under the IPoE `CONNECTED_SUBNET` model its mask is the mask the client is given; under `UNNUMBERED_PTP` the client gets a /32. |
| `range-start` | IPv4 address | the prefix's first host | The first address allocated, inside `prefix`. |
| `range-end` | IPv4 address | the prefix's last host | The last address allocated, inside `prefix`. |
| `dns-server` | ordered list of IPv4 addresses | - | The DNS servers a subscriber addressed from the pool is given, in order: DHCPv4 option 6 and IPCP's primary and secondary DNS alike, which is why they are on the pool. |
| `resilience-group` | group name | unset | The resilience group that owns the prefix: the active member advertises it to the core in BGP. Unset, nobody advertises it. See below. |
| `active-policy` | routing policy name | unset | The policy the active member advertises the prefix with (TR-459 6.7.7). |
| `backup-policy` | routing policy name | unset | The policy a backup member advertises it with, when the group's `advertise-when-backup` is set. |

### IPv6 pool (IA_NA)

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `name` | name | - | The name a subscriber profile, a local user's `ipv6-pool` or the Accept's Stateful-IPv6-Address-Pool (rfc6911 3.6) selects it by. |
| `prefix` | IPv6 prefix | mandatory | The prefix the /128 addresses are allocated from, in sequence from its first interface identifier, skipping the subnet-router anycast address and the reserved identifiers of rfc5453. |
| `network-instance`, `resilience-group`, `active-policy`, `backup-policy` | - | - | As on an IPv4 pool. |

### Prefix delegation pool (IA_PD and SLAAC)

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `name` | name | - | The name a subscriber profile, a local user's `pd-pool` or `slaac-pool`, or the Accept's Delegated-IPv6-Prefix-Pool (rfc6911 3.5) selects it by. |
| `prefix` | IPv6 prefix | mandatory | The aggregate the delegated prefixes are carved from, in sequence. |
| `delegated-length` | 1 to 128 | mandatory | The length of every delegated prefix, longer than the aggregate's by at most 64 bits. 56 or 48 for a CE router (rfc7084). A pool used as a `slaac-pool` delegates /64s. |
| `network-instance`, `resilience-group`, `active-policy`, `backup-policy` | - | - | As on an IPv4 pool. |

### The subscriber profile's pools

| Leaf | What it does |
| --- | --- |
| `ipv4-pool` | The pools IPv4 addresses come from when the user or the AAA reply names neither an address nor a pool. Unset, such a session is refused. |
| `ipv6-pool` | The pools IA_NA addresses come from. Unset, an IA_NA is answered with NoAddrsAvail (rfc9915 18.3.9): a prefix-delegation-only profile. |
| `pd-pool` | The pools delegated prefixes come from. Unset, an IA_PD is answered with NoPrefixAvail. |
| `slaac-pool` | The /64 pools a session's SLAAC prefix comes from. A PPP session advertises it in its link's RA; an IPoE session is advertised its /64 alone, at its own MAC, beside its DHCP leases (rfc8273). Unset, the RA carries no prefix and the CPE's WAN address is DHCPv6's or none. |

Each is a list so that a profile whose circuits' sessions land in
several resilience groups can name one pool per group per kind. A
session allocates from the pool bound to its own group, else from the
one bound to no group.

## Pools and resilience groups

A pool's `resilience-group` makes the prefix the group's: the control
plane hands it to every member and the active member advertises it, so
the core routes the pool to whichever member is forwarding. The pool's
instance must run BGP on every member, and every circuit that allocates
from the pool must sit on a port of the group. A one-member group is the
non-resilient case: one user plane advertising its pool. The
[VRF-lite guide](../guides/vrf-lite.md) advertises a pool this way;
the two-member case is on [Resilience groups](../resilience/groups.md).

## Example

A residential IPv4 pool in the default instance, a business pool in a
VRF, an IA_NA pool, a delegation pool, and a /64 pool for SLAAC,
with the three subscriber profiles that use them:

```json
{
  "network-instances": {
    "network-instance": [
      {"config": {"name": "default", "type": "DEFAULT_INSTANCE"}},
      {"config": {"name": "business", "type": "L3VRF"}}
    ]
  },
  "subscriber-management": {
    "ipv4-pools": {
      "ipv4-pool": [
        {"config": {"name": "homes", "prefix": "100.64.0.0/22", "range-start": "100.64.0.10", "range-end": "100.64.3.254", "dns-server": ["9.9.9.9", "149.112.112.112"]}},
        {"config": {"name": "business", "network-instance": "business", "prefix": "10.20.0.0/24", "range-start": "10.20.0.10", "dns-server": ["10.20.0.53"]}}
      ]
    },
    "ipv6-pools": {
      "ipv6-pool": [
        {"config": {"name": "homes-na", "prefix": "2001:db8:2::/64"}}
      ]
    },
    "pd-pools": {
      "pd-pool": [
        {"config": {"name": "homes-pd", "prefix": "2001:db8:100::/40", "delegated-length": 56}},
        {"config": {"name": "ppp-slaac", "prefix": "2001:db8:3::/48", "delegated-length": 64}}
      ]
    },
    "aaa": {"policies": {"policy": [{"config": {"name": "by-mac", "authentication-provider": "ACCEPT_ALL", "username-format": "$mac-address$"}}]}},
    "service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
    "subscriber-profiles": {
      "subscriber-profile": [
        {"config": {"name": "homes-ipoe", "aaa-policy": "by-mac", "service-profile": "basic", "ipv4-pool": ["homes"], "ipv6-pool": ["homes-na"], "pd-pool": ["homes-pd"]}},
        {"config": {"name": "homes-ppp", "aaa-policy": "by-mac", "service-profile": "basic", "ipv4-pool": ["homes"], "slaac-pool": ["ppp-slaac"], "pd-pool": ["homes-pd"]}},
        {"config": {"name": "business", "aaa-policy": "by-mac", "service-profile": "basic", "ipv4-pool": ["business"]}}
      ]
    }
  }
}
```

```bash
osvbng configure
osvbng set / "$(cat config.json)"
osvbng commit -m "address pools"
```

The `business` pool has no `range-end`, so it allocates up to
10.20.0.254. The loopback that lends the gateway address to a pool's
circuits lies in the prefix but outside the range: an interface address
inside a range is refused.

### Impact of a change

Changing a pool's `prefix`, `range-start`, `range-end`,
`network-instance` or `delegated-length`, or deleting the pool, is
classed `entity-disruptive` for the pool: leases outside the new shape
are no longer valid, and the commit must acknowledge it. The
description, the group and the policies apply in place.

## State

`osvbng show pools` prints every pool with what it holds now:

```text
ipv4-pool
name      prefix         network-instance  resilience-group  allocated  free
business  10.20.0.0/24   business          -                 0          245
homes     100.64.0.0/22  -                 -                 0          1013

ipv6-pool
name      prefix           network-instance  resilience-group  allocated  free
homes-na  2001:db8:2::/64  -                 -                 0          4294967295

pd-pool
name       prefix             network-instance  resilience-group  allocated  free
homes-pd   2001:db8:100::/40  -                 -                 0          65536
ppp-slaac  2001:db8:3::/48    -                 -                 0          65536
```

`allocated` counts addresses or prefixes held by a lease, offered or
bound; `free` those available to a new one. The counts are 32-bit: an
IA_NA pool larger than that shows 4294967295.

Each session in `osvbng show /subscriber-management/subscribers` carries
its lease:

- `ipv4-lease`: `address`, `pool` (empty for a static address that
  stands on its own mask), `status` (`OFFERED` or `BOUND`), and
  `expires-at`, `renewal-at`, `rebinding-at`.
- `ipv6-lease/ia-na` and `ipv6-lease/ia-pd`: the address or prefix, the
  pool, the client's IAID and DUID, `status` (`OFFERED`, `BOUND`, or
  `RETIRED` when the family was cleared on the profile), and
  `preferred-until`, `expires-at`, `renewal-at`, `rebinding-at`.

## What is refused

| Check | Refusal |
| --- | --- |
| `ipv4-pool-range` | `range-start` outside `prefix`; `range-end` outside it or before `range-start`; two IPv4 pools that overlap in one instance; a range that holds an interface address: `ipv4-pool subs: range holds interface lo-subs address 100.64.0.1`. |
| `ipv6-pool-range` | A prefix that is not IPv6; a `delegated-length` not longer than the prefix, or more than 64 bits longer; two IPv6 or delegation pools that overlap in one instance; a `slaac-pool` whose `delegated-length` is not 64; one pool named as both the `pd-pool` and the `slaac-pool` of a profile. |
| `pool-instances` | Pools of one subscriber profile in different instances: `subscriber profile business: ipv4-pool business is in network instance "business" and pd-pool homes-pd in "default", a session is routed in one`. |
| `pool-resilience-group` | An `active-policy` or `backup-policy` on a pool with no group; a group or policy that does not exist; a pool whose instance runs no BGP on a member of its group; two pools of one kind in a profile bound to the same group, or both to none; a circuit in no group for a profile whose pools are all bound to one; a circuit whose sessions may land in a group for which the profile names no pool. |

At admission, a full pool refuses the new session; nothing at commit
checks that a pool is large enough.
