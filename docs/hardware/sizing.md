# Size a box

Three questions, in this order.

## 1. How many workers?

One worker is one core. Find the box nearest to yours in
[Tested hardware](results/index.md) and take what one of its workers
carried. Then:

- **Scale by clock speed.** The same kind of core at 3 GHz does more
  than at 2 GHz, about in proportion.
- **Count packets, not only gigabits.** Small packets cost as much as
  large ones, so voice and gaming traffic needs more workers than video
  at the same rate.
- **Leave room.** Plan for the busiest hour, and in a pair for the other
  box's subscribers as well.
- **Check the card can feed them.** Workers past the number of queues a
  card spreads over receive nothing, and some traffic uses one queue
  only: see
  [Choose a card](index.md#how-many-workers-a-card-can-feed). Settle this
  before you pay for cores.

## Work out a target

Packets decide it, so turn gigabits into packets first:

`packets a second = gigabits x 1,000,000,000 / (8 x (average packet + 20))`

| 100 Gb/s of | Packets a second |
| --- | --- |
| 362 byte packets, our test mix, the hard case | 32.7 million |
| 1,000 byte packets | 12.3 million |

Then divide by what a worker carries. On our 2.2 GHz test box, frames of 128
bytes, none lost, in millions a second:

| Traffic | From subscribers, one worker | Eight workers | To subscribers, one worker | Eight workers |
| --- | --- | --- | --- | --- |
| IPoE, one tag or two | 6 | 25 | 9.6 | 32 |
| PPPoE | 6 | 24 | 10 | 31 |
| L2TP, the box as LNS | 5.2 | 26 | 8.6 | 29 |
| MPLS from the core, one label | - | - | 10 | 31 |
| L2 gateway line | 13 | 42 | 13 | 42 |

**For IPv6 a worker carries less:** between a seventh and a third fewer
packets, IPoE from subscribers the most. Eight workers carried 21 to 24
million from subscribers and 27 to 31 million to them.

**A rate limit on each subscriber costs a third of that or less, a shaper two
fifths, and CGNAT half.** Every packet of a subscriber then has to reach the one worker that
holds their limit or their flows, wherever it arrived. IPoE or PPPoE unless
it says otherwise:

| With it on, every subscriber | From subscribers, one worker | Eight workers | To subscribers, one worker | Eight workers |
| --- | --- | --- | --- | --- |
| A rate limit, IPoE | 5.6 | 18 | 8.8 | 23 |
| A rate limit, PPPoE | 5.4 | 24 | 9 | 23 |
| A rate limit, L2TP, the box as LNS | 4.7 | 17 | 7.8 | 22 |
| A shaper, IPoE or PPPoE | - | - | 6.6 | 19 |
| A shaper, L2TP, the box as LNS | - | - | 5.5 | 18 |
| CGNAT, IPoE | 3.8 | 12 | 6 | 17 |

That is the dataplane by itself, 3,840 subscribers, one direction at a time.
Counting each subscriber for accounting is in every figure. **Plan with the
second table:** a network with paying subscribers has rate limits. Take the
eight worker figures, divide by eight, and leave a third for the busiest hour:
2 million a worker with a rate limit each, 1.6 million with a shaper each, or
1.4 million with CGNAT. A shaper is on what goes to the subscriber.
The box with a control plane and a mix of packet sizes is in
[Measured throughput](throughput.md).

### An example: 400 Gb/s

!!! warning "Calculated, not measured"
    The most we have put through one box is about 90 Gb/s. This is how to
    plan a larger one, and what to test before you buy it.

400 Gb/s of subscriber traffic, both directions added together, 350 down
and 50 up:

| | 1,000 byte average | 362 byte average |
| --- | --- | --- |
| Packets a second | 49 million | 131 million |
| Workers with a rate limit each, 2 million | 25 | 66 |
| Workers with a shaper each, 1.6 million | 31 | 82 |
| Workers with CGNAT, 1.4 million | 35 | 94 |

Your own average is the figure to find first: read the bytes and the
packets of your present BNG's ports at the busiest hour and divide.

- **Ports.** Everything enters by one side and leaves by the other, so the
  subscriber side and the core side each need 350 Gb/s: four 100G ports
  a side, eight in all.
- **Slots.** Four dual port 100G cards, each in its own PCIe 4.0 slot with
  16 lanes. A PCIe 3.0 slot carried about 90 Gb/s each way in our tests,
  so eight ports in those would not do.
- **Sockets.** On a server with two, the user plane runs its workers on the
  socket the card is in and on no other. Six there carried more than twelve split over both, with
  every kind of traffic we tried: the six on the other socket made the box
  slower. A card and workers in each socket is the way to use both, and we
  have not measured that yet.
- **Workers do not add up for ever.** With one card, twelve carried 5 to 36
  percent more than six with a rate limit each or CGNAT, and plain traffic to
  subscribers no more at all. The rates above are for eight workers: do not
  multiply them for more on the same card. Plan for another card, and test it.
- **Cards.** All of the traffic has to be spread by the card. One kind left
  to software is held to 10 to 12 million packets a second a port.
- **Failure.** In a pair each box carries everything when the other is
  down, so each is sized for all of it. Two boxes sized for half are not a
  pair.

Several boxes with a share of the subscribers each are the safer way to
400 Gb/s today. A box of up to 80 Gb/s, both directions added together, is a
size we have measured, and one that fails takes fewer subscribers with it.

### How many CGNAT sessions?

Eight workers on our test box, 61,440 subscribers, 128 byte packets, none lost:

| | 430,000 sessions | 10 million sessions |
| --- | --- | --- |
| From subscribers, packets a second | 10.2 million | 10.2 million |
| To subscribers, packets a second | 12.2 million | 12.0 million |

- **Sessions hardly change the speed. Subscribers do.** With 3,840 of them the
  same box carried 13 and 17 million. Plan from the table here for a full box.
- **New sessions:** 7 million a second were opened with none lost.
- **`max-sessions`** need not be set. For more than 8 million sessions set it, up
  to the memory there is.
- **A full pool** refuses new sessions and counts them. The ones that are open
  go on.
- **Subscribers:** a user plane holds 262,144 behind CGNAT, fewer when each has
  many ports: 256 ports each is the most at that number with the default
  `heap-size`. We have measured 61,440.

## 2. How much memory?

| For each subscriber | Memory |
| --- | --- |
| Control plane, IPoE | 8 KB |
| Control plane, PPPoE | 15 KB |
| User plane's agent | 5 KB |
| VPP | 1 to 3 KB |

100,000 subscribers of both kinds need under 3 GB between them. Memory
for packets comes on top, and sizes itself from the ports and workers.

VPP has memory of its own that it cannot go past: **it stops when either of
these is full**, and every subscriber on the box with it.

- **`heap-size`** holds the subscribers. Its default is 4 GB, or half the
  machine's memory where that is less. VPP uses about 0.5 GB of it before the
  first subscriber, on a box with eight workers.
- **`stats-size`** holds their counters. Its default, 256 MB, is enough for
  about 300,000 subscribers.

CGNAT's sessions have memory of their own, about 440 MB a million. **It sizes
itself**: a pool takes up to a quarter of the free memory, and at most enough for
8 million sessions, when it is made. A user plane with no pool takes none. Set
`max-sessions` when you want another number.

`osvbng support-capture` records how much of each is in use. Before 1.2.0
`heap-size` was 512 MB unless set, which eight workers filled at 14,000 PPPoE
subscribers: **set it to 4096 on an older version**.

- **Fill every memory channel.** It matters more than the amount: the
  card writes each packet to memory, and loses packets when it cannot.

## 3. Which slot?

The slot has to carry both ports at once. A dual port 100G card needs
PCIe 4.0 with 16 lanes. When `lspci -vv` says `downgraded`, the slot is
slower than the card.

## Then measure it

Nothing replaces a test on the box you will run, and one command does it:
[tests/hw](https://github.com/veesix-networks/osvbng/tree/main/tests/hw).
It needs two machines with the same cards, wired to each other, and Debian
on both. A pair rented for a day is enough: the whole run is under an hour,
and each part runs by itself.

It says whether the cables and slots are sound, which traffic the card
spreads over the workers, how many queues a virtual function has, whether
packets of every size and in fragments leave whole and in order, and the
highest rate of each protocol with none lost, by one worker and by eight.

When you have the report, [add your box to the list](results/index.md#add-yours).
