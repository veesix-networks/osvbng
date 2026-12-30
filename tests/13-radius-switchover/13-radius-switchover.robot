# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The two-UP RADIUS switchover with accounting of research/radius.md's
exit (v0 suite 16's RADIUS half; ADR 0033 point 7, rule 10): the 10
topology with FreeRADIUS, one PPPoE subscriber authenticated by RADIUS
with its address from the Accept's Framed-Pool and interim accounting
on the service profile's interval. A CP-managed switchover to up2 and
back: the address is kept on both members, no RADIUS packet leaves
during the move, the interims keep counting, and the Stop after the
moves reports both members' forwarding: the counters of each member
are cumulative since the session was installed on it, and the core's
baseline folds the old active's at each move (the StatsQuery to it
first), so the Stop's packets equal what up1 and up2 each decapsulated,
added. sessions-flapped 0 throughout.

The core is the 03 FRR router (ADR 0038 point 13): the RADIUS pool
rides the group as a second SrgPrefix beside the profile's pool, and
the core's best path for it follows the active member on each move.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../frr.robot

Suite Setup         Deploy Switchover Lab
Suite Teardown      Destroy Switchover Lab

*** Variables ***
${lab-name}         osvbng-radius-switchover
${lab-file}         ${CURDIR}/13-radius-switchover.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${freeradius}       clab-${lab-name}-freeradius
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc-rad
${cover-nodes}      cp up1 up2
${RADIUS_DETAIL}    /var/log/freeradius/radacct/172.31.100.10/detail-*
${radius-pool}      10.1.2.0/24
${routed-pool}      10.1.3.0/24
${framed-route}     10.1.3.0/26
${subscriber-route}    192.0.2.0/24
${static-address}    198.51.100.7
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
# The circuit's sub-interface as both members' VPP name it (S-VLAN
# 100, C-VLAN 7 on the access port).
${circuit-interface}    host-eth1.409607

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}
    Wait For Log Line    ${up1}    "msg":"bng_pppoe capabilities"    60s    "lcp_echo_offload":true
    Wait For Log Line    ${up2}    "msg":"bng_pppoe capabilities"    60s    "lcp_echo_offload":true

FreeRADIUS Is Ready
    FreeRADIUS Ready    ${freeradius}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Both Members Converge
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2

Group Is Active On up1 And Backup On up2
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP

The Core Routes The RADIUS Pool To The Active Member
    [Documentation]    RT-3: a pool the Accept picks by Framed-Pool is a
    ...    group prefix like the profile's; both members advertise it
    ...    and the core prefers the active one.
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Path Count Should Be    ${core}    ${radius-pool}    2
    Core Best Path Should Be From    ${core}    ${radius-pool}    ${lo-up1}
    Core Route Should Be Via    ${core}    ${radius-pool}    10.100.1.1

# --- Static: the RADIUS session on both members ---

A RADIUS Subscriber Comes Online Through up1 With The Accept's Pool On Both Members
    [Documentation]    The Accept's Framed-Pool address is the session's
    ...    on every member (hot standby, SRG-17): the same PppoeSession
    ...    reaches up2 with the same address, so a switchover installs
    ...    and renegotiates nothing.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Log Line    ${cp}    "msg":"radius access accepted"    30s    "username":"user1"
    Wait For Sessions Established    ${subscribers}    1
    Wait For PPPoE Sessions In VPP    ${up1}    1
    Wait For PPPoE Sessions In VPP    ${up2}    1
    ${on-up1} =    Execute VPP Command    ${up1}    show bng_pppoe sessions
    ${on-up2} =    Execute VPP Command    ${up2}    show bng_pppoe sessions
    ${addr} =    Get Regexp Matches    ${on-up1}    (10\\.1\\.2\\.\\d+) vrf 0    1
    Should Not Be Empty    ${addr}    the address on up1 is not from the RADIUS pool: ${on-up1}
    Should Contain    ${on-up2}    ${addr}[0] vrf 0    up2 holds another address
    Wait For Traffic Flowing    ${subscribers}    1
    Wait For Radius Detail    ${freeradius}    Acct-Status-Type = Start
    Wait For Log Line    ${cp}    "msg":"radius accounting acknowledged"    30s    "kind":"Start"

# --- The Accept's Framed-Route (research/framed-route.md, ADR 0038 point 4) ---

The Accept's Framed-Route Is In The FIB Of Both Members Next Hop The Session
    [Documentation]    FR-7, FR-10 (rfc2865 5.22; ADR 0038 point 4; rule
    ...    10): the /26 of user1's Accept is an entry of both members'
    ...    tables resolving to the session's DPO, the backup's like the
    ...    active's, and the session line names it.
    Wait Until Keyword Succeeds    20s    1s    Framed Route Should Be In FIB    ${up1}    ${framed-route}
    Wait Until Keyword Succeeds    20s    1s    Framed Route Should Be In FIB    ${up2}    ${framed-route}
    ${on-up1} =    Execute VPP Command    ${up1}    show bng_pppoe sessions
    Should Contain    ${on-up1}    framed ${framed-route}    no session line names the framed route: ${on-up1}

