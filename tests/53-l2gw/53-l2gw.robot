# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
v0's 38, 39 and 40 on the two-UP group (vbng #634, ADR 0091 point 5
and its amendment, design/l2gw.md; research/wp11-vxlan-evpn-l2gw.md
L2GW-1 to L2GW-20): the layer 2 wholesale gateway on ports. Three
circuits on access0, each a range of S-VLANs with any C-VLAN:
st (S 10 to 19) a static map to isp-green, each S kept; dh (S 100 to
199) a line per S and C on its first DHCP message; pk (S 300 to 399) a
line per S and C on its first frame of any ethertype, here bngblaster's
PADI. bngblaster's access interface plays two IPoE subscribers on each
of st and dh and two PPPoE ones on pk; its a10nsp interface is the
retail ISP's BNG on handoff0 and terminates all six. The CP terminates
none: four lines are sessions of access protocol L2GW, named
$circuit$.$svlan$.$cvlan$, accounted with the handoff they were given;
the static map is configuration and no session.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../gnmi.robot

Suite Setup         Deploy L2GW Lab
Suite Teardown      Destroy L2GW Lab

*** Variables ***
${lab-name}         osvbng-l2gw
${lab-file}         ${CURDIR}/53-l2gw.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${subscribers}      clab-${lab-name}-subscribers
${freeradius}       clab-${lab-name}-freeradius
${cover-nodes}      cp up1 up2
${access-bridge}    osvbng-acc53
${handoff-bridge}   osvbng-hof53
${RADIUS_DETAIL}    /var/log/freeradius/radacct/172.31.100.10/detail-*
${das}              172.31.100.10:3799
${coa-secret}       coasecret
# Six subscribers at bngblaster, four of them lines at the CP (the
# static map's two are no session).
${subscriber-count}    6
${line-count}       4

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}
    FreeRADIUS Ready    ${freeradius}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Both Members Converge
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2

Group Is Active On up1 And Backup On up2
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP

# --- Lines ---

Every Subscriber Reaches The Retail BNG Through The Gateway
    [Documentation]    L2GW-1, L2GW-2, L2GW-16, L2GW-19: the static map
    ...    forwards from its commit, and each line forwards once its first
    ...    frame was punted, authenticated and installed; the retail BNG
    ...    at bngblaster's a10nsp answers DHCP and PPPoE through them.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${subscriber-count}    120s
    Wait For Traffic Flowing    ${subscribers}    ${subscriber-count}    90s

Nothing Terminates Here And Every Line Is A Session
    [Documentation]    The gateway terminates nobody: VPP holds no IPoE
    ...    or PPPoE session, and the CP holds the four lines, each of
    ...    access protocol L2GW, the static map's subscribers none.
    No Sessions In VPP    ${up1}
    No PPPoE Sessions In VPP    ${up1}
    Wait For Subscribers Over gNMI    ${cp}    ${line-count}
    ${entries} =    Subscribers Over gNMI    ${cp}
    FOR    ${e}    IN    @{entries}
        Should End With    ${e}[state][access-protocol]    L2GW
    END

A Line Is Named By Its Circuit And Tags
    [Documentation]    L2GW-3, L2GW-20: $circuit$.$svlan$.$cvlan$, the
    ...    arrival alone, never the MAC.
    ${entries} =    Subscribers Over gNMI    ${cp}
    ${names} =    Evaluate    sorted(e['state']['username'] for e in $entries)
    Should Be Equal    ${names}    ${{['dh.100.10', 'dh.101.10', 'pk.300.10', 'pk.301.10']}}

Each Line Leaves With The Pair AAA Or The Allocator Gave It
    [Documentation]    L2GW-4, L2GW-7, L2GW-15: dh.100.10's Accept named
    ...    isp-blue and 250.10; dh.101.10's named isp-blue alone; the pk
    ...    lines took their circuit's isp-blue; the allocator gave each
    ...    of the three its own S from 200 with its access C kept, the
    ...    group's keep-cvlan (the L2BSA model, which the retail BNG here
    ...    follows). Every Start reports the group and the pair.
    Wait For Radius Detail    ${freeradius}    Veesix-L2GW-SVLAN = 250
    FOR    ${s}    IN    200    201    202
        Radius Detail Should Have    ${freeradius}    Veesix-L2GW-SVLAN = ${s}
    END
    Radius Detail Should Have    ${freeradius}    Veesix-L2GW-CVLAN = 10
    ${starts} =    Radius Detail Count    ${freeradius}    Veesix-L2GW-Handoff-Group = "isp-blue"
    Should Be True    ${starts} >= ${line-count}    ${starts} records name isp-blue

An Interim Carries Each Line's Counters
    [Documentation]    L2GW-7: the lines' frames of every ethertype, both
    ...    ways, counted per line by the plugin and accounted; the
    ...    first interim comes after the 60 s floor of the interval.
    [Tags]    slow
    Wait For Radius Detail    ${freeradius}    Acct-Status-Type = Interim-Update    90s
    ${in} =    Radius Detail Max    ${freeradius}    Acct-Input-Packets
    ${out} =    Radius Detail Max    ${freeradius}    Acct-Output-Packets
    Should Be True    ${in} > 0 and ${out} > 0    input ${in}, output ${out}

