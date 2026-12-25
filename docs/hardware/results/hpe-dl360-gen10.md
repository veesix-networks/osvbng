# HPE DL360 Gen10

The box osvbng is developed on. It is an older server in a poor setup
for this work, so read these as a floor.

## The box

| | |
| --- | --- |
| CPU | 2x Intel Xeon Gold 5120, 14 cores each, 2.2 GHz (2017) |
| Memory | 188 GB, three of the six channels of each socket filled |
| Card | Mellanox ConnectX-5 Ex, 2x 100G, in a PCIe 3.0 slot |
| osvbng | 1.1.0 before its release, on bare metal under Docker Compose |

## How it was set up

Every setting at its default but `workers`, on the card's socket, laid
out as in [Lay out the CPUs](../cpus.md). The forwarding runs had CPUs 1
to 13 and up to eight workers; the subscriber runs had two workers.

## Forwarding

IPoE over IPv4 on one VLAN tag, mixed packet sizes of 362 bytes on
average, both directions at once, nothing lost:

| Workers | Each way |
| --- | --- |
| 1 | 10.6 Gb/s |
| 2 | 21.1 Gb/s |
| 4 | 35.9 Gb/s |
| 8 | 40.9 Gb/s |

From four workers up the card's slot is the limit, and the workers have
room to spare. [Measured throughput](../throughput.md) has every run.

### Each protocol

On 2026-12-24, by `tests/hw/qualify.py`: the dataplane by itself, 128 byte
frames, 3,840 subscribers of each kind, one direction, none lost. Millions
of frames a second:

| Traffic | One worker | Eight workers |
| --- | --- | --- |
| Plain IP | 12.7 | 39.9 |
| IPoE, one tag | 6.2 | 25.5 |
| IPoE, two tags, outer `0x8100` | 5.9 | 25.7 |
| IPoE, two tags, outer `0x88a8` | 6.0 | 26.2 |
| PPPoE, one tag | 6.0 | 24.7 |
| L2TP, one tunnel to the box as LNS | 5.2 | 26.2 |
| MPLS from the core, one label | 10.4 | 31.9 |
| L2 gateway line | 13.2 | 42.8 |
| To subscribers: IPoE, one tag | 9.8 | 32.7 |
| To subscribers: IPoE, two tags, either type | 9.6 | 32.6 |
| To subscribers: PPPoE | 10.1 | 31.9 |
| To subscribers: L2TP, one tunnel | 8.6 | 29.4 |
| IPv6: IPoE, one tag | 4.1 | 21.0 |
| IPv6: PPPoE, one tag | 4.8 | 21.6 |
| IPv6: L2TP, one tunnel to the box as LNS | 4.5 | 23.6 |
| To subscribers, IPv6: IPoE, one tag | 7.1 | 31.2 |
| To subscribers, IPv6: PPPoE | 7.3 | 30.7 |
| To subscribers, IPv6: L2TP, one tunnel | 6.2 | 26.5 |

With a service on every subscriber, the same way on 2026-12-25:

| Traffic | One worker | Eight workers |
| --- | --- | --- |
| A rate limit each: IPoE, one tag | 5.6 | 18.1 |
| A rate limit each: PPPoE | 5.5 | 24.0 |
| A rate limit each: L2TP, one tunnel to the box as LNS | 4.8 | 17.6 |
| To subscribers, a rate limit each: IPoE, one tag | 8.9 | 23.9 |
| To subscribers, a rate limit each: PPPoE | 9.1 | 23.8 |
| To subscribers, a rate limit each: L2TP | 7.8 | 22.2 |
| To subscribers, a shaper each: IPoE, one tag | 6.9 | 19.6 |
| To subscribers, a shaper each: PPPoE | 6.6 | 19.3 |
| To subscribers, a shaper each: L2TP | 5.5 | 18.1 |
| CGNAT, 142,000 flows: IPoE, one tag | 3.8 | 13.0 |
| To subscribers, CGNAT: IPoE, one tag | 6.1 | 17.2 |

CGNAT for a full box, 61,440 subscribers and eight workers, on 2026-12-25:

| Traffic | 430,080 sessions | 10,014,720 sessions |
| --- | --- | --- |
| CGNAT: IPoE, one tag | 10.2 | 10.2 |
| To subscribers, CGNAT: IPoE, one tag | 12.2 | 12.0 |

