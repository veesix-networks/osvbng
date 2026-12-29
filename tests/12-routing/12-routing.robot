# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
v0's 01-smoke routing half on the 03 topology (ADR 0038 points 1, 2, 8,
10, 11 and 13; research/routing.md RT-3, RT-5, RT-13): both members
run OSPF on their uplinks and iBGP from their loopbacks to the FRR core
router, the pool rides the group as its SrgPrefix and only the active
member advertises it (advertise-when-backup is off here). Then the
cases v0 could not state: the CP killed and the advertisement unchanged
(routing lives on the UP, ADR 0003), bgpd killed on the active member
with graceful restart off (the core withdraws the prefix until watchfrr
brings bgpd back with its configuration) and with it on (the core keeps
the prefix throughout, through the new session until the member's
End-of-RIB, because the bgpd watchfrr restarted after a kill claims its
forwarding preserved and a bgpd the UP started does not). The
on-demand show on the osvbng-show origin is read once over gNMI, which
is how an operator sees a member's peers.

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

Suite Setup         Deploy Routing Lab
Suite Teardown      Destroy Routing Lab

*** Variables ***
${lab-name}         osvbng-srg-switchover
${lab-file}         ${CURDIR}/../03-srg-switchover/03-srg-switchover.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc
${cover-nodes}      cp up1 up2
${session-count}    3
${pool}             10.1.1.0/24
${pool6}            2001:db8:2::/64
${pd-pool}          2001:db8:200::/40
${blaster-net}      10.100.0.0/24
${blaster-net6}     2001:db8:ffff::/64
${uplink6-up1}      2001:db8:ffff:1::1
${flows}            6
${core-lo}          10.254.0.100
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
${SHOW_CP}          ${CURDIR}/../lib/show-cp.sh

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

Configuration Commits Over gNMI
    [Documentation]    The group clears promote-on-isolation (ADR 0067
    ...    point 2, Brandon 2026-11-27): this suite kills bgpd on the
    ...    active member to prove graceful restart and the withdrawal
    ...    without it, and a member whose bgpd is gone has lost its
    ...    core by the trigger's rule, which would move the group to
    ...    the other member. tests/43 proves the trigger.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Both Members Converge
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP

# --- OSPF and BGP up from both members ---

OSPF Adjacencies Form On The Mirrored Uplinks
    [Documentation]    ADR 0038 point 7: ospfd on each member runs on the
    ...    linux-cp mirror of its uplink, point-to-point with MD5 (v0
    ...    01); the core sees both adjacencies Full.
    Wait For OSPF Full Neighbors On Core    ${core}    2

BGP Sessions Establish From The Members' Loopbacks
    [Documentation]    iBGP sourced from each member's own mirrored
    ...    loopback with an MD5 password (v0 01), reachable through
    ...    OSPF; the core sees both Established.
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}

The Members Learn The Core's Routes Into VPP
    [Documentation]    RT-13 observed: each member's instance is
    ...    connected, its kernel RIB holding the blaster's network and
    ...    the core's loopback by OSPF, and linux-cp mirrors both into
    ...    VPP's table.
    Wait Until Keyword Succeeds    30s    1s
    ...    UP RIB Should Have    ${up1}    ${blaster-net}    ospf
    Wait Until Keyword Succeeds    30s    1s
    ...    UP RIB Should Have    ${up2}    ${blaster-net}    ospf
    UP RIB Should Have    ${up1}    ${core-lo}/32    ospf
    UP RIB Should Have    ${up2}    ${core-lo}/32    ospf
    UP FIB Should Contain    ${up1}    ${blaster-net}
    UP FIB Should Contain    ${up2}    ${blaster-net}
    UP FIB Should Contain    ${up1}    ${core-lo}/32
    UP FIB Should Contain    ${up2}    ${core-lo}/32

The Pool Is Advertised By The Active Member Only
    [Documentation]    RT-3 (R-135), RT-5 (6.7.6 Table 49): with the
    ...    Route Advertisement State flag off the backup advertises
    ...    nothing, so the core holds one path, from up1's loopback with
    ...    the active policy's local preference, and routes the pool to
    ...    up1; up2's own BGP table holds no network for it.
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Path Count Should Be    ${core}    ${pool}    1
    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up1}
    Core Path From Should Have Local Preference    ${core}    ${pool}    ${lo-up1}    200
    Core Route Should Be Via    ${core}    ${pool}    10.100.1.1
    UP BGP Should Not Hold    ${up2}    ${pool}
    FRR Reload Delta Should Be Empty    ${up1}
    FRR Reload Delta Should Be Empty    ${up2}

