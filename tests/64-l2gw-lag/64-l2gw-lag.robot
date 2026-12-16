# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The layer 2 gateway on aggregated ports (ADR 0111, design/port-
aggregation.md, ledger AGG-14): tests/53's lab with access0 and
handoff0 of both user planes carried by two links, LACP agreed with a
kernel bond on a switch at each side. A frame of a bond arrives on a
member, and a feature on the bond's own arc never runs for it, so the
gateway's input node is enabled on every member, behind bond-input;
this suite is the lab's proof of that on both sides of a line.

The static map and the four lines forward as in tests/53: two IPoE
subscribers on each of st and dh, two PPPoE ones on pk, all terminated
by bngblaster's a10nsp interface behind the handoff switch. What a
line is named, how it is accounted and how it ends are tests/53's
cases and are not repeated here.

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
Resource            ../gnmi.robot

Suite Setup         Deploy L2GW Lag Lab
Suite Teardown      Destroy L2GW Lag Lab

*** Variables ***
${lab-name}         osvbng-l2gw-lag
${lab-file}         ${CURDIR}/64-l2gw-lag.clab.yml
${config}           ${CURDIR}/../53-l2gw/config/cp
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${sw-acc}           clab-${lab-name}-sw-acc
${sw-hof}           clab-${lab-name}-sw-hof
${subscribers}      clab-${lab-name}-subscribers
${freeradius}       clab-${lab-name}-freeradius
${cover-nodes}      cp up1 up2
${RADIUS_DETAIL}    /var/log/freeradius/radacct/172.31.100.10/detail-*
# Six subscribers at bngblaster, four of them lines at the CP (the
# static map's two are no session).
${subscriber-count}    6
${line-count}       4

*** Test Cases ***
Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}
    FreeRADIUS Ready    ${freeradius}

Configuration Commits Over gNMI
    [Documentation]    tests/53's configuration unchanged: the binding
    ...    on each node says a port is two links (ADR 0111 point 1).
    Configure CP Should Succeed    ${cp}    ${config}/config.json
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP

Every Member Of Both Ports Agrees LACP On Both User Planes
    [Documentation]    AGG-8, AGG-11: access0 and handoff0 of each user
    ...    plane hold both members in the aggregate.
    FOR    ${logical}    IN    up-lab-1    up-lab-2
        FOR    ${port}    IN    access0    handoff0
            FOR    ${index}    IN    0    1
                Wait For State Leaf    ${cp}    /user-planes/user-plane[name=${logical}]/ports/port[name=${port}]/aggregation/members/member[index=${index}]/state/in-aggregate    True
            END
            Wait For Port Link    ${cp}    ${logical}    ${port}    up
        END
    END

The Gateway's Input Runs On Every Member Behind The Bond's
    [Documentation]    AGG-14: on each member of access0 and handoff0
    ...    the device-input arc holds bng-l2gw-input after bond-input,
    ...    so a frame is the bond's by the time its line is looked up.
    FOR    ${up}    IN    ${up1}    ${up2}
        FOR    ${member}    IN    access0-m0    access0-m1    handoff0-m0    handoff0-m1
            ${features} =    Execute VPP Command    ${up}    show interface features ${member}
            Should Match Regexp    ${features}    device-input:\\n(\\s+\\S+\\n)*\\s+bond-input\\n(\\s+\\S+\\n)*\\s+bng-l2gw-input\\n    ${member} on ${up}: ${features}
        END
    END

Every Subscriber Reaches The Retail BNG Through The Aggregates
    [Documentation]    AGG-14 (L2GW-1, L2GW-2): the static map forwards
    ...    from its commit and each line once its first frame, arrived
    ...    on a member of access0, was punted, authenticated and
    ...    installed; the retail BNG behind the handoff switch answers
    ...    DHCP and PPPoE, and every flow is verified both ways.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${subscriber-count}    120s
    Wait For Traffic Flowing    ${subscribers}    ${subscriber-count}    90s
    No Sessions In VPP    ${up1}
    No PPPoE Sessions In VPP    ${up1}
    Wait For Subscribers Over gNMI    ${cp}    ${line-count}

