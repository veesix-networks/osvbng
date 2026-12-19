# Routing policy

One user plane in AS 64500 peers eBGP over its uplink with a transit
router in AS 64501. Routing policy filters what it learns and shapes
what it announces: bogons, a blackhole community and a private AS in
the path are denied on the way in, and what is accepted is tagged
with a local preference, a community and a large community. The
subscriber pool is announced with an internal community, which the
export policy strips while prepending the AS twice. Connected routes
are redistributed, but only the user plane's loopback passes.

```text
  subscribers                       up-1 (AS 64500)               transit (AS 64501)
                +--------------------------------------+
  ---- S100 ----| access0                        core0 |---- 10.0.0.2
       C7       |   pool 10.1.1.0/24, lo-1 10.254.0.1  |     eBGP
                +--------------------------------------+
```

## The configuration

```json
{
  "user-planes": {
    "user-plane": [{"config": {"name": "up-1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}}]
  },
  "network-instances": {
    "network-instance": [
      {
        "config": {"name": "default", "type": "DEFAULT_INSTANCE"},
        "interfaces": {
          "interface": [
            {"config": {"id": "lo-subs", "user-plane": "up-1", "type": "LOOPBACK", "ipv4-address": ["10.1.1.1/24"]}},
            {"config": {"id": "lo-1", "user-plane": "up-1", "type": "LOOPBACK", "ipv4-address": ["10.254.0.1/32"]}},
            {"config": {"id": "core0", "user-plane": "up-1", "type": "UPLINK", "port": "core0", "ipv4-address": ["10.0.0.1/30"]}}
          ]
        },
        "protocols": {
          "protocol": [
            {
              "config": {"identifier": "BGP", "name": "bgp"},
              "bgp": {
                "global": {"config": {"as": 64500}},
                "user-planes": {"user-plane": [{"config": {"user-plane": "up-1", "router-id": "10.254.0.1"}}]},
                "address-families": {
                  "address-family": [
                    {
                      "config": {"afi-safi": "IPV4_UNICAST", "redistribute": ["CONNECTED"], "redistribute-policy": "REDIST-FILTER"}
                    }
                  ]
                },
                "neighbors": {
                  "neighbor": [
                    {
                      "config": {"address": "10.0.0.2", "user-plane": "up-1", "remote-as": 64501, "description": "the transit peer"},
                      "address-families": {
                        "address-family": [{"config": {"afi-safi": "IPV4_UNICAST", "import-policy": "PEER-IN", "export-policy": "PEER-OUT"}}]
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
    "defined-sets": {
      "prefix-sets": {
        "prefix-set": [
          {
            "config": {"name": "BOGONS-V4"},
            "prefixes": {
              "prefix": [{"config": {"sequence": 10, "prefix": "10.0.0.0/8"}}, {"config": {"sequence": 20, "prefix": "172.16.0.0/12"}}]
            }
          },
          {"config": {"name": "OWN-PREFIXES-V4"}, "prefixes": {"prefix": [{"config": {"sequence": 10, "prefix": "10.1.1.0/24"}}]}},
          {
            "config": {"name": "REDIST-ALLOWED-V4"},
            "prefixes": {"prefix": [{"config": {"sequence": 10, "prefix": "10.254.0.1/32"}}]}
          }
        ]
      },
      "community-sets": {
        "community-set": [
          {"config": {"name": "BLACKHOLE", "member": ["64500:666"]}},
          {"config": {"name": "INTERNAL-COMMS", "member": ["64500:999"]}}
        ]
      },
      "as-path-sets": {
        "as-path-set": [{"config": {"name": "PRIVATE-ASN"}, "entries": {"entry": [{"config": {"sequence": 10, "regex": "_64512_"}}]}}]
      }
    },
    "policy-definitions": {
      "policy-definition": [
        {
          "config": {"name": "PEER-IN"},
          "statements": {
            "statement": [
              {"config": {"sequence": 10, "action": "DENY", "match-prefix-set": "BOGONS-V4"}},
              {"config": {"sequence": 20, "action": "DENY", "match-community-set": "BLACKHOLE"}},
              {"config": {"sequence": 30, "action": "DENY", "match-as-path-set": "PRIVATE-ASN"}},
              {
                "config": {
                  "sequence": 100,
                  "set-local-preference": 150,
                  "set-community": "64500:100",
                  "set-community-additive": true,
                  "set-large-community": "64500:100:200",
                  "set-large-community-additive": true
                }
              }
            ]
          }
        },
        {
          "config": {"name": "PEER-OUT"},
          "statements": {
            "statement": [
              {
                "config": {
                  "sequence": 10,
                  "match-prefix-set": "OWN-PREFIXES-V4",
                  "set-as-path-prepend": "64500 64500",
                  "set-community-delete": "INTERNAL-COMMS"
                }
              },
              {"config": {"sequence": 20}}
            ]
          }
        },
        {
          "config": {"name": "REDIST-FILTER"},
          "statements": {"statement": [{"config": {"sequence": 10, "match-prefix-set": "REDIST-ALLOWED-V4"}}]}
        },
        {
          "config": {"name": "TAG-INTERNAL"},
          "statements": {"statement": [{"config": {"sequence": 10, "set-community": "64500:999", "set-community-additive": true}}]}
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
            "active-policy": "TAG-INTERNAL"
          }
        }
      ]
    },
    "aaa": {
      "policies": {"policy": [{"config": {"name": "mac", "authentication-provider": "ACCEPT_ALL", "username-format": "$mac-address$"}}]}
    },
    "subscriber-profiles": {
      "subscriber-profile": [{"config": {"name": "homes", "aaa-policy": "mac", "service-profile": "basic", "ipv4-pool": ["homes"]}}]
    },
    "ipoe": {
      "profiles": {
        "profile": [
          {
            "config": {"name": "dhcp-std", "mode": "SERVER"},
            "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET", "lease-time": 300}}
          }
        ]
      }
    }
  },
  "access": {
    "circuits": {
      "circuit": [
        {
          "config": {
            "id": "ac-1",
            "punt-protocol": ["DHCPV4"],
            "unnumbered-interface": "lo-subs",
            "subscriber-profile": "homes",
            "ipoe-profile": "dhcp-std"
          },
          "handover": {
            "config": {"parent-type": "PORT", "port": "access0"},
            "tags": {"tag": [{"config": {"position": 1, "vid": 100, "tpid": "DOT1Q"}}, {"config": {"position": 2, "vid": 7}}]}
          }
        }
      ]
    },
    "resilience-groups": {
      "resilience-group": [
        {
          "config": {"name": "srg-1", "virtual-mac": "02:00:5e:00:01:01", "gateway-ipv4-address": ["10.1.1.1"], "active-member": "up-1"},
          "members": {"member": [{"config": {"user-plane": "up-1", "logical-port": ["access0"]}}]}
        }
      ]
    }
  }
}
```

