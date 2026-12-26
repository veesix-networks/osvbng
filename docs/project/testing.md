# Testing

What is tested, where it runs, and what is not tested yet. A feature
is described in these docs as working when a lab suite proves it, and
the suite is named on the feature's page.

## Layers

**Unit and in-process tests.** `make test` runs the Go tests,
including whole associations between a control plane and a user
plane agent over an in-memory connection. `make ci` runs everything
the pull request gate runs: lint, protobuf drift, build, unit tests,
dead code, the sign-off check and the design memory checks.

**The compose rig.** `make up` starts a control plane and a mock user
plane under Docker Compose (`deploy/compose/`), talking over the SCi.
It proves packaging, flags and the association without a dataplane.

**Lab suites.** Each suite under `tests/<nn>-<name>/` is Robot
Framework over a containerlab topology: the real control plane and
user plane images, VPP with the osvbng plugins, and real peers around
them:

| Peer | Image | Plays |
| --- | --- | --- |
| BNG Blaster 0.9.30 | `veesixnetworks/bngblaster` | IPoE, PPPoE and L2TP subscribers, an L2TP LAC and LNS, wholesale handoffs, traffic |
| BNG Blaster 1.3.0 | `veesixnetworks/bngblaster:1.3.0-dpdk` | the subscribers of the scale and load suites, on real ports |
| FRR 10.7.1 | `quay.io/frrouting/frr` | core routers, a P router, an EVPN leaf |
| FreeRADIUS 3.2.7 | `freeradius/freeradius-server` | authentication, accounting, CoA and Disconnect |
| ISC Kea | built in `tests/kea` | the DHCPv4 and DHCPv6 servers behind a relay |
| xl2tpd and pppd | built in `tests/xl2tpd`, `tests/pppd` | a Linux LAC and Linux PPP subscribers |
| netopeer2 and ncclient | `sysrepo/netopeer2` | a NETCONF client |
| k3s | `rancher/k3s` | the Helm install |

A suite asserts what a subscriber and its peers see on the wire and
what the control plane reports, never only that a process started.
Many suites run on a resilience group of two user planes and switch
it over in both directions.

**Hardware suites.** Suites that need real NICs run on hosts with an
Intel X520 and a Mellanox ConnectX-5 (see
[Hardware](../hardware/index.md)).

## When they run

- On every pull request: `make ci`, on the maintainers' runners.
- On a pull request, by its author: the cases that prove the change,
  on a lab kept standing between runs (`make lab-up`, `lab-sync`,
  `lab-case`). The pull request names the cases it ran.
- Before a release, on the commit that will be released: every lab
  suite, from a fresh build of VPP and the images, with the coverage
  check, the hardware suites on their hosts, the acceptance suite on
  an installed pair, and last a load leg on two hosts joined by 100G
  links: each access protocol held under traffic for five minutes
  with no packet lost for a patch release
  (`tests/67-load-steady`), and the limits and a half-hour soak as
  well for a minor or a major one (`tests/66-load-mlx5`). A release
  is not published unless all of it passed on that commit. No suite is
  outside it, but for the limits and the soak on a patch release. The
  scale suite (`tests/55-scale-mlx5`) has to hold 50,000 subscribers of
  each protocol, and 100,000 of two together. Nothing runs on a
  schedule.
- On a release tag: the dataplane performance build on the hardware
  hosts.

Statement coverage per package is a ratchet: it is checked in that
run with every suite's coverage profile merged in, and it only moves
up.

## The suites

