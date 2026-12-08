# QoS

osvbng gives each subscriber session its rates from its service
profile: a policer per direction, or a downstream shaper with class
queues. Above the sessions, an access port can carry a shaping tree:
the port's rate, and S-VLAN groups (an OLT or access node uplink
each) with rates and weights of their own. RADIUS can override a
session's rate. The module is `osvbng-qos`; the user plane applies
everything per session, upstream after decapsulation and downstream
before encapsulation.

## The tree

Trimmed of `ro` state and of the `state` containers; module prefixes
dropped, and a leafref is written as `leafref` without its target.

```
module: osvbng-qos
  +--rw qos
     +--rw policers
     |  +--rw policer* [name]
     |     +--rw config
     |        +--rw name?             vt:name
     |        +--rw description?      string
     |        +--rw type?             identityref
     |        +--rw cir?              uint64
     |        +--rw pir?              uint64
     |        +--rw bc?               uint32
     |        +--rw be?               uint32
     |        +--rw conform-action?   identityref
     |        +--rw conform-dscp?     dscp
     |        +--rw exceed-action?    identityref
     |        +--rw exceed-dscp?      dscp
     |        +--rw violate-action?   identityref
     |        +--rw violate-dscp?     dscp
     +--rw scheduler-profiles
        +--rw scheduler-profile* [name]
           +--rw config
              +--rw name?             vt:name
              +--rw description?      string
              +--rw class-mode?       identityref
              +--rw burst?            uint32
              +--rw queue-limit?      uint32
              +--rw overhead?         int16
              +--rw mpu?              uint16
              +--rw atm?              boolean
              +--rw codel-target?     uint32
              +--rw codel-interval?   uint32

  augment /subscriber-management/service-profiles/service-profile:
    +--rw qos
       +--rw config
          +--rw upstream-policer?       leafref
          +--rw downstream-policer?     leafref
          +--rw downstream-scheduler?   leafref
          +--rw downstream-rate?        uint64

  augment /user-planes/user-plane/ports/port:
    +--rw qos
       +--rw config
       |  +--rw rate?    uint64
       |  +--rw burst?   uint32
       +--rw svlan-groups
          +--rw svlan-group* [name]
             +--rw config
                +--rw name?          vt:name
                +--rw description?   string
                +--rw svids*         vlan-set-entry
                +--rw rate?          uint64
                +--rw burst?         uint32
                +--rw weight?        uint16
```

## Policers

A policer is metered on the IP packet length, link headers excluded.
Rates are in bits per second and bursts in bytes.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `type` | `ONE_RATE_TWO_COLOR`, `TWO_RATE_THREE_COLOR` | TWO_RATE_THREE_COLOR | One rate: within `cir` and `bc` conforms, else violates. Two rate (rfc2698, color-blind): beyond `pir` and `be` violates, beyond `cir` and `bc` exceeds, the rest conforms. |
| `cir` | bits per second | - | Committed rate. Required, above zero. |
| `pir` | bits per second | - | Peak rate, at or above `cir`. Required on two-rate, refused on one-rate. |
| `bc` | bytes | - | Committed burst. Required, at or above the largest port MTU (1500 when none is set). |
| `be` | bytes | - | Peak burst, the same bound. Required on two-rate, refused on one-rate. |
| `conform-action` | `TRANSMIT`, `DROP`, `MARK_DSCP` | TRANSMIT | What a green packet gets. |
| `exceed-action` | as above | TRANSMIT | What a yellow packet gets. Two-rate only. |
| `violate-action` | as above | DROP | What a red packet gets. |
| `conform-dscp`, `exceed-dscp`, `violate-dscp` | 0..63 | - | The DSCP a `MARK_DSCP` action writes. Required with it, refused without it. |

## Scheduler profiles

