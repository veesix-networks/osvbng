# Routing policy

Routing policy filters and marks routes: what BGP accepts from and
sends to a neighbor, what is redistributed, and the attributes the
subscriber prefixes are announced with. The module is
`osvbng-routing-policy`, in the openconfig-routing-policy shape:
defined sets (prefix, community and AS-path sets) and policy
definitions made of ordered statements. Policies are defined once and
placed on every user plane that runs a routing protocol, where the
routing stack (FRR) renders them as prefix-lists, community lists,
AS-path lists and route-maps.

## The tree

Trimmed of `ro` state and of the `state` containers.

```
module: osvbng-routing-policy
  +--rw routing-policy
     +--rw defined-sets
     |  +--rw prefix-sets
     |  |  +--rw prefix-set* [name]
     |  |     +--rw config
     |  |     |  +--rw name?   vt:name
     |  |     +--rw prefixes
     |  |        +--rw prefix* [sequence]
     |  |           +--rw config
     |  |              +--rw sequence?   uint32
     |  |              +--rw prefix      ip-prefix
     |  |              +--rw action?     policy-action
     |  |              +--rw ge?         uint8
     |  |              +--rw le?         uint8
     |  +--rw community-sets
     |  |  +--rw community-set* [name]
     |  |     +--rw config
     |  |        +--rw name?     vt:name
     |  |        +--rw type?     enumeration
     |  |        +--rw member*   string
     |  +--rw as-path-sets
     |     +--rw as-path-set* [name]
     |        +--rw config
     |        |  +--rw name?   vt:name
     |        +--rw entries
     |           +--rw entry* [sequence]
     |              +--rw config
     |                 +--rw sequence?   uint32
     |                 +--rw regex       string
     |                 +--rw action?     policy-action
     +--rw policy-definitions
        +--rw policy-definition* [name]
           +--rw config
           |  +--rw name?   vt:name
           +--rw statements
              +--rw statement* [sequence]
                 +--rw config
                    +--rw sequence?                        uint32
                    +--rw action?                          policy-action
                    +--rw match-prefix-set?                vt:name
                    +--rw match-community-set?             vt:name
                    +--rw match-as-path-set?               vt:name
                    +--rw match-metric?                    uint32
                    +--rw match-tag?                       uint32
                    +--rw match-source-network-instance?   vt:name
                    +--rw set-local-preference?            uint32
                    +--rw set-metric?                      uint32
                    +--rw set-weight?                      uint32
                    +--rw set-community?                   string
                    +--rw set-community-additive?          boolean
                    +--rw set-community-delete?            vt:name
                    +--rw set-large-community?             string
                    +--rw set-large-community-additive?    boolean
                    +--rw set-as-path-prepend?             string
                    +--rw set-origin?                      enumeration
                    +--rw set-tag?                         uint32
                    +--rw set-next-hop?                    ip-address
```

## Defined sets

### Prefix sets

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `prefix-set/config/name` | name | - | The name a statement matches by. |
| `prefixes/prefix/config/sequence` | 1..4294967294 | - | Order of evaluation; the first match wins. |
| `prefix` | IPv4 or IPv6 prefix | mandatory | The prefix. A set holds one address family. |
| `action` | `PERMIT`, `DENY` | PERMIT | What a matching route gets from this entry. |
| `ge` | 1..128 | - | Shortest mask length matched; unset, the prefix's own. |
| `le` | 1..128 | - | Longest mask length matched; unset, the prefix's own. |

### Community sets

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `name` | name | - | The set's name. |
| `type` | `STANDARD`, `EXTENDED`, `LARGE` | STANDARD | The community kind. |
| `member` | strings, 1..64 | - | The communities, matched by value. A route carrying any one matches. |

### AS-path sets

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `name` | name | - | The set's name. |
| `entries/entry/config/sequence` | 1..4294967294 | - | Order of evaluation. |
| `regex` | string, 1..255 | mandatory | AS-path regular expression, for example `_64512_`. |
| `action` | `PERMIT`, `DENY` | PERMIT | What a matching path gets. |

## Policy definitions

