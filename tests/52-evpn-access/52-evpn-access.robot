# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
v0's 47 to 50 on the two-UP group (vbng #633, ADR 0091 points 3 and 4
and its amendment of 2026-12-07, design/vxlan.md "EVPN type-3";
research/wp11-vxlan-evpn-l2gw.md EVPN-1 to EVPN-10): the terminator
vx-an1 (VNI 10101, srg-1's VTEP 10.254.1.1) has no remote configured.
Both members keep a kernel mirror of the VNI for FRR, announce it by an
IMET route with the RD and targets the terminator sets, and learn the
leaf's VTEP from the leaf's IMET route through the core, the route
reflector. The circuits are tests/51's: IPoE on 100 and untagged, PPPoE
on 200.7, the LAC on 300.7. The leaf withdrawing its route leaves the
tunnel with no remote and every session in place; a second leaf with
the same VNI makes two remotes, which forward to none and say so; a
switchover both ways moves only the VTEP's route.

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

Suite Setup         Deploy EVPN Access Lab
Suite Teardown      Destroy EVPN Access Lab

*** Variables ***
${lab-name}         osvbng-evpn-access
${lab-file}         ${CURDIR}/52-evpn-access.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${leaf}             clab-${lab-name}-leaf
${leaf2}            clab-${lab-name}-leaf2
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1 up2
${session-count}    4
${vtep}             10.254.1.1
${vtep-route}       10.254.1.1/32
${leaf-vtep}        10.100.3.2
${leaf2-vtep}       10.100.4.2
${vni}              10101
${rd}               10.254.1.1:101
${rt}               65000:999
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
${terminator}       /access/vxlan-terminators/vxlan-terminator[name=vx-an1]/state/members
# The sessions this BNG terminates, in bngblaster's order: IPoE on 100,
# IPoE untagged, PPPoE on 200.7. Session 4 is the LAC's: its bridge is
# proven by the plugin's counters (ADR 0077 point 2, tests/51).
@{terminated}       1    2    3

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Both UPs Advertise A Remote Learned By EVPN
    [Documentation]    Contract v0.17: vxlan_evpn is the dataplane's tunnel
    ...    with no remote (patch 0009) and FRR's learning over BGP
    ...    together; the CP places the terminator only on a member that
    ...    advertises it. A user-plane's state exists once it is
    ...    configured.
    FOR    ${up}    IN    up-lab-1    up-lab-2
        Wait For State Leaf    ${cp}    /user-planes/user-plane[name=${up}]/state/capabilities/vxlan-evpn    True
    END

Both Members Converge
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2

Both Members Peer With The Core
    Wait For OSPF Full Neighbors On Core    ${core}    2
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}
    FOR    ${peer}    IN    ${lo-up1}    ${lo-up2}    ${leaf-vtep}
        Wait Until Keyword Succeeds    90s    1s
        ...    Core EVPN Peer Should Be Established    ${peer}
    END

# --- The VNI announced and the remote learned ---

The Leaf Receives The VNI From The Group's VTEP
    [Documentation]    EVPN-1 to EVPN-6 (rfc8365 5.1.3, 9; rfc7432 7.9):
    ...    each member announces an IMET route for VNI 10101 with Ethernet
    ...    Tag zero, its originator and next hop the group's VTEP, the
    ...    VXLAN encapsulation community, a PMSI tunnel of ingress
    ...    replication labelled with the VNI, and the RD and target the
    ...    terminator sets, which neither side would derive. The leaf
    ...    imports it under that target and installs the VTEP.
    Wait Until Keyword Succeeds    60s    2s
    ...    Leaf Should Hold The BNG's IMET Route    ${leaf}
    Wait Until Keyword Succeeds    30s    1s
    ...    Leaf Should Flood To    ${leaf}    ${vtep}

Both Members Learn The Leaf As The Remote
    [Documentation]    EVPN-7, EVPN-10: each member's FRR installs the
    ...    leaf's VTEP on its mirror, the agent gives it to the tunnel in
    ...    place, and the terminator's state reads it per member. The
    ...    other member's IMET route names the same VTEP as this one's
    ...    and is no remote.
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    60s    1s
        ...    VXLAN Tunnel Should Be    ${up}    ${vtep}    ${leaf-vtep}
    END
    FOR    ${up}    IN    up-lab-1    up-lab-2
        Wait For State Leaf    ${cp}    ${terminator}/member[user-plane=${up}]/state/remote-address    ${leaf-vtep}
    END

