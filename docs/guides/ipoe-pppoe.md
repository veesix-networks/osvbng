# IPoE and PPPoE

One box serves IPoE and PPPoE subscribers on the same access port, both
dual-stack: IPoE on a single-tagged circuit, VLAN 200, admitted by MAC
address with no credential check; PPPoE on a double-tagged circuit,
S-VLAN 100 and C-VLAN 7, authenticated against a local user. Both
borrow the same gateway loopback and take IPv4 addresses from the same
pool. The user plane runs two forwarding workers, and static default
routes point at the core router.

```text
  IPoE (VLAN 200)                   up-1                        core
  PPPoE (S100 C7)  +-----------------------------------+
  -----------------| access0                     core0 |---- 10.100.0.2
                   |  gateway 10.1.1.1, 2001:db8:1::1  |     2001:db8:ffff::2
                   +-----------------------------------+
```

## The configuration

```json
{
  "user-planes": {
    "user-plane": [
      {
        "config": {"name": "up-1"},
        "dataplane": {"config": {"workers": 2, "packet-buffers": 65536}},
        "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}
      }
    ]
  },
  "network-instances": {
    "network-instance": [
      {
        "config": {"name": "default", "type": "DEFAULT_INSTANCE"},
        "interfaces": {
          "interface": [
            {"config": {"id": "lo-subs", "user-plane": "up-1", "type": "LOOPBACK", "ipv4-address": ["10.1.1.1/24"], "ipv6-address": ["2001:db8:1::1/64"]}},
            {"config": {"id": "core0", "user-plane": "up-1", "type": "UPLINK", "port": "core0", "ipv4-address": ["10.100.0.1/24"], "ipv6-address": ["2001:db8:ffff::1/64"]}}
          ]
        },
        "protocols": {
          "protocol": [
            {
              "config": {"identifier": "STATIC", "name": "static"},
              "static-routes": {
                "static-route": [
                  {"config": {"prefix": "0.0.0.0/0", "user-plane": "up-1", "next-hop": "10.100.0.2"}},
                  {"config": {"prefix": "::/0", "user-plane": "up-1", "next-hop": "2001:db8:ffff::2"}}
                ]
              }
            }
          ]
        }
      }
    ]
  },
  "subscriber-management": {
    "service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
    "ipv4-pools": {"ipv4-pool": [{"config": {"name": "homes", "prefix": "10.1.1.0/24", "range-start": "10.1.1.10", "range-end": "10.1.1.99", "dns-server": ["9.9.9.9"]}}]},
    "ipv6-pools": {"ipv6-pool": [{"config": {"name": "homes-na", "prefix": "2001:db8:2::/64"}}]},
    "pd-pools": {
      "pd-pool": [
        {"config": {"name": "homes-pd", "prefix": "2001:db8:100::/40", "delegated-length": 56}},
        {"config": {"name": "ppp-slaac", "prefix": "2001:db8:3::/48", "delegated-length": 64}},
        {"config": {"name": "ppp-pd", "prefix": "2001:db8:300::/40", "delegated-length": 56}}
      ]
    },
    "aaa": {
      "policies": {
        "policy": [
          {"config": {"name": "by-mac", "authentication-provider": "ACCEPT_ALL", "username-format": "$mac-address$"}},
          {"config": {"name": "local", "authentication-provider": "LOCAL", "username-format": "$peer-id$"}}
        ]
      },
      "users": {"user": [{"config": {"username": "user1", "enabled": true, "password": "test"}}]}
    },
    "subscriber-profiles": {
      "subscriber-profile": [
        {"config": {"name": "homes-ipoe", "aaa-policy": "by-mac", "service-profile": "basic", "ipv4-pool": ["homes"], "ipv6-pool": ["homes-na"], "pd-pool": ["homes-pd"]}},
        {"config": {"name": "homes-ppp", "aaa-policy": "local", "service-profile": "basic", "ipv4-pool": ["homes"], "slaac-pool": ["ppp-slaac"], "pd-pool": ["ppp-pd"]}}
      ]
    },
    "ipoe": {
      "profiles": {
        "profile": [
          {
            "config": {"name": "dual-stack", "mode": "SERVER"},
            "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET", "lease-time": 60, "renewal-time": 20, "rebinding-time": 40}},
            "ipv6": {"config": {"enabled": true, "server-duid": "bng-1", "preferred-lifetime": 60, "valid-lifetime": 60, "renewal-time": 20, "rebinding-time": 40, "ra-interval": 5, "dns-server": ["2001:db8::53"]}}
          }
        ]
      }
    },
    "pppoe": {
      "profiles": {
        "profile": [
          {
            "config": {"name": "ppp-std", "ac-name": "bng-1", "echo-interval": 5, "echo-misses": 3},
            "ipv6": {"config": {"enabled": true, "server-duid": "bng-1", "preferred-lifetime": 60, "valid-lifetime": 120, "renewal-time": 15, "rebinding-time": 45, "ra-interval": 6, "dns-server": ["2001:db8::53"]}}
          }
        ]
      }
    }
  },
  "access": {
    "circuits": {
      "circuit": [
        {
          "config": {"id": "ipoe", "punt-protocol": ["DHCPV4", "DHCPV6"], "unnumbered-interface": "lo-subs", "subscriber-profile": "homes-ipoe", "ipoe-profile": "dual-stack"},
          "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 200}}]}}
        },
        {
          "config": {"id": "pppoe", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "lo-subs", "subscriber-profile": "homes-ppp", "pppoe-profile": "ppp-std"},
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
          "config": {"name": "access0", "virtual-mac": "02:00:5e:00:01:01", "gateway-ipv4-address": ["10.1.1.1"], "gateway-ipv6-address": ["2001:db8:1::1"], "active-member": "up-1"},
          "members": {"member": [{"config": {"user-plane": "up-1", "logical-port": ["access0"]}}]}
        }
      ]
    }
  }
}
```

