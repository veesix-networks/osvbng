# Standalone CGNAT

Two user planes run as a carrier-grade NAT with no subscriber
sessions at all. Each has a routed inside interface toward an
aggregation router and a core interface toward the core. Private
hosts behind the aggregation router, in 10.20.100.0/24, are
translated to the outside prefix 100.64.0.0/29 by static mappings.
The two members form a resilience group: the active member advertises
a default route into the inside instance and the outside prefix to
the core, so both directions follow a switchover, and a translated
flow keeps its outside port across it. Every block allocation is
logged to an IPFIX collector.

```text
  private hosts                up-1 / up-2 (CGNAT profile)              core
  10.20.100.0/24     +---------------------------------------+
  ---- agg router ---| inside-1 10.20.1.1   core-1 10.100.1.1 |---- 10.254.0.100
       (iBGP, VRF    | inside-2 10.20.2.1   core-2 10.100.2.1 |     (iBGP, default)
        "inside")    |  0.0.0.0/0 in       100.64.0.0/29 out  |
                     +---------------------------------------+
```

## The configuration

```json
{
  "user-planes": {
    "user-plane": [
      {
        "config": {"name": "up-1"},
        "dataplane": {"config": {"profile": "CGNAT"}},
        "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}
      },
      {
        "config": {"name": "up-2"},
        "dataplane": {"config": {"profile": "CGNAT"}},
        "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}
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
  "network-instances": {
    "network-instance": [
      {
        "config": {"name": "default", "type": "DEFAULT_INSTANCE"},
        "interfaces": {
          "interface": [
            {"config": {"id": "lo-1", "user-plane": "up-1", "type": "LOOPBACK", "ipv4-address": ["10.254.0.1/32"]}},
            {"config": {"id": "lo-2", "user-plane": "up-2", "type": "LOOPBACK", "ipv4-address": ["10.254.0.2/32"]}},
            {
              "config": {"id": "core-1", "user-plane": "up-1", "type": "UPLINK", "port": "core0", "ipv4-address": ["10.100.1.1/24"]}
            },
            {
              "config": {"id": "core-2", "user-plane": "up-2", "type": "UPLINK", "port": "core0", "ipv4-address": ["10.100.2.1/24"]}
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
                    {"config": {"afi-safi": "IPV4_UNICAST", "route-distinguisher": "65000:1", "export-route-target": ["65000:1"]}},
                    {"config": {"afi-safi": "IPV4_VPN"}}
                  ]
                },
                "peer-groups": {
                  "peer-group": [
                    {
                      "config": {"name": "core", "remote-as": 65000, "password": "ibgp-md5", "description": "the core router's loopback"},
                      "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST"}}]}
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
            }
          ]
        }
      },
      {
        "config": {
          "name": "inside",
          "type": "L3VRF",
          "description": "the standalone translator's inside: the aggregation router behind each member's access port, the private hosts behind it"
        },
        "interfaces": {
          "interface": [
            {
              "config": {"id": "inside-1", "user-plane": "up-1", "type": "UPLINK", "port": "access0", "ipv4-address": ["10.20.1.1/30"]}
            },
            {
              "config": {"id": "inside-2", "user-plane": "up-2", "type": "UPLINK", "port": "access0", "ipv4-address": ["10.20.2.1/30"]}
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
                    {"config": {"user-plane": "up-1", "router-id": "10.20.1.1"}},
                    {"config": {"user-plane": "up-2", "router-id": "10.20.2.1"}}
                  ]
                },
                "address-families": {
                  "address-family": [
                    {
                      "config": {
                        "afi-safi": "IPV4_UNICAST",
                        "route-distinguisher": "65000:100",
                        "import-route-target": ["65000:100", "65000:1"],
                        "export-route-target": ["65000:100"]
                      }
                    }
                  ]
                },
                "neighbors": {
                  "neighbor": [
                    {
                      "config": {"address": "10.20.1.2", "user-plane": "up-1", "remote-as": 65000},
                      "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST"}}]}
                    },
                    {
                      "config": {"address": "10.20.2.2", "user-plane": "up-2", "remote-as": 65000},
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
  "access": {
    "resilience-groups": {
      "resilience-group": [
        {
          "config": {
            "name": "srg-nat",
            "virtual-mac": "02:00:5e:00:04:01",
            "active-member": "up-1",
            "advertise-when-backup": true,
            "promote-on-isolation": false
          },
          "advertised-prefixes": {
            "prefix": [
              {
                "config": {"network-instance": "inside", "prefix": "0.0.0.0/0", "active-policy": "pref-high", "backup-policy": "pref-low"}
              }
            ]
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
  },
  "nat": {
    "pools": {
      "pool": [
        {
          "config": {
            "name": "cgn-sa",
            "id": 1,
            "description": "the standalone pool: seven usable addresses of a /29 in blocks of 1024, one per mapping, advertised by the group's active member",
            "mode": "PBA",
            "outside-network-instance": "default",
            "block-size": 1024,
            "max-blocks-per-subscriber": 1,
            "port-range-start": 1024,
            "port-range-end": 65535,
            "filtering": "ENDPOINT_INDEPENDENT",
            "resilience-group": "srg-nat",
            "active-policy": "pref-high",
            "backup-policy": "pref-low"
          },
          "inside-prefixes": {"inside-prefix": [{"config": {"prefix": "10.20.100.0/24", "network-instance": "inside"}}]},
          "outside-prefixes": {"outside-prefix": [{"config": {"prefix": "100.64.0.0/29", "excluded": ["100.64.0.0"]}}]}
        }
      ]
    },
    "static-mappings": {
      "static-mapping": [
        {
          "config": {
            "network-instance": "inside",
            "inside-address": "10.20.100.10",
            "pool": "cgn-sa",
            "description": "the host, pinned",
            "outside-address": "100.64.0.2",
            "port-start": 2048
          }
        },
        {
          "config": {
            "network-instance": "inside",
            "inside-address": "10.20.100.11",
            "pool": "cgn-sa",
            "description": "the host's second address, the allocator's choice"
          }
        }
      ]
    },
    "logging": {
      "config": {"observation-domain-id": 4202, "retention": 86400},
      "collectors": {
        "collector": [{"config": {"name": "col-tcp", "address": "10.200.0.30", "port": 4739, "transport": "TCP", "reconnect-interval": 5}}]
      }
    }
  }
}
```