| Suite | What it proves |
| --- | --- |
| 01-ipoe-punt | One IPoE subscriber comes online through the CP and UP |
| 02-recovery | The CP and the UP recover their state after each kind of restart |
| 03-srg-switchover | A CP-managed switchover of a two-UP resilience group, with routing following |
| 04-ipoe-local | IPoE with local authentication, both address families |
| 05-vrf-isolation | A pool in a VRF with its own gateway and uplink |
| 06-dhcpv4-client | DHCPv4 client states BNG Blaster cannot produce: option 82, INIT-REBOOT, INFORM, DECLINE |
| 06-pppoe-radius | PPPoE with RADIUS, CHAP and PAP |
| 07-pppoe-local | PPPoE with local authentication |
| 08-pppoe-max-payload | PPP-Max-Payload (RFC 4638) and the MSS clamp on the wire |
| 09-pppoe-cp-restart | PPPoE sessions across a CP restart |
| 10-pppoe-switchover | A PPPoE subscriber across a switchover |
| 11-ipoe-radius | IPoE with RADIUS |
| 12-routing | OSPF and iBGP from both members of a group, the pool from the active one |
| 13-radius-switchover | RADIUS accounting across a switchover |
| 13-routing-policy | Routing policy on eBGP |
| 14-dhcp-relay-proxy | DHCPv4 and DHCPv6 relay and proxy to Kea, across a switchover |
| 15-dhcpv6-client | DHCPv6 server rules, one case per rule |
| 16-dhcpv6-ldra | The DHCPv6 LDRA (RFC 6221) under server, relay and proxy |
| 17-ipoe-families | IPv4 only, IPv6 only and dual stack profiles, toggled live |
| 18-radius-coa | CoA and Disconnect (RFC 5176) on a two-UP group |
| 19-reconnect-storm | The session setup rate under a reconnect storm |
| 20-restart-survival | Agent, VPP and CP restarts and a member stopped dead, sessions kept |
| 21-k3s-install | The Helm charts installed on k3s |
| 22-dpdk-vdev | The UP's DPDK path on a virtual device |
| 23-hw-x520 | DPDK ports on an Intel X520, PF and VFs |
| 24-radius-vrf | RADIUS reached only through a management VRF |
| 25-http-aaa | The HTTP AAA provider |
| 25-l3vpn | MPLS L3VPN with LDP and VPNv4 from both members of a group |
| 26-gnmi-tls | The gNMI listener with TLS and its user store |
| 27-cli-config | The `osvbng` CLI: configure, set, delete, diff, commit |
| 28-gnmi-subscribers | The subscribers tree read whole over gNMI |
| 29-cp-takeover | CP takeover under a Kubernetes Lease |
| 30-radius-failover | The active member stopped dead, RADIUS addresses and accounting kept |
| 31-vrf-leaking | VRF route leaking through the VPN RIB |
| 32-ipoe-qos | Per-subscriber policing and shaping and the port tree, IPoE |
| 33-pppoe-qos | Per-subscriber QoS, PPPoE |
| 34-netconf | NETCONF configuration and retrieval |
| 35-netconf-notifications | NETCONF notifications and subscriptions |
| 36-cgnat-ipoe | CGNAT with port block allocation, IPoE |
| 37-cgnat-pppoe | CGNAT with PPPoE |
| 38-cgnat-deterministic | Deterministic CGNAT (RFC 7422) |
| 39-cgnat-vrf-bypass | CGNAT across network instances, the destination bypass |
| 40-cgnat-icmp | CGNAT ICMP errors, hairpinning, fragments |
| 41-cgnat-ipfix | CGNAT logging over IPFIX |
| 42-cgnat-standalone | A standalone CGNAT user plane |
| 43-load-balancing | Subscribers balanced across two resilience groups |
| 44-hw-mlx5 | DPDK ports on a Mellanox ConnectX-5 |
| 45-l2tp-lac | The L2TP LAC |
| 46-l2tp-lns | The L2TP LNS against xl2tpd and pppd |
| 47-l2tp-radius | RADIUS tunnel attributes on the LAC |
| 48-l2tp-switchover | L2TP across a switchover and a CP takeover |
| 49-box-compose | One box under Docker Compose on a ConnectX-5 |
| 50-cp-pair | CP failover on a pair without Kubernetes |
| 51-vxlan-access | Subscribers inside a VXLAN tunnel |
| 52-evpn-access | VXLAN access with EVPN type-3 against an FRR leaf |
| 53-l2gw | The layer 2 wholesale gateway on ports |
| 54-l2gw-vxlan | The wholesale gateway with both sides inside VXLAN |
| 55-scale-mlx5 | How many subscribers one box holds and how fast they come up |
| 56-host-packages | A Debian 13 host installed from the packages with `osvbng install`, updated in place and rolled back |
| 57-host-packages-x520 | A host installed from the packages with a DPDK port on `vfio-pci`, on an Intel X520 |
| 58-host-image | The release's VM image booted as a download is, and installed from |
| 59-ipoe-bfd | Liveness of an IPoE subscriber by BFD, run by the user plane |
| 60-acceptance | One ISP's day on an installed pair: every acceptance case, in order, on one configuration |
| 61-port-aggregation | A port carried by two links with LACP against the kernel's bond: a subscriber and the routing stack over aggregates, a link lost, min-links, an agent restart, a change of the hash |
| 62-hw-lag | LACP through real NICs: two Intel X520 ports on vfio-pci under Docker Compose as one port, against the kernel's bond on an X710; a carrier lost, a far end that stops speaking LACP, an agent restart |
| 63-lag-switchover | A resilience group whose members' ports are each two links with LACP: a switchover both ways within a second, a link lost on the active's port moving nothing, and a port below its min-links handing the group to the other member |
| 64-l2gw-lag | The layer 2 gateway with its access and handoff ports each two links with LACP: every line through the aggregates, each link alone carrying all of them on both sides, a switchover both ways |
| 65-k3s-lag | The charts on k3s with each port given two of the node's devices as members: an attachment per member, a bond per role in an unprivileged pod, LACP with the kernel's bond, a subscriber and the routing stack over the aggregates, a link lost |
| 66-load-mlx5 | What one box forwards: IPoE subscribers brought up by TRex and a mix of packet sizes both ways over two 100G ports, held steady, stepped up, searched for the highest rate without loss, across 30,000 subscribers and while subscribers come and go, each run a result file and a report |
| 67-load-steady | Each access protocol under load on real ports: a thousand subscribers of IPoE, PPPoE, IPv6 of each, and L2TP with the box as LAC and as LNS, brought up by BNG Blaster over two 100G links and held under a mix of packet sizes both ways for five minutes with no flow losing a packet |
| 68-l3vpn-pppoe | PPPoE subscribers in a VRF of a BGP/MPLS IP VPN, their routes from RADIUS advertised by the member holding the session, through switchovers and restarts of bgpd, zebra and VPP |
| 69-l3vpn-l2tp | An L2TP LNS whose tunnel endpoint is in a VRF, dialled by a LAC across a BGP/MPLS IP VPN: two calls by RADIUS, their routes as VPN routes from the member holding the group, held on a ten second echo tolerance through a switchover and kills of the agent, bgpd, zebra and VPP |
| 70-reconfiguration | A running box changed from the CLI one commit at a time (an address added and removed, an interface disabled, moved between VRFs, deleted and re-created, a VRF removed with an interface in it, commits that break a dependency), the kernel, VPP and the control plane read after each |
| 71-guide-ipoe | The IPoE guide followed as written: the configuration its page prints, committed with the commands it gives, and every claim of its "Check it works" read through the CLI |
| 72-guide-pppoe | The PPPoE guide followed as written: CHAP and PAP, the pools and counters its page names, the echoes, a wrong password |
| 73-guide-ipoe-pppoe | The IPoE and PPPoE guide followed as written: one subscriber of each protocol on its own circuit, the two workers, the static default routes |
| 74-guide-l2tp-lac | The L2TP LAC guide followed as written: a session tunnelled to its LNS, a second call on the tunnel, the tunnel secret, a silent LNS given up on and skipped, a tunnel cleared |
| 75-guide-l2tp-lns | The L2TP LNS guide followed as written: both LACs' tunnels, the tunnel secret, a subscriber addressed in both families inside the link, a source the tunnel group does not list |
| 76-guide-vrf-lite | The VRF-lite guide followed as written: a subscriber in the default table and one in a VRF, each pool on the core in its own table only |
| 77-guide-routing-policy | The routing policy guide followed as written: what the import policy accepts, tags and denies, what the export and redistribution policies let out |
| 78-guide-resilient-pair | The resilient pair guide followed as written: the group placed, the pools on the core with each member's preference, a switchover and back as the page types it with no session renegotiating |
| 79-radius-attribute-maps | The shipped Cisco and Juniper attribute maps imported with the CLI: a RADIUS server answering in Cisco-AVPairs only gives the mapped pool, DNS server and profile on both members, a mapped pool the configuration lacks is refused, a vrf-id with the VRF's pool and the named policers on both members and a vrf-id the pool is not in refused, the requests and records carry the mapped AVPairs, a CoA through the map matched by vrf-id and the address, and the values hold across a switchover both ways |
| 80-host-kvm | A VM made on a prepared host from the release's image with `osvbng vm create`, its ports two NICs' virtual functions, an IPoE and a PPPoE subscriber through it |
| 81-any-inner-vlan | One circuit for every C-VLAN of an S-VLAN: homes on C-VLANs nobody configured, IPoE and PPPoE, through a switchover and restarts |
| 82-card-spread | A card gives each kind of frame to every worker by itself |
| 83-vf-queues | A user plane on virtual functions receives on every queue a function has, whatever its workers |
| 84-outer-tag-types | Outer tags of the types used before 802.1ad, 0x9100 and 0x9200, beside 0x88a8 and 0x8100 |
| 85-session-churn | 400 limited and shaped PPPoE sessions ended under traffic on four workers, at random and all at once, and a download accounted once and to the octet |
| 86-release-update | The last published release, installed from its own image, updated to this one and rolled back, with IPoE, PPPoE and L2TP subscribers online, renewed and accounted throughout |