Seven million sessions a second were opened with none lost. A pool of 4 million
sessions that was asked for 10 held 4, and refused and counted the others.

The box stopped each. In the same run packets of every size to 9,000 bytes
and in fragments left whole, and each subscriber's in the order they came.

Workers on the card's CPU socket and on the other, on 2026-12-25, in millions
of packets a second. The card is in the first socket. Two runs, within 4
percent of each other:

| Traffic | 6 on its socket | 12 on its socket | 6 on each | 12 on the other |
| --- | --- | --- | --- | --- |
| IPoE, one tag | 26.1 | 34.0 | 21.7 | 21.7 |
| To subscribers: IPoE | 39.4 | 36.8 | 36.8 | 24.1 |
| A rate limit each | 17.0 | 22.5 | 15.5 | 18.0 |
| To subscribers, a rate limit each | 25.0 | 26.3 | 17.8 | 20.3 |
| CGNAT | 11.8 | 16.0 | 11.0 | 12.7 |
| To subscribers, CGNAT | 16.1 | 20.8 | 12.8 | 16.5 |

Large packets and fragments, in millions of frames a second:

| Traffic | One worker | Eight workers |
| --- | --- | --- |
| Packets of 9,000 bytes, IPoE, PPPoE and L2TP, both ways | 0.07 to 0.09 | 1.39, the full 100G port |
| Subscribers' packets of 2,000 bytes in two fragments, IPoE and PPPoE | 3.8 to 4.2 | 10.7 to 10.9 |
| The same through CGNAT | 1.3 | 2.0 |
| An L2TP tunnel's packets in two fragments, put together at the box | 2.7 | 2.4 |

**Do not carry 9,000 byte packets on a ConnectX with one worker.** The card
hands one queue such packets more slowly than the port brings them, and
discards the rest itself. With eight queues it lost none at the port's full
rate. `port-buffer-drops` in `osvbng show workers` counts them.

The same on two 10G cards in the same servers, where a full port is 8.45
million frames of 128 bytes a second:

| Traffic | X520, one worker | X710, one worker | Either, eight workers |
| --- | --- | --- | --- |
| Plain IP, MPLS, L2 gateway line, and all traffic to subscribers | The full port | The full port | The full port |
| IPoE, one tag | 6.6 | 6.5 | The full port |
| IPoE, two tags | 6.6 to 6.8 | 6.5 to 6.6 | The full port |
| PPPoE, one tag | 5.9 | 5.9 | The full port |
| L2TP, one tunnel to the box as LNS | 5.6 | 5.5 | X520 8.3, X710 the full port |

And with a service on every subscriber, on 2026-12-25:

| Traffic | X520, one worker | X710, one worker | Either, eight workers |
| --- | --- | --- | --- |
| A rate limit each: IPoE, one tag | 5.8 | 5.5 | The full port |
| A rate limit each: PPPoE | 5.2 | 5.1 | The full port |
| A rate limit each: L2TP, one tunnel to the box as LNS | 4.9 | 4.9 | X520 8.3, X710 the full port |
| To subscribers, a rate limit each: IPoE and PPPoE | The full port | The full port | The full port |
| To subscribers, a rate limit each: L2TP | 7.8 | 7.6 | The full port |
| CGNAT, 142,000 flows: IPoE, one tag | 4.1 | 3.9 | The full port |
| To subscribers, CGNAT: IPoE, one tag | 6.1 | 5.9 | The full port |

## Subscribers

All authenticated and accounted by RADIUS, all logging in at once:

| Subscribers | All online in |
| --- | --- |
| 50,000 IPoE | 17 s |
| 50,000 IPoE, a CGNAT mapping each | 17 s |
| 50,000 PPPoE | 31 s |
| 50,000 PPPoE carried to an LNS over L2TP | 40 s |
| 100,000, half IPoE and half PPPoE | 50 s |

That is one run. [Measured scale](../scale.md) has the others.

## Worth knowing

- The card's slot is half as fast as the card. `lspci -vv` shows it as
  `downgraded`.
- With half its memory channels empty, the card loses packets when
  something else on its socket uses memory hard, a software build for
  one.