The Mirror Forwards Nothing
    [Documentation]    EVPN-9: the mirror is a VXLAN device of the VNI on
    ...    the VTEP with no learning, enslaved to an empty bridge with
    ...    learning off on its port and no IPv6 address on either, so it
    ...    sends nothing of its own to the leaf.
    FOR    ${up}    IN    ${up1}    ${up2}
        Mirror Should Forward Nothing    ${up}
    END

Group Is Active On up1 And Backup On up2
    [Documentation]    A terminator learned by EVPN reads its admin state as
    ...    its link, whatever its remote (Brandon, 2026-12-07): the group
    ...    stays where it was configured, not on whichever member learned
    ...    the leaf first, and both members are ready.
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait For Member Ready    ${cp}    up-lab-1
    Wait For Member Ready    ${cp}    up-lab-2

The Core Prefers The Active Member's Path To The VTEP
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Path Count Should Be    ${core}    ${vtep-route}    2
    Core Best Path Should Be From    ${core}    ${vtep-route}    ${lo-up1}

# --- Subscribers inside the learned tunnel ---

Subscribers Come Online Inside The Tunnel
    [Documentation]    v0's 47 to 49: IPoE on 100 and untagged, PPPoE on
    ...    200.7 and the LAC's PPPoE on 300.7, inside the tunnel whose
    ...    remote EVPN gave.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For Subscribers Over gNMI    ${cp}    ${session-count}
    Every Subscriber Should Read    ${cp}    forwarding-member    up-lab-1    ${session-count}

Traffic Crosses The Tunnel Both Ways
    Wait Until Keyword Succeeds    60s    2s
    ...    Flows Of Terminated Sessions Should Be Verified

The LAC Session Rides A Tunnel From The Group's Address To The LNS
    Wait Until Keyword Succeeds    30s    1s
    ...    LNS Should Hold Sessions    ${subscribers}    1
    ${up} =    VPP Node Error Count    ${cp}    up-lab-1    bng-l2tp-bridge-encap    encapsulated
    ${down} =    VPP Node Error Count    ${cp}    up-lab-1    bng-l2tp-input4    bridged
    Wait Until Keyword Succeeds    20s    2s
    ...    Node Count Should Exceed    up-lab-1    bng-l2tp-bridge-encap    encapsulated    ${up}
    Wait Until Keyword Succeeds    20s    2s
    ...    Node Count Should Exceed    up-lab-1    bng-l2tp-input4    bridged    ${down}

# --- The remote withdrawn and back ---

A Withdrawn Remote Leaves The Tunnel With None And Every Session
    [Documentation]    EVPN-8 (ADR 0091 point 4): the leaf's VNI goes down,
    ...    its IMET route is withdrawn, and each member's tunnel is left
    ...    with no remote, not deleted, the terminator's state saying so.
    ...    The VNI back, the remote returns in place and every session
    ...    is still up: the outage is kept under bngblaster's 10 s of LCP
    ...    keepalive, so nothing it cannot ride is asked of it.
    ${before} =    VXLAN Tunnel Interface    ${up1}    ${vtep}
    Leaf VNI    ${leaf}    down
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    8s    0.5s
        ...    VXLAN Tunnel Should Have No Remote    ${up}    ${vtep}
    END
    State Leaf Should Be    ${cp}    ${terminator}/member[user-plane=up-lab-1]/state/detail    no remote learned
    ${after} =    VXLAN Tunnel Interface    ${up1}    ${vtep}
    Should Be Equal    ${before}    ${after}    the tunnel was replaced, not left with no remote
    Leaf VNI    ${leaf}    up
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    30s    0.5s
        ...    VXLAN Tunnel Should Be    ${up}    ${vtep}    ${leaf-vtep}
    END
    Wait Until Keyword Succeeds    60s    2s
    ...    Flows Of Terminated Sessions Should Be Verified
    Verify No Session Flaps    ${subscribers}
    # No remote is no link event: the group did not move.
    SRG State Should Be    ${cp}    up-lab-1    ACTIVE
    [Teardown]    Leaf VNI    ${leaf}    up