Either Member Of The Access Port Alone Carries Every Line
    [Documentation]    AGG-14, AGG-7: with one link of the active's
    ...    access0 down at the switch every subscriber's flows move on
    ...    the other, then the same with the other link, so the
    ...    gateway's input is proven on each member by itself; no
    ...    subscriber renegotiates.
    [Teardown]    Links Up    ${sw-acc}
    Each Member Alone Carries Every Line    ${sw-acc}    access0

Either Member Of The Handoff Port Alone Carries Every Line
    [Documentation]    AGG-14, AGG-7 on the handoff side, where the
    ...    downstream arrives.
    [Teardown]    Links Up    ${sw-hof}
    Each Member Alone Carries Every Line    ${sw-hof}    handoff0

Switchover To up2 Keeps Every Line
    [Documentation]    AGG-17, L2GW-9 (rule 10): the group moves and
    ...    up2's lines forward over its own aggregates; each switch
    ...    learns the far side on up2's bond, no line is authenticated
    ...    again and no subscriber renegotiates.
    The Group Moves And Every Line Stays    ${config}/active-up2.json    up-lab-2    up-lab-1

Switchover Back To up1 Keeps Every Line
    The Group Moves And Every Line Stays    ${config}/active-up1.json    up-lab-1    up-lab-2

*** Keywords ***
Deploy L2GW Lag Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy L2GW Lag Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Harvest Coverage    64-l2gw-lag    ${cover-nodes}

Links Up
    [Arguments]    ${switch}
    Docker Exec    ${switch}    ip link set eth1 up
    Docker Exec    ${switch}    ip link set eth2 up

Each Member Alone Carries Every Line
    [Documentation]    The switch's eth1 and eth2 are the far ends of
    ...    up1's members 0 and 1 of the port. Each in turn is taken
    ...    down: the member leaves the aggregate, the port stays up,
    ...    every flow moves on the member left, and the link back the
    ...    member returns before the other is taken.
    [Arguments]    ${switch}    ${port}
    ${flapped} =    Sessions Flapped    ${subscribers}
    ${members} =    Set Variable    /user-planes/user-plane[name=up-lab-1]/ports/port[name=${port}]/aggregation/members
    FOR    ${link}    ${index}    IN    eth1    0    eth2    1
        Docker Exec Should Succeed    ${switch}    ip link set ${link} down
        Wait For State Leaf    ${cp}    ${members}/member[index=${index}]/state/in-aggregate    False
        Port Link Should Be    ${cp}    up-lab-1    ${port}    up
        Traffic Should Flow Again    ${subscriber-count}
        Docker Exec Should Succeed    ${switch}    ip link set ${link} up
        Wait For State Leaf    ${cp}    ${members}/member[index=${index}]/state/in-aggregate    True
    END
    Traffic Should Flow Again    ${subscriber-count}
    Sessions Flapped Should Be    ${subscribers}    ${flapped}

The Group Moves And Every Line Stays
    [Arguments]    ${file}    ${to}    ${from}
    ${flapped} =    Sessions Flapped    ${subscribers}
    ${requests} =    Radius Log Count    ${freeradius}    Received Access-Request
    ${starts} =    Radius Detail Count    ${freeradius}    Acct-Status-Type = Start
    Configure CP Should Succeed    ${cp}    ${file}
    Wait For SRG State    ${cp}    ${to}    ACTIVE
    Wait For SRG State    ${cp}    ${from}    BACKUP
    Wait Until Keyword Succeeds    30s    1s
    ...    Every Subscriber Should Read    ${cp}    forwarding-member    ${to}    ${line-count}
    Traffic Should Flow Again    ${subscriber-count}
    Sessions Flapped Should Be    ${subscribers}    ${flapped}
    ${now} =    Radius Log Count    ${freeradius}    Received Access-Request
    Should Be Equal As Integers    ${now}    ${requests}    a line was authenticated again
    ${now} =    Radius Detail Count    ${freeradius}    Acct-Status-Type = Start
    Should Be Equal As Integers    ${now}    ${starts}    a second Start was sent

Traffic Should Flow Again
    [Documentation]    Every flow's receive side moved since now: the
    ...    lines forward through the active member.
    [Arguments]    ${sessions}
    Wait Until Keyword Succeeds    30s    1s
    ...    Every Session Flow Moves    ${subscribers}    ${sessions}