The Core Routes The Framed Prefix Under The Advertised Aggregate
    [Documentation]    FR-8 (ADR 0038 point 4): the /26 reaches the core
    ...    only inside the routed pool's /24 the group advertises,
    ...    preferred from the active member; the /26 itself is never
    ...    announced.
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Path Count Should Be    ${core}    ${routed-pool}    2
    Core Best Path Should Be From    ${core}    ${routed-pool}    ${lo-up1}
    Core Route Should Be Via    ${core}    ${routed-pool}    10.100.1.1
    Core Prefix Should Be Absent    ${core}    ${framed-route}

Traffic Through The Framed Route Flows Both Ways
    [Documentation]    FR-9 (TR-459 6.8.1.5): the upstream sourced from
    ...    inside the /26 is admitted by bng_pppoe's filter (the lookup
    ...    on the mismatch, counted apart from the session's own
    ...    address) and the downstream to an address in it is routed to
    ...    the session; both stream flows verified by bngblaster's
    ...    receive side.
    Wait For Stream Flows Verified    ${subscribers}    2
    ${framed} =    VPP Node Error Count    ${cp}    up-lab-1    bng-pppoe-input    framed
    Should Be True    ${framed} > 0    bng-pppoe-input admitted no framed source on up1

The First Interim Counts The Active Member's Forwarding
    [Documentation]    ADR 0033 point 6: the active member's reports are
    ...    the accounting source; the first interim within 60 s plus 10
    ...    percent carries what up1 decapsulated so far.
    Wait For Radius Detail    ${freeradius}    Acct-Status-Type = Interim-Update    90s
    ${packets} =    Radius Detail Max    ${freeradius}    Acct-Input-Packets
    Should Be True    ${packets} > 0

# --- Switchover to up2 ---

Switchover To up2 Sends No RADIUS Packet And Keeps The Address
    [Documentation]    Rule 10, ADR 0033 point 7: a switchover is not a
    ...    session event to the server: no Access-Request, no Start, no
    ...    Stop leaves during the move; the subscriber keeps its
    ...    address and its session (sessions-flapped 0).
    ${requests} =    Radius Log Count    ${freeradius}    Received Access-Request
    ${starts} =    Radius Event Count    ${freeradius}    Start
    ${stops} =    Radius Event Count    ${freeradius}    Stop
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up2.json
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait Until Keyword Succeeds    10s    0.2s
    ...    Core Best Path Should Be From    ${core}    ${radius-pool}    ${lo-up2}
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    Wait For PPPoE Backup Gate    ${up1}    srg-1 backup
    Wait For Log Line    ${cp}    "msg":"component converged","component":"access"    30s
    Sleep    5s    five seconds in which no Access-Request may leave
    ${after} =    Radius Log Count    ${freeradius}    Received Access-Request
    Should Be Equal As Integers    ${after}    ${requests}    an Access-Request left during the switchover
    ${starts-after} =    Radius Event Count    ${freeradius}    Start
    ${stops-after} =    Radius Event Count    ${freeradius}    Stop
    Should Be Equal As Integers    ${starts-after}    ${starts}    a Start left during the switchover
    Should Be Equal As Integers    ${stops-after}    ${stops}    a Stop left during the switchover
    Verify No Session Flaps    ${subscribers}

The Baseline Folds up1's Forwarding When up2 Reports
    [Documentation]    ADR 0033 point 7: up2's first report as the active
    ...    member starts the fold, the CP queries up1 for its latest
    ...    counters and folds them into the baseline; the next interim
    ...    is never below the last one.
    ${interim} =    Radius Detail Max    ${freeradius}    Acct-Input-Packets
    Wait Until Keyword Succeeds    30s    1s
    ...    PPPoE Echoes Flow In VPP    ${up2}
    ${before} =    PPPoE Session RX Packets    ${up2}
    Sleep    10s    the 10 s up2's session frames are counted over
    ${after} =    PPPoE Session RX Packets    ${up2}
    Should Be True    ${after} - ${before} >= 50    traffic did not move to up2
    Wait Until Keyword Succeeds    90s    5s
    ...    Interim Packets Exceed    ${interim}

