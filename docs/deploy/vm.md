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

## 1. Get the files

On the host, as root, get the `osvbng` command, the host script and
the VM image from the
[release](https://github.com/veesix-networks/osvbng/releases), and
check the image:

```bash
install -m 0755 osvbng-<version>-linux-amd64 /usr/local/bin/osvbng
wget https://github.com/veesix-networks/osvbng/releases/download/v<version>/osvbng-<version>-debian13-amd64.qcow2{,.sha256}
sha256sum -c osvbng-<version>-debian13-amd64.qcow2.sha256
wget https://raw.githubusercontent.com/veesix-networks/osvbng/v<version>/deploy/host/debian.sh
```

## 2. Run the host script

```bash
bash debian.sh
```

It first prints what the host is: whether virtualisation and the
IOMMU are on, hyperthreading, each NUMA node's CPUs and free memory.
It then installs KVM and libvirt, lists the host's NICs for you to
choose the VM's from, proposes the CPUs beside them, sets the host
up, and makes the VM. Setting the host up is: the VM's CPUs kept from
the host, its memory reserved as hugepages on the NICs' NUMA node,
the IOMMU on, and the kernel's memory housekeeping (transparent
hugepages, KSM, NUMA balancing) off. `osvbng host report` prints the
first part by itself and changes nothing.

It asks for what it needs:

| It asks | Default |
| --- | --- |
| The devices for the VM, by PCI address | none: choose from the list it prints. The host's own NIC is marked `host-uses-it` |
| The host CPUs the VM is pinned to | the CPUs on the NICs' NUMA node |
| The VM's memory in GB | 16 |
| The bridge the VM's management interface joins | `br0` |
| If there is no such bridge: the host interface to make it on, and the host's own address there | `dhcp`; give `address/prefix` and a gateway for a static address. Give a gateway only when the bridge is on the interface the host's default route uses |
| The VM's name | `bng1` |
| The VM image | none |
| The public key for the VM's `osvbng` user | the first key in `/root/.ssh` |

The first run usually ends by asking to reboot: the kernel's settings
and a new bridge take one. **Run the script again after the reboot**
and it makes the VM. It kept your answers, so it asks nothing the
second time. A run on a host that is ready changes nothing but that.

Every question is also a flag, and `--yes` asks nothing:

```bash
bash debian.sh --yes \
  --device 0000:41:00.0 --device 0000:41:00.1 \
  --memory 16 --bridge br0 --bridge-port eno1 \
  --bridge-address 192.0.2.10/24 --bridge-gateway 192.0.2.1 \
  --name bng1 --image osvbng-<version>-debian13-amd64.qcow2 \
  --ssh-key ~/.ssh/id_ed25519.pub
```

`bash debian.sh --help` lists them all. To give the VM virtual
functions rather than whole NICs, add `--vfs ens1f0=4`: the script
makes four on `ens1f0` now and at every boot, and lists them to
choose from.

The VM takes its management address by DHCP. Its console is logged to
`/var/log/libvirt/qemu/<name>-console.log`.

## 3. Install osvbng in the VM

```bash
ssh osvbng@<vm address>
sudo osvbng install
```

Answer the questions (the defaults suit one box), then reboot the VM
when it asks.

## 4. Bind the ports

List the NICs the VM has:

```text
$ osvbng show user-planes
...
device
user-plane  name          kernel-name  driver     mac                link-up  numa-node  port
up-1        0000:07:00.0  enp7s0       mlx5_core  b8:ce:f6:00:00:01  true     -1         -
up-1        0000:08:00.0  enp8s0       mlx5_core  b8:ce:f6:00:00:02  true     -1         -
```

Bind each port to one, then restart the dataplane:

```bash
osvbng configure
osvbng set user-planes user-plane up-1 ports port access0 device 0000:07:00.0
osvbng set user-planes user-plane up-1 ports port core0 device 0000:08:00.0
osvbng commit -m "ports" -acknowledge dataplane-restart
osvbng request user-planes user-plane up-1 restart-dataplane acknowledge-disruption true -m "ports"
```

Then follow a guide for your subscribers, such as
[IPoE](../guides/ipoe.md) or [PPPoE](../guides/pppoe.md). A circuit
on one S-VLAN with no C-VLAN is one tag; set `tpid` to `DOT1AD` if the
access network sends 0x88a8:

```json
"tags": {"tag": [{"config": {"position": 1, "vid": 100, "tpid": "DOT1AD"}}]}
```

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
