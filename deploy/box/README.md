# One box without Kubernetes

The control plane and one user plane on a single host, as their two
images under Docker Compose (ADR 0088 point 4). The Helm charts in
`deploy/helm` are the other way to install; nothing here needs
Kubernetes.

Three containers: `cp`, the shard's `redis`, and `up`, which holds the
agent, VPP and FRR. The CP and the UP are separate on purpose: either
restarts without the other. A CP restart leaves the dataplane
forwarding. A UP restart stops forwarding until its VPP is back, a few
seconds, and the CP gives it its sessions again.

## What is proven

`tests/49-box-compose` runs this file on a host with a Mellanox
ConnectX-5: the access port through DPDK, the core port a kernel
interface, IPoE and PPPoE subscribers online, each container restarted
by itself. Not yet proven under Compose, and so not described here: a
port on vfio-pci (Intel ixgbe, i40e and ice, which the charts support).
A pair (below) is proven by `tests/50-cp-pair` with the same programs
and flags under containerlab; `pair.yml` itself has not run on two
hosts.

## The host

- Docker Engine with the Compose plugin, on Linux x86-64.
- The host prepared for the CPUs of `OSVBNG_CPUS` and the hugepages
  VPP's buffers and DPDK take (docs/deploy/host.md): `osvbng host
  prepare --cpus 1-5 --hugepages 1024`, then a reboot. `grep Huge
  /proc/meminfo` shows the pages and `osvbng host check --cpus 1-5`
  the rest. Of those CPUs the
  first is VPP's main thread, shared with FRR; each worker the
  configuration asks for runs on one of the others at 100 percent; the
  agent runs on what is left. Give the set one CPU more than the main
  thread and the workers need: with none left the agent shares the
  main thread's and the user plane installs sessions more slowly.
- The ports. Every port has a role name the configuration uses
  (`access0`, `core0`), bound here to a device.

### A ConnectX port

A ConnectX port is a DPDK port that stays on its kernel driver: nothing
is bound to vfio-pci and the IOMMU is not needed.

- Load `mlx5_core`, `mlx5_ib` and `ib_uverbs` at boot
  (`/etc/modules-load.d/`). On Ubuntu the last two come with
  `linux-modules-extra`. `ls /dev/infiniband` then lists one `uverbs`
  device per port.
- Name the port by its PCI address (`ethtool -i <interface>` prints it
  as `bus-info`): `OSVBNG_DPDK_PORTS=access0:0000:01:00.0`.
- Add `nic-mlx5.yml` to every `docker compose` command below.
- A ConnectX port's rings hold packet buffers: 8192 for each worker to
  receive and 1024 for each worker and one more to transmit. Left
  unset, the user plane's `dataplane/config/packet-buffers` allows for
  them; a value you set must be more than they hold, and the UP
  refuses launch settings that are not, and says so.

### A kernel interface

Any interface the host's kernel drives can be a port under af_packet:
`OSVBNG_HOST_PORTS=eno2:core0`. It needs no preparation and no hugepages,
and it is slower than DPDK. The port answers with the interface's own
MAC, which stays the same across restarts.

The interface is the UP's alone, and the UP enforces it: the host's
own network stack no longer receives anything on it and makes no IPv6
address for it, so never name the interface you manage the host
through. This stays in place after the UP stops. To give the interface
back to the host:

```
tc qdisc del dev eno2 clsact
ip link set eno2 addrgenmode eui64
```

## Bring it up

```
cp env.example .env        # then edit it
docker compose up -d cp redis
```

Commit the configuration before the UP's first start, so that VPP is
launched with the workers and buffers the configuration gives it. The
CLI is in the CP's image and reaches the CP on the container's
loopback:

```
docker compose exec cp osvbng configure
docker compose exec cp osvbng set / "$(cat config.json)"
docker compose exec cp osvbng diff
docker compose exec cp osvbng commit -m "first configuration"
```

The user plane the configuration names under `/user-planes` is
`OSVBNG_LOGICAL_UP`, and its `dataplane/config/workers` is at most the
CPUs in `OSVBNG_CPUS` less one. Then:

```
docker compose up -d up
docker compose exec cp osvbng show user-planes
docker compose exec cp osvbng show subscribers
```

With a ConnectX port every command is `docker compose -f
docker-compose.yml -f nic-mlx5.yml ...`. With an Intel port on
vfio-pci it is `-f nic-vfio.yml`, and the port is bound on the host
before the UP starts (docs/deploy/one-box.md, "An Intel port").

## A pair

Two boxes, each running this file, with the control plane failing
over between them (ADR 0090). Each CP is one vote of the shard's
lease, and a witness on a third host is the third; a CP leads while
two of the three grant it. The leader ships its journal, the
configuration included, to the other box's CP, which takes over when
the leader's box or its links fail. The two UPs are members of a
resilience group in the configuration, as on any two UPs.

The witness holds no subscriber data and needs only to reach both
boxes over IP; put it apart from both boxes' power and network where
you can (a VM, the RADIUS host). It is the CP image in witness mode:

    docker run -d --name osvbng-witness --restart unless-stopped \
      -p 9504:9504 -v osvbng-witness:/data <cp image> \
      -lease-witness=:9504 -data=/data

On each box, set `OSVBNG_PAIR_ADDRESS` (this box's address on the link
between the boxes), `OSVBNG_PEER_ADDRESS` and `OSVBNG_WITNESS_ADDRESS` in
`.env`, then:

    docker compose -f docker-compose.yml -f pair.yml up -d

Commit the configuration to whichever CP leads (`docker compose logs
cp` says `lease acquired` on that box, `osvbng-cp following` on the
other); the other box's CP receives it.

What to know:

- Ports 9500, 9501, 9503 and 9504 on the pair address carry no TLS
  yet. The link between the boxes and the witness must be a network
  only the three are on.
- Each box's CP uses the Redis on its own box. A takeover costs the
  DHCP relay's in-flight exchanges one retransmission by the client.
- The witness down changes nothing until a second fault. A box and
  the witness lost together leave the other box's CP without a
  majority: it does not lead, and its UP forwards its sessions for the
  fault window with no new subscribers. Once you are sure the other
  box is down, set `OSVBNG_LEASE=none` in `.env` and run `docker compose
  -f docker-compose.yml -f pair.yml up -d cp`: the CP leads at once
  from the journal it holds, configuration included. Do not drop
  `pair.yml` for this; the base file's CP reads its configuration from
  files it never wrote on a pair. A CP with `OSVBNG_LEASE=none` casts no
  vote, so the other box's CP must stay stopped while it runs: with the
  witness it would hold two votes and lead beside it. To return, keep
  the other box's CP stopped, remove `OSVBNG_LEASE` on this box and run
  the same command (this CP leads again once the witness answers),
  then start the other box's CP, which follows.

## Day to day

- Logs: `docker compose logs -f cp`, `docker compose logs -f up`.
- The user plane: `docker compose exec cp osvbng show workers`. Not
  `vppctl` on a box with subscribers: most of its commands stop forwarding
  while they print.
- A new version: change the image tags in `.env`, then `docker compose
  up -d cp` and, in a window, `docker compose up -d up`. The
  configuration, the sessions' journal and the UP's mirror are in the
  `cp-data` and `up-data` volumes and survive both.
- `docker compose down` stops everything and keeps the volumes; `down
  -v` deletes the configuration and every session's record with them.

## What to know

- The UP runs with five capabilities, six with a ConnectX port
  (`SYS_RAWIO`, for the card's rule tables), and without Docker's AppArmor
  profile, which denies the mount a network namespace needs. It is not
  a privileged container.
- The SCi and the CPRi between the two programs carry no TLS yet, so
  the file publishes them on the host's loopback only. gNMI answers on
  the CP container's loopback in plaintext; to reach it from another
  machine, give the CP a certificate and a credentials file and publish
  the port (`osvbng-cp -help`).
- RADIUS, and anything else the CP itself sends, leaves from the host's
  address through Docker's bridge.
