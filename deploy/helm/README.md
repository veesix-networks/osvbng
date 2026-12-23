# Installing veesix ::networks osvbng with Helm

Two charts install osvbng (ADR 0050): `osvbng-cp`, the control plane with
its Redis and its configuration store, and `osvbng-up`, one user plane
per release. A one-node site is both on the same node; a central CP
and remote UP sites install them in different clusters. The reference
distribution is k3s; RKE2 is the hardened alternative. Nothing in the
charts is distribution-specific: the prerequisites below are.

tests/21-k3s-install runs this procedure on a k3s node in containerlab
and asserts what it promises.

## Node prerequisites

Every UP node needs, before the UP chart is installed:

1. **The static CPU manager**, so the UP pod's whole CPUs are its own.
   Some CPUs reserved for the system, at least one:

   ```
   # k3s: /etc/rancher/k3s/config.yaml (RKE2: /etc/rancher/rke2/config.yaml)
   kubelet-arg:
     - cpu-manager-policy=static
     - reserved-cpus=0-1
     - kube-reserved=cpu=1
   ```

   Changing the policy on a node that already ran pods needs
   `/var/lib/kubelet/cpu_manager_state` removed while the kubelet is
   stopped.

2. **Hugepages**, when the UP's values request them: the pages
   allocated on the node before the kubelet starts, of the size the
   values name (`vm.nr_hugepages` for 2 MiB, `hugepagesz=1G
   hugepages=N` on the kernel command line for 1 GiB). The kubelet
   reports them as `hugepages-2Mi` or `hugepages-1Gi` allocatable.

