# CGNAT

osvbng translates subscribers' IPv4 addresses on the user plane with
port block allocation: the control plane gives each subscriber a block
of outside ports on an outside address, and the user plane translates
within it. A disclosure request is answered from the blocks the CP
logged, or, in deterministic mode, from configuration alone. The
module is `osvbng-nat`.

CGNAT runs two ways. On a BNG, a service profile (or RADIUS) names
the pool and each session gets its block at admission. As a
standalone translator, a user plane runs the CGNAT dataplane profile
with no subscriber sessions, and static mappings name the inside
addresses.

Mapping is endpoint-independent and pooling is paired: one subscriber
uses one outside address. TCP, UDP and ICMP queries are translated;
ICMP errors, hairpinning and fragments are handled. A packet that
carries no port (GRE, ESP and similar) is dropped and counted.

## The tree

Trimmed of `ro` state and of the `state` containers; module prefixes
dropped, and a leafref is written as `leafref` without its target.

```
module: osvbng-nat
  +--rw nat
     +---x reverse
     |  +---w input
     |     +--rw outside-address   vt:ipv4-address
     |     +--rw port              uint16
     +--rw pools
     |  +--rw pool* [name]
     |     +--rw config
     |     |  +--rw name?                         vt:name
     |     |  +--rw id                            uint32
     |     |  +--rw description?                  string
     |     |  +--rw mode?                         identityref
     |     |  +--rw outside-network-instance      leafref
     |     |  +--rw block-size                    uint16
     |     |  +--rw max-blocks-per-subscriber?    uint8
     |     |  +--rw max-sessions-per-subscriber?  uint32
     |     |  +--rw session-rate-limit?           uint32
     |     |  +--rw max-sessions?                 uint32
     |     |  +--rw port-reuse-timeout?           uint32
     |     |  +--rw port-range-start?             uint16
     |     |  +--rw port-range-end?               uint16
     |     |  +--rw filtering?                    identityref
     |     |  +--rw utilisation-alarm-percent?    uint8
     |     |  +--rw resilience-group?             leafref
     |     |  +--rw active-policy?                leafref
     |     |  +--rw backup-policy?                leafref
     |     +--rw inside-prefixes
     |     |  +--rw inside-prefix* [network-instance prefix]
     |     |     +--rw config
     |     |        +--rw prefix?            vt:ipv4-prefix
     |     |        +--rw network-instance   vt:name
     |     +--rw outside-prefixes
     |     |  +--rw outside-prefix* [prefix]
     |     |     +--rw config
     |     |        +--rw prefix?     vt:ipv4-prefix
     |     |        +--rw excluded*   vt:ipv4-address
     |     +--rw timeouts
     |     |  +--rw config
     |     |     +--rw udp?               uint32
     |     |     +--rw tcp-established?   uint32
     |     |     +--rw tcp-transitory?    uint32
     |     |     +--rw icmp?              uint32
     |     +--rw deterministic
     |     |  +--rw config
     |     |     +--rw dynamic-factor?   uint32
     |     |     +--rw max-ports?        uint16
     |     |     +--rw algorithm?        enumeration
     |     +--rw no-translate-destinations
     |        +--rw destination* [prefix]
     |           +--rw config
     |              +--rw prefix?       vt:ipv4-prefix
     |              +--rw port-start?   uint16
     |              +--rw port-end?     uint16
     +--rw logging
     |  +--rw config
     |  |  +--rw observation-domain-id?   uint32
     |  |  +--rw retention?               uint32
     |  +--rw collectors
     |     +--rw collector* [name]
     |        +--rw config
     |           +--rw name?                 vt:name
     |           +--rw address               vt:ipv4-address
     |           +--rw port?                 uint16
     |           +--rw transport             enumeration
     |           +--rw source-address?       vt:ipv4-address
     |           +--rw template-refresh?     uint32
     |           +--rw reconnect-interval?   uint32
     +--rw static-mappings
        +--rw static-mapping* [network-instance inside-address]
           +--rw config
              +--rw network-instance?   vt:name
              +--rw inside-address?     vt:ipv4-address
              +--rw pool                leafref
              +--rw description?        string
              +--rw outside-address?    vt:ipv4-address
              +--rw port-start?         uint16
     +--rw static-prefixes
        +--rw static-prefix* [network-instance prefix]
           +--rw config
              +--rw network-instance?   vt:name
              +--rw prefix?             vt:ipv4-prefix
              +--rw pool                leafref
              +--rw description?        string

  augment /subscriber-management/service-profiles/service-profile:
    +--rw nat
       +--rw config
          +--rw pool?   leafref
```