A scheduler profile shapes a subscriber's downstream: a token-bucket
shaper at the service profile's `downstream-rate`, over class queues
in strict priority, each under CoDel (rfc8289). The rate lives on the
service profile, so one scheduler profile serves every plan.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `class-mode` | `BEST_EFFORT`, `DIFFSERV3`, `DIFFSERV4` | DIFFSERV4 | How DSCP selects a queue, below. |
| `burst` | bytes | - | The shaper's bucket depth. Required, at or above the largest port MTU. |
| `queue-limit` | bytes | - | What one class queue may hold; beyond it a packet is dropped and counted as overflow. Required, at or above the largest port MTU. |
| `overhead` | -64..256 bytes | 0 | Added to each frame as sent (Ethernet, tags, PPPoE headers) so the shaper's rate is the access line's. |
| `mpu` | 0..256 bytes | 0 | A frame shorter than this is charged as this long. |
| `atm` | boolean | false | Charge in whole 48-byte ATM cells of 53 bytes, for a DSL line. |
| `codel-target` | microseconds | 5000 | CoDel TARGET, the acceptable standing queue delay. Below `codel-interval`. |
| `codel-interval` | microseconds | 100000 | CoDel INTERVAL. |

The class modes, by rfc4594:

| Mode | Queues, highest priority first |
| --- | --- |
| `BEST_EFFORT` | One queue for everything. |
| `DIFFSERV3` | Voice (EF, CS5, and the video codepoints), best effort, bulk (CS1). |
| `DIFFSERV4` | Voice (EF 46, CS5 40); video (AF41 to AF43, CS4, AF31 to AF33, CS3); best effort (DF, CS6, CS2, AF21 to AF23, AF11 to AF13, and every codepoint not named); bulk (CS1 8). |

## Service profiles

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `qos/config/upstream-policer` | policer | - | The upstream policer. Unset, upstream is unpoliced. |
| `downstream-policer` | policer | - | The downstream policer. Unset, unpoliced. Never beside `downstream-scheduler`. |
| `downstream-scheduler` | scheduler profile | - | Shape downstream with this profile. Needs `downstream-rate`. |
| `downstream-rate` | bits per second | - | The shaper's rate, on the compensated frame length. |

A service profile rate-limits its downstream or shapes it, never
both. See [subscriber profiles](subscriber-profiles.md) for the rest
of a service profile.

## RADIUS rate attributes

| Attribute | Effect |
| --- | --- |
| Veesix-Upstream-Rate (26/66471/2), integer kbit/s | Overrides the upstream policer's `cir`, and `pir` with it, for that session. |
| Veesix-Downstream-Rate (26/66471/3), integer kbit/s | Overrides the downstream policer's rates, or the `downstream-rate` of a shaped session. |
| Veesix-Service-Profile, Filter-Id | Select another service profile, and with it its QoS. |

Both rate attributes work in an Access-Accept and in a CoA-Request;
in a CoA, 0 lifts an earlier override (see [AAA](aaa.md)). The
service profile must name a policer or scheduler in that direction
for the override to apply to; a rate for a direction the profile
leaves unpoliced changes nothing and is counted in the subscriber
management drops.

## The port tree

An access port with `qos/config/rate` set carries a tree. Every
shaped session on the port hangs under the S-VLAN group whose `svids`
list its circuit's outer tag, or under the port directly when no
group lists it.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `port/qos/config/rate` | bits per second | - | The port's root shaper. Set, the port has a tree. |
| `port/qos/config/burst` | bytes | - | Its bucket depth. Required with `rate`, at or above the port's MTU. |
| `svlan-group/config/name` | name | - | The group's name. |
| `svids` | list of `N` or `N-M` | - | The outer tags under this group, 1 to 4094. A tag is in one group of a port at most. |
| `rate` | bits per second | - | The group's own shaper, at or below the port's rate. Unset, the group is bounded by the port alone. |
| `burst` | bytes | - | Its bucket depth. With `rate`, both or neither. |
| `weight` | 1..65535 | 1 | The group's share of the port against its siblings when the port is the constraint. |

The sum of the groups' rates may exceed the port's: that is
oversubscription, and the weights share the port. A VXLAN terminator
carries no tree.

## Example

