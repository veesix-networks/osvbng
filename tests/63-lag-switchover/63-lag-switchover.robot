# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
A resilience group whose members' ports are aggregated (ADR 0111 point
5, design/port-aggregation.md, ledger AGG-17; rule 10): tests/03's two
user planes, core and three dual-stack subscribers, with access0 and
core0 of each user plane carried by two links. The far end of every
aggregate is a Linux kernel 802.3ad bond: two on the access switch,
bridged with the subscribers, and two on the core router.

What it proves is that a group sees an aggregated port as it sees any
port: the operator's switchover moves the subscribers both ways within
a second, a member lost on the active's port moves nothing while the
port stays up, and an aggregate that falls below its minimum is a port
whose link fell, so the control plane hands the group to the other
member, in both directions. How a group announces and what the core
does at each step are tests/03's cases and are not repeated here.

Every case reads state as it finds it and puts back what it changes,
so the suite runs again on a standing lab (ADR 0063).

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

Suite Setup         Deploy Lag Switchover Lab
Suite Teardown      Destroy Lag Switchover Lab

*** Variables ***
${lab-name}         osvbng-lag-switchover
${lab-file}         ${CURDIR}/63-lag-switchover.clab.yml
${config}           ${CURDIR}/../03-srg-switchover/config/cp
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${sw}               clab-${lab-name}-sw
${core}             clab-${lab-name}-core
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1 up2
${session-count}    3
${pool}             10.1.1.0/24
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
# Six session-traffic flows per dual-stack session: IPv4, the IA_NA
# address and the delegated prefix's ::1, each both ways.
${flows}            6
@{families}         ipv4    ipv6    ipv6pd

*** Test Cases ***
Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

Configuration Commits Over gNMI
    [Documentation]    tests/03's configuration unchanged: nothing in it
    ...    says a port is carried by two links, the binding on each
    ...    node does (ADR 0111 point 1).
    Configure CP Should Succeed    ${cp}    ${config}/config.json
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2

Every Member Of Both Ports Agrees LACP On Both User Planes
    [Documentation]    AGG-8, AGG-11: each user plane's access0 and
    ...    core0 hold both members in the aggregate, and each names the
    ...    kernel bond at its far end as the partner, so the two
    ...    user planes' aggregates on one switch are two LAGs and not
    ...    one.
    FOR    ${logical}    ${swbond}    ${corebond}    IN    up-lab-1    bond0    bond0    up-lab-2    bond1    bond1
        FOR    ${port}    ${peer}    ${bond}    IN    access0    ${sw}    ${swbond}    core0    ${core}    ${corebond}
            ${peermac} =    Docker Exec Should Succeed    ${peer}    cat /sys/class/net/${bond}/address
            FOR    ${index}    IN    0    1
                Wait For State Leaf    ${cp}    /user-planes/user-plane[name=${logical}]/ports/port[name=${port}]/aggregation/members/member[index=${index}]/state/in-aggregate    True
                State Leaf Should Be    ${cp}    /user-planes/user-plane[name=${logical}]/ports/port[name=${port}]/aggregation/members/member[index=${index}]/state/partner-system-id    ${peermac.strip()}
            END
            Wait For Port Link    ${cp}    ${logical}    ${port}    up
        END
    END

Group Is Active On up1 And Backup On up2
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait For Member Ready    ${cp}    up-lab-1
    Wait For Member Ready    ${cp}    up-lab-2

Both Members Peer With The Core Over Their Aggregated Core Ports
    [Documentation]    AGG-13 on both members: OSPF and iBGP across each
    ...    core0, and the core's best path for the pool on the active.
    Wait For OSPF Full Neighbors On Core    ${core}    2
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up1}

Subscribers Come Online Through up1 And Are Staged On up2
    [Documentation]    The three dual-stack subscribers over the
    ...    aggregated access port of the active, every flow verified
    ...    both ways, and the same sessions installed on the backup.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For Sessions In VPP    ${up1}    ${session-count}
    Wait For IPv6 Sessions In VPP    ${up1}    ${session-count}
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=${flows}
    Wait For Sessions In VPP    ${up2}    ${session-count}
    Wait For IPv6 Sessions In VPP    ${up2}    ${session-count}

Switchover To up2 Moves The Subscribers Within A Second
    [Documentation]    AGG-17 (rule 10): the operator's switchover with
    ...    both members' ports aggregated. The switch learns the
    ...    group's virtual MAC on up2's bond from its announcement and
    ...    the core's path follows; no flow of any subscriber lost
    ...    more than a second either way and no session renegotiated.
    Move The Group    ${config}/active-up2.json    ${up2}    up-lab-2    up-lab-1    ${lo-up2}