```
osvbng configure
osvbng set / "$(cat cgnat-standalone.json)"
osvbng commit -m "standalone cgnat" -acknowledge dataplane-restart
```

The dataplane profile is a startup setting, so the commit acknowledges
that it takes a dataplane restart. After the commit, each
user plane shows `pending-dataplane-restart` in
`osvbng show user-planes` until its dataplane restarts; restart it
(see [user planes](../config/user-planes.md)) and it comes back
without the subscriber session plugins.

## The parts

### The CGNAT profile

`dataplane/config/profile` `CGNAT` on both user planes loads the
translator, the resilience group and QoS plugins, and no IPoE or
PPPoE plugin. No access circuit is configured; one on these user
planes would be refused at commit.

### Inside and outside instances

The inside side is the VRF `inside`, with a routed uplink on each
member's `access0` port and iBGP to the aggregation router. The
outside is the default instance, with OSPF and iBGP to the core.
A translated packet continues in the inside instance's table, so that
table needs a way out: the default instance exports its routes with
RD and route target 65000:1, and `inside` imports 65000:1 beside its
own target. The core's default route is leaked into `inside`.

### The resilience group

`srg-nat` has both members and no gateway addresses: the inside side
is routed, not a subscriber LAN. Its `advertised-prefixes` advertise
0.0.0.0/0 into `inside`, with local preference 200 from the active
member and 50 from the backup, so the aggregation router sends the
hosts' traffic to the active member. `advertise-when-backup` keeps
the backup's route in place so the switch is a preference change.

### The pool

`cgn-sa` is a PBA pool with outside prefix 100.64.0.0/29 less
100.64.0.0, blocks of 1024 ports, one block per mapping. It
translates the inside prefix 10.20.100.0/24 in `inside` and is
advertised to the core from the active member by `srg-nat`.

### The static mappings

10.20.100.10 is pinned to 100.64.0.2, ports 2048 to 3071.
10.20.100.11 takes whatever block the allocator gives. Each mapping
is placed on every user plane with an interface in `inside`.

### Logging

The pool's allocations go to an IPFIX collector over TCP, with
observation domain 4202. A static mapping's records carry the inside
instance's name and no session.

## Check it works

```
osvbng show user-planes
osvbng show srg
osvbng show /nat/pools
osvbng show /nat/static-mappings
osvbng show /nat/logging/collectors
osvbng nat reverse 100.64.0.2 2048
```

Both user planes run with the CGNAT profile. The pool shows two
blocks allocated, the static mappings their outside address, port
range and the user planes they are on. A host at 10.20.100.10 reaches
the core as 100.64.0.2 with a source port from 2048 to 3071, and
replies come back. The reverse lookup answers 10.20.100.10 in
`inside`. A switchover to `up-2`:

```
osvbng configure
osvbng set '/access/resilience-groups/resilience-group[name=srg-nat]/config/active-member' up-2
osvbng commit -m "srg-nat to up-2"
```

moves the default route and the outside prefix, and the host's
flows keep their outside address and port. Deleting a static mapping
releases its block and logs the deallocation.

The lab suite
[42-cgnat-standalone](https://github.com/veesix-networks/osvbng/tree/main/tests/42-cgnat-standalone)
proves this end to end, with the verifier's refusals of a circuit on
a CGNAT user plane and of bad pins. See [CGNAT](../config/cgnat.md)
for every leaf.
