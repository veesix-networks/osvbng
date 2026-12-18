# Routing

Each user plane runs its own routing stack (FRR) beside its dataplane:
BGP, OSPF, OSPFv3, LDP and static routes, in the default instance and
in VRFs. The control plane holds the configuration, in the
openconfig-network-instance shape of the `osvbng-routing` module,
renders it per user plane, and places nothing a user plane does not
advertise it can run. The routes a user plane learns are installed in
its dataplane; MPLS, LDP and BGP VPN families make a user plane a
provider edge for L3VPN.

Subscriber prefixes are not configured here. A pool bound to a
resilience group is announced by BGP from every member of the group,
with the pool's `active-policy` on the active member and its
`backup-policy` on the backup (see [address pools](address-pools.md)
and [routing policy](routing-policy.md)).

## The tree

Trimmed of `ro` state and of the `state` containers; module prefixes
dropped, and a leafref is written as `leafref` without its target. OSPFv3's tree is OSPF's, with
the differences in the settings below.

```
module: osvbng-routing
  augment /network-instances/network-instance:
    +--rw protocols
       +--rw protocol* [identifier name]
          +--rw config
          |  +--rw identifier?   identityref
          |  +--rw name?         vt:name
          +--rw bgp
          |  +--rw global
          |  |  +--rw config
          |  |     +--rw as?                 uint32
          |  |     +--rw graceful-restart?   boolean
          |  +--rw user-planes
          |  |  +--rw user-plane* [user-plane]
          |  |     +--rw config
          |  |        +--rw user-plane?   vt:name
          |  |        +--rw router-id     vt:ipv4-address
          |  +--rw address-families
          |  |  +--rw address-family* [afi-safi]
          |  |     +--rw config
          |  |        +--rw afi-safi?              identityref
          |  |        +--rw redistribute*          redistribute-source
          |  |        +--rw redistribute-policy?   leafref
          |  |        +--rw route-distinguisher?   vt:route-distinguisher
          |  |        +--rw import-route-target*   vt:route-distinguisher
          |  |        +--rw export-route-target*   vt:route-distinguisher
          |  +--rw peer-groups
          |  |  +--rw peer-group* [name]
          |  |     +--rw config
          |  |     |  +--rw name?          vt:name
          |  |     |  +--rw remote-as?     uint32
          |  |     |  +--rw password?      string
          |  |     |  +--rw bfd?           boolean
          |  |     |  +--rw description?   string
          |  |     +--rw address-families
          |  |        +--rw address-family* [afi-safi]
          |  |           +--rw config
          |  |              +--rw afi-safi?         identityref
          |  |              +--rw next-hop-self?    boolean
          |  |              +--rw send-community?   enumeration
          |  |              +--rw import-policy?    leafref
          |  |              +--rw export-policy?    leafref
          |  +--rw neighbors
          |     +--rw neighbor* [user-plane address]
          |        +--rw config
          |        |  +--rw address?         ip-address
          |        |  +--rw user-plane?      vt:name
          |        |  +--rw peer-group?      vt:name
          |        |  +--rw update-source?   leafref
          |        |  +--rw remote-as?       uint32
          |        |  +--rw password?        string
          |        |  +--rw bfd?             boolean
          |        |  +--rw description?     string
          |        +--rw address-families    (as a peer group's)
          +--rw ospf
          |  +--rw global
          |  |  +--rw config
          |  |     +--rw log-adjacency-changes?             boolean
          |  |     +--rw reference-bandwidth?               uint32
          |  |     +--rw maximum-paths?                     uint8
          |  |     +--rw distance?                          uint8
          |  |     +--rw redistribute*                      redistribute-source
          |  |     +--rw redistribute-policy?               leafref
          |  |     +--rw default-information-originate?     boolean
          |  |     +--rw default-information-always?        boolean
          |  |     +--rw default-information-metric?        uint32
          |  |     +--rw default-information-metric-type?   uint8
          |  |     +--rw default-metric?                    uint32
          |  +--rw user-planes               (as BGP's)
          |  +--rw areas
          |     +--rw area* [id]
          |        +--rw config
          |        |  +--rw id?               vt:ipv4-address
          |        |  +--rw authentication?   enumeration
          |        +--rw interfaces
          |           +--rw interface* [id]
          |              +--rw config
          |                 +--rw id?                      vt:name
          |                 +--rw passive?                 boolean
          |                 +--rw cost?                    uint16
          |                 +--rw network-type?            enumeration
          |                 +--rw bfd?                     boolean
          |                 +--rw hello-interval?          uint16
          |                 +--rw dead-interval?           uint32
          |                 +--rw mtu-ignore?              boolean
          |                 +--rw priority?                uint8
          |                 +--rw authentication-mode?     enumeration
          |                 +--rw authentication-key?      string
          |                 +--rw authentication-key-id?   uint8
          +--rw ospfv3                       (as ospf's)
          +--rw ldp
          |  +--rw global
          |  |  +--rw config
          |  |     +--rw ordered-control?          boolean
          |  |     +--rw dual-stack-prefer-ipv4?   boolean
          |  |     +--rw hello-holdtime?           uint16
          |  |     +--rw hello-interval?           uint16
          |  +--rw user-planes
          |  |  +--rw user-plane* [user-plane]
          |  |     +--rw config
          |  |        +--rw user-plane?                 vt:name
          |  |        +--rw router-id                   vt:ipv4-address
          |  |        +--rw ipv4-transport-interface?   leafref
          |  |        +--rw ipv6-transport-interface?   leafref
          |  +--rw address-families
          |  |  +--rw address-family* [afi-safi]
          |  |     +--rw config
          |  |     |  +--rw afi-safi?   identityref
          |  |     +--rw interfaces
          |  |        +--rw interface* [id]
          |  |           +--rw config
          |  |              +--rw id?   vt:name
          |  +--rw neighbors
          |     +--rw neighbor* [address]
          |        +--rw config
          |           +--rw address?            ip-address
          |           +--rw password?           string
          |           +--rw session-holdtime?   uint16
          +--rw static-routes
             +--rw static-route* [user-plane prefix]
                +--rw config
                   +--rw prefix?       ip-prefix
                   +--rw user-plane?   vt:name
                   +--rw next-hop?     ip-address
                   +--rw interface?    leafref
                   +--rw blackhole?    boolean
                   +--rw distance?     uint8
                   +--rw tag?          uint32
```

