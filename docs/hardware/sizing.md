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

Then divide by what a worker carries. On our 2.2 GHz test box one worker
carried 6.8 million a second of IPoE, and 4 million of L2TP as an LNS.
Plan on half: a worker does less when many run, and the busiest hour needs
room.

### An example: 400 Gb/s

!!! warning "Calculated, not measured"
    The most we have put through one box is about 90 Gb/s. This is how to
    plan a larger one, and what to test before you buy it.

400 Gb/s of subscriber traffic, both directions added together, 350 down
and 50 up:

| | 1,000 byte average | 362 byte average |
| --- | --- | --- |
| Packets a second | 49 million | 131 million |
| Workers for IPoE, 3.4 million each | 15 | 39 |
| Workers for an LNS, 2 million each | 25 | 66 |

Your own average is the figure to find first: read the bytes and the
packets of your present BNG's ports at the busiest hour and divide.

- **Ports.** Everything enters by one side and leaves by the other, so the
  subscriber side and the core side each need 350 Gb/s: four 100G ports
  a side, eight in all.
- **Slots.** Four dual port 100G cards, each in its own PCIe 4.0 slot with
  16 lanes. A PCIe 3.0 slot carried about 90 Gb/s each way in our tests,
  so eight ports in those would not do.
- **Sockets.** On a server with two, give each its own cards and workers. A
  packet that crosses between them costs more, and we have not measured
  how much.
- **Cards.** All of the traffic has to be spread by the card. One kind left
  to software is held to 10 to 12 million packets a second a port.
- **Failure.** In a pair each box carries everything when the other is
  down, so each is sized for all of it. Two boxes sized for half are not a
  pair.

Several boxes with a share of the subscribers each are the safer way to
400 Gb/s today. A box of up to 80 Gb/s, both directions added together, is a
size we have measured, and one that fails takes fewer subscribers with it.

## 2. How much memory?

| For each subscriber | Memory |
| --- | --- |
| Control plane, IPoE | 8 KB |
| Control plane, PPPoE | 15 KB |
| User plane's agent | 5 KB |
| VPP | 1 to 3 KB |

100,000 subscribers of both kinds need under 3 GB between them. Memory
for packets comes on top, and sizes itself from the ports and workers.

- **`stats-size`** is the one setting to raise by hand. Its default, 256
  MB, holds about 300,000 subscribers.
- **Fill every memory channel.** It matters more than the amount: the
  card writes each packet to memory, and loses packets when it cannot.

## 3. Which slot?

The slot has to carry both ports at once. A dual port 100G card needs
PCIe 4.0 with 16 lanes. When `lspci -vv` says `downgraded`, the slot is
slower than the card.

## Then measure it

Nothing replaces a test on the box you will run. When you have one,
[add it to the list](results/index.md#add-yours).
