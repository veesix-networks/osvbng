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
packages, 0.0.3 whose control plane exits at once, 0.0.4 whose
dependencies differ, 0.0.5 that needs a newer Debian base, 0.0.6 whose
agent renders one more VPP option and 0.0.7 whose control plane reads
the kept requests, writes data format 3 and has a configuration leaf
0.0.1 lacks (#860), signed with a key made for the run that the box
trusts as a self-builder's.
Each carries the Debian packages its debs need (ADR 0126), and the
updates to 0.0.4 and back are made with the guest's default route
taken away.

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
af_packet), a second box.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../bngblaster.robot
Resource            ../host.robot

Suite Setup         Deploy Box
Suite Teardown      Destroy Box

*** Variables ***
${lab-name}         osvbng-host-packages
${lab-file}         ${CURDIR}/56-host-packages.clab.yml
${subscribers}      clab-${lab-name}-subscribers
${acc-bridge}       osvbng-acc-vm
${core-bridge}      osvbng-core-vm
${bundles}          ${HOST_WORK}/bundles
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
    ...    root login on ttyS0, each question answered there (the
    ...    defaults taken, the user plane named), nothing piped in. No
    ...    port is asked (ADR 0127 point 6): the configuration binds
    ...    them, and the install says where.
    ${rc}    ${out} =    On The Console    600
    ...    ./osvbng install --bundle first.bundle
    ...    What does this host run.*:${SPACE}    ${EMPTY}
    ...    Name of this node.*:${SPACE}    ${EMPTY}
    ...    Name of the user plane.*:${SPACE}    ${logical-up}
    ...    CPUs for VPP.*:${SPACE}    ${EMPTY}
    ...    Hugepage size.*:${SPACE}    ${EMPTY}
    ...    How many hugepages.*:${SPACE}    ${EMPTY}
    Should Be Equal As Integers    ${rc}    0    the install failed: ${out}
    Should Contain    ${out}    ports/port/config/device
    Should Not Contain    ${out}    role:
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
    Should Contain    ${cmdline}    isolcpus=managed_irq,domain,${vpp-cpus}
    Should Contain    ${cmdline}    nohz_full=${vpp-cpus}
    Should Contain    ${cmdline}    rcu_nocbs=${vpp-cpus}
    Should Contain    ${cmdline}    irqaffinity=0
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

