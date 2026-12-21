# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
A DPDK port on vfio-pci on a host installed from the packages (ADR
0098 point 9, osvbng #549), on the X520 of an osvbng-dut node (ADR
0107, context design/test-hosts.md), run by hw.yml on a nic-x520
runner. The install reboots its host and rewrites its kernel command
line, so the box is the Debian 13 guest of tests/56-host-packages
(tests/lib/host-vm.sh), not the node, with a real function of
the card: the node unit of the Helm charts makes one VF of ens2f0 and
puts it on vfio-pci on the host, and QEMU gives it whole to the guest
behind a virtual IOMMU. In the guest it is an 82599 VF on ixgbevf, as
on any host that holds one.

`osvbng install` there is given the function as its access0, a DPDK
port. It binds nothing itself: it turns the IOMMU on on the kernel
command line and loads vfio-pci at boot, and after the reboot the user
plane's unit binds the port before VPP starts (deploy/deb/
bind-dpdk-ports.sh). bngblaster sits on ens2f1, which the peer node
patches to the far end of ens2f0's cable (tests/lib/peer.sh), and an
IPoE and a PPPoE subscriber come online over the wire. There is no core port: the sessions are established and no
traffic is forwarded beyond the box.

Not proven here: a physical function bound on bare metal (the same
script, a host this project has no Debian 13 on), the i40e and ice
families, and a port the unit refuses on real hardware (a shared IOMMU
group).

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../bngblaster.robot
Resource            ../hw.robot
Resource            ../host.robot

Suite Setup         Deploy Box
Suite Teardown      Destroy Box

*** Variables ***
${lab-name}         osvbng-host-packages-x520
${lab-file}         ${CURDIR}/57-host-packages-x520.clab.yml
${subscribers}      clab-${lab-name}-subscribers
${hw}               ${CURDIR}/../lib/hw-x520.sh
${bundles}          ${HOST_WORK}/bundles
${logical-up}       up-vm-1
# ens2f0, and where its first VF is in the guest: the q35 machine's
# second device slot, after the guest's own NIC (host-vm.sh).
${pf}               0000:37:00.0
${port}             0000:00:03.0
${sessions}         2

*** Test Cases ***
The Installer Prepares The Host For vfio-pci And Binds No Port
    [Documentation]    ADR 0127 point 6: the install names no port and
    ...    binds nothing; the IOMMU is on the kernel command line for
    ...    the next boot and vfio-pci loads at boot, for whatever DPDK
    ...    port the configuration binds.
    ${driver} =    In The Guest Should Succeed    basename $(readlink /sys/bus/pci/devices/${port}/driver)
    Should Be Equal    ${driver}    ixgbevf
    ${out} =    In The Guest Should Succeed    cd /root && ./osvbng install --bundle first.bundle --answers answers.json
    Should Contain    ${out}    [5/5] start the services ok
    Should Contain    ${out}    Reboot this host
    ${env} =    In The Guest Should Succeed    cat /etc/osvbng/up.env
    Should Contain    ${env}    OSVBNG_DPDK_PORTS=\n
    ${grub} =    In The Guest Should Succeed    cat /etc/default/grub.d/osvbng.cfg
    Should Contain    ${grub}    intel_iommu=on iommu=pt
    ${modules} =    In The Guest Should Succeed    cat /etc/modules-load.d/osvbng.conf
    Should Be Equal    ${modules}    vfio-pci
    ${driver} =    In The Guest Should Succeed    basename $(readlink /sys/bus/pci/devices/${port}/driver)
    Should Be Equal    ${driver}    ixgbevf    the install bound the port itself

