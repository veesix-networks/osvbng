# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
An L2TP LNS whose tunnel endpoint is in a VRF, dialled across an MPLS
L3VPN, through everything that can restart under it (osvbng #585's
report; ADR 0057, ADR 0069, ADR 0118).

The reporter's LAC reaches the LNS loopbacks in a VRF across the L3VPN.
When a restarted VPP came back without its VPN labels, the tunnel's own
packets were dropped with everything else for the VRF and the LAC
marked the LNS dead, so every call went with it. No suite had an L2TP
endpoint in a VRF, or anything killed under one.

tests/68's core. srg-1 on both members holds the tunnel group at
192.0.2.1 in VRF customer-a, a VPN route from the active member; the
LAC is xl2tpd behind the PE, in the PE's VRF, with two calls by
FreeRADIUS: `plain` (user1, a pool address, ppp0) and `static` (user2,
an address in no pool and a block tagged 100, ppp1). The calls' far end
is 10.200.0.1, the PE's second address in the VRF, routed into each
call: a ping out of a call crosses the tunnel, the LNS and the L3VPN
both ways.

Each restart case kills one thing on the member active for the group
and asserts what an operator needs: both pppd are the ones that dialled
(no call dropped, nothing renegotiated), the routes are at the PE from
whichever member holds the group, a ping out of each call answers, and
the group goes home to up1 by the operator's commit. Whether a kill
moves the group is the product's to decide and is logged, not asserted.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../frr.robot
Resource            ../gnmi.robot
Resource            ../l2tp.robot
Resource            ../l3vpn.robot

Suite Setup         Deploy L3VPN L2TP Lab
Suite Teardown      Destroy L3VPN L2TP Lab

*** Variables ***
${lab-name}         osvbng-l3vpn-l2tp
${lab-file}         ${CURDIR}/69-l3vpn-l2tp.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${pe}               clab-${lab-name}-pe
${freeradius}       clab-${lab-name}-freeradius
${lac}              clab-${lab-name}-lac
${bridge}           osvbng-acc
${cover-nodes}      cp up1 up2
${vrf}              customer-a
${rd}               65000:100
${pool}             192.168.123
${demux-node}       linux-cp-mpls-vrf-demux
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
${lac-ip}           10.100.0.11
${lns-addr}         192.0.2.1/32
# The PE's second address in the VRF, the far end of a call's ping.
${far-end}          10.200.0.1
${group-state}      /access/resilience-groups/resilience-group[name=srg-1]/state/active-member
# config/freeradius/authorize: user2's address and its block tagged 100.
${static-address}   198.51.100.7
${route-tag-100}    192.0.2.64/29

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

FreeRADIUS Is Ready
    FreeRADIUS Ready    ${freeradius}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Both Members Converge
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2

Both Members Reach The PE's VRF And The Group Is Home On up1
    [Documentation]    A member is ready for srg-1 once VRF customer-a
    ...    holds a route learned from the PE (ADR 0066), which needs
    ...    OSPF, LDP and the VPN session up first. Until then each
    ...    member reports the instance cut off, and the CP's promotion
    ...    on isolation can move the group between them before either
    ...    has ever been ready (seen three times in twenty seconds, the
    ...    group left on up2). The cases below start from up1, so the
    ...    group is put there once both members are ready.
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    240s    2s
        ...    VRF Should Hold A Route From The PE    ${up}
    END
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE    timeout=120s
    Wait For SRG State    ${cp}    up-lab-2    BACKUP    timeout=60s

The LNS Address Is A VPN Route With The Active Member Preferred
    [Documentation]    ADR 0069 point 2 in a VRF: srg-1's local address
    ...    leaves VRF customer-a as a VPN-IPv4 route from both members,
    ...    the active with the active policy's local preference, so the
    ...    PE sends the LAC's tunnel to up1.
    FOR    ${member}    IN    ${lo-up1}    ${lo-up2}
        Wait For Core VPN Peer Established    ${pe}    ${member}    family=ipv4
    END
    Wait Until Keyword Succeeds    60s    1s
    ...    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${lns-addr}    ${lo-up1}    200
    Core VPN Path Count Should Be    ${pe}    ${rd}    ${lns-addr}    2

# --- The calls ---

