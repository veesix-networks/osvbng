# Circuits

A circuit is where subscribers arrive: a parent (a port, or a VXLAN
terminator) and a stack of zero, one or two VLAN tags on it. The circuit
names which control protocols its user plane punts to the control
plane, the loopback whose address it borrows, and the profiles its
subscribers are admitted under. Every session records the circuit it
arrived on.

## The tree

The circuit as osvbng-access and the protocol modules build it, trimmed
of state and of the L2TP and L2GW leaves; leafrefs written `leafref`:

```text
module: osvbng-access
  +--rw access
     +--rw circuits
        +--rw circuit* [id]
           +--rw id                 leafref
           +--rw config
           |  +--rw id?                             vt:name
           |  +--rw description?                    string
           |  +--rw enabled?                        boolean
           |  +--rw unnumbered-interface?           vt:name
           |  +--rw punt-protocol*                  identityref
           |  +--rw resilience-groups*              leafref
           |  +--rw osvbng-ipoe:untrusted?          boolean
           |  +--rw osvbng-ipoe:ipoe-profile?       leafref
           |  +--rw osvbng-pppoe:pppoe-profile?     leafref
           |  +--rw osvbng-sm:subscriber-profile?   leafref
           +--rw handover
           |  +--rw config
           |  |  +--rw parent-type                     identityref
           |  |  +--rw port?                           vt:name
           |  |  +--rw vxlan-terminator?               leafref
           |  +--rw tags
           |     +--rw tag* [position]
           |        +--rw position   leafref
           |        +--rw config
           |           +--rw position?               uint8
           |           +--rw vid?                    vt:vlan-id
           |           +--rw any?                    boolean
           |           +--rw tpid?                   enumeration
           +---x clear-sessions
              +---w input
              |  +--rw message?   string
              +--ro output
                 +--ro sessions-ended?      uint32
                 +--ro bindings-released?   uint32
```

Beside the circuits, `/access` holds `vxlan-terminators`, on
[VXLAN and EVPN](vxlan-evpn.md), and `resilience-groups`, on
[Resilience groups](../resilience/groups.md). The circuit leaves that
osvbng-l2tp and osvbng-l2gw add are on [L2TP](l2tp.md) and
[L2 wholesale gateway](l2gw.md).

## A circuit's port is in a resilience group

Every circuit's port is a logical port of a
[resilience group](../resilience/groups.md), on every user plane that
holds the port. There is no standalone mode: one user plane is a group
with one member, and a second user plane is a member added to it. The
group gives the circuit its virtual MAC and what answers ARP and
neighbour solicitations for its gateway.

A commit that leaves a circuit on a port outside a group is refused,
with what to add:

```text
circuit olt1: port "access0" of user-plane up-1 is in no resilience-group: add the port to a member of one, a group of that one user plane included
```

The same refusal meets a user plane taken out of a group while its
port still carries circuits: take the port or the circuits away in the
same commit. A port with no circuit on it, a core port, is in no group.

