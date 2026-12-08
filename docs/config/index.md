# Configuration reference

osvbng's configuration is a set of YANG modules compiled into the
control plane. This page lists the modules, the top-level trees they
build, and which page documents each part. The pages that follow are
written from the modules themselves: every setting, default and range
is the YANG's, and every refusal is one the commit enforces.

## Reading the modules

The control plane image ships `yangtree` as `/usr/bin/yangtree`. With
no flags it prints every module built into `osvbng-cp` as an RFC 8340
tree; `-model` picks modules by name:

```bash
yangtree
yangtree -model osvbng-access,osvbng-ipoe
```

No `.yang` file is needed on disk: the modules are the ones the
running control plane loads. In the trees, `rw` is configuration, `ro`
is state, `?` an optional leaf, `*` a list or leaf-list, and `---x` an
action. The trees on these pages are excerpts, trimmed of `ro` state
and of leafref target paths, which are written `leafref` with the
target named in the page's settings table.

## The modules

`yangtree` with no flags prints these modules:

| Module | What it holds | Page |
| --- | --- | --- |
| osvbng-system | `/system`: the instance name, convergence, the replica | [System](system.md) |
| osvbng-user-planes | `/user-planes`: the user planes, their launch settings, ports and punt rates | [User planes](user-planes.md) |
| osvbng-network-instances | `/network-instances`: the default instance, VRFs, loopbacks and uplinks | [Network instances](network-instances.md) |
| osvbng-routing | BGP, OSPF, OSPFv3, LDP and static routes, under each network instance | [Routing](routing.md) |
| osvbng-routing-policy | `/routing-policy`: prefix sets and policy definitions | [Routing policy](routing-policy.md) |
| osvbng-access | `/access`: circuits, VXLAN terminators, resilience groups | [Circuits](circuits.md), [VXLAN and EVPN](vxlan-evpn.md), [Resilience groups](../resilience/groups.md) |
| osvbng-subscriber-management | `/subscriber-management`: subscriber and service profiles, the subscribers state list | [Subscriber and service profiles](subscriber-profiles.md) |
| osvbng-ipam | IPv4, IPv6 and prefix delegation pools | [Address pools](address-pools.md) |
| osvbng-ipoe | IPoE profiles: DHCPv4, DHCPv6, relay, proxy, RA | [IPoE and DHCP](ipoe.md) |
| osvbng-pppoe | PPPoE profiles | [PPPoE and PPP](pppoe.md) |
| osvbng-ppp | The PPP settings PPPoE and L2TP share; no data nodes of its own | [PPPoE and PPP](pppoe.md) |
| osvbng-aaa | AAA policies and local users | [AAA](aaa.md) |
| osvbng-radius | RADIUS server groups, CoA and Disconnect | [AAA](aaa.md) |
| osvbng-http-aaa | HTTP authentication and accounting endpoints | [AAA](aaa.md) |
| osvbng-l2tp | L2TP LAC and LNS | [L2TP](l2tp.md) |
| osvbng-l2gw | The L2 wholesale gateway | [L2 wholesale gateway](l2gw.md) |
| osvbng-nat | `/nat`: CGNAT pools and static mappings | [CGNAT](cgnat.md) |
| osvbng-qos | `/qos`: policers, schedulers, port and S-VLAN aggregates | [QoS](qos.md) |
| osvbng-netconf | Who made a change, in NETCONF's change notification | [NETCONF](../manage/netconf.md) |
| osvbng-types | Shared types: names, addresses, VLAN ids, timestamps | - |
| osvbng-extensions | The `validate`, `help`, `sensitive` and `version` statements | - |

The rest of the list is the IETF modules NETCONF serves (`ietf-*`,
`nc-notifications`, `notifications`); see [NETCONF](../manage/netconf.md).

## The top-level trees

Eight trees sit at the root. Every other module augments one of them
and adds no root of its own.

| Tree | Module | Documented on |
| --- | --- | --- |
| `/system` | osvbng-system | [System](system.md) |
| `/user-planes` | osvbng-user-planes | [User planes](user-planes.md), port QoS on [QoS](qos.md) |
| `/network-instances` | osvbng-network-instances | [Network instances](network-instances.md), protocols on [Routing](routing.md) |
| `/access` | osvbng-access | [Circuits](circuits.md), [VXLAN and EVPN](vxlan-evpn.md), [Resilience groups](../resilience/groups.md) |
| `/subscriber-management` | osvbng-subscriber-management | [Subscriber and service profiles](subscriber-profiles.md) and the protocol, pool and AAA pages |
| `/nat` | osvbng-nat | [CGNAT](cgnat.md) |
| `/qos` | osvbng-qos | [QoS](qos.md) |
| `/routing-policy` | osvbng-routing-policy | [Routing policy](routing-policy.md) |

## How augments fit together

A protocol module does not have a tree of its own. It adds its
profiles under `/subscriber-management` and its binding leaf under
each circuit. osvbng-pppoe, for example, adds:

- `/subscriber-management/pppoe/profiles`, the PPPoE profiles;
- `pppoe-profile` under `/access/circuits/circuit/config`, which binds
  a circuit to one of them;
- a `pppoe` container under each entry of
  `/subscriber-management/subscribers/subscriber/state`, the PPPoE
  facts of a session.

osvbng-ipoe, osvbng-l2tp and osvbng-l2gw follow the same shape. The
address pools (osvbng-ipam) and the AAA policies (osvbng-aaa) add
their lists under `/subscriber-management` and their selection leaves
under each subscriber profile. QoS and CGNAT add a container to each
service profile. Paths are written without module prefixes, as the
`osvbng` CLI takes them:

```bash
osvbng show /access/circuits/circuit
osvbng show /subscriber-management/pppoe/profiles
```

## Validation

A commit is checked as a whole before anything is applied. Beyond
types, ranges and leafrefs, a node may carry `osvbng:validate`, which
names a check in the control plane that sees the whole candidate: a
pool range that holds an interface address, a circuit whose profile
serves a family it does not punt, a PPPoE payload larger than the
port. A failed check refuses the commit with the check's name and the
reason. The osvbng modules use no `must` or `when` statements; every
rule across nodes is one of these checks. Each page lists them under
"What is refused".

Leaves marked `osvbng:sensitive` (passwords, shared secrets) are never
written to a log, an event or an audit line. A principal that may
write the configuration reads them as stored; one that may not does
not read them.

How a commit is staged, diffed, classified by impact and rolled back is
on [Configuration model](../manage/configuration.md).
