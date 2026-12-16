# Measured throughput

What one box forwards, measured by
[tests/66-load-mlx5](https://github.com/veesix-networks/osvbng/tree/main/tests/66-load-mlx5).
Subscribers are brought up first and every packet belongs to one of
their sessions. The traffic is a mix of packet sizes in both
directions at once. Every figure here comes from a result file the
suite wrote, and each run has a report with the graphs behind it.

Read the figures as this hardware's. The suite is written to be run
on any box: on another it gives that box's figures, which is how a
piece of hardware is qualified.

So far this covers IPoE over IPv4. PPPoE, L2TP, IPv6 and CGNAT are not
measured yet (see [What is not tested](../project/testing.md#what-is-not-tested)).

## The setup

- One box under `deploy/box`'s compose file: an HPE DL360 Gen10 with
  two Xeon Gold 5120 at 2.2 GHz, the control plane, Redis and one
  user plane on it.
- Both ports of a Mellanox ConnectX-5 Ex under DPDK: the access port
  on one 100G link, the core port on the other.
- The user plane on 13 CPUs of the card's NUMA node: VPP's main
  thread and up to eight workers, each worker on a core of its own
  with the sibling hyperthread idle.
- 1,000 IPoE subscribers on one tagged circuit, each many flows: the
  far address and the UDP port change with every packet, so the
  NIC's hash spreads them over the workers.
- The mix: 7 packets of 64 bytes, 4 of 594 and 1 of 1518, sizes as
  on the core side (a custom IMIX, RFC 6985). The mean frame is 362
  bytes.
- A rate is layer 1 gigabits a second in each direction: the frame,
  its preamble and the gap between frames.
- The generator is TRex 3.08 on a second machine of the same kind,
  on the far ends of both links. It brings the subscribers up itself
  over DHCP.

## What bounds these figures

Two limits of the lab were reached before the box's with eight
workers, so those figures are floors, not ceilings:

- The generator offers at most about 12.2 million packets a second
  of the mix in each direction, 37.5 Gb/s.
- Both machines run their 100G card in a PCIe 3.0 slot, which
  carries about 126 Gb/s in each direction for the card's two ports
  together. 100 Gb/s in both directions on both ports at once cannot
  be offered here.

## Results with eight workers

| Test | Offered each way | Result |
| --- | --- | --- |
| Held steady for five minutes | 10 Gb/s, 3.24 million packets a second | 972 million frames each way, none lost; delay through the box 6 microseconds on average, 1.2 ms at most |
| Stepped up, a minute a step | 10, 20, 30 Gb/s | None lost at any step |
| Stepped up, past the generator | 40 and 45 Gb/s asked, 37.5 Gb/s offered | None lost |
| Throughput search | up to 45 Gb/s | None lost at 36.6 Gb/s each way, 11.8 million packets a second and 23.7 million through the box, confirmed for a minute; the next step up is the generator's limit |
| 30,000 subscribers | 10 Gb/s for two minutes | None lost |
| While subscribers come and go | 10 Gb/s for a minute, 2,100 other subscribers bound and released meanwhile | Every one bound; the box's ports missed no frame |

At 36.6 Gb/s each way a worker carried 3.0 million packets a second.

## By worker count

With few workers the box, not the lab, is the limit. Each row is a
throughput search, both directions offered at once; the packet rate
is the total through the box:

| Workers | Zero loss | Within 0.5 percent loss | A worker, at 0.5 percent |
| --- | --- | --- | --- |
| 1 | 10.1 Gb/s each way, 6.6 million packets a second | 12.3 Gb/s each way, 8.0 million | 8.0 million packets a second |
| 2 | 19.7 Gb/s each way, 12.8 million | 23.2 Gb/s each way, 15.0 million | 7.5 million |
| 4 | 31.4 Gb/s each way, 20.4 million | at least that: the generator's limit was reached | at least 5.1 million |
| 8 | at least 36.6 Gb/s each way, 23.7 million | at least that | at least 3.0 million |

Two workers forward twice what one does.

A worker at its limit spent about 277 CPU cycles a packet across the
whole graph, with 41 packets to a vector. On another CPU a first
estimate is its clock rate divided by that; the suite replaces the
estimate with a measurement.

The zero-loss figure of a single worker moves from run to run and
the half-percent figure does not. A ConnectX receive queue holds
1,024 packets here, which at 3 million packets a second is a third
of a millisecond: one worker has no slack for the shortest pause,
while eight workers at the same total rate each have eight times as
long. One run of the same search found zero loss only at 4.4 Gb/s
each way; two others found 10.1 and 10.3.

The sibling hyperthread of a worker's core is idle in all of these.
Taken offline altogether (`-v siblings:siblings-off`) one worker
held 10.7 Gb/s each way with zero loss and 12.6 within half a
percent, 2 to 6 percent more, which is inside the spread between
runs.

## What the host must keep off a worker's CPU

Every loss met while building the suite was the box's NIC missing
frames because a worker was held off its CPU for a few milliseconds,
and each was traced to the host, not to the dataplane. On Debian 13
(kernel 6.12):

- The kernel expires the timers of its idle CPUs on one that is
  awake, and a polling worker is always awake. The first worker's
  CPU took over every periodic chore of the machine: connection
  tracking's cleanup for 5.4 ms every 61 seconds, the video output's
  polling for 1.1 ms every 10 seconds.
- Kernel work that is tied to no CPU runs on any CPU its work queues
  allow.
- A limit on systemd's `system.slice` also moves VPP, since a
  container runs under it.

The suite's node preparation (`tests/lib/load/node.sh`) confines
every other unit to the remaining CPUs, moves interrupts and the
kernel's unbound work queues there, takes the user plane's CPUs
offline and back so nothing stays queued on them, and keeps one of
the system's CPUs awake so that CPU holds the timers. With that in
place the five-minute run above lost nothing. It is a runtime
measure for a shared lab node.

An installed host does this at boot. The same node booted with
`isolcpus=1-13` alone, with nothing of osvbng running, held a
spinning program off its CPU for 4.0 ms every 61 seconds and about
0.85 ms every 10 seconds. Booted with `isolcpus=1-13 nohz_full=1-13
rcu_nocbs=1-13`, four such programs ran 140 seconds with no gap over
0.36 ms, and the five-minute run lost nothing twice with no node
preparation at all: the eight workers' CPUs gave 0.19 ms in total to
anything else in 200 seconds. [`osvbng host prepare`](../deploy/host.md)
writes all three for the user plane's CPUs, and `osvbng install`
with it.

## The report

Each run writes `result.json` and `report.html` under
`tests/out/load/<profile>/`. The report shows what was offered and
delivered second by second, packets and vector size for every
worker, CPU cycles a packet for each graph node, what each port
missed, the delay through the box, and three counts of the same
frames side by side: the generator's, the box's ports' and the box's
graph's. A run where those disagree is marked not valid, and a trial
the generator could not offer at its rate is flagged as the
generator's limit.

## Running it yourself

The suite runs by hand, never on a schedule, on a host with both
ports of a ConnectX card cabled to a second host that runs the
generator:

    make lab suite=66-load-mlx5
    make lab suite=66-load-mlx5 ROBOT_ARGS="-v workers:1"
    make lab suite=66-load-mlx5 ROBOT_ARGS="-v soak:yes"

The profiles are the files under `tests/66-load-mlx5/specs/`: the
rates, the durations, the subscriber count and the search's limits
are theirs to change. The churn profile restarts TRex in its software
mode, the only one in which it passes DHCP to its subscriber
emulation while it sends.
