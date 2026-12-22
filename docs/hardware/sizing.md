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