The Framed Route Forwards On The New Active
    [Documentation]    FR-10 (rule 10): nothing was re-programmed, the
    ...    route stays on both members, the core's path to the aggregate
    ...    moved with the SrgPrefix, and up2 now admits the framed
    ...    sources and encapsulates the downstream of the /26: both
    ...    stream flows keep moving.
    Core Best Path Should Be From    ${core}    ${routed-pool}    ${lo-up2}
    Core Route Should Be Via    ${core}    ${routed-pool}    10.100.2.1
    Framed Route Should Be In FIB    ${up1}    ${framed-route}
    Framed Route Should Be In FIB    ${up2}    ${framed-route}
    ${before} =    VPP Node Error Count    ${cp}    up-lab-2    bng-pppoe-input    framed
    Wait Until Keyword Succeeds    20s    1s
    ...    Node Error Count Exceeds    ${cp}    up-lab-2    bng-pppoe-input    framed    ${before}
    Every Stream Flow Moves    ${subscribers}    2

# --- Switchover back to up1 ---

Switchover Back To up1 Keeps Counting
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait Until Keyword Succeeds    10s    0.2s
    ...    Core Best Path Should Be From    ${core}    ${radius-pool}    ${lo-up1}
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait For PPPoE Backup Gate    ${up2}    srg-1 backup
    Sleep    10s    ten seconds of traffic in which no session may flap
    Verify No Session Flaps    ${subscribers}

The Framed Route Forwards On up1 Again
    [Documentation]    FR-10 in the other direction.
    Core Best Path Should Be From    ${core}    ${routed-pool}    ${lo-up1}
    Core Route Should Be Via    ${core}    ${routed-pool}    10.100.1.1
    ${before} =    VPP Node Error Count    ${cp}    up-lab-1    bng-pppoe-input    framed
    Wait Until Keyword Succeeds    20s    1s
    ...    Node Error Count Exceeds    ${cp}    up-lab-1    bng-pppoe-input    framed    ${before}
    Every Stream Flow Moves    ${subscribers}    2

The Stop After A Switchover Reports Both Members' Forwarding
    [Documentation]    RAD-54, RAD-79 (ADR 0033 point 7): each member's
    ...    plugin counter is cumulative since the session was installed
    ...    on it, up1's resumed where it left off; the Stop's
    ...    Acct-Input-Packets is the two members' upstream added (the
    ...    final report from up1 plus up2's last contribution), within
    ...    the push interval's slack, never below the last interim.
    ${interim} =    Radius Detail Max    ${freeradius}    Acct-Input-Packets
    ${rx-up2} =    PPPoE Session RX Packets    ${up2}
    Stop BNG Blaster    ${subscribers}
    ${flapped} =    Verify Report    ${subscribers}    1
    Should Be Equal As Integers    ${flapped}    0    the session renegotiated across the moves
    Wait For Log Line    ${cp}    "msg":"pppoe session ended"    30s    "cause":1
    Wait For Log Line    ${cp}    "msg":"accounting stop acknowledged"    30s
    ${rx-up1} =    PPPoE Session RX Packets Final    ${cp}    up-lab-1
    ${stop} =    Radius Detail Last    ${freeradius}    Stop    Acct-Input-Packets
    ${sum} =    Evaluate    ${rx-up1} + ${rx-up2}
    Log    stop ${stop} packets, up1 ${rx-up1}, up2 ${rx-up2}, last interim ${interim}    console=yes
    Should Be True    ${stop} >= ${interim}    the Stop reported less than the last interim
    # Within one announce gap of traffic (ADR 0034: the old active
    # keeps forwarding for up to an echo interval after a switchover,
    # and the backup's final report is not the Stop's source).
    Should Be True    ${stop} >= ${sum} - 100    the Stop reported ${stop} packets for ${sum} forwarded on both members
    Should Be True    ${stop} <= ${sum} + 20    the Stop reported ${stop} packets for ${sum} forwarded on both members
    Wait For PPPoE Sessions Gone From VPP    ${up1}
    Wait For PPPoE Sessions Gone From VPP    ${up2}

The Framed Route Leaves With The Session
    [Documentation]    FR-7: the route is the session's; the Stop takes
    ...    it from both members' tables.
    Framed Route Should Be Absent From FIB    ${up1}    ${framed-route}
    Framed Route Should Be Absent From FIB    ${up2}    ${framed-route}

