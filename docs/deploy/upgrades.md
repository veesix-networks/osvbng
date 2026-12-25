# Upgrades

How to move a running install to a new release, and what each restart
it takes costs the subscribers. A release is two images and two
charts, upgraded by changing a tag as below. A host installed from
the Debian packages is updated in place by `osvbng update`, which has
its own page: [Packages on Debian 13](packages.md).

## What a release publishes

| Artifact | Where |
| --- | --- |
| The control plane image | `veesixnetworks/osvbng-cp` on Docker Hub, `ghcr.io/veesix-networks/osvbng-cp` |
| The user plane image (the agent, VPP, FRR) | `veesixnetworks/osvbng-up` on Docker Hub, `ghcr.io/veesix-networks/osvbng-up` |
| The Helm charts | `oci://ghcr.io/veesix-networks/charts/osvbng-cp` and `osvbng-up` |
| The `osvbng` CLI binary | The GitHub release |

Each image is tagged with its version (`1.0.0`); a stable release is
also tagged with its minor version (`1.0`) and `latest`. Pin the full
version. The CP and the UP are released together: run both at the
same release, as `env.example` and the charts' default tags do. The
`veesixnetworks/osvbng` image is v0's, not this code base.

The changes in each release are on the [Changelog](../changelog.md).

## What survives a restart

