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

## 1. Prepare the host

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

Find the NICs' NUMA node and pick CPUs on that node for the VM:

```bash
cat /sys/bus/pci/devices/0000:41:00.0/numa_node    # e.g. 1
lscpu | grep "NUMA node1"                          # e.g. 8-15
```

Keep those CPUs from the host, reserve the VM's memory as 1G
hugepages, turn the IOMMU on, and reboot:

```bash
osvbng host prepare --cpus 8-15 --hugepage-size 1G --hugepages 16 --iommu
reboot
```

## 2. Create the VM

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
NICs' NUMA node and prints the VM's MAC address. The VM takes its management
address by DHCP. Its console is logged to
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
