# Kubernetes

Two Helm charts install osvbng on Kubernetes: `osvbng-cp`, the control
plane with its Redis and its configuration store, and `osvbng-up`, one
user plane per release. A one-node site installs both on the same
node; a central CP with UPs at other sites installs them in different
clusters. Kubernetes is one way to package osvbng, not a requirement:
[One box](one-box.md) runs the same images without it.

The charts target the conformant Kubernetes APIs only. The reference
distribution is k3s; RKE2 is the hardened alternative (CIS, FIPS). What
differs between them is the node preparation below, never the charts.
The source of this page is
[deploy/helm/README.md](https://github.com/veesix-networks/osvbng/blob/main/deploy/helm/README.md),
which has every detail.

## What is proven

[tests/21-k3s-install](https://github.com/veesix-networks/osvbng/tree/main/tests/21-k3s-install)
runs this procedure on a k3s node in containerlab. It proves that the
two charts install as separate releases, that the CP and its Redis
run under the Restricted pod security standard, that the UP pod holds
four capabilities and its devices without privilege, that the seed
commits generation 1 as a Secret, that one CP replica leads by the
Lease and a second follows and is not an endpoint, that the UP pod is
Guaranteed on an exclusive cpuset with its buffers on hugepages, that
a subscriber comes online and forwards, that an agent kill keeps VPP
and the traffic, that the restart-dataplane action restarts VPP in the
pod, that a `helm upgrade` leaves the UP pod running until it is
deleted, that a replaced UP pod forwards from its mirror without the
CP, and that a replaced CP pod replays its journal over the stored
configuration.

## The charts and images

The charts are OCI artifacts on ghcr.io, at the release's version:

```
oci://ghcr.io/veesix-networks/charts/osvbng-cp
oci://ghcr.io/veesix-networks/charts/osvbng-up
```

By default they pull `docker.io/veesixnetworks/osvbng-cp` and
`osvbng-up` at the chart's version. An air-gapped site mirrors the
images and the charts into its own registry and sets `image.registry`
(and `redis.image.registry` on the CP chart); no chart changes.

## Node prerequisites

Every UP node needs, before the UP chart is installed:

0. **The host [prepared](host.md)** for the CPUs the UP pod will be
   given: `osvbng host prepare --cpus 2-7`, then a reboot. The static
   CPU manager below keeps other pods off those CPUs; this keeps the
   kernel's own work off them. The CPUs prepared are every CPU that is
   not in `reserved-cpus`.

1. **The static CPU manager**, so the UP pod's whole CPUs are its own,
   with at least one CPU reserved for the system:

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

2. **Hugepages**, when the UP's values request them, allocated before
   the kubelet starts: `vm.nr_hugepages` for 2 MiB pages,
   `hugepagesz=1G hugepages=N` on the kernel command line for 1 GiB.
   The kubelet reports them as `hugepages-2Mi` or `hugepages-1Gi`.

3. **tun, vhost-net and MPLS**: `modprobe tun vhost_net mpls_router`,
   and all three in `/etc/modules-load.d/`. Without `mpls_router` IPoE
   and PPPoE run as before and the CP refuses an `mpls-enabled`
   interface on that UP by name.

4. **Multus**, which moves the dataplane NICs into the UP pod. On k3s,
   copy `prerequisites/multus-k3s.yaml` to
   `/var/lib/rancher/k3s/server/manifests/`. On RKE2, set `cni:
   [multus, canal]` (or your CNI after multus) in
   `/etc/rancher/rke2/config.yaml`. Then, on either:

    ```
    kubectl apply -f prerequisites/nad-crd.yaml
    kubectl -n kube-system rollout status daemonset/multus
    ```

    Install the UP only after Multus has rolled out: a pod created
    before Multus is in the CNI chain gets no attachments and waits
    for ports that never arrive.

5. **The device plugin** that hands the UP its tun and vhost-net
   without privilege:

    ```
    kubectl apply -f prerequisites/device-plugin.yaml
    ```

6. **The node label** naming the user plane the node carries:

    ```
    kubectl label node <node> osvbng.veesix.net/user-plane=<logical-up>
    ```

7. **DPDK ports**, only when a port in the UP's values has a
   `resource` (below).

## Ports

Each port in the UP's values is named by its role and bound to the
node's hardware there and nowhere else:

| Keys | Kind | Prepared by |
| --- | --- | --- |
| `device` | af_packet over a kernel interface, moved into the pod by Multus | Nothing beyond Multus |
| `resource` | DPDK over a physical function or an SR-IOV VF on vfio-pci | The node unit and the SR-IOV network device plugin |
| `resource` and `device` | DPDK over a Mellanox ConnectX port, which stays on mlx5_core | The kernel modules and an `isRdma` device plugin resource |

A port carried by several links lists them as `members` in place of
its own keys, in order, each bound as a port is and all of one kind:

```yaml
ports:
  - role: access0
    members:
      - resource: veesix.net/access0a
      - resource: veesix.net/access0b
  - role: core0
    members:
      - device: ens1f0
      - device: ens1f1
```

The user plane aggregates a role's members into one port, with LACP
unless the configuration says otherwise
([Aggregation](../config/user-planes.md#aggregation)). Each DPDK
member is a device plugin resource of its own that gives the pod one
device; each kernel member is its own Multus attachment, named
`<role>-<n>` in the pod, so a role with kernel members is at most 13
characters.

vfio-pci supports the Intel ixgbe, i40e and ice families and their
VFs, and virtio-net in a VM. An 82599 VF carries every circuit shape;
an i40e or ice VF carries core roles and single-tagged circuits only
until its hardware is qualified, so put an access role with QinQ,
802.1ad or inner-any circuits on a PF there.

How many queues and what speed a VF has is in
[Virtual functions](../hardware/virtual-functions.md): make fewer than 32
on an X520 port.

For vfio-pci the node needs the IOMMU on (`intel_iommu=on iommu=pt`
for Intel), each function in an IOMMU group of its own, and the node
unit in `prerequisites/`, which creates the VFs, sets them trusted with
spoof checking off, and binds only the functions its configuration
names to vfio-pci at every boot. The management NIC is never listed,
and the unit refuses a function whose kernel interface has an address.
Then the SR-IOV network device plugin advertises one resource per
role. Hugepages are mandatory for any DPDK port. On a node with more
than one NUMA node, the kubelet's topology manager places the pod with
its port. The steps, the configuration file and the NUMA settings are
in the chart README's "DPDK ports" and "Mellanox ConnectX ports".

## Cluster prerequisites

- **Secrets encrypted at rest.** Every configuration generation is a
  Secret and carries the RADIUS shared secrets. RKE2 encrypts Secrets
  by default. k3s needs `secrets-encryption: true` in its config (or
  `--secrets-encryption`) on every server, set before the first
  install; `k3s secrets-encrypt status` shows it.
- **A namespace for each chart**, the CP's its own, because its Role
  reads every Secret in its namespace:

    ```
    kubectl create namespace osvbng-cp
    kubectl label namespace osvbng-cp pod-security.kubernetes.io/enforce=restricted
    kubectl create namespace osvbng-up
    kubectl label namespace osvbng-up pod-security.kubernetes.io/enforce=privileged
    ```

    The UP pod is not privileged: it adds four capabilities, six with
    a ConnectX port, and runs
    AppArmor unconfined, which only the Privileged standard admits.

- **A default StorageClass** for the CP's journal claim (k3s ships
  local-path), or `journal.storageClass` set.

## Install the CP

The CP is seeded with its first configuration, a JSON tree as a gNMI
Set at the root would carry it. The seed is committed as generation 1
on an empty store and ignored after that; from then on the CLI, gNMI
and NETCONF are how the configuration changes.

```
helm install osvbng-cp oci://ghcr.io/veesix-networks/charts/osvbng-cp \
  --version <version> -n osvbng-cp \
  --set-file config.seed=config.json
```

The main values:

| Value | Default | What it sets |
| --- | --- | --- |
| `replicas` | `1` | CP replicas. One leads by the Lease `<release>-<shard>`, the others follow; see [CP failover](../resilience/cp-failover.md) |
| `config.seed` | empty | The first configuration, committed as generation 1 on an empty store |
| `config.retain` | `50` | Configuration generations kept, each a Secret `osvbng-cp-gen-<n>` |
| `journal.size` | `1Gi` | The journal's claim |
| `upFaultWindow` | `15m` | How long a UP may be silent before its non-resilient sessions are dropped; `0` disables |
| `gnmi.tlsSecretName`, `gnmi.usersSecretName` | empty | With both, gNMI listens on the pod address with TLS behind the `osvbng-cp-gnmi` Service; see [gNMI](../manage/gnmi.md) |
| `netconf.hostKeySecretName` | empty | Turns NETCONF on; see [NETCONF](../manage/netconf.md) |
| `das.enabled` | `false` | Exposes the RADIUS dynamic authorization port (UDP 3799) on the SCi Service |

`values.yaml` in each chart documents every key, and
`values.schema.json` refuses what the charts cannot run.

## Install a UP

One release per user plane, its ports by role name:

```
# up-1.yaml
logicalUp: up-1
cp:
  sci: osvbng-cp.osvbng-cp.svc:9500
  cpri: osvbng-cp.osvbng-cp.svc:9501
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
helm install up-1 oci://ghcr.io/veesix-networks/charts/osvbng-up \
  --version <version> -n osvbng-up -f up-1.yaml
```

The pod runs on the node labelled for `up-1`, as a DaemonSet. `cpus`
are whole CPUs, requested equal to the limit with the memory, so the
pod is Guaranteed and gets an exclusive cpuset: VPP's main thread and
FRR on the first, the workers the CP's configuration asks for on the
next, the agent on what is left (with none left it shares the first). The UP keeps its mirror on the node under
`/var/lib/osvbng-up/<logical-up>`, so it survives the pod and dies
with the node.

`sharedMemory` (512Mi) is a memory-backed volume at `/dev/shm`, where
VPP's threads and the agent pass control frames: 33 MB, and 8.1 MB more
a worker. VPP takes all of it when it starts and it counts against
`memory`. The agent refuses a launch it does not fit, naming the size.

A port forwards only once the CP's configuration names it under
`user-planes/user-plane[name=up-1]/ports/port`, with its `mtu` (1500
when unset). A bound port the CP does not name stays down, and a port
the CP names that the node binds no device to is refused by name.
Adding, removing or rebinding a DPDK port is a values change and a pod
deletion.

## Operating

- **The CLI** is in the CP image and reaches the CP on its pod's
  loopback:

    ```
    kubectl -n osvbng-cp exec osvbng-cp-0 -- osvbng show subscribers
    ```

    With more than one replica, run it in the pod that leads (`osvbng
    show replica`, or `kubectl -n osvbng-cp get lease`).

- **Restarts.** An agent crash is respawned inside the container and
  VPP keeps forwarding. A deleted or OOM-killed UP pod restarts VPP;
  its replacement forwards from the mirror, with or without the CP. A
  replaced CP pod replays its journal from its claim and its
  configuration from the Secrets.
- **The restart-dataplane action** restarts VPP inside the running
  pod, so it starts with new launch settings; see
  [Configuration](../manage/configuration.md).
- **Upgrades** are in [Upgrades](upgrades.md): the UP DaemonSet updates
  only when its pod is deleted.
- **A standalone CGNAT user plane** is the same chart with the user
  plane's `dataplane/config/profile` set to `CGNAT` in the CP's
  configuration; see [CGNAT](../config/cgnat.md) and
  [Standalone CGNAT](../guides/cgnat-standalone.md).

## Limitations

- The SCi and the CPRi carry no TLS; a UP in another cluster reaches
  the CP's Service over a network you trust.
- An i40e or ice VF carries core roles and single-tagged circuits only
  (above).
- In a VM whose virtual IOMMU reports a 39 bit address width, VPP does
  not start with a DPDK port listed; give the guest a 48 bit virtual
  IOMMU. Bare metal is not affected.