Switchover Back To up1 Moves The Subscribers Within A Second
    [Documentation]    AGG-17 in the other direction.
    Move The Group    ${config}/active-up1.json    ${up1}    up-lab-1    up-lab-2    ${lo-up1}

A Member Lost On The Active's Port Moves Nothing
    [Documentation]    AGG-7 under a group: one link of up1's access0
    ...    down at the switch leaves the port up, so the group stays
    ...    where it is, nothing is promoted and the subscribers' flows
    ...    move on the other member of the aggregate.
    [Teardown]    Docker Exec    ${sw}    ip link set eth1 up
    ${promoted} =    Count Log Lines    ${cp}    "msg":"promoted on port down"
    ${flapped} =    Sessions Flapped    ${subscribers}
    Docker Exec Should Succeed    ${sw}    ip link set eth1 down
    Wait For State Leaf    ${cp}    /user-planes/user-plane[name=up-lab-1]/ports/port[name=access0]/aggregation/members/member[index=0]/state/in-aggregate    False
    Port Link Should Be    ${cp}    up-lab-1    access0    up
    Sleep    3s    three seconds in which the group must not move
    SRG State Should Be    ${cp}    up-lab-1    ACTIVE
    SRG State Should Be    ${cp}    up-lab-2    BACKUP
    ${after} =    Count Log Lines    ${cp}    "msg":"promoted on port down"
    Should Be Equal As Integers    ${after}    ${promoted}    the CP promoted for a port that stayed up
    ${rx0} =    IPoE Sessions RX Packets    ${up1}
    Wait Until Keyword Succeeds    10s    0.5s
    ...    IPoE Sessions RX Packets Exceed    ${up1}    ${rx0}
    Sessions Flapped Should Be    ${subscribers}    ${flapped}
    Docker Exec Should Succeed    ${sw}    ip link set eth1 up
    Wait For State Leaf    ${cp}    /user-planes/user-plane[name=up-lab-1]/ports/port[name=access0]/aggregation/members/member[index=0]/state/in-aggregate    True

Below Its Minimum The Active's Port Hands The Group To The Other Member Both Ways
    [Documentation]    AGG-17, AGG-7 (ADR 0111 point 5; TR-459 4.4.7,
    ...    ADR 0038 point 9): with min-links 2 on both members' access0,
    ...    one link of the active's port down takes the port's link
    ...    down though its other member is still in the aggregate. The
    ...    member reports the port down and the control plane promotes
    ...    the healthy one exactly as for a port whose carrier fell;
    ...    the link back, the port returns and the group stays where
    ...    it was put. Then the same from up2 back to up1.
    [Teardown]    Restore The Links And The Minimum
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/min-links-2.json
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2
    ${flapped} =    Sessions Flapped    ${subscribers}
    The Active Below Its Minimum Hands Over    eth1    up-lab-1    ${up2}    up-lab-2    ${lo-up2}
    The Active Below Its Minimum Hands Over    eth3    up-lab-2    ${up1}    up-lab-1    ${lo-up1}
    Sessions Flapped Should Be    ${subscribers}    ${flapped}

No Session Flapped And Every Flow Is Verified
    Verify No Session Flaps    ${subscribers}
    Verify Traffic Flowing    ${subscribers}    ${session-count}    flows=${flows}
    Stop BNG Blaster    ${subscribers}
    ${flapped} =    Verify Report    ${subscribers}    ${session-count}    flows=${flows}
    Should Be Equal As Integers    ${flapped}    0    ${flapped} session(s) renegotiated across the moves

*** Keywords ***
Deploy Lag Switchover Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy Lag Switchover Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Harvest Coverage    63-lag-switchover    ${cover-nodes}

Move The Group
    [Documentation]    Commits the group's new active member and
    ...    asserts the move from the subscribers' side: the members
    ...    report it, the core's best path is the new member's, both
    ...    directions are counted on the new member, and bngblaster's
    ...    sequence gaps since the baseline are within a second for
    ...    every flow.
    [Arguments]    ${file}    ${to}    ${to-logical}    ${from-logical}    ${lo}
    ${flapped} =    Sessions Flapped    ${subscribers}
    ${up}    ${down} =    Loss Of Every Session
    ${rx0} =    IPoE Sessions RX Packets    ${to}
    ${tx0} =    IPoE Sessions TX Packets    ${to}
    Configure CP Should Succeed    ${cp}    ${file}
    Wait For SRG State    ${cp}    ${to-logical}    ACTIVE
    Wait For SRG State    ${cp}    ${from-logical}    BACKUP
    Wait Until Keyword Succeeds    15s    0.5s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${lo}
    Wait Until Keyword Succeeds    10s    0.5s
    ...    IPoE Sessions RX Packets Exceed    ${to}    ${rx0}
    Wait Until Keyword Succeeds    10s    0.5s
    ...    IPoE Sessions TX Packets Exceed    ${to}    ${tx0}
    Sleep    5s    traffic after the move, so a loss that came with it is in the count
    Loss Since The Move Should Be Within A Second    ${up}    ${down}
    Sessions Flapped Should Be    ${subscribers}    ${flapped}

