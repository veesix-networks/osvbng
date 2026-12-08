# L2 wholesale

A wholesale operator cross-connects access lines to two retail ISPs
without terminating anyone. Two user planes, `up-1` and `up-2`, share
a resilience group on their access ports. Each has a handoff port
toward the retail ISPs' BNGs. Three access circuits:

- `olt-static`: S-VLANs 10 to 19, every C-VLAN, cross whole to
  isp-green, each S-VLAN as it arrived. No AAA.
- `olt-dhcp`: S-VLANs 100 to 199. Each S and C pair becomes a line
  on its first DHCP message, after RADIUS accepts it.
- `olt-packet`: S-VLANs 300 to 399. Each pair becomes a line on its
  first frame of any kind, PPPoE discovery included.

Dynamic lines go to isp-blue unless RADIUS names another group. They
keep their access C-VLAN and get an S-VLAN from 200 to 299, unless
RADIUS gives the pair.

```text
   access network                                        retail ISPs
                     +------------------------+
   S10-19   ----+----| access0  up-1 handoff0 |----+---- isp-green (S as arrived)
   S100-199     |    +------------------------+    |
   S300-399     |    +------------------------+    |
                +----| access0  up-2 handoff0 |----+---- isp-blue  (S 200-299, C kept)
                     +------------------------+
                         RADIUS 192.0.2.10
```

## The configuration

```json
{
  "user-planes": {
    "user-plane": [
      {"config": {"name": "up-1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "handoff0"}}]}},
      {"config": {"name": "up-2"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "handoff0"}}]}}
    ]
  },
  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"}}]},
  "subscriber-management": {
    "service-profiles": {"service-profile": [{"config": {"name": "lines", "acct-interim-interval": 300, "idle-timeout": 3600}}]},
    "aaa": {
      "radius": {
        "server-groups": {
          "server-group": [
            {
              "config": {"name": "g1", "nas-identifier": "l2gw-1", "dead-time": 5},
              "servers": {
                "server": [
                  {
                    "config": {
                      "address": "192.0.2.10",
                      "secret-key": "radius-secret",
                      "source-address": "192.0.2.1",
                      "timeout": 1,
                      "retransmit-attempts": 2
                    }
                  }
                ]
              }
            }
          ]
        },
        "dynamic-authorization": {
          "config": {"enabled": true, "listen-address": "192.0.2.1"},
          "clients": {"client": [{"config": {"address": "192.0.2.10", "secret-key": "coa-secret", "server-group": "g1"}}]}
        }
      },
      "policies": {
        "policy": [
          {
            "config": {"name": "lines", "authentication-provider": "RADIUS", "username-format": "$circuit$.$svlan$.$cvlan$"},
            "radius": {"config": {"authentication-group": "g1", "accounting-group": "g1", "password": "wholesale"}}
          }
        ]
      }
    },
    "subscriber-profiles": {"subscriber-profile": [{"config": {"name": "lines", "aaa-policy": "lines", "service-profile": "lines"}}]},
    "l2gw": {
      "handoff-groups": {
        "handoff-group": [
          {
            "config": {
              "name": "isp-blue",
              "parent-type": "PORT",
              "port": "handoff0",
              "outer-tpid": "DOT1Q",
              "svlan-first": 200,
              "svlan-last": 299,
              "keep-cvlan": true
            }
          },
          {"config": {"name": "isp-green", "parent-type": "PORT", "port": "handoff0", "outer-tpid": "DOT1Q"}}
        ]
      }
    }
  },
  "access": {
    "circuits": {
      "circuit": [
        {
          "config": {"id": "olt-static"},
          "l2gw": {"config": {"mode": "STATIC", "handoff-group": "isp-green"}},
          "handover": {
            "config": {"parent-type": "PORT", "port": "access0"},
            "tags": {
              "tag": [{"config": {"position": 1, "vid": 10, "vid-last": 19, "tpid": "DOT1Q"}}, {"config": {"position": 2, "any": true}}]
            }
          }
        },
        {
          "config": {"id": "olt-dhcp", "subscriber-profile": "lines"},
          "l2gw": {"config": {"mode": "DHCP", "handoff-group": "isp-blue"}},
          "handover": {
            "config": {"parent-type": "PORT", "port": "access0"},
            "tags": {
              "tag": [
                {"config": {"position": 1, "vid": 100, "vid-last": 199, "tpid": "DOT1Q"}},
                {"config": {"position": 2, "any": true}}
              ]
            }
          }
        },
        {
          "config": {"id": "olt-packet", "subscriber-profile": "lines"},
          "l2gw": {"config": {"mode": "PACKET", "handoff-group": "isp-blue"}},
          "handover": {
            "config": {"parent-type": "PORT", "port": "access0"},
            "tags": {
              "tag": [
                {"config": {"position": 1, "vid": 300, "vid-last": 399, "tpid": "DOT1Q"}},
                {"config": {"position": 2, "any": true}}
              ]
            }
          }
        }
      ]
    },
    "resilience-groups": {
      "resilience-group": [
        {
          "config": {"name": "srg-1", "virtual-mac": "02:00:5e:00:01:01", "active-member": "up-1"},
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
osvbng set / "$(cat l2gw.json)"
osvbng commit -m "l2 wholesale gateway"
```