The Accounting Clear Gives Up A Pending Stop
    [Tags]    slow
    [Documentation]    OS-32 (ADR 0033 point 5, ADR 0044 point 8): with
    ...    FreeRADIUS's accounting port dropped in its network namespace
    ...    (a pause would queue the retried Stop in its socket and answer
    ...    it on unpause), the client's ending leaves a TERMINATING entry
    ...    whose Stop retries; the accounting clear answers STOP, the
    ...    entry leaves the tree, and with the port open again no Stop
    ...    for that Acct-Session-Id ever reaches the detail file. A clear
    ...    of the session's accounting with nothing pending is refused.
    ${starts} =    Count Log Lines    ${cp}    "msg":"radius accounting acknowledged"    "kind":"Start"
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    Wait For New Log Line    ${cp}    "msg":"radius accounting acknowledged","kind":"Start"    ${starts}    30s
    ${ids} =    Subscriber IDs Over gNMI    ${cp}
    ${id} =    Set Variable    ${ids}[0]
    ${state} =    Subscriber State    ${cp}    ${id}
    ${accounting} =    Subscriber Block    ${state}    accounting
    ${sid} =    Set Variable    ${accounting}[session-id]
    Invoke Action Should Fail    ${cp}    /subscriber-management/subscribers/subscriber[id=${id}]/state/accounting/clear    FailedPrecondition
    Drop RADIUS Accounting    ${freeradius}
    TRY
        Stop BNG Blaster    ${subscribers}
        Wait Until Keyword Succeeds    60s    1s
        ...    Accounting State Should Be    ${cp}    ${id}    STOP_PENDING
        Wait For Log Line    ${cp}    "msg":"radius accounting retry scheduled"    30s    "acct_session_id":"${sid}"
        ${out} =    Invoke Action    ${cp}    /subscriber-management/subscribers/subscriber[id=${id}]/state/accounting/clear    {"message": "server gone for good"}
        Should Be Equal    ${out}[dropped]    STOP
        Wait For Log Line    ${cp}    "msg":"accounting given up"    10s    "acct_session_id":"${sid}"
        Wait Until Keyword Succeeds    15s    1s    No Subscribers Over gNMI    ${cp}
        # A send in flight at the clear finishes its schedule (two sends,
        # 1 s each) before the port opens, so nothing of it lands later.
        Sleep    5s    a send in flight finishes its two sends, as the comment above has it
    FINALLY
        Restore RADIUS Accounting    ${freeradius}
    END
    # Past the provider's backoff cap: a Stop still queued would have
    # gone by now.
    Sleep    65s    past the provider's backoff cap, as the comment above has it
    ${last} =    Radius Detail Last    ${freeradius}    Stop    Acct-Session-Id
    Should Not Contain    ${last}    ${sid}    a Stop for the cleared session reached the server
    ${dropped} =    Counter Of    ${cp}    /subscriber-management/statistics/state/counters    accounting-given-up
    Should Be True    ${dropped} >= 1
    # The dropped Stops timed the server out and marked it dead; the
    # next admission's answered request marks it alive again, as the
    # next case expects to find it.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    Wait Until Keyword Succeeds    30s    1s
    ...    Server Should Be Alive    ${cp}    g1    172.31.100.20
    Stop BNG Blaster    ${subscribers}
    Wait Until Keyword Succeeds    30s    1s    No Subscribers Over gNMI    ${cp}

The Dead Server Shows dead-since And Its Counters
    [Documentation]    OS-38 (ADR 0044 point 7; rfc2865 2.5, research/
    ...    radius.md "Dead servers"): with FreeRADIUS paused a new
    ...    subscriber's Access-Request runs through the schedule
    ...    unanswered, the server is dead for the group's dead-time and
    ...    its state shows dead-since with the timeout counted, the
    ...    group counts the refusal (every server dead) and the state
    ...    tree moved on the group's entry (state.changed). FreeRADIUS
    ...    back and the dead-time over, the next subscriber is accepted
    ...    and dead-since is gone.
    ${server} =    Server State    ${cp}    g1    172.31.100.20
    Dictionary Should Not Contain Key    ${server}    dead-since    the server is dead before the pause: ${server}
    ${timeouts0} =    Counter Of    ${cp}    /subscriber-management/aaa/radius/server-groups/server-group[name=g1]/servers/server[address=172.31.100.20]/state/counters    timeout-access-requests
    ${refused0} =    Counter Of    ${cp}    /subscriber-management/aaa/radius/server-groups/server-group[name=g1]/state/counters    refused
    ${accepts0} =    Counter Of    ${cp}    /subscriber-management/aaa/radius/server-groups/server-group[name=g1]/servers/server[address=172.31.100.20]/state/counters    access-accepts
    ${dead-lines} =    Count Log Lines    ${cp}    "msg":"radius server dead"
    Run Process    docker    pause    ${freeradius}
    Start BNG Blaster In Background    ${subscribers}
    Wait For New Log Line    ${cp}    "msg":"radius server dead"    ${dead-lines}    30s
    Wait Until Keyword Succeeds    15s    1s
    ...    Server Should Be Dead    ${cp}    g1    172.31.100.20
    ${server} =    Server State    ${cp}    g1    172.31.100.20
    Should Be True    int(${server}[dead-since]) > 0    ${server}
    Should Be True    ${server}[counters][timeout-access-requests] > ${timeouts0}    no timeout counted: ${server}[counters]
    Should Be True    ${server}[counters][retried-access-requests] >= 1    no retransmission counted: ${server}[counters]
    Wait Until Keyword Succeeds    15s    1s
    ...    Group Refused Exceeds    ${refused0}
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Run Process    docker    unpause    ${freeradius}
    FreeRADIUS Ready    ${freeradius}
    Sleep    6s
    ${alive-lines} =    Count Log Lines    ${cp}    "msg":"radius server alive"
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    Wait For New Log Line    ${cp}    "msg":"radius server alive"    ${alive-lines}    30s
    Wait Until Keyword Succeeds    15s    1s
    ...    Server Should Be Alive    ${cp}    g1    172.31.100.20
    ${server} =    Server State    ${cp}    g1    172.31.100.20
    Should Be True    ${server}[counters][access-accepts] > ${accepts0}    no Accept counted after the server returned: ${server}[counters]
    Stop BNG Blaster    ${subscribers}