On one box under Docker Compose, commit it before the user plane first
starts, so the dataplane launches with its two workers (see
[One box](../deploy/one-box.md)):

```bash
osvbng configure
osvbng set / "$(cat config.json)"
osvbng commit -m "IPoE and PPPoE"
```

## The parts

**One circuit per protocol.** A circuit is a port and a tag stack, so
the two protocols are told apart by VLAN: `ipoe` on 200, `pppoe` on
100 inside 7. Each circuit punts its own protocols and binds its own
subscriber profile and protocol profile. See
[Circuits](../config/circuits.md).

**Two subscriber profiles.** `homes-ipoe` admits by MAC address
(`ACCEPT_ALL`, so every client is accepted and its MAC is its
username) and addresses by DHCP: an IPv4 address, an IA_NA address and
a /56. `homes-ppp` authenticates the PPP name and password against the
local users and addresses by IPCP, SLAAC and a /56 by DHCPv6. Both name
the IPv4 pool `homes`, so the two protocols share one address range.
See [Subscriber and service profiles](../config/subscriber-profiles.md)
and [AAA](../config/aaa.md).

**Separate IPv6 pools.** The IPoE profile's IA_NA pool and delegation
pool, the PPPoE profile's /64 SLAAC pool and its delegation pool. A
SLAAC pool delegates /64s and cannot also be a profile's `pd-pool`. See
[Address pools](../config/address-pools.md).

**Protocol profiles.** `dual-stack` is the control plane's own DHCP
server for both families; `ppp-std` is the PPPoE profile with IPv6CP.
Their timers are short for the lab. See [IPoE and DHCP](../config/ipoe.md)
and [PPPoE and PPP](../config/pppoe.md).

**Static default routes.** `static` under the default instance sends
0.0.0.0/0 and ::/0 from `up-1` to the core router. The core needs
routes back to the pools through 10.100.0.1 and 2001:db8:ffff::1. See
[Routing](../config/routing.md).

**Launch settings.** Two workers and 65536 packet buffers per NUMA
node. These are read when the dataplane starts; changing them later is
a `dataplane-restart` change, see
[User planes](../config/user-planes.md).

**Resilience group.** A one-member group on `access0` gives both
circuits the gateway's virtual MAC and IPv6 link-local; PPPoE's IPv6CP
needs it.

## Check it works

```bash
osvbng show user-planes
osvbng show subscribers
osvbng show pools
```

`up-1` is associated with `pending-dataplane-restart` false. There is
one `IPOE` session on circuit `ipoe` and one `PPPOE` session on circuit
`pppoe`, both `ESTABLISHED`; `homes` shows two addresses allocated.

```bash
osvbng show /subscriber-management/statistics/sessions
```

counts the sessions by protocol, group and user plane.

## The lab suites

[tests/73-guide-ipoe-pppoe](https://github.com/veesix-networks/osvbng/tree/main/tests/73-guide-ipoe-pppoe)
follows this page: it commits the configuration above as printed, with
the commands above, starts the dataplane with its two workers, brings
one subscriber of each protocol up with bngblaster and reads every
statement of "Check it works" through the commands it names. The same suite then builds this configuration
a second way, as an engineer at the CLI would: a command at a time
from `walk.txt` beside it, first in order with a commit a step, then
three times with a person's detours chosen by a seed (a mistyped
word, a value of the wrong type, a wrong value noticed and fixed, `?`
part way down a command, a discard, a step committed ahead of the one
it needs). Each run must end at exactly the configuration above, and
the box it built must serve its subscribers.

[tests/49-box-compose](https://github.com/veesix-networks/osvbng/tree/main/tests/49-box-compose)
runs a configuration of the same shape on a host with a ConnectX-5, the box brought
up by `deploy/box`'s compose file: the configuration committed before
the user plane exists, the user plane converged with the dataplane on
the configured workers, one IPoE and one PPPoE subscriber online dual
stack through the port with every flow verified, and the sessions held
across a restart of the control plane's container and of the user
plane's. [tests/55-scale-mlx5](https://github.com/veesix-networks/osvbng/tree/main/tests/55-scale-mlx5)
runs two circuits of the same shape at 50,000 subscribers each; the figures are
on [Measured scale](../hardware/scale.md).