A release before 1.3.0 took a circuit outside a group. A control plane
updated over such a configuration starts on it, logs the refusal above
as an error and answers that circuit's subscribers nothing, each
refusal counted `place-refused`, until the group is added.
`osvbng update plan` says so before anything changes, see
[Update](../deploy/packages.md#update): add the group first.

## Placement

A circuit with a `PORT` parent is placed on every user plane that holds
the port. With a `VXLAN_TERMINATOR` parent it is placed on every member
of the terminator's resilience group, and its tags are matched on the
frames the tunnel decapsulates.

## Settings

### Circuit

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `id` | name, 1 to 37 characters | - | The circuit id every session and placement refers to. 37 is what fits in the dataplane interface's tag. |
| `description` | string, up to 255 | unset | Free text. |
| `enabled` | boolean | true | Admin state. |
| `unnumbered-interface` | name | unset | The id of a `LOOPBACK` under `/network-instances` whose addressing the circuit uses. The circuit lives in that loopback's instance. |
| `punt-protocol` | list of `DHCPV4`, `DHCPV6`, `PPPOE_DISCOVERY`, `PPPOE_SESSION`, `ND_RS` | empty | The control protocols the user plane punts to the control plane from this circuit. A circuit bound to an IPoE profile lists `DHCPV4` when the profile serves IPv4 and `DHCPV6` when it serves IPv6. A PPPoE circuit lists both PPPoE entries. `ND_RS` lets a Router Solicitation start the session of a subscriber that sends no DHCP, see [IPoE and DHCP](ipoe.md#a-subscriber-with-no-dhcp). |
| `resilience-groups` | list of group names | unset | The groups a new session on this circuit may be placed in. Unset, every group whose members' ports carry the circuit's port, which for a port in one group is that group. One name pins every session of the circuit to that group; several name the set the group is chosen from at admission. |
| `subscriber-profile` | subscriber profile name | unset | The profile every session on the circuit takes its AAA policy, service profile and pools from, IPoE and PPPoE alike. There is no default: a circuit that punts a protocol without one refuses every admission and counts it. See [Subscriber and service profiles](subscriber-profiles.md). |
| `ipoe-profile` | IPoE profile name | unset | The DHCP delivery profile for every client on the circuit. A circuit that punts `DHCPV4` or `DHCPV6` without one refuses every admission and counts it. See [IPoE and DHCP](ipoe.md). |
| `untrusted` | boolean | false | Discard a DHCPv4 request that carries option 82 with giaddr zero (rfc3046 2.1) and any DHCPv6 Relay-forward (rfc6221 6.1.2). Circuits are trusted by default, since the access node inserts option 82 or relays DHCPv6 as an LDRA. See [IPoE and DHCP](ipoe.md). |
| `pppoe-profile` | PPPoE profile name | unset | The PPPoE profile for every host on the circuit. A circuit that punts `PPPOE_DISCOVERY` without one answers no PADI and counts it. See [PPPoE and PPP](pppoe.md). |

A circuit with both an `ipoe-profile` and a `pppoe-profile`, punting
the protocols of both, commits. No lab suite runs both protocols on one
circuit: the suites that run IPoE and PPPoE together use a circuit for
each, as the [IPoE and PPPoE guide](../guides/ipoe-pppoe.md) does.

### Handover

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `parent-type` | `PORT`, `VXLAN_TERMINATOR` | mandatory | The kind of parent the tag stack rides on. |
| `port` | name | unset | The port role name for a `PORT` parent. It must be a port of some user plane. |
| `vxlan-terminator` | terminator name | unset | The terminator for a `VXLAN_TERMINATOR` parent, which then takes no `port`. See [VXLAN and EVPN](vxlan-evpn.md). |

### Tags

The tag stack is outermost first, at most two tags. No tags is an
untagged circuit.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `position` | 1 to 2 | - | 1 is the outer tag (the S-VLAN of a double-tagged circuit), 2 the inner (the C-VLAN). |
| `vid` | 1 to 4094 | unset | The VLAN id matched at this position. Omitted when `any` is true. |
| `any` | boolean | false | Match any VLAN id at this position. Allowed on the innermost tag only: an S-VLAN with any C-VLAN inside it is one circuit. See [below](#a-c-vlan-per-home). |
| `tpid` | `DOT1Q` (0x8100), `DOT1AD` (0x88a8), `QINQ_9100` (0x9100), `QINQ_9200` (0x9200) | see text | The tag protocol id. Unset, the outer of two tags is 802.1ad and any other tag 802.1Q (TR-459 R-139). Set `DOT1Q` on the outer tag for an access network that stacks 0x8100 twice. The last two are for OLTs and switches that send an older outer tag, and go on the outer tag only. The circuits of one port take one type beside `DOT1Q`: a commit with two is refused. |

### A C-VLAN per home

Where the access network gives every home a C-VLAN of its own, one
circuit with `any` on the inner tag holds the whole S-VLAN. No home is
configured: its C-VLAN is learned from its first DHCP or PPPoE frame,
and each home is a session with its own login, addresses, rates and
accounting.

```json
"handover": {
  "config": {"parent-type": "PORT", "port": "access0"},
  "tags": {"tag": [
    {"config": {"position": 1, "vid": 200}},
    {"config": {"position": 2, "any": true}}
  ]}
}
```

- The C-VLAN is part of who the subscriber is. The same MAC on two
  C-VLANs is two subscribers, and the session's id names the C-VLAN:
  `sess-olt2-per-sub@17-020000000001`.
- A home is held to its C-VLAN. Traffic from its address and MAC on
  another one is dropped and counted as `wrong_line`.
- A home that needs different settings gets a circuit with its exact
  C-VLAN beside the one with `any`. The exact circuit wins.
- The group of the circuit's port answers ARP for the gateway on this
  circuit, from its virtual MAC.
- Every user plane of the group must support it. One from before 1.1.0
  does not, and the subscriber is refused with that user plane named in
  the control plane's log.

## Example

Three circuits on one access port: a VLAN shared by every subscriber of
an OLT, an S-VLAN whose C-VLANs are one per subscriber, and a PPPoE
circuit on 802.1Q in 802.1Q:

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
            {"config": {"id": "lo-subs", "type": "LOOPBACK", "ipv4-address": ["100.64.0.1/22"]}}
          ]
        }
      }
    ]
  },
  "subscriber-management": {
    "service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
    "ipv4-pools": {"ipv4-pool": [{"config": {"name": "subs", "prefix": "100.64.0.0/22", "range-start": "100.64.0.10", "range-end": "100.64.3.254", "dns-server": ["9.9.9.9"]}}]},
    "aaa": {"policies": {"policy": [{"config": {"name": "by-mac", "authentication-provider": "ACCEPT_ALL", "username-format": "$mac-address$"}}]}},
    "subscriber-profiles": {"subscriber-profile": [{"config": {"name": "homes", "aaa-policy": "by-mac", "service-profile": "basic", "ipv4-pool": ["subs"]}}]},
    "ipoe": {"profiles": {"profile": [{"config": {"name": "dhcp", "mode": "SERVER"}, "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET"}}}]}},
    "pppoe": {"profiles": {"profile": [{"config": {"name": "ppp", "ac-name": "bng-lon-1", "authentication": "NONE"}}]}}
  },
  "access": {
    "resilience-groups": {
      "resilience-group": [
        {
          "config": {"name": "srg-1", "virtual-mac": "02:00:5e:00:01:01", "gateway-ipv4-address": ["100.64.0.1"], "active-member": "up-1"},
          "members": {"member": [{"config": {"user-plane": "up-1", "logical-port": ["access0"]}}]}
        }
      ]
    },
    "circuits": {
      "circuit": [
        {
          "config": {"id": "olt1-shared", "description": "OLT 1, one VLAN for every subscriber", "unnumbered-interface": "lo-subs", "punt-protocol": ["DHCPV4"], "subscriber-profile": "homes", "ipoe-profile": "dhcp"},
          "handover": {
            "config": {"parent-type": "PORT", "port": "access0"},
            "tags": {"tag": [{"config": {"position": 1, "vid": 100}}]}
          }
        },
        {
          "config": {"id": "olt2-per-sub", "description": "OLT 2, an S-VLAN and a C-VLAN per subscriber", "unnumbered-interface": "lo-subs", "punt-protocol": ["DHCPV4"], "subscriber-profile": "homes", "ipoe-profile": "dhcp"},
          "handover": {
            "config": {"parent-type": "PORT", "port": "access0"},
            "tags": {"tag": [{"config": {"position": 1, "vid": 200}}, {"config": {"position": 2, "any": true}}]}
          }
        },
        {
          "config": {"id": "olt3-pppoe", "description": "OLT 3, PPPoE on 802.1Q in 802.1Q", "unnumbered-interface": "lo-subs", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "subscriber-profile": "homes", "pppoe-profile": "ppp"},
          "handover": {
            "config": {"parent-type": "PORT", "port": "access0"},
            "tags": {"tag": [{"config": {"position": 1, "vid": 300, "tpid": "DOT1Q"}}, {"config": {"position": 2, "vid": 10}}]}
          }
        }
      ]
    }
  }
}
```

```bash
osvbng configure
osvbng set / "$(cat config.json)"
osvbng commit -m "three OLT circuits"
```

`olt2-per-sub` has no `tpid`, so its outer tag is 802.1ad. The PPPoE
profile here uses `authentication` `NONE` to keep the example short; a
real one authenticates, see [PPPoE and PPP](pppoe.md).

### Impact of a change

A change to a circuit's handover (its parent, its port, its tags) is
classed `entity-disruptive`: the circuit's sessions drop and must
re-establish. `diff` names the circuit and the commit must acknowledge
the class:

```bash
osvbng configure
osvbng set '/access/circuits/circuit[id=olt1-shared]/handover/tags/tag[position=1]/config/vid' 101
osvbng diff
osvbng commit -m "olt1 moves to vlan 101" -acknowledge entity-disruptive
```

```text
update /access/circuits/circuit[id=olt1-shared]/handover/tags/tag[position=1]/config/vid = 101 (was 100)  [entity-disruptive: circuit olt1-shared]
```

A change to the profiles a circuit is bound to is hitless: sessions
keep what they were admitted with, and new sessions take the new
binding.

Deleting a circuit ends its sessions. The commit that removes it ends
every session and every attempt in flight on it with cause Admin
Reset, as `osvbng clear circuit` does: the accounting Stops are sent,
the addresses and prefixes return to their pools, and the user planes
drop the sessions with the circuit. A circuit renamed in one commit is
a delete and an add, so its subscribers reconnect on the new name.
Deleting a circuit is classed `entity-disruptive` as well, sessions on
it or none, so the commit is refused without the acknowledgement:

```bash
osvbng configure
osvbng delete '/access/circuits/circuit[id=olt1-shared]'
osvbng commit -m "olt1 is gone" -acknowledge entity-disruptive
```

## State and actions

`osvbng show /access/circuits/circuit` prints a table of the circuits
with their applied settings. The sessions on a circuit are the
subscribers whose `circuit` names it: `osvbng show subscribers`.

`osvbng clear circuit <id>` ends every session and every attempt in
flight on the circuit with cause Admin Reset, then releases the DHCP
relay and proxy records the circuit holds with no session. It answers
`sessions-ended` and `bindings-released`; a circuit with nothing on it
answers zeros. `-m` records why, for the audit line.

## What is refused

| Check | Refusal |
| --- | --- |
| `access-port` | A `PORT` parent whose port no user plane holds: `circuit olt1: port "access9" is not a port of any user-plane`. `any` on a tag that is not the innermost. A tag with neither a `vid` nor `any`. |
| `unnumbered-interface` | An `unnumbered-interface` that is not a `LOOPBACK` under `/network-instances`. |
| `circuit-in-a-group` | A circuit whose port, on a user plane that holds it, is no logical port of a resilience group. |
| `circuit-resilience-groups` | A group in `resilience-groups` that does not span the circuit's port (TR-459 6.7.6). |
| `vxlan-terminator` | A `VXLAN_TERMINATOR` parent without a `vxlan-terminator`, or with a `port`; a `vxlan-terminator` under a `PORT` parent. |
| `ipoe-punt` | A circuit bound to an IPoE profile that serves a family it does not punt: `circuit olt1: ipoe profile dual-stack serves ipv6 but punt-protocol lists no DHCPV6`. |
| `pppoe-max-payload` | A PPPoE profile's `max-payload` larger than the circuit's port MTU less 8, see [PPPoE and PPP](pppoe.md). |
| `pool-resilience-group` | A circuit whose sessions may be placed in a resilience group for which its subscriber profile names no pool, see [Address pools](address-pools.md). |
| `dataplane-profile` | A circuit on a user plane whose dataplane profile is `CGNAT`. |
| schema | An `id` over 37 characters; a third tag. |
| commit | A handover change without `-acknowledge entity-disruptive`. |
