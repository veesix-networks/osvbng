# Design overview

How osvbng is built, in three short pages: this one (the two programs
and their parts), [The CP and UP contract](contract.md) and
[The admission pipeline](pipeline.md). Every decision behind it is an
ADR or a design document in
[context/](https://github.com/veesix-networks/osvbng/tree/main/context),
published with the code; these pages link to them rather than repeat
them.

```
  operator, EMS, collector
     |  osvbng CLI   gNMI   NETCONF   /metrics
     v
 +-----------------------------------------------------------+
 | osvbng-cp                                                 |
 |  config datastore, commits on the bus, reconcilers        |
 |  frontends (ipoe, pppoe, l2tp, l2gw)  pipeline core       |
 |  aaa (local, RADIUS, HTTP)   ipam   srg   routing   nat   |
 |  journal (sessions, leases)   Redis (admission lock)      |
 +-----------------------------------------------------------+
       | SCi (desired state)        | CPRi (control packets)
       v                            v
 +-----------------------------------------------------------+
 | osvbng-up: agent, over binapi to VPP (osvbng plugins)     |
 |            mirror               FRR (BGP, OSPF, LDP)      |
 +-----------------------------------------------------------+
```

## The control plane

The CP is components on an event bus, each with a managed lifecycle
and its own part of the configuration
([ADR 0016](https://github.com/veesix-networks/osvbng/blob/main/context/decisions/0016-cp-component-architecture.md),
[cp-component-architecture.md](https://github.com/veesix-networks/osvbng/blob/main/context/design/cp-component-architecture.md)).
Each component ships its own YANG module; the config component
assembles them into one schema at start and owns the datastore. A
commit publishes the new generation on the bus, and each component's
reconcilers compare the committed tree with what is live and apply the
difference, coalescing commits that arrive during a run and re-running
periodically to repair drift
([ADR 0019](https://github.com/veesix-networks/osvbng/blob/main/context/decisions/0019-yang-config-datastore-with-reconcilers.md),
[cp-config-and-reconcile.md](https://github.com/veesix-networks/osvbng/blob/main/context/design/cp-config-and-reconcile.md)).
Every change carries an impact class, and a disruptive one needs the
operator's acknowledgement
([ADR 0022](https://github.com/veesix-networks/osvbng/blob/main/context/decisions/0022-intended-state-recovery-and-change-impact.md)).

State lives in three places, each with one job
([ADR 0031](https://github.com/veesix-networks/osvbng/blob/main/context/decisions/0031-runtime-state-ownership.md)):

- The **configuration** in its store: files, Kubernetes Secrets or
  journal records.
- The **journal**, a sharded on-disk log of every session, lease and
  pending accounting record, replayed at start and shipped to a
  following replica
  ([ADR 0011](https://github.com/veesix-networks/osvbng/blob/main/context/decisions/0011-sharded-journal-session-store.md)).
- **Redis**, the per-subscriber admission lock, rebuildable and never
  the record.

Operational state is not a second tree: each component provides its
own `config false` nodes, read at the moment of a request, and the
CLI, gNMI, NETCONF and the metrics all read the same assembly
([ADR 0044](https://github.com/veesix-networks/osvbng/blob/main/context/decisions/0044-operational-state-providers-actions-readers.md),
[operational-state.md](https://github.com/veesix-networks/osvbng/blob/main/context/design/operational-state.md)).

## The user plane

The UP is a thin agent beside a dataplane. The agent holds the SCi
and CPRi streams to the CP, applies what the CP asserts through a
driver, and reports status and counters. The driver for VPP talks to
it over its binary API, idempotently, one call per change
([ADR 0014](https://github.com/veesix-networks/osvbng/blob/main/context/decisions/0014-dataplane-driver-model.md),
[ADR 0047](https://github.com/veesix-networks/osvbng/blob/main/context/decisions/0047-vpp-binapi-idempotent-one-call-per-change.md)).
The VPP plugins that do the subscriber work (session forwarding, the
punt path, the resilience group gate, QoS, CGNAT, L2TP) are in
[osvbng-vpp](https://github.com/veesix-networks/osvbng-vpp), written to
serve any control plane. FRR runs BGP, OSPF, OSPFv3 and LDP over VPP's
kernel mirror of its interfaces
([ADR 0038](https://github.com/veesix-networks/osvbng/blob/main/context/decisions/0038-routing-per-up-frr-prefixes-on-the-srg.md)).

The agent is never in the steady-state packet path: gateway ARP and
Neighbor Discovery, router advertisements, gateway ping replies and
PPP echoes are answered by the plugins, so an agent restart is
hitless. The agent keeps what it applied in a local mirror and
restores the dataplane from it after a VPP or node restart, with or
without the CP
([intended-state-and-recovery.md](https://github.com/veesix-networks/osvbng/blob/main/context/design/intended-state-and-recovery.md)).
A UP holds no authoritative state: replacing its machine is starting
the new one under the same user plane name
([up-node-lifecycle.md](https://github.com/veesix-networks/osvbng/blob/main/context/design/up-node-lifecycle.md)).

## Deployment shapes

Nothing in either program needs Kubernetes. One box, a pair of boxes,
standalone sites, or one CP with UPs at many sites are the same two
programs with different addresses
([ADR 0086](https://github.com/veesix-networks/osvbng/blob/main/context/decisions/0086-deployment-shapes-one-box-a-compact-pair-standalone-sites-a-central-cp-kubernetes-is-one-packaging.md)).
Resilience is part of every feature, not a later phase: every session
is tagged with its resilience group and projected to every member
([ADR 0021](https://github.com/veesix-networks/osvbng/blob/main/context/decisions/0021-resilience-is-not-a-phase.md),
[access-handover-and-srg.md](https://github.com/veesix-networks/osvbng/blob/main/context/design/access-handover-and-srg.md)).
