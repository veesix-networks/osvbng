# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
A port carried by several links (ADR 0111, design/port-aggregation.md,
ledger AGG): tests/01's subscriber and core with each of the user
plane's ports bound to two kernel interfaces. The far end of access0
is an access switch whose two links are the Linux kernel's 802.3ad
bond, and the far end of core0 the core router's kernel bond, so LACP
is agreed with a partner that is not VPP's own, on both ports.

Every case reads state as it finds it and puts back what it changes,
so the suite runs again on a standing lab (ADR 0063). The members are
kernel interfaces: what only a real NIC shows (LACP frames through
DPDK, a pulled carrier) is tests/62-hw-lag's.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../frr.robot
Resource            ../gnmi.robot

Suite Setup         Deploy Aggregation Lab
Suite Teardown      Destroy Aggregation Lab

*** Variables ***
${lab-name}         osvbng-port-aggregation
${lab-file}         ${CURDIR}/61-port-aggregation.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${sw}               clab-${lab-name}-sw
${core}             clab-${lab-name}-core
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1
${up}               /user-planes/user-plane[name=up-lab-1]
${access0}          ${up}/ports/port[name=access0]
${core0}            ${up}/ports/port[name=core0]

*** Test Cases ***
UP Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Each Role Bound To Two Interfaces Is One Port Named By The Role
    [Documentation]    AGG-2, AGG-3, AGG-12: the user plane advertises
    ...    port_aggregation; VPP holds a bond named by each role with
    ...    its members named by the role and their position (its bond
    ...    listing keeps VPP's own name for the bond, so the members
    ...    say which it is), and the circuit's sub-interface rides the
    ...    bond.
    Wait For Audit Clean    ${cp}    up-lab-1
    State Leaf Should Be    ${cp}    ${up}/state/capabilities/port-aggregation    True
    ${bonds} =    Execute VPP Command    ${up1}    show bond details
    FOR    ${role}    IN    access0    core0
        Should Match Regexp    ${bonds}    mode: lacp\\n\\s+load balance: l34\\n\\s+number of active members: \\d(\\n\\s+${role}-m\\d)*\\n\\s+number of members: 2\\n\\s+${role}-m0\\n\\s+${role}-m1
        ${port} =    VPP Interface    ${up1}    ${role}
        Should Be Equal    ${port}[state]    up    ${role} is down
    END
    ${ifs} =    Execute VPP Command    ${up1}    show interface
    Should Contain    ${ifs}    access0.    the circuit's sub-interface is not on the bond

Both Members Of Each Port Agree LACP With The Kernel's Bond
    [Documentation]    AGG-8, AGG-11, AGG-19: every member is in its
    ...    aggregate and names the far end's kernel bond as its
    ...    partner, in the model's state by the member's position; the
    ...    kernel names the user plane's bond as its partner in turn.
    FOR    ${port}    ${peer}    IN    ${access0}    ${sw}    ${core0}    ${core}
        ${peermac} =    Docker Exec Should Succeed    ${peer}    cat /sys/class/net/bond0/address
        FOR    ${index}    IN    0    1
            Wait For State Leaf    ${cp}    ${port}/aggregation/members/member[index=${index}]/state/in-aggregate    True
            State Leaf Should Be    ${cp}    ${port}/aggregation/members/member[index=${index}]/state/link-up    True
            State Leaf Should Be    ${cp}    ${port}/aggregation/members/member[index=${index}]/state/partner-system-id    ${peermac.strip()}
        END
        Wait For State Leaf    ${cp}    ${port}/state/link-up    True
    END
    ${ours} =    Bond MAC    access0
    ${kernel} =    Docker Exec Should Succeed    ${sw}    cat /proc/net/bonding/bond0
    Should Contain    ${kernel}    Partner Mac Address: ${ours}    the switch's bond does not name ours as its partner
    Should Not Contain    ${kernel}    Partner Mac Address: 00:00:00:00:00:00

The Routing Stack Runs Over The Aggregated Core Port
    [Documentation]    AGG-13: the kernel mirror pair of core0 is on
    ...    the bond, OSPF is full and iBGP established across it, and
    ...    the pool reaches the core.
    Wait For OSPF Full Neighbors On Core    ${core}    1
    Wait For Core BGP Peer Established    ${core}    10.254.0.1
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Route Should Be Via    ${core}    10.1.1.0/24    10.100.1.1
    Wait Until Keyword Succeeds    30s    1s
    ...    UP FIB Should Contain    ${up1}    10.100.0.0/24