A Framed-Route No Advertised Prefix Covers Is Refused By Name
    [Documentation]    FR-8 (ADR 0038 point 4, rule 8a): user2's Accept
    ...    routes 192.0.2.0/24, inside no pool srg-1 advertises; the
    ...    admission is refused at stage 3 with the route and the group
    ...    named, counted under framed-routes-refused, and no session is
    ...    installed on either member.
    ${refused0} =    Counter Of    ${cp}    /subscriber-management/statistics/state/counters    framed-routes-refused
    Start BNG Blaster In Background    ${subscribers}    /config/config-uncovered.json
    Wait For Log Line    ${cp}    "msg":"framed route refused"    30s    192.0.2.0/24 is covered by no advertised prefix of group srg-1 in the default instance
    Wait For Log Line    ${cp}    "msg":"pppoe admission refused"    10s    192.0.2.0/24
    ${refused} =    Counter Of    ${cp}    /subscriber-management/statistics/state/counters    framed-routes-refused
    Should Be True    ${refused} > ${refused0}    framed-routes-refused did not move (still ${refused})
    Sleep    3s    three seconds in which no session may come up
    Sessions Established Should Be    ${subscribers}    0
    No PPPoE Sessions In VPP    ${up1}
    No PPPoE Sessions In VPP    ${up2}
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}

# --- Subscriber routes (ADR 0118, osvbng #585) ---

With Subscriber Routes The Uncovered Framed Route Is Admitted
    [Documentation]    FR-13 (ADR 0118 point 1): with srg-1's
    ...    subscriber-routes set, user2's 192.0.2.0/24, refused above, is
    ...    admitted and installed on both members next hop the session,
    ...    under bng-pppoe's FIB source alone: linux-cp skips the
    ...    subscriber route protocol (osvbng-vpp patch 0010), so the
    ...    kernel route written for FRR is no second source in VPP.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/subscriber-routes-on.json
    Start BNG Blaster In Background    ${subscribers}    /config/config-uncovered.json
    Wait For Sessions Established    ${subscribers}    1
    Wait Until Keyword Succeeds    30s    1s
    ...    FIB Entry Should Be The Session's Alone    ${up1}    ${subscriber-route}
    FIB Entry Should Be The Session's Alone    ${up2}    ${subscriber-route}

The Active Member Hands The Session's Routes To FRR With The Tag
    [Documentation]    ADR 0118 points 3 and 7 (OFR-1, OFR-6, FR-15):
    ...    up1, active, holds the session's static address (in no pool)
    ...    and its framed route
    ...    as kernel routes under the subscriber route protocol, the
    ...    framed route's realm the RADIUS tag, which osvbng's FRR reads
    ...    as the route tag; up2, backup, holds none, though the group
    ...    advertises its prefixes when backup (point 7 as amended: a
    ...    backup's copy could not be made worse than the active's).
    Wait Until Keyword Succeeds    30s    1s
    ...    Subscriber Kernel Routes Should Number    ${up1}    2
    ${routes} =    Subscriber Kernel Routes    ${up1}
    Should Match Regexp    ${routes}    blackhole 192\\.0\\.2\\.0/24 .*realm 100
    Should Match Regexp    ${routes}    blackhole 198\\.51\\.100\\.7
    Subscriber Kernel Routes Should Number    ${up2}    0
    ${rc}    ${route} =    Docker Exec    ${up1}    ip netns exec dataplane vtysh -c "show ip route ${subscriber-route}"
    Should Contain    ${route}    tag 100    FRR on up1 reads no tag: ${route}

The Core Learns The Framed Route From The Active Member With The Tag's Local Preference
    [Documentation]    ADR 0118 point 4 (OFR-1, FR-14, FR-15): the
    ...    operator's redistribute SUBSCRIBER through session-routes
    ...    (tag 100 sets local preference 50) is up1's advertisement
    ...    alone; nothing comes from up2. The static address, which no
    ...    pool of the group covers, carries no tag and is advertised
    ...    with the default local preference.
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Path From Should Have Local Preference    ${core}    ${subscriber-route}    ${lo-up1}    50
    Core Should Hold No Path From    ${core}    ${subscriber-route}    ${lo-up2}
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Path From Should Have Local Preference    ${core}    ${static-address}/32    ${lo-up1}    100
    Core Should Hold No Path From    ${core}    ${static-address}/32    ${lo-up2}

