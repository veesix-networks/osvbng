# CP failover

The control plane can run as two or more replicas of one shard: one
leads and serves, the others follow, each fed the leader's journal, and
a follower takes over when the leader fails. Leadership is a lease,
held from a Kubernetes Lease object or, on a pair of boxes, from two
of three votes with a witness. The user planes keep forwarding through
a takeover; what changes is which CP they talk to. For the user
planes' own redundancy, see [Resilience groups](groups.md).

The design is
[context/design/cp-takeover.md](https://github.com/veesix-networks/osvbng/blob/main/context/design/cp-takeover.md),
under ADR 0055 (the Lease, the follower, the shipping) and ADR 0090
(the pair).

## How it works

- **One leader.** Only the replica that holds the lease serves: the
  SCi and the CPRi to the user planes, gNMI, NETCONF, the RADIUS
  dynamic authorization port, and the full metrics. A follower serves
  its lease metrics alone, reads no Redis, and answers nothing else.
- **Journal shipping.** The leader ships its journal to every follower
  over the ship port (9503): every session record, every lease, the
  pending accounting, the state epochs, and on a pair the
  configuration generations. A follower that is behind is fed the log
  from where it stopped, or a snapshot when it cannot be. Each follower
  acknowledges what it made durable, and the leader shows the lag.
- **The takeover.** A follower acquires the lease when the leader's
  has run out (15 s by default), then starts as the leader from the
  journal it holds: the same state epoch, so no Accounting-On is sent
  and the user planes keep their sessions; the same configuration
  generation; the same pending Starts, Stops and interims. Each user
  plane is given the CP's addresses in order and redials until it
  finds the one that listens.
- **The deposed leader.** A leader that cannot renew within the renew
  deadline (10 s by default) ends its associations at once, stops, and
  exits with status 2; restarted, it finds the lease held and follows.
  Between the old leader's loss and the new one's acquisition there are
  at least 5 s with the defaults in which neither leads. A graceful stop
  releases the lease after the CP has stopped, so a follower leads at
  once.
- **What a takeover costs.** New admissions wait for the new leader. A
  DHCP exchange in flight through the relay is retried by the client.
  gNMI and NETCONF clients reconnect, and NETCONF sessions lose their
  locks, candidates, subscriptions and unconfirmed commits.

## The two backends

| | Kubernetes Lease | A pair with a witness |
| --- | --- | --- |
| `-lease` | `kubernetes` | `pair` |
| The lock | The Lease `<config-instance>-<shard>` in the pod's namespace (`osvbng-cp-shard-0` by default) | Two of three voters: this CP, the other CP and the witness |
| `-config-store` | `kubernetes` (Secrets, read by every replica) | `journal` (shipped with the journal) |
| Packaging | The `osvbng-cp` chart with `replicas: 2` or more | [A pair of boxes](../deploy/pair.md) |
| Proven by | [tests/29-cp-takeover](https://github.com/veesix-networks/osvbng/tree/main/tests/29-cp-takeover) | [tests/50-cp-pair](https://github.com/veesix-networks/osvbng/tree/main/tests/50-cp-pair) |

`-lease none` (the default) leads at once with no lock: one CP, as on
[one box](../deploy/one-box.md). A lease with the file store is refused
at start, since a follower could not read the generations.

### Kubernetes

Set `replicas` in the CP chart. Each replica has its own journal claim.
The replica's name in the Lease is its pod under the headless Service
(`osvbng-cp-0.osvbng-cp-replicas`), which is the name a follower dials
on the ship port. Readiness on the SCi port names the leader to the
Services, so the user planes and the gNMI Service reach the leader
only. The CP's Role grants get, create and update on Leases in its
namespace.

```
kubectl -n osvbng-cp get lease
kubectl -n osvbng-cp exec osvbng-cp-0 -- osvbng show replica
```

The API server is the one lock holder: an API outage longer than the
renew deadline deposes a healthy leader.

### A pair with a witness

Each CP is one voter and serves its vote on `-lease-vote-listen`
(9504) from its start, leading or following; `-lease-voters` names the
other two. A CP leads while two of the three have granted it a lease
it still holds by its own clock. Acquisition takes two rounds and
carries a term higher than any earlier one, which every later majority
will have seen. The witness is the CP image run with
`-lease-witness=:9504`: it serves its vote and nothing else, keeps its
terms in a file under `-data`, and needs only IP reachability from both
boxes. A voter that restarts refuses every vote for the longest lease
duration it has ever run with, so a grant made before the restart runs
out before it grants again.

| Fault | What happens |
| --- | --- |
| The witness down | Nothing, until a second fault |
| The link between the boxes cut, the witness reachable from both | The leader keeps leading |
| The leader's box down | The other CP leads within the lease duration |
| The leader cut from both voters | It cannot renew, exits, and the other CP leads |
| A box and the witness down together | The other CP has one vote and does not lead; its UP forwards its sessions for its fault window. Recovery is by hand, [A pair of boxes](../deploy/pair.md#a-box-and-the-witness-lost-together) |

## Settings

| Flag | Default | What it does |
| --- | --- | --- |
| `-lease` | `none` | `none`, `kubernetes` or `pair` |
| `-lease-duration` | 15s | How long a candidate waits without an observed change before it may acquire |
| `-lease-renew-deadline` | 10s | How long the leader retries a renewal before it stops leading and exits |
| `-lease-retry-period` | 2s | The wait between attempts |
| `-replica-name` | the hostname | This replica's name in the lease, a name the other replicas resolve |
| `-ship-listen` | `:9503` | The leader's journal shipping listener; a follower dials the holder on this port |
| `-lease-voters` | - | Pair: the other two voters as `host:port`, comma separated |
| `-lease-vote-listen` | `:9504` | Pair: where this CP serves its vote |
| `-lease-witness` | - | Run as a pair's witness on this address and nothing else |
| `-config-store` | `file` | `kubernetes` with a Kubernetes Lease, `journal` with a pair |

The durations must satisfy the lease duration above the renew deadline
and the renew deadline above 1.2 times the retry period; a pair also
needs the lease duration at least the renew deadline plus the retry
period. The user plane takes the CP list as `-cp` and `-cp-cpri`,
comma separated (`OSVBNG_CP` and `OSVBNG_CPRI` under Compose).

## State

`osvbng show replica` on the leader:

| Leaf | What it is |
| --- | --- |
| `role` | `LEADER`, `FOLLOWER`, or `SINGLE` with no lease |
| `name` | This replica's name |
| `holder` | The replica that holds the lease |
| `term` | The lease's term, raised by every acquisition |
| `acquired-at` | When this replica acquired it |
| `followers/follower` | Each follower's `acknowledged-generation`, `lag` and `last-ack-at` |

On a CP with no lease:

```
$ osvbng show replica
role: SINGLE
```

The metrics are `osvbng_cp_leader` (1 on the leader),
`osvbng_cp_lease_transitions_total` (the term),
`osvbng_cp_ship_lag_generations` per follower on the leader, and on a
pair `osvbng_cp_lease_votes`, the grants of the last round. The log
lines are `lease acquired` with the term, `lease lost` with the reason,
`osvbng-cp following`, `shipping from`, `snapshot applied` and
`follower caught up`. A round short of a majority is logged with each
voter's answer.

## What is proven

- [tests/29-cp-takeover](https://github.com/veesix-networks/osvbng/tree/main/tests/29-cp-takeover),
  two CPs on a Kubernetes Lease with two UPs in a group and RADIUS
  subscribers: one leads and the other follows with zero lag, killing
  the leader moves the Lease inside its duration with no session
  flapped, a renewal during the takeover is answered from the shipped
  lease, the old leader returns as a follower by snapshot, a CoA's
  change holds across the takeover, a leader cut from the API ends its
  associations within the renew deadline, a graceful stop releases at
  once, the interims and Stops continue, and a takeover restores a
  storm's sessions.
- [tests/50-cp-pair](https://github.com/veesix-networks/osvbng/tree/main/tests/50-cp-pair),
  the pair with a witness: every fault in the table above but the
  double one, the old leader returning as a follower, a graceful stop,
  and three started together giving one leader.
- [tests/48-l2tp-switchover](https://github.com/veesix-networks/osvbng/tree/main/tests/48-l2tp-switchover):
  killing the leader resumes every L2TP tunnel inside the peer's
  cycle, with no tunnel or session flapped.

## Limitations

- The ship port and the vote port carry no TLS. Keep them on a network
  only the replicas and the witness are on.
- Safety rests on the clocks of the replicas running at about the same
  rate over the lease duration; a process paused past the gap between
  the renew deadline and the lease duration at the wrong instant is
  the case a lease cannot cover.
- A pair without its witness cannot elect after losing a box; the
  recovery is by hand.
- A follower answers no gNMI, so the CLI on a follower's host answers
  only once it leads.
