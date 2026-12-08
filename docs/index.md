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

**[Documentation](https://docs.osvbng.v6n.io/)** | **[Discord Community](https://dsc.gg/osvbng)**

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
- Control plane failover on a pair of boxes, with or without Kubernetes
- VXLAN access with EVPN type-3, MPLS L3VPN and VRFs
- BGP, OSPF, OSPFv3 and LDP through FRR
- Configuration as a YANG datastore with transactional commits, over
  NETCONF, gNMI and the `osvbng` CLI
- Docker Compose for one box or a pair, Helm charts for Kubernetes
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
in all, came up at once in 171 s (788 a second) and were held.

Every session of every wave came up, and was gone from the dataplane
within a minute of its clients' release (129 s for the 100,000). At
100,000 subscribers the control plane held 1.5 GB, the user plane's
agent 500 MB and VPP 790 MB; idle they are 62, 30 and 370 MB. Per
subscriber that is about 8 KB of control plane for IPoE and 15 KB for
PPPoE, 5 KB of agent and 1 to 3 KB of VPP. The punt rates that bound
how many setups a second reach the control plane are a setting per user
plane (`punt-policers`), as is VPP's statistics memory (`stats-size`).

## Get Started

### One box with Docker Compose

The control plane, Redis and one user plane on a single Linux x86-64
host, as two images:

- `veesixnetworks/osvbng-cp`, the control plane
- `veesixnetworks/osvbng-up`, the user plane: the agent, VPP and FRR

The host needs Docker Engine with the Compose plugin, hugepages reserved
at boot, CPUs set aside for VPP's workers, and its ports: a ConnectX
port through DPDK, a port bound to vfio-pci, or any kernel interface
through af_packet.

```bash
git clone https://github.com/veesix-networks/osvbng.git
cd osvbng/deploy/box
cp env.example .env           # the images, the node, the ports, the CPUs
docker compose up -d cp redis

# your configuration (config.json, written for your network; the guide
# below walks through it), committed before the user plane first starts
docker compose exec cp osvbng configure
docker compose exec cp osvbng set / "$(cat config.json)"
docker compose exec cp osvbng commit -m "first configuration"

docker compose up -d up
```

The full guide, with the pair of boxes and each kind of port, is
[deploy/box/README.md](https://github.com/veesix-networks/osvbng/blob/main/deploy/box/README.md).

### Kubernetes with Helm

The `osvbng-cp` and `osvbng-up` charts install the control plane as a
StatefulSet with leader election and a user plane per node. See
[deploy/helm/README.md](https://github.com/veesix-networks/osvbng/blob/main/deploy/helm/README.md).

### Configuration

Configuration is YANG. The `osvbng` CLI, gNMI and NETCONF all edit the
same datastore, and a commit is checked as a whole before anything is
applied. The modules ship in the control plane image; `yangtree` there
prints them as trees.

## Limitations

- The images are the supported install. Distribution packages (`.deb`)
  are the next piece of work.
- Under Docker Compose, a NIC on vfio-pci (the Intel families) is not
  yet proven on hardware; a ConnectX port and a kernel interface are.

## Design and contributing

Every design decision, research note and design document is in
[context/](https://github.com/veesix-networks/osvbng/tree/main/context),
the osvbng-context repository. To contribute, read
[CONTRIBUTING.md](https://github.com/veesix-networks/osvbng/blob/main/CONTRIBUTING.md).

The VPP plugins are in
[osvbng-vpp](https://github.com/veesix-networks/osvbng-vpp), under
Apache-2.0.
