# VRF-lite

One user plane carries two kinds of IPoE subscriber on one access port:
residential subscribers in the default table, and a business customer's
subscribers in a VRF of their own. Each instance has its own gateway
loopback, its own uplink to the core and its own BGP session, and each
pool is advertised only in its own instance. A subscriber's instance is
its pool's: nothing else on the circuit or the session names it.

```text
                                    up-1                          core
  homes (S100 C7)   +-----------------------------------+
  ------------------| access0              core0        |---- default table
  customer-a (V200) |                       10.100.0.1  |     10.100.0.2, AS 65000
                    |                      core1        |---- VRF customer-a
                    |                       10.100.1.1  |     10.100.1.2, AS 65000
                    +-----------------------------------+
```

## The configuration

```json
{
  "user-planes": {
    "user-plane": [
      {
        "config": {"name": "up-1"},
        "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}, {"config": {"name": "core1"}}]}
      }
    ]
  },
  "network-instances": {
    "network-instance": [
      {
        "config": {"name": "default", "type": "DEFAULT_INSTANCE"},
        "interfaces": {
          "interface": [
            {"config": {"id": "lo-subs", "user-plane": "up-1", "type": "LOOPBACK", "ipv4-address": ["10.1.1.1/24"]}},
            {"config": {"id": "core0", "user-plane": "up-1", "type": "UPLINK", "port": "core0", "ipv4-address": ["10.100.0.1/24"]}}
          ]
        },
        "protocols": {
          "protocol": [
            {
              "config": {"identifier": "BGP", "name": "bgp"},
              "bgp": {
                "global": {"config": {"as": 65000}},
                "user-planes": {"user-plane": [{"config": {"user-plane": "up-1", "router-id": "10.100.0.1"}}]},
                "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST"}}]},
                "neighbors": {
                  "neighbor": [
                    {
                      "config": {"address": "10.100.0.2", "user-plane": "up-1", "remote-as": 65000},
                      "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST"}}]}
                    }
                  ]
                }
              }
            }
          ]
        }
      },
      {
        "config": {"name": "customer-a", "type": "L3VRF"},
        "interfaces": {
          "interface": [
            {"config": {"id": "lo-customer-a", "user-plane": "up-1", "type": "LOOPBACK", "ipv4-address": ["192.168.123.1/24"]}},
            {"config": {"id": "core1", "user-plane": "up-1", "type": "UPLINK", "port": "core1", "ipv4-address": ["10.100.1.1/24"]}}
          ]
        },
        "protocols": {
          "protocol": [
            {
              "config": {"identifier": "BGP", "name": "bgp"},
              "bgp": {
                "global": {"config": {"as": 65000}},
                "user-planes": {"user-plane": [{"config": {"user-plane": "up-1", "router-id": "10.100.1.1"}}]},
                "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST"}}]},
                "neighbors": {
                  "neighbor": [
                    {
                      "config": {"address": "10.100.1.2", "user-plane": "up-1", "remote-as": 65000},
                      "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST"}}]}
                    }
                  ]
                }
              }
            }
          ]
        }
      }
    ]
  },
  "subscriber-management": {
    "service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
    "ipv4-pools": {
      "ipv4-pool": [
        {"config": {"name": "homes", "prefix": "10.1.1.0/24", "range-start": "10.1.1.10", "range-end": "10.1.1.99", "dns-server": ["9.9.9.9"], "resilience-group": "access0"}},
        {"config": {"name": "customer-a", "network-instance": "customer-a", "prefix": "192.168.123.0/24", "range-start": "192.168.123.10", "range-end": "192.168.123.99", "dns-server": ["192.168.123.1"], "resilience-group": "access0"}}
      ]
    },
    "aaa": {"policies": {"policy": [{"config": {"name": "by-mac", "authentication-provider": "ACCEPT_ALL", "username-format": "$mac-address$"}}]}},
    "subscriber-profiles": {
      "subscriber-profile": [
        {"config": {"name": "homes", "aaa-policy": "by-mac", "service-profile": "basic", "ipv4-pool": ["homes"]}},
        {"config": {"name": "customer-a", "aaa-policy": "by-mac", "service-profile": "basic", "ipv4-pool": ["customer-a"]}}
      ]
    },
    "ipoe": {
      "profiles": {
        "profile": [
          {"config": {"name": "dhcp", "mode": "SERVER"}, "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET", "lease-time": 300}}}
        ]
      }
    }
  },
  "access": {
    "circuits": {
      "circuit": [
        {
          "config": {"id": "homes", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "lo-subs", "subscriber-profile": "homes", "ipoe-profile": "dhcp"},
          "handover": {
            "config": {"parent-type": "PORT", "port": "access0"},
            "tags": {"tag": [{"config": {"position": 1, "vid": 100, "tpid": "DOT1Q"}}, {"config": {"position": 2, "vid": 7}}]}
          }
        },
        {
          "config": {"id": "customer-a", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "lo-customer-a", "subscriber-profile": "customer-a", "ipoe-profile": "dhcp"},
          "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 200}}]}}
        }
      ]
    },
    "resilience-groups": {
      "resilience-group": [
        {
          "config": {"name": "access0", "virtual-mac": "02:00:5e:00:01:01", "gateway-ipv4-address": ["10.1.1.1", "192.168.123.1"], "active-member": "up-1"},
          "members": {"member": [{"config": {"user-plane": "up-1", "logical-port": ["access0"]}}]}
        }
      ]
    }
  }
}
```

