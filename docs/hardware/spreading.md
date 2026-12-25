# Who spreads the traffic

A user plane is fast when its traffic reaches every worker. This page
says, for each card and each kind of traffic, whether the card does that
or a worker does it in software, and why.

## The three ways

Every worker reads one receive queue of a port. Something has to choose
the queue for each packet:

- **Card.** The card reads something in the packet and picks the queue
  itself. It costs the workers nothing, and no worker comes first. A card
  does it by *hash* (the same fields always give the same queue) or by
  *rule* (this value goes to that queue).
- **Kernel.** A port with no card, in a container, is read through Linux.
  osvbng gives Linux a small program that picks the queue.
- **Software.** All the packets arrive on one worker, which hands each to
  another and does nothing else with them. That one worker is then the
  limit for that traffic on that port.

**One worker** in the tables means none of the three: that traffic is as
fast as a single worker.

## Receiving from subscribers and from the core

| Traffic | ConnectX-5 | X710 | X520 | X520 virtual function | Container |
| --- | --- | --- | --- | --- | --- |
| IPoE, no tag or one | Card, hash | Card, hash | Card, hash | Card, hash, 4 queues | Kernel |
| IPoE, QinQ `0x8100` | Card, hash | Card, hash of MAC addresses | Card, hash | Software | Kernel |
| IPoE, QinQ `0x88a8` | Card, hash | Card, hash of MAC addresses | Card, hash, if the port has no other tagged circuits; else software | Software | Kernel |
| PPPoE, any tags | Card, a rule a subscriber | Card, hash of MAC addresses, then software to its own worker | Software | Software | Kernel, then software to its own worker |
| L2 gateway line | Card, rules on MAC addresses | Card, hash of MAC addresses | Software | - | Kernel |
| IP from the core, no tag or one | Card, hash | Card, hash | Card, hash | Card, hash, 4 queues | Kernel |
| MPLS from the core | Card, hash | Card, hash | Software | Software | Kernel |
| VXLAN to the box | Card, hash | - | - | - | - |

## Receiving L2TP

These are the calls of **one** tunnel, which every card sees as a single
flow. osvbng puts which worker a call is for in the session id, and what
follows is who can read it. It is the same as a LAC and as an LNS.

| The tunnel's packets | ConnectX-5 | X710 | X520 | X520 virtual function | Container |
| --- | --- | --- | --- | --- | --- |
| IPv4, no tag or one | Card | Card | Card | Software | Kernel |
| IPv4, QinQ `0x8100` | Card | Card | Card | Software | Kernel |
| IPv4, QinQ `0x88a8` | Card | Software, or card if the port has no `0x8100` QinQ | Software | Software | Kernel |
| IPv6, no tag or one | Card | Card | Software | Software | Kernel |
| IPv6, QinQ | Card | Software, or card if the tunnels are all IPv6 | Software | Software | Kernel |
| Subscribers the card spreads | All | All | The first 2,047; software spreads the rest | None; software spreads all | All, by the kernel |
| Card rules used | 499 for each of the box's tunnel addresses, however many subscribers | 255 for each tunnel address, 510 with QinQ, however many subscribers | One for each call | None | None |
| Tunnel addresses before software takes over | Not found yet | About 16 | - | - | - |

**A rule is not a subscriber.** On a ConnectX and an X710 a rule says
"calls in this group go to this queue", and every call falls in a group.
255 rules spread ten subscribers or 60,000. Only the X520 needs a rule for
each call, and past its last one the calls are still spread, in software.
No card and no path here has a number of subscribers after which the rest
go to one worker. What software has is a rate, below.

A dash is not measured. The virtual function's column is what its card
gives it, and its software path is the one measured elsewhere.

## What it costs

One tunnel, eight workers, on the [DL360 Gen10](results/hpe-dl360-gen10.md)
with a ConnectX-5. No packet lost at the rates given:

