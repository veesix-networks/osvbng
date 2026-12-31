# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
A port carried by two real links, with LACP through real NICs (ADR
0111, design/port-aggregation.md, AGG-19), on the osvbng-dut node with
the X520 (ADR 0107, context design/test-hosts.md). The box is
deploy/box's compose project as an operator runs it, with
nic-vfio.yml: both physical functions of the card on vfio-pci, bound
by the packages' own script, are the two links of core0. Their cables
cross to the peer node's two 10G ports, an X710, which the peer bonds
with the Linux kernel's 802.3ad (tests/lib/peer.sh bond): the partner
is not VPP and not the same card.

What tests/61-port-aggregation cannot show and this does: LACP frames
through a NIC under DPDK, a carrier that falls, a far end that stops
speaking LACP on a link that stays up, and a port on vfio-pci under
Docker Compose at all, which no suite proved before.

No subscriber is here: tests/61 has them on an aggregate, and the
node's other ports are this suite's own links. The suite takes both
10G links, so it runs alone on the nodes, never beside tests/23,
tests/57 or tests/60.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../gnmi.robot
Resource            ../hw.robot

Suite Setup         Deploy LAG Box
Suite Teardown      Destroy LAG Box

*** Variables ***
${lab-name}         osvbng-hw-lag
${box}              ${CURDIR}/../../deploy/box
${compose}          docker compose --env-file ${CURDIR}/box.env -f ${box}/docker-compose.yml -f ${box}/nic-vfio.yml
# The compose project's containers.
${cp}               osvbng-cp-1
${up}               osvbng-up-1
${redis}            osvbng-redis-1
${hw}               ${CURDIR}/../lib/hw-lag.sh
${peer}             ${CURDIR}/../lib/peer.sh
${logical-up}       up-box-1
${dpdk-ports}       core0:0000:37:00.0+0000:37:00.1
${pf0}              0000:37:00.0
${pf1}              0000:37:00.1
# The far end's address on the aggregate, and ours (config.json).
${far-cidr}         192.0.2.2/30
${far}              192.0.2.2
${core0}            /user-planes/user-plane[name=${logical-up}]/ports/port[name=core0]

*** Test Cases ***
The CP And Redis Come Up From The Compose File
    Compose Should Succeed    up -d cp redis
    Wait For Log Line    ${cp}    "msg":"gnmi serving"    30s

Configuration Commits Over gNMI Before The UP Exists
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

