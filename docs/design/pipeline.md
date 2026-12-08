# The admission pipeline

Every subscriber, whatever its access protocol, goes through one
pipeline in the control plane: from the first punted packet to an
installed session, and back to its end. Protocol code sits at the
edges; everything about the subscriber in general sits in the core.
The design is
[cp-admission-pipeline.md](https://github.com/veesix-networks/osvbng/blob/main/context/design/cp-admission-pipeline.md).

## Frontends and the core

The frontends are `ipoe` (DHCPv4 and DHCPv6, server, relay and proxy),
`pppoe` (discovery and the PPP engine), `l2tp` (the LAC handoff and LNS
sessions) and `l2gw` (circuits handed to a wholesale partner). A
frontend classifies the frames the CPRi brings, runs its protocol's
state machine and builds the replies. The core does identity, AAA,
addressing, services, install and termination for all of them. The
rule it is held to: adding an access protocol touches no core file,
and the core names no protocol.

## The stages

1. **Trigger.** A frame or an event nominates a circuit: a DHCPv4
   DISCOVER, a DHCPv6 Solicit, a PADI, an L2TP call. The UP's punt
   policers sit in front of everything.
2. **Identify.** The subscriber key from the line (the circuit and its
   VLANs) and the protocol's evidence (MAC, option 82, PPPoE tags).
   From here one admission is in flight per key: a retransmitted frame
   joins the attempt in progress, and the per-key lock is the shard's
   Redis.
3. **Place.** The session's resilience group among the circuit's
   candidate groups whose active member is associated: a key with a
   record keeps its group, otherwise the group whose active member
   carries the fewest sessions. It runs before the first reply because
   the reply carries the group's gateway and virtual MAC
   ([ADR 0065](https://github.com/veesix-networks/osvbng/blob/main/context/decisions/0065-subscriber-load-balancing-by-group-session-group-at-admission-balanced-active-member.md)).
4. **Authenticate.** The AAA policy of the circuit's subscriber profile:
   local users, accept-all, RADIUS or HTTP. The answer may name a
   service profile, pools, addresses and framed routes.
5. **Address.** The ipam component allocates from the profile's pools
   bound to the placed group: IPv4, IA_NA, delegated prefixes, SLAAC
   prefixes, or the addresses AAA gave. Leases are recorded in the
   journal.
6. **Services.** The service profile resolves to what the UP applies:
   QoS policers and schedulers, TCP MSS clamping, the CGNAT pool,
   timeouts and accounting intervals.
7. **Install.** The session entity is written to the journal, which is
   the only way state moves; the SCi applies it to every member of the
   group. The protocol's reply leaves at the journal commit.
8. **Steady state and terminate.** Renewals are the frontend's; interim
   accounting comes from the UP's counter reports; a CoA re-runs the
   services and applies the change. Every ending (a release, a lease
   expiry, a session timeout, a keepalive timeout, a Disconnect, an
   operator's `clear`, a user plane lost) converges on one routine,
   which withdraws the session, waits for its final counters and sends
   the accounting Stop
   ([ADR 0032](https://github.com/veesix-networks/osvbng/blob/main/context/decisions/0032-frontend-session-entity-ending-and-lcp-echo-offload.md),
   [ADR 0033](https://github.com/veesix-networks/osvbng/blob/main/context/decisions/0033-radius-codec-and-accounting-on-the-session-context.md)).

An L2TP LAC admission runs the first stages, then hands the PPP
session to a tunnel instead of addressing it
([ADR 0071](https://github.com/veesix-networks/osvbng/blob/main/context/decisions/0071-one-l2tp-component-tunnel-group-as-a-circuit-lac-as-a-pipeline-handoff.md)).

## Crashes and storms

- An admission in flight is a journal record from its start to its
  end, so a CP restart finishes or withdraws what a crash interrupted.
  A session's context (its identity, profiles, timers and the
  protocol's evidence) is written before the UP is asked to install
  it.
- Serialisation is per subscriber key and parallel across keys: each
  UP's punts run on a fixed set of workers, one client's frames always
  on the same worker in arrival order. Each worker's queue is bounded,
  and a full one drops the frame and counts it; every punted protocol
  retransmits.
- Storm work is bounded by the CP's fixed CPU budget: no goroutine per
  packet or session, every queue bounded, storm-shaped logging sampled
  ([cp-performance-and-logging.md](https://github.com/veesix-networks/osvbng/blob/main/context/design/cp-performance-and-logging.md)).
  The scale this reaches on one box is on the [Intro](../index.md#measured-scale).

## Resilience

Nothing in the pipeline is protocol-specific about resilience: a
session is tagged with its group at placement, installed on every
member, and survives a switchover or a CP takeover with no change
here. With a group member away, admission continues on the members
present, and the returning member receives the sessions from its full
sync.
