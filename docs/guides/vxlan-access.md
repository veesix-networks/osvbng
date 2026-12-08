# VXLAN access

The access network hands subscribers over inside a VXLAN tunnel, VNI
10101, from a leaf switch at 10.100.3.2. Two user planes, `up-1` and
`up-2`, hold the tunnel's local end, 10.254.1.1, a local address of
their resilience group `srg-1`, advertised into BGP by both with local
preference 200 from the active member and 50 from the backup. Inside
the tunnel, three circuits: IPoE on VLAN 100, IPoE untagged, and
PPPoE on S-VLAN 200, C-VLAN 7. A switchover moves the VTEP's route
and nothing else.

```text
                                    +--------------------+
   leaf VTEP 10.100.3.2  ---------- | core router        |------ core-1 -- up-1 (active)
   VNI 10101, subscribers           | 10.254.0.100       |------ core-2 -- up-2 (backup)
   behind it                        +--------------------+
                                     VTEP 10.254.1.1: lp 200 via up-1, lp 50 via up-2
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
                "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST"}}, {"config": {"afi-safi": "IPV6_UNICAST"}}]},
                "peer-groups": {
                  "peer-group": [
                    {
                      "config": {"name": "core", "remote-as": 65000, "password": "ibgp-md5", "description": "the core router's loopback"},
                      "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST"}}, {"config": {"afi-safi": "IPV6_UNICAST"}}]}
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
            "remote-address": "10.100.3.2"
          }
        }
      ]
    }
  }
}
```

```
osvbng configure
osvbng set / "$(cat vxlan-access.json)"
osvbng commit -m "vxlan access"
```

## The parts

### The underlay

Each member has a loopback (`lo-1`, `lo-2`) and a core uplink on a
9000-octet port, so a full 1500-octet subscriber frame plus the VXLAN
header crosses without fragmentation. OSPF carries the loopbacks;
iBGP to the core router carries the subscriber prefixes and the VTEP.
The IPv6 family sets the next hop to each member's IPv6 loopback with
the `nh6-up1` and `nh6-up2` export policies.

### The terminator

`vx-an1` has VNI 10101, the local address 10.254.1.1 and the static
remote 10.100.3.2. Its resilience group is `srg-1`, and both members
list `vx-an1` as a `logical-port`: every member holds the tunnel, and
the group's state decides which one forwards. The MTU of the circuits
inside is the default 1500.

### The VTEP address

10.254.1.1 is a local address of `srg-1` in the `default` instance,
with `advertise-when-backup` and the policies `pref-high` and
`pref-low`. Both members advertise it; the core prefers the active
member's path, so the leaf's tunnel traffic lands there. On a
switchover the preferences swap and the core moves at once, without
waiting for a withdrawal.

### The circuits

Each circuit names `VXLAN_TERMINATOR` as its parent and `vx-an1` as
the terminator, and no port. `ac-ipoe` matches VLAN 100 inside the
tunnel, `ac-ipoe-untagged` the untagged frames, `ac-pppoe` S-VLAN 200
with C-VLAN 7. Everything else is an ordinary circuit: subscriber
profile, protocol profile, unnumbered interface.

## Check it works

```
osvbng show srg
osvbng show subscribers
osvbng show /access/vxlan-terminators
osvbng show 'osvbng-show:/bgp-summary[user-plane=up-1]'
```

The group is active on `up-1`. Both members hold the terminator with
remote 10.100.3.2. The IPoE and PPPoE subscribers come online inside
the tunnel. On the core router, 10.254.1.1/32 is best via `up-1` with
local preference 200.

A new remote is a change in place:

```
osvbng configure
osvbng set '/access/vxlan-terminators/vxlan-terminator[name=vx-an1]/config/remote-address' 10.100.3.3
osvbng commit -m "leaf moved"
```

The tunnel and every session inside stay. A switchover
(`active-member` `up-2` on `srg-1`) moves the core's best path to
`up-2` and keeps every session.

The lab suite
[51-vxlan-access](https://github.com/veesix-networks/osvbng/tree/main/tests/51-vxlan-access)
proves this with bngblaster behind a Linux VXLAN device, including
the encapsulation on the wire, a LAC session inside the tunnel, a new
remote and a switchover each way. See
[VXLAN and EVPN](../config/vxlan-evpn.md) for every leaf.