A Second Remote Forwards To None And Says So
    [Documentation]    EVPN-8 (ADR 0091 point 4, rule 8a): leaf2 announces
    ...    the same VNI, so each member learns two remotes; neither is
    ...    guessed, the tunnel forwards to none and the terminator's state
    ...    names both and why. leaf2 gone, the one remote is back and so is
    ...    every flow.
    Leaf2 Joins The VNI
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    8s    0.5s
        ...    VXLAN Tunnel Should Have No Remote    ${up}    ${vtep}
    END
    ${learned} =    State Leaf    ${cp}    ${terminator}/member[user-plane=up-lab-1]/state/detail
    Should Start With    ${learned}    2 remotes learned, forwarding to none
    Leaf2 Leaves The VNI
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    30s    0.5s
        ...    VXLAN Tunnel Should Be    ${up}    ${vtep}    ${leaf-vtep}
    END
    Wait Until Keyword Succeeds    60s    2s
    ...    Flows Of Terminated Sessions Should Be Verified
    Verify No Session Flaps    ${subscribers}
    SRG State Should Be    ${cp}    up-lab-1    ACTIVE
    [Teardown]    Leaf2 Leaves The VNI

# --- The switchover both ways ---

Switchover To up2 Moves The VTEP And Keeps Every Session
    [Documentation]    v0's 50, EVPN-10, rule 10: the group moves, its local
    ...    address's route follows, up2 already holds the remote it
    ...    learned, and no session flaps.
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

# --- bgpd restarted under graceful restart ---

A bgpd Restart Under Graceful Restart Keeps The Remote
    [Documentation]    ADR 0091's amendment point 5, ADR 0038 point 11:
    ...    zebra drops every flood entry bgpd installed the moment bgpd
    ...    dies, which took the remote off the tunnel for the 10 to 20 s
    ...    of the restart. With graceful restart on, the last remote is
    ...    held for the restart time, so the active member's tunnel keeps
    ...    the leaf through the kill and the return, and no flow or
    ...    session is lost to it.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/graceful-restart-on.json
    Wait Until Keyword Succeeds    30s    1s
    ...    Running Configuration Should Contain    ${up1}    bgp graceful-restart
    # Turning graceful restart on renegotiates the sessions (tests/12),
    # which is a routing event of its own: the baseline is taken once
    # it is over and no flow is losing packets.
    Sleep    3s    the sessions go down to renegotiate before they are waited for again
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}
    Wait Until Keyword Succeeds    60s    1s
    ...    Core EVPN Peer Should Be Established    ${lo-up1}
    Wait Until Keyword Succeeds    30s    0.5s
    ...    VXLAN Tunnel Should Be    ${up1}    ${vtep}    ${leaf-vtep}
    Wait Until Keyword Succeeds    60s    2s
    ...    Flows Of Terminated Sessions Should Be Verified
    ${up}    ${down} =    Wait Until Keyword Succeeds    60s    1s
    ...    Loss Should Have Settled
    ${pid} =    FRR Daemon PID    ${up1}    bgpd
    # Held each time, however soon bgpd is back (ADR 0140): the member is
    # never reported without its connectivity, so no group moves.
    ${holds} =    Count Log Lines    ${up1}    "msg":"bgpd restarting under graceful restart, connectivity held"
    ${lost} =    Count Log Lines    ${cp}    the default network instance lost its connectivity
    Kill FRR Daemon    ${up1}    bgpd
    FOR    ${i}    IN RANGE    30
        VXLAN Tunnel Should Be    ${up1}    ${vtep}    ${leaf-vtep}
        Sleep    0.5s    half a second between thirty samples of the tunnel
    END
    Wait Until Keyword Succeeds    60s    1s
    ...    bgpd Restarted    ${up1}    ${pid}
    Wait Until Keyword Succeeds    60s    1s
    ...    Core EVPN Peer Should Be Established    ${lo-up1}
    VXLAN Tunnel Should Be    ${up1}    ${vtep}    ${leaf-vtep}
    Loss Since The Move Should Be Within A Second    ${up}    ${down}
    ${now} =    Count Log Lines    ${up1}    "msg":"bgpd restarting under graceful restart, connectivity held"
    Should Be Equal As Integers    ${now}    ${${holds} + 1}    bgpd's restart was not taken for one
    ${now} =    Count Log Lines    ${cp}    the default network instance lost its connectivity
    Should Be Equal As Integers    ${now}    ${lost}    a member was reported isolated while its bgpd restarted
    Verify No Session Flaps    ${subscribers}