## Protocols and placement

`protocols/protocol` is keyed by an identifier (`BGP`, `OSPF`,
`OSPFV3`, `LDP`, `STATIC`) and a name. One instance of each protocol
runs per network instance. A protocol lists the user planes it runs on
under `user-planes`, each with its router id, so a pair of user planes
shares one protocol definition with their own ids. Changing a router
id recreates the process on that user plane.

Interfaces are the network instance's (see
[network instances](network-instances.md)). An interface carries its
user plane, so an OSPF interface entry applies on whichever listed
user plane holds that interface. A loopback with no user plane is on
every user plane.

## BGP

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `global/config/as` | 1..4294967295 | - | The local AS. Required. |
| `global/config/graceful-restart` | boolean | false | rfc4724 graceful restart. Off by default: with it on, the core keeps a dead member's routes for the restart time, so a dataplane crash holds traffic on a dead path. Off, a bgpd restart is a short withdrawal toward the backup member. |
| `user-planes/user-plane/config/router-id` | IPv4 address | mandatory | This user plane's router id. |
| `address-families/address-family/config/afi-safi` | `IPV4_UNICAST`, `IPV6_UNICAST`, `IPV4_VPN`, `IPV6_VPN`, `L2VPN_EVPN` | - | A family the process activates. |
| `redistribute` | `CONNECTED`, `STATIC`, `BGP`, `OSPF`, `OSPFV3`, `SUBSCRIBER` | - | Sources redistributed into the family. `SUBSCRIBER` is the sessions' own routes of a group with `subscriber-routes`, tagged by RADIUS (see [Subscriber routes](../resilience/groups.md#subscriber-routes)). |
| `redistribute-policy` | policy | - | Filters what is redistributed. |
| `route-distinguisher` | `AS:nn` or `IP:nn` | - | The RD of routes this family exports to VPN. Needed with an export target. |
| `import-route-target` | list | - | VPN routes carrying one of these are imported into this family, from the core's VPN peers and from other instances on the same user plane. |
| `export-route-target` | list | - | Attached to every route this family exports to VPN. Needs `route-distinguisher`. |

