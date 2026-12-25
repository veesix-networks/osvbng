# Measured throughput

Every run behind the rates of the
[HPE DL360 Gen10](results/hpe-dl360-gen10.md), and how to take your own.
They are that box's, not what osvbng can do on a better one.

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

- With one and two workers the CPU is the limit: a worker's vectors
  fill and its receive queues overflow.
- From four up the card and its slot take over, and a worker's share
  falls.
- A user plane receives single-segment unless it is asked to carry
  jumbo frames (`jumbo-frames`, or a port's `mtu` over 2000), and a
  ConnectX port is then on its driver's vectorized receive path. With
  jumbo frames VPP asks the port for scattered receive and the driver
  falls back to its scalar path: the same box forwards about a sixth
  less. The tables say which they were measured with.
- Both machines run their 100G card in a PCIe 3.0 slot, which
  carries about 90 Gb/s of frames in each direction between the card
  and the machine. 100 Gb/s in both directions on both ports at once
  cannot be carried here: full-size frames at 50 Gb/s each way are
  past it. Both ports share the card's one link to the machine, so
  traffic that arrives on both at once in bursts is what it absorbs
  worst. A card that can run PCIe 4.0 says so itself: `lspci -vv`
  shows its link `Speed 8GT/s (downgraded)` in a 3.0 slot. A
  dual-port 100G card wants a PCIe 4.0 slot, or a card a port, before
  both ports are run hard at once.

## How a figure is believed

A run counts only where three counts agree on where every frame
went: the generator's, the box's ports' and the box's forwarding
graph's. Six things made earlier figures of this page wrong, and
the suite now refuses a run that shows any of them:

- Ethernet flow control. The ports come up sending and obeying pause
  frames, so a box past its limit slowed the generator and lost
  nothing, and the limit read as the generator's. The suite turns it
  off at both ends and fails a run in which a pause frame was sent.
- The port's receive buffer. A ConnectX card cuts a port's buffer
  from 262,016 to 20,352 bytes when pause frames are turned off, and
  a port then discards under load what the host had room for: a few
  hundred frames once or twice in half an hour at 30 Gb/s each way.
  The user plane gives its ports the whole buffer back, the suite
  does the same for the generator's, and a run on a port that holds
  less is refused.
- The generator's own bursts. The rig's streams had every TRex core
  step through the subscribers together, so the generator's twenty
  cores sent their batches at the same instant: with full-size frames
  on both ports a megabyte arrived at line rate, more than the box's
  port buffer holds, and the box discarded frames at 10 Gb/s that it
  forwards at 40. DPDK's own testpmd in place of the user plane
  discarded the same way. The streams now split the subscribers
  between the cores.
- Memory on the user plane's NUMA node. The card writes what it
  receives into the user plane's memory, and when something else
  takes that node's memory bandwidth it discards at the port just as
  it does with a short buffer. A build running on the box node cost
  a few hundred to a few thousand frames, and a deliberate hammer on
  that node's memory half the traffic; the same on the other node's
  memory cost nothing. The suite holds every other unit's memory to
  the other node for a run. The lab nodes have three of their six
  memory channels a socket populated, which makes them easier to
  upset than a full host.
- The port's own discards. What a port discards before any queue is
  counted by the kernel (`rx_discards_phy`), not by VPP, and is now
  in the box's count.
- The generator's own receive. Frames the generator's port discarded
  read as the box's loss; a run with any is not the box's figure.

An earlier version of this page put that half-hour loss down to the
suite reading the ports' discard counters every second. That was
wrong: 970,000 queries of the card under load cost nothing. It was
the short buffer and the memory above.

Read the rates in packets first. The mix is seven frames of 64
octets, four of 594 and one of 1518, 362 octets on average, which is
the hard case: what a box spends is spent a packet, not an octet.
The same box that carries 34 Gb/s of the mix each way carries 45 of
full-size frames, at a third of the packets.

## Results with eight workers

These rows were taken with jumbo frames carried, the slower receive
path, so each is a floor for a box as it starts: the search by
worker count below has both.

| Test | Offered each way | Result |
| --- | --- | --- |
| Held steady for five minutes | 10 Gb/s, 3.24 million packets a second | 972 million frames each way, none lost; delay through the box 7 microseconds on average, 0.6 ms at most |
| Held for half an hour | 30 Gb/s, 9.72 million packets a second | 17.5 billion frames each way, none lost, three runs of three; delay 9 microseconds on average, 0.8 ms at most |
| Stepped up, a minute a step | 10, 20, 30 Gb/s | None lost at any step |
| Stepped up, past the limit | 40 and 45 Gb/s | 4.3 percent and 14.8 percent lost, all of it discarded by the box's ports |
| Throughput search | up to 45 Gb/s | None lost at 34.4 to 35.9 Gb/s each way over five runs, 11.1 to 11.6 million packets a second each way, each confirmed for a minute; 38.0 Gb/s within half a percent every time |
| Frames of 1518 octets, forty seconds a step | 10, 30, 40 and 45 Gb/s, up to 3.65 million packets a second | A few frames to a few hundred a step from 10 to 40 Gb/s (on 2026-12-21: 4, 85, 108), some runs none. DPDK's testpmd in place of the user plane loses the same way here (at 30 Gb/s in 3 runs of 8, 603 frames, against osvbng's 5 of 8, 291): both ports of one card bursting full-size frames into a PCIe 3.0 slot |
| Frames of 1518 octets, past the limit | 50 Gb/s | 13 percent lost, nearly all of it frames the box's ports had no room to transmit: both ports of one card in a PCIe 3.0 slot. Every worker kept forwarding |
| 65,000 subscribers, the whole address pool | 10 and 20 Gb/s, two minutes each | All bound, at 230 a second; none lost at either rate, delay 12 microseconds on average and 55 at most. Fifteen streams carry them, each listing 16,000 subscribers |
| While subscribers come and go | 10 Gb/s for a minute, 2,200 other subscribers bound and released meanwhile | Every one bound; the box's ports lost no frame |
| A rate limit up and a shaper down on every subscriber | 10 Gb/s for a minute, 1,000 subscribers | 196 million packets counted and as many shaped, none lost |

