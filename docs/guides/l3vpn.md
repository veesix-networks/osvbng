# L3VPN

Two user planes, `up-1` and `up-2`, are provider edges on an MPLS
core. Each enables MPLS on its core uplink, runs OSPF, OSPFv3 and LDP
toward a P router, and peers iBGP for the VPN families with the core
PE at 10.254.0.100. Dual-stack IPoE subscribers of the VRF
`customer-a` arrive on VLAN 200 and are served by a resilience group
across both members. The VRF exports its pools as VPN-IPv4 and
VPN-IPv6 routes with RD and route target 65000:100, local preference
200 from the active member and 50 from the backup, so the PE follows
a switchover at once.

```text
                    +------------+
  subscribers  +----| up-1       |---- core-1 10.100.1.1 ----+
  VLAN 200     |    | lo 10.254.0.1, 2001:db8:fe::1          |
  ----access---+    +------------+                     +-----+-----+      +----------+
               |    +------------+                     |  P router |------| PE       |
               +----| up-2       |---- core-2 10.100.2.1 ----+     |      | 10.254.0.100
                    | lo 10.254.0.2, 2001:db8:fe::2    +-----------+      +----------+
                    +------------+
```

## The configuration

```json
{
  "user-planes": {
    "user-plane": [
      {"config": {"name": "up-1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}},
      {"config": {"name": "up-2"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}}
    ]
  },
  "network-instances": {
    "network-instance": [
      {
        "config": {"name": "default", "type": "DEFAULT_INSTANCE"},
        "interfaces": {
          "interface": [
            {
              "config": {
                "id": "lo-1",
                "user-plane": "up-1",
                "type": "LOOPBACK",
                "ipv4-address": ["10.254.0.1/32"],
                "ipv6-address": ["2001:db8:fe::1/128"]
              }
            },
            {
              "config": {
                "id": "lo-2",
                "user-plane": "up-2",
                "type": "LOOPBACK",
                "ipv4-address": ["10.254.0.2/32"],
                "ipv6-address": ["2001:db8:fe::2/128"]
              }
            },
            {
              "config": {
                "id": "core-1",
                "user-plane": "up-1",
                "type": "UPLINK",
                "port": "core0",
                "ipv4-address": ["10.100.1.1/24"],
                "mpls-enabled": true,
                "ipv6-address": ["2001:db8:ffff:1::1/64"]
              }
            },
            {
              "config": {
                "id": "core-2",
                "user-plane": "up-2",
                "type": "UPLINK",
                "port": "core0",
                "ipv4-address": ["10.100.2.1/24"],
                "mpls-enabled": true,
                "ipv6-address": ["2001:db8:ffff:2::1/64"]
              }
            }
          ]
        },
        "protocols": {
          "protocol": [
            {
              "config": {"identifier": "BGP", "name": "bgp"},
              "bgp": {
                "global": {"config": {"as": 65000}},
                "user-planes": {
                  "user-plane": [
                    {"config": {"user-plane": "up-1", "router-id": "10.254.0.1"}},
                    {"config": {"user-plane": "up-2", "router-id": "10.254.0.2"}}
                  ]
                },
                "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_VPN"}}, {"config": {"afi-safi": "IPV6_VPN"}}]},
                "peer-groups": {
                  "peer-group": [
                    {
                      "config": {"name": "core", "remote-as": 65000, "password": "ibgp-md5", "description": "the core PE's loopback"},
                      "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_VPN"}}, {"config": {"afi-safi": "IPV6_VPN"}}]}
                    }
                  ]
                },
                "neighbors": {
                  "neighbor": [
                    {"config": {"address": "10.254.0.100", "user-plane": "up-1", "peer-group": "core", "update-source": "lo-1"}},
                    {"config": {"address": "10.254.0.100", "user-plane": "up-2", "peer-group": "core", "update-source": "lo-2"}}
                  ]
                }
              }
            },
            {
              "config": {"identifier": "OSPF", "name": "ospf"},
              "ospf": {
                "user-planes": {
                  "user-plane": [
                    {"config": {"user-plane": "up-1", "router-id": "10.254.0.1"}},
                    {"config": {"user-plane": "up-2", "router-id": "10.254.0.2"}}
                  ]
                },
                "areas": {
                  "area": [
                    {
                      "config": {"id": "0.0.0.0", "authentication": "MESSAGE_DIGEST"},
                      "interfaces": {
                        "interface": [
                          {"config": {"id": "lo-1", "passive": true}},
                          {"config": {"id": "lo-2", "passive": true}},
                          {
                            "config": {
                              "id": "core-1",
                              "network-type": "POINT_TO_POINT",
                              "hello-interval": 1,
                              "dead-interval": 4,
                              "authentication-key": "ospf-md5",
                              "authentication-key-id": 1
                            }
                          },
                          {
                            "config": {
                              "id": "core-2",
                              "network-type": "POINT_TO_POINT",
                              "hello-interval": 1,
                              "dead-interval": 4,
                              "authentication-key": "ospf-md5",
                              "authentication-key-id": 1
                            }
                          }
                        ]
                      }
                    }
                  ]
                }
              }
            },
            {
              "config": {"identifier": "OSPFV3", "name": "ospfv3"},
              "ospfv3": {
                "user-planes": {
                  "user-plane": [
                    {"config": {"user-plane": "up-1", "router-id": "10.254.0.1"}},
                    {"config": {"user-plane": "up-2", "router-id": "10.254.0.2"}}
                  ]
                },
                "areas": {
                  "area": [
                    {
                      "config": {"id": "0.0.0.0"},
                      "interfaces": {
                        "interface": [
                          {"config": {"id": "lo-1", "passive": true}},
                          {"config": {"id": "lo-2", "passive": true}},
                          {
                            "config": {
                              "id": "core-1",
                              "network-type": "POINT_TO_POINT",
                              "hello-interval": 1,
                              "dead-interval": 4,
                              "authentication-key-id": 1,
                              "authentication-key": "ospfv3-trailer"
                            }
                          },
                          {
                            "config": {
                              "id": "core-2",
                              "network-type": "POINT_TO_POINT",
                              "hello-interval": 1,
                              "dead-interval": 4,
                              "authentication-key-id": 1,
                              "authentication-key": "ospfv3-trailer"
                            }
                          }
                        ]
                      }
                    }
                  ]
                }
              }
            },
            {
              "config": {"identifier": "LDP", "name": "ldp"},
              "ldp": {
                "user-planes": {
                  "user-plane": [
                    {
                      "config": {
                        "user-plane": "up-1",
                        "router-id": "10.254.0.1",
                        "ipv4-transport-interface": "lo-1",
                        "ipv6-transport-interface": "lo-1"
                      }
                    },
                    {
                      "config": {
                        "user-plane": "up-2",
                        "router-id": "10.254.0.2",
                        "ipv4-transport-interface": "lo-2",
                        "ipv6-transport-interface": "lo-2"
                      }
                    }
                  ]
                },
                "address-families": {
                  "address-family": [
                    {
                      "config": {"afi-safi": "IPV4_UNICAST"},
                      "interfaces": {"interface": [{"config": {"id": "core-1"}}, {"config": {"id": "core-2"}}]}
                    },
                    {
                      "config": {"afi-safi": "IPV6_UNICAST"},
                      "interfaces": {"interface": [{"config": {"id": "core-1"}}, {"config": {"id": "core-2"}}]}
                    }
                  ]
                },
                "global": {"config": {"dual-stack-prefer-ipv4": true}}
              }
            }
          ]
        }
      },
      {
        "config": {"name": "customer-a", "type": "L3VRF"},
        "interfaces": {
          "interface": [
            {
              "config": {"id": "lo-a", "type": "LOOPBACK", "ipv4-address": ["192.168.123.1/24"], "ipv6-address": ["2001:db8:a:1::1/64"]}
            }
          ]
        },
        "protocols": {
          "protocol": [
            {
              "config": {"identifier": "BGP", "name": "bgp"},
              "bgp": {
                "global": {"config": {"as": 65000}},
                "user-planes": {
                  "user-plane": [
                    {"config": {"user-plane": "up-1", "router-id": "10.254.0.1"}},
                    {"config": {"user-plane": "up-2", "router-id": "10.254.0.2"}}
                  ]
                },
                "address-families": {
                  "address-family": [
                    {
                      "config": {
                        "afi-safi": "IPV4_UNICAST",
                        "route-distinguisher": "65000:100",
                        "import-route-target": ["65000:100"],
                        "export-route-target": ["65000:100"]
                      }
                    },
                    {
                      "config": {
                        "afi-safi": "IPV6_UNICAST",
                        "route-distinguisher": "65000:100",
                        "import-route-target": ["65000:100"],
                        "export-route-target": ["65000:100"]
                      }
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
  "routing-policy": {
    "policy-definitions": {
      "policy-definition": [
        {
          "config": {"name": "pref-high"},
          "statements": {"statement": [{"config": {"sequence": 10, "set-local-preference": 200}}]}
        },
        {"config": {"name": "pref-low"}, "statements": {"statement": [{"config": {"sequence": 10, "set-local-preference": 50}}]}}
      ]
    }
  },
  "subscriber-management": {
    "service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
    "ipv4-pools": {
      "ipv4-pool": [
        {
          "config": {
            "name": "customer-a",
            "network-instance": "customer-a",
            "prefix": "192.168.123.0/24",
            "range-start": "192.168.123.10",
            "range-end": "192.168.123.99",
            "dns-server": ["192.168.123.1"],
            "resilience-group": "srg-1",
            "active-policy": "pref-high",
            "backup-policy": "pref-low"
          }
        }
      ]
    },
    "aaa": {
      "policies": {"policy": [{"config": {"name": "mac", "authentication-provider": "ACCEPT_ALL", "username-format": "$mac-address$"}}]}
    },
    "subscriber-profiles": {
      "subscriber-profile": [
        {
          "config": {
            "name": "customer-a",
            "aaa-policy": "mac",
            "service-profile": "basic",
            "ipv4-pool": ["customer-a"],
            "ipv6-pool": ["customer-a6"],
            "pd-pool": ["customer-a-pd"]
          }
        }
      ]
    },
    "ipoe": {
      "profiles": {
        "profile": [
          {
            "config": {"name": "dhcp-std", "mode": "SERVER"},
            "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET", "lease-time": 3600}},
            "ipv6": {
              "config": {
                "enabled": true,
                "server-duid": "bng-1",
                "preferred-lifetime": 3600,
                "valid-lifetime": 7200,
                "renewal-time": 1800,
                "rebinding-time": 2880,
                "dns-server": ["2001:db8:a:1::53"]
              }
            }
          }
        ]
      }
    },
    "ipv6-pools": {
      "ipv6-pool": [
        {
          "config": {
            "name": "customer-a6",
            "network-instance": "customer-a",
            "prefix": "2001:db8:a:2::/64",
            "resilience-group": "srg-1",
            "active-policy": "pref-high",
            "backup-policy": "pref-low"
          }
        }
      ]
    },
    "pd-pools": {
      "pd-pool": [
        {
          "config": {
            "name": "customer-a-pd",
            "network-instance": "customer-a",
            "prefix": "2001:db8:a00::/40",
            "delegated-length": 56,
            "resilience-group": "srg-1",
            "active-policy": "pref-high",
            "backup-policy": "pref-low"
          }
        }
      ]
    }
  },
  "access": {
    "circuits": {
      "circuit": [
        {
          "config": {
            "id": "ac-a",
            "punt-protocol": ["DHCPV4", "DHCPV6"],
            "unnumbered-interface": "lo-a",
            "subscriber-profile": "customer-a",
            "ipoe-profile": "dhcp-std"
          },
          "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 200}}]}}
        }
      ]
    },
    "resilience-groups": {
      "resilience-group": [
        {
          "config": {
            "name": "srg-1",
            "virtual-mac": "02:00:5e:00:01:01",
            "gateway-ipv4-address": ["192.168.123.1"],
            "active-member": "up-1",
            "gateway-ipv6-address": ["2001:db8:a:1::1"]
          },
          "members": {
            "member": [
              {"config": {"user-plane": "up-1", "logical-port": ["access0"]}},
              {"config": {"user-plane": "up-2", "logical-port": ["access0"]}}
            ]
          }
        }
      ]
    }
  }
}
```

