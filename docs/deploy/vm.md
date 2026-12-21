# The VM on KVM

The supported way to run osvbng outside containers: the release's VM
image under KVM, with the dataplane NICs passed through to it. The VM
holds everything osvbng runs, so the host only needs KVM.

You need:

- an x86-64 server with VT-d or AMD-Vi on in the firmware;
- a ConnectX (mlx5) or Intel (ixgbe, i40e, ice) NIC for the dataplane,
  whole or as virtual functions;
- Debian 13 on the host. Other Linux distributions work if they run
  KVM and libvirt; the commands below are Debian's.

## 1. Prepare the host

Install KVM and libvirt, and get the `osvbng` command from the
[release](https://github.com/veesix-networks/osvbng/releases):

```bash
apt install qemu-system-x86 libvirt-daemon-system virtinst
install -m 0755 osvbng-<version>-linux-amd64 /usr/local/bin/osvbng
```

Make a bridge for the VM's management interface, here `br0` on the
host's `eno1` (`/etc/network/interfaces`, needs `bridge-utils`):

```text
auto br0
iface br0 inet dhcp
    bridge_ports eno1
```

To give the VM virtual functions rather than whole NICs, create them
at boot, for example with a udev rule
(`/etc/udev/rules.d/70-osvbng-vfs.rules`):

```text
ACTION=="add", SUBSYSTEM=="net", KERNEL=="ens1f0", ATTR{device/sriov_numvfs}="4"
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

Check the host, then create the VM with the NICs (or VFs) it takes:

```bash
osvbng vm check --name bng1 --image osvbng-<version>-debian13-amd64.qcow2 \
  --cpus 8-15 --memory 16 --bridge br0 \
  --device 0000:41:00.0 --device 0000:41:00.1

osvbng vm create --name bng1 --image osvbng-<version>-debian13-amd64.qcow2 \
  --cpus 8-15 --memory 16 --bridge br0 \
  --device 0000:41:00.0 --device 0000:41:00.1 \
  --ssh-key ~/.ssh/id_ed25519.pub
```

`check` lists anything the host is missing and how to fix it. `create`
pins one vCPU to each CPU given, puts the VM's memory on the NICs'
NUMA node and prints the VM's MAC address. The VM takes its management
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
