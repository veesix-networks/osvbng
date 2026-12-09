# Packages on Debian 13

The control plane and the user plane installed on a host as Debian
packages, under systemd, with no Docker and no Kubernetes, and updated
in place by one command. The base is Debian 13 (trixie) on x86-64 and
nothing else.

## What is proven

On a Debian 13 virtual machine: the packages installed from a bundle,
the control plane and a user plane running under systemd with two
kernel interfaces as ports, an update applied with VPP's process kept,
a release whose control plane does not start rolled back by the tool,
and a bundle that was altered refused. Not proven yet, and so not
described here: a DPDK port on a host installed this way, and an
update with subscribers online under load. There is no installer yet:
the steps below are by hand.

## What a release publishes

A release that has packages lists two more assets:

| Asset | What it is |
| --- | --- |
| `osvbng-<version>-debian13-amd64.bundle` | One archive of every package a host installs: osvbng's own, VPP with the osvbng plugins built in, and FRR at the version the release was tested with |
| `osvbng-<version>-debian13-amd64.bundle.sig` | Its signature, made with the project's release key |

The packages inside:

| Package | Holds | Updating it restarts |
| --- | --- | --- |
| `osvbng` | The `osvbng` command and `yangtree` | Nothing |
| `osvbng-cp` | The control plane, `osvbng-cp.service`, `/etc/osvbng/cp.env` | The control plane |
| `osvbng-up` | The user plane's agent | The agent only: VPP keeps forwarding |
| `osvbng-dataplane` | The user plane's supervisor, `osvbng-up.service`, `/etc/osvbng/up.env` | The user plane |
| `vpp`, `vpp-plugin-core`, `vpp-plugin-dpdk`, `libvppinfra` | VPP 26.06 with the osvbng patches and plugins | The user plane |
| `frr`, `frr-pythontools`, `libyang3` | FRR | The user plane |

`osvbng-dataplane` and the VPP packages are versioned by their
content, not by the release: a release that changes neither ships the
same ones, and updating to it restarts no user plane.

There is no apt repository. A host is updated with `osvbng update`,
which checks the bundle's signature and the health of what it
restarted; `apt upgrade` would do neither.

## Install

As root on a Debian 13 host, with the bundle and its signature in the
current directory. VPP's and FRR's own units must never start (the
agent launches VPP and the supervisor starts FRR), so they are masked
before anything is installed:

```
systemctl mask vpp.service frr.service
mkdir bundle && tar -xf osvbng-<version>-debian13-amd64.bundle -C bundle
apt-get update
VPP_INSTALL_SKIP_SYSCTL=1 apt-get install --no-install-recommends ./bundle/debs/*.deb
```

apt takes the packages from the bundle and their dependencies (Redis
among them) from Debian. For a host that runs only the control plane,
install `osvbng_*.deb` and `osvbng-cp_*.deb` alone; for a user plane
alone, everything but `osvbng-cp_*.deb`.

Nothing is started by the install. Start the control plane and commit
a configuration before the user plane's first start, so VPP is
launched with the workers and buffers the configuration gives it:

```
systemctl enable --now osvbng-cp
osvbng configure
osvbng set / "$(cat config.json)"
osvbng commit -m "first configuration"
```

Then the user plane's node settings in `/etc/osvbng/up.env`, the same
names as [one box](one-box.md) under Compose:

```
OSVBNG_NODE_ID=box-1
OSVBNG_LOGICAL_UP=up-1
OSVBNG_HOST_PORTS=eno2:access0;eno3:core0
```

and the CPUs VPP runs on, as the unit's affinity. The first is VPP's
main thread, shared with the agent and FRR; each of the others runs
one worker:

```
mkdir -p /etc/systemd/system/osvbng-up.service.d
printf '[Service]\nCPUAffinity=2 3 4 5\n' > /etc/systemd/system/osvbng-up.service.d/cpus.conf
systemctl daemon-reload
systemctl enable --now osvbng-up
osvbng show user-planes
```

The host preparation is the same as for [one box](one-box.md):
hugepages reserved at boot for a DPDK port, and the CPUs kept from the
host's own work.

## What runs

| Unit | Processes | Stopping or restarting it |
| --- | --- | --- |
| `osvbng-cp.service` | The control plane, its data in `/var/lib/osvbng-cp` | Leaves the user plane forwarding |
| `osvbng-up.service` | The supervisor, FRR's daemons, the agent and VPP | Stops the whole user plane: forwarding stops until VPP is back |
| `redis-server.service` | Debian's Redis, the per-subscriber admission lock | Costs re-establishment only |

The agent alone can be replaced without the unit restarting: the
supervisor starts it again and the new agent adopts the running VPP.
That is what an update of `osvbng-up` does.

## Update

Download the new release's bundle and its signature to the host, then
as root:

```
osvbng update plan  osvbng-<version>-debian13-amd64.bundle
osvbng update apply osvbng-<version>-debian13-amd64.bundle
```

`plan` verifies the bundle and prints what `apply` would install and
restart, and changes nothing:

```
osvbng 1.2.1 over 1.2.0
  osvbng-cp          1.2.1, was 1.2.0
  osvbng-up          1.2.1, was 1.2.0
  osvbng             1.2.1, was 1.2.0
restarts the agent: VPP keeps forwarding, subscribers stay up
restarts the control plane: the user plane keeps forwarding, new sessions wait for it
```

`apply` installs the packages that changed, restarts what the plan
named, and waits up to a minute for each to be healthy: the control
plane answering with its configuration converged, the agent attached
to the dataplane, and, for an update that promised not to touch it,
VPP still the same process. If any of that fails it puts the previous
release back by itself and says so.

An update that changes `osvbng-dataplane`, VPP or FRR restarts the
user plane, and forwarding stops while it does. `plan` says so, and
`apply` refuses it without your word:

```
osvbng update apply --restart-dataplane osvbng-<version>-debian13-amd64.bundle
```

On a member of a resilience group, move the group to the other member
first, update, and move it back.

`apply` keeps your files under `/etc`. `plan` lists the packaged files
that were changed on the host since they were installed.

## Roll back

```
osvbng update status
osvbng update rollback
```

`status` shows the installed versions, how the last update ended and
which release a rollback would install. `rollback` reinstalls the
release before the last update from the bundle the host kept, with the
same restarts and the same health check, and needs
`--restart-dataplane` when going back changes the dataplane. The first
update of a host installed by hand has nothing to go back to: only
bundles that `osvbng update` applied are kept.

An update that stopped half way (the host lost power, the rollback
itself failed) is shown by `status`, and the next `apply` is refused
until `rollback` has finished it.

## The release key

`osvbng update` accepts a bundle signed by the project's release key,
which is built into the `osvbng` command, or by any key in
`/etc/osvbng/release-keys/*.pub` (one base64 Ed25519 public key per
file). To install bundles you built yourself, make a key pair with
`go run ./cmd/bundle keygen`, sign with the private half
(`OSVBNG_RELEASE_KEY`, `go run ./cmd/bundle create`), and put the
public half in that directory.
