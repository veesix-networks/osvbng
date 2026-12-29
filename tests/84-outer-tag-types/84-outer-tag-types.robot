# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
An outer tag of a type from before 802.1ad (osvbng #911, ADR 0133,
research/outer-tag-types.md): the homes of 81-any-inner-vlan, on a pair of
user planes, behind an access network whose S-VLANs are 0x9100, then
0x9200, then 0x88a8. Twenty IPoE homes, twenty PPPoE homes and one on two exact tags have
such an outer tag; beside them on the same port are a home on a single
0x8100 tag and one with no tag.

bngblaster sends no such tag, so tests/lib/old-olt.py is between it and the
network. It hands a home only what came with the type its access network
has and counts everything else by its type, so a home that is online and
whose flows are verified was sent that type and no other.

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

Suite Setup         Deploy The Access Network
Suite Teardown      Destroy The Access Network

*** Variables ***
${lab-name}         osvbng-outer-tag-types
${lab-file}         ${CURDIR}/84-outer-tag-types.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc
${cover-nodes}      cp up1 up2
${virtual-mac}      02:00:5e:00:01:01
${pool}             10.1.1.0/24
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
${homes}            43
${ipoe-homes}       23
${ppp-homes}        20
${flows}            6
${capture-file}     ${TEST_LOG_DIR}/osvbng-outer-tag-types.txt

*** Test Cases ***
# --- 0x9100 ---

The Pair Converges On An Outer Tag Of 0x9100
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}
    Wait Until Keyword Succeeds    60s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up1}
    Wait For Member Ready    ${cp}    up-lab-1
    Wait For Member Ready    ${cp}    up-lab-2

Every Home Behind 0x9100 Comes Online
    [Documentation]    DHCPv4, DHCPv6 and PPPoE from the discovery on,
    ...    then three families both ways for each home, on both members.
    ...    The home on one 0x8100 tag and the one on none are on the same
    ...    port. No frame of two tags was sent with an outer type other
    ...    than 0x9100.
    The Access Network Has    9100
    Every Home Comes Online

A Frame With Another Outer Type Is Not A Home's
    [Documentation]    A home's own S-VLAN and C-VLAN behind 0x8100,
    ...    0x88a8 and 0x9200: dropped as it arrives and counted. A port
    ...    has one S-tag type beside 0x8100's single tags.
    FOR    ${type}    IN    8100    88a8    9200
        ${before} =    VPP Node Error Count    ${cp}    up-lab-1    ethernet-input    unknown vlan
        Docker Exec Should Succeed    ${subscribers}
        ...    python3 /lib/old-olt.py send --network eth1 --type ${type} --vlan 200.10 --src 02:c1:00:00:00:01 --dst ${virtual-mac}
        ${after} =    VPP Node Error Count    ${cp}    up-lab-1    ethernet-input    unknown vlan
        ${n} =    Evaluate    ${after} - ${before}
        Should Be True    ${n} >= 20    ${n} of 20 frames behind 0x${type} were refused
    END

A Commit With Two Types On One Port Is Refused
    [Documentation]    ADR 0133: a port tells its S-tags by one type, so
    ...    the second is said to be wrong at the commit, by the names of
    ...    both circuits, and nothing changes.
    ${rc}    ${out} =    Configure CP    ${cp}    ${CURDIR}/config/cp/one-9200.json
    Should Not Be Equal As Integers    ${rc}    0    a port was given two outer types
    Should Contain    ${out}    a port takes one beside DOT1Q
    Every Session Flow Moves    ${subscribers}    ${homes}
    Verify No Session Flaps    ${subscribers}

A Line Is Given Another Type On Its Way Through
    [Documentation]    An L2 gateway circuit behind 0x9100 whose handoff is
    ...    behind 0x9200: each way the outer tag gets the other side's
    ...    VLAN and type and the inner one stays, once, since the backup
    ...    carries no line.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/line.json
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Wait For New Audit Clean    ${cp}    ${audits}    60s
    Raw Frames Leave As    9100:500,8100:7    9200    600    02:c1:00:00:00:05    02:c2:00:00:00:05
    Raw Frames Leave As    9200:600,8100:7    9100    500    02:c2:00:00:00:05    02:c1:00:00:00:05
    Delete CP Config Acknowledging Should Succeed    ${cp}    /access/circuits/circuit[id=wholesale]    entity-disruptive
    # the handoff's own type is not the access network's
    Docker Exec Should Succeed    ${subscribers}    kill -USR1 $(cat /tmp/old-olt.pid)
    Verify No Session Flaps    ${subscribers}