## The parts

### Handoff groups

`isp-blue` leaves through `handoff0` with an 802.1Q outer tag and
hands out S-VLANs 200 to 299. With `keep-cvlan` a line leaves with
its own access C-VLAN and the lowest S-VLAN of the range that has
that C-VLAN free. `isp-green` has no ranges: it serves the static
map, whose S-VLANs leave as they arrived.

### The circuits

Each circuit's outer tag is a range (`vid` to `vid-last`) and its
inner tag is `any`. An L2GW circuit sets no protocol profile, no
`punt-protocol` and no `unnumbered-interface`: its `mode` decides
what is caught. The two dynamic circuits name the subscriber profile
`lines` and `isp-blue` as their default handoff group.

### AAA

The subscriber profile `lines` names the policy `lines`. It builds
the username from where the line arrived,
`$circuit$.$svlan$.$cvlan$`, for example `olt-dhcp.100.10`, never
from a MAC. DHCP carries no password, so the policy's `password`
template sends the fixed `wholesale`. Every line is accounted to the
same group, and the dynamic authorization server takes Disconnect
requests from the RADIUS server. The service profile gives each line
a 300 second interim interval and a one hour idle timeout.

RADIUS can say where a line goes. A FreeRADIUS `authorize` file:

```
olt-dhcp.100.10  Cleartext-Password := "wholesale"
        Veesix-L2GW-Handoff-Group := "isp-blue",
        Veesix-L2GW-SVLAN := 250,
        Veesix-L2GW-CVLAN := 10

olt-dhcp.101.10  Cleartext-Password := "wholesale"
        Veesix-L2GW-Handoff-Group := "isp-blue"

olt-packet.300.10  Cleartext-Password := "wholesale"
```

with the vendor dictionary from [AAA](../config/aaa.md#radius-attributes).
The first line leaves as S-VLAN 250, C-VLAN 10. The others get their
S-VLAN from the allocator and keep their C-VLAN. Every Start, Interim
and Stop carries the group and the pair the line was given.

## Check it works

```
osvbng show srg
osvbng show subscribers
osvbng show /subscriber-management/subscribers/subscriber[id=<id>]
```

Each dynamic line is a subscriber of access protocol `L2GW`, named
`olt-dhcp.100.10` and so on; the static map's traffic is no
subscriber. No IPoE or PPPoE session exists on the user planes: the
retail BNG answers DHCP and PPPoE through the gateway.

A switchover moves every line to `up-2`:

```
osvbng configure
osvbng set '/access/resilience-groups/resilience-group[name=srg-1]/config/active-member' up-2
osvbng commit -m "srg-1 to up-2"
```

On the handoff port, the new active member sends a RARP from each
dynamic line's client MAC so the handoff network learns the new path
at once. The lines, their accounting and their counters carry on.
A Disconnect-Request ends a line; a CoA-Request on a line is refused
with Unsupported-Service.

The lab suite
[53-l2gw](https://github.com/veesix-networks/osvbng/tree/main/tests/53-l2gw)
proves this with bngblaster as both the subscribers and the retail
BNG, including the allocator's pairs, interim counters, Disconnect,
the idle timeout, a CP restart with no second Access-Request, and a
switchover each way. See [L2 wholesale gateway](../config/l2gw.md)
for every leaf.
