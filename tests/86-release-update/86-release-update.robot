# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The update an operator makes: from the last published release to this
one, and back (osvbng #855, ADR 0126's amendment, point 3).
tests/56-host-packages updates between releases built from one tree, so
a release that cannot read what the one before it wrote, or that
restarts more than it said, passes there and fails on the first
operator's box.

The box is the last release's own image, downloaded and checked as an
operator does, booted as a guest under KVM and installed with `osvbng
install`. This checkout is built as the release after it
(tests/lib/release-update.sh). Three subscribers stay online
throughout, each authorised and accounted by a RADIUS server: IPoE and
PPPoE, both dual stack, and a PPPoE one tunnelled to an L2TP LNS. The
update is applied with the restart its plan names, and after it and
after the rollback every session is the one it was, forwards, renews
past its lease and is accounted on, with no Accounting-Stop and no
Accounting-On.

The configuration is one the last release takes. The next release's
suite updates from this one, so what a release adds is added here once
it is published.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../host.robot

Suite Setup         Deploy Box
Suite Teardown      Destroy Box

*** Variables ***
${lab-name}         osvbng-release-update
${lab-file}         ${CURDIR}/86-release-update.clab.yml
${subscribers}      clab-${lab-name}-subscribers
${freeradius}       clab-${lab-name}-freeradius
${acc-bridge}       osvbng-acc-upd
${core-bridge}      osvbng-core-upd
${files}            ${HOST_WORK}/release-update
${logical-up}       up-vm-1
${candidate}        99.0.0
@{own-packages}     osvbng    osvbng-cp    osvbng-up
${sessions}         3

*** Test Cases ***
The Last Release Installs From Its Own Image
    [Documentation]    The node step of `osvbng install` in the image,
    ...    the reboot it asks for, and a configuration committed.
    In The Guest Should Succeed    osvbng install --answers /root/answers.json
    The Release Running Should Be    ${from}    osvbng-cp
    ${boot} =    In The Guest Should Succeed    cat /proc/sys/kernel/random/boot_id
    In The Guest Should Succeed    osvbng configure
    In The Guest Should Succeed    osvbng set / "$(cat /root/config.json)"
    In The Guest Should Succeed    osvbng commit -m "the lab's configuration"
    In The Guest    systemctl reboot
    Wait Until Keyword Succeeds    300s    2s    The Guest Has Booted Again    ${boot}
    Wait Until Keyword Succeeds    180s    2s    The User Plane Is Converged
    The Release Running Should Be    ${from}    osvbng-cp    osvbng-up

An IPoE, A PPPoE And A Tunnelled Subscriber Come Online On It
    FreeRADIUS Ready    ${freeradius}
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${sessions}
    The Sessions Hold
    Wait Until Keyword Succeeds    30s    1s    Radius Event Count Should Be    ${freeradius}    Start    ${sessions}
    ${ids} =    Accounting Sessions
    Set Suite Variable    ${ids}
    # The control plane's own start said Accounting-On, before the first
    # session.
    ${on} =    Radius Event Count    ${freeradius}    Accounting-On
    Set Suite Variable    ${on}

The Update To This Release Keeps Every Session
    [Documentation]    The plan, then the apply with the restart the
    ...    plan names and no other.
    [Tags]    slow
    ${plan} =    In The Guest Should Succeed    osvbng update plan /root/candidate.bundle
    Log    ${plan}    console=yes
    Should Contain    ${plan}    osvbng ${candidate} over ${from}
    ${flag} =    Set Variable If    '--restart-dataplane' in $plan    --restart-dataplane    ${EMPTY}
    ${vpp} =    Process Of    vpp_main
    In The Guest Should Succeed    osvbng update apply ${flag} /root/candidate.bundle
    The Release Running Should Be    ${candidate}    osvbng-cp    osvbng-up
    IF    not $flag    Process Should Be    vpp_main    ${vpp}
    The Sessions Were Kept

The Rollback To The Last Release Keeps Every Session
    [Tags]    slow
    ${vpp} =    Process Of    vpp_main
    ${rc}    ${out} =    In The Guest    osvbng update rollback
    IF    ${rc} != 0
        Should Contain    ${out}    --restart-dataplane
        In The Guest Should Succeed    osvbng update rollback --restart-dataplane
    ELSE
        Process Should Be    vpp_main    ${vpp}
    END
    The Release Running Should Be    ${from}    osvbng-cp    osvbng-up
    The Sessions Were Kept

Every Subscriber's Record Is Whole At The End
    [Documentation]    The subscribers leave: one Stop each, of the
    ...    session each one's Start opened before the update.
    Stop BNG Blaster    ${subscribers}
    Wait Until Keyword Succeeds    30s    1s    Radius Event Count Should Be    ${freeradius}    Stop    ${sessions}
    ${records} =    Radius Records    ${freeradius}
    ${stopped} =    Evaluate    sorted({r['id'] for r in $records if r['status'] == 'Stop'})
    Should Be Equal    ${stopped}    ${ids}
    Subscribers On The Control Plane Should Be    0

*** Keywords ***
The Sessions Hold
    Wait Until Keyword Succeeds    120s    1s    The User Plane Is Converged
    Wait Until Keyword Succeeds    60s    1s    Every Session Flow Moves    ${subscribers}    2
    # BNG Blaster sends the downstream of a subscriber behind a LAC as
    # plain IP (osvbng #882), so of the tunnelled one the upstream is what
    # crosses the box's tunnel.
    ${was} =    Session Traffic Field    ${subscribers}    3    upstream-ipv4-rx-packets
    Wait Until Keyword Succeeds    10s    1s    The Tunnel Carries More Than    ${was}
    Verify No Session Flaps    ${subscribers}
    Sessions Established Should Be    ${subscribers}    ${sessions}
    Subscribers On The Control Plane Should Be    ${sessions}

The Sessions Were Kept
    [Documentation]    They hold now; they hold once every lease and
    ...    lifetime of the configuration (60 s) has run out unless it
    ...    was renewed, and an interim has been due; and their
    ...    accounting went on under the ids it had, counting up.
    The Sessions Hold
    ${before} =    Accounted Octets
    Sleep    75s    every lease has been renewed, and an interim update sent for each
    The Sessions Hold
    ${now} =    Accounting Sessions
    Should Be Equal    ${now}    ${ids}    the sessions' accounting ids changed
    Radius Event Count Should Be    ${freeradius}    Start    ${sessions}
    Radius Event Count Should Be    ${freeradius}    Stop    0
    Radius Event Count Should Be    ${freeradius}    Accounting-On    ${on}
    ${after} =    Accounted Octets
    FOR    ${id}    IN    @{ids}
        Should Be True    ${after}[${id}] > ${before}[${id}]    ${id} is accounted no further than ${before}[${id}] octets: ${after}
    END

The Tunnel Carries More Than
    [Arguments]    ${was}
    ${now} =    Session Traffic Field    ${subscribers}    3    upstream-ipv4-rx-packets
    Should Be True    ${now} > ${was}    nothing arrives at the LNS: still ${was} packets

Accounting Sessions
    ${records} =    Radius Records    ${freeradius}
    ${open} =    Evaluate    sorted({r['id'] for r in $records if r['status'] == 'Start'})
    RETURN    ${open}

Accounted Octets
    [Documentation]    The highest count of octets both ways the server
    ...    has for each session.
    ${records} =    Radius Records    ${freeradius}
    ${octets} =    Evaluate    {i: max([int(r['in_octets'] or 0) + int(r['out_octets'] or 0) for r in $records if r['id'] == i]) for i in $ids}
    RETURN    ${octets}

The Release Running Should Be
    [Documentation]    dpkg holds the release's packages at the version,
    ...    and each program named runs its files.
    [Arguments]    ${version}    @{programs}
    FOR    ${package}    IN    @{own-packages}
        Installed Version Should Be    ${package}    ${version}
    END
    FOR    ${program}    IN    @{programs}
        Unit Should Be    ${program}    active
        ${exe} =    In The Guest Should Succeed    readlink /proc/$(pgrep -x ${program})/exe
        Should Be Equal    ${exe}    /usr/bin/${program}    ${program} runs a replaced file
    END

The Guest Has Booted Again
    [Arguments]    ${before}
    ${boot} =    In The Guest Should Succeed    cat /proc/sys/kernel/random/boot_id
    Should Not Be Equal    ${boot}    ${before}    the guest has not rebooted yet

Deploy Box
    ${standing} =    Lab Is Standing    ${lab-file}
    ${running} =    Guest Is Running
    IF    ${standing} and ${running}
        ${version} =    Get File    ${files}/from
        Set Suite Variable    ${from}    ${version.strip()}
        RETURN
    END
    Run And Return Rc And Output    ${HOST_VM} down ${GUEST_DIR}
    Make Host Work Directory
    ${result} =    Run Process    ${CURDIR}/../lib/release-update.sh    ${files}    stderr=STDOUT    timeout=20min
    Should Be Equal As Integers    ${result.rc}    0    the releases are not there: ${result.stdout}
    ${version} =    Get File    ${files}/from
    Set Suite Variable    ${from}    ${version.strip()}
    Log    updating from osvbng ${from}    console=yes
    Create Host Bridge    ${acc-bridge}
    Create Host Bridge    ${core-bridge}
    Deploy Topology    ${lab-file}    fresh_cp=${False}
    ${result} =    Run Process    ${HOST_VM}    up    ${GUEST_DIR}    ${acc-bridge}    ${core-bridge}    stderr=STDOUT
    ...    timeout=20min    env:OSVBNG_VM_BASE=${files}/last.qcow2
    Should Be Equal As Integers    ${result.rc}    0    the guest did not start: ${result.stdout}
    Wait For The Guest    300
    ${result} =    Run Process    ${HOST_VM}    put    ${GUEST_DIR}
    ...    ${files}/candidate.bundle    ${files}/candidate.bundle.sig    ${files}/test.pub
    ...    ${CURDIR}/config/answers.json    ${CURDIR}/config/cp/config.json    /root/    stderr=STDOUT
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
