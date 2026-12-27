# Choose a card

The network card decides how fast a user plane can go. This page says
which cards work, and how many workers each can feed.

Then: see [who spreads the traffic](spreading.md), card or software,
[lay out the CPUs](cpus.md), [size the box](sizing.md), and see
[tested hardware](results/index.md).

## Cards

| Card | Speed | State | Use it for |
| --- | --- | --- | --- |
| Mellanox ConnectX-5 | 100G | Proven | Anything |
| Intel X520, whole port | 10G | Proven | Anything up to 10G |
| Intel X520, virtual function | 10G | Proven | A shared port, up to four workers. See [virtual functions](virtual-functions.md) for this and the other cards' |
| Intel X710 | 10G | Partly: eight workers filled its port with every protocol, by the dataplane alone. A whole user plane on it under load is not proven | Test it before you depend on it |
| Other Intel ixgbe, i40e and ice cards | - | Not tested | Test it before you depend on it |
| Any card, through its Linux driver | - | Works, slower | Labs, and small sites |

*Proven* means a suite runs every circuit type, a switchover and a lost
link on that card before each release. A card that is not proven may
well work: nobody has measured it.

## Which card for which speed

Pick by the speed of the port, then by what your subscribers use.

| You need | Buy | Why |
| --- | --- | --- |
| Up to 10G a port | ConnectX-5, an X710, or an X520 you already own | An X710 spreads all of it too: eight workers filled its port with every protocol. An X520 leaves PPPoE, MPLS and some other traffic to software, which carries 10 million packets a second or more: a full 10G port unless the packets are very small, under about 105 bytes on average |
| 25G to 100G a port | A card that spreads all of your traffic itself: ConnectX-5 today | At these speeds small packets pass what software can hand out |
| Several hundred gigabits | Several of those cards, each in its own full speed slot | See [work out a target](sizing.md#work-out-a-target) |
| A virtual machine or a container | Any | Software or the kernel spreads it, so plan by the software rate |

**The rule we support by:** a card that spreads your traffic in hardware is
supported at its full speed. A card that cannot is supported at 10G, at the
software rate, and not above.

The Intel E810 should spread PPPoE, MPLS and L2TP itself, by its
documents. We have not tested one, so it is not in the table.

## How many workers a card can feed

!!! warning "More cores do not always mean more speed"
    Each worker reads one receive queue of the card. A card can only
    spread a port's traffic over so many queues, and **workers past that
    number receive nothing from the port**. With a card that feeds 16
    workers, a 32 core server receives no more on a port than a 16 core
    one.

The most a port can receive is the number of queues the card spreads
over, times what one worker can carry:

| Card | Queues a port spreads over | So, workers worth having |
| --- | --- | --- |
| ConnectX-5 | More than a server has cores | As many as you have |
| Intel X710 | 64 by its driver, tested to 20 | Up to 64 |
| Intel X520 | 16 | Up to 16. **Do not set more:** the traffic turns uneven and packets are lost |
| Intel X520, virtual function | 4, or 2 on a port with 32 functions or more | Up to 4, or 2 |
| Intel X710, virtual function | 16 | Up to 16 |
| ConnectX-5, virtual function | 1,024 | As many as you have |

A card's data sheet gives the queues it *has*, which can be far more. The
X520 has 128 and spreads over 16.

### What each card spreads

The card has to read something in a packet that differs between
subscribers to choose a queue. Where it reads no IP address, the user
plane tells a ConnectX and an X710 to use the MAC addresses, in the
card itself. Traffic then arrives on every worker straight from the
card. No worker receives it first and shares it out.

| Traffic arriving | ConnectX-5 | X710 | X520 | X520 virtual function |
| --- | --- | --- | --- | --- |
| IPoE, untagged or one VLAN tag | All workers | All workers | All workers | Up to 4 |
| IPoE, QinQ | All workers | All workers | All workers: one kind of outer tag by the card, another shared out in software | **One worker**, then shared out in software |
| PPPoE, any tags | All workers | All workers | **One worker**, then shared out in software | **One worker**, then shared out in software |
| L2 gateway line, from subscribers | All workers | All workers | **One worker**, then shared out in software | Not measured |
| L2 gateway line, back from one router | All workers | All workers | **One worker**, then shared out in software | Not measured |
| IP from the core, untagged or one VLAN tag | All workers | All workers | All workers | Up to 4 |
| MPLS from the core | All workers | All workers | **One worker**, then shared out in software | **One worker**, then shared out in software |
| L2TP, from several peers | All workers | All workers | All workers | Up to 4 |
| L2TP, the calls of one tunnel, any tags | All workers | All workers: untagged, one tag, and one kind of QinQ a port | All workers: the first 2,047 calls, over IPv4 | **One worker**, then shared out in software |

- **An X520 cannot hash PPPoE, MPLS or an L2 line,** nor QinQ of a second
  outer tag type. One worker a port receives those and shares them out to
  the others, and does nothing else with them. That is enough for 10G. A
  faster port needs a ConnectX.
- **An X520 port with a dual-rate optic can lose its link until the
  optic is pulled and put back.** Seen three times in two days on one
  lab port whose optic is dual-rate (it reports 1000BASE-LX as well as
  10G LR), after DPDK had started and stopped on the port many times;
  the other port of the same card, with a 10G-only optic, never did
  it. The optic reports a transmit fault and its laser bias reads
  0 mA (`ethtool -m` on the port's interface), and a link restart, a
  driver rebind and a PCI reset do not clear it. Use 10G-only optics
  in an X520. The cause is not yet known
  ([#886](https://github.com/veesix-networks/osvbng/issues/886)).
- **A ConnectX needs the `SYS_RAWIO` capability to spread by both MAC
  addresses.** The compose file and the chart give it. Without it the
  card spreads by the sender's address alone, and what an L2 gateway
  line hands back from a single router arrives on one worker.
- **One L2TP tunnel is one flow, so its calls are spread by their
  session ids.** Every call of a tunnel has the same addresses and
  ports. osvbng puts which worker a call is for in the session id it
  assigns, and each card reads it there. Measured on a ConnectX-5 with
  eight workers, one tunnel with 32,768 sessions sending carried
  89 Gb/s of 512 byte frames with none lost, where one worker carried
  17.
- **What a card does not read is shared out in software.** The worker
  the tunnel arrives on hands each call to its worker before any other
  work, and is given no calls of its own, so one subscriber's long
  download does not slow it. That carries 12 million packets a second,
  about 37 Gb/s of the mix. It covers the second kind of QinQ on an
  X710, IPv6 tunnels and calls past 2,047 on an X520, and virtual
  functions.
- **A port with no card, in a container, is spread by the kernel.** It
  has a queue a worker and a small program of osvbng's own that chooses
  one for each frame: by session id for L2TP, by address for IPoE and by
  MAC address for PPPoE.
- **A ConnectX reads L2TP once the kernel has given it UDP port
  1701.** The user plane does that itself, with an interface named
  `osvbng-l2tp` that carries no traffic. VXLAN on its own ports, the
  host's or osvbng's, is not affected. Something else on the host bound
  to UDP port 1701 is: the tunnel is then shared out in software.
- **A ConnectX port's kernel interface is put in all-multicast.** The
  user plane does that itself for each ConnectX port it drives. Once a
  port has virtual functions the card delivers multicast by what the
  kernel interface asked for, and a function in all-multicast would
  otherwise take every group the port had not joined: the port then
  answers no IPv6 neighbour solicitation and hears no DHCPv6. Measured
  on a ConnectX-5 with eight functions, 0 of 100 such frames reached
  the port without it and 100 of 100 with it.
- **A tunnel holds 61,440 sessions and a local address 4,095
  tunnels**, since four bits of each id are spent on this.
- **One download or upload** stays on one worker, so its packets keep
  their order. That is so on every card.

## Before you buy

- **Slot.** A dual port 100G card needs PCIe 4.0 to run both ports
  hard. `lspci -vv` says `downgraded` when the slot is slower than the
  card.
- **Resilience groups.** Each group takes one MAC address on the port:
  an X520 holds 127, its virtual functions 48 between them, a
  ConnectX-5 128.
- **Virtual functions** have fewer queues than the port and spread less.
  On an X710 and newer Intel cards they take untagged and single tag
  circuits only: give the user plane the whole port for QinQ. See
  [virtual functions](virtual-functions.md).

## What each card needs from the host

| Card | Driver on the host | Also |
| --- | --- | --- |
| ConnectX | Stays on `mlx5_core`, and stays visible to Linux. Leave its interface unconfigured | `mlx5_ib` and `ib_uverbs` loaded. On Ubuntu install `linux-image-generic`, which keeps them across kernel updates |
| Intel | Moves to `vfio-pci`, and disappears from Linux | The IOMMU on. Everything in the card's IOMMU group moves with it |
| Through its Linux driver | Stays as it is | Nothing |

`osvbng install` and [`osvbng host prepare`](../deploy/host.md) set
these. Every host also needs the `tun`, `vhost_net` and `mpls_router`
modules.

## Where these come from

The cards' suites are
[tests/44-hw-mlx5](https://github.com/veesix-networks/osvbng/tree/main/tests/44-hw-mlx5)
and [tests/23-hw-x520](https://github.com/veesix-networks/osvbng/tree/main/tests/23-hw-x520).
How each card spreads traffic was measured a frame at a time with
DPDK's own test program, as
[the research note](https://github.com/veesix-networks/osvbng-context/blob/main/research/nic-qualification-matrix.md)
describes. What boxes with these cards carried is in
[Tested hardware](results/index.md).
