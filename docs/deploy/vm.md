# The VM on KVM

The supported way to run osvbng outside containers: the release's VM
image under KVM, with the dataplane NICs passed through to it. The VM
holds everything osvbng runs, so the host only needs KVM.

You need:

- an x86-64 server with VT-d or AMD-Vi on in the firmware;
- a NIC for the dataplane that VPP's DPDK drives, whole or as virtual
  functions. [Choose a card](../hardware/index.md) lists the ones
  tested;
- Debian 13 on the host. It is the only distribution this is tested
  on.

## Install

Three things are fixed once the VM is made, so decide them first.
Each is a flag on the command below:

| Decide | Default | To change it |
| --- | --- | --- |
| Who can log in to the VM | whoever can log in to the host: the SSH keys authorised there for root and for you | `--ssh-key <file.pub>` gives the VM that key and no other |
| What the VM runs | one box: the control plane and a user plane | `--no-install` stops when the VM runs, for a control plane or a user plane alone |
| Which release | the latest | `--version 1.1.0` |

On the host, as root:

```bash
wget https://raw.githubusercontent.com/veesix-networks/osvbng/main/deploy/host/debian.sh
bash debian.sh
```

That one script does the whole install. It fetches the `osvbng`
command and the VM image of the latest release and checks them,
installs KVM and libvirt, sets the host up, makes the VM and installs
osvbng in it as one box. It changes nothing before you have confirmed
a summary of what it will do.

It asks in a few boxes, each with a default:

| It asks | Default |
| --- | --- |
| The NICs for the VM | none: tick them in the list. It shows the ports the dataplane can drive, by model, and leaves out the one the host uses |
| For a NIC that has virtual functions: the whole port, or one of them | the whole port |
| How many CPUs the VM takes | every CPU on the NICs' NUMA node but the host's: core 0, and one core more on a host with a single NUMA node and eight cores or more |
| The VM's memory in GB | what is free on the NICs' NUMA node, less 8 GB for the host (4 GB on a host of under 32 GB) |
| The management network | a bridge that is there; or the host's own network, by a new bridge on its interface that keeps the host's address; or a private network only the host reaches |
| The VM's name | `bng1` |

Setting the host up is: the VM's CPUs kept from the host, its memory
reserved as hugepages on the NICs' NUMA node, the IOMMU on, and the
kernel's memory housekeeping (transparent hugepages, KSM, NUMA
balancing) off. The kernel's settings and a new bridge take a reboot.
The script asks before it reboots, and **carries on by itself
afterwards**, with nobody at the terminal. Log in to the host again:
it says at login that the install is still going, and a few minutes
later how it ended and what to do next:

```text
osvbng is installed in the VM bng1, at 192.0.2.20. No port is bound yet. Next:
  1. Log in:   sudo ssh -i /root/.ssh/id_ed25519 osvbng@192.0.2.20
              or from your own machine, with the key you reach this host with:  ssh osvbng@192.0.2.20
  2. Bind your ports to the VM's devices:  ...
  3. Configure your subscribers:  ...
```

The whole run is in `/var/log/osvbng-host-setup.log`, the VM's devices
included, and the VM's console in
`/var/log/libvirt/qemu/<name>-console.log`.

## After the install

### 1. Log in

The VM's `osvbng` user has no password. It takes the SSH keys that are
authorised on the host, for root and for the user who ran the script,
so from your own machine you log in to the VM as you do to the host:

```bash
ssh osvbng@<the VM's address>
```

That is for a VM on the host's network. A VM on the private network
is reached from the host only, with root's key there, which the
script makes when root has none:

```bash
sudo ssh -i /root/.ssh/id_ed25519 osvbng@<the VM's address>
```

`--ssh-key <file.pub>` gives the VM that key and no other.

### 2. Bind the ports

The script binds no port: a port is a name you choose, and what
carries it is yours to say. The VM's devices are at the end of the
script's output, and in the VM:

```text
$ grep -H PCI_SLOT_NAME /sys/class/net/*/device/uevent
/sys/class/net/enp3s0/device/uevent:PCI_SLOT_NAME=0000:03:00.0
/sys/class/net/enp4s0/device/uevent:PCI_SLOT_NAME=0000:04:00.0
```

Give each of your ports one or more of them, then restart the
dataplane. Here two ports, one device each:

```bash
osvbng configure
osvbng set user-planes user-plane up-1 ports port access0 device 0000:03:00.0
osvbng set user-planes user-plane up-1 ports port core0 device 0000:04:00.0
osvbng commit -m "ports" -acknowledge dataplane-restart
osvbng request user-planes user-plane up-1 restart-dataplane acknowledge-disruption true -m "ports"
```

A port given several devices is one aggregated port, its members in
the order given. One device can carry both the subscribers and the
network on its sub-interfaces, as a router on a stick does: that is
one port. [User planes](../config/user-planes.md) has the whole of a
port's configuration. Once a port is committed, `osvbng show
user-planes` lists the user plane's devices and what each carries.

### 3. Configure your subscribers

Follow a guide, such as
[IPoE](../guides/ipoe.md) or [PPPoE](../guides/pppoe.md). A circuit
on one S-VLAN with no C-VLAN is one tag; set `tpid` to `DOT1AD` if the
access network sends 0x88a8:

```json
"tags": {"tag": [{"config": {"position": 1, "vid": 100, "tpid": "DOT1AD"}}]}
```

## Without the questions

Every question is also a flag, and `--yes` asks nothing:

```bash
bash debian.sh --yes \
  --device 0000:41:00.0 --device 0000:41:00.1 \
  --vcpus 8 --memory 16 \
  --bridge br0 --bridge-port eno1 \
  --bridge-address 192.0.2.10/24 --bridge-gateway 192.0.2.1 \
  --name bng1
