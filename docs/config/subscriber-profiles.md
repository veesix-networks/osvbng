# Subscriber and service profiles

A subscriber profile says who admits the subscribers on a circuit, which
service they get and which pools address them, whatever protocol they
arrive by. A service profile says what an admitted session is given:
its timers, its statistics cadence, its TCP MSS clamp, and by augment
its QoS, CGNAT and RADIUS accounting interval. Under the same tree,
`/subscriber-management/subscribers` lists every session the control
plane holds. Subscribers are never configuration: they appear in the
state list when admitted and leave it when they end.

## How a session's settings are chosen

A circuit names one subscriber profile. A session arriving on it is
admitted under that profile:

- The AAA policy is the profile's `aaa-policy` (see [AAA](aaa.md)).
- The service profile is the one the local user or the AAA reply
  names; when neither names one, the subscriber profile's
  `service-profile`. With none of the three, the session is refused.
- The IPv4 address is the one the local user or the AAA reply names,
  or one from the pool they name; otherwise one from the profile's
  `ipv4-pool`, the pool bound to the session's resilience group, else
  the one bound to no group. With no pool, a session the control plane
  addresses itself is refused; under DHCP relay or proxy the upstream
  server allocates and no pool is needed (see [IPoE and DHCP](ipoe.md)). The
  IPv6 pools work the same way, except that a missing `ipv6-pool` or
  `pd-pool` answers that IA with NoAddrsAvail or NoPrefixAvail instead
  of refusing the session. See [Address pools](address-pools.md).

A session captures its subscriber and service profiles at admission. A
later change to either reaches new sessions only; to apply it to a live
session, clear the session. Every change in this module is hitless.

A protocol profile (IPoE, PPPoE) carries delivery settings only: what
applies to an IPoE and a PPPoE subscriber alike belongs here.

## The tree

Trimmed of state; leafrefs written `leafref`. The leaves other modules
add to the two profiles are shown with their prefix:

```text
module: osvbng-subscriber-management
  +--rw subscriber-management
     +--rw subscriber-profiles
     |  +--rw subscriber-profile* [name]
     |     +--rw name     leafref
     |     +--rw config
     |        +--rw name?                     vt:name
     |        +--rw description?              string
     |        +--rw service-profile?          leafref
     |        +--rw osvbng-aaa:aaa-policy?    leafref
     |        +--rw osvbng-ipam:ipv4-pool*    leafref
     |        +--rw osvbng-ipam:ipv6-pool*    leafref
     |        +--rw osvbng-ipam:pd-pool*      leafref
     |        +--rw osvbng-ipam:slaac-pool*   leafref
     +--rw service-profiles
        +--rw service-profile* [name]
           +--rw name             leafref
           +--rw config
           |  +--rw name?                                  vt:name
           |  +--rw description?                           string
           |  +--rw session-timeout?                       uint32
           |  +--rw idle-timeout?                          uint32
           |  +--rw stats-interval?                        uint32
           |  +--rw install-timing?                        enumeration
           |  +--rw osvbng-radius:acct-interim-interval?   uint32
           +--rw tcp-mss-clamp
           |  +--rw config
           |     +--rw enabled?    boolean
           |     +--rw ipv4-mss?   uint16
           |     +--rw ipv6-mss?   uint16
           +--rw bfd
           |  ...
           +--rw osvbng-nat:nat
           |  ...
           +--rw osvbng-qos:qos
              ...
```

`aaa-policy` and `acct-interim-interval` are on [AAA](aaa.md), the pool
leaves on [Address pools](address-pools.md), `bfd` on
[IPoE subscriber liveness](subscriber-bfd.md), `nat` on
[CGNAT](cgnat.md) and `qos` on [QoS](qos.md). The circuit's `subscriber-profile` leaf is
on [Circuits](circuits.md).

## Settings

### Subscriber profile

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `name` | name, 1 to 63 characters | - | The name a circuit's `subscriber-profile` names. |
| `description` | string, up to 255 | unset | Free text. |
| `service-profile` | service profile name | unset | The service profile applied when the local user or the AAA reply names none. Unset, such a session is refused. |
| `aaa-policy` | AAA policy name | unset | Who authenticates the profile's sessions and how their username is built. |
| `ipv4-pool`, `ipv6-pool`, `pd-pool`, `slaac-pool` | lists of pool names | unset | The pools the profile allocates from, one per resilience group. |

