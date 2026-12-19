# PPPoE

One user plane terminates dual-stack PPPoE sessions on a double-tagged
circuit, S-VLAN 100 and C-VLAN 7. Subscribers authenticate by CHAP or
PAP against a local user list, take an IPv4 address and DNS servers
from a pool in IPCP, and form their IPv6 WAN address from a /64 the
link's Router Advertisement carries while DHCPv6 inside the session
delegates them a /56. The user plane answers and sends the LCP echoes.

```text
  PPPoE clients                     up-1                        core
                +--------------------------------------+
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
    "service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
    "ipv4-pools": {"ipv4-pool": [{"config": {"name": "homes", "prefix": "10.1.1.0/24", "range-start": "10.1.1.10", "range-end": "10.1.1.99", "dns-server": ["9.9.9.9", "149.112.112.112"]}}]},
    "pd-pools": {
      "pd-pool": [
        {"config": {"name": "homes-slaac", "prefix": "2001:db8:3::/48", "delegated-length": 64}},
        {"config": {"name": "homes-pd", "prefix": "2001:db8:300::/40", "delegated-length": 56}}
      ]
    },
    "aaa": {
      "policies": {"policy": [{"config": {"name": "local", "authentication-provider": "LOCAL", "username-format": "$peer-id$"}}]},
      "users": {"user": [{"config": {"username": "user1", "enabled": true, "password": "test"}}]}
    },
    "subscriber-profiles": {
      "subscriber-profile": [
        {"config": {"name": "homes", "aaa-policy": "local", "service-profile": "basic", "ipv4-pool": ["homes"], "slaac-pool": ["homes-slaac"], "pd-pool": ["homes-pd"]}}
      ]
    },
    "pppoe": {
      "profiles": {
        "profile": [
          {
            "config": {"name": "ppp-std", "ac-name": "bng-1", "echo-interval": 5, "echo-misses": 3},
            "ipv6": {
              "config": {
                "enabled": true,
                "server-duid": "bng-1",
                "preferred-lifetime": 60,
                "valid-lifetime": 120,
                "renewal-time": 15,
                "rebinding-time": 45,
                "ra-interval": 6,
                "dns-server": ["2001:db8::53"],
                "dns-search": ["example.net"]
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
          "config": {"id": "olt1", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "lo-subs", "subscriber-profile": "homes", "pppoe-profile": "ppp-std"},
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
osvbng commit -m "PPPoE"
```

## The parts

**User plane, loopback and uplink.** As in the [IPoE guide](ipoe.md):
`lo-subs` holds the gateway addresses the circuit borrows, `core0` is
the uplink.

**Pools.** IPv4 addresses come from 10.1.1.10 to 10.1.1.99, and the
pool's two DNS servers are the primary and secondary DNS of IPCP.
`homes-slaac` delegates /64s: each session's SLAAC prefix, advertised
in the RA on its link. `homes-pd` delegates /56s by DHCPv6. A profile
may not use one pool for both. There is no `ipv6-pool`: the RA's M flag
is clear and the client's WAN address is its SLAAC one. See
[Address pools](../config/address-pools.md).

**AAA.** The `local` policy's username is `$peer-id$`, the name the
client sends in CHAP or PAP, checked with its password against the
local users. A wrong password is refused at authentication and nothing
is installed. See [AAA](../config/aaa.md).

**PPPoE profile.** `ac-name` is the AC-Name in every PADO, which every
client logs; it is mandatory. `authentication` is left at
`CHAP_THEN_PAP`: CHAP is requested, and a client that asks for PAP gets
PAP. The user plane sends an LCP Echo-Request every 5 seconds and ends
a session after 3 unanswered; the defaults are 30 and 3. The `ipv6`
half negotiates IPv6CP and serves DHCPv6 in the session with short lab
timers; the RA is sent every 6 seconds at most. See
[PPPoE and PPP](../config/pppoe.md).

**Circuit.** `olt1` matches 802.1Q 100 outside and 7 inside on
`access0`, punts PPPoE discovery and session control, and binds the
subscriber and PPPoE profiles. See [Circuits](../config/circuits.md).

**Resilience group.** A one-member group on `access0`. IPv6CP needs
it: our interface identifier on every session is derived from the
group's virtual MAC, so our link-local is the group's, and a port in no
group comes up IPv4-only.

As in the IPoE guide, the pools have no resilience group and are not
advertised; route them toward 10.100.0.1 on the core, or see
[Routing](../config/routing.md).

## Check it works

```bash
osvbng show user-planes
osvbng show subscribers
osvbng show /subscriber-management/subscribers/subscriber[id=<id>]
```

The session is `PPPOE`, `ESTABLISHED`, username `user1`, with its IPv4
address. Under `pppoe` it shows the PPPoE session id, the
authentication protocol (`CHAP` or `PAP`) and `ACCEPTED`, both MRUs,
`ipcp-opened` and `ipv6cp-opened` true, and both IPv6CP interface
identifiers; under `ipv6-lease/ia-pd` the delegated /56.

```bash
osvbng show pools
osvbng show /subscriber-management/pppoe/statistics/state/counters
```

`homes-slaac` and `homes-pd` each show one allocated. The PPPoE
counters show the PADO and PADS sent, `sessions-installed`,
`ipv6cp-opened` and the DHCPv6 Reply over PPP.

## The lab suites

[tests/72-guide-pppoe](https://github.com/veesix-networks/osvbng/tree/main/tests/72-guide-pppoe)
follows this page: it commits the configuration above as printed, with
the commands above, brings `user1` up by CHAP and by PAP with
bngblaster, reads every statement of "Check it works" through the
commands it names, and tries a wrong password. The same suite then builds this configuration
a second way, as an engineer at the CLI would: a command at a time
from `walk.txt` beside it, first in order with a commit a step, then
three times with a person's detours chosen by a seed (a mistyped
word, a value of the wrong type, a wrong value noticed and fixed, `?`
part way down a command, a discard, a step committed ahead of the one
it needs). Each run must end at exactly the configuration above, and
the box it built must serve its subscribers.

[tests/07-pppoe-local](https://github.com/veesix-networks/osvbng/tree/main/tests/07-pppoe-local)
proves the protocol in depth on a configuration of the same shape: the user plane
advertising the echo offload; user1 admitted by CHAP and then by PAP,
dual-stack, with a SLAAC /64 from the slaac-pool and a /56 from the
pd-pool; the RA inside the session from the group's link-local with M
clear, O set and the prefix; the gateway's link-local answered over the
link; the user plane answering and sending the echoes with none punted
to the control plane; traffic both ways; the client's
Terminate-Request ending the session; IPv6CP closing alone taking both
prefixes and the client soliciting again on the same session; an IPv6
source outside the session's prefixes dropped and counted; an
IPv4-only client rejecting IPv6CP and coming up IPv4-only; and a wrong
password refused.
