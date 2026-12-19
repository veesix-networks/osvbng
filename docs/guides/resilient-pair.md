# A resilient pair

Two user planes in one resilience group, serving IPoE and PPPoE
subscribers on the same access network. Both hold every session; one
forwards, and a switchover, planned or on a failure, moves forwarding
to the other without a session dropping. The core learns the pools
from both, preferring the active one.

```
                       core router (10.254.0.100, AS 65000)
                        |                          |
               10.100.1.0/24                10.100.2.0/24
                  core0 |                          | core0
              +---------+---------+      +---------+---------+
              |  up-1 (active)    |      |  up-2 (backup)    |
              |  lo 10.254.0.1    |      |  lo 10.254.0.2    |
              +---------+---------+      +---------+---------+
                access0 |                          | access0
                        +------- access switch ----+
                                     |
                 IPoE on VLAN 200, PPPoE on 100.7 (QinQ)
                     gateway 10.1.1.1, 2001:db8:1::1
                     virtual MAC 02:00:5e:00:01:01
```

One CP serves both user planes. Where it runs is a deployment choice:
a [pair of boxes](../deploy/pair.md), each with its own CP and the
other following, or [Kubernetes](../deploy/kubernetes.md) with a UP
release per node. The configuration is the same.

## The configuration

```json
{
  "user-planes": {"user-plane": [
    {"config": {"name": "up-1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}},
    {"config": {"name": "up-2"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}}
  ]},
  "network-instances": {"network-instance": [
    {"config": {"name": "default", "type": "DEFAULT_INSTANCE"},
     "interfaces": {"interface": [
      {"config": {"id": "lo-subs", "type": "LOOPBACK", "ipv4-address": ["10.1.1.1/24"], "ipv6-address": ["2001:db8:1::1/64"]}},
      {"config": {"id": "lo-up1", "user-plane": "up-1", "type": "LOOPBACK", "ipv4-address": ["10.254.0.1/32"], "ipv6-address": ["2001:db8:fe::1/128"]}},
      {"config": {"id": "lo-up2", "user-plane": "up-2", "type": "LOOPBACK", "ipv4-address": ["10.254.0.2/32"], "ipv6-address": ["2001:db8:fe::2/128"]}},
      {"config": {"id": "core-up1", "user-plane": "up-1", "type": "UPLINK", "port": "core0", "ipv4-address": ["10.100.1.1/24"], "ipv6-address": ["2001:db8:ffff:1::1/64"]}},
      {"config": {"id": "core-up2", "user-plane": "up-2", "type": "UPLINK", "port": "core0", "ipv4-address": ["10.100.2.1/24"], "ipv6-address": ["2001:db8:ffff:2::1/64"]}}
     ]},
     "protocols": {"protocol": [
      {"config": {"identifier": "BGP", "name": "bgp"}, "bgp": {
        "global": {"config": {"as": 65000}},
        "user-planes": {"user-plane": [
          {"config": {"user-plane": "up-1", "router-id": "10.254.0.1"}},
          {"config": {"user-plane": "up-2", "router-id": "10.254.0.2"}}
        ]},
        "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST"}}, {"config": {"afi-safi": "IPV6_UNICAST"}}]},
        "peer-groups": {"peer-group": [
          {"config": {"name": "core", "remote-as": 65000, "description": "the core router's loopback"},
           "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST"}}, {"config": {"afi-safi": "IPV6_UNICAST"}}]}}
        ]},
        "neighbors": {"neighbor": [
          {"config": {"address": "10.254.0.100", "user-plane": "up-1", "peer-group": "core", "update-source": "lo-up1"},
           "address-families": {"address-family": [{"config": {"afi-safi": "IPV6_UNICAST", "export-policy": "nh6-up1"}}]}},
          {"config": {"address": "10.254.0.100", "user-plane": "up-2", "peer-group": "core", "update-source": "lo-up2"},
           "address-families": {"address-family": [{"config": {"afi-safi": "IPV6_UNICAST", "export-policy": "nh6-up2"}}]}}
        ]}}},
      {"config": {"identifier": "OSPF", "name": "ospf"}, "ospf": {
        "user-planes": {"user-plane": [
          {"config": {"user-plane": "up-1", "router-id": "10.254.0.1"}},
          {"config": {"user-plane": "up-2", "router-id": "10.254.0.2"}}
        ]},
        "areas": {"area": [{"config": {"id": "0.0.0.0"}, "interfaces": {"interface": [
          {"config": {"id": "lo-up1", "passive": true}},
          {"config": {"id": "lo-up2", "passive": true}},
          {"config": {"id": "core-up1", "network-type": "POINT_TO_POINT"}},
          {"config": {"id": "core-up2", "network-type": "POINT_TO_POINT"}}
        ]}}]}}}
     ]}}
  ]},
  "routing-policy": {
    "policy-definitions": {"policy-definition": [
      {"config": {"name": "pref-high"}, "statements": {"statement": [{"config": {"sequence": 10, "set-local-preference": 200}}]}},
      {"config": {"name": "pref-low"}, "statements": {"statement": [{"config": {"sequence": 10, "set-local-preference": 50}}]}},
      {"config": {"name": "nh6-up1"}, "statements": {"statement": [{"config": {"sequence": 10, "set-next-hop": "2001:db8:fe::1"}}]}},
      {"config": {"name": "nh6-up2"}, "statements": {"statement": [{"config": {"sequence": 10, "set-next-hop": "2001:db8:fe::2"}}]}}
    ]}
  },
  "subscriber-management": {
    "service-profiles": {"service-profile": [
      {"config": {"name": "basic", "stats-interval": 10}}
    ]},
    "ipv4-pools": {"ipv4-pool": [
      {"config": {"name": "homes", "prefix": "10.1.1.0/24", "range-start": "10.1.1.10", "range-end": "10.1.1.250", "dns-server": ["9.9.9.9"],
        "resilience-group": "srg-1", "active-policy": "pref-high", "backup-policy": "pref-low"}}
    ]},
    "ipv6-pools": {"ipv6-pool": [
      {"config": {"name": "homes6", "prefix": "2001:db8:2::/64", "resilience-group": "srg-1", "active-policy": "pref-high", "backup-policy": "pref-low"}}
    ]},
    "pd-pools": {"pd-pool": [
      {"config": {"name": "homes-slaac", "prefix": "2001:db8:3::/48", "delegated-length": 64, "resilience-group": "srg-1", "active-policy": "pref-high", "backup-policy": "pref-low"}},
      {"config": {"name": "homes-pd", "prefix": "2001:db8:200::/40", "delegated-length": 56, "resilience-group": "srg-1", "active-policy": "pref-high", "backup-policy": "pref-low"}}
    ]},
    "aaa": {
      "policies": {"policy": [
        {"config": {"name": "by-mac", "authentication-provider": "ACCEPT_ALL", "username-format": "$mac-address$"}},
        {"config": {"name": "local-ppp", "authentication-provider": "LOCAL", "username-format": "$peer-id$"}}
      ]},
      "users": {"user": [
        {"config": {"username": "user1", "enabled": true, "password": "change-me"}}
      ]}
    },
    "subscriber-profiles": {"subscriber-profile": [
      {"config": {"name": "homes-ipoe", "aaa-policy": "by-mac", "service-profile": "basic", "ipv4-pool": ["homes"], "ipv6-pool": ["homes6"], "pd-pool": ["homes-pd"]}},
      {"config": {"name": "homes-ppp", "aaa-policy": "local-ppp", "service-profile": "basic", "ipv4-pool": ["homes"], "slaac-pool": ["homes-slaac"], "pd-pool": ["homes-pd"]}}
    ]},
    "ipoe": {"profiles": {"profile": [
      {"config": {"name": "dhcp-std", "mode": "SERVER"},
       "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET", "lease-time": 3600}},
       "ipv6": {"config": {"enabled": true, "server-duid": "bng-pair", "dns-server": ["2001:db8::53"]}}}
    ]}},
    "pppoe": {"profiles": {"profile": [
      {"config": {"name": "ppp-std", "ac-name": "bng-pair", "echo-interval": 10, "echo-misses": 3},
       "ipv6": {"config": {"enabled": true, "server-duid": "bng-pair", "dns-server": ["2001:db8::53"]}}}
    ]}}
  },
  "access": {
    "circuits": {"circuit": [
      {"config": {"id": "ac-ipoe", "punt-protocol": ["DHCPV4", "DHCPV6"], "unnumbered-interface": "lo-subs", "subscriber-profile": "homes-ipoe", "ipoe-profile": "dhcp-std"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 200}}]}}},
      {"config": {"id": "ac-pppoe", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "lo-subs", "subscriber-profile": "homes-ppp", "pppoe-profile": "ppp-std"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"},
                    "tags": {"tag": [{"config": {"position": 1, "vid": 100, "tpid": "DOT1Q"}}, {"config": {"position": 2, "vid": 7}}]}}}
    ]},
    "resilience-groups": {"resilience-group": [
      {"config": {"name": "srg-1", "virtual-mac": "02:00:5e:00:01:01", "gateway-ipv4-address": ["10.1.1.1"], "gateway-ipv6-address": ["2001:db8:1::1"],
                  "active-member": "up-1", "advertise-when-backup": true},
       "members": {"member": [
         {"config": {"user-plane": "up-1", "logical-port": ["access0"]}},
         {"config": {"user-plane": "up-2", "logical-port": ["access0"]}}
       ]}}
    ]}
  }
}
```