*** Keywords ***
Loss Should Have Settled
    [Documentation]    No flow lost a packet across two seconds; the
    ...    counts are returned as the baseline.
    ${up}    ${down} =    Loss Of Every Session
    Sleep    2s    the two seconds no flow may lose a packet across
    ${up2}    ${down2} =    Loss Of Every Session
    Should Be Equal    ${up}    ${up2}    upstream still losing: ${up} then ${up2}
    Should Be Equal    ${down}    ${down2}    downstream still losing: ${down} then ${down2}
    RETURN    ${up2}    ${down2}

Running Configuration Should Contain
    [Arguments]    ${up}    ${line}
    ${rc}    ${out} =    Run And Return Rc And Output    docker exec ${up} vtysh -c 'show running-config'
    Should Contain    ${out}    ${line}

bgpd Restarted
    [Documentation]    watchfrr brought bgpd back under a new pid.
    [Arguments]    ${up}    ${previous}
    ${pid} =    FRR Daemon PID    ${up}    bgpd
    Should Not Be Equal    ${pid}    ${previous}    bgpd not restarted yet

Deploy EVPN Access Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy EVPN Access Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Harvest Coverage    52-evpn-access    ${cover-nodes}

Core EVPN Peer Should Be Established
    [Documentation]    The core's l2vpn evpn session with the peer, which a
    ...    leaf has alone (no IPv4 unicast).
    [Arguments]    ${peer}
    ${s} =    Core JSON    ${core}    show bgp l2vpn evpn summary
    ${state} =    Evaluate    $s.get("peers", {}).get($peer, {}).get("state", "none")
    Should Be Equal    ${state}    Established    the core's evpn session with ${peer} is ${state}

