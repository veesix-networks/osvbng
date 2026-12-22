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
