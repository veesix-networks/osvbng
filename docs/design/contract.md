# The CP and UP contract

The control plane and a user plane share nothing but two gRPC
services, defined in
[api/proto/osvbng](https://github.com/veesix-networks/osvbng/tree/main/api/proto/osvbng):
the SCi (`up/v1`) carries state, the CPRi (`cpri/v1`) carries control
packets. They are the same on loopback and across a WAN. The living
design is
[up-contract.md](https://github.com/veesix-networks/osvbng/blob/main/context/design/up-contract.md),
with the wire details in
[ADR 0010](https://github.com/veesix-networks/osvbng/blob/main/context/decisions/0010-sci-cpri-wire-details.md).

## The SCi: desired state

`StateControlService.Associate` is one bidirectional stream per UP.
The CP asserts entities and the UP reconciles them; there are no verbs
to call in order.

- **Association.** The UP opens with `Hello`: its node id, the user
  plane name it serves, its capabilities, the generation it last
  applied, and its epochs. The CP answers `Welcome`, saying whether a
  full sync follows and the heartbeat interval.
- **Apply.** The CP sends `Apply` batches in generation order, each a
  set of entity upserts and deletions. The UP reports an
  `EntityStatus` per entity (applied, waiting on a dependency,
  rejected, error) and retries dependencies itself, so the CP never
  orders its applies around references.
- **Full sync.** For a new or returning UP the CP sends `SyncBegin`,
  every entity, `SyncEnd`; the UP removes whatever was not asserted
  again. A UP restart, a member joining a group and an audit repair
  are this one mechanism.
- **Audit.** The CP asks for per-type digests over the entities the UP
  holds and resyncs what differs, every `-audit-interval` (5 minutes
  by default).
- **Reports.** The UP sends `StatusReport` (its dataplane life, its
  ports' links, each resilience group's state and condition),
  `SessionStatsReport`, `SessionEvent` (a keepalive timeout, for
  example) and `Heartbeat`. The CP declares the association down after
  three missed one-second heartbeats by default.
- **Actions.** The only imperative messages: a resilience group's
  announcement and the operator's dataplane restart.

The entities are the state of a UP, among them `DataplanePort`,
`Vrf`, `CoreInterface`, `AttachmentCircuit`, `PuntPolicer`,
`IpoeSession`, `PppoeSession`, `Srg` (a resilience group with this
member's requested state), the routing entities FRR renders from
(`RoutingInstance`, BGP, OSPF, LDP, policies, static routes), the QoS
and NAT entities, `VxlanTerminator` and `DataplaneLaunch` (the launch
settings). An entity can be placed on one UP only, or on every UP of
the shard; a resilience group is one id placed on each member with
that member's state
([ADR 0029](https://github.com/veesix-networks/osvbng/blob/main/context/decisions/0029-per-up-placement-on-the-sci.md)).

## The CPRi: control packets

`ControlPacketRedirectService.Stream` is a separate stream, so a punt
storm never delays state programming. Up go the frames the UP punts
(DHCPv4, DHCPv6, PPPoE discovery and PPP control, L2TP control), each
with its arrival: the circuit it matched, or the raw port, VLANs, VXLAN
VNI or L2TP tunnel it came in on. Down go the replies the CP builds,
which the UP sends out with the right source MAC: the group's virtual
MAC on a grouped circuit, the port's own otherwise. Which protocols
are punted from which circuit is desired state on the SCi; the CPRi
only moves frames.

## Rules the contract keeps

- **No node-local identity on the wire.** Nothing that names a port,
  circuit or session is an interface index, a VPP name or a PCI
  address. Ports are role names; each UP maps them to its own devices
  and drops what it cannot resolve. A session therefore means the same
  thing on every member of its group.
- **No AAA on the UP.** The UP sees the resolved result (addresses,
  service, QoS), never RADIUS attributes.
- **Dataplane-neutral words.** A field states intent, not a VPP
  mechanism, so a UP on another dataplane could implement it.
- **Capability gating.** The UP advertises at `Hello` what it can do:
  access technologies, transports, NAT modes, limits such as
  `max_sessions`, and features such as LCP echo offload, ND offload,
  the QoS policer and hierarchy, MPLS, the dataplane restart, VXLAN
  EVPN and the L2TP options. The CP refuses, by name, what a UP cannot
  place: a PPPoE admission on a group whose member lacks PPPoE, an
  `mpls-enabled` interface on a UP without MPLS. A member that is
  absent is skipped rather than refusing the group's admissions.
- **Generations, not clocks.** Ordering and resume ride a per-shard
  generation, and the audit compares digests at a generation.
- **Epochs.** The CP's state epoch tells a UP whether the CP lost its
  state (TR-459 R-173: the UP then deletes its sessions and syncs); the
  UP's state epoch tells the CP whether the UP lost its own (R-174: the
  CP ends that UP's sessions that are in no group of two or more and
  moves the groups it was active for)
  ([ADR 0026](https://github.com/veesix-networks/osvbng/blob/main/context/decisions/0026-sci-restart-semantics-follow-tr459.md),
  [ADR 0046](https://github.com/veesix-networks/osvbng/blob/main/context/decisions/0046-restart-survival-r174-by-group-promotion-on-member-loss.md)).
- **Compatible changes only.** Adding an entity type or a field is
  compatible; changing one is not, and the build checks the protos for
  breaking changes against main.

## Security

The SCi and the CPRi carry no TLS in this release. The deploy files
keep them on loopback, or on a network only the boxes are on.