The Subscriber Routes Move To The New Active And Back
    [Documentation]    ADR 0118 point 7 (OFR-2, rule 10): a switchover
    ...    writes the routes on the new active and removes them from the
    ...    old, without the session leaving; and back.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up2.json
    Wait Until Keyword Succeeds    60s    1s
    ...    Core Path From Should Have Local Preference    ${core}    ${subscriber-route}    ${lo-up2}    50
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Should Hold No Path From    ${core}    ${subscriber-route}    ${lo-up1}
    Subscriber Kernel Routes Should Number    ${up1}    0
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait Until Keyword Succeeds    60s    1s
    ...    Core Path From Should Have Local Preference    ${core}    ${subscriber-route}    ${lo-up1}    50
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Should Hold No Path From    ${core}    ${subscriber-route}    ${lo-up2}
    Sessions Established Should Be    ${subscribers}    1

An Agent Restart Withdraws Nothing
    [Documentation]    ADR 0118 point 8: VPP keeps forwarding and the
    ...    kernel keeps the routes while the agent is away, so the
    ...    core's path never leaves; the new agent's first commit takes
    ...    in what the kernel holds and writes nothing.
    ${adoptions} =    Count Log Lines    ${up1}    "msg":"dataplane adopted"
    Kill Agent    ${up1}
    Core Path Should Stay From    ${core}    ${subscriber-route}    ${lo-up1}    10
    Wait For New Log Line    ${up1}    "msg":"dataplane adopted"    ${adoptions}    30s
    Core Path Should Stay From    ${core}    ${subscriber-route}    ${lo-up1}    5
    Subscriber Kernel Routes Should Number    ${up1}    2

An FRR Restart On The Active Member Moves The Routes With The Group
    [Documentation]    ADR 0118 points 7 and 8 with ADR 0066: zebra
    ...    restarted on up1 takes its routing protocols down, so up1's
    ...    instance is cut off from the core and not ready, and the CP
    ...    moves srg-1 to up2 at once; the routes follow the group, up2
    ...    writing them and up1 removing its own, and the core learns
    ...    them from up2 with the tag's local preference. Then the group
    ...    goes back to up1 for the cases after.
    # zebra is what reads the kernel's routes, and its death takes its
    # clients (bgpd) with it. watchfrr restarts it in the dataplane
    # namespace, which it entered at start; `frr-restart` run by hand
    # through docker exec would start it in the container's own.
    Kill FRR Daemon    ${up1}    zebra
    Wait Until Keyword Succeeds    60s    1s
    ...    Core Path From Should Have Local Preference    ${core}    ${subscriber-route}    ${lo-up2}    50
    Wait Until Keyword Succeeds    30s    1s
    ...    Subscriber Kernel Routes Should Number    ${up1}    0
    Subscriber Kernel Routes Should Number    ${up2}    2
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait Until Keyword Succeeds    90s    1s
    ...    Core Path From Should Have Local Preference    ${core}    ${subscriber-route}    ${lo-up1}    50
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Should Hold No Path From    ${core}    ${subscriber-route}    ${lo-up2}

