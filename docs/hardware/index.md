# Choose a card

The network card decides how fast a user plane can go. This page says
which cards work, and how many workers each can feed.

Then: [lay out the CPUs](cpus.md), and [size the box](sizing.md).

## Cards

| Card | Speed | State | Use it for |
| --- | --- | --- | --- |
| Mellanox ConnectX-5 | 100G | Proven | Anything, and the one for QinQ at speed |
| Intel X520, whole port | 10G | Proven | Anything up to 10G |
| Intel X520, virtual function | 10G | Proven | A shared port, up to four workers |
| Intel X710 | 10G | Partly: how it spreads traffic is measured, its circuits are not | Test it before you depend on it |
| Other Intel ixgbe, i40e and ice cards | - | Not tested | Test it before you depend on it |
| Any card, through its Linux driver | - | Works, slower | Labs, and small sites |

*Proven* means a suite runs every circuit type, a switchover and a lost
link on that card before each release. A card that is not proven may
well work: nobody has measured it.

## How many workers a card can feed

Each worker reads a receive queue of its own, and the card decides
which queue a packet goes to. When the card cannot read a packet it
puts it in the first queue, and one worker has to receive all of that
traffic however many workers the box has.

This is **upload only**. Download arrives as plain IP and always uses
every worker.

| Upload | ConnectX-5 | X520 | X520 virtual function | X710 |
| --- | --- | --- | --- | --- |
| Untagged, or one VLAN tag | All workers | All workers | Up to 4 | All workers |
| QinQ | All workers | **One worker** | **One worker** | **One worker** |
| PPPoE | All workers | All workers, shared out in software | All workers, shared out in software | All workers, shared out in software |

- **QinQ on an Intel card:** one worker receives a port's whole upload.
  On a 10G port that is about what one worker carries. A faster port
  needs a card that spreads QinQ.
- **PPPoE shared out in software:** the worker that receives a packet
  passes it to the subscriber's worker. With eight workers a port held
  15 Gb/s with nothing lost.
- **One download or upload** stays on one worker, so its packets keep
  their order. That is so on every card.

## Before you buy

- **Slot.** A dual port 100G card needs PCIe 4.0 to run both ports
  hard. Our lab has PCIe 3.0 slots, and they stop its card at about
  41 Gb/s each way of mixed traffic. `lspci -vv` says `downgraded` when the slot is slower
  than the card.
- **Resilience groups.** Each group takes one MAC address on the port:
  an X520 holds 127, its virtual functions 48 between them, a
  ConnectX-5 128.
- **Virtual functions on X710 and newer Intel cards** take untagged and
  single tag circuits only. Give the user plane the whole port for
  QinQ.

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
describes. The rates are on [Measured throughput](throughput.md).