The UP Comes Up On Two vfio-pci Ports With No Privilege
    [Documentation]    AGG-1, AGG-3 and the compose file's nic-vfio.yml:
    ...    both functions are on vfio-pci, bound by the packages' script
    ...    before the UP started; the UP is not privileged and holds
    ...    the host's vfio devices; VPP takes each function under its
    ...    member name and the bond under the role's.
    Compose Should Succeed    up -d up
    Wait For UP Attached    ${up}    90s
    ${mode} =    Host Should Succeed    docker inspect -f "{{.HostConfig.NetworkMode}} {{.HostConfig.Privileged}}" ${up}
    Should Be Equal    ${mode}    host false
    FOR    ${pf}    IN    ${pf0}    ${pf1}
        ${driver} =    Host Should Succeed    basename $(readlink /sys/bus/pci/devices/${pf}/driver)
        Should Be Equal    ${driver}    vfio-pci
    END
    ${conf} =    Docker Exec Should Succeed    ${up}    cat /run/vpp/startup.conf
    Should Contain    ${conf}    dev ${pf0} { name core0-m0
    Should Contain    ${conf}    dev ${pf1} { name core0-m1
    Should Contain    ${conf}    plugin lacp_plugin.so { enable }
    Wait For Log Line    ${up}    "msg":"aggregated port","port":"core0","members":2    30s
    ${bonds} =    Execute VPP Command    ${up}    show bond details
    Should Match Regexp    ${bonds}    mode: lacp\\n\\s+load balance: l34\\n\\s+number of active members: \\d(\\n\\s+core0-m\\d)*\\n\\s+number of members: 2\\n\\s+core0-m0\\n\\s+core0-m1
    Wait Until Keyword Succeeds    60s    2s    UP Should Be Converged    ${cp}    ${logical-up}
    State Leaf Should Be    ${cp}    /user-planes/user-plane[name=${logical-up}]/state/capabilities/port-aggregation    True

Both Links Agree LACP With The Peer Node's Kernel Bond
    [Documentation]    AGG-8, AGG-11, AGG-19: LACP PDUs cross real NICs
    ...    in both directions, an 82599 under DPDK at this end and an
    ...    X710 under the kernel's bonding at the other. Each member is
    ...    in the aggregate and names the peer's bond as its partner;
    ...    the peer names ours, whose system id is the first function's
    ...    own MAC (AGG-4).
    FOR    ${index}    IN    0    1
        Wait For State Leaf    ${cp}    ${core0}/aggregation/members/member[index=${index}]/state/in-aggregate    True
        State Leaf Should Be    ${cp}    ${core0}/aggregation/members/member[index=${index}]/state/link-up    True
        State Leaf Should Be    ${cp}    ${core0}/aggregation/members/member[index=${index}]/state/partner-system-id    ${FAR_MAC}
    END
    Wait For State Leaf    ${cp}    ${core0}/state/link-up    True
    ${ours} =    Bond MAC
    ${kernel} =    Host Should Succeed    ${peer} bond-state
    Should Contain    ${kernel}    Partner Mac Address: ${ours}    the peer's bond does not name ours as its partner
    Should Not Contain    ${kernel}    Partner Mac Address: 00:00:00:00:00:00
    ${hw-mac} =    Execute VPP Command    ${up}    show hardware-interfaces core0-m0
    Should Contain    ${hw-mac}    Ethernet address ${ours}    the bond's MAC is not its first device's

The Aggregate Forwards
    Wait Until Keyword Succeeds    20s    2s    Far End Should Answer

The Aggregate Carries The Largest Packets
    [Documentation]    osvbng #910: packets of 9000 octets out of the
    ...    aggregate and back, whole, both links' ports having the
    ...    aggregate's MTU of 9000.
    ${out} =    Execute VPP Command    ${up}    ping ${far} size 8972 repeat 5
    ${m} =    Get Regexp Matches    ${out}    5 sent, (\\d) received    1
    Should Be Equal    ${m}    ${{['5']}}    the far end did not answer all of 5: ${out}
    ${sizes} =    Get Regexp Matches    ${out}    (\\d+) bytes from    1
    Should Be True    min(int(n) for n in $sizes) >= 8972    the answers were shorter: ${out}

A Carrier Lost On One Link Takes Its Member Out And The Port Stays Up
    [Documentation]    AGG-7: the far end of the first link set down,
    ...    its carrier falls here and the member leaves the aggregate
    ...    by its link; the port's link stays up and the far end still
    ...    answers over the other. The link back, the member returns.
    [Teardown]    Run Keyword And Ignore Error    Host Should Succeed    ${peer} link ${pf0} up
    Host Should Succeed    ${peer} link ${pf0} down
    Wait For State Leaf    ${cp}    ${core0}/aggregation/members/member[index=0]/state/link-up    False    20s
    State Leaf Should Be    ${cp}    ${core0}/aggregation/members/member[index=0]/state/in-aggregate    False
    State Leaf Should Be    ${cp}    ${core0}/aggregation/members/member[index=1]/state/in-aggregate    True
    State Leaf Should Be    ${cp}    ${core0}/state/link-up    True
    Far End Should Answer
    Host Should Succeed    ${peer} link ${pf0} up
    Wait For State Leaf    ${cp}    ${core0}/aggregation/members/member[index=0]/state/in-aggregate    True
    Far End Should Answer

A Far End That Stops Speaking LACP On A Live Link Is Taken Out By LACP Alone
    [Documentation]    AGG-8: the second link's far port leaves the
    ...    peer's bond with its link up, so nothing but LACP can tell.
    ...    The member's link stays up, LACP expires its partner and it
    ...    leaves the aggregate, and no frame of the aggregate's leaves
    ...    by it afterwards; back in the bond, it returns.
    [Teardown]    Run Keyword And Ignore Error    Host Should Succeed    ${peer} bonded ${pf1} yes
    Host Should Succeed    ${peer} bonded ${pf1} no
    Wait For State Leaf    ${cp}    ${core0}/aggregation/members/member[index=1]/state/in-aggregate    False    30s
    State Leaf Should Be    ${cp}    ${core0}/aggregation/members/member[index=1]/state/link-up    True
    State Leaf Should Be    ${cp}    ${core0}/state/link-up    True
    ${before} =    Member TX Packets    core0-m1
    Far End Should Answer
    ${after} =    Member TX Packets    core0-m1
    # LACP's own PDUs still leave by the member, a second apart; the
    # five pings would be five more.
    ${sent} =    Evaluate    ${after} - ${before}
    Should Be True    ${sent} < 4    ${sent} frames left by a member that is out of the aggregate
    Host Should Succeed    ${peer} bonded ${pf1} yes
    Wait For State Leaf    ${cp}    ${core0}/aggregation/members/member[index=1]/state/in-aggregate    True

An Agent Restart Adopts The Aggregate And The Peer Sees No Churn
    [Documentation]    AGG-18: the agent killed and back finds the bond
    ...    by its name and takes it as it is; LACP is VPP's and never
    ...    notices, so the peer's bond counts no churn on either port
    ...    and the far end still answers. The counts are the bond's
    ...    since it was made, before the box was up, so they are read on
    ...    both sides of the restart.
    ${kernel} =    Host Should Succeed    ${peer} bond-state
    ${churned} =    Get Regexp Matches    ${kernel}    (?:Actor|Partner) Churned Count: \\d+
    Length Should Be    ${churned}    4
    ${attached} =    Count Log Lines    ${up}    "msg":"aggregated port","port":"core0"
    Kill Agent    ${up}
    Wait For New Log Line    ${up}    "msg":"aggregated port","port":"core0"    ${attached}    60s
    Log Line Present    ${up}    "msg":"aggregated port","port":"core0"    "adopted":true
    Wait Until Keyword Succeeds    60s    2s    UP Should Be Converged    ${cp}    ${logical-up}
    FOR    ${index}    IN    0    1
        Wait For State Leaf    ${cp}    ${core0}/aggregation/members/member[index=${index}]/state/in-aggregate    True
    END
    ${kernel} =    Host Should Succeed    ${peer} bond-state
    ${after} =    Get Regexp Matches    ${kernel}    (?:Actor|Partner) Churned Count: \\d+
    Should Be Equal    ${after}    ${churned}    the peer counted churn across the agent's restart
    Far End Should Answer

A Member That Joins Once MPLS Is On Has It Shared Out Too
    [Documentation]    osvbng #908: an 82599 does not hash MPLS, so a
    ...    worker shares it out on each member while MPLS is on for the
    ...    aggregate. The second member, up all along, is taken out and
    ...    put back: gone from it, and there again as it joins.
    Execute VPP Command    ${up}    mpls table add 0
    Execute VPP Command    ${up}    set interface mpls core0 enable
    ${on} =    Execute VPP Command    ${up}    show mpls interface
    Should Contain    ${on}    core0    MPLS is not on for the aggregate
    MPLS Is Shared Out On    core0-m0    core0-m1
    Execute VPP Command    ${up}    bond del core0-m1
    MPLS Is Shared Out On    core0-m0
    Execute VPP Command    ${up}    bond add core0 core0-m1
    MPLS Is Shared Out On    core0-m0    core0-m1
    Execute VPP Command    ${up}    set interface mpls core0 disable
    MPLS Is Shared Out On

A Port's Rings Are The Sizes Its Configuration Names
    [Documentation]    ADR 0148, #1065: the user plane's tx-descriptors
    ...    and core0's own rx-descriptors are a launch setting, so the
    ...    running dataplane keeps its 1024 and 1024 and a restart is
    ...    pending. Restarted, each member of the aggregate has the
    ...    sizes on its dev line and the X520 was given them, and the
    ...    aggregate agrees LACP and forwards again. Last but one in
    ...    the suite: the dataplane it leaves is not the others'.
    ${state} =    Set Variable    /user-planes/user-plane[name=${logical-up}]/state/pending-dataplane-restart
    Rings Should Be    core0-m0    1024    1024
    ${epochs} =    Count Log Lines    ${up}    dataplane epoch started
    Configure CP Acknowledging Should Succeed    ${cp}    ${CURDIR}/config/cp/rings.json    dataplane-restart
    Wait For State Leaf    ${cp}    ${state}    True
    Rings Should Be    core0-m0    1024    1024
    Invoke Action    ${cp}    /user-planes/user-plane[name=${logical-up}]/restart-dataplane    {"acknowledge-disruption": true, "message": "ring sizes"}
    Wait For New Dataplane Epoch    ${up}    ${epochs}    90s
    Wait For State Leaf    ${cp}    ${state}    False
    ${conf} =    Docker Exec Should Succeed    ${up}    cat /run/vpp/startup.conf
    Should Contain    ${conf}    name core0-m0 num-rx-queues 2 num-rx-desc 4096 num-tx-desc 2048
    Should Contain    ${conf}    name core0-m1 num-rx-queues 2 num-rx-desc 4096 num-tx-desc 2048
    Rings Should Be    core0-m0    4096    2048
    Rings Should Be    core0-m1    4096    2048
    The Aggregate Is Whole Again

A Ring Past The Card's Largest Is Cut To It And The Port Stays Up
    [Documentation]    ADR 0148 point 5: an X520 takes 8192 descriptors
    ...    a queue at most. 16384 failed every receive queue's setup
    ...    and left both members in error, the port gone until the
    ...    number was corrected; with osvbng-vpp patch 0034 the ring
    ...    is the card's largest and the aggregate forwards.
    ${state} =    Set Variable    /user-planes/user-plane[name=${logical-up}]/state/pending-dataplane-restart
    ${epochs} =    Count Log Lines    ${up}    dataplane epoch started
    Configure CP Acknowledging Should Succeed    ${cp}    ${CURDIR}/config/cp/rings-past-the-card.json    dataplane-restart
    Wait For State Leaf    ${cp}    ${state}    True
    Invoke Action    ${cp}    /user-planes/user-plane[name=${logical-up}]/restart-dataplane    {"acknowledge-disruption": true, "message": "a ring past the card"}
    Wait For New Dataplane Epoch    ${up}    ${epochs}    90s
    Wait For State Leaf    ${cp}    ${state}    False
    Rings Should Be    core0-m0    8192    2048
    Rings Should Be    core0-m1    8192    2048
    The Aggregate Is Whole Again

*** Keywords ***
Rings Should Be
    [Documentation]    The descriptors VPP gave the queues of one of the
    ...    aggregate's devices, to receive and to transmit.
    [Arguments]    ${member}    ${rx}    ${tx}
    ${hw} =    Execute VPP Command    ${up}    show hardware-interfaces ${member}
    Should Match Regexp    ${hw}    rx: queues \\d+ \\(max \\d+\\), desc ${rx} \\(
    Should Match Regexp    ${hw}    tx: queues \\d+ \\(max \\d+\\), desc ${tx} \\(
    Should Not Contain    ${hw}    Errors:    ${member} is in error: ${hw}

The Aggregate Is Whole Again
    [Documentation]    After a dataplane restart: both members back in
    ...    the aggregate and the far end answering across it.
    Wait Until Keyword Succeeds    60s    2s    UP Should Be Converged    ${cp}    ${logical-up}
    FOR    ${index}    IN    0    1
        Wait For State Leaf    ${cp}    ${core0}/aggregation/members/member[index=${index}]/state/in-aggregate    True
    END
    Far End Should Answer

Compose Should Succeed
    [Documentation]    One docker compose command on the box's files
    ...    with the suite's settings; its output.
    [Arguments]    ${command}
    ${rc}    ${out} =    Run And Return Rc And Output    ${compose} ${command} 2>&1
    Should Be Equal As Integers    ${rc}    0    docker compose ${command}: ${out}
    RETURN    ${out}

Box Is Standing
    [Documentation]    True on a kept run whose box is already up: the
    ...    suite has no containerlab topology to ask.
    ${keep} =    Lab Is Kept
    IF    not ${keep}    RETURN    ${False}
    ${rc}    ${out} =    Run And Return Rc And Output    docker inspect -f "{{.State.Running}}" ${up} 2>/dev/null
    RETURN    ${{ $rc == 0 and $out.strip() == 'true' }}

Deploy LAG Box
    [Documentation]    The card as osvbng-dut keeps it and no box from
    ...    an earlier run, then the two functions on vfio-pci and the
    ...    peer's bond. The box itself is brought up by the first
    ...    cases. On a standing box only the peer bond's MAC is read
    ...    again.
    ${standing} =    Box Is Standing
    IF    ${standing}
        ${state} =    Host Should Succeed    ${peer} bond-state
        ${m} =    Get Regexp Matches    ${state}    System MAC address: ([0-9a-f:]+)    1
        Set Suite Variable    ${FAR_MAC}    ${m}[0]
        RETURN
    END
    Run And Return Rc And Output    ${compose} down -v
    Run And Return Rc And Output    docker volume rm osvbng_cp-data osvbng_up-data
    Host Should Succeed    ${hw} reset
    ${mac} =    Host Should Succeed    ${hw} far ${far-cidr}
    Set Suite Variable    ${FAR_MAC}    ${mac.splitlines()[-1].strip()}
    Host Should Succeed    ${hw} bind ${dpdk-ports}

Destroy LAG Box
    ${keep} =    Lab Is Kept
    Create Directory    ${TEST_LOG_DIR}
    FOR    ${container}    IN    ${cp}    ${up}    ${redis}
        Run And Return Rc And Output    docker logs ${container} > ${TEST_LOG_DIR}/${lab-name}-${container}.log 2>&1
    END
    IF    ${keep}    RETURN
    Run And Return Rc And Output    ${compose} down -v
    Run Keyword And Ignore Error    Host Should Succeed    ${hw} reset

MPLS Is Shared Out On
    [Documentation]    The members named have the node, the others not.
    [Arguments]    @{members}
    FOR    ${member}    IN    core0-m0    core0-m1
        ${features} =    Execute VPP Command    ${up}    show interface ${member} features
        ${has} =    Evaluate    'dpdk-spread' in $features
        ${want} =    Evaluate    $member in $members
        Should Be Equal    ${has}    ${want}    ${member} has the node: ${has}, wanted ${want}
    END

Bond MAC
    [Documentation]    The MAC of core0's bond in VPP, which with LACP
    ...    is the actor's system id.
    ${hw-if} =    Execute VPP Command    ${up}    show hardware-interfaces core0
    ${m} =    Get Regexp Matches    ${hw-if}    Ethernet address ([0-9a-f:]+)    1
    Should Not Be Empty    ${m}    no bond core0: ${hw-if}
    RETURN    ${m}[0]

Far End Should Answer
    [Documentation]    Five pings from the dataplane to the peer's bond
    ...    across the aggregate, at most the first lost to ARP.
    ${out} =    Execute VPP Command    ${up}    ping ${far} repeat 5
    ${m} =    Get Regexp Matches    ${out}    5 sent, (\\d) received    1
    Should Not Be Empty    ${m}    no ping result: ${out}
    Should Be True    ${m}[0] >= 4    the far end answered ${m}[0] of 5: ${out}

Member TX Packets
    [Documentation]    The frames VPP has sent by one member's device.
    [Arguments]    ${member}
    ${out} =    Execute VPP Command    ${up}    show interface ${member}
    ${m} =    Get Regexp Matches    ${out}    tx packets\\s+(\\d+)    1
    RETURN    ${{ int($m[0]) if $m else 0 }}