The Active Below Its Minimum Hands Over
    [Documentation]    One link of the active member's access0 down at
    ...    the switch, with min-links 2: the port's link is down with a
    ...    member still in the aggregate, the control plane promotes the
    ...    other member, the core's path and both directions follow, and
    ...    the link's return leaves the group where it is.
    [Arguments]    ${link}    ${from-logical}    ${to}    ${to-logical}    ${lo}
    ${promoted} =    Count Log Lines    ${cp}    "msg":"promoted on port down"
    ${rx0} =    IPoE Sessions RX Packets    ${to}
    ${tx0} =    IPoE Sessions TX Packets    ${to}
    Docker Exec Should Succeed    ${sw}    ip link set ${link} down
    Wait For Port Link    ${cp}    ${from-logical}    access0    down
    Wait For New Log Line    ${cp}    "msg":"promoted on port down"    ${promoted}    10s
    Wait For SRG State    ${cp}    ${to-logical}    ACTIVE    20s
    Wait For SRG State    ${cp}    ${from-logical}    BACKUP    20s
    State Leaf Should Be    ${cp}    /user-planes/user-plane[name=${from-logical}]/ports/port[name=access0]/aggregation/members/member[index=1]/state/in-aggregate    True
    ${promote} =    Last Log Line    ${cp}    "msg":"promoted on port down"
    Should Contain    ${promote}    "active_member":"${to-logical}"
    Wait Until Keyword Succeeds    15s    0.5s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${lo}
    Wait Until Keyword Succeeds    10s    0.5s
    ...    IPoE Sessions RX Packets Exceed    ${to}    ${rx0}
    Wait Until Keyword Succeeds    10s    0.5s
    ...    IPoE Sessions TX Packets Exceed    ${to}    ${tx0}
    Docker Exec Should Succeed    ${sw}    ip link set ${link} up
    Wait For Port Link    ${cp}    ${from-logical}    access0    up
    Wait For Member Ready    ${cp}    ${from-logical}
    SRG State Should Be    ${cp}    ${from-logical}    BACKUP
    SRG State Should Be    ${cp}    ${to-logical}    ACTIVE
    ${after} =    Count Log Lines    ${cp}    "msg":"promoted on port down"
    Should Be True    ${after} == ${promoted} + 1    the CP promoted ${after} times in all, expected one more than ${promoted}

Restore The Links And The Minimum
    Docker Exec    ${sw}    ip link set eth1 up
    Docker Exec    ${sw}    ip link set eth3 up
    Configure CP    ${cp}    ${CURDIR}/config/cp/min-links-1.json
    Configure CP    ${cp}    ${config}/active-up1.json

Loss Of Every Session
    [Documentation]    bngblaster's sequence gaps per session in both
    ...    directions, the baseline a move is measured against.
    ${up} =    Create List
    ${down} =    Create List
    FOR    ${id}    IN RANGE    1    ${session-count} + 1
        FOR    ${family}    IN    @{families}
            ${loss} =    Session Traffic Field    ${subscribers}    ${id}    upstream-${family}-loss
            Append To List    ${up}    ${loss}
            ${loss} =    Session Traffic Field    ${subscribers}    ${id}    downstream-${family}-loss
            Append To List    ${down}    ${loss}
        END
    END
    RETURN    ${up}    ${down}

Loss Since The Move Should Be Within A Second
    [Documentation]    Each flow runs at 10 pps; the gaps counted since
    ...    the baseline bound the outage each subscriber saw.
    [Arguments]    ${upstream}    ${downstream}
    ${i} =    Set Variable    ${0}
    FOR    ${id}    IN RANGE    1    ${session-count} + 1
        FOR    ${family}    IN    @{families}
            ${loss} =    Session Traffic Field    ${subscribers}    ${id}    upstream-${family}-loss
            ${delta-up} =    Evaluate    ${loss} - $upstream[${i}]
            ${loss} =    Session Traffic Field    ${subscribers}    ${id}    downstream-${family}-loss
            ${delta-down} =    Evaluate    ${loss} - $downstream[${i}]
            Log    session ${id} ${family} lost ${delta-up} upstream and ${delta-down} downstream packets    console=yes
            Should Be True    ${delta-up} <= 10    session ${id}'s ${family} upstream was down for more than a second (${delta-up} lost)
            Should Be True    ${delta-down} <= 10    session ${id}'s ${family} downstream was down for more than a second (${delta-down} lost)
            ${i} =    Evaluate    ${i} + 1
        END
    END