The CP and the UP restart independently, and the upgrade is one
restart of each. What each costs, from the deploy guides and the
recovery design
([intended-state-and-recovery.md](https://github.com/veesix-networks/osvbng/blob/main/context/design/intended-state-and-recovery.md)):

| Restart | Forwarding | Sessions | What is lost |
| --- | --- | --- | --- |
| The CP | Continues. The UP forwards from what it has programmed | Kept. The CP replays its journal, the UP re-associates and the CP's full sync changes nothing | New admissions wait until the CP is back. A DHCP exchange in flight is retried by the client. gNMI subscriptions and NETCONF sessions end, with their locks, candidates and unconfirmed commits; clients reconnect |
| The UP agent alone | Continues. VPP is not restarted; the new agent adopts what VPP holds | Kept | Nothing |
| The UP container or pod (VPP restarts) | Stops until VPP is back, a few seconds | Restored from the UP's local mirror, then confirmed by the CP. With the CP down too, the UP restores from its mirror alone | Traffic for those seconds |
| A UP in a resilience group, after a switchover away | Continues on the other member | Kept on both members | Nothing, when the group is switched away first |

Two windows bound how long one side may be away. A UP that hears
nothing from the CP for its fault window (`-cp-fault-window`,
`cpFaultWindow` in the UP chart, 15 minutes by default) deletes its
sessions. A UP the CP hears nothing from for the CP's fault window
(`-up-fault-window`, `upFaultWindow`, 15 minutes by default) has its
sessions that are in no resilience group of two or more members ended.
An upgrade is far inside both.

The configuration and the journal are in the CP's data (the `cp-data`
volume, or the CP chart's claim and Secrets), the UP's mirror in its
own (`up-data`, or `/var/lib/osvbng-up/<logical-up>` on the node).
None of them is touched by an image change.

Each session also keeps the request it was admitted on: the DHCP
options of its last request or renewal, its PPPoE PADR tags, an LNS
call's ICRQ and ICCN AVPs. A release, or a configuration change, that
needs a field nobody read before reads it from there, for the
sessions already up, without reconnecting a subscriber. A copy is at
most 1024 bytes; a longer request keeps its first 1024 and is counted
in `request-truncated` on the protocol's counters.

## Updating to 1.2.0

- **Check CGNAT's memory first.** A pool now takes all the memory its
  `max-sessions` can need when the user plane starts, about 440 MB a million,
  and is refused when the machine has not that much free. Its subscribers then
  have no NAT, and `osvbng update` does not look for this. Add up the
  `max-sessions` of every pool a user plane has. In a pair, each box needs the
  memory for all of its groups' pools. In Kubernetes it comes out of the pod's
  `memory`, 2 GiB unless you set it.
- **Where it does not fit, lower `max-sessions` before you update.** The commit
  clears the pool's sessions, and they come back with the next packets.
- **The dataplane restarts**, whichever way you update, since the release has new
  VPP plugins. Forwarding stops while it does: plan a window, or switch the
  resilience groups away first. The new default of `heap-size` is taken then.
- **A ConnectX port takes some seconds longer** the first time the user plane
  starts after a boot, while [RDMA is turned off](host.md#a-connectx-port-and-rdma)
  on it.

## One box, Docker Compose

Change both image tags in `.env`, then pull and restart the CP first:

```
docker compose pull
docker compose up -d cp
docker compose exec cp osvbng show components
```

Every component reports the running generation once the CP has
replayed its journal and converged. Then, in a maintenance window,
restart the UP:

```
docker compose up -d up
docker compose exec cp osvbng show user-planes
```

With a ConnectX port, add `-f nic-mlx5.yml` to each command, as for
every compose command on that box.

The UP restart stops forwarding for a few seconds, so it is the step
that needs the window on a single box.

## A pair of boxes

Upgrade one box at a time, with the same commands plus `-f pair.yml`.

1. Switch every resilience group to the other box's UP (set
   `active-member`, see [Resilience groups](../resilience/groups.md))
   and upgrade this box's UP: its restart then costs no forwarding.
2. Restart this box's CP. If it led, the other box's CP takes over
   within the lease duration from the shipped journal; if it followed,
   nothing changes. A graceful stop hands the lead over at once.
3. Repeat on the other box, then put the groups where you want them.

The witness is the CP image too; upgrade it with `docker pull` and a
restart of its container at any time while both CPs run, since one
vote missing changes nothing.

## Kubernetes, Helm

Upgrade the CP release:

```
helm upgrade osvbng-cp oci://ghcr.io/veesix-networks/charts/osvbng-cp \
  --version <version> -n osvbng-cp --reuse-values
```

The StatefulSet replaces its pods. A replaced CP pod replays its
journal from its claim and its configuration from the Secrets
`osvbng-cp-gen-<n>`. With more than one replica, a follower takes the
Lease when the leader is replaced and restores from the journal the
leader shipped it.

Upgrade each UP release:

```
helm upgrade up-1 oci://ghcr.io/veesix-networks/charts/osvbng-up \
  --version <version> -n osvbng-up -f up-1.yaml
```

The UP DaemonSet updates `OnDelete`: `helm upgrade` changes its
template and the running pod keeps forwarding on the old image. To
move it to the new one, switch the member's resilience groups to
another member, delete the pod, and switch them back:

```
kubectl -n osvbng-up delete pod -l app.kubernetes.io/instance=up-1
kubectl -n osvbng-up get ds
```

`kubectl get ds` shows how many pods run the current template. A pod
nobody deleted runs the old image.

## Going back

Going back is the same procedure with the previous version's tag. The
project does not state that an older release reads a journal or a
configuration that a newer release wrote, with one exception it does
state: the format of the control plane's data.

The control plane stamps its data directory with a format number
(`FORMAT`). A release that changes what the journal keeps raises the
number, reads the earlier formats as they are, and can write the data
back in an earlier one. 1.1.0 raised it to 2 (an L2TP tunnel's queued
messages are kept one a record). To go back to a release that reads
an earlier format, stop the control plane and convert its data with
the newer image before starting the older one:

```
docker compose stop cp
docker compose run --rm --no-deps --entrypoint /usr/bin/osvbng-cp cp -data /data -convert-data-to 1
```

then change the tags and bring the older control plane up. The user
plane forwards throughout. 1.0.0 does not check the stamp: started on
format 2 data without the conversion, it loses the unacknowledged
control messages of any L2TP tunnel that was in the middle of an
exchange, and that tunnel ends. On a host installed from packages
`osvbng update rollback` does the conversion itself
([Packages](packages.md)).