## Pools

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `name` | name | - | The name a service profile or Veesix-Nat-Pool selects. |
| `id` | 1.. | mandatory | Unique pool number; the IPFIX natInstanceID and natPoolID. |
| `mode` | `PBA`, `DETERMINISTIC` | PBA | `PBA`: the CP allocates the first free block of the first address with one. `DETERMINISTIC`: the block follows from the inside address (rfc7422). |
| `outside-network-instance` | network instance | mandatory | Where the outside prefixes are routed. |
| `block-size` | 1..64512 | mandatory | Ports per block. Must divide the port range. |
| `max-blocks-per-subscriber` | 1..16 | 1 | Blocks one subscriber may hold under PBA. The next block comes from the same address. |
| `max-sessions-per-subscriber` | 1.. | 2000 | Translation sessions one subscriber may hold. A stop for a home that misbehaves, not a size for one that does not. The next is dropped and counted; nothing is evicted. |
| `session-rate-limit` | 1.. per second | - | New sessions per second one subscriber may create. Unset, no limit. |
| `max-sessions` | 1.. | sized by the user plane | Sessions the pool may hold on one user plane, shared evenly over its workers. **Leave it unset**, and the user plane makes room for one session a public port, in no more than a quarter of its free memory and at most 8 million. Set it for more, or less: a million take about 440 MB. With less memory than your number needs the pool holds what fits, and `host-findings` has `fewer-nat-sessions-than-configured`. A change clears the pool's sessions. |
| `port-reuse-timeout` | seconds | 120 | How long a released UDP or ICMP port rests before reuse. A TCP port closed by the state machine is reusable at once. |
| `port-range-start`, `port-range-end` | 1024..65535 | 1024, 65535 | The usable outside ports. |
| `filtering` | `ENDPOINT_INDEPENDENT`, `ADDRESS_DEPENDENT` | ENDPOINT_INDEPENDENT | Inbound to an open mapping from any remote, or only from a remote address the mapping has a session to. |
| `utilisation-alarm-percent` | 1..100 | - | Usage above which the CP logs an alarm once, and its clearing once. |
| `resilience-group` | resilience group | - | The group whose active member advertises the outside prefixes into the outside instance's BGP. |
| `active-policy`, `backup-policy` | policy | - | The attributes the outside prefixes are advertised with from the active and backup member (see [routing policy](routing-policy.md)). |
| `inside-prefixes/inside-prefix` | prefix and network instance | - | The subscriber addresses translated, in their instance. The same prefix in two instances is two sets of subscribers with their own blocks. |
| `outside-prefixes/outside-prefix/config/prefix` | IPv4 prefix | - | Public addresses blocks come from. |
| `outside-prefixes/.../excluded` | IPv4 addresses | - | Addresses of the prefix never used. |

### Timeouts

| Leaf | Range | Default | What it does |
| --- | --- | --- | --- |
| `udp` | 120.. seconds | 300 | UDP idle timeout (rfc4787 REQ-5). |
| `tcp-established` | 7440.. seconds | 7440 | Established TCP idle timeout (rfc5382 REQ-5). |
| `tcp-transitory` | 240.. seconds | 240 | Transitory TCP idle timeout. |
| `icmp` | 60.. seconds | 60 | ICMP query idle timeout (rfc5508 REQ-2). |

### Deterministic mode