After The Reboot The User Plane Binds The Configured Port And VPP Holds It By Its Role
    [Documentation]    ADR 0127: the configuration names the function
    ...    as access0's device; before VPP starts the user plane moves
    ...    it from ixgbevf to vfio-pci and says so, VPP's DPDK takes it
    ...    under the role's name with its link up at the card's speed,
    ...    and the user plane converges.
    In The Guest Should Succeed    osvbng configure
    In The Guest Should Succeed    osvbng set / "$(cat /root/config.json)"
    In The Guest Should Succeed    osvbng commit -m "the lab's configuration"
    ${rc}    ${out} =    In The Guest    systemctl reboot
    Sleep    5s    the guest goes down before SSH is asked again
    Wait For The Guest    300
    ${cmdline} =    In The Guest Should Succeed    cat /proc/cmdline
    Should Contain    ${cmdline}    intel_iommu=on iommu=pt
    Wait Until Keyword Succeeds    120s    2s    The User Plane Is Converged
    ${journal} =    In The Guest Should Succeed    journalctl -u osvbng-up -o cat --no-pager | grep -F "vfio-pci"
    Should Contain    ${journal}    ${port} bound to vfio-pci (was ixgbevf)
    ${driver} =    In The Guest Should Succeed    basename $(readlink /sys/bus/pci/devices/${port}/driver)
    Should Be Equal    ${driver}    vfio-pci
    ${conf} =    In The Guest Should Succeed    cat /run/vpp/startup.conf
    Should Contain    ${conf}    dev ${port} { name access0
    Wait Until Keyword Succeeds    60s    2s    The Port's Link Should Be Up

An IPoE And A PPPoE Subscriber Come Online Through The Port
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${sessions}
    Subscribers On The Control Plane Should Be    ${sessions}
    Verify No Session Flaps    ${subscribers}

A Restart Of The User Plane Finds The Port Bound And Takes It Again
    [Documentation]    The binding is done at every start and changes
    ...    nothing when it holds: the unit says the port is on
    ...    vfio-pci, and the new VPP has it.
    In The Guest Should Succeed    systemctl restart osvbng-up
    Wait Until Keyword Succeeds    120s    2s    The User Plane Is Converged
    ${journal} =    In The Guest Should Succeed    journalctl -u osvbng-up -o cat --no-pager | grep -F "vfio-pci"
    Should Contain    ${journal}    access0: ${port} on vfio-pci
    Wait Until Keyword Succeeds    60s    2s    The Port's Link Should Be Up

*** Keywords ***
The Port's Link Should Be Up
    ${hardware} =    In The Guest Should Succeed    vppctl -s /run/vpp/cli.sock show hardware-interfaces access0
    Should Match Regexp    ${hardware}    access0\\s+\\d+\\s+up\\s    ${hardware}

Deploy Box
    ${standing} =    Lab Is Standing    ${lab-file}
    ${running} =    Guest Is Running
    IF    ${standing} and ${running}    RETURN
    Run And Return Rc And Output    ${HOST_VM} down ${GUEST_DIR}
    Make Host Work Directory
    ${result} =    Run Process    ${HOST_BUNDLES}    ${bundles}    stderr=STDOUT    timeout=20min
    Should Be Equal As Integers    ${result.rc}    0    the releases did not build: ${result.stdout}
    # The X520 as osvbng-dut keeps it, whatever a cancelled run
    # left behind, then one VF on vfio-pci here for QEMU to hand over.
    Host Should Succeed    ${hw} reset
    Host Should Succeed    ${hw} node ${CURDIR}/config/node/dpdk-ports.conf
    ${vf} =    Host Should Succeed    basename $(readlink /sys/bus/pci/devices/${pf}/virtfn0)
    # No CP container here: the host's CP data directory is not ours.
    Deploy Topology    ${lab-file}    fresh_cp=${False}
    Host Should Succeed    ${hw} access-in ${subscribers}
    Set Environment Variable    OSVBNG_VM_PASSTHROUGH    ${vf}
    ${result} =    Run Process    ${HOST_VM}    up    ${GUEST_DIR}    stderr=STDOUT    timeout=20min
    Should Be Equal As Integers    ${result.rc}    0    the guest did not start: ${result.stdout}
    Wait For The Guest    300
    ${result} =    Run Process    ${HOST_VM}    put    ${GUEST_DIR}
    ...    ${bundles}/osvbng    ${bundles}/first.bundle    ${bundles}/first.bundle.sig    ${bundles}/test.pub
    ...    ${CURDIR}/config/cp/config.json    ${CURDIR}/config/answers.json    /root/    stderr=STDOUT
    Should Be Equal As Integers    ${result.rc}    0    ${result.stdout}
    In The Guest Should Succeed    install -D -m 0644 /root/test.pub /etc/osvbng/release-keys/test.pub

Destroy Box
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Capture Guest Logs    ${lab-name}    ${TEST_LOG_DIR}
    ${keep} =    Lab Is Kept
    IF    not ${keep}    Run And Return Rc And Output    ${HOST_VM} down ${GUEST_DIR}
    Destroy Topology    ${lab-file}
    IF    not ${keep}    Run Keyword And Ignore Error    Host Should Succeed    ${hw} reset
