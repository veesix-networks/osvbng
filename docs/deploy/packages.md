# Packages on Debian 13

The control plane and the user plane installed as Debian packages,
under systemd, with no Docker and no Kubernetes, and updated in place
by one command. The base is Debian 13 (trixie) on x86-64 and nothing
else: not Ubuntu, not an older Debian.

This is what runs inside [the VM image](#the-vm-image), which is the
supported way to run osvbng outside containers: the image is the base
the release was tested on, and the packages below are how it is
installed, updated and rolled back. Installing them straight onto a
Debian 13 host of your own works the same way, but that host is not a
supported route, because what else it runs and how it was set up are
not the release's.

## What is proven

[tests/56-host-packages](https://github.com/veesix-networks/osvbng/tree/main/tests/56-host-packages)
runs before every release on a Debian 13 virtual machine under KVM, started
from Debian's own cloud image, with two kernel interfaces as the
ports:

- `osvbng install` typed on the serial console, its questions answered
  there, the five steps, and the same command again doing nothing.
- The control plane running and no dataplane started by the install;
  after a configuration commit and the reboot the installer asked for,
  the box up by itself.
- An IPoE and a PPPoE subscriber, both dual stack, online through the
  box with every flow verified.
- A bundle that was altered refused; a dry run that changes nothing.
- An update to the next release, and a rollback, with those
  subscribers online: no session renegotiated, every flow moving, and
  VPP the same process throughout.
- Every package of the bundle installed and held, the Debian ones it
  carries included.
- With the virtual machine's route to the outside taken away, an
  update to a release whose dependencies differ (one upgraded, one
  added, one no longer needed), applied by that release's own
  `osvbng update`, with the subscribers online across the user plane's
  restart; and the rollback, which puts the earlier set back whole.
- A release that needs a newer Debian base than the host has refused
  by `plan` and `apply`, naming what is missing, with nothing changed.
- A release whose control plane does not start rolled back by the tool
  itself, VPP untouched.
- The user plane's kernel devices kept, each with the index it had,
  across a killed VPP and a restart of the unit; and the packages
  removed, with the unit stopped, no VPP or FRR process left and the
  `dataplane` namespace and every device in it gone.

[tests/58-host-image](https://github.com/veesix-networks/osvbng/tree/main/tests/58-host-image)
builds the VM image with the release workflow's script and starts it:
the packages in it and nothing running, nothing left of the guest it
was built in, its login as described below, and `osvbng install` on its console, with no route to
Debian's archive, asking the node's settings and finishing from the
bundle the image keeps, as a control plane alone.

[tests/57-host-packages-x520](https://github.com/veesix-networks/osvbng/tree/main/tests/57-host-packages-x520)
runs on a host with an Intel X520: the same virtual machine holding a
function of the card, given to the installer as a DPDK port. The
installer turns the IOMMU on and binds nothing; after the reboot the
user plane's unit binds the port to vfio-pci, VPP takes it with its
link up, and an IPoE and a PPPoE subscriber come online over the wire.

[tests/60-acceptance](https://github.com/veesix-networks/osvbng/tree/main/tests/60-acceptance)
runs two boxes installed from the VM image as [a pair](pair.md#on-hosts-installed-from-the-packages),
each on its own node with virtual functions of a ConnectX-5, an Intel
X520 and an X710 passed through as its ports: the install, the pair
with its witness, subscribers of every kind online, a box powered
off, and one box updated and rolled back with subscribers online, in
the role it leads in and the role it follows in.

Not proven yet, and so not described here: a physical function bound
on bare metal (every suite's port is a VF inside a virtual machine),
the ice family, an update under load, and an update from one
published release to the next (from 1.2.0, osvbng #855).

## What a release publishes

A release that has packages lists four more assets:

| Asset | What it is |
| --- | --- |
| `osvbng-<version>-debian13-amd64.bundle` | One archive of every package a host installs: osvbng's own, VPP with the osvbng plugins built in, osvbng's build of FRR, and the Debian packages those need that Debian 13's cloud image does not hold |
| `osvbng-<version>-debian13-amd64.bundle.sig` | Its signature, made with the project's release key |
| `osvbng-<version>-debian13-amd64.qcow2` | A VM image: Debian 13 with the bundle's packages installed, see [The VM image](#the-vm-image) |
| `osvbng-<version>-debian13-sources.tar` | The source of every Debian package the image and the bundle carry, at the versions they carry |

The packages inside:

| Package | Holds | Updating it restarts |
| --- | --- | --- |
| `osvbng` | The `osvbng` command and `yangtree` | Nothing |
| `osvbng-cp` | The control plane, `osvbng-cp.service`, `/etc/osvbng/cp.env` | The control plane |
| `osvbng-up` | The user plane's agent | The agent only: VPP keeps forwarding |
| `osvbng-dataplane` | The user plane's supervisor, `osvbng-up.service`, `/etc/osvbng/up.env` | The user plane |
| `vpp`, `vpp-plugin-core`, `vpp-plugin-dpdk`, `libvppinfra` | VPP 26.06 with the osvbng patches and plugins | The user plane |
| `frr`, `frr-pythontools` | FRR 10.7.1 from FRR's own packaging, built by osvbng with realms on (a kernel route's realm is its route tag) | The user plane |

`osvbng-dataplane`, the VPP packages and the FRR packages are
versioned by their content, not by the release: a release that
changes none of them ships the same ones, and updating to it restarts
no user plane.

The Debian packages the bundle carries are listed, with their
licences, in
[deploy/deb/packages](https://github.com/veesix-networks/osvbng/blob/main/deploy/deb/packages):
the ones VPP, FRR and the control plane need above the cloud image
(libnl, libunwind, libyang, c-ares, Redis and a few more), at the
versions of a dated snapshot of Debian's archive. A release changes
one only on purpose, and the release is tested with exactly that set.
Updating one the control plane needs (Redis) restarts the control
plane; updating one the user plane needs restarts the user plane.

Installing and updating need no network: every package comes from the
bundle. Each is held afterwards, so `apt upgrade` from Debian's
sources leaves them alone; there is no apt repository, and a host is
updated with `osvbng update`, which checks the bundle's signature and
the health of what it restarted.

Everything else on the host, the kernel, the C library, OpenSSL,
Python, is Debian's, and patching it from Debian's security archive is
yours, as on any Debian host. A bundle needs the base to be at least
what the release was built against; `osvbng update plan` says when it
is not and what to update first.

## Install

Download the release's bundle, its signature and the `osvbng` command
to a Debian 13 host, then as root:

```
./osvbng install --bundle osvbng-<version>-debian13-amd64.bundle
```

It asks for the node's settings a line at a time, each with a default
where there is one, and works on a serial console:

```
What does this host run: box (control plane and user plane), cp, or up [box]:
Name of this node [bng1]:
Name of the user plane, as the configuration names it under /user-planes [up-1]:
The ports. Give each interface the user plane takes a role the configuration names
(access0, core0), or press Enter to leave it to the host.
  eno1 (igb, up): the host's default route uses it, not offered
  enp1s0 (mlx5_core, up) role: access0
    as a DPDK port or a kernel interface (dpdk, kernel) [dpdk]:
  eno2 (igb, down) role: core0
CPUs for VPP of this host's 8, the first for its main thread (a list like 2-5) [1-7]: 2-5
Hugepage size for the DPDK ports (2M, 1G) [2M]:
How many hugepages to reserve at boot [1024]:
```

`cp` is a control plane with its user planes on other hosts, and asks
the address it listens on for them; `up` is a user plane alone, and
asks its control plane's address. The interface the host's default
route uses is never offered as a port: a port is the user plane's
alone. A ConnectX port runs under DPDK as it is, on its kernel driver.
An Intel port (the ixgbe, i40e and ice families and their VFs) runs
under DPDK on vfio-pci: the installer turns the IOMMU on on the kernel
command line and loads vfio-pci at boot, and the user plane's unit
binds the port each time it starts, so nothing is bound by hand. It
refuses to start, with the reason in its journal, when the IOMMU is
off, when the port's kernel interface has an address or a route (the
host uses it), or when the port shares its IOMMU group with a device
that is not one of the ports.

Then five steps, each with a time limit and a dot every few seconds
while it runs:

```
[1/5] check the host and the bundle ok
[2/5] install the packages ..........ok
[3/5] write the node's settings ok
[4/5] prepare the host ok
[5/5] start the services ok
osvbng is installed.
The control plane is running. Commit a configuration: osvbng configure, osvbng set, osvbng commit.
Reboot this host: the user plane's CPUs and hugepages are on the kernel command line, and it starts at boot.
```

| Step | What it does |
| --- | --- |
| check the host and the bundle | Root, Debian 13, the bundle's signature and contents, every port named present |
| install the packages | Masks VPP's and FRR's own units, installs this role's packages and the Debian packages they need from the bundle, with no network, holds them, keeps the bundle for a later rollback |
| write the node's settings | `/etc/osvbng/up.env`, the user plane's `CPUAffinity`, and `cp.env` for a control plane alone |
| prepare the host | What [`osvbng host prepare`](host.md) does: the user plane's CPUs isolated and hugepages reserved on the kernel command line (`/etc/default/grub.d/osvbng.cfg`), the IOMMU on for a port on vfio-pci, and the kernel modules the DPDK ports need (the verbs modules for a ConnectX port, vfio-pci for an Intel one) |
| start the services | Starts the control plane and waits for it to be healthy; enables the user plane |

The user plane is enabled and not started: VPP is launched with the
workers and buffers of the configuration, so commit one first, then
reboot when the installer asked for it, or `systemctl start osvbng-up`.

A step that fails says which, why, and where the log is
(`/var/log/osvbng/install.log` holds every command and its output).
Running the same command again continues from that step: finished
steps are not repeated and answers are not asked twice. Input that is
not a terminal and ends is an error at once, never a wait.

To install without questions, give the answers as a file:

```
./osvbng install --bundle osvbng-<version>-debian13-amd64.bundle --answers answers.json
```

```json
{
  "role": "box",
  "node_id": "bng1",
  "logical_up": "up-1",
  "ports": [
    {"role": "access0", "device": "0000:01:00.0", "kind": "dpdk"},
    {"role": "core0", "device": "eno2", "kind": "kernel"}
  ],
  "cpus": "2-5",
  "hugepage_size": "2M",
  "hugepages": 1024
}
```

`cp` is the control plane's address for the roles `cp` and `up`.

### The VM image

The release's qcow2 is Debian 13's own cloud image with every package
of the bundle installed in it by the same installer
(`osvbng install --packages-only`) and Debian's generic kernel in
place of the cloud kernel, which lacks the drivers of most real NICs
(the Intel i40e, iavf and ice among them), and nothing else done: no
node settings, nothing of osvbng started.

Log in on its console, serial or screen, as `osvbng` with the password
`osvbng`. The first login makes you change it. That login does not
work over SSH: the image's SSH takes keys only
(`/etc/ssh/sshd_config.d/40-osvbng-image.conf`), so add your key to
the user once you are in, or give the virtual machine a cloud-init
drive, which the image reads on its first boot as Debian's does
(hostname, users, SSH keys).

A NIC port given to the virtual machine is a physical or virtual
function passed through from the hypervisor (vfio-pci there). For an
Intel virtual function, set its physical function on the hypervisor
to its largest MTU and all-multicast, and the function trusted with
spoof checking off:

```
ip link set <pf> mtu <its maxmtu> allmulticast on
ip link set <pf> vf <n> trust on spoofchk off
```

Otherwise an 82599 (X520) turns the function's receive off when the
virtual machine asks for a frame above the physical function's (the
hypervisor's log says `VF max_frame ... out of range`), and the port
sends and hears nothing.

Then, on the virtual machine:

```
sudo osvbng install
```

No bundle is named: the image keeps the one it was made from. The
command asks the same questions and runs the same steps, with the
package step already done, and needs no route to Debian's archive. A
host that takes the role `cp` or `up` has the other role's program
removed, so `osvbng update` restarts only what the host runs.

To build the image of your own bundle, on a host with KVM:

```
deploy/image/build.sh <bundle> <osvbng command> <out.qcow2> [<your key.pub>]
```

### By hand

What the installer does, for a host where you would rather do it
yourself. As root, with the bundle and its signature in the current
directory. VPP's and FRR's own units must never start (the agent
launches VPP and the supervisor starts FRR), so they are masked
before anything is installed:

```
systemctl mask vpp.service frr.service
mkdir bundle && tar -xf osvbng-<version>-debian13-amd64.bundle -C bundle
VPP_INSTALL_SKIP_SYSCTL=1 apt-get -o Dir::Etc::SourceList=/dev/null -o Dir::Etc::SourceParts=/dev/null \
  install --no-install-recommends ./bundle/debs/*.deb
apt-mark hold $(for d in ./bundle/debs/*.deb; do dpkg-deb -f "$d" Package; done)
```

apt takes every package from the bundle, Redis and the libraries VPP
and FRR need included, and reads no archive. `bundle/manifest.json`
gives each package's role: for a host that runs only the control
plane, install the `all` and `cp` ones; for a user plane alone, the
`all` and `up` ones.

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

Several devices joined by `+` make a role a link aggregate
(`eno2+eno4:access0`, [One box](one-box.md#several-links-as-one-port));
`osvbng install` writes that when the same role is given to two
interfaces.

and the CPUs VPP runs on, as the unit's affinity. The first is VPP's
main thread, shared with FRR; each worker the configuration asks for
runs on one of the others, and the agent runs on what is left, so
give it one CPU more than the main thread and the workers need:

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

`apply` installs the packages that changed, removes the ones the
earlier release carried that this one does not, restarts what the
plan named, and waits up to a minute for each to be healthy: the
control plane's unit active, the agent attached to the dataplane, and,
for an update that promised not to touch it, VPP still the same
process. If any of that fails it puts the previous release back by
itself and says so. Neither needs the network.

`plan` and `apply` are run by the update command of the release being
installed, not the one on the host: when the bundle's `osvbng` is
later than the installed one, the command checks the signature, takes
the later command out of the bundle and hands the update to it, and
says so (`osvbng 1.2.1 is later than this host's 1.2.0: its own update
command applies it`). So a host on any release reaches any later one,
whatever the later one changed about updating.

A bundle needs a Debian base at least as recent as the one it was
built against. When the host's is older, `plan` and `apply` stop
before changing anything and name what is missing:

```
osvbng update: this host's Debian base does not have what osvbng 1.3.0 needs; update the base from Debian first (apt update, then apt upgrade) and plan again
```

An update that only replaces the agent can still change how VPP is
started, a new option it writes into VPP's configuration. VPP takes it
at its next start, and until then `osvbng show user-planes` shows
`pending-dataplane-restart` for the user plane, so nothing waits
unseen. Restart the user plane when you choose to (`systemctl restart
osvbng-up`, after moving its resilience groups away).

A bundle is a whole release, not a patch on the one before it. `plan`
compares it with whatever release the host has, so there is no chain
of updates to apply in order, and a control plane reads the data of
every earlier format ([Going back](upgrades.md#going-back)). What is
tested before each release is the update from the release before it;
a jump over several releases is not, so read the release notes of the
ones you skip.

The control plane tells systemd when it is ready, and
`osvbng-cp.service` is active only from then: a control plane that
leads is ready once its configuration is applied, one that follows on
a [pair](pair.md) once it has found the other box's leading.
Until then `systemctl status osvbng-cp` shows it activating, and
`systemctl start osvbng-cp` waits. So an update works the same on a
box whose control plane follows, and on one whose gNMI listener asks
for a credential.

An update that changes `osvbng-dataplane`, VPP or FRR restarts the
user plane, and forwarding stops while it does. `plan` says so, and
`apply` refuses it without your word:

```
osvbng update apply --restart-dataplane osvbng-<version>-debian13-amd64.bundle
```

On a member of a resilience group, move the group to the other member
first, update, and move it back. On a pair the update restarts this
box's control plane. If it led, it gives the lead up as it stops and
usually has it back as it starts, a moment later, before the other
box's has asked; either way one of the two leads and the update waits
for this box's to be ready in the role it has.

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
`--restart-dataplane` when going back changes the dataplane. A host
installed with `osvbng install` keeps the bundle it was installed
from, so its first update can be rolled back; a host installed by
hand has nothing to go back to until its second update.

A release may change how the control plane keeps its data on disk.
When the release a rollback goes back to reads an earlier format, the
control plane is stopped, the release still installed converts its
data back (`osvbng-cp -convert-data-to`), and only then do the older
packages go in. Sessions stay: the user plane forwards throughout and
the older control plane starts on the converted data. A conversion
that fails changes nothing: the control plane is started again as it
was and `rollback` says why. 1.1.0 is the first release with a new
format (2: an L2TP tunnel's queued messages are kept one a record).

An update that stopped half way (the host lost power, the rollback
itself failed) is shown by `status`, and the next `apply` is refused
until `rollback` has finished it.

## Remove the user plane

```
apt-get remove osvbng-dataplane
```

This removes `osvbng-up` with it, stops and disables the user plane's
unit, and deletes the `dataplane` network namespace: the kernel
devices that mirror VPP's interfaces, their addresses and the routes
through them. Those devices are kept on purpose through a VPP
restart, an update and a restart of the unit, so that the routing
stack sees nothing; removing the package is what takes them away. The
host's own interfaces, the control plane and your files under `/etc`
are left as they are, and VPP's and FRR's packages stay installed and
masked.

## The release key

`osvbng update` accepts a bundle signed by the project's release key,
which is built into the `osvbng` command, or by any key in
`/etc/osvbng/release-keys/*.pub` (one base64 Ed25519 public key per
file). To install bundles you built yourself, make a key pair with
`go run ./cmd/bundle keygen`, sign with the private half
(`OSVBNG_RELEASE_KEY`, `go run ./cmd/bundle create`), and put the
public half in that directory.
