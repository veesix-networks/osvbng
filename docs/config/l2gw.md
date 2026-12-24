# L2 wholesale gateway

The layer 2 wholesale gateway (L2GW) cross-connects access lines to
retail ISPs' handoffs without terminating any subscriber. Whole
S-VLANs cross by a static map, or each line (an S-VLAN, or an S-VLAN
and C-VLAN pair) crosses on its first frame after AAA, with its
egress VLANs from RADIUS or an allocator, accounted, idled out and
ended by Disconnect like any session. The module is `osvbng-l2gw`.

A dynamic line is a session of access protocol `L2GW`: it shows in
`osvbng show subscribers`, carries an Acct-Session-Id, survives a CP
restart and moves with its resilience group on a switchover. A static
map is configuration alone and has no session.

## The tree

Trimmed of `ro` state and of the `state` containers; module prefixes
dropped, and a leafref is written as `leafref` without its target.

```
module: osvbng-l2gw
  augment /subscriber-management:
    +--rw l2gw
       +--rw handoff-groups
          +--rw handoff-group* [name]
             +--rw config
                +--rw name?               vt:name
                +--rw parent-type         identityref
                +--rw port?               vt:name
                +--rw vxlan-terminator?   leafref
                +--rw outer-tpid?         enumeration
                +--rw svlan-first?        vt:vlan-id
                +--rw svlan-last?         vt:vlan-id
                +--rw cvlan-first?        vt:vlan-id
                +--rw cvlan-last?         vt:vlan-id
                +--rw keep-cvlan?         boolean

  augment /access/circuits/circuit:
    +--rw l2gw
       +--rw config
          +--rw mode?            enumeration
          +--rw handoff-group?   leafref
          +--rw handoff-svlan?   vt:vlan-id

  augment /access/circuits/circuit/handover/tags/tag/config:
    +--rw vid-last?   vt:vlan-id
```

## Handoff groups

A handoff group is where lines leave: a port or a VXLAN terminator,
the outer TPID, and the egress VLAN ranges the allocator hands out.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `name` | name | - | The name a circuit, or RADIUS's Veesix-L2GW-Handoff-Group, selects. |
| `parent-type` | `PORT`, `VXLAN_TERMINATOR` | mandatory | What lines leave through. |
| `port` | name | - | The port's role name, with `PORT`. Every member of the circuits' resilience groups must have it. |
| `vxlan-terminator` | terminator | - | The terminator, with `VXLAN_TERMINATOR` (see [VXLAN and EVPN](vxlan-evpn.md)). Its resilience group must be the group of every circuit that uses this handoff group. |
| `outer-tpid` | `DOT1AD`, `DOT1Q`, `QINQ_9100`, `QINQ_9200` | DOT1AD | The outer tag's TPID toward the handoff. |
| `svlan-first`, `svlan-last` | VLAN id | - | Egress S-VLANs the allocator gives dynamic lines. Equal, every line has that one S-VLAN (a VLAN per ISP). Absent, a dynamic line's S-VLAN must come from RADIUS. |
| `cvlan-first`, `cvlan-last` | VLAN id | - | Egress C-VLANs the allocator gives. Absent, a line leaves with its S-VLAN alone, one line per S-VLAN, unless RADIUS gives a C-VLAN. |
| `keep-cvlan` | boolean | false | A line keeps its access C-VLAN and gets the lowest S-VLAN of the range with that C-VLAN free (the L2BSA model). RADIUS's C-VLAN still wins. Refused beside a C-VLAN range. |

## Circuits

