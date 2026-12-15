# Hardware

What the user plane runs on, which NICs are qualified, and what each
does with subscriber traffic. The control plane has no hardware
needs beyond a Linux x86-64 host; this page is about the user plane.

## The host

- Linux on x86-64.
- Hugepages reserved at boot for VPP's buffers and DPDK, for example
  `default_hugepagesz=2M hugepagesz=2M hugepages=1024` on the kernel
  command line.
- CPUs the host leaves to VPP: `isolcpus=`, `nohz_full=` and
  `rcu_nocbs=` with the same list on the kernel command line, which
  is what `osvbng install` writes ([why](throughput.md)). The first
  is VPP's main thread, shared with FRR; each worker runs on one of
  the others at 100 percent; the agent runs on what is left, so count
  one CPU more than the main thread and the workers. With none left
  the agent shares the main thread's and sessions install more
  slowly.
- The kernel modules `tun`, `vhost_net` and `mpls_router`. VPP's taps
  to the kernel mirror FRR routes over need the first two; MPLS needs
  the third.

How these are set for each install is in
[One box](../deploy/one-box.md) and [Kubernetes](../deploy/kubernetes.md).

## Port types

Every port has a role name the configuration uses (`access0`,
`core0`), bound on each host to a device. Three kinds of device:

| Port | How it reaches VPP | Needs |
| --- | --- | --- |
| Mellanox ConnectX (mlx5) | DPDK, the device stays on its kernel driver `mlx5_core` | `mlx5_core`, `mlx5_ib`, `ib_uverbs`; no IOMMU, no vfio |
| Intel ixgbe, i40e, ice, PF or SR-IOV VF | DPDK on `vfio-pci` | the IOMMU on (`intel_iommu=on iommu=pt`), `vfio-pci` |
| Any kernel interface | af_packet | nothing; slower than DPDK |

Under the Helm charts all three are supported, and virtio-net in a VM.
Under Docker Compose a ConnectX port, a kernel interface and an
Intel X520 port on vfio-pci are proven.

## Qualified NICs

A NIC is qualified when a hardware suite proves every circuit shape,
the virtual MAC filter, the link events and a switchover on it, every
night. A NIC that is not in this table has not been measured, which
is not the same as not working.

| NIC | DPDK driver | Proven by | Queues a port | MACs for virtual MACs | Circuit shapes |
| --- | --- | --- | --- | --- | --- |
| Intel X520 (82599), PF | net_ixgbe | tests/23-hw-x520 | 128 offered | 127 | Every shape |
| Intel X520 (82599), VF | net_ixgbe_vf | tests/23-hw-x520 | 4 | 48 across all VFs of the PF, with 63 VFs | Every shape; the VF filters on the outer 802.1Q VID, so an 802.1ad outer tag passes as untagged |
| Mellanox ConnectX-5 Ex (MT28800), PF | mlx5_pci | tests/44-hw-mlx5 | 1024 offered | 128 | Every shape |

Each resilience group on a port takes one MAC for its virtual MAC, so
the MAC column bounds the groups a port can carry.

An i40e or ice VF (iavf) carries core ports and single-tag circuits
only until its hardware is qualified. Put an access port whose
circuits are QinQ, 802.1ad or inner-any on a PF there.

## What each NIC hashes

How a NIC spreads received frames over its queues decides how many
workers share the upstream. Measured with four queues, as VPP
configures the port. "Spread" is hashed across the queues; "one
queue" arrives on queue 0 only.

| Frame | X520 PF | X520 VF | ConnectX-5 |
| --- | --- | --- | --- |
| Untagged IPv4 or IPv6 | Spread | Spread | Spread |
| One 0x8100 tag | Spread | Spread | Spread |
| 0x8100, 0x8100 | One queue | One queue | Spread |
| 0x88a8, 0x8100 | One queue | One queue | Spread |
| PPPoE session, any tags | One queue | One queue | One queue |

What this means in service:

- On an X520, QinQ and PPPoE upstream on an access port is carried by
  one worker, whatever the worker count. Downstream arrives on the
  core port as IP and spreads.
- On a ConnectX-5, PPPoE upstream is carried by one worker; IPoE
  spreads under every tag shape.
- An X520 VF has four queues, so at most four workers a port.

No plugin depends on what a NIC hashes. Every plugin acts on the
worker a frame arrives on, or hands it to its owner worker; what
differs between NICs is how far the load spreads, never the
behaviour.

## NIC notes

**ConnectX.** The port stays visible to Linux (link state, ethtool,
firmware) while DPDK reads and writes its queues; leave the Linux
interface unconfigured. On Ubuntu `mlx5_ib` and `ib_uverbs` come with
`linux-modules-extra`: install `linux-image-generic` so every kernel
update brings them. Each worker's receive ring on a ConnectX port
holds 8192 packet buffers, so the user plane's
`dataplane/config/packet-buffers` must be more than 8192 times its
workers (65536 for two to four workers); the user plane refuses a
launch that is not, and says why. A full receive ring is counted
nowhere on cards before ConnectX-7.

**Intel on vfio-pci.** The device is unbound from its kernel driver,
so it disappears from Linux; read its state from VPP. vfio hands out
whole IOMMU groups: every device in the port's group goes to vfio-pci
with it. For X520 VFs, the PF stays on the kernel's ixgbe at its
maximum MTU with all-multicast on, and the VFs' extra MACs share one
pool of the PF's.

## Scale

How many subscribers one box holds and how fast they come up is on
[Measured scale](scale.md). What it forwards is on
[Measured throughput](throughput.md).
