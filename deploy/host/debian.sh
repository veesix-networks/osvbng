#!/bin/bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# A Debian 13 host made ready for an osvbng VM, and the VM made
# (docs/deploy/vm.md, osvbng #890). It does what the guide's manual
# steps do, in their order, and asks for what it is not given: every
# question is also a flag, and --yes asks nothing and stops at an
# answer it lacks.
#
# What is Debian's is here: the packages, the bridge, what makes the
# virtual functions at boot. What is the same on every host is the
# osvbng command's, which this calls: the host's devices and the CPUs
# beside them (osvbng vm devices, cpus), the kernel's settings (osvbng
# host prepare) and the VM (osvbng vm check, create). Another
# distribution is another file beside this one.
#
# OSVBNG names the osvbng command when it is not on the PATH.
#
# It is run again after the reboot it asks for, with the same flags or
# none: what is done is found done and left, so a second run on a
# ready host only makes the VM, and a third says the VM is there. The
# answers of a run are kept in /etc/osvbng/host-setup.conf and are the
# next run's, so nothing is asked twice; a flag still overrides one.

set -euo pipefail

usage() {
  cat <<'EOF'
usage: debian.sh [--yes] [flags]
  --image <qcow2>         the release's VM image
  --name <name>           the VM's name (bng1)
  --ssh-key <file.pub>    the public key for the VM's osvbng user
  --device <pci>          a NIC or a virtual function for the VM; repeat for each
  --vfs <interface>=<n>   make n virtual functions on a NIC, now and at every boot; repeat
  --cpus <list>           the host CPUs the VM is pinned to (proposed from the devices)
  --vcpus <n>             or how many of the proposed CPUs to take
  --memory <GB>           the VM's memory (16)
  --hugepage-size 1G|2M   the size of the pages its memory is on (1G)
  --disk-dir <dir>        where the VM's disk is made (/var/lib/libvirt/images)
  --bridge <name>         the bridge the VM's management interface joins (br0)
  --bridge-port <iface>   make the bridge on this interface when it does not exist
  --bridge-address <cidr>|dhcp   the host's own address on a bridge this makes
  --bridge-gateway <ip>   and its default gateway, with a static address
  --yes                   ask nothing; stop where an answer is missing
  --no-reboot             never reboot; say when one is needed and stop
  --no-host-prepare       leave the kernel's settings alone: something else prepares this
                          host, and osvbng vm check says what it lacks
EOF
}

yes=0 reboot_ok=1 prepare=1 pagesize=1G diskdir="" image="" name="" key="" cpus="" vcpus="" memory="" bridge="" port="" address="" gateway=""
devices=() vfs=()
while [ $# -gt 0 ]; do
  case $1 in
    --yes) yes=1; shift; continue ;;
    --no-reboot) reboot_ok=0; shift; continue ;;
    --no-host-prepare) prepare=0; shift; continue ;;
    -h | --help) usage; exit 0 ;;
  esac
  [ $# -ge 2 ] || { usage >&2; exit 2; }
  case $1 in
    --image) image=$2 ;;
    --name) name=$2 ;;
    --ssh-key) key=$2 ;;
    --device) devices+=("$2") ;;
    --vfs) vfs+=("$2") ;;
    --cpus) cpus=$2 ;;
    --vcpus) vcpus=$2 ;;
    --memory) memory=$2 ;;
    --hugepage-size) pagesize=$2 ;;
    --disk-dir) diskdir=$2 ;;
    --bridge) bridge=$2 ;;
    --bridge-port) port=$2 ;;
    --bridge-address) address=$2 ;;
    --bridge-gateway) gateway=$2 ;;
    *) usage >&2; exit 2 ;;
  esac
  shift 2
done

# What an earlier run was told. Each line is one answer, read as text
# and never run.
answers=/etc/osvbng/host-setup.conf
saved() { [ -r "$answers" ] && sed -n "s/^$1=//p" "$answers" | tail -1; }
keep() {
  mkdir -p /etc/osvbng
  touch "$answers"
  sed -i "/^$1=/d" "$answers"
  echo "$1=$2" >> "$answers"
}
for var in image name key cpus memory bridge port address gateway; do
  [ -n "${!var}" ] || printf -v "$var" %s "$(saved "$var")"