An access circuit with `l2gw/config/mode` set is an L2GW circuit. Its
parent is a port or a VXLAN terminator and its stack is one S-VLAN,
or an S-VLAN with an inner tag of `any`. Its outer tag may be a range
with `vid-last`. It sets no IPoE, PPPoE or L2TP profile, no LAC
binding, no `punt-protocol` and no `unnumbered-interface`: the mode
arms its triggers.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `mode` | `STATIC`, `DHCP`, `PACKET` | - | `STATIC`: every C-VLAN of the circuit's S-VLANs crosses, no AAA. `DHCP`: a line per S and C pair on its first DHCPv4 or DHCPv6 message. `PACKET`: a line per pair on its first frame of any ethertype. |
| `handoff-group` | handoff group | - | A static map's target, or a dynamic circuit's group when RADIUS names none. A dynamic line with neither is refused. |
| `handoff-svlan` | VLAN id | - | Static only, on a circuit of one S-VLAN: the S-VLAN it leaves as. Absent, the group's one S-VLAN if it pins one, else each S-VLAN leaves as it arrived. The inner tag passes through either way. |
| `handover/tags/tag/config/vid-last` | VLAN id | - | With `vid`, an S-VLAN range on the outer tag. L2GW circuits only. |

A dynamic circuit names a `subscriber-profile`, whose AAA policy
authenticates each line and whose service profile gives the idle
timeout and the accounting interval. Name lines by where they
arrive, for example `$circuit$.$svlan$.$cvlan$`, never by MAC (see
[username format](aaa.md#username-format)).

## RADIUS attributes

The Access-Accept may name where a line leaves:

| Attribute | Effect |
| --- | --- |
| Veesix-L2GW-Handoff-Group (26/66471/5) | The handoff group, over the circuit's. An unknown group refuses the line. |
| Veesix-L2GW-SVLAN (26/66471/6) | The egress S-VLAN, over the allocator. 1 to 4094. |
| Veesix-L2GW-CVLAN (26/66471/7) | The egress C-VLAN, over the allocator and `keep-cvlan`. 1 to 4094. |

Every accounting record of a line carries the resolved group,
S-VLAN and, for a two-tag egress, C-VLAN in the same attributes, so
the OSS learns what the allocator gave. Counters are the line's
frames of every ethertype, both ways. A Disconnect-Request ends a
line. A CoA-Request on a line is refused with 405
Unsupported-Service: the line's policy belongs to the retail ISP.

## Example

One UP with an access port and a handoff port. `olt1-green` maps
S-VLAN 20 whole to isp-green, translated to S-VLAN 900. `olt1-dhcp`
makes a line per S and C pair in S-VLANs 100 to 199 on its first
DHCP message, toward isp-blue, keeping its C-VLAN under a new S-VLAN
from 200 to 299. `olt1-any` makes a line on any first frame in
S-VLANs 300 to 399, toward isp-red, all under S-VLAN 500 with a C-VLAN
from the allocator.

```json
{
  "user-planes": {"user-plane": [
    {"config": {"name": "up-1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "handoff0"}}]}}
  ]},
  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"}}]},
  "subscriber-management": {
    "service-profiles": {"service-profile": [
      {"config": {"name": "lines", "acct-interim-interval": 300, "idle-timeout": 3600}}
    ]},
    "aaa": {
      "radius": {"server-groups": {"server-group": [
        {"config": {"name": "radius-main", "nas-identifier": "l2gw-london-1"},
         "servers": {"server": [{"config": {"address": "192.0.2.10", "secret-key": "a-long-shared-secret", "source-address": "192.0.2.1"}}]}}
      ]}},
      "policies": {"policy": [
        {"config": {"name": "lines", "authentication-provider": "RADIUS", "username-format": "$circuit$.$svlan$.$cvlan$"},
         "radius": {"config": {"authentication-group": "radius-main", "accounting-group": "radius-main", "password": "wholesale"}}}
      ]}
    },
    "subscriber-profiles": {"subscriber-profile": [
      {"config": {"name": "lines", "aaa-policy": "lines", "service-profile": "lines"}}
    ]},
    "l2gw": {"handoff-groups": {"handoff-group": [
      {"config": {"name": "isp-blue", "parent-type": "PORT", "port": "handoff0", "outer-tpid": "DOT1AD", "svlan-first": 200, "svlan-last": 299, "keep-cvlan": true}},
      {"config": {"name": "isp-red", "parent-type": "PORT", "port": "handoff0", "outer-tpid": "DOT1AD", "svlan-first": 500, "svlan-last": 500, "cvlan-first": 1, "cvlan-last": 4000}},
      {"config": {"name": "isp-green", "parent-type": "PORT", "port": "handoff0", "outer-tpid": "DOT1Q"}}
    ]}}
  },
  "access": {
    "circuits": {"circuit": [
      {"config": {"id": "olt1-green"},
       "l2gw": {"config": {"mode": "STATIC", "handoff-group": "isp-green", "handoff-svlan": 900}},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"},
                    "tags": {"tag": [{"config": {"position": 1, "vid": 20, "tpid": "DOT1Q"}}, {"config": {"position": 2, "any": true}}]}}},
      {"config": {"id": "olt1-dhcp", "subscriber-profile": "lines"},
       "l2gw": {"config": {"mode": "DHCP", "handoff-group": "isp-blue"}},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"},
                    "tags": {"tag": [{"config": {"position": 1, "vid": 100, "vid-last": 199, "tpid": "DOT1Q"}}, {"config": {"position": 2, "any": true}}]}}},
      {"config": {"id": "olt1-any", "subscriber-profile": "lines"},
       "l2gw": {"config": {"mode": "PACKET", "handoff-group": "isp-red"}},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"},
                    "tags": {"tag": [{"config": {"position": 1, "vid": 300, "vid-last": 399, "tpid": "DOT1Q"}}, {"config": {"position": 2, "any": true}}]}}}
    ]},
    "resilience-groups": {"resilience-group": [
      {"config": {"name": "srg-1", "virtual-mac": "02:00:5e:00:01:01", "active-member": "up-1"},
       "members": {"member": [{"config": {"user-plane": "up-1", "logical-port": ["access0"]}}]}}
    ]}
  }
}
```

```
osvbng configure
osvbng set / "$(cat l2gw.json)"
osvbng commit -m "l2 wholesale gateway"
```

The [L2 wholesale guide](../guides/l2gw-wholesale.md) builds a pair
of UPs with a switchover.

## State

| Command | What it shows |
| --- | --- |
| `osvbng show subscribers` | Every dynamic line, access protocol `L2GW`, its username and circuit. |
| `osvbng show /subscriber-management/subscribers/subscriber[id=<id>]` | One line's state, its accounting block and its counters. |
| `osvbng show /subscriber-management/l2gw/handoff-groups` | The applied handoff groups. |
| `osvbng clear subscriber <id>` | Ends a line (Admin-Reset). |

## What is refused

At commit:

- An L2GW circuit that sets an IPoE, PPPoE or L2TP profile, a LAC
  binding, a `punt-protocol` or an `unnumbered-interface`.
- An L2GW circuit whose parent is not a port or a VXLAN terminator,
  or whose stack is not one S-VLAN or an S-VLAN and `any`.
- A static circuit with no `handoff-group`, or in more than one
  resilience group.
- A dynamic circuit with no `subscriber-profile`, or with
  `handoff-svlan`.
- `handoff-svlan`, or a group that pins one S-VLAN, on a static
  circuit whose outer tag is a range.
- `vid-last` on a circuit that is not L2GW, on an inner tag, or below
  `vid`.
- Two L2GW circuits sharing S-VLANs on one parent, or a handoff
  group's S-VLAN range overlapping an S-VLAN a static map leaves
  with, or two static maps leaving with the same S-VLAN.
- A handoff group with `PORT` and no `port`, `VXLAN_TERMINATOR` and
  no `vxlan-terminator`, any other parent, a range whose first is
  above its last, a C-VLAN range without an S-VLAN range, or
  `keep-cvlan` with a C-VLAN range.
- A port handoff whose port a member UP of the circuit's groups does
  not have; a terminator handoff in another resilience group than the
  circuit's.

## Limitations

- On a port handoff, a switchover re-announces each dynamic line by a
  RARP from its client MAC. A static map's MACs are not known, so
  its traffic resumes when the access and handoff networks re-learn.
- A user plane that does not advertise the `l2gw` capability is
  placed nothing.

The lab suites that prove this: 53-l2gw (ports) and 54-l2gw-vxlan
(VXLAN terminators, one learnt by EVPN).