# --- Resilience ---

A Switchover Each Way Carries Every Home
    [Documentation]    Rule 10 (TR-459 4.5.47.2): the new active
    ...    announces each home behind 0x9100, no session flaps and no
    ...    flow is out for more than a second, to up2 and back.
    Move The Group And Lose Less Than A Second    up-lab-2    up-lab-1    active-up2.json    ${lo-up2}
    Move The Group And Lose Less Than A Second    up-lab-1    up-lab-2    active-up1.json    ${lo-up1}
    Only The Access Network's Type Was Sent    9100

A Killed VPP Has The Type Again Before Its Homes
    [Documentation]    The port's type is the dataplane's state and the
    ...    agent gives it back with the circuits.
    ${epochs} =    Count Log Lines    ${up1}    dataplane epoch started
    Kill VPP    ${up1}
    Wait For New Dataplane Epoch    ${up1}    ${epochs}    60s
    Wait For Sessions In VPP    ${up1}    ${ipoe-homes}
    Wait For PPPoE Sessions In VPP    ${up1}    ${ppp-homes}
    Wait Until Keyword Succeeds    60s    1s
    ...    Every Session Flow Moves    ${subscribers}    ${homes}
    Verify No Session Flaps    ${subscribers}

An Agent That Restarts Leaves The Type Alone
    [Documentation]    Rule 12: the new agent adopts a port that has its
    ...    type, and no flow is out for a second.
    ${before} =    Loss Of Every Home
    ${adoptions} =    Count Log Lines    ${up1}    "msg":"dataplane adopted"
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Kill Agent    ${up1}
    Wait For New Log Line    ${up1}    "msg":"dataplane adopted"    ${adoptions}    30s
    Wait For New Audit Clean    ${cp}    ${audits}    60s
    The Worst Flow Lost Less Than A Second    ${before}
    Verify No Session Flaps    ${subscribers}
    Only The Access Network's Type Was Sent    9100

# --- The access network changes its type ---

The Port Goes To Another Type In One Commit
    [Documentation]    Every circuit of two tags on the port, in one
    ...    transaction: the access network was changed to 0x9200, then to
    ...    802.1ad's 0x88a8, and the homes come back behind each. It ends
    ...    the circuits' sessions, so the commit has to say so (ADR 0022).
    FOR    ${type}    IN    9200    88a8
        Stop BNG Blaster    ${subscribers}
        FOR    ${up}    IN    ${up1}    ${up2}
            Wait For Sessions Gone From VPP    ${up}
            Wait For PPPoE Sessions Gone From VPP    ${up}
        END
        ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
        Configure CP Acknowledging Should Succeed    ${cp}    ${CURDIR}/config/cp/all-${type}.json    entity-disruptive
        Wait For New Audit Clean    ${cp}    ${audits}    60s
        The Access Network Has    ${type}
        Every Home Comes Online
        Verify No Session Flaps    ${subscribers}
    END

*** Keywords ***
Deploy The Access Network
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy The Access Network
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    84-outer-tag-types    ${cover-nodes}

The Access Network Has
    [Documentation]    old-olt.py with a type, in place of the one there
    ...    was.
    [Arguments]    ${type}
    Docker Exec    ${subscribers}    kill $(cat /tmp/old-olt.pid); rm -f /tmp/old-olt.json
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    docker exec -d ${subscribers} sh -c 'echo $$ > /tmp/old-olt.pid; exec python3 /lib/old-olt.py relay --homes olt1 --network eth1 --type ${type} 2> /tmp/old-olt.log'
    Should Be Equal As Integers    ${rc}    0    ${out}
    Wait Until Keyword Succeeds    10s    0.2s
    ...    Docker Exec Should Succeed    ${subscribers}    test -s /tmp/old-olt.json
    Set Suite Variable    ${outer-type}    ${type}