Peer groups and neighbors:

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `remote-as` | 1..4294967295 | - | The peer's AS. |
| `password` | string, 1..80 | - | TCP MD5 (rfc2385). |
| `bfd` | boolean | false | BFD on the session. Recommended on a core link. |
| `description` | string | - | Operator notes. |
| `neighbor/config/address` | IPv4 or IPv6 address | - | The peer. With `user-plane`, the key. |
| `neighbor/config/user-plane` | name | - | The user plane the session runs from; one the instance's BGP lists. |
| `neighbor/config/peer-group` | name | - | Peer group the neighbor inherits from. |
| `neighbor/config/update-source` | interface | - | The interface whose address sources the session. Unset, the stack picks. |
| `address-families/.../next-hop-self` | boolean | false | Advertise this user plane as next hop. |
| `address-families/.../send-community` | `STANDARD`, `EXTENDED`, `LARGE`, `ALL` | - | Community kinds sent. |
| `address-families/.../import-policy` | policy | - | Applied to routes received. |
| `address-families/.../export-policy` | policy | - | Applied to routes sent. |

A neighbor sharing an address across two user planes is two entries,
one per user plane: each member of a pair runs its own session.

## OSPF and OSPFv3

OSPF (rfc2328) and OSPFv3 (rfc5340) are infrastructure reachability:
loopbacks and core links. They are two protocols because the stack
runs them as two processes with their own router ids.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `log-adjacency-changes` | boolean | true | Log adjacency changes. |
| `reference-bandwidth` | Mbit/s, 1..4294967 | - | Reference bandwidth for interface costs. |
| `maximum-paths` | 1..64 | - | ECMP paths. |
| `distance` | 1..255 | - | Administrative distance. |
| `redistribute`, `redistribute-policy` | as BGP's | - | Redistribution into the process. |
| `default-information-originate` | boolean | false | Originate a default route. |
| `default-information-always` | boolean | false | Originate it even without one in the table. |
| `default-information-metric` | 0..16777214 | - | Its metric. |
| `default-information-metric-type` | 1..2 | - | Its metric type. |
| `default-metric` | 0..16777214 | - | Metric of redistributed routes (OSPF only). |
| `areas/area/config/id` | dotted area id | - | `0.0.0.0` is the backbone. |
| `area/config/authentication` | `NONE`, `SIMPLE`, `MESSAGE_DIGEST` | NONE | Area authentication (OSPF only). |
| `interfaces/interface/config/id` | interface | - | A network-instance interface in the area. |
| `passive` | boolean | false | Advertise without forming adjacencies. |
| `cost` | 1..65535 | - | Interface cost. |
| `network-type` | `BROADCAST`, `NON_BROADCAST`, `POINT_TO_MULTIPOINT`, `POINT_TO_POINT` | - | Network type. |
| `bfd` | boolean | false | BFD on the interface. |
| `hello-interval`, `dead-interval` | seconds | - | Timers. |
| `mtu-ignore` | boolean | false | Ignore MTU mismatch in DBD. |
| `priority` | uint8 | - | DR priority. |
| `authentication-mode` | `NULL`, `SIMPLE`, `MESSAGE_DIGEST` | - | Interface authentication (OSPF). |
| `authentication-key` | OSPF 1..16, OSPFv3 1..255 | - | The key. |
| `authentication-key-id` | OSPF 1..255, OSPFv3 1..65535 | - | The key id. On OSPFv3, key and id go together. |
| `authentication-hash` | `MD5`, `HMAC_SHA_1`, `HMAC_SHA_256`, `HMAC_SHA_384`, `HMAC_SHA_512` | HMAC_SHA_256 | OSPFv3 authentication trailer hash. |

