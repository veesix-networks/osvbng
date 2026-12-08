# EVPN access

The [VXLAN access](vxlan-access.md) network, with the remote VTEP
learnt from the fabric instead of configured. A leaf switch holds VNI
10101 under EVPN and announces an IMET (type-3) route for it; the
core router reflects the EVPN routes between the leaf and both user
planes. Each member announces its own IMET route for the VNI from the
group's VTEP address 10.254.1.1 and learns the leaf's address as the
tunnel's remote. IPoE and PPPoE subscribers come online inside the
tunnel exactly as with a static remote.

```text
   leaf (VNI 10101)                 +--------------------+
   IMET from its VTEP  ------------ | core router        |------ core-1 -- up-1 (active)
                                    | route reflector    |------ core-2 -- up-2 (backup)
                                    | l2vpn evpn         |
                                    +--------------------+
                                     IMET from 10.254.1.1, RD 10.254.1.1:101, RT 65000:999
```

## The configuration

```json
{
  "user-planes": {
    "user-plane": [
      {"config": {"name": "up-1"}, "ports": {"port": [{"config": {"name": "core0", "mtu": 9000}}]}},
      {"config": {"name": "up-2"}, "ports": {"port": [{"config": {"name": "core0", "mtu": 9000}}]}}
    ]
  },
  "network-instances": {
    "network-instance": [
      {
        "config": {"name": "default", "type": "DEFAULT_INSTANCE"},
        "interfaces": {
          "interface": [
            {
              "config": {"id": "lo-subs", "type": "LOOPBACK", "ipv4-address": ["10.1.1.1/24"], "ipv6-address": ["2001:db8:1::1/64"]}
            },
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
                "ipv6-address": ["2001:db8:ffff:1::1/64"],
                "mtu": 9000,
                "vlan": 10
              }
            },
            {
              "config": {
                "id": "core-2",
                "user-plane": "up-2",
                "type": "UPLINK",
                "port": "core0",
                "ipv4-address": ["10.100.2.1/24"],
                "ipv6-address": ["2001:db8:ffff:2::1/64"],
                "mtu": 9000,
                "vlan": 10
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
                "address-families": {
                  "address-family": [
                    {"config": {"afi-safi": "IPV4_UNICAST"}},
                    {"config": {"afi-safi": "IPV6_UNICAST"}},
                    {"config": {"afi-safi": "L2VPN_EVPN"}}
                  ]
                },
                "peer-groups": {
                  "peer-group": [
                    {
                      "config": {"name": "core", "remote-as": 65000, "password": "ibgp-md5", "description": "the core router's loopback"},
                      "address-families": {
                        "address-family": [
                          {"config": {"afi-safi": "IPV4_UNICAST"}},
                          {"config": {"afi-safi": "IPV6_UNICAST"}},
                          {"config": {"afi-safi": "L2VPN_EVPN"}}
                        ]
                      }
                    }
                  ]
                },
                "neighbors": {
                  "neighbor": [
                    {
                      "config": {"address": "10.254.0.100", "user-plane": "up-1", "peer-group": "core", "update-source": "lo-1"},
                      "address-families": {"address-family": [{"config": {"afi-safi": "IPV6_UNICAST", "export-policy": "nh6-up1"}}]}
                    },
                    {
                      "config": {"address": "10.254.0.100", "user-plane": "up-2", "peer-group": "core", "update-source": "lo-2"},
                      "address-families": {"address-family": [{"config": {"afi-safi": "IPV6_UNICAST", "export-policy": "nh6-up2"}}]}
                    }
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
        {"config": {"name": "pref-low"}, "statements": {"statement": [{"config": {"sequence": 10, "set-local-preference": 50}}]}},
        {
          "config": {"name": "nh6-up1"},
          "statements": {"statement": [{"config": {"sequence": 10, "set-next-hop": "2001:db8:fe::1"}}]}
        },
        {
          "config": {"name": "nh6-up2"},
          "statements": {"statement": [{"config": {"sequence": 10, "set-next-hop": "2001:db8:fe::2"}}]}
        }
      ]
    }
  },
  "subscriber-management": {
    "service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
    "ipv4-pools": {
      "ipv4-pool": [
        {
          "config": {
            "name": "homes",
            "prefix": "10.1.1.0/24",
            "range-start": "10.1.1.10",
            "range-end": "10.1.1.99",
            "dns-server": ["9.9.9.9"],
            "resilience-group": "srg-1",
            "active-policy": "pref-high",
            "backup-policy": "pref-low"
          }
        }
      ]
    },
    "ipv6-pools": {
      "ipv6-pool": [
        {
          "config": {
            "name": "homes6",
            "prefix": "2001:db8:2::/64",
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
            "name": "homes-pd",
            "prefix": "2001:db8:200::/40",
            "delegated-length": 56,
            "resilience-group": "srg-1",
            "active-policy": "pref-high",
            "backup-policy": "pref-low"
          }
        }
      ]
    },
    "aaa": {
      "policies": {
        "policy": [
          {"config": {"name": "mac", "authentication-provider": "ACCEPT_ALL", "username-format": "$mac-address$"}},
          {"config": {"name": "local", "authentication-provider": "LOCAL", "username-format": "$peer-id$"}}
        ]
      },
      "users": {
        "user": [
          {"config": {"username": "user1", "enabled": true, "password": "test"}},
          {"config": {"username": "user2", "enabled": true, "password": "test"}}
        ]
      }
    },
    "subscriber-profiles": {
      "subscriber-profile": [
        {
          "config": {
            "name": "homes",
            "aaa-policy": "mac",
            "service-profile": "basic",
            "ipv4-pool": ["homes"],
            "ipv6-pool": ["homes6"],
            "pd-pool": ["homes-pd"]
          }
        },
        {"config": {"name": "ppp", "aaa-policy": "local", "service-profile": "basic", "ipv4-pool": ["homes"]}}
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
                "dns-server": ["2001:db8::53"],
                "dns-search": ["example.net"]
              }
            }
          }
        ]
      }
    },
    "pppoe": {"profiles": {"profile": [{"config": {"name": "ppp-std", "ac-name": "bng-1", "echo-interval": 30, "echo-misses": 3}}]}}
  },
  "access": {
    "circuits": {
      "circuit": [
        {
          "config": {
            "id": "ac-ipoe",
            "punt-protocol": ["DHCPV4", "DHCPV6"],
            "unnumbered-interface": "lo-subs",
            "subscriber-profile": "homes",
            "ipoe-profile": "dhcp-std"
          },
          "handover": {
            "config": {"parent-type": "VXLAN_TERMINATOR", "vxlan-terminator": "vx-an1"},
            "tags": {"tag": [{"config": {"position": 1, "vid": 100, "tpid": "DOT1Q"}}]}
          }
        },
        {
          "config": {
            "id": "ac-ipoe-untagged",
            "punt-protocol": ["DHCPV4", "DHCPV6"],
            "unnumbered-interface": "lo-subs",
            "subscriber-profile": "homes",
            "ipoe-profile": "dhcp-std"
          },
          "handover": {"config": {"parent-type": "VXLAN_TERMINATOR", "vxlan-terminator": "vx-an1"}}
        },
        {
          "config": {
            "id": "ac-pppoe",
            "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"],
            "unnumbered-interface": "lo-subs",
            "subscriber-profile": "ppp",
            "pppoe-profile": "ppp-std"
          },
          "handover": {
            "config": {"parent-type": "VXLAN_TERMINATOR", "vxlan-terminator": "vx-an1"},
            "tags": {"tag": [{"config": {"position": 1, "vid": 200, "tpid": "DOT1Q"}}, {"config": {"position": 2, "vid": 7}}]}
          }
        }
      ]
    },
    "resilience-groups": {
      "resilience-group": [
        {
          "config": {
            "name": "srg-1",
            "virtual-mac": "02:00:5e:00:01:01",
            "gateway-ipv4-address": ["10.1.1.1"],
            "gateway-ipv6-address": ["2001:db8:1::1"],
            "active-member": "up-1",
            "advertise-when-backup": true
          },
          "members": {
            "member": [
              {"config": {"user-plane": "up-1", "logical-port": ["vx-an1"]}},
              {"config": {"user-plane": "up-2", "logical-port": ["vx-an1"]}}
            ]
          },
          "local-addresses": {
            "local-address": [
              {
                "config": {
                  "network-instance": "default",
                  "address": "10.254.1.1",
                  "advertise-when-backup": true,
                  "active-policy": "pref-high",
                  "backup-policy": "pref-low"
                }
              }
            ]
          }
        }
      ]
    },
    "vxlan-terminators": {
      "vxlan-terminator": [
        {
          "config": {
            "name": "vx-an1",
            "vni": 10101,
            "resilience-group": "srg-1",
            "local-address": "10.254.1.1",
            "evpn": true,
            "evpn-route-distinguisher": "10.254.1.1:101",
            "evpn-import-route-target": ["65000:999"],
            "evpn-export-route-target": ["65000:999"]
          }
        }
      ]
    }
  }
}
```