The guides' suites (71 to 78) each follow one page of
[Guides](../guides/index.md): the configuration is read out of the
page and committed with the commands the page gives, and each case is
a statement the page makes. Five of them also build the configuration
as an engineer at the CLI would (`tests/lib/engineer.py`, the walk in
`walk.txt` beside the suite): a command at a time, with a person's
detours chosen by a seed, ending at exactly the guide's configuration.
A failure prints its seed, and
`python3 tests/lib/engineer.py <cp container> <walk> --seed <n>` types
that run again on a standing lab.

Every suite runs on any Linux host with Docker, containerlab and
2 MiB hugepages, except the hardware suites. See
[Contributing](contributing.md) for how to run one.

## What is not tested

- Load. IPoE, PPPoE, a CGNAT mapping a subscriber, L2TP as a LAC and
  as an LNS, VXLAN access, DHCP relay and proxy, and DHCPv6 relayed or
  proxied from a PPPoE session are measured at 50,000 subscribers on
  one box, with local authentication and with RADIUS and accounting,
  and with no subscriber traffic
  ([Measured scale](../hardware/scale.md)). What a box forwards is
  measured for IPoE over IPv4 only
  ([Measured throughput](../hardware/throughput.md)); PPPoE, L2TP,
  IPv6 and CGNAT have no throughput figure. EVPN, the L2 gateway and
  CGNAT under traffic work in the lab suites, at a handful of
  subscribers, and have not been load tested.
- Soak. The longest run is two hours: 20,000 subscribers whose
  sessions are ended and restarted at random throughout
  ([Measured scale](../hardware/scale.md#held-under-churn)). No suite
  runs for days, so a leak slower than that and timer drift are not
  covered.
- Throughput. The suites check that traffic flows, not how much. The
  dataplane plugins are measured in CPU clocks a packet on the
  hardware hosts at each release; there is no line rate test of the
  whole box.
- A port on vfio-pci under Docker Compose (the Intel families). The
  same port type is proven under the Helm charts.