VXLAN Tunnel Should Be
    [Documentation]    A tunnel from the VTEP to the remote in the VNI
    ...    whose decap next is ethernet-input (the patch's next 2).
    [Arguments]    ${up}    ${src}    ${dst}
    ${out} =    Execute VPP Command    ${up}    show vxlan tunnel
    Should Match Regexp    ${out}    src ${src} dst ${dst} src_port \\d+ dst_port 4789 vni ${vni} .*decap-next-ethernet-input

VXLAN Tunnel Should Have No Remote
    [Documentation]    The patch's tunnel with no remote: its dst is the
    ...    zero address (vxlan.api 2.3.0).
    [Arguments]    ${up}    ${src}
    VXLAN Tunnel Should Be    ${up}    ${src}    0\\.0\\.0\\.0

VXLAN Tunnel Interface
    [Documentation]    The tunnel's instance, which an in-place change
    ...    keeps and a replacement would not (rule 12).
    [Arguments]    ${up}    ${src}
    ${out} =    Execute VPP Command    ${up}    show vxlan tunnel
    ${m} =    Get Regexp Matches    ${out}    \\[(\\d+)\\] instance (\\d+) src ${src}    1    2
    Should Not Be Empty    ${m}    no tunnel from ${src}: ${out}
    RETURN    ${m}[0]

Leaf Should Hold The BNG's IMET Route
    [Documentation]    The leaf's EVPN table holds a type-3 route from the
    ...    group's VTEP under the terminator's RD, with its target, the
    ...    VXLAN encapsulation, Ethernet Tag 0, and a PMSI tunnel of
    ...    ingress replication labelled with the VNI.
    [Arguments]    ${container}
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    docker exec ${container} vtysh -c 'show bgp l2vpn evpn route rd ${rd} type multicast json'
    Should Be Equal As Integers    ${rc}    0    ${out}
    ${route} =    Evaluate    json.loads($out)    modules=json
    ${text} =    Convert To String    ${route}
    Should Contain    ${text}    [3]:[0]:[32]:[${vtep}]    no IMET route from ${vtep} under ${rd}: ${out}
    Should Contain    ${text}    RT:${rt}    the route does not carry ${rt}: ${out}
    Should Contain    ${text}    ET:8    the route does not carry the VXLAN encapsulation: ${out}
    ${rc}    ${detail} =    Run And Return Rc And Output
    ...    docker exec ${container} vtysh -c 'show bgp l2vpn evpn route rd ${rd} type multicast'
    # FRR 10.7.1's detail: the next hop first on the path line, the PMSI
    # tunnel with its label and its tunnel id, the originator.
    Should Match Regexp    ${detail}    \\n\\s+${vtep} from    the next hop is not the VTEP: ${detail}
    Should Contain    ${detail}    PMSI Tunnel Type: Ingress Replication, label: ${vni} ID:${vtep}    no PMSI of ingress replication labelled ${vni}: ${detail}

Leaf Should Flood To
    [Documentation]    zebra's flood entry for the remote VTEP on the
    ...    leaf's VXLAN device, the all-zeros MAC with a destination.
    [Arguments]    ${container}    ${remote}
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    docker exec ${container} bridge fdb show dev vxlan-acc
    Should Match Regexp    ${out}    00:00:00:00:00:00 dst ${remote}    no flood entry to ${remote}: ${out}

Mirror Should Forward Nothing
    [Arguments]    ${up}
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    docker exec ${up} ip netns exec dataplane ip -d link show evpn${vni}
    Should Be Equal As Integers    ${rc}    0    no mirror: ${out}
    Should Contain    ${out}    vxlan id ${vni} local ${vtep}
    Should Contain    ${out}    dstport 4789
    Should Contain    ${out}    nolearning
    Should Contain    ${out}    master evbr${vni}
    Should Match Regexp    ${out}    bridge_slave .*learning off
    ${rc}    ${members} =    Run And Return Rc And Output
    ...    docker exec ${up} ip netns exec dataplane ip -o link show master evbr${vni}
    ${count} =    Get Line Count    ${members}
    Should Be Equal As Integers    ${count}    1    the mirror's bridge has other ports: ${members}
    ${rc}    ${addrs} =    Run And Return Rc And Output
    ...    docker exec ${up} ip netns exec dataplane ip -6 addr show dev evbr${vni}
    Should Not Contain    ${addrs}    inet6    the mirror's bridge has an IPv6 address: ${addrs}
    ${rc}    ${addrs} =    Run And Return Rc And Output
    ...    docker exec ${up} ip netns exec dataplane ip -6 addr show dev evpn${vni}
    Should Not Contain    ${addrs}    inet6    the mirror has an IPv6 address: ${addrs}

Leaf VNI
    [Documentation]    The leaf's VXLAN device down withdraws the VNI's
    ...    IMET route; up announces it again.
    [Arguments]    ${container}    ${state}
    ${rc}    ${out} =    Run And Return Rc And Output    docker exec ${container} ip link set vxlan-acc ${state}
    Should Be Equal As Integers    ${rc}    0    ${out}

Leaf2 Joins The VNI
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    docker exec ${leaf2} sh -c 'ip link add br-acc type bridge && ip link add vxlan-acc type vxlan id ${vni} local ${leaf2-vtep} dstport 4789 nolearning && ip link set vxlan-acc master br-acc && ip link set vxlan-acc type bridge_slave learning off && ip link set vxlan-acc up && ip link set br-acc up'
    Should Be Equal As Integers    ${rc}    0    ${out}

Leaf2 Leaves The VNI
    Run And Return Rc And Output    docker exec ${leaf2} sh -c 'ip link del vxlan-acc; ip link del br-acc'

LNS Should Hold Sessions
    [Arguments]    ${container}    ${count}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    l2tp-sessions
    Should Be Equal As Integers    ${rc}    0    l2tp-sessions failed: ${out}
    ${n} =    Evaluate    len(json.loads($out).get("l2tp-sessions", []))    modules=json
    Should Be Equal As Integers    ${n}    ${count}    the LNS holds ${n} sessions: ${out}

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
