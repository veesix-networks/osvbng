# osvbng

veesix ::networks osvbng is an open source broadband network gateway. It
follows TR-459: a control plane and thin user plane agents (VPP first)
that are separate programs and speak gRPC to each other, with BNG
subscriber management, CGNAT and other services as peers over a shared
attachment-circuit model.

It is free software under the AGPL-3.0-or-later (see [LICENSE](LICENSE)).
Support is available as a paid option; the product is not sold.

## How it is deployed

The control plane and the user plane are ordinary programs. They run:

- together on one box, which is how most small networks will run it;
- as a pair of boxes, each running both;
- as standalone instances per site;
- or with one central control plane and user planes at the sites.

Kubernetes is one way to package it (the Helm charts under
[deploy/helm](deploy/helm)), not a requirement.

## State

v1.0.0 covers everything osvbng v0 did (ADR 0088), each proven by a lab
suite: IPoE (DHCPv4, DHCPv6, SLAAC) and PPPoE subscribers, local, RADIUS
and HTTP AAA with CoA, the L2TP LAC and LNS, CGNAT, per-subscriber QoS,
routing with BGP, OSPF, OSPFv3, LDP and MPLS L3VPN, circuits inside VXLAN
with EVPN type-3, the layer 2 wholesale gateway, and configuration over
NETCONF, gNMI and the `osvbng` CLI. Subscribers survive a user plane
switchover inside a resilience group, and a pair of boxes fails its
control plane over with a witness, with or without Kubernetes.

Limitations, stated plainly:

- The images are the supported install (Docker Compose for one box or a
  pair, Helm under Kubernetes). There are no distribution packages yet;
  `.deb` packages are the next piece of work.
- Under Docker Compose, a NIC bound to vfio-pci (the Intel families) is
  not yet proven on hardware; a ConnectX port and a kernel interface
  are.
- The qualified hardware is listed in
  [context/design/qualified-hardware.md](context/design/qualified-hardware.md).

## Design

All architecture work lives in [context/](context/README.md): research
notes, Architecture Decision Records and design docs. Start with
[ADR 0001](context/decisions/0001-fresh-repo-in-repo-design-memory.md) for
how the repo works.

osvbng v0, the first code base and its releases v0.1 to v0.16.0, is on
the `v0` branch of this repository and remains the reference
implementation this code was checked against.

To contribute, see [CONTRIBUTING.md](CONTRIBUTING.md).