done
if [ ${#devices[@]} -eq 0 ] && [ -n "$(saved devices)" ]; then
  read -r -a devices <<< "$(saved devices)"
fi

say() { printf '\n== %s\n' "$*"; }
die() { echo "debian.sh: $*" >&2; exit 1; }

# ask <variable> <question> [<default>]: the variable keeps what a flag
# gave it; otherwise the answer, or the default on an empty one.
ask() {
  local var=$1 question=$2 default=${3:-} answer
  [ -n "${!var}" ] && return
  if [ "$yes" = 1 ]; then
    [ -n "$default" ] || die "$question: no answer, and --yes asks none"
    printf -v "$var" %s "$default"
    return
  fi
  read -r -p "$question${default:+ [$default]}: " answer
  printf -v "$var" %s "${answer:-$default}"
  [ -n "${!var}" ] || die "$question: no answer"
}

confirm() {
  [ "$yes" = 1 ] && return 0
  local answer
  read -r -p "$1 [Y/n]: " answer
  [ -z "$answer" ] || [ "${answer,,}" = y ] || [ "${answer,,}" = yes ]
}

[ "$(id -u)" = 0 ] || die "run as root"
. /etc/os-release
[ "${ID:-}" = debian ] || die "this is the script for Debian; this host is ${ID:-unknown}"
[ "${VERSION_ID:-}" = 13 ] || echo "debian.sh: tested on Debian 13 only; this is ${VERSION_ID:-unknown}" >&2
osvbng=${OSVBNG:-osvbng}
command -v "$osvbng" > /dev/null || die "no osvbng command: install the release's osvbng-<version>-linux-amd64 as /usr/local/bin/osvbng"

say "This host"
"$osvbng" host report
if systemctl is-active --quiet irqbalance 2> /dev/null; then
  echo "irqbalance: running: it is told to leave the VM's CPUs alone"
else
  echo "irqbalance: not running"
fi

say "Packages"
packages=(qemu-system-x86 libvirt-daemon-system virtinst)
missing=()
for package in "${packages[@]}"; do
  dpkg -s "$package" > /dev/null 2>&1 || missing+=("$package")
done
if [ ${#missing[@]} -gt 0 ]; then
  echo "installing ${missing[*]}"
  DEBIAN_FRONTEND=noninteractive apt-get install -y "${missing[@]}"
else
  echo "KVM and libvirt are installed"
fi

# Virtual functions, now and at each boot. The kernel forgets them at a
# reboot, and what the host boots with is this script's to arrange: a
# unit that writes each count before libvirt starts the VM that holds
# them. A count already there is not written again, since a write of a
# new count over an old one is refused while functions are in use.
vfs_conf=/etc/osvbng/host-vfs.conf
vfs_unit=/etc/systemd/system/osvbng-host-vfs.service
if [ ${#vfs[@]} -gt 0 ]; then
  say "Virtual functions"
  mkdir -p /etc/osvbng
  for entry in "${vfs[@]}"; do
    interface=${entry%%=*} count=${entry#*=}
    file=/sys/class/net/$interface/device/sriov_numvfs
    [ -e "$file" ] || die "--vfs $entry: $interface offers no virtual functions"
    case $count in '' | *[!0-9]*) die "--vfs $entry: not a count" ;; esac
    if [ "$(cat "$file")" != "$count" ]; then
      echo 0 > "$file"
      echo "$count" > "$file"
    fi
    touch "$vfs_conf"
    sed -i "/^$(readlink -f "/sys/class/net/$interface/device" | xargs basename) /d" "$vfs_conf"
    echo "$(readlink -f "/sys/class/net/$interface/device" | xargs basename) $count" >> "$vfs_conf"
    echo "$interface has $count virtual functions"
  done
  cat > "$vfs_unit" <<'EOF'
[Unit]
Description=The virtual functions an osvbng VM is given (deploy/host/debian.sh)
Before=libvirtd.service libvirt-guests.service
After=systemd-modules-load.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/sh -c 'while read -r device count; do f=/sys/bus/pci/devices/$device/sriov_numvfs; [ "$(cat "$f")" = "$count" ] || echo "$count" > "$f"; done < /etc/osvbng/host-vfs.conf'

[Install]
WantedBy=multi-user.target
EOF
  systemctl daemon-reload
  systemctl enable osvbng-host-vfs.service > /dev/null 2>&1
fi

say "Devices"
"$osvbng" vm devices
if [ ${#devices[@]} -eq 0 ]; then
  chosen=""
  ask chosen "The devices for the VM, by address, separated by spaces"
  read -r -a devices <<< "$chosen"
fi
keep devices "${devices[*]}"
device_flags=()
for device in "${devices[@]}"; do device_flags+=(--device "$device"); done

say "CPUs and memory"
proposal=$("$osvbng" vm cpus "${device_flags[@]}" ${vcpus:+--count "$vcpus"})
node=${proposal%% *} node=${node#node=}
if [ -z "$cpus" ]; then
  echo "beside those devices: $proposal"
  ask cpus "The host CPUs the VM is pinned to" "${proposal#*cpus=}"
fi
ask memory "The VM's memory in GB" 16
keep cpus "$cpus"
keep memory "$memory"

say "Management bridge"
ask bridge "The bridge the VM's management interface joins" br0
keep bridge "$bridge"
if [ -e "/sys/class/net/$bridge/bridge" ]; then
  echo "$bridge exists"
else
  ask port "No bridge $bridge. The host interface to make it on"
  [ -e "/sys/class/net/$port" ] || die "no interface $port"
  ask address "The host's own address on $bridge, as address/prefix, or dhcp" dhcp
  [ "$address" = dhcp ] || ask gateway "Its default gateway"
  keep port "$port"
  keep address "$address"
  keep gateway "$gateway"
  if systemctl is-active --quiet systemd-networkd; then
    printf '[NetDev]\nName=%s\nKind=bridge\n' "$bridge" > "/etc/systemd/network/05-$bridge.netdev"
    printf '[Match]\nName=%s\n\n[Network]\nBridge=%s\n' "$port" "$bridge" > "/etc/systemd/network/05-$bridge-port.network"
    if [ "$address" = dhcp ]; then
      printf '[Match]\nName=%s\n\n[Network]\nDHCP=yes\n' "$bridge" > "/etc/systemd/network/05-$bridge.network"
    else
      printf '[Match]\nName=%s\n\n[Network]\nAddress=%s\nGateway=%s\n' "$bridge" "$address" "$gateway" > "/etc/systemd/network/05-$bridge.network"
    fi
    echo "written for systemd-networkd, under /etc/systemd/network/05-$bridge*"
  elif [ -e /etc/network/interfaces ] && command -v ifup > /dev/null; then
    dpkg -s bridge-utils > /dev/null 2>&1 || DEBIAN_FRONTEND=noninteractive apt-get install -y bridge-utils
    mkdir -p /etc/network/interfaces.d
    {
      echo "auto $bridge"
      if [ "$address" = dhcp ]; then
        echo "iface $bridge inet dhcp"
      else
        printf 'iface %s inet static\n    address %s\n    gateway %s\n' "$bridge" "$address" "$gateway"
      fi
      echo "    bridge_ports $port"
    } > "/etc/network/interfaces.d/$bridge"
    grep -qE "^(auto|allow-hotplug|iface) $port( |\$)" /etc/network/interfaces &&
      echo "debian.sh: /etc/network/interfaces still configures $port: remove its lines, the address is $bridge's now" >&2
    echo "written for ifupdown, as /etc/network/interfaces.d/$bridge"
  else
    die "this host's network is neither systemd-networkd's nor ifupdown's: make the bridge $bridge yourself and run this again"
  fi
  # Moving the host's address onto a bridge under a login would end it,
  # so the bridge comes up with the reboot.
  need_reboot="the bridge $bridge is configured and comes up at the reboot"
fi

case $pagesize in
  1G) pages=$memory ;;
  2M) pages=$((memory * 512)) ;;
  *) die "--hugepage-size $pagesize: 1G or 2M" ;;
esac
if [ "$prepare" = 1 ]; then
  say "The host's kernel settings"
  # The pages are reserved on the devices' node: the VM's memory is
  # taken from there, and pages shared out over every node leave it
  # short.
  # A count the host already asks for by sysctl is in pages of the
  # host's default size, which this leaves as it is; it is said, since
  # those pages are memory the VM cannot have.
  if grep -rqsE '^\s*vm\.nr_hugepages' /etc/sysctl.conf /etc/sysctl.d/; then
    echo "debian.sh: this host also reserves hugepages by sysctl (vm.nr_hugepages): they come out of the same memory" >&2
  fi
  prepared=$("$osvbng" host prepare --cpus "$cpus" --hugepage-size "$pagesize" --hugepages "$pages" --hugepage-node "$node" --iommu)
  echo "$prepared"

  # libvirt gives a guest pages of a size from a hugetlbfs mounted for
  # that size, and a host has one for its default size alone. The
  # host's default is left as it is, so pages of 1G get a mount of
  # their own, and libvirt, which reads the mounts when it starts, is
  # started again.
  if [ "$pagesize" = 1G ] && ! grep -qE '^\S+ \S+ hugetlbfs \S*pagesize=1(G|024M)' /proc/mounts; then
    cat > '/etc/systemd/system/dev-hugepages1G.mount' <<'EOF'
[Unit]
Description=1G hugepages for an osvbng VM (deploy/host/debian.sh)
Before=libvirtd.service virtqemud.service libvirt-guests.service

[Mount]
What=hugetlbfs
Where=/dev/hugepages1G
Type=hugetlbfs
Options=pagesize=1G

[Install]
WantedBy=multi-user.target
EOF
    systemctl daemon-reload
    systemctl enable --now dev-hugepages1G.mount > /dev/null 2>&1
    systemctl try-restart libvirtd.service virtqemud.service 2> /dev/null || true
    echo "1G hugepages are mounted at /dev/hugepages1G"
  fi

  # What the kernel does to memory behind a guest's back, turned off
  # now and at each boot: transparent hugepages compact it, KSM scans
  # it to merge it, NUMA balancing moves it between nodes. Each stalls
  # a dataplane that polls.
  echo "kernel.numa_balancing = 0" > /etc/sysctl.d/90-osvbng-host.conf
  sysctl -q -p /etc/sysctl.d/90-osvbng-host.conf
  cat > /etc/systemd/system/osvbng-host-memory.service <<'EOF'
[Unit]
Description=Memory housekeeping kept off an osvbng VM (deploy/host/debian.sh)
Before=libvirtd.service libvirt-guests.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/sh -c 'echo never > /sys/kernel/mm/transparent_hugepage/enabled; echo never > /sys/kernel/mm/transparent_hugepage/defrag; [ ! -e /sys/kernel/mm/ksm/run ] || echo 0 > /sys/kernel/mm/ksm/run'

[Install]
WantedBy=multi-user.target
EOF
  systemctl daemon-reload
  systemctl enable --now osvbng-host-memory.service > /dev/null 2>&1
  echo "transparent hugepages, KSM and NUMA balancing are off, now and at boot"

  # irqbalance moves interrupts at run time, whatever the kernel was
  # booted with, so it is told the VM's CPUs are not its to use.
  if systemctl is-active --quiet irqbalance 2> /dev/null && [ -e /etc/default/irqbalance ]; then
    sed -i '/^IRQBALANCE_BANNED_CPULIST=/d' /etc/default/irqbalance
    echo "IRQBALANCE_BANNED_CPULIST=$cpus" >> /etc/default/irqbalance
    systemctl restart irqbalance
    echo "irqbalance leaves CPUs $cpus alone"
  fi
  # The command says when the running kernel was started without what
  # it wrote: CPUs that were kept from the host already say nothing of
  # the hugepages.
  case $prepared in
    *"Reboot this host"*) need_reboot=${need_reboot:-"the kernel's settings take a reboot"} ;;
  esac
fi

# The VM's own answers are asked before a reboot, so the run after it
# asks nothing.
say "The VM"
ask name "The VM's name" bng1
ask image "The release's VM image, a qcow2 file"
ask key "The public key for the VM's osvbng user" "$(ls /root/.ssh/*.pub 2> /dev/null | head -1)"
[ -r "$image" ] || die "no image $image"
[ -r "$key" ] || die "no public key $key"
keep name "$name"
keep image "$(readlink -f "$image")"
keep key "$(readlink -f "$key")"

if [ -n "${need_reboot:-}" ]; then
  say "Reboot"
  echo "$need_reboot. Run this script again afterwards, and it makes the VM."
  if [ "$reboot_ok" = 1 ] && confirm "Reboot now?"; then
    systemctl reboot
  fi
  exit 0
fi

if virsh dominfo "$name" > /dev/null 2>&1; then
  echo "the VM $name is there: virsh list --all"
  exit 0
fi
args=(--name "$name" --image "$image" --cpus "$cpus" --memory "$memory" --hugepage-size "$pagesize" --bridge "$bridge" "${device_flags[@]}")
[ -z "$diskdir" ] || args+=(--disk-dir "$diskdir")
"$osvbng" vm check "${args[@]}"
"$osvbng" vm create "${args[@]}" --ssh-key "$key"