A Subscriber Comes Online Over The Aggregated Access Port
    [Documentation]    AGG-2, AGG-9, AGG-10: a dual-stack IPoE
    ...    subscriber on the QinQ circuit, its DHCP answered by the
    ...    group's virtual MAC over the bond, both members' kernel
    ...    interfaces sized for the port's MTU and two tags, and a
    ...    full-size packet verified both ways.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    Wait For Sessions In VPP    ${up1}    1
    Wait For IPv6 Sessions In VPP    ${up1}    1
    FOR    ${ifname}    IN    eth1    eth2
        ${mtu} =    Docker Exec Should Succeed    ${up1}    cat /sys/class/net/${ifname}/mtu
        Should Be Equal    ${mtu.strip()}    1508    access0's member ${ifname}
    END
    Wait For Stream Flows Verified    ${subscribers}    2
    Every Stream Flow Moves    ${subscribers}    2

A Member Lost Leaves The Port Up And The Subscriber Online
    [Documentation]    AGG-7: with one link of access0 down at the
    ...    switch the member leaves the aggregate, the port's link
    ...    stays up, the session does not flap and its traffic moves
    ...    on the other member; the link back, the member returns.
    [Teardown]    Docker Exec    ${sw}    ip link set eth1 up
    ${flapped} =    Sessions Flapped    ${subscribers}
    Docker Exec Should Succeed    ${sw}    ip link set eth1 down
    Wait For State Leaf    ${cp}    ${access0}/aggregation/members/member[index=0]/state/in-aggregate    False
    State Leaf Should Be    ${cp}    ${access0}/aggregation/members/member[index=1]/state/in-aggregate    True
    State Leaf Should Be    ${cp}    ${access0}/state/link-up    True
    Every Stream Flow Moves    ${subscribers}    2
    Sessions Flapped Should Be    ${subscribers}    ${flapped}
    Session State Should Be    ${subscribers}    1    Established
    Docker Exec Should Succeed    ${sw}    ip link set eth1 up
    Wait For State Leaf    ${cp}    ${access0}/aggregation/members/member[index=0]/state/in-aggregate    True
    Every Stream Flow Moves    ${subscribers}    2

Below Min-Links The Port's Link Is Down And Its Group Withdraws
    [Documentation]    AGG-7, AGG-17 (ADR 0111 point 5): min-links 2
    ...    applies live, with no restart pending; one member down then
    ...    takes the port's link down though the bond still forwards,
    ...    and the group that tracks the port stops advertising its
    ...    pool; the member back, the link and the pool return.
    [Teardown]    Run Keywords    Docker Exec    ${sw}    ip link set eth2 up
    ...    AND    Configure CP    ${cp}    ${CURDIR}/config/cp/min-links-1.json
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/min-links-2.json
    Wait For Audit Clean    ${cp}    up-lab-1
    State Leaf Should Be    ${cp}    ${up}/state/pending-dataplane-restart    False
    State Leaf Should Be    ${cp}    ${access0}/state/link-up    True
    Docker Exec Should Succeed    ${sw}    ip link set eth2 down
    Wait For State Leaf    ${cp}    ${access0}/state/link-up    False
    Wait Until Keyword Succeeds    30s    1s    Core Route Should Be Absent    ${core}    10.1.1.0/24
    Docker Exec Should Succeed    ${sw}    ip link set eth2 up
    Wait For State Leaf    ${cp}    ${access0}/state/link-up    True
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Route Should Be Via    ${core}    10.1.1.0/24    10.100.1.1
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/min-links-1.json
    Wait For Audit Clean    ${cp}    up-lab-1

An Agent Restart Adopts The Aggregates And Flaps Nothing
    [Documentation]    AGG-18: the agent killed and back finds its
    ...    bonds by name and takes them as they are; LACP is VPP's and
    ...    never notices, so the switch's bond counts no new partner
    ...    churn, the session does not flap and its traffic moves.
    ${flapped} =    Sessions Flapped    ${subscribers}
    ${mac} =    Bond MAC    access0
    ${attached} =    Count Log Lines    ${up1}    "msg":"aggregated port","port":"access0"
    Kill Agent    ${up1}
    Wait For New Log Line    ${up1}    "msg":"aggregated port","port":"access0"    ${attached}    60s
    Log Line Present    ${up1}    "msg":"aggregated port","port":"access0"    "adopted":true
    Wait For Audit Clean    ${cp}    up-lab-1
    ${after} =    Bond MAC    access0
    Should Be Equal    ${after}    ${mac}
    FOR    ${index}    IN    0    1
        Wait For State Leaf    ${cp}    ${access0}/aggregation/members/member[index=${index}]/state/in-aggregate    True
    END
    Every Stream Flow Moves    ${subscribers}    2
    Sessions Flapped Should Be    ${subscribers}    ${flapped}