```
osvbng configure
osvbng set / "$(cat routing-policy.json)"
osvbng commit -m "transit peering with policy"
```

## The parts

### The session

The default instance's BGP runs on `up-1` with router id 10.254.0.1.
The neighbor 10.0.0.2 is on `up-1`, in AS 64501, and its
`IPV4_UNICAST` family names `PEER-IN` as import policy and
`PEER-OUT` as export policy. FRR exchanges no routes on an eBGP
session without a policy in each direction, so both are needed.

### The sets

- `BOGONS-V4` lists 10.0.0.0/8 and 172.16.0.0/12. With no `le`, each
  entry matches that exact prefix.
- `OWN-PREFIXES-V4` is the subscriber pool, 10.1.1.0/24.
- `REDIST-ALLOWED-V4` is the loopback, 10.254.0.1/32.
- `BLACKHOLE` and `INTERNAL-COMMS` are standard community sets.
- `PRIVATE-ASN` matches any path through AS 64512.

### Import: PEER-IN

Statements run in sequence order and the first match decides.
Statements 10, 20 and 30 deny by prefix set, community set and
AS-path set. Statement 100 has no match condition, so it matches
everything left, permits it, sets local preference 150 and adds
64500:100 and 64500:100:200 to the communities already on the route.

### Export: PEER-OUT

Statement 10 matches the pool, prepends 64500 twice and deletes the
`INTERNAL-COMMS` members. Statement 20 permits everything else
unchanged; without it, everything but the pool would be denied.

### The pool's policy

The pool is bound to `srg-1`, a one-member resilience group, so
`up-1` announces it. Its `active-policy` is `TAG-INTERNAL`, which
adds 64500:999 when the route is originated. `PEER-OUT` takes that
community off again toward the transit router, so it stays inside
the AS.

### Redistribution

The family redistributes `CONNECTED` through `REDIST-FILTER`, which
permits `REDIST-ALLOWED-V4` alone: the loopback is announced, the
link prefix is not.

## Check it works

The BGP session and what it exchanged, from the user plane's FRR:

```
osvbng show 'osvbng-show:/bgp-summary[user-plane=up-1]'
osvbng show 'osvbng-show:/bgp-neighbors[user-plane=up-1]'
```

The applied policy objects:

```
osvbng show /routing-policy
```

On the transit router, the pool 10.1.1.0/24 arrives with AS path
`64500 64500 64500` and without 64500:999, and 10.254.0.1/32 is the
only connected route learnt from the user plane. On the user plane,
accepted routes carry local preference 150 and both communities;
10.0.0.0/8, 172.16.0.0/12, a route tagged 64500:666 and a route
through AS 64512 are absent.

The lab suite
[77-guide-routing-policy](https://github.com/veesix-networks/osvbng/tree/main/tests/77-guide-routing-policy)
follows this page: it commits the configuration above as printed, with
the commands above, and reads what this section says through the
commands it names and on the transit router.
[13-routing-policy](https://github.com/veesix-networks/osvbng/tree/main/tests/13-routing-policy)
proves each of these in depth on a live session, and a subscriber's traffic
over the exchanged routes. See [routing policy](../config/routing-policy.md)
for every leaf.
