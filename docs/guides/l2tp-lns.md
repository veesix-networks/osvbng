# L2TP LNS

One user plane is an L2TP network server. Two LACs of a partner open
tunnels to it and hand over their subscribers' PPP sessions; the LNS
authenticates each subscriber itself, then serves it as it would a
PPPoE subscriber: an IPv4 address from a pool, and IPv6 with SLAAC,
an IA_NA address and a delegated prefix over DHCPv6 inside the PPP
link.

```text
   partner LACs                              up-1
                     +---------------------------------------------+
  10.100.0.11 lac1 --| core0                                       |
  10.100.0.12 lac2 --|   tunnel group tg-partner at 192.0.2.1      |
  (secret)           |   subscribers 10.1.1.0/24, 2001:db8:2::/64  |
                     +---------------------------------------------+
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
            {
              "config": {
                "id": "lo-subs",
                "user-plane": "up-1",
                "type": "LOOPBACK",
                "ipv4-address": ["10.1.1.1/24"],
                "ipv6-address": ["2001:db8:1::1/64"]
              }
            },
            {
              "config": {
                "id": "core0",
                "user-plane": "up-1",
                "type": "UPLINK",
                "port": "core0",
                "ipv4-address": ["10.100.0.1/24"],
                "ipv6-address": ["2001:db8:ffff::1/64"]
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
        {
          "config": {
            "name": "homes",
            "prefix": "10.1.1.0/24",
            "range-start": "10.1.1.10",
            "range-end": "10.1.1.99",
            "dns-server": ["9.9.9.9"]
          }
        }
      ]
    },
    "ipv6-pools": {"ipv6-pool": [{"config": {"name": "homes6", "prefix": "2001:db8:2::/64"}}]},
    "pd-pools": {
      "pd-pool": [
        {"config": {"name": "homes-slaac", "prefix": "2001:db8:3::/48", "delegated-length": 64}},
        {"config": {"name": "homes-pd", "prefix": "2001:db8:300::/40", "delegated-length": 56}}
      ]
    },
    "aaa": {
      "policies": {"policy": [{"config": {"name": "local", "authentication-provider": "LOCAL", "username-format": "$peer-id$"}}]},
      "users": {
        "user": [
          {"config": {"username": "user1", "enabled": true, "password": "test"}},
          {"config": {"username": "user3", "enabled": true, "password": "test"}}
        ]
      }
    },
    "subscriber-profiles": {
      "subscriber-profile": [
        {
          "config": {
            "name": "homes",
            "aaa-policy": "local",
            "service-profile": "basic",
            "ipv4-pool": ["homes"],
            "slaac-pool": ["homes-slaac"],
            "ipv6-pool": ["homes6"],
            "pd-pool": ["homes-pd"]
          }
        }
      ]
    },
    "l2tp": {
      "tunnel-profiles": {"tunnel-profile": [{"config": {"name": "lns", "host-name": "bng-1-lns", "max-retransmissions-not-established": 2}}]},
      "profiles": {
        "profile": [
          {
            "config": {"name": "lns-std", "tunnel-profile": "lns", "echo-interval": 30, "echo-misses": 3},
            "ipv6": {
              "config": {
                "enabled": true,
                "server-duid": "bng-1",
                "preferred-lifetime": 3600,
                "valid-lifetime": 7200,
                "renewal-time": 1800,
                "rebinding-time": 2880,
                "dns-server": ["2001:db8::53"]
              }
            }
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
            "id": "tg-partner",
            "unnumbered-interface": "lo-subs",
            "resilience-groups": ["srg-1"],
            "subscriber-profile": "homes",
            "l2tp-profile": "lns-std"
          },
          "handover": {
            "config": {"parent-type": "L2TP", "network-instance": "default", "setup-rate": 50, "setup-burst": 50},
            "peers": {
              "peer": [
                {"config": {"prefix": "10.100.0.11/32", "host-name": "lac1"}},
                {"config": {"prefix": "10.100.0.12/32", "host-name": "lac2", "secret": "tunnel-secret"}}
              ]
            }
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
            "active-member": "up-1"
          },
          "local-addresses": {"local-address": [{"config": {"network-instance": "default", "address": "192.0.2.1"}}]},
          "members": {"member": [{"config": {"user-plane": "up-1", "logical-port": ["access0"]}}]}
        }
      ]
    }
  }
}
```