3. **The kernel's tun, vhost-net and MPLS**: `modprobe tun vhost_net
   mpls_router`, and all three in `/etc/modules-load.d/` so they load
   at boot. VPP's taps, the kernel mirror FRR routes over, open the
   first two devices; the third gives the mirror its label table, which
   the UP sizes in its own network namespace (the pod stays
   unprivileged: ADR 0057, amendment of 2026-11-15). A node without it
   runs IPoE and PPPoE as before, and the CP refuses an `mpls-enabled`
   interface on that UP by name.

4. **Multus**, to move the dataplane NICs into the UP pod. On k3s,
   copy `prerequisites/multus-k3s.yaml` to
   `/var/lib/rancher/k3s/server/manifests/`; k3s installs the
   rke2-multus chart with the plugins in k3s's CNI directory. On RKE2,
   set `cni: [multus, canal]` (or your CNI after multus) in
   `/etc/rancher/rke2/config.yaml`. Either way, then apply the
   NetworkAttachmentDefinition CRD, which rke2-multus does not install:

   ```
   kubectl apply -f prerequisites/nad-crd.yaml
   kubectl -n kube-system rollout status daemonset/multus
   ```

   Install the UP only after Multus is rolled out: a pod created before
   Multus is in the CNI chain gets no attachments, and the UP waits for
   ports that never arrive.

5. **The device plugin** that hands the UP its tun and vhost-net
   without privilege (ADR 0051):

   ```
   kubectl apply -f prerequisites/device-plugin.yaml
   kubectl get node <node> -o jsonpath='{.status.allocatable}'   # devic.es/tun, devic.es/vhost-net
   ```

6. **The node label** naming the logical UP the node carries:

   ```
   kubectl label node <node> osvbng.veesix.net/user-plane=<logical-up>
   ```

7. **DPDK ports**, only when a port in the UP's values has a `resource`
   (below); a Mellanox ConnectX port has its own section after it.

## DPDK ports

A port with a `device` is af_packet over a kernel interface Multus moves
into the pod. A port with a `resource` is DPDK over a physical function
(PF) or an SR-IOV virtual function (VF) on vfio-pci, which the SR-IOV
network device plugin hands the pod (ADR 0052). The node prepares the
device; the UP pod stays unprivileged and never binds a driver.
Supported: the Intel ixgbe, i40e and ice families and their VFs, and
virtio-net in a VM. A Mellanox ConnectX port is DPDK too and is
prepared differently ("Mellanox ConnectX ports", below). An 82599 VF
(ixgbe, net_ixgbe_vf) carries every circuit shape: QinQ, 802.1ad,
single tag and inner-any. An i40e or ice VF (iavf) carries core roles
and single-tag circuits only until its hardware is qualified: put an
access role whose circuits are QinQ, 802.1ad or inner-any on a PF
there. On ixgbe the VFs' extra MACs (one per resilience group on a
port) share one pool of the PF's, 128 less 16 less one per VF.

A port carried by several links (ADR 0111) lists them as `members`
in place of its own `device` and `resource`, in order, each bound as a
port is and all of one kind. The user plane aggregates them, with LACP
unless the CP's configuration says otherwise. A DPDK member is a
resource of its own that gives the pod one device, so the device
plugin's configuration names one resource per member
(`veesix.net/access0a`, `veesix.net/access0b`); a kernel member is its
own attachment, named `<role>-<n>` in the pod. tests/65-k3s-lag
installs the chart with kernel members.

1. **The IOMMU.** vfio isolates a device's DMA with the IOMMU, so it
   must be on: VT-d or AMD-Vi, and SR-IOV for VFs, enabled in the
   BIOS, and `intel_iommu=on iommu=pt` on the kernel command line for
   Intel (`iommu=pt` alone for AMD, whose IOMMU the kernel enables when
   the BIOS does). `ls /sys/kernel/iommu_groups`
   lists the groups once it is. vfio's no-IOMMU mode
   (`enable_unsafe_noiommu_mode`) gives a userspace driver unprotected
   DMA and taints the kernel: nothing here enables it, and the node
   unit refuses to run while it is on.

2. **IOMMU groups.** vfio hands out whole groups: every device in a
   function's group (`ls /sys/bus/pci/devices/<addr>/iommu_group/devices`)
   goes to vfio-pci with it, PCI bridges aside. A function that shares
   its group with a device the node uses (often the other port of a
   card without ACS) cannot be a DPDK port; the node unit refuses it
   and names the other device. VFs normally sit in their own groups.

3. **The node unit**, which creates the VFs, sets each VF trusted with
   spoof checking off and no port VLAN (the UP transmits from its
   groups' virtual MACs and the subscribers' tags), puts a VF's PF at
   its maximum MTU and all-multicast (on the 82599 a PF at 1500 caps
   its VFs below a two-tag 1500 byte port, and a VF's all-multicast,
   which IPv6 needs, works only while its PF is all-multicast), and
   binds the chosen functions to vfio-pci by `driver_override`, at
   every boot before the kubelet:

   ```
   install -m 0755 prerequisites/dpdk-ports.sh /usr/local/sbin/osvbng-dpdk-ports
   install -D -m 0644 prerequisites/dpdk-ports.conf /etc/osvbng/dpdk-ports.conf   # then edit it
   install -m 0644 prerequisites/dpdk-ports.service /etc/systemd/system/osvbng-dpdk-ports.service
   osvbng-dpdk-ports --dry-run /etc/osvbng/dpdk-ports.conf
   systemctl enable --now osvbng-dpdk-ports
   ```

   The config names every function, `vfs <pf-interface> <count>` for a
   PF's VFs (the PF stays on its kernel driver, admin up) and `pf
   <pci-address>` for a whole function. **The management NIC is never
   listed**: nothing selects devices by class or vendor, and the unit
   refuses a function whose kernel interface has an address or a
   route (the kernel's own `fe80::/64` aside). `--dry-run` reads the node and prints each write. Changing
   a VF count later goes through zero VFs, which the kernel refuses
   while a UP holds one: delete the UP pod first, then re-run the unit
   and restart the device plugin.

4. **The SR-IOV network device plugin**, one resource per role. Edit
   the ConfigMap in `prerequisites/sriov-device-plugin.yaml` to match
   `/etc/osvbng/dpdk-ports.conf` (VFs by `pfNames` with a range, a whole
   function by `pciAddresses`; every selector requires `vfio-pci`, so
   nothing on a kernel driver is advertised), then:

   ```
   kubectl apply -f prerequisites/sriov-device-plugin.yaml
   kubectl get node <node> -o jsonpath='{.status.allocatable}'   # veesix.net/access0, ...
   ```

   The plugin reads the devices when it starts: after the node unit
   changes them, `kubectl -n kube-system rollout restart
   daemonset/kube-sriov-device-plugin`.

5. **Hugepages are mandatory.** A DPDK port's buffers are DMA from
   hugepages; the chart's schema refuses a DPDK port without
   `hugepages.size` and `hugepages.amount`, and the UP refuses a launch
   whose pool, plus DPDK's 16 MiB per NUMA node rounded up to whole
   pages, does not fit them.

6. **NUMA.** On a node with one NUMA node there is nothing to do. On
   more, a port's DMA and polling cost a cross-node hop unless its
   CPUs and hugepages sit on its node
   (`cat /sys/bus/pci/devices/<addr>/numa_node`). The UP does not place
   itself; the kubelet's topology manager does, from the device
   plugin's NUMA hint, the CPU manager and the memory manager:

   ```
   kubelet-arg:
     - topology-manager-policy=single-numa-node
     - topology-manager-scope=pod
     - memory-manager-policy=Static
     - reserved-memory=0:memory=100Mi
   ```

   `reserved-memory` must sum to `kube-reserved` plus `system-reserved`
   plus the hard eviction threshold (100Mi by default) or the kubelet
   does not start; the line above fits the CPU-only reservation of
   prerequisite 1. Allocate the hugepages on the port's node
   (`/sys/devices/system/node/node<n>/hugepages/`). A pod the policy
   cannot fit on one node is refused with `TopologyAffinityError`
   rather than placed across nodes. As with the CPU manager, turning
   the memory manager on for a node that already ran pods needs
   `/var/lib/kubelet/memory_manager_state` removed while the kubelet
   is stopped.


## Mellanox ConnectX ports

A ConnectX port (mlx5) is a DPDK port that stays on its kernel driver:
DPDK's mlx5 driver works beside mlx5_core through the verbs device,
so nothing binds vfio-pci, the node unit's configuration does not
list the port, and the IOMMU steps above do not apply to it (ADR
0052, amendment of 2026-11-30). In the UP's values such a port
carries both keys:

```
ports:
  - role: access0
    resource: veesix.net/access0   # its address and verbs device
    device: ens2f0np0              # its kernel netdev, moved in beside it
