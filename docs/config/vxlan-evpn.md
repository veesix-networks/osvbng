# VXLAN and EVPN

A VXLAN terminator lands subscriber circuits that an access network
hands over inside a VXLAN tunnel (rfc7348). It is a parent, like a
port: a circuit whose handover parent is the terminator is an ordinary
circuit with its own tag stack, carrying IPoE, PPPoE, a LAC or an L2
wholesale line. The terminator's remote VTEP is either configured or
learnt from the fabric's EVPN type-3 (IMET) routes. Terminators are
in the `osvbng-access` module; the EVPN address family is in
`osvbng-routing`.

The local VTEP is one of a resilience group's local addresses, and
every member of the group holds the tunnel. The active member's route
to that address draws the traffic, so a switchover moves one route
and the circuits and sessions inside stay.

## The tree

Trimmed of `ro` state and of the `state` containers; module prefixes
dropped, and a leafref is written as `leafref` without its target.

```
module: osvbng-access
  +--rw access
     +--rw vxlan-terminators
     |  +--rw vxlan-terminator* [name]
     |     +--rw config
     |        +--rw name?                       vt:name
     |        +--rw vni                         uint32
     |        +--rw resilience-group            leafref
     |        +--rw local-address               union
     |        +--rw remote-address?             union
     |        +--rw evpn?                       boolean
     |        +--rw evpn-route-distinguisher?   vt:route-distinguisher
     |        +--rw evpn-import-route-target*   vt:route-distinguisher
     |        +--rw evpn-export-route-target*   vt:route-distinguisher
     |        +--rw udp-port?                   uint16
     |        +--rw mtu?                        uint16
     +--rw circuits
        +--rw circuit* [id]
           +--rw handover
              +--rw config
                 +--rw parent-type          identityref
                 +--rw vxlan-terminator?    leafref
```

## Settings

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `name` | name, 1..39 | - | The terminator's name. Circuits and the group's `logical-port` lists name it. It shares one namespace with the ports. |
| `vni` | 1..16777215 | mandatory | The VNI sent and matched. One VNI per local address and UDP port. |
| `resilience-group` | resilience group | mandatory | The group whose members hold the tunnel. Each member lists the terminator as a `logical-port`. |
| `local-address` | IPv4 or IPv6 address | mandatory | The local VTEP: one of the group's local addresses. Its network instance is the underlay. |
| `remote-address` | IPv4 or IPv6 address | - | A static remote VTEP, of the local address's family. Exactly one of `remote-address` and `evpn` is set. Changed in place, with the circuits and sessions kept. |
| `evpn` | boolean | false | Learn the remote VTEP from the fabric's IMET route for the VNI, and announce the VNI from every member (ingress replication, the VLAN-based service of rfc8365). |
| `evpn-route-distinguisher` | `AS:nn` or `IP:nn` | - | The VNI's RD. Unique among the VNIs of every member. Omitted, generated from the router id. |
| `evpn-import-route-target` | list | - | Targets an IMET route must carry to name this VNI's remote. Omitted, derived from the AS and the VNI (rfc8365 5.1.2.1), which a fabric with another AS or derivation does not match. |
| `evpn-export-route-target` | list | - | Targets on this VNI's IMET route. Omitted, derived the same way. |
| `udp-port` | 1..65535 | 4789 | Destination UDP port. |
| `mtu` | 576..9000 | 1500 | The IP MTU of every circuit inside. The user plane adds the tags and the VXLAN header; a VTEP never fragments, so the underlay must carry the result. Changed live. |

A circuit inside sets `handover/config/parent-type` to
`VXLAN_TERMINATOR` and `vxlan-terminator` to the terminator's name,
and no `port`. Its tags are matched on the decapsulated frames; a
circuit with no tags is the tunnel's untagged frames.

## EVPN

