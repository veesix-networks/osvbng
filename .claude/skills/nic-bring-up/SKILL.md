---
name: nic-bring-up
description: Measure a new server or network card, or the same card with another firmware, driver or VPP, for an osvbng user plane. Use when a machine or card joins the lab, when a card's rules, hash or queues change, when asked whether a kind of traffic reaches every worker, whether the card or software spreads it, or what a path costs in clocks and packets a second; or when Brandon says "new server", "new NIC", "qualify this card" or "is this hitting one worker".
argument-hint: "The node and the card's PCI address, and what changed: a new card, a firmware, a VPP pin, a rule"
---

Written after osvbng #882 (2026-12-24), which took two days to say for
three cards and a container port where each kind of traffic arrives.
Most of that time went on measurements that were wrong and believable.
What was learned is the order below and the traps. When a box that was
fine starts losing frames, that is the vpp-troubleshooting skill.

The answer has a home: `docs/hardware/spreading.md` (a column a card, a
row a kind of traffic; card, kernel, software or one worker) and
osvbng-context `design/qualified-hardware.md`. A cell is measured or it
is a dash. Never copy a cell from a card of the same family.

## The questions, in this order

Each needs the one before it. Stop at the first that surprises.

1. **What is this machine?** `tests/lib/load/node.sh context`: firmware,
   PCIe width and speed, NUMA node, isolated CPUs, flow control. A card
   on the other node or in a slot of half the width explains a rate
   before anything else does.
2. **Where does each kind of frame arrive?** tests/82-card-spread, which
   sends 128 flows of each kind of `tests/lib/spread-probe.py` and reads
   each frame's queue from VPP's trace. No rate is needed: the card's
   choice is the same at one frame a second. A kind on one queue is a
   finding; a kind that lost a frame is a bigger one.
3. **Who chose?** The card (hash or rule), the kernel, or a worker.
   `show log` says what each port was told and what it refused. In
   `show runtime`, a kind is the card's when each worker's `dpdk-input`
   equals what its protocol node worked, and software's when one
   worker's `dpdk-input` has it all and `bng-l2tp-spread` or
   `bng-pppoe-spread` has moved it.
4. **Does every packet arrive in order, once?** Data proves nothing of
   control. Bring real sessions up: tests/67-load-steady, a thousand of
   them, and read the control plane's own counters (retransmissions,
   duplicates, out of order) as well as the loss.
5. **What does it cost?** The highest rate with no loss, for one worker,
   for all, and for the software path, at 128 and at 512 octets: the
   first finds the CPU's limit and the second the port's. Then the
   clocks of each node, read after a trial.
6. **Does it hold when it is uneven?** One subscriber sending more than a
   worker carries, beside the others: only its own worker may lose.
   Then the change while running: a rule added, the software taking over
   and leaving, a port that goes away.

## What good looks like

From the lab's DL360 Gen10 with a ConnectX-5, eight workers. Another CPU
gives other figures; the shape is what carries over.

| Reading | Good | Look again |
| --- | --- | --- |
| Frames a worker, 128 random flows on 8 | Busiest under twice the even share (29 against 16 was seen on a good card) | One worker with everything, or a worker with none |
| One worker, L2TP decapsulated and routed | 4 million a second | Less than half: a debug build, one queue, or CPUs not isolated |
| Eight workers, the card spreading | 20 million or more | The same as one worker: the spread is not happening |
| The software spread | 10 to 12 million, its worker about 54 clocks a frame in the node and 210 receiving | 5 million: frames are handed over late, behind the IP path |
| Ten seconds under the limit | None lost, in the generator's count and the box's | One lost: find which end before the next trial |

A rate counts when three figures agree: what the generator sent, what it
received, and what the box's protocol node worked. Five seconds is
enough to search with; what is published is run again, eight times a
side where runs differ (vpp-troubleshooting, step 3).

## Traps that gave a wrong answer

**The tool asked something else.**

- testpmd's `raw` match on an ixgbe card is taken by the driver's 5-tuple
  parser, which drops the bytes and sends every UDP frame to the queue.
  It read as "this card cannot". Before writing that a card cannot, read
  which parser took the rule, and ask the driver from a small program
  (osvbng-context research/l2tp-spread/x520flow.c).
- "Rule created" says nothing of matching. A ConnectX takes VXLAN rules
  for a UDP port its firmware was never given and matches nothing.
  Always send the frame.
- A wrong build. Check the checksum of the plugin inside the running
  container, not of the file you built.

**The generator was not doing what it said.**

- Subscriber ids stepped by a fixed amount reached 8 of 32,768. Use a
  random one a packet, and count the sessions that received.
- A tunnel is one flow to the generator's card as well: its receive
  thread is the limit in that direction, and reads as the box's loss.
- BNG Blaster behind a LAC sends the downstream as plain IP, the box
  routes it back, and it is counted as received. Trace one packet
  (`trace add dpdk-input`) before a pass is believed or an end blamed.
- A generator that restarts at once with the same tunnel id meets the
  box's memory of the old tunnel for some forty seconds.

**The rig was in the way.**

- Flow control on: a box past its limit slows the sender and loses
  nothing (`node.sh flow-control-off`, both ends).
- `show runtime` during a trial stops the workers. `rx-miss` is not
  cleared by `clear interfaces`: read it before and after.
- VPP's default statistics memory ends it near thirty thousand sessions.
- A UDP tunnel port the kernel gives one card, it gives every card in the
  namespace: an X710 with a port on its kernel driver then stops
  matching its own rules.
- Two rigs at once, or a run started before the last one's sessions are
  gone. Queue them and wait for the box to be empty.
- A port left on vfio-pci by the last test: check both ends have a link
  before sending.

**The dataplane, when a node hands frames between workers.**

- A frame in a hand-off ring that resumes the port's feature arc ends VPP
  when the port's features change meanwhile. Go to `ethernet-input`.
- An aggregate's frame belongs to its member until `bond-input`: a node
  ahead of it that skips the arc loses the frame without a counter.
- The worker that shares frames out must be given none of the work, or
  one busy subscriber on it slows them all; but only while such workers
  are few.
- Anything a card's rule cannot tell apart from data, control among it,
  arrives on several workers and out of order.

## Before it is written down

- The column in `docs/hardware/spreading.md`, a dash where nothing was
  measured, and the reason in "Why a card can or cannot".
- tests/82's list of kinds the card is known to leave on one queue, with
  why. A kind that is no longer on one queue comes off it.
- The runs, on the issue: what was sent, what each end counted, and any
  earlier figure that is withdrawn.
- The node as it was found: ports on their drivers, flow control on,
  `node.sh restore`, the host claim given back.