The IPv6 Pools Are Advertised By The Active Member Only
    [Documentation]    The IPv6 twin (ADR 0042 point 4; design/dhcpv6-
    ...    ipoe.md "tests/02, tests/12 and the core"): the ipv6 pool and
    ...    the pd pool ride the group as its v6 SrgPrefixes in the ipv6
    ...    unicast family of the same sessions, from the active member
    ...    alone, with the core's route by up1's uplink; the members
    ...    learn the blaster's v6 network from the core the same way.
    FOR    ${prefix}    IN    ${pool6}    ${pd-pool}
        Wait Until Keyword Succeeds    30s    1s
        ...    Core Path Count Should Be    ${core}    ${prefix}    1
        Core Best Path Should Be From    ${core}    ${prefix}    ${lo-up1}
        Core Path From Should Have Local Preference    ${core}    ${prefix}    ${lo-up1}    200
        Core Route Should Be Via    ${core}    ${prefix}    ${uplink6-up1}
        UP BGP Should Not Hold    ${up2}    ${prefix}
    END
    Wait Until Keyword Succeeds    90s    1s
    ...    UP RIB Should Have    ${up1}    ${blaster-net6}    bgp
    UP FIB Should Contain    ${up1}    ${blaster-net6}

The Operator Reads A Member's Peers Over gNMI
    [Documentation]    ADR 0038 point 8: one Get on the osvbng-show origin
    ...    is answered by the member's own stack; up1's bgp-summary names
    ...    the core as Established.
    ${result} =    Run Process    ${SHOW_CP}    ${cp}    bgp-summary    up-lab-1    stderr=STDOUT
    Log    ${result.stdout}
    Should Be Equal As Integers    ${result.rc}    0    gNMI Get refused: ${result.stdout}
    Should Contain    ${result.stdout}    ${core-lo}    the show does not name the core
    Should Contain    ${result.stdout}    Established    the show does not report the session established

A Sample Subscription On A Member's Peers Sees The Session Drop
    [Documentation]    #579 (research/gnmi-show-ldp-subscribe.md GSH-4,
    ...    GSH-5): a STREAM SAMPLE Subscribe on up1's bgp-summary is
    ...    answered with a sample of the member's own stack once per
    ...    interval it asked for, and a sample after the core shuts the
    ...    session down shows it no longer Established. The core lets
    ...    the session back and the pool returns to up1.
    [Tags]    slow
    ${handle} =    Start gNMI Watch    ${cp}    osvbng-show:/bgp-summary[user-plane=up-lab-1]    bgp-sample    sample=10s
    Wait Until Keyword Succeeds    30s    1s    Samples Should Number At Least    bgp-sample    2
    ${before} =    Watch Updates    bgp-sample
    Core BGP Neighbor    ${lo-up1}    shutdown
    Wait Until Keyword Succeeds    40s    1s    A Sample Should Show The Core Session Down    bgp-sample
    Core BGP Neighbor    ${lo-up1}    no shutdown
    Stop gNMI Watch    bgp-sample    ${handle}
    Samples Should Be Spaced By At Least    ${before}    9
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up1}
    [Teardown]    Run Keywords
    ...    Run Keyword And Ignore Error    Core BGP Neighbor    ${lo-up1}    no shutdown    AND
    ...    Run And Return Rc And Output    docker rm -f osvbng-watch-bgp-sample

Subscribers Come Online And Traffic Flows By Routing
    [Documentation]    v0 01's forwarding half: three subscribers online
    ...    through up1 with every flow verified, the downstream by the
    ...    core's BGP route and the upstream by the member's OSPF route.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For Sessions In VPP    ${up1}    ${session-count}
    Wait For IPv6 Sessions In VPP    ${up1}    ${session-count}
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=${flows}

# --- The CP away ---