### Service profile

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `name` | name, 1 to 63 characters | - | The name a subscriber profile, a local user or an AAA attribute selects it by. |
| `description` | string, up to 255 | unset | Free text. |
| `session-timeout` | seconds | unset | The session is ended this long after it is established, whatever the protocol says. Unset, no limit. |
| `idle-timeout` | seconds | unset | The session is ended after this long with no traffic in either direction, judged from the user plane's statistics reports. Unset, idleness never ends a session. |
| `stats-interval` | 10 seconds or more | 60 | How often the user plane reports the session's counters for the subscribers list. The interval actually used is the smallest of this, the accounting interim interval and the idle timeout, so accounting and idleness never wait on it. |
| `install-timing` | `DELAYED`, `IMMEDIATE` | `DELAYED` | When the session first reaches the user plane. `DELAYED`: once, fully formed, after addressing and services resolve (TR-459 delayed creation, the flow every lab suite drives). `IMMEDIATE`: a skeleton right after identification, updated as the stages complete. |

### TCP MSS clamp

The user plane lowers the MSS option of the session's TCP SYNs, both
directions and both families, when it is above what the subscriber's
link carries. Absent, the clamp is enabled with both values derived
from the link MTU: the negotiated PPP MRU for PPPoE, 1500 for IPoE,
less 40 octets for IPv4 and 60 for IPv6 (rfc6691 2).

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `enabled` | boolean | true | Clamp the MSS of the session's SYNs. False for a path that does PMTUD end to end. |
| `ipv4-mss` | 536 to 8960 octets | derived | An explicit IPv4 clamp value, ahead of the link MTU less 40. |
| `ipv6-mss` | 1220 to 8940 octets | derived | An explicit IPv6 clamp value, ahead of the link MTU less 60. |

## Example

A residential service profile with the defaults, a business one with
timers and an explicit clamp, and one subscriber profile:

```json
{
  "subscriber-management": {
    "service-profiles": {
      "service-profile": [
        {"config": {"name": "basic", "description": "residential default"}},
        {
          "config": {"name": "business", "session-timeout": 86400, "idle-timeout": 3600, "stats-interval": 30, "install-timing": "DELAYED"},
          "tcp-mss-clamp": {"config": {"enabled": true, "ipv4-mss": 1400, "ipv6-mss": 1380}}
        }
      ]
    },
    "ipv4-pools": {"ipv4-pool": [{"config": {"name": "homes", "prefix": "100.64.0.0/22", "dns-server": ["9.9.9.9", "149.112.112.112"]}}]},
    "ipv6-pools": {"ipv6-pool": [{"config": {"name": "homes-na", "prefix": "2001:db8:2::/64"}}]},
    "pd-pools": {"pd-pool": [{"config": {"name": "homes-pd", "prefix": "2001:db8:100::/40", "delegated-length": 56}}]},
    "aaa": {"policies": {"policy": [{"config": {"name": "by-mac", "authentication-provider": "ACCEPT_ALL", "username-format": "$mac-address$"}}]}},
    "subscriber-profiles": {
      "subscriber-profile": [
        {"config": {"name": "homes", "description": "every residential circuit", "aaa-policy": "by-mac", "service-profile": "basic", "ipv4-pool": ["homes"], "ipv6-pool": ["homes-na"], "pd-pool": ["homes-pd"]}}
      ]
    }
  }
}
```

```bash
osvbng configure
osvbng set / "$(cat config.json)"
osvbng commit -m "service and subscriber profiles"
```

Moving every new session of the profile to the business service:

```bash
osvbng configure
osvbng set '/subscriber-management/subscriber-profiles/subscriber-profile[name=homes]/config/service-profile' business
osvbng commit -m "homes take the business profile"
```

Sessions already up keep `basic` until they end or are cleared.

## State

### The subscribers list

`osvbng show subscribers` prints one row a session:

```text
id  access-protocol  status  circuit  username  mac-address  ipv4-address  resilience-group  forwarding-member  established-at
```

`osvbng show /subscriber-management/subscribers/subscriber[id=<id>]`
prints one session in full. Its state holds:

| Leaf | What it says |
| --- | --- |
| `id` | The session id, assigned by the control plane, the same on every user plane the session is placed on. |
| `access-protocol` | `IPOE`, `PPPOE` or another protocol's identity. |
| `status` | `ADMITTING` (in flight), `ESTABLISHED` or `TERMINATING` (being torn down). |
| `circuit` | The circuit the session arrived on. |
| `resilience-group` | The group of the circuit's ports; empty when the circuit is in none. |
| `forwarding-member` | The user plane forwarding the session now: the group's active member, or the user plane holding the circuit. The one leaf that changes on a switchover. |
| `mac-address`, `username` | The subscriber's MAC and the username the AAA policy built. |
| `subscriber-profile`, `aaa-policy`, `service-profile` | What the session was admitted under. |
| `ipv4-address`, `established-at` | The session's IPv4 address and when it was established. |
| `counters` | The forwarding member's last statistics report: `in-octets`, `in-packets` (from the subscriber), `out-octets`, `out-packets` (to the subscriber), both families summed, and `collected-at`, the user plane's clock when they were read. Absent until a report arrives. Kept across a switchover. |
| `bfd` | The session's BFD session, for a session BFD is enabled for (see [IPoE subscriber liveness](subscriber-bfd.md)). |

