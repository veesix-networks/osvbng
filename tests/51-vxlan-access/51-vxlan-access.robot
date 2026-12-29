# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
v0's 42 to 45 on the two-UP group (vbng #632, ADR 0091,
design/vxlan.md; research/wp11-vxlan-evpn-l2gw.md VXL-1 to VXL-12):
subscribers reach the BNG inside a VXLAN tunnel. The terminator vx-an1
(VNI 10101) is srg-1's, its VTEP the group's local address 10.254.1.1,
held by both members and advertised over iBGP by the active one only,
so the leaf's tunnel follows the group. Three circuits sit inside it:
ac-ipoe (tag 100, dual stack), ac-pppoe (200.7, terminated here) and
ac-lac (300.7, handed to bngblaster's LNS over L2TP from the same
group address). The members have no access port: a circuit inside a
terminator is a sub-interface of the tunnel and every access protocol
runs on it unchanged (VXL-9). The switchover both ways moves only the
VTEP's route; no session flaps and no flow loses more than a second
(VXL-10, rule 10).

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

Suite Setup         Deploy VXLAN Access Lab
Suite Teardown      Destroy VXLAN Access Lab

*** Variables ***
${lab-name}         osvbng-vxlan-access
${lab-file}         ${CURDIR}/51-vxlan-access.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1 up2
${session-count}    4
${pool}             10.1.1.0/24
${vtep}             10.254.1.1
${vtep-route}       10.254.1.1/32
${leaf}             10.100.3.2
${leaf-new}         10.100.3.3
${vni}              10101
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
# The sessions this BNG terminates, in bngblaster's order: IPoE on 100,
# IPoE untagged, PPPoE on 200.7. Session 4 is the LAC's: bngblaster
# sends no IP flow down into a session its LNS holds for a LAC (ADR
# 0077 point 2, tests/45's Comments), so its bridge is proven by the
# plugin's counters instead.
@{terminated}       1    2    3
${lac-session}      4
@{families}         ipv4

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Both Members Converge
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2

Group Is Active On up1 And Backup On up2
    [Documentation]    The terminator is srg-1's logical port (ADR 0028
    ...    point 2), so each member's readiness reads it as it reads a
    ...    port: up once the tunnel is up with its remote.
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait For Member Ready    ${cp}    up-lab-1
    Wait For Member Ready    ${cp}    up-lab-2

Both Members Peer With The Core
    Wait For OSPF Full Neighbors On Core    ${core}    2
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}

The Core Prefers The Active Member's Path To The VTEP
    [Documentation]    VXL-7, VXL-10 (ADR 0069 point 2): the VTEP is the
    ...    group's local address, advertised by both members as the pools
    ...    are, the active one at local preference 200 and the backup at
    ...    50, so the leaf's encapsulated frames reach up1 and a
    ...    switchover replaces the preference rather than waiting for a
    ...    withdrawal (the first run lost 1.5 s of upstream on the move
    ...    back without the backup's path).
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Path Count Should Be    ${core}    ${vtep-route}    2
    Core Best Path Should Be From    ${core}    ${vtep-route}    ${lo-up1}
    Core Path From Should Have Local Preference    ${core}    ${vtep-route}    ${lo-up1}    200
    Core Path From Should Have Local Preference    ${core}    ${vtep-route}    ${lo-up2}    50
    Core Route Should Be Via    ${core}    ${vtep-route}    10.100.1.1

Both Members Hold The Terminator
    [Documentation]    VXL-9, VXL-10: the terminator is projected to every
    ...    member of its group, each a VPP vxlan tunnel from the VTEP to
    ...    the leaf in VNI 10101 that decapsulates into ethernet-input.
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    30s    1s
        ...    VXLAN Tunnel Should Be    ${up}    ${vtep}    ${leaf}
    END

# --- Subscribers inside the tunnel ---

Subscribers Come Online Inside The Tunnel
    [Documentation]    VXL-9: IPoE on 100 and untagged, PPPoE on 200.7
    ...    and the LAC's PPPoE on 300.7, each frame of them carried in
    ...    VNI 10101.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For Subscribers Over gNMI    ${cp}    ${session-count}
    Every Subscriber Should Read    ${cp}    forwarding-member    up-lab-1    ${session-count}

The Untagged Circuit's DHCP Is Punted From Its Own Ethernet Header
    [Documentation]    This circuit is the tunnel itself, untagged. The
    ...    DHCP punt rewinds to the inner frame's own l2 header (osvbng-vpp,
    ...    bng_punt_rewind_to_l2), so the CP read the client's MAC and no
    ...    tags from it and bound its lease (no IPoE ARP: the session is
    ...    the neighbour entry, ADR 0036 point 1).
    Wait Until Keyword Succeeds    30s    1s
    ...    Subscriber On Circuit Should Be Bound    ac-ipoe-untagged

