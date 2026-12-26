# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The supported way to run osvbng outside containers, as
docs/deploy/vm.md tells an operator to (ADR 0126, osvbng #853), on the
X520 node of osvbng-dut, which osvbng-dut has already prepared as the
guide's first step would (the IOMMU on, CPUs kept from the host, 2M
hugepages reserved): the release's image built as release.yml builds
it, `osvbng vm check` and `osvbng vm create` making the VM with a VF of
the X520 and a VF of the ConnectX-5 passed through and its management
on libvirt's default network, the operator's key on its osvbng user,
`osvbng install` in it asking no port, the ports bound from the
devices the user plane lists (ADR 0127), and an IPoE and a PPPoE
subscriber online over the X520 VF's wire. bngblaster sits on ens2f1,
which the peer node patches to the far end of ens2f0's cable
(tests/lib/peer.sh), as in tests/57-host-packages-x520. The ConnectX-5
VF is core0 and is held to its link being up.

The VM is disposable: the teardown destroys it and its disk, stops
libvirt's default network, and gives the VFs back to the host.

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
${lab-name}         osvbng-host-kvm
${lab-file}         ${CURDIR}/80-host-kvm.clab.yml
${subscribers}      clab-${lab-name}-subscribers
${hw}               ${CURDIR}/../lib/hw-x520.sh
${bundles}          ${HOST_WORK}/bundles
${kvm}              ${HOST_WORK}/kvm
${image}            ${kvm}/osvbng-0.0.1-debian13-amd64.qcow2
${build}            ${CURDIR}/../../deploy/image/build.sh
${vm}               osvbng-kvm-test
${logical-up}       up-vm-1
${pf}               0000:37:00.0
# CPUs of node 0, where both cards are, among those osvbng-dut keeps
# from the host.
${cpus}             10-13
${sessions}         2

*** Test Cases ***
The Host Is Checked And The VM Made From The Release's Image
    [Documentation]    `osvbng vm check` finds nothing missing; `osvbng
    ...    vm create` makes the VM with its vCPUs pinned, its memory on
    ...    the cards' NUMA node and both VFs passed through.
    ${args} =    Set Variable    --name ${vm} --image ${image} --cpus ${cpus} --memory 4 --hugepage-size 2M --bridge virbr0 --device ${x520-vf} --device ${cx5-vf}
    ${out} =    Host Should Succeed    ${bundles}/osvbng vm check ${args}
    Should Contain    ${out}    can run ${vm} on NUMA node 0
    # The VM is made as the guide's reader makes it, by the host's
    # script with every answer a flag (deploy/host/debian.sh, #890).
    # osvbng-dut prepared this node's kernel, so the script leaves it.
    ${out} =    Host Should Succeed    OSVBNG=${bundles}/osvbng ${CURDIR}/../../deploy/host/debian.sh --yes --no-reboot --no-host-prepare --no-install ${args} --ssh-key ${kvm}/key.pub --disk-dir ${kvm}/disks
    Should Contain    ${out}    ${vm} is running
    # A second run finds the VM and makes nothing.
    ${out} =    Host Should Succeed    OSVBNG=${bundles}/osvbng ${CURDIR}/../../deploy/host/debian.sh --yes --no-reboot --no-host-prepare --no-install ${args} --ssh-key ${kvm}/key.pub --disk-dir ${kvm}/disks
    Should Contain    ${out}    the VM ${vm} is there
    ${xml} =    Host Should Succeed    virsh dumpxml ${vm}
    Should Contain    ${xml}    <vcpupin vcpu='0' cpuset='10'/>
    Should Contain    ${xml}    <memory mode='strict' nodeset='0'/>
    # An ordinary domain: a reboot in the VM restarts it.
    Should Contain    ${xml}    <on_reboot>restart</on_reboot>
    Should Contain    ${xml}    <hugepages>

The VM Is Reached On Its Management Network With The Operator's Key
    Wait Until Keyword Succeeds    300s    5s    The VM Has An Address
    Wait Until Keyword Succeeds    300s    5s    In The VM Should Succeed    cloud-init status --wait
    ${who} =    In The VM Should Succeed    whoami
    Should Be Equal    ${who}    root

