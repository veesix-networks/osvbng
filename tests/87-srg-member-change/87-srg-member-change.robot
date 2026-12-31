# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
A resilience group that grows and shrinks with its subscribers online
(osvbng #1057; TR-459 4.4: a subscriber group and its members; ADR
0021, rule 10). An operator with one user plane starts with a group of
one member, and a second user plane joins it later by a commit. What
tests/03 and tests/20 prove is a configured member that was away and
came back; this suite proves the commit itself, in both directions, on
tests/03's topology: two user planes, the FRR core and three dual-stack
IPoE subscribers with six flows each.

The group starts as tests/03 configures it and up2 is committed out of
it before any subscriber exists, so every subscriber comes online on a
group of one. Then, with their traffic running and no session ever
renegotiated: up2 joins and takes every session as backup; the group
moves onto the member that joined and back; a backup member leaves and
gives its sessions up; and the active member cannot be committed out
from under its subscribers.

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

Suite Setup         Deploy Member Change Lab
Suite Teardown      Destroy Member Change Lab

*** Variables ***
${lab-name}         osvbng-srg-switchover
${lab-file}         ${CURDIR}/../03-srg-switchover/03-srg-switchover.clab.yml
${base}             ${CURDIR}/../03-srg-switchover/config/cp
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc
${cover-nodes}      cp up1 up2
${session-count}    3
${pool}             10.1.1.0/24
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
# Six session-traffic flows per dual-stack session: IPv4, the IA_NA
# address and the delegated prefix's ::1, each both ways.
${flows}            6
@{families}         ipv4    ipv6    ipv6pd
${member-up1}       /access/resilience-groups/resilience-group[name=srg-1]/members/member[user-plane=up-lab-1]
${member-up2}       /access/resilience-groups/resilience-group[name=srg-1]/members/member[user-plane=up-lab-2]
# A member leaves with its port, in one commit: a user plane that held
# the group's port with circuits on it and was no member would serve
# them alone, and is refused (ADR 0149).
${port-up1}         /user-planes/user-plane[name=up-lab-1]/ports/port[name=access0]
${port-up2}         /user-planes/user-plane[name=up-lab-2]/ports/port[name=access0]

*** Test Cases ***
Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${base}/config.json
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2

The Group Is Left With One Member Before Any Subscriber
    [Documentation]    up2 is committed out of the group with its port, which leaves a
    ...    group of one: up1 active, and up2 a user plane that holds
    ...    nothing of it. The core still reaches the pool through up1.
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Member Leaves With Its Port    ${member-up2}    ${port-up2}
    Wait For Log Line    ${cp}    "msg":"component converged","component":"access"    30s
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up1}

Subscribers Come Online On The Group Of One
    [Documentation]    Three dual-stack subscribers, each with its IPv4
    ...    address, its IA_NA and its IA_PD, every flow verified both
    ...    ways. up2 is no member and holds none of them.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For Sessions In VPP    ${up1}    ${session-count}
    Wait For IPv6 Sessions In VPP    ${up1}    ${session-count}
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=${flows}
    Sessions In VPP Should Be Exactly    ${up2}    0
    Wait For Subscribers Over gNMI    ${cp}    ${session-count}
    Every Subscriber Should Read    ${cp}    resilience-group    srg-1    ${session-count}
    Every Subscriber Should Read    ${cp}    forwarding-member    up-lab-1    ${session-count}

A Second Member Joins And Takes Every Session With No Packet Lost
    [Documentation]    The operator's step: one commit adds up2 to the
    ...    group. It reports the group backup and holds every session in
    ...    both families, installed while the subscribers' traffic runs
    ...    on up1, which nothing about the commit touches: no flow loses
    ...    a packet and no session is renegotiated.
    Sleep    5s    traffic before the commit, the baseline its loss is measured from
    ${up}    ${down} =    Loss Of Every Session
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/member-up2.json
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait For Sessions In VPP    ${up2}    ${session-count}
    Wait For IPv6 Sessions In VPP    ${up2}    ${session-count}
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Sleep    5s    traffic after the commit, in which a loss it caused would be counted
    Loss Since Should Be At Most    ${up}    ${down}    0
    Verify No Session Flaps    ${subscribers}
    Every Subscriber Should Read    ${cp}    forwarding-member    up-lab-1    ${session-count}

The Group Moves Onto The Member That Joined
    [Documentation]    Rule 10: the member that joined by a commit
    ...    serves the sessions it was given. The group moves to up2, the
    ...    core's best path follows, and no subscriber loses more than a
    ...    second of traffic in either direction, as for any switchover
    ...    (tests/03).
    ${up}    ${down} =    Loss Of Every Session
    Configure CP Should Succeed    ${cp}    ${base}/active-up2.json
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up2}
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=${flows}
    Wait Until Keyword Succeeds    30s    1s
    ...    Every Subscriber Should Read    ${cp}    forwarding-member    up-lab-2    ${session-count}
    Sleep    5s    traffic on the new member, so what the move cost is all counted
    Loss Since Should Be At Most    ${up}    ${down}    10
    Verify No Session Flaps    ${subscribers}

The Active Member Cannot Be Committed Out Of The Group
    [Documentation]    A commit that removes the member the group is
    ...    active on would leave its subscribers with no forwarder
    ...    between the commit and the next member's activation. The
    ...    verifier refuses it by name, since the group's active-member
    ...    must be one of its members; the operator moves the group
    ...    first.
    ${rc}    ${output} =    Run Keyword And Ignore Error    Member Leaves With Its Port    ${member-up2}    ${port-up2}
    Should Be Equal    ${rc}    FAIL    the active member was committed out of its group: ${output}
    Should Contain    ${output}    active-member "up-lab-2" is not a member
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Verify No Session Flaps    ${subscribers}