The Workers Nobody Configured Are Counted From The CPUs
    [Documentation]    ADR 0137: the installer says so in up.env, the
    ...    configuration names no workers, and of the three CPUs given
    ...    one is the main thread's, one a worker's and one the agent's.
    ${env} =    In The Guest Should Succeed    cat /etc/osvbng/up.env
    Should Contain    ${env}    OSVBNG_AUTO_WORKERS=true
    ${threads} =    In The Guest Should Succeed    cat /proc/$(pgrep -x vpp_main)/task/*/comm
    ${workers} =    Get Regexp Matches    ${threads}    (?m)^vpp_wk_\\d+$
    Length Should Be    ${workers}    1    ${threads}
    ${shown} =    In The Guest Should Succeed    osvbng show user-planes
    Should Not Contain    ${shown}    fewer-workers

The Installed Host Is One Its User Plane Finds Nothing Wrong With
    [Documentation]    HOST-13, HOST-14 (ADR 0113): after the reboot the
    ...    command says the CPUs are prepared, and the user plane, which
    ...    asked the same of its kernel when its dataplane started, has
    ...    no finding in its state or its log. What `osvbng install`
    ...    wrote is what the check reads.
    ${check} =    In The Guest Should Succeed    osvbng host check --cpus ${vpp-cpus}
    Should Contain    ${check}    are prepared for a user plane
    ${shown} =    In The Guest Should Succeed    osvbng show user-planes
    Should Not Contain    ${shown}    cpus-not
    Should Not Contain    ${shown}    siblings-not
    ${rc}    ${warned} =    In The Guest    journalctl -u osvbng-up -b --no-pager | grep -c "host not prepared"
    Should Be Equal As Integers    ${warned}    0

An IPoE And A PPPoE Subscriber Come Online Through The Box With Every Flow Verified
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${sessions}
    Wait For Traffic Flowing    ${subscribers}    ${sessions}    flows=${flows}
    Subscribers On The Control Plane Should Be    ${sessions}

The Ports Are Bound By The Configuration And Listed With The Devices
    [Documentation]    ADR 0127: the install asked for no port; the
    ...    configuration bound access0 to ens4 and core0 to ens5, and
    ...    the user plane lists its devices with the port each carries.
    ${out} =    In The Guest Should Succeed    osvbng show user-planes
    Should Match Regexp    ${out}    (?m)^${logical-up}\\s+\\S+\\s+ens4\\s+virtio-pci\\s.*\\saccess0$
    Should Match Regexp    ${out}    (?m)^${logical-up}\\s+\\S+\\s+ens5\\s+virtio-pci\\s.*\\score0$
    ${env} =    In The Guest Should Succeed    cat /etc/osvbng/up.env
    Should Contain    ${env}    OSVBNG_HOST_PORTS=\n

A Port Added On A Device The Box Lacks Is Held, Then Refused, Then Removed
    [Documentation]    ADR 0127 points 4 and 5: a port bound to ens9,
    ...    which the guest does not have, is committed with the
    ...    dataplane-restart acknowledged and held: the user plane says
    ...    a restart is pending. After the restart the port is refused
    ...    and has no link; removing it is pending again until the next
    ...    restart. The subscribers on access0 hold through both.
    In The Guest Should Succeed    osvbng configure
    In The Guest Should Succeed
    ...    osvbng set / '{"user-planes":{"user-plane":[{"config":{"name":"${logical-up}"},"ports":{"port":[{"config":{"name":"spare0","device":["ens9"]}}]}}]}}'
    In The Guest Should Succeed    osvbng commit -m "spare0 on ens9" -acknowledge dataplane-restart
    Wait Until Keyword Succeeds    30s    1s    Restart Should Be Pending    true
    Restart The Dataplane    spare0
    Restart Should Be Pending    false
    # Refused, with no device to carry it: the port has no link.
    ${link} =    In The Guest    osvbng show "/user-planes/user-plane[name=${logical-up}]/ports/port[name=spare0]/state/link-up"
    Should Not Contain    ${link}[1]    true
    # And the operator reads why, for as long as it stands (#857).
    Wait Until Keyword Succeeds    20s    1s    In The Guest Should Succeed    osvbng show user-planes | grep "spare0 .*no interface ens9"
    The Sessions Held
    In The Guest Should Succeed    osvbng configure
    In The Guest Should Succeed    osvbng delete '/user-planes/user-plane[name=${logical-up}]/ports/port[name=spare0]'
    In The Guest Should Succeed    osvbng commit -m "spare0 gone" -acknowledge dataplane-restart
    Wait Until Keyword Succeeds    30s    1s    Restart Should Be Pending    true
    Restart The Dataplane    no spare0
    Restart Should Be Pending    false
    In The Guest Should Succeed    ! osvbng show user-planes | grep "spare0"
    The Sessions Held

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

Every Package Of The Bundle Is Installed And Held
    [Documentation]    ADR 0126 points 2 and 3: the install took every
    ...    package the reviewed list names from the bundle, the
    ...    Debian ones the debs need included, and holds each, so an
    ...    `apt upgrade` from Debian's sources replaces none of them.
    ${names} =    Run    grep -v '^#' ${CURDIR}/../../deploy/deb/packages | awk 'NF {print $1}'
    ${held} =    In The Guest Should Succeed    apt-mark showhold
    @{held} =    Split To Lines    ${held}
    FOR    ${name}    IN    @{{ $names.split() }}    osvbng-e2e-a    osvbng-e2e-b
        List Should Contain Value    ${held}    ${name}    ${name} is not held
    END
    ${upgradable} =    In The Guest Should Succeed
    ...    apt-get -s -o Dir::Etc::SourceList=/dev/null -o Dir::Etc::SourceParts=/dev/null upgrade | grep -c '^Inst ' || true
    Should Be Equal    ${upgradable.strip()}    0

A Bundle Whose Dependencies Differ Is Applied With No Network By Its Own Update Command
    [Documentation]    ADR 0126 points 5 and 8, osvbng #851: the guest's
    ...    default route is taken away, so no archive can be reached.
    ...    0.0.4 upgrades one dependency, adds one and no longer
    ...    carries a third. Its plan, made by 0.0.4's own command,
    ...    names each and the user plane restart that follows; the
    ...    apply installs and removes them and holds the new set, and
    ...    the subscribers stay up across the user plane's restart.
    [Teardown]    In The Guest    ip route replace ${default}
    ${default} =    In The Guest Should Succeed    ip route show default
    Should Not Be Empty    ${default}    the guest has no default route to take away
    Set Test Variable    ${default}
    In The Guest Should Succeed    ip route del default
    ${route} =    In The Guest Should Succeed    ip route show default
    Should Be Empty    ${route}
    ${plan} =    In The Guest Should Succeed    osvbng update plan /root/deps.bundle
    Should Contain    ${plan}    its own update command applies it
    Should Match Regexp    ${plan}    (?m)^\\s+osvbng-e2e-a\\s+2, was 1$
    Should Match Regexp    ${plan}    (?m)^\\s+osvbng-e2e-c\\s+1, was not installed$
    Should Match Regexp    ${plan}    (?m)^\\s+osvbng-e2e-b\\s+removed, no longer needed$
    Should Contain    ${plan}    Needs --restart-dataplane
    In The Guest Should Succeed    osvbng update apply --restart-dataplane /root/deps.bundle
    The Release Running Should Be    0.0.4
    Installed Version Should Be    osvbng-e2e-a    2
    Installed Version Should Be    osvbng-e2e-c    1
    Package Should Not Be Installed    osvbng-e2e-b
    ${held} =    In The Guest Should Succeed    apt-mark showhold
    Should Contain    ${held}    osvbng-e2e-c
    Should Not Contain    ${held}    osvbng-e2e-b
    The Sessions Held
    # The way back is the earlier set whole, offline as well.
    In The Guest Should Succeed    osvbng update rollback --restart-dataplane
    The Release Running Should Be    0.0.1
    Installed Version Should Be    osvbng-e2e-a    1
    Installed Version Should Be    osvbng-e2e-b    1
    Package Should Not Be Installed    osvbng-e2e-c
    The Sessions Held

A Bundle That Needs A Newer Debian Base Is Refused Before Anything Changes
    [Documentation]    ADR 0126 point 4: 0.0.5 carries a package that
    ...    needs a libc6 no Debian 13 has. The plan and the apply both
    ...    refuse, name what is missing and say to update the base
    ...    first; nothing is installed.
    FOR    ${verb}    IN    plan    apply
        ${rc}    ${out} =    In The Guest    osvbng update ${verb} /root/floor.bundle
        Should Be Equal As Integers    ${rc}    1    ${out}
        Should Contain    ${out}    update the base from Debian first
        Should Contain    ${out}    libc6
    END
    The Release Running Should Be    0.0.1
    Package Should Not Be Installed    osvbng-e2e-floor

An Update Whose Agent Renders A New VPP Option Keeps VPP And Owes Its Restart
    [Documentation]    #860, ADR 0126's amendment point 1: 0.0.6's agent
    ...    renders one more startup.conf option. The plan restarts the
    ...    agent and the control plane and not the user plane; after the
    ...    apply VPP is the process from before, still on the option it
    ...    started with, and the user plane says it owes a restart.
    ${vpp} =    Process Of    vpp_main
    ${plan} =    In The Guest Should Succeed    osvbng update plan /root/conf.bundle
    Should Contain    ${plan}    restarts the agent: VPP keeps forwarding
    Should Not Contain    ${plan}    restarts the user plane
    In The Guest Should Succeed    osvbng update apply /root/conf.bundle
    The Release Running Should Be    0.0.6
    Process Should Be    vpp_main    ${vpp}
    The Sessions Held
    Wait Until Keyword Succeeds    30s    1s    Restart Should Be Pending    true
    VPP Log Level Should Be    notice

The Operator's Restart Starts VPP On The New Option With The Subscribers Back
    [Documentation]    The restart the update owed (ADR 0049): a new VPP
    ...    reads the option, nothing is owed any more and the sessions
    ...    are back from the mirror.
    ${vpp} =    Process Of    vpp_main
    Restart The Dataplane    the option 0.0.6 renders
    Process Should Not Be    vpp_main    ${vpp}
    VPP Log Level Should Be    info
    Restart Should Be Pending    false
    The Sessions Held

A Rollback From The New VPP Option Owes The Restart Again
    [Documentation]    Going back to 0.0.1 keeps the VPP that reads the
    ...    option 0.0.1 does not render, so the restart is owed again
    ...    until the operator makes it.
    ${vpp} =    Process Of    vpp_main
    In The Guest Should Succeed    osvbng update rollback
    The Release Running Should Be    0.0.1
    Process Should Be    vpp_main    ${vpp}
    Wait Until Keyword Succeeds    30s    1s    Restart Should Be Pending    true
    VPP Log Level Should Be    info
    Restart The Dataplane    back to 0.0.1's options
    VPP Log Level Should Be    notice
    Restart Should Be Pending    false
    The Sessions Held

A Later Release That Refuses The Running Configuration Is Refused By Its Plan And Its Apply
    [Documentation]    #1072, ADR 0149: 0.0.7 has a rule the first
    ...    release has not, which a system description 0.0.1 took does
    ...    not pass. 0.0.7's own command plans the update (ADR 0126
    ...    point 8), reads the running configuration from the control
    ...    plane that is up and refuses with the rule and what it names,
    ...    with the plan printed and nothing stopped. The apply refuses
    ...    the same from the store with nothing changed. The description
    ...    set to another, the plan passes.
    ${cp} =    Process Of    osvbng-cp
    In The Guest Should Succeed    osvbng configure
    In The Guest Should Succeed    osvbng set /system/config/description refused-by-later
    In The Guest Should Succeed    osvbng commit -m "a description 0.0.7 refuses"
    ${rc}    ${plan} =    In The Guest    osvbng update plan /root/later.bundle
    Should Be Equal As Integers    ${rc}    1    ${plan}
    Should Contain    ${plan}    restarts the control plane
    Should Contain    ${plan}    refuses the running configuration:
    Should Contain    ${plan}    e2e-later-description: system description refused-by-later is refused by this release
    Should Contain    ${plan}    an update to it is refused
    Process Should Be    osvbng-cp    ${cp}
    ${rc}    ${out} =    In The Guest    osvbng update apply /root/later.bundle
    Should Be Equal As Integers    ${rc}    1    ${out}
    Should Contain    ${out}    refuses the running configuration, nothing was changed
    Should Contain    ${out}    system description refused-by-later is refused by this release
    The Release Running Should Be    0.0.1
    The Sessions Held
    In The Guest Should Succeed    osvbng configure
    In The Guest Should Succeed    osvbng set /system/config/description a-box
    In The Guest Should Succeed    osvbng commit -m "a description 0.0.7 takes"

A Later Release Reads The Sessions, The Data And The Configuration The First Wrote
    [Documentation]    #860, ADR 0126's amendment point 2, ADR 0128:
    ...    0.0.7's control plane reads fields of every session's kept
    ...    request that 0.0.1 never read, for the sessions 0.0.1
    ...    admitted and with no renewal between; it moves the data to
    ...    format 3; and the configuration 0.0.1 wrote loads under its
    ...    schema, which a commit to the leaf only it has proves. VPP is
    ...    the process from before.
    ${vpp} =    Process Of    vpp_main
    ${plan} =    In The Guest Should Succeed    osvbng update plan /root/later.bundle
    Should Contain    ${plan}    restarts the control plane
    Should Not Contain    ${plan}    restarts the user plane
    ${since} =    In The Guest Should Succeed    date -u +%Y-%m-%dT%H:%M:%S
    In The Guest Should Succeed    osvbng update apply /root/later.bundle
    The Release Running Should Be    0.0.7
    Process Should Be    vpp_main    ${vpp}
    The Sessions Held
    ${probes} =    In The Guest Should Succeed
    ...    journalctl -u osvbng-cp --since "${since}" --utc -o cat --no-pager | grep -F '"msg":"request probe"'
    Should Match Regexp    ${probes}    "protocol":"IPOE","dhcpv4_options":"\\[53
    Should Match Regexp    ${probes}    "protocol":"PPPOE","pppoe_tags":"\\[[^"]*0x0101
    ${format} =    In The Guest Should Succeed    cat /var/lib/osvbng-cp/FORMAT
    Should Be Equal    ${format.strip()}    3
    In The Guest Should Succeed    osvbng configure
    In The Guest Should Succeed    osvbng set /system/config/e2e-later on
    In The Guest Should Succeed    osvbng commit -m "a leaf only 0.0.7 has"

A Rollback To A Release That Cannot Load The Configuration Is Refused Before Anything Changes
    [Documentation]    #860: 0.0.1 has no node for the leaf 0.0.7's
    ...    configuration sets, and would stop on it at its start. The
    ...    rollback has 0.0.1's own control plane check the running
    ...    configuration first, refuses with the node named, and starts
    ...    0.0.7's control plane again with nothing changed.
    ${rc}    ${out} =    In The Guest    osvbng update rollback
    Should Be Equal As Integers    ${rc}    1    ${out}
    Should Contain    ${out}    refuses the running configuration, nothing was changed
    Should Contain    ${out}    e2e-later
    The Release Running Should Be    0.0.7
    ${format} =    In The Guest Should Succeed    cat /var/lib/osvbng-cp/FORMAT
    Should Be Equal    ${format.strip()}    3
    The Sessions Held

A Rollback From The Later Release Converts Its Data Back First
    [Documentation]    ADR 0098 point 7: with the leaf deleted and
    ...    committed, the rollback goes ahead: 0.0.1 reads format 2, so
    ...    0.0.7 converts the data back before 0.0.1's packages go in,
    ...    and 0.0.1 starts on it with the sessions held. The leaf is
    ...    still in a generation of the history, which 0.0.1 leaves out
    ...    of its own.
    In The Guest Should Succeed    osvbng configure
    In The Guest Should Succeed    osvbng delete /system/config/e2e-later
    In The Guest Should Succeed    osvbng commit -m "the leaf out before going back"
    ${vpp} =    Process Of    vpp_main
    ${out} =    In The Guest Should Succeed    osvbng update rollback
    Should Contain    ${out}    converting the control plane's data from format 3 back to format 2
    The Release Running Should Be    0.0.1
    ${format} =    In The Guest Should Succeed    cat /var/lib/osvbng-cp/FORMAT
    Should Be Equal    ${format.strip()}    2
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

A Killed VPP And A Restarted Unit Keep The User Plane's Kernel Devices
    [Documentation]    ADR 0120 points 1 and 11 on a host: the devices
    ...    in the dataplane namespace are the kernel's to keep. After a
    ...    VPP killed under the agent, and after the whole unit
    ...    restarted (the supervisor, FRR and VPP new), each device is
    ...    there under its name with the index it had: none was removed
    ...    and made again.
    ${devices} =    Dataplane Devices
    Should Not Be Empty    ${devices}    the user plane has no kernel device to keep
    ${vpp} =    Process Of    vpp_main
    In The Guest Should Succeed    kill -9 ${vpp}
    Wait Until Keyword Succeeds    60s    1s    Process Should Not Be    vpp_main    ${vpp}
    Wait Until Keyword Succeeds    120s    2s    The User Plane Is Converged
    ${now} =    Dataplane Devices
    Should Be Equal    ${now}    ${devices}    the devices changed across a VPP restart
    In The Guest Should Succeed    systemctl restart osvbng-up
    Wait Until Keyword Succeeds    120s    2s    The User Plane Is Converged
    ${now} =    Dataplane Devices
    Should Be Equal    ${now}    ${devices}    the devices changed across a restart of the unit

Removing The Packages Stops The User Plane And Leaves No Device Of Its Own
    [Documentation]    ADR 0120 point 11, osvbng #780: removing the
    ...    dataplane package is the user plane stopped for good. Its
    ...    unit is stopped and disabled, no VPP and no FRR daemon is
    ...    left, the dataplane namespace is gone and with it every
    ...    device made there; the host's own interfaces are the ones
    ...    of before. The control plane is not the package's and runs
    ...    on.
    ${devices} =    Dataplane Devices
    Should Not Be Empty    ${devices}    the user plane has no kernel device to remove
    ${host} =    In The Guest Should Succeed    ip -o link show | cut -d: -f2 | sort
    In The Guest Should Succeed    DEBIAN_FRONTEND=noninteractive apt-get remove -y --allow-change-held-packages osvbng-dataplane osvbng-up
    ${rc}    ${out} =    In The Guest    dpkg-query -W -f "\\\${db:Status-Status} " osvbng-up osvbng-dataplane
    Should Not Contain    ${out}    installed    the packages are still there: ${out}
    Unit Should Be    osvbng-up    inactive
    ${rc}    ${out} =    In The Guest    pgrep -x -l "vpp_main|zebra|bgpd|watchfrr|osvbng-up"
    Should Not Be Equal As Integers    ${rc}    0    the user plane still runs: ${out}
    ${namespaces} =    In The Guest Should Succeed    ip netns list
    Should Not Contain    ${namespaces}    dataplane
    ${now} =    In The Guest Should Succeed    ip -o link show | cut -d: -f2 | sort
    Should Be Equal    ${now}    ${host}    the host's interfaces changed with the removal
    Unit Should Be    osvbng-cp    active

*** Keywords ***
Restart Should Be Pending
    [Arguments]    ${pending}
    ${out} =    State Leaf In The Guest    /user-planes/user-plane[name=${logical-up}]/state/pending-dataplane-restart
    Should Contain    ${out}    ${pending}

Restart The Dataplane
    [Documentation]    The operator's restart (ADR 0049), answered once
    ...    the user plane reports its new dataplane life.
    [Arguments]    ${why}
    In The Guest Should Succeed
    ...    osvbng request user-planes user-plane ${logical-up} restart-dataplane acknowledge-disruption true -m "${why}"
    Wait Until Keyword Succeeds    120s    2s    The User Plane Is Converged

Package Should Not Be Installed
    [Arguments]    ${package}
    ${rc}    ${out} =    In The Guest    dpkg-query -W -f "\\\${db:Status-Status}" ${package}
    Should Not Be Equal    ${out.strip()}    installed    ${package} is installed

Dataplane Devices
    [Documentation]    The kernel devices of the user plane's namespace
    ...    but its loopback, each as its index and its name: the same
    ...    line later is the same device, never one made again under
    ...    the name.
    ${out} =    In The Guest Should Succeed    ip -n dataplane -o link show | cut -d: -f1,2 | grep -v ": lo$" | sort
    RETURN    ${out}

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

VPP Log Level Should Be
    [Documentation]    The log level the running VPP read from its
    ...    startup.conf (src/vlib/log.c, show logging configuration):
    ...    notice by default, info with 0.0.6's option.
    [Arguments]    ${level}
    ${out} =    In The Guest Should Succeed    vppctl -s /run/vpp/cli.sock show logging configuration
    Should Match Regexp    ${out}    (?m)^\\s+Log Level:\\s+${level}\\s*$

The Sessions Held
    Wait Until Keyword Succeeds    90s    2s    The User Plane Is Converged
    Wait Until Keyword Succeeds    60s    2s
    ...    Every Session Flow Moves    ${subscribers}    ${sessions}
    Verify No Session Flaps    ${subscribers}
    Sessions Established Should Be    ${subscribers}    ${sessions}
    Subscribers On The Control Plane Should Be    ${sessions}

Deploy Box
    ${standing} =    Lab Is Standing    ${lab-file}
    ${running} =    Guest Is Running
    IF    ${standing} and ${running}    RETURN
    Run And Return Rc And Output    ${HOST_VM} down ${GUEST_DIR}
    Make Host Work Directory
    ${result} =    Run Process    ${HOST_BUNDLES}    ${bundles}    stderr=STDOUT    timeout=20min
    Should Be Equal As Integers    ${result.rc}    0    the releases did not build: ${result.stdout}
    Create Host Bridge    ${acc-bridge}
    Create Host Bridge    ${core-bridge}
    # No CP container here: the host's CP data directory is not ours.
    Deploy Topology    ${lab-file}    fresh_cp=${False}
    ${result} =    Run Process    ${HOST_VM}    up    ${GUEST_DIR}    ${acc-bridge}    ${core-bridge}    stderr=STDOUT    timeout=20min
    Should Be Equal As Integers    ${result.rc}    0    the guest did not start: ${result.stdout}
    Wait For The Guest    300
    # What an operator downloads, and the lab's configuration; the
    # run's key as a self-builder installs one (ADR 0098 point 8).
    ${result} =    Run Process    ${HOST_VM}    put    ${GUEST_DIR}
    ...    ${bundles}/osvbng    ${bundles}/first.bundle    ${bundles}/first.bundle.sig
    ...    ${bundles}/second.bundle    ${bundles}/second.bundle.sig
    ...    ${bundles}/broken.bundle    ${bundles}/broken.bundle.sig
    ...    ${bundles}/deps.bundle    ${bundles}/deps.bundle.sig
    ...    ${bundles}/floor.bundle    ${bundles}/floor.bundle.sig
    ...    ${bundles}/conf.bundle    ${bundles}/conf.bundle.sig
    ...    ${bundles}/later.bundle    ${bundles}/later.bundle.sig
    ...    ${bundles}/altered.bundle    ${bundles}/altered.bundle.sig
    ...    ${bundles}/test.pub    ${CURDIR}/config/cp/config.json    /root/    stderr=STDOUT
    Should Be Equal As Integers    ${result.rc}    0    ${result.stdout}
    In The Guest Should Succeed    install -D -m 0644 /root/test.pub /etc/osvbng/release-keys/test.pub

Destroy Box
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Capture Guest Logs    ${lab-name}    ${TEST_LOG_DIR}
    ${keep} =    Lab Is Kept
    IF    not ${keep}    Run And Return Rc And Output    ${HOST_VM} down ${GUEST_DIR}
    Destroy Topology    ${lab-file}
    Delete Host Bridge    ${acc-bridge}
    Delete Host Bridge    ${core-bridge}