Two Calls Come Up Across The L3VPN Through RADIUS
    [Documentation]    The LAC, in the PE's VRF, opens a tunnel for each
    ...    section to the LNS address across the label switched path;
    ...    each call is authenticated by FreeRADIUS, user1 with a pool
    ...    address and user2 with the static one its Accept names.
    Start xl2tpd    ${lac}
    LAC Places A Call    ${lac}    plain
    LAC Places A Call    ${lac}    static
    ${plain}    ${peer} =    Wait Until Keyword Succeeds    45s    1s    pppd IPv4 Addresses    ${lac}    ppp0
    Should Start With    ${plain}    ${pool}.
    ${static}    ${peer} =    Wait Until Keyword Succeeds    45s    1s    pppd IPv4 Addresses    ${lac}    ppp1
    Should Be Equal    ${static}    ${static-address}
    ${tunnels} =    Established L2TP Tunnels    ${cp}    ${lac-ip}
    Length Should Be    ${tunnels}    2    established tunnels from the LAC: ${tunnels}
    FOR    ${ifname}    IN    ppp0    ppp1
        Docker Exec Should Succeed    ${lac}    ip route replace ${far-end}/32 dev ${ifname} metric ${{ 10 if '${ifname}' == 'ppp0' else 20 }}
    END
    ${pids} =    Call PIDs
    Set Suite Variable    ${CALLS}    ${pids}

The Calls Forward Both Ways Through The Tunnel And The VPN
    [Documentation]    A ping out of each call to the PE's address in
    ...    the VRF: into the tunnel, across the L3VPN to the member, out
    ...    of the session into VRF customer-a, across the L3VPN again to
    ...    the PE, and back the same way.
    Both Calls Ping
    MPLS FIB Holds VRF Demuxes    ${up1}    1
    Wait Until Keyword Succeeds    30s    1s
    ...    Demux Dispatched Both Families    ${up1}    ipv6=${False}

The Static Call's Routes Are VPN Routes From The Active Member With The Tag's Local Preference
    [Documentation]    ADR 0118 for an LNS session in a VRF: user2's
    ...    address, in no pool, and its tagged block are VPN-IPv4 routes
    ...    from up1 alone, the block at SESSION-ROUTES' local preference
    ...    50; up2, backup, writes no subscriber route.
    The Session Routes Should Be At The PE From    ${lo-up1}
    Subscriber Kernel Routes Should Number    ${up2}    0

# --- A switchover ---

A Switchover Moves The Tunnels And The Routes With The Group And Back
    [Documentation]    TR-459 4.4.7, ADR 0069 point 10: srg-1 moved to
    ...    up2, the PE's best path to the LNS address and the session
    ...    routes are up2's, both calls are the ones that dialled and
    ...    ping; and back.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up2.json
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait Until Keyword Succeeds    30s    1s
    ...    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${lns-addr}    ${lo-up2}    200
    The Session Routes Should Be At The PE From    ${lo-up2}
    The Calls Held And Ping
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait Until Keyword Succeeds    30s    1s
    ...    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${lns-addr}    ${lo-up1}    200
    The Session Routes Should Be At The PE From    ${lo-up1}
    The Calls Held And Ping

# --- Restarts under the calls ---

An Agent Kill On The Active Member Drops No Call
    [Documentation]    ADR 0022: the agent killed, VPP forwards on and
    ...    FRR keeps advertising; the new agent adopts the dataplane.
    ${adoptions} =    Count Log Lines    ${up1}    "msg":"dataplane adopted
    Kill Agent    ${up1}
    FOR    ${i}    IN RANGE    10
        The Session Routes Are At The PE From    ${lo-up1}
        Sleep    1s
    END
    Wait For New Log Line    ${up1}    "msg":"dataplane adopted    ${adoptions}    60s
    The Calls Held And Ping

bgpd Killed On The Active Member Drops No Call
    Kill FRR Daemon    ${up1}    bgpd
    The Calls Ride It Out And The Group Goes Home

zebra Killed On The Active Member Drops No Call
    Kill FRR Daemon    ${up1}    zebra
    The Calls Ride It Out And The Group Goes Home

VPP Killed On The Active Member Drops No Call And It Carries The Tunnels Again
    [Documentation]    The defect of osvbng #585's report (osvbng-vpp
    ...    patch 0011): the new VPP is reprogrammed from the agent's
    ...    mirror and has linux-cp read the kernel again, so it holds
    ...    both VPN labels over the VRF's tables. Home on up1 again, the
    ...    tunnels' packets and the calls' reach it from the PE, with
    ...    the bgpd it had before: the LAC never marks the LNS dead.
    ${epochs} =    Count Log Lines    ${up1}    dataplane epoch started
    ${bgpd} =    FRR Daemon PID    ${up1}    bgpd
    Kill VPP    ${up1}
    Wait For New Dataplane Epoch    ${up1}    ${epochs}    60s
    Wait Until Keyword Succeeds    30s    1s
    ...    MPLS FIB Holds VRF Demuxes    ${up1}    1
    The Calls Ride It Out And The Group Goes Home
    ${now} =    FRR Daemon PID    ${up1}    bgpd
    Should Be Equal    ${now}    ${bgpd}    bgpd was restarted on up1, which is what put the labels back before the fix
    Wait Until Keyword Succeeds    30s    1s
    ...    Demux Dispatched Both Families    ${up1}    ipv6=${False}

