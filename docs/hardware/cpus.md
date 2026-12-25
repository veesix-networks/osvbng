# Lay out the CPUs

A worker runs at 100 percent all the time and must never be
interrupted. So the user plane gets CPUs of its own, and everything
else on the box stays off them.

## The rule

Count in cores, not hyperthreads.

| What | Cores | Notes |
| --- | --- | --- |
| The host, and the control plane if it is on this box | 2 or more | Must include CPU 0 |
| VPP's main thread | 1 | FRR shares it |
| Workers | 1 each | Set by `workers` in the configuration. No more than [the card can feed](index.md#how-many-workers-a-card-can-feed) |
| The agent | 1 | Without one it shares the main thread's, and sessions come up more slowly |

1. **Use the socket the card is in, and only that one.** A worker on the
   other socket makes packets cross between them. Six workers beside the
   card carried more than those six and six more on the other socket. The
   user plane says so when it starts, and `osvbng show user-planes` has
   `workers-and-ports-on-other-sockets` in `host-findings`.
2. **Leave the second hyperthread of each core idle.** `osvbng host
   prepare` keeps the host off it for you.
3. **Give the CPUs in order.** The first is the main thread, the next
   ones are the workers, and what is left is the agent's.

## Find your numbers

Which socket is the card in? `0` or `1`; `-1` means the machine has
one.

```
cat /sys/bus/pci/devices/0000:12:00.0/numa_node
```

Which CPUs are on that socket, and which are the same core? Two lines
with the same `CORE` are two hyperthreads: use one of them.

```
lscpu -e=CPU,CORE,NODE
```

## Examples

### One socket, 8 cores

The control plane and the user plane on one box, the card on the only
socket. CPUs 0 to 7 are the cores.

| CPUs | For |
| --- | --- |
| 0, 1 | The host and the control plane |
| 2 | VPP's main thread |
| 3 to 6 | 4 workers |
| 7 | The agent |

```
sudo osvbng host prepare --cpus 2-7 --hugepages 1024
osvbng configure
osvbng set '/user-planes/user-plane[name=up-1]/dataplane/config/workers' 4
```

### Two sockets, 14 cores each

The card is on socket 0, whose cores are CPUs 0
to 13. Socket 1 is the host's and the control plane's.

| CPUs | For |
| --- | --- |
| 0, and all of socket 1 | The host and the control plane |
| 1 | VPP's main thread |
| 2 to 9 | 8 workers |
| 10 to 13 | The agent |

```
sudo osvbng host prepare --cpus 1-13 --hugepages 1024
osvbng configure
osvbng set '/user-planes/user-plane[name=up-1]/dataplane/config/workers' 8
```

### A virtual machine

The same rule twice: once on the hypervisor and once inside the
guest.

- **On the hypervisor**, pin each virtual CPU to a core of the socket
  the card is in, and keep everything else off those cores.
- **In the guest**, lay the virtual CPUs out as above.

`osvbng vm create` does the first on a KVM host and `osvbng install`
does the second: see [The VM on KVM](../deploy/vm.md).

Then commit, and restart the dataplane when it suits you: the new number
of workers starts with it. Forwarding stops for a few seconds.

```
osvbng commit -m "workers" -acknowledge dataplane-restart
osvbng request user-planes user-plane up-1 restart-dataplane -m "workers"
```

## Check it

```
osvbng host check --cpus 2-7
osvbng show user-planes
```

The first says what the running host still lacks for those CPUs. The
second has the same findings in its `host-findings` column, for as long
as the user plane runs. [Prepare the host](../deploy/host.md) explains
each one.
