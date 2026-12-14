# IPoE subscriber liveness (BFD)

An IPoE session is as alive as its DHCP lease: a gateway behind a dead
path keeps its address until the lease runs out, and so does the
session of a gateway that left. A single-hop BFD session (rfc5880,
rfc5881) between the subscriber's gateway and osvbng gives the session
a liveness signal of its own: visible per session, optionally acted
on, and a gateway whose session osvbng ends on purpose is told at
once.

It is off by default. A configuration that never names BFD and a
RADIUS server that never sends Veesix-BFD run no BFD and answer none.

## What it does

- One BFD session per IPoE session that holds an IPv4 lease, between
  the gateway's leased address and the gateway address its DHCP reply
  named as the router.
- **The gateway must speak first.** osvbng is the Passive end (rfc5880
  6.1): it sends nothing for a session until a valid packet from the
  gateway has arrived. rfc5881 section 3 says both ends of a single-hop
  session take the Active role; osvbng does not, on purpose. A BNG that
  is Active sends a packet a second to every enabled subscriber whether
  its gateway speaks BFD or not. Passive costs nothing toward a gateway
  that does not, and works with any Active gateway. A gateway that is
  itself Passive never comes up.
- The session runs in the user plane. It keeps running while the
  control plane restarts or is unreachable.
- After a restart of a user plane's dataplane the sessions it puts
  back are Down with diagnostic 4, Forwarding Plane Reset (rfc5880
  6.8.15), until they are Up again: a gateway that was still Up is told
  why it is answered Down.
- When osvbng ends an IPoE session whose gateway is listening (a clear,
  a Disconnect-Request, a timeout, a released lease), the user plane
  sends AdminDown with diagnostic 7 three times, a second apart
  (rfc5880 6.8.16), so the gateway can renew at once instead of waiting
  out its detection time.
- A subscriber's packet to its own address on UDP 3785 (an rfc9747
  unaffiliated echo, or the health probe of
  draft-patterson-intarea-ipoe-health) is forwarded back as before and
  counted per session, with or without BFD.

## Settings

BFD is a container of the [service profile](subscriber-profiles.md):

```text
+--rw service-profile* [name]
   +--rw bfd
      +--rw config
         +--rw enabled?             boolean
         +--rw desired-min-tx?      uint32
         +--rw required-min-rx?     uint32
         +--rw detect-multiplier?   uint8
         +--rw down-action?         enumeration
```

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `enabled` | boolean | false | Run a BFD session with the gateway of each of the profile's IPoE sessions. RADIUS overrides it per session. |
| `desired-min-tx` | 1000 to 60000 ms | 1000 | The interval osvbng would like to send at once the session is Up. The interval used is the larger of this and what the gateway accepts (rfc5880 6.8.2). |
| `required-min-rx` | 1000 to 60000 ms | 1000 | The fastest the gateway may send. |
| `detect-multiplier` | 1 to 255 | 3 | Packets missed in a row before the gateway declares osvbng down. osvbng's own detection time uses the gateway's multiplier (rfc5880 6.8.4). |
| `down-action` | `REPORT`, `CLEAR_BINDING` | `REPORT` | What happens when the BFD session goes down; see below. |

The floor is one second. While a session is not Up, neither end sends
faster than once a second whatever the leaves say (rfc5880 6.8.3).

```bash
osvbng configure
osvbng set '/subscriber-management/service-profiles/service-profile[name=business]/bfd/config/enabled' true
osvbng set '/subscriber-management/service-profiles/service-profile[name=business]/bfd/config/down-action' CLEAR_BINDING
osvbng commit -m "bfd for business lines"
```

### RADIUS

Veesix-BFD (26/66471/8, integer) in an Access-Accept turns BFD off (0)
or on (1) for that session, over the profile's `enabled`. The timers,
the multiplier and the `down-action` are always the profile's: a
subscriber that needs others is given another profile with
Veesix-Service-Profile. A profile with no `bfd` container gives the
defaults above. The HTTP AAA reply's `bfd` field (true or false) does
the same.

In a CoA-Request, Veesix-BFD turns BFD on or off for a session that is
up, at once. It cannot hand the choice back to the profile. See
[AAA](aaa.md).

A change to the profile's `bfd` container reaches a session that is
already up at that session's next DHCP renewal, as a rate change does.
A new interval is then negotiated on the running BFD session, which
stays Up.

A subscriber whose session ended and comes back is given the
discriminator it had, for as long as the control plane runs. A gateway
that still names the old one after an AdminDown, as FRR's bfdd does,
comes Up again after its renew.

### When a session gets none

BFD reports liveness and provides no service, so it never refuses a
subscriber. A session BFD is enabled for is admitted without it, and
says why, when:

| `not-installed-reason` | Why |
| --- | --- |
| `NO_IPV4_ADDRESS` | The session holds no IPv4 lease. |
| `NO_GATEWAY_ADDRESS` | Its DHCP reply named no address of this BNG as the router: a relayed server named another router, or none. |
| `MEMBER_WITHOUT_CAPABILITY` | A user plane the session is placed on does not run subscriber BFD. |