osvbng Installs In The VM And Asks For No Port
    [Documentation]    The install from the bundle the image keeps, with
    ...    answers that name no port (ADR 0127 point 6), then the
    ...    reboot it asks for.
    Put In The VM    ${CURDIR}/config/answers.json    ${CURDIR}/config/cp/config.json
    ${out} =    In The VM Should Succeed    osvbng install --answers /home/osvbng/answers.json
    Should Contain    ${out}    [5/5] start the services ok
    Should Contain    ${out}    ports/port/config/device
    ${boot} =    In The VM Should Succeed    cat /proc/sys/kernel/random/boot_id
    In The VM    systemctl reboot
    # Rebooted when the VM answers with another boot, then the control
    # plane its units start answers too.
    Wait Until Keyword Succeeds    300s    5s    The VM Has Booted Again    ${boot}
    Wait Until Keyword Succeeds    120s    2s    In The VM Should Succeed    osvbng show /system/state/converged
    In The VM Should Succeed    osvbng configure && osvbng set / "$(cat /home/osvbng/config.json)" && osvbng commit -m lab -acknowledge dataplane-restart

The Ports Are Bound From The Devices The User Plane Lists
    [Documentation]    docs/deploy/vm.md's step 4: the X520 VF is on
    ...    ixgbevf and the ConnectX-5 VF on mlx5_core in the VM; each is
    ...    bound to its port by the command the guide gives, the
    ...    dataplane restarted, and both links come up.
    Wait Until Keyword Succeeds    120s    2s    In The VM Should Succeed    osvbng show user-planes | grep -q ixgbevf
    ${table} =    In The VM Should Succeed    osvbng show user-planes
    ${access} =    Device With Driver    ${table}    ixgbevf
    ${core} =    Device With Driver    ${table}    mlx5_core
    In The VM Should Succeed    osvbng configure && osvbng set user-planes user-plane ${logical-up} ports port access0 device ${access} && osvbng set user-planes user-plane ${logical-up} ports port core0 device ${core} && osvbng commit -m ports -acknowledge dataplane-restart
    In The VM Should Succeed    osvbng request user-planes user-plane ${logical-up} restart-dataplane acknowledge-disruption true -m ports
    Wait Until Keyword Succeeds    120s    2s    Link Should Be Up    access0
    Wait Until Keyword Succeeds    120s    2s    Link Should Be Up    core0
    ${table} =    In The VM Should Succeed    osvbng show user-planes
    Should Match Regexp    ${table}    (?m)^${logical-up}\\s+${access}\\s.*\\saccess0$
    Should Match Regexp    ${table}    (?m)^${logical-up}\\s+${core}\\s.*\\score0$

An IPoE And A PPPoE Subscriber Come Online Through The VM
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${sessions}
    Verify No Session Flaps    ${subscribers}

*** Keywords ***
The VM Has An Address
    [Documentation]    The lease libvirt's default network gave the VM's
    ...    MAC. `domifaddr --source lease` reads leases only for an
    ...    interface of type network, and the VM's is a bridge one on
    ...    virbr0, as the guide makes it.
    ${ifaces} =    Host Should Succeed    virsh domiflist ${vm}
    ${mac} =    Get Regexp Matches    ${ifaces}    virbr0\\s+\\S+\\s+([0-9a-f:]{17})    1
    Should Not Be Empty    ${mac}    no interface on virbr0: ${ifaces}
    ${out} =    Host Should Succeed    virsh net-dhcp-leases default --mac ${mac}[0]
    ${addr} =    Get Regexp Matches    ${out}    ipv4\\s+([0-9.]+)/    1
    Should Not Be Empty    ${addr}    no lease yet
    Set Suite Variable    ${vm-address}    ${addr}[0]

In The VM
    [Documentation]    A command in the VM as root, over SSH as the
    ...    image's osvbng user with the run's key.
    [Arguments]    ${command}
    ${result} =    Run Process    ssh    -i    ${kvm}/key    -o    StrictHostKeyChecking\=no
    ...    -o    UserKnownHostsFile\=/dev/null    -o    LogLevel\=ERROR    -o    ConnectTimeout\=5    -o    BatchMode\=yes
    ...    osvbng@${vm-address}    sudo sh -c ${{ __import__('shlex').quote($command) }}    stderr=STDOUT    timeout=10min
    RETURN    ${result.rc}    ${result.stdout.strip()}

The VM Has Booted Again
    [Arguments]    ${before}
    ${boot} =    In The VM Should Succeed    cat /proc/sys/kernel/random/boot_id
    Should Not Be Equal    ${boot}    ${before}    the VM has not rebooted yet

In The VM Should Succeed
    [Arguments]    ${command}
    ${rc}    ${out} =    In The VM    ${command}
    Should Be Equal As Integers    ${rc}    0    ${command}: ${out}
    RETURN    ${out}

