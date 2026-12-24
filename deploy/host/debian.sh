#!/bin/bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# A Debian 13 host made ready for an osvbng VM, the VM made, and
# osvbng installed in it as one box. The ports are the operator's to
# name and bind in the configuration, as on every install (ADR 0127)
# (docs/deploy/vm.md, osvbng #890, #897). One file to fetch and run:
# it fetches the osvbng command and the VM image of its release
# itself, asks in dialog boxes on a terminal, and shows what it will
# change before it changes anything. Every answer is also a flag, and
# --yes asks nothing and stops at an answer it lacks.
#
# What is Debian's is here: the packages, the bridge, what makes the
# virtual functions at boot. What is the same on every host is the
# osvbng command's, which this calls: the host's devices and the CPUs
# beside them (osvbng vm devices, cpus), the kernel's settings (osvbng
# host prepare) and the VM (osvbng vm check, create). Another
# distribution is another file beside this one.
#
# OSVBNG names the osvbng command when it is not to be fetched.
#
# The kernel's settings and a new bridge take a reboot. The script
# leaves a unit that runs it again after that reboot, so the VM is
# made without anybody at the terminal; run by hand again, it follows
# that run's log, or says the VM is there. The answers of a run are
# kept in /etc/osvbng/host-setup.conf and are the next run's, so
# nothing is asked twice; a flag still overrides one, and --reset
# forgets them.

set -euo pipefail

repo=https://github.com/veesix-networks/osvbng
answers=/etc/osvbng/host-setup.conf
kept_args=/etc/osvbng/host-setup.args
kept_script=/usr/local/lib/osvbng/host-setup.sh
resume_unit=osvbng-host-setup-resume.service
log=/var/log/osvbng-host-setup.log
orig_args=("$@")

usage() {
  cat <<'EOF'
usage: debian.sh [--yes] [flags]
  --version <x.y.z>       the release to fetch (the latest)
  --image <qcow2>         the release's VM image, when it is not to be fetched
  --name <name>           the VM's name (bng1)
  --ssh-key <file.pub>    the public key for the VM's osvbng user (root's, made if there is none)
  --device <pci>          a NIC or a virtual function for the VM; repeat for each
  --vfs <interface>=<n>   make n virtual functions on a NIC, now and at every boot; repeat
  --vcpus <n>             how many CPUs beside the NICs the VM takes (all but the host's)
  --cpus <list>           or the host CPUs themselves
  --memory <GB>           the VM's memory (what is free on the NICs' NUMA node, less 8 GB)
  --hugepage-size 1G|2M   the size of the pages its memory is on (1G)
  --disk-dir <dir>        where the VM's disk is made (/var/lib/libvirt/images)
  --bridge <name>         the bridge the VM's management interface joins; virbr0 is
                          libvirt's private network, which this starts
  --bridge-port <iface>   make the bridge on this interface when it does not exist
  --bridge-address <cidr>|dhcp   the host's own address on a bridge this makes
  --bridge-gateway <ip>   and its default gateway, with a static address
  --yes                   ask nothing; stop where an answer is missing
  --reset                 forget the answers of earlier runs
  --no-reboot             never reboot; say when one is needed and stop
  --no-host-prepare       leave the kernel's settings alone: something else prepares this
                          host, and osvbng vm check says what it lacks
  --no-install            stop when the VM runs: osvbng is installed in it by hand
EOF
}