A PPPoE or L2TP session on a profile with BFD enabled has none and
shows none: PPP has the LCP echo.

## The down action

`REPORT`, the default: the state changes and nothing else does.

`CLEAR_BINDING`: a session whose BFD session leaves Up, by its own
detection time or because the gateway signalled Down, is ended. Its
accounting Stop carries Acct-Terminate-Cause Lost-Carrier, and
`bfd-clear-bindings` under
`/subscriber-management/statistics/state/counters` counts it. The
gateway's next DHCP message starts a new session.

Never ended, under either action:

- a session that never came Up (a gateway that does not run BFD);
- a session whose gateway sent AdminDown: it is alive and turned BFD
  off on purpose.

## State

`osvbng show /subscriber-management/subscribers/subscriber[id=<id>]`
prints the session with its `bfd` container:

```text
  counters
    ...
    probe-reflected-packets: 17
  bfd
    state: UP
    remote-state: UP
    local-diagnostic: CONTROL_DETECTION_TIME_EXPIRED
    remote-diagnostic: NONE
    local-discriminator: 3000000007
    remote-discriminator: 42
    transmit-interval: 1000000
    detection-time: 3000000
    detect-multiplier: 3
    remote-detect-multiplier: 3
    last-change: 2026-11-08T12:00:00Z
    rx-packets: 120
    tx-packets: 118
    rx-dropped: 2
    down-count: 1
```

| Leaf | What it says |
| --- | --- |
| `state`, `remote-state` | `ADMIN_DOWN`, `DOWN`, `INIT` or `UP`: osvbng's state and the gateway's as its last packet said. |
| `local-diagnostic`, `remote-diagnostic` | Why each end last left Up, by rfc5880 4.1's names; `NONE` for none. |
| `local-discriminator`, `remote-discriminator` | The two discriminators. The remote one is absent until the gateway has been heard. |
| `transmit-interval`, `detection-time` | In microseconds, after negotiation; zero while nothing is sent or timed. |
| `detect-multiplier`, `remote-detect-multiplier` | The two multipliers. |
| `last-change` | When the state last changed, by the user plane's clock. |
| `rx-packets`, `tx-packets`, `rx-dropped`, `down-count` | Packets accepted, sent and refused, and the times the session left Up, since it was installed on the forwarding user plane. |
| `not-installed-reason` | Why BFD is enabled for the session and none was installed; the other leaves are then absent. |

The container is absent for a session BFD is off for. It is present
and empty while the forwarding user plane has not reported: just after
the session is installed, after the control plane starts, and after a
switchover until the new active member reports.

`probe-reflected-packets` under `counters` is the count of UDP 3785
packets reflected to the subscriber. It is absent while it is zero and
is not part of RADIUS accounting.

`osvbng show /subscriber-management/statistics/bfd-sessions` counts
the sessions BFD is enabled for by state (`UP`, `INIT`, `DOWN`,
`ADMIN_DOWN`, `NOT_REPORTED`, `NOT_INSTALLED`), which Prometheus reads
as `osvbng_subscriber_bfd_sessions{bfd_state=...}`.

## On the gateway

What a gateway's BFD client needs to come Up with osvbng:

- It speaks first, from its leased address to the router address its
  lease named, on UDP 3784 with TTL 255.
- It receives osvbng's packets below its firewall, or its firewall
  lets them in. A gateway's inbound policy is usually drop, nothing
  opens UDP 3784 by default, and connection tracking does not match
  the replies to the gateway's own packets, since each end of a BFD
  session sends from its own source port (rfc5881 section 4). A client
  that cannot hear osvbng sees a BNG that never answers. An RDK-B
  gateway did exactly this until its client read BFD off the interface
  ahead of the firewall.
- On AdminDown it asks for its lease again. osvbng has ended the
  session, and the renewal is what brings it back; with that, a cleared
  subscriber was online again in about four seconds and its BFD session
  Up in under seven.

## On a resilience group

The BFD session belongs to the group. Every member holds it with the
same discriminator and answers from the group's gateway address and
virtual MAC; only the active member runs it. A member that becomes
active takes the gateway's next packet as the session continuing, so a
switchover shorter than the detection time less two intervals is no
Down at the gateway. A longer one, such as an unplanned member loss,
is a Down and a recovery; under `CLEAR_BINDING` the new active member
ends nothing for it.

## Limitations

- IPv4 only. An IPv6-only IPoE session has no BFD session.
- IPoE only.
- Unauthenticated: BFD authentication (rfc5880 6.7) is not supported.
  A packet is accepted only from the session's own address and MAC on
  its circuit, with TTL 255 (rfc5881 section 5) and the session's
  discriminator.
- osvbng never takes the Active role, sends no BFD Echo packets and
  uses no Demand mode of its own; a gateway's Demand mode is honoured.
- The session's timers come from the service profile; RADIUS turns BFD
  on or off and sets no timer.