```

1. **The kernel modules**: mlx5_core, mlx5_ib and ib_uverbs loaded at
   boot (`/etc/modules-load.d/`). On Ubuntu the last two are in
   `linux-modules-extra`, which a cloud image's kernel does not bring:
   install `linux-image-generic`. `ls /sys/class/infiniband` lists one
   device per port once they are loaded.

2. **The device plugin resource** names the port on mlx5_core with
   `isRdma`, so the pod gets the port's address and its
   `/dev/infiniband/uverbs` device and nothing else:

   ```
   {
     "resourcePrefix": "veesix.net",
     "resourceName": "access0",
     "selectors": [{"drivers": ["mlx5_core"], "pciAddresses": ["0000:5e:00.0"], "isRdma": true}]
   }
   ```

3. **The netdev.** The driver does not take a port whose kernel
   interface is outside the pod, so the chart gives a port with both
   keys a Multus host-device attachment, as an af_packet port has. The
   interface is in the pod under the role's name while the pod runs
   and back on the node under its own name when the pod is deleted.
   It stops receiving the port's unicast while the UP holds it;
   configure nothing on it.

4. **NET_RAW and SYS_RAWIO.** The chart adds these capabilities to
   the pod when a port carries both keys, and only then: the driver's
   probe fails without the first, and without the second the card
   spreads PPPoE and L2 line traffic over the workers by the sender's
   MAC address alone. The chart drops no capability, so under a runtime whose default
   set already holds NET_RAW (containerd's does) the pod has it
   either way; the line matters where the defaults are dropped.

5. **A virtual IOMMU narrower than 48 bits.** In a guest whose virtual
   IOMMU reports a 39 bit address width (`dmesg | grep 'DMAR: Host
   address width'`), VPP does not start with any DPDK port listed
   ("Cannot allocate memory" from the EAL). Give the guest a 48 bit
   virtual IOMMU, or, when no port there is on vfio-pci, turn the
   guest's IOMMU driver off (`intel_iommu=off`). Bare metal is not
   affected.