```
osvbng configure
osvbng set / "$(cat l3vpn.json)"
osvbng commit -m "l3vpn provider edges"
```

## The parts

### The core

Each member's uplink (`core-1`, `core-2`) carries `mpls-enabled`.
OSPF and OSPFv3 run point-to-point on the uplinks, with the loopbacks
passive, so each member reaches the PE's loopback over IPv4 and IPv6.
OSPF uses MD5 area authentication and OSPFv3 the authentication
trailer (HMAC-SHA-256 by default). The one-second hello and
four-second dead intervals detect a failed link fast; choose timers
for your core.

### LDP

LDP runs in the default instance on both members, with each member's
loopback as its IPv4 and IPv6 transport address, for both unicast
families on the uplinks. The IPv6 family gives the IPv6 loopbacks
labels too, which the VPN-IPv6 routes need: their next hop is the
member's IPv6 loopback over an IPv6 LSP. `dual-stack-prefer-ipv4`
keeps the LDP session itself on IPv4.

### BGP

The default instance's BGP activates `IPV4_VPN` and `IPV6_VPN` toward
the PE through the peer group `core`, with a TCP MD5 password, from
each member's loopback. The neighbor is listed once per member: each
runs its own session.

### The VRF

`customer-a` is an `L3VRF` with a loopback `lo-a` that holds the
subscribers' gateway addresses. Its BGP sets `route-distinguisher`,
`import-route-target` and `export-route-target` to 65000:100 on both
unicast families: it exports its routes to the PE and imports the
PE's routes for the customer.