## Each access protocol, held steady

A second suite holds a thousand subscribers of each access protocol
under the mix for five minutes and counts loss a flow at a time,
with BNG Blaster as the subscribers. Its rates are well inside the
box's limits, which are the search's to find: what it says is that a
protocol forwards under load with nothing lost.

| Subscribers | Each way | Result |
| --- | --- | --- |
| IPoE | 15 Gb/s | 6,000 flows, none lost |
| PPPoE, steered to the workers by the card | 15 Gb/s | 6,000 flows, none lost |
| PPPoE, spread over the workers in software | 15 Gb/s | 6,000 flows, none lost |
| IPv6 of IPoE, an address and a delegated prefix | 15 Gb/s | 12,000 flows, none lost |
| IPv6 of PPPoE, an address and a delegated prefix | 10 Gb/s | 12,000 flows, none lost |
| PPPoE tunnelled to four LNSs (the box as LAC), subscribers to the LNSs | 5 Gb/s | 3,000 flows, none lost |
| The calls of four LACs (the box as LNS) | 5 Gb/s | 6,000 flows, none lost |

The same run with the box on an Intel X520 (two 10G ports on
vfio-pci, four workers) at 0.2 Gb/s each way, which is what the
generator's kernel path offers there: every flow verified, none
lost. That run found the default buffer pool too small for an Intel
box with four workers, fixed since.

No card measured hashes inside a PPPoE frame. The box brings each
session's frames to one worker all the same, the sessions shared
between the workers, in a way it finds for itself. A card that takes
a rule on a source MAC, as the ConnectX-5 does, is given one a
session and delivers the session to its worker's queue. A ConnectX
and an X710 are also told to spread whatever they read no IP in by
MAC address, so a session with no rule still arrives spread over the
workers, and the worker it lands on hands it to the session's own.
An X520 can do neither: the worker that polls its first queue reads
each frame's session and hands it on, which bounds the port by what
that one worker can receive. With eight workers on the ConnectX-5 the
mix held at 15 Gb/s each way with nothing lost by either path; before
the card spread by MAC address the hand-off alone lost 14 % of the
upstream at 20, where the card's rules lost none of
it. Before either, 18 % of the upstream was lost at 15. IPv6 of
PPPoE is held at 10 Gb/s because the generator loses count of its
twelve thousand flows above that, with nothing missed on the box's
ports. The tunnels' rate is what their four outer flows let the
workers share. Traffic towards subscribers spreads as any other
does.

