# Prepare the host

A user plane's workers poll their NIC queues and never sleep. A
worker held off its CPU for a few milliseconds is away for longer
than a receive queue lasts, and the NIC drops what arrives meanwhile.
A Linux host does that to them unless it is told not to: keeping
programs off the CPUs (`isolcpus=`) is not enough, because the kernel
runs its own periodic work on any CPU that is awake, and a polling
CPU always is. [Measured throughput](../hardware/throughput.md) has
the figures: 4 ms every 61 seconds on Debian 13 with `isolcpus=`
alone, and nothing with the host prepared.

So before a user plane carries traffic, whatever it runs under, its
host is prepared. One command does it:

```
osvbng host prepare --cpus 1-13 --hugepages 1024
```

`--cpus` is the CPUs the user plane runs on: VPP's main thread on the
first, a worker on each of the next, the agent on what is left. The
command, as root:

- isolates those CPUs and the hyperthreads that share their cores:
  `isolcpus=`, `nohz_full=` and `rcu_nocbs=` on the kernel command
  line. CPU 0 is never isolated; the kernel keeps its own time there.
- starts every device interrupt on the CPUs left to the host
  (`irqaffinity=`, and `managed_irq` for the ones the kernel places
  itself).
- reserves the hugepages (`--hugepages`, of `--hugepage-size 2M` or
  `1G`) for VPP's buffers and DPDK. A user plane on kernel interfaces
  alone needs none.
- turns the IOMMU on in passthrough mode with `--iommu`, for a port
  bound to vfio-pci.
- writes them to `/etc/default/grub.d/osvbng.cfg`, runs `update-grub`
  and says whether a reboot is needed. It never reboots the host, and
  run again it changes nothing.

On a host without GRUB it writes nothing and prints the parameters to
add by that host's own boot loader; `--print` does the same anywhere.

`osvbng` is the command line a release publishes by itself, so a host
needs nothing else of osvbng installed to run this.

## By way of deploying

| You run | Prepare the host |
| --- | --- |
| [Packages on Debian 13](packages.md) | `osvbng install` does it, with the CPUs and hugepages you answer. Nothing more to run. |
| [One box](one-box.md) under Compose | `osvbng host prepare` with the CPUs of `OSVBNG_CPUS`, then reboot, before `docker compose up`. |
| [Kubernetes](kubernetes.md) | `osvbng host prepare` on every node that carries a user plane, then reboot. Give the kubelet the other CPUs as `reserved-cpus`, so the CPUs it grants a user plane exclusively are the prepared ones. |
| A guest under a hypervisor | On the hypervisor, `osvbng host prepare --guest` with the CPUs the guest's virtual CPUs run on. It also prints the libvirt elements to define the guest with: one virtual CPU pinned to each of them, the emulator's threads on the host's CPUs, the memory on locked hugepages. Then prepare the guest's own kernel the same way, which `osvbng install` does in it. |

## Is this host prepared

```
osvbng host check --cpus 1-13
```

prints what the running kernel does not meet for those CPUs and exits
1, or says they are prepared and exits 0.

A user plane asks the same of its own host each time its dataplane
starts, for the CPUs its workers poll on. It runs whatever the
answer, since a lab or a guest on kernel interfaces is unprepared on
purpose, and it says what it found: one `host not prepared` warning
a finding in its log, and the findings as `host-findings` in its
state, a column of `osvbng show user-planes`.

| Finding | Means |
| --- | --- |
| `cpus-not-isolated` | The host's programs can run on the CPUs (`isolcpus=`). |
| `cpus-not-adaptive-tick` | The kernel's periodic work runs on them and holds a worker off for milliseconds (`nohz_full=`). |
| `rcu-callbacks-on-cpus` | The CPUs run their own RCU callbacks (`rcu_nocbs=`). |
| `siblings-not-isolated` | A hyperthread on a worker's core is left to the host. |
| `interrupts-on-cpus` | Device interrupts are placed on the CPUs by default (`irqaffinity=`). |
| `workers-and-ports-on-other-sockets` | A worker is on a CPU socket that has none of the user plane's cards, or a card is on one that has no worker. `osvbng host prepare` cannot change it: see [CPUs](../hardware/cpus.md). |
| `rdma-keeps-udp-4791` | A ConnectX port's card keeps what is sent to UDP port 4791. See [below](#a-connectx-port-and-rdma). |
| `fewer-nat-sessions-than-configured` | A CGNAT pool's `max-sessions` needs more memory than there is. The pool works, and holds as many sessions as fit. |
| `fewer-workers-than-configured` | The user plane has fewer CPUs on its cards' sockets, or fewer hugepages, than its `workers` need. It runs with fewer. |

### A ConnectX port and RDMA

A ConnectX comes with RDMA on, and then keeps every packet for UDP port 4791 to
itself. The user plane turns it off on its ports each time it starts one after a
boot, which takes that port away for some seconds, and only on a port nobody
else uses. Where it says `rdma-keeps-udp-4791`, that port has virtual functions
or an address of the host's, or the user plane is in a pod that cannot reach the
setting. Turn it off on the host, at boot and before anything uses the port:

```
sudo devlink dev param set pci/0000:12:00.0 name enable_roce value false cmode driverinit
sudo devlink dev reload pci/0000:12:00.0
```

The reload ends the port's virtual functions for whoever has them, and gives the
port its default MTU back.

## Keep other memory off the user plane's NUMA node

On a host with two sockets, anything else that works memory hard on
the NUMA node the user plane's cards are on costs frames: a backup, a
build, a log shipper, or the control plane and Redis of a one box
install under load. The card writes what it receives into the user
plane's memory, and when that node's memory channels are busy it
cannot hand frames to the host and discards them at the port, on a
box whose workers and queues had room. `osvbng host prepare` does
not place other programs' memory: this is yours to do.

How to tell: the port's `rx_discards_phy` (`ethtool -S`) climbs while
VPP's `rx-miss` for the port stays 0.

What to do: hold the other units' memory to the other node, in each
unit or in a slice. For a unit:

```
systemctl set-property backup.service AllowedMemoryNodes=1
```

with the node the user plane is not on. `osvbng show user-planes`
names each card's node.

Measured on a two socket server with three of six memory channels a
socket populated, a ConnectX-5 at 30 Gb/s each way:

| Beside the user plane | Frames discarded |
| --- | --- |
| Fourteen processes writing memory on the user plane's node for 30 s | 143 million a port |
| The same processes on the other node | none |
| A large compile on the user plane's node | discards in 5 runs of 7 |
| The same compile with its memory held to the other node | none in 7 |

A host with one node has nowhere to move memory to. Populate every
memory channel, and count what else shares the box against what it
has to forward.

## What it does not set

osvbng sets what it has measured to change loss, delay or throughput
on its [load suite](../hardware/throughput.md). Measured on a
prepared host at 30 Gb/s each way with eight workers:

| Setting | Effect | Set |
| --- | --- | --- |
| Device interrupts on the host's CPUs | 27,000 interrupts in 100 seconds on the workers' CPUs became 2,400, and the longest delay through the box fell from 4 ms to 1 ms | yes |
| `kernel.numa_balancing=0` | none measured | no |
| The NMI watchdog off | none measured | no |
| Transparent hugepages off | none measured | no |
| Unbound kernel work on the host's CPUs | the kernel already does it for CPUs booted as above | no |

CPU frequency is not there: the lab's firmware keeps it and the
kernel offers no governor on it.