A CoA On A Line Is Refused
    [Documentation]    L2GW-8: a line's policy is the retail BNG's; rfc5176
    ...    3.5's 405 Unsupported Service, nothing changed.
    ${out} =    Radclient    coa    User-Name = "pk.300.10"\nSession-Timeout = 20
    Should Contain    ${out}    CoA-NAK
    Should Contain    ${out}    Unsupported-Service

# --- Resilience ---

Switchover To up2 Keeps Every Line
    [Documentation]    L2GW-9, rule 10: the group moves; up2's lines
    ...    forward, its RARP announce moves the subscribers on the
    ...    handoff bridge, the first downstream frame moves the retail
    ...    BNG on the access bridge; no line is authenticated again, no
    ...    Start is sent again, no subscriber renegotiates.
    ${requests} =    Radius Log Count    ${freeradius}    Received Access-Request
    ${starts} =    Radius Detail Count    ${freeradius}    Acct-Status-Type = Start
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up2.json
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    Wait Until Keyword Succeeds    30s    1s
    ...    Every Subscriber Should Read    ${cp}    forwarding-member    up-lab-2    ${line-count}
    Traffic Should Flow Again    ${subscriber-count}
    Verify No Session Flaps    ${subscribers}
    Nothing Was Asked Again    ${requests}    ${starts}

Switchover Back To up1 Keeps Every Line
    ${requests} =    Radius Log Count    ${freeradius}    Received Access-Request
    ${starts} =    Radius Detail Count    ${freeradius}    Acct-Status-Type = Start
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait Until Keyword Succeeds    30s    1s
    ...    Every Subscriber Should Read    ${cp}    forwarding-member    up-lab-1    ${line-count}
    Traffic Should Flow Again    ${subscriber-count}
    Verify No Session Flaps    ${subscribers}
    Nothing Was Asked Again    ${requests}    ${starts}

A CP Restart Keeps Every Line
    [Documentation]    L2GW-9: the lines come back from the journal with
    ...    no Access-Request and no second Start, the allocator rebuilt
    ...    from them, and the traffic never stopped: the UPs held on.
    ${requests} =    Radius Log Count    ${freeradius}    Received Access-Request
    ${starts} =    Radius Detail Count    ${freeradius}    Acct-Status-Type = Start
    Restart CP    ${cp}
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Subscribers Over gNMI    ${cp}    ${line-count}
    Traffic Should Flow Again    ${subscriber-count}
    Verify No Session Flaps    ${subscribers}
    Nothing Was Asked Again    ${requests}    ${starts}

# --- Endings ---

A Disconnect Ends A Line
    [Documentation]    L2GW-8: Disconnect-Request by User-Name ends the
    ...    line with a Stop; its tuple's next frame triggers again.
    ${out} =    Radclient    disconnect    User-Name = "dh.100.10"
    Should Contain    ${out}    Disconnect-ACK
    Wait Until Keyword Succeeds    30s    1s
    ...    Radius Detail Should Have    ${freeradius}    Acct-Terminate-Cause = Admin-Reset

An Idle Line Ends After Its Idle Timeout
    [Documentation]    L2GW-8: the service profile's 30 s idle timeout,
    ...    from the plugin's per-line counters; bngblaster's PPPoE
    ...    session on 301.10 stops, so its line carries nothing.
    [Tags]    slow
    ${before} =    Radius Detail Count    ${freeradius}    Acct-Terminate-Cause = Idle-Timeout
    ${id} =    Session Id Of Tuple    301    10
    Stop Session    ${subscribers}    ${id}
    Wait Until Keyword Succeeds    90s    2s
    ...    Idle Stops Should Exceed    ${before}

*** Keywords ***
Deploy L2GW Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${access-bridge}
    Create Host Bridge    ${handoff-bridge}
    Deploy Topology    ${lab-file}

Destroy L2GW Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${access-bridge}
    Delete Host Bridge    ${handoff-bridge}
    Harvest Coverage    53-l2gw    ${cover-nodes}

Traffic Should Flow Again
    [Documentation]    Every flow's receive side moved since now: the
    ...    lines forward through the active member.
    [Arguments]    ${sessions}
    Wait Until Keyword Succeeds    30s    1s
    ...    Every Session Flow Moves    ${subscribers}    ${sessions}

Nothing Was Asked Again
    [Arguments]    ${requests}    ${starts}
    ${now} =    Radius Log Count    ${freeradius}    Received Access-Request
    Should Be Equal As Integers    ${now}    ${requests}    a line was authenticated again
    ${now} =    Radius Detail Count    ${freeradius}    Acct-Status-Type = Start
    Should Be Equal As Integers    ${now}    ${starts}    a second Start was sent

Session Id Of Tuple
    [Documentation]    bngblaster's session id on an outer and inner VLAN.
    [Arguments]    ${outer}    ${inner}
    ${last} =    Evaluate    int(${subscriber-count}) + 1
    FOR    ${id}    IN RANGE    1    ${last}
        ${o} =    Session Info Field    ${subscribers}    ${id}    outer-vlan
        ${i} =    Session Info Field    ${subscribers}    ${id}    inner-vlan
        IF    ${o} == ${outer} and ${i} == ${inner}    RETURN    ${id}
    END
    Fail    no session on ${outer}.${inner}

Idle Stops Should Exceed
    [Arguments]    ${before}
    ${now} =    Radius Detail Count    ${freeradius}    Acct-Terminate-Cause = Idle-Timeout
    Should Be True    ${now} > ${before}    no idle Stop yet