```
osvbng configure
osvbng set / "$(cat l2tp-lns.json)"
osvbng commit -m "l2tp lns"
```

## The parts

### The tunnel group

An LNS tunnel group is an access circuit whose handover parent is
`L2TP`. `tg-partner` is reached in the `default` instance and lists
the LACs that may open tunnels, by source prefix: lac1 must send Host
Name `lac1`, lac2 Host Name `lac2` and must answer the tunnel secret.
A first message from any other source is dropped on the user plane
and never answered. `setup-rate` and `setup-burst` limit the first
SCCRQs the user plane passes to the CP, 50 a second.

The address the LACs open their tunnels to is not configured on the
circuit: it is the local address of the circuit's resilience group
`srg-1`, 192.0.2.1, which moves with the group.

### The l2tp profile

The circuit names `lns-std`, the LNS's protocol profile. It runs its
tunnels with the tunnel profile `lns` (Host Name `bng-1-lns`, and 2
retransmissions before giving up on a tunnel in establishment).
`proxy-lcp` and `proxy-authentication` keep their default,
`RENEGOTIATE`: the LNS negotiates LCP and authenticates the
subscriber itself, CHAP first, against the local users. The LCP echo
is generated by the user plane every 30 seconds, and three misses end
the session. `ipv6` turns on IPv6CP, the router advertisement and
DHCPv6 inside the link, with the in-band server's DUID and lifetimes.

### The subscribers

The subscriber profile `homes` gives each session an address from
`homes`, a SLAAC /64 from `homes-slaac`, an IA_NA address from
`homes6` and a /56 from `homes-pd`. The circuit is unnumbered to
`lo-subs`, whose addresses are the gateways.

A subscriber with a static address or a routed block from RADIUS
(Framed-IP-Address, Framed-Route) needs those advertised from the LNS
that holds the call: set `subscriber-routes` on the group and
redistribute `SUBSCRIBER`, see
[Subscriber routes](../resilience/groups.md#subscriber-routes).

## Check it works

```
osvbng show subscribers
osvbng show /subscriber-management/l2tp/tunnels
osvbng show /subscriber-management/l2tp/statistics
osvbng show /subscriber-management/subscribers/subscriber[id=<id>]/state/l2tp
```

Each LAC's tunnel is `ESTABLISHED` with role `LNS`, local address
192.0.2.1 and the LAC as peer; lac2's shows `authenticated`. Each
subscriber is a session of access protocol `L2TP` with its IPv4
address, its IPv6 address and its delegated prefix; its `l2tp` state
shows the tunnel, the session ids and that proxy LCP and proxy
authentication were `RENEGOTIATED`. A second call on an established
tunnel is a second session on the same tunnel.

The lab suite
[75-guide-l2tp-lns](https://github.com/veesix-networks/osvbng/tree/main/tests/75-guide-l2tp-lns)
follows this page: it commits the configuration above as printed, with
the commands above, and reads what this section says through the
commands it names, with xl2tpd as the two LACs and pppd as their
subscribers. The same suite then builds this configuration
a second way, as an engineer at the CLI would: a command at a time
from `walk.txt` beside it, first in order with a commit a step, then
three times with a person's detours chosen by a seed (a mistyped
word, a value of the wrong type, a wrong value noticed and fixed, `?`
part way down a command, a discard, a step committed ahead of the one
it needs). Each run must end at exactly the configuration above, and
the box it built must serve its subscribers. [46-l2tp-lns](https://github.com/veesix-networks/osvbng/tree/main/tests/46-l2tp-lns)
proves the protocol in depth on a configuration of the same shape, on
both the userspace and the kernel data path, including a challenge
both ways, the user plane's LCP echo, the four ways a session ends,
a refused source and IPv6 inside the session. See
[L2TP](../config/l2tp.md#lns) for every leaf.
