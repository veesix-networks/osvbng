# IPoE

One user plane serves dual-stack IPoE subscribers. They arrive on a
double-tagged circuit, S-VLAN 100 and C-VLAN 7, on the access port. The
access node inserts DHCP option 82, and the subscriber's remote id is
the username a local user list is checked against: an enabled user
comes online with an IPv4 address, an IPv6 address and a delegated /56
in one session, a disabled one is refused. The control plane is the
DHCP server for both families.

```text
  subscribers                       up-1                        core
  (option 82)   +--------------------------------------+
  ---- S100 ----| access0                        core0 |---- 10.100.0.2
       C7       |   gateway 10.1.1.1, 2001:db8:1::1    |     2001:db8:ffff::2
                +--------------------------------------+
```

## The configuration

```json
{
  "user-planes": {
    "user-plane": [
      {"config": {"name": "up-1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}}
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
        }
      }
    ]
  },
  "subscriber-management": {
    "service-profiles": {"service-profile": [{"config": {"name": "basic", "stats-interval": 10}}]},
    "ipv4-pools": {"ipv4-pool": [{"config": {"name": "homes", "prefix": "10.1.1.0/24", "range-start": "10.1.1.10", "range-end": "10.1.1.99", "dns-server": ["9.9.9.9"]}}]},
    "ipv6-pools": {"ipv6-pool": [{"config": {"name": "homes-na", "prefix": "2001:db8:2::/64"}}]},
    "pd-pools": {"pd-pool": [{"config": {"name": "homes-pd", "prefix": "2001:db8:100::/40", "delegated-length": 56}}]},
    "aaa": {
      "policies": {"policy": [{"config": {"name": "by-line", "authentication-provider": "LOCAL", "username-format": "$remote-id$"}}]},
      "users": {"user": [
        {"config": {"username": "DEV-1", "enabled": true}},
        {"config": {"username": "DEV-2", "enabled": false}}
      ]}
    },
    "subscriber-profiles": {
      "subscriber-profile": [
        {"config": {"name": "homes", "aaa-policy": "by-line", "service-profile": "basic", "ipv4-pool": ["homes"], "ipv6-pool": ["homes-na"], "pd-pool": ["homes-pd"]}}
      ]
    },
    "ipoe": {
      "profiles": {
        "profile": [
          {
            "config": {"name": "dual-stack", "mode": "SERVER"},
            "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET", "lease-time": 300}},
            "ipv6": {"config": {"enabled": true, "server-duid": "bng-1", "preferred-lifetime": 60, "valid-lifetime": 120, "ra-interval": 10, "dns-server": ["2001:db8::53"], "dns-search": ["example.net"]}}
          }
        ]
      }
    }
  },
  "access": {
    "circuits": {
      "circuit": [
        {
          "config": {"id": "olt1", "punt-protocol": ["DHCPV4", "DHCPV6"], "unnumbered-interface": "lo-subs", "subscriber-profile": "homes", "ipoe-profile": "dual-stack"},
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

Commit it whole:

```bash
osvbng configure
osvbng set / "$(cat config.json)"
osvbng commit -m "IPoE"
```

## The parts

**User plane and ports.** `up-1` is the name the user plane's agent
associates under; `access0` and `core0` are role names the node binds
to its devices. See [User planes](../config/user-planes.md).

**Loopback and uplink.** `lo-subs` holds the subscriber gateway
addresses, 10.1.1.1/24 and 2001:db8:1::1/64. The circuit borrows them
(`unnumbered-interface`), so subscribers see 10.1.1.1 as their router.
`core0` is the uplink. See
[Network instances](../config/network-instances.md).

**Pools.** IPv4 addresses come from 10.1.1.10 to 10.1.1.99, outside the
loopback's own address. IA_NA addresses are /128s from 2001:db8:2::/64
and every subscriber gets a /56 from 2001:db8:100::/40. Subscribers get
9.9.9.9 as their DNS server. See
[Address pools](../config/address-pools.md).

**AAA.** The `by-line` policy builds the username from the remote id
the access node put in option 82, and checks it against the local
users: `DEV-1` is admitted, `DEV-2` is refused. Option 82 rides the
DHCPv4 DISCOVER; a DHCPv6 Solicit carries a line id only inside an
LDRA's Relay-forward. A dual-stack client's IPv6 rides the session its
DHCPv4 exchange admitted, so it needs nothing more, but a Solicit on
its own, with no LDRA in the access network, builds an empty username
and is refused. A client whose DISCOVER carries no option 82 is refused
the same way before anything is offered. See [AAA](../config/aaa.md).

**Profiles.** The subscriber profile `homes` ties the AAA policy, the
service profile and the three pools together; the circuit names it.
The service profile `basic` has the user plane report each session's
counters every 10 seconds. See
[Subscriber and service profiles](../config/subscriber-profiles.md).

**IPoE profile.** `dual-stack` is a `SERVER` profile for both families:
a 300-second DHCPv4 lease with the pool's mask and the gateway as the
router, and DHCPv6 with a 60-second preferred and 120-second valid
lifetime, an RA every 10 seconds at most and DNS by RDNSS and DHCPv6.
Short timers suit a lab; the defaults (3600 and 7200, an RA every 600
seconds) suit a network. See [IPoE and DHCP](../config/ipoe.md).

**Circuit.** `olt1` matches outer tag 100 and inner tag 7 on `access0`,
both 802.1Q, punts DHCPv4 and DHCPv6, and binds the subscriber and IPoE
profiles. See [Circuits](../config/circuits.md).

**Resilience group.** A one-member group on `access0`. The user plane
answers ARP and Neighbor Solicitation for the gateway addresses with
the virtual MAC, and the IPv6 gateway's link-local is derived from it.
A second user plane joins the same group to make the pair, see
[A resilient pair](resilient-pair.md).

The pools have no resilience group, so nothing advertises them to the
core: route 10.1.1.0/24, 2001:db8:2::/64 and 2001:db8:100::/40 toward
10.100.0.1 on the core, or advertise them in BGP (see
[Routing](../config/routing.md)). A default route on the BNG is in the
[IPoE and PPPoE guide](ipoe-pppoe.md).

## Check it works

The user plane is associated and applied the configuration:

```bash
osvbng show user-planes
osvbng show components
```

`up-1` shows `associated` true and `last-audit-clean` true, and every
component's `last-diff-size` is 0.

A subscriber is online:

```bash
osvbng show subscribers
osvbng show /subscriber-management/subscribers/subscriber[id=<id>]
```

The entry is `IPOE`, `ESTABLISHED`, on circuit `olt1`, username
`DEV-1`, with its IPv4 address, `ipv4-lease`, `ipv6-lease/ia-na` and
`ipv6-lease/ia-pd`, the option 82 remote id under `dhcpv4`, and
`counters` rising every 10 seconds while it passes traffic.

The pools and the DHCP counters follow:

```bash
osvbng show pools
osvbng show /subscriber-management/ipoe/statistics/state/counters
```

With one subscriber, `homes` shows 1 allocated and 89 free, and
`homes-pd` 1 and 65535. The counters show one `dhcpv4-offers`, one
`dhcpv4-acks` and one `dhcpv6-replies`, and no `dhcpv4-naks`.

The refusal of `DEV-2` is in the control plane's log as `dhcpv4
admission refused`, with the reason `local user "DEV-2" is disabled`.

To end a session from the control plane:

```bash
osvbng clear subscriber <id> -m "test"
```

## The lab suites

[tests/71-guide-ipoe](https://github.com/veesix-networks/osvbng/tree/main/tests/71-guide-ipoe)
follows this page: it commits the configuration above as printed, with
the commands above, brings `DEV-1` and `DEV-2` up on the circuit with
bngblaster and reads every statement of "Check it works" through the
commands it names. The same suite then builds this configuration
a second way, as an engineer at the CLI would: a command at a time
from `walk.txt` beside it, first in order with a commit a step, then
three times with a person's detours chosen by a seed (a mistyped
word, a value of the wrong type, a wrong value noticed and fixed, `?`
part way down a command, a discard, a step committed ahead of the one
it needs). Each run must end at exactly the configuration above, and
the box it built must serve its subscribers.

[tests/04-ipoe-local](https://github.com/veesix-networks/osvbng/tree/main/tests/04-ipoe-local)
proves the protocol in depth on a configuration of the same shape
(with a second circuit on C-VLAN 8): the enabled user online dual-stack in one
session under Rapid Commit, the pool counts following the lease, the
disabled user refused for both families, traffic forwarding both ways
in both families, the session's counters in the state tree and in the
metrics scrape, the TCP MSS clamped to Ethernet's, the IPv6 renewal
answered from the same binding, the Release ending the session, the
Advertise and Request path without Rapid Commit, and a client with no
access line refused at authentication.