With `evpn`, the underlay is the default network instance: the
terminator's local address must be a local address in it, and the
default instance's BGP lists the `L2VPN_EVPN` family and activates it
on its peers (see [routing](routing.md#evpn)). Every member announces
an IMET route for the VNI from the group's VTEP address and learns
the remote from the fabric's.

A VNI has one remote. When the fabric names none, or more than one,
the tunnel forwards to none; the circuits and sessions inside stay,
and the member's state says why. A change of remote is made in place.
With BGP `graceful-restart` on, a bgpd restart keeps the last remote
for the restart time.

## Example

One user plane with two terminators in one resilience group: `vx-olt1`
to a static remote with an IPoE circuit on VLAN 100 inside it, and
`vx-fabric` learnt by EVPN with an untagged IPoE circuit. The group's
local address is the VTEP and BGP carries `L2VPN_EVPN` to the
fabric's route reflector.

```json
{
  "user-planes": {"user-plane": [
    {"config": {"name": "up-1"}, "ports": {"port": [{"config": {"name": "core0", "mtu": 9000}}]}}
  ]},
  "network-instances": {"network-instance": [
    {"config": {"name": "default", "type": "DEFAULT_INSTANCE"},
     "interfaces": {"interface": [
       {"config": {"id": "lo-subs", "type": "LOOPBACK", "ipv4-address": ["100.64.0.1/22"]}},
       {"config": {"id": "lo-1", "user-plane": "up-1", "type": "LOOPBACK", "ipv4-address": ["10.254.0.1/32"]}},
       {"config": {"id": "core-1", "user-plane": "up-1", "type": "UPLINK", "port": "core0", "ipv4-address": ["10.100.1.1/24"], "mtu": 9000}}
     ]},
     "protocols": {"protocol": [
       {"config": {"identifier": "BGP", "name": "bgp"}, "bgp": {
         "global": {"config": {"as": 65000}},
         "user-planes": {"user-plane": [{"config": {"user-plane": "up-1", "router-id": "10.254.0.1"}}]},
         "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST"}}, {"config": {"afi-safi": "L2VPN_EVPN"}}]},
         "peer-groups": {"peer-group": [
           {"config": {"name": "fabric-rr", "remote-as": 65000},
            "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST"}}, {"config": {"afi-safi": "L2VPN_EVPN"}}]}}
         ]},
         "neighbors": {"neighbor": [
           {"config": {"address": "10.254.0.100", "user-plane": "up-1", "peer-group": "fabric-rr", "update-source": "lo-1"}}
         ]}}},
       {"config": {"identifier": "OSPF", "name": "ospf"}, "ospf": {
         "user-planes": {"user-plane": [{"config": {"user-plane": "up-1", "router-id": "10.254.0.1"}}]},
         "areas": {"area": [{"config": {"id": "0.0.0.0"}, "interfaces": {"interface": [
           {"config": {"id": "lo-1", "passive": true}},
           {"config": {"id": "core-1", "network-type": "POINT_TO_POINT"}}
         ]}}]}}}
     ]}}
  ]},
  "subscriber-management": {
    "service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
    "ipv4-pools": {"ipv4-pool": [
      {"config": {"name": "homes", "prefix": "100.64.0.0/22", "range-start": "100.64.0.10", "range-end": "100.64.3.250", "dns-server": ["9.9.9.9"], "resilience-group": "srg-1"}}
    ]},
    "aaa": {"policies": {"policy": [
      {"config": {"name": "mac", "authentication-provider": "ACCEPT_ALL", "username-format": "$mac-address$"}}
    ]}},
    "subscriber-profiles": {"subscriber-profile": [
      {"config": {"name": "homes", "aaa-policy": "mac", "service-profile": "basic", "ipv4-pool": ["homes"]}}
    ]},
    "ipoe": {"profiles": {"profile": [
      {"config": {"name": "dhcp-std", "mode": "SERVER"}, "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET", "lease-time": 3600}}}
    ]}}
  },
  "access": {
    "vxlan-terminators": {"vxlan-terminator": [
      {"config": {"name": "vx-olt1", "vni": 10101, "resilience-group": "srg-1", "local-address": "10.254.1.1", "remote-address": "10.100.3.2", "mtu": 1500}},
      {"config": {"name": "vx-fabric", "vni": 10201, "resilience-group": "srg-1", "local-address": "10.254.1.1", "evpn": true,
                  "evpn-route-distinguisher": "10.254.1.1:201", "evpn-import-route-target": ["65000:201"], "evpn-export-route-target": ["65000:201"]}}
    ]},
    "circuits": {"circuit": [
      {"config": {"id": "olt1-v100", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "lo-subs", "subscriber-profile": "homes", "ipoe-profile": "dhcp-std"},
       "handover": {"config": {"parent-type": "VXLAN_TERMINATOR", "vxlan-terminator": "vx-olt1"},
                    "tags": {"tag": [{"config": {"position": 1, "vid": 100, "tpid": "DOT1Q"}}]}}},
      {"config": {"id": "fabric-untagged", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "lo-subs", "subscriber-profile": "homes", "ipoe-profile": "dhcp-std"},
       "handover": {"config": {"parent-type": "VXLAN_TERMINATOR", "vxlan-terminator": "vx-fabric"}}}
    ]},
    "resilience-groups": {"resilience-group": [
      {"config": {"name": "srg-1", "virtual-mac": "02:00:5e:00:01:01", "gateway-ipv4-address": ["100.64.0.1"], "active-member": "up-1"},
       "local-addresses": {"local-address": [{"config": {"network-instance": "default", "address": "10.254.1.1"}}]},
       "members": {"member": [{"config": {"user-plane": "up-1", "logical-port": ["vx-olt1", "vx-fabric"]}}]}}
    ]}
  }
}
```

```
osvbng configure
osvbng set / "$(cat vxlan-evpn.json)"
osvbng commit -m "vxlan terminators"
```

The guides build each on a pair of user planes with a switchover:
[VXLAN access](../guides/vxlan-access.md) and
[EVPN access](../guides/evpn-access.md).

## State

| Command | What it shows |
| --- | --- |
| `osvbng show /access/vxlan-terminators` | Each terminator and, per member, the remote in use, the remotes learnt by EVPN, and a `detail` saying why a tunnel forwards to none. |
| `osvbng show srg` | The group's state on each member. |
| `osvbng show 'osvbng-show:/bgp-summary[user-plane=up-1]'` | The BGP sessions, the EVPN family among them. |

## What is refused

At commit:

- Both `remote-address` and `evpn`, or neither; the EVPN RD or route
  targets without `evpn`.
- A `local-address` that is not a local address of the terminator's
  resilience group, or is one in more than one network instance; with
  `evpn`, one outside the default instance.
- A remote that is not a unicast address, of another family than the
  local address, or equal to it.
- Two terminators with the same local address, VNI and UDP port; two
  with the same remote, VNI, UDP port and instance; a VNI learnt by
  EVPN twice on one user plane, or an RD used twice on one user
  plane; on IPv6, a static and an EVPN terminator with one VNI, UDP
  port and instance on a common member.
- A terminator name that is also a port name of a user plane.
- A member of the group that does not list the terminator as a
  `logical-port`, or that lists a terminator of another group; a group
  that tracks its logical ports.
- A circuit with parent `VXLAN_TERMINATOR` and no terminator, or with
  a port; a terminator on a circuit of another parent type.

A member user plane that does not advertise VXLAN (or EVPN, for
`evpn`) is placed neither the terminator nor its circuits.

## Limitations

- An IPv6 underlay for EVPN is built and unit tested, not proven on
  the lab rig.
- One remote VTEP per VNI.

The lab suites that prove this: 51-vxlan-access, 52-evpn-access,
54-l2gw-vxlan.
