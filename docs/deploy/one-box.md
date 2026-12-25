# One box

The control plane and one user plane on a single Linux host, as their
two images under Docker Compose. This is the install for a site that
runs one BNG, and the base of [a pair of boxes](pair.md). Nothing here
needs Kubernetes. The files are in
[deploy/box](https://github.com/veesix-networks/osvbng/tree/main/deploy/box).

## What runs

Three containers:

| Container | Image | What it is |
| --- | --- | --- |
| `cp` | `veesixnetworks/osvbng-cp` | The control plane, its journal and configuration in the `cp-data` volume |
| `redis` | `redis:7-alpine` | The per-subscriber admission lock. Nothing durable: losing it costs re-establishment only |
| `up` | `veesixnetworks/osvbng-up` | The user plane: the agent, VPP and FRR, its mirror in the `up-data` volume |

The CP and the UP are separate containers so that either restarts
without the other. A CP restart leaves the dataplane forwarding. A UP
restart stops forwarding until its VPP is back, a few seconds, and the
CP gives it its sessions again.

The UP runs on the host's network, with five capabilities
(`NET_ADMIN`, `SYS_ADMIN`, `IPC_LOCK`, `SYS_NICE`, `NET_RAW`), and
`SYS_RAWIO` as well with a ConnectX port,
`/dev/net/tun` and `/dev/vhost-net`, and without Docker's AppArmor
profile, which denies the mount a network namespace needs. It is not
a privileged container. VPP's kernel mirror and FRR run in a network
namespace of the container's own, not the host's.

## What is proven

[tests/49-box-compose](https://github.com/veesix-networks/osvbng/tree/main/tests/49-box-compose)
runs this compose file on a host with a Mellanox ConnectX-5: the
access port through DPDK, the core port a kernel interface, an IPoE
and a PPPoE subscriber online, and each container restarted by itself
(the CP restart leaves the dataplane forwarding, the UP restart brings
the sessions back without a flap).

[tests/62-hw-lag](https://github.com/veesix-networks/osvbng/tree/main/tests/62-hw-lag)
proves a port on vfio-pci under Compose: both ports of an Intel X520,
bound as [below](#an-intel-port), taken by an unprivileged UP as the
two links of one port. The i40e and ice families are bound the same
way and are not proven under Compose.

## The host

- Docker Engine with the Compose plugin, on Linux x86-64.
- The host [prepared](host.md) for the CPUs of `OSVBNG_CPUS` and the
  hugepages VPP's buffers and DPDK take: `osvbng host prepare --cpus
  1-5 --hugepages 1024`, then a reboot. `grep Huge /proc/meminfo`
  shows the pages and `osvbng host check --cpus 1-5` the rest. A
  kernel interface port alone needs no hugepages. Of those CPUs the
  first is VPP's main thread, shared with FRR; each worker the
  configuration asks for runs on one of the others at 100 percent; the
  agent runs on what is left. Give the set one CPU more than the main
  thread and the workers need: with none left the agent shares the
  main thread's and the user plane installs sessions more slowly.
- The ports. Each has a role name the configuration uses (`access0`,
  `core0`), bound here to a device.

### A ConnectX port

A ConnectX port is a DPDK port that stays on its kernel driver:
nothing is bound to vfio-pci and the IOMMU is not needed.

- Load `mlx5_core`, `mlx5_ib` and `ib_uverbs` at boot (a file in
  `/etc/modules-load.d/`). On Ubuntu the last two come with
  `linux-modules-extra`. `ls /dev/infiniband` then lists one `uverbs`
  device per port.
- Name the port by its PCI address, which `ethtool -i <interface>`
  prints as `bus-info`: `OSVBNG_DPDK_PORTS=access0:0000:01:00.0`.
- Add `nic-mlx5.yml` to every `docker compose` command:
  `docker compose -f docker-compose.yml -f nic-mlx5.yml ...`. It gives
  the UP `/dev/infiniband`.
- A ConnectX port's rings hold packet buffers: 8192 for each worker to
  receive and 1024 for each worker and one more to transmit. Left
  unset, the user plane's `dataplane/config/packet-buffers` allows for
  them; a value you set must be more than they hold. The UP refuses
  launch settings that are not, and says so.

### An Intel port

An Intel port (the ixgbe, i40e and ice families) runs under DPDK on
`vfio-pci`, away from its kernel driver:

- The IOMMU on: `intel_iommu=on iommu=pt` on the kernel command line,
  and VT-d enabled in the firmware. `ls /sys/kernel/iommu_groups` then
  lists groups.
- The port bound to `vfio-pci` before the UP starts, at every boot. On
  a host installed from the [packages](packages.md) the user plane's
  unit does it; under Compose it is yours to do, and
  `deploy/deb/bind-dpdk-ports.sh` is the script the packages use, run
  with the same `OSVBNG_DPDK_PORTS` in its environment. It refuses a
  port the host uses and one whose IOMMU group it would have to split.
- Name the port by its PCI address:
  `OSVBNG_DPDK_PORTS=core0:0000:37:00.0`.
- Add `nic-vfio.yml` to every `docker compose` command:
  `docker compose -f docker-compose.yml -f nic-vfio.yml ...`. It gives
  the UP the host's vfio devices; the container stays unprivileged.

Once bound, the port is gone from Linux: read its state from VPP.

### Several links as one port

A role bound to several devices is one port, a link aggregate with
LACP toward the switch:

```
OSVBNG_DPDK_PORTS=access0:0000:01:00.0+0000:01:00.1
OSVBNG_HOST_PORTS=eno2+eno3:core0
```

The devices of one role are of one kind, and each is prepared as a
single one is. They are whole ports: a virtual function does not own
its port's link and cannot run LACP. The order matters only in that
the first device's MAC becomes the aggregate's. The type, the hash,
the LACP rate and how many links must be up are the configuration's,
on the port: [User planes](../config/user-planes.md#aggregation).
With nothing set there the aggregate runs LACP at the fast rate.

### A kernel interface

Any interface the host's kernel drives can be a port under af_packet:
`OSVBNG_HOST_PORTS=eno2:core0`. It needs no preparation and no
hugepages, and it is slower than DPDK. The port answers with the
interface's own MAC, which stays the same across restarts.

The interface becomes the UP's alone: the host's network stack no
longer receives anything on it and makes no IPv6 address for it. The
UP also turns generic and large receive offload off on it, since a
frame the kernel has glued together from several is larger than the
port's MTU and would be dropped. Never
name the interface you manage the host through. This stays in place
after the UP stops. To give the interface back to the host:

```
tc qdisc del dev eno2 clsact
ip link set eno2 addrgenmode eui64
```

The UP sets the interface's MTU to the port's and 8 more, for two
tags. What the interface is connected to has to take that too: 1508
for a port of 1500. A veth to a bridge of 1500 loses the largest
packets of a subscriber behind two tags, counted as `tx frame refused
by the interface`. See [MTU and large packets](../config/mtu.md).

## The settings

Copy `env.example` to `.env` beside the compose file and edit it:

| Variable | Example | What it sets |
| --- | --- | --- |
| `OSVBNG_CP_IMAGE` | `veesixnetworks/osvbng-cp:1.0.0` | The CP image, at the same release as the UP's |
| `OSVBNG_UP_IMAGE` | `veesixnetworks/osvbng-up:1.0.0` | The UP image |
| `OSVBNG_NODE_ID` | `box-1` | This host's node name |
| `OSVBNG_LOGICAL_UP` | `up-1` | The user plane this host runs, as the configuration names it under `/user-planes` |
| `OSVBNG_CPUS` | `2-5` | The CPUs of the user plane, the main thread's first: one for the main thread, one a worker and one for the agent. Two or more: one CPU leaves VPP no worker |
| `OSVBNG_DPDK_PORTS` | `access0:0000:01:00.0` | DPDK ports as `role:pci-address`, semicolons between them. Several addresses joined by `+` make the role a link aggregate (below) |
| `OSVBNG_HOST_PORTS` | `eno2:core0` | Kernel interfaces under af_packet as `interface:role`, semicolons between them. Several interfaces joined by `+` make the role a link aggregate |
| `OSVBNG_HUGEPAGE_SIZE` | `2M` | The hugepage size the host reserved, `2M` or `1G`. A DPDK port needs it |
| `OSVBNG_HUGEPAGES` | `1073741824` | The hugepage budget in bytes. A DPDK port needs it |
| `OSVBNG_AUTO_WORKERS` | `true` | With `true`, a configuration that does not set `workers` gets one for each core of `OSVBNG_CPUS`. Empty, it gets none |
| `OSVBNG_LOG_LEVEL` | `info` | `info`, or `debug` for a line per event |

## Bring it up

Start the CP and Redis first:

```
cp env.example .env        # then edit it
docker compose up -d cp redis
```

Commit the configuration before the UP first starts, so that VPP is
launched with the workers and buffers the configuration gives it. The
CLI is in the CP's image and reaches the CP on the container's
loopback:

```
docker compose exec cp osvbng configure
docker compose exec cp osvbng set / "$(cat config.json)"
docker compose exec cp osvbng diff
docker compose exec cp osvbng commit -m "first configuration"
```

The configuration must name the user plane `OSVBNG_LOGICAL_UP` under
`/user-planes`, with its ports, and its `dataplane/config/workers`:
`AUTO`, or a number up to the CPUs in `OSVBNG_CPUS` less two, one for the
main thread and one for the agent. The [guides](../guides/index.md)
build complete configurations, [IPoE and PPPoE together](../guides/ipoe-pppoe.md)
among them; the one tests/49-box-compose commits is
[config/cp/config.json](https://github.com/veesix-networks/osvbng/blob/main/tests/49-box-compose/config/cp/config.json)
in the suite. The compose file gives the UP 512 MB of shared memory,
which VPP's threads and the agent pass control frames through. VPP
takes 33 MB of it when it starts, and 8.1 MB more a worker, so it is
enough for fifty-nine workers. A UP started some other way with
Docker's 64 MB has room for three, and the agent refuses a launch that
needs more, naming the size. Then start the UP:

```
docker compose up -d up
docker compose exec cp osvbng show user-planes
docker compose exec cp osvbng show subscribers
```

`show user-planes` lists the UP as `associated` once it has connected,
and `applied-generation` equal to `mirror-generation` once it has
applied what the CP gave it.

## Day to day

- Logs: `docker compose logs -f cp`, `docker compose logs -f up`. Both
  log JSON lines (see [Monitoring](../manage/monitoring.md)).
- What the user plane is doing: `docker compose exec cp osvbng show workers`.
  Do not run `vppctl` on a box with subscribers: most of its commands stop
  forwarding while they print, and osvbng itself never uses it.
- The CLI: `docker compose exec cp osvbng <command>`; see
  [The osvbng CLI](../manage/cli.md).
- A new version: see [Upgrades](upgrades.md).
- `docker compose down` stops everything and keeps the volumes.
  `docker compose down -v` deletes the volumes, and with them the
  configuration and every session's record.

## Ports and security

- The SCi (9500) and the CPRi (9501) between the CP and the UP carry
  no TLS yet, so the compose file publishes them on the host's
  loopback only.
- gNMI listens on the CP container's loopback, `127.0.0.1:9339`, in
  plaintext. That is where `docker compose exec cp osvbng` reaches it.
  To reach gNMI from another machine, give the CP a certificate and a
  credentials file and publish the port; see [gNMI](../manage/gnmi.md).
  The CP refuses to listen off loopback without TLS.
- Metrics are on the CP container's loopback, `127.0.0.1:9502`, and
  NETCONF is off until the CP is given a host key; see
  [Monitoring](../manage/monitoring.md) and
  [NETCONF](../manage/netconf.md).
- RADIUS, and anything else the CP sends, leaves from the host's
  address through Docker's bridge.

## Limitations

- Under Compose a vfio-pci port is proven on an Intel X520 only
  (above).
- The SCi and the CPRi carry no TLS; keep them on loopback, or on a
  network only the boxes are on.
- The images are the supported install; there are no distribution
  packages.