## LDP

LDP (rfc5036) distributes the transport labels for the MPLS core. It
runs in the default instance only, on uplinks with `mpls-enabled`
set, on user planes that advertise MPLS.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `ordered-control` | boolean | false | Ordered label distribution; off is independent control. |
| `dual-stack-prefer-ipv4` | boolean | false | Prefer the IPv4 transport toward a dual-stack neighbor. |
| `hello-holdtime`, `hello-interval` | seconds | - | Hello timers; unset, FRR's 15 and 5. |
| `user-planes/user-plane/config/router-id` | IPv4 address | mandatory | The LSR id. |
| `ipv4-transport-interface`, `ipv6-transport-interface` | interface | - | The loopback or uplink whose address is the transport address. |
| `address-families/address-family` | `IPV4_UNICAST`, `IPV6_UNICAST` | - | Families LDP runs, each with its interfaces. |
| `address-family/interfaces/interface/config/id` | interface | - | An uplink with `mpls-enabled`. |
| `neighbors/neighbor/config/address` | IP address | - | A neighbor's LSR id or transport address. |
| `password` | string, 1..80 | - | TCP MD5. |
| `session-holdtime` | seconds, 15..65535 | - | Session hold time; unset, the stack's. |

## Static routes

A static route is keyed by user plane and prefix: each member of a
pair holds its own.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `prefix` | IPv4 or IPv6 prefix | - | The destination. |
| `user-plane` | name | - | The user plane that holds the route. |
| `next-hop` | IP address | - | Next hop. |
| `interface` | interface | - | Outgoing interface of the instance. |
| `blackhole` | boolean | false | Drop traffic to the prefix. |
| `distance` | 1..255 | - | Administrative distance. |
| `tag` | uint32 | - | Route tag. |

Exactly one of `next-hop`, `interface` and `blackhole` is set.

## MPLS L3VPN

A user plane is a provider edge when:

- its core uplinks carry `mpls-enabled` (see
  [network instances](network-instances.md)) and LDP runs on them;
- the default instance's BGP peers activate `IPV4_VPN` and
  `IPV6_VPN`; and
- a VRF's BGP family sets `route-distinguisher` and
  `export-route-target` to export, and `import-route-target` to
  import.

Subscriber pools in the VRF (a pool with `network-instance` set) are
exported as labelled VPN routes from the active member with the
pool's policy. A neighbor activating `IPV6_VPN` needs an IPv6 address
on its `update-source`: the VPN-IPv6 next hop is that address over
the IPv6 LSP (rfc4659 3.2.1.1), which OSPFv3 and LDP's IPv6 family
carry. The [L3VPN guide](../guides/l3vpn.md) builds a dual-stack VRF
on a pair.

## VRF route leaking

Instances on one user plane leak routes to each other through the VPN
RIB with the same three leaves, by exporting and importing matching
route targets (rfc4364 4.3.1, 4.3.6). There is no separate leaking
configuration:

- Two VRFs reach each other: each imports the other's export target.
- The default instance reaches a VRF: the default instance's family
  imports the VRF's export target. No route distinguisher is needed
  for an import alone.
- A VRF reaches the default instance: the default instance's family
  sets `route-distinguisher` and `export-route-target`, and the VRF
  imports that target. What the default instance's BGP holds for the
  family is leaked, a member's own default route included when the
  family's `redistribute` brings it in.

With a route reflector, a target the default instance imports also
brings in the other member's export. Deny routes whose source is the
default instance on the core peers' unicast export policy, with
`match-source-network-instance` (see
[routing policy](routing-policy.md)), so the core holds each pool
from the active member alone. Lab suite 31-vrf-leaking proves the
shapes.

## EVPN

`L2VPN_EVPN` is the default instance's family only, activated on its
peers. It announces the VNI of every VXLAN terminator learned by EVPN
on the user plane and learns their remote VTEPs. It takes no route
distinguisher or targets of its own: those are per VNI on the
terminator (see [VXLAN and EVPN](vxlan-evpn.md)).

