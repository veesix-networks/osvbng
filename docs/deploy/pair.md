# A pair of boxes

Two boxes, each running the [one box](one-box.md) compose file, with
the control plane failing over between them and the two user planes
in a resilience group. A third host runs a witness. This is the
compact HA shape for a site without Kubernetes; the design is
[ADR 0090](https://github.com/veesix-networks/osvbng/blob/main/context/decisions/0090-a-pair-s-cp-leads-by-a-lease-from-two-of-three-voters-the-witness-is-osvbng-cp.md).

```
             witness (osvbng-cp -lease-witness)
              /                         \
   box 1                                   box 2
   cp (leads)  ---- journal shipped ----  cp (follows)
   redis                                   redis
   up-1   ----- resilience group ------    up-2
     |                                       |
     +------------ access network ----------+
```

## How it works

- **Who leads.** Each CP is one vote of the shard's lease, and the
  witness is the third. A CP leads while two of the three have granted
  it a lease it still holds by its own clock. Only the leader serves
  the SCi, the CPRi, gNMI and NETCONF; the other CP follows and serves
  its metrics alone.
- **The journal.** The leader ships its journal, every session record
  and every configuration generation, to the follower over port 9503.
  On a pair the configuration lives in the journal (`-config-store
  journal`), so the follower holds the same running configuration.
- **The takeover.** When the leader's box or its links fail, the
  follower acquires the lease within the lease duration (15 s by
  default) and leads from the journal it holds: the same sessions, the
  same state epoch, no Accounting-On. Each UP dials its own box's CP,
  then the other's, and finds whichever leads.
- **The user planes.** The two UPs are members of a resilience group
  in the configuration, as any two UPs are; see
  [Resilience groups](../resilience/groups.md). A CP takeover and a UP
  switchover are independent: losing a whole box does both.

The full description of the lease, the votes and the takeover is
[CP failover](../resilience/cp-failover.md).

## What is proven

[tests/50-cp-pair](https://github.com/veesix-networks/osvbng/tree/main/tests/50-cp-pair)
runs the same programs and flags under containerlab: two CPs each
with its own Redis, a witness, two UPs in one group, RADIUS
subscribers. It proves that one CP leads and the other follows with
zero lag, that the witness stopped changes nothing, that a cut
between the boxes keeps the leader, that killing the leader moves the
lead inside the lease duration with no session flapped, that the old
leader returns as a follower, that a leader cut from both voters
exits and the follower leads, that a graceful stop hands over at
once, and that three started together give exactly one leader.

`pair.yml` itself has not been run on two hosts.

[tests/60-acceptance](https://github.com/veesix-networks/osvbng/tree/main/tests/60-acceptance)
runs the pair on two hosts, each installed from the release's VM
image with real NIC ports and the witness on a third address: one CP
leads with all three votes and the other follows at zero lag, a box
powered off moves the lead and the subscribers to the other, and a
box is updated in place in either role.

## The witness

The witness holds no subscriber data and needs only to reach both
boxes over IP. Put it apart from both boxes' power and network where
you can: a VM, the RADIUS host. It is the CP image in witness mode,
which serves its vote and nothing else:

```
docker run -d --name osvbng-witness --restart unless-stopped \
  -p 9504:9504 -v osvbng-witness:/data veesixnetworks/osvbng-cp:1.0.0 \
  -lease-witness=:9504 -data=/data
```

The one thing it keeps is its terms file under `/data`; keep the
volume. One witness can serve several pairs, since each pair's lease
has its own name.

## Each box

Prepare each box as in [One box](one-box.md), then add the pair's
three addresses to `.env`:

| Variable | What it is |
| --- | --- |
| `OSVBNG_PAIR_ADDRESS` | This box's address on the link between the boxes |
| `OSVBNG_PEER_ADDRESS` | The other box's address on that link |
| `OSVBNG_WITNESS_ADDRESS` | The witness's address |

Each box's `OSVBNG_NODE_ID` and `OSVBNG_LOGICAL_UP` are its own
(`box-1` and `up-1`, `box-2` and `up-2`). Then, on each box:

```
docker compose -f docker-compose.yml -f pair.yml up -d
```

With a ConnectX port add `-f nic-mlx5.yml` as on one box.

`pair.yml` changes two things. The CP runs with `-lease pair`,
`-config-store journal`, the other two voters as
`-lease-voters=<peer>:9504,<witness>:9504`, and listens on the pair
address for the other box's UP (9500, 9501), the follower's journal
stream (9503) and the votes (9504). The UP is given both CPs, its own
first: `OSVBNG_CP=127.0.0.1:9500,<peer>:9500`.

## On hosts installed from the packages

A pair of hosts installed with `osvbng install`
([Packages on Debian 13](packages.md)), from the bundle or the VM
image, is the same programs and flags in the packages' two settings
files. Install each host as a `box`, then on each:

In `/etc/osvbng/cp.env`, move the control plane's listeners from
loopback to this box's address on the link between the boxes, and add
the pair's flags to `OSVBNG_CP_ARGS`:

```
-listen=<this box>:9500 -cpri-listen=<this box>:9501
-lease=pair -config-store=journal -replica-name=<this box>
-lease-voters=<other box>:9504,<witness>:9504
-lease-vote-listen=<this box>:9504 -ship-listen=<this box>:9503
```

In `/etc/osvbng/up.env`, give the user plane both control planes, its
own first:

```
OSVBNG_CP=<this box>:9500,<other box>:9500
OSVBNG_CPRI=<this box>:9501,<other box>:9501
```

Then `systemctl restart osvbng-cp osvbng-up`. The witness is as
above, on a third host. An update keeps both files
([Update](packages.md#update)).

## The configuration

Commit to whichever CP leads. `docker compose logs cp` says `lease
acquired` on that box and `osvbng-cp following` on the other, and
`osvbng show replica` prints the role:

```
docker compose exec cp osvbng show replica
```

On a single box the answer is `role: SINGLE`; on the leader of a pair
it is `LEADER` with the holder, the term and each follower's
acknowledged generation and lag. The follower serves no gNMI, so the
CLI on its box answers only once it leads. The follower receives every
commit through the journal. The configuration names both user planes
and puts them in one resilience group;
[A resilient pair](../guides/resilient-pair.md) is a complete one.

## What to know

- Ports 9500, 9501, 9503 and 9504 on the pair address carry no TLS
  yet. The link between the boxes and the witness must be a network
  only the three are on.
- Each box's CP uses the Redis on its own box. A takeover costs the
  DHCP relay's in-flight exchanges one retransmission by the client.
- The witness down changes nothing until a second fault.
- Safety rests on the clocks of the three running at about the same
  rate over the lease duration; a CP process paused for more than the
  5 s between the renew deadline and the lease duration, at the wrong
  instant, is the case the lease cannot cover (ADR 0090,
  Consequences).

## A box and the witness lost together

The surviving CP then holds one vote of three and does not lead. Its
UP keeps forwarding its sessions for the fault window (15 minutes by
default) and admits no new subscribers. Once you are sure the other
box is down:

1. Set `OSVBNG_LEASE=none` in `.env` on the surviving box.
2. Run `docker compose -f docker-compose.yml -f pair.yml up -d cp`.
   The CP leads at once from the journal it holds, its configuration
   included.

Do not drop `pair.yml` for this: the base file's CP reads its
configuration from files, which it never wrote on a pair. A CP with
`OSVBNG_LEASE=none` casts no vote, so the other box's CP must stay
stopped while it runs; with the witness it would hold two votes and
lead beside it.

To return to the pair, keep the other box's CP stopped, remove
`OSVBNG_LEASE` on this box and run the same command (this CP leads
again once the witness answers), then start the other box's CP, which
follows.

## Limitations

- `pair.yml` has not run on two hosts; a pair installed from the
  packages has (above).
- No TLS on the pair's ports.
- The pair needs the third host. Without the witness a lost box leaves
  the other without a leader until the recovery above.