Subscribers coming and going were also tried at 20 and 30 Gb/s.
The box's ports lost nothing at either in any run, but the
generator, which answers DHCP beside the load only in a slower mode,
discarded part of what it received in some of them, so those steps
are not results.

With 65,000 subscribers the box is nearer its limit at a given rate
than with 1,000: every packet finds its session in a table that no
longer sits in the CPU's caches. Where that limit is has not been
measured: the figures first taken at 30 Gb/s and over came from a
generator that offered such a population in bursts, and are
withdrawn until they are taken again.

A delay of 4 ms once a minute showed in early runs with the box
losing nothing. It was the generator's machine, which was not
prepared as the box's was: with both prepared by `osvbng host
prepare` the longest delay in five minutes is 0.6 ms.

## By worker count

Each row is a throughput search, both directions offered at once;
the packet rate is the total through the box:

| Workers | Zero loss | Within 0.5 percent loss | A worker, at zero loss |
| --- | --- | --- | --- |
| 1 | 10.6 Gb/s each way, 6.8 million packets a second | 13.4 Gb/s each way, 8.7 million | 6.8 million packets a second |
| 2 | 21.1 Gb/s each way, 13.7 million | 23.9 Gb/s each way, 15.5 million | 6.8 million |
| 4 | 35.9 Gb/s each way, 23.2 million | 36.6 Gb/s each way, 23.7 million | 5.8 million |
| 8 | 40.9 Gb/s each way, 26.5 million | 42.2 Gb/s each way, 27.3 million | 3.3 million |

The same searches with jumbo frames carried:

| Workers | Zero loss | Within 0.5 percent loss | A worker, at zero loss |
| --- | --- | --- | --- |
| 1 | 9.96 Gb/s each way, 6.5 million packets a second | 12.3 Gb/s each way, 8.0 million | 6.5 million packets a second |
| 2 | 19.8 Gb/s each way, 12.9 million | 22.9 Gb/s each way, 14.8 million | 6.4 million |
| 4 | 29.5 Gb/s each way, 19.1 million | 31.6 Gb/s each way, 20.5 million | 4.8 million |
| 6 | 32.3 Gb/s each way, 20.9 million | 35.2 Gb/s each way, 22.8 million | 3.5 million |
| 8 | 34.4 to 35.9 Gb/s each way, 22.3 to 23.2 million | 38.0 Gb/s each way, 24.6 million | 2.9 million |

Two workers forward twice what one does, and four nearly four
times. Past that the card and its slot are the limit (above), which
is why a worker's share falls: at eight a worker is mostly waiting.

A worker at its limit, with jumbo frames carried, spent about 277
CPU cycles a packet across the whole graph, with 41 packets to a
vector. On another CPU a first
estimate is its clock rate divided by that; the suite replaces the
estimate with a measurement.

The sibling hyperthread of a worker's core is idle in all of these.
Taken offline altogether (`-v siblings:siblings-off`) one worker
forwarded 2 to 6 percent more, which is inside the spread between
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
with it. It also starts device interrupts on the host's own CPUs:
with them on the workers' the longest delay through the box was 4 ms,
and 1 ms without.

The results on this page with eight workers were run again on the
box and the generator prepared by that command and nothing else
(`-v prepare:no`), and are the same.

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

The suite runs before a minor or a major release, as the last leg of
what a release must pass, and by hand, never on a schedule, on a host
with both ports of a ConnectX card cabled to a second host that runs
the generator:

    make lab suite=66-load-mlx5
    make lab suite=66-load-mlx5 ROBOT_ARGS="-v workers:1"
    make lab suite=66-load-mlx5 ROBOT_ARGS="-v soak:yes"

The profiles are the files under `tests/66-load-mlx5/specs/`: the
rates, the durations, the subscriber count and the search's limits
are theirs to change. The soak has no rate of its own: it holds the
mix for half an hour at half of what the same run's search held
within half a percent, so it asks of each host what that host can
do, and its bar is no frame lost. The churn profile restarts TRex in its software
mode, the only one in which it passes DHCP to its subscriber
emulation while it sends.