## Example

One user plane as a provider edge: OSPF and OSPFv3 on the core link,
LDP over it, iBGP to a route reflector with the unicast and VPN
families, a default route and a blackhole as static routes, and a VRF
`business` exported to the VPN.

```json
{
  "user-planes": {"user-plane": [
    {"config": {"name": "up-1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}}
  ]},
  "network-instances": {"network-instance": [
    {"config": {"name": "default", "type": "DEFAULT_INSTANCE"},
     "interfaces": {"interface": [
       {"config": {"id": "lo-1", "user-plane": "up-1", "type": "LOOPBACK", "ipv4-address": ["10.254.0.1/32"], "ipv6-address": ["2001:db8:fe::1/128"]}},
       {"config": {"id": "core-1", "user-plane": "up-1", "type": "UPLINK", "port": "core0", "ipv4-address": ["10.100.1.1/24"], "ipv6-address": ["2001:db8:ffff:1::1/64"], "mpls-enabled": true}}
     ]},
     "protocols": {"protocol": [
       {"config": {"identifier": "BGP", "name": "bgp"}, "bgp": {
         "global": {"config": {"as": 65000}},
         "user-planes": {"user-plane": [{"config": {"user-plane": "up-1", "router-id": "10.254.0.1"}}]},
         "address-families": {"address-family": [
           {"config": {"afi-safi": "IPV4_UNICAST"}},
           {"config": {"afi-safi": "IPV6_UNICAST"}},
           {"config": {"afi-safi": "IPV4_VPN"}},
           {"config": {"afi-safi": "IPV6_VPN"}}
         ]},
         "peer-groups": {"peer-group": [
           {"config": {"name": "core-rr", "remote-as": 65000, "password": "ibgp-md5", "bfd": true},
            "address-families": {"address-family": [
              {"config": {"afi-safi": "IPV4_UNICAST", "next-hop-self": true}},
              {"config": {"afi-safi": "IPV6_UNICAST", "next-hop-self": true}},
              {"config": {"afi-safi": "IPV4_VPN"}},
              {"config": {"afi-safi": "IPV6_VPN"}}
            ]}}
         ]},
         "neighbors": {"neighbor": [
           {"config": {"address": "10.254.0.100", "user-plane": "up-1", "peer-group": "core-rr", "update-source": "lo-1", "description": "route reflector"}}
         ]}}},
       {"config": {"identifier": "OSPF", "name": "ospf"}, "ospf": {
         "global": {"config": {"reference-bandwidth": 100000}},
         "user-planes": {"user-plane": [{"config": {"user-plane": "up-1", "router-id": "10.254.0.1"}}]},
         "areas": {"area": [{"config": {"id": "0.0.0.0", "authentication": "MESSAGE_DIGEST"}, "interfaces": {"interface": [
           {"config": {"id": "lo-1", "passive": true}},
           {"config": {"id": "core-1", "network-type": "POINT_TO_POINT", "bfd": true, "authentication-key": "ospf-md5", "authentication-key-id": 1}}
         ]}}]}}},
       {"config": {"identifier": "OSPFV3", "name": "ospfv3"}, "ospfv3": {
         "user-planes": {"user-plane": [{"config": {"user-plane": "up-1", "router-id": "10.254.0.1"}}]},
         "areas": {"area": [{"config": {"id": "0.0.0.0"}, "interfaces": {"interface": [
           {"config": {"id": "lo-1", "passive": true}},
           {"config": {"id": "core-1", "network-type": "POINT_TO_POINT", "authentication-key-id": 1, "authentication-key": "ospfv3-trailer"}}
         ]}}]}}},
       {"config": {"identifier": "LDP", "name": "ldp"}, "ldp": {
         "global": {"config": {"dual-stack-prefer-ipv4": true}},
         "user-planes": {"user-plane": [{"config": {"user-plane": "up-1", "router-id": "10.254.0.1", "ipv4-transport-interface": "lo-1", "ipv6-transport-interface": "lo-1"}}]},
         "address-families": {"address-family": [
           {"config": {"afi-safi": "IPV4_UNICAST"}, "interfaces": {"interface": [{"config": {"id": "core-1"}}]}},
           {"config": {"afi-safi": "IPV6_UNICAST"}, "interfaces": {"interface": [{"config": {"id": "core-1"}}]}}
         ]}}},
       {"config": {"identifier": "STATIC", "name": "static"}, "static-routes": {"static-route": [
         {"config": {"prefix": "0.0.0.0/0", "user-plane": "up-1", "next-hop": "10.100.1.254", "distance": 250}},
         {"config": {"prefix": "198.51.100.0/24", "user-plane": "up-1", "blackhole": true}}
       ]}}
     ]}},
    {"config": {"name": "business", "type": "L3VRF"},
     "interfaces": {"interface": [
       {"config": {"id": "lo-business", "type": "LOOPBACK", "ipv4-address": ["192.168.123.1/24"]}}
     ]},
     "protocols": {"protocol": [
       {"config": {"identifier": "BGP", "name": "bgp"}, "bgp": {
         "global": {"config": {"as": 65000}},
         "user-planes": {"user-plane": [{"config": {"user-plane": "up-1", "router-id": "10.254.0.1"}}]},
         "address-families": {"address-family": [
           {"config": {"afi-safi": "IPV4_UNICAST", "redistribute": ["CONNECTED"], "route-distinguisher": "65000:100", "import-route-target": ["65000:100"], "export-route-target": ["65000:100"]}}
         ]}}}
     ]}}
  ]}
}
```