### The subscribers

The IPv4, IPv6 and PD pools name `network-instance` `customer-a` and
the resilience group `srg-1`, with `pref-high` as active policy and
`pref-low` as backup policy. They are exported as VPN routes from
both members, local preference 200 from the active and 50 from the
backup. The circuit `ac-a` on VLAN 200 is unnumbered to `lo-a`.
Subscribers are accepted by MAC (`ACCEPT_ALL`) and served by the
CP's DHCPv4 and DHCPv6 servers.

## Check it works

```
osvbng show srg
osvbng show subscribers
osvbng show 'osvbng-show:/ospf-neighbors[user-plane=up-1]'
osvbng show 'osvbng-show:/ospfv3-neighbors[user-plane=up-1]'
osvbng show 'osvbng-show:/ldp-neighbors[user-plane=up-1]'
osvbng show 'osvbng-show:/bgp-summary[user-plane=up-1]'
osvbng show 'osvbng-show:/bgp-summary[user-plane=up-1][network-instance=customer-a]'
```

The group is active on `up-1` and backup on `up-2`. The OSPF and
OSPFv3 adjacencies to the P router are full, the LDP session to it is
`OPERATIONAL`, and the VPN sessions to
10.254.0.100 are established from both members. On the PE, the pool
192.168.123.0/24, the IPv6 pool and the PD pool are VPN routes with RD
65000:100, best via `up-1` with local preference 200. The pools are
in no default table. A switchover to `up-2` (see
[resilience groups](../resilience/groups.md)) moves the PE's best path
to `up-2` and the subscribers stay online.

The lab suite
[25-l3vpn](https://github.com/veesix-networks/osvbng/tree/main/tests/25-l3vpn)
proves this with traffic both ways in both families, including the
labels on the wire, a switchover each way, and a member whose
dataplane restarted holding its VPN labels again and forwarding for
the VRF.
[68-l3vpn-pppoe](https://github.com/veesix-networks/osvbng/tree/main/tests/68-l3vpn-pppoe)
runs PPPoE subscribers in the VRF through RADIUS, a static address and
tagged framed routes leaving as VPN routes (see
[Subscriber routes](../resilience/groups.md#subscriber-routes)), and
keeps every session through a switchover and through the agent, bgpd,
zebra and VPP killed on the active member. See
[routing](../config/routing.md#mpls-l3vpn) for every leaf.