Under `DETERMINISTIC`, each inside address of the pool's inside
prefixes, in order, maps to a fixed outside address and port range
(rfc7422 2). The CP computes the compression ratio and the ports per
subscriber; the pool's state shows them.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `dynamic-factor` | 0.. | 0 | D, added to the compression ratio to leave a dynamic range for overflow blocks. 0, no dynamic range. |
| `max-ports` | 1..64512 | - | M, the ports one subscriber may hold in all, its range and overflow blocks. Unset, the range alone. |
| `algorithm` | `SEQUENTIAL` | SEQUENTIAL | The address assignment algorithm. |

A subscriber that uses up its range draws overflow blocks from the
dynamic range, each logged as a PBA block is.

### Bypass

`no-translate-destinations` lists up to 32 destinations, in the
inside instance, forwarded untranslated (rfc6888 REQ-6): a prefix,
and optionally a destination port range. An entry without ports
matches any protocol. A bypassed packet is counted (`bypassed`) and
makes no session.

A subscriber whose service profile names no pool is not translated.
A pool's `inside-prefixes` in a VRF translates that VRF's
subscribers; a translated packet continues in the inside instance's
table, so that table needs a route out through the outside instance,
by route leaking (see [routing](routing.md#vrf-route-leaking)).

## Selecting a pool

| Where | What |
| --- | --- |
| `service-profiles/service-profile/nat/config/pool` | The pool the profile's sessions draw a block from. Unset, no translation. |
| Veesix-Nat-Pool (26/66471/4) in an Access-Accept | A pool over the service profile's. A pool the configuration lacks rejects the session. |
| Veesix-Nat-Pool in a CoA-Request | Moves the session to another pool. |

A subscriber's address must fall in one of the pool's inside
prefixes.

## Logging

Every block allocation and release, and the exhaustion and quota
events, are exported over IPFIX (rfc7011) in the rfc8158 templates.
Events are journaled until every collector has them, so a CP restart
or failover resumes the export where it stopped.

| Template | Event |
| --- | --- |
| 256 | Port block allocation and deallocation (natEvent 16, 17): time, inside address and instance, outside address, port range, pool id. |
| 257 | Addresses exhausted (natEvent 3): pool id. |
| 258 | Ports exhausted (natEvent 12): outside address, protocol. |
| 259 | Per-user session quota exceeded (natEvent 13, natQuotaExceededEvent 3): inside address and instance, the limit. |
| 260 | Options record: a deterministic pool's configuration (rfc7422 3), under the veesix ::networks enterprise number. |

Exhaustion and quota records are limited to one per key per 10
seconds; suppressed records are counted. Every event is also a JSON
line in the CP's log.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `logging/config/observation-domain-id` | uint32 | - | The Observation Domain ID of every message. Mandatory once a collector exists. |
| `retention` | 60.. seconds | 86400 | How long an event unsent to an unreachable collector is kept, then dropped and counted. |
| `collectors/collector/config/address` | IPv4 address | mandatory | The collector. |
| `port` | 1..65535 | 4739 | Its port. |
| `transport` | `UDP`, `TCP` | mandatory | The transport. SCTP is not supported. |
| `source-address` | IPv4 address | - | The local address the exporter binds. |
| `template-refresh` | 1..86400 seconds | - | UDP: how often templates are resent. Required under UDP, refused under TCP. |
| `reconnect-interval` | 1..3600 seconds | 60 | TCP: wait before reconnecting. Refused under UDP. |

The exporter runs on the CP and reaches collectors from the CP host,
as RADIUS does.

## Reverse lookup

`osvbng nat reverse <outside-address> <port>` answers which
subscriber held an outside address and port (rfc7422), from the live
mappings and, for a deterministic pool, from configuration:

```
$ osvbng nat reverse 198.51.100.3 5000
pool: cgn-det
allocation: DETERMINISTIC
network-instance: default
inside-address: 100.64.8.76
reason: no live session holds the mapping now; the range is the subscriber's whenever it is online
```

For a block a session holds now, the answer names the session id and
circuit. The same is the action `/nat/reverse` over gNMI and NETCONF.

## Standalone CGNAT

A user plane with `dataplane/config/profile` set to `CGNAT` (see
[user planes](user-planes.md)) loads the translator without the
subscriber session plugins; a circuit on it is refused. Its inside
side is a routed interface in an inside network instance, and its
translations are static mappings:

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `static-mapping/config/network-instance` | name | - | The inside address's instance. |
| `inside-address` | IPv4 address | - | The inside address translated. Must lie in one of the pool's inside prefixes. |
| `pool` | pool | mandatory | The pool the block comes from. |
| `outside-address` | IPv4 address | - | Pin the block to this usable outside address. Unset, the allocator's choice. |
| `port-start` | uint16 | - | With `outside-address`, the first port of the pinned block, on a block boundary. |

A mapping is placed on every user plane that holds an interface in
its inside instance, and the user plane translates on every routed
interface of that instance. So the inside instance is never the
pool's `outside-network-instance`: translation would then run on the
outside interface too and drop every reply as an inside packet with
no mapping, and the commit refuses it. Put the inside interface in a
network instance of its own and leak the outside's routes into it
([VRF route leaking](routing.md#vrf-route-leaking)); a default route
that is static in the outside instance is leaked when that instance's
BGP family has `redistribute` `STATIC`.

Only an inside address with a mapping is translated: a standalone
box does not allocate for an address it has none for. A routed
network behind it is named whole with a static prefix:

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `static-prefix/config/network-instance` | name | - | The prefix's instance, the inside one. |
| `prefix` | IPv4 prefix, no shorter than a /16 | - | Every host address of it is translated as a static mapping (every address of a /31 or a /32). Must lie in one of the pool's inside prefixes. |
| `pool` | pool | mandatory | The pool each address's block comes from. |

Each address holds a block from the commit on, whether it sends or
not, so the pool needs a block for every one: with blocks of 1024
ports an outside address carries 63 of them, and a /22 of hosts needs
17 outside addresses. A commit the pool cannot cover is refused with
the count. An address of the prefix that also has a `static-mapping`
keeps it, its pool and its pin. A pool's `resilience-group` is what advertises its outside prefixes,
by BGP from the group's active member, and needs BGP in the outside
instance. A pool the upstream routes to the box statically names no
group and needs none. The resilience group's `advertised-prefixes`
draw the inside traffic (a default route into the inside instance)
to the active member. The [standalone CGNAT
guide](../guides/cgnat-standalone.md) builds a pair.

## Example

A BNG with two pools: `cgn-pba` for the subscribers of `homes`, with
a session rate limit, an alarm, and two bypassed destinations, and
`cgn-det`, deterministic, which a service profile or RADIUS can
select. Both pools' outside prefixes are advertised by the group's
active member. Two IPFIX collectors, one per transport.

```json
{
  "user-planes": {"user-plane": [
    {"config": {"name": "up-1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}}
  ]},
  "network-instances": {"network-instance": [
    {"config": {"name": "default", "type": "DEFAULT_INSTANCE"},
     "interfaces": {"interface": [
       {"config": {"id": "lo-subs", "type": "LOOPBACK", "ipv4-address": ["100.64.0.1/20"]}},
       {"config": {"id": "lo-1", "user-plane": "up-1", "type": "LOOPBACK", "ipv4-address": ["10.254.0.1/32"]}},
       {"config": {"id": "core-1", "user-plane": "up-1", "type": "UPLINK", "port": "core0", "ipv4-address": ["10.100.1.1/24"]}}
     ]},
     "protocols": {"protocol": [
       {"config": {"identifier": "BGP", "name": "bgp"}, "bgp": {
         "global": {"config": {"as": 65000}},
         "user-planes": {"user-plane": [{"config": {"user-plane": "up-1", "router-id": "10.254.0.1"}}]},
         "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST"}}]},
         "neighbors": {"neighbor": [
           {"config": {"address": "10.100.1.254", "user-plane": "up-1", "remote-as": 65000},
            "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST"}}]}}
         ]}}}
     ]}}
  ]},
  "routing-policy": {"policy-definitions": {"policy-definition": [
    {"config": {"name": "pref-high"}, "statements": {"statement": [{"config": {"sequence": 10, "set-local-preference": 200}}]}},
    {"config": {"name": "pref-low"}, "statements": {"statement": [{"config": {"sequence": 10, "set-local-preference": 50}}]}}
  ]}},
  "nat": {
    "pools": {"pool": [
      {"config": {"name": "cgn-pba", "id": 1, "mode": "PBA", "outside-network-instance": "default",
                  "block-size": 512, "max-blocks-per-subscriber": 4, "session-rate-limit": 200,
                  "port-range-start": 1024, "port-range-end": 65535, "filtering": "ENDPOINT_INDEPENDENT",
                  "utilisation-alarm-percent": 90, "resilience-group": "srg-1", "active-policy": "pref-high", "backup-policy": "pref-low"},
       "inside-prefixes": {"inside-prefix": [{"config": {"prefix": "100.64.0.0/21", "network-instance": "default"}}]},
       "outside-prefixes": {"outside-prefix": [{"config": {"prefix": "192.0.2.0/28", "excluded": ["192.0.2.0", "192.0.2.15"]}}]},
       "timeouts": {"config": {"udp": 300, "tcp-established": 7440, "tcp-transitory": 240, "icmp": 60}},
       "no-translate-destinations": {"destination": [
         {"config": {"prefix": "198.18.0.0/24"}},
         {"config": {"prefix": "198.18.1.0/24", "port-start": 53, "port-end": 53}}
       ]}},
      {"config": {"name": "cgn-det", "id": 2, "mode": "DETERMINISTIC", "outside-network-instance": "default",
                  "block-size": 64,
                  "resilience-group": "srg-1", "active-policy": "pref-high", "backup-policy": "pref-low"},
       "deterministic": {"config": {"dynamic-factor": 2, "max-ports": 2048, "algorithm": "SEQUENTIAL"}},
       "inside-prefixes": {"inside-prefix": [{"config": {"prefix": "100.64.8.0/24", "network-instance": "default"}}]},
       "outside-prefixes": {"outside-prefix": [{"config": {"prefix": "198.51.100.0/29", "excluded": ["198.51.100.0"]}}]}}
    ]},
    "logging": {
      "config": {"observation-domain-id": 1001, "retention": 86400},
      "collectors": {"collector": [
        {"config": {"name": "ipfix-udp", "address": "10.200.0.30", "port": 4739, "transport": "UDP", "template-refresh": 600}},
        {"config": {"name": "ipfix-tcp", "address": "10.200.0.31", "port": 4739, "transport": "TCP", "reconnect-interval": 60}}
      ]}
    }
  },
  "subscriber-management": {
    "service-profiles": {"service-profile": [
      {"config": {"name": "public"}},
      {"config": {"name": "cgnat"}, "nat": {"config": {"pool": "cgn-pba"}}},
      {"config": {"name": "cgnat-det"}, "nat": {"config": {"pool": "cgn-det"}}}
    ]},
    "ipv4-pools": {"ipv4-pool": [
      {"config": {"name": "shared", "prefix": "100.64.0.0/20", "range-start": "100.64.0.10", "range-end": "100.64.8.250", "dns-server": ["9.9.9.9"], "resilience-group": "srg-1"}}
    ]},
    "aaa": {"policies": {"policy": [
      {"config": {"name": "mac", "authentication-provider": "ACCEPT_ALL", "username-format": "$mac-address$"}}
    ]}},
    "subscriber-profiles": {"subscriber-profile": [
      {"config": {"name": "homes", "aaa-policy": "mac", "service-profile": "cgnat", "ipv4-pool": ["shared"]}}
    ]},
    "ipoe": {"profiles": {"profile": [
      {"config": {"name": "dhcp-std", "mode": "SERVER"}, "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET", "lease-time": 3600}}}
    ]}}
  },
  "access": {
    "circuits": {"circuit": [
      {"config": {"id": "ac-1", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "lo-subs", "subscriber-profile": "homes", "ipoe-profile": "dhcp-std"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"},
                    "tags": {"tag": [{"config": {"position": 1, "vid": 100, "tpid": "DOT1Q"}}, {"config": {"position": 2, "any": true}}]}}}
    ]},
    "resilience-groups": {"resilience-group": [
      {"config": {"name": "srg-1", "virtual-mac": "02:00:5e:00:01:01", "gateway-ipv4-address": ["100.64.0.1"], "active-member": "up-1"},
       "members": {"member": [{"config": {"user-plane": "up-1", "logical-port": ["access0"]}}]}}
    ]}
  }
}
```

```
osvbng configure
osvbng set / "$(cat cgnat.json)"
osvbng commit -m "cgnat pools"
```

## State

| Command | What it shows |
| --- | --- |
| `osvbng show /nat/pools` | Each pool: addresses, blocks total and allocated, subscribers, usage percent, whether the alarm is raised; a deterministic pool's compression ratio, ports per subscriber, dynamic range start; per user plane, sessions, translations both ways, sessions created and expired, and the drops (port exhaustion, session limit, rate limit, no mapping, unsupported ICMP), hairpinned, fragments, bypassed. |
| `osvbng show /subscriber-management/subscribers/subscriber[id=<id>]/state/counters` | The session's pool, outside address and port range, active sessions, ports in use, translations and drops. |
| `osvbng show /subscriber-management/statistics` | Admissions refused for an unknown pool, an exhausted pool, or the session limit. |
| `osvbng show /nat/logging/collectors` | Each collector: connected, last export, sequence, records, messages and templates sent, dropped, suppressed, send errors, reconnects. |
| `osvbng show /nat/static-mappings` | Each static mapping's outside address, port range and the user planes it is on. |

## What is refused

At commit:

- A port range whose end is below its start, or that `block-size`
  does not divide.
- Two pools with one `id`; an outside prefix shared by two pools,
  overlapping its own pool's, or holding a gateway or interface
  address; an excluded address outside its prefix, or exclusions that
  leave no usable address.
- An inside prefix in a network instance that does not exist.
- More than 32 no-translate destinations; one that overlaps an
  outside prefix; a port range with one end set, or its end below its
  start.
- A policy without a resilience group; a pool whose outside instance
  runs no BGP on a member of its group.
- A deterministic leaf under `PBA`. Under `DETERMINISTIC`: no inside
  prefix, fewer ports per subscriber than one block, `max-ports`
  below the deterministic range, a `dynamic-factor` with no
  `max-ports` above the range to draw on (or the reverse), or a
  utilisation alarm with no dynamic range.
- A collector under UDP without `template-refresh`, or with
  `reconnect-interval`; under TCP with `template-refresh`; two
  collectors at one address, port and transport.
- A static mapping in an unknown instance or pool, outside the pool's
  inside prefixes, with `port-start` and no `outside-address`, pinned
  on a deterministic pool, on an address that is not usable, off a
  block boundary, pinned twice, or for an address a live session
  holds.
- A circuit on a user plane with the `CGNAT` profile.

A user plane that does not advertise CP-centric NAT is placed no pool
and no static mapping.

## Limitations

- IPv4 to IPv4 translation only.
- Address-and-port-dependent filtering is not offered.
- IPFIX over SCTP and syslog logging are not supported.
- Deterministic mode has the `SEQUENTIAL` algorithm only.

The lab suites that prove this: 36-cgnat-ipoe, 37-cgnat-pppoe,
38-cgnat-deterministic, 39-cgnat-vrf-bypass, 40-cgnat-icmp,
41-cgnat-ipfix, 42-cgnat-standalone.
