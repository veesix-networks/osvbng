#
<p align="center">
  <img src="https://raw.githubusercontent.com/veesix-networks/osvbng/main/docs/img/logo.png" alt="osvbng" style="max-width: 50%; height: auto;">
</p>

<p align="center">
  <a href="https://github.com/veesix-networks/osvbng/releases"><img src="https://img.shields.io/github/v/release/veesix-networks/osvbng?include_prereleases&style=for-the-badge" alt="GitHub release"></a>
  <a href="https://dsc.gg/osvbng"><img src="https://img.shields.io/discord/1483536004337107017?label=Discord&logo=discord&logoColor=white&color=5865F2&style=for-the-badge" alt="Discord"></a>
  <a href="https://github.com/veesix-networks/osvbng/blob/main/LICENSE"><img src="https://img.shields.io/badge/License-AGPL--3.0-blue.svg?style=for-the-badge" alt="AGPL-3.0 License"></a>
  <a href="https://docs.osvbng.v6n.io/"><img src="https://img.shields.io/badge/Docs-docs.osvbng.v6n.io-green?style=for-the-badge" alt="Documentation"></a>
</p>

<a href="https://github.com/veesix-networks/osvbng" target="_blank">osvbng</a>
(Open Source Virtual Broadband Network Gateway) is an open source BNG
for ISPs, built on VPP and standard x86 hardware. From v1.0.0 it follows
TR-459: a control plane and user planes that are separate programs,
speaking gRPC to each other, so they run together on one box, as a pair
of boxes, or apart with one control plane serving user planes at many
sites.