A Member Whose Zebra Is Away Is Not Ready
    [Documentation]    ADR 0066 point 2 as ADR 0143 amends it (osvbng
    ...    #981): zebra killed twice on the backup member. The first
    ...    death is restarted at once (ADR 0140); the second, seconds
    ...    after, waits out watchfrr's own backoff for a daemon that
    ...    keeps dying, over a minute and a half. Through that wait the
    ...    kernel keeps every route and ospfd and bgpd keep their
    ...    neighbors, which is all readiness asked, so the member said
    ...    UP for a routing stack that could install nothing. It says
    ...    DOWN, a member that was connected and is cut off (ADR 0067
    ...    point 1), for as long as zebra is away, and UP again when
    ...    watchfrr has brought it back.
    [Tags]    slow
    Wait For Member Ready    ${cp}    up-lab-2
    Kill FRR Daemon    ${up2}    zebra
    Wait Until Keyword Succeeds    60s    1s    FRR Daemon Should Run    ${up2}    zebra
    Wait For Member Ready    ${cp}    up-lab-2    90s
    Kill FRR Daemon    ${up2}    zebra
    Wait Until Keyword Succeeds    20s    1s
    ...    Member Condition Should Be    ${cp}    up-lab-2    DOWN
    # Still away, and still said so: the wait is watchfrr's, not ours.
    FOR    ${sample}    IN RANGE    6
        FRR Daemon Should Not Run    ${up2}    zebra
        Member Condition Should Be    ${cp}    up-lab-2    DOWN
        Sleep    5s    one sample of a wait that lasts over a minute and a half
    END
    Wait For Log Line    ${up2}    "msg":"zebra","running":false    5s
    Wait Until Keyword Succeeds    300s    2s    FRR Daemon Should Run    ${up2}    zebra
    Wait For Member Ready    ${cp}    up-lab-2    120s
    SRG State Should Be    ${cp}    up-lab-1    ACTIVE

A VPP Restart On The Active Member Keeps The Group And Its Routes
    [Documentation]    ADR 0120 points 6 and 7 (rule 10), which replace
    ...    ADR 0118 point 8's withdrawal: the active member's VPP, older
    ...    than its healthy life, is killed. The kernel devices and the
    ...    sessions' kernel routes stay, so the core holds the path from
    ...    up1 at every sample through the restart and past its BGP
    ...    hold time; the new dataplane life hands the session's routes
    ...    over unchanged and the kernel is written nothing; the group
    ...    stays on up1 and up2 writes none. Before ADR 0120 the taps
    ...    died with VPP, the member's routing went with them and the CP
    ...    promoted the group to up2.
    [Tags]    slow
    Wait Until Keyword Succeeds    180s    5s    Dataplane Attached Longer Than    ${up1}    125
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    ${epochs} =    Count Log Lines    ${up1}    dataplane epoch started
    ${synced} =    Count Log Lines    ${up1}    "msg":"subscriber routes synced"
    ${routes} =    Docker Exec Should Succeed    ${up1}    ip -n dataplane route show table all proto 230
    Kill VPP    ${up1}
    Core Path Should Stay From    ${core}    ${subscriber-route}    ${lo-up1}    12
    Wait For New Dataplane Epoch    ${up1}    ${epochs}
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    ${after} =    Docker Exec Should Succeed    ${up1}    ip -n dataplane route show table all proto 230
    Should Be Equal    ${after}    ${routes}    up1's subscriber routes changed across the restart
    ${now} =    Count Log Lines    ${up1}    "msg":"subscriber routes synced"
    Should Be Equal As Integers    ${now}    ${synced}    up1 wrote or removed a subscriber route across the restart
    Subscriber Kernel Routes Should Number    ${up2}    0
    Core Should Hold No Path From    ${core}    ${subscriber-route}    ${lo-up2}

With Subscriber Routes Off The Routes Leave The Core
    [Documentation]    ADR 0118 point 1: unsetting the leaf takes every
    ...    session's routes off the members' routing stacks at once; the
    ...    session itself stays (FR-8 is the admission's).
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/subscriber-routes-off.json
    Wait Until Keyword Succeeds    30s    1s
    ...    Subscriber Kernel Routes Should Number    ${up1}    0
    Subscriber Kernel Routes Should Number    ${up2}    0
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Prefix Should Be Absent    ${core}    ${subscriber-route}
    Sessions Established Should Be    ${subscribers}    1
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}

A Session Its Active Member Will Not Take Ends With Lost Service
    [Documentation]    ADR 0147, osvbng #1023: bng_pppoe on the active
    ...    member holds a session, put there by hand, with the framed
    ...    route the Accept gives user1, so the plugin answers the
    ...    subscriber's add with "entry already exists". That is no room:
    ...    an error at first and a rejection at the agent's retry, and
    ...    the control plane ends the session the member that forwards
    ...    for it will not take, with a Stop that says Lost Service
    ...    (rfc2866 5.10). Before, the client stayed online with nothing
    ...    forwarded for it. With the squatter gone the subscriber comes
    ...    online, so the address went back.
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Wait For PPPoE Sessions In VPP    ${up1}    0
    Squat The Framed Route On    ${up1}
    ${ended} =    Count Log Lines    ${cp}    session ended, its user plane will not take it
    ${stops} =    Radius Detail Count    ${freeradius}    Acct-Terminate-Cause = Lost-Service
    Start BNG Blaster In Background    ${subscribers}
    Wait For New Log Line    ${cp}    session ended, its user plane will not take it    ${ended}    30s
    Log Line Present    ${cp}    session ended, its user plane will not take it    "logical_up":"up-lab-1","type":"pppoe_session"
    Wait Until Keyword Succeeds    15s    1s
    ...    Lost Service Stops Exceed    ${stops}
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Leave The Framed Route On    ${up1}
    Wait For PPPoE Sessions In VPP    ${up1}    0
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1    30s
    Wait For PPPoE Sessions In VPP    ${up1}    1
    Wait For PPPoE Sessions In VPP    ${up2}    1
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}

