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

**Start with the command.** `tests/hw/qualify.py find`, then `run`, on a
machine wired to its like (tests/hw/README.md). It answers questions 1, 2, 5
and 7 below and part of 4 and 8, checks for the traps it can, and writes a
report. What follows is how to read it, and how to go on by hand where it
has no answer.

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
   and leaving, a port that goes away, a port that joins an aggregate
   late. Ask the CLI ten times a second throughout: a main thread that
   does not answer for seconds is a finding (an X710 takes 10 ms a rule).
7. **Where does each limit lie, and what happens past it?** Rules,
   queues, addresses, sizes of frame. For each: the number, what uses one
   up (a subscriber, a tunnel address, nothing), and whether what is past
   it is spread in software, on one worker, or lost. Fill it and look.

8. **What does a virtual function of it have?** Not the port's figures.
   tests/83-vf-queues gives the queues one gets with 8 functions on the
   port and with 32, since a card may share a fixed number out, and the
   kinds that reach them. Then its rate alone against the whole port's.
   The page is docs/hardware/virtual-functions.md.

## What a run has to leave behind

An operator reads the result to buy a card and size a box, for 10 Gb/s or
for 400. A run that cannot answer these is not finished:

- **Which speeds is this card good for, and for which traffic?** The row
  in docs/hardware/index.md, "Which card for which speed". The policy is
  ADR 0132: hardware that spreads it, full speed; software, 10G and a
  stated rate.
- **Is any number a limit on subscribers?** Never write "255 rules" by
  itself: it reads as 255 subscribers, and it spreads 60,000. Say what one
  rule covers, then how many subscribers that is, then what the next one
  gets. An 82599's 2,047 are calls, and call 2,048 is spread in software.
- **What does one worker carry**, in packets a second, for each protocol,
  at the clock speed of that CPU, and what does the eighth add? These are
  the inputs of docs/hardware/sizing.md, "Work out a target".
- **What stops it first:** the workers, the card, the slot or the
  generator. Say which and how it was told apart. A box is planned from
  the first one it meets.
- **How each figure is known:** measured here, calculated from a measured
  one with the sum shown, or read in a document. A calculated figure is
  never in a table beside measured ones without saying so.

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

- A feature turned on by VPP's CLI and not read back. The CLI refuses in
  text and with success: MPLS stays off until its default table exists,
  and a test of "MPLS off this card's path" then passed with MPLS off
  everywhere. The product makes such things itself from the
  configuration, or refuses the commit by name; a rig has to ask.
- `show runtime` read straight after a burst holds part of it, and the
  rest is in the next reading. Wait a second, or read `show interface`.

**The card was not as it should have been.**

- A card keeps what another program wrote to it. An X710 that had been a
  TRex port missed the rules for untagged L2TP, on an image that had
  passed that morning. Reset the card before a run (`echo globr` to
  /sys/kernel/debug/i40e/<pci>/command, which resets both ports), and
  after a generator has had it (`node.sh give-card` does). It gave a
  second wrong answer the same day: a virtual function put all IPv6 from
  the core on one queue, with every frame marked as hashed and one hash
  for all. A hash that does not change when the address does is a card to
  reset before it is a card that cannot.
- A generator that ended can leave its hugepages in /dev/hugepages. The
  next VPP says it cannot allocate memory. Check that no process maps
  them, then remove them.
- A virtual function whose frame size is over its port's MTU receives
  nothing. The kernel's log on the host says `max_frame out of range`.
- A virtual function receives only the VLANs it has sub-interfaces for.

- A VPP started by hand with no `dev` in its `dpdk` section, to read its
  statistics say, takes every card whose links are down or idle from the
  kernel. Give it `dpdk { no-pci }`, or do not load the plugin.
- Two runs at once take the card from each other and both read as losses.
  `qualify.py` refuses the second; a script of your own does not. Stopping a
  run leaves what it started: wait until both nodes have their drivers back.

**The loss was nowhere in the dataplane.**

- A ConnectX discards what it cannot give a queue in time, and only
  `ethtool -S` says so (`rx_discards_phy`, osvbng's `port-buffer-drops`).
  9,000 octet packets to one queue lost one in eight with every counter of
  VPP at zero. Before a figure is called the box's, read it.
- Rules given to a card under load are a test of their own. An X520 passed
  every rate measured from a low one up, and stopped receiving for good when
  L2TP began at line rate behind other traffic, with a rate limit on each
  subscriber.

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