Commit it before the user planes first start:

```
osvbng configure
osvbng set / "$(cat config.json)"
osvbng commit -m "resilient pair"
```

## The parts

### Two user planes, the same roles

Both user planes name their ports `access0` and `core0`. The roles are
what the group and the circuits refer to, so each UP's own devices
behind them can differ.

### The shared gateway and each UP's own addresses

`lo-subs` has no `user-plane`, so it is placed on both members: it
holds the subscribers' gateway, `10.1.1.1/24` and `2001:db8:1::1/64`,
and both circuits borrow it (`unnumbered-interface`). The group's
`gateway-ipv6-address` must be an address of such a loopback.

`lo-up1`, `lo-up2`, `core-up1` and `core-up2` belong to one UP each:
the router id and BGP source of each member, and its uplink toward
the core.

### Routing toward the core

OSPF carries the loopbacks over the uplinks; each UP has its own iBGP
session to the core router's loopback, `10.254.0.100`, sourced from
its own loopback. The IPv6 routes ride the IPv4 session, so each
neighbor's `nh6-up*` export policy sets the IPv6 next hop to that UP's
IPv6 loopback.

### The pools and their policies

Every pool is bound to `srg-1` with `resilience-group`, so the group's
state decides how it is advertised: the active member advertises it
with `active-policy` (`pref-high`, local preference 200). Because the
group sets `advertise-when-backup`, the backup advertises it too, with
`backup-policy` (`pref-low`, local preference 50). The core holds both
paths and uses the active member's; after a switchover the preferences
swap.