```

`bash debian.sh --help` lists them all. The ones worth knowing:

| Flag | Does |
| --- | --- |
| `--version 1.1.0` | fetches that release, not the latest |
| `--image <qcow2>` | uses an image that is already on the host, for one with no way out to GitHub. The `osvbng` command is then expected on the PATH too |
| `--vfs ens1f0=4` | makes four virtual functions on `ens1f0`, now and at every boot |
| `--bridge virbr0` | libvirt's private network, which the script starts |
| `--no-install` | stops when the VM runs, for a VM that is to be a control plane or a user plane alone: log in and run `sudo osvbng install` there |
| `--reset` | forgets the answers of earlier runs. Without it a second run asks nothing it was told before |

`osvbng host report` prints what the script first shows of the host,
and changes nothing.

## Updates

Each release publishes a new image for new installs, and a bundle for
existing ones. To update a VM, copy the bundle and its `.sig` into it
and see [Packages on Debian 13](packages.md#update):

```bash
sudo osvbng update plan osvbng-<version>-debian13-amd64.bundle
sudo osvbng update apply osvbng-<version>-debian13-amd64.bundle
```

What a restart costs subscribers is in
[Upgrades](upgrades.md#what-survives-a-restart). On a pair, move the
resilience groups to the other VM before updating or rebooting one
([A pair](pair.md)).

Patch the host and the VM's Debian with Debian's security updates as
usual; osvbng's own packages are held, so `apt upgrade` leaves them
alone.

## By hand

What the host script does, for a host it does not suit. On another
distribution the packages and the bridge are that distribution's; the
`osvbng` commands are the same.

### Prepare the host

Install KVM and libvirt, and get the `osvbng` command from the
[release](https://github.com/veesix-networks/osvbng/releases):

```bash
apt install qemu-system-x86 libvirt-daemon-system virtinst
wget https://github.com/veesix-networks/osvbng/releases/download/v<version>/osvbng-<version>-linux-amd64
install -m 0755 osvbng-<version>-linux-amd64 /usr/local/bin/osvbng
```

Make a bridge for the VM's management interface, here `br0` on the
host's `eno1` with the host's own address moved onto it
(`/etc/network/interfaces`, needs `bridge-utils`):

```text
auto br0
iface br0 inet static
    address 192.0.2.10/24
    gateway 192.0.2.1
    bridge_ports eno1
```

The VM can take whole NICs or virtual functions. To use virtual
functions, make them on the host first, here four on `ens1f0`. They
are gone after a reboot, so have the host make them at boot:

```bash
echo 4 > /sys/class/net/ens1f0/device/sriov_numvfs
```

See what the host has, and which CPUs are beside the NICs you will
give the VM:

```bash
osvbng host report
osvbng vm devices
osvbng vm cpus --device 0000:41:00.0 --device 0000:41:00.1    # e.g. node=1 cpus=8-15
```

Keep those CPUs from the host, reserve the VM's memory as 1G
hugepages on that NUMA node, turn the IOMMU on, and reboot:

```bash
osvbng host prepare --cpus 8-15 --hugepage-size 1G --hugepages 16 --hugepage-node 1 --iommu
reboot
```

libvirt takes 1G pages from a hugetlbfs mounted for that size, which a
host does not have by default. Mount one, at boot as well, and restart
libvirt:

```bash
mkdir -p /dev/hugepages1G
echo "hugetlbfs /dev/hugepages1G hugetlbfs pagesize=1G 0 0" >> /etc/fstab
mount /dev/hugepages1G
systemctl restart libvirtd
```

Turn off the kernel's memory housekeeping, which stalls a dataplane
that polls. `osvbng host report` says which of these are on:

```bash
echo never > /sys/kernel/mm/transparent_hugepage/enabled
echo "kernel.numa_balancing = 0" > /etc/sysctl.d/90-osvbng-host.conf && sysctl --system
```

### Create the VM

Download the image and check it:

```bash
wget https://github.com/veesix-networks/osvbng/releases/download/v<version>/osvbng-<version>-debian13-amd64.qcow2{,.sha256}
sha256sum -c osvbng-<version>-debian13-amd64.qcow2.sha256
```

Check the host for the VM you want, naming the NICs (or VFs) it
takes:

```bash
osvbng vm check --name bng1 --image osvbng-<version>-debian13-amd64.qcow2 \
  --cpus 8-15 --memory 16 --bridge br0 \
  --device 0000:41:00.0 --device 0000:41:00.1
```

`check` changes nothing. It lists anything the host is missing and
how to fix it. When it lists nothing, create the VM with the same
arguments and the public key you will log in with:

```bash
osvbng vm create --name bng1 --image osvbng-<version>-debian13-amd64.qcow2 \
  --cpus 8-15 --memory 16 --bridge br0 \
  --device 0000:41:00.0 --device 0000:41:00.1 \
  --ssh-key ~/.ssh/id_ed25519.pub
```

`create` pins one vCPU to each CPU given, puts the VM's memory on the
NICs' NUMA node and prints the VM's MAC address.

### Install osvbng in the VM

The VM takes its management address by DHCP. Log in and install:

```bash
ssh osvbng@<vm address>
sudo osvbng install
```

Answer the questions (the defaults suit one box), then reboot the VM
when it asks.

Then [bind the ports](#2-bind-the-ports).
