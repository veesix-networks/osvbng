# Size a box

How many workers, how much memory, and how quickly subscribers come
up. Every figure was measured on one box with two 2.2 GHz Xeon Gold
5120 and a ConnectX-5. Yours will differ: treat these as a starting
point.

## Workers, by traffic

Mixed packet sizes, 362 bytes on average, both directions at once, with
nothing lost:

| Workers | Each way |
| --- | --- |
| 1 | 10.6 Gb/s |
| 2 | 21.1 Gb/s |
| 4 | 35.9 Gb/s |
| 8 | 40.9 Gb/s, where the card's slot is the limit and not the workers |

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

| 50,000 subscribers | All online in | Each second |
| --- | --- | --- |
| IPoE | 24 to 26 s | about 2,400 |
| PPPoE | 41 to 51 s | about 1,400 |
| IPoE, a CGNAT mapping each | 27 to 31 s | about 2,200 |
| PPPoE carried to an LNS over L2TP | 48 to 53 s | about 700 |

100,000 subscribers, half of each, were held on one box and came up in
72 to 76 seconds.

## The detail

- [Measured throughput](throughput.md): how the rates were taken, what
  bounds them, and how to run the same test on your box.
- [Measured scale](scale.md): every wave of subscribers, with RADIUS,
  L2TP, VXLAN and DHCP relay, and two hours of churn.
