# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
osvbng installed on a host from its packages and updated in place (ADR
0098 point 11, osvbng #549; context design/packaging.md): a Debian 13
guest under KVM on the lab host (tests/lib/host-vm.sh), Debian's own
cloud image with nothing of osvbng in it. No container runs the
product here; the topology beside this file is what stands around the
box, bngblaster on its access port and a core router on the other.

The releases are built from this checkout as release.yml builds one
(tests/lib/host-bundles.sh): 0.0.1, 0.0.2 with the same dataplane
packages, and 0.0.3 whose control plane exits at once, signed with a
key made for the run that the box trusts as a self-builder's.

The order is the operator's (docs/deploy/packages.md): the bundle, its
signature and the command copied to the box, `osvbng install` typed
on the serial console and its questions answered there, a
configuration committed, the reboot the installer asked for, and the
box up by itself. One IPoE and one PPPoE subscriber, both dual stack,
then stay online with every flow moving across an update to 0.0.2 and
a rollback, with VPP's process the same throughout (UPD-7). The update
to the release that does not start is last: the tool rolls it back by
itself, and VPP forwards on, but the control plane was away for the
health check's sixty seconds, longer than a lease's renewal or a PPP
echo tolerates, so that case asserts nothing of the sessions.

Not proven here: a DPDK port (the guest's NICs are virtio, under
af_packet), an update that changes the dataplane packages, a second
box.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../bngblaster.robot

Suite Setup         Deploy Box
Suite Teardown      Destroy Box

*** Variables ***
${lab-name}         osvbng-host-packages
${lab-file}         ${CURDIR}/56-host-packages.clab.yml
${subscribers}      clab-${lab-name}-subscribers
${acc-bridge}       osvbng-acc-vm
${core-bridge}      osvbng-core-vm
# Under the labs' directory, which is root's: the suite makes this one
# its account's.
${work}             /tmp/vbng-lab/host-packages
${bundles}          ${work}/bundles
${vm-dir}           ${work}/vm
${vm}               ${CURDIR}/../lib/host-vm.sh
${console}          ${CURDIR}/../lib/host-console.py
${make-bundles}     ${CURDIR}/../lib/host-bundles.sh
${logical-up}       up-vm-1
# The guest has four CPUs; the installer's default gives VPP all but
# the first.
${vpp-cpus}         1-3
@{own-packages}     osvbng    osvbng-cp    osvbng-up
# Paired with config/subscribers/config.json: one IPoE (session 1) and
# one PPPoE (session 2), six flows each.
${sessions}         2
${flows}            6

*** Test Cases ***
The Installer Asks On The Serial Console And Installs In Five Steps
    [Documentation]    INS-5, INS-1 to INS-3: the command typed at a
    ...    root login on ttyS0, each question answered there (two
    ...    defaults taken, the user plane named, the two NICs given
    ...    their roles), nothing piped in. The default route's
    ...    interface is shown and not offered.
    ${rc}    ${out} =    On The Console    600
    ...    ./osvbng install --bundle first.bundle
    ...    What does this host run.*:${SPACE}    ${EMPTY}
    ...    Name of this node.*:${SPACE}    ${EMPTY}
    ...    Name of the user plane.*:${SPACE}    ${logical-up}
    ...    ens4 \\(virtio_net, \\w+\\) role:${SPACE}    access0
    ...    ens5 \\(virtio_net, \\w+\\) role:${SPACE}    core0
    ...    CPUs for VPP.*:${SPACE}    ${EMPTY}
    Should Be Equal As Integers    ${rc}    0    the install failed: ${out}
    Should Contain    ${out}    ens3 (virtio_net, up): the host's default route uses it, not offered
    FOR    ${step}    IN    [1/5] check the host and the bundle    [2/5] install the packages
    ...    [3/5] write the node's settings    [4/5] prepare the host    [5/5] start the services
        Should Contain    ${out}    ${step}
    END
    Should Not Contain    ${out}    FAILED
    Should Contain    ${out}    osvbng is installed.
    Should Contain    ${out}    Reboot this host
    FOR    ${package}    IN    @{own-packages}
        Installed Version Should Be    ${package}    0.0.1
    END
    ${log} =    In The Guest Should Succeed    cat /var/log/osvbng/install.log
    Should Contain    ${log}    apt-get

Installing Started The Control Plane And No Dataplane
    [Documentation]    PKG-6 and PKG-5: VPP's and FRR's own units are
    ...    masked and never ran, no VPP process exists before the
    ...    agent launches one, the user plane is enabled for the boot
    ...    and not started, and the control plane serves with no
    ...    container runtime on the host.
    Unit Should Be    osvbng-cp    active
    Unit Should Be    redis-server    active
    Unit Should Be    osvbng-up    inactive
    Unit Should Be    vpp    inactive
    Unit Should Be    frr    inactive
    ${enabled} =    In The Guest Should Succeed    systemctl is-enabled osvbng-up vpp frr || true
    Should Be Equal    ${enabled.split()}    ${{ ['enabled', 'masked', 'masked'] }}
    ${rc}    ${out} =    In The Guest    pgrep -x vpp_main
    Should Not Be Equal As Integers    ${rc}    0    VPP runs before the user plane was started: ${out}
    ${rc}    ${out} =    In The Guest    command -v docker containerd kubelet k3s
    Should Not Be Equal As Integers    ${rc}    0    a container runtime is on the host: ${out}
    In The Guest Should Succeed    osvbng show /system/state/converged

The Same Command Again Asks Nothing And Repeats Nothing
    [Documentation]    INS-4: the answers and the finished steps are
    ...    kept, so a rerun prints no question and does no step.
    ${rc}    ${out} =    On The Console    120    ./osvbng install --bundle first.bundle
    Should Be Equal As Integers    ${rc}    0    ${out}
    ${done} =    Get Count    ${out}    : done earlier
    Should Be Equal As Integers    ${done}    5    ${out}
    Should Not Contain    ${out}    What does this host run

A Configuration Commits On The Installed Control Plane
    [Documentation]    The operator's next step, with the command the
    ...    package installed: the user plane's launch settings are in
    ...    the running configuration before its first VPP starts.
    In The Guest Should Succeed    osvbng configure
    In The Guest Should Succeed    osvbng set / "$(cat /root/config.json)"
    In The Guest Should Succeed    osvbng commit -m "the lab's configuration"

After The Reboot The Installer Asked For The Box Is Up By Itself
    [Documentation]    INS-8: the kernel command line holds VPP's CPUs,
    ...    both units start at boot with nobody logged in, the user
    ...    plane associates and converges, and VPP is on the CPUs
    ...    given.
    ${rc}    ${out} =    In The Guest    systemctl reboot
    Sleep    5s    the guest goes down before SSH is asked again
    Wait For The Guest    300
    ${cmdline} =    In The Guest Should Succeed    cat /proc/cmdline
    Should Contain    ${cmdline}    isolcpus=${vpp-cpus}
    Wait Until Keyword Succeeds    120s    2s    The User Plane Is Converged
    Unit Should Be    osvbng-cp    active
    Unit Should Be    osvbng-up    active
    Unit Should Be    vpp    inactive
    Unit Should Be    frr    inactive
    # The unit's CPUAffinity is the set; VPP pins its main thread to
    # the first of it.
    ${affinity} =    In The Guest Should Succeed    systemctl show -p CPUAffinity --value osvbng-up
    Should Be Equal    ${affinity}    ${vpp-cpus}
    ${allowed} =    In The Guest Should Succeed    awk "/^Cpus_allowed_list/ {print \\$2}" /proc/$(pgrep -x vpp_main)/status
    Should Be Equal    ${allowed}    1

An IPoE And A PPPoE Subscriber Come Online Through The Box With Every Flow Verified
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${sessions}
    Wait For Traffic Flowing    ${subscribers}    ${sessions}    flows=${flows}
    Subscribers On The Control Plane Should Be    ${sessions}

A Bundle That Was Altered Is Refused And Nothing Changes
    [Documentation]    UPD-2: one byte differs from what was signed.
    ...    The dry run and the apply both end at the signature.
    FOR    ${verb}    IN    plan    apply
        ${rc}    ${out} =    In The Guest    osvbng update ${verb} /root/altered.bundle
        Should Be Equal As Integers    ${rc}    1    ${out}
        Should Contain    ${out}    is not signed by a release key this host trusts
    END
    The Release Running Should Be    0.0.1
    ${status} =    In The Guest Should Succeed    osvbng update status
    Should Contain    ${status}    last update: none

A Dry Run Names What Restarts And Changes Nothing
    [Documentation]    UPD-3: the plan of 0.0.2 lists the three
    ...    packages that change, says the agent and the control plane
    ...    restart and not the user plane, and leaves every package and
    ...    every process as it was.
    ${cp} =    Process Of    osvbng-cp
    ${agent} =    Process Of    osvbng-up
    ${vpp} =    Process Of    vpp_main
    ${plan} =    In The Guest Should Succeed    osvbng update plan /root/second.bundle
    Should Contain    ${plan}    osvbng 0.0.2 over 0.0.1
    FOR    ${package}    IN    @{own-packages}
        Should Match Regexp    ${plan}    (?m)^\\s+${package}\\s+0\\.0\\.2, was 0\\.0\\.1$
    END
    Should Contain    ${plan}    restarts the agent: VPP keeps forwarding
    Should Contain    ${plan}    restarts the control plane
    Should Not Contain    ${plan}    restarts the user plane
    The Release Running Should Be    0.0.1
    Process Should Be    osvbng-cp    ${cp}
    Process Should Be    osvbng-up    ${agent}
    Process Should Be    vpp_main    ${vpp}
    ${status} =    In The Guest Should Succeed    osvbng update status
    Should Contain    ${status}    last update: none

An Update Replaces The Control Plane And The Agent With Subscribers Online And VPP Kept
    [Documentation]    UPD-1 and UPD-7: one command, no flag. Both
    ...    programs are new processes of the new release, VPP's
    ...    process is the one from before, and no session
    ...    renegotiated.
    ${cp} =    Process Of    osvbng-cp
    ${agent} =    Process Of    osvbng-up
    ${vpp} =    Process Of    vpp_main
    In The Guest Should Succeed    osvbng update apply /root/second.bundle
    The Release Running Should Be    0.0.2
    Process Should Be    vpp_main    ${vpp}
    Process Should Not Be    osvbng-cp    ${cp}
    Process Should Not Be    osvbng-up    ${agent}
    ${status} =    In The Guest Should Succeed    osvbng update status
    Should Match Regexp    ${status}    last update: 0\\.0\\.1 to 0\\.0\\.2, completed
    Should Contain    ${status}    rollback: to osvbng 0.0.1
    The Sessions Held

A Rollback Puts The Release Before Back With Subscribers Online And VPP Kept
    [Documentation]    UPD-4: one command, from the bundle the box kept.
    ${vpp} =    Process Of    vpp_main
    In The Guest Should Succeed    osvbng update rollback
    The Release Running Should Be    0.0.1
    Process Should Be    vpp_main    ${vpp}
    The Sessions Held

A Release Whose Control Plane Does Not Start Is Rolled Back By The Tool
    [Documentation]    UPD-5: the apply waits its sixty seconds for a
    ...    healthy control plane, then puts the release before back
    ...    and says so. VPP was never touched. The sessions are not
    ...    asserted: the control plane was away for longer than a
    ...    renewal or a PPP echo waits.
    [Tags]    slow
    ${vpp} =    Process Of    vpp_main
    ${rc}    ${out} =    In The Guest    osvbng update apply /root/broken.bundle
    Should Be Equal As Integers    ${rc}    1    ${out}
    The Release Running Should Be    0.0.1
    ${status} =    In The Guest Should Succeed    osvbng update status
    Should Match Regexp    ${status}    last update: 0\\.0\\.1 to 0\\.0\\.3, rolled-back
    Unit Should Be    osvbng-cp    active
    Process Should Be    vpp_main    ${vpp}
    Wait Until Keyword Succeeds    120s    2s    The User Plane Is Converged

*** Keywords ***
In The Guest
    [Documentation]    A shell command as root in the guest, over SSH;
    ...    rc and output.
    [Arguments]    ${command}
    ${result} =    Run Process    ${vm}    ssh    ${vm-dir}    ${command}    stderr=STDOUT
    RETURN    ${result.rc}    ${result.stdout}

In The Guest Should Succeed
    [Arguments]    ${command}
    ${rc}    ${out} =    In The Guest    ${command}
    Should Be Equal As Integers    ${rc}    0    ${command}: ${out}
    RETURN    ${out.strip()}

On The Console
    [Documentation]    A command typed at a root login on the guest's
    ...    serial console, each prompt named answered there in order
    ...    (tests/lib/host-console.py); rc and everything the console
    ...    showed.
    [Arguments]    ${timeout}    ${command}    @{prompts}
    ${password} =    Run Process    ${vm}    password    ${vm-dir}
    ${result} =    Run Process    ${console}    ${vm-dir}/console.sock    ${password.stdout}    ${timeout}
    ...    ${command}    @{prompts}    stderr=STDOUT
    Log    ${result.stdout}
    RETURN    ${result.rc}    ${result.stdout}

Wait For The Guest
    [Arguments]    ${seconds}
    ${result} =    Run Process    ${vm}    wait    ${vm-dir}    ${seconds}    stderr=STDOUT
    Should Be Equal As Integers    ${result.rc}    0    ${result.stdout}

Unit Should Be
    [Arguments]    ${unit}    ${state}
    ${rc}    ${out} =    In The Guest    systemctl is-active ${unit}
    Should Be Equal    ${out.strip()}    ${state}    ${unit} is ${out}

Installed Version Should Be
    [Arguments]    ${package}    ${version}
    ${rc}    ${out} =    In The Guest    dpkg-query -W -f "\\\${Version}" ${package}
    Should Be Equal    ${out.strip()}    ${version}    ${package} is at ${out}

The Release Running Should Be
    [Documentation]    dpkg holds the release's own three packages at
    ...    the version, and the two programs that run are its files:
    ...    each reports the version it was built with.
    [Arguments]    ${version}
    FOR    ${package}    IN    @{own-packages}
        Installed Version Should Be    ${package}    ${version}
    END
    Unit Should Be    osvbng-cp    active
    Unit Should Be    osvbng-up    active
    FOR    ${program}    IN    osvbng-cp    osvbng-up
        ${exe} =    In The Guest Should Succeed    readlink /proc/$(pgrep -x ${program})/exe
        Should Be Equal    ${exe}    /usr/bin/${program}    ${program} runs a replaced file
    END

Process Of
    [Documentation]    The PID of the one process with the name.
    [Arguments]    ${name}
    ${pid} =    In The Guest Should Succeed    pgrep -x ${name}
    Should Match Regexp    ${pid}    ^\\d+$    not one ${name} process: ${pid}
    RETURN    ${pid}

Process Should Be
    [Arguments]    ${name}    ${pid}
    ${now} =    Process Of    ${name}
    Should Be Equal    ${now}    ${pid}    ${name} was restarted

Process Should Not Be
    [Arguments]    ${name}    ${pid}
    ${now} =    Process Of    ${name}
    Should Not Be Equal    ${now}    ${pid}    ${name} was not restarted

State Leaf In The Guest
    [Arguments]    ${path}
    ${out} =    In The Guest Should Succeed    osvbng show "${path}"
    RETURN    ${out}

The User Plane Is Converged
    [Documentation]    Associated, and what it applied is what its
    ...    mirror holds (UPS-15), as the box's own command reads it.
    ${associated} =    State Leaf In The Guest    /user-planes/user-plane[name=${logical-up}]/state/associated
    Should Be Equal    ${associated}    true
    ${applied} =    State Leaf In The Guest    /user-planes/user-plane[name=${logical-up}]/state/applied-generation
    ${mirror} =    State Leaf In The Guest    /user-planes/user-plane[name=${logical-up}]/state/mirror-generation
    Should Be Equal    ${applied}    ${mirror}    applied ${applied}, mirror holds ${mirror}

Subscribers On The Control Plane Should Be
    [Documentation]    The rows of `osvbng show subscribers` under its
    ...    header.
    [Arguments]    ${expected}
    ${out} =    In The Guest Should Succeed    osvbng show subscribers
    ${rows} =    Get Line Count    ${out}
    Should Be Equal As Integers    ${rows - 1}    ${expected}    ${out}

The Sessions Held
    Wait Until Keyword Succeeds    90s    2s    The User Plane Is Converged
    Wait Until Keyword Succeeds    60s    2s
    ...    Every Session Flow Moves    ${subscribers}    ${sessions}
    Verify No Session Flaps    ${subscribers}
    Sessions Established Should Be    ${subscribers}    ${sessions}
    Subscribers On The Control Plane Should Be    ${sessions}

Guest Is Running
    ${result} =    Run Process    ${vm}    running    ${vm-dir}
    RETURN    ${{ $result.rc == 0 }}

Deploy Box
    ${standing} =    Lab Is Standing    ${lab-file}
    ${running} =    Guest Is Running
    IF    ${standing} and ${running}    RETURN
    Run And Return Rc And Output    ${vm} down ${vm-dir}
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    sudo mkdir -p ${work} && sudo chown $(id -u):$(id -g) ${work}
    Should Be Equal As Integers    ${rc}    0    ${out}
    ${result} =    Run Process    ${make-bundles}    ${bundles}    stderr=STDOUT    timeout=20min
    Should Be Equal As Integers    ${result.rc}    0    the releases did not build: ${result.stdout}
    Create Host Bridge    ${acc-bridge}
    Create Host Bridge    ${core-bridge}
    Deploy Topology    ${lab-file}
    ${result} =    Run Process    ${vm}    up    ${vm-dir}    ${acc-bridge}    ${core-bridge}    stderr=STDOUT    timeout=20min
    Should Be Equal As Integers    ${result.rc}    0    the guest did not start: ${result.stdout}
    Wait For The Guest    300
    # What an operator downloads, and the lab's configuration; the
    # run's key as a self-builder installs one (ADR 0098 point 8).
    ${result} =    Run Process    ${vm}    put    ${vm-dir}
    ...    ${bundles}/osvbng    ${bundles}/first.bundle    ${bundles}/first.bundle.sig
    ...    ${bundles}/second.bundle    ${bundles}/second.bundle.sig
    ...    ${bundles}/broken.bundle    ${bundles}/broken.bundle.sig
    ...    ${bundles}/altered.bundle    ${bundles}/altered.bundle.sig
    ...    ${bundles}/test.pub    ${CURDIR}/config/cp/config.json    /root/    stderr=STDOUT
    Should Be Equal As Integers    ${result.rc}    0    ${result.stdout}
    In The Guest Should Succeed    install -D -m 0644 /root/test.pub /etc/osvbng/release-keys/test.pub

Destroy Box
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Create Directory    ${TEST_LOG_DIR}
    FOR    ${unit}    IN    osvbng-cp    osvbng-up
        ${rc}    ${out} =    In The Guest    journalctl -u ${unit} -o cat --no-pager
        Create File    ${TEST_LOG_DIR}/${lab-name}-${unit}.log    ${out}
    END
    ${rc}    ${out} =    In The Guest    cat /var/log/osvbng/install.log
    Create File    ${TEST_LOG_DIR}/${lab-name}-install.log    ${out}
    Run And Return Rc And Output    cp ${vm-dir}/serial.log ${TEST_LOG_DIR}/${lab-name}-serial.log
    ${keep} =    Lab Is Kept
    IF    not ${keep}    Run And Return Rc And Output    ${vm} down ${vm-dir}
    Destroy Topology    ${lab-file}
    Delete Host Bridge    ${acc-bridge}
    Delete Host Bridge    ${core-bridge}