Traffic Crosses The Tunnel Both Ways
    [Documentation]    Each session's small packets and its largest, 1500
    ...    octets of IP or the 1492 of PPPoE, in a tunnel whose underlay
    ...    takes 9000 (osvbng #910, rfc7348 4.3).
    Wait Until Keyword Succeeds    60s    2s
    ...    Flows Of Terminated Sessions Should Be Verified

The LAC Session Rides A Tunnel From The Group's Address To The LNS
    [Documentation]    ADR 0069 point 3: the LAC's tunnel source is the
    ...    group's address in the tunnel's instance, the VTEP itself. The
    ...    bridge carries the session's PPP both ways on the active
    ...    member (the client's LCP echoes up, the LNS's answers down).
    Wait Until Keyword Succeeds    30s    1s
    ...    LNS Should Hold Sessions    ${subscribers}    1
    ${up} =    VPP Node Error Count    ${cp}    up-lab-1    bng-l2tp-bridge-encap    encapsulated
    ${down} =    VPP Node Error Count    ${cp}    up-lab-1    bng-l2tp-input4    bridged
    Wait Until Keyword Succeeds    20s    2s
    ...    Node Count Should Exceed    up-lab-1    bng-l2tp-bridge-encap    encapsulated    ${up}
    Wait Until Keyword Succeeds    20s    2s
    ...    Node Count Should Exceed    up-lab-1    bng-l2tp-input4    bridged    ${down}

The Encapsulation Follows rfc7348
    [Documentation]    VXL-1, VXL-4, VXL-5, VXL-6 (rfc7348 4.3, 5): the
    ...    frames up1 sends to the leaf carry the I flag in VNI 10101, a
    ...    source port from 49152 to 65535, a zero UDP checksum over IPv4
    ...    and DF on the outer IPv4 header. The leaf's Linux device sends
    ...    its own with a checksum (udpcsum), which the members verified
    ...    and accepted for every session above.
    ${frames} =    Capture VXLAN From    ${subscribers}    eth1    ${leaf}
    Should Not Be Empty    ${frames}
    FOR    ${f}    IN    @{frames}
        Should Be Equal As Integers    ${f}[vni]    ${vni}
        Should Be True    ${f}[flags] == 0x08
        Should Be True    49152 <= ${f}[sport] <= 65535    source port ${f}[sport]
        Should Be Equal As Integers    ${f}[csum]    0    a UDP checksum on ${f}
        Should Be True    ${f}[df]    no DF on ${f}
    END

# --- The remote changed in place ---

A New Remote Keeps Every Session And Its Tunnel
    [Documentation]    VXL-11 (rule 12): the leaf moves to a new address
    ...    and a commit names it; each member changes the tunnel's remote
    ...    in one call, so the tunnel keeps its interface and every
    ...    session on it stays up.
    ${before} =    VXLAN Tunnel Interface    ${up1}    ${vtep}
    Re-create The Leaf Device    ${leaf-new}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/remote-new.json
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    30s    1s
        ...    VXLAN Tunnel Should Be    ${up}    ${vtep}    ${leaf-new}
    END
    ${after} =    VXLAN Tunnel Interface    ${up1}    ${vtep}
    Should Be Equal    ${before}    ${after}    the tunnel was replaced, not changed in place
    Wait Until Keyword Succeeds    60s    2s
    ...    Flows Of Terminated Sessions Should Be Verified
    Verify No Session Flaps    ${subscribers}
    [Teardown]    Restore The Leaf

# --- The switchover both ways ---

Switchover To up2 Moves The VTEP And Keeps Every Session
    [Documentation]    VXL-10, rule 10: the group moves, its local
    ...    address's route follows, the leaf's tunnel reaches up2 with
    ...    no change on the leaf, and no session flaps.
    ${up}    ${down} =    Loss Of Every Session
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up2.json
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    Wait Until Keyword Succeeds    30s    0.5s
    ...    Core Route Should Be Via    ${core}    ${vtep-route}    10.100.2.1
    Sleep    10s    traffic after the move, so a loss that came with it is in the count
    Loss Since The Move Should Be Within A Second    ${up}    ${down}
    Verify No Session Flaps    ${subscribers}
    Wait Until Keyword Succeeds    30s    1s
    ...    Every Subscriber Should Read    ${cp}    forwarding-member    up-lab-2    ${session-count}

Switchover Back To up1 Moves The VTEP Back
    ${up}    ${down} =    Loss Of Every Session
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait Until Keyword Succeeds    30s    0.5s
    ...    Core Route Should Be Via    ${core}    ${vtep-route}    10.100.1.1
    Sleep    10s    traffic after the move, so a loss that came with it is in the count
    Loss Since The Move Should Be Within A Second    ${up}    ${down}
    Verify No Session Flaps    ${subscribers}
    Wait Until Keyword Succeeds    30s    1s
    ...    Every Subscriber Should Read    ${cp}    forwarding-member    up-lab-1    ${session-count}

*** Keywords ***
Deploy VXLAN Access Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy VXLAN Access Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Harvest Coverage    51-vxlan-access    ${cover-nodes}

VXLAN Tunnel Should Be
    [Documentation]    A tunnel from the VTEP to the remote in the VNI
    ...    whose decap next is ethernet-input (the patch's next 2).
    [Arguments]    ${up}    ${src}    ${dst}
    ${out} =    Execute VPP Command    ${up}    show vxlan tunnel
    Should Match Regexp    ${out}    src ${src} dst ${dst} src_port \\d+ dst_port 4789 vni ${vni} .*decap-next-ethernet-input

VXLAN Tunnel Interface
    [Documentation]    The tunnel's instance, which an in-place change
    ...    keeps and a replacement would not (rule 12).
    [Arguments]    ${up}    ${src}
    ${out} =    Execute VPP Command    ${up}    show vxlan tunnel
    ${m} =    Get Regexp Matches    ${out}    \\[(\\d+)\\] instance (\\d+) src ${src}    1    2
    Should Not Be Empty    ${m}    no tunnel from ${src}: ${out}
    RETURN    ${m}[0]

Subscriber On Circuit Should Be Bound
    [Documentation]    One session on the circuit, established with an
    ...    IPv4 address and a MAC: a punt that started inside the VXLAN
    ...    header would have carried neither a DHCP message nor the
    ...    client's MAC.
    [Arguments]    ${circuit}
    ${entries} =    Subscribers Over gNMI    ${cp}
    ${mine} =    Evaluate    [e['state'] for e in $entries if e['state'].get('circuit') == $circuit]
    Length Should Be    ${mine}    1    sessions on ${circuit}: ${mine}
    Should Be Equal As Strings    ${mine}[0][status]    ESTABLISHED
    Should Not Be Empty    ${mine}[0][ipv4-address]
    Should Not Be Empty    ${mine}[0][mac-address]

LNS Should Hold Sessions
    [Arguments]    ${container}    ${count}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    l2tp-sessions
    Should Be Equal As Integers    ${rc}    0    l2tp-sessions failed: ${out}
    ${n} =    Evaluate    len(json.loads($out).get("l2tp-sessions", []))    modules=json
    Should Be Equal As Integers    ${n}    ${count}    the LNS holds ${n} sessions: ${out}

Capture VXLAN From
    [Documentation]    Up to ten VXLAN frames arriving at the leaf's
    ...    underlay, each as its VNI, flags, outer UDP source port and
    ...    DF bit, read from tcpdump's hex dump (tests/lib/vxlan-capture.py).
    ...    The bngblaster image has no tcpdump, so the host's runs in the
    ...    container's network namespace.
    [Arguments]    ${container}    ${ifname}    ${dst}
    ${rc}    ${pid} =    Run And Return Rc And Output    docker inspect -f '{{.State.Pid}}' ${container}
    Should Be Equal As Integers    ${rc}    0    ${pid}
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    sudo timeout 10 nsenter -t ${pid} -n tcpdump -nn -x -c 10 -i ${ifname} udp dst port 4789 and dst host ${dst} 2>/dev/null | python3 ${CURDIR}/../lib/vxlan-capture.py
    Should Be Equal As Integers    ${rc}    0    capture failed: ${out}
    ${frames} =    Evaluate    json.loads($out)    modules=json
    RETURN    ${frames}

Restore The Leaf
    Re-create The Leaf Device    ${leaf}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/remote-old.json
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    30s    1s
        ...    VXLAN Tunnel Should Be    ${up}    ${vtep}    ${leaf}
    END

Re-create The Leaf Device
    [Documentation]    The leaf's VXLAN device sources from the given
    ...    underlay address; the members send to the old one until a
    ...    commit names the new.
    [Arguments]    ${local}
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    docker exec ${subscribers} sh -c 'ip addr replace ${local}/24 dev eth1 && ip link del vxlan-acc && ip link add vxlan-acc type vxlan id ${vni} local ${local} remote ${vtep} dstport 4789 dev eth1 nolearning && ip link set vxlan-acc mtu 1600 master br-acc && ip link set vxlan-acc up'
    Should Be Equal As Integers    ${rc}    0    the leaf's device: ${out}

Flows Of Terminated Sessions Should Be Verified
    [Documentation]    bngblaster's receive side verified each terminated
    ...    session's IPv4 flow in both directions.
    FOR    ${id}    IN    @{terminated}
        ${rc}    ${out} =    BNG Blaster CLI Command    ${subscribers}    session-streams session-id ${id}
        Should Be Equal As Integers    ${rc}    0    session-streams failed: ${out}
        ${unverified} =    Evaluate    [s['direction'] for s in json.loads($out)['session-streams']['streams'] if not s.get('verified')]    modules=json
        Should Be Empty    ${unverified}    session ${id}'s ${unverified} flow is not verified
    END

Node Count Should Exceed
    [Arguments]    ${up}    ${node}    ${reason}    ${before}
    ${now} =    VPP Node Error Count    ${cp}    ${up}    ${node}    ${reason}
    Should Be True    ${now} > ${before}    ${node} ${reason} still ${now}

Loss Of Every Session
    ${up} =    Create List
    ${down} =    Create List
    FOR    ${id}    IN    @{terminated}
        ${loss} =    Session Traffic Field    ${subscribers}    ${id}    upstream-ipv4-loss
        Append To List    ${up}    ${loss}
        ${loss} =    Session Traffic Field    ${subscribers}    ${id}    downstream-ipv4-loss
        Append To List    ${down}    ${loss}
    END
    RETURN    ${up}    ${down}

Loss Since The Move Should Be Within A Second
    [Documentation]    Each flow runs at 10 pps; the gaps counted since
    ...    the baseline bound the outage each subscriber saw.
    [Arguments]    ${upstream}    ${downstream}
    FOR    ${i}    ${id}    IN ENUMERATE    @{terminated}
        ${loss} =    Session Traffic Field    ${subscribers}    ${id}    upstream-ipv4-loss
        ${delta-up} =    Evaluate    ${loss} - $upstream[${i}]
        ${loss} =    Session Traffic Field    ${subscribers}    ${id}    downstream-ipv4-loss
        ${delta-down} =    Evaluate    ${loss} - $downstream[${i}]
        Log    session ${id} lost ${delta-up} upstream and ${delta-down} downstream packets    console=yes
        Should Be True    ${delta-up} <= 10    session ${id}'s upstream was down for more than a second (${delta-up} lost)
        Should Be True    ${delta-down} <= 10    session ${id}'s downstream was down for more than a second (${delta-down} lost)
    END
