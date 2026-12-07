# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
v0's 40-l2gw-vxlan and 46 on the two-UP group (vbng #634, ADR 0091
point 5, design/l2gw.md; L2GW-10): the gateway with both NNIs inside
VXLAN. The access operator hands its lines over in vx-an1 (VNI 10101,
a static remote), the retail ISP takes them in vx-isp (VNI 20202, its
remote learned by EVPN from the leaf). st is a static map of S-VLANs
10 to 19, each kept; dh makes a line per S and C on its first DHCP
message, its handoff isp-blue's S from 200 with the access C kept.
bngblaster plays one subscriber on st and two on dh, and its a10nsp
the retail BNG behind the leaf. Both terminators are srg-1's, so the
switchover moves both NNIs by the VTEP's route alone.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../gnmi.robot

Suite Setup         Deploy L2GW VXLAN Lab
Suite Teardown      Destroy L2GW VXLAN Lab

*** Variables ***
${lab-name}         osvbng-l2gw-vxlan
${lab-file}         ${CURDIR}/54-l2gw-vxlan.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${subscribers}      clab-${lab-name}-subscribers
${freeradius}       clab-${lab-name}-freeradius
${cover-nodes}      cp up1 up2
${RADIUS_DETAIL}    /var/log/freeradius/radacct/172.31.100.10/detail-*
${vtep}             10.254.1.1
${access-leaf}      10.100.0.2
${isp-leaf}         10.100.3.2
${isp-terminator}    /access/vxlan-terminators/vxlan-terminator[name=vx-isp]/state/members
${subscriber-count}    3
${line-count}       2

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

Both Members Hold The Static Access Tunnel And Learn The Handoff's Remote
    [Documentation]    L2GW-10: the access terminator's remote is
    ...    configured, the handoff's is learned from the leaf's IMET
    ...    route on both members (EVPN-7, EVPN-10).
    FOR    ${up}    IN    up-lab-1    up-lab-2
        Wait For State Leaf    ${cp}    ${isp-terminator}/member[user-plane=${up}]/state/remote-address    ${isp-leaf}
    END
    FOR    ${up}    IN    ${up1}    ${up2}
        ${out} =    Execute VPP Command    ${up}    show vxlan tunnel
        Should Match Regexp    ${out}    src ${vtep} dst ${access-leaf} .*vni 10101
        Should Match Regexp    ${out}    src ${vtep} dst ${isp-leaf} .*vni 20202
    END

# --- Lines ---

Every Subscriber Reaches The Retail BNG Through Both Tunnels
    [Documentation]    L2GW-1, L2GW-2, L2GW-10: the static map and the
    ...    DHCP lines cross from vx-an1 to vx-isp and back, their frames
    ...    entering the gateway from the tunnels' decapsulation as from a
    ...    port (patch 0009's device-input arc).
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${subscriber-count}    120s
    Wait For Traffic Flowing    ${subscribers}    ${subscriber-count}    90s

Every Line Is A Session With Its Pair
    [Documentation]    L2GW-3, L2GW-4, L2GW-7: the two lines, named by
    ...    circuit and tags, dh.100.10 on RADIUS's 250.10 and dh.101.10 on
    ...    the allocator's 200.10, both reported in accounting.
    Wait For Subscribers Over gNMI    ${cp}    ${line-count}
    ${entries} =    Subscribers Over gNMI    ${cp}
    ${names} =    Evaluate    sorted(e['state']['username'] for e in $entries)
    Should Be Equal    ${names}    ${{['dh.100.10', 'dh.101.10']}}
    Wait For Radius Detail    ${freeradius}    Veesix-L2GW-SVLAN = 250
    Radius Detail Should Have    ${freeradius}    Veesix-L2GW-SVLAN = 200

# --- Resilience ---

Switchover To up2 Moves Both Tunnels And Keeps Every Line
    [Documentation]    L2GW-9, rule 10: the VTEP's route moves the access
    ...    and the handoff together; no line is authenticated again, no
    ...    Start is sent again, no subscriber renegotiates.
    ${requests} =    Radius Log Count    ${freeradius}    Received Access-Request
    ${starts} =    Radius Detail Count    ${freeradius}    Acct-Status-Type = Start
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up2.json
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    Wait Until Keyword Succeeds    30s    1s
    ...    Every Subscriber Should Read    ${cp}    forwarding-member    up-lab-2    ${line-count}
    Wait Until Keyword Succeeds    30s    1s
    ...    Every Session Flow Moves    ${subscribers}    ${subscriber-count}
    Verify No Session Flaps    ${subscribers}
    Nothing Was Asked Again    ${requests}    ${starts}

Switchover Back To up1 Moves Both Tunnels Back
    ${requests} =    Radius Log Count    ${freeradius}    Received Access-Request
    ${starts} =    Radius Detail Count    ${freeradius}    Acct-Status-Type = Start
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait Until Keyword Succeeds    30s    1s
    ...    Every Subscriber Should Read    ${cp}    forwarding-member    up-lab-1    ${line-count}
    Wait Until Keyword Succeeds    30s    1s
    ...    Every Session Flow Moves    ${subscribers}    ${subscriber-count}
    Verify No Session Flaps    ${subscribers}
    Nothing Was Asked Again    ${requests}    ${starts}

A CP Restart Keeps Every Line
    ${requests} =    Radius Log Count    ${freeradius}    Received Access-Request
    ${starts} =    Radius Detail Count    ${freeradius}    Acct-Status-Type = Start
    Restart CP    ${cp}
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Subscribers Over gNMI    ${cp}    ${line-count}
    Wait Until Keyword Succeeds    30s    1s
    ...    Every Session Flow Moves    ${subscribers}    ${subscriber-count}
    Verify No Session Flaps    ${subscribers}
    Nothing Was Asked Again    ${requests}    ${starts}

*** Keywords ***
Deploy L2GW VXLAN Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy L2GW VXLAN Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Harvest Coverage    54-l2gw-vxlan    ${cover-nodes}

Nothing Was Asked Again
    [Arguments]    ${requests}    ${starts}
    ${now} =    Radius Log Count    ${freeradius}    Received Access-Request
    Should Be Equal As Integers    ${now}    ${requests}    a line was authenticated again
    ${now} =    Radius Detail Count    ${freeradius}    Acct-Status-Type = Start
    Should Be Equal As Integers    ${now}    ${starts}    a second Start was sent