`homes-pd` gives delegated prefixes to both protocols. `homes-slaac`
gives each PPPoE subscriber a /64 for SLAAC on its link; the IPoE
subscribers here take IA_NA addresses from `homes6`, and would be
given a /64 each too if their profile named a `slaac-pool`.

The pools are advertised whole, from the active member. A subscriber
with an address or a routed block outside them, or two groups sharing
a pool active on different members, needs each session's own routes
advertised instead: see
[Subscriber routes](../resilience/groups.md#subscriber-routes).

### Subscribers

IPoE subscribers on VLAN 200 are accepted by MAC address
(`ACCEPT_ALL`) and served by the DHCPv4 and DHCPv6 server profile
`dhcp-std`. PPPoE subscribers on S-VLAN 100, C-VLAN 7 authenticate
against the local user list (`$peer-id$`, the PPP username). For RADIUS
instead, see [AAA](../config/aaa.md); tests/20 runs this group with
RADIUS.

### The group

`srg-1` has both UPs as members, each with `access0`. `up-1` is
requested active. The circuits on `access0` are in the group because
their port is, so every IPoE and PPPoE session on them is installed on
both members. `promote-on-port-down`, `promote-on-member-loss` and
`promote-on-isolation` are left at their default, true: the CP moves
the group to `up-2` by itself when `up-1` loses its access port, its
association, or its core. See [Resilience groups](../resilience/groups.md)
for every setting.

## Check it

Both members present and the group placed:

```
$ osvbng show srg
resilience-group  user-plane  requested-state  operational-state  condition  detail
srg-1             up-1        ACTIVE           -                  -          -
srg-1             up-2        BACKUP           -                  -          -
```

This is the CP before the user planes connect. Once they have, the
members report `operational-state` ACTIVE and BACKUP with `condition`
UP, and `osvbng show user-planes` lists both as associated.

The pools bound to the group:

```
$ osvbng show pools
ipv4-pool
name   prefix       network-instance  resilience-group  allocated  free
homes  10.1.1.0/24  -                 srg-1             0          241
...
```

With subscribers online, `osvbng show subscribers` lists each session
once, with `resilience-group` srg-1 and `forwarding-member` up-1.
Each member's own view of the group and of its BGP sessions:

```
osvbng show 'osvbng-show:/srg[user-plane=up-2]'
osvbng show 'osvbng-show:/bgp-summary[user-plane=up-1]'
```

## Switch over

A planned switchover is a change of `active-member`:

```
$ osvbng configure
candidate opened at generation 1
$ osvbng set '/access/resilience-groups/resilience-group[name=srg-1]/config/active-member' up-2
set /access/resilience-groups/resilience-group[name=srg-1]/config/active-member
$ osvbng diff
update /access/resilience-groups/resilience-group[name=srg-1]/config/active-member = up-2 (was up-1)
$ osvbng commit -m "switch srg-1 to up-2"
committed generation 2
```

The CP requests `up-2` active, waits for it to report so, then
requests `up-1` backup; `up-2` announces the gateways from the virtual
MAC and the core's preference moves with the pools' policies. Every
session's `forwarding-member` becomes `up-2`. `up-1` can now be
upgraded or restarted without touching a subscriber; set
`active-member` back to `up-1` to return.

## Proven by

[tests/78-guide-resilient-pair](https://github.com/veesix-networks/osvbng/tree/main/tests/78-guide-resilient-pair)
follows this page: it commits the configuration above as printed, with
the commands above, reads "Check it" through the commands it names
with an IPoE and a PPPoE subscriber online, and switches over and back
as "Switch over" types it, with no session renegotiating.

[tests/20-restart-survival](https://github.com/veesix-networks/osvbng/tree/main/tests/20-restart-survival)
runs this group, with RADIUS, BGP and OSPF to an FRR core, through a CP
restart, agent and VPP kills on either member, wiped mirrors and the
active member stopped dead, with an IPoE and a PPPoE subscriber that
never flap.
[tests/03-srg-switchover](https://github.com/veesix-networks/osvbng/tree/main/tests/03-srg-switchover)
and
[tests/10-pppoe-switchover](https://github.com/veesix-networks/osvbng/tree/main/tests/10-pppoe-switchover)
prove the switchover both ways for IPoE and for PPPoE.