A Member Cannot Leave While Its Port Still Carries The Group's Circuits
    [Documentation]    ADR 0149, #1057: up1, backup, committed out of
    ...    the group alone would still hold access0 and the three
    ...    circuits on it, and serve them by itself beside up2, which
    ...    is what the first run of this suite found: 27 DHCP punts
    ...    from a user plane in no group. The commit is refused with
    ...    the circuit, the port and the user plane, and nothing moves.
    ${rc}    ${output} =    Run Keyword And Ignore Error    Delete CP Config Should Succeed    ${cp}    ${member-up1}
    Should Be Equal    ${rc}    FAIL    a member left its group with the circuits still on its port: ${output}
    Should Contain    ${output}    of user-plane up-lab-1 is in no resilience-group
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    Verify No Session Flaps    ${subscribers}

A Backup Member Leaves And The Subscribers Do Not Notice
    [Documentation]    up1, now backup, is committed out with its port. It gives up
    ...    every session of the group; the subscribers stay online on
    ...    up2 and lose no packet.
    ${up}    ${down} =    Loss Of Every Session
    Member Leaves With Its Port    ${member-up1}    ${port-up1}
    Wait For Sessions Gone From VPP    ${up1}
    Wait For IPv6 Sessions Gone From VPP    ${up1}
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Sleep    5s    traffic after the commit, in which a loss it caused would be counted
    Loss Since Should Be At Most    ${up}    ${down}    0
    Verify No Session Flaps    ${subscribers}
    Sessions In VPP Should Be Exactly    ${up2}    ${session-count}
    Every Subscriber Should Read    ${cp}    forwarding-member    up-lab-2    ${session-count}

The First Member Joins Again And Takes The Group Back
    [Documentation]    The pair made again from the other side: up1
    ...    joins the group of one that up2 now is, takes every session
    ...    as backup with no packet lost, and the group moves back onto
    ...    it.
    ${up}    ${down} =    Loss Of Every Session
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/member-up1.json
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    Wait For Sessions In VPP    ${up1}    ${session-count}
    Wait For IPv6 Sessions In VPP    ${up1}    ${session-count}
    Sleep    5s    traffic after the commit, in which a loss it caused would be counted
    Loss Since Should Be At Most    ${up}    ${down}    0
    ${up}    ${down} =    Loss Of Every Session
    Configure CP Should Succeed    ${cp}    ${base}/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up1}
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=${flows}
    Sleep    5s    traffic on the member the group moved back to
    Loss Since Should Be At Most    ${up}    ${down}    10
    Verify No Session Flaps    ${subscribers}

No Session Flapped And Every Flow Is Verified
    Verify No Session Flaps    ${subscribers}
    Verify Traffic Flowing    ${subscribers}    ${session-count}    flows=${flows}
    Stop BNG Blaster    ${subscribers}
    ${flapped} =    Verify Report    ${subscribers}    ${session-count}    flows=${flows}
    Should Be Equal As Integers    ${flapped}    0    ${flapped} session(s) renegotiated while the group's members changed

*** Keywords ***
Member Leaves With Its Port
    [Documentation]    One commit takes a user plane out of the group
    ...    and the group's port off that user plane.
    [Arguments]    ${member}    ${port}
    ${result} =    Run Process    ${CONFIGURE_CP}    ${cp}    --delete    ${member}    ${port}    stderr=STDOUT
    Should Be Equal As Integers    ${result.rc}    0    the member and its port were refused: ${result.stdout}

Sessions In VPP Should Be Exactly
    [Arguments]    ${up}    ${expected}
    ${n} =    Sessions In VPP    ${up}
    Should Be Equal As Integers    ${n}    ${expected}    ${up} holds ${n} sessions, not ${expected}

Loss Of Every Session
    [Documentation]    bngblaster's sequence gaps per session and family
    ...    in both directions, the baseline a commit is measured against
    ...    (as tests/03 measures a move).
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

Loss Since Should Be At Most
    [Documentation]    Each flow runs at 10 packets a second, so the
    ...    packets lost since the baseline are tenths of a second that
    ...    subscriber was without that family in that direction. 0 for a
    ...    commit that moves nothing; 10, a second, for a switchover.
    [Arguments]    ${upstream}    ${downstream}    ${most}
    ${i} =    Set Variable    ${0}
    FOR    ${id}    IN RANGE    1    ${session-count} + 1
        FOR    ${family}    IN    @{families}
            ${loss} =    Session Traffic Field    ${subscribers}    ${id}    upstream-${family}-loss
            ${delta-up} =    Evaluate    ${loss} - $upstream[${i}]
            ${loss} =    Session Traffic Field    ${subscribers}    ${id}    downstream-${family}-loss
            ${delta-down} =    Evaluate    ${loss} - $downstream[${i}]
            Log    session ${id} ${family} lost ${delta-up} upstream and ${delta-down} downstream packets    console=yes
            Should Be True    ${delta-up} <= ${most}    session ${id}'s ${family} upstream lost ${delta-up} packets, at most ${most} allowed
            Should Be True    ${delta-down} <= ${most}    session ${id}'s ${family} downstream lost ${delta-down} packets, at most ${most} allowed
            ${i} =    Evaluate    ${i} + 1
        END
    END

Deploy Member Change Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy Member Change Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    87-srg-member-change    ${cover-nodes}