yes=0 reboot_ok=1 prepare=1 install=1 reset=0 pagesize=1G diskdir="" image="" name="" key="" cpus="" vcpus="" memory="" bridge="" port="" address="" gateway="" version="" login_user=""
devices=() vfs=()
while [ $# -gt 0 ]; do
  case $1 in
    --yes) yes=1; shift; continue ;;
    --reset) reset=1; shift; continue ;;
    --no-reboot) reboot_ok=0; shift; continue ;;
    --no-host-prepare) prepare=0; shift; continue ;;
    --no-install) install=0; shift; continue ;;
    -h | --help) usage; exit 0 ;;
  esac
  [ $# -ge 2 ] || { usage >&2; exit 2; }
  case $1 in
    --version) version=${2#v} ;;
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

say() { printf '\n== %s\n' "$*"; }
die() { echo "debian.sh: $*" >&2; exit 1; }

[ "$(id -u)" = 0 ] || die "run as root"
. /etc/os-release
[ "${ID:-}" = debian ] || die "this is the script for Debian; this host is ${ID:-unknown}"
[ "${VERSION_ID:-}" = 13 ] || echo "debian.sh: tested on Debian 13 only; this is ${VERSION_ID:-unknown}" >&2

# The run a reboot left to finish is followed, not started beside.
if [ -z "${OSVBNG_RESUMED:-}" ] && systemctl is-active --quiet "$resume_unit" 2> /dev/null; then
  echo "The run that the reboot continued is still working. Its log, until it ends:"
  tail -n +1 -f --pid="$(systemctl show -p MainPID --value "$resume_unit")" "$log" || true
  exit 0
fi
systemctl disable "$resume_unit" > /dev/null 2>&1 || true

# What a login on this host is shown about the install: that it is
# carrying on after its reboot, then how it ended. The run after the
# reboot has no terminal, so without this its last lines would be in a
# log nobody knows to read.
notice=/etc/motd.d/osvbng-host-setup
tell() {
  mkdir -p /etc/motd.d
  printf '%s\n' "" "$@" "" > "$notice"
}
if [ -n "${OSVBNG_RESUMED:-}" ]; then
  trap 'rc=$?; [ "$rc" = 0 ] || tell "osvbng: the install stopped with an error after the reboot." "Read $log, then run the host script again: it carries on from where it stopped."' EXIT
else
  rm -f "$notice"
fi

# What an earlier run was told. Each line is one answer, read as text
# and never run.
[ "$reset" = 0 ] || rm -f "$answers" "$kept_args"
saved() { [ -r "$answers" ] && sed -n "s/^$1=//p" "$answers" | tail -1; }
keep() {
  mkdir -p /etc/osvbng
  touch "$answers"
  sed -i "/^$1=/d" "$answers"
  echo "$1=$2" >> "$answers"
}
for var in version image name key cpus memory bridge port address gateway login_user; do
  [ -n "${!var}" ] || printf -v "$var" %s "$(saved "$var")"
done
if [ ${#devices[@]} -eq 0 ] && [ -n "$(saved devices)" ]; then
  read -r -a devices <<< "$(saved devices)"
fi

# Dialog boxes are for a person at a terminal. A script piped to bash
# has the pipe as its input, so the terminal is taken back for them.
tui=0
if [ "$yes" = 0 ]; then
  if ! [ -t 0 ] && (: < /dev/tty) 2> /dev/null; then exec < /dev/tty; fi
  [ -t 0 ] && tui=1
fi
box() { whiptail --title "osvbng on KVM" "$@" 3>&1 1>&2 2>&3; }

# ask <variable> <question> [<default>]: the variable keeps what a flag
# or an earlier run gave it; otherwise the answer, or the default on an
# empty one.
ask() {
  local var=$1 question=$2 default=${3:-} answer
  [ -n "${!var}" ] && return
  if [ "$yes" = 1 ]; then
    [ -n "$default" ] || die "$question: no answer, and --yes asks none"
    printf -v "$var" %s "$default"
    return
  fi
  if [ "$tui" = 1 ]; then
    answer=$(box --inputbox "$question" 10 72 "$default") || die "stopped at: $question"
  else
    read -r -p "$question${default:+ [$default]}: " answer
  fi
  printf -v "$var" %s "${answer:-$default}"
  [ -n "${!var}" ] || die "$question: no answer"
}

confirm() {
  [ "$yes" = 1 ] && return 0
  if [ "$tui" = 1 ]; then
    box --yesno "$1" "${2:-10}" 72
    return
  fi
  local answer
  read -r -p "$1 [Y/n]: " answer
  [ -z "$answer" ] || [ "${answer,,}" = y ] || [ "${answer,,}" = yes ]
}

# offer: a question whose answer is no unless it is given: --yes and
# an empty line both decline.
offer() {
  [ "$yes" = 1 ] && return 1
  if [ "$tui" = 1 ]; then
    box --defaultno --yesno "$1" 10 72
    return
  fi
  local answer
  read -r -p "$1 [y/N]: " answer
  [ "${answer,,}" = y ] || [ "${answer,,}" = yes ]
}

say "Packages"
packages=(qemu-system-x86 libvirt-daemon-system virtinst whiptail pciutils curl openssh-client)
missing=()
for package in "${packages[@]}"; do
  dpkg -s "$package" > /dev/null 2>&1 || missing+=("$package")
done
if [ ${#missing[@]} -gt 0 ]; then
  echo "installing ${missing[*]}"
  apt-get update
  DEBIAN_FRONTEND=noninteractive apt-get install -y "${missing[@]}"
else
  echo "KVM, libvirt and the tools this uses are installed"
fi

# The release this installs: the one named, or the latest there is.
# Asked of GitHub only when something is to be fetched.
release() {
  [ -n "$version" ] && return
  version=$(curl -fsSLI -o /dev/null -w '%{url_effective}' "$repo/releases/latest" | sed -n 's|.*/tag/v||p')
  [ -n "$version" ] || die "could not tell the latest release from $repo/releases/latest: name one with --version"
}
# fetch <asset> <directory>: a release's file and its checksum, checked.
fetch() {
  local asset=$1 dir=$2
  mkdir -p "$dir"
  echo "fetching $asset"
  curl -fL --retry 3 --progress-bar -o "$dir/$asset.part" "$repo/releases/download/v$version/$asset"
  curl -fsSL --retry 3 -o "$dir/$asset.sha256" "$repo/releases/download/v$version/$asset.sha256"
  [ "$(sha256sum "$dir/$asset.part" | cut -d' ' -f1)" = "$(cut -d' ' -f1 "$dir/$asset.sha256")" ] ||
    die "$asset does not match its checksum: fetch it again"
  mv "$dir/$asset.part" "$dir/$asset"
  rm -f "$dir/$asset.sha256"
}

say "The osvbng command"
osvbng=${OSVBNG:-osvbng}
if command -v "$osvbng" > /dev/null; then
  echo "$(command -v "$osvbng") is here"
else
  [ -z "${OSVBNG:-}" ] || die "no osvbng command at $OSVBNG"
  release
  fetch "osvbng-$version-linux-amd64" /usr/local/lib/osvbng
  install -m 0755 "/usr/local/lib/osvbng/osvbng-$version-linux-amd64" /usr/local/bin/osvbng
  rm -f "/usr/local/lib/osvbng/osvbng-$version-linux-amd64"
  osvbng=/usr/local/bin/osvbng
  echo "osvbng $version is installed as $osvbng"
fi

say "This host"
report=$("$osvbng" host report)
echo "$report"
if systemctl is-active --quiet irqbalance 2> /dev/null; then
  echo "irqbalance: running: it is told to leave the VM's CPUs alone"
else
  echo "irqbalance: not running"
fi
if [ "$tui" = 1 ]; then
  box --msgbox "This sets the host up for an osvbng VM, makes the VM, and installs osvbng in it. Nothing is changed before you confirm a summary.

This host:

$report" 26 78 || die "stopped"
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

# The NICs to choose from: the ports the dataplane can drive that the
# host is not using itself, each by its model. A port's virtual
# functions are a count on its row, and one of them is offered once the
# port is chosen.
say "Devices"
model() {
  lspci -s "$1" 2> /dev/null | sed -e 's/^[^ ]* [^:]*: //' -e 's/ (rev [0-9a-f]*)$//' \
    -e 's/ Corporation//; s/ Technologies//; s/ Inc\.//; s/Ethernet Controller //; s/ Family//' | cut -c1-40
}
dataplane_driver() { case $1 in mlx5_core | i40e | ixgbe | ice) return 0 ;; esac; return 1; }
table=$("$osvbng" vm devices | tail -n +2)
ports=()
while read -r addr iface driver numa link vfcount parent used; do
  [ -n "$addr" ] || continue
  [ "$parent" = - ] && [ "$used" = false ] && dataplane_driver "$driver" || continue
  ports+=("$addr|$iface|$numa|$link|${vfcount%%/*}|$(model "$addr")")
done <<< "$table"
if [ ${#ports[@]} -eq 0 ]; then
  # No card this knows: every port the host does not use is offered,
  # and osvbng vm check says what the dataplane makes of the choice.
  while read -r addr iface driver numa link vfcount parent used; do
    [ -n "$addr" ] && [ "$parent" = - ] && [ "$used" = false ] || continue
    ports+=("$addr|$iface|$numa|$link|${vfcount%%/*}|$(model "$addr")")
  done <<< "$table"
fi
# first_vf <port>: the port's first virtual function.
first_vf() { awk -v p="$1" '$7 == p { print $1; exit }' <<< "$table"; }
if [ ${#devices[@]} -eq 0 ]; then
  [ ${#ports[@]} -gt 0 ] || die "this host has no NIC but the one it uses itself"
  printf '%-14s%-12s%-6s%-6s%-5s%s\n' address interface node link vfs model
  for p in "${ports[@]}"; do
    IFS='|' read -r addr iface numa link nvfs what <<< "$p"
    printf '%-14s%-12s%-6s%-6s%-5s%s\n' "$addr" "$iface" "$numa" "$link" "$nvfs" "$what"
  done
  if [ "$tui" = 1 ]; then
    items=()
    for p in "${ports[@]}"; do
      IFS='|' read -r addr iface numa link nvfs what <<< "$p"
      items+=("$addr" "$what, $iface, link $link" OFF)
    done
    chosen=$(box --checklist "The NICs the VM is given: at least one towards the subscribers and one towards the network. Space selects, Enter confirms." 20 78 10 "${items[@]}") || die "stopped at the NICs"
    chosen=${chosen//\"/}
  else
    chosen=""
    ask chosen "The NICs for the VM, by address, separated by spaces"
  fi
  [ -n "$chosen" ] || die "no NIC was chosen"
  for addr in $chosen; do
    nvfs=0
    for p in "${ports[@]}"; do
      [ "${p%%|*}" = "$addr" ] && IFS='|' read -r _ _ _ _ nvfs _ <<< "$p"
    done
    if [ "${nvfs:-0}" -gt 0 ] && offer "$addr has $nvfs virtual functions. The VM is given the whole port, and they go. Give it one virtual function instead?"; then
      addr=$(first_vf "$addr")
    fi
    devices+=("$addr")
  done
fi
keep devices "${devices[*]}"
device_flags=()
for device in "${devices[@]}"; do device_flags+=(--device "$device"); done
echo "for the VM: ${devices[*]}"

say "CPUs and memory"
if [ -z "$cpus" ]; then
  proposal=$("$osvbng" vm cpus "${device_flags[@]}")
  all=${proposal#*cpus=}
  count=$(tr ',' '\n' <<< "$all" | awk -F- '{ n += ($2 == "" ? 1 : $2 - $1 + 1) } END { print n }')
  # The VM takes every CPU beside its NICs but the host's. The command
  # has already kept core 0 back. On a host of one NUMA node that is
  # all the host would have, so a second core is left to it where
  # there are eight or more; a host of several nodes has the others.
  threads=$(tr ',-' '  ' < /sys/devices/system/cpu/cpu0/topology/thread_siblings_list | wc -w)
  nodes=$(ls -d /sys/devices/system/node/node[0-9]* 2> /dev/null | wc -l || true)
  default=$count
  if [ "$nodes" -le 1 ] && [ $((count / threads + 1)) -ge 8 ]; then
    default=$((count - threads))
  fi
  echo "beside those NICs: $proposal"
  ask vcpus "How many CPUs the VM takes, of the $count beside its NICs. They are kept from the host, as whole cores" "$default"
  # Whole cores, lowest first, each with every thread it has: the
  # count cut straight off the list would take both threads of some
  # cores and one of others.
  picked=" "
  for cpu in $(tr ',' '\n' <<< "$all" | awk -F- '{ for (c = $1; c <= ($2 == "" ? $1 : $2); c++) print c }'); do
    [ "$(wc -w <<< "$picked")" -lt "$vcpus" ] || break
    case $picked in *" $cpu "*) continue ;; esac
    for thread in $(tr ',-' '  ' < "/sys/devices/system/cpu/cpu$cpu/topology/thread_siblings_list"); do
      case $picked in *" $thread "*) ;; *) picked+="$thread " ;; esac
    done
  done
  cpus=$(tr ' ' '\n' <<< "$picked" | grep . | sort -n | awk '
    NR == 1 { first = last = $1; next }
    $1 == last + 1 { last = $1; next }
    { printf "%s%s", sep, (first == last ? first : first "-" last); sep = ","; first = last = $1 }
    END { printf "%s%s\n", sep, (first == last ? first : first "-" last) }')
else
  proposal=$("$osvbng" vm cpus "${device_flags[@]}")
fi
node=${proposal%% *} node=${node#node=}
# The VM takes the memory free on its node, the page cache counted as
# free since it is given up when asked for, with what an earlier run
# reserved there as 1G pages, less 8 GB left to the host (4 GB on a
# host of under 32 GB), and never less than 4 GB.
node_free=$(awk '$3 == "MemFree:" || $3 == "FilePages:" { kb += $4 } END { print int(kb / 1048576) }' "/sys/devices/system/node/node$node/meminfo" 2> /dev/null || echo 0)
node_pages=$(cat "/sys/devices/system/node/node$node/hugepages/hugepages-1048576kB/free_hugepages" 2> /dev/null || echo 0)
host_total=$(awk '$1 == "MemTotal:" { print int($2 / 1048576) }' /proc/meminfo)
reserve=$((host_total < 32 ? 4 : 8))
default=$((${node_free:-0} + node_pages - reserve))
[ "$default" -ge 4 ] || default=4
ask memory "The VM's memory in GB, of the $((${node_free:-0} + node_pages)) GB free on NUMA node $node" "$default"
keep cpus "$cpus"
keep memory "$memory"
echo "CPUs $cpus on NUMA node $node, $memory GB"

# The VM's management interface joins a bridge: one that is there, one
# made on the host's own interface, or libvirt's private network.
say "Management network"
uplink=$(ip -4 route show default | awk '{ for (i = 1; i < NF; i++) if ($i == "dev") { print $(i + 1); exit } }')
uplink_address=$([ -z "$uplink" ] || ip -4 -o addr show dev "$uplink" scope global | awk '{ print $4; exit }')
uplink_gateway=$(ip -4 route show default | awk '{ for (i = 1; i < NF; i++) if ($i == "via") { print $(i + 1); exit } }')
uplink_dynamic=$([ -z "$uplink" ] || ip -4 -o addr show dev "$uplink" scope global | grep -c dynamic || true)
if [ -z "$bridge" ] && [ "$tui" = 1 ]; then
  items=()
  for b in /sys/class/net/*/bridge; do
    [ -e "$b" ] || continue
    b=$(basename "$(dirname "$b")")
    case $b in virbr* | docker* | br-*) continue ;; esac
    items+=("$b" "The bridge $b, which is there")
  done
  if [ -n "$uplink" ] && [ ! -e "/sys/class/net/$uplink/bridge" ]; then
    items+=(br0 "This host's network, by a new bridge on $uplink")
  fi
  items+=(virbr0 "A private network, reached from this host only")
  bridge=$(box --menu "The network the VM's management interface is on. It takes its address there by DHCP.

A new bridge on $uplink takes over this host's address there (${uplink_address:-none}); that happens at the reboot, and is shown in the summary first." 18 78 5 "${items[@]}") || die "stopped at the management network"
fi
ask bridge "The bridge the VM's management interface joins" br0
keep bridge "$bridge"
if [ -e "/sys/class/net/$bridge/bridge" ]; then
  echo "$bridge exists"
elif [ "$bridge" = virbr0 ]; then
  # libvirt's own network, which a fresh install defines and leaves
  # stopped.
  virsh net-info default > /dev/null 2>&1 || virsh net-define /usr/share/libvirt/networks/default.xml > /dev/null
  virsh net-start default > /dev/null
  virsh net-autostart default > /dev/null
  echo "libvirt's private network is started, now and at boot"
else
  # The host's own interface and its present address are the defaults:
  # a host with one network keeps what it has, on the bridge.
  default_address=dhcp
  [ "${uplink_dynamic:-0}" != 0 ] || default_address=${uplink_address:-dhcp}
  if [ "$tui" = 1 ] && [ -z "$port" ] && [ -n "$uplink" ]; then
    port=$uplink
    [ -n "$address" ] || address=$default_address
    [ "$address" = dhcp ] || [ -n "$gateway" ] || gateway=$uplink_gateway
  fi
  ask port "No bridge $bridge. The host interface to make it on" "$uplink"
  [ -e "/sys/class/net/$port" ] || die "no interface $port"
  [ "$port" = "$uplink" ] || default_address=dhcp
  ask address "The host's own address on $bridge, as address/prefix, or dhcp" "$default_address"
  # A gateway is the bridge's only on the interface the host's default
  # route uses: on another it would be a second default route.
  if [ "$address" != dhcp ] && [ "$port" = "$uplink" ]; then
    ask gateway "Its default gateway" "$uplink_gateway"
  fi
  keep port "$port"
  keep address "$address"
  keep gateway "$gateway"
  new_bridge=1
fi

case $pagesize in
  1G) pages=$memory ;;
  2M) pages=$((memory * 512)) ;;
  *) die "--hugepage-size $pagesize: 1G or 2M" ;;
esac

ask name "The VM's name" bng1
keep name "$name"

# The key the VM's osvbng user takes, and this script logs in with to
# install osvbng there: root's first, made when root has none.
# Whoever reaches this host by SSH reaches the VM the same way: the
# keys authorised for root and for the user who ran this are added to
# the VM's, unless a key was named for it.
[ -n "$login_user" ] || login_user=${SUDO_USER:-}
keep login_user "$login_user"
[ -n "$key" ] || keep host_keys yes
if [ -z "$key" ]; then
  key=$(ls /root/.ssh/*.pub 2> /dev/null | head -1 || true)
  if [ -z "$key" ]; then
    mkdir -p -m 0700 /root/.ssh
    ssh-keygen -q -t ed25519 -N "" -f /root/.ssh/id_ed25519
    key=/root/.ssh/id_ed25519.pub
    echo "root had no SSH key: made $key"
  fi
fi
[ -r "$key" ] || die "no public key $key"
keep key "$(readlink -f "$key")"

if [ -z "$image" ]; then
  release
  image=${diskdir:-/var/lib/libvirt/images}/osvbng-$version-debian13-amd64.qcow2
  keep version "$version"
fi

if virsh dominfo "$name" > /dev/null 2>&1; then
  vm_there=1
else
  say "Summary"
  summary="The VM $name: CPUs $cpus of NUMA node $node, $memory GB, NICs ${devices[*]}, management on $bridge."
  [ -r "$image" ] && summary+="
Its image: $image" || summary+="
Its image is fetched: osvbng $version, about 900 MB."
  changes=""
  [ "$prepare" = 0 ] || changes+="
 - CPUs $cpus are kept from the host, and $memory GB reserved as $pagesize hugepages on node $node
 - the IOMMU is turned on; transparent hugepages, KSM and NUMA balancing are turned off"
  [ -z "${new_bridge:-}" ] || changes+="
 - the bridge $bridge is made on $port, and this host's address there becomes $address"
  [ -z "$changes" ] || summary+="

On this host:$changes

A reboot follows where the kernel's settings or the bridge need one, and the rest is done after it without anybody here."
  [ "$install" = 0 ] || summary+="

osvbng is then installed in the VM as one box. Its ports are yours to name and bind afterwards."
  echo "$summary"
  confirm "$summary

Go ahead?" 28 || die "stopped at the summary; nothing was changed"
fi

if [ -n "${new_bridge:-}" ]; then
  say "Management bridge"
  # The bridge takes the interface's MAC, so whatever knows this host
  # by it (a DHCP reservation, a switch port) still does.
  port_mac=$(cat "/sys/class/net/$port/address")
  dns=$(awk '$1 == "nameserver" && $2 !~ /^127\./ { print $2 }' /etc/resolv.conf 2> /dev/null | head -3)
  if systemctl is-active --quiet systemd-networkd; then
    printf '[NetDev]\nName=%s\nKind=bridge\nMACAddress=%s\n' "$bridge" "$port_mac" > "/etc/systemd/network/05-$bridge.netdev"
    printf '[Match]\nName=%s\n\n[Network]\nBridge=%s\n' "$port" "$bridge" > "/etc/systemd/network/05-$bridge-port.network"
    {
      printf '[Match]\nName=%s\n\n[Network]\n' "$bridge"
      if [ "$address" = dhcp ]; then
        echo "DHCP=yes"
      else
        echo "Address=$address"
        [ -z "$gateway" ] || echo "Gateway=$gateway"
        for server in $dns; do echo "DNS=$server"; done
      fi
    } > "/etc/systemd/network/05-$bridge.network"
    echo "written for systemd-networkd, under /etc/systemd/network/05-$bridge*"
  elif [ -e /etc/network/interfaces ] && command -v ifup > /dev/null; then
    dpkg -s bridge-utils > /dev/null 2>&1 || { apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y bridge-utils; }
    mkdir -p /etc/network/interfaces.d
    {
      echo "auto $bridge"
      if [ "$address" = dhcp ]; then
        echo "iface $bridge inet dhcp"
      else
        printf 'iface %s inet static\n    address %s\n' "$bridge" "$address"
        [ -z "$gateway" ] || echo "    gateway $gateway"
      fi
      echo "    bridge_ports $port"
      echo "    bridge_hw $port_mac"
    } > "/etc/network/interfaces.d/$bridge"
    # The interface's own lines would give its address twice: they are
    # the bridge's now.
    if grep -qE "^(auto|allow-hotplug|iface) $port( |\$)" /etc/network/interfaces; then
      cp -n /etc/network/interfaces /etc/network/interfaces.before-osvbng
      sed -i -E "/^(auto|allow-hotplug) $port( |\$)/d; /^iface $port( |\$)/,/^(auto|allow-hotplug|iface|source|\$)/{/^iface $port( |\$)/d; /^[[:space:]]/d}" /etc/network/interfaces
      echo "the lines for $port are out of /etc/network/interfaces, which is kept as interfaces.before-osvbng"
    fi
    grep -qE '^source(-directory)? .*interfaces\.d' /etc/network/interfaces || echo "source /etc/network/interfaces.d/*" >> /etc/network/interfaces
    echo "written for ifupdown, as /etc/network/interfaces.d/$bridge"
  else
    die "this host's network is neither systemd-networkd's nor ifupdown's: make the bridge $bridge yourself and run this again"
  fi
  # Moving the host's address onto a bridge under a login would end it,
  # so the bridge comes up with the reboot.
  need_reboot="the bridge $bridge is configured and comes up at the reboot"
fi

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

# The image is fetched before a reboot, so the run after it needs
# nothing from outside.
if [ -z "${vm_there:-}" ] && [ ! -r "$image" ]; then
  say "The VM image"
  [ -n "$version" ] || die "no image $image"
  fetch "$(basename "$image")" "$(dirname "$image")"
fi
keep image "$(readlink -f "$image" 2> /dev/null || echo "$image")"

if [ -n "${need_reboot:-}" ]; then
  say "Reboot"
  # What runs this again after the reboot: a copy of this file with
  # this run's flags, once.
  if [ -f "$0" ]; then
    install -D -m 0755 "$0" "$kept_script"
    printf '%s\n' "${orig_args[@]}" | grep -vxE -e '--yes|--reset|' > "$kept_args" || true
    cat > "/etc/systemd/system/$resume_unit" <<EOF
[Unit]
Description=The osvbng host setup, continued after its reboot (deploy/host/debian.sh)
After=network-online.target libvirtd.service
Wants=network-online.target

[Service]
Type=oneshot
Environment=HOME=/root OSVBNG_RESUMED=1 ${OSVBNG:+OSVBNG=$OSVBNG}
ExecStart=/bin/bash -c 'systemctl disable $resume_unit; mapfile -t args < $kept_args; exec /bin/bash $kept_script --yes "\$\${args[@]}"'
StandardOutput=append:$log
StandardError=append:$log

[Install]
WantedBy=multi-user.target
EOF
    systemctl daemon-reload
    systemctl enable "$resume_unit" > /dev/null 2>&1
    after="After it the VM is made and osvbng installed in it with nobody here. Log in to this host again and it says how that went."
    tell "osvbng: the install is carrying on after the reboot. It takes a few minutes." "Watch it:  sudo tail -f $log"
  else
    after="Run this script again afterwards, and it makes the VM."
  fi
  echo "$need_reboot. $after"
  if [ "$reboot_ok" = 1 ] && confirm "$need_reboot. $after

Reboot now?" 14; then
    systemctl reboot
  fi
  exit 0
fi

if [ -z "${vm_there:-}" ]; then
  say "The VM"
  args=(--name "$name" --image "$image" --cpus "$cpus" --memory "$memory" --hugepage-size "$pagesize" --bridge "$bridge" "${device_flags[@]}")
  [ -z "$diskdir" ] || args+=(--disk-dir "$diskdir")
  "$osvbng" vm check "${args[@]}"
  "$osvbng" vm create "${args[@]}" --ssh-key "$key"
else
  echo "the VM $name is there: virsh list --all"
fi
[ "$install" = 1 ] || exit 0

# osvbng in the VM, as one box: what the guide's reader did by hand at
# the VM's own prompt. It is done over SSH with the key the VM was
# given, so a key whose private half is not here leaves it to its
# owner.
say "osvbng in the VM"
identity=${key%.pub}
if [ ! -r "$identity" ] || [ "$identity" = "$key" ]; then
  echo "the private half of $key is not on this host: log in to the VM with it and run: sudo osvbng install"
  exit 0
fi
mac=$(virsh domiflist "$name" | awk -v b="$bridge" '$3 == b { print $5; exit }')
[ -n "$mac" ] || die "the VM $name has no interface on $bridge"
# The VM's address: the lease libvirt's own network gave its MAC, or,
# on any other bridge, the address the VM printed on its console when
# it came up.
vm_address() {
  if [ "$bridge" = virbr0 ]; then
    virsh net-dhcp-leases default --mac "$mac" | awk '$5 ~ /\// { sub(/\/.*/, "", $5); print $5; exit }'
  else
    grep -i "$mac" "/var/log/libvirt/qemu/$name-console.log" 2> /dev/null |
      grep -oE '\b[0-9]{1,3}(\.[0-9]{1,3}){3}\b' | grep -vE '^255\.|\.255$|^0\.' | head -1
  fi
}
# wait_for <seconds> <what> <command...>: until the command succeeds.
wait_for() {
  local deadline=$((SECONDS + $1)) what=$2
  shift 2
  until "$@" 2> /dev/null; do
    [ "$SECONDS" -lt "$deadline" ] || die "gave up waiting for $what"
    sleep 3
  done
}
have_address() { vm=$(vm_address) && [ -n "$vm" ]; }
echo "waiting for the VM to take an address on $bridge"
wait_for 300 "the VM's address (its console is /var/log/libvirt/qemu/$name-console.log)" have_address
echo "the VM is at $vm"
in_vm() { ssh -i "$identity" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ConnectTimeout=5 -o BatchMode=yes "osvbng@$vm" "$@"; }
wait_for 300 "SSH to the VM" in_vm true
in_vm "cloud-init status --wait" > /dev/null || true

if in_vm "sudo osvbng show /system/state/converged" > /dev/null 2>&1; then
  echo "osvbng is installed there already"
else
  # Every question's default is the one box's.
  # The questions it prints run into its first line of progress, and
  # nobody is answering them here.
  in_vm "printf '\n%.0s' 1 2 3 4 5 6 7 8 9 10 11 12 | sudo osvbng install" | sed 's/^.*\]: //'

  boot=$(in_vm "cat /proc/sys/kernel/random/boot_id")
  echo "rebooting the VM, as the install asks"
  in_vm "sudo systemctl reboot" || true
  rebooted() { [ "$(in_vm "cat /proc/sys/kernel/random/boot_id" 2> /dev/null || echo "$boot")" != "$boot" ]; }
  wait_for 300 "the VM to come back" rebooted
fi
converged() { in_vm "sudo osvbng show /system/state/converged" > /dev/null 2>&1; }
wait_for 180 "osvbng's control plane in the VM" converged

# The ports are not bound here: a port is a name the operator gives
# one or more of these devices, or a sub-interface of one, in the
# configuration.
say "The VM's devices"
# Read from the VM's kernel: the control plane lists a user plane's
# devices only once the configuration names that user plane, which is
# the operator's first commit.
in_vm "sh -s" <<'EOF'
uplink=$(ip -4 route show default | sed -n 's/.* dev \([^ ]*\).*/\1/p' | head -1)
printf '%-14s%-12s%-12s%-19s%s\n' address interface driver mac ""
for d in /sys/class/net/*/device; do
  n=$(basename "$(dirname "$d")")
  a=$(basename "$(readlink -f "$d")")
  case $a in ????:??:??.?) ;; *) continue ;; esac
  note=""
  [ "$n" != "$uplink" ] || note="management"
  printf '%-14s%-12s%-12s%-19s%s\n' "$a" "$n" "$(basename "$(readlink "$d/driver")")" "$(cat "/sys/class/net/$n/address")" "$note"
done
EOF

# The host's own authorised keys, for the VM's osvbng user.
own=""
if [ "$(saved host_keys)" = yes ]; then
  home=$([ -z "$login_user" ] || getent passwd "$login_user" | cut -d: -f6)
  added=$(cat /root/.ssh/authorized_keys ${home:+"$home/.ssh/authorized_keys"} 2> /dev/null | grep -E '^(ssh-|ecdsa-|sk-)' | sort -u || true)
  if [ -n "$added" ] && in_vm 'cat >> ~/.ssh/authorized_keys && sort -u -o ~/.ssh/authorized_keys ~/.ssh/authorized_keys' <<< "$added"; then
    [ "$bridge" = virbr0 ] || own="
              or from your own machine, with the key you reach this host with:  ssh osvbng@$vm"
  fi
fi

say "Done"
done_lines=(
  "osvbng is installed in the VM $name, at $vm. No port is bound yet. Next:"
  "  1. Log in:   sudo ssh -i $identity osvbng@$vm$own"
  "  2. Bind your ports to the VM's devices:  https://docs.osvbng.v6n.io/deploy/vm/#2-bind-the-ports"
  "  3. Configure your subscribers:  https://docs.osvbng.v6n.io/deploy/vm/#3-configure-your-subscribers"
)
printf '%s\n' "${done_lines[@]}"
tell "${done_lines[@]}" "(Shown at each login from $notice: delete it when you have read it.)"