The ConnectX-5's qualification status and what it hashes are in
context design/qualified-hardware.md.

## Cluster prerequisites

- **Secrets encrypted at rest.** Every configuration generation is a
  Secret and carries the RADIUS shared secrets (ADR 0050 point 2). RKE2
  encrypts Secrets by default. k3s needs `secrets-encryption: true` in
  its config.yaml (or `--secrets-encryption`) on every server, set
  before the first install; `k3s secrets-encrypt status` shows it.
- **A namespace for each chart**, the CP's dedicated to it, because
  its Role can read every Secret in its namespace:

  ```
  kubectl create namespace osvbng-cp
  kubectl label namespace osvbng-cp pod-security.kubernetes.io/enforce=restricted
  kubectl create namespace osvbng-up
  kubectl label namespace osvbng-up pod-security.kubernetes.io/enforce=privileged
  ```

  The UP pod is not privileged: it adds four capabilities, six with a
  ConnectX port, and runs
  AppArmor unconfined, which only the Privileged standard admits.
- **A default StorageClass** for the CP's journal claim (k3s ships
  local-path), or `journal.storageClass` set.

## Install

The CP, seeded with an initial configuration tree (JSON_IETF, as a
gNMI Set at the root would carry it). The seed is generation 1 on an
empty store and ignored after; gNMI is the one writer from then on.

```
helm install osvbng-cp oci://<registry>/charts/osvbng-cp --version <v> -n osvbng-cp \
  --set image.registry=<registry> \
  --set-file config.seed=config.json
```

The UP, with its ports by role name and, for each, the node's kernel
device (af_packet) or its device plugin resource (DPDK):

```
# up-1.yaml
logicalUp: up-1
cp:
  sci: osvbng-cp.osvbng-cp.svc:9500
  cpri: osvbng-cp.osvbng-cp.svc:9501
image:
  registry: <registry>
cpus: 3
memory: 2Gi
hugepages:
  size: 2Mi
  amount: 256Mi
ports:
  - role: access0
    resource: veesix.net/access0
  - role: core0
    device: ens1f1
```

```
helm install up-1 oci://<registry>/charts/osvbng-up --version <v> -n osvbng-up -f up-1.yaml
```

A port forwards only once the CP's configuration names it under
`user-planes/user-plane[name=up-1]/ports/port`, with its `mtu` (1500
when unset); a bound port the CP does not name stays down, and a port
the CP names that the node binds no device to is refused by name.
The UP sizes the device to the port's MTU and refuses the port when the
device cannot carry it.

`values.yaml` in each chart documents every key and
`values.schema.json` refuses what the charts cannot run: a fractional
CPU count, half a hugepage request, a UP without ports, a DPDK port
without hugepages, a port with both a device and a resource, and a
role or a resource listed twice. Adding, removing or rebinding a DPDK
port is a values change and a pod deletion, the dataplane restart of
"Upgrading a UP" below.

## Operating

- **A standalone CGNAT user plane.** The same osvbng-up chart deploys a
  user plane that translates and carries no subscriber sessions (ADR
  0062 point 13): set `user-planes/user-plane/dataplane/config/profile`
  to `CGNAT` in the CP's configuration and the dataplane starts with
  bng_punt, bng_srg, bng_qos and cgnat and neither session plugin (a
  change of profile is a dataplane restart like the other launch
  settings). Its inside side is a routed interface of a network
  instance, its subscribers are `nat/static-mappings`, its resilience
  group advertises the attractor into the inside instance through
  `advertised-prefixes` and the pool's outside prefixes to the core;
  an access circuit on one of its ports is refused at commit.
  tests/42-cgnat-standalone is the reference deployment.