A 10 Gbit/s access port with two OLT groups, a two-rate upstream
policer, a policed plan, a shaped plan, a DSL plan with cell tax, and
a plan that marks traffic above its committed rate AF13.

```json
{
  "user-planes": {"user-plane": [
    {"config": {"name": "up-1"}, "ports": {"port": [
      {"config": {"name": "access0"},
       "qos": {"config": {"rate": 10000000000, "burst": 1250000},
               "svlan-groups": {"svlan-group": [
                 {"config": {"name": "olt-1", "svids": ["100-199"], "rate": 2500000000, "burst": 312500, "weight": 1}},
                 {"config": {"name": "olt-2", "svids": ["200-299", "310"], "rate": 5000000000, "burst": 625000, "weight": 2}}
               ]}}},
      {"config": {"name": "core0"}}
    ]}}
  ]},
  "qos": {
    "policers": {"policer": [
      {"config": {"name": "up-50m", "type": "TWO_RATE_THREE_COLOR", "cir": 50000000, "pir": 60000000, "bc": 64000, "be": 128000}},
      {"config": {"name": "down-100m", "type": "ONE_RATE_TWO_COLOR", "cir": 100000000, "bc": 128000}},
      {"config": {"name": "down-marked", "cir": 20000000, "pir": 100000000, "bc": 32000, "be": 1000000,
                  "exceed-action": "MARK_DSCP", "exceed-dscp": 14, "violate-action": "DROP"}}
    ]},
    "scheduler-profiles": {"scheduler-profile": [
      {"config": {"name": "home", "class-mode": "DIFFSERV4", "burst": 16000, "queue-limit": 64000, "overhead": 22}},
      {"config": {"name": "dsl", "class-mode": "DIFFSERV3", "burst": 16000, "queue-limit": 64000, "overhead": 10, "atm": true}}
    ]}
  },
  "subscriber-management": {
    "service-profiles": {"service-profile": [
      {"config": {"name": "policed-100m"}, "qos": {"config": {"upstream-policer": "up-50m", "downstream-policer": "down-100m"}}},
      {"config": {"name": "shaped-300m"}, "qos": {"config": {"upstream-policer": "up-50m", "downstream-scheduler": "home", "downstream-rate": 300000000}}},
      {"config": {"name": "dsl-20m"}, "qos": {"config": {"downstream-scheduler": "dsl", "downstream-rate": 20000000}}},
      {"config": {"name": "marked"}, "qos": {"config": {"downstream-policer": "down-marked"}}}
    ]}
  }
}
```

```
osvbng configure
osvbng set / "$(cat qos.json)"
osvbng commit -m "qos plans and port tree"
```

## State

`osvbng show /subscriber-management/subscribers/subscriber[id=<id>]/state/counters/qos`
shows a session's QoS: per direction the policer and its conform,
exceed and violate packets and octets; for a shaped session the
scheduler profile, the rate in force, and per class the enqueued,
dequeued, overflow and CoDel-dropped packets and octets.
`osvbng show /qos` and the port's `qos` container show the applied
configuration.

## What is refused

At commit:

- A policer with no `cir` or `bc`, a `bc` or `be` below the largest
  port MTU; a two-rate policer without `pir` at or above `cir` or
  without `be`; a one-rate policer with `pir`, `be` or an exceed
  action; `MARK_DSCP` without its DSCP, or a DSCP without it.
- A scheduler profile without `burst` or `queue-limit`, either below
  the largest port MTU, or `codel-target` not below `codel-interval`.
- A service profile with both a downstream policer and scheduler, a
  scheduler without `downstream-rate`, or a rate without a scheduler.
- A port `burst` without `rate`, S-VLAN groups without a port rate, a
  port rate without a burst at or above the port MTU, a tree on a
  VXLAN terminator's name.
- A group with only one of `rate` and `burst`, a rate above the
  port's, a burst below the MTU, an S-VID outside 1 to 4094 or in two
  groups.

A user plane that does not advertise the scheduler (or the
hierarchy, for a port tree) is placed none of it.

The lab suites that prove this: 32-ipoe-qos and 33-pppoe-qos.
