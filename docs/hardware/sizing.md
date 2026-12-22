# Size a box

How many workers, how much memory, and how quickly subscribers come
up. Treat these as a starting point.

!!! note "These figures are our lab's limits, not osvbng's"
    They come from two older servers in a poor setup for this work:
    2.2 GHz CPUs from 2017, half of their memory channels empty, and
    100G cards in slots too slow for them. We expect newer hardware,
    set up well, to do a good deal better. A dedicated hardware lab is being
    built, and every figure here will be measured again on it.

## Workers, by traffic

Mixed packet sizes, 362 bytes on average, both directions at once, with
nothing lost:

| Workers | Each way |
| --- | --- |
| 1 | 10.6 Gb/s |
| 2 | 21.1 Gb/s |
| 4 | 35.9 Gb/s |
| 8 | 40.9 Gb/s, all the lab's card slot can carry. The workers had room to spare |

- This is IPoE over IPv4 on one VLAN tag. PPPoE, IPv6 and QinQ have no
  such figures yet.
- A faster CPU does more, about in line with its clock.
- Check that [your card can feed them](index.md#how-many-workers-a-card-can-feed):
  extra workers do not help upload the card puts in one queue.
- Leave room. A box at its limit has none for a burst, or for the other
  box's subscribers after a switchover.

## Memory, by subscribers

| | Nobody online | 100,000 subscribers |
| --- | --- | --- |
| Control plane | 62 MB | 1.5 GB |
| User plane's agent | 30 MB | 500 MB |
| VPP | 370 MB | 790 MB |

- **`stats-size`** has to grow with subscribers. The default, 256 MB,
  holds about 300,000.
- **Packet buffers** size themselves from the ports and the workers.
  Leave `packet-buffers` unset unless you have a reason.
- **Memory channels.** Fill them all. The card writes every packet to
  memory, and loses packets when it cannot.

## How fast subscribers come up

After a power cut, or a restart, everybody comes back at once:

| Subscribers | All online in | Each second |
| --- | --- | --- |
| 50,000 IPoE | 17 s | 3,570 |
| 50,000 IPoE, a CGNAT mapping each | 17 s | 3,790 |
| 50,000 PPPoE | 31 s | 1,660 |
| 50,000 PPPoE carried to an LNS over L2TP | 40 s | 830 |
| 100,000, half IPoE and half PPPoE | 50 s | 2,530 |

Every one of them was authenticated and accounted by RADIUS. This is one
run.

## The detail

- [Measured throughput](throughput.md): how the rates were taken, what
  bounds them, and how to run the same test on your box.
- [Measured scale](scale.md): every wave of subscribers, with RADIUS,
  L2TP, VXLAN and DHCP relay, and two hours of churn.