Put In The VM
    [Arguments]    @{files}
    ${result} =    Run Process    scp    -i    ${kvm}/key    -o    StrictHostKeyChecking\=no
    ...    -o    UserKnownHostsFile\=/dev/null    -o    LogLevel\=ERROR    @{files}    osvbng@${vm-address}:    stderr=STDOUT
    Should Be Equal As Integers    ${result.rc}    0    ${result.stdout}

Device With Driver
    [Documentation]    The PCI address of the one device on the driver in
    ...    the devices table of `osvbng show user-planes`.
    [Arguments]    ${table}    ${driver}
    ${found} =    Get Regexp Matches    ${table}    (?m)^${logical-up}\\s+(\\S+)\\s+\\S+\\s+${driver}\\s    1
    Length Should Be    ${found}    1    not one ${driver} device: ${table}
    RETURN    ${found}[0]

Link Should Be Up
    [Arguments]    ${port}
    ${hardware} =    In The VM Should Succeed    vppctl -s /run/vpp/cli.sock show hardware-interfaces ${port}
    Should Match Regexp    ${hardware}    ${port}\\s+\\d+\\s+up\\s    ${hardware}

Deploy Box
    Make Host Work Directory
    # Removed as root (a run's VM disks are libvirt's), made as the
    # account running the suite: the image build writes into it as
    # that account (deploy/image/build.sh's .sources).
    Host Should Succeed    rm -rf ${kvm} /etc/osvbng/host-setup.conf
    ${rc}    ${out} =    Run And Return Rc And Output    mkdir -p ${kvm}/disks
    Should Be Equal As Integers    ${rc}    0    ${out}
    ${result} =    Run Process    ${HOST_BUNDLES}    ${bundles}    stderr=STDOUT    timeout=20min
    Should Be Equal As Integers    ${result.rc}    0    the releases did not build: ${result.stdout}
    ${result} =    Run Process    ${build}    ${bundles}/first.bundle    ${bundles}/osvbng    ${image}    ${bundles}/test.pub
    ...    stderr=STDOUT    timeout=30min
    Should Be Equal As Integers    ${result.rc}    0    the image did not build: ${result.stdout}
    ${result} =    Run Process    ssh-keygen    -q    -t    ed25519    -N    ${EMPTY}    -f    ${kvm}/key
    Should Be Equal As Integers    ${result.rc}    0    ${result.stdout}
    # The X520 as osvbng-dut keeps it, then one VF on vfio-pci for the
    # VM; a VF of the ConnectX-5's first port, which libvirt detaches
    # from mlx5_core itself.
    Host Should Succeed    ${hw} reset
    Host Should Succeed    ${hw} node ${CURDIR}/config/node/dpdk-ports.conf
    ${vf} =    Host Should Succeed    basename $(readlink /sys/bus/pci/devices/${pf}/virtfn0)
    Set Suite Variable    ${x520-vf}    ${vf}
    ${vf} =    Host Should Succeed    basename $(readlink /sys/bus/pci/devices/0000:12:00.0/virtfn7)
    Set Suite Variable    ${cx5-vf}    ${vf}
    Deploy Topology    ${lab-file}    fresh_cp=${False}
    Host Should Succeed    ${hw} access-in ${subscribers}
    Host Should Succeed    virsh net-start default || virsh net-info default | grep -q "Active: *yes"

Destroy Box
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    # The VM's console and libvirt's log of it, beside the containers'.
    Create Directory    ${TEST_LOG_DIR}
    Run And Return Rc And Output
    ...    sudo cat /var/log/libvirt/qemu/${vm}-console.log > ${TEST_LOG_DIR}/${lab-name}-console.log
    Run And Return Rc And Output
    ...    sudo cat /var/log/libvirt/qemu/${vm}.log > ${TEST_LOG_DIR}/${lab-name}-qemu.log
    Run Keyword And Ignore Error    Host Should Succeed    virsh destroy ${vm}
    Run Keyword And Ignore Error    Host Should Succeed    virsh undefine ${vm}
    Run Keyword And Ignore Error    Host Should Succeed    virsh net-destroy default
    Run Keyword And Ignore Error    Host Should Succeed    rm -rf ${kvm}
    # What the host's script was told, which it keeps for its next run.
    Run Keyword And Ignore Error    Host Should Succeed    rm -f /etc/osvbng/host-setup.conf
    Destroy Topology    ${lab-file}
    Run Keyword And Ignore Error    Host Should Succeed    ${hw} reset