A Backup Member's Rejection Alone Ends Nothing
    [Documentation]    ADR 0147 point 4: the same squatter on the backup
    ...    member. up2 reports the session rejected and the control
    ...    plane, which acts only on the member that forwards, leaves it:
    ...    the subscriber is online through up1 and never flapped. When
    ...    the squatter leaves, up2's retry takes the session.
    Wait For PPPoE Sessions In VPP    ${up2}    0
    Squat The Framed Route On    ${up2}
    ${ended} =    Count Log Lines    ${cp}    session ended, its user plane will not take it
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1    30s
    Wait For Log Line    ${cp}    "logical_up":"up-lab-2","type":"pppoe_session"    30s    "result":3,
    Sleep    3s    three seconds in which a rejection the control plane acted on would have ended the session
    ${after} =    Count Log Lines    ${cp}    session ended, its user plane will not take it
    Should Be Equal As Integers    ${after}    ${ended}    the backup's rejection ended the session
    Sessions Established Should Be    ${subscribers}    1
    Verify No Session Flaps    ${subscribers}
    PPPoE Sessions In VPP Should Be    ${up1}    1
    Leave The Framed Route On    ${up2}
    Wait Until Keyword Succeeds    30s    1s
    ...    FIB Entry Should Be The Session's Alone    ${up2}    ${framed-route}
    Sessions Established Should Be    ${subscribers}    1
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}

*** Keywords ***
FIB Entry Should Be The Session's Alone
    [Documentation]    The prefix's FIB entry has bng-pppoe's source and
    ...    neither of linux-cp's.
    [Arguments]    ${up}    ${prefix}
    ${rc}    ${out} =    Docker Exec    ${up}    vppctl -s /run/vpp/cli.sock show ip fib ${prefix} detail
    Should Contain    ${out}    bng-pppoe refs    ${up} has no session route for ${prefix}: ${out}
    Should Not Contain    ${out}    lcp-rt refs    linux-cp copied ${prefix} into ${up}'s FIB: ${out}
    Should Not Contain    ${out}    lcp-rt-dynamic refs    linux-cp copied ${prefix} into ${up}'s FIB: ${out}

Core Path Should Stay From
    [Documentation]    The core holds a path for the prefix from the peer
    ...    at every half-second sample for the duration.
    [Arguments]    ${core}    ${prefix}    ${peer}    ${seconds}
    FOR    ${i}    IN RANGE    ${{ int(${seconds}) * 2 }}
        Core Path From    ${core}    ${prefix}    ${peer}
        Sleep    0.5s    half a second between two samples of the path
    END

Group Refused Exceeds
    [Arguments]    ${previous}
    ${refused} =    Counter Of    ${cp}    /subscriber-management/aaa/radius/server-groups/server-group[name=g1]/state/counters    refused
    Should Be True    ${refused} > ${previous}    the group counted no refusal (still ${refused})

Deploy Switchover Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy Switchover Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    13-radius-switchover    ${cover-nodes}

Interim Packets Exceed
    [Arguments]    ${previous}
    ${now} =    Radius Detail Max    ${freeradius}    Acct-Input-Packets
    Should Be True    ${now} > ${previous}    no interim above ${previous} yet (${now})

PPPoE Session RX Packets Final
    [Documentation]    The final report's packets as the CP logged them
    ...    from the member (the session is gone from the plugin by now).
    [Arguments]    ${cp}    ${logical_up}
    ${line} =    Last Log Line    ${cp}    "msg":"session stats"    "logical_up":"${logical_up}","session":"sess-ac-pppoe-
    ${n} =    Get Regexp Matches    ${line}    "rx_packets":(\\d+)    1
    Should Not Be Empty    ${n}    no final report from ${logical_up} in the CP's log
    RETURN    ${n}[0]

Squat The Framed Route On
    [Documentation]    A session put into bng_pppoe by hand that holds
    ...    user1's framed route: what the plugin refuses the
    ...    subscriber's own add for (ENTRY_ALREADY_EXISTS). The
    ...    sub-interface is the circuit's, 100.7 on the access port.
    [Arguments]    ${up}
    ${rc}    ${out} =    Docker Exec    ${up}    vppctl -s /run/vpp/cli.sock bng_pppoe session id 999 client-mac 02:00:00:00:ee:01 local-mac 02:00:5e:00:01:01 interface ${circuit-interface} outer-vlan 100 inner-vlan 7 client-ip 10.99.99.1 mtu 1492 framed-route ${framed-route}
    Should Contain    ${out}    session    ${up} did not take the squatter: ${out}

Leave The Framed Route On
    [Arguments]    ${up}
    ${rc}    ${out} =    Docker Exec    ${up}    vppctl -s /run/vpp/cli.sock bng_pppoe session del id 999 client-mac 02:00:00:00:ee:01 interface ${circuit-interface}
    Should Not Contain    ${out}    bng_pppoe:    ${up} did not drop the squatter: ${out}

Lost Service Stops Exceed
    [Arguments]    ${previous}
    ${now} =    Radius Detail Count    ${freeradius}    Acct-Terminate-Cause = Lost-Service
    Should Be True    ${now} > ${previous}    no Stop with Lost Service yet (still ${now})