The Advertisement Survives The CP
    [Documentation]    ADR 0003 and ADR 0038 point 1: routing runs on
    ...    the UP, so the core's path, its route and the subscribers'
    ...    traffic are untouched while the CP is stopped; the CP returns
    ...    and audits clean.
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Stop CP    ${cp}
    Sleep    10s    ten seconds with the control plane stopped, in which the advertisement must stay
    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up1}
    Core Route Should Be Via    ${core}    ${pool}    10.100.1.1
    Core Path Count Should Be    ${core}    ${pool}    1
    Core Best Path Should Be From    ${core}    ${pool6}    ${lo-up1}
    Core Best Path Should Be From    ${core}    ${pd-pool}    ${lo-up1}
    Verify No Session Flaps    ${subscribers}
    Start CP    ${cp}
    Wait For New Audit Clean    ${cp}    ${audits}    90s
    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up1}
    FRR Reload Delta Should Be Empty    ${up1}

# --- bgpd killed, graceful restart off ---

bgpd Killed Without Graceful Restart Withdraws The Prefix Until It Returns
    [Documentation]    ADR 0038 point 11 (research/routing.md option 13):
    ...    graceful restart is off by default, so the core drops the
    ...    prefix the moment the active member's bgpd dies (failing
    ...    toward nothing rather than toward a dead dataplane); watchfrr
    ...    restarts bgpd with the rendered configuration, the session
    ...    comes back and so does the prefix. The subscribers' sessions
    ...    never notice (the dataplane is untouched). The bgpd killed
    ...    died on its own, so the one watchfrr restarts runs FRR's -K
    ...    (docker/frr-restart.sh); with graceful restart off its
    ...    capability lists no family, so nothing is claimed, and the
    ...    prefix coming back proves the restarting speaker's procedures
    ...    -K turns on hold nothing back.
    ${pid} =    FRR Daemon PID    ${up1}    bgpd
    Kill FRR Daemon    ${up1}    bgpd
    Wait Until Keyword Succeeds    15s    0.5s
    ...    Core Prefix Should Be Absent    ${core}    ${pool}
    Wait Until Keyword Succeeds    60s    1s
    ...    bgpd Restarted    ${up1}    ${pid}
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up1}
    Core Path From Should Have Local Preference    ${core}    ${pool}    ${lo-up1}    200
    Core Route Should Be Via    ${core}    ${pool}    10.100.1.1
    FRR Reload Delta Should Be Empty    ${up1}
    Verify No Session Flaps    ${subscribers}

# --- bgpd killed, graceful restart on ---

Graceful Restart Enables Over gNMI
    [Documentation]    The instance leaf of ADR 0038 point 11 turns
    ...    rfc4724 graceful restart on for both members; FRR renegotiates
    ...    the sessions with the capability and they come back
    ...    Established with the prefix still advertised.
    ${reloads} =    Count Log Lines    ${up1}    "msg":"routing configuration reloaded"
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/graceful-restart-on.json
    Wait For New Log Line    ${up1}    "msg":"routing configuration reloaded"    ${reloads}    30s
    ${running} =    Vtysh On UP    ${up1}    show running-config
    Should Contain    ${running}    bgp graceful-restart    graceful restart is not in up1's running configuration
    Sleep    3s    the sessions go down to renegotiate before they are waited for again
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up1}
    # up2's bgpd is the one its UP started (watchfrr's first `restart
    # all`) and never restarted alone, so its renegotiated session lists
    # the family with the Forwarding State bit clear: a UP start never
    # claims forwarding it may have lost (ADR 0038 point 11). up1's
    # bgpd is the one watchfrr restarted in the case above.
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Peer Forwarding State Bit Should Be    ${core}    ${lo-up2}    ${False}
    FRR Reload Delta Should Be Empty    ${up1}
    FRR Reload Delta Should Be Empty    ${up2}