A policy is a list of statements, evaluated in sequence order. A
statement matches when all its match conditions hold (a statement
with none matches every route). The first statement that matches
applies its action and its sets. A route no statement matches is
denied.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `sequence` | 1..65535 | - | Order of evaluation. |
| `action` | `PERMIT`, `DENY` | PERMIT | Accept or reject a matching route. |
| `match-prefix-set` | prefix set | - | The route's prefix is in the set. |
| `match-community-set` | community set | - | The route carries one of the set's communities. |
| `match-as-path-set` | AS-path set | - | The route's AS path matches the set. |
| `match-metric` | uint32 | - | The route's metric. |
| `match-tag` | uint32 | - | The route's tag. |
| `match-source-network-instance` | network instance | - | A route leaked from this instance. The default instance names a route imported from the VPN peers (see [VRF route leaking](routing.md#vrf-route-leaking)). |
| `set-local-preference` | uint32 | - | BGP local preference. |
| `set-metric` | uint32 | - | Metric (MED). |
| `set-weight` | uint32 | - | BGP weight. |
| `set-community` | string | - | Communities, space separated. Replaces the route's unless additive. |
| `set-community-additive` | boolean | false | Add to the route's communities. |
| `set-community-delete` | community set | - | Remove the set's members from the route. |
| `set-large-community` | string | - | Large communities, space separated. |
| `set-large-community-additive` | boolean | false | Add to the route's large communities. |
| `set-as-path-prepend` | string | - | ASNs prepended, space separated. |
| `set-origin` | `IGP`, `EGP`, `INCOMPLETE` | - | BGP origin. |
| `set-tag` | uint32 | - | Route tag. |
| `set-next-hop` | IPv4 or IPv6 address | - | Next hop. |

## Where policies are used

| Where | Leaf |
| --- | --- |
| A BGP neighbor or peer group, per address family | `import-policy`, `export-policy` (see [routing](routing.md)) |
| Redistribution into BGP or OSPF | `redistribute-policy` |
| An address pool bound to a resilience group | `active-policy` and `backup-policy`: the attributes the pool is announced with while the group is active or backup on the UP (see [address pools](address-pools.md)) |
| A resilience group's local address | `active-policy` and `backup-policy`, the same for the local address (see [resilience groups](../resilience/groups.md)) |

A pool announced with a higher local preference from the active
member and a lower one from the backup lets the core switch to the
backup's path the moment the group switches over, without waiting
for a withdrawal.

## Example

Transit filters, and the two policies a pool and its resilience
group announce with.

```json
{
  "routing-policy": {
    "defined-sets": {
      "prefix-sets": {"prefix-set": [
        {"config": {"name": "BOGONS-V4"}, "prefixes": {"prefix": [
          {"config": {"sequence": 10, "prefix": "10.0.0.0/8", "le": 32}},
          {"config": {"sequence": 20, "prefix": "172.16.0.0/12", "le": 32}},
          {"config": {"sequence": 30, "prefix": "192.168.0.0/16", "le": 32}}
        ]}},
        {"config": {"name": "OWN-PREFIXES-V4"}, "prefixes": {"prefix": [
          {"config": {"sequence": 10, "prefix": "100.64.0.0/16", "le": 24}}
        ]}},
        {"config": {"name": "OWN-PREFIXES-V6"}, "prefixes": {"prefix": [
          {"config": {"sequence": 10, "prefix": "2001:db8::/32", "le": 56}}
        ]}}
      ]},
      "community-sets": {"community-set": [
        {"config": {"name": "BLACKHOLE", "member": ["65535:666"]}},
        {"config": {"name": "INTERNAL", "member": ["64500:999"]}}
      ]},
      "as-path-sets": {"as-path-set": [
        {"config": {"name": "PRIVATE-ASN"}, "entries": {"entry": [
          {"config": {"sequence": 10, "regex": "_6451[2-9]_"}}
        ]}}
      ]}
    },
    "policy-definitions": {"policy-definition": [
      {"config": {"name": "TRANSIT-IN"}, "statements": {"statement": [
        {"config": {"sequence": 10, "action": "DENY", "match-prefix-set": "BOGONS-V4"}},
        {"config": {"sequence": 20, "action": "DENY", "match-community-set": "BLACKHOLE"}},
        {"config": {"sequence": 30, "action": "DENY", "match-as-path-set": "PRIVATE-ASN"}},
        {"config": {"sequence": 100, "set-local-preference": 150, "set-community": "64500:100", "set-community-additive": true}}
      ]}},
      {"config": {"name": "TRANSIT-OUT"}, "statements": {"statement": [
        {"config": {"sequence": 10, "match-prefix-set": "OWN-PREFIXES-V4", "set-as-path-prepend": "64500", "set-community-delete": "INTERNAL"}},
        {"config": {"sequence": 20, "action": "DENY"}}
      ]}},
      {"config": {"name": "POOL-ACTIVE"}, "statements": {"statement": [
        {"config": {"sequence": 10, "set-local-preference": 200, "set-community": "64500:999", "set-community-additive": true}}
      ]}},
      {"config": {"name": "POOL-BACKUP"}, "statements": {"statement": [
        {"config": {"sequence": 10, "set-local-preference": 50, "set-community": "64500:999", "set-community-additive": true}}
      ]}}
    ]}
  }
}
```

```
osvbng configure
osvbng set / "$(cat routing-policy.json)"
osvbng commit -m "routing policy"
```

The [routing policy guide](../guides/routing-policy.md) puts policies
like these on an eBGP session and proves each one.

## State

`osvbng show /routing-policy` returns the applied sets and policies.
Their effect is seen in the routing stack of each user plane, for
example `osvbng show osvbng-show:/bgp-neighbors[user-plane=<name>]`.

## What is refused

At commit:

- A prefix set that mixes IPv4 and IPv6 prefixes.
- A statement that names a prefix set, community set or AS-path set
  that does not exist, or a `set-community-delete` set that does not.
- A `match-source-network-instance` naming an unknown instance.
- A neighbor, peer group, redistribution, pool or local address that
  names a policy that does not exist.