```bash
osvbng configure
osvbng set / "$(cat config.json)"
osvbng commit -m "VRF-lite"
```

## The parts

**Two instances.** `default` is the global table; `customer-a` is an
`L3VRF`, which every user plane creates with its own IPv4 and IPv6
tables. Each has a loopback for its subscribers' gateway and an uplink
on its own port. See [Network instances](../config/network-instances.md).

**Circuits borrow the instance.** `customer-a`'s circuit borrows
`lo-customer-a`, so it lives in the VRF's tables; `homes` borrows
`lo-subs` in the default table. The two circuits share the access port
and differ by VLAN. See [Circuits](../config/circuits.md).

**The pool names the instance.** The `customer-a` pool has
`network-instance` `customer-a`; `homes` has none, so it is in the
default instance. A session's instance is its address's: the
subscriber profile picks the pool, and the pool picks the table. Every
pool a subscriber profile names must be in one instance. See
[Address pools](../config/address-pools.md).

**One BGP process per instance.** Each instance runs BGP in AS 65000
on `up-1`, peering with the core's matching table over its own uplink.
See [Routing](../config/routing.md).

**Advertising the pools.** Both pools name the one-member resilience
group `access0`. The group's active member, `up-1`, advertises each
pool's prefix in its own instance's BGP, so 10.1.1.0/24 reaches the
core's default table through `core0` and 192.168.123.0/24 its
`customer-a` table through `core1`, and neither appears in the other.
A pool bound to a group needs BGP in its instance on every member of
the group; the commit refuses one without. The group answers ARP for
both gateway addresses. See [Resilience groups](../resilience/groups.md).

**One IPoE profile.** The same DHCPv4 server profile serves both
circuits: the profile is delivery only, and the instance comes from
the pool.

## Check it works

```bash
osvbng show pools
```

```text
ipv4-pool
name        prefix            network-instance  resilience-group  allocated  free
customer-a  192.168.123.0/24  customer-a        access0           0          90
homes       10.1.1.0/24       -                 access0           0          90
```

With one subscriber on each circuit, `osvbng show subscribers` lists
one session on circuit `homes` with an address from 10.1.1.0/24 and
one on `customer-a` with an address from 192.168.123.0/24, and each
pool shows one allocated. On the core, 10.1.1.0/24 is in the default
table only and 192.168.123.0/24 in the VRF only.

## The lab suites

[tests/76-guide-vrf-lite](https://github.com/veesix-networks/osvbng/tree/main/tests/76-guide-vrf-lite)
follows this page: it commits the configuration above as printed, with
the commands above, against an FRR core with a matching VRF, and reads
every statement of "Check it works" through the commands it names and
on the core.

[tests/05-vrf-isolation](https://github.com/veesix-networks/osvbng/tree/main/tests/05-vrf-isolation)
proves the isolation in depth on a configuration of the same shape: both instances, the VRF's loopback, uplink and circuit
converging; BGP established in both instances; each pool advertised in
its own instance only; the core's networks landing in the right table
on the user plane; one subscriber online in each instance; the VRF
session's route in the VRF's table only; and each session's traffic
crossing its own uplink both ways.