```
osvbng configure
osvbng set / "$(cat routing.json)"
osvbng commit -m "core routing and l3vpn"
```

## State

The configuration's applied state is under
`/network-instances/network-instance[name=<ni>]/protocols`. What the
routing stack of one user plane holds is read on demand through the
`osvbng-show` origin, passed through as FRR's JSON:

```
osvbng show 'osvbng-show:/bgp-summary[user-plane=up-1]'
osvbng show 'osvbng-show:/bgp-neighbors[user-plane=up-1]'
osvbng show 'osvbng-show:/ospf-neighbors[user-plane=up-1]'
osvbng show 'osvbng-show:/ospfv3-neighbors[user-plane=up-1]'
osvbng show 'osvbng-show:/ldp-neighbors[user-plane=up-1]'
osvbng show 'osvbng-show:/bgp-summary[user-plane=up-1][network-instance=business]'
```

`osvbng show user-planes` shows whether each user plane has applied
the latest configuration. A user plane that does not advertise a
protocol the configuration places on it is refused by name, and its
routing component does not converge (`osvbng show components`).

## What is refused

At commit:

- More than one instance of a protocol in a network instance.
- BGP with no `as`, or running on no user plane; a protocol naming an
  unknown user plane.
- A neighbor on a user plane its BGP does not list, naming an
  unknown peer group, or with an `update-source` that is not an
  interface of the instance on that user plane.
- A neighbor activating `IPV6_VPN` whose `update-source` has no IPv6
  address.
- An OSPF or OSPFv3 interface that is not an interface of the
  instance; an OSPFv3 key without its key id or the reverse.
- LDP outside the default instance, on no user plane, with an
  interface that is not an `mpls-enabled` uplink of a listed user
  plane, a transport interface of another user plane or without an
  address of its family, or a family other than the two unicast ones.
- An `export-route-target` without the family's
  `route-distinguisher`.
- The VPN families outside the default instance's peers.
- `L2VPN_EVPN` outside the default instance, or with a route
  distinguisher, route targets or redistribution.
- A static route with not exactly one of `next-hop`, `interface` and
  `blackhole`, an unknown user plane, or an interface outside the
  instance.
- A policy name that does not exist.

The lab suites that prove this: 12-routing, 13-routing-policy,
25-l3vpn, 31-vrf-leaking, 52-evpn-access.