| | 128 byte packets | 512 byte packets |
| --- | --- | --- |
| Card, box as LNS, 32,768 subscribers sending | 21 million a second | 21 million a second, 89 Gb/s |
| Card, box as LAC, 28,672 subscribers | 20 million | 21 million, 89 Gb/s |
| Software, box as LNS | 12 million | 11 million, 47 Gb/s |
| Software, box as LAC | 10 million | - |
| One worker | 4 million | 4 million, 17 Gb/s |

- **Software is enough for 10G.** Ten million packets a second is 31 Gb/s
  of a normal mix of sizes. A 10G port of the smallest packets is 14.9
  million, and is the one case it does not fill.
- **A busy subscriber does not slow the others.** The worker that hands
  packets out is given no subscribers of its own while a quarter of the
  workers or fewer do that job. With one subscriber sending more than a
  worker can carry, only the subscribers on that worker lost packets.
- **When the worker that hands packets out is full,** the card drops what
  it cannot take, before anything is shared out. The other workers then get
  less, but still evenly, since a packet's worker is chosen by its flow and
  not by load. When one of the others is full, only its own flows lose.
- **MPLS on an X520.** One worker carried 9 million packets a second from
  label to IP. Spread in software, the port's whole 10G of 78 byte packets,
  12.5 million, with none lost for 30 seconds.
- **`0x88a8` QinQ and L2 lines on an X520.** Spread in software, 12.9 million
  76 byte packets a second in and out of one port, its full 10G, with none
  lost. One worker carried 11.9 million of the QinQ and 11.5 of the line.
  That is forwarding alone: with a subscriber's accounting and policing one
  worker stops sooner, and the spread gains more.
- **A worker a port.** What a card leaves arrives on a port's first queue.
  Each port's first queue is read by another worker, while there are enough,
  so two ports do not share the worker that hands packets out.
- **All together.** IPoE, PPPoE, a LAC tunnel and an LNS tunnel on one
  pair of ports, 15 Gb/s each way for 1,000 subscribers: none lost.

## Why a card can or cannot

- **ConnectX-5** can be told to read a VXLAN header on any UDP port, and
  a session id sits where a VXLAN number would. The user plane asks Linux
  to name port 1701 for it, with an interface called `osvbng-l2tp`. It
  reads past any tags. For PPPoE it takes a rule for each subscriber's
  MAC address.
- **X710** compares bits at a place in the packet. It has one set of
  places for untagged and single tagged traffic and one more for QinQ, so
  it reads one kind of QinQ a port. It finds no IP address behind two
  tags, so there it uses the MAC addresses.
- **X520** compares two whole bytes at one place in the first 64 of a
  packet. That is one rule for each call, IPv4 only, and one layout at a
  time: it follows when a tunnel's layout changes. **The port stops receiving
  for about 2 ms** as the card is given the first of them, when L2TP first
  arrives after the user plane starts, and again at such a change. It reads IP behind one
  kind of outer tag a port, and nothing in PPPoE, MPLS or an L2 line. It
  marks every packet it did read, so the dataplane shares out the ones
  without the mark, on a port that has circuits or lines of such a kind.
- **A virtual function** can only use what its whole port was given, so it
  has the plain hash and no rules. [Virtual functions](virtual-functions.md)
  has the queues, the speed and the other cards.

## See which it is on your box

```
osvbng show workers
```

has a table `receive-spread`: `software` names the traffic of each port that
software shares out, and is empty when the card does all of it. `osvbng show
user-planes` names each port's card. The user plane's log has more, for each
port one of:

| Line | Meaning |
| --- | --- |
| `the calls of an L2TP tunnel to N local addresses are spread over the receive queues by session id` | The card does it |
| `N L2TP calls are delivered to their workers' queues` | An X520 does it |
| `an L2TP tunnel arrives on one worker; its calls are spread over the workers at receive` | Software does it |
| `the device does not hash MPLS its circuits of two tags its layer 2 lines: the workers share it out at receive` | Software does it, for those the line names |
| `nothing is left to spread at receive` | The port has no such traffic any more |
| `its card delivers every L2TP call to its worker; the spread at receive is off` | The card has taken over |