Other modules add their own containers to each entry: `ipv4-lease`
and `ipv6-lease` ([Address pools](address-pools.md)), `dhcpv4` and
`dhcpv6` ([IPoE and DHCP](ipoe.md)), `pppoe` ([PPPoE and PPP](pppoe.md)),
`l2tp` ([L2TP](l2tp.md)), `accounting` ([AAA](aaa.md)), and the QoS
and CGNAT counters under `counters` ([QoS](qos.md), [CGNAT](cgnat.md)).

`osvbng clear subscriber <id>` ends a session with cause Admin Reset
(rfc2866 5.10): the lease released, the session removed from every user
plane, the protocol's goodbye sent and the accounting Stop sent. It
answers `DELETED`, or `TERMINATING` for an accounted session whose Stop
is still pending; that entry stays until the Stop is acknowledged.
`-m` records why, for the audit line.

### Statistics

`osvbng show /subscriber-management/statistics/sessions` counts the
sessions by status, access protocol, resilience group and forwarding
user plane: what a dashboard reads instead of the whole list. The
counts sum to the list's length.

`osvbng show /subscriber-management/statistics/state/counters` holds the
admission pipeline's counters since the control plane started. The
ones that say a session was refused:

| Counter | Counts |
| --- | --- |
| `place-refused` | Admissions refused before an address is given: no candidate resilience group of the circuit had an active member associated with its ports up (TR-459 R-74), the circuit's port was in no resilience group (a configuration stored before 1.3.0, see [Circuits](circuits.md#a-circuits-port-is-in-a-resilience-group)), a member could not hold the subscriber to its line, or a member held as many sessions of that kind as it has room for (its `max-sessions`). The control plane's log names the user plane. |
| `pool-of-another-group-refused` | Admissions refused because the AAA reply or the local user named a pool bound to another group than the session's. |
| `framed-routes-refused` | Admissions refused because a Framed-Route or Framed-IPv6-Route was covered by no advertised prefix of the circuit's group without `subscriber-routes`, or held by another session. |
| `qos-policer-refused`, `qos-scheduler-refused`, `qos-hierarchy-refused` | Admissions refused because a member of the circuit's group lacks the QoS capability the service profile needs. |

The rest count keepalive timeouts that ended a session
(`keepalive-timeouts`), sessions ended by BFD under `CLEAR_BINDING`
(`bfd-clear-bindings`), how accounting Stops got their counters
(`stops-from-final-report`, `stops-from-baseline-no-report`,
`stops-from-baseline-bound-passed`, `stops-waiting-final-report`,
`accounting-given-up`, `interims-skipped-without-a-report`), the
statistics folds across a switchover (`baseline-folds` and its
variants, `counter-resets-folded`, `stats-from-backup-kept`), the
statistics queries (`stats-query-failures`,
`stats-queries-for-missing-push`), `punts-dropped-not-the-groups-active`
and `idle-verdicts-withheld`. CGNAT adds its own refusals there.

### Drops

`osvbng show /subscriber-management/drops` lists what the admission core
dropped, by reason, with a count since the control plane started. A
reason is a short fixed string, never one that names a profile, a
circuit or a server. IPoE and PPPoE keep their own drops lists under
`/subscriber-management/ipoe/drops` and `/subscriber-management/pppoe/drops`.
A drop changes no other state: read the list, or sample it with
`osvbng watch`.

## What is refused

| Check | Refusal |
| --- | --- |
| leafref | A `service-profile`, `aaa-policy` or pool that does not exist. |
| `sm-tcp-mss-clamp` | A clamp with `enabled` false and an `ipv4-mss` or `ipv6-mss`: `service profile business: tcp-mss-clamp is disabled with an explicit ipv4-mss or ipv6-mss`. |
| `pool-instances`, `pool-resilience-group`, `ipv6-pool-range` | Pools of one profile in different network instances, two pools of one kind bound to the same group, a group the circuits can be placed in with no pool, a `slaac-pool` that is not /64 or is also the `pd-pool`; see [Address pools](address-pools.md). |
| schema | `stats-interval` under 10; an MSS outside its range; a BFD interval outside 1000 to 60000 ms or a `detect-multiplier` of 0. |

A circuit with no subscriber profile commits, and refuses every
admission at runtime with a count.