Both Calls Are The Ones That Dialled
    The Calls Held And Ping
    FRR Reload Delta Should Be Empty    ${up1}
    FRR Reload Delta Should Be Empty    ${up2}
    [Teardown]    Stop xl2tpd    ${lac}

*** Keywords ***
Deploy L3VPN L2TP Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy L3VPN L2TP Lab
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    69-l3vpn-l2tp    ${cover-nodes}

VRF Should Hold A Route From The PE
    [Arguments]    ${up}
    ${routes} =    Docker Exec Should Succeed    ${up}    ip -n dataplane route show vrf ${vrf} proto bgp
    Should Not Be Empty    ${routes}    ${up}'s VRF ${vrf} holds no route from the PE

Call PIDs
    [Documentation]    The pppd of each call; a changed pid is a call
    ...    that dropped and was placed again.
    ${plain} =    pppd PID    ${lac}    plain
    ${static} =    pppd PID    ${lac}    static
    RETURN    ${plain} ${static}

Both Calls Ping
    [Documentation]    Three answers out of each call from the PE's
    ...    address in the VRF.
    FOR    ${ifname}    IN    ppp0    ppp1
        Wait Until Keyword Succeeds    30s    1s
        ...    Docker Exec Should Succeed    ${lac}    ping -c 3 -i 0.2 -W 1 -I ${ifname} ${far-end}
    END

The Calls Held And Ping
    [Documentation]    Both pppd are the ones that dialled, so no call
    ...    dropped and none was placed again, and each forwards.
    ${pids} =    Call PIDs
    Should Be Equal    ${pids}    ${CALLS}    a call dropped: the pppd pids were ${CALLS}
    Both Calls Ping

The Session Routes Are At The PE From
    [Documentation]    user2's two routes are the one VPN path each,
    ...    from the member, with SESSION-ROUTES' local preference.
    [Arguments]    ${member}
    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${static-address}/32    ${member}    100
    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${route-tag-100}    ${member}    50
    FOR    ${prefix}    IN    ${static-address}/32    ${route-tag-100}
        Core VPN Path Count Should Be    ${pe}    ${rd}    ${prefix}    1
    END

The Session Routes Should Be At The PE From
    [Arguments]    ${member}    ${timeout}=60s
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    The Session Routes Are At The PE From    ${member}

Loopback Of The Active Member
    ${active} =    State Leaf Or Empty    ${cp}    ${group-state}
    Should Be True    $active in ('up-lab-1', 'up-lab-2')    srg-1 is active on "${active}"
    ${lo} =    Set Variable If    '${active}' == 'up-lab-1'    ${lo-up1}    ${lo-up2}
    RETURN    ${lo}

The Session Routes Are At The PE From The Active Member
    ${lo} =    Loopback Of The Active Member
    The Session Routes Are At The PE From    ${lo}

The Calls Ride It Out And The Group Goes Home
    [Documentation]    After a kill on up1: the session routes are at
    ...    the PE from whichever member holds the group, both calls held
    ...    and ping; then the operator's commit takes the group home to
    ...    up1 (held until up1 is ready, ADR 0066), the routes follow and
    ...    the calls ping through it.
    # tests/68's settle: read before the kill has reached the PE and
    # the CP, the paths are those of before it, and a commit of
    # active-member made then is overtaken by the CP's own promotion.
    Sleep    15s
    Wait Until Keyword Succeeds    120s    1s
    ...    The Session Routes Are At The PE From The Active Member
    ${lo} =    Loopback Of The Active Member
    Log    the group is on ${lo} after the kill
    The Calls Held And Ping
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE    timeout=240s
    Wait For SRG State    ${cp}    up-lab-2    BACKUP    timeout=60s
    The Session Routes Should Be At The PE From    ${lo-up1}    120s
    Wait Until Keyword Succeeds    60s    1s
    ...    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${lns-addr}    ${lo-up1}    200
    The Calls Held And Ping