A Change Of The Hash Waits For A Dataplane Restart And Keeps The Bond's MAC
    [Documentation]    AGG-4, AGG-6 (ADR 0111 points 4 and 6): the hash
    ...    is fixed when VPP makes the bond, so the commit must
    ...    acknowledge dataplane-restart, the user plane reports the
    ...    restart pending and the running bond keeps its hash; the
    ...    operator's restart makes the bond with the new one, under
    ...    the same MAC, and both members agree LACP again. The
    ...    teardown puts the hash back the same way.
    [Teardown]    Restore The Hash
    ${mac} =    Bond MAC    access0
    ${rc}    ${out} =    Configure CP    ${cp}    ${CURDIR}/config/cp/hash-l2.json
    Should Not Be Equal As Integers    ${rc}    0    a change of the hash committed without its acknowledgement
    Should Contain    ${out}    dataplane-restart
    Configure CP Acknowledging Should Succeed    ${cp}    ${CURDIR}/config/cp/hash-l2.json    dataplane-restart
    Wait For State Leaf    ${cp}    ${up}/state/pending-dataplane-restart    True
    ${bonds} =    Execute VPP Command    ${up1}    show bond details
    Should Match Regexp    ${bonds}    load balance: l34\\n\\s+number of active members: \\d(\\n\\s+access0-m\\d)*\\n\\s+number of members: 2\\n\\s+access0-m0
    ${epochs} =    Count Log Lines    ${up1}    dataplane epoch started
    Invoke Action    ${cp}    ${up}/restart-dataplane    {"acknowledge-disruption": true, "message": "the hash of access0"}
    Wait For New Dataplane Epoch    ${up1}    ${epochs}    90s
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For State Leaf    ${cp}    ${up}/state/pending-dataplane-restart    False
    ${bonds} =    Execute VPP Command    ${up1}    show bond details
    Should Match Regexp    ${bonds}    load balance: l2\\n\\s+number of active members: \\d(\\n\\s+access0-m\\d)*\\n\\s+number of members: 2\\n\\s+access0-m0
    ${after} =    Bond MAC    access0
    Should Be Equal    ${after}    ${mac}    the bond's MAC moved with the dataplane's life
    FOR    ${index}    IN    0    1
        Wait For State Leaf    ${cp}    ${access0}/aggregation/members/member[index=${index}]/state/in-aggregate    True
    END
    Wait For Sessions Established    ${subscribers}    1

*** Keywords ***
Deploy Aggregation Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy Aggregation Lab
    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    61-port-aggregation    ${cover-nodes}

Restore The Hash
    [Documentation]    The hash back at its default and a dataplane
    ...    made with it, so the suite finds on a standing lab what a
    ...    new one starts with; nothing to do when the case never
    ...    changed it.
    Configure CP Acknowledging Should Succeed    ${cp}    ${CURDIR}/config/cp/hash-l34.json    dataplane-restart
    Wait For Audit Clean    ${cp}    up-lab-1
    ${pending} =    State Leaf    ${cp}    ${up}/state/pending-dataplane-restart
    IF    not ${pending}    RETURN
    ${epochs} =    Count Log Lines    ${up1}    dataplane epoch started
    Invoke Action    ${cp}    ${up}/restart-dataplane    {"acknowledge-disruption": true, "message": "the hash of access0 back"}
    Wait For New Dataplane Epoch    ${up1}    ${epochs}    90s
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Sessions Established    ${subscribers}    1

Bond MAC
    [Documentation]    The MAC of a role's bond in VPP, which with LACP
    ...    is the actor's system id.
    [Arguments]    ${role}
    ${hw} =    Execute VPP Command    ${up1}    show hardware-interfaces ${role}
    ${m} =    Get Regexp Matches    ${hw}    Ethernet address ([0-9a-f:]+)    1
    Should Not Be Empty    ${m}    no bond ${role}: ${hw}
    RETURN    ${m}[0]