- **gNMI.** By default the CP listens on its pod's loopback in
  plaintext: `kubectl -n osvbng-cp exec osvbng-cp-0 -- osvbng show
  subscribers`. To reach it from outside the pod, create a
  `kubernetes.io/tls` Secret and a Secret whose key `users` holds the
  credentials file (`user:password` or `token:<value>:<principal>` per
  line), and set `gnmi.tlsSecretName` and `gnmi.usersSecretName`; the
  listener moves to the pod address with TLS behind the
  `osvbng-cp-gnmi` Service. To require a client certificate as well
  (gNMI 3.1's mutual authentication), put the CA bundle in a Secret
  under the key `ca.crt` and set `gnmi.clientCASecretName`; a client
  that presents one may then authorize with its username alone
  (`osvbng -ca ... -cert ... -key ... -user <name>`).
- **NETCONF.** The CP serves NETCONF over SSH (RFC 6241, RFC 6242) on
  port 830 behind the `osvbng-cp-netconf` Service once
  `netconf.hostKeySecretName` names a Secret whose key `host_key` is
  a PEM private key: generate it once with `ssh-keygen -t ed25519 -f
  host_key -N ''` and keep it, since a new key on every install breaks
  every client's known_hosts and teaches operators to stop checking
  it. The CP never generates one. Users are the gNMI credentials
  file's `user:password` lines (`gnmi.usersSecretName`; tokens do not
  apply to SSH), or public keys: set `netconf.authorizedKeysSecretName`
  to a Secret with one OpenSSH `authorized_keys` file per user, the
  key being the username. The host key with neither is refused at
  install. Without `gnmi.tlsSecretName` the users serve NETCONF alone
  and the loopback gNMI listener stays unauthenticated, so `kubectl
  exec <pod> -- osvbng` works as before. What an EMS integrator must
  know (RFC 6241 8.3.1's "specific information"):
  - The candidate is private to the session: `<candidate/>` is a copy
    of running made by the first operation that names it, and no other
    session sees or edits it. There is no shared candidate to lock
    against; a `<lock>` on the candidate is accepted and discards the
    candidate's changes when released (8.3.5.2).
  - A commit of a candidate opened before another commit landed is
    refused with error-app-tag `candidate-stale` and the candidate is
    kept: get-config it, `<discard-changes/>`, edit again.
  - A `<lock>` on running blocks every other writer, gNMI, the CLI and
    other NETCONF sessions included, until unlock or the session's
    end; a lock a dead client held is broken by `<kill-session>`.
  - `<edit-config>` and `<copy-config>` on running are one transaction
    per RPC (`:writable-running`), one generation each, refused whole
    on any error.
  - Every change that drops sessions needs its acknowledgement, as on
    gNMI: the hello advertises
    `urn:v6n:osvbng:netconf:capability:commit-options:1.0` and the
    `osvbng-netconf` module adds `acknowledge-impact` (a leaf-list of
    `entity-disruptive` and `dataplane-restart`) and `message` to
    `<commit>` and to `<edit-config>`; a disruptive commit without
    them fails with error-app-tag `impact-unacknowledged` naming what
    would drop. Nothing is acknowledged by default.
  - `<get>` returns running with the operational state; `<get-config>`
    returns the stored tree, which is `with-defaults` explicit mode;
    `report-all` adds the schema defaults. Subtree filters only
    (`:xpath` is not advertised). `<get-schema>` returns every module
    the CP runs; `/netconf-state` and `/yang-library` describe the
    sessions, the locks and the modules.
  - Notifications: the hello advertises `:notification` and
    `:interleave`. `<create-subscription>` (RFC 5277) on the NETCONF
    stream, the only stream (`/streams` lists it), delivers RFC 6470's
    `netconf-config-change` (every commit, whichever frontend made it:
    a NETCONF session by username and session-id, gNMI and the CLI by
    username with session-id 0, the datastore's own revert as
    `server`; `changed-by/frontend` from `osvbng-netconf` names the
    frontend; one `edit` per changed node), `netconf-session-start`,
    `netconf-session-end` and `netconf-confirmed-commit`; replay
    (`startTime`) is not supported. `establish-subscription` (RFC
    8639, RFC 8640) takes the same stream with a subtree filter, or a
    datastore (RFC 8641 YANG-push): `ds:operational` or `ds:running`,
    a subtree filter, `periodic` (period in centiseconds, one second
    or more, and an anchor-time) for a `push-update` at every tick, or
    `on-change` (dampening-period, sync-on-start, excluded-change) for
    a `push-update` first and a `push-change-update` YANG patch per
    change; `modify-subscription`, `delete-subscription`,
    `kill-subscription` and `resync-subscription` as the RFCs say,
    `/subscriptions` lists what is live. One session carries either
    RFC 5277 or RFC 8639 subscriptions, never both (RFC 8640 3); a
    subscription ends with its session; counters leaves (under any
    `counters` container) are sampled, never pushed on change.
  - A CP restart or failover ends every session: locks, candidates and
    subscriptions are gone and an unconfirmed confirmed commit is
    reverted (8.4.1); the EMS reconnects, gets a new session-id and
    subscribes again.
- **Upgrading a UP.** The DaemonSet updates OnDelete: `helm upgrade`
  changes the template and the running UP keeps forwarding on the old
  one. Switch the member's groups away, delete the pod, and switch them
  back (ADR 0049); `kubectl -n osvbng-up get ds` shows how many pods run
  the current template. A forgotten pod runs the old image.
- **Restarts.** An agent crash is respawned inside the container and
  VPP keeps forwarding. The restart-dataplane action restarts VPP
  inside the running pod. A deleted or OOM-killed pod restarts VPP; its
  replacement forwards from the mirror under
  `/var/lib/osvbng-up/<logical-up>` on the node, with or without the CP.
- **The CP.** A replaced CP pod replays its journal from its claim and
  its configuration from the Secrets `osvbng-cp-gen-<n>`. The CP is a
  candidate for the Lease `<release>-<shard>` in its namespace (ADR
  0055): the replica that holds it leads and listens, the others
  follow and serve nothing but their metrics, so readiness on the SCi
  port names the leader to the Services. `kubectl -n osvbng-cp exec
  osvbng-cp-0 -- osvbng show replica` prints the role, the holder and the
  term; `kubectl -n osvbng-cp get lease` shows the holder from outside.
  A leader that cannot renew the Lease within `-lease-renew-deadline`
  (10 s) ends its associations and exits; the kubelet restarts it as
  a follower. The leader ships its journal to every follower over the
  ship port on the headless Service (`service.shipPort`, 9503), so a
  follower that takes over restores from the leader's journal: the
  same state epoch, no Accounting-On, the sessions as they were. The
  replica's name in the Lease is the pod under the headless Service
  (`osvbng-cp-0.osvbng-cp-replicas`), the name a follower dials; `show
  replica` on the leader lists each follower's acknowledged
  generation and lag, and `osvbng_cp_ship_lag_generations` is the same
  per follower on the metrics port.
- **Dynamic authorization.** `das.enabled` exposes UDP `das.port`
  (3799) on the SCi Service, which readiness narrows to the leader,
  and on a Service that is not ClusterIP sets externalTrafficPolicy
  Local so the client's source address, which selects its secret,
  reaches the pod. The tree's `dynamic-authorization` enables the
  listener with no `listen-address` (ADR 0056): the leader binds every
  address of its pod and replies from the one the Service delivered
  to, so the configuration the replicas share names no replica.

## Publishing the charts

The charts are OCI artifacts (ADR 0008):

```
helm registry login <registry>
make helm-push registry=oci://<registry>/charts
```

An air-gapped site mirrors the images and the charts into its own
registry and sets `image.registry` (and `redis.image.registry`); no
chart changes.