```
osvbng configure
osvbng set / "$(cat evpn-access.json)"
osvbng commit -m "evpn access"
```

## The parts

What differs from the [VXLAN access guide](vxlan-access.md):

### L2VPN_EVPN on the default instance

The default instance's BGP lists `L2VPN_EVPN` as a family and the
peer group `core` activates it, so each member exchanges EVPN routes
with the core router. EVPN's underlay is always the default instance,
and the family takes no route distinguisher or targets of its own.

### The terminator

`vx-an1` sets `evpn` instead of `remote-address`. Its route
distinguisher is 10.254.1.1:101 and it imports and exports route
target 65000:999, which the leaf uses for the VNI. Without the
targets, osvbng derives them from the AS and the VNI, which a fabric
with another derivation does not match. The local address 10.254.1.1
is a local address of `srg-1` in the default instance, as EVPN
requires.

## Check it works

```
osvbng show /access/vxlan-terminators
osvbng show srg
osvbng show subscribers
osvbng show 'osvbng-show:/bgp-summary[user-plane=up-1]'
```

Each member of the terminator lists the leaf's VTEP under
`learned-remote-address` and as `remote-address` in use. The leaf
holds an IMET route for VNI 10101 from 10.254.1.1 with RD
10.254.1.1:101 and route target 65000:999. Subscribers come online
inside the tunnel.

When the leaf withdraws the VNI, the tunnel forwards to none, its
`detail` says so, and every session stays; when the route returns,
traffic resumes. A second leaf announcing the same VNI leaves the
tunnel with two remotes, which forwards to none and says so: a VNI
has one remote. A switchover moves the VTEP's route and keeps every
session.

To keep the remote through a bgpd restart, turn on graceful restart:

```
osvbng configure
osvbng set '/network-instances/network-instance[name=default]/protocols/protocol[identifier=BGP][name=bgp]/bgp/global/config/graceful-restart' true
osvbng commit -m "bgp graceful restart"
```

With it, a member holds the VNI's last remote for the restart time.
Without it, a bgpd restart is a short withdrawal toward the backup
member, which is the default for a reason: see
[routing](../config/routing.md#bgp).

The lab suite
[52-evpn-access](https://github.com/veesix-networks/osvbng/tree/main/tests/52-evpn-access)
proves this against an FRR leaf, including the IMET route at the
leaf, the withdrawal, the second leaf, a LAC session inside the
tunnel, a switchover each way and the bgpd restart. See
[VXLAN and EVPN](../config/vxlan-evpn.md#evpn) for every leaf.