**[Documentation](https://docs.osvbng.v6n.io/)** | **[Changelog](https://docs.osvbng.v6n.io/changelog/)** | **[Discord Community](https://dsc.gg/osvbng)**

> v1.0.0 is a new code base. The previous one, its releases v0.1 to
> v0.16.0 are on the
> [`v0` branch](https://github.com/veesix-networks/osvbng/tree/v0), and
> its documentation stays at
> [docs.osvbng.v6n.io/v0](https://docs.osvbng.v6n.io/v0/).

## Key Features

- Control and user plane separation (TR-459): the control plane and the
  VPP user planes are separate programs, on one box or many
- IPoE (DHCPv4, DHCPv6 with IA_NA and IA_PD, SLAAC) and PPPoE
- AAA: local, RADIUS with CoA and Disconnect, and HTTP
- L2TP LAC and LNS
- L2 wholesale gateway (subscriber circuits handed to a retail ISP)
- Per-subscriber QoS with port and S-VLAN aggregates
- CGNAT with port blocks and deterministic mapping
- Resilience groups across user planes, with a hitless switchover
- Link aggregation with LACP on access and core ports
- Control plane failover on a pair of boxes, with or without Kubernetes
- VXLAN access with EVPN type-3, MPLS L3VPN and VRFs
- BGP, OSPF, OSPFv3 and LDP through FRR
- Configuration as a YANG datastore with transactional commits, over
  NETCONF, gNMI and the `osvbng` CLI
- Debian 13 packages with an installer and in-place updates, a VM
  image, Docker Compose for one box or a pair, Helm charts for
  Kubernetes
- Free software under the AGPL-3.0-or-later, with optional paid support

## Measured scale

One box, a ConnectX-5 port through DPDK, the user plane on three CPUs
(VPP's main thread and two workers), the product's defaults,
bngblaster offering 1,000 dual-stack setups a second
([tests/55-scale-mlx5](https://github.com/veesix-networks/osvbng/tree/main/tests/55-scale-mlx5)):

Each protocol alone, one wave after another:

| Subscribers | IPoE: time to full, setups a second | PPPoE: time to full, setups a second |
| --- | --- | --- |
| 5,000 | 10 s, 828 | 13 s, 478 |
| 10,000 | 17 s, 806 | 27 s, 378 |
| 20,000 | 29 s, 801 | 49 s, 500 |
| 50,000 | 67 s, 779 | 92 s, 533 |

Then both together: 50,000 IPoE and 50,000 PPPoE subscribers, 100,000
in all, came up at once in 171 s (788 a second) and were held. At
100,000 subscribers the control plane held 1.5 GB, the user plane's
agent 500 MB and VPP 790 MB. The setup and the memory per subscriber
are on [Measured scale](https://docs.osvbng.v6n.io/hardware/scale/).

## Get Started

### One box with Docker Compose

The control plane, Redis and one user plane on a single Linux x86-64
host, as two images:

- `veesixnetworks/osvbng-cp`, the control plane
- `veesixnetworks/osvbng-up`, the user plane: the agent, VPP and FRR

The host needs Docker Engine with the Compose plugin, hugepages reserved
at boot, CPUs set aside for VPP's workers, and its ports: a ConnectX
port through DPDK, or any kernel interface through af_packet.

```bash
git clone https://github.com/veesix-networks/osvbng.git
cd osvbng/deploy/box
cp env.example .env           # the images, the node, the ports, the CPUs
docker compose up -d cp redis

# your configuration (config.json, written for your network; the guides
# walk through it), committed before the user plane first starts
docker compose exec cp osvbng configure
docker compose exec cp osvbng set / "$(cat config.json)"
docker compose exec cp osvbng commit -m "first configuration"

docker compose up -d up
```

The full guide is [One box](https://docs.osvbng.v6n.io/deploy/one-box/);
two boxes with control plane failover is
[A pair](https://docs.osvbng.v6n.io/deploy/pair/).

### Debian packages and the VM image

Releases after 1.0.0 publish a signed bundle of Debian 13 packages
and a VM image (qcow2) with those packages in it. `osvbng install` asks the
node's settings and sets the host up under systemd, with no Docker;
`osvbng update` moves it to a later release in place and rolls back.
See [Packages on Debian 13](https://docs.osvbng.v6n.io/deploy/packages/).

### Kubernetes with Helm

The `osvbng-cp` and `osvbng-up` charts install the control plane as a
StatefulSet with leader election and a user plane per node. See
[Kubernetes](https://docs.osvbng.v6n.io/deploy/kubernetes/).

### Configuration

Configuration is YANG. The `osvbng` CLI, gNMI and NETCONF all edit the
same datastore, and a commit is checked as a whole before anything is
applied. The modules ship in the control plane image; `yangtree` there
prints them as trees. Start with the
[Concepts](https://docs.osvbng.v6n.io/start/concepts/), then a
[guide](https://docs.osvbng.v6n.io/guides/) close to your network; every
module is in the
[configuration reference](https://docs.osvbng.v6n.io/config/).

## Limitations

What is proven and what is not:

- IPoE, PPPoE, a CGNAT mapping a subscriber, L2TP as a LAC and as an
  LNS, VXLAN access and DHCP relay are measured at 50,000 subscribers
  on one box, with local authentication and with RADIUS and
  accounting, and with no subscriber traffic
  ([Measured scale](https://docs.osvbng.v6n.io/hardware/scale/)).
  EVPN, the L2 gateway and CGNAT under traffic work in the lab suites,
  at a handful of subscribers each, and are not load tested.
- The longest run under churn is two hours, 20,000 subscribers ended
  and restarted at random throughout. Nothing has run for days, so a
  slower leak and timer drift are not ruled out.
- The distribution packages are for Debian 13 on x86-64 only, and are
  proven on virtual machines: with kernel interfaces as ports, and
  with virtual functions of a ConnectX-5, an Intel X520 and an X710
  passed through to them. A host installed from them on bare metal,
  with a physical function, is not proven
  ([Packages on Debian 13](deploy/packages.md)).
- A port on vfio-pci is proven on an Intel X520, under Docker Compose
  and under the Helm charts. An X710 is proven only as a virtual
  function inside a guest, and the ice family not at all.
- A pair on two hosts is proven installed from the VM image, with
  real NIC ports. The compose file for a pair (`pair.yml`) has not run
  on two hosts; its programs and flags are proven under containerlab.

Every lab suite and what it proves is on
[Testing](https://docs.osvbng.v6n.io/project/testing/).

## Design and contributing

Every design decision, research note and design document is in
[context/](https://github.com/veesix-networks/osvbng/tree/main/context),
the osvbng-context repository. To contribute, read
[Contributing](https://docs.osvbng.v6n.io/project/contributing/).

The VPP plugins are in
[osvbng-vpp](https://github.com/veesix-networks/osvbng-vpp), under
Apache-2.0.