Only The Access Network's Type Was Sent
    [Documentation]    By old-olt.py's count of the frames of two tags the
    ...    network sent: each had the type, and there were some.
    [Arguments]    ${type}
    Docker Exec Should Succeed    ${subscribers}    rm /tmp/old-olt.json; kill -USR1 $(cat /tmp/old-olt.pid)
    ${out} =    Wait Until Keyword Succeeds    5s    0.2s
    ...    Docker Exec Should Succeed    ${subscribers}    python3 -m json.tool /tmp/old-olt.json
    ${counts} =    Evaluate    json.loads($out)    modules=json
    Log    old-olt: ${counts}    console=yes
    ${types} =    Evaluate    sorted(k for k in $counts if k.startswith('down ') and k != 'down others')
    ${want} =    Create List    down ${type}
    Should Be Equal    ${types}    ${want}    frames of two tags left with ${types}

Raw Frames Leave As
    [Documentation]    Twenty frames with some tags, and what the user plane
    ...    sends of them: twenty behind the outer type and VLAN named, with
    ...    the C-VLAN they had.
    [Arguments]    ${tags}    ${type}    ${vlan}    ${src}    ${dst}
    ${capture} =    Start Bridge Capture    ${bridge}    ether src ${src}    ${capture-file}
    Docker Exec Should Succeed    ${subscribers}    python3 /lib/raw-frames.py eth1 ${dst} ${src} ${tags} 20
    Sleep    1s    tcpdump hands on what the bridge carried within its buffer's second, and the capture is read after it
    ${out} =    Stop Bridge Capture    ${capture}    ${bridge}    ${capture-file}
    ${lines} =    Get Lines Matching Regexp    ${out}    .*\\(0x${type}\\).* vlan ${vlan},.* vlan 7,.*
    ${n} =    Get Line Count    ${lines}
    Should Be Equal As Integers    ${n}    20    ${n} of 20 frames left behind 0x${type} on S-VLAN ${vlan}: ${out}

Every Home Comes Online
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${homes}
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait For Sessions In VPP    ${up}    ${ipoe-homes}
        Wait For IPv6 Sessions In VPP    ${up}    ${ipoe-homes}
        Wait For PPPoE Sessions In VPP    ${up}    ${ppp-homes}
    END
    Wait For Traffic Flowing    ${subscribers}    ${homes}    flows=${flows}
    Wait For Subscribers Over gNMI    ${cp}    ${homes}
    Only The Access Network's Type Was Sent    ${outer-type}

Loss Of Every Home
    [Documentation]    Every home's sequence gaps, each family both ways.
    ${loss} =    Create List
    FOR    ${id}    IN RANGE    1    ${homes} + 1
        ${t} =    Session Traffic    ${subscribers}    ${id}
        ${gaps} =    Evaluate    [v for k, v in sorted($t.items()) if k.endswith('-loss')]
        Append To List    ${loss}    ${gaps}
    END
    RETURN    ${loss}

The Worst Flow Lost Less Than A Second
    [Arguments]    ${before}
    Every Session Flow Moves    ${subscribers}    ${homes}
    ${after} =    Loss Of Every Home
    ${worst} =    Evaluate    max(b - a for x, y in zip($before, $after) for a, b in zip(x, y))
    Log    the worst flow lost ${worst} packets at 10 a second    console=yes
    Should Be True    ${worst} <= 10    a flow was out for more than a second (${worst} packets)

Move The Group And Lose Less Than A Second
    [Arguments]    ${to}    ${from}    ${config}    ${loopback}
    ${before} =    Loss Of Every Home
    Configure CP Should Succeed    ${cp}    ${CURDIR}/../81-any-inner-vlan/config/cp/${config}
    Wait For SRG State    ${cp}    ${to}    ACTIVE
    Wait For SRG State    ${cp}    ${from}    BACKUP
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${loopback}
    The Worst Flow Lost Less Than A Second    ${before}
    Verify No Session Flaps    ${subscribers}