bgpd Killed With Graceful Restart Keeps The Prefix At The Core
    [Documentation]    rfc4724 4.2 and 4.1, ADR 0038 point 11: the
    ...    core, a helper, keeps the dead bgpd's paths as stale while the
    ...    session is down. The bgpd killed died on its own, and
    ...    watchfrr restarts it alone under a VPP that forwarded
    ...    throughout, zebra holding the dead bgpd's routes as a
    ...    graceful restart client's, so the new bgpd's OPEN carries the
    ...    Forwarding State bit and the core keeps the stale paths
    ...    through the new session rather than removing them the moment
    ...    it is established (4.2);
    ...    up1 defers its selection to the core's End-of-RIB, advertises
    ...    the pool, which replaces the stale path in place, and sends its
    ...    own (4.1). The core's route to up1 is read every half second
    ...    from the kill until that End-of-RIB has arrived on a new
    ...    session, and once after it, so the prefix never leaves the
    ...    core's RIB and the subscribers' traffic never pauses. Slow by
    ...    watchfrr's floor: it restarts a daemon at most once a minute,
    ...    and bgpd came back in the case before last.
    [Tags]    slow
    ${pid} =    FRR Daemon PID    ${up1}    bgpd
    ${before} =    Core BGP Peer Graceful Restart    ${core}    ${lo-up1}
    Kill FRR Daemon    ${up1}    bgpd
    WHILE    True    limit=150s    on_limit_message=the core never had up1's End-of-RIB on a new session
        Core Route Should Be Via    ${core}    ${pool}    10.100.1.1
        ${gr} =    Core BGP Peer Graceful Restart    ${core}    ${lo-up1}
        IF    ${gr}[established] > ${before}[established] and ${gr}[eor]    BREAK
        Sleep    0.5s    half a second between two reads of the peer
    END
    Should Be True    ${gr}[fbit]    up1's restarted bgpd claimed no forwarding preserved: ${gr}
    Core Route Should Be Via    ${core}    ${pool}    10.100.1.1
    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up1}
    Core Path From Should Have Local Preference    ${core}    ${pool}    ${lo-up1}    200
    bgpd Restarted    ${up1}    ${pid}
    FRR Reload Delta Should Be Empty    ${up1}
    Verify No Session Flaps    ${subscribers}

Every Flow Is Verified At The End
    Verify Traffic Flowing    ${subscribers}    ${session-count}    flows=${flows}
    Stop BNG Blaster    ${subscribers}
    ${flapped} =    Verify Report    ${subscribers}    ${session-count}    flows=${flows}
    Should Be Equal As Integers    ${flapped}    0    ${flapped} session(s) renegotiated

*** Keywords ***
Core BGP Neighbor
    [Documentation]    Shuts or restores the core's BGP session to one
    ...    member ("shutdown", "no shutdown").
    [Arguments]    ${neighbor}    ${action}
    ${line} =    Set Variable If    '${action}' == 'shutdown'    neighbor ${neighbor} shutdown    no neighbor ${neighbor} shutdown
    Docker Exec Should Succeed    ${core}    vtysh -c "configure terminal" -c "router bgp 65000" -c "${line}"

Samples Should Number At Least
    [Arguments]    ${name}    ${n}
    ${lines} =    Watch Updates    ${name}
    ${len} =    Get Length    ${lines}
    Should Be True    ${len} >= ${n}    ${len} samples, want at least ${n}

Core Session State In Sample
    [Documentation]    The IPv4 unicast state of the member's session to
    ...    the core in one watch line, "none" when the sample lacks it.
    [Arguments]    ${line}
    ${state} =    Evaluate    json.loads($line.split(' ', 2)[2]).get('ipv4Unicast', {}).get('peers', {}).get('${core-lo}', {}).get('state', 'none')    modules=json
    RETURN    ${state}

A Sample Should Show The Core Session Down
    [Arguments]    ${name}
    ${lines} =    Watch Updates    ${name}
    ${last} =    Get From List    ${lines}    -1
    ${state} =    Core Session State In Sample    ${last}
    Should Not Be Equal    ${state}    Established    the last sample still shows the session established

Samples Should Be Spaced By At Least
    [Documentation]    Consecutive samples are at least the seconds apart
    ...    (the sample interval, less the timer's jitter), and every one
    ...    of them showed the session established.
    [Arguments]    ${lines}    ${seconds}
    @{ts} =    Evaluate    [int(l.split(' ', 1)[0]) for l in $lines]
    ${gaps} =    Evaluate    [(b - a) / 1e9 for a, b in zip($ts, $ts[1:])]
    ${short} =    Evaluate    [g for g in $gaps if g < ${seconds}]
    Should Be Empty    ${short}    samples closer than ${seconds} s: ${gaps}
    FOR    ${line}    IN    @{lines}
        ${state} =    Core Session State In Sample    ${line}
        Should Be Equal    ${state}    Established
    END

bgpd Restarted
    [Documentation]    watchfrr brought bgpd back under a new pid.
    [Arguments]    ${up}    ${previous}
    ${pid} =    FRR Daemon PID    ${up}    bgpd
    Should Not Be Equal    ${pid}    ${previous}    bgpd not restarted yet

Deploy Routing Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy Routing Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    12-routing    ${cover-nodes}
